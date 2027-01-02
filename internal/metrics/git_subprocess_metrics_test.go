package metrics

import (
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

var _ = Describe("RecordGitSubprocess", func() {
	It("counts subprocesses by result and adds their wall and CPU seconds", func() {
		const sub = "record-git-subprocess-test"
		RecordGitSubprocess(sub, GitOperationResultSuccess, 2*time.Second, 300*time.Millisecond, 100*time.Millisecond)
		RecordGitSubprocess(sub, GitOperationResultFailure, time.Second, 0, 0)

		Expect(testutil.ToFloat64(gitSubprocessesTotal.WithLabelValues(sub, "success"))).To(Equal(1.0))
		Expect(testutil.ToFloat64(gitSubprocessesTotal.WithLabelValues(sub, "failure"))).To(Equal(1.0))
		Expect(testutil.ToFloat64(gitSubprocessSecondsTotal.WithLabelValues(sub))).To(Equal(3.0))
		Expect(testutil.ToFloat64(gitSubprocessCPUSecondsTotal.WithLabelValues(sub, "user"))).To(BeNumerically("~", 0.3, 1e-9))
		Expect(testutil.ToFloat64(gitSubprocessCPUSecondsTotal.WithLabelValues(sub, "system"))).To(BeNumerically("~", 0.1, 1e-9))
	})
})
