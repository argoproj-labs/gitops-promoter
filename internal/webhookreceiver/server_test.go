package webhookreceiver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"time"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/metrics"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

var _ = Describe("DetectProvider", func() {
	var wr *WebhookReceiver

	BeforeEach(func() {
		wr = &WebhookReceiver{}
	})

	tests := map[string]struct {
		headers        map[string]string
		expectedResult string
	}{
		"GitHub webhook with X-GitHub-Event": {
			headers: map[string]string{
				"X-GitHub-Event": "push",
			},
			expectedResult: ProviderGitHub,
		},
		"GitHub webhook with X-GitHub-Delivery": {
			headers: map[string]string{
				"X-GitHub-Delivery": "12345",
			},
			expectedResult: ProviderGitHub,
		},
		"GitLab webhook with X-Gitlab-Event": {
			headers: map[string]string{
				"X-Gitlab-Event": "Push Hook",
			},
			expectedResult: ProviderGitLab,
		},
		"GitLab webhook with X-Gitlab-Token": {
			headers: map[string]string{
				"X-Gitlab-Token": "secret",
			},
			expectedResult: ProviderGitLab,
		},
		"Forgejo webhook with X-Forgejo-Event": {
			headers: map[string]string{
				"X-Forgejo-Event": "push",
			},
			expectedResult: ProviderForgejo,
		},
		"Gitea webhook with X-Gitea-Event": {
			headers: map[string]string{
				"X-Gitea-Event": "push",
			},
			expectedResult: ProviderGitea,
		},
		"Bitbucket Cloud webhook with X-Hook-UUID": {
			headers: map[string]string{
				"X-Hook-UUID": "12345-abcde",
			},
			expectedResult: ProviderBitbucketCloud,
		},
		"Bitbucket DataCenter webhook with X-Event-Key": {
			headers: map[string]string{
				"X-Event-Key":  "repo:refs_changed",
				"X-Request-Id": "abcde-12345",
			},
			expectedResult: ProviderBitbucketDataCenter,
		},
		"Unknown provider - no headers": {
			headers:        map[string]string{},
			expectedResult: ProviderUnknown,
		},
		"Unknown provider - wrong headers": {
			headers: map[string]string{
				"X-Custom-Header": "value",
			},
			expectedResult: ProviderUnknown,
		},
	}

	for name, test := range tests {
		It(name, func() {
			req, err := http.NewRequest(http.MethodPost, "/", nil)
			Expect(err).NotTo(HaveOccurred())

			for key, value := range test.headers {
				req.Header.Set(key, value)
			}

			result := wr.DetectProvider(req)
			Expect(result).To(Equal(test.expectedResult))
		})
	}

	It("should detect GitHub first when multiple provider headers are present", func() {
		req, err := http.NewRequest(http.MethodPost, "/", nil)
		Expect(err).NotTo(HaveOccurred())
		req.Header.Set("X-Github-Event", "push")
		req.Header.Set("X-Gitlab-Event", "Push Hook")

		result := wr.DetectProvider(req)
		Expect(result).To(Equal(ProviderGitHub))
	})
})

const (
	proposedHydratedShaField = ".status.proposed.hydrated.sha"
	activeHydratedShaField   = ".status.active.hydrated.sha"
	testNamespace            = "default"
	testProposedRef          = "refs/heads/environment/development-next"
	testShaA                 = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	testShaB                 = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

func githubPushPayloadForRef(beforeSha, ref string) []byte {
	payload := map[string]any{
		"before": beforeSha,
		"ref":    ref,
		"pusher": map[string]any{
			"name":  "test-user",
			"email": "test@example.com",
		},
	}
	b, err := json.Marshal(payload)
	Expect(err).NotTo(HaveOccurred())
	return b
}

func newCTP(name string) *promoterv1alpha1.ChangeTransferPolicy {
	return &promoterv1alpha1.ChangeTransferPolicy{
		Name:      name,
		Namespace: testNamespace,
		Status: promoterv1alpha1.ChangeTransferPolicyStatus{
			Proposed: promoterv1alpha1.CommitBranchState{
				Hydrated: promoterv1alpha1.CommitShaState{Sha: testShaA},
			},
			Active: promoterv1alpha1.CommitBranchState{
				Hydrated: promoterv1alpha1.CommitShaState{Sha: testShaA},
			},
		},
	}
}

func newFakeClient(objs ...client.Object) client.Client {
	scheme := runtime.NewScheme()
	Expect(promoterv1alpha1.AddToScheme(scheme)).To(Succeed())
	builder := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).
		WithIndex(&promoterv1alpha1.ChangeTransferPolicy{}, proposedHydratedShaField, func(obj client.Object) []string {
			ctp, ok := obj.(*promoterv1alpha1.ChangeTransferPolicy)
			if !ok {
				return nil
			}
			return []string{ctp.Status.Proposed.Hydrated.Sha}
		}).
		WithIndex(&promoterv1alpha1.ChangeTransferPolicy{}, activeHydratedShaField, func(obj client.Object) []string {
			ctp, ok := obj.(*promoterv1alpha1.ChangeTransferPolicy)
			if !ok {
				return nil
			}
			return []string{ctp.Status.Active.Hydrated.Sha}
		}).
		WithIndex(&promoterv1alpha1.ValidatedCommitStatus{}, promoterv1alpha1.ValidatedCommitStatusObservedDryShaField, func(obj client.Object) []string {
			gate, ok := obj.(*promoterv1alpha1.ValidatedCommitStatus)
			if !ok {
				return nil
			}
			return gate.ObservedDryShas()
		})
	return builder.Build()
}

// newDryGate returns a gate that reads dry branch "main" (last seen at testShaA) and the tags "env/dev"
// (last seen at testShaA) and "env/prod" (last seen at testShaB).
func newDryGate(name string) *promoterv1alpha1.ValidatedCommitStatus {
	gate := &promoterv1alpha1.ValidatedCommitStatus{}
	gate.Name = name
	gate.Namespace = testNamespace
	gate.Spec.DrySource.Branch = "main"
	gate.Status.Dry = &promoterv1alpha1.ValidatedCommitStatusDryStatus{Sha: testShaA}
	gate.Status.Environments = []promoterv1alpha1.ValidatedCommitStatusEnvironmentStatus{
		{Branch: "environment/dev", Tag: &promoterv1alpha1.ValidatedCommitStatusTagStatus{Name: "promoter/dry/environment/dev", Sha: testShaA}},
		{Branch: "environment/prod", Tag: &promoterv1alpha1.ValidatedCommitStatusTagStatus{Name: "promoter/dry/environment/prod", Sha: testShaB}},
	}
	return gate
}

func postGitHubPush(wr *WebhookReceiver, beforeSha string) *httptest.ResponseRecorder {
	return postGitHubPushForRef(wr, beforeSha, testProposedRef)
}

func postGitHubPushForRef(wr *WebhookReceiver, beforeSha, ref string) *httptest.ResponseRecorder {
	req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/", bytes.NewReader(githubPushPayloadForRef(beforeSha, ref)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Github-Event", "push")
	req.Header.Set("X-Github-Delivery", "test-delivery")
	rec := httptest.NewRecorder()
	wr.postRoot(rec, req)
	return rec
}

type enqueueRecorder struct {
	calls [][2]string
	mu    sync.Mutex
}

func (e *enqueueRecorder) enqueue(namespace, name string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.calls = append(e.calls, [2]string{namespace, name})
}

func (e *enqueueRecorder) count() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.calls)
}

func (e *enqueueRecorder) names() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	names := make([]string, 0, len(e.calls))
	for _, c := range e.calls {
		names = append(names, c[1])
	}
	return names
}

func (e *enqueueRecorder) last() (namespace, name string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(e.calls) == 0 {
		return "", ""
	}
	c := e.calls[len(e.calls)-1]
	return c[0], c[1]
}

// flakyListClient fails List a fixed number of times, then delegates to the wrapped client.
type flakyListClient struct {
	client.Client
	mu           sync.Mutex
	failuresLeft int
}

func (f *flakyListClient) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failuresLeft > 0 {
		f.failuresLeft--
		return errors.New("simulated list failure")
	}
	if err := f.Client.List(ctx, list, opts...); err != nil {
		return fmt.Errorf("list changetransferpolicies: %w", err)
	}
	return nil
}

type testLifecycle struct {
	ctx  context.Context //nolint:containedctx // stands in for the server-lifetime context passed to Start
	stop func()
}

func newTestLifecycle() testLifecycle {
	ctx, cancel := context.WithCancel(context.Background())
	return testLifecycle{
		ctx:  ctx,
		stop: cancel,
	}
}

var _ = Describe("WebhookReceiver miss retry", func() {
	var lc testLifecycle

	BeforeEach(func() {
		lc = newTestLifecycle()
		metrics.WebhookMissRetryPending.Set(0)
	})

	AfterEach(func() {
		lc.stop()
		// Allow in-flight retries to release the pending counter/gauge after cancel.
		Eventually(func() float64 {
			return testutil.ToFloat64(metrics.WebhookMissRetryPending)
		}, 2*time.Second, 10*time.Millisecond).Should(Equal(0.0))
	})

	It("enqueues immediately when a CTP matches on the first lookup", func() {
		ctp := newCTP("ctp-match")
		enqueues := &enqueueRecorder{}
		wr := &WebhookReceiver{
			baseCtx:    lc.ctx,
			k8sClient:  newFakeClient(ctp),
			enqueueCTP: enqueues.enqueue,
		}

		rec := postGitHubPush(wr, testShaA)
		Expect(rec.Code).To(Equal(http.StatusNoContent))
		Expect(enqueues.count()).To(Equal(1))
		ns, name := enqueues.last()
		Expect(ns).To(Equal(testNamespace))
		Expect(name).To(Equal("ctp-match"))
		Expect(testutil.ToFloat64(metrics.WebhookMissRetryPending)).To(Equal(0.0))
	})

	It("retries asynchronously and enqueues when a CTP appears after the initial miss", func() {
		enqueues := &enqueueRecorder{}
		cl := newFakeClient()
		wr := &WebhookReceiver{
			baseCtx:        lc.ctx,
			k8sClient:      cl,
			enqueueCTP:     enqueues.enqueue,
			retryTimeout:   2 * time.Second,
			retryBaseDelay: 20 * time.Millisecond,
			retryMaxDelay:  50 * time.Millisecond,
			retryFactor:    2.0,
		}

		rec := postGitHubPush(wr, testShaA)
		Expect(rec.Code).To(Equal(http.StatusNoContent))
		Expect(enqueues.count()).To(Equal(0))

		Eventually(func() float64 {
			return testutil.ToFloat64(metrics.WebhookMissRetryPending)
		}, time.Second, 10*time.Millisecond).Should(Equal(1.0))

		ctp := newCTP("ctp-late")
		Expect(cl.Create(context.Background(), ctp)).To(Succeed())

		Eventually(func() int {
			return enqueues.count()
		}, 2*time.Second, 20*time.Millisecond).Should(Equal(1))
		ns, name := enqueues.last()
		Expect(ns).To(Equal(testNamespace))
		Expect(name).To(Equal("ctp-late"))

		Eventually(func() float64 {
			return testutil.ToFloat64(metrics.WebhookMissRetryPending)
		}, time.Second, 10*time.Millisecond).Should(Equal(0.0))
	})

	It("does not enqueue when no CTP appears before the retry timeout", func() {
		enqueues := &enqueueRecorder{}
		wr := &WebhookReceiver{
			baseCtx:        lc.ctx,
			k8sClient:      newFakeClient(),
			enqueueCTP:     enqueues.enqueue,
			retryTimeout:   150 * time.Millisecond,
			retryBaseDelay: 20 * time.Millisecond,
			retryMaxDelay:  40 * time.Millisecond,
			retryFactor:    2.0,
		}

		rec := postGitHubPush(wr, testShaA)
		Expect(rec.Code).To(Equal(http.StatusNoContent))

		Consistently(func() int {
			return enqueues.count()
		}, 250*time.Millisecond, 20*time.Millisecond).Should(Equal(0))

		Eventually(func() float64 {
			return testutil.ToFloat64(metrics.WebhookMissRetryPending)
		}, time.Second, 10*time.Millisecond).Should(Equal(0.0))
	})

	It("does not enqueue or async-retry when multiple CTPs match the same sha", func() {
		ctp1 := newCTP("ctp-one")
		ctp1.Status.Active.Hydrated.Sha = testShaB
		ctp2 := newCTP("ctp-two")
		ctp2.Status.Active.Hydrated.Sha = testShaB
		enqueues := &enqueueRecorder{}
		wr := &WebhookReceiver{
			baseCtx:        lc.ctx,
			k8sClient:      newFakeClient(ctp1, ctp2),
			enqueueCTP:     enqueues.enqueue,
			retryTimeout:   200 * time.Millisecond,
			retryBaseDelay: 20 * time.Millisecond,
			retryMaxDelay:  40 * time.Millisecond,
			retryFactor:    2.0,
		}

		rec := postGitHubPush(wr, testShaA)
		Expect(rec.Code).To(Equal(http.StatusNoContent))
		Expect(enqueues.count()).To(Equal(0))
		Expect(testutil.ToFloat64(metrics.WebhookMissRetryPending)).To(Equal(0.0))

		Consistently(func() int {
			return enqueues.count()
		}, 150*time.Millisecond, 20*time.Millisecond).Should(Equal(0))
	})

	It("retries after transient list failures and enqueues when lookup succeeds", func() {
		ctp := newCTP("ctp-flaky")
		enqueues := &enqueueRecorder{}
		// Fail the sync lookup and the first deferred attempt, then succeed.
		flaky := &flakyListClient{Client: newFakeClient(ctp), failuresLeft: 2}
		wr := &WebhookReceiver{
			baseCtx:        lc.ctx,
			k8sClient:      flaky,
			enqueueCTP:     enqueues.enqueue,
			retryTimeout:   2 * time.Second,
			retryBaseDelay: 20 * time.Millisecond,
			retryMaxDelay:  50 * time.Millisecond,
			retryFactor:    2.0,
		}

		rec := postGitHubPush(wr, testShaA)
		Expect(rec.Code).To(Equal(http.StatusNoContent))
		Expect(enqueues.count()).To(Equal(0))

		Eventually(func() int {
			return enqueues.count()
		}, 2*time.Second, 20*time.Millisecond).Should(Equal(1))
		ns, name := enqueues.last()
		Expect(ns).To(Equal(testNamespace))
		Expect(name).To(Equal("ctp-flaky"))

		Eventually(func() float64 {
			return testutil.ToFloat64(metrics.WebhookMissRetryPending)
		}, time.Second, 10*time.Millisecond).Should(Equal(0.0))
	})

	It("returns 204 and drops additional retries when pending miss retries are at capacity", func() {
		enqueues := &enqueueRecorder{}
		// Client that never matches so retries stay in flight until cancelled/timeout.
		wr := &WebhookReceiver{
			baseCtx:           lc.ctx,
			k8sClient:         newFakeClient(),
			enqueueCTP:        enqueues.enqueue,
			maxPendingRetries: 1,
			retryTimeout:      5 * time.Second,
			retryBaseDelay:    50 * time.Millisecond,
			retryMaxDelay:     100 * time.Millisecond,
			retryFactor:       2.0,
		}

		rec1 := postGitHubPush(wr, testShaA)
		Expect(rec1.Code).To(Equal(http.StatusNoContent))

		Eventually(func() float64 {
			return testutil.ToFloat64(metrics.WebhookMissRetryPending)
		}, time.Second, 10*time.Millisecond).Should(Equal(1.0))

		rec2 := postGitHubPush(wr, testShaB)
		Expect(rec2.Code).To(Equal(http.StatusNoContent))
		// Still only one in-flight retry; second was dropped.
		Expect(testutil.ToFloat64(metrics.WebhookMissRetryPending)).To(Equal(1.0))
		Expect(enqueues.count()).To(Equal(0))
	})
})

var _ = Describe("WebhookReceiver dry gate routing", func() {
	var (
		lc    testLifecycle
		ctps  *enqueueRecorder
		gates *enqueueRecorder
	)

	newReceiver := func(objs ...client.Object) *WebhookReceiver {
		return &WebhookReceiver{
			baseCtx:        lc.ctx,
			k8sClient:      newFakeClient(objs...),
			enqueueCTP:     ctps.enqueue,
			enqueueDryGate: gates.enqueue,
			retryTimeout:   200 * time.Millisecond,
			retryBaseDelay: 20 * time.Millisecond,
			retryMaxDelay:  40 * time.Millisecond,
			retryFactor:    2.0,
		}
	}

	BeforeEach(func() {
		lc = newTestLifecycle()
		ctps = &enqueueRecorder{}
		gates = &enqueueRecorder{}
		metrics.WebhookMissRetryPending.Set(0)
	})

	AfterEach(func() {
		lc.stop()
		Eventually(func() float64 {
			return testutil.ToFloat64(metrics.WebhookMissRetryPending)
		}, 2*time.Second, 10*time.Millisecond).Should(Equal(0.0))
	})

	It("enqueues the gate when its dry branch is pushed", func() {
		wr := newReceiver(newDryGate("gate"))

		rec := postGitHubPushForRef(wr, testShaA, "refs/heads/main")
		Expect(rec.Code).To(Equal(http.StatusNoContent))
		Expect(gates.names()).To(Equal([]string{"gate"}))
		ns, _ := gates.last()
		Expect(ns).To(Equal(testNamespace))
		Expect(ctps.count()).To(Equal(0))
		// A delivery that woke a gate was handled; nothing is left to retry.
		Expect(testutil.ToFloat64(metrics.WebhookMissRetryPending)).To(Equal(0.0))
	})

	It("enqueues the gate when one of its environment refs, which are branches, is pushed", func() {
		wr := newReceiver(newDryGate("gate"))

		rec := postGitHubPushForRef(wr, testShaB, "refs/heads/promoter/dry/environment/prod")
		Expect(rec.Code).To(Equal(http.StatusNoContent))
		Expect(gates.names()).To(Equal([]string{"gate"}))
		Expect(ctps.count()).To(Equal(0))
	})

	It("enqueues every gate that reads the pushed ref", func() {
		other := newDryGate("other-branch")
		other.Spec.DrySource.Branch = "release"
		wr := newReceiver(newDryGate("gate-one"), newDryGate("gate-two"), other)

		rec := postGitHubPushForRef(wr, testShaA, "refs/heads/main")
		Expect(rec.Code).To(Equal(http.StatusNoContent))
		Expect(gates.names()).To(ConsistOf("gate-one", "gate-two"))
	})

	It("does not enqueue a gate for a ref it does not read, even at a SHA it observed", func() {
		wr := newReceiver(newDryGate("gate"))

		for _, ref := range []string{"refs/heads/feature", "refs/tags/v1.0.0", "refs/tags/promoter/dry/environment/dev", "refs/heads/environment/dev", "refs/tags/main"} {
			rec := postGitHubPushForRef(wr, testShaA, ref)
			Expect(rec.Code).To(Equal(http.StatusNoContent))
		}
		Consistently(gates.count, 150*time.Millisecond, 20*time.Millisecond).Should(Equal(0))
	})

	It("does not enqueue a gate for a SHA it did not observe", func() {
		wr := newReceiver(newDryGate("gate"))

		rec := postGitHubPushForRef(wr, "cccccccccccccccccccccccccccccccccccccccc", "refs/heads/main")
		Expect(rec.Code).To(Equal(http.StatusNoContent))
		Consistently(gates.count, 150*time.Millisecond, 20*time.Millisecond).Should(Equal(0))
	})

	It("does not retry a tag push that nothing reads, and does not take it for a delivery it gave up on", func() {
		wr := newReceiver(newDryGate("gate"))
		wr.retryTimeout = 30 * time.Second

		By("A release tag, and a push of a gate's own environment ref that the gate has recorded already")
		for _, ref := range []string{"refs/tags/v1.2.3", "refs/heads/promoter/dry/environment/dev"} {
			found, retryable, err := wr.tryLookupAndEnqueue(lc.ctx, "cccccccccccccccccccccccccccccccccccccccc", ref, "test")
			Expect(err).NotTo(HaveOccurred())
			Expect(found).To(BeFalse())
			Expect(retryable).To(BeFalse(), "nothing reads %s, and nothing will", ref)

			rec := postGitHubPushForRef(wr, "cccccccccccccccccccccccccccccccccccccccc", ref)
			Expect(rec.Code).To(Equal(http.StatusNoContent))
			Expect(testutil.ToFloat64(metrics.WebhookMissRetryPending)).To(Equal(0.0))
		}
		Expect(gates.count()).To(Equal(0))
		Expect(ctps.count()).To(Equal(0))

		By("Still retrying a branch push that nothing reads yet")
		found, retryable, err := wr.tryLookupAndEnqueue(lc.ctx, "cccccccccccccccccccccccccccccccccccccccc", "refs/heads/main", "test")
		Expect(err).NotTo(HaveOccurred())
		Expect(found).To(BeFalse())
		Expect(retryable).To(BeTrue())
	})

	It("stops retrying a tag push once a lookup that works finds nothing that reads it", func() {
		wr := newReceiver(newDryGate("gate"))
		// The lookup of gates fails once, which is worth a retry. The retry finds that nothing reads the tag.
		wr.k8sClient = &flakyListClient{Client: wr.k8sClient, failuresLeft: 1}
		wr.retryTimeout = 30 * time.Second

		rec := postGitHubPushForRef(wr, "cccccccccccccccccccccccccccccccccccccccc", "refs/tags/v1.2.3")
		Expect(rec.Code).To(Equal(http.StatusNoContent))
		Eventually(func() float64 {
			return testutil.ToFloat64(metrics.WebhookMissRetryPending)
		}, 2*time.Second, 10*time.Millisecond).Should(Equal(0.0), "the retry must not wait out its timeout")
		Expect(gates.count()).To(Equal(0))
		Expect(ctps.count()).To(Equal(0))
	})

	It("enqueues the gate on a retry when its status catches up after the push", func() {
		// Two pushes in quick succession: the second arrives before the gate has recorded the first.
		gate := newDryGate("gate")
		gate.Status.Dry.Sha = "cccccccccccccccccccccccccccccccccccccccc"
		wr := newReceiver(gate)
		wr.retryTimeout = 2 * time.Second

		rec := postGitHubPushForRef(wr, "dddddddddddddddddddddddddddddddddddddddd", "refs/heads/main")
		Expect(rec.Code).To(Equal(http.StatusNoContent))
		Expect(gates.count()).To(Equal(0))

		gate.Status.Dry.Sha = "dddddddddddddddddddddddddddddddddddddddd"
		Expect(wr.k8sClient.Update(lc.ctx, gate)).To(Succeed())

		Eventually(gates.names, 2*time.Second, 20*time.Millisecond).Should(Equal([]string{"gate"}))
	})

	It("still enqueues the ChangeTransferPolicy for a hydrated push when gates exist", func() {
		ctp := newCTP("ctp-match")
		ctp.Status.Proposed.Hydrated.Sha = testShaB
		ctp.Status.Active.Hydrated.Sha = testShaB
		gate := newDryGate("gate")
		gate.Status.Environments = nil
		wr := newReceiver(gate, ctp)

		rec := postGitHubPushForRef(wr, testShaB, testProposedRef)
		Expect(rec.Code).To(Equal(http.StatusNoContent))
		Expect(ctps.names()).To(Equal([]string{"ctp-match"}))
		Expect(gates.count()).To(Equal(0))
	})
})

var _ = Describe("parseWebhookPush for Bitbucket Cloud", func() {
	payload := func(change map[string]any) []byte {
		b, err := json.Marshal(map[string]any{
			"actor": map[string]any{"display_name": "test-user"},
			"push":  map[string]any{"changes": []any{change}},
		})
		Expect(err).NotTo(HaveOccurred())
		return b
	}
	side := func(refType, name, hash string) map[string]any {
		return map[string]any{"type": refType, "name": name, "target": map[string]any{"hash": hash}}
	}

	It("reports a branch push as a refs/heads ref", func() {
		before, ref := parseWebhookPush(ProviderBitbucketCloud, payload(map[string]any{
			"old": side("branch", "main", testShaA),
			"new": side("branch", "main", testShaB),
		}))
		Expect(before).To(Equal(testShaA))
		Expect(ref).To(Equal("refs/heads/main"))
	})

	It("reports a tag push as a refs/tags ref", func() {
		before, ref := parseWebhookPush(ProviderBitbucketCloud, payload(map[string]any{
			"old": side("tag", "env/prod", testShaA),
			"new": side("tag", "env/prod", testShaB),
		}))
		Expect(before).To(Equal(testShaA))
		Expect(ref).To(Equal("refs/tags/env/prod"))
	})

	It("uses the old side when the ref was deleted", func() {
		before, ref := parseWebhookPush(ProviderBitbucketCloud, payload(map[string]any{
			"old": side("tag", "env/prod", testShaA),
			"new": nil,
		}))
		Expect(before).To(Equal(testShaA))
		Expect(ref).To(Equal("refs/tags/env/prod"))
	})
})
