package metrics

import (
	"sync/atomic"

	"github.com/prometheus/client_golang/prometheus"
	crmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
)

// ResourceWatchCount is the number of KubernetesResourceCommitStatus resource watches with one label set.
type ResourceWatchCount struct {
	Group string
	Kind  string
	Scope string
	State string
	Count int
}

var resourceWatchesDesc = prometheus.NewDesc(
	"promoter_resource_watches",
	"Current number of watches the KubernetesResourceCommitStatus controller runs on the kinds gates create, "+
		"by API group, kind, scope (Namespace: one watch per namespace with gates; Cluster: one cluster-wide watch) "+
		"and state (syncing, synced, or failing, which usually means missing RBAC).",
	[]string{"group", "kind", "scope", "state"}, nil,
)

// resourceWatchesSource returns the current counts. It is read on every scrape.
var resourceWatchesSource atomic.Pointer[func() []ResourceWatchCount]

// SetResourceWatchesSource sets the function promoter_resource_watches reads on every scrape. The last caller
// wins; a process runs one KubernetesResourceCommitStatus controller.
func SetResourceWatchesSource(source func() []ResourceWatchCount) {
	resourceWatchesSource.Store(&source)
}

type resourceWatchesCollector struct{}

func (resourceWatchesCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- resourceWatchesDesc
}

func (resourceWatchesCollector) Collect(ch chan<- prometheus.Metric) {
	source := resourceWatchesSource.Load()
	if source == nil {
		return
	}
	for _, c := range (*source)() {
		ch <- prometheus.MustNewConstMetric(resourceWatchesDesc, prometheus.GaugeValue, float64(c.Count), c.Group, c.Kind, c.Scope, c.State)
	}
}

func init() {
	crmetrics.Registry.MustRegister(resourceWatchesCollector{})
}
