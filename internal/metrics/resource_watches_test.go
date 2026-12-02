package metrics

import (
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"
)

//nolint:paralleltest // replaces the package-level metric source
func TestResourceWatchesCollector(t *testing.T) {
	previous := resourceWatchesSource.Load()
	t.Cleanup(func() { resourceWatchesSource.Store(previous) })

	SetResourceWatchesSource(func() []ResourceWatchCount {
		return []ResourceWatchCount{
			{Group: "batch", Kind: "Job", Scope: "Namespace", State: "synced", Count: 3},
			{Group: "batch", Kind: "Job", Scope: "Namespace", State: "failing", Count: 1},
			{Group: "", Kind: "ConfigMap", Scope: "Cluster", State: "synced", Count: 1},
		}
	})

	expected := `
# HELP promoter_resource_watches Current number of watches the KubernetesResourceCommitStatus controller runs on the kinds gates create, by API group, kind, scope (Namespace: one watch per namespace with gates; Cluster: one cluster-wide watch) and state (syncing, synced, or failing, which usually means missing RBAC).
# TYPE promoter_resource_watches gauge
promoter_resource_watches{group="",kind="ConfigMap",scope="Cluster",state="synced"} 1
promoter_resource_watches{group="batch",kind="Job",scope="Namespace",state="failing"} 1
promoter_resource_watches{group="batch",kind="Job",scope="Namespace",state="synced"} 3
`
	if err := testutil.CollectAndCompare(resourceWatchesCollector{}, strings.NewReader(expected)); err != nil {
		t.Fatal(err)
	}
}
