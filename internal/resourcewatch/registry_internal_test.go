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
	"testing"
	"time"

	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// A watch that synced and later loses access keeps serving its last data. Reproducing that against a real API
// server means waiting for the watch connection to be recycled (tens of minutes), so the rule is tested directly.
func TestSyncedWatchReportsRecentErrors(t *testing.T) {
	t.Parallel()
	r := &Registry[string]{opts: Options{SyncTimeout: time.Second, StaleAfter: 150 * time.Millisecond}}
	w := &watch{key: Key{GVK: schema.GroupVersionKind{Version: "v1", Kind: "ConfigMap"}, Namespace: "team-a"}, synced: make(chan struct{})}
	close(w.synced)

	if err := r.waitForSync(context.Background(), w); err != nil {
		t.Fatalf("a synced watch without errors must be usable, got %v", err)
	}

	w.setErr(k8serrors.NewForbidden(schema.GroupResource{Resource: "configmaps"}, "", nil))
	err := r.waitForSync(context.Background(), w)
	if !IsForbidden(err) {
		t.Fatalf("a synced watch that just failed to reconnect must report the error, got %v", err)
	}

	// The reflector stops reporting once it reconnects, so the error ages out.
	time.Sleep(200 * time.Millisecond)
	if err := r.waitForSync(context.Background(), w); err != nil {
		t.Fatalf("an old error must not block a recovered watch, got %v", err)
	}
}
