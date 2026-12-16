package utils_test

import (
	"context"
	"errors"
	"strings"
	"time"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/settings"
	"github.com/argoproj-labs/gitops-promoter/internal/types/conditions"
	"github.com/argoproj-labs/gitops-promoter/internal/types/constants"
	"github.com/argoproj-labs/gitops-promoter/internal/utils"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

var _ = BeforeEach(func() {
	settings.ResetControllerInstanceIDForTest()
	settings.SetControllerInstanceIDForTest(nil)
})

var _ = AfterEach(func() {
	settings.ResetControllerInstanceIDForTest()
})

var (
	_ utils.PromoterResource = &promoterv1alpha1.PromotionStrategy{}
	_ utils.PromoterResource = &promoterv1alpha1.ChangeTransferPolicy{}
	_ utils.PromoterResource = &promoterv1alpha1.CommitStatus{}
	_ utils.PromoterResource = &promoterv1alpha1.PullRequest{}
	_ utils.PromoterResource = &promoterv1alpha1.ScmProvider{}
	_ utils.PromoterResource = &promoterv1alpha1.ClusterScmProvider{}
	_ utils.PromoterResource = &promoterv1alpha1.GitRepository{}
	_ utils.PromoterResource = &promoterv1alpha1.TimedCommitStatus{}
	_ utils.PromoterResource = &promoterv1alpha1.ScheduledCommitStatus{}
	_ utils.PromoterResource = &promoterv1alpha1.GitCommitStatus{}
	_ utils.PromoterResource = &promoterv1alpha1.WebRequestCommitStatus{}
	_ utils.PromoterResource = &promoterv1alpha1.ArgoCDCommitStatus{}
	_ utils.PromoterResource = &promoterv1alpha1.ControllerConfiguration{}
)

var _ = Describe("test rendering a template", func() {
	tests := map[string]struct {
		testdata []promoterv1alpha1.ChangeRequestPolicyCommitStatusPhase
		result   bool
	}{
		"all success": {
			testdata: []promoterv1alpha1.ChangeRequestPolicyCommitStatusPhase{
				{Key: "test1", Phase: string(promoterv1alpha1.CommitPhaseSuccess)},
				{Key: "test1", Phase: string(promoterv1alpha1.CommitPhaseSuccess)},
				{Key: "test1", Phase: string(promoterv1alpha1.CommitPhaseSuccess)},
			},
			result: true,
		},
		"one pending": {
			testdata: []promoterv1alpha1.ChangeRequestPolicyCommitStatusPhase{
				{Key: "test1", Phase: string(promoterv1alpha1.CommitPhaseSuccess)},
				{Key: "test1", Phase: string(promoterv1alpha1.CommitPhasePending)},
				{Key: "test1", Phase: string(promoterv1alpha1.CommitPhaseSuccess)},
			},
			result: false,
		},
		"one failure": {
			testdata: []promoterv1alpha1.ChangeRequestPolicyCommitStatusPhase{
				{Key: "test1", Phase: string(promoterv1alpha1.CommitPhaseSuccess)},
				{Key: "test1", Phase: string(promoterv1alpha1.CommitPhaseFailure)},
				{Key: "test1", Phase: string(promoterv1alpha1.CommitPhaseSuccess)},
			},
			result: false,
		},
	}

	for name, test := range tests {
		It(name, func() {
			result := utils.AreCommitStatusesPassing(test.testdata)
			Expect(result).To(Equal(test.result))
		})
	}
})

var _ = Describe("InheritNotReadyConditionFromObjects", func() {
	var (
		parent    *promoterv1alpha1.PromotionStrategy
		child1    *promoterv1alpha1.CommitStatus
		child2    *promoterv1alpha1.CommitStatus
		childObjs []*promoterv1alpha1.CommitStatus
	)

	BeforeEach(func() {
		parent = &promoterv1alpha1.PromotionStrategy{
			Kind: "PromotionStrategy",
			Name: "parent", Generation: 1,
		}
		child1 = &promoterv1alpha1.CommitStatus{
			Kind: "CommitStatus",
			Name: "child1", Generation: 1,
		}
		child2 = &promoterv1alpha1.CommitStatus{
			Kind: "CommitStatus",
			Name: "child2", Generation: 1,
		}
		childObjs = []*promoterv1alpha1.CommitStatus{child2, child1} // Intentionally out of order to test sorting
	})

	It("should not modify parent Ready condition if all children are Ready", func() {
		meta.SetStatusCondition(child1.GetConditions(), metav1.Condition{
			Type:               string(conditions.Ready),
			Status:             metav1.ConditionTrue,
			ObservedGeneration: 1,
		})
		meta.SetStatusCondition(child2.GetConditions(), metav1.Condition{
			Type:               string(conditions.Ready),
			Status:             metav1.ConditionTrue,
			ObservedGeneration: 1,
		})
		meta.SetStatusCondition(parent.GetConditions(), metav1.Condition{
			Type:   string(conditions.Ready),
			Status: metav1.ConditionFalse,
		})

		utils.InheritNotReadyConditionFromObjects(parent, conditions.CommitStatusesNotReady, childObjs...)

		Expect(meta.FindStatusCondition(*parent.GetConditions(), string(conditions.Ready)).Status).To(Equal(metav1.ConditionFalse))
	})

	It("should set parent Ready condition to False if any child is not Ready", func() {
		meta.SetStatusCondition(child1.GetConditions(), metav1.Condition{
			Type:               string(conditions.Ready),
			Status:             metav1.ConditionTrue,
			ObservedGeneration: 1,
		})
		meta.SetStatusCondition(child2.GetConditions(), metav1.Condition{
			Type:               string(conditions.Ready),
			Status:             metav1.ConditionFalse,
			Reason:             "NotReady",
			Message:            "Child is not ready",
			ObservedGeneration: 1,
		})

		utils.InheritNotReadyConditionFromObjects(parent, conditions.CommitStatusesNotReady, childObjs...)

		readyCondition := meta.FindStatusCondition(*parent.GetConditions(), string(conditions.Ready))
		Expect(readyCondition.Status).To(Equal(metav1.ConditionFalse))
		Expect(readyCondition.Message).To(Equal(`CommitStatus "child2" is not Ready because "NotReady": Child is not ready`))
	})

	It("should set parent Ready condition to False if a child Ready condition is missing", func() {
		meta.SetStatusCondition(child1.GetConditions(), metav1.Condition{
			Type:               string(conditions.Ready),
			Status:             metav1.ConditionTrue,
			ObservedGeneration: 1,
		})
		// child2 has no Ready condition

		utils.InheritNotReadyConditionFromObjects(parent, conditions.CommitStatusesNotReady, childObjs...)

		readyCondition := meta.FindStatusCondition(*parent.GetConditions(), string(conditions.Ready))
		Expect(readyCondition.Status).To(Equal(metav1.ConditionUnknown))
		Expect(readyCondition.Message).To(Equal(`CommitStatus "child2" Ready condition is missing`))
	})

	It("should set parent Ready condition to False if a child Ready condition is outdated", func() {
		meta.SetStatusCondition(child1.GetConditions(), metav1.Condition{
			Type:               string(conditions.Ready),
			Status:             metav1.ConditionTrue,
			ObservedGeneration: 1,
		})
		meta.SetStatusCondition(child2.GetConditions(), metav1.Condition{
			Type:               string(conditions.Ready),
			Status:             metav1.ConditionTrue,
			ObservedGeneration: 0, // Simulate outdated condition
		})

		utils.InheritNotReadyConditionFromObjects(parent, conditions.CommitStatusesNotReady, childObjs...)

		readyCondition := meta.FindStatusCondition(*parent.GetConditions(), string(conditions.Ready))
		Expect(readyCondition.Status).To(Equal(metav1.ConditionUnknown))
		Expect(readyCondition.Message).To(Equal(`CommitStatus "child2" Ready condition is not up to date`))
	})

	It("should always take the first not ready condition, ordered alphabetically by child name", func() {
		meta.SetStatusCondition(child1.GetConditions(), metav1.Condition{
			Type:               string(conditions.Ready),
			Status:             metav1.ConditionFalse,
			Reason:             "NotReady1",
			Message:            "Child1 is not ready",
			ObservedGeneration: 1,
		})
		meta.SetStatusCondition(child2.GetConditions(), metav1.Condition{
			Type:               string(conditions.Ready),
			Status:             metav1.ConditionFalse,
			Reason:             "NotReady2",
			Message:            "Child2 is not ready",
			ObservedGeneration: 1,
		})

		utils.InheritNotReadyConditionFromObjects(parent, conditions.CommitStatusesNotReady, childObjs...)

		readyCondition := meta.FindStatusCondition(*parent.GetConditions(), string(conditions.Ready))
		Expect(readyCondition.Status).To(Equal(metav1.ConditionFalse))
		Expect(readyCondition.Message).To(Equal(`CommitStatus "child1" is not Ready because "NotReady1": Child1 is not ready`))
	})
})

const testFieldOwner = constants.PromotionStrategyControllerFieldOwner

var _ = Describe("HandleReconciliationResult panic recovery", func() {
	var (
		ctx      context.Context
		obj      *promoterv1alpha1.PromotionStrategy
		recorder events.EventRecorder
		scheme   *runtime.Scheme
	)

	BeforeEach(func() {
		ctx = context.Background()
		obj = &promoterv1alpha1.PromotionStrategy{
			Kind:       "PromotionStrategy",
			APIVersion: "promoter.argoproj.io/v1alpha1",
			Name:       "test-strategy",
			Namespace:  "default",
			Generation: 1,
		}
		scheme = runtime.NewScheme()
		_ = promoterv1alpha1.AddToScheme(scheme)
		recorder = events.NewFakeRecorder(10)
	})

	It("should recover from panic and convert it to an error", func() {
		var err error
		// We use fakeclient here since it's virtually impossible to trigger a panic otherwise. Don't spread
		// this use to other tests if at all avoidable.
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(obj).Build()

		// This function will panic, and HandleReconciliationResult should recover from it
		func() {
			defer utils.HandleReconciliationResult(ctx, metav1.Now().Time, obj, fakeClient, recorder, testFieldOwner, nil, &err, nil)
			panic("test panic message")
		}()

		// The panic should have been caught and converted to an error
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("panic in reconciliation"))
		Expect(err.Error()).To(ContainSubstring("test panic message"))
	})

	It("should handle normal errors without panicking", func() {
		var err error
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(obj).Build()

		// Create the object in the fake client so the SSA status apply can target it
		Expect(fakeClient.Create(ctx, obj)).To(Succeed())

		// This function will return an error normally
		func() {
			defer utils.HandleReconciliationResult(ctx, metav1.Now().Time, obj, fakeClient, recorder, testFieldOwner, nil, &err, nil)
			err = errors.New("test error message")
		}()

		// The error should be preserved
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("test error message"))
	})

	It("should stamp status.instanceID from settings.ControllerInstanceID", func() {
		var err error
		const instanceID = "wave-0"
		settings.SetControllerInstanceIDForTest(ptr.To(instanceID))
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(obj).Build()
		Expect(fakeClient.Create(ctx, obj)).To(Succeed())

		func() {
			defer utils.HandleReconciliationResult(ctx, metav1.Now().Time, obj, fakeClient, recorder, testFieldOwner, nil, &err, nil)
		}()

		Expect(err).NotTo(HaveOccurred())
		updated := &promoterv1alpha1.PromotionStrategy{}
		Expect(fakeClient.Get(ctx, client.ObjectKeyFromObject(obj), updated)).To(Succeed())
		Expect(updated.Status.InstanceID).NotTo(BeNil())
		Expect(*updated.Status.InstanceID).To(Equal(instanceID))
	})

	It("should handle successful reconciliation without error", func() {
		var err error
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(obj).Build()

		// Create the object in the fake client so the SSA status apply can target it
		Expect(fakeClient.Create(ctx, obj)).To(Succeed())

		// This function will complete successfully
		func() {
			defer utils.HandleReconciliationResult(ctx, metav1.Now().Time, obj, fakeClient, recorder, testFieldOwner, nil, &err, nil)
			// No error or panic
		}()

		// No error should be set
		Expect(err).ToNot(HaveOccurred())

		// The helper must stamp status.observedGeneration so consumers can detect stale
		// status writes; SSA with ForceOwnership has no optimistic-concurrency guard.
		updated := &promoterv1alpha1.PromotionStrategy{}
		Expect(fakeClient.Get(ctx, client.ObjectKeyFromObject(obj), updated)).To(Succeed())
		Expect(updated.Status.ObservedGeneration).To(Equal(obj.Generation))
	})

	It("should clear result when panic occurs with a non-nil result", func() {
		var err error
		result := reconcile.Result{RequeueAfter: 5 * time.Second}
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(obj).Build()

		func() {
			defer utils.HandleReconciliationResult(ctx, metav1.Now().Time, obj, fakeClient, recorder, testFieldOwner, &result, &err, nil)
			panic("test panic message")
		}()

		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("panic in reconciliation"))
		// result must be zeroed so the caller doesn't return both a requeue and an error
		Expect(result).To(Equal(reconcile.Result{}))
	})

	It("should clear result when status apply fails", func() {
		var err error
		result := reconcile.Result{RequeueAfter: 5 * time.Second}
		// Intercept all status patches to force them to fail. Mirrors an apiserver rejecting
		// the SSA patch (e.g. schema validation, RBAC, or similar terminal failure).
		fakeClient := fake.NewClientBuilder().
			WithScheme(scheme).
			WithStatusSubresource(obj).
			WithInterceptorFuncs(interceptor.Funcs{
				SubResourcePatch: func(_ context.Context, _ client.Client, _ string, _ client.Object, _ client.Patch, _ ...client.SubResourcePatchOption) error {
					return apierrors.NewInternalError(errors.New("simulated status apply failure"))
				},
			}).
			Build()
		Expect(fakeClient.Create(ctx, obj)).To(Succeed())

		func() {
			defer utils.HandleReconciliationResult(ctx, metav1.Now().Time, obj, fakeClient, recorder, testFieldOwner, &result, &err, nil)
			// No error or panic — HandleReconciliationResult will try (and fail) to apply status.
		}()

		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("failed to apply"))
		// result must be zeroed so the caller doesn't return both a requeue and an error
		Expect(result).To(Equal(reconcile.Result{}))
	})

	It("should preserve result when reconciliation succeeds and status apply succeeds", func() {
		var err error
		result := reconcile.Result{RequeueAfter: 5 * time.Second}
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(obj).Build()
		Expect(fakeClient.Create(ctx, obj)).To(Succeed())

		func() {
			defer utils.HandleReconciliationResult(ctx, metav1.Now().Time, obj, fakeClient, recorder, testFieldOwner, &result, &err, nil)
			// No error or panic
		}()

		Expect(err).ToNot(HaveOccurred())
		// result should be untouched — HandleReconciliationResult only clears it on error
		Expect(result).To(Equal(reconcile.Result{RequeueAfter: 5 * time.Second}))
	})

	It("should skip fallback when object has been deleted (NotFound)", func() {
		var err error
		fakeClient := fake.NewClientBuilder().
			WithScheme(scheme).
			WithStatusSubresource(obj).
			WithInterceptorFuncs(interceptor.Funcs{
				SubResourcePatch: func(_ context.Context, _ client.Client, _ string, _ client.Object, _ client.Patch, _ ...client.SubResourcePatchOption) error {
					return apierrors.NewNotFound(
						schema.GroupResource{Group: "promoter.argoproj.io", Resource: "promotionstrategies"},
						obj.GetName(),
					)
				},
			}).
			Build()

		func() {
			defer utils.HandleReconciliationResult(ctx, metav1.Now().Time, obj, fakeClient, recorder, testFieldOwner, nil, &err, nil)
			// No reconciliation error; the status apply returns NotFound.
		}()

		// NotFound on status apply is treated as "object deleted concurrently", not an error.
		Expect(err).ToNot(HaveOccurred())
	})
})

var _ = Describe("HandleReconciliationResult event emission", func() {
	var (
		ctx        context.Context
		obj        *promoterv1alpha1.PromotionStrategy
		recorder   *events.FakeRecorder
		scheme     *runtime.Scheme
		fakeClient client.Client
	)

	BeforeEach(func() {
		ctx = context.Background()
		obj = &promoterv1alpha1.PromotionStrategy{
			Kind:       "PromotionStrategy",
			APIVersion: "promoter.argoproj.io/v1alpha1",
			Name:       "test-strategy",
			Namespace:  "default",
			Generation: 1,
		}
		scheme = runtime.NewScheme()
		_ = promoterv1alpha1.AddToScheme(scheme)
		recorder = events.NewFakeRecorder(10)
		fakeClient = fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(obj).Build()
		Expect(fakeClient.Create(ctx, obj)).To(Succeed())
	})

	drainEvents := func() []string {
		var drained []string
		for {
			select {
			case e := <-recorder.Events:
				drained = append(drained, e)
			default:
				return drained
			}
		}
	}

	Context("When the status apply succeeds", func() {
		It("emits an event when there is no previous Ready condition", func() {
			var err error
			func() {
				defer utils.HandleReconciliationResult(ctx, metav1.Now().Time, obj, fakeClient, recorder, testFieldOwner, nil, &err, nil)
			}()

			emitted := drainEvents()
			Expect(emitted).To(HaveLen(1))
			Expect(emitted[0]).To(ContainSubstring(string(conditions.ReconciliationSuccess)))
		})

		It("does not emit an event when the Ready condition did not transition", func() {
			var err error
			previousReady := &metav1.Condition{
				Type:    string(conditions.Ready),
				Status:  metav1.ConditionTrue,
				Reason:  string(conditions.ReconciliationSuccess),
				Message: "Reconciliation successful",
			}
			func() {
				defer utils.HandleReconciliationResult(ctx, metav1.Now().Time, obj, fakeClient, recorder, testFieldOwner, nil, &err, &previousReady)
			}()

			Expect(drainEvents()).To(BeEmpty())
		})

		It("emits a Warning event when the Ready condition transitions from True to False", func() {
			var err error
			previousReady := &metav1.Condition{
				Type:    string(conditions.Ready),
				Status:  metav1.ConditionTrue,
				Reason:  string(conditions.ReconciliationSuccess),
				Message: "Reconciliation successful",
			}
			func() {
				defer utils.HandleReconciliationResult(ctx, metav1.Now().Time, obj, fakeClient, recorder, testFieldOwner, nil, &err, &previousReady)
				err = errors.New("something broke")
			}()

			emitted := drainEvents()
			Expect(emitted).To(HaveLen(1))
			Expect(emitted[0]).To(ContainSubstring("Warning"))
			Expect(emitted[0]).To(ContainSubstring(string(conditions.ReconciliationError)))
		})

		It("does not emit an event when reconciliation keeps failing with the same reason", func() {
			var err error
			// Message intentionally differs from what this reconcile will produce: message-only
			// changes are not transitions, because failure messages often vary per attempt.
			previousReady := &metav1.Condition{
				Type:    string(conditions.Ready),
				Status:  metav1.ConditionFalse,
				Reason:  string(conditions.ReconciliationError),
				Message: "Reconciliation failed: previous attempt",
			}
			func() {
				defer utils.HandleReconciliationResult(ctx, metav1.Now().Time, obj, fakeClient, recorder, testFieldOwner, nil, &err, &previousReady)
				err = errors.New("something broke again")
			}()

			Expect(drainEvents()).To(BeEmpty())
		})

		It("captures previousReady late, after the defer is registered", func() {
			var err error
			var previousReady *metav1.Condition
			func() {
				// The defer is registered while previousReady is still nil, mirroring how
				// controllers register the defer before calling RemoveReadyCondition.
				defer utils.HandleReconciliationResult(ctx, metav1.Now().Time, obj, fakeClient, recorder, testFieldOwner, nil, &err, &previousReady)
				previousReady = &metav1.Condition{
					Type:    string(conditions.Ready),
					Status:  metav1.ConditionTrue,
					Reason:  string(conditions.ReconciliationSuccess),
					Message: "Reconciliation successful",
				}
			}()

			Expect(drainEvents()).To(BeEmpty())
		})
	})

	Context("When the status apply fails", func() {
		It("emits the fallback Ready condition, not the in-memory success, when only the conditions-only apply succeeds", func() {
			var err error
			// Fail the first (full) status apply and let the second (conditions-only fallback)
			// succeed. The persisted condition is then Ready=False/ReconciliationError even
			// though the reconcile itself succeeded in memory.
			patchCalls := 0
			failFirstPatchClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithStatusSubresource(obj).
				WithInterceptorFuncs(interceptor.Funcs{
					SubResourcePatch: func(ctx context.Context, c client.Client, subResourceName string, o client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
						patchCalls++
						if patchCalls == 1 {
							return apierrors.NewInternalError(errors.New("simulated full status apply failure"))
						}
						return c.Status().Patch(ctx, o, patch, opts...)
					},
				}).
				Build()
			// obj was already created in the shared fakeClient by BeforeEach; clear the
			// ResourceVersion so it can be created in this spec-local client too.
			obj.ResourceVersion = ""
			Expect(failFirstPatchClient.Create(ctx, obj)).To(Succeed())

			previousReady := &metav1.Condition{
				Type:    string(conditions.Ready),
				Status:  metav1.ConditionTrue,
				Reason:  string(conditions.ReconciliationSuccess),
				Message: "Reconciliation successful",
			}
			func() {
				defer utils.HandleReconciliationResult(ctx, metav1.Now().Time, obj, failFirstPatchClient, recorder, testFieldOwner, nil, &err, &previousReady)
				// No reconcile error; the full status apply fails, the fallback succeeds.
			}()

			Expect(err).To(HaveOccurred())
			emitted := drainEvents()
			Expect(emitted).To(HaveLen(1))
			Expect(emitted[0]).To(ContainSubstring("Warning"))
			Expect(emitted[0]).To(ContainSubstring(string(conditions.ReconciliationError)))
			Expect(emitted[0]).NotTo(ContainSubstring(string(conditions.ReconciliationSuccess)))
		})

		It("does not emit an event when nothing was persisted", func() {
			var err error
			// Both the full apply and the conditions-only fallback fail: the object still has
			// its old Ready condition, so no event should announce a state that never landed.
			alwaysFailClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithStatusSubresource(obj).
				WithInterceptorFuncs(interceptor.Funcs{
					SubResourcePatch: func(_ context.Context, _ client.Client, _ string, _ client.Object, _ client.Patch, _ ...client.SubResourcePatchOption) error {
						return apierrors.NewInternalError(errors.New("simulated status apply failure"))
					},
				}).
				Build()
			// obj was already created in the shared fakeClient by BeforeEach; clear the
			// ResourceVersion so it can be created in this spec-local client too.
			obj.ResourceVersion = ""
			Expect(alwaysFailClient.Create(ctx, obj)).To(Succeed())

			func() {
				defer utils.HandleReconciliationResult(ctx, metav1.Now().Time, obj, alwaysFailClient, recorder, testFieldOwner, nil, &err, nil)
			}()

			Expect(err).To(HaveOccurred())
			Expect(drainEvents()).To(BeEmpty())
		})
	})
})

var _ = Describe("RemoveReadyCondition", func() {
	Context("When removing the Ready condition", func() {
		It("returns nil when no Ready condition exists", func() {
			obj := &promoterv1alpha1.PromotionStrategy{}
			Expect(utils.RemoveReadyCondition(obj)).To(BeNil())
		})

		It("removes the Ready condition and returns a copy of it", func() {
			obj := &promoterv1alpha1.PromotionStrategy{}
			meta.SetStatusCondition(obj.GetConditions(), metav1.Condition{
				Type:               string(conditions.Ready),
				Status:             metav1.ConditionTrue,
				Reason:             string(conditions.ReconciliationSuccess),
				Message:            "Reconciliation successful",
				ObservedGeneration: 3,
			})

			prev := utils.RemoveReadyCondition(obj)

			Expect(prev).ToNot(BeNil())
			Expect(prev.Status).To(Equal(metav1.ConditionTrue))
			Expect(prev.Reason).To(Equal(string(conditions.ReconciliationSuccess)))
			Expect(prev.ObservedGeneration).To(Equal(int64(3)))
			Expect(meta.FindStatusCondition(*obj.GetConditions(), string(conditions.Ready))).To(BeNil())
		})
	})
})

var _ = Describe("HandleReconciliationResult fallback status apply", func() {
	var (
		ctx      context.Context
		obj      *promoterv1alpha1.ArgoCDCommitStatus
		recorder events.EventRecorder
		scheme   *runtime.Scheme
	)

	BeforeEach(func() {
		ctx = context.Background()
		obj = &promoterv1alpha1.ArgoCDCommitStatus{
			Kind:       "ArgoCDCommitStatus",
			APIVersion: "promoter.argoproj.io/v1alpha1",
			Name:       "test-commit-status",
			Namespace:  "default",
			Generation: 1,
		}
		scheme = runtime.NewScheme()
		_ = promoterv1alpha1.AddToScheme(scheme)
		recorder = events.NewFakeRecorder(10)
	})

	It("should use fallback when full status apply fails", func() {
		var err error
		patchCallCount := 0

		// First SSA patch (full status) fails with a validation error, the second
		// (conditions-only fallback) is allowed through.
		fakeClient := fake.NewClientBuilder().
			WithScheme(scheme).
			WithStatusSubresource(obj).
			WithInterceptorFuncs(interceptor.Funcs{
				SubResourcePatch: func(ctx context.Context, c client.Client, subResourceName string, patchObj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
					patchCallCount++
					if patchCallCount == 1 {
						return apierrors.NewInvalid(
							schema.GroupKind{Group: "promoter.argoproj.io", Kind: "ArgoCDCommitStatus"},
							patchObj.GetName(),
							nil,
						)
					}
					return c.SubResource(subResourceName).Patch(ctx, patchObj, patch, opts...)
				},
			}).
			Build()

		Expect(fakeClient.Create(ctx, obj)).To(Succeed())

		// Simulate a successful reconciliation followed by a status apply failure
		result := reconcile.Result{}
		func() {
			defer utils.HandleReconciliationResult(ctx, metav1.Now().Time, obj, fakeClient, recorder, constants.ArgoCDCommitStatusControllerFieldOwner, &result, &err, nil)
			// No reconciliation error - reconciliation succeeded
		}()

		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("failed to apply full status"))
		Expect(err.Error()).To(ContainSubstring("applying only the Ready condition succeeded"))

		// Two SSA attempts: full status, then conditions-only fallback
		Expect(patchCallCount).To(Equal(2))

		// The conditions-only fallback should have landed the Ready=False condition on the object.
		updated := &promoterv1alpha1.ArgoCDCommitStatus{}
		Expect(fakeClient.Get(ctx, types.NamespacedName{Name: obj.Name, Namespace: obj.Namespace}, updated)).To(Succeed())
		readyCondition := meta.FindStatusCondition(*updated.GetConditions(), string(conditions.Ready))
		Expect(readyCondition).ToNot(BeNil())
		Expect(readyCondition.Status).To(Equal(metav1.ConditionFalse))
		Expect(readyCondition.Reason).To(Equal(string(conditions.ReconciliationError)))
		Expect(readyCondition.Message).To(ContainSubstring("Reconciliation succeeded but failed to apply status"))

		// The Ready condition's own ObservedGeneration records the generation the
		// controller attempted to reconcile, even when the full status apply failed.
		Expect(readyCondition.ObservedGeneration).To(Equal(obj.Generation))

		// The top-level status.observedGeneration is deliberately NOT advanced by the
		// conditions-only fallback. It stays pinned to the last successful full apply so
		// consumers can detect that the stored status body is stale. Here there has been
		// no prior successful apply, so it should remain zero.
		Expect(updated.Status.ObservedGeneration).To(BeZero())
	})

	It("should report error when both full apply and fallback fail", func() {
		var err error

		fakeClient := fake.NewClientBuilder().
			WithScheme(scheme).
			WithStatusSubresource(obj).
			WithInterceptorFuncs(interceptor.Funcs{
				SubResourcePatch: func(_ context.Context, _ client.Client, _ string, patchObj client.Object, _ client.Patch, _ ...client.SubResourcePatchOption) error {
					// All apply attempts fail
					return apierrors.NewInvalid(
						schema.GroupKind{Group: "promoter.argoproj.io", Kind: "ArgoCDCommitStatus"},
						patchObj.GetName(),
						nil,
					)
				},
			}).
			Build()

		Expect(fakeClient.Create(ctx, obj)).To(Succeed())

		result := reconcile.Result{}
		func() {
			defer utils.HandleReconciliationResult(ctx, metav1.Now().Time, obj, fakeClient, recorder, constants.ArgoCDCommitStatusControllerFieldOwner, &result, &err, nil)
			// No reconciliation error
		}()

		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("applying only the Ready condition also failed"))
	})

	It("should preserve other status fields when the conditions-only fallback runs", func() {
		var err error
		patchCallCount := 0

		// First full apply succeeds (populating status.applicationsSelected). Second
		// full apply fails; the conditions-only fallback runs. The fields owned by the
		// main FieldOwner on the first apply must survive the fallback because the
		// fallback uses a distinct FieldOwner and doesn't declare them.
		fakeClient := fake.NewClientBuilder().
			WithScheme(scheme).
			WithStatusSubresource(obj).
			WithInterceptorFuncs(interceptor.Funcs{
				SubResourcePatch: func(ctx context.Context, c client.Client, subResourceName string, patchObj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
					patchCallCount++
					// Second call is the second reconcile's full apply — fail it so the
					// fallback runs. All other calls pass through.
					if patchCallCount == 2 {
						return apierrors.NewInvalid(
							schema.GroupKind{Group: "promoter.argoproj.io", Kind: "ArgoCDCommitStatus"},
							patchObj.GetName(),
							nil,
						)
					}
					return c.SubResource(subResourceName).Patch(ctx, patchObj, patch, opts...)
				},
			}).
			Build()

		Expect(fakeClient.Create(ctx, obj)).To(Succeed())

		// First reconcile: populate a non-conditions status field via the in-memory
		// object and run the successful full apply through the helper.
		obj.Status.ApplicationsSelected = []promoterv1alpha1.ApplicationsSelected{{
			Namespace: "argocd",
			Name:      "my-app",
			Phase:     promoterv1alpha1.CommitPhaseSuccess,
		}}
		func() {
			defer utils.HandleReconciliationResult(ctx, metav1.Now().Time, obj, fakeClient, recorder, constants.ArgoCDCommitStatusControllerFieldOwner, nil, &err, nil)
		}()
		Expect(err).ToNot(HaveOccurred())

		// Confirm the first apply landed the field on the stored object.
		afterFirst := &promoterv1alpha1.ArgoCDCommitStatus{}
		Expect(fakeClient.Get(ctx, types.NamespacedName{Name: obj.Name, Namespace: obj.Namespace}, afterFirst)).To(Succeed())
		Expect(afterFirst.Status.ApplicationsSelected).To(HaveLen(1))
		storedObservedGeneration := afterFirst.Status.ObservedGeneration

		// Second reconcile: refetch (to reset managedFields state) and bump the
		// generation so the new full apply writes a different set of fields. The
		// interceptor will reject this full apply, forcing the conditions-only fallback.
		obj2 := &promoterv1alpha1.ArgoCDCommitStatus{}
		Expect(fakeClient.Get(ctx, types.NamespacedName{Name: obj.Name, Namespace: obj.Namespace}, obj2)).To(Succeed())
		obj2.Generation = 2
		result := reconcile.Result{}
		func() {
			defer utils.HandleReconciliationResult(ctx, metav1.Now().Time, obj2, fakeClient, recorder, constants.ArgoCDCommitStatusControllerFieldOwner, &result, &err, nil)
		}()
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("applying only the Ready condition succeeded"))

		// The conditions-only fallback must NOT have wiped status.applicationsSelected.
		// The main FieldOwner still owns that field and the fallback owner only declared
		// status.conditions, so the field persists untouched.
		afterFallback := &promoterv1alpha1.ArgoCDCommitStatus{}
		Expect(fakeClient.Get(ctx, types.NamespacedName{Name: obj.Name, Namespace: obj.Namespace}, afterFallback)).To(Succeed())
		Expect(afterFallback.Status.ApplicationsSelected).To(HaveLen(1), "fallback must not wipe other status fields")
		Expect(afterFallback.Status.ApplicationsSelected[0].Name).To(Equal("my-app"))

		// Top-level observedGeneration must stay pinned to the last successful apply.
		Expect(afterFallback.Status.ObservedGeneration).To(Equal(storedObservedGeneration))

		// The Ready condition must reflect the latest attempted generation.
		readyCondition := meta.FindStatusCondition(*afterFallback.GetConditions(), string(conditions.Ready))
		Expect(readyCondition).ToNot(BeNil())
		Expect(readyCondition.Status).To(Equal(metav1.ConditionFalse))
		Expect(readyCondition.ObservedGeneration).To(Equal(int64(2)))
	})

	It("should include original reconciliation error in fallback condition", func() {
		var err error
		patchCallCount := 0

		fakeClient := fake.NewClientBuilder().
			WithScheme(scheme).
			WithStatusSubresource(obj).
			WithInterceptorFuncs(interceptor.Funcs{
				SubResourcePatch: func(ctx context.Context, c client.Client, subResourceName string, patchObj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
					patchCallCount++
					if patchCallCount == 1 {
						return errors.New("simulated status apply failure")
					}
					return c.SubResource(subResourceName).Patch(ctx, patchObj, patch, opts...)
				},
			}).
			Build()

		Expect(fakeClient.Create(ctx, obj)).To(Succeed())

		reconcileErr := errors.New("reconciliation failed for test")
		result := reconcile.Result{}
		func() {
			defer utils.HandleReconciliationResult(ctx, metav1.Now().Time, obj, fakeClient, recorder, constants.ArgoCDCommitStatusControllerFieldOwner, &result, &err, nil)
			err = reconcileErr
		}()

		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("reconciliation failed for test"))
		Expect(err.Error()).To(ContainSubstring("applying only the Ready condition succeeded"))

		// The fallback should have written the Ready condition including the reconcile error.
		updated := &promoterv1alpha1.ArgoCDCommitStatus{}
		Expect(fakeClient.Get(ctx, types.NamespacedName{Name: obj.Name, Namespace: obj.Namespace}, updated)).To(Succeed())
		readyCondition := meta.FindStatusCondition(*updated.GetConditions(), string(conditions.Ready))
		Expect(readyCondition).ToNot(BeNil())
		Expect(readyCondition.Status).To(Equal(metav1.ConditionFalse))
		Expect(readyCondition.Message).To(ContainSubstring("Reconciliation failed"))
		Expect(readyCondition.Message).To(ContainSubstring("reconciliation failed for test"))
	})
})

var _ = Describe("KubeSafeLabel", func() {
	It("returns a valid label value when the name ends with a character that is replaced", func() {
		for _, name := range []string{"feature-", "env_", "environment/dev/", "staging--"} {
			label := utils.KubeSafeLabel(name)
			Expect(validation.IsValidLabelValue(label)).To(BeEmpty(), "KubeSafeLabel(%q) = %q", name, label)
		}
		Expect(utils.KubeSafeLabel("env_")).To(Equal("env"))
	})

	It("keeps the end of a long name and still returns a valid label value", func() {
		name := strings.Repeat("a", 70) + "/prod_"
		label := utils.KubeSafeLabel(name)
		Expect(validation.IsValidLabelValue(label)).To(BeEmpty(), "label %q", label)
		Expect(label).To(HaveSuffix("-prod"))
	})
})

var _ = Describe("GetChangeTransferPolicyHistoryName", func() {
	It("appends -history to the CTP name without hashing", func() {
		ctpName := utils.ChangeTransferPolicyNameForEnvironment("my-strategy", "environment/dev")
		Expect(utils.GetChangeTransferPolicyHistoryName(ctpName)).To(Equal(ctpName + "-history"))
	})

	It("stays within DNS-1123 subdomain length when the CTP name is already at the limit", func() {
		ctpName := utils.KubeSafeUniqueName(strings.Repeat("a", 300) + "-env")
		name := utils.GetChangeTransferPolicyHistoryName(ctpName)
		Expect(len(name)).To(BeNumerically("<=", 253))
		Expect(name).To(HaveSuffix("-history"))
		Expect(name).To(ContainSubstring(ctpName[len(ctpName)-8:]))
	})
})

var _ = Describe("ChangeTransferPolicyNameForEnvironment", func() {
	type environment struct{ strategy, branch string }

	DescribeTable("gives environments that legacy names conflated different names",
		func(a, b environment) {
			Expect(utils.LegacyChangeTransferPolicyName(a.strategy, a.branch)).To(Equal(utils.LegacyChangeTransferPolicyName(b.strategy, b.branch)),
				"the pair should collide under legacy names")
			Expect(utils.ChangeTransferPolicyNameForEnvironment(a.strategy, a.branch)).NotTo(Equal(utils.ChangeTransferPolicyNameForEnvironment(b.strategy, b.branch)))
		},
		Entry("strategies that differ only by '.' and '-'",
			environment{"app.v2", "environment/dev"}, environment{"app-v2", "environment/dev"}),
		Entry("strategy and branch whose boundary shifts",
			environment{"a", "b/c"}, environment{"a-b", "c"}),
		Entry("branches of one strategy that differ only by '/' and '-'",
			environment{"app", "env/dev"}, environment{"app", "env-dev"}),
		Entry("branches of one strategy that differ only by case",
			environment{"app", "env/dev"}, environment{"app", "Env/Dev"}),
	)

	It("keeps the legacy readable stem and changes only the hash", func() {
		got := utils.ChangeTransferPolicyNameForEnvironment("my-strategy", "environment/dev")
		legacy := utils.LegacyChangeTransferPolicyName("my-strategy", "environment/dev")
		Expect(got[:strings.LastIndex(got, "-")]).To(Equal("my-strategy-environment-dev"))
		Expect(got[:strings.LastIndex(got, "-")]).To(Equal(legacy[:strings.LastIndex(legacy, "-")]))
		Expect(got).NotTo(Equal(legacy))
	})

	It("matches the name ChangeTransferPolicies were given before this change", func() {
		Expect(utils.LegacyChangeTransferPolicyName("my-strategy", "environment/dev")).To(Equal(
			utils.KubeSafeUniqueName(utils.GetChangeTransferPolicyName("my-strategy", "environment/dev"))))
	})

	It("returns a DNS-1123 subdomain that keeps its hash for long inputs", func() {
		long := strings.Repeat("environment/", 30) + "dev"
		got := utils.ChangeTransferPolicyNameForEnvironment("my-strategy", long)
		Expect(validation.IsDNS1123Subdomain(got)).To(BeEmpty())
		Expect(got).NotTo(Equal(utils.ChangeTransferPolicyNameForEnvironment("my-strategy", long+"x")))
	})
})

var _ = Describe("PullRequestName", func() {
	//nolint:unparam // false positive: DescribeTable entries pass other object names
	gitHubRepo := func(objectName, owner, repo string) *promoterv1alpha1.GitRepository {
		return &promoterv1alpha1.GitRepository{
			Name: objectName,
			Spec: promoterv1alpha1.GitRepositorySpec{GitHub: &promoterv1alpha1.GitHubRepo{Owner: owner, Name: repo}},
		}
	}
	name := func(gitRepo *promoterv1alpha1.GitRepository, proposed, active string) string {
		GinkgoHelper()
		got, err := utils.PullRequestName(gitRepo, proposed, active)
		Expect(err).NotTo(HaveOccurred())
		return got
	}
	legacyName := func(gitRepo *promoterv1alpha1.GitRepository, proposed, active string) string {
		GinkgoHelper()
		got, err := utils.LegacyPullRequestName(gitRepo, proposed, active)
		Expect(err).NotTo(HaveOccurred())
		return got
	}
	stem := func(n string) string {
		return n[:strings.LastIndex(n, "-")]
	}

	type promotion struct {
		gitRepo          *promoterv1alpha1.GitRepository
		proposed, active string
	}

	DescribeTable("gives promotions that legacy names conflated different names",
		func(a, b promotion) {
			Expect(legacyName(a.gitRepo, a.proposed, a.active)).To(Equal(legacyName(b.gitRepo, b.proposed, b.active)),
				"the pair should collide under legacy names")
			Expect(name(a.gitRepo, a.proposed, a.active)).NotTo(Equal(name(b.gitRepo, b.proposed, b.active)))
		},
		Entry("branches that differ only by '/' and '-'",
			promotion{gitHubRepo("repo", "org", "app"), "env/dev-next", "env/dev"},
			promotion{gitHubRepo("repo", "org", "app"), "env-dev-next", "env-dev"}),
		Entry("branches that differ only by case",
			promotion{gitHubRepo("repo", "org", "app"), "env/dev-next", "env/dev"},
			promotion{gitHubRepo("repo", "org", "app"), "Env/Dev-next", "Env/Dev"}),
		Entry("the same owner and repository on different SCMs",
			promotion{gitHubRepo("github-app", "org", "app"), "env/dev-next", "env/dev"},
			promotion{&promoterv1alpha1.GitRepository{
				Name: "gitlab-app",
				Spec: promoterv1alpha1.GitRepositorySpec{GitLab: &promoterv1alpha1.GitLabRepo{Namespace: "org", Name: "app"}},
			}, "env/dev-next", "env/dev"}),
		Entry("owner and repository names whose boundary shifts",
			promotion{gitHubRepo("ab-c", "a-b", "c"), "env/dev-next", "env/dev"},
			promotion{gitHubRepo("a-bc", "a", "b-c"), "env/dev-next", "env/dev"}),
		Entry("branch boundary shifts between the proposed and active branch",
			promotion{gitHubRepo("repo", "org", "app"), "a-next", "b-c"},
			promotion{gitHubRepo("repo", "org", "app"), "a-next-b", "c"}),
	)

	It("keeps the legacy readable stem and changes only the hash", func() {
		repo := gitHubRepo("repo", "argoproj", "gitops-promoter")
		got := name(repo, "environment/dev-next", "environment/dev")
		legacy := legacyName(repo, "environment/dev-next", "environment/dev")
		Expect(stem(got)).To(Equal("argoproj-gitops-promoter-environment-dev-next-environment-dev"))
		Expect(stem(got)).To(Equal(stem(legacy)))
		Expect(got).NotTo(Equal(legacy))
	})

	It("matches the name PullRequests were given before this change", func() {
		repo := gitHubRepo("repo", "argoproj", "gitops-promoter")
		Expect(legacyName(repo, "environment/dev-next", "environment/dev")).To(Equal(
			utils.KubeSafeUniqueName(utils.GetPullRequestName("argoproj", "gitops-promoter", "environment/dev-next", "environment/dev"))))
	})

	It("returns a DNS-1123 subdomain that keeps its hash for long inputs", func() {
		long := strings.Repeat("environment/", 30) + "dev"
		got := name(gitHubRepo("repo", "argoproj", "gitops-promoter"), long+"-next", long)
		Expect(validation.IsDNS1123Subdomain(got)).To(BeEmpty())
		Expect(got).To(MatchRegexp(`-[0-9a-f]+$`))
		Expect(got).NotTo(Equal(name(gitHubRepo("repo", "argoproj", "gitops-promoter"), long+"-next", long+"x")))
	})

	It("rejects a GitRepository with no SCM set", func() {
		_, err := utils.PullRequestName(&promoterv1alpha1.GitRepository{Name: "repo"}, "a-next", "a")
		Expect(err).To(MatchError(ContainSubstring("unsupported git repository type")))
	})
})

var _ = Describe("GetScmProviderFromGitRepository", func() {
	const controllerNamespace = "promoter-system"
	ctx := context.Background()
	gitRepo := &promoterv1alpha1.GitRepository{
		ObjectMeta: metav1.ObjectMeta{Name: "repo", Namespace: "default"},
		Spec: promoterv1alpha1.GitRepositorySpec{
			ScmProviderRef: promoterv1alpha1.ScmProviderObjectReference{Kind: promoterv1alpha1.ClusterScmProviderKind, Name: "cluster-scm"},
		},
	}

	controllerConfiguration := func(mode promoterv1alpha1.FeatureMode) *promoterv1alpha1.ControllerConfiguration {
		cc := &promoterv1alpha1.ControllerConfiguration{
			ObjectMeta: metav1.ObjectMeta{Name: settings.ControllerConfigurationName, Namespace: controllerNamespace},
		}
		cc.Spec.ClusterScmProvider.Mode = mode
		return cc
	}

	It("returns an error without reading the ClusterScmProvider when ClusterScmProvider support is disabled", func() {
		providerGets := 0
		fakeClient := fake.NewClientBuilder().WithScheme(utils.GetScheme()).
			WithObjects(controllerConfiguration(promoterv1alpha1.FeatureModeDisabled)).
			WithInterceptorFuncs(interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, ok := obj.(*promoterv1alpha1.ClusterScmProvider); ok {
						providerGets++
					}
					return c.Get(ctx, key, obj, opts...)
				},
			}).Build()
		settingsMgr := settings.NewManager(fakeClient, fakeClient, settings.ManagerConfig{ControllerNamespace: controllerNamespace})

		_, err := utils.GetScmProviderFromGitRepository(ctx, fakeClient, settingsMgr, gitRepo, gitRepo)
		Expect(err).To(MatchError(ContainSubstring("ClusterScmProvider support is disabled")))
		Expect(providerGets).To(Equal(0))
	})

	It("reads the ClusterScmProvider when ClusterScmProvider support is enabled", func() {
		fakeClient := fake.NewClientBuilder().WithScheme(utils.GetScheme()).
			WithObjects(
				controllerConfiguration(promoterv1alpha1.FeatureModeEnabled),
				&promoterv1alpha1.ClusterScmProvider{ObjectMeta: metav1.ObjectMeta{Name: "cluster-scm"}},
			).Build()
		settingsMgr := settings.NewManager(fakeClient, fakeClient, settings.ManagerConfig{ControllerNamespace: controllerNamespace})

		provider, err := utils.GetScmProviderFromGitRepository(ctx, fakeClient, settingsMgr, gitRepo, gitRepo)
		Expect(err).NotTo(HaveOccurred())
		Expect(provider.GetName()).To(Equal("cluster-scm"))
	})
})

var _ = Describe("UpsertChangeTransferPolicyList", func() {
	const name = "app-environment-development"
	ctp := func(namespace, sha string) promoterv1alpha1.ChangeTransferPolicy {
		c := promoterv1alpha1.ChangeTransferPolicy{}
		c.Namespace = namespace
		c.Name = name
		c.Status.Active.Hydrated.Sha = sha
		return c
	}

	It("keeps same-named policies from different namespaces as separate entries", func() {
		merged := utils.UpsertChangeTransferPolicyList(nil,
			[]promoterv1alpha1.ChangeTransferPolicy{ctp("team-a", "x")},
			[]promoterv1alpha1.ChangeTransferPolicy{ctp("team-b", "x")},
		)
		Expect(merged).To(HaveLen(2))
	})

	It("replaces a policy seen again with the later copy", func() {
		merged := utils.UpsertChangeTransferPolicyList(nil,
			[]promoterv1alpha1.ChangeTransferPolicy{ctp("team-a", "old")},
			[]promoterv1alpha1.ChangeTransferPolicy{ctp("team-a", "new")},
		)
		Expect(merged).To(HaveLen(1))
		Expect(merged[0].Status.Active.Hydrated.Sha).To(Equal("new"))
	})
})
