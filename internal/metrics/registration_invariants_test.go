package metrics

import (
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
)

// knownViolationLabel marks a spec that reproduces an open violation. See the constant of the same name in
// internal/controller.
const knownViolationLabel = "known-violation"

var _ = Describe("metric registration", func() {
	// INVARIANTS.md M8, V31. RecordWebhookCall writes webhook_calls_total, which init does not register.
	It("exposes every metric a webhook delivery is recorded in", Label(knownViolationLabel), func() {
		RecordWebhookCall(true, 204, time.Millisecond)

		families, err := metrics.Registry.Gather()
		Expect(err).NotTo(HaveOccurred())
		exposed := make([]string, 0, len(families))
		for _, family := range families {
			exposed = append(exposed, family.GetName())
		}
		Expect(exposed).To(ContainElements("webhook_processing_duration_seconds", "webhook_calls_total"))
	})
})
