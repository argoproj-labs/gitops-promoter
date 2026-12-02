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

package resourcewatch_test

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/argoproj-labs/gitops-promoter/internal/resourcewatch"
)

// jobCounter is a controller whose ConfigMaps each ask for the Jobs of their own namespace to be counted.
type jobCounter struct {
	client  client.Client
	watches *resourcewatch.Registry[types.NamespacedName]
}

var jobGVK = schema.GroupVersionKind{Group: "batch", Version: "v1", Kind: "Job"}

func (r *jobCounter) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	request := &corev1.ConfigMap{}
	if err := r.client.Get(ctx, req.NamespacedName, request); err != nil {
		if k8serrors.IsNotFound(err) {
			// The object is gone: drop everything it held. Its watch stops once nothing else needs it.
			r.watches.Release(req.NamespacedName)
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, fmt.Errorf("failed to get the request: %w", err)
	}

	// Declare what this object needs, on every reconcile. Retain drops what an earlier version of it needed.
	target := resourcewatch.Target{GVK: jobGVK, Namespace: req.Namespace}
	r.watches.Retain(req.NamespacedName, target)
	jobs, err := r.watches.Acquire(ctx, req.NamespacedName, target)
	if err != nil {
		if resourcewatch.IsForbidden(err) {
			// The message names this controller's identity and the verb it lacks in the namespace. Report it
			// where the namespace's owner will see it; the watch keeps retrying and recovers once access exists.
			return ctrl.Result{}, fmt.Errorf("no access to Jobs in %s: %w", req.Namespace, err)
		}
		return ctrl.Result{}, fmt.Errorf("failed to watch Jobs in %s: %w", req.Namespace, err)
	}

	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(jobGVK.GroupVersion().WithKind("JobList"))
	if err := jobs.List(ctx, list, client.InNamespace(req.Namespace)); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to list Jobs: %w", err)
	}
	fmt.Printf("%s: %d jobs\n", req.NamespacedName, len(list.Items))
	return ctrl.Result{}, nil
}

// Example wires a Registry into a controller. The controller does not own the Jobs it counts, so it routes their
// events to the objects that hold the Job's namespace.
func Example() {
	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{})
	if err != nil {
		panic(err)
	}
	ctx := ctrl.SetupSignalHandler()

	watches, err := resourcewatch.New[types.NamespacedName](ctx, resourcewatch.Options{
		Config:     mgr.GetConfig(),
		HTTPClient: mgr.GetHTTPClient(),
		Scheme:     mgr.GetScheme(),
		Mapper:     mgr.GetRESTMapper(),
		// Only Jobs that opt in are cached.
		Selector: labels.SelectorFromSet(labels.Set{"example.com/counted": "true"}),
	})
	if err != nil {
		panic(err)
	}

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

	err = ctrl.NewControllerManagedBy(mgr).
		For(&corev1.ConfigMap{}).
		// The count only changes when a Job appears or disappears, so updates are skipped.
		WatchesRawSource(watches.Source(toHolders, predicate.Funcs{
			UpdateFunc: func(event.UpdateEvent) bool { return false },
		})).
		Complete(&jobCounter{client: mgr.GetClient(), watches: watches})
	if err != nil {
		panic(err)
	}
	if err := mgr.Start(ctx); err != nil {
		panic(err)
	}
}
