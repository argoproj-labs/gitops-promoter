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

package rolluptest

import (
	"context"
	"fmt"
	"math/rand/v2"
	"os"
	"runtime"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	"github.com/argoproj-labs/gitops-promoter/internal/resourcewatch"
)

// sizes scales the scenarios. The defaults run in seconds as a functional test of a multi-target consumer;
// RESOURCEWATCH_STRESS=1 runs them at a size that shows where time and memory go.
type sizes struct {
	namespaces     int // namespaces holding watched objects
	perKind        int // watched objects per kind per namespace
	wideUsers      int // rollups that each span wideNamespaces namespaces
	wideNamespaces int
	updates        int // writes in the event-latency phase
	churnRounds    int
}

func testSizes() sizes {
	if os.Getenv("RESOURCEWATCH_STRESS") != "" {
		return sizes{namespaces: 150, perKind: 5, wideUsers: 10, wideNamespaces: 40, updates: 3000, churnRounds: 10}
	}
	return sizes{namespaces: 6, perKind: 3, wideUsers: 2, wideNamespaces: 4, updates: 40, churnRounds: 3}
}

// world is the shared API server and its admin client.
type world struct {
	t     *testing.T
	env   *envtest.Environment
	cfg   *rest.Config
	admin client.Client
	sizes sizes
	// namespaces hold the watched objects.
	namespaces []string
	seq        int
}

func parallel(n, workers int, fn func(i int) error) error {
	var (
		wg    sync.WaitGroup
		mu    sync.Mutex
		first error
	)
	work := make(chan int)
	for range workers {
		wg.Go(func() {
			for i := range work {
				if err := fn(i); err != nil {
					mu.Lock()
					if first == nil {
						first = err
					}
					mu.Unlock()
				}
			}
		})
	}
	for i := range n {
		work <- i
	}
	close(work)
	wg.Wait()
	return first
}

func (w *world) must(err error) {
	w.t.Helper()
	if err != nil {
		w.t.Fatal(err)
	}
}

func (w *world) createNamespace(ctx context.Context, name string) {
	w.t.Helper()
	w.must(w.admin.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}}))
}

// populate creates the namespaces with perKind watched objects and one unwatched object of every kind.
func (w *world) populate(ctx context.Context) {
	w.t.Helper()
	start := time.Now()
	w.namespaces = make([]string, w.sizes.namespaces)
	for i := range w.namespaces {
		w.namespaces[i] = fmt.Sprintf("data-%03d", i)
	}
	w.must(parallel(len(w.namespaces), 32, func(i int) error {
		return w.admin.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: w.namespaces[i]}})
	}))
	perNamespace := len(kinds) * (w.sizes.perKind + 1)
	w.must(parallel(len(w.namespaces)*perNamespace, 32, func(i int) error {
		namespace := w.namespaces[i/perNamespace]
		gvk := kinds[(i%perNamespace)/(w.sizes.perKind+1)]
		n := (i % perNamespace) % (w.sizes.perKind + 1)
		if n == w.sizes.perKind {
			return w.admin.Create(ctx, newObject(gvk, namespace, "unwatched", false))
		}
		return w.admin.Create(ctx, newObject(gvk, namespace, fmt.Sprintf("watched-%d", n), true))
	}))
	w.t.Logf("populated %d namespaces with %d objects in %s", len(w.namespaces), len(w.namespaces)*perNamespace, time.Since(start).Round(time.Millisecond))
}

func allKinds(namespaces ...string) []resourcewatch.Target {
	targets := make([]resourcewatch.Target, 0, len(namespaces)*len(kinds))
	for _, namespace := range namespaces {
		for _, gvk := range kinds {
			targets = append(targets, resourcewatch.Target{GVK: gvk, Namespace: namespace})
		}
	}
	return targets
}

// rollups returns the rollup set of a scenario: one rollup per namespace, plus wide rollups spanning many.
func (w *world) rollups(namespaces []string) map[string][]resourcewatch.Target {
	out := make(map[string][]resourcewatch.Target, len(namespaces)+w.sizes.wideUsers)
	for _, namespace := range namespaces {
		out["ns-"+namespace] = allKinds(namespace)
	}
	for i := range w.sizes.wideUsers {
		span := min(w.sizes.wideNamespaces, len(namespaces))
		picked := make([]string, 0, span)
		for _, j := range rand.Perm(len(namespaces))[:span] {
			picked = append(picked, namespaces[j])
		}
		out[fmt.Sprintf("wide-%d", i)] = allKinds(picked...)
	}
	return out
}

func (w *world) applyRollups(ctx context.Context, namespace string, rollups map[string][]resourcewatch.Target) {
	w.t.Helper()
	names := make([]string, 0, len(rollups))
	for name := range rollups {
		names = append(names, name)
	}
	w.must(parallel(len(names), 16, func(i int) error {
		cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: names[i]}}
		_, err := controllerutilCreateOrUpdate(ctx, w.admin, cm, func() {
			cm.Data = map[string]string{targetsKey: encodeTargets(rollups[names[i]])}
		})
		return err
	}))
}

// controllerutilCreateOrUpdate is a minimal create-or-update for ConfigMaps.
func controllerutilCreateOrUpdate(ctx context.Context, c client.Client, cm *corev1.ConfigMap, mutate func()) (bool, error) {
	err := c.Get(ctx, client.ObjectKeyFromObject(cm), cm)
	if client.IgnoreNotFound(err) != nil {
		return false, fmt.Errorf("failed to get rollup: %w", err)
	}
	created := err != nil
	mutate()
	if created {
		if err := c.Create(ctx, cm); err != nil {
			return false, fmt.Errorf("failed to create rollup: %w", err)
		}
		return true, nil
	}
	if err := c.Update(ctx, cm); err != nil {
		return false, fmt.Errorf("failed to update rollup: %w", err)
	}
	return false, nil
}

// convergence describes how a set of rollups reached its expected results.
type convergence struct {
	took time.Duration
	// peakErrors is the largest number of rollups that had failing targets at one poll.
	peakErrors int
}

// waitFor polls until every rollup in want reports its count with no failing targets. wantErrors names rollups
// expected to keep failing; they are skipped.
func (w *world) waitFor(rg *rig, want map[string]int, timeout time.Duration) (convergence, error) {
	start := time.Now()
	var conv convergence
	for {
		pending, failing := 0, 0
		var sample string
		for name, count := range want {
			res, ok := rg.result(name)
			if ok && len(res.errors) > 0 {
				failing++
			}
			if !ok || len(res.errors) > 0 || res.count != count {
				pending++
				if sample == "" {
					sample = fmt.Sprintf("%s: have %d want %d, %d failing targets %v", name, res.count, count, len(res.errors), firstError(res.errors))
				}
			}
		}
		conv.peakErrors = max(conv.peakErrors, failing)
		if pending == 0 {
			conv.took = time.Since(start)
			return conv, nil
		}
		if time.Since(start) > timeout {
			return conv, fmt.Errorf("%d of %d rollups not converged after %s, e.g. %s", pending, len(want), timeout, sample)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func (w *world) expected(rollups map[string][]resourcewatch.Target) map[string]int {
	want := make(map[string]int, len(rollups))
	for name, targets := range rollups {
		want[name] = len(targets) * w.sizes.perKind
	}
	return want
}

func firstError(errs map[resourcewatch.Target]error) error {
	for _, err := range errs {
		return err
	}
	return nil
}

type footprint struct {
	goroutines int
	heapBytes  uint64
}

func measure() footprint {
	// Two collections, so that memory freed by finalizers in the first is gone too.
	runtime.GC() //nolint:revive // measuring live heap
	runtime.GC() //nolint:revive // measuring live heap
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return footprint{goroutines: runtime.NumGoroutine(), heapBytes: m.HeapAlloc}
}

func percentile(sorted []time.Duration, p float64) time.Duration {
	if len(sorted) == 0 {
		return 0
	}
	return sorted[min(len(sorted)-1, int(float64(len(sorted))*p))]
}

// stamps are the writes of one event phase.
type stamps struct {
	// all is every stamp written.
	all []string
	// last is the stamp of the final write to each object: the ones a level-triggered consumer must observe.
	// Earlier writes to the same object may be overwritten before the consumer looks.
	last []string
}

// writeStamps updates n random watched objects in namespaces with a fresh stamp.
func (w *world) writeStamps(ctx context.Context, namespaces []string, n, workers int) stamps {
	w.t.Helper()
	type latest struct {
		stamp   string
		version int64
	}
	var (
		mu       sync.Mutex
		byObject = map[string]latest{}
		out      = stamps{all: make([]string, n)}
	)
	w.must(parallel(n, workers, func(i int) error {
		gvk := kinds[rand.IntN(len(kinds))]
		obj := newObject(gvk, namespaces[rand.IntN(len(namespaces))], fmt.Sprintf("watched-%d", rand.IntN(w.sizes.perKind)), true)
		stamp := newStamp()
		out.all[i] = stamp
		patch := fmt.Appendf(nil, `{"metadata":{"annotations":{%q:%q}}}`, stampAnnotation, stamp)
		if err := w.admin.Patch(ctx, obj, client.RawPatch(types.MergePatchType, patch)); err != nil {
			return fmt.Errorf("failed to stamp %s %s/%s: %w", gvk.Kind, obj.GetNamespace(), obj.GetName(), err)
		}
		version, err := strconv.ParseInt(obj.GetResourceVersion(), 10, 64)
		if err != nil {
			return fmt.Errorf("unexpected resourceVersion %q: %w", obj.GetResourceVersion(), err)
		}
		key := gvk.String() + "/" + obj.GetNamespace() + "/" + obj.GetName()
		mu.Lock()
		defer mu.Unlock()
		if version > byObject[key].version {
			byObject[key] = latest{stamp: stamp, version: version}
		}
		return nil
	}))
	for _, l := range byObject {
		out.last = append(out.last, l.stamp)
	}
	return out
}

// latencies waits until the final write to every object was observed, then returns how long each observed write
// took (sorted) and how many final writes were never observed.
func (w *world) latencies(rg *rig, written stamps, timeout time.Duration) ([]time.Duration, int) {
	deadline := time.Now().Add(timeout)
	lost := 0
	for _, stamp := range written.last {
		for {
			if _, ok := rg.reconciler.seen.Load(stamp); ok {
				break
			}
			if time.Now().After(deadline) {
				lost++
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	var out []time.Duration
	for _, stamp := range written.all {
		if at, ok := rg.reconciler.seen.Load(stamp); ok {
			if seenAt, ok := at.(time.Time); ok {
				out = append(out, seenAt.Sub(stampTime(stamp)))
			}
		}
	}
	slices.Sort(out)
	return out, lost
}

func (w *world) newRig(ctx context.Context, cfg *rest.Config, scope resourcewatch.Scope, startQPS float32) *rig {
	w.t.Helper()
	w.seq++
	namespace := fmt.Sprintf("rollups-%d", w.seq)
	w.createNamespace(ctx, namespace)
	rg, err := startRig(ctx, rigOptions{
		restConfig:      cfg,
		rollupNamespace: namespace,
		scope:           scope,
		idleTimeout:     2 * time.Second,
		syncTimeout:     10 * time.Second,
		startQPS:        startQPS,
		workers:         16,
	})
	w.must(err)
	w.t.Cleanup(rg.cancel)
	return rg
}

func (w *world) deleteRollups(ctx context.Context, rg *rig) {
	w.t.Helper()
	w.must(w.admin.DeleteAllOf(ctx, &corev1.ConfigMap{}, client.InNamespace(rg.namespace)))
}

// waitIdle waits until the registry runs exactly want watches.
func (w *world) waitIdle(rg *rig, want int, timeout time.Duration) {
	w.t.Helper()
	deadline := time.Now().Add(timeout)
	for len(rg.watches.Active()) != want {
		if time.Now().After(deadline) {
			w.t.Fatalf("expected %d watches, still have %d", want, len(rg.watches.Active()))
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestRollup(t *testing.T) { //nolint:paralleltest // measures goroutines and heap of the whole process
	env := &envtest.Environment{}
	cfg, err := env.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = env.Stop() })
	admin, err := client.New(cfg, client.Options{Scheme: scheme.Scheme})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	w := &world{t: t, env: env, cfg: cfg, admin: admin, sizes: testSizes()}
	w.populate(ctx)

	prodLimits := rest.CopyConfig(cfg)
	prodLimits.QPS, prodLimits.Burst = 20, 30 // controller-runtime's defaults for a real cluster

	uncompressed := rest.CopyConfig(cfg)
	uncompressed.DisableCompression = true

	for _, variant := range []struct { //nolint:paralleltest // see TestRollup
		cfg      *rest.Config
		name     string
		scope    resourcewatch.Scope
		startQPS float32
	}{
		{name: "namespace scope, unpaced starts", cfg: cfg, scope: resourcewatch.ScopeNamespace, startQPS: -1},
		// The client's own rate limit does not pace watch starts: every watch has its own limiter.
		{name: "namespace scope, unpaced starts, production client limits", cfg: prodLimits, scope: resourcewatch.ScopeNamespace, startQPS: -1},
		{name: "namespace scope, default start pacing", cfg: cfg, scope: resourcewatch.ScopeNamespace},
		{name: "namespace scope, default start pacing, uncompressed", cfg: uncompressed, scope: resourcewatch.ScopeNamespace},
		{name: "cluster scope", cfg: cfg, scope: resourcewatch.ScopeCluster},
	} {
		t.Run("scale/"+variant.name, func(t *testing.T) { //nolint:paralleltest // see TestRollup
			w.t = t
			w.scale(ctx, variant.cfg, variant.scope, variant.startQPS)
		})
	}
	for _, scenario := range []struct { //nolint:paralleltest // see TestRollup
		run  func(context.Context)
		name string
	}{
		{name: "churn", run: w.churn},
		{name: "partial RBAC", run: w.partialRBAC},
		{name: "scope flip under load", run: w.scopeFlip},
	} {
		t.Run(scenario.name, func(t *testing.T) { //nolint:paralleltest // see TestRollup
			w.t = t
			scenario.run(ctx)
		})
	}
}

// scale brings up every rollup at once, then measures the footprint, the event latency under load, and what is
// left after everything is released.
func (w *world) scale(ctx context.Context, cfg *rest.Config, scope resourcewatch.Scope, startQPS float32) {
	t := w.t
	rg := w.newRig(ctx, cfg, scope, startQPS)
	base := measure()

	rollups := w.rollups(w.namespaces)
	want := w.expected(rollups)
	w.applyRollups(ctx, rg.namespace, rollups)
	conv, err := w.waitFor(rg, want, 10*time.Minute)
	w.must(err)
	loaded := measure()
	watches := len(rg.watches.Active())
	t.Logf("cold start: %d rollups, %d watches, converged in %s (peak %d rollups with failing targets)",
		len(rollups), watches, conv.took.Round(time.Millisecond), conv.peakErrors)
	t.Logf("footprint: +%d goroutines (%.1f per watch), +%.1f MiB heap (%.0f KiB per watch)",
		loaded.goroutines-base.goroutines, float64(loaded.goroutines-base.goroutines)/float64(watches),
		float64(int64(loaded.heapBytes)-int64(base.heapBytes))/(1<<20),
		float64(int64(loaded.heapBytes)-int64(base.heapBytes))/float64(watches)/(1<<10))

	rg.reconciler.acquireNanos.Store(0)
	rg.reconciler.acquires.Store(0)
	reconcilesBefore := rg.reconciler.reconciles.Load()
	start := time.Now()
	written := w.writeStamps(ctx, w.namespaces, w.sizes.updates, 16)
	wrote := time.Since(start)
	lat, lost := w.latencies(rg, written, 2*time.Minute)
	if lost > 0 {
		t.Errorf("%d final writes were never observed", lost)
	}
	t.Logf("events: %d writes to %d objects in %s; latency of the %d observed: p50 %s p95 %s p99 %s max %s",
		len(written.all), len(written.last), wrote.Round(time.Millisecond), len(lat),
		percentile(lat, 0.50).Round(time.Millisecond), percentile(lat, 0.95).Round(time.Millisecond),
		percentile(lat, 0.99).Round(time.Millisecond), percentile(lat, 1).Round(time.Millisecond))
	if acquires := rg.reconciler.acquires.Load(); acquires > 0 {
		t.Logf("warm path: %d reconciles, %d Acquire calls, %s per call",
			rg.reconciler.reconciles.Load()-reconcilesBefore, acquires,
			time.Duration(rg.reconciler.acquireNanos.Load()/acquires))
	}
	if _, err := w.waitFor(rg, want, time.Minute); err != nil {
		t.Errorf("counts drifted after the event phase: %v", err)
	}

	w.deleteRollups(ctx, rg)
	w.waitIdle(rg, 0, time.Minute)
	time.Sleep(time.Second) // let the stopped watches' goroutines exit
	after := measure()
	t.Logf("after release: %d watches, %+d goroutines and %+.1f MiB heap against the idle controller",
		len(rg.watches.Active()), after.goroutines-base.goroutines, float64(int64(after.heapBytes)-int64(base.heapBytes))/(1<<20))
	// A fixed number of goroutines (HTTP connections, the event source) is not a leak; one that grows
	// with the number of watches is.
	if leaked := after.goroutines - base.goroutines; leaked > 20+watches/10 {
		t.Errorf("%d goroutines outlived %d watches", leaked, watches)
	}
}

// churn changes every rollup's targets repeatedly and checks that exactly the watches still needed remain.
func (w *world) churn(ctx context.Context) {
	t := w.t
	rg := w.newRig(ctx, w.cfg, resourcewatch.ScopeNamespace, -1)
	users := min(30, len(w.namespaces))
	all := allKinds(w.namespaces...)
	var rollups map[string][]resourcewatch.Target
	start := time.Now()
	for range w.sizes.churnRounds {
		rollups = map[string][]resourcewatch.Target{}
		for u := range users {
			picked := make([]resourcewatch.Target, 0, 12)
			for _, j := range rand.Perm(len(all))[:min(12, len(all))] {
				picked = append(picked, all[j])
			}
			rollups[fmt.Sprintf("churn-%d", u)] = picked
		}
		w.applyRollups(ctx, rg.namespace, rollups)
	}
	_, err := w.waitFor(rg, w.expected(rollups), 2*time.Minute)
	w.must(err)
	union := map[resourcewatch.Key]struct{}{}
	for _, targets := range rollups {
		for _, target := range targets {
			union[resourcewatch.Key(target)] = struct{}{}
		}
	}
	w.waitIdle(rg, len(union), time.Minute)
	for _, key := range rg.watches.Active() {
		if _, ok := union[key]; !ok {
			t.Errorf("watch %s is running but no rollup needs it", key)
		}
	}
	t.Logf("%d rounds of target changes across %d rollups settled in %s on exactly the %d watches still needed",
		w.sizes.churnRounds, users, time.Since(start).Round(time.Millisecond), len(union))
}

// partialRBAC runs the controller as an identity that half the namespaces have granted access to.
func (w *world) partialRBAC(ctx context.Context) {
	t := w.t
	namespaces := w.namespaces[:min(60, len(w.namespaces))]
	granted, denied := namespaces[:len(namespaces)/2], namespaces[len(namespaces)/2:]
	userName := "rollup-controller"
	user, err := w.env.AddUser(envtest.User{Name: userName}, w.cfg)
	w.must(err)
	rules := []rbacv1.PolicyRule{
		{APIGroups: []string{""}, Resources: []string{"configmaps", "secrets", "serviceaccounts"}, Verbs: []string{"get", "list", "watch"}},
		{APIGroups: []string{"coordination.k8s.io"}, Resources: []string{"leases"}, Verbs: []string{"get", "list", "watch"}},
	}
	w.must(w.admin.Create(ctx, &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: "rollup-reader"}, Rules: rules}))
	grant := func(namespace string) error {
		return w.admin.Create(ctx, &rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "rollup-reader"},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "rollup-reader"},
			Subjects:   []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: userName}},
		})
	}
	w.seq++
	rollupNamespace := fmt.Sprintf("rollups-%d", w.seq)
	w.createNamespace(ctx, rollupNamespace)
	w.must(grant(rollupNamespace))
	w.must(parallel(len(granted), 16, func(i int) error { return grant(granted[i]) }))

	rg, err := startRig(ctx, rigOptions{
		restConfig: user.Config(), rollupNamespace: rollupNamespace, scope: resourcewatch.ScopeNamespace,
		idleTimeout: 2 * time.Second, syncTimeout: 10 * time.Second, startQPS: -1, workers: 16,
	})
	w.must(err)
	t.Cleanup(rg.cancel)

	rollups := map[string][]resourcewatch.Target{}
	for _, namespace := range namespaces {
		rollups["ns-"+namespace] = allKinds(namespace)
	}
	w.applyRollups(ctx, rollupNamespace, rollups)
	wantGranted := map[string]int{}
	for _, namespace := range granted {
		wantGranted["ns-"+namespace] = len(kinds) * w.sizes.perKind
	}
	conv, err := w.waitFor(rg, wantGranted, 2*time.Minute)
	w.must(err)

	// Every target of a denied namespace fails as forbidden, and nothing else does.
	deadline := time.Now().Add(time.Minute)
	for {
		failing := 0
		for _, stat := range rg.watches.Stats() {
			if stat.State == resourcewatch.StateFailing {
				failing++
			}
		}
		if failing == len(denied)*len(kinds) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("expected %d failing watches, have %d", len(denied)*len(kinds), failing)
		}
		time.Sleep(50 * time.Millisecond)
	}
	for _, namespace := range denied {
		res, _ := rg.result("ns-" + namespace)
		if len(res.errors) != len(kinds) {
			t.Errorf("rollup for denied namespace %s has %d failing targets, want %d", namespace, len(res.errors), len(kinds))
		}
		for _, err := range res.errors {
			if !resourcewatch.IsForbidden(err) {
				t.Errorf("denied namespace %s: want a forbidden error, got %v", namespace, err)
			}
		}
	}
	written := w.writeStamps(ctx, granted, min(w.sizes.updates, 500), 16)
	lat, lost := w.latencies(rg, written, time.Minute)
	if lost > 0 {
		t.Errorf("%d final writes in granted namespaces were never observed", lost)
	}
	t.Logf("%d granted namespaces converged in %s while %d denied ones kept failing (%d failing watches); "+
		"granted event latency p50 %s p99 %s",
		len(granted), conv.took.Round(time.Millisecond), len(denied), len(denied)*len(kinds),
		percentile(lat, 0.50).Round(time.Millisecond), percentile(lat, 0.99).Round(time.Millisecond))

	start := time.Now()
	w.must(parallel(len(denied), 16, func(i int) error { return grant(denied[i]) }))
	_, err = w.waitFor(rg, w.expected(rollups), 3*time.Minute)
	w.must(err)
	t.Logf("after granting the other %d namespaces, every rollup recovered in %s", len(denied), time.Since(start).Round(time.Millisecond))
}

// scopeFlip switches every kind from namespace watches to cluster-wide ones while objects are being written.
func (w *world) scopeFlip(ctx context.Context) {
	t := w.t
	rg := w.newRig(ctx, w.cfg, resourcewatch.ScopeNamespace, -1)
	namespaces := w.namespaces[:min(40, len(w.namespaces))]
	rollups := map[string][]resourcewatch.Target{}
	for _, namespace := range namespaces {
		rollups["ns-"+namespace] = allKinds(namespace)
	}
	want := w.expected(rollups)
	w.applyRollups(ctx, rg.namespace, rollups)
	_, err := w.waitFor(rg, want, 2*time.Minute)
	w.must(err)

	var (
		during stamps
		wg     sync.WaitGroup
	)
	wg.Go(func() { during = w.writeStamps(ctx, namespaces, min(w.sizes.updates, 1000), 8) })
	time.Sleep(100 * time.Millisecond)
	rg.setScope(resourcewatch.ScopeCluster)
	wg.Wait()
	lat, lost := w.latencies(rg, during, time.Minute)

	// A rollup moves to the new scope when it next reconciles. Touch them all, as a requeue would.
	for name := range rollups {
		cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: rg.namespace, Name: name}}
		w.must(w.admin.Patch(ctx, cm, client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"annotations":{"touch":"1"}}}`))))
	}
	w.waitIdle(rg, len(kinds), time.Minute)
	_, lostAfter := w.latencies(rg, w.writeStamps(ctx, namespaces, len(namespaces), 8), time.Minute)
	if lost+lostAfter > 0 {
		t.Errorf("final writes never observed: %d during the flip, %d after it", lost, lostAfter)
	}
	if _, err := w.waitFor(rg, want, time.Minute); err != nil {
		t.Error(err)
	}
	t.Logf("flipped %d watches to %d cluster-wide ones under %d writes: no write lost, p99 %s, counts correct",
		len(namespaces)*len(kinds), len(kinds), len(during.all), percentile(lat, 0.99).Round(time.Millisecond))
}
