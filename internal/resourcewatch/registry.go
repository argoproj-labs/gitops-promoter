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

// Package resourcewatch runs watches on arbitrary resource kinds only where and while something needs them.
//
// A controller that works with kinds it does not know at build time, in namespaces it does not know at start,
// usually ends up with one cluster-wide informer per kind. That needs cluster-wide list and watch RBAC and caches
// every object of the kind. A Registry instead starts a watch for a kind in a namespace when a user first
// declares it needs one, and stops it when no user does. The controller then needs list and watch only in the
// namespaces that granted it, and a label selector keeps each cache to the objects the controller cares about.
//
// A user is whatever the caller says needs the watch, identified by any comparable key: typically the object
// being reconciled.
package resourcewatch

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sync"
	"time"

	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/rest"
	toolscache "k8s.io/client-go/tools/cache"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/source"
)

// Scope is how widely a kind is watched.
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
	defaultSyncTimeout = 10 * time.Second
	defaultIdleTimeout = 5 * time.Minute
	// defaultStaleAfter is twice client-go's maximum reflector backoff (30s): a watch that is still failing
	// reports an error at least that often.
	defaultStaleAfter = time.Minute
	defaultBufferSize = 1024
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

// ScopeFunc returns the scope for a kind. It is called on every Acquire, so a configuration change applies to
// the next acquisition without a restart.
type ScopeFunc func(ctx context.Context, gk schema.GroupKind) (Scope, error)

// Options configures a Registry.
type Options struct {
	// Config and HTTPClient connect the watches to the API server.
	Config     *rest.Config
	HTTPClient *http.Client
	Scheme     *runtime.Scheme
	Mapper     meta.RESTMapper
	// Selector limits every watch to matching objects, for example the label the controller stamps on objects it
	// creates. Required: an empty selector would cache every object of the kind.
	Selector labels.Selector
	// ScopeFor returns the scope for a kind. Nil means ScopeNamespace for every kind.
	ScopeFor ScopeFunc
	// SyncTimeout bounds how long Acquire waits for a new watch to sync. Default 10s.
	SyncTimeout time.Duration
	// IdleTimeout is how long a watch nothing uses keeps running before it is stopped, so a user that is
	// recreated or briefly stops needing a kind does not restart it. Default 5m.
	IdleTimeout time.Duration
	// StaleAfter is how long after its last error a synced watch is still reported as failing. A watch that
	// lost access (for example a deleted RoleBinding) keeps serving its last data, so Acquire returns a
	// WatchError rather than a reader that silently never changes. Default 1m.
	StaleAfter time.Duration
	// BufferSize is the size of the event channel. Default 1024.
	BufferSize int
}

// Registry starts watches on demand and stops them once no user has needed them for IdleTimeout. U is the type
// that identifies a user. A user may hold any number of targets.
type Registry[U comparable] struct {
	// baseCtx bounds every watch. A watch outlives the Acquire call that starts it, so it cannot use the
	// caller's context.
	baseCtx context.Context //nolint:containedctx // see above
	events  chan event.GenericEvent
	watches map[Key]*watch
	// holds records, per user, the watch each of its targets currently resolves to.
	holds map[U]map[Target]Key
	opts  Options
	mu    sync.Mutex
}

type watch struct {
	cache    cache.Cache
	informer cache.Informer
	lastErr  error
	cancel   context.CancelFunc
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
	if opts.BufferSize <= 0 {
		opts.BufferSize = defaultBufferSize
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
		events:  make(chan event.GenericEvent, opts.BufferSize),
		watches: map[Key]*watch{},
		holds:   map[U]map[Target]Key{},
	}
	go r.sweep(ctx)
	return r, nil
}

// Source returns a controller source that emits a generic event for every add, update, and delete the watches
// observe, mapped to requests by h.
func (r *Registry[U]) Source(h handler.EventHandler) source.Source {
	return source.Channel(r.events, h)
}

// Acquire records that user needs target, starts its watch if it is not running, and waits up to SyncTimeout for
// it to sync. It returns a reader backed by the watch. Targets accumulate: a user keeps every target it acquired
// until Retain or Release drops it. Acquiring a target the user already holds is cheap, so call it on every
// reconcile.
//
// When the watch cannot sync it returns a *WatchError. The user still holds the target and the watch keeps
// retrying, so a later Acquire succeeds once the cause (typically missing RBAC) is fixed.
func (r *Registry[U]) Acquire(ctx context.Context, user U, target Target) (client.Reader, error) {
	scope := ScopeNamespace
	if r.opts.ScopeFor != nil {
		var err error
		if scope, err = r.opts.ScopeFor(ctx, target.GVK.GroupKind()); err != nil {
			return nil, fmt.Errorf("failed to resolve the watch scope of %s: %w", target.GVK.GroupKind(), err)
		}
	}
	key := Key(target)
	if scope == ScopeCluster {
		key.Namespace = ""
	}

	w, err := r.hold(ctx, user, target, key)
	if err != nil {
		return nil, err
	}
	if err := r.waitForSync(ctx, w); err != nil {
		return nil, err
	}
	return w.cache, nil
}

// Retain declares that targets are everything user still needs: every other target the user holds is dropped. It
// does not acquire anything. Call it before or after Acquire when the set of kinds a user needs can change.
func (r *Registry[U]) Retain(user U, targets ...Target) {
	r.mu.Lock()
	defer r.mu.Unlock()
	held := r.holds[user]
	for target, key := range held {
		if !slices.Contains(targets, target) {
			delete(held, target)
			r.unref(key)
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

// hold records that user's target resolves to key, starting the watch if needed. A target that resolved to
// another key before (its kind's scope changed) moves to the new one.
func (r *Registry[U]) hold(ctx context.Context, user U, target Target, key Key) (*watch, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	w, ok := r.watches[key]
	if !ok {
		var err error
		if w, err = r.start(ctx, key); err != nil {
			return nil, err
		}
		r.watches[key] = w
	}
	held := r.holds[user]
	if held == nil {
		held = map[Target]Key{}
		r.holds[user] = held
	}
	if prev, ok := held[target]; !ok || prev != key {
		if ok {
			r.unref(prev)
		}
		held[target] = key
		w.refs++
	}
	return w, nil
}

// unref drops one reference to key. Callers hold r.mu.
func (r *Registry[U]) unref(key Key) {
	w, ok := r.watches[key]
	if !ok {
		return
	}
	w.refs--
	if w.refs <= 0 {
		w.refs = 0
		w.idleSince = time.Now()
	}
}

// start creates and starts the watch for key. Callers hold r.mu. It does not wait for the sync. The watch runs
// on the registry's context, not ctx: it outlives the call that starts it.
//
//nolint:contextcheck // see above
func (r *Registry[U]) start(ctx context.Context, key Key) (*watch, error) {
	logger := log.FromContext(ctx).WithValues("watch", key.String())
	w := &watch{key: key, synced: make(chan struct{})}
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
		return nil, fmt.Errorf("failed to create the watch for %s: %w", key, err)
	}
	wctx, cancel := context.WithCancel(r.baseCtx)
	w.cache = c
	w.cancel = cancel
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
		return nil, fmt.Errorf("failed to start the watch for %s: %w", key, err)
	}
	w.informer = informer
	if _, err := informer.AddEventHandler(toolscache.ResourceEventHandlerFuncs{
		AddFunc:    func(obj any) { r.emit(wctx, obj) },
		UpdateFunc: func(_, obj any) { r.emit(wctx, obj) },
		DeleteFunc: func(obj any) { r.emit(wctx, obj) },
	}); err != nil {
		cancel()
		return nil, fmt.Errorf("failed to register the event handler for %s: %w", key, err)
	}
	go func() {
		if toolscache.WaitForCacheSync(wctx.Done(), informer.HasSynced) {
			w.setErr(nil)
			close(w.synced)
		}
	}()
	logger.Info("started watch")
	return w, nil
}

func (r *Registry[U]) emit(ctx context.Context, obj any) {
	if tombstone, ok := obj.(toolscache.DeletedFinalStateUnknown); ok {
		obj = tombstone.Obj
	}
	o, ok := obj.(client.Object)
	if !ok {
		return
	}
	select {
	case r.events <- event.GenericEvent{Object: o}:
	case <-ctx.Done():
	}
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
	r.mu.Lock()
	defer r.mu.Unlock()
	for key, w := range r.watches {
		if w.refs == 0 && now.Sub(w.idleSince) >= r.opts.IdleTimeout {
			w.cancel()
			delete(r.watches, key)
			log.FromContext(ctx).Info("stopped idle watch", "watch", key.String())
		}
	}
}
