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
// # Concepts
//
// A Target is a kind in a namespace. A user is whatever the caller says needs a target, identified by any
// comparable key: typically the namespaced name of the object being reconciled. Users that need the same target
// share one watch. A watch that no user holds is stopped after Options.IdleTimeout.
//
// A Target resolves to a watch on that namespace, or to one cluster-wide watch for the kind. Callers always name
// the namespace; the scope only decides how many watches serve them.
//
// # Scope follows access
//
// The registry chooses the scope of a kind from what the controller is allowed to do. If it may list and watch
// the kind in every namespace, the kind gets one cluster-wide watch; otherwise it gets a watch per namespace.
// Granting the controller cluster-wide access is how an administrator opts a kind into the single watch, and
// there is nothing else to configure.
//
// The registry asks the API server (a SelfSubjectAccessReview) once per kind, the first time the kind is
// needed, and keeps the answer for its lifetime. It does not retry: access granted later leaves the kind on
// namespace watches, and access revoked later leaves a cluster-wide watch that cannot reconnect and is reported
// as failing. Restart the controller after changing cluster-wide access to a kind.
//
// Options.ScopeFor overrides the choice per kind, which is mostly useful in tests.
//
// # Setup
//
// Create one Registry per controller and add its event source to the controller. The context bounds the
// lifetime of every watch, so pass the manager's:
//
//	selector := labels.SelectorFromSet(labels.Set{"example.com/managed-by": "my-controller"})
//	watches, err := resourcewatch.New[types.NamespacedName](ctx, resourcewatch.Options{
//		Config:     mgr.GetConfig(),
//		HTTPClient: mgr.GetHTTPClient(),
//		Scheme:     mgr.GetScheme(),
//		Mapper:     mgr.GetRESTMapper(),
//		Selector:   selector,
//	})
//
//	toRequest := func(user types.NamespacedName) reconcile.Request {
//		return reconcile.Request{NamespacedName: user}
//	}
//	err = ctrl.NewControllerManagedBy(mgr).
//		For(&myv1.Thing{}).
//		WatchesRawSource(watches.Source(toRequest)).
//		Complete(reconciler)
//
// Options.Selector is required and applies to every watch. Use a label the controller stamps on the objects it
// creates, or one that opts objects in.
//
// # Reconciling
//
// Declare what the object needs on every reconcile. Acquire starts the watch if it is not running, waits for it
// to sync, and returns a reader; for a target the user already holds it costs well under a microsecond.
//
//	target := resourcewatch.Target{GVK: gvk, Namespace: thing.Namespace}
//	watches.Retain(req.NamespacedName, target) // drop targets from an earlier spec
//	reader, err := watches.Acquire(ctx, req.NamespacedName, target)
//	if err != nil {
//		return ctrl.Result{}, err // report it on the object; the retry picks up a fix
//	}
//	list := &unstructured.UnstructuredList{}
//	list.SetGroupVersionKind(gvk.GroupVersion().WithKind(gvk.Kind + "List"))
//	err = reader.List(ctx, list, client.InNamespace(thing.Namespace))
//
// Targets accumulate, so a user that needs several calls Acquire for each and passes them all to Retain. When
// the object is deleted, including when a reconcile finds it already gone, call Release.
//
// The package example is a complete controller built this way.
//
// The reader serves only *unstructured.Unstructured and *unstructured.UnstructuredList of the acquired kind. Do
// not keep it between reconciles: once its watch stops it returns ErrWatchStopped.
//
// # Errors
//
// Acquire returns a *WatchError when the watch cannot be trusted, and never blocks longer than
// Options.SyncTimeout:
//
//   - The API server refused the list, typically for missing RBAC. This is reported within a fraction of a
//     second; IsForbidden tells it apart, and the message names the controller's identity and the verb.
//   - The watch did not sync within Options.SyncTimeout.
//   - The watch synced earlier and is now failing to reconnect, so its data may be stale.
//
// The user keeps its hold and the watch keeps retrying with client-go's backoff, so a later Acquire succeeds
// once the cause is fixed, with no restart: usually within seconds, at most after about a minute. A failing
// watch does not affect the others.
//
// # Events
//
// When a watch sees an object created, updated, or deleted, the registry enqueues the users that hold the
// object's kind and namespace: Source turns each of them into a reconcile request with the function it was
// given. The controller does not map objects to users itself.
//
// A user says which events it wants when it acquires the target. That is the moment the kind is known, and
// different users of the same watch can want different things:
//
//	mine := predicate.NewPredicateFuncs(func(obj client.Object) bool {
//		owner := metav1.GetControllerOf(obj)
//		return owner != nil && owner.UID == thing.UID
//	})
//	reader, err := watches.Acquire(ctx, req.NamespacedName, target, resourcewatch.WithPredicate(mine))
//
// The predicate sees what a controller-runtime watch on the kind delivers: create events (IsInInitialList set
// for objects found by the first list), update events with the object before and after, and delete events. So
// it can also narrow to the changes that matter, for example an update that changed status:
//
//	statusChanged := predicate.Funcs{UpdateFunc: func(e event.UpdateEvent) bool {
//		before, after := e.ObjectOld.(*unstructured.Unstructured), e.ObjectNew.(*unstructured.Unstructured)
//		return !equality.Semantic.DeepEqual(before.Object["status"], after.Object["status"])
//	}}
//	watches.Acquire(ctx, req.NamespacedName, target, resourcewatch.WithPredicate(predicate.And(mine, statusChanged)))
//
// The predicate belongs to that user's hold on that target and is replaced by every Acquire, so a user whose
// interest changes passes the new one on its next reconcile. Without one, the user is enqueued for every event
// of the target: right for a controller that aggregates over everything in a namespace, wasteful for one that
// shares the namespace's watch with other users and cares only about its own objects.
//
// Source also takes predicates. Those apply to every event before any user is asked, whatever the kind, so they
// suit filters that depend on neither.
//
// Predicates run on the watch's goroutine and share the objects with the cache: keep them quick and do not
// modify the objects. Every started Source receives every event; events observed while none is started are
// discarded.
//
// # Reading your own writes
//
// The reader trails the controller's writes. After creating an object, a Get may briefly return NotFound, so
// confirm a miss with a direct read from the API server before acting on it.
//
// Do not write the watched kinds through a manager client that has read-your-writes consistency enabled
// (client.CacheOptions.EnableReadYourWritesConsistency): it starts a cluster-wide informer for the kind on the
// first write and blocks until it syncs. Use an uncached client for those writes.
//
// # Cost and scale
//
// Measured with controller-runtime 0.25, each namespace watch costs about 14 goroutines and 150 KiB of memory
// (heap and goroutine stacks), a third of it response decompression state; see Options.HTTPClient for turning
// that off. That is fine for hundreds of watches and adds up to over a gigabyte at ten thousand. For a kind used
// in very many namespaces, grant the controller cluster-wide list and watch on it: one watch then serves every
// namespace.
//
// New watches are started at Options.StartQPS (20 per second by default), because every watch has its own
// client-side rate limiter and a controller that needs hundreds at once would otherwise send their requests in
// one burst.
//
// # Observability
//
// Stats returns each running watch with its state (syncing, synced, or failing) and the number of holds on it.
// Export it as a metric: a failing watch is otherwise visible only in logs and in the errors Acquire returns.
package resourcewatch
