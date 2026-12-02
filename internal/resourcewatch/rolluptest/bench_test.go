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
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	"github.com/argoproj-labs/gitops-promoter/internal/resourcewatch"
)

// BenchmarkWarmAcquire measures the calls a reconcile makes on every pass once its watches are running, with
// nothing else competing for the CPU: Acquire of a target the user already holds, Retain of an unchanged target
// set, and Holders. Run with -cpu 1,4,16 to see how the registry's single lock scales.
func BenchmarkWarmAcquire(b *testing.B) {
	env := &envtest.Environment{}
	cfg, err := env.Start()
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = env.Stop() })
	admin, err := client.New(cfg, client.Options{Scheme: scheme.Scheme})
	if err != nil {
		b.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	b.Cleanup(cancel)
	selector, err := watchedSelector()
	if err != nil {
		b.Fatal(err)
	}
	httpClient, err := restHTTPClient(cfg)
	if err != nil {
		b.Fatal(err)
	}
	mapper, err := apiutil.NewDynamicRESTMapper(cfg, httpClient)
	if err != nil {
		b.Fatal(err)
	}

	for _, watches := range []int{4, 400} {
		registry, err := resourcewatch.New[int](ctx, resourcewatch.Options{
			Config: cfg, HTTPClient: httpClient, Scheme: scheme.Scheme, Mapper: mapper, Selector: selector, StartQPS: -1,
		})
		if err != nil {
			b.Fatal(err)
		}
		namespaces := watches / len(kinds)
		names := make([]string, namespaces)
		for i := range names {
			names[i] = fmt.Sprintf("bench-%d-%d", watches, i)
			if err := admin.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: names[i]}}); err != nil {
				b.Fatal(err)
			}
		}
		targets := allKinds(names...)
		// 64 users each hold every target, like wide rollups.
		const users = 64
		for u := range users {
			for _, target := range targets {
				if _, err := registry.Acquire(ctx, u, target); err != nil {
					b.Fatal(err)
				}
			}
		}

		var next atomic.Int64
		b.Run(fmt.Sprintf("Acquire/watches=%d", watches), func(b *testing.B) {
			b.RunParallel(func(pb *testing.PB) {
				user := int(next.Add(1)) % users
				for pb.Next() {
					if _, err := registry.Acquire(ctx, user, targets[rand.IntN(len(targets))]); err != nil {
						b.Fatal(err)
					}
				}
			})
		})
		b.Run(fmt.Sprintf("Retain/targets=%d", len(targets)), func(b *testing.B) {
			b.RunParallel(func(pb *testing.PB) {
				user := int(next.Add(1)) % users
				for pb.Next() {
					registry.Retain(user, targets...)
				}
			})
		})
		b.Run(fmt.Sprintf("Holders/watches=%d", watches), func(b *testing.B) {
			b.RunParallel(func(pb *testing.PB) {
				for pb.Next() {
					_ = registry.Holders(targets[rand.IntN(len(targets))])
				}
			})
		})
		b.Run(fmt.Sprintf("Stats/watches=%d", watches), func(b *testing.B) {
			for b.Loop() {
				_ = registry.Stats()
			}
		})
		for u := range users {
			registry.Release(u)
		}
		time.Sleep(100 * time.Millisecond)
	}
}
