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
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/selection"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/util/workqueue"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/argoproj-labs/gitops-promoter/internal/resourcewatch"
)

const ownedLabel = "test.promoter.argoproj.io/owned"

var configMapGVK = schema.GroupVersionKind{Version: "v1", Kind: "ConfigMap"}

var nsCounter atomic.Int32

func newNamespace() string {
	name := fmt.Sprintf("rw-%d", nsCounter.Add(1))
	Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}})).To(Succeed())
	return name
}

func createConfigMap(namespace, name string, owned bool) {
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name}}
	if owned {
		cm.Labels = map[string]string{ownedLabel: "true"}
	}
	Expect(k8sClient.Create(ctx, cm)).To(Succeed())
}

func ownedSelector() labels.Selector {
	req, err := labels.NewRequirement(ownedLabel, selection.Exists, nil)
	Expect(err).NotTo(HaveOccurred())
	return labels.NewSelector().Add(*req)
}

type registryHarness struct {
	registry *resourcewatch.Registry[string]
	queue    workqueue.TypedRateLimitingInterface[reconcile.Request]
}

// newBareRegistry builds a Registry that connects as restCfg, with no event source started.
func newBareRegistry(restCfg *rest.Config, scopeFor resourcewatch.ScopeFunc, idle time.Duration) (*resourcewatch.Registry[string], context.Context) {
	rctx, rcancel := context.WithCancel(ctx)
	DeferCleanup(rcancel)
	httpClient, err := rest.HTTPClientFor(restCfg)
	Expect(err).NotTo(HaveOccurred())
	mapper, err := apiutil.NewDynamicRESTMapper(restCfg, httpClient)
	Expect(err).NotTo(HaveOccurred())
	registry, err := resourcewatch.New[string](rctx, resourcewatch.Options{
		Config:      restCfg,
		HTTPClient:  httpClient,
		Scheme:      scheme.Scheme,
		Mapper:      mapper,
		Selector:    ownedSelector(),
		ScopeFor:    scopeFor,
		SyncTimeout: 5 * time.Second,
		IdleTimeout: idle,
	})
	Expect(err).NotTo(HaveOccurred())
	return registry, rctx
}

// startSource starts an event source on registry and returns the work queue it feeds. A request's name is the
// user it was enqueued for.
func startSource(rctx context.Context, registry *resourcewatch.Registry[string]) workqueue.TypedRateLimitingInterface[reconcile.Request] {
	queue := workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[reconcile.Request]())
	src := registry.Source(func(user string) reconcile.Request {
		return reconcile.Request{NamespacedName: types.NamespacedName{Name: user}}
	})
	Expect(src.Start(rctx, queue)).To(Succeed())
	DeferCleanup(queue.ShutDown)
	return queue
}

// newRegistry builds a Registry that connects as restCfg and has one event source.
func newRegistry(restCfg *rest.Config, scopeFor resourcewatch.ScopeFunc, idle time.Duration) *registryHarness {
	registry, rctx := newBareRegistry(restCfg, scopeFor, idle)
	return &registryHarness{registry: registry, queue: startSource(rctx, registry)}
}

// drain returns the users enqueued so far.
func drain(queue workqueue.TypedRateLimitingInterface[reconcile.Request]) []string {
	var out []string
	for queue.Len() > 0 {
		item, _ := queue.Get()
		out = append(out, item.Name)
		queue.Done(item)
		queue.Forget(item)
	}
	return out
}

// enqueued returns a function that reports every distinct user enqueued since enqueued was called.
func enqueued(queue workqueue.TypedRateLimitingInterface[reconcile.Request]) func() []string {
	var seen []string
	return func() []string {
		for _, user := range drain(queue) {
			if !slices.Contains(seen, user) {
				seen = append(seen, user)
			}
		}
		return slices.Clone(seen)
	}
}

// drained returns the users enqueued so far.
func (h *registryHarness) drained() []string {
	return drain(h.queue)
}

func newConfigMap() *unstructured.Unstructured {
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(configMapGVK)
	return obj
}

func newConfigMapList() *unstructured.UnstructuredList {
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(configMapGVK.GroupVersion().WithKind("ConfigMapList"))
	return list
}

func listNames(reader client.Reader, namespace string) []string {
	list := newConfigMapList()
	ExpectWithOffset(1, reader.List(ctx, list, client.InNamespace(namespace))).To(Succeed())
	names := make([]string, 0, len(list.Items))
	for _, item := range list.Items {
		names = append(names, item.GetName())
	}
	return names
}

// namespaced forces one watch per namespace. The suite's own identity is a cluster administrator, for which the
// registry would otherwise choose cluster-wide watches.
func namespaced(context.Context, schema.GroupKind) (resourcewatch.Scope, error) {
	return resourcewatch.ScopeNamespace, nil
}

// user identifies a user of the registry. Any comparable type works; these specs use strings.
func user(namespace, name string) string {
	return namespace + "/" + name
}

func target(namespace string) resourcewatch.Target {
	return resourcewatch.Target{GVK: configMapGVK, Namespace: namespace}
}

// ownedKey is the key of the labeled ConfigMap the specs create as "owned".
func ownedKey(namespace string) types.NamespacedName {
	return types.NamespacedName{Namespace: namespace, Name: "owned"}
}

var _ = Describe("Registry", func() {
	It("watches only the requested namespace and only labeled objects", func() {
		nsA, nsB := newNamespace(), newNamespace()
		createConfigMap(nsA, "owned-a", true)
		createConfigMap(nsA, "foreign-a", false)
		createConfigMap(nsB, "owned-b", true)

		h := newRegistry(cfg, namespaced, time.Minute)
		reader, err := h.registry.Acquire(ctx, user(nsA, "g1"), target(nsA))
		Expect(err).NotTo(HaveOccurred())

		Expect(listNames(reader, nsA)).To(ConsistOf("owned-a"))
		// A list object reused across calls must not accumulate items (controller-runtime #3194).
		reused := &unstructured.UnstructuredList{}
		reused.SetGroupVersionKind(configMapGVK.GroupVersion().WithKind("ConfigMapList"))
		for range 3 {
			Expect(reader.List(ctx, reused, client.InNamespace(nsA))).To(Succeed())
			Expect(reused.Items).To(HaveLen(1))
		}
		Expect(h.registry.Active()).To(ConsistOf(resourcewatch.Key{GVK: configMapGVK, Namespace: nsA}))

		// Events follow the same filter: the user is enqueued for a labeled object in nsA...
		createConfigMap(nsA, "owned-a2", true)
		Eventually(func(g Gomega) {
			g.Expect(listNames(reader, nsA)).To(ConsistOf("owned-a", "owned-a2"))
		}).Should(Succeed())
		Eventually(enqueued(h.queue)).Should(ConsistOf(user(nsA, "g1")))
		// ...and not for an unlabeled one or one in another namespace.
		createConfigMap(nsA, "foreign-a2", false)
		createConfigMap(nsB, "owned-b2", true)
		Consistently(h.drained, "500ms").Should(BeEmpty())
	})

	It("shares a watch between users and stops it once idle", func() {
		ns := newNamespace()
		h := newRegistry(cfg, namespaced, 300*time.Millisecond)
		key := resourcewatch.Key{GVK: configMapGVK, Namespace: ns}

		_, err := h.registry.Acquire(ctx, user(ns, "g1"), target(ns))
		Expect(err).NotTo(HaveOccurred())
		_, err = h.registry.Acquire(ctx, user(ns, "g2"), target(ns))
		Expect(err).NotTo(HaveOccurred())
		// Re-acquiring is idempotent.
		_, err = h.registry.Acquire(ctx, user(ns, "g1"), target(ns))
		Expect(err).NotTo(HaveOccurred())
		Expect(h.registry.Active()).To(Equal([]resourcewatch.Key{key}))

		h.registry.Release(user(ns, "g1"))
		Consistently(h.registry.Active, "700ms").Should(Equal([]resourcewatch.Key{key}), "g2 still holds the watch")

		h.registry.Release(user(ns, "g2"))
		Eventually(h.registry.Active, "5s").Should(BeEmpty())
	})

	It("lets a user hold several targets and drop the ones it no longer needs", func() {
		nsA, nsB, nsC := newNamespace(), newNamespace(), newNamespace()
		h := newRegistry(cfg, namespaced, 200*time.Millisecond)
		key := func(ns string) resourcewatch.Key { return resourcewatch.Key{GVK: configMapGVK, Namespace: ns} }
		for _, ns := range []string{nsA, nsB, nsC} {
			_, err := h.registry.Acquire(ctx, "u", target(ns))
			Expect(err).NotTo(HaveOccurred())
		}
		Consistently(h.registry.Active, "600ms").Should(ConsistOf(key(nsA), key(nsB), key(nsC)), "targets accumulate")

		h.registry.Retain("u", target(nsA), target(nsC))
		Eventually(h.registry.Active, "5s").Should(ConsistOf(key(nsA), key(nsC)))

		h.registry.Release("u")
		Eventually(h.registry.Active, "5s").Should(BeEmpty())
	})

	It("starts one watch when many users acquire the same target at once", func() {
		ns := newNamespace()
		createConfigMap(ns, "owned", true)
		h := newRegistry(cfg, namespaced, time.Minute)

		const users = 20
		errs := make(chan error, users)
		for i := range users {
			go func() {
				reader, err := h.registry.Acquire(ctx, user(ns, strconv.Itoa(i)), target(ns))
				if err == nil {
					err = reader.Get(ctx, ownedKey(ns), newConfigMap())
				}
				errs <- err
			}()
		}
		for range users {
			Expect(<-errs).NotTo(HaveOccurred())
		}
		Expect(h.registry.Stats()).To(ConsistOf(resourcewatch.Stat{
			Key: resourcewatch.Key{GVK: configMapGVK, Namespace: ns}, State: resourcewatch.StateSynced, Holds: users,
		}))
	})

	It("serves only unstructured reads of the watched kind, and refuses reads once the watch has stopped", func() {
		ns := newNamespace()
		createConfigMap(ns, "owned", true)
		h := newRegistry(cfg, namespaced, 200*time.Millisecond)
		reader, err := h.registry.Acquire(ctx, "u", target(ns))
		Expect(err).NotTo(HaveOccurred())
		Expect(reader.Get(ctx, ownedKey(ns), newConfigMap())).To(Succeed())

		// A typed read would start a second informer the registry does not track.
		Expect(reader.Get(ctx, ownedKey(ns), &corev1.ConfigMap{})).To(MatchError(ContainSubstring("holds unstructured objects")))
		Expect(reader.List(ctx, &corev1.ConfigMapList{})).To(MatchError(ContainSubstring("holds unstructured objects")))
		secret := &unstructured.Unstructured{}
		secret.SetGroupVersionKind(schema.GroupVersionKind{Version: "v1", Kind: "Secret"})
		Expect(reader.Get(ctx, ownedKey(ns), secret)).To(MatchError(ContainSubstring("this reader serves")))
		Expect(h.registry.Active()).To(HaveLen(1))

		h.registry.Release("u")
		Eventually(h.registry.Active, "5s").Should(BeEmpty())
		Expect(reader.Get(ctx, ownedKey(ns), newConfigMap())).To(MatchError(resourcewatch.ErrWatchStopped))
		Expect(reader.List(ctx, newConfigMapList())).To(MatchError(resourcewatch.ErrWatchStopped))
	})

	It("delivers every event to every source, and does not stall when there is none", func() {
		ns := newNamespace()
		registry, rctx := newBareRegistry(cfg, namespaced, time.Minute)

		// No source yet: more events than any buffer would hold must not block the watch.
		reader, err := registry.Acquire(ctx, "u", target(ns))
		Expect(err).NotTo(HaveOccurred())
		const before = 1500
		for i := range before {
			createConfigMap(ns, fmt.Sprintf("early-%d", i), true)
		}
		Eventually(func() int { return len(listNames(reader, ns)) }, "60s").Should(Equal(before))

		first, second := startSource(rctx, registry), startSource(rctx, registry)
		createConfigMap(ns, "late", true)
		for _, queue := range []workqueue.TypedRateLimitingInterface[reconcile.Request]{first, second} {
			Eventually(enqueued(queue), "10s").Should(ConsistOf("u"))
		}
	})

	It("enqueues the users that hold an object's kind and namespace", func() {
		nsA, nsB := newNamespace(), newNamespace()
		h := newRegistry(cfg, namespaced, time.Minute)
		for _, hold := range []struct{ user, ns string }{{"a", nsA}, {"b", nsA}, {"b", nsB}} {
			_, err := h.registry.Acquire(ctx, hold.user, target(hold.ns))
			Expect(err).NotTo(HaveOccurred())
		}
		createConfigMap(nsB, "one", true)
		Eventually(enqueued(h.queue)).Should(ConsistOf("b"))
		Consistently(h.drained, "300ms").Should(BeEmpty())

		createConfigMap(nsA, "one", true)
		Eventually(enqueued(h.queue)).Should(ConsistOf("a", "b"))

		// A user that dropped a target is no longer enqueued for it.
		h.registry.Retain("b", target(nsB))
		createConfigMap(nsA, "two", true)
		Eventually(enqueued(h.queue)).Should(ConsistOf("a"))
		Consistently(h.drained, "300ms").Should(BeEmpty())
	})

	It("asks each user's predicate, with the event type and the object before and after", func() {
		ns := newNamespace()
		createConfigMap(ns, "existing", true)
		h := newRegistry(cfg, namespaced, time.Minute)

		var (
			mu     sync.Mutex
			events []string
		)
		record := func(format string, args ...any) {
			mu.Lock()
			defer mu.Unlock()
			events = append(events, fmt.Sprintf(format, args...))
		}
		recorded := func() []string {
			mu.Lock()
			defer mu.Unlock()
			return slices.Clone(events)
		}
		data := func(obj client.Object) string {
			u, ok := obj.(*unstructured.Unstructured)
			Expect(ok).To(BeTrue())
			value, _, _ := unstructured.NestedString(u.Object, "data", "value")
			return value
		}
		// "picky" wants only updates that change the data; it records everything it is asked about.
		picky := predicate.Funcs{
			CreateFunc: func(e event.CreateEvent) bool {
				record("create %s initial=%t", e.Object.GetName(), e.IsInInitialList)
				return false
			},
			UpdateFunc: func(e event.UpdateEvent) bool {
				changed := data(e.ObjectOld) != data(e.ObjectNew)
				if changed {
					record("update %s %q->%q", e.ObjectNew.GetName(), data(e.ObjectOld), data(e.ObjectNew))
				}
				return changed
			},
			DeleteFunc: func(e event.DeleteEvent) bool {
				record("delete %s", e.Object.GetName())
				return false
			},
		}
		_, err := h.registry.Acquire(ctx, "picky", target(ns), resourcewatch.WithPredicate(picky))
		Expect(err).NotTo(HaveOccurred())
		_, err = h.registry.Acquire(ctx, "everything", target(ns))
		Expect(err).NotTo(HaveOccurred())

		createConfigMap(ns, "added", true)
		Eventually(recorded).Should(ConsistOf("create existing initial=true", "create added initial=false"))
		Eventually(enqueued(h.queue)).Should(ConsistOf("everything"), "picky declined the creates")
		Consistently(h.drained, "300ms").Should(BeEmpty())

		cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "added"}}
		patch := func(body string) {
			Expect(k8sClient.Patch(ctx, cm, client.RawPatch(types.MergePatchType, []byte(body)))).To(Succeed())
		}
		patch(`{"metadata":{"annotations":{"note":"not data"}}}`)
		Eventually(enqueued(h.queue)).Should(ConsistOf("everything"))
		Consistently(h.drained, "300ms").Should(BeEmpty(), "picky declined an update that left the data alone")

		patch(`{"data":{"value":"one"}}`)
		Eventually(enqueued(h.queue)).Should(ConsistOf("everything", "picky"))
		patch(`{"data":{"value":"two"}}`)
		Expect(k8sClient.Delete(ctx, cm)).To(Succeed())
		Eventually(recorded).Should(Equal([]string{
			"create existing initial=true", "create added initial=false",
			`update added ""->"one"`, `update added "one"->"two"`,
			"delete added",
		}))

		// The predicate belongs to the hold and is replaced by the next Acquire: without one, picky wants it all.
		Eventually(h.drained).Should(BeEmpty())
		_, err = h.registry.Acquire(ctx, "picky", target(ns))
		Expect(err).NotTo(HaveOccurred())
		createConfigMap(ns, "later", true)
		Eventually(enqueued(h.queue)).Should(ConsistOf("everything", "picky"))
	})

	It("applies a source's predicates to every event before any user is asked", func() {
		ns := newNamespace()
		registry, rctx := newBareRegistry(cfg, namespaced, time.Minute)
		queue := workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[reconcile.Request]())
		DeferCleanup(queue.ShutDown)
		noUpdates := predicate.Funcs{UpdateFunc: func(event.UpdateEvent) bool { return false }}
		src := registry.Source(func(user string) reconcile.Request {
			return reconcile.Request{NamespacedName: types.NamespacedName{Name: user}}
		}, noUpdates)
		Expect(src.Start(rctx, queue)).To(Succeed())

		_, err := registry.Acquire(ctx, "u", target(ns))
		Expect(err).NotTo(HaveOccurred())
		createConfigMap(ns, "cm", true)
		Eventually(enqueued(queue)).Should(ConsistOf("u"))
		cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "cm"}}
		Expect(k8sClient.Patch(ctx, cm, client.RawPatch(types.MergePatchType, []byte(`{"data":{"value":"one"}}`)))).To(Succeed())
		Consistently(func() []string { return drain(queue) }, "400ms").Should(BeEmpty())
	})

	It("lets a predicate call back into the registry while idle watches are being stopped", func() {
		// A predicate runs on the watch's goroutine. If the registry held a lock while calling it, a predicate
		// that takes the registry lock (Stats here) would deadlock with the idle sweep.
		nsBusy, nsIdle := newNamespace(), newNamespace()
		registry, rctx := newBareRegistry(cfg, namespaced, 20*time.Millisecond)
		queue := startSource(rctx, registry)
		callsBack := predicate.NewPredicateFuncs(func(client.Object) bool {
			// A predicate that takes a moment makes it near certain that a sweep starts while one is running.
			time.Sleep(time.Millisecond)
			_ = registry.Stats()
			return true
		})

		_, err := registry.Acquire(ctx, "busy", target(nsBusy), resourcewatch.WithPredicate(callsBack))
		Expect(err).NotTo(HaveOccurred())
		for i := range 300 {
			createConfigMap(nsBusy, "cm-"+strconv.Itoa(i), true)
			if i%10 == 0 {
				// Keep the sweep busy: acquire and release a watch that goes idle right away.
				_, err := registry.Acquire(ctx, "idle", target(nsIdle))
				Expect(err).NotTo(HaveOccurred())
				registry.Release("idle")
			}
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			_ = registry.Stats()
		}()
		Eventually(done, "5s").Should(BeClosed(), "the registry lock is stuck")
		Eventually(enqueued(queue), "5s").Should(ContainElement("busy"))
	})

	It("uses one cluster-wide watch for an identity with cluster-wide access", func() {
		nsA, nsB := newNamespace(), newNamespace()
		createConfigMap(nsA, "owned-a", true)
		createConfigMap(nsB, "owned-b", true)
		h := newRegistry(cfg, nil, time.Minute)
		readerA, err := h.registry.Acquire(ctx, "a", target(nsA))
		Expect(err).NotTo(HaveOccurred())
		_, err = h.registry.Acquire(ctx, "b", target(nsB))
		Expect(err).NotTo(HaveOccurred())
		Expect(h.registry.Active()).To(Equal([]resourcewatch.Key{{GVK: configMapGVK}}))
		Expect(listNames(readerA, nsB)).To(ConsistOf("owned-b"))
	})

	It("follows a scope override, and applies a changed override on the next acquire", func() {
		nsA, nsB := newNamespace(), newNamespace()
		createConfigMap(nsA, "owned-a", true)
		createConfigMap(nsB, "owned-b", true)

		var scope atomic.Pointer[resourcewatch.Scope]
		setScope := func(s resourcewatch.Scope) { scope.Store(&s) }
		setScope(resourcewatch.ScopeCluster)
		h := newRegistry(cfg, func(context.Context, schema.GroupKind) (resourcewatch.Scope, error) {
			return *scope.Load(), nil
		}, 200*time.Millisecond)

		readerA, err := h.registry.Acquire(ctx, user(nsA, "g"), target(nsA))
		Expect(err).NotTo(HaveOccurred())
		_, err = h.registry.Acquire(ctx, user(nsB, "g"), target(nsB))
		Expect(err).NotTo(HaveOccurred())
		Expect(h.registry.Active()).To(Equal([]resourcewatch.Key{{GVK: configMapGVK}}))
		Expect(listNames(readerA, nsB)).To(ConsistOf("owned-b"), "a cluster-wide watch serves every namespace")

		setScope(resourcewatch.ScopeNamespace)
		_, err = h.registry.Acquire(ctx, user(nsA, "g"), target(nsA))
		Expect(err).NotTo(HaveOccurred())
		_, err = h.registry.Acquire(ctx, user(nsB, "g"), target(nsB))
		Expect(err).NotTo(HaveOccurred())
		Eventually(h.registry.Active, "5s").Should(ConsistOf(
			resourcewatch.Key{GVK: configMapGVK, Namespace: nsA},
			resourcewatch.Key{GVK: configMapGVK, Namespace: nsB},
		))
	})

	Context("with an identity that has only namespace RBAC", func() {
		var (
			restricted *rest.Config
			userName   string
		)
		BeforeEach(func() {
			userName = fmt.Sprintf("promoter-%d", nsCounter.Add(1))
			user, err := testEnv.AddUser(envtest.User{Name: userName}, nil)
			Expect(err).NotTo(HaveOccurred())
			restricted = user.Config()
		})

		grant := func(namespace string) {
			Expect(k8sClient.Create(ctx, &rbacv1.Role{
				ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "promoter-configmaps"},
				Rules: []rbacv1.PolicyRule{{
					APIGroups: []string{""}, Resources: []string{"configmaps"},
					Verbs: []string{"get", "list", "watch", "create", "patch", "delete"},
				}},
			})).To(Succeed())
			Expect(k8sClient.Create(ctx, &rbacv1.RoleBinding{
				ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "promoter-configmaps"},
				RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: "promoter-configmaps"},
				Subjects:   []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: userName}},
			})).To(Succeed())
		}

		It("reports forbidden promptly, then works once the namespace grants access", func() {
			ns := newNamespace()
			createConfigMap(ns, "owned", true)
			h := newRegistry(restricted, nil, time.Minute)

			start := time.Now()
			_, err := h.registry.Acquire(ctx, user(ns, "g"), target(ns))
			Expect(err).To(HaveOccurred())
			Expect(resourcewatch.IsForbidden(err)).To(BeTrue(), "got %v", err)
			Expect(err.Error()).To(ContainSubstring(userName))
			Expect(time.Since(start)).To(BeNumerically("<", 4*time.Second), "a forbidden list must not wait for the sync timeout")
			Expect(h.registry.Stats()).To(ConsistOf(resourcewatch.Stat{
				Key: resourcewatch.Key{GVK: configMapGVK, Namespace: ns}, State: resourcewatch.StateFailing, Holds: 1,
			}))

			grant(ns)
			// The reflector retries with backoff; no restart or re-creation is needed.
			Eventually(func(g Gomega) {
				reader, err := h.registry.Acquire(ctx, user(ns, "g"), target(ns))
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(listNames(reader, ns)).To(ConsistOf("owned"))
			}, "60s", "500ms").Should(Succeed())
			Expect(h.registry.Stats()).To(ConsistOf(resourcewatch.Stat{
				Key: resourcewatch.Key{GVK: configMapGVK, Namespace: ns}, State: resourcewatch.StateSynced, Holds: 1,
			}))
		})

		It("chooses the scope from the access it has when a kind is first needed, and keeps that choice", func() {
			var auto resourcewatch.ScopeFunc // no override: the registry chooses
			nsA, nsB := newNamespace(), newNamespace()
			grant(nsA)
			createConfigMap(nsA, "owned", true)
			createConfigMap(nsB, "owned", true)

			// Only namespace access: one watch per namespace.
			first := newRegistry(restricted, auto, time.Minute)
			reader, err := first.registry.Acquire(ctx, "u", target(nsA))
			Expect(err).NotTo(HaveOccurred())
			Expect(listNames(reader, nsA)).To(ConsistOf("owned"))
			Expect(first.registry.Active()).To(ConsistOf(resourcewatch.Key{GVK: configMapGVK, Namespace: nsA}))

			// Cluster-wide access granted later is not noticed by the running registry...
			Expect(k8sClient.Create(ctx, &rbacv1.ClusterRole{
				ObjectMeta: metav1.ObjectMeta{Name: userName},
				Rules:      []rbacv1.PolicyRule{{APIGroups: []string{""}, Resources: []string{"configmaps"}, Verbs: []string{"get", "list", "watch"}}},
			})).To(Succeed())
			Expect(k8sClient.Create(ctx, &rbacv1.ClusterRoleBinding{
				ObjectMeta: metav1.ObjectMeta{Name: userName},
				RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: userName},
				Subjects:   []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: userName}},
			})).To(Succeed())
			Eventually(func(g Gomega) {
				_, err := first.registry.Acquire(ctx, "u", target(nsB))
				g.Expect(err).NotTo(HaveOccurred())
			}, "60s", "500ms").Should(Succeed(), "the new access does reach namespace watches")
			Expect(first.registry.Active()).To(ConsistOf(
				resourcewatch.Key{GVK: configMapGVK, Namespace: nsA},
				resourcewatch.Key{GVK: configMapGVK, Namespace: nsB},
			), "the scope decided at first use is kept")

			// ...but a registry started afterwards, as after a restart, uses one cluster-wide watch.
			second := newRegistry(restricted, auto, time.Minute)
			reader, err = second.registry.Acquire(ctx, "u", target(nsA))
			Expect(err).NotTo(HaveOccurred())
			_, err = second.registry.Acquire(ctx, "u", target(nsB))
			Expect(err).NotTo(HaveOccurred())
			Expect(second.registry.Active()).To(ConsistOf(resourcewatch.Key{GVK: configMapGVK}))
			Expect(listNames(reader, nsB)).To(ConsistOf("owned"))
		})

		It("works in a granted namespace while a forced cluster scope stays forbidden", func() {
			ns := newNamespace()
			grant(ns)
			createConfigMap(ns, "owned", true)

			nsScoped := newRegistry(restricted, nil, time.Minute)
			reader, err := nsScoped.registry.Acquire(ctx, user(ns, "g"), target(ns))
			Expect(err).NotTo(HaveOccurred())
			Expect(listNames(reader, ns)).To(ConsistOf("owned"))

			clusterScoped := newRegistry(restricted, func(context.Context, schema.GroupKind) (resourcewatch.Scope, error) {
				return resourcewatch.ScopeCluster, nil
			}, time.Minute)
			_, err = clusterScoped.registry.Acquire(ctx, user(ns, "g"), target(ns))
			Expect(resourcewatch.IsForbidden(err)).To(BeTrue(), "got %v", err)
		})
	})
})
