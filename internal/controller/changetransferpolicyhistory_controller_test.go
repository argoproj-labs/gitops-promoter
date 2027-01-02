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

package controller

import (
	"context"
	_ "embed"
	stderrors "errors"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/event"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/git"
	"github.com/argoproj-labs/gitops-promoter/internal/types/constants"
	"github.com/argoproj-labs/gitops-promoter/internal/utils"
)

//go:embed testdata/ChangeTransferPolicyHistory.yaml
var testChangeTransferPolicyHistoryYAML string

var _ = Describe("ChangeTransferPolicyHistory Controller", func() {
	var ctx context.Context

	BeforeEach(func() {
		ctx = context.Background()
	})

	Context("When unmarshalling the test data", func() {
		It("should unmarshal the ChangeTransferPolicyHistory resource", func() {
			err := unmarshalYamlStrict(testChangeTransferPolicyHistoryYAML, &promoterv1alpha1.ChangeTransferPolicyHistory{})
			Expect(err).ToNot(HaveOccurred())
		})
	})

	Context("When a PromotionStrategy manages its environments", func() {
		var name string
		var scmSecret *v1.Secret
		var scmProvider *promoterv1alpha1.ScmProvider
		var gitRepo *promoterv1alpha1.GitRepository
		var promotionStrategy *promoterv1alpha1.PromotionStrategy
		var typeNamespacedName types.NamespacedName

		BeforeEach(func() {
			By("Creating the resources")
			name, scmSecret, scmProvider, gitRepo, _, _, promotionStrategy = promotionStrategyResource(ctx, "ctph-owned-by-ps", "default")
			setupInitialTestGitRepoOnServer(ctx, gitRepo)
			// Give one environment an activePath override to verify it is propagated to the CTPH spec.
			promotionStrategy.Spec.Environments[1].ActivePath = "apps/staging"

			typeNamespacedName = types.NamespacedName{
				Name:      name,
				Namespace: "default",
			}
			Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
			Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
			Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
			declareDependentsSuccessfulGate(promotionStrategy)
			Expect(k8sClient.Create(ctx, promotionStrategy)).To(Succeed())
			createDependentsSuccessfulCommitStatus(ctx, promotionStrategy)
		})

		AfterEach(func() {
			By("Cleaning up resources")
			_ = k8sClient.Delete(ctx, promotionStrategy)
			_ = k8sClient.Delete(ctx, gitRepo)
			_ = k8sClient.Delete(ctx, scmProvider)
			_ = k8sClient.Delete(ctx, scmSecret)
		})

		It("creates a ChangeTransferPolicyHistory per environment owned by the ChangeTransferPolicy and cleans up orphans", func() {
			By("Checking that a labeled, CTP-owned ChangeTransferPolicyHistory exists per environment")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, typeNamespacedName, promotionStrategy)).To(Succeed())

				for _, environment := range promotionStrategy.Spec.Environments {
					var ctp promoterv1alpha1.ChangeTransferPolicy
					err := k8sClient.Get(ctx, types.NamespacedName{
						Name:      utils.KubeSafeUniqueName(utils.GetChangeTransferPolicyName(promotionStrategy.Name, environment.Branch)),
						Namespace: typeNamespacedName.Namespace,
					}, &ctp)
					g.Expect(err).To(Succeed())

					var ctph promoterv1alpha1.ChangeTransferPolicyHistory
					err = k8sClient.Get(ctx, types.NamespacedName{
						Name:      utils.GetChangeTransferPolicyHistoryName(ctp.Name),
						Namespace: typeNamespacedName.Namespace,
					}, &ctph)
					g.Expect(err).To(Succeed())

					g.Expect(ctph.Labels[promoterv1alpha1.PromotionStrategyLabel]).To(Equal(utils.KubeSafeLabel(promotionStrategy.Name)))
					g.Expect(ctph.Labels[promoterv1alpha1.EnvironmentLabel]).To(Equal(utils.KubeSafeLabel(environment.Branch)))
					g.Expect(ctph.Labels[promoterv1alpha1.ChangeTransferPolicyLabel]).To(Equal(utils.KubeSafeLabel(ctp.Name)))
					g.Expect(metav1.IsControlledBy(&ctph, &ctp)).To(BeTrue())

					g.Expect(ctph.Spec.RepositoryReference.Name).To(Equal(promotionStrategy.Spec.RepositoryReference.Name))
					g.Expect(ctph.Spec.ActiveBranch).To(Equal(environment.Branch))
					if environment.ActivePath != "" {
						g.Expect(ctph.Spec.ActivePath).To(Equal(environment.ActivePath))
					} else {
						g.Expect(ctph.Spec.ActivePath).To(BeEmpty())
					}
				}
			}, constants.EventuallyTimeout).Should(Succeed())

			By("Removing an environment from the PromotionStrategy")
			removedBranch := promotionStrategy.Spec.Environments[2].Branch
			orphanedCTPName := utils.KubeSafeUniqueName(utils.GetChangeTransferPolicyName(promotionStrategy.Name, removedBranch))
			orphanedName := utils.GetChangeTransferPolicyHistoryName(orphanedCTPName)
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, typeNamespacedName, promotionStrategy)).To(Succeed())
				promotionStrategy.Spec.Environments = promotionStrategy.Spec.Environments[:2]
				g.Expect(k8sClient.Update(ctx, promotionStrategy)).To(Succeed())
			}, constants.EventuallyTimeout).Should(Succeed())

			By("Checking that the orphaned ChangeTransferPolicyHistory is deleted with its ChangeTransferPolicy")
			Eventually(func(g Gomega) {
				var ctph promoterv1alpha1.ChangeTransferPolicyHistory
				err := k8sClient.Get(ctx, types.NamespacedName{
					Name:      orphanedName,
					Namespace: typeNamespacedName.Namespace,
				}, &ctph)
				g.Expect(errors.IsNotFound(err) || !ctph.DeletionTimestamp.IsZero()).To(BeTrue())
			}, constants.EventuallyTimeout).Should(Succeed())
		})

		It("recreates a ChangeTransferPolicyHistory deleted out from under its ChangeTransferPolicy", func() {
			ctpName := utils.KubeSafeUniqueName(utils.GetChangeTransferPolicyName(promotionStrategy.Name, promotionStrategy.Spec.Environments[0].Branch))
			ctphKey := types.NamespacedName{
				Name:      utils.GetChangeTransferPolicyHistoryName(ctpName),
				Namespace: typeNamespacedName.Namespace,
			}

			By("Waiting for the ChangeTransferPolicyHistory to be created")
			var originalUID types.UID
			Eventually(func(g Gomega) {
				var ctph promoterv1alpha1.ChangeTransferPolicyHistory
				g.Expect(k8sClient.Get(ctx, ctphKey, &ctph)).To(Succeed())
				originalUID = ctph.UID
			}, constants.EventuallyTimeout).Should(Succeed())

			By("Deleting the ChangeTransferPolicyHistory")
			var deleted promoterv1alpha1.ChangeTransferPolicyHistory
			deleted.Name = ctphKey.Name
			deleted.Namespace = ctphKey.Namespace
			Expect(k8sClient.Delete(ctx, &deleted)).To(Succeed())

			By("Checking that the ChangeTransferPolicy controller recreates it without waiting for the periodic requeue")
			Eventually(func(g Gomega) {
				var recreated promoterv1alpha1.ChangeTransferPolicyHistory
				g.Expect(k8sClient.Get(ctx, ctphKey, &recreated)).To(Succeed())
				g.Expect(recreated.UID).ToNot(Equal(originalUID))
			}, constants.EventuallyTimeout).Should(Succeed())
		})
	})

	DescribeTable("ctpUpdateEnqueuesChangeTransferPolicyHistoryPredicate",
		func(oldStatus, newStatus promoterv1alpha1.ChangeTransferPolicyStatus, expected bool) {
			p := ctpUpdateEnqueuesChangeTransferPolicyHistoryPredicate()
			e := event.UpdateEvent{
				ObjectOld: &promoterv1alpha1.ChangeTransferPolicy{Status: oldStatus},
				ObjectNew: &promoterv1alpha1.ChangeTransferPolicy{Status: newStatus},
			}
			Expect(p.Update(e)).To(Equal(expected))
		},
		Entry("filters out an unchanged status",
			promoterv1alpha1.ChangeTransferPolicyStatus{
				Active:      promoterv1alpha1.CommitBranchState{Hydrated: promoterv1alpha1.CommitShaState{Sha: "abc"}},
				PullRequest: &promoterv1alpha1.PullRequestCommonStatus{ID: "5", State: promoterv1alpha1.PullRequestOpen},
			},
			promoterv1alpha1.ChangeTransferPolicyStatus{
				Active:      promoterv1alpha1.CommitBranchState{Hydrated: promoterv1alpha1.CommitShaState{Sha: "abc"}},
				PullRequest: &promoterv1alpha1.PullRequestCommonStatus{ID: "5", State: promoterv1alpha1.PullRequestOpen},
			},
			false,
		),
		Entry("fires when the active hydrated sha moves",
			promoterv1alpha1.ChangeTransferPolicyStatus{
				Active: promoterv1alpha1.CommitBranchState{Hydrated: promoterv1alpha1.CommitShaState{Sha: "abc"}},
			},
			promoterv1alpha1.ChangeTransferPolicyStatus{
				Active: promoterv1alpha1.CommitBranchState{Hydrated: promoterv1alpha1.CommitShaState{Sha: "def"}},
			},
			true,
		),
		Entry("fires when the pull request state changes",
			promoterv1alpha1.ChangeTransferPolicyStatus{
				PullRequest: &promoterv1alpha1.PullRequestCommonStatus{ID: "5", State: promoterv1alpha1.PullRequestOpen},
			},
			promoterv1alpha1.ChangeTransferPolicyStatus{
				PullRequest: &promoterv1alpha1.PullRequestCommonStatus{ID: "5", State: promoterv1alpha1.PullRequestMerged},
			},
			true,
		),
		Entry("fires when the pull request merged target sha is reported",
			promoterv1alpha1.ChangeTransferPolicyStatus{
				PullRequest: &promoterv1alpha1.PullRequestCommonStatus{ID: "5", State: promoterv1alpha1.PullRequestMerged},
			},
			promoterv1alpha1.ChangeTransferPolicyStatus{
				PullRequest: &promoterv1alpha1.PullRequestCommonStatus{ID: "5", State: promoterv1alpha1.PullRequestMerged, MergedTargetSha: "abc"},
			},
			true,
		),
		Entry("fires when the pull request appears",
			promoterv1alpha1.ChangeTransferPolicyStatus{},
			promoterv1alpha1.ChangeTransferPolicyStatus{
				PullRequest: &promoterv1alpha1.PullRequestCommonStatus{ID: "5", State: promoterv1alpha1.PullRequestOpen},
			},
			true,
		),
		Entry("fires when the pull request disappears",
			promoterv1alpha1.ChangeTransferPolicyStatus{
				PullRequest: &promoterv1alpha1.PullRequestCommonStatus{ID: "5", State: promoterv1alpha1.PullRequestOpen},
			},
			promoterv1alpha1.ChangeTransferPolicyStatus{},
			true,
		),
		Entry("fires when status.restore changes, such as a release",
			promoterv1alpha1.ChangeTransferPolicyStatus{
				Restore: &promoterv1alpha1.ChangeTransferPolicyRestoreStatus{RestoreSha: "abc", State: promoterv1alpha1.RestoreStateRestored},
			},
			promoterv1alpha1.ChangeTransferPolicyStatus{
				Restore: &promoterv1alpha1.ChangeTransferPolicyRestoreStatus{RestoreSha: "abc", State: promoterv1alpha1.RestoreStateReleased},
			},
			true,
		),
		Entry("fires when a rollback is first recorded in status.restore",
			promoterv1alpha1.ChangeTransferPolicyStatus{},
			promoterv1alpha1.ChangeTransferPolicyStatus{
				Restore: &promoterv1alpha1.ChangeTransferPolicyRestoreStatus{RestoreSha: "abc", State: promoterv1alpha1.RestoreStateRestored},
			},
			true,
		),
		Entry("filters out proposed-side churn",
			promoterv1alpha1.ChangeTransferPolicyStatus{
				Proposed: promoterv1alpha1.CommitBranchState{Hydrated: promoterv1alpha1.CommitShaState{Sha: "abc"}},
			},
			promoterv1alpha1.ChangeTransferPolicyStatus{
				Proposed: promoterv1alpha1.CommitBranchState{Hydrated: promoterv1alpha1.CommitShaState{Sha: "def"}},
			},
			false,
		),
	)

	Describe("the record of the notes ref the saved history was built from", func() {
		var (
			r    *ChangeTransferPolicyHistoryReconciler
			ctph *promoterv1alpha1.ChangeTransferPolicyHistory
			key  types.NamespacedName
		)
		saved := func() (savedHistoryNotes, bool) {
			value, ok := r.savedNotes.Load(key)
			if !ok {
				return savedHistoryNotes{}, false
			}
			record, isRecord := value.(savedHistoryNotes)
			return record, isRecord
		}

		BeforeEach(func() {
			r = &ChangeTransferPolicyHistoryReconciler{}
			ctph = &promoterv1alpha1.ChangeTransferPolicyHistory{}
			ctph.Name = "history"
			ctph.Namespace = "default"
			ctph.UID = "uid-1"
			key = types.NamespacedName{Namespace: "default", Name: "history"}
		})

		It("is written when a rebuild's status write succeeded", func() {
			r.rememberSavedHistory(ctph, new("notes-1"), nil)
			record, ok := saved()
			Expect(ok).To(BeTrue())
			Expect(record).To(Equal(savedHistoryNotes{uid: "uid-1", notesSha: "notes-1"}))
		})

		It("is cleared when a rebuild's status write failed, so the next reconcile rebuilds", func() {
			r.rememberSavedHistory(ctph, new("notes-1"), nil)
			r.rememberSavedHistory(ctph, new("notes-2"), stderrors.New("failed to apply full status"))
			_, ok := saved()
			Expect(ok).To(BeFalse())
		})

		It("is left alone by a reconcile that did not rebuild", func() {
			r.rememberSavedHistory(ctph, new("notes-1"), nil)
			r.rememberSavedHistory(ctph, nil, stderrors.New("failed to clone"))
			record, ok := saved()
			Expect(ok).To(BeTrue())
			Expect(record).To(Equal(savedHistoryNotes{uid: "uid-1", notesSha: "notes-1"}))
		})

		It("does not count as saved without a snapshot of the remote notes ref", func() {
			r.rememberSavedHistory(ctph, new(""), nil)
			gitOperations := git.NewEnvironmentOperations(&promoterv1alpha1.GitRepository{}, nil, "default/history-no-snapshot")
			Expect(r.historySavedForNotes(ctph, gitOperations)).To(BeFalse())
		})
	})

	DescribeTable("shouldSkipHistoryRecalculation",
		func(history []promoterv1alpha1.History, activeSha string, expected bool) {
			Expect(shouldSkipHistoryRecalculation(history, activeSha)).To(Equal(expected))
		},
		Entry("skips when newest history entry describes the active tip",
			[]promoterv1alpha1.History{{
				Active: promoterv1alpha1.CommitBranchState{Hydrated: promoterv1alpha1.CommitShaState{Sha: "abc"}},
				PullRequest: &promoterv1alpha1.PullRequestCommonStatus{
					ID:              "5",
					MergedTargetSha: "abc",
				},
			}},
			"abc",
			true,
		),
		Entry("recalculates when newest history entry has no pull request ID",
			// A rebuild that ran before the note was pushed holds the trailer-less entry whose SHAs match
			// the tip; skipping there would pin it over the note-derived history.
			[]promoterv1alpha1.History{{
				Active: promoterv1alpha1.CommitBranchState{Hydrated: promoterv1alpha1.CommitShaState{Sha: "abc"}},
				PullRequest: &promoterv1alpha1.PullRequestCommonStatus{
					MergedTargetSha: "abc",
				},
			}},
			"abc",
			false,
		),
		Entry("recalculates when newest history entry targets a different commit than the active tip",
			[]promoterv1alpha1.History{{
				Active: promoterv1alpha1.CommitBranchState{Hydrated: promoterv1alpha1.CommitShaState{Sha: "def"}},
				PullRequest: &promoterv1alpha1.PullRequestCommonStatus{
					ID:              "5",
					MergedTargetSha: "def",
				},
			}},
			"abc",
			false,
		),
		Entry("recalculates when newest history entry is only partially populated",
			[]promoterv1alpha1.History{{
				PullRequest: &promoterv1alpha1.PullRequestCommonStatus{
					MergedTargetSha: "abc",
				},
			}},
			"abc",
			false,
		),
		Entry("recalculates when history has never been populated",
			nil,
			"abc",
			false,
		),
		Entry("recalculates when active tip is not yet known",
			[]promoterv1alpha1.History{{}},
			"",
			false,
		),
	)
})
