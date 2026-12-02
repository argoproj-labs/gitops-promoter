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

// Package rolluptest exercises resourcewatch with a consumer unlike the one it was built for.
//
// A "rollup" is a ConfigMap that names targets (kind and namespace pairs) anywhere in the cluster; the rollup
// controller counts the labeled objects across them. Compared to a controller that creates one kind in its own
// namespace, a rollup holds many targets per user, in other namespaces, does not own the watched objects (so it
// routes events with Registry.Holders, not owner references), and changes its target set over time.
package rolluptest

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/selection"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/argoproj-labs/gitops-promoter/internal/resourcewatch"
)

const (
	// watchedLabel opts an object into rollups. The registry has one selector, so every rollup shares it.
	watchedLabel = "rollup.example.com/watched"
	// stampAnnotation carries the wall-clock time of a write, to measure how long the controller takes to see it.
	stampAnnotation = "rollup.example.com/stamp"
	targetsKey      = "targets"
)

// kinds are namespaced built-in kinds no controller touches in envtest.
var kinds = []schema.GroupVersionKind{
	{Version: "v1", Kind: "ConfigMap"},
	{Version: "v1", Kind: "Secret"},
	{Version: "v1", Kind: "ServiceAccount"},
	{Group: "coordination.k8s.io", Version: "v1", Kind: "Lease"},
}

// encodeTargets and decodeTargets store a rollup's targets in its ConfigMap as "group/version/Kind@namespace" lines.
func encodeTargets(targets []resourcewatch.Target) string {
	lines := make([]string, 0, len(targets))
	for _, t := range targets {
		lines = append(lines, fmt.Sprintf("%s/%s/%s@%s", t.GVK.Group, t.GVK.Version, t.GVK.Kind, t.Namespace))
	}
	return strings.Join(lines, "\n")
}

func decodeTargets(raw string) []resourcewatch.Target {
	var targets []resourcewatch.Target
	for line := range strings.SplitSeq(raw, "\n") {
		gvk, namespace, ok := strings.Cut(line, "@")
		parts := strings.Split(gvk, "/")
		if !ok || len(parts) != 3 {
			continue
		}
		targets = append(targets, resourcewatch.Target{
			GVK:       schema.GroupVersionKind{Group: parts[0], Version: parts[1], Kind: parts[2]},
			Namespace: namespace,
		})
	}
	return targets
}

// result is what the controller last computed for a rollup.
type result struct {
	// errors are the Acquire or List failures of the last reconcile, by target.
	errors map[resourcewatch.Target]error
	count  int
}

// rollupReconciler is the alternative consumer of resourcewatch.
type rollupReconciler struct {
	client  client.Client
	watches *resourcewatch.Registry[types.NamespacedName]
	// results holds the last result per rollup (types.NamespacedName -> result).
	results sync.Map
	// seen records when a stamp was first observed (string -> time.Time).
	seen       sync.Map
	reconciles atomic.Int64
	// acquireNanos and acquires measure the time spent in Acquire.
	acquireNanos atomic.Int64
	acquires     atomic.Int64
}

func (r *rollupReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	r.reconciles.Add(1)
	rollup := &corev1.ConfigMap{}
	if err := r.client.Get(ctx, req.NamespacedName, rollup); err != nil {
		if k8serrors.IsNotFound(err) {
			r.watches.Release(req.NamespacedName)
			r.results.Delete(req.NamespacedName)
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, fmt.Errorf("failed to get rollup: %w", err)
	}

	targets := decodeTargets(rollup.Data[targetsKey])
	r.watches.Retain(req.NamespacedName, targets...)

	res := result{errors: map[resourcewatch.Target]error{}}
	now := time.Now()
	for _, target := range targets {
		start := time.Now()
		reader, err := r.watches.Acquire(ctx, req.NamespacedName, target)
		r.acquireNanos.Add(int64(time.Since(start)))
		r.acquires.Add(1)
		if err != nil {
			res.errors[target] = err
			continue
		}
		list := &unstructured.UnstructuredList{}
		list.SetGroupVersionKind(target.GVK.GroupVersion().WithKind(target.GVK.Kind + "List"))
		if err := reader.List(ctx, list, client.InNamespace(target.Namespace)); err != nil {
			res.errors[target] = err
			continue
		}
		res.count += len(list.Items)
		for i := range list.Items {
			if stamp := list.Items[i].GetAnnotations()[stampAnnotation]; stamp != "" {
				r.seen.LoadOrStore(stamp, now)
			}
		}
	}
	r.results.Store(req.NamespacedName, res)
	if len(res.errors) > 0 {
		// Watches that cannot sync keep retrying on their own; come back to pick up the ones that recovered.
		return ctrl.Result{RequeueAfter: time.Second}, nil
	}
	return ctrl.Result{}, nil
}

// rig is one rollup controller with its registry and manager.
type rig struct {
	reconciler *rollupReconciler
	watches    *resourcewatch.Registry[types.NamespacedName]
	cancel     context.CancelFunc
	scope      atomic.Pointer[resourcewatch.Scope]
	namespace  string
}

type rigOptions struct {
	// restConfig is the identity and client limits the controller runs with.
	restConfig *rest.Config
	// rollupNamespace is where rollup ConfigMaps live; the manager caches ConfigMaps only there.
	rollupNamespace string
	scope           resourcewatch.Scope
	idleTimeout     time.Duration
	// startQPS paces watch starts; 0 is the registry's default and a negative value removes the limit.
	startQPS    float32
	syncTimeout time.Duration
	workers     int
}

func watchedSelector() (labels.Selector, error) {
	req, err := labels.NewRequirement(watchedLabel, selection.Exists, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to build selector: %w", err)
	}
	return labels.NewSelector().Add(*req), nil
}

func startRig(ctx context.Context, opts rigOptions) (*rig, error) {
	ctx, cancel := context.WithCancel(ctx)
	skipNameValidation := true
	mgr, err := ctrl.NewManager(opts.restConfig, ctrl.Options{
		Scheme: scheme.Scheme,
		Cache: cache.Options{ByObject: map[client.Object]cache.ByObject{
			&corev1.ConfigMap{}: {Namespaces: map[string]cache.Config{opts.rollupNamespace: {}}},
		}},
		Metrics:                metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress: "0",
		Controller:             config.Controller{SkipNameValidation: &skipNameValidation},
	})
	if err != nil {
		cancel()
		return nil, fmt.Errorf("failed to create manager: %w", err)
	}
	selector, err := watchedSelector()
	if err != nil {
		cancel()
		return nil, err
	}
	rg := &rig{cancel: cancel, namespace: opts.rollupNamespace}
	rg.scope.Store(&opts.scope)
	watches, err := resourcewatch.New[types.NamespacedName](ctx, resourcewatch.Options{
		Config:      mgr.GetConfig(),
		HTTPClient:  mgr.GetHTTPClient(),
		Scheme:      mgr.GetScheme(),
		Mapper:      mgr.GetRESTMapper(),
		Selector:    selector,
		IdleTimeout: opts.idleTimeout,
		SyncTimeout: opts.syncTimeout,
		StartQPS:    opts.startQPS,
		ScopeFor: func(context.Context, schema.GroupKind) (resourcewatch.Scope, error) {
			return *rg.scope.Load(), nil
		},
	})
	if err != nil {
		cancel()
		return nil, fmt.Errorf("failed to create registry: %w", err)
	}
	rg.watches = watches
	rg.reconciler = &rollupReconciler{client: mgr.GetClient(), watches: watches}

	// Without owner references, an event is routed to the rollups that hold its kind and namespace.
	toHolders := handler.EnqueueRequestsFromMapFunc(func(_ context.Context, obj client.Object) []reconcile.Request {
		holders := watches.Holders(resourcewatch.Target{
			GVK:       obj.GetObjectKind().GroupVersionKind(),
			Namespace: obj.GetNamespace(),
		})
		requests := make([]reconcile.Request, 0, len(holders))
		for _, holder := range holders {
			requests = append(requests, reconcile.Request{NamespacedName: holder})
		}
		return requests
	})
	if err := ctrl.NewControllerManagedBy(mgr).
		Named("rollup").
		For(&corev1.ConfigMap{}).
		WatchesRawSource(watches.Source(toHolders)).
		WithOptions(controller.Options{MaxConcurrentReconciles: opts.workers}).
		Complete(rg.reconciler); err != nil {
		cancel()
		return nil, fmt.Errorf("failed to create controller: %w", err)
	}
	go func() {
		_ = mgr.Start(ctx)
	}()
	if !mgr.GetCache().WaitForCacheSync(ctx) {
		cancel()
		return nil, errors.New("manager cache did not sync")
	}
	return rg, nil
}

func (rg *rig) setScope(scope resourcewatch.Scope) {
	rg.scope.Store(&scope)
}

// result returns the last result computed for the named rollup.
func (rg *rig) result(name string) (result, bool) {
	v, ok := rg.reconciler.results.Load(types.NamespacedName{Namespace: rg.namespace, Name: name})
	if !ok {
		return result{}, false
	}
	res, ok := v.(result)
	return res, ok
}

// newObject builds a labeled object of gvk that the API server accepts without further fields.
func newObject(gvk schema.GroupVersionKind, namespace, name string, watched bool) *unstructured.Unstructured {
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(gvk)
	obj.SetNamespace(namespace)
	obj.SetName(name)
	if watched {
		obj.SetLabels(map[string]string{watchedLabel: "true"})
	}
	return obj
}

// stamp returns a unique stamp for the current time.
var stampCounter atomic.Int64

func newStamp() string {
	return strconv.FormatInt(time.Now().UnixNano(), 10) + "-" + strconv.FormatInt(stampCounter.Add(1), 10)
}

func stampTime(stamp string) time.Time {
	nanos, _, _ := strings.Cut(stamp, "-")
	n, err := strconv.ParseInt(nanos, 10, 64)
	if err != nil {
		return time.Time{}
	}
	return time.Unix(0, n)
}

// restHTTPClient builds the HTTP client for cfg.
func restHTTPClient(cfg *rest.Config) (*http.Client, error) {
	c, err := rest.HTTPClientFor(cfg)
	if err != nil {
		return nil, fmt.Errorf("failed to build HTTP client: %w", err)
	}
	return c, nil
}
