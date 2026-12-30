/*
Copyright 2024.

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

package controller

import (
	"context"
	_ "embed"
	"slices"
	"strings"
	"time"

	"github.com/argoproj-labs/gitops-promoter/internal/types/conditions"
	"github.com/argoproj-labs/gitops-promoter/internal/types/constants"
	"k8s.io/apimachinery/pkg/api/meta"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/scms/fake"
	"github.com/argoproj-labs/gitops-promoter/internal/settings"
	"github.com/argoproj-labs/gitops-promoter/internal/utils"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	v1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
)

//go:embed testdata/PullRequest.yaml
var testPullRequestYAML string

var _ = Describe("PullRequest Controller", func() {
	var ctx context.Context

	BeforeEach(func() {
		ctx = context.Background()
	})

	Context("When unmarshalling the test data", func() {
		It("should unmarshal the PullRequest resource", func() {
			err := unmarshalYamlStrict(testPullRequestYAML, &promoterv1alpha1.PullRequest{})
			Expect(err).ToNot(HaveOccurred())
		})
	})

	Context("When reconciling a resource", func() {
		var name string
		var scmSecret *v1.Secret
		var scmProvider *promoterv1alpha1.ScmProvider
		var gitRepo *promoterv1alpha1.GitRepository
		var pullRequest *promoterv1alpha1.PullRequest
		var typeNamespacedName types.NamespacedName

		Context("When updating title then merging", func() {
			BeforeEach(func() {
				By("Creating test resources")
				name, scmSecret, scmProvider, gitRepo, pullRequest = pullRequestResources(ctx, "update-title-merge")

				// Override branches to use ones that exist in the test git server setup
				pullRequest.Spec.TargetBranch = testBranchDevelopment
				pullRequest.Spec.SourceBranch = testBranchDevelopmentNext

				typeNamespacedName = types.NamespacedName{
					Name:      name,
					Namespace: "default",
				}

				Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
				Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
				Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
				Expect(k8sClient.Create(ctx, pullRequest)).To(Succeed())

				By("Waiting for PullRequest to be open")
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, pullRequest)).To(Succeed())
					g.Expect(pullRequest.Status.State).To(Equal(promoterv1alpha1.PullRequestOpen))
					g.Expect(pullRequest.Status.ID).ToNot(BeEmpty())
				}, constants.EventuallyTimeout).Should(Succeed())
			})

			It("should successfully reconcile the resource when updating title then merging", func() {
				By("Reconciling updating of the PullRequest")
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, pullRequest)).To(Succeed())
					pullRequest.Spec.Title = "Updated Title"
					g.Expect(k8sClient.Update(ctx, pullRequest)).To(Succeed())
				}, constants.EventuallyTimeout).Should(Succeed())

				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, pullRequest)).To(Succeed())
					g.Expect(pullRequest.Spec.Title).To(Equal("Updated Title"))
					readyCond := meta.FindStatusCondition(pullRequest.Status.Conditions, string(conditions.Ready))
					g.Expect(readyCond).NotTo(BeNil())
					g.Expect(readyCond.Status).To(Equal(metav1.ConditionTrue))
					g.Expect(readyCond.ObservedGeneration).To(Equal(pullRequest.Generation))
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Reconciling merging of the PullRequest")
				mergeSha := getGitBranchSHA(ctx, gitRepo, pullRequest.Spec.SourceBranch)
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, pullRequest)).To(Succeed())
					pullRequest.Spec.MergeSha = mergeSha
					pullRequest.Spec.State = promoterv1alpha1.PullRequestMerged
					g.Expect(k8sClient.Update(ctx, pullRequest)).To(Succeed())
				}, constants.EventuallyTimeout).Should(Succeed())

				Eventually(func(g Gomega) {
					err := k8sClient.Get(ctx, typeNamespacedName, pullRequest)
					g.Expect(k8serrors.IsNotFound(err)).To(BeTrue())
				}, constants.EventuallyTimeout).Should(Succeed())
			})

			It("should sync the title and labels before merging when one update changes all of them", Label(fakeSCMOnlyLabel), func() {
				mergeSha := getGitBranchSHA(ctx, gitRepo, pullRequest.Spec.SourceBranch)

				By("Changing the title and labels and requesting the merge in a single update")
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, pullRequest)).To(Succeed())
					pullRequest.Spec.Title = "Updated Title"
					pullRequest.Spec.Labels = []string{"approved"}
					pullRequest.Spec.MergeSha = mergeSha
					pullRequest.Spec.State = promoterv1alpha1.PullRequestMerged
					g.Expect(k8sClient.Update(ctx, pullRequest)).To(Succeed())
				}, constants.EventuallyTimeout).Should(Succeed())

				Eventually(func(g Gomega) {
					err := k8sClient.Get(ctx, typeNamespacedName, &promoterv1alpha1.PullRequest{})
					g.Expect(k8serrors.IsNotFound(err)).To(BeTrue())
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Verifying the merged SCM pull request received the new title and labels")
				// Nothing syncs metadata once the pull request is merged, so these can only have happened before the merge.
				fakeProvider := fake.NewFakePullRequestProvider(k8sClient)
				_, state, _, err := fakeProvider.GetRecordedState(ctx, *pullRequest)
				Expect(err).NotTo(HaveOccurred())
				Expect(state).To(Equal(promoterv1alpha1.PullRequestMerged))
				title, err := fakeProvider.GetTitle(ctx, *pullRequest)
				Expect(err).NotTo(HaveOccurred())
				Expect(title).To(Equal("Updated Title"))
				applied, err := fakeProvider.GetAppliedLabels(ctx, *pullRequest)
				Expect(err).NotTo(HaveOccurred())
				Expect(applied).To(ConsistOf("approved"))
			})
		})

		Context("When the PR is already open and nothing has changed", func() {
			BeforeEach(func() {
				// Must be set BEFORE the PR's first reconcile: controller-runtime's workqueue
				// only applies a new RequeueAfter on each Reconcile's own return value, so a CC
				// patch made after the first (5m-default) requeue is already scheduled has no
				// effect until that 5-minute timer expires.
				By("Shortening the PullRequest requeue duration so periodic reconciles happen quickly")
				setPullRequestRequeueDuration(ctx, 200*time.Millisecond)

				By("Creating test resources")
				name, scmSecret, scmProvider, gitRepo, pullRequest = pullRequestResources(ctx, "steady-state-no-update")

				typeNamespacedName = types.NamespacedName{
					Name:      name,
					Namespace: "default",
				}

				Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
				Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
				Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
				Expect(k8sClient.Create(ctx, pullRequest)).To(Succeed())

				By("Waiting for PullRequest to be open and successfully reconciled at least once")
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, pullRequest)).To(Succeed())
					g.Expect(pullRequest.Status.State).To(Equal(promoterv1alpha1.PullRequestOpen))
					g.Expect(pullRequest.Status.ID).NotTo(BeEmpty())
					readyCond := meta.FindStatusCondition(pullRequest.Status.Conditions, string(conditions.Ready))
					g.Expect(readyCond).NotTo(BeNil())
					g.Expect(readyCond.Status).To(Equal(metav1.ConditionTrue))
					g.Expect(readyCond.ObservedGeneration).To(Equal(pullRequest.Generation))
				}, constants.EventuallyTimeout).Should(Succeed())
			})

			AfterEach(func() {
				Expect(k8sClient.Delete(ctx, pullRequest)).To(Succeed())
			})

			It("should not repeat SCM Update calls on every periodic requeue once synced", Label(fakeSCMOnlyLabel), func() {
				fake.ResetPullRequestCallCounts(pullRequest.UID)

				By("Waiting for several periodic reconciles to occur (proven via FindOpen, which must always run)")
				Eventually(func(g Gomega) {
					g.Expect(fake.FindOpenCallCount(pullRequest.UID)).To(BeNumerically(">=", 3))
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Verifying Update was not repeated on any of those periodic reconciles")
				// With the fix, a PR that is already open with no spec change since the last
				// successful sync produces 0 Update calls no matter how many periodic
				// reconciles occur. Without it, Update fires once per periodic reconcile.
				Expect(fake.UpdateCallCount(pullRequest.UID)).To(BeZero(),
					"Update should not be called again for a generation that was already successfully synced")
			})
		})

		Context("When SCM-irrelevant spec changes occur on an open PR", func() {
			BeforeEach(func() {
				// Keep periodic reconciles out of the Consistently window below.
				setPullRequestRequeueDuration(ctx, time.Hour)

				By("Creating test resources")
				name, scmSecret, scmProvider, gitRepo, pullRequest = pullRequestResources(ctx, "scm-irrelevant-spec")

				typeNamespacedName = types.NamespacedName{
					Name:      name,
					Namespace: "default",
				}

				Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
				Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
				Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
				Expect(k8sClient.Create(ctx, pullRequest)).To(Succeed())

				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, pullRequest)).To(Succeed())
					g.Expect(pullRequest.Status.State).To(Equal(promoterv1alpha1.PullRequestOpen))
					g.Expect(pullRequest.Status.ID).NotTo(BeEmpty())
					readyCond := meta.FindStatusCondition(pullRequest.Status.Conditions, string(conditions.Ready))
					g.Expect(readyCond).NotTo(BeNil())
					g.Expect(readyCond.Status).To(Equal(metav1.ConditionTrue))
					g.Expect(readyCond.ObservedGeneration).To(Equal(pullRequest.Generation))
				}, constants.EventuallyTimeout).Should(Succeed())
			})

			AfterEach(func() {
				Expect(k8sClient.Delete(ctx, pullRequest)).To(Succeed())
			})

			It("should not hit SCM when only spec.commit.message changes", Label(fakeSCMOnlyLabel), func() {
				fake.ResetPullRequestCallCounts(pullRequest.UID)

				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, pullRequest)).To(Succeed())
					pullRequest.Spec.Commit.Message = "updated merge commit message with trailers"
					g.Expect(k8sClient.Update(ctx, pullRequest)).To(Succeed())
				}, constants.EventuallyTimeout).Should(Succeed())

				Consistently(func(g Gomega) {
					g.Expect(fake.FindOpenCallCount(pullRequest.UID)).To(BeZero())
					g.Expect(fake.UpdateCallCount(pullRequest.UID)).To(BeZero())
					g.Expect(fake.PullRequestSCMCallCount(pullRequest.UID)).To(BeZero())
				}, 3*time.Second, 100*time.Millisecond).Should(Succeed())

				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, pullRequest)).To(Succeed())
					readyCond := meta.FindStatusCondition(pullRequest.Status.Conditions, string(conditions.Ready))
					g.Expect(readyCond).NotTo(BeNil())
					g.Expect(readyCond.Status).To(Equal(metav1.ConditionTrue))
					g.Expect(readyCond.ObservedGeneration).To(Equal(pullRequest.Generation))
				}, constants.EventuallyTimeout).Should(Succeed())
			})

			It("should not hit SCM when only spec.mergeSha changes while open", Label(fakeSCMOnlyLabel), func() {
				fake.ResetPullRequestCallCounts(pullRequest.UID)

				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, pullRequest)).To(Succeed())
					pullRequest.Spec.MergeSha = "fedcba9876543210fedcba9876543210fedcba98"
					g.Expect(k8sClient.Update(ctx, pullRequest)).To(Succeed())
				}, constants.EventuallyTimeout).Should(Succeed())

				Consistently(func(g Gomega) {
					g.Expect(fake.FindOpenCallCount(pullRequest.UID)).To(BeZero())
					g.Expect(fake.UpdateCallCount(pullRequest.UID)).To(BeZero())
					g.Expect(fake.PullRequestSCMCallCount(pullRequest.UID)).To(BeZero())
				}, 3*time.Second, 100*time.Millisecond).Should(Succeed())

				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, pullRequest)).To(Succeed())
					readyCond := meta.FindStatusCondition(pullRequest.Status.Conditions, string(conditions.Ready))
					g.Expect(readyCond).NotTo(BeNil())
					g.Expect(readyCond.Status).To(Equal(metav1.ConditionTrue))
					g.Expect(readyCond.ObservedGeneration).To(Equal(pullRequest.Generation))
				}, constants.EventuallyTimeout).Should(Succeed())
			})

			It("should still hit SCM when spec.title changes", Label(fakeSCMOnlyLabel), func() {
				fake.ResetPullRequestCallCounts(pullRequest.UID)
				baselineFindOpen := fake.FindOpenCallCount(pullRequest.UID)
				baselineUpdate := fake.UpdateCallCount(pullRequest.UID)

				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, pullRequest)).To(Succeed())
					pullRequest.Spec.Title = pullRequest.Spec.Title + "-updated"
					g.Expect(k8sClient.Update(ctx, pullRequest)).To(Succeed())
				}, constants.EventuallyTimeout).Should(Succeed())

				Eventually(func(g Gomega) {
					g.Expect(fake.FindOpenCallCount(pullRequest.UID)).To(BeNumerically(">", baselineFindOpen))
					g.Expect(fake.UpdateCallCount(pullRequest.UID)).To(BeNumerically(">", baselineUpdate))
				}, constants.EventuallyTimeout).Should(Succeed())
			})
		})

		Context("When closing", func() {
			BeforeEach(func() {
				By("Creating test resources")
				name, scmSecret, scmProvider, gitRepo, pullRequest = pullRequestResources(ctx, "update-title-close")

				typeNamespacedName = types.NamespacedName{
					Name:      name,
					Namespace: "default",
				}

				Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
				Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
				Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
				Expect(k8sClient.Create(ctx, pullRequest)).To(Succeed())

				By("Waiting for PullRequest to be open")
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, pullRequest)).To(Succeed())
					g.Expect(pullRequest.Status.State).To(Equal(promoterv1alpha1.PullRequestOpen))
				}, constants.EventuallyTimeout).Should(Succeed())
			})

			It("should successfully reconcile the resource when closing", func() {
				By("Reconciling closing of the PullRequest")
				Eventually(func(g Gomega) {
					_ = k8sClient.Get(ctx, typeNamespacedName, pullRequest)
					pullRequest.Spec.State = "closed"
					g.Expect(k8sClient.Update(ctx, pullRequest)).To(Succeed())
				}, constants.EventuallyTimeout).Should(Succeed())

				Eventually(func(g Gomega) {
					err := k8sClient.Get(ctx, typeNamespacedName, pullRequest)
					g.Expect(err).To(HaveOccurred())
					g.Expect(err.Error()).To(ContainSubstring("pullrequests.promoter.argoproj.io \"" + name + "\" not found"))
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Verifying a PullRequestClosed event was emitted")
				Eventually(func(g Gomega) {
					var eventList v1.EventList
					g.Expect(k8sClient.List(ctx, &eventList, client.InNamespace("default"))).To(Succeed())
					expectEventEmitted(g, hasEventWithReason(eventList, name, constants.PullRequestClosedReason))
				}, constants.EventuallyTimeout).Should(Succeed())
			})
		})
	})

	Context("When reconciling a resource with a bad configuration", func() {
		var name string
		var scmSecret *v1.Secret
		var scmProvider *promoterv1alpha1.ScmProvider
		var gitRepo *promoterv1alpha1.GitRepository
		var pullRequest *promoterv1alpha1.PullRequest
		var typeNamespacedName types.NamespacedName

		Context("When ScmProvider has missing secret", func() {
			BeforeEach(func() {
				By("Creating test resources with bad configuration")
				name, scmSecret, scmProvider, gitRepo, pullRequest = pullRequestResources(ctx, "bad-configuration-no-scm-secret")

				typeNamespacedName = types.NamespacedName{
					Name:      name,
					Namespace: "default",
				}

				scmProvider.Spec.SecretRef = &v1.LocalObjectReference{Name: "non-existing-secret"}

				Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
				Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
				Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
				Expect(k8sClient.Create(ctx, pullRequest)).To(Succeed())
			})

			It("should successfully reconcile the resource and update conditions with the error", func() {
				By("Checking the PullRequest status conditions have an error condition")
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, pullRequest)).To(Succeed())
					g.Expect(pullRequest.Status.Conditions).To(HaveLen(1))
					g.Expect(pullRequest.Status.Conditions[0].Type).To(Equal(string(conditions.Ready)))
					g.Expect(meta.IsStatusConditionFalse(pullRequest.Status.Conditions, string(conditions.Ready))).To(BeTrue())
					g.Expect(pullRequest.Status.Conditions[0].Reason).To(Equal(string(conditions.ReconciliationError)))
					g.Expect(pullRequest.Status.Conditions[0].Message).To(ContainSubstring("secret from ScmProvider not found"))
				}, constants.EventuallyTimeout).Should(Succeed())
			})
		})

		Context("When merge SHA is invalid", func() {
			BeforeEach(func() {
				if !scmTarget.mergeGuardsHeadSha() {
					Skip("provider merges regardless of the expected head SHA")
				}

				By("Creating test resources with invalid merge SHA")
				name, scmSecret, scmProvider, gitRepo, pullRequest = pullRequestResources(ctx, "merge-error-message-test")

				typeNamespacedName = types.NamespacedName{
					Name:      name,
					Namespace: "default",
				}

				// Set an invalid merge SHA that won't match the actual source branch HEAD
				pullRequest.Spec.MergeSha = "0000000000000000000000000000000000000000"

				Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
				Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
				Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
				Expect(k8sClient.Create(ctx, pullRequest)).To(Succeed())

				By("Waiting for PullRequest to be created and open")
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, pullRequest)).To(Succeed())
					g.Expect(pullRequest.Status.State).To(Equal(promoterv1alpha1.PullRequestOpen))
					g.Expect(pullRequest.Status.ID).ToNot(BeEmpty())
				}, constants.EventuallyTimeout).Should(Succeed())
			})

			AfterEach(func() {
				if !scmTarget.mergeGuardsHeadSha() {
					return
				}
				By("Cleaning up the PullRequest")
				Expect(k8sClient.Delete(ctx, pullRequest)).To(Succeed())
			})

			It("should report merge error without redundant wrapping", func() {
				By("Attempting to merge the PullRequest with invalid SHA")
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, pullRequest)).To(Succeed())
					pullRequest.Spec.State = promoterv1alpha1.PullRequestMerged
					g.Expect(k8sClient.Update(ctx, pullRequest)).To(Succeed())
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Verifying the error message is not redundantly wrapped")
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, pullRequest)).To(Succeed())
					g.Expect(pullRequest.Status.Conditions).ToNot(BeEmpty())
					g.Expect(meta.IsStatusConditionFalse(pullRequest.Status.Conditions, string(conditions.Ready))).To(BeTrue())
					g.Expect(pullRequest.Status.Conditions[0].Reason).To(Equal(string(conditions.ReconciliationError)))

					// The error message should contain "Reconciliation failed" and "failed to merge pull request" only once each
					message := pullRequest.Status.Conditions[0].Message
					g.Expect(message).To(ContainSubstring("Reconciliation failed"))
					g.Expect(message).To(ContainSubstring("failed to merge pull request"))

					// Count occurrences - should not have redundant wrapping
					// The message should be: "Reconciliation failed: failed to merge pull request: <actual error>"
					// NOT: "Reconciliation failed: failed to merge pull request: failed to merge pull request: failed to merge pull request: <actual error>"
					g.Expect(message).ToNot(ContainSubstring("failed to merge pull request: failed to merge pull request"))
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Verifying a PullRequestMergeFailed event was emitted")
				Eventually(func(g Gomega) {
					var eventList v1.EventList
					g.Expect(k8sClient.List(ctx, &eventList, client.InNamespace("default"))).To(Succeed())
					expectEventEmitted(g, hasEventWithReason(eventList, name, constants.PullRequestMergeFailedReason))
				}, constants.EventuallyTimeout).Should(Succeed())
			})
		})
	})

	Context("When attempting to create a PullRequest with invalid initial state", func() {
		Context("When spec.state is set to 'merged'", func() {
			It("should fail to create a PullRequest with spec.state set to 'merged'", func() {
				By("Attempting to create a PullRequest with spec.state='merged' and empty status.id")

				_, scmSecret, scmProvider, gitRepo, pullRequest := pullRequestResources(ctx, "create-merged")

				pullRequest.Spec.State = promoterv1alpha1.PullRequestMerged

				Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
				Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
				Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())

				By("Verifying the create operation fails due to CEL validation")
				err := k8sClient.Create(ctx, pullRequest)
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring("Cannot transition to 'closed' or 'merged' state when status.id is empty"))
			})
		})

		Context("When spec.state is set to 'closed'", func() {
			It("should fail to create a PullRequest with spec.state set to 'closed'", func() {
				By("Attempting to create a PullRequest with spec.state='closed' and empty status.id")

				_, scmSecret, scmProvider, gitRepo, pullRequest := pullRequestResources(ctx, "create-closed")

				pullRequest.Spec.State = promoterv1alpha1.PullRequestClosed

				Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
				Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
				Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())

				By("Verifying the create operation fails due to CEL validation")
				err := k8sClient.Create(ctx, pullRequest)
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring("Cannot transition to 'closed' or 'merged' state when status.id is empty"))
			})
		})
	})

	Context("When status.mergedTargetSha is already recorded", func() {
		// These specs exercise CRD CEL validation only, so they run against the controller-free dev
		// envtest cluster. On the main cluster the PullRequest controller would reconcile a merged
		// PullRequest and delete it out from under the assertions.
		const firstSha = "1111111111111111111111111111111111111111"
		const secondSha = "2222222222222222222222222222222222222222"
		var mergedPR *promoterv1alpha1.PullRequest

		BeforeEach(func() {
			prName := utils.KubeSafeUniqueName("merged-target-sha-" + randomString(15))
			mergedPR = &promoterv1alpha1.PullRequest{
				Name: prName, Namespace: "default",
				Spec: promoterv1alpha1.PullRequestSpec{
					RepositoryReference: promoterv1alpha1.ObjectReference{Name: prName},
					Title:               "Initial Title",
					TargetBranch:        "development",
					SourceBranch:        "development-next",
					MergeSha:            "abc123def456789012345678901234567890abcd",
					State:               promoterv1alpha1.PullRequestOpen,
				},
			}
			Expect(k8sClientDev.Create(ctx, mergedPR)).To(Succeed())
			DeferCleanup(func() { _ = k8sClientDev.Delete(ctx, mergedPR) })

			mergedPR.Status.ID = "1"
			mergedPR.Status.State = promoterv1alpha1.PullRequestMerged
			mergedPR.Status.MergedTargetSha = firstSha
			Expect(k8sClientDev.Status().Update(ctx, mergedPR)).To(Succeed())
		})

		It("should reject replacing it with a different SHA", func() {
			mergedPR.Status.MergedTargetSha = secondSha
			err := k8sClientDev.Status().Update(ctx, mergedPR)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("mergedTargetSha is immutable once set"))
		})

		It("should allow a status write that carries the same SHA", func() {
			mergedPR.Status.Url = "https://example.com/pr/1"
			Expect(k8sClientDev.Status().Update(ctx, mergedPR)).To(Succeed())
		})

		It("should reject clearing it", func() {
			mergedPR.Status.MergedTargetSha = ""
			err := k8sClientDev.Status().Update(ctx, mergedPR)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("mergedTargetSha is immutable once set"))
		})
	})

	Context("When status is terminal for spec immutability", func() {
		// CRD CEL validation only — controller-free dev envtest cluster.
		const originalMergeSha = "abc123def456789012345678901234567890abcd"
		const updatedMergeSha = "bbb123def456789012345678901234567890abcd"
		var pr *promoterv1alpha1.PullRequest

		BeforeEach(func() {
			prName := utils.KubeSafeUniqueName("terminal-spec-freeze-" + randomString(15))
			pr = &promoterv1alpha1.PullRequest{
				Name: prName, Namespace: "default",
				Spec: promoterv1alpha1.PullRequestSpec{
					RepositoryReference: promoterv1alpha1.ObjectReference{Name: prName},
					Title:               "Initial Title",
					Description:         "Initial Description",
					TargetBranch:        "development",
					SourceBranch:        "development-next",
					Commit:              promoterv1alpha1.CommitConfiguration{Message: "original trailers"},
					MergeSha:            originalMergeSha,
					State:               promoterv1alpha1.PullRequestOpen,
				},
			}
			Expect(k8sClientDev.Create(ctx, pr)).To(Succeed())
			DeferCleanup(func() { _ = k8sClientDev.Delete(ctx, pr) })

			pr.Status.ID = "1"
			pr.Status.State = promoterv1alpha1.PullRequestOpen
			Expect(k8sClientDev.Status().Update(ctx, pr)).To(Succeed())
		})

		expectSpecUpdateRejected := func() {
			GinkgoHelper()
			Expect(k8sClientDev.Get(ctx, client.ObjectKeyFromObject(pr), pr)).To(Succeed())
			pr.Spec.MergeSha = updatedMergeSha
			err := k8sClientDev.Update(ctx, pr)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("spec is immutable"))
		}

		expectSpecUpdateAllowed := func() {
			GinkgoHelper()
			Expect(k8sClientDev.Get(ctx, client.ObjectKeyFromObject(pr), pr)).To(Succeed())
			pr.Spec.MergeSha = updatedMergeSha
			Expect(k8sClientDev.Update(ctx, pr)).To(Succeed())
			Expect(k8sClientDev.Get(ctx, client.ObjectKeyFromObject(pr), pr)).To(Succeed())
			Expect(pr.Spec.MergeSha).To(Equal(updatedMergeSha))
		}

		DescribeTable("rejects spec changes",
			func(terminalState promoterv1alpha1.PullRequestState) {
				Expect(k8sClientDev.Get(ctx, client.ObjectKeyFromObject(pr), pr)).To(Succeed())
				pr.Status.State = terminalState
				Expect(k8sClientDev.Status().Update(ctx, pr)).To(Succeed())
				expectSpecUpdateRejected()
			},
			Entry("when status is merged-or-closed", promoterv1alpha1.PullRequestMergedOrClosed),
			Entry("when status is merged", promoterv1alpha1.PullRequestMerged),
			Entry("when status is closed", promoterv1alpha1.PullRequestClosed),
		)

		It("allows spec changes when only spec.state is closed and status is still open", func() {
			Expect(k8sClientDev.Get(ctx, client.ObjectKeyFromObject(pr), pr)).To(Succeed())
			pr.Spec.State = promoterv1alpha1.PullRequestClosed
			Expect(k8sClientDev.Update(ctx, pr)).To(Succeed())
			Expect(pr.Status.State).To(Equal(promoterv1alpha1.PullRequestOpen))
			expectSpecUpdateAllowed()
		})
	})

	Context("When status.state reaches a finalized SCM outcome", func() {
		// CRD CEL validation only — controller-free dev envtest cluster.
		var pr *promoterv1alpha1.PullRequest

		BeforeEach(func() {
			prName := utils.KubeSafeUniqueName("terminal-status-freeze-" + randomString(15))
			pr = &promoterv1alpha1.PullRequest{
				Name: prName, Namespace: "default",
				Spec: promoterv1alpha1.PullRequestSpec{
					RepositoryReference: promoterv1alpha1.ObjectReference{Name: prName},
					Title:               "Initial Title",
					TargetBranch:        "development",
					SourceBranch:        "development-next",
					MergeSha:            "abc123def456789012345678901234567890abcd",
					State:               promoterv1alpha1.PullRequestOpen,
				},
			}
			Expect(k8sClientDev.Create(ctx, pr)).To(Succeed())
			DeferCleanup(func() { _ = k8sClientDev.Delete(ctx, pr) })

			pr.Status.ID = "1"
			pr.Status.State = promoterv1alpha1.PullRequestOpen
			Expect(k8sClientDev.Status().Update(ctx, pr)).To(Succeed())
		})

		expectStatusStateUpdateRejected := func(from, to promoterv1alpha1.PullRequestState) {
			GinkgoHelper()
			Expect(k8sClientDev.Get(ctx, client.ObjectKeyFromObject(pr), pr)).To(Succeed())
			pr.Status.State = from
			Expect(k8sClientDev.Status().Update(ctx, pr)).To(Succeed())
			Expect(k8sClientDev.Get(ctx, client.ObjectKeyFromObject(pr), pr)).To(Succeed())
			pr.Status.State = to
			err := k8sClientDev.Status().Update(ctx, pr)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("status.state is immutable"))
		}

		expectStatusStateUpdateAllowed := func(from, to promoterv1alpha1.PullRequestState) {
			GinkgoHelper()
			Expect(k8sClientDev.Get(ctx, client.ObjectKeyFromObject(pr), pr)).To(Succeed())
			pr.Status.State = from
			Expect(k8sClientDev.Status().Update(ctx, pr)).To(Succeed())
			Expect(k8sClientDev.Get(ctx, client.ObjectKeyFromObject(pr), pr)).To(Succeed())
			pr.Status.State = to
			Expect(k8sClientDev.Status().Update(ctx, pr)).To(Succeed())
			Expect(k8sClientDev.Get(ctx, client.ObjectKeyFromObject(pr), pr)).To(Succeed())
			Expect(pr.Status.State).To(Equal(to))
		}

		DescribeTable("rejects status.state changes",
			func(from, to promoterv1alpha1.PullRequestState) {
				expectStatusStateUpdateRejected(from, to)
			},
			Entry("from merged to open", promoterv1alpha1.PullRequestMerged, promoterv1alpha1.PullRequestOpen),
			Entry("from closed to open", promoterv1alpha1.PullRequestClosed, promoterv1alpha1.PullRequestOpen),
			Entry("from unknown to closed", promoterv1alpha1.PullRequestUnknown, promoterv1alpha1.PullRequestClosed),
		)

		DescribeTable("allows status.state changes",
			func(from, to promoterv1alpha1.PullRequestState) {
				expectStatusStateUpdateAllowed(from, to)
			},
			Entry("from open to merged-or-closed", promoterv1alpha1.PullRequestOpen, promoterv1alpha1.PullRequestMergedOrClosed),
			Entry("from merged-or-closed to unknown", promoterv1alpha1.PullRequestMergedOrClosed, promoterv1alpha1.PullRequestUnknown),
			Entry("from merged-or-closed to merged", promoterv1alpha1.PullRequestMergedOrClosed, promoterv1alpha1.PullRequestMerged),
		)
	})

	Context("When deleting a PullRequest that never created a PR on SCM", func() {
		var name string
		var scmSecret *v1.Secret
		var scmProvider *promoterv1alpha1.ScmProvider
		var gitRepo *promoterv1alpha1.GitRepository
		var pullRequest *promoterv1alpha1.PullRequest
		var typeNamespacedName types.NamespacedName

		BeforeEach(func() {
			By("Creating test resources with bad configuration")
			name, scmSecret, scmProvider, gitRepo, pullRequest = pullRequestResources(ctx, "delete-without-scm-pr")

			typeNamespacedName = types.NamespacedName{
				Name:      name,
				Namespace: "default",
			}

			// Create a bad SCM provider configuration to prevent PR creation
			scmProvider.Spec.SecretRef = &v1.LocalObjectReference{Name: "non-existing-secret"}

			Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
			Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
			Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
			Expect(k8sClient.Create(ctx, pullRequest)).To(Succeed())

			By("Waiting for PullRequest to be reconciled but not create a PR on SCM")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, typeNamespacedName, pullRequest)).To(Succeed())
				// Should have an error condition but no status.id
				g.Expect(pullRequest.Status.ID).To(BeEmpty())
				g.Expect(pullRequest.Status.Conditions).ToNot(BeEmpty())
			}, constants.EventuallyTimeout).Should(Succeed())
		})

		It("should successfully delete a PullRequest with empty status.id without getting stuck", func() {
			By("Deleting the PullRequest")
			Expect(k8sClient.Delete(ctx, pullRequest)).To(Succeed())

			By("Verifying the PullRequest is deleted successfully without getting stuck")
			Eventually(func(g Gomega) {
				err := k8sClient.Get(ctx, typeNamespacedName, pullRequest)
				g.Expect(err).To(HaveOccurred())
				g.Expect(err.Error()).To(ContainSubstring("pullrequests.promoter.argoproj.io \"" + name + "\" not found"))
			}, constants.EventuallyTimeout).Should(Succeed())
		})
	})

	Context("When deleting resources with finalizers", func() {
		Context("When PullRequest depends on GitRepository", func() {
			var name string
			var scmSecret *v1.Secret
			var scmProvider *promoterv1alpha1.ScmProvider
			var gitRepo *promoterv1alpha1.GitRepository
			var pullRequest *promoterv1alpha1.PullRequest
			var typeNamespacedName types.NamespacedName

			BeforeEach(func() {
				By("Creating the resource hierarchy")
				name, scmSecret, scmProvider, gitRepo, pullRequest = pullRequestResources(ctx, "finalizer-test-gitrepo")

				typeNamespacedName = types.NamespacedName{
					Name:      name,
					Namespace: "default",
				}

				Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
				Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
				Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
				Expect(k8sClient.Create(ctx, pullRequest)).To(Succeed())

				By("Waiting for GitRepository finalizer and PullRequest to be ready")
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, gitRepo)).To(Succeed())
					g.Expect(gitRepo.Finalizers).To(ContainElement(promoterv1alpha1.GitRepositoryFinalizer))
				}, constants.EventuallyTimeout).Should(Succeed())

				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, pullRequest)).To(Succeed())
					g.Expect(pullRequest.Status.State).To(Equal(promoterv1alpha1.PullRequestOpen))
				}, constants.EventuallyTimeout).Should(Succeed())
			})

			It("should prevent deletion of GitRepository while PullRequest exists", func() {
				By("Attempting to delete GitRepository while PullRequest exists")
				Expect(k8sClient.Delete(ctx, gitRepo)).To(Succeed())

				By("Verifying GitRepository is not deleted while PullRequest exists")
				Consistently(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, gitRepo)).To(Succeed(),
						"GitRepository was deleted while a referencing PullRequest still exists")
					g.Expect(gitRepo.DeletionTimestamp).ToNot(BeNil())
					g.Expect(gitRepo.Finalizers).To(ContainElement(promoterv1alpha1.GitRepositoryFinalizer),
						"GitRepository finalizer should remain until all referencing PullRequests are gone")
				}, "5s", "1s").Should(Succeed())

				By("Deleting the PullRequest")
				Expect(k8sClient.Delete(ctx, pullRequest)).To(Succeed())

				By("Verifying PullRequest is deleted")
				Eventually(func(g Gomega) {
					err := k8sClient.Get(ctx, typeNamespacedName, pullRequest)
					g.Expect(k8serrors.IsNotFound(err)).To(BeTrue())
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Verifying GitRepository is now deleted")
				Eventually(func(g Gomega) {
					err := k8sClient.Get(ctx, typeNamespacedName, gitRepo)
					g.Expect(k8serrors.IsNotFound(err)).To(BeTrue())
				}, constants.EventuallyTimeout).Should(Succeed())
			})
		})

		Context("When GitRepository depends on ScmProvider", func() {
			var name string
			var scmSecret *v1.Secret
			var scmProvider *promoterv1alpha1.ScmProvider
			var gitRepo *promoterv1alpha1.GitRepository
			var typeNamespacedName types.NamespacedName

			BeforeEach(func() {
				By("Creating the resource hierarchy")
				name, scmSecret, scmProvider, gitRepo, _ = pullRequestResources(ctx, "finalizer-test-scmprovider")

				typeNamespacedName = types.NamespacedName{
					Name:      name,
					Namespace: "default",
				}

				Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
				Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
				Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())

				By("Waiting for ScmProvider and GitRepository finalizers")
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, scmProvider)).To(Succeed())
					g.Expect(scmProvider.Finalizers).To(ContainElement(promoterv1alpha1.ScmProviderFinalizer))
				}, constants.EventuallyTimeout).Should(Succeed())

				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, gitRepo)).To(Succeed())
					g.Expect(gitRepo.Finalizers).To(ContainElement(promoterv1alpha1.GitRepositoryFinalizer))
				}, constants.EventuallyTimeout).Should(Succeed())
			})

			It("should prevent deletion of ScmProvider while GitRepository exists", func() {
				By("Attempting to delete ScmProvider while GitRepository exists")
				Expect(k8sClient.Delete(ctx, scmProvider)).To(Succeed())

				By("Verifying ScmProvider is not deleted while GitRepository exists")
				Consistently(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, scmProvider)).To(Succeed(),
						"ScmProvider was deleted while a referencing GitRepository still exists")
					g.Expect(scmProvider.DeletionTimestamp).ToNot(BeNil())
					g.Expect(scmProvider.Finalizers).To(ContainElement(promoterv1alpha1.ScmProviderFinalizer),
						"ScmProvider finalizer should remain until all referencing GitRepositories are gone")
				}, "5s", "1s").Should(Succeed())

				By("Deleting the GitRepository")
				Expect(k8sClient.Delete(ctx, gitRepo)).To(Succeed())

				By("Verifying GitRepository is deleted")
				Eventually(func(g Gomega) {
					err := k8sClient.Get(ctx, typeNamespacedName, gitRepo)
					g.Expect(k8serrors.IsNotFound(err)).To(BeTrue())
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Verifying ScmProvider is now deleted")
				Eventually(func(g Gomega) {
					err := k8sClient.Get(ctx, typeNamespacedName, scmProvider)
					g.Expect(k8serrors.IsNotFound(err)).To(BeTrue())
				}, constants.EventuallyTimeout).Should(Succeed())
			})
		})

		Context("When ScmProvider manages Secret finalizer", func() {
			var name string
			var scmSecret *v1.Secret
			var scmProvider *promoterv1alpha1.ScmProvider
			var typeNamespacedName types.NamespacedName

			BeforeEach(func() {
				By("Creating the resource hierarchy")
				name, scmSecret, scmProvider, _, _ = pullRequestResources(ctx, "finalizer-test-secret")

				typeNamespacedName = types.NamespacedName{
					Name:      name,
					Namespace: "default",
				}

				Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
				Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
			})

			AfterEach(func() {
				By("Cleaning up Secret")
				Expect(k8sClient.Delete(ctx, scmSecret)).To(Succeed())
			})

			It("should add finalizer to Secret when ScmProvider is created", func() {
				By("Waiting for ScmProvider to add finalizer to Secret")
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, scmSecret)).To(Succeed())
					g.Expect(scmSecret.Finalizers).To(ContainElement(promoterv1alpha1.ScmProviderSecretFinalizer))
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Verifying ScmProvider has its own finalizer")
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, scmProvider)).To(Succeed())
					g.Expect(scmProvider.Finalizers).To(ContainElement(promoterv1alpha1.ScmProviderFinalizer))
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Deleting the ScmProvider")
				Expect(k8sClient.Delete(ctx, scmProvider)).To(Succeed())

				By("Verifying ScmProvider is deleted and Secret finalizer is removed")
				Eventually(func(g Gomega) {
					err := k8sClient.Get(ctx, typeNamespacedName, scmProvider)
					g.Expect(k8serrors.IsNotFound(err)).To(BeTrue())
				}, constants.EventuallyTimeout).Should(Succeed())

				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, scmSecret)).To(Succeed())
					g.Expect(scmSecret.Finalizers).ToNot(ContainElement(promoterv1alpha1.ScmProviderSecretFinalizer))
				}, constants.EventuallyTimeout).Should(Succeed())
			})
		})

		Context("When deleting entire resource hierarchy", func() {
			var name string
			var scmSecret *v1.Secret
			var scmProvider *promoterv1alpha1.ScmProvider
			var gitRepo *promoterv1alpha1.GitRepository
			var pullRequest *promoterv1alpha1.PullRequest
			var typeNamespacedName types.NamespacedName

			BeforeEach(func() {
				By("Creating the complete resource hierarchy")
				name, scmSecret, scmProvider, gitRepo, pullRequest = pullRequestResources(ctx, "finalizer-test-complete")

				typeNamespacedName = types.NamespacedName{
					Name:      name,
					Namespace: "default",
				}

				Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
				Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
				Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
				Expect(k8sClient.Create(ctx, pullRequest)).To(Succeed())

				By("Waiting for finalizers to be added")
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, scmSecret)).To(Succeed())
					g.Expect(scmSecret.Finalizers).To(ContainElement(promoterv1alpha1.ScmProviderSecretFinalizer))
				}, constants.EventuallyTimeout).Should(Succeed())

				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, scmProvider)).To(Succeed())
					g.Expect(scmProvider.Finalizers).To(ContainElement(promoterv1alpha1.ScmProviderFinalizer))
				}, constants.EventuallyTimeout).Should(Succeed())

				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, gitRepo)).To(Succeed())
					g.Expect(gitRepo.Finalizers).To(ContainElement(promoterv1alpha1.GitRepositoryFinalizer))
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Waiting for PullRequest to be ready")
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, pullRequest)).To(Succeed())
					g.Expect(pullRequest.Status.State).To(Equal(promoterv1alpha1.PullRequestOpen))
				}, constants.EventuallyTimeout).Should(Succeed())
			})

			It("should allow deletion of entire resource hierarchy when deleting from top down", func() {
				By("Deleting from top down: PullRequest, GitRepository, ScmProvider, Secret")
				Expect(k8sClient.Delete(ctx, pullRequest)).To(Succeed())
				Eventually(func(g Gomega) {
					err := k8sClient.Get(ctx, typeNamespacedName, pullRequest)
					g.Expect(k8serrors.IsNotFound(err)).To(BeTrue())
				}, constants.EventuallyTimeout).Should(Succeed())

				Expect(k8sClient.Delete(ctx, gitRepo)).To(Succeed())
				Eventually(func(g Gomega) {
					err := k8sClient.Get(ctx, typeNamespacedName, gitRepo)
					g.Expect(k8serrors.IsNotFound(err)).To(BeTrue())
				}, constants.EventuallyTimeout).Should(Succeed())

				Expect(k8sClient.Delete(ctx, scmProvider)).To(Succeed())
				Eventually(func(g Gomega) {
					err := k8sClient.Get(ctx, typeNamespacedName, scmProvider)
					g.Expect(k8serrors.IsNotFound(err)).To(BeTrue())
				}, constants.EventuallyTimeout).Should(Succeed())

				Expect(k8sClient.Delete(ctx, scmSecret)).To(Succeed())
				Eventually(func(g Gomega) {
					err := k8sClient.Get(ctx, typeNamespacedName, scmSecret)
					g.Expect(k8serrors.IsNotFound(err)).To(BeTrue())
				}, constants.EventuallyTimeout).Should(Succeed())
			})
		})

		Context("When merge persists status before deletion", func() {
			var name string
			var scmSecret *v1.Secret
			var scmProvider *promoterv1alpha1.ScmProvider
			var gitRepo *promoterv1alpha1.GitRepository
			var pullRequest *promoterv1alpha1.PullRequest
			var typeNamespacedName types.NamespacedName
			var mergeSha string

			BeforeEach(func() {
				By("Creating test resources with branches that exist in test setup")
				name, scmSecret, scmProvider, gitRepo, pullRequest = pullRequestResources(ctx, "status-persist-merge-test")

				// Override branches to use ones that exist in the test git server setup
				pullRequest.Spec.TargetBranch = testBranchDevelopment
				pullRequest.Spec.SourceBranch = testBranchDevelopmentNext

				// Get the actual SHA of the source branch to use as mergeSha
				typeNamespacedName = types.NamespacedName{
					Name:      name,
					Namespace: "default",
				}

				Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
				Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
				Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
				Expect(k8sClient.Create(ctx, pullRequest)).To(Succeed())

				By("Waiting for PullRequest to be open and getting actual merge SHA")
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, pullRequest)).To(Succeed())
					g.Expect(pullRequest.Status.State).To(Equal(promoterv1alpha1.PullRequestOpen))
					g.Expect(pullRequest.Status.ID).ToNot(BeEmpty())
				}, constants.EventuallyTimeout).Should(Succeed())

				// Get the actual SHA of the source branch for the merge
				mergeSha = getGitBranchSHA(ctx, gitRepo, pullRequest.Spec.SourceBranch)
			})

			It("should persist merged status and the SCM-reported merged target sha before deletion via defer", func() {
				// Watch for merged status BEFORE we request the merge, to catch the narrow window where:
				//   1. Status has been persisted as "merged"
				//   2. But PR hasn't been deleted yet
				// This proves the two-step process works correctly.
				mergedStatusObserved := watchPullRequestStatus(ctx, typeNamespacedName, func(pr *promoterv1alpha1.PullRequest) bool {
					return pr.Status.State == promoterv1alpha1.PullRequestMerged
				})

				By("Requesting merge by setting spec.state to merged with correct SHA")
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, pullRequest)).To(Succeed())
					pullRequest.Spec.MergeSha = mergeSha
					pullRequest.Spec.State = promoterv1alpha1.PullRequestMerged
					g.Expect(k8sClient.Update(ctx, pullRequest)).To(Succeed())
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Verifying status.state was observed as merged WHILE PR still existed")
				// This is the critical assertion: we MUST have observed status.state = merged
				// with the PR resource still present in the cluster. This proves:
				// 1. The merge reconciliation updated status in memory
				// 2. The deferred HandleReconciliationResult persisted it to etcd
				// 3. The PR was NOT deleted in that same reconciliation (done=true caused requeue)
				// 4. Our watch caught the state between persist and delete
				// If the old code (inline delete) were active, we'd never observe this state
				// because the PR would be deleted before the status could be persisted.
				var observedStatus promoterv1alpha1.PullRequestStatus
				Eventually(mergedStatusObserved, constants.EventuallyTimeout).Should(Receive(&observedStatus),
					"Should have observed merged status before deletion")

				By("Verifying the merged target sha from the merge response was persisted alongside the merged state")
				// When the provider reports the resulting target-branch commit in its merge response, the
				// sha must land in the same status write as state=merged rather than waiting for a Get-by-ID recovery.
				if scmTarget.mergeReportsTargetSha() {
					Expect(observedStatus.MergedTargetSha).To(Equal(
						getGitBranchSHA(ctx, gitRepo, pullRequest.Spec.TargetBranch)))
				}

				By("Verifying the PullRequest is then deleted on next reconciliation")
				// Now that we've proven the status was persisted, the NEXT reconciliation
				// should see status.state = merged in cleanupTerminalStates and delete it.
				Eventually(func(g Gomega) {
					err := k8sClient.Get(ctx, typeNamespacedName, pullRequest)
					g.Expect(err).To(HaveOccurred())
					g.Expect(err.Error()).To(ContainSubstring("pullrequests.promoter.argoproj.io \"" + name + "\" not found"))
				}, constants.EventuallyTimeout).Should(Succeed())
			})
		})
	})

	Context("When a controller-initiated merge/close already completed on the provider but status was not persisted", func() {
		var name string
		var scmSecret *v1.Secret
		var scmProvider *promoterv1alpha1.ScmProvider
		var gitRepo *promoterv1alpha1.GitRepository
		var pullRequest *promoterv1alpha1.PullRequest
		var typeNamespacedName types.NamespacedName

		BeforeEach(func() {
			By("Creating test resources")
			name, scmSecret, scmProvider, gitRepo, pullRequest = pullRequestResources(ctx, "lost-status-recovery")

			typeNamespacedName = types.NamespacedName{
				Name:      name,
				Namespace: "default",
			}

			Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
			Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
			Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
			Expect(k8sClient.Create(ctx, pullRequest)).To(Succeed())

			By("Waiting for PullRequest to be open")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, typeNamespacedName, pullRequest)).To(Succeed())
				g.Expect(pullRequest.Status.State).To(Equal(promoterv1alpha1.PullRequestOpen))
				g.Expect(pullRequest.Status.ID).ToNot(BeEmpty())
			}, constants.EventuallyTimeout).Should(Succeed())
		})

		It("should recover mergedTargetSha via Get-by-ID before deleting when the merge response omitted it", Label(fakeSCMOnlyLabel), func() {
			mergedTargetSha := pullRequest.Spec.MergeSha

			// Get-by-ID persists mergedTargetSha and the NEXT reconcile releases the finalizer, so without
			// another finalizer the object is gone almost at once. Retain it so the status can be checked.
			release := retainPullRequest(ctx, typeNamespacedName)

			By("Marking the PR merged on the fake SCM without going through the merge API (async providers omit CommitSHA from Merge)")
			fakeProvider := fake.NewFakePullRequestProvider(k8sClient)
			Expect(fakeProvider.MarkMergedExternally(ctx, *pullRequest, mergedTargetSha)).To(Succeed())

			By("Setting spec.state to merged while status still reflects the pre-sync open state")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, typeNamespacedName, pullRequest)).To(Succeed())
				pullRequest.Spec.State = promoterv1alpha1.PullRequestMerged
				g.Expect(k8sClient.Update(ctx, pullRequest)).To(Succeed())
			}, constants.EventuallyTimeout).Should(Succeed())

			By("Verifying Get-by-ID records mergedTargetSha before the PullRequest is deleted")
			expectReleasedAsMerged(ctx, typeNamespacedName, mergedTargetSha)
			release()

			Eventually(func(g Gomega) {
				err := k8sClient.Get(ctx, typeNamespacedName, pullRequest)
				g.Expect(k8serrors.IsNotFound(err)).To(BeTrue())
			}, constants.EventuallyTimeout).Should(Succeed())
		})

		It("should recover and delete the PR when spec.state=closed but the PR is already gone from the provider", Label(fakeSCMOnlyLabel), func() {
			By("Removing the PR from the fake provider to simulate it was already closed on the SCM (e.g. close happened but status update was lost)")
			fakeProvider := fake.NewFakePullRequestProvider(k8sClient)
			Expect(fakeProvider.DeletePullRequest(ctx, *pullRequest)).To(Succeed())

			By("Setting spec.state to closed (as the CTP controller would have done)")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, typeNamespacedName, pullRequest)).To(Succeed())
				pullRequest.Spec.State = promoterv1alpha1.PullRequestClosed
				g.Expect(k8sClient.Update(ctx, pullRequest)).To(Succeed())
			}, constants.EventuallyTimeout).Should(Succeed())

			By("Verifying the PullRequest is cleaned up (not stuck in an error loop trying to re-close)")
			Eventually(func(g Gomega) {
				err := k8sClient.Get(ctx, typeNamespacedName, pullRequest)
				g.Expect(err).To(HaveOccurred())
				g.Expect(err.Error()).To(ContainSubstring("pullrequests.promoter.argoproj.io \"" + name + "\" not found"))
			}, constants.EventuallyTimeout).Should(Succeed())
		})
	})

	Context("When the SCM completes a merge asynchronously", func() {
		var name string
		var scmSecret *v1.Secret
		var scmProvider *promoterv1alpha1.ScmProvider
		var gitRepo *promoterv1alpha1.GitRepository
		var pullRequest *promoterv1alpha1.PullRequest
		var typeNamespacedName types.NamespacedName

		BeforeEach(func() {
			By("Creating test resources")
			name, scmSecret, scmProvider, gitRepo, pullRequest = pullRequestResources(ctx, "async-merge")

			typeNamespacedName = types.NamespacedName{
				Name:      name,
				Namespace: "default",
			}

			Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
			Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
			Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
			Expect(k8sClient.Create(ctx, pullRequest)).To(Succeed())

			By("Waiting for PullRequest to be open")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, typeNamespacedName, pullRequest)).To(Succeed())
				g.Expect(pullRequest.Status.State).To(Equal(promoterv1alpha1.PullRequestOpen))
				g.Expect(pullRequest.Status.ID).ToNot(BeEmpty())
			}, constants.EventuallyTimeout).Should(Succeed())
		})

		It("should not close the PR while the SCM still reports it open after the merge", Label(fakeSCMOnlyLabel), func() {
			fakeProvider := fake.NewFakePullRequestProvider(k8sClient)

			By("Recording status.state merged while the SCM still reports the PR open, like an accepted Azure DevOps completion")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, typeNamespacedName, pullRequest)).To(Succeed())
				pullRequest.Status.State = promoterv1alpha1.PullRequestMerged
				g.Expect(k8sClient.Status().Update(ctx, pullRequest)).To(Succeed())
			}, constants.EventuallyTimeout).Should(Succeed())

			By("Verifying the PR stays open on the SCM and the PullRequest keeps waiting while terminating")
			Consistently(func(g Gomega) {
				_, state, _, err := fakeProvider.GetRecordedState(ctx, *pullRequest)
				g.Expect(err).ToNot(HaveOccurred())
				g.Expect(state).To(Equal(promoterv1alpha1.PullRequestOpen))

				var current promoterv1alpha1.PullRequest
				g.Expect(k8sClient.Get(ctx, typeNamespacedName, &current)).To(Succeed())
				g.Expect(current.Status.State).To(Equal(promoterv1alpha1.PullRequestMerged))
			}, 3*time.Second, 100*time.Millisecond).Should(Succeed())

			By("Completing the merge on the SCM")
			mergedTargetSha := pullRequest.Spec.MergeSha
			Expect(fakeProvider.MarkMergedExternally(ctx, *pullRequest, mergedTargetSha)).To(Succeed())

			By("Verifying the PullRequest is released once the SCM reports it merged")
			Eventually(func(g Gomega) {
				err := k8sClient.Get(ctx, typeNamespacedName, pullRequest)
				g.Expect(k8serrors.IsNotFound(err)).To(BeTrue())
			}, constants.EventuallyTimeout).Should(Succeed())

			_, state, _, err := fakeProvider.GetRecordedState(ctx, *pullRequest)
			Expect(err).ToNot(HaveOccurred())
			Expect(state).To(Equal(promoterv1alpha1.PullRequestMerged))
		})
	})

	Context("When a PullRequest is externally merged or closed", func() {
		var name string
		var scmSecret *v1.Secret
		var scmProvider *promoterv1alpha1.ScmProvider
		var gitRepo *promoterv1alpha1.GitRepository
		var pullRequest *promoterv1alpha1.PullRequest
		var typeNamespacedName types.NamespacedName

		BeforeEach(func() {
			By("Creating test resources")
			name, scmSecret, scmProvider, gitRepo, pullRequest = pullRequestResources(ctx, "externally-merged-closed")

			typeNamespacedName = types.NamespacedName{
				Name:      name,
				Namespace: "default",
			}

			Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
			Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
			Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
			Expect(k8sClient.Create(ctx, pullRequest)).To(Succeed())

			By("Waiting for PullRequest to be open")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, typeNamespacedName, pullRequest)).To(Succeed())
				g.Expect(pullRequest.Status.State).To(Equal(promoterv1alpha1.PullRequestOpen))
				g.Expect(pullRequest.Status.ID).ToNot(BeEmpty())
			}, constants.EventuallyTimeout).Should(Succeed())
		})

		It("should set merged-or-closed then resolve to unknown and delete the PR when not found on provider", Label(fakeSCMOnlyLabel), func() {
			By("Simulating external deletion by removing PR from fake provider")
			// Get the fake provider and delete the PR from its internal map.
			// This simulates the PR being merged/closed externally on the SCM provider.
			fakeProvider := fake.NewFakePullRequestProvider(k8sClient)
			Expect(fakeProvider.DeletePullRequest(ctx, *pullRequest)).To(Succeed())

			By("Triggering reconciliation by updating the PR spec")
			triggerPRReconcile(ctx, typeNamespacedName, pullRequest)

			By("Checking if PR has owner references to verify propagation to CTP and PS")
			// If the PR is owned by a CTP, verify that merged-or-closed (then unknown) propagates.
			var ctp *promoterv1alpha1.ChangeTransferPolicy
			var promotionStrategy *promoterv1alpha1.PromotionStrategy
			if len(pullRequest.OwnerReferences) > 0 {
				ownerRef := pullRequest.OwnerReferences[0]
				if ownerRef.Kind == "ChangeTransferPolicy" {
					ctp = &promoterv1alpha1.ChangeTransferPolicy{}
					ctpName := types.NamespacedName{
						Name:      ownerRef.Name,
						Namespace: pullRequest.Namespace,
					}
					// Check CTP status before PR is deleted.
					Eventually(func(g Gomega) {
						g.Expect(k8sClient.Get(ctx, ctpName, ctp)).To(Succeed())
						if ctp.Status.PullRequest != nil {
							g.Expect(ctp.Status.PullRequest.State).To(SatisfyAny(
								Equal(promoterv1alpha1.PullRequestMergedOrClosed),
								Equal(promoterv1alpha1.PullRequestUnknown),
							))
						}
					}, constants.EventuallyTimeout).Should(Succeed())

					// Check PromotionStrategy status if CTP has owner references.
					if len(ctp.OwnerReferences) > 0 {
						psOwnerRef := ctp.OwnerReferences[0]
						if psOwnerRef.Kind == "PromotionStrategy" {
							promotionStrategy = &promoterv1alpha1.PromotionStrategy{}
							psName := types.NamespacedName{
								Name:      psOwnerRef.Name,
								Namespace: ctp.Namespace,
							}
							Eventually(func(g Gomega) {
								g.Expect(k8sClient.Get(ctx, psName, promotionStrategy)).To(Succeed())
								// Find the environment that matches this CTP's active branch.
								for _, envStatus := range promotionStrategy.Status.Environments {
									if envStatus.Branch == ctp.Spec.ActiveBranch && envStatus.PullRequest != nil {
										g.Expect(envStatus.PullRequest.State).To(SatisfyAny(
											Equal(promoterv1alpha1.PullRequestMergedOrClosed),
											Equal(promoterv1alpha1.PullRequestUnknown),
										))
										return
									}
								}
								g.Expect(false).To(BeTrue(), "Could not find matching environment status in PromotionStrategy")
							}, constants.EventuallyTimeout).Should(Succeed())
						}
					}
				}
			}

			By("Verifying the PullRequest is deleted after terminal resolution")
			// merged-or-closed is terminal: the next reconcile deletes the CR. We verify deletion instead of
			// checking status.state on the PR directly because the object is removed in the same cycle,
			// making it impossible to observe merged-or-closed on the live resource.
			Eventually(func(g Gomega) {
				err := k8sClient.Get(ctx, typeNamespacedName, pullRequest)
				g.Expect(err).To(HaveOccurred())
				g.Expect(err.Error()).To(ContainSubstring("pullrequests.promoter.argoproj.io \"" + name + "\" not found"))
			}, constants.EventuallyTimeout).Should(Succeed())

			By("Verifying a PullRequestExternallyMergedOrClosed event was emitted")
			Eventually(func(g Gomega) {
				var eventList v1.EventList
				g.Expect(k8sClient.List(ctx, &eventList, client.InNamespace("default"))).To(Succeed())
				expectEventEmitted(g, hasEventWithReason(eventList, name, constants.PullRequestExternallyMergedOrClosedReason))
			}, constants.EventuallyTimeout).Should(Succeed())

			By("Verifying CTP status preserves unknown SCM outcome after PR deletion")
			// After the PR is deleted, the CTP should still maintain the resolved outcome.
			// This allows the CTP to keep a record of what happened to the PR.
			if ctp != nil {
				ctpName := types.NamespacedName{
					Name:      pullRequest.OwnerReferences[0].Name,
					Namespace: pullRequest.Namespace,
				}

				// Trigger CTP reconciliation using the channel-based enqueue function.
				enqueueCTP(ctpName.Namespace, ctpName.Name)

				// Verify CTP status preserved the unknown outcome after PR deletion.
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, ctpName, ctp)).To(Succeed())
					g.Expect(ctp.Status.PullRequest).ToNot(BeNil(), "CTP should preserve PR status after PR deletion")
					g.Expect(ctp.Status.PullRequest.State).To(Equal(promoterv1alpha1.PullRequestUnknown))
				}, constants.EventuallyTimeout).Should(Succeed())
			}
		})

		It("should report an error instead of closing a PR that Get reports open after FindOpen missed it", Label(fakeSCMOnlyLabel), func() {
			// FindOpen missing a PR that is still open is a provider bug (issue #2371: GitHub resolves the head filter
			// to a same-owner parent repository), not evidence that the PR was merged or closed. Closing the PR then
			// starts a create/close loop, so the contradiction must surface as an error and leave the PR alone.
			fakeProvider := fake.NewFakePullRequestProvider(k8sClient)
			releasePullRequestFinalizerOnCleanup(typeNamespacedName)

			By("Making FindOpen miss the PR while Get still finds it open")
			Expect(fakeProvider.SetHideFromFindOpen(ctx, *pullRequest, true)).To(Succeed())
			triggerPRReconcile(ctx, typeNamespacedName, pullRequest)

			By("Verifying the PR on the SCM was never closed")
			Consistently(func(g Gomega) {
				exists, state, _, err := fakeProvider.GetRecordedState(ctx, *pullRequest)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(exists).To(BeTrue())
				g.Expect(state).To(Equal(promoterv1alpha1.PullRequestOpen))
			}, 3*time.Second, 100*time.Millisecond).Should(Succeed())

			By("Verifying the contradiction is reported on the PullRequest")
			expectPullRequestHeldWithReconciliationError(typeNamespacedName)
		})

		It("should report an error instead of closing the PR when status is merged-or-closed but the PR is still open", func() {
			// merged-or-closed records that FindOpen did not find the PR. If Get then finds it open, one of the two
			// reads is wrong, and closing the PR on that basis is what drives the issue #2371 loop.
			releasePullRequestFinalizerOnCleanup(typeNamespacedName)

			By("Recording merged-or-closed while the PR is in fact still open on the SCM")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, typeNamespacedName, pullRequest)).To(Succeed())
				pullRequest.Status.State = promoterv1alpha1.PullRequestMergedOrClosed
				g.Expect(k8sClient.Status().Update(ctx, pullRequest)).To(Succeed())
			}, constants.EventuallyTimeout).Should(Succeed())

			By("Verifying the PullRequest is held by the finalizer and reports the contradiction")
			expectPullRequestHeldWithReconciliationError(typeNamespacedName)
		})

		It("should set state merged and mergedTargetSha when externally merged on provider", Label(fakeSCMOnlyLabel), func() {
			mergedTargetSha := pullRequest.Spec.MergeSha

			// The reconcile that learns about the external merge persists status and the NEXT one releases the
			// finalizer, so without another finalizer the object is gone almost at once. Retain it so the
			// status can be checked.
			release := retainPullRequest(ctx, typeNamespacedName)

			By("Simulating external merge on the fake SCM")
			fakeProvider := fake.NewFakePullRequestProvider(k8sClient)
			Expect(fakeProvider.MarkMergedExternally(ctx, *pullRequest, mergedTargetSha)).To(Succeed())

			By("Triggering reconciliation by updating the PR spec")
			triggerPRReconcile(ctx, typeNamespacedName, pullRequest)

			By("Verifying state merged and the SCM-reported mergedTargetSha were persisted before deletion")
			// A Get-by-ID that reports the PR merged is authoritative, so the sha is recorded and we
			// resolve to status.state merged rather than merged-or-closed/unknown.
			expectReleasedAsMerged(ctx, typeNamespacedName, mergedTargetSha)
			release()

			By("Verifying the PullRequest is deleted after mergedTargetSha is persisted")
			Eventually(func(g Gomega) {
				err := k8sClient.Get(ctx, typeNamespacedName, pullRequest)
				g.Expect(err).To(HaveOccurred())
				g.Expect(err.Error()).To(ContainSubstring("pullrequests.promoter.argoproj.io \"" + name + "\" not found"))
			}, constants.EventuallyTimeout).Should(Succeed())
		})

		It("should record the merge sha when the resource is deleted before the external merge is observed", Label(fakeSCMOnlyLabel), func() {
			// The deletion reconcile is the first one to run after the external merge, so the merge sha is
			// only recoverable if deletion finalization asks the SCM before releasing the finalizer.
			mergedTargetSha := pullRequest.Spec.MergeSha

			// The resource disappears as soon as finalization completes, so retain it to check the status
			// finalization left.
			release := retainPullRequest(ctx, typeNamespacedName)

			By("Simulating external merge on the fake SCM without letting the controller observe it")
			fakeProvider := fake.NewFakePullRequestProvider(k8sClient)
			Expect(fakeProvider.MarkMergedExternally(ctx, *pullRequest, mergedTargetSha)).To(Succeed())

			By("Deleting the PullRequest resource, with no other finalizer holding it")
			Expect(k8sClient.Get(ctx, typeNamespacedName, pullRequest)).To(Succeed())
			Expect(k8sClient.Delete(ctx, pullRequest)).To(Succeed())

			By("Verifying deletion finalization recorded the merged state and sha before releasing the object")
			// A Get-by-ID that reports the PR merged is authoritative, so the sha is recorded and we
			// resolve to status.state merged rather than merged-or-closed/unknown.
			expectReleasedAsMerged(ctx, typeNamespacedName, mergedTargetSha)
			release()

			By("Verifying the PullRequest is then deleted")
			Eventually(func(g Gomega) {
				err := k8sClient.Get(ctx, typeNamespacedName, pullRequest)
				g.Expect(k8serrors.IsNotFound(err)).To(BeTrue())
			}, constants.EventuallyTimeout).Should(Succeed())
		})
	})

	Context("When deleting a PullRequest that already has an SCM PR but is blocked by another finalizer", func() {
		const blockingFinalizer = "promoter.argoproj.io/test-will-not-remove"

		var name string
		var scmSecret *v1.Secret
		var scmProvider *promoterv1alpha1.ScmProvider
		var gitRepo *promoterv1alpha1.GitRepository
		var pullRequest *promoterv1alpha1.PullRequest
		var typeNamespacedName types.NamespacedName

		BeforeEach(func() {
			name, scmSecret, scmProvider, gitRepo, pullRequest = pullRequestResources(ctx, "delete-blocked-finalizer")

			typeNamespacedName = types.NamespacedName{
				Name:      name,
				Namespace: "default",
			}

			Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
			Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
			Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
			Expect(k8sClient.Create(ctx, pullRequest)).To(Succeed())

			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, typeNamespacedName, pullRequest)).To(Succeed())
				g.Expect(pullRequest.Status.State).To(Equal(promoterv1alpha1.PullRequestOpen))
				g.Expect(pullRequest.Status.ID).ToNot(BeEmpty())
			}, constants.EventuallyTimeout).Should(Succeed())

			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, typeNamespacedName, pullRequest)).To(Succeed())
				g.Expect(pullRequest.Finalizers).To(ContainElement(promoterv1alpha1.PullRequestFinalizer))
			}, constants.EventuallyTimeout).Should(Succeed())

			By("Adding a finalizer that will not be removed, simulating another controller retaining the object")
			Expect(k8sClient.Get(ctx, typeNamespacedName, pullRequest)).To(Succeed())
			base := pullRequest.DeepCopy()
			pullRequest.Finalizers = append(pullRequest.Finalizers, blockingFinalizer)
			Expect(k8sClient.Patch(ctx, pullRequest, client.MergeFrom(base))).To(Succeed())
		})

		AfterEach(func() {
			var pr promoterv1alpha1.PullRequest
			if err := k8sClient.Get(ctx, typeNamespacedName, &pr); err != nil {
				return
			}
			if pr.DeletionTimestamp == nil {
				return
			}
			var kept []string
			for _, f := range pr.Finalizers {
				if f != blockingFinalizer {
					kept = append(kept, f)
				}
			}
			if len(kept) == len(pr.Finalizers) {
				return
			}
			base := pr.DeepCopy()
			pr.Finalizers = kept
			_ = k8sClient.Patch(ctx, &pr, client.MergeFrom(base))
		})

		It("should close the SCM PR, set status closed when status syncs, and not spam FindOpen while terminating", Label(fakeSCMOnlyLabel), func() {
			fake.ResetPullRequestCallCounts(pullRequest.UID)

			// Status must be persisted as closed before the promoter finalizer is released so the
			// owning ChangeTransferPolicy can read the terminal outcome while the object still exists.
			//
			// The closed-status-but-finalizer-still-held state is a single, narrow intermediate
			// resourceVersion: it exists only between the "Closing PullRequest" reconcile that persists
			// status.state=Closed and the very next reconcile that releases the finalizer, which in this
			// envtest setup can be under 15ms apart. A fixed-interval Get-poll can straddle that window
			// under CI load, where any single Get can itself take longer than the window it's trying to
			// sample -- that's a sampling gap, not evidence the controller skipped persisting the status.
			// A watch has no such gap: the API server delivers every resourceVersion transition in order,
			// so the intermediate state can't be missed regardless of how narrow it is or how slow the
			// test runner is. The watch must start before Delete below so the first relevant event isn't
			// missed to the same race this is fixing.
			closedStatusObserved := watchPullRequestStatus(ctx, typeNamespacedName, func(pr *promoterv1alpha1.PullRequest) bool {
				return pr.Status.State == promoterv1alpha1.PullRequestClosed &&
					controllerutil.ContainsFinalizer(pr, promoterv1alpha1.PullRequestFinalizer)
			})

			By("Deleting the PullRequest (object remains until the blocking finalizer is cleared)")
			Expect(k8sClient.Get(ctx, typeNamespacedName, pullRequest)).To(Succeed())
			Expect(k8sClient.Delete(ctx, pullRequest)).To(Succeed())

			fakeProvider := fake.NewFakePullRequestProvider(k8sClient)

			By("Waiting for closed status to be persisted while the promoter finalizer is still held")
			var observedStatus promoterv1alpha1.PullRequestStatus
			Eventually(closedStatusObserved, constants.EventuallyTimeout).Should(Receive(&observedStatus),
				"closed status should be persisted before the promoter finalizer is released")

			By("Waiting for the promoter's finalizer to run (SCM close + remove promoter finalizer)")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, typeNamespacedName, pullRequest)).To(Succeed())
				g.Expect(pullRequest.DeletionTimestamp).ToNot(BeNil())
				g.Expect(pullRequest.Finalizers).NotTo(ContainElement(promoterv1alpha1.PullRequestFinalizer))
				g.Expect(pullRequest.Finalizers).To(ContainElement(blockingFinalizer))
			}, constants.EventuallyTimeout).Should(Succeed())

			By("Verifying the SCM-side PR was closed by deletion finalization logic")
			Eventually(func(g Gomega) {
				exists, state, _, err := fakeProvider.GetRecordedState(ctx, *pullRequest)
				g.Expect(err).ToNot(HaveOccurred())
				g.Expect(exists).To(BeTrue())
				g.Expect(state).To(Equal(promoterv1alpha1.PullRequestClosed))
			}, constants.EventuallyTimeout).Should(Succeed())

			By("Checking the number of FindOpen calls")

			findOpenBeforeBump := fake.FindOpenCallCount(pullRequest.UID)
			time.Sleep(150 * time.Millisecond)

			By("Verifying FindOpen is not invoked in a tight loop while the object is stuck terminating")
			findOpenAfterWindow := fake.FindOpenCallCount(pullRequest.UID)
			Expect(findOpenAfterWindow-findOpenBeforeBump).To(BeNumerically("<", 100),
				"FindOpen should not be polled repeatedly after the SCM PR is closed during deletion")

			snapshot := fake.FindOpenCallCount(pullRequest.UID)
			Consistently(func(g Gomega) {
				// Allow a small bump from a stray requeue; a regression still produces thousands of FindOpen calls.
				g.Expect(fake.FindOpenCallCount(pullRequest.UID)).To(BeNumerically("<=", snapshot+5))
			}, 2*time.Second, 50*time.Millisecond).Should(Succeed())

			By("Verifying status reflects closed after the SCM PR was closed during deletion")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, typeNamespacedName, pullRequest)).To(Succeed())
				g.Expect(pullRequest.Status.State).To(Equal(promoterv1alpha1.PullRequestClosed))
			}, constants.EventuallyTimeout).Should(Succeed())

			// Once the promoter finalizer is released this controller is done with the object, even
			// though the blocking finalizer keeps it around and reconciles keep arriving.
			By("Verifying a spec change on the terminating object is rejected by CEL immutability")
			afterRelease := fake.FindOpenCallCount(pullRequest.UID)
			Expect(k8sClient.Get(ctx, typeNamespacedName, pullRequest)).To(Succeed())
			base := pullRequest.DeepCopy()
			pullRequest.Spec.Title = pullRequest.Spec.Title + "-bumped"
			err := k8sClient.Patch(ctx, pullRequest, client.MergeFrom(base))
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("spec is immutable"))
			Consistently(func(g Gomega) {
				g.Expect(fake.FindOpenCallCount(pullRequest.UID)).To(Equal(afterRelease))
			}, 2*time.Second, 50*time.Millisecond).Should(Succeed())
		})
	})

	Context("When deleting a PullRequest after GitRepository is removed", func() {
		var name string
		var scmSecret *v1.Secret
		var scmProvider *promoterv1alpha1.ScmProvider
		var gitRepo *promoterv1alpha1.GitRepository
		var pullRequest *promoterv1alpha1.PullRequest
		var typeNamespacedName types.NamespacedName

		BeforeEach(func() {
			name, scmSecret, scmProvider, gitRepo, pullRequest = pullRequestResources(ctx, "delete-missing-gitrepo")

			typeNamespacedName = types.NamespacedName{
				Name:      name,
				Namespace: "default",
			}

			Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
			Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
			Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
			Expect(k8sClient.Create(ctx, pullRequest)).To(Succeed())

			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, typeNamespacedName, pullRequest)).To(Succeed())
				g.Expect(pullRequest.Status.State).To(Equal(promoterv1alpha1.PullRequestOpen))
				g.Expect(pullRequest.Status.ID).ToNot(BeEmpty())
				g.Expect(pullRequest.Finalizers).To(ContainElement(promoterv1alpha1.PullRequestFinalizer))
			}, constants.EventuallyTimeout).Should(Succeed())
		})

		AfterEach(func() {
			// Deferred so the dependencies are cleaned up even if the PullRequest wait below fails.
			defer func() {
				_ = client.IgnoreNotFound(k8sClient.Delete(ctx, gitRepo))
				_ = client.IgnoreNotFound(k8sClient.Delete(ctx, scmProvider))
				_ = client.IgnoreNotFound(k8sClient.Delete(ctx, scmSecret))
			}()

			// Delete first, then strip the finalizer. If the spec failed before deleting the PullRequest,
			// the reconciler may be unable to release the finalizer itself once the GitRepository is gone.
			_ = client.IgnoreNotFound(k8sClient.Delete(ctx, pullRequest))
			Eventually(func(g Gomega) {
				var pr promoterv1alpha1.PullRequest
				err := k8sClient.Get(ctx, typeNamespacedName, &pr)
				if k8serrors.IsNotFound(err) {
					return
				}
				g.Expect(err).NotTo(HaveOccurred())
				if controllerutil.ContainsFinalizer(&pr, promoterv1alpha1.PullRequestFinalizer) {
					base := pr.DeepCopy()
					controllerutil.RemoveFinalizer(&pr, promoterv1alpha1.PullRequestFinalizer)
					g.Expect(client.IgnoreNotFound(k8sClient.Patch(ctx, &pr, client.MergeFrom(base)))).To(Succeed())
				}
				g.Expect(k8serrors.IsNotFound(k8sClient.Get(ctx, typeNamespacedName, &pr))).To(BeTrue())
			}, constants.EventuallyTimeout).Should(Succeed())
		})

		It("should keep the finalizer and report which dependency is missing", func() {
			By("Removing GitRepository finalizer so the object can be deleted while the PullRequest remains")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, typeNamespacedName, gitRepo)).To(Succeed())
				g.Expect(gitRepo.Finalizers).To(ContainElement(promoterv1alpha1.GitRepositoryFinalizer))
			}, constants.EventuallyTimeout).Should(Succeed())

			Expect(k8sClient.Get(ctx, typeNamespacedName, gitRepo)).To(Succeed())
			base := gitRepo.DeepCopy()
			controllerutil.RemoveFinalizer(gitRepo, promoterv1alpha1.GitRepositoryFinalizer)
			Expect(k8sClient.Patch(ctx, gitRepo, client.MergeFrom(base))).To(Succeed())
			Expect(k8sClient.Delete(ctx, gitRepo)).To(Succeed())

			Eventually(func(g Gomega) {
				err := k8sClient.Get(ctx, typeNamespacedName, gitRepo)
				g.Expect(k8serrors.IsNotFound(err)).To(BeTrue())
			}, constants.EventuallyTimeout).Should(Succeed())

			// The reconciler resolves the GitRepository from the manager's informer cache, which can
			// lag the API server. Deleting the PullRequest before the cache drops the GitRepository
			// lets the reconciler build a provider from the stale copy, close the SCM pull request,
			// and release the finalizer, so the blocked deletion this spec checks never happens.
			By("Waiting for the manager's cache to drop the GitRepository")
			Eventually(func(g Gomega) {
				err := managerClient.Get(ctx, typeNamespacedName, &promoterv1alpha1.GitRepository{})
				g.Expect(k8serrors.IsNotFound(err)).To(BeTrue())
			}, constants.EventuallyTimeout).Should(Succeed())

			By("Deleting the PullRequest")
			Expect(k8sClient.Delete(ctx, pullRequest)).To(Succeed())

			By("Verifying deletion is blocked with an operator-facing dependency error")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, typeNamespacedName, pullRequest)).To(Succeed())
				g.Expect(pullRequest.DeletionTimestamp).ToNot(BeNil())
				g.Expect(pullRequest.Finalizers).To(ContainElement(promoterv1alpha1.PullRequestFinalizer))

				ready := meta.FindStatusCondition(pullRequest.Status.Conditions, string(conditions.Ready))
				g.Expect(ready).NotTo(BeNil())
				g.Expect(ready.Status).To(Equal(metav1.ConditionFalse))
				g.Expect(ready.Reason).To(Equal(string(conditions.ReconciliationError)))

				msg := ready.Message
				g.Expect(msg).To(ContainSubstring("Reconciliation failed"))
				g.Expect(msg).To(ContainSubstring("cannot close its SCM pull request"))
				g.Expect(msg).To(ContainSubstring("promoter.argoproj.io/GitRepository"))
				g.Expect(msg).To(ContainSubstring(name))
				g.Expect(msg).To(ContainSubstring(promoterv1alpha1.PullRequestFinalizer))
			}, constants.EventuallyTimeout).Should(Succeed())

			Consistently(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, typeNamespacedName, pullRequest)).To(Succeed())
				g.Expect(pullRequest.Finalizers).To(ContainElement(promoterv1alpha1.PullRequestFinalizer))
			}, "3s", "500ms").Should(Succeed())
		})
	})
})

var _ = Describe("pullRequestDeletionFinalizerLengthChangedPredicate", func() {
	pred := pullRequestDeletionFinalizerLengthChangedPredicate()

	It("enqueues when terminating and finalizer count changes", func() {
		now := metav1.Now()
		oldPR := &promoterv1alpha1.PullRequest{
			Generation:        1,
			DeletionTimestamp: &now,
			Finalizers:        []string{promoterv1alpha1.PullRequestFinalizer},
			ResourceVersion:   "1",
			Spec:              promoterv1alpha1.PullRequestSpec{State: promoterv1alpha1.PullRequestOpen},
		}
		newPR := oldPR.DeepCopy()
		newPR.Finalizers = nil
		Expect(pred.Update(event.UpdateEvent{ObjectOld: oldPR, ObjectNew: newPR})).To(BeTrue())
	})

	It("ignores updates when not terminating", func() {
		oldPR := &promoterv1alpha1.PullRequest{
			Generation: 1,
			Finalizers: []string{promoterv1alpha1.ChangeTransferPolicyPullRequestFinalizer},
			Spec:       promoterv1alpha1.PullRequestSpec{State: promoterv1alpha1.PullRequestOpen},
		}
		newPR := oldPR.DeepCopy()
		newPR.Finalizers = []string{
			promoterv1alpha1.ChangeTransferPolicyPullRequestFinalizer,
			promoterv1alpha1.PullRequestFinalizer,
		}
		Expect(pred.Update(event.UpdateEvent{ObjectOld: oldPR, ObjectNew: newPR})).To(BeFalse())
	})

	It("ignores terminating updates when finalizer count is unchanged", func() {
		now := metav1.Now()
		oldPR := &promoterv1alpha1.PullRequest{
			Generation:        1,
			DeletionTimestamp: &now,
			Finalizers:        []string{promoterv1alpha1.PullRequestFinalizer},
			Spec:              promoterv1alpha1.PullRequestSpec{State: promoterv1alpha1.PullRequestOpen},
		}
		newPR := oldPR.DeepCopy()
		newPR.ResourceVersion = "2"
		Expect(pred.Update(event.UpdateEvent{ObjectOld: oldPR, ObjectNew: newPR})).To(BeFalse())
	})
})

var _ = Describe("pullRequestStatusIsFinalized", func() {
	DescribeTable("finalized deletion outcomes",
		func(pr promoterv1alpha1.PullRequest, finalized bool) {
			Expect(pullRequestStatusIsFinalized(&pr)).To(Equal(finalized))
		},
		Entry("empty id",
			promoterv1alpha1.PullRequest{Status: promoterv1alpha1.PullRequestStatus{}},
			true,
		),
		Entry("closed",
			promoterv1alpha1.PullRequest{Status: promoterv1alpha1.PullRequestStatus{State: promoterv1alpha1.PullRequestClosed, ID: "1"}},
			true,
		),
		Entry("unknown",
			promoterv1alpha1.PullRequest{Status: promoterv1alpha1.PullRequestStatus{State: promoterv1alpha1.PullRequestUnknown, ID: "1"}},
			true,
		),
		Entry("merged with sha",
			promoterv1alpha1.PullRequest{Status: promoterv1alpha1.PullRequestStatus{State: promoterv1alpha1.PullRequestMerged, ID: "1", MergedTargetSha: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}},
			true,
		),
		Entry("merged without sha",
			promoterv1alpha1.PullRequest{Status: promoterv1alpha1.PullRequestStatus{State: promoterv1alpha1.PullRequestMerged, ID: "42"}},
			false,
		),
		Entry("merged-or-closed",
			promoterv1alpha1.PullRequest{Status: promoterv1alpha1.PullRequestStatus{State: promoterv1alpha1.PullRequestMergedOrClosed, ID: "1"}},
			false,
		),
		Entry("open",
			promoterv1alpha1.PullRequest{Status: promoterv1alpha1.PullRequestStatus{State: promoterv1alpha1.PullRequestOpen, ID: "1"}},
			false,
		),
	)
})

var _ = Describe("pullRequestStatusIsTerminal", func() {
	DescribeTable("terminal live outcomes",
		func(pr promoterv1alpha1.PullRequest, terminal bool) {
			Expect(pullRequestStatusIsTerminal(&pr)).To(Equal(terminal))
		},
		Entry("open",
			promoterv1alpha1.PullRequest{Status: promoterv1alpha1.PullRequestStatus{State: promoterv1alpha1.PullRequestOpen}},
			false,
		),
		Entry("spec closed",
			promoterv1alpha1.PullRequest{Spec: promoterv1alpha1.PullRequestSpec{State: promoterv1alpha1.PullRequestClosed}},
			true,
		),
		Entry("merged",
			promoterv1alpha1.PullRequest{Status: promoterv1alpha1.PullRequestStatus{State: promoterv1alpha1.PullRequestMerged, ID: "1", MergedTargetSha: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}},
			true,
		),
		Entry("merged without mergedTargetSha",
			promoterv1alpha1.PullRequest{Status: promoterv1alpha1.PullRequestStatus{State: promoterv1alpha1.PullRequestMerged, ID: "1"}},
			true,
		),
		Entry("closed",
			promoterv1alpha1.PullRequest{Status: promoterv1alpha1.PullRequestStatus{State: promoterv1alpha1.PullRequestClosed}},
			true,
		),
		Entry("merged-or-closed",
			promoterv1alpha1.PullRequest{Status: promoterv1alpha1.PullRequestStatus{State: promoterv1alpha1.PullRequestMergedOrClosed, ID: "1"}},
			true,
		),
		Entry("unknown",
			promoterv1alpha1.PullRequest{Status: promoterv1alpha1.PullRequestStatus{State: promoterv1alpha1.PullRequestUnknown, ID: "1"}},
			false,
		),
	)
})

var _ = Describe("pullRequestStatusTransitionPredicate", func() {
	pred := pullRequestStatusTransitionPredicate()

	It("enqueues on transition to terminal status without generation bump", func() {
		oldPR := &promoterv1alpha1.PullRequest{
			Generation: 1, ResourceVersion: "1",
			Spec:   promoterv1alpha1.PullRequestSpec{State: promoterv1alpha1.PullRequestOpen},
			Status: promoterv1alpha1.PullRequestStatus{State: promoterv1alpha1.PullRequestOpen, ID: "1"},
		}
		newPR := oldPR.DeepCopy()
		newPR.ResourceVersion = "2"
		newPR.Status.State = promoterv1alpha1.PullRequestMergedOrClosed
		Expect(pred.Update(event.UpdateEvent{ObjectOld: oldPR, ObjectNew: newPR})).To(BeTrue())
	})
})

var _ = Describe("shouldSkipSCMSync", func() {
	openPRWithStatus := func() *promoterv1alpha1.PullRequest {
		pr := &promoterv1alpha1.PullRequest{
			Generation: 2,
			Spec: promoterv1alpha1.PullRequestSpec{
				Title:       "title",
				Description: "description",
				State:       promoterv1alpha1.PullRequestOpen,
				Commit:      promoterv1alpha1.CommitConfiguration{Message: "trailers only"},
				MergeSha:    "fedcba9876543210fedcba9876543210fedcba98",
			},
			Status: promoterv1alpha1.PullRequestStatus{
				ID:                 "1",
				ObservedGeneration: 1,
				SCMSyncedSpecDigest: pullRequestImmediatelySyncedSpecDigest(&promoterv1alpha1.PullRequest{
					Spec: promoterv1alpha1.PullRequestSpec{
						Title:       "title",
						Description: "description",
					},
				}),
			},
		}
		return pr
	}

	It("skips SCM when only commit.message and mergeSha changed on an open PR", func() {
		Expect(shouldSkipSCMSync(openPRWithStatus())).To(BeTrue())
	})

	It("does not skip when title or description changed", func() {
		pr := openPRWithStatus()
		pr.Spec.Title = "updated title"
		Expect(shouldSkipSCMSync(pr)).To(BeFalse())
	})

	It("does not skip when labels need syncing", func() {
		pr := openPRWithStatus()
		pr.Spec.Labels = []string{"lgtm", "approved"}
		Expect(shouldSkipSCMSync(pr)).To(BeFalse())
	})

	It("does not skip when the PR has not been created in SCM yet", func() {
		pr := openPRWithStatus()
		pr.Status.ID = ""
		Expect(shouldSkipSCMSync(pr)).To(BeFalse())
	})

	It("does not skip when spec.state is merged", func() {
		pr := openPRWithStatus()
		pr.Spec.State = promoterv1alpha1.PullRequestMerged
		Expect(shouldSkipSCMSync(pr)).To(BeFalse())
	})
})

func pullRequestResources(ctx context.Context, name string) (string, *v1.Secret, *promoterv1alpha1.ScmProvider, *promoterv1alpha1.GitRepository, *promoterv1alpha1.PullRequest) {
	name = name + "-" + utils.KubeSafeUniqueName(randomString(15))
	repo := scmTarget.newRepo(ctx, name)
	gitRepo := &promoterv1alpha1.GitRepository{
		Name:      name,
		Namespace: "default",
		Spec: scmTarget.gitRepositorySpec(repo, promoterv1alpha1.ScmProviderObjectReference{
			Kind: promoterv1alpha1.ScmProviderKind,
			Name: name,
		}),
	}
	setupInitialTestGitRepoOnServer(ctx, gitRepo)
	// SCMs refuse to open a PR when the source branch has no commits the target lacks.
	pushEmptyCommit(ctx, gitRepo, testBranchDevelopmentNext, "diverge from "+testBranchDevelopment)

	scmSecret := &v1.Secret{
		TypeMeta:  metav1.TypeMeta{},
		Name:      name,
		Namespace: "default",
		Data:      scmTarget.secretData(repo),
	}

	scmProvider := &promoterv1alpha1.ScmProvider{
		TypeMeta:  metav1.TypeMeta{},
		Name:      name,
		Namespace: "default",
		Spec:      scmTarget.scmProviderSpec(repo, name),
		Status:    promoterv1alpha1.ScmProviderStatus{},
	}

	pullRequest := &promoterv1alpha1.PullRequest{
		TypeMeta:  metav1.TypeMeta{},
		Name:      name,
		Namespace: "default",
		Spec: promoterv1alpha1.PullRequestSpec{
			RepositoryReference: promoterv1alpha1.ObjectReference{
				Name: name,
			},
			Title: "Initial Title",
			// Use the environment branches setupInitialTestGitRepoOnServer creates so real
			// scmserver providers (which reject PRs against missing branches) work too.
			TargetBranch: testBranchDevelopment,
			SourceBranch: testBranchDevelopmentNext,
			Description:  "Initial Description",
			MergeSha:     "abc123def456789012345678901234567890abcd", // Dummy SHA for testing
			State:        "open",
		},
		Status: promoterv1alpha1.PullRequestStatus{},
	}

	return name, scmSecret, scmProvider, gitRepo, pullRequest
}

// releasePullRequestFinalizerOnCleanup removes the promoter finalizer from the PullRequest at key when the current
// spec finishes, for specs that expect the PullRequest to be left terminating.
func releasePullRequestFinalizerOnCleanup(key types.NamespacedName) {
	DeferCleanup(func(ctx SpecContext) {
		var pr promoterv1alpha1.PullRequest
		if err := k8sClient.Get(ctx, key, &pr); err != nil {
			return
		}
		orig := pr.DeepCopy()
		controllerutil.RemoveFinalizer(&pr, promoterv1alpha1.PullRequestFinalizer)
		_ = k8sClient.Patch(ctx, &pr, client.MergeFrom(orig))
	})
}

// expectPullRequestHeldWithReconciliationError waits until the PullRequest at key reports Ready=False with
// ReconciliationError, failing at once if the PullRequest is gone: deletion completing means the promoter resolved
// the PR on the SCM (closing it) instead of reporting the error.
func expectPullRequestHeldWithReconciliationError(key types.NamespacedName) {
	GinkgoHelper()
	Eventually(func(g Gomega) {
		var pr promoterv1alpha1.PullRequest
		err := k8sClient.Get(ctx, key, &pr)
		if k8serrors.IsNotFound(err) {
			StopTrying("the PullRequest was deleted: the promoter resolved the PR on the SCM instead of reporting an error").Now()
		}
		g.Expect(err).NotTo(HaveOccurred())
		readyCond := meta.FindStatusCondition(pr.Status.Conditions, string(conditions.Ready))
		g.Expect(readyCond).ToNot(BeNil())
		g.Expect(readyCond.Status).To(Equal(metav1.ConditionFalse))
		g.Expect(readyCond.Reason).To(Equal(string(conditions.ReconciliationError)))
	}, constants.EventuallyTimeout).Should(Succeed())
}

// triggerPRReconcile bumps spec.Labels so the PullRequest controller's
// GenerationChangedPredicate enqueues a reconcile. When expectedUID is set, the patch is
// skipped once the live object has a different UID (e.g. the CTP recreated the PR).
func triggerPRReconcile(ctx context.Context, key types.NamespacedName, pr *promoterv1alpha1.PullRequest, expectedUID ...types.UID) {
	Eventually(func(g Gomega) {
		g.Expect(k8sClient.Get(ctx, key, pr)).To(Succeed())
		if len(expectedUID) > 0 && pr.UID != expectedUID[0] {
			return
		}
		orig := pr.DeepCopy()
		if pr.Spec.Labels == nil {
			pr.Spec.Labels = []string{"trigger-reconcile"}
		} else {
			pr.Spec.Labels = append(slices.Clone(pr.Spec.Labels), "trigger-reconcile")
		}
		g.Expect(k8sClient.Patch(ctx, pr, client.MergeFrom(orig))).To(Succeed())
	}, constants.EventuallyTimeout).Should(Succeed())
}

// setPullRequestRequeueDuration patches the singleton ControllerConfiguration's
// pullRequest.workQueue.requeueDuration for the current test and registers a DeferCleanup that
// restores the shipped default afterward, so later specs aren't affected.
func setPullRequestRequeueDuration(ctx context.Context, d time.Duration) {
	var cc promoterv1alpha1.ControllerConfiguration
	key := types.NamespacedName{Namespace: "default", Name: settings.ControllerConfigurationName}
	Expect(k8sClient.Get(ctx, key, &cc)).To(Succeed())
	original := cc.Spec.PullRequest.WorkQueue.RequeueDuration
	cc.Spec.PullRequest.WorkQueue.RequeueDuration = metav1.Duration{Duration: d}
	Expect(k8sClient.Update(ctx, &cc)).To(Succeed())

	DeferCleanup(func() {
		var cc promoterv1alpha1.ControllerConfiguration
		Expect(k8sClient.Get(ctx, key, &cc)).To(Succeed())
		cc.Spec.PullRequest.WorkQueue.RequeueDuration = original
		Expect(k8sClient.Update(ctx, &cc)).To(Succeed())
	})
}

// watchPullRequestStatus watches the PullRequest at key and returns a channel that receives its status the first time
// matches reports true. Use it to check a state that one reconcile persists and the next removes, often within a few
// milliseconds, while the promoter still holds its finalizer: polling with Get can miss such a state under load, but a
// watch delivers every resourceVersion in order. Call it before the change that leads to the state.
func watchPullRequestStatus(ctx context.Context, key types.NamespacedName, matches func(*promoterv1alpha1.PullRequest) bool) <-chan promoterv1alpha1.PullRequestStatus {
	GinkgoHelper()
	watchClient, err := client.NewWithWatch(cfg, client.Options{Scheme: k8sClient.Scheme()})
	Expect(err).ToNot(HaveOccurred())
	watcher, err := watchClient.Watch(ctx, &promoterv1alpha1.PullRequestList{},
		client.InNamespace(key.Namespace),
		client.MatchingFields{"metadata.name": key.Name})
	Expect(err).ToNot(HaveOccurred())
	DeferCleanup(watcher.Stop)

	observed := make(chan promoterv1alpha1.PullRequestStatus, 1)
	go func() {
		defer GinkgoRecover()
		for event := range watcher.ResultChan() {
			if pr, ok := event.Object.(*promoterv1alpha1.PullRequest); ok && matches(pr) {
				observed <- pr.Status
				return
			}
		}
	}()
	return observed
}

// retainPullRequest adds a finalizer that only the test removes, so the PullRequest at key outlives the promoter
// releasing its own finalizer and the status it left can be checked with an ordinary Eventually. The returned func
// removes the finalizer so deletion can finish; it also runs at cleanup.
func retainPullRequest(ctx context.Context, key types.NamespacedName) (release func()) {
	GinkgoHelper()
	const retainFinalizer = "promoter.argoproj.io/test-retain"
	// The optimistic lock keeps these patches from overwriting the promoter's own finalizer changes.
	patchFinalizers := func(g Gomega, change func(*promoterv1alpha1.PullRequest) bool) {
		var pr promoterv1alpha1.PullRequest
		err := k8sClient.Get(ctx, key, &pr)
		if k8serrors.IsNotFound(err) {
			return
		}
		g.Expect(err).NotTo(HaveOccurred())
		base := pr.DeepCopy()
		if !change(&pr) {
			return
		}
		g.Expect(client.IgnoreNotFound(k8sClient.Patch(ctx, &pr, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})))).To(Succeed())
	}
	Eventually(func(g Gomega) {
		patchFinalizers(g, func(pr *promoterv1alpha1.PullRequest) bool { return controllerutil.AddFinalizer(pr, retainFinalizer) })
	}, constants.EventuallyTimeout).Should(Succeed())
	release = func() {
		Eventually(func(g Gomega) {
			patchFinalizers(g, func(pr *promoterv1alpha1.PullRequest) bool {
				return controllerutil.RemoveFinalizer(pr, retainFinalizer)
			})
		}, constants.EventuallyTimeout).Should(Succeed())
	}
	DeferCleanup(release)
	return release
}

// expectReleasedAsMerged waits for the promoter to release its finalizer on the PullRequest at key, retained with
// retainPullRequest, and checks the status it left: merged, with the SCM-reported mergedTargetSha.
func expectReleasedAsMerged(ctx context.Context, key types.NamespacedName, mergedTargetSha string) {
	GinkgoHelper()
	Eventually(func(g Gomega) {
		var pr promoterv1alpha1.PullRequest
		g.Expect(k8sClient.Get(ctx, key, &pr)).To(Succeed())
		g.Expect(pr.Finalizers).NotTo(ContainElement(promoterv1alpha1.PullRequestFinalizer))
		g.Expect(pr.Status.State).To(Equal(promoterv1alpha1.PullRequestMerged))
		g.Expect(pr.Status.MergedTargetSha).To(Equal(mergedTargetSha))
	}, constants.EventuallyTimeout).Should(Succeed())
}

func pushEmptyCommit(ctx context.Context, gitRepo *promoterv1alpha1.GitRepository, branch, message string) {
	GinkgoHelper()
	gitPath := GinkgoT().TempDir()
	_, err := runGitCmd(ctx, gitPath, "clone", "--single-branch", "--branch", branch, testGitRepoCloneURL(gitRepo), ".")
	Expect(err).NotTo(HaveOccurred())
	_, err = runGitCmd(ctx, gitPath, "config", "user.name", "testuser")
	Expect(err).NotTo(HaveOccurred())
	_, err = runGitCmd(ctx, gitPath, "config", "user.email", "testemail@test.com")
	Expect(err).NotTo(HaveOccurred())
	_, err = runGitCmd(ctx, gitPath, "commit", "--allow-empty", "-m", message)
	Expect(err).NotTo(HaveOccurred())
	_, err = runGitCmd(ctx, gitPath, "push", "origin", branch)
	Expect(err).NotTo(HaveOccurred())
}

func getGitBranchSHA(ctx context.Context, gitRepo *promoterv1alpha1.GitRepository, branch string) string {
	repoURL := testGitRepoCloneURL(gitRepo)

	output, err := runGitCmd(ctx, "", "ls-remote", repoURL, "refs/heads/"+branch)
	Expect(err).NotTo(HaveOccurred())

	// Output format: "<sha>\trefs/heads/<branch>"
	parts := strings.Fields(output)
	Expect(parts).To(HaveLen(2), "Expected ls-remote output to have 2 fields")

	return strings.TrimSpace(parts[0])
}
