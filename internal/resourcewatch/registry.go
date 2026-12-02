/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package resourcewatch

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	authorizationv1 "k8s.io/api/authorization/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	authorizationv1client "k8s.io/client-go/kubernetes/typed/authorization/v1"
	"k8s.io/client-go/rest"
	toolscache "k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/flowcontrol"
	"k8s.io/client-go/util/workqueue"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"
)

// Scope is how widely a kind is watched. The registry chooses it from the access the controller has: ScopeCluster
// when it may list and watch the kind in every namespace, ScopeNamespace otherwise. Granting the controller
// cluster-wide access is therefore how an administrator opts a kind into a single watch.
//
// The registry asks the API server once per kind, the first time the kind is needed, and keeps the answer for its
// lifetime. Access granted or revoked later does not change the scope: restart the controller to pick it up.
type Scope string

const (
	// ScopeNamespace runs one watch per namespace that uses the kind. It needs list and watch only in those
	// namespaces.
	ScopeNamespace Scope = "Namespace"
	// ScopeCluster runs one cluster-wide watch for the kind. It needs cluster-wide list and watch, and saves
	// watch connections when the kind is used in many namespaces.
	ScopeCluster Scope = "Cluster"
)

const (
	defaultStartQPS    = 20
	defaultStartBurst  = 30
	defaultSyncTimeout = 10 * time.Second
	defaultIdleTimeout = 5 * time.Minute
	// defaultStaleAfter is twice client-go's maximum reflector backoff (30s): a watch that is still failing
	// reports an error at least that often.
	defaultStaleAfter = time.Minute
)

// Target is what a user needs watched: a kind in a namespace.
type Target struct {
	GVK       schema.GroupVersionKind
	Namespace string
}

// Key identifies one running watch: a kind and the namespace it is limited to, or "" for a cluster-wide watch.
// A Target maps to the Key with the same namespace, or to the cluster-wide Key when the kind's scope is Cluster.
type Key Target

// String returns "Kind (group/version) in namespace ns" or "Kind (group/version) cluster-wide".
func (k Key) String() string {
	kind := fmt.Sprintf("%s (%s)", k.GVK.Kind, k.GVK.GroupVersion())
	if k.Namespace == "" {
		return kind + " cluster-wide"
	}
	return kind + " in namespace " + k.Namespace
}

// WatchError reports that a watch cannot be trusted: it could not sync because the API server refused the list
// (typically RBAC) or the sync timed out, or it synced earlier and is now failing to reconnect, so its data may be
// stale. The watch keeps retrying with backoff, so the error clears once the cause is fixed.
type WatchError struct {
	Err error
	Key Key
}

func (e *WatchError) Error() string {
	return fmt.Sprintf("cannot watch %s: %v", e.Key, e.Err)
}

func (e *WatchError) Unwrap() error {
	return e.Err
}

// IsForbidden reports whether err is a WatchError caused by missing RBAC.
func IsForbidden(err error) bool {
	var we *WatchError
	return errors.As(err, &we) && k8serrors.IsForbidden(we.Err)
}

// ScopeFunc overrides the scope the registry would choose for a kind. It is called on every Acquire.
type ScopeFunc func(ctx context.Context, gk schema.GroupKind) (Scope, error)

// Options configures a Registry.
type Options struct {
	// Config and HTTPClient connect the watches to the API server. Every watch decodes its own response stream,
	// and with response compression that costs roughly 50 KiB of decompression state per watch. A registry that
	// runs hundreds of watches can pass an HTTPClient built from a Config with DisableCompression set; its lists
	// are filtered by Selector, so they are usually small.
	Config     *rest.Config
	HTTPClient *http.Client
	Scheme     *runtime.Scheme
	Mapper     meta.RESTMapper
	// Selector limits every watch to matching objects, for example the label the controller stamps on objects it
	// creates. Required: an empty selector would cache every object of the kind.
	Selector labels.Selector
	// ScopeFor overrides how the scope of a kind is chosen. Leave it nil to have the registry choose from the
	// controller's access (see Scope); set it to force a scope, for example in tests.
	ScopeFor ScopeFunc
	// SyncTimeout bounds how long Acquire waits for a new watch to sync. Default 10s.
	SyncTimeout time.Duration
	// IdleTimeout is how long a watch nothing uses keeps running before it is stopped, so a user that is
	// recreated or briefly stops needing a kind does not restart it. Default 5m.
	IdleTimeout time.Duration
	// StartQPS and StartBurst pace how fast new watches are started. Each watch has its own client-side rate
	// limiter, so without this a controller that needs hundreds of watches at once (after a restart, say) sends
	// all their list and watch requests in one burst. Default 20 and 30, the budget controller-runtime gives a
	// controller's client; a negative StartQPS removes the limit.
	StartQPS   float32
	StartBurst int
	// StaleAfter is how long after its last error a synced watch is still reported as failing. A watch that
	// lost access (for example a deleted RoleBinding) keeps serving its last data, so Acquire returns a
	// WatchError rather than a reader that silently never changes. Default 1m.
	StaleAfter time.Duration
}

// Registry starts watches on demand and stops them once no user has needed them for IdleTimeout. U is the type
// that identifies a user. A user may hold any number of targets.
type Registry[U comparable] struct {
	// baseCtx bounds every watch. A watch outlives the Acquire call that starts it, so it cannot use the
	// caller's context.
	baseCtx context.Context //nolint:containedctx // see above
	watches map[Key]*watch
	// holds records, per user, the watch each of its targets currently resolves to.
	holds map[U]map[Target]*watch
	// scopes records the scope chosen for each kind from the controller's access, for the registry's lifetime.
	scopes map[schema.GroupKind]Scope
	// accessReviews asks the API server what this identity may do; set on first use.
	accessReviews authorizationv1client.SelfSubjectAccessReviewInterface
	// holders is the reverse of holds: the users of each target, each with the predicate that selects the
	// events it wants (nil for all of them).
	holders map[Target]map[U]predicate.Predicate
	// startLimiter paces watch starts; nil means unlimited.
	startLimiter flowcontrol.RateLimiter
	// sinks are the started sources; every event goes to each of them.
	sinks   []*sink[U]
	opts    Options
	mu      sync.Mutex
	sinksMu sync.RWMutex
}

// sink is one started Source: the controller queue it feeds and how a user becomes a request on it.
type sink[U comparable] struct {
	ctx        context.Context //nolint:containedctx // the source's lifetime, checked on every event
	queue      workqueue.TypedRateLimitingInterface[reconcile.Request]
	toRequest  func(U) reconcile.Request
	predicates []predicate.Predicate
}

type watch struct {
	// cache, informer, cancel, stopped, and startErr are written by the Acquire call that starts the watch and
	// may be read once started is closed.
	cache    cache.Cache
	informer cache.Informer
	startErr error
	lastErr  error
	cancel   context.CancelFunc
	stopped  <-chan struct{}
	started  chan struct{}
	synced   chan struct{}
	// idleSince and refs are guarded by Registry.mu.
	idleSince time.Time
	lastErrAt time.Time
	key       Key
	refs      int
	errMu     sync.Mutex
}

func (w *watch) setErr(err error) {
	w.errMu.Lock()
	defer w.errMu.Unlock()
	w.lastErr = err
	w.lastErrAt = time.Now()
}

// lastError returns when the watch last reported an error, and the error (nil when it has none).
func (w *watch) lastError() (time.Time, error) {
	w.errMu.Lock()
	defer w.errMu.Unlock()
	return w.lastErrAt, w.lastErr
}

// New returns a Registry whose watches run until ctx is cancelled. It starts a goroutine that stops idle
// watches.
func New[U comparable](ctx context.Context, opts Options) (*Registry[U], error) {
	if opts.Config == nil || opts.Scheme == nil || opts.Mapper == nil {
		return nil, errors.New("resourcewatch: Config, Scheme, and Mapper are required")
	}
	if opts.Selector == nil || opts.Selector.Empty() {
		return nil, errors.New("resourcewatch: a non-empty Selector is required")
	}
	if opts.SyncTimeout <= 0 {
		opts.SyncTimeout = defaultSyncTimeout
	}
	if opts.IdleTimeout <= 0 {
		opts.IdleTimeout = defaultIdleTimeout
	}
	if opts.StaleAfter <= 0 {
		opts.StaleAfter = defaultStaleAfter
	}
	if opts.HTTPClient == nil {
		httpClient, err := rest.HTTPClientFor(opts.Config)
		if err != nil {
			return nil, fmt.Errorf("resourcewatch: failed to create HTTP client: %w", err)
		}
		opts.HTTPClient = httpClient
	}
	r := &Registry[U]{
		opts:    opts,
		baseCtx: ctx,
		watches: map[Key]*watch{},
		holds:   map[U]map[Target]*watch{},
		holders: map[Target]map[U]predicate.Predicate{},
		scopes:  map[schema.GroupKind]Scope{},
	}
	if opts.StartQPS >= 0 {
		qps, burst := opts.StartQPS, opts.StartBurst
		if qps == 0 {
			qps = defaultStartQPS
		}
		if burst <= 0 {
			burst = defaultStartBurst
		}
		r.startLimiter = flowcontrol.NewTokenBucketRateLimiter(qps, burst)
	}
	go r.sweep(ctx)
	return r, nil
}

// Source returns a controller source that enqueues the users an observed object concerns. When a watch sees an
// object created, updated, or deleted, every user that holds the object's kind and namespace is asked, through
// the predicate it gave Acquire, whether it wants the event; toRequest turns each user that does into a
// reconcile request. A user that gave no predicate wants every event of its targets.
//
// predicates apply to every event before any user is asked, whatever the kind, so they suit filters that do not
// depend on the kind or the user.
//
// Every started source receives every event, so several controllers can each have one. Events observed while no
// source is started are discarded.
func (r *Registry[U]) Source(toRequest func(user U) reconcile.Request, predicates ...predicate.Predicate) source.Source {
	return source.Func(func(ctx context.Context, queue workqueue.TypedRateLimitingInterface[reconcile.Request]) error {
		r.sinksMu.Lock()
		defer r.sinksMu.Unlock()
		r.sinks = append(slices.Clone(r.sinks), &sink[U]{ctx: ctx, queue: queue, toRequest: toRequest, predicates: predicates})
		return nil
	})
}

// AcquireOption adjusts one Acquire call.
type AcquireOption func(*acquireOptions)

type acquireOptions struct {
	predicate predicate.Predicate
}

// WithPredicate selects the events of the target that the user wants to be reconciled for. The predicate sees
// what a controller-runtime watch on the kind delivers: create events (IsInInitialList set for objects found by
// the first list), update events with the object before and after, and delete events. Typical uses are "this
// object is mine", for a controller that shares a namespace's watch with other users, and "a field I read
// changed".
//
// The predicate belongs to this user's hold on this target and is replaced by every Acquire, so a user whose
// interest changes passes the new one on its next reconcile; an Acquire without WithPredicate goes back to
// wanting every event. Predicates run on the watch's goroutine and share the objects with its cache: keep them
// quick and do not modify the objects.
func WithPredicate(p predicate.Predicate) AcquireOption {
	return func(o *acquireOptions) { o.predicate = p }
}

// Acquire records that user needs target, starts its watch if it is not running, and waits up to SyncTimeout for
// it to sync. It returns a reader backed by the watch. Targets accumulate: a user keeps every target it acquired
// until Retain or Release drops it. Acquiring a target the user already holds is cheap, so call it on every
// reconcile.
//
// When the watch cannot sync it returns a *WatchError. The user still holds the target and the watch keeps
// retrying, so a later Acquire succeeds once the cause (typically missing RBAC) is fixed.
func (r *Registry[U]) Acquire(ctx context.Context, user U, target Target, opts ...AcquireOption) (client.Reader, error) {
	var options acquireOptions
	for _, opt := range opts {
		opt(&options)
	}
	scope, err := r.scopeOf(ctx, target.GVK)
	if err != nil {
		return nil, err
	}
	key := Key(target)
	if scope == ScopeCluster {
		key.Namespace = ""
	}

	w, err := r.hold(ctx, user, target, key, options.predicate)
	if err != nil {
		return nil, err
	}
	if err := r.waitForSync(ctx, w); err != nil {
		return nil, err
	}
	return &reader{watch: w}, nil
}

// scopeOf returns the scope for gvk: the override when there is one, otherwise the scope chosen from the
// controller's access the first time the kind was needed.
func (r *Registry[U]) scopeOf(ctx context.Context, gvk schema.GroupVersionKind) (Scope, error) {
	gk := gvk.GroupKind()
	if r.opts.ScopeFor != nil {
		scope, err := r.opts.ScopeFor(ctx, gk)
		if err != nil {
			return "", fmt.Errorf("failed to resolve the watch scope of %s: %w", gk, err)
		}
		return scope, nil
	}

	r.mu.Lock()
	resolved, ok := r.scopes[gk]
	r.mu.Unlock()
	if ok {
		return resolved, nil
	}
	// Asked outside the lock; concurrent first uses of a kind may each ask, and get the same answer.
	allowed, err := r.mayWatchEverywhere(ctx, gvk)
	if err != nil {
		return "", fmt.Errorf("failed to check cluster-wide access to %s: %w", gk, err)
	}
	resolved = ScopeNamespace
	if allowed {
		resolved = ScopeCluster
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if earlier, ok := r.scopes[gk]; ok {
		return earlier, nil
	}
	r.scopes[gk] = resolved
	log.FromContext(ctx).Info("chose the watch scope from the controller's access; it is kept until the controller restarts",
		"kind", gk.String(), "scope", string(resolved))
	return resolved, nil
}

// mayWatchEverywhere asks the API server whether this identity may list and watch gvk in every namespace.
func (r *Registry[U]) mayWatchEverywhere(ctx context.Context, gvk schema.GroupVersionKind) (bool, error) {
	mapping, err := r.opts.Mapper.RESTMapping(gvk.GroupKind(), gvk.Version)
	if err != nil {
		return false, fmt.Errorf("failed to map %s to a resource: %w", gvk, err)
	}
	r.mu.Lock()
	reviews := r.accessReviews
	r.mu.Unlock()
	if reviews == nil {
		authz, err := authorizationv1client.NewForConfigAndClient(r.opts.Config, r.opts.HTTPClient)
		if err != nil {
			return false, fmt.Errorf("failed to create the access review client: %w", err)
		}
		reviews = authz.SelfSubjectAccessReviews()
		r.mu.Lock()
		r.accessReviews = reviews
		r.mu.Unlock()
	}
	for _, verb := range []string{"list", "watch"} {
		review, err := reviews.Create(ctx, &authorizationv1.SelfSubjectAccessReview{
			Spec: authorizationv1.SelfSubjectAccessReviewSpec{ResourceAttributes: &authorizationv1.ResourceAttributes{
				Group:    mapping.Resource.Group,
				Version:  mapping.Resource.Version,
				Resource: mapping.Resource.Resource,
				Verb:     verb,
				// An empty namespace asks about every namespace.
			}},
		}, metav1.CreateOptions{})
		if err != nil {
			return false, fmt.Errorf("access review for %s %s: %w", verb, mapping.Resource.Resource, err)
		}
		if !review.Status.Allowed {
			return false, nil
		}
	}
	return true, nil
}

// Retain declares that targets are everything user still needs: every other target the user holds is dropped. It
// does not acquire anything. Call it before or after Acquire when the set of kinds a user needs can change.
func (r *Registry[U]) Retain(user U, targets ...Target) {
	keep := make(map[Target]struct{}, len(targets))
	for _, target := range targets {
		keep[target] = struct{}{}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	held := r.holds[user]
	for target, w := range held {
		if _, ok := keep[target]; ok {
			continue
		}
		delete(held, target)
		unref(w)
		delete(r.holders[target], user)
		if len(r.holders[target]) == 0 {
			delete(r.holders, target)
		}
	}
	if len(held) == 0 {
		delete(r.holds, user)
	}
}

// Release drops everything user holds. Each watch stops after IdleTimeout unless a user acquires it again.
func (r *Registry[U]) Release(user U) {
	r.Retain(user)
}

// Active returns the keys of the running watches, sorted.
func (r *Registry[U]) Active() []Key {
	r.mu.Lock()
	defer r.mu.Unlock()
	keys := make([]Key, 0, len(r.watches))
	for k := range r.watches {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, func(a, b Key) int {
		if c := compareStrings(a.GVK.String(), b.GVK.String()); c != 0 {
			return c
		}
		return compareStrings(a.Namespace, b.Namespace)
	})
	return keys
}

// State is the health of a watch.
type State string

const (
	// StateSyncing is a watch that has not completed its first list and has reported no error.
	StateSyncing State = "syncing"
	// StateSynced is a watch that is serving current data.
	StateSynced State = "synced"
	// StateFailing is a watch that cannot list or reconnect, typically for missing RBAC.
	StateFailing State = "failing"
)

// Stat describes one running watch.
type Stat struct {
	Key   Key
	State State
	// Holds is the number of user targets held on the watch; 0 means it is idle and will be stopped.
	Holds int
}

// Stats returns a snapshot of the running watches.
func (r *Registry[U]) Stats() []Stat {
	r.mu.Lock()
	defer r.mu.Unlock()
	stats := make([]Stat, 0, len(r.watches))
	for key, w := range r.watches {
		stats = append(stats, Stat{Key: key, State: r.state(w), Holds: w.refs})
	}
	return stats
}

func (r *Registry[U]) state(w *watch) State {
	at, err := w.lastError()
	select {
	case <-w.synced:
		if err != nil && time.Since(at) < r.opts.StaleAfter {
			return StateFailing
		}
		return StateSynced
	default:
		if err != nil {
			return StateFailing
		}
		return StateSyncing
	}
}

func compareStrings(a, b string) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	default:
		return 0
	}
}

// hold records that user's target resolves to key and returns its watch, starting it if needed. A target that
// resolved to another watch before (its kind's scope changed, or that watch failed to start) moves to this one.
//
// Starting a watch talks to the API server, so it happens outside the registry lock: the first caller for a key
// starts it and the others wait for that attempt.
func (r *Registry[U]) hold(ctx context.Context, user U, target Target, key Key, wants predicate.Predicate) (*watch, error) {
	r.mu.Lock()
	w, exists := r.watches[key]
	if !exists {
		w = &watch{key: key, started: make(chan struct{}), synced: make(chan struct{})}
		r.watches[key] = w
	}
	held := r.holds[user]
	if held == nil {
		held = map[Target]*watch{}
		r.holds[user] = held
	}
	if prev := held[target]; prev != w {
		if prev != nil {
			unref(prev)
		}
		held[target] = w
		w.refs++
	}
	if r.holders[target] == nil {
		r.holders[target] = map[U]predicate.Predicate{}
	}
	r.holders[target][user] = wants
	r.mu.Unlock()

	if !exists {
		r.start(ctx, w)
	}
	select {
	case <-w.started:
	case <-ctx.Done():
		return nil, fmt.Errorf("waiting for the watch on %s to start: %w", key, ctx.Err())
	}
	if w.startErr != nil {
		return nil, w.startErr
	}
	return w, nil
}

// start starts a new watch, paced by the start limiter, and publishes the outcome to everyone waiting on it. A
// failed attempt is forgotten so the next Acquire starts over.
func (r *Registry[U]) start(ctx context.Context, w *watch) {
	defer close(w.started)
	if r.startLimiter != nil {
		if err := r.startLimiter.Wait(ctx); err != nil {
			w.startErr = fmt.Errorf("waiting to start the watch on %s: %w", w.key, err)
		}
	}
	if w.startErr == nil {
		w.startErr = r.run(ctx, w)
	}
	if w.startErr != nil {
		r.mu.Lock()
		if r.watches[w.key] == w {
			delete(r.watches, w.key)
		}
		r.mu.Unlock()
	}
}

// unref drops one hold on w. Callers hold Registry.mu.
func unref(w *watch) {
	w.refs--
	if w.refs <= 0 {
		w.refs = 0
		w.idleSince = time.Now()
	}
}

// run creates and starts w's cache and informer. It does not wait for the sync. The watch runs on the registry's
// context, not ctx: it outlives the call that starts it.
//
//nolint:contextcheck // see above
func (r *Registry[U]) run(ctx context.Context, w *watch) error {
	key := w.key
	logger := log.FromContext(ctx).WithValues("watch", key.String())
	opts := cache.Options{
		HTTPClient:           r.opts.HTTPClient,
		Scheme:               r.opts.Scheme,
		Mapper:               r.opts.Mapper,
		DefaultLabelSelector: r.opts.Selector,
		DefaultTransform:     cache.TransformStripManagedFields(),
		// Record the error so Acquire can report it, then let client-go log it and back off as usual.
		DefaultWatchErrorHandler: func(ctx context.Context, reflector *toolscache.Reflector, err error) {
			w.setErr(err)
			toolscache.DefaultWatchErrorHandler(ctx, reflector, err)
		},
	}
	if key.Namespace != "" {
		opts.DefaultNamespaces = map[string]cache.Config{key.Namespace: {}}
	}
	c, err := cache.New(r.opts.Config, opts)
	if err != nil {
		return fmt.Errorf("failed to create the watch for %s: %w", key, err)
	}
	wctx, cancel := context.WithCancel(r.baseCtx)
	w.cache = c
	w.cancel = cancel
	w.stopped = wctx.Done()
	go func() {
		if err := c.Start(wctx); err != nil {
			logger.Error(err, "watch stopped with an error")
		}
	}()

	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(key.GVK)
	informer, err := c.GetInformer(wctx, obj, cache.BlockUntilSynced(false))
	if err != nil {
		cancel()
		return fmt.Errorf("failed to start the watch for %s: %w", key, err)
	}
	w.informer = informer
	if _, err := informer.AddEventHandler(toolscache.ResourceEventHandlerDetailedFuncs{
		AddFunc:    r.emitCreate,
		UpdateFunc: r.emitUpdate,
		DeleteFunc: r.emitDelete,
	}); err != nil {
		cancel()
		return fmt.Errorf("failed to register the event handler for %s: %w", key, err)
	}
	go func() {
		if toolscache.WaitForCacheSync(wctx.Done(), informer.HasSynced) {
			w.setErr(nil)
			close(w.synced)
		}
	}()
	logger.Info("started watch")
	return nil
}

// Events are handed to every started source on the watch's goroutine. Delivery never blocks on a consumer:
// handlers add to the controller's work queue.

func (r *Registry[U]) emitCreate(obj any, isInInitialList bool) {
	o, ok := obj.(client.Object)
	if !ok {
		return
	}
	evt := event.CreateEvent{Object: o, IsInInitialList: isInInitialList}
	r.route(o, func(p predicate.Predicate) bool { return p.Create(evt) })
}

func (r *Registry[U]) emitUpdate(oldObj, newObj any) {
	o, okOld := oldObj.(client.Object)
	n, okNew := newObj.(client.Object)
	if !okOld || !okNew {
		return
	}
	evt := event.UpdateEvent{ObjectOld: o, ObjectNew: n}
	r.route(n, func(p predicate.Predicate) bool { return p.Update(evt) })
}

func (r *Registry[U]) emitDelete(obj any) {
	evt := event.DeleteEvent{}
	// A delete the watch missed arrives as a tombstone holding the last state it knew.
	if tombstone, ok := obj.(toolscache.DeletedFinalStateUnknown); ok {
		evt.DeleteStateUnknown = true
		obj = tombstone.Obj
	}
	o, ok := obj.(client.Object)
	if !ok {
		return
	}
	evt.Object = o
	r.route(o, func(p predicate.Predicate) bool { return p.Delete(evt) })
}

// interest is one user's hold on the target an event belongs to.
type interest[U comparable] struct {
	user  U
	wants predicate.Predicate
}

// route enqueues, on every started source, the users that hold obj's kind and namespace and want the event.
// accept applies a predicate to the event.
//
// Predicates and toRequest are the caller's code and may call back into the registry, so no registry lock is
// held while they run: the holders and the sources are snapshotted first.
func (r *Registry[U]) route(obj client.Object, accept func(predicate.Predicate) bool) {
	target := Target{GVK: obj.GetObjectKind().GroupVersionKind(), Namespace: obj.GetNamespace()}
	r.mu.Lock()
	interests := make([]interest[U], 0, len(r.holders[target]))
	for user, wants := range r.holders[target] {
		interests = append(interests, interest[U]{user: user, wants: wants})
	}
	r.mu.Unlock()
	if len(interests) == 0 {
		// A cluster-wide watch also sees namespaces nobody asked about.
		return
	}
	r.sinksMu.RLock()
	sinks := r.sinks // replaced, never modified in place, so the snapshot stays valid
	r.sinksMu.RUnlock()

	for _, s := range sinks {
		if s.ctx.Err() != nil || !all(s.predicates, accept) {
			continue
		}
		for _, i := range interests {
			if i.wants == nil || accept(i.wants) {
				s.queue.Add(s.toRequest(i.user))
			}
		}
	}
}

func all(predicates []predicate.Predicate, accept func(predicate.Predicate) bool) bool {
	for _, p := range predicates {
		if !accept(p) {
			return false
		}
	}
	return true
}

// reader serves reads from one watch. It accepts only what the watch holds, and stops working once the watch
// has stopped, so a caller cannot start an untracked informer or keep reading a cache that no longer updates.
type reader struct {
	watch *watch
}

// ErrWatchStopped is returned by a reader whose watch has stopped. Call Acquire again for a fresh reader.
var ErrWatchStopped = errors.New("the watch has stopped; call Acquire again")

func (rd *reader) check(gvk schema.GroupVersionKind) error {
	select {
	case <-rd.watch.stopped:
		return fmt.Errorf("%s: %w", rd.watch.key, ErrWatchStopped)
	default:
	}
	if gvk != rd.watch.key.GVK {
		return fmt.Errorf("this reader serves %s, not %s", rd.watch.key.GVK, gvk)
	}
	return nil
}

// Get implements client.Reader for an *unstructured.Unstructured of the watched kind.
func (rd *reader) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	u, ok := obj.(*unstructured.Unstructured)
	if !ok {
		return fmt.Errorf("the watch on %s holds unstructured objects; read into *unstructured.Unstructured, not %T", rd.watch.key, obj)
	}
	if err := rd.check(u.GroupVersionKind()); err != nil {
		return err
	}
	return rd.watch.cache.Get(ctx, key, obj, opts...) //nolint:wrapcheck // keep API errors such as NotFound intact
}

// List implements client.Reader for an *unstructured.UnstructuredList of the watched kind.
func (rd *reader) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	u, ok := list.(*unstructured.UnstructuredList)
	if !ok {
		return fmt.Errorf("the watch on %s holds unstructured objects; list into *unstructured.UnstructuredList, not %T", rd.watch.key, list)
	}
	gvk := u.GroupVersionKind()
	gvk.Kind = strings.TrimSuffix(gvk.Kind, "List")
	if err := rd.check(gvk); err != nil {
		return err
	}
	return rd.watch.cache.List(ctx, list, opts...) //nolint:wrapcheck // keep API errors intact
}

// waitForSync waits until w has synced, its watch reported an error, or SyncTimeout passed. A watch that synced
// earlier but reported an error within StaleAfter is failing to reconnect and is reported as such.
func (r *Registry[U]) waitForSync(ctx context.Context, w *watch) error {
	select {
	case <-w.synced:
		if at, err := w.lastError(); err != nil && time.Since(at) < r.opts.StaleAfter {
			return &WatchError{Key: w.key, Err: fmt.Errorf("the watch is failing and its data may be stale: %w", err)}
		}
		return nil
	default:
	}
	timeout := time.NewTimer(r.opts.SyncTimeout)
	defer timeout.Stop()
	poll := time.NewTicker(50 * time.Millisecond)
	defer poll.Stop()
	for {
		select {
		case <-w.synced:
			return nil
		case <-ctx.Done():
			return fmt.Errorf("waiting for the watch on %s: %w", w.key, ctx.Err())
		case <-timeout.C:
			if _, err := w.lastError(); err != nil {
				return &WatchError{Key: w.key, Err: err}
			}
			return &WatchError{Key: w.key, Err: fmt.Errorf("the watch did not sync within %s", r.opts.SyncTimeout)}
		case <-poll.C:
			// An error before the first sync is final for this attempt: the reflector backs off before retrying,
			// so waiting longer only blocks the caller.
			if _, err := w.lastError(); err != nil {
				return &WatchError{Key: w.key, Err: err}
			}
		}
	}
}

// sweep stops watches that have had no users for IdleTimeout.
func (r *Registry[U]) sweep(ctx context.Context) {
	interval := min(r.opts.IdleTimeout/2, 30*time.Second)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			r.stopIdle(ctx, time.Now())
		}
	}
}

func (r *Registry[U]) stopIdle(ctx context.Context, now time.Time) {
	r.stopIdleWatches(ctx, now)

	// Drop the sources whose controller has stopped. The two locks are never held together.
	r.sinksMu.Lock()
	defer r.sinksMu.Unlock()
	r.sinks = slices.DeleteFunc(slices.Clone(r.sinks), func(s *sink[U]) bool { return s.ctx.Err() != nil })
}

func (r *Registry[U]) stopIdleWatches(ctx context.Context, now time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for key, w := range r.watches {
		select {
		case <-w.started:
		default:
			continue // still starting
		}
		if w.refs == 0 && now.Sub(w.idleSince) >= r.opts.IdleTimeout {
			w.cancel()
			delete(r.watches, key)
			log.FromContext(ctx).Info("stopped idle watch", "watch", key.String())
		}
	}
}
