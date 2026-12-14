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
	"encoding/json"
	"fmt"
	"os"
	"path"
	"slices"
	"strings"
	"time"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/git"
	"github.com/argoproj-labs/gitops-promoter/internal/scms/fake"
	"github.com/argoproj-labs/gitops-promoter/internal/settings"
	promoterConditions "github.com/argoproj-labs/gitops-promoter/internal/types/conditions"
	"github.com/argoproj-labs/gitops-promoter/internal/types/constants"
	"github.com/argoproj-labs/gitops-promoter/internal/utils"
	"github.com/argoproj-labs/gitops-promoter/test/scmserver"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/ptr"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
	ctrlfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
)

//go:embed testdata/ChangeTransferPolicy.yaml
var testChangeTransferPolicyYAML string

const healthCheckCSKey = "health-check"

var _ = Describe("ChangeTransferPolicy Controller", func() {
	var ctx context.Context

	BeforeEach(func() {
		ctx = context.Background()
	})

	Context("When unmarshalling the test data", func() {
		It("should unmarshal the ChangeTransferPolicy resource", func() {
			err := unmarshalYamlStrict(testChangeTransferPolicyYAML, &promoterv1alpha1.ChangeTransferPolicy{})
			Expect(err).ToNot(HaveOccurred())
		})
	})

	Context("When reconciling a resource", func() {
		Context("When no commit status checks are configured", func() {
			var name string
			var restoreStrategyName string
			var gitRepo *promoterv1alpha1.GitRepository
			var changeTransferPolicy *promoterv1alpha1.ChangeTransferPolicy
			var typeNamespacedName types.NamespacedName
			var pr promoterv1alpha1.PullRequest
			var prName string

			BeforeEach(func() {
				var scmSecret *v1.Secret
				var scmProvider *promoterv1alpha1.ScmProvider
				name, scmSecret, scmProvider, gitRepo, _, changeTransferPolicy = changeTransferPolicyResources(ctx, "ctp-without-commit-checks", "default")

				restoreStrategyName = name + "-ps"
				changeTransferPolicy.Spec.ProposedBranch = testBranchDevelopmentNext
				changeTransferPolicy.Spec.ActiveBranch = testBranchDevelopment
				changeTransferPolicy.Name = utils.ChangeTransferPolicyNameForEnvironment(restoreStrategyName, testBranchDevelopment)

				typeNamespacedName = types.NamespacedName{
					Name:      changeTransferPolicy.Name,
					Namespace: "default", // TODO(user):Modify as needed
				}
				// We set auto merge to false to avoid the PR being merged automatically so we can run checks on it
				changeTransferPolicy.Spec.AutoMerge = new(false)

				Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
				Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
				Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
				Expect(k8sClient.Create(ctx, changeTransferPolicy)).To(Succeed())

				prName = scmTarget.prName(gitRepo, changeTransferPolicy.Spec.ProposedBranch, changeTransferPolicy.Spec.ActiveBranch)
			})

			AfterEach(func() {
				By("Cleaning up resources")
				// An adopted RestoreActiveCommit owns a finalizer and blocks owner deletion. Remove it
				// before the policy so the next spec on this envtest process does not inherit it.
				if changeTransferPolicy != nil {
					deleteRestoreActiveCommitsForPolicy(ctx, changeTransferPolicy.Name, changeTransferPolicy.Namespace)
				}
				_ = k8sClient.Delete(ctx, changeTransferPolicy)
			})

			It("should successfully reconcile the resource - with a pending commit and no commit status checks", func() {
				gitPath, err := os.MkdirTemp("", "*")
				Expect(err).NotTo(HaveOccurred())

				By("Adding a pending commit")
				fullSha, shortSha := makeChangeAndHydrateRepo(gitPath, gitRepo, "", "")

				By("Reconciling the created resource")

				Eventually(func(g Gomega) {
					err = k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)
					g.Expect(err).To(Succeed())
					g.Expect(changeTransferPolicy.Status.Proposed.Dry.Sha).To(Equal(fullSha))
					g.Expect(changeTransferPolicy.Status.Active.Hydrated.Sha).ToNot(Equal(""))
					g.Expect(changeTransferPolicy.Status.Proposed.Hydrated.Sha).ToNot(Equal(""))
				}, constants.EventuallyTimeout).Should(Succeed())

				Eventually(func(g Gomega) {
					typeNamespacedNamePR := types.NamespacedName{
						Name:      prName,
						Namespace: "default",
					}
					err := k8sClient.Get(ctx, typeNamespacedNamePR, &pr)
					g.Expect(err).To(Succeed())
					g.Expect(pr.Spec.Title).To(Equal(fmt.Sprintf("Promote (%s) to `%s`", shortSha, testBranchDevelopment)))
					g.Expect(pr.Status.State).To(Equal(promoterv1alpha1.PullRequestOpen))
					g.Expect(pr.Name).To(Equal(prName))
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Adding another pending commit")
				_, shortSha = makeChangeAndHydrateRepo(gitPath, gitRepo, "", "")

				Eventually(func(g Gomega) {
					err := k8sClient.Get(ctx, types.NamespacedName{
						Name:      prName,
						Namespace: "default",
					}, &pr)
					g.Expect(err).To(Succeed())
					g.Expect(pr.Spec.Title).To(Equal(fmt.Sprintf("Promote (%s) to `%s`", shortSha, testBranchDevelopment)))
					g.Expect(pr.Status.State).To(Equal(promoterv1alpha1.PullRequestOpen))
					g.Expect(pr.Name).To(Equal(prName))
				}, constants.EventuallyTimeout).Should(Succeed())

				Eventually(func(g Gomega) {
					err = k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)
					Expect(err).To(Succeed())
					// We now have a PR so we can set it to true and then check that it gets merged
					changeTransferPolicy.Spec.AutoMerge = new(true)
					err = k8sClient.Update(ctx, changeTransferPolicy)
					g.Expect(err).To(Succeed())
				}, constants.EventuallyTimeout).Should(Succeed())

				Eventually(func(g Gomega) {
					err := k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)
					g.Expect(err).To(Succeed())
					g.Expect(changeTransferPolicy.Status.PullRequest).ToNot(BeNil(), "CTP should have PR status")
					g.Expect(changeTransferPolicy.Status.PullRequest.State).To(Equal(promoterv1alpha1.PullRequestMerged), "CTP status should show PR state as merged when controller merges it")
				}, constants.EventuallyTimeout).Should(Succeed())

				Eventually(func(g Gomega) {
					typeNamespacedNamePR := types.NamespacedName{
						Name:      prName,
						Namespace: "default",
					}
					err := k8sClient.Get(ctx, typeNamespacedNamePR, &pr)
					g.Expect(errors.IsNotFound(err)).To(BeTrue())
				}, constants.EventuallyTimeout).Should(Succeed())
			})

			It("does not open a pull request for the dry SHA that was blocked", func() {
				gitPath, err := os.MkdirTemp("", "*")
				Expect(err).NotTo(HaveOccurred())

				By("Promoting one commit so it is the active dry SHA")
				blockedDrySha, _ := makeChangeAndHydrateRepo(gitPath, gitRepo, "", "")
				restoreTo, err := runGitCmd(ctx, gitPath, "rev-parse", "origin/"+testBranchDevelopment)
				Expect(err).NotTo(HaveOccurred())
				restoreTo = strings.TrimSpace(restoreTo)

				prKey := types.NamespacedName{
					Name:      prName,
					Namespace: "default",
				}
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, prKey, &pr)).To(Succeed())
					g.Expect(pr.Status.State).To(Equal(promoterv1alpha1.PullRequestOpen))
				}, constants.EventuallyTimeout).Should(Succeed())

				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)).To(Succeed())
					changeTransferPolicy.Spec.AutoMerge = new(true)
					g.Expect(k8sClient.Update(ctx, changeTransferPolicy)).To(Succeed())
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Waiting until that promotion has merged and its pull request is gone")
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)).To(Succeed())
					g.Expect(changeTransferPolicy.Status.Active.Dry.Sha).To(Equal(blockedDrySha))
					err := k8sClient.Get(ctx, prKey, &pr)
					g.Expect(errors.IsNotFound(err)).To(BeTrue())
				}, constants.EventuallyTimeout).Should(Succeed())

				proposedTip, err := runGitCmd(ctx, gitPath, "rev-parse", "origin/"+testBranchDevelopmentNext)
				Expect(err).NotTo(HaveOccurred())
				proposedTip = strings.TrimSpace(proposedTip)

				By("Restoring active to the previous commit")
				ps := promotionStrategyForRestore(restoreStrategyName, gitRepo.Name, testBranchDevelopment)
				Expect(k8sClient.Create(ctx, ps)).To(Succeed())
				DeferCleanup(func() { _ = k8sClient.Delete(ctx, ps) })
				rc := &promoterv1alpha1.RestoreActiveCommit{
					Name: name + "-revert", Namespace: "default",
					Spec: promoterv1alpha1.RestoreActiveCommitSpec{
						PromotionStrategyRef: promoterv1alpha1.ObjectReference{Name: restoreStrategyName},
						Branch:               testBranchDevelopment,
						Sha:                  restoreTo,
					},
				}
				Expect(k8sClient.Create(ctx, rc)).To(Succeed())
				DeferCleanup(func() { _ = k8sClient.Delete(ctx, rc) })

				rcKey := types.NamespacedName{Name: rc.Name, Namespace: "default"}
				waitRestoreActiveCommitGone(ctx, rcKey)
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)).To(Succeed())
					g.Expect(changeTransferPolicy.Status.Proposed.Dry.Sha).To(Equal(blockedDrySha))
					g.Expect(changeTransferPolicy.Status.Restore).NotTo(BeNil())
					g.Expect(changeTransferPolicy.Status.Restore.RestoredFrom).To(Equal(restoreTo))
					g.Expect(changeTransferPolicy.Status.Restore.BlockedDryShas).To(Equal([]string{blockedDrySha}))
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Leaving no pull request open: the proposed tip is already contained in active")
				Consistently(func(g Gomega) {
					err := k8sClient.Get(ctx, prKey, &pr)
					g.Expect(errors.IsNotFound(err)).To(BeTrue())
				}, 3*time.Second, 100*time.Millisecond).Should(Succeed())

				_, err = runGitCmd(ctx, gitPath, "fetch", "origin", testBranchDevelopmentNext)
				Expect(err).NotTo(HaveOccurred())
				stillProposed, err := runGitCmd(ctx, gitPath, "rev-parse", "origin/"+testBranchDevelopmentNext)
				Expect(err).NotTo(HaveOccurred())
				Expect(strings.TrimSpace(stillProposed)).To(Equal(proposedTip))

				By("Hydrating a new dry SHA, which opens a pull request but does not auto-merge")
				laterDrySha, _ := makeChangeAndHydrateRepo(gitPath, gitRepo, "a later dry commit", "")

				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)).To(Succeed())
					g.Expect(changeTransferPolicy.Status.Proposed.Dry.Sha).To(Equal(laterDrySha))
					g.Expect(k8sClient.Get(ctx, prKey, &pr)).To(Succeed())
					g.Expect(pr.Status.State).To(Equal(promoterv1alpha1.PullRequestOpen))
				}, constants.EventuallyTimeout).Should(Succeed())

				Consistently(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, prKey, &pr)).To(Succeed())
					g.Expect(pr.Status.State).To(Equal(promoterv1alpha1.PullRequestOpen))
				}, 3*time.Second, 100*time.Millisecond).Should(Succeed())

				By("Releasing the restore, which stamps Promoter-restore-unblocked-at and allows the new dry SHA to auto-merge")
				releaseRestore(ctx, restoreStrategyName)

				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)).To(Succeed())
					g.Expect(changeTransferPolicy.Status.PullRequest).ToNot(BeNil())
					g.Expect(changeTransferPolicy.Status.PullRequest.State).To(Equal(promoterv1alpha1.PullRequestMerged))
					g.Expect(changeTransferPolicy.Status.Active.Dry.Sha).To(Equal(laterDrySha))
				}, constants.EventuallyTimeout).Should(Succeed())

				_, err = runGitCmd(ctx, gitPath, "fetch", "origin", "+"+git.PromoterHistoryNotesRef+":"+git.PromoterHistoryNotesRef)
				Expect(err).NotTo(HaveOccurred())
				noteOut, err := runGitCmd(ctx, gitPath, "notes", "--ref="+git.PromoterHistoryNotesRef, "list")
				Expect(err).NotTo(HaveOccurred())
				Expect(noteOut).NotTo(BeEmpty())
				// Find a note that carries Promoter-restore-unblocked-at.
				foundUnblock := false
				for line := range strings.SplitSeq(strings.TrimSpace(noteOut), "\n") {
					parts := strings.Fields(line)
					if len(parts) < 2 {
						continue
					}
					raw, showErr := runGitCmd(ctx, gitPath, "notes", "--ref="+git.PromoterHistoryNotesRef, "show", parts[1])
					if showErr != nil {
						continue
					}
					if strings.Contains(raw, constants.TrailerRestoreUnblockedAt) {
						foundUnblock = true
						break
					}
				}
				Expect(foundUnblock).To(BeTrue(), "Promoter-restore-unblocked-at should be on the restore commit's note after the release")
			})

			DescribeTable("holds a rollback written via git without creating a RestoreActiveCommit, until a ReleaseRestoredCommit releases it", func(marked bool) {
				gitPath, err := os.MkdirTemp("", "*")
				Expect(err).NotTo(HaveOccurred())
				DeferCleanup(func() { _ = os.RemoveAll(gitPath) })

				By("Creating the PromotionStrategy the ReleaseRestoredCommit names")
				ps := promotionStrategyForRestore(restoreStrategyName, gitRepo.Name, testBranchDevelopment)
				Expect(k8sClient.Create(ctx, ps)).To(Succeed())
				DeferCleanup(func() { _ = k8sClient.Delete(ctx, ps) })

				By("Promoting one commit so it is the active dry SHA")
				blockedDrySha, _ := makeChangeAndHydrateRepo(gitPath, gitRepo, "", "")
				restoreTo, err := runGitCmd(ctx, gitPath, "rev-parse", "origin/"+testBranchDevelopment)
				Expect(err).NotTo(HaveOccurred())
				restoreTo = strings.TrimSpace(restoreTo)

				prKey := types.NamespacedName{
					Name:      prName,
					Namespace: "default",
				}
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, prKey, &pr)).To(Succeed())
					g.Expect(pr.Status.State).To(Equal(promoterv1alpha1.PullRequestOpen))
				}, constants.EventuallyTimeout).Should(Succeed())

				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)).To(Succeed())
					changeTransferPolicy.Spec.AutoMerge = new(true)
					g.Expect(k8sClient.Update(ctx, changeTransferPolicy)).To(Succeed())
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Waiting until that promotion has merged and its pull request is gone")
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)).To(Succeed())
					g.Expect(changeTransferPolicy.Status.Active.Dry.Sha).To(Equal(blockedDrySha))
					err := k8sClient.Get(ctx, prKey, &pr)
					g.Expect(errors.IsNotFound(err)).To(BeTrue())
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Restoring active via git only (no RestoreActiveCommit)")
				restoreSha := restoreActiveBranchViaGit(ctx, gitPath, testBranchDevelopment, restoreTo, marked)

				By("Reporting the hold on the ChangeTransferPolicy's status.restore")
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)).To(Succeed())
					g.Expect(changeTransferPolicy.Status.Active.Hydrated.Sha).To(Equal(restoreSha))
					g.Expect(changeTransferPolicy.Status.Proposed.Dry.Sha).To(Equal(blockedDrySha))
					g.Expect(changeTransferPolicy.Status.Restore).To(Equal(&promoterv1alpha1.ChangeTransferPolicyRestoreStatus{
						RestoreSha:     restoreSha,
						RestoredFrom:   restoreTo,
						BlockedDryShas: []string{blockedDrySha},
						State:          promoterv1alpha1.RestoreStateRestored,
					}))
				}, constants.EventuallyTimeout).Should(Succeed())
				Expect(liveRestoreActiveCommitsForPolicy(ctx, Default, changeTransferPolicy)).To(BeEmpty())

				By("Marking the restore commit's note with Promoter-restored-from")
				_, err = runGitCmd(ctx, gitPath, "fetch", "origin", "+"+git.PromoterHistoryNotesRef+":"+git.PromoterHistoryNotesRef)
				Expect(err).NotTo(HaveOccurred())
				markedNote, err := runGitCmd(ctx, gitPath, "notes", "--ref="+git.PromoterHistoryNotesRef, "show", restoreSha)
				Expect(err).NotTo(HaveOccurred())
				var markedTrailers map[string][]string
				Expect(json.Unmarshal([]byte(markedNote), &markedTrailers)).To(Succeed())
				Expect(markedTrailers[constants.TrailerRestoredFrom]).To(Equal([]string{restoreTo}))

				By("Leaving no pull request open for the dry SHA the restore moved off")
				Consistently(func(g Gomega) {
					err := k8sClient.Get(ctx, prKey, &pr)
					g.Expect(errors.IsNotFound(err)).To(BeTrue())
				}, 3*time.Second, 100*time.Millisecond).Should(Succeed())

				By("Hydrating a new dry SHA, which opens a pull request but does not auto-merge while the restore is gated")
				laterDrySha, _ := makeChangeAndHydrateRepo(gitPath, gitRepo, "a later dry commit after git restore", "")

				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)).To(Succeed())
					g.Expect(changeTransferPolicy.Status.Proposed.Dry.Sha).To(Equal(laterDrySha))
					g.Expect(k8sClient.Get(ctx, prKey, &pr)).To(Succeed())
					g.Expect(pr.Status.State).To(Equal(promoterv1alpha1.PullRequestOpen))
				}, constants.EventuallyTimeout).Should(Succeed())

				Consistently(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, prKey, &pr)).To(Succeed())
					g.Expect(pr.Status.State).To(Equal(promoterv1alpha1.PullRequestOpen))
				}, 3*time.Second, 100*time.Millisecond).Should(Succeed())

				By("Releasing it with a ReleaseRestoredCommit, which stamps Promoter-restore-unblocked-at and resumes auto-merge")
				releaseRestore(ctx, restoreStrategyName)

				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)).To(Succeed())
					g.Expect(changeTransferPolicy.Status.PullRequest).ToNot(BeNil())
					g.Expect(changeTransferPolicy.Status.PullRequest.State).To(Equal(promoterv1alpha1.PullRequestMerged))
					g.Expect(changeTransferPolicy.Status.Active.Dry.Sha).To(Equal(laterDrySha))
					g.Expect(changeTransferPolicy.Status.Restore).To(BeNil(), "the fix-forward is not a rollback, so nothing is held")
				}, constants.EventuallyTimeout).Should(Succeed())

				_, err = runGitCmd(ctx, gitPath, "fetch", "origin", "+"+git.PromoterHistoryNotesRef+":"+git.PromoterHistoryNotesRef)
				Expect(err).NotTo(HaveOccurred())
				noteRaw, err := runGitCmd(ctx, gitPath, "notes", "--ref="+git.PromoterHistoryNotesRef, "show", restoreSha)
				Expect(err).NotTo(HaveOccurred())
				Expect(noteRaw).To(ContainSubstring(constants.TrailerRestoreUnblockedAt))
			},
				Entry("when the restore carries Promoter-restored-from (R4′, G2, G3)", true),
				Entry("when the rollback carries no marker, like a git revert or a pull request merged outside Promoter (D4)", false),
			)

			It("records an older rollback written via git as a restore in history without holding the environment", func() {
				gitPath, err := os.MkdirTemp("", "*")
				Expect(err).NotTo(HaveOccurred())
				DeferCleanup(func() { _ = os.RemoveAll(gitPath) })

				By("Attaching a PromotionStrategy owner and promoting one commit")
				ps := promotionStrategyForRestore(restoreStrategyName, gitRepo.Name, testBranchDevelopment)
				Expect(k8sClient.Create(ctx, ps)).To(Succeed())
				DeferCleanup(func() { _ = k8sClient.Delete(ctx, ps) })

				promotedDrySha, _ := makeChangeAndHydrateRepo(gitPath, gitRepo, "", "")
				restoreTo, err := runGitCmd(ctx, gitPath, "rev-parse", "origin/"+testBranchDevelopment)
				Expect(err).NotTo(HaveOccurred())
				restoreTo = strings.TrimSpace(restoreTo)

				prKey := types.NamespacedName{Name: prName, Namespace: "default"}
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, prKey, &pr)).To(Succeed())
					g.Expect(pr.Status.State).To(Equal(promoterv1alpha1.PullRequestOpen))
				}, constants.EventuallyTimeout).Should(Succeed())
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)).To(Succeed())
					changeTransferPolicy.OwnerReferences = []metav1.OwnerReference{{
						APIVersion: promoterv1alpha1.GroupVersion.String(),
						Kind:       "PromotionStrategy",
						Name:       ps.Name,
						UID:        ps.UID,
						Controller: new(true),
					}}
					changeTransferPolicy.Spec.AutoMerge = new(true)
					g.Expect(k8sClient.Update(ctx, changeTransferPolicy)).To(Succeed())
				}, constants.EventuallyTimeout).Should(Succeed())
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)).To(Succeed())
					g.Expect(changeTransferPolicy.Status.Active.Dry.Sha).To(Equal(promotedDrySha))
					err := k8sClient.Get(ctx, prKey, &pr)
					g.Expect(errors.IsNotFound(err)).To(BeTrue())
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Pushing a git revert and, in the same push, a commit that puts the promotion back")
				_, err = runGitCmd(ctx, gitPath, "fetch", "origin", testBranchDevelopment)
				Expect(err).NotTo(HaveOccurred())
				promoted, err := runGitCmd(ctx, gitPath, "rev-parse", "origin/"+testBranchDevelopment)
				Expect(err).NotTo(HaveOccurred())
				promoted = strings.TrimSpace(promoted)
				revert, err := runGitCmd(ctx, gitPath, "commit-tree", restoreTo+"^{tree}", "-p", promoted, "-m", "Revert "+testBranchDevelopment)
				Expect(err).NotTo(HaveOccurred())
				revert = strings.TrimSpace(revert)
				reapply, err := runGitCmd(ctx, gitPath, "commit-tree", promoted+"^{tree}", "-p", revert, "-m", "Reapply "+testBranchDevelopment)
				Expect(err).NotTo(HaveOccurred())
				reapply = strings.TrimSpace(reapply)
				_, err = runGitCmd(ctx, gitPath, "push", "--force-with-lease=refs/heads/"+testBranchDevelopment+":"+promoted, "origin", reapply+":refs/heads/"+testBranchDevelopment)
				Expect(err).NotTo(HaveOccurred())
				sendWebhookForPush(ctx, promoted, testBranchDevelopment)

				By("Marking the revert's note with Promoter-restored-from and showing it in history")
				historyKey := types.NamespacedName{Name: utils.GetChangeTransferPolicyHistoryName(changeTransferPolicy.Name), Namespace: "default"}
				Eventually(func(g Gomega) {
					note, err := fetchPromotionHistoryNote(ctx, gitPath, revert)
					g.Expect(err).NotTo(HaveOccurred())
					g.Expect(note[constants.TrailerRestoredFrom]).To(Equal([]string{restoreTo}))
					g.Expect(note).NotTo(HaveKey(constants.TrailerRestoreUnblockedAt))

					var history promoterv1alpha1.ChangeTransferPolicyHistory
					g.Expect(k8sClient.Get(ctx, historyKey, &history)).To(Succeed())
					var entry *promoterv1alpha1.History
					for i := range history.Status.History {
						if history.Status.History[i].Active.Hydrated.Sha == revert {
							entry = &history.Status.History[i]
						}
					}
					g.Expect(entry).NotTo(BeNil())
					g.Expect(entry.RestoredFrom).To(Equal(restoreTo))
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Leaving the environment unheld, with no RestoreActiveCommit")
				// The history entry comes from git, so it can appear before the ChangeTransferPolicy has
				// recorded the new tip. Wait for that first; then check it stays unheld.
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)).To(Succeed())
					g.Expect(changeTransferPolicy.Status.Active.Hydrated.Sha).To(Equal(reapply))
				}, constants.EventuallyTimeout).Should(Succeed())
				Consistently(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)).To(Succeed())
					g.Expect(changeTransferPolicy.Status.Active.Hydrated.Sha).To(Equal(reapply))
					g.Expect(changeTransferPolicy.Status.Restore).To(BeNil())
					g.Expect(liveRestoreActiveCommitsForPolicy(ctx, g, changeTransferPolicy)).To(BeEmpty())
				}, 3*time.Second, 100*time.Millisecond).Should(Succeed())
			})

			// promoteTwiceForD3 gives the policy a PromotionStrategy owner and auto-merge, then promotes two dry
			// SHAs through Promoter pull requests. It returns the clone, both dry SHAs, the first promotion's
			// merge commit on the active branch, and the first dry SHA's hydrated commit on the proposed branch.
			promoteTwiceForD3 := func() (gitPath, firstDry, secondDry, firstMerge, firstHydrated string) {
				GinkgoHelper()
				gitPath, err := os.MkdirTemp("", "*")
				Expect(err).NotTo(HaveOccurred())
				DeferCleanup(func() { _ = os.RemoveAll(gitPath) })

				ps := promotionStrategyForRestore(restoreStrategyName, gitRepo.Name, testBranchDevelopment)
				Expect(k8sClient.Create(ctx, ps)).To(Succeed())
				DeferCleanup(func() { _ = k8sClient.Delete(ctx, ps) })

				prKey := types.NamespacedName{Name: prName, Namespace: "default"}
				waitPromoted := func(drySha string) string {
					GinkgoHelper()
					var merged string
					Eventually(func(g Gomega) {
						g.Expect(k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)).To(Succeed())
						g.Expect(changeTransferPolicy.Status.Active.Dry.Sha).To(Equal(drySha))
						g.Expect(errors.IsNotFound(k8sClient.Get(ctx, prKey, &pr))).To(BeTrue())
						merged = changeTransferPolicy.Status.Active.Hydrated.Sha
					}, constants.EventuallyTimeout).Should(Succeed())
					return merged
				}

				firstDry, _ = makeChangeAndHydrateRepo(gitPath, gitRepo, "", "")
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, prKey, &pr)).To(Succeed())
					g.Expect(pr.Status.State).To(Equal(promoterv1alpha1.PullRequestOpen))
				}, constants.EventuallyTimeout).Should(Succeed())
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)).To(Succeed())
					changeTransferPolicy.OwnerReferences = []metav1.OwnerReference{{
						APIVersion: promoterv1alpha1.GroupVersion.String(),
						Kind:       "PromotionStrategy",
						Name:       ps.Name,
						UID:        ps.UID,
						Controller: new(true),
					}}
					changeTransferPolicy.Spec.AutoMerge = new(true)
					g.Expect(k8sClient.Update(ctx, changeTransferPolicy)).To(Succeed())
				}, constants.EventuallyTimeout).Should(Succeed())
				firstMerge = waitPromoted(firstDry)

				_, err = runGitCmd(ctx, gitPath, "fetch", "origin", testBranchDevelopment+"-next")
				Expect(err).NotTo(HaveOccurred())
				firstHydrated, err = runGitCmd(ctx, gitPath, "rev-parse", "origin/"+testBranchDevelopment+"-next")
				Expect(err).NotTo(HaveOccurred())
				firstHydrated = strings.TrimSpace(firstHydrated)

				secondDry, _ = makeChangeAndHydrateRepo(gitPath, gitRepo, "a second dry commit", "")
				waitPromoted(secondDry)
				return gitPath, firstDry, secondDry, firstMerge, firstHydrated
			}

			It("does not hold a rewound DRY SHA that Promoter promotes again through a new pull request (D3)", func() {
				gitPath, firstDry, _, firstMerge, firstHydrated := promoteTwiceForD3()

				By("Hydrating the first dry SHA again onto the proposed branch, as after a DRY branch rewind")
				proposedBranch := testBranchDevelopment + "-next"
				_, err := runGitCmd(ctx, gitPath, "fetch", "origin", proposedBranch)
				Expect(err).NotTo(HaveOccurred())
				proposedTip, err := runGitCmd(ctx, gitPath, "rev-parse", "origin/"+proposedBranch)
				Expect(err).NotTo(HaveOccurred())
				proposedTip = strings.TrimSpace(proposedTip)
				rehydrated, err := runGitCmd(ctx, gitPath, "commit-tree", firstHydrated+"^{tree}", "-p", proposedTip, "-m", "Hydrate the rewound dry SHA")
				Expect(err).NotTo(HaveOccurred())
				rehydrated = strings.TrimSpace(rehydrated)
				_, err = runGitCmd(ctx, gitPath, "push", "origin", rehydrated+":refs/heads/"+proposedBranch)
				Expect(err).NotTo(HaveOccurred())
				sendWebhookForPush(ctx, proposedTip, proposedBranch)

				By("Promoting it through a new pull request, back to the first version's content")
				var merge string
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)).To(Succeed())
					g.Expect(changeTransferPolicy.Status.Active.Dry.Sha).To(Equal(firstDry))
					merge = changeTransferPolicy.Status.Active.Hydrated.Sha
					g.Expect(merge).NotTo(Equal(firstMerge))
				}, constants.EventuallyTimeout).Should(Succeed())
				_, err = runGitCmd(ctx, gitPath, "fetch", "origin", testBranchDevelopment)
				Expect(err).NotTo(HaveOccurred())
				mergeTree, err := runGitCmd(ctx, gitPath, "rev-parse", merge+"^{tree}")
				Expect(err).NotTo(HaveOccurred())
				firstTree, err := runGitCmd(ctx, gitPath, "rev-parse", firstMerge+"^{tree}")
				Expect(err).NotTo(HaveOccurred())
				Expect(mergeTree).To(Equal(firstTree), "the promotion must put back the first version's content, or this spec tests nothing")

				By("Never holding it, and never marking it as a restore")
				Consistently(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)).To(Succeed())
					g.Expect(changeTransferPolicy.Status.Active.Hydrated.Sha).To(Equal(merge))
					g.Expect(changeTransferPolicy.Status.Restore).To(BeNil())
					g.Expect(liveRestoreActiveCommitsForPolicy(ctx, g, changeTransferPolicy)).To(BeEmpty())
				}, 3*time.Second, 100*time.Millisecond).Should(Succeed())
				note, err := fetchPromotionHistoryNote(ctx, gitPath, merge)
				Expect(err).NotTo(HaveOccurred())
				Expect(note).NotTo(HaveKey(constants.TrailerRestoredFrom))
			})

			It("holds a rollback whose commit message copies an earlier promotion's trailers (D3)", func() {
				gitPath, _, secondDry, firstMerge, _ := promoteTwiceForD3()

				By("Checking the first promotion's merge commit carries Promoter's trailers to copy")
				message, err := runGitCmd(ctx, gitPath, "log", "-1", "--format=%B", firstMerge)
				Expect(err).NotTo(HaveOccurred())
				Expect(message).To(ContainSubstring(constants.TrailerPullRequestID + ":"))
				Expect(message).To(ContainSubstring(constants.TrailerShaDryProposed + ":"))

				By("Pushing a rollback that copies that commit's content and message, like git cherry-pick")
				_, err = runGitCmd(ctx, gitPath, "fetch", "origin", testBranchDevelopment)
				Expect(err).NotTo(HaveOccurred())
				activeTip, err := runGitCmd(ctx, gitPath, "rev-parse", "origin/"+testBranchDevelopment)
				Expect(err).NotTo(HaveOccurred())
				activeTip = strings.TrimSpace(activeTip)
				copied, err := runGitCmd(ctx, gitPath, "commit-tree", firstMerge+"^{tree}", "-p", activeTip, "-m", message)
				Expect(err).NotTo(HaveOccurred())
				copied = strings.TrimSpace(copied)
				_, err = runGitCmd(ctx, gitPath, "push", "--force-with-lease=refs/heads/"+testBranchDevelopment+":"+activeTip, "origin", copied+":refs/heads/"+testBranchDevelopment)
				Expect(err).NotTo(HaveOccurred())
				sendWebhookForPush(ctx, activeTip, testBranchDevelopment)

				By("Holding it as a rollback and blocking the dry SHA it moved off of")
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)).To(Succeed())
					g.Expect(changeTransferPolicy.Status.Active.Hydrated.Sha).To(Equal(copied))
					g.Expect(changeTransferPolicy.Status.Restore).To(Equal(&promoterv1alpha1.ChangeTransferPolicyRestoreStatus{
						RestoreSha:     copied,
						RestoredFrom:   firstMerge,
						BlockedDryShas: []string{secondDry},
						State:          promoterv1alpha1.RestoreStateRestored,
					}))
				}, constants.EventuallyTimeout).Should(Succeed())
			})

			It("releases a restore stamped by hand with git, with no ReleaseRestoredCommit (R4′)", func() {
				gitPath, err := os.MkdirTemp("", "*")
				Expect(err).NotTo(HaveOccurred())
				DeferCleanup(func() { _ = os.RemoveAll(gitPath) })

				By("Promoting one commit so it is the active dry SHA")
				blockedDrySha, _ := makeChangeAndHydrateRepo(gitPath, gitRepo, "", "")
				restoreTo, err := runGitCmd(ctx, gitPath, "rev-parse", "origin/"+testBranchDevelopment)
				Expect(err).NotTo(HaveOccurred())
				restoreTo = strings.TrimSpace(restoreTo)

				prKey := types.NamespacedName{
					Name:      prName,
					Namespace: "default",
				}
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, prKey, &pr)).To(Succeed())
					g.Expect(pr.Status.State).To(Equal(promoterv1alpha1.PullRequestOpen))
				}, constants.EventuallyTimeout).Should(Succeed())

				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)).To(Succeed())
					changeTransferPolicy.Spec.AutoMerge = new(true)
					g.Expect(k8sClient.Update(ctx, changeTransferPolicy)).To(Succeed())
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Waiting until that promotion has merged and its pull request is gone")
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)).To(Succeed())
					g.Expect(changeTransferPolicy.Status.Active.Dry.Sha).To(Equal(blockedDrySha))
					err := k8sClient.Get(ctx, prKey, &pr)
					g.Expect(errors.IsNotFound(err)).To(BeTrue())
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Restoring active via git only (no RestoreActiveCommit)")
				restoreSha := restoreActiveBranchViaGit(ctx, gitPath, testBranchDevelopment, restoreTo, true)

				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)).To(Succeed())
					g.Expect(changeTransferPolicy.Status.Active.Hydrated.Sha).To(Equal(restoreSha))
					g.Expect(changeTransferPolicy.Status.Proposed.Dry.Sha).To(Equal(blockedDrySha))
				}, constants.EventuallyTimeout).Should(Succeed())

				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)).To(Succeed())
					g.Expect(changeTransferPolicy.Status.Restore).NotTo(BeNil())
					g.Expect(changeTransferPolicy.Status.Restore.State).To(Equal(promoterv1alpha1.RestoreStateRestored))
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Leaving no pull request open for the dry SHA the restore moved off")
				Consistently(func(g Gomega) {
					err := k8sClient.Get(ctx, prKey, &pr)
					g.Expect(errors.IsNotFound(err)).To(BeTrue())
				}, 3*time.Second, 100*time.Millisecond).Should(Succeed())

				By("Hydrating a new dry SHA, which opens a pull request but does not auto-merge while the restore is gated")
				laterDrySha, _ := makeChangeAndHydrateRepo(gitPath, gitRepo, "a later dry commit after git restore", "")

				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)).To(Succeed())
					g.Expect(changeTransferPolicy.Status.Proposed.Dry.Sha).To(Equal(laterDrySha))
					g.Expect(k8sClient.Get(ctx, prKey, &pr)).To(Succeed())
					g.Expect(pr.Status.State).To(Equal(promoterv1alpha1.PullRequestOpen))
				}, constants.EventuallyTimeout).Should(Succeed())

				Consistently(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, prKey, &pr)).To(Succeed())
					g.Expect(pr.Status.State).To(Equal(promoterv1alpha1.PullRequestOpen))
				}, 3*time.Second, 100*time.Millisecond).Should(Succeed())

				By("Stamping Promoter-restore-unblocked-at via git notes only, then waking CTP")
				unblockAt := time.Date(2026, 10, 2, 18, 0, 0, 0, time.UTC)
				unblockRestoreViaGit(ctx, gitPath, restoreSha, unblockAt)
				enqueueCTP(typeNamespacedName.Namespace, typeNamespacedName.Name)

				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)).To(Succeed())
					g.Expect(changeTransferPolicy.Status.PullRequest).ToNot(BeNil())
					g.Expect(changeTransferPolicy.Status.PullRequest.State).To(Equal(promoterv1alpha1.PullRequestMerged))
					g.Expect(changeTransferPolicy.Status.Active.Dry.Sha).To(Equal(laterDrySha))
				}, constants.EventuallyTimeout).Should(Succeed())

				_, err = runGitCmd(ctx, gitPath, "fetch", "origin", "+"+git.PromoterHistoryNotesRef+":"+git.PromoterHistoryNotesRef)
				Expect(err).NotTo(HaveOccurred())
				noteRaw, err := runGitCmd(ctx, gitPath, "notes", "--ref="+git.PromoterHistoryNotesRef, "show", restoreSha)
				Expect(err).NotTo(HaveOccurred())
				Expect(noteRaw).To(ContainSubstring(constants.TrailerRestoreUnblockedAt))
				Expect(noteRaw).To(ContainSubstring("2026-10-02T18:00:00Z"))

				By("Clearing status.restore once the later promotion moves active off the rollback (D4)")
				Expect(changeTransferPolicy.Status.Restore).To(BeNil(), "the later promotion moved active off the rollback")
			})

			It("keeps an open pull request for a later proposed dry SHA when active is restored, and holds it until released (G3)", func() {
				gitPath, err := os.MkdirTemp("", "*")
				Expect(err).NotTo(HaveOccurred())

				By("Promoting one commit so it is the active dry SHA")
				blockedDrySha, _ := makeChangeAndHydrateRepo(gitPath, gitRepo, "", "")
				restoreTo, err := runGitCmd(ctx, gitPath, "rev-parse", "origin/"+testBranchDevelopment)
				Expect(err).NotTo(HaveOccurred())
				restoreTo = strings.TrimSpace(restoreTo)

				prKey := types.NamespacedName{
					Name:      prName,
					Namespace: "default",
				}
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, prKey, &pr)).To(Succeed())
					g.Expect(pr.Status.State).To(Equal(promoterv1alpha1.PullRequestOpen))
				}, constants.EventuallyTimeout).Should(Succeed())

				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)).To(Succeed())
					changeTransferPolicy.Spec.AutoMerge = new(true)
					g.Expect(k8sClient.Update(ctx, changeTransferPolicy)).To(Succeed())
				}, constants.EventuallyTimeout).Should(Succeed())

				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)).To(Succeed())
					g.Expect(changeTransferPolicy.Status.Active.Dry.Sha).To(Equal(blockedDrySha))
					err := k8sClient.Get(ctx, prKey, &pr)
					g.Expect(errors.IsNotFound(err)).To(BeTrue())
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Opening a pull request for a later proposed commit and leaving auto-merge off")
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)).To(Succeed())
					changeTransferPolicy.Spec.AutoMerge = new(false)
					g.Expect(k8sClient.Update(ctx, changeTransferPolicy)).To(Succeed())
				}, constants.EventuallyTimeout).Should(Succeed())

				laterDrySha, _ := makeChangeAndHydrateRepo(gitPath, gitRepo, "a later dry commit", "")
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, prKey, &pr)).To(Succeed())
					g.Expect(pr.Spec.State).NotTo(Equal(promoterv1alpha1.PullRequestClosed))
					g.Expect(pr.Status.State).To(Equal(promoterv1alpha1.PullRequestOpen))
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)).To(Succeed())
					g.Expect(changeTransferPolicy.Status.Proposed.Dry.Sha).To(Equal(laterDrySha))
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Restoring the active branch, which does not close that pull request")
				ps := promotionStrategyForRestore(restoreStrategyName, gitRepo.Name, testBranchDevelopment)
				Expect(k8sClient.Create(ctx, ps)).To(Succeed())
				DeferCleanup(func() { _ = k8sClient.Delete(ctx, ps) })
				rc := &promoterv1alpha1.RestoreActiveCommit{
					Name: name + "-revert-open", Namespace: "default",
					Spec: promoterv1alpha1.RestoreActiveCommitSpec{
						PromotionStrategyRef: promoterv1alpha1.ObjectReference{Name: restoreStrategyName},
						Branch:               testBranchDevelopment,
						Sha:                  restoreTo,
					},
				}
				Expect(k8sClient.Create(ctx, rc)).To(Succeed())
				DeferCleanup(func() { _ = k8sClient.Delete(ctx, rc) })

				waitRestoreActiveCommitGone(ctx, types.NamespacedName{Name: rc.Name, Namespace: "default"})
				Eventually(func(g Gomega) {
					// The open pull request is for a later dry SHA, so it stays open. Auto-merge is
					// still held until the restore is released.
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)).To(Succeed())
					g.Expect(changeTransferPolicy.Status.Restore).NotTo(BeNil())
					g.Expect(changeTransferPolicy.Status.Restore.RestoredFrom).To(Equal(restoreTo))
					g.Expect(changeTransferPolicy.Status.Restore.BlockedDryShas).To(Equal([]string{blockedDrySha}))
					g.Expect(changeTransferPolicy.Status.Active.Dry.Sha).NotTo(Equal(blockedDrySha))
					g.Expect(changeTransferPolicy.Status.Proposed.Dry.Sha).To(Equal(laterDrySha))
				}, constants.EventuallyTimeout).Should(Succeed())

				Consistently(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, prKey, &pr)).To(Succeed())
					g.Expect(pr.Spec.State).NotTo(Equal(promoterv1alpha1.PullRequestClosed))
					g.Expect(pr.Status.State).To(Equal(promoterv1alpha1.PullRequestOpen))
				}, 3*time.Second, 100*time.Millisecond).Should(Succeed())

				By("Leaving that pull request open, and not auto-merging it while the restore is held")
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)).To(Succeed())
					changeTransferPolicy.Spec.AutoMerge = new(true)
					g.Expect(k8sClient.Update(ctx, changeTransferPolicy)).To(Succeed())
				}, constants.EventuallyTimeout).Should(Succeed())

				Consistently(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, prKey, &pr)).To(Succeed())
					g.Expect(pr.Spec.State).NotTo(Equal(promoterv1alpha1.PullRequestClosed))
					g.Expect(pr.Status.State).To(Equal(promoterv1alpha1.PullRequestOpen))
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)).To(Succeed())
					g.Expect(changeTransferPolicy.Status.Active.Dry.Sha).NotTo(Equal(laterDrySha))
				}, 3*time.Second, 100*time.Millisecond).Should(Succeed())

				By("Releasing the restore so the later dry SHA can auto-merge")
				releaseRestore(ctx, restoreStrategyName)

				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)).To(Succeed())
					g.Expect(changeTransferPolicy.Status.Active.Dry.Sha).To(Equal(laterDrySha))
					g.Expect(changeTransferPolicy.Status.PullRequest).ToNot(BeNil())
					g.Expect(changeTransferPolicy.Status.PullRequest.State).To(Equal(promoterv1alpha1.PullRequestMerged))
				}, constants.EventuallyTimeout).Should(Succeed())
			})

			It("holds with the newer restore when active is restored twice (D2)", func() {
				gitPath, err := os.MkdirTemp("", "*")
				Expect(err).NotTo(HaveOccurred())

				By("Promoting one commit and recording the active commit it moved off")
				firstDry, _ := makeChangeAndHydrateRepo(gitPath, gitRepo, "first dry commit", "")
				initialActive, err := runGitCmd(ctx, gitPath, "rev-parse", "origin/"+testBranchDevelopment)
				Expect(err).NotTo(HaveOccurred())
				initialActive = strings.TrimSpace(initialActive)

				prKey := types.NamespacedName{
					Name:      prName,
					Namespace: "default",
				}
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)).To(Succeed())
					changeTransferPolicy.Spec.AutoMerge = new(true)
					g.Expect(k8sClient.Update(ctx, changeTransferPolicy)).To(Succeed())
				}, constants.EventuallyTimeout).Should(Succeed())

				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)).To(Succeed())
					g.Expect(changeTransferPolicy.Status.Active.Dry.Sha).To(Equal(firstDry))
					err := k8sClient.Get(ctx, prKey, &pr)
					g.Expect(errors.IsNotFound(err)).To(BeTrue())
				}, constants.EventuallyTimeout).Should(Succeed())
				_, err = runGitCmd(ctx, gitPath, "fetch", "origin", testBranchDevelopment)
				Expect(err).NotTo(HaveOccurred())
				firstHydrated, err := runGitCmd(ctx, gitPath, "rev-parse", "origin/"+testBranchDevelopment)
				Expect(err).NotTo(HaveOccurred())
				firstHydrated = strings.TrimSpace(firstHydrated)
				Expect(firstHydrated).NotTo(Equal(initialActive))

				By("Promoting a second commit so the first can be restored")
				secondDry, _ := makeChangeAndHydrateRepo(gitPath, gitRepo, "second dry commit", "")
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)).To(Succeed())
					g.Expect(changeTransferPolicy.Status.Active.Dry.Sha).To(Equal(secondDry))
					err := k8sClient.Get(ctx, prKey, &pr)
					g.Expect(errors.IsNotFound(err)).To(BeTrue())
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Restoring active to the first promotion")
				ps := promotionStrategyForRestore(restoreStrategyName, gitRepo.Name, testBranchDevelopment)
				Expect(k8sClient.Create(ctx, ps)).To(Succeed())
				DeferCleanup(func() { _ = k8sClient.Delete(ctx, ps) })
				older := &promoterv1alpha1.RestoreActiveCommit{
					Name: name + "-revert-old", Namespace: "default",
					Spec: promoterv1alpha1.RestoreActiveCommitSpec{
						PromotionStrategyRef: promoterv1alpha1.ObjectReference{Name: restoreStrategyName},
						Branch:               testBranchDevelopment,
						Sha:                  firstHydrated,
					},
				}
				Expect(k8sClient.Create(ctx, older)).To(Succeed())
				DeferCleanup(func() { _ = k8sClient.Delete(ctx, older) })
				waitRestoreActiveCommitGone(ctx, types.NamespacedName{Name: older.Name, Namespace: "default"})
				var firstRestore string
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)).To(Succeed())
					g.Expect(changeTransferPolicy.Status.Restore).NotTo(BeNil())
					g.Expect(changeTransferPolicy.Status.Restore.RestoredFrom).To(Equal(firstHydrated))
					firstRestore = changeTransferPolicy.Status.Restore.RestoreSha
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Restoring further back")
				newer := &promoterv1alpha1.RestoreActiveCommit{
					Name: name + "-revert-new", Namespace: "default",
					Spec: promoterv1alpha1.RestoreActiveCommitSpec{
						PromotionStrategyRef: promoterv1alpha1.ObjectReference{Name: restoreStrategyName},
						Branch:               testBranchDevelopment,
						Sha:                  initialActive,
					},
				}
				Expect(k8sClient.Create(ctx, newer)).To(Succeed())
				DeferCleanup(func() { _ = k8sClient.Delete(ctx, newer) })
				waitRestoreActiveCommitGone(ctx, types.NamespacedName{Name: newer.Name, Namespace: "default"})
				var secondRestore string
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)).To(Succeed())
					g.Expect(changeTransferPolicy.Status.Restore).NotTo(BeNil())
					g.Expect(changeTransferPolicy.Status.Restore.RestoredFrom).To(Equal(initialActive))
					g.Expect(changeTransferPolicy.Status.Restore.State).To(Equal(promoterv1alpha1.RestoreStateRestored))
					secondRestore = changeTransferPolicy.Status.Restore.RestoreSha
					g.Expect(secondRestore).NotTo(Equal(firstRestore))
				}, constants.EventuallyTimeout).Should(Succeed())

				_, err = runGitCmd(ctx, gitPath, "fetch", "origin", "+"+git.PromoterHistoryNotesRef+":"+git.PromoterHistoryNotesRef)
				Expect(err).NotTo(HaveOccurred())
				olderNote, err := runGitCmd(ctx, gitPath, "notes", "--ref="+git.PromoterHistoryNotesRef, "show", firstRestore)
				Expect(err).NotTo(HaveOccurred())
				Expect(olderNote).NotTo(ContainSubstring(constants.TrailerRestoreUnblockedAt))
				newerNote, err := runGitCmd(ctx, gitPath, "notes", "--ref="+git.PromoterHistoryNotesRef, "show", secondRestore)
				Expect(err).NotTo(HaveOccurred())
				Expect(newerNote).NotTo(ContainSubstring(constants.TrailerRestoreUnblockedAt))

				By("Holding auto-merge while the newer restore is in force")
				laterDry, _ := makeChangeAndHydrateRepo(gitPath, gitRepo, "a later dry commit after the second restore", "")
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)).To(Succeed())
					g.Expect(changeTransferPolicy.Status.Proposed.Dry.Sha).To(Equal(laterDry))
					g.Expect(k8sClient.Get(ctx, prKey, &pr)).To(Succeed())
					g.Expect(pr.Status.State).To(Equal(promoterv1alpha1.PullRequestOpen))
				}, constants.EventuallyTimeout).Should(Succeed())
				Consistently(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, prKey, &pr)).To(Succeed())
					g.Expect(pr.Status.State).To(Equal(promoterv1alpha1.PullRequestOpen))
				}, 3*time.Second, 100*time.Millisecond).Should(Succeed())
			})
		})
		Context("When using commit status checks", func() {
			var name string
			var scmSecret *v1.Secret
			var scmProvider *promoterv1alpha1.ScmProvider
			var gitRepo *promoterv1alpha1.GitRepository
			var commitStatus *promoterv1alpha1.CommitStatus
			var changeTransferPolicy *promoterv1alpha1.ChangeTransferPolicy
			var typeNamespacedName types.NamespacedName
			var gitPath string
			var err error
			var pr promoterv1alpha1.PullRequest
			var prName string

			BeforeEach(func() {
				name, scmSecret, scmProvider, gitRepo, commitStatus, changeTransferPolicy = changeTransferPolicyResources(ctx, "ctp-with-commit-checks", "default")

				typeNamespacedName = types.NamespacedName{
					Name:      name,
					Namespace: "default",
				}

				changeTransferPolicy.Spec.ProposedBranch = testBranchDevelopmentNext
				changeTransferPolicy.Spec.ActiveBranch = testBranchDevelopment
				// We set auto merge to false to avoid the PR being merged automatically so we can run checks on it
				changeTransferPolicy.Spec.AutoMerge = new(false)

				changeTransferPolicy.Spec.ActiveCommitStatuses = []promoterv1alpha1.CommitStatusSelector{
					{
						Key: healthCheckCSKey,
					},
				}

				commitStatus.Spec.Name = healthCheckCSKey
				commitStatus.Labels = map[string]string{
					promoterv1alpha1.CommitStatusLabel: healthCheckCSKey,
				}

				Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
				Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
				Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
				Expect(k8sClient.Create(ctx, changeTransferPolicy)).To(Succeed())

				prName = scmTarget.prName(gitRepo, changeTransferPolicy.Spec.ProposedBranch, changeTransferPolicy.Spec.ActiveBranch)

				gitPath, err = os.MkdirTemp("", "*")
				Expect(err).NotTo(HaveOccurred())
			})

			AfterEach(func() {
				By("Cleaning up resources")
				Expect(k8sClient.Delete(ctx, changeTransferPolicy)).To(Succeed())
				Expect(k8sClient.Delete(ctx, commitStatus)).To(Succeed())
				Expect(k8sClient.Delete(ctx, gitRepo)).To(Succeed())
				Expect(k8sClient.Delete(ctx, scmProvider)).To(Succeed())
				Expect(k8sClient.Delete(ctx, scmSecret)).To(Succeed())
			})

			It("should successfully reconcile the resource", func() {
				By("Adding a pending commit")
				makeChangeAndHydrateRepo(gitPath, gitRepo, "", "")

				By("Checking commit status before CommitStatus resource is created")
				Eventually(func(g Gomega) {
					err := k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)
					g.Expect(err).To(Succeed())
					g.Expect(changeTransferPolicy.Status.Active.CommitStatuses).To(HaveLen(1))
					g.Expect(changeTransferPolicy.Status.Active.CommitStatuses[0].Key).To(Equal(healthCheckCSKey))
					g.Expect(changeTransferPolicy.Status.Active.CommitStatuses[0].Phase).To(Equal("pending"))
					g.Expect(changeTransferPolicy.Status.Active.CommitStatuses[0].Description).To(Equal("Waiting for status to be reported"))
				}, constants.EventuallyTimeout).Should(Succeed())

				Eventually(func(g Gomega) {
					sha, err := runGitCmd(ctx, gitPath, "rev-parse", "origin/"+changeTransferPolicy.Spec.ActiveBranch)
					g.Expect(err).NotTo(HaveOccurred())
					sha = strings.TrimSpace(sha)

					commitStatus.Spec.Sha = sha
					commitStatus.Spec.Phase = promoterv1alpha1.CommitPhaseSuccess
					err = k8sClient.Create(ctx, commitStatus)
					g.Expect(err).To(Succeed())
				}, constants.EventuallyTimeout).Should(Succeed())

				Eventually(func(g Gomega) {
					err := k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)
					g.Expect(err).To(Succeed())

					sha, err := runGitCmd(ctx, gitPath, "rev-parse", changeTransferPolicy.Spec.ActiveBranch)
					Expect(err).NotTo(HaveOccurred())
					sha = strings.TrimSpace(sha)

					g.Expect(changeTransferPolicy.Status.Active.Hydrated.Sha).To(Equal(sha))
					g.Expect(changeTransferPolicy.Status.Active.CommitStatuses[0].Key).To(Equal(healthCheckCSKey))
					g.Expect(changeTransferPolicy.Status.Active.CommitStatuses[0].Phase).To(Equal("success"))
				}, constants.EventuallyTimeout).Should(Succeed())

				Eventually(func(g Gomega) {
					err = k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)
					Expect(err).To(Succeed())
					// We now have a PR so we can set it to true and then check that it gets merged
					changeTransferPolicy.Spec.AutoMerge = new(true)
					err = k8sClient.Update(ctx, changeTransferPolicy)
					g.Expect(err).To(Succeed())
				}, constants.EventuallyTimeout).Should(Succeed())

				Eventually(func(g Gomega) {
					typeNamespacedNamePR := types.NamespacedName{
						Name:      prName,
						Namespace: "default",
					}
					err := k8sClient.Get(ctx, typeNamespacedNamePR, &pr)
					g.Expect(errors.IsNotFound(err)).To(BeTrue())
				}, constants.EventuallyTimeout).Should(Succeed())
			})
		})

		// The DRY branch is rewound to the version that is already live while a PullRequest for a newer
		// dry SHA is still open. No promotion is needed, so the PullRequest's spec is not refreshed and its
		// mergeSha still names the newer proposal. Passing checks on the rewound commit must not mark that
		// PullRequest merged: the merge could never succeed, and the next dry commit would inherit the
		// merge decision without its own checks.
		Context("When the dry branch is rewound to the live version while a pull request is open", func() {
			var name string
			var scmSecret *v1.Secret
			var scmProvider *promoterv1alpha1.ScmProvider
			var gitRepo *promoterv1alpha1.GitRepository
			var commitStatus *promoterv1alpha1.CommitStatus
			var changeTransferPolicy *promoterv1alpha1.ChangeTransferPolicy
			var typeNamespacedName types.NamespacedName
			var prKey types.NamespacedName
			var gitPath string

			BeforeEach(func() {
				name, scmSecret, scmProvider, gitRepo, commitStatus, changeTransferPolicy = changeTransferPolicyResources(ctx, "ctp-rewind-open-pr", "default")
				typeNamespacedName = types.NamespacedName{Name: name, Namespace: "default"}

				changeTransferPolicy.Spec.ProposedBranch = testBranchDevelopmentNext
				changeTransferPolicy.Spec.ActiveBranch = testBranchDevelopment
				changeTransferPolicy.Spec.AutoMerge = new(true)
				changeTransferPolicy.Spec.ProposedCommitStatuses = []promoterv1alpha1.CommitStatusSelector{{Key: healthCheckCSKey}}

				commitStatus.Spec.Name = healthCheckCSKey
				commitStatus.Labels = map[string]string{promoterv1alpha1.CommitStatusLabel: healthCheckCSKey}

				Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
				Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
				Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
				Expect(k8sClient.Create(ctx, changeTransferPolicy)).To(Succeed())

				prKey = types.NamespacedName{
					Name:      scmTarget.prName(gitRepo, changeTransferPolicy.Spec.ProposedBranch, changeTransferPolicy.Spec.ActiveBranch),
					Namespace: "default",
				}

				var err error
				gitPath, err = os.MkdirTemp("", "*")
				Expect(err).NotTo(HaveOccurred())
			})

			AfterEach(func() {
				_ = k8sClient.Delete(ctx, changeTransferPolicy)
				_ = k8sClient.Delete(ctx, commitStatus)
				_ = k8sClient.Delete(ctx, gitRepo)
				_ = k8sClient.Delete(ctx, scmProvider)
				_ = k8sClient.Delete(ctx, scmSecret)
				_ = os.RemoveAll(gitPath)
			})

			It("does not mark the stale pull request merged, and the next dry commit still waits for its checks", func() {
				By("Proposing a new dry commit whose check is pending, so its pull request stays open")
				makeChangeAndHydrateRepo(gitPath, gitRepo, "", "")

				var staleMergeSha, activeDrySha, activeTip string
				Eventually(func(g Gomega) {
					var pr promoterv1alpha1.PullRequest
					g.Expect(k8sClient.Get(ctx, prKey, &pr)).To(Succeed())
					g.Expect(pr.Status.State).To(Equal(promoterv1alpha1.PullRequestOpen))
					g.Expect(pr.Status.ID).NotTo(BeEmpty())
					g.Expect(pr.Spec.MergeSha).NotTo(BeEmpty())
					staleMergeSha = pr.Spec.MergeSha

					g.Expect(k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)).To(Succeed())
					g.Expect(changeTransferPolicy.Status.Active.Dry.Sha).NotTo(BeEmpty())
					g.Expect(changeTransferPolicy.Status.Proposed.Hydrated.Sha).To(Equal(staleMergeSha))
					activeDrySha = changeTransferPolicy.Status.Active.Dry.Sha
					activeTip = changeTransferPolicy.Status.Active.Hydrated.Sha
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Rewinding: the hydrator renders the live dry SHA onto the proposed branch as a new commit")
				before, rewound, err := pushHydratedBranch(ctx, gitPath, testBranchDevelopmentNext, activeDrySha, "rewind to the live version")
				Expect(err).NotTo(HaveOccurred())
				sendWebhookForPush(ctx, before, testBranchDevelopmentNext)

				By("Passing the check on the rewound commit")
				commitStatus.Spec.Sha = rewound
				commitStatus.Spec.Phase = promoterv1alpha1.CommitPhaseSuccess
				Expect(k8sClient.Create(ctx, commitStatus)).To(Succeed())
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)).To(Succeed())
					g.Expect(changeTransferPolicy.Status.Proposed.Hydrated.Sha).To(Equal(rewound))
					g.Expect(changeTransferPolicy.Status.Proposed.Dry.Sha).To(Equal(activeDrySha))
					g.Expect(changeTransferPolicy.Status.Proposed.CommitStatuses).To(HaveLen(1))
					g.Expect(changeTransferPolicy.Status.Proposed.CommitStatuses[0].Phase).To(Equal(string(promoterv1alpha1.CommitPhaseSuccess)))
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Leaving the pull request open: its mergeSha is not the commit whose checks passed")
				Consistently(func(g Gomega) {
					var pr promoterv1alpha1.PullRequest
					g.Expect(k8sClient.Get(ctx, prKey, &pr)).To(Succeed())
					g.Expect(pr.Spec.MergeSha).To(Equal(staleMergeSha))
					g.Expect(pr.Spec.State).To(Equal(promoterv1alpha1.PullRequestOpen))
				}, 5*time.Second, 250*time.Millisecond).Should(Succeed())

				By("Proposing the next dry commit, whose check has not been reported")
				nextDrySha, err := makeDryCommit(ctx, gitPath, "next dry commit")
				Expect(err).NotTo(HaveOccurred())
				before, next, err := pushHydratedBranch(ctx, gitPath, testBranchDevelopmentNext, nextDrySha, "")
				Expect(err).NotTo(HaveOccurred())
				sendWebhookForPush(ctx, before, testBranchDevelopmentNext)

				Eventually(func(g Gomega) {
					var pr promoterv1alpha1.PullRequest
					g.Expect(k8sClient.Get(ctx, prKey, &pr)).To(Succeed())
					g.Expect(pr.Spec.MergeSha).To(Equal(next))
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Not merging it while its check is pending")
				Consistently(func(g Gomega) {
					var pr promoterv1alpha1.PullRequest
					g.Expect(k8sClient.Get(ctx, prKey, &pr)).To(Succeed())
					g.Expect(pr.Spec.State).To(Equal(promoterv1alpha1.PullRequestOpen))
					g.Expect(pr.Status.State).To(Equal(promoterv1alpha1.PullRequestOpen))
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)).To(Succeed())
					g.Expect(changeTransferPolicy.Status.Active.Hydrated.Sha).To(Equal(activeTip))
				}, 5*time.Second, 250*time.Millisecond).Should(Succeed())
			})
		})

		// When hydrator.metadata has references that fail CommitMetadata CRD validation (e.g. invalid Sha,
		// invalid RepoURL), the controller would compute status that fails API server validation on patch.
		// Runtime validation in git package clears invalid fields (Sha/RepoURL) on those references so status update succeeds.
		Context("When hydrator.metadata contains references that fail API validation", func() {
			var name string
			var scmSecret *v1.Secret
			var scmProvider *promoterv1alpha1.ScmProvider
			var gitRepo *promoterv1alpha1.GitRepository
			var changeTransferPolicy *promoterv1alpha1.ChangeTransferPolicy
			var typeNamespacedName types.NamespacedName
			var gitPath string
			var prName string

			BeforeEach(func() {
				name, scmSecret, scmProvider, gitRepo, _, changeTransferPolicy = changeTransferPolicyResources(ctx, "ctp-bad-hydrator-refs", "default")

				typeNamespacedName = types.NamespacedName{
					Name:      name,
					Namespace: "default",
				}

				changeTransferPolicy.Spec.ProposedBranch = testBranchDevelopmentNext
				changeTransferPolicy.Spec.ActiveBranch = testBranchDevelopment
				changeTransferPolicy.Spec.AutoMerge = new(false)

				Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
				Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
				Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
				Expect(k8sClient.Create(ctx, changeTransferPolicy)).To(Succeed())

				prName = scmTarget.prName(gitRepo, changeTransferPolicy.Spec.ProposedBranch, changeTransferPolicy.Spec.ActiveBranch)

				var err error
				gitPath, err = os.MkdirTemp("", "*")
				Expect(err).NotTo(HaveOccurred())
			})

			AfterEach(func() {
				By("Cleaning up resources")
				Expect(k8sClient.Delete(ctx, changeTransferPolicy)).To(Succeed())
				Expect(k8sClient.Delete(ctx, gitRepo)).To(Succeed())
				Expect(k8sClient.Delete(ctx, scmProvider)).To(Succeed())
				Expect(k8sClient.Delete(ctx, scmSecret)).To(Succeed())
				_ = os.RemoveAll(gitPath)
			})

			It("discards invalid references so status update succeeds and does not fail CRD validation", func() {
				By("Adding a pending commit with hydrator.metadata that has invalid references (bad Sha, bad RepoURL)")
				fullSha, shortSha := makeChangeAndHydrateRepoWithBadHydratorReferences(gitPath, gitRepo, "", "")

				By("Triggering reconciliation by updating the CTP so the controller re-fetches and applies status")
				Eventually(func(g Gomega) {
					err := k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)
					g.Expect(err).To(Succeed())
					if changeTransferPolicy.Annotations == nil {
						changeTransferPolicy.Annotations = make(map[string]string)
					}
					changeTransferPolicy.Annotations["test-trigger"] = "reconcile-after-bad-refs-push"
					err = k8sClient.Update(ctx, changeTransferPolicy)
					g.Expect(err).To(Succeed())
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Reconciling the resource — status patch must succeed (invalid fields cleared, reference kept)")
				Eventually(func(g Gomega) {
					err := k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)
					g.Expect(err).To(Succeed())
					g.Expect(changeTransferPolicy.Status.Proposed.Dry.Sha).To(Equal(fullSha))
					g.Expect(changeTransferPolicy.Status.Active.Hydrated.Sha).ToNot(Equal(""))
					g.Expect(changeTransferPolicy.Status.Proposed.Hydrated.Sha).ToNot(Equal(""))
					g.Expect(changeTransferPolicy.Status.Proposed.Dry.References).To(HaveLen(1))
					g.Expect(changeTransferPolicy.Status.Proposed.Dry.References[0].Commit).ToNot(BeNil())
					g.Expect(changeTransferPolicy.Status.Proposed.Dry.References[0].Commit.Sha).To(BeEmpty())
					g.Expect(changeTransferPolicy.Status.Proposed.Dry.References[0].Commit.RepoURL).To(BeEmpty())
					g.Expect(changeTransferPolicy.Status.Proposed.Dry.References[0].Commit.Subject).To(Equal("Bad ref"))
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Verifying PR was created with expected title")
				Eventually(func(g Gomega) {
					pr := promoterv1alpha1.PullRequest{}
					err := k8sClient.Get(ctx, types.NamespacedName{
						Name:      prName,
						Namespace: "default",
					}, &pr)
					g.Expect(err).To(Succeed())
					g.Expect(pr.Spec.Title).To(Equal(fmt.Sprintf("Promote (%s) to `%s`", shortSha, testBranchDevelopment)))
				}, constants.EventuallyTimeout).Should(Succeed())
			})
		})

		Context("When an open PullRequest's Ready condition changes", func() {
			var gitRepo *promoterv1alpha1.GitRepository
			var changeTransferPolicy *promoterv1alpha1.ChangeTransferPolicy
			var typeNamespacedName types.NamespacedName
			var prNamespacedName types.NamespacedName

			BeforeEach(func() {
				var name string
				var scmSecret *v1.Secret
				var scmProvider *promoterv1alpha1.ScmProvider
				name, scmSecret, scmProvider, gitRepo, _, changeTransferPolicy = changeTransferPolicyResources(ctx, "ctp-pr-ready-flip", "default")

				changeTransferPolicy.Spec.ProposedBranch = testBranchDevelopmentNext
				changeTransferPolicy.Spec.ActiveBranch = testBranchDevelopment
				changeTransferPolicy.Name = utils.ChangeTransferPolicyNameForEnvironment(name+"-ps", testBranchDevelopment)
				// No auto-merge and no gates: once the PR is open, nothing but the PR itself (or the 5m periodic
				// requeue) re-enqueues the CTP.
				changeTransferPolicy.Spec.AutoMerge = new(false)
				typeNamespacedName = types.NamespacedName{Name: changeTransferPolicy.Name, Namespace: "default"}

				Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
				Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
				Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
				Expect(k8sClient.Create(ctx, changeTransferPolicy)).To(Succeed())

				prName := scmTarget.prName(gitRepo, changeTransferPolicy.Spec.ProposedBranch, changeTransferPolicy.Spec.ActiveBranch)
				prNamespacedName = types.NamespacedName{Name: prName, Namespace: "default"}
			})

			AfterEach(func() {
				deleteRestoreActiveCommitsForPolicy(ctx, changeTransferPolicy.Name, changeTransferPolicy.Namespace)
				_ = k8sClient.Delete(ctx, changeTransferPolicy)
			})

			// setPullRequestReady overwrites the PR's Ready condition status, standing in for a PR reconcile that
			// failed (False) and a later one that recovered (True). The PullRequest controller doesn't reconcile on
			// its own status changes, so the overwrite sticks.
			setPullRequestReady := func(status metav1.ConditionStatus) {
				GinkgoHelper()
				Eventually(func(g Gomega) {
					var pr promoterv1alpha1.PullRequest
					g.Expect(k8sClient.Get(ctx, prNamespacedName, &pr)).To(Succeed())
					ready := meta.FindStatusCondition(pr.Status.Conditions, string(promoterConditions.Ready))
					g.Expect(ready).NotTo(BeNil())
					ready.Status = status
					ready.Reason = "TestOverride"
					ready.Message = "set by test"
					g.Expect(k8sClient.Status().Update(ctx, &pr)).To(Succeed())
				}, constants.EventuallyTimeout).Should(Succeed())
			}

			ctpReadyStatus := func(g Gomega) metav1.ConditionStatus {
				g.Expect(k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)).To(Succeed())
				ready := meta.FindStatusCondition(changeTransferPolicy.Status.Conditions, string(promoterConditions.Ready))
				g.Expect(ready).NotTo(BeNil())
				return ready.Status
			}

			It("becomes Ready again as soon as its PullRequest recovers", func() {
				gitPath, err := os.MkdirTemp("", "*")
				Expect(err).NotTo(HaveOccurred())
				DeferCleanup(func() { _ = os.RemoveAll(gitPath) })

				By("Opening a PR")
				makeChangeAndHydrateRepo(gitPath, gitRepo, "", "")
				Eventually(func(g Gomega) {
					var pr promoterv1alpha1.PullRequest
					g.Expect(k8sClient.Get(ctx, prNamespacedName, &pr)).To(Succeed())
					g.Expect(pr.Status.State).To(Equal(promoterv1alpha1.PullRequestOpen))
					g.Expect(meta.IsStatusConditionTrue(pr.Status.Conditions, string(promoterConditions.Ready))).To(BeTrue())
					g.Expect(ctpReadyStatus(g)).To(Equal(metav1.ConditionTrue))
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Failing the PR and letting the CTP inherit it")
				setPullRequestReady(metav1.ConditionFalse)
				enqueueCTP(typeNamespacedName.Namespace, typeNamespacedName.Name)
				Eventually(func(g Gomega) {
					g.Expect(ctpReadyStatus(g)).To(Equal(metav1.ConditionFalse))
					g.Expect(changeTransferPolicy.Status.Conditions).To(ContainElement(
						HaveField("Reason", string(promoterConditions.PullRequestNotReady))))
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Recovering the PR without enqueueing the CTP")
				setPullRequestReady(metav1.ConditionTrue)
				// Well inside the CTP's 5m periodic requeue: only the PR update can bring it back this fast.
				Eventually(func(g Gomega) {
					g.Expect(ctpReadyStatus(g)).To(Equal(metav1.ConditionTrue))
				}, 30*time.Second).Should(Succeed())
			})
		})

		Context("When emitting promotion lifecycle events", func() {
			var name string
			var scmSecret *v1.Secret
			var scmProvider *promoterv1alpha1.ScmProvider
			var gitRepo *promoterv1alpha1.GitRepository
			var commitStatus *promoterv1alpha1.CommitStatus
			var changeTransferPolicy *promoterv1alpha1.ChangeTransferPolicy
			var typeNamespacedName types.NamespacedName
			var gitPath string
			var err error

			const promotionGateCSKey = "promotion-gate"

			BeforeEach(func() {
				name, scmSecret, scmProvider, gitRepo, commitStatus, changeTransferPolicy = changeTransferPolicyResources(ctx, "ctp-lifecycle-events", "default")

				typeNamespacedName = types.NamespacedName{
					Name:      name,
					Namespace: "default",
				}

				changeTransferPolicy.Spec.ProposedBranch = testBranchDevelopmentNext
				changeTransferPolicy.Spec.ActiveBranch = testBranchDevelopment
				changeTransferPolicy.Spec.AutoMerge = new(true)
				changeTransferPolicy.Spec.ProposedCommitStatuses = []promoterv1alpha1.CommitStatusSelector{
					{
						Key: promotionGateCSKey,
					},
				}

				commitStatus.Spec.Name = promotionGateCSKey
				commitStatus.Labels = map[string]string{
					promoterv1alpha1.CommitStatusLabel: promotionGateCSKey,
				}

				Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
				Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
				Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
				Expect(k8sClient.Create(ctx, changeTransferPolicy)).To(Succeed())

				gitPath, err = os.MkdirTemp("", "*")
				Expect(err).NotTo(HaveOccurred())
			})

			AfterEach(func() {
				By("Cleaning up resources")
				Expect(k8sClient.Delete(ctx, changeTransferPolicy)).To(Succeed())
				Expect(k8sClient.Delete(ctx, commitStatus)).To(Succeed())
				Expect(k8sClient.Delete(ctx, gitRepo)).To(Succeed())
				Expect(k8sClient.Delete(ctx, scmProvider)).To(Succeed())
				Expect(k8sClient.Delete(ctx, scmSecret)).To(Succeed())
			})

			It("emits PromotionStarted, PromotionBlocked, and PromotionCompleted across the promotion flow", func() {
				By("Adding a pending commit")
				makeChangeAndHydrateRepo(gitPath, gitRepo, "", "")

				By("Waiting for PromotionStarted and PromotionBlocked while the proposed gate is pending")
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)).To(Succeed())
					g.Expect(changeTransferPolicy.Status.Proposed.Dry.Sha).NotTo(BeEmpty())
					g.Expect(changeTransferPolicy.Status.Proposed.Dry.Sha).NotTo(Equal(changeTransferPolicy.Status.Active.Dry.Sha))

					var eventList v1.EventList
					g.Expect(k8sClient.List(ctx, &eventList, ctrlclient.InNamespace("default"))).To(Succeed())
					expectEventEmitted(g, hasEventWithReason(eventList, name, constants.PromotionStartedReason))
					expectEventEmitted(g, hasEventWithReason(eventList, name, constants.PromotionBlockedReason))
					g.Expect(hasEventWithReason(eventList, name, constants.PromotionCompletedReason)).To(BeFalse())
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Passing the proposed commit status gate")
				Eventually(func(g Gomega) {
					sha, err := runGitCmd(ctx, gitPath, "rev-parse", "origin/"+changeTransferPolicy.Spec.ProposedBranch)
					g.Expect(err).NotTo(HaveOccurred())

					commitStatus.Spec.Sha = strings.TrimSpace(sha)
					commitStatus.Spec.Phase = promoterv1alpha1.CommitPhaseSuccess
					err = k8sClient.Create(ctx, commitStatus)
					g.Expect(err).To(Succeed())
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Waiting for the merge and PromotionCompleted")
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)).To(Succeed())
					g.Expect(changeTransferPolicy.Status.Active.Dry.Sha).To(Equal(changeTransferPolicy.Status.Proposed.Dry.Sha))

					var eventList v1.EventList
					g.Expect(k8sClient.List(ctx, &eventList, ctrlclient.InNamespace("default"))).To(Succeed())
					expectEventEmitted(g, hasEventWithReason(eventList, name, constants.PromotionCompletedReason))
				}, constants.EventuallyTimeout).Should(Succeed())
			})
		})

		// Happens if the active branch does not have a hydrator.metadata such as when the branch was just created
		Context("When active branch has unknown dry sha", func() {
			var name string
			var scmSecret *v1.Secret
			var scmProvider *promoterv1alpha1.ScmProvider
			var gitRepo *promoterv1alpha1.GitRepository
			var changeTransferPolicy *promoterv1alpha1.ChangeTransferPolicy
			var typeNamespacedName types.NamespacedName
			var gitPath string
			var err error
			var pr promoterv1alpha1.PullRequest
			var prName string

			BeforeEach(func() {
				name, scmSecret, scmProvider, gitRepo, _, changeTransferPolicy = changeTransferPolicyResources(ctx, "ctp-without-dry-sha", "default")

				typeNamespacedName = types.NamespacedName{
					Name:      name,
					Namespace: "default",
				}

				changeTransferPolicy.Spec.ProposedBranch = testBranchDevelopmentNext
				changeTransferPolicy.Spec.ActiveBranch = testBranchDevelopment
				// We set auto merge to false to avoid the PR being merged automatically so we can run checks on it
				changeTransferPolicy.Spec.AutoMerge = new(false)

				Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
				Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
				Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
				Expect(k8sClient.Create(ctx, changeTransferPolicy)).To(Succeed())

				prName = scmTarget.prName(gitRepo, changeTransferPolicy.Spec.ProposedBranch, changeTransferPolicy.Spec.ActiveBranch)

				gitPath, err = os.MkdirTemp("", "*")
				Expect(err).NotTo(HaveOccurred())
			})

			AfterEach(func() {
				By("Cleaning up resources")
				Expect(k8sClient.Delete(ctx, changeTransferPolicy)).To(Succeed())
				Expect(k8sClient.Delete(ctx, gitRepo)).To(Succeed())
				Expect(k8sClient.Delete(ctx, scmProvider)).To(Succeed())
				Expect(k8sClient.Delete(ctx, scmSecret)).To(Succeed())
			})

			It("should successfully reconcile the resource", func() {
				By("Adding a pending commit")
				fullSha, shortSha := makeChangeAndHydrateRepo(gitPath, gitRepo, "", "")

				By("Reconciling the created resource")

				Eventually(func(g Gomega) {
					err = k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)
					g.Expect(err).To(Succeed())
					g.Expect(changeTransferPolicy.Status.Proposed.Dry.Sha).To(Equal(fullSha))
					g.Expect(changeTransferPolicy.Status.Active.Hydrated.Sha).ToNot(Equal(""))
					g.Expect(changeTransferPolicy.Status.Proposed.Hydrated.Sha).ToNot(Equal(""))
				}, constants.EventuallyTimeout).Should(Succeed())

				Eventually(func(g Gomega) {
					typeNamespacedNamePR := types.NamespacedName{
						Name:      prName,
						Namespace: "default",
					}
					err := k8sClient.Get(ctx, typeNamespacedNamePR, &pr)
					g.Expect(err).To(Succeed())
					g.Expect(pr.Spec.Title).To(Equal(fmt.Sprintf("Promote (%s) to `%s`", shortSha, testBranchDevelopment)))
					g.Expect(pr.Status.State).To(Equal(promoterv1alpha1.PullRequestOpen))
					g.Expect(pr.Name).To(Equal(prName))
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Adding another pending commit")
				_, shortSha = makeChangeAndHydrateRepo(gitPath, gitRepo, "", "")

				Eventually(func(g Gomega) {
					err := k8sClient.Get(ctx, types.NamespacedName{
						Name:      prName,
						Namespace: "default",
					}, &pr)
					g.Expect(err).To(Succeed())
					g.Expect(pr.Spec.Title).To(Equal(fmt.Sprintf("Promote (%s) to `%s`", shortSha, testBranchDevelopment)))
					g.Expect(pr.Status.State).To(Equal(promoterv1alpha1.PullRequestOpen))
					g.Expect(pr.Name).To(Equal(prName))
				}, constants.EventuallyTimeout).Should(Succeed())

				Eventually(func(g Gomega) {
					err = k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)
					Expect(err).To(Succeed())
					// We now have a PR so we can set it to true and then check that it gets merged
					changeTransferPolicy.Spec.AutoMerge = new(true)
					err = k8sClient.Update(ctx, changeTransferPolicy)
					g.Expect(err).To(Succeed())
				}, constants.EventuallyTimeout).Should(Succeed())

				Eventually(func(g Gomega) {
					typeNamespacedNamePR := types.NamespacedName{
						Name:      prName,
						Namespace: "default",
					}
					err := k8sClient.Get(ctx, typeNamespacedNamePR, &pr)
					g.Expect(errors.IsNotFound(err)).To(BeTrue())
				}, constants.EventuallyTimeout).Should(Succeed())
			})
		})

		Context("When setting mergeSha field", func() {
			var scmSecret *v1.Secret
			var scmProvider *promoterv1alpha1.ScmProvider
			var gitRepo *promoterv1alpha1.GitRepository
			var changeTransferPolicy *promoterv1alpha1.ChangeTransferPolicy
			var gitPath string
			var err error
			var pr promoterv1alpha1.PullRequest
			var prName string

			BeforeEach(func() {
				_, scmSecret, scmProvider, gitRepo, _, changeTransferPolicy = changeTransferPolicyResources(ctx, "ctp-merge-sha", "default")

				changeTransferPolicy.Spec.ProposedBranch = testBranchDevelopmentNext
				changeTransferPolicy.Spec.ActiveBranch = testBranchDevelopment
				changeTransferPolicy.Spec.AutoMerge = new(false)

				Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
				Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
				Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
				Expect(k8sClient.Create(ctx, changeTransferPolicy)).To(Succeed())

				prName = scmTarget.prName(gitRepo, changeTransferPolicy.Spec.ProposedBranch, changeTransferPolicy.Spec.ActiveBranch)

				gitPath, err = os.MkdirTemp("", "*")
				Expect(err).NotTo(HaveOccurred())
			})

			AfterEach(func() {
				By("Cleaning up resources")
				Expect(k8sClient.Delete(ctx, changeTransferPolicy)).To(Succeed())
				Expect(k8sClient.Delete(ctx, gitRepo)).To(Succeed())
				Expect(k8sClient.Delete(ctx, scmProvider)).To(Succeed())
				Expect(k8sClient.Delete(ctx, scmSecret)).To(Succeed())
			})

			It("should set mergeSha to proposed hydrated SHA", func() {
				By("Adding a pending commit")
				_, _ = makeChangeAndHydrateRepo(gitPath, gitRepo, "", "")

				By("Reconciling and waiting for PR creation")

				// Verify mergeSha is set and matches the current proposed hydrated SHA
				Eventually(func(g Gomega) {
					typeNamespacedNamePR := types.NamespacedName{
						Name:      prName,
						Namespace: "default",
					}
					err := k8sClient.Get(ctx, typeNamespacedNamePR, &pr)
					g.Expect(err).To(Succeed())
					g.Expect(pr.Status.State).To(Equal(promoterv1alpha1.PullRequestOpen))
					// Verify mergeSha is set (not empty)
					g.Expect(pr.Spec.MergeSha).ToNot(BeEmpty())

					// Get the current hydrated SHA from the proposed branch
					currentHydratedSha, err := runGitCmd(ctx, gitPath, "rev-parse", "origin/"+changeTransferPolicy.Spec.ProposedBranch)
					g.Expect(err).NotTo(HaveOccurred())
					currentHydratedSha = strings.TrimSpace(currentHydratedSha)

					// Verify mergeSha matches the current HEAD of the proposed branch
					// This ensures that the PR will only merge if the branch head hasn't changed
					g.Expect(pr.Spec.MergeSha).To(Equal(currentHydratedSha))
				}, constants.EventuallyTimeout).Should(Succeed())
			})
		})

		Context("When reading commit status phase", func() {
			var name string
			var scmSecret *v1.Secret
			var scmProvider *promoterv1alpha1.ScmProvider
			var gitRepo *promoterv1alpha1.GitRepository
			var commitStatus *promoterv1alpha1.CommitStatus
			var changeTransferPolicy *promoterv1alpha1.ChangeTransferPolicy
			var typeNamespacedName types.NamespacedName
			var gitPath string
			var err error

			BeforeEach(func() {
				name, scmSecret, scmProvider, gitRepo, commitStatus, changeTransferPolicy = changeTransferPolicyResources(ctx, "ctp-spec-phase", "default")

				typeNamespacedName = types.NamespacedName{
					Name:      name,
					Namespace: "default",
				}

				changeTransferPolicy.Spec.ProposedBranch = testBranchDevelopmentNext
				changeTransferPolicy.Spec.ActiveBranch = testBranchDevelopment
				changeTransferPolicy.Spec.AutoMerge = new(false)

				changeTransferPolicy.Spec.ActiveCommitStatuses = []promoterv1alpha1.CommitStatusSelector{
					{
						Key: healthCheckCSKey,
					},
				}

				commitStatus.Spec.Name = healthCheckCSKey
				commitStatus.Labels = map[string]string{
					promoterv1alpha1.CommitStatusLabel: healthCheckCSKey,
				}
				// Point at a non-existent GitRepository so the CommitStatus controller errors at
				// getCommitStatusProvider before reaching the fake provider's Set(), which would
				// otherwise overwrite status.phase from spec.phase on every reconcile and race
				// the Status().Update below that deliberately sets a spec/status mismatch.
				commitStatus.Spec.RepositoryReference = promoterv1alpha1.ObjectReference{Name: "nonexistent-gitrepo-flake-guard"}

				Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
				Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
				Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
				Expect(k8sClient.Create(ctx, changeTransferPolicy)).To(Succeed())

				gitPath, err = os.MkdirTemp("", "*")
				Expect(err).NotTo(HaveOccurred())
			})

			AfterEach(func() {
				By("Cleaning up resources")
				Expect(k8sClient.Delete(ctx, changeTransferPolicy)).To(Succeed())
				Expect(k8sClient.Delete(ctx, commitStatus)).To(Succeed())
				Expect(k8sClient.Delete(ctx, gitRepo)).To(Succeed())
				Expect(k8sClient.Delete(ctx, scmProvider)).To(Succeed())
				Expect(k8sClient.Delete(ctx, scmSecret)).To(Succeed())
			})

			It("should read phase from spec instead of status to avoid stale reads", func() {
				By("Adding a pending commit")
				makeChangeAndHydrateRepo(gitPath, gitRepo, "", "")

				By("Creating CommitStatus with success in spec")
				Eventually(func(g Gomega) {
					sha, err := runGitCmd(ctx, gitPath, "rev-parse", "origin/"+changeTransferPolicy.Spec.ActiveBranch)
					g.Expect(err).NotTo(HaveOccurred())
					sha = strings.TrimSpace(sha)

					// Create with spec.phase = success
					commitStatus.Spec.Sha = sha
					commitStatus.Spec.Phase = promoterv1alpha1.CommitPhaseSuccess
					err = k8sClient.Create(ctx, commitStatus)
					g.Expect(err).To(Succeed())
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Setting status.phase to pending (creating spec/status mismatch)")
				Eventually(func(g Gomega) {
					csKey := types.NamespacedName{
						Name:      commitStatus.Name,
						Namespace: commitStatus.Namespace,
					}
					err := k8sClient.Get(ctx, csKey, commitStatus)
					g.Expect(err).To(Succeed())

					// Intentionally set status to pending while spec is success
					commitStatus.Status.Phase = promoterv1alpha1.CommitPhasePending
					err = k8sClient.Status().Update(ctx, commitStatus)
					g.Expect(err).To(Succeed())
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Confirming spec.phase=success but status.phase=pending (mismatch)")
				csKey := types.NamespacedName{
					Name:      commitStatus.Name,
					Namespace: commitStatus.Namespace,
				}
				err = k8sClient.Get(ctx, csKey, commitStatus)
				Expect(err).To(Succeed())
				Expect(commitStatus.Spec.Phase).To(Equal(promoterv1alpha1.CommitPhaseSuccess), "spec should be success")
				Expect(commitStatus.Status.Phase).To(Equal(promoterv1alpha1.CommitPhasePending), "status should be pending")

				By("Enqueuing ChangeTransferPolicy reconcile (CommitStatus controller does not enqueue CTP when provider lookup fails)")
				enqueueCTP(typeNamespacedName.Namespace, typeNamespacedName.Name)

				By("Verifying CTP reads 'success' from spec, NOT 'pending' from status")
				// CRITICAL TEST: CTP MUST read "success" from spec.phase
				// If it reads from status.phase, it would see "pending" and this test would FAIL
				Eventually(func(g Gomega) {
					err := k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)
					g.Expect(err).To(Succeed())
					g.Expect(changeTransferPolicy.Status.Active.CommitStatuses).To(HaveLen(1))
					g.Expect(changeTransferPolicy.Status.Active.CommitStatuses[0].Key).To(Equal(healthCheckCSKey))
					// This MUST be "success" - proves we read from spec, not status
					g.Expect(changeTransferPolicy.Status.Active.CommitStatuses[0].Phase).To(Equal("success"))
				}, constants.EventuallyTimeout).Should(Succeed())
			})

			// The CommitStatus here cannot be published (its GitRepository does not exist), which stands in
			// for an SCM outage. The policy must still see each phase change through its CommitStatus watch,
			// with no manual enqueue, well before its periodic requeue (shipped default 5m) could fire.
			It("sees CommitStatus phase changes in both directions without an SCM publish", func() {
				By("Adding a pending commit and waiting for the policy to record the active hydrated SHA")
				makeChangeAndHydrateRepo(gitPath, gitRepo, "", "")
				var activeSha string
				Eventually(func(g Gomega) {
					sha, err := runGitCmd(ctx, gitPath, "rev-parse", "origin/"+changeTransferPolicy.Spec.ActiveBranch)
					g.Expect(err).NotTo(HaveOccurred())
					activeSha = strings.TrimSpace(sha)
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)).To(Succeed())
					g.Expect(changeTransferPolicy.Status.Active.Hydrated.Sha).To(Equal(activeSha))
				}, constants.EventuallyTimeout).Should(Succeed())

				// Opening the promotion pull request wakes the policy a few times through its PullRequest
				// watch. Wait for that to settle, so the phase changes below can only reach the policy
				// through the CommitStatus watch.
				By("Waiting for the policy to stop reconciling")
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)).To(Succeed())
					rv := changeTransferPolicy.ResourceVersion
					g.Consistently(func(g Gomega) {
						current := &promoterv1alpha1.ChangeTransferPolicy{}
						g.Expect(k8sClient.Get(ctx, typeNamespacedName, current)).To(Succeed())
						g.Expect(current.ResourceVersion).To(Equal(rv))
					}, 3*time.Second, 250*time.Millisecond).Should(Succeed())
				}, constants.EventuallyTimeout).Should(Succeed())

				expectActivePhase := func(phase promoterv1alpha1.CommitStatusPhase) {
					GinkgoHelper()
					Eventually(func(g Gomega) {
						g.Expect(k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)).To(Succeed())
						g.Expect(changeTransferPolicy.Status.Active.CommitStatuses).To(HaveLen(1))
						g.Expect(changeTransferPolicy.Status.Active.CommitStatuses[0].Key).To(Equal(healthCheckCSKey))
						g.Expect(changeTransferPolicy.Status.Active.CommitStatuses[0].Phase).To(Equal(string(phase)))
					}, constants.EventuallyTimeout).Should(Succeed())
				}
				setPhase := func(phase promoterv1alpha1.CommitStatusPhase) {
					GinkgoHelper()
					Eventually(func(g Gomega) {
						g.Expect(k8sClient.Get(ctx, ctrlclient.ObjectKeyFromObject(commitStatus), commitStatus)).To(Succeed())
						commitStatus.Spec.Phase = phase
						g.Expect(k8sClient.Update(ctx, commitStatus)).To(Succeed())
					}, constants.EventuallyTimeout).Should(Succeed())
				}

				By("Creating the CommitStatus as pending")
				commitStatus.Spec.Sha = activeSha
				commitStatus.Spec.Phase = promoterv1alpha1.CommitPhasePending
				Expect(k8sClient.Create(ctx, commitStatus)).To(Succeed())
				expectActivePhase(promoterv1alpha1.CommitPhasePending)

				By("Moving the CommitStatus to success")
				setPhase(promoterv1alpha1.CommitPhaseSuccess)
				expectActivePhase(promoterv1alpha1.CommitPhaseSuccess)

				By("Moving the CommitStatus away from success")
				setPhase(promoterv1alpha1.CommitPhaseFailure)
				expectActivePhase(promoterv1alpha1.CommitPhaseFailure)
			})
		})

		Context("When handling PR lifecycle and finalizers", func() {
			var name string
			var scmSecret *v1.Secret
			var scmProvider *promoterv1alpha1.ScmProvider
			var gitRepo *promoterv1alpha1.GitRepository
			var changeTransferPolicy *promoterv1alpha1.ChangeTransferPolicy
			var typeNamespacedName types.NamespacedName
			var gitPath string
			var err error
			var prName string

			BeforeEach(func() {
				name, scmSecret, scmProvider, gitRepo, _, changeTransferPolicy = changeTransferPolicyResources(ctx, "ctp-pr-lifecycle", "default")

				typeNamespacedName = types.NamespacedName{
					Name:      name,
					Namespace: "default",
				}

				changeTransferPolicy.Spec.ProposedBranch = testBranchDevelopmentNext
				changeTransferPolicy.Spec.ActiveBranch = testBranchDevelopment
				changeTransferPolicy.Spec.AutoMerge = new(false)

				Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
				Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
				Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
				Expect(k8sClient.Create(ctx, changeTransferPolicy)).To(Succeed())

				prName = scmTarget.prName(gitRepo, changeTransferPolicy.Spec.ProposedBranch, changeTransferPolicy.Spec.ActiveBranch)

				gitPath, err = os.MkdirTemp("", "*")
				Expect(err).NotTo(HaveOccurred())
			})

			AfterEach(func() {
				By("Cleaning up resources")
				Expect(ctrlclient.IgnoreNotFound(k8sClient.Delete(ctx, changeTransferPolicy))).To(Succeed())
				Expect(ctrlclient.IgnoreNotFound(k8sClient.Delete(ctx, gitRepo))).To(Succeed())
				Expect(k8sClient.Delete(ctx, scmProvider)).To(Succeed())
				Expect(k8sClient.Delete(ctx, scmSecret)).To(Succeed())
			})

			// After the ChangeTransferPolicy is deleted, either the PullRequest is gone or it no longer carries
			// ChangeTransferPolicyPullRequestFinalizer. Either outcome shows the CTP is no longer blocking PR cleanup.
			// Envtest does not run garbage collection like a real cluster, so we cannot require one branch only.
			It("should remove PullRequest finalizers when ChangeTransferPolicy is deleted", func() {
				By("Adding a pending commit")
				_, _ = makeChangeAndHydrateRepo(gitPath, gitRepo, "", "")

				var createdPR promoterv1alpha1.PullRequest
				Eventually(func(g Gomega) {
					err := k8sClient.Get(ctx, types.NamespacedName{
						Name:      prName,
						Namespace: "default",
					}, &createdPR)
					g.Expect(err).To(Succeed())
					g.Expect(createdPR.Finalizers).To(ContainElement(promoterv1alpha1.ChangeTransferPolicyPullRequestFinalizer))
				}, constants.EventuallyTimeout).Should(Succeed())

				Eventually(func(g Gomega) {
					err := k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)
					g.Expect(err).To(Succeed())
					g.Expect(changeTransferPolicy.Finalizers).To(ContainElement(promoterv1alpha1.ChangeTransferPolicyPullRequestCleanupFinalizer))
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Deleting ChangeTransferPolicy")
				Expect(k8sClient.Delete(ctx, changeTransferPolicy)).To(Succeed())

				By("Ensuring the PullRequest is deleted or no longer has the ChangeTransferPolicy finalizer")
				Eventually(func(g Gomega) {
					err := k8sClient.Get(ctx, types.NamespacedName{
						Name:      createdPR.Name,
						Namespace: createdPR.Namespace,
					}, &createdPR)
					if errors.IsNotFound(err) {
						return
					}
					g.Expect(err).To(Succeed())
					g.Expect(createdPR.Finalizers).NotTo(ContainElement(promoterv1alpha1.ChangeTransferPolicyPullRequestFinalizer))
				}, constants.EventuallyTimeout).Should(Succeed())
			})

			It("should remove CTP finalizer from PR when PR is externally closed and status is synced", func() {
				By("Adding a pending commit")
				_, _ = makeChangeAndHydrateRepo(gitPath, gitRepo, "", "")

				By("Waiting for PR to be created")
				var createdPR promoterv1alpha1.PullRequest
				Eventually(func(g Gomega) {
					typeNamespacedNamePR := types.NamespacedName{
						Name:      prName,
						Namespace: "default",
					}
					err := k8sClient.Get(ctx, typeNamespacedNamePR, &createdPR)
					g.Expect(err).To(Succeed())
					g.Expect(createdPR.Status.State).To(Equal(promoterv1alpha1.PullRequestOpen))
					g.Expect(createdPR.Status.ID).ToNot(BeEmpty())
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Simulating external PR closure by setting status closed")
				Eventually(func(g Gomega) {
					err := k8sClient.Get(ctx, types.NamespacedName{
						Name:      createdPR.Name,
						Namespace: createdPR.Namespace,
					}, &createdPR)
					g.Expect(err).To(Succeed())

					createdPR.Status.State = promoterv1alpha1.PullRequestClosed
					err = k8sClient.Status().Update(ctx, &createdPR)
					g.Expect(err).To(Succeed())
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Waiting for CTP to sync the PR status")
				Eventually(func(g Gomega) {
					err := k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)
					g.Expect(err).To(Succeed())
					g.Expect(changeTransferPolicy.Status.PullRequest).ToNot(BeNil())
					g.Expect(changeTransferPolicy.Status.PullRequest.ID).To(Equal(createdPR.Status.ID))
					g.Expect(changeTransferPolicy.Status.PullRequest.State).To(Equal(promoterv1alpha1.PullRequestClosed))
				}, constants.EventuallyTimeout).Should(Succeed())

				// The CTP still has a pending promotion, so once the closed PR is gone it creates a new one
				// with the same name. Track the closed PR by UID so the steps below never act on its successor.
				closedPRUID := createdPR.UID

				By("Marking PR for deletion")
				err := k8sClient.Delete(ctx, &createdPR, ctrlclient.Preconditions{UID: &closedPRUID})
				// NotFound or a UID conflict means the closed PR is already gone.
				if !errors.IsNotFound(err) && !errors.IsConflict(err) {
					Expect(err).To(Succeed())
				}

				By("Verifying finalizer is removed and PR can be deleted")
				Eventually(func(g Gomega) {
					var pr promoterv1alpha1.PullRequest
					err := k8sClient.Get(ctx, ctrlclient.ObjectKeyFromObject(&createdPR), &pr)
					if errors.IsNotFound(err) {
						return
					}
					g.Expect(err).To(Succeed())
					g.Expect(pr.UID).NotTo(Equal(closedPRUID), "the closed PullRequest still exists")
				}, constants.EventuallyTimeout).Should(Succeed())
			})

			It("should remove CTP finalizer and persist unknown when PR disappears from SCM", Label(fakeSCMOnlyLabel), func() {
				By("Adding a pending commit")
				_, _ = makeChangeAndHydrateRepo(gitPath, gitRepo, "", "")

				prKey := types.NamespacedName{
					Name:      prName,
					Namespace: "default",
				}

				var createdPR promoterv1alpha1.PullRequest
				By("Waiting for open PR with synced CTP status")
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, prKey, &createdPR)).To(Succeed())
					g.Expect(createdPR.Status.State).To(Equal(promoterv1alpha1.PullRequestOpen))
					g.Expect(createdPR.Status.ID).ToNot(BeEmpty())
					g.Expect(createdPR.Finalizers).To(ContainElement(promoterv1alpha1.ChangeTransferPolicyPullRequestFinalizer))
					g.Expect(createdPR.Finalizers).To(ContainElement(promoterv1alpha1.PullRequestFinalizer))
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)).To(Succeed())
					g.Expect(changeTransferPolicy.Status.PullRequest).ToNot(BeNil())
					g.Expect(changeTransferPolicy.Status.PullRequest.State).To(Equal(promoterv1alpha1.PullRequestOpen))
				}, constants.EventuallyTimeout).Should(Succeed())
				disappearedPRID := createdPR.Status.ID
				originalUID := createdPR.UID

				DeferCleanup(func() {
					Eventually(func(g Gomega) {
						var livePR promoterv1alpha1.PullRequest
						err := k8sClient.Get(ctx, prKey, &livePR)
						if errors.IsNotFound(err) {
							return
						}
						g.Expect(err).NotTo(HaveOccurred())
						livePR.Finalizers = nil
						g.Expect(ctrlclient.IgnoreNotFound(k8sClient.Update(ctx, &livePR))).To(Succeed())
					}, constants.EventuallyTimeout).Should(Succeed())
				})

				// The promotion is still pending, so the moment this PullRequest object disappears the CTP
				// creates another one with the same name and copies that successor's open status over the
				// unknown state. Hold the original with a test finalizer: createOrUpdatePullRequest skips a
				// terminating PullRequest, so unknown stays on the CTP for the assertions below.
				retainPullRequest(ctx, prKey)

				By("Simulating external removal by deleting the PR from the fake SCM")
				fakeProvider := fake.NewFakePullRequestProvider(k8sClient)
				Expect(fakeProvider.DeletePullRequest(ctx, createdPR)).To(Succeed())

				By("Triggering PullRequest reconciliation")
				triggerPRReconcile(ctx, prKey, &createdPR, originalUID)

				By("Verifying the CTP finalizer is removed and CTP records unknown with Ready=True")
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, prKey, &createdPR)).To(Succeed())
					g.Expect(createdPR.UID).To(Equal(originalUID))
					g.Expect(createdPR.DeletionTimestamp.IsZero()).To(BeFalse())
					g.Expect(createdPR.Finalizers).NotTo(ContainElement(promoterv1alpha1.ChangeTransferPolicyPullRequestFinalizer))
					g.Expect(createdPR.Finalizers).NotTo(ContainElement(promoterv1alpha1.PullRequestFinalizer))

					g.Expect(k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)).To(Succeed())
					g.Expect(changeTransferPolicy.Status.PullRequest).ToNot(BeNil())
					g.Expect(changeTransferPolicy.Status.PullRequest.ID).To(Equal(disappearedPRID))
					g.Expect(changeTransferPolicy.Status.PullRequest.State).To(Equal(promoterv1alpha1.PullRequestUnknown))

					ready := meta.FindStatusCondition(changeTransferPolicy.Status.Conditions, string(promoterConditions.Ready))
					g.Expect(ready).NotTo(BeNil())
					g.Expect(ready.Status).To(Equal(metav1.ConditionTrue),
						"CTP reconcile should succeed after persisting unknown, got reason=%q message=%q", ready.Reason, ready.Message)
					g.Expect(ready.Message).NotTo(ContainSubstring("status.pullRequest.state"))
				}, constants.EventuallyTimeout).Should(Succeed())
			})

			It("should keep CTP finalizer on deleting PR while PullRequest reconcile is blocked", func() {
				By("Adding a pending commit and waiting for open PR with synced CTP status")
				_, _ = makeChangeAndHydrateRepo(gitPath, gitRepo, "", "")

				var createdPR promoterv1alpha1.PullRequest
				prKey := types.NamespacedName{
					Name:      prName,
					Namespace: "default",
				}
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, prKey, &createdPR)).To(Succeed())
					g.Expect(createdPR.Status.State).To(Equal(promoterv1alpha1.PullRequestOpen))
					g.Expect(createdPR.Status.ID).ToNot(BeEmpty())
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)).To(Succeed())
					g.Expect(changeTransferPolicy.Status.PullRequest).ToNot(BeNil())
					g.Expect(changeTransferPolicy.Status.PullRequest.State).To(Equal(promoterv1alpha1.PullRequestOpen))
				}, constants.EventuallyTimeout).Should(Succeed())

				DeferCleanup(func() {
					Eventually(func(g Gomega) {
						var livePR promoterv1alpha1.PullRequest
						err := k8sClient.Get(ctx, prKey, &livePR)
						if errors.IsNotFound(err) {
							return
						}
						g.Expect(err).NotTo(HaveOccurred())
						livePR.Finalizers = nil
						g.Expect(ctrlclient.IgnoreNotFound(k8sClient.Update(ctx, &livePR))).To(Succeed())
					}, constants.EventuallyTimeout).Should(Succeed())
				})

				// Do not patch PullRequest.spec.gitRepositoryRef: CTP owns that field via SSA with
				// ForceOwnership and restores the real name before Delete can land, letting the PR
				// finalize and be recreated without a DeletionTimestamp (flake). Delete the
				// GitRepository instead. Delete first so DeletionTimestamp is set — reconcile only
				// re-adds the finalizer when that timestamp is zero — then strip it so the object
				// can finish deleting despite dependent PullRequests.
				missingGitRepositoryName := gitRepo.Name
				By("Deleting GitRepository so PullRequest provider lookup fails")
				Expect(k8sClient.Delete(ctx, gitRepo)).To(Succeed())
				Eventually(func(g Gomega) {
					err := k8sClient.Get(ctx, typeNamespacedName, gitRepo)
					if errors.IsNotFound(err) {
						return
					}
					g.Expect(err).NotTo(HaveOccurred())
					g.Expect(gitRepo.DeletionTimestamp.IsZero()).To(BeFalse())
					if !controllerutil.ContainsFinalizer(gitRepo, promoterv1alpha1.GitRepositoryFinalizer) {
						return
					}
					base := gitRepo.DeepCopy()
					controllerutil.RemoveFinalizer(gitRepo, promoterv1alpha1.GitRepositoryFinalizer)
					g.Expect(k8sClient.Patch(ctx, gitRepo, ctrlclient.MergeFrom(base))).To(Succeed())
				}, constants.EventuallyTimeout).Should(Succeed())
				Eventually(func(g Gomega) {
					err := k8sClient.Get(ctx, typeNamespacedName, gitRepo)
					g.Expect(errors.IsNotFound(err)).To(BeTrue())
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Waiting for the PullRequest controller to observe the missing GitRepository")
				triggerPRReconcile(ctx, prKey, &createdPR)
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, prKey, &createdPR)).To(Succeed())
					g.Expect(createdPR.DeletionTimestamp.IsZero()).To(BeTrue())
					ready := meta.FindStatusCondition(createdPR.Status.Conditions, string(promoterConditions.Ready))
					g.Expect(ready).NotTo(BeNil())
					g.Expect(ready.Status).To(Equal(metav1.ConditionFalse))
					g.Expect(ready.Reason).To(Equal(string(promoterConditions.ReconciliationError)))
					g.Expect(ready.Message).To(ContainSubstring(missingGitRepositoryName))
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Deleting the PullRequest while provider lookup will fail on the deletion reconcile")
				Expect(k8sClient.Get(ctx, prKey, &createdPR)).To(Succeed())
				Expect(k8sClient.Delete(ctx, &createdPR)).To(Succeed())

				By("Waiting for deletion reconcile to fail without recording a terminal SCM outcome")
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, prKey, &createdPR)).To(Succeed())
					g.Expect(createdPR.DeletionTimestamp).ToNot(BeZero())
					g.Expect(createdPR.Status.State).To(Equal(promoterv1alpha1.PullRequestOpen))
					ready := meta.FindStatusCondition(createdPR.Status.Conditions, string(promoterConditions.Ready))
					g.Expect(ready).NotTo(BeNil())
					g.Expect(ready.Status).To(Equal(metav1.ConditionFalse))
					g.Expect(ready.Reason).To(Equal(string(promoterConditions.ReconciliationError)))
					g.Expect(ready.Message).To(ContainSubstring(missingGitRepositoryName))
					g.Expect(ready.Message).To(ContainSubstring("cannot close its SCM pull request"))
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Verifying PullRequest status stays open and the CTP finalizer is held")
				Consistently(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, prKey, &createdPR)).To(Succeed())
					g.Expect(createdPR.DeletionTimestamp).ToNot(BeZero())
					g.Expect(createdPR.Status.State).To(Equal(promoterv1alpha1.PullRequestOpen))
					g.Expect(createdPR.Finalizers).To(ContainElement(promoterv1alpha1.ChangeTransferPolicyPullRequestFinalizer))
				}, 3*time.Second, 200*time.Millisecond).Should(Succeed())

				By("Verifying a CTP reconcile also keeps the finalizer")
				enqueueCTP(typeNamespacedName.Namespace, typeNamespacedName.Name)
				Consistently(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, prKey, &createdPR)).To(Succeed())
					g.Expect(createdPR.Finalizers).To(ContainElement(promoterv1alpha1.ChangeTransferPolicyPullRequestFinalizer))
				}, 3*time.Second, 200*time.Millisecond).Should(Succeed())
			})

			// docs/upgrading.md (0.52, "Rolling back") documents this recovery; keep the two in step. The policy is
			// switched to pre-0.52 PullRequest naming partway through, as a rollback would.
			DescribeTable("recovering from a rollback that left two PullRequests tracking one SCM pull request",
				Label(fakeSCMOnlyLabel), func(clearLegacy bool) {
					By("Waiting for the PullRequest the current release names")
					_, _ = makeChangeAndHydrateRepo(gitPath, gitRepo, "", "")
					newKey := types.NamespacedName{Name: prName, Namespace: "default"}
					var newPR promoterv1alpha1.PullRequest
					Eventually(func(g Gomega) {
						g.Expect(k8sClient.Get(ctx, newKey, &newPR)).To(Succeed())
						g.Expect(newPR.Status.State).To(Equal(promoterv1alpha1.PullRequestOpen))
						g.Expect(newPR.Status.ID).NotTo(BeEmpty())
					}, constants.EventuallyTimeout).Should(Succeed())
					scmID := newPR.Status.ID

					By("Rolling the policy back to pre-0.52 PullRequest naming")
					legacyName, err := utils.LegacyPullRequestName(gitRepo, changeTransferPolicy.Spec.ProposedBranch, changeTransferPolicy.Spec.ActiveBranch)
					Expect(err).NotTo(HaveOccurred())
					Expect(legacyName).NotTo(Equal(prName))
					legacyKey := types.NamespacedName{Name: legacyName, Namespace: "default"}
					Expect(k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)).To(Succeed())
					policyUID := changeTransferPolicy.UID
					legacyPullRequestNamePolicies.Store(policyUID, struct{}{})
					DeferCleanup(func() { legacyPullRequestNamePolicies.Delete(policyUID) })
					enqueueCTP(changeTransferPolicy.Namespace, changeTransferPolicy.Name)

					By("Checking the policy creates a second PullRequest that adopts the same SCM pull request and gets stuck")
					Eventually(func(g Gomega) {
						var legacyPR promoterv1alpha1.PullRequest
						g.Expect(k8sClient.Get(ctx, legacyKey, &legacyPR)).To(Succeed())
						g.Expect(legacyPR.Status.ID).To(Equal(scmID))
						g.Expect(k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)).To(Succeed())
						ready := meta.FindStatusCondition(changeTransferPolicy.Status.Conditions, string(promoterConditions.Ready))
						g.Expect(ready).NotTo(BeNil())
						g.Expect(ready.Status).To(Equal(metav1.ConditionFalse))
						g.Expect(ready.Message).To(ContainSubstring("found more than one open PullRequest"))
					}, constants.EventuallyTimeout).Should(Succeed())

					By("Closing the pull request in the SCM")
					Expect(k8sClient.Get(ctx, newKey, &newPR)).To(Succeed())
					Expect(fake.NewFakePullRequestProvider(k8sClient).Close(ctx, newPR)).To(Succeed())
					// The fake SCM sends no webhook for a close; nudge both objects as a webhook or requeue would.
					triggerPRReconcile(ctx, newKey, &promoterv1alpha1.PullRequest{})
					triggerPRReconcile(ctx, legacyKey, &promoterv1alpha1.PullRequest{})

					By("Waiting for both PullRequests to be deleting and held only by the policy's finalizer")
					oldUIDs := map[types.UID]bool{}
					for _, key := range []types.NamespacedName{newKey, legacyKey} {
						var pr promoterv1alpha1.PullRequest
						Eventually(func(g Gomega) {
							g.Expect(k8sClient.Get(ctx, key, &pr)).To(Succeed())
							g.Expect(pr.DeletionTimestamp.IsZero()).To(BeFalse())
							g.Expect(pr.Finalizers).To(Equal([]string{promoterv1alpha1.ChangeTransferPolicyPullRequestFinalizer}))
						}, constants.EventuallyTimeout).Should(Succeed())
						oldUIDs[pr.UID] = true
					}

					if clearLegacy {
						By("Clearing the finalizers of the legacy-named PullRequest")
						Expect(k8sClient.Patch(ctx, &promoterv1alpha1.PullRequest{Name: legacyName, Namespace: "default"},
							ctrlclient.RawPatch(types.MergePatchType, []byte(`{"metadata":{"finalizers":null}}`)))).To(Succeed())

						By("Checking the policy opens a legacy-named PullRequest while the other is still deleting, and stays stuck")
						stuck := func(g Gomega) {
							var legacyPR promoterv1alpha1.PullRequest
							g.Expect(k8sClient.Get(ctx, legacyKey, &legacyPR)).To(Succeed())
							g.Expect(oldUIDs).NotTo(HaveKey(legacyPR.UID))
							var stalePR promoterv1alpha1.PullRequest
							g.Expect(k8sClient.Get(ctx, newKey, &stalePR)).To(Succeed())
							g.Expect(oldUIDs).To(HaveKey(stalePR.UID))
							g.Expect(stalePR.Finalizers).To(ContainElement(promoterv1alpha1.ChangeTransferPolicyPullRequestFinalizer))
						}
						Eventually(stuck, constants.EventuallyTimeout).Should(Succeed())
						Consistently(stuck, 5*time.Second).Should(Succeed())
						return
					}

					By("Clearing the finalizers of the PullRequest under the new name")
					Expect(k8sClient.Patch(ctx, &promoterv1alpha1.PullRequest{Name: prName, Namespace: "default"},
						ctrlclient.RawPatch(types.MergePatchType, []byte(`{"metadata":{"finalizers":null}}`)))).To(Succeed())

					By("Checking the policy releases the other and opens a new pull request")
					Eventually(func(g Gomega) {
						var prs promoterv1alpha1.PullRequestList
						g.Expect(k8sClient.List(ctx, &prs, ctpPullRequestListOptions(changeTransferPolicy))).To(Succeed())
						g.Expect(prs.Items).To(HaveLen(1))
						g.Expect(prs.Items[0].Name).To(Equal(legacyName))
						g.Expect(oldUIDs).NotTo(HaveKey(prs.Items[0].UID))
						g.Expect(prs.Items[0].DeletionTimestamp.IsZero()).To(BeTrue())
						g.Expect(prs.Items[0].Status.State).To(Equal(promoterv1alpha1.PullRequestOpen))
						g.Expect(prs.Items[0].Status.ID).NotTo(Equal(scmID))
						g.Expect(k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)).To(Succeed())
						ready := meta.FindStatusCondition(changeTransferPolicy.Status.Conditions, string(promoterConditions.Ready))
						g.Expect(ready).NotTo(BeNil())
						g.Expect(ready.Status).To(Equal(metav1.ConditionTrue), "reason=%q message=%q", ready.Reason, ready.Message)
					}, constants.EventuallyTimeout).Should(Succeed())
				},
				Entry("recovers when the PullRequest under the new name is cleared", false),
				Entry("stays stuck when the legacy-named PullRequest is cleared", true),
			)

			It("should delete PR quickly when externally merged on SCM and CTP reconciles", Label(fakeSCMOnlyLabel), func() {
				setPullRequestRequeueDuration(ctx, time.Hour)

				By("Adding a pending commit and waiting for open PR")
				_, _ = makeChangeAndHydrateRepo(gitPath, gitRepo, "", "")

				prKey := types.NamespacedName{
					Name:      prName,
					Namespace: "default",
				}

				var createdPR promoterv1alpha1.PullRequest
				Eventually(func(g Gomega) {
					err := k8sClient.Get(ctx, prKey, &createdPR)
					g.Expect(err).To(Succeed())
					g.Expect(createdPR.Status.State).To(Equal(promoterv1alpha1.PullRequestOpen))
					g.Expect(createdPR.Status.ID).ToNot(BeEmpty())
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)).To(Succeed())
					g.Expect(changeTransferPolicy.Status.Active.Dry.Sha).NotTo(Equal(changeTransferPolicy.Status.Proposed.Dry.Sha))
				}, constants.EventuallyTimeout).Should(Succeed())

				fake.ResetPullRequestCallCounts(createdPR.UID)

				By("Simulating external merge on SCM (merges proposed into active and sends webhook)")
				fakeProvider := fake.NewFakePullRequestProvider(k8sClient)
				Expect(k8sClient.Get(ctx, types.NamespacedName{Name: createdPR.Name, Namespace: createdPR.Namespace}, &createdPR)).To(Succeed())
				_, err := fakeProvider.Merge(ctx, createdPR)
				Expect(err).To(Succeed())

				By("Verifying PR is deleted promptly without relying on periodic requeue")
				Eventually(func(g Gomega) {
					err := k8sClient.Get(ctx, prKey, &createdPR)
					g.Expect(errors.IsNotFound(err)).To(BeTrue())
				}, 30*time.Second).Should(Succeed())

				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)).To(Succeed())
					g.Expect(changeTransferPolicy.Status.PullRequest).ToNot(BeNil())
					g.Expect(changeTransferPolicy.Status.PullRequest.State).To(Equal(promoterv1alpha1.PullRequestMerged))
					g.Expect(changeTransferPolicy.Status.PullRequest.MergedTargetSha).ToNot(BeEmpty())
				}, constants.EventuallyTimeout).Should(Succeed())

				Expect(fake.FindOpenCallCount(createdPR.UID)).To(BeNumerically(">=", 1))
			})
		})

		Context("When writing promotion history notes at PR finalization", func() {
			var name string
			var scmSecret *v1.Secret
			var scmProvider *promoterv1alpha1.ScmProvider
			var gitRepo *promoterv1alpha1.GitRepository
			var changeTransferPolicy *promoterv1alpha1.ChangeTransferPolicy
			var changeTransferPolicyHistory *promoterv1alpha1.ChangeTransferPolicyHistory
			var typeNamespacedName types.NamespacedName
			var ctphNamespacedName types.NamespacedName
			var gitPath string
			var err error
			var prName string
			var prKey types.NamespacedName

			BeforeEach(func() {
				name, scmSecret, scmProvider, gitRepo, _, changeTransferPolicy = changeTransferPolicyResources(ctx, "ctp-history-notes", "default")

				typeNamespacedName = types.NamespacedName{
					Name:      name,
					Namespace: "default",
				}

				changeTransferPolicy.Spec.ProposedBranch = testBranchDevelopmentNext
				changeTransferPolicy.Spec.ActiveBranch = testBranchDevelopment
				// We set auto merge to false so the tests control when (and by whom) the PR is merged.
				changeTransferPolicy.Spec.AutoMerge = new(false)

				// The ChangeTransferPolicy controller creates the history object. Labels on the CTP are
				// copied onto it so the view bundle can still join histories to a PromotionStrategy.
				environmentLabels := map[string]string{
					promoterv1alpha1.PromotionStrategyLabel: utils.KubeSafeLabel(name),
					promoterv1alpha1.EnvironmentLabel:       utils.KubeSafeLabel(testBranchDevelopment),
				}
				changeTransferPolicy.Labels = environmentLabels
				ctphNamespacedName = types.NamespacedName{
					Name:      utils.GetChangeTransferPolicyHistoryName(changeTransferPolicy.Name),
					Namespace: "default",
				}
				changeTransferPolicyHistory = &promoterv1alpha1.ChangeTransferPolicyHistory{}
				changeTransferPolicyHistory.Name = ctphNamespacedName.Name
				changeTransferPolicyHistory.Namespace = ctphNamespacedName.Namespace

				Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
				Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
				Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
				Expect(k8sClient.Create(ctx, changeTransferPolicy)).To(Succeed())

				prName = scmTarget.prName(gitRepo, changeTransferPolicy.Spec.ProposedBranch, changeTransferPolicy.Spec.ActiveBranch)
				prKey = types.NamespacedName{
					Name:      prName,
					Namespace: "default",
				}

				gitPath, err = os.MkdirTemp("", "*")
				Expect(err).NotTo(HaveOccurred())
			})

			AfterEach(func() {
				By("Cleaning up resources")
				Expect(ctrlclient.IgnoreNotFound(k8sClient.Delete(ctx, changeTransferPolicy))).To(Succeed())
				Expect(ctrlclient.IgnoreNotFound(k8sClient.Delete(ctx, changeTransferPolicyHistory))).To(Succeed())
				Expect(k8sClient.Delete(ctx, gitRepo)).To(Succeed())
				Expect(k8sClient.Delete(ctx, scmProvider)).To(Succeed())
				Expect(k8sClient.Delete(ctx, scmSecret)).To(Succeed())
				_ = os.RemoveAll(gitPath)
			})

			// waitForPRWithTrailers waits until the PR is open on the provider and the CTP's second update pass
			// has written the trailer block into spec.commit.message, then returns the PR.
			waitForPRWithTrailers := func() promoterv1alpha1.PullRequest {
				GinkgoHelper()
				var pr promoterv1alpha1.PullRequest
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, prKey, &pr)).To(Succeed())
					g.Expect(pr.Status.State).To(Equal(promoterv1alpha1.PullRequestOpen))
					g.Expect(pr.Status.ID).ToNot(BeEmpty())
					g.Expect(pr.Spec.Commit.Message).To(ContainSubstring(constants.TrailerPullRequestID + ":"))
					g.Expect(pr.Spec.MergeSha).ToNot(BeEmpty())
				}, constants.EventuallyTimeout).Should(Succeed())
				return pr
			}

			// expectHydratedBodyOmitsMergeCommitTrailers fails if any trailer the controller wrote onto
			// the merge commit still appears in a hydrated body. A new write-path trailer without a
			// matching strip-list entry shows up here without updating this spec.
			expectHydratedBodyOmitsMergeCommitTrailers := func(g Gomega, body, mergeCommitSha string) {
				GinkgoHelper()
				mergeMsg, err := runGitCmd(ctx, gitPath, "log", "-1", "--format=%B", mergeCommitSha)
				g.Expect(err).NotTo(HaveOccurred())
				written, err := git.ParseTrailersFromMessage(ctx, mergeMsg)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(written).ToNot(BeEmpty(), "merge commit must carry promoter trailers")

				remaining, err := git.ParseTrailersFromMessage(ctx, "subject\n\n"+body)
				g.Expect(err).NotTo(HaveOccurred())
				for key := range written {
					g.Expect(remaining).ToNot(HaveKey(key),
						"trailer %q is on the merge commit but still appears in hydrated body", key)
				}
			}

			It("writes a history note on a controller-initiated merge and builds history from it", func() {
				By("Adding a pending commit")
				makeChangeAndHydrateRepo(gitPath, gitRepo, "", "")

				By("Waiting for the PR to carry trailers")
				pr := waitForPRWithTrailers()
				prID := pr.Status.ID
				mergeSha := pr.Spec.MergeSha

				By("Enabling auto-merge so the controller merges the PR")
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)).To(Succeed())
					changeTransferPolicy.Spec.AutoMerge = new(true)
					g.Expect(k8sClient.Update(ctx, changeTransferPolicy)).To(Succeed())
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Waiting for the PR resource to be merged and cleaned up")
				Eventually(func(g Gomega) {
					err := k8sClient.Get(ctx, prKey, &pr)
					g.Expect(errors.IsNotFound(err)).To(BeTrue())
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Verifying the history note exists on the merge commit")
				var mergeCommitSha string
				Eventually(func(g Gomega) {
					_, err := runGitCmd(ctx, gitPath, "fetch", "origin", changeTransferPolicy.Spec.ActiveBranch)
					g.Expect(err).NotTo(HaveOccurred())
					out, err := runGitCmd(ctx, gitPath, "rev-parse", "origin/"+changeTransferPolicy.Spec.ActiveBranch)
					g.Expect(err).NotTo(HaveOccurred())
					mergeCommitSha = strings.TrimSpace(out)

					note, err := fetchPromotionHistoryNote(ctx, gitPath, mergeCommitSha)
					g.Expect(err).NotTo(HaveOccurred())
					g.Expect(note[constants.TrailerPullRequestID]).To(Equal([]string{prID}))
					g.Expect(note[constants.TrailerShaHydratedProposed]).To(Equal([]string{mergeSha}))
					g.Expect(note[constants.TrailerPullRequestMergeTime]).ToNot(BeEmpty())
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Verifying the ChangeTransferPolicyHistory history is populated and promoter trailers are stripped from bodies")
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, ctphNamespacedName, changeTransferPolicyHistory)).To(Succeed())
					g.Expect(changeTransferPolicyHistory.Status.History).ToNot(BeEmpty())
					entry := changeTransferPolicyHistory.Status.History[0]
					g.Expect(entry.PullRequest).ToNot(BeNil())
					g.Expect(entry.PullRequest.ID).To(Equal(prID))
					g.Expect(entry.PullRequest.PRMergeTime.IsZero()).To(BeFalse())
					g.Expect(entry.Proposed.Hydrated.Sha).To(Equal(mergeSha))
					g.Expect(entry.Active.Hydrated.Sha).To(Equal(mergeCommitSha))
					g.Expect(entry.PullRequest.MergedTargetSha).To(Equal(mergeCommitSha))

					expectHydratedBodyOmitsMergeCommitTrailers(g, changeTransferPolicy.Status.Active.Hydrated.Body, mergeCommitSha)
					expectHydratedBodyOmitsMergeCommitTrailers(g, entry.Active.Hydrated.Body, mergeCommitSha)
				}, constants.EventuallyTimeout).Should(Succeed())
			})

			It("writes a history note for an externally squash-merged PR and builds history without trailers", Label(fakeSCMOnlyLabel), func() {
				By("Adding a pending commit")
				makeChangeAndHydrateRepo(gitPath, gitRepo, "", "")

				By("Waiting for the PR to carry trailers")
				pr := waitForPRWithTrailers()
				prID := pr.Status.ID
				mergeSha := pr.Spec.MergeSha

				By("Squash-merging the proposed branch into the active branch outside the controller")
				_, err := runGitCmd(ctx, gitPath, "fetch", "origin")
				Expect(err).NotTo(HaveOccurred())
				_, err = runGitCmd(ctx, gitPath, "checkout", "-B", changeTransferPolicy.Spec.ActiveBranch, "origin/"+changeTransferPolicy.Spec.ActiveBranch)
				Expect(err).NotTo(HaveOccurred())
				beforeSha, err := runGitCmd(ctx, gitPath, "rev-parse", "HEAD")
				Expect(err).NotTo(HaveOccurred())
				beforeSha = strings.TrimSpace(beforeSha)
				_, err = runGitCmd(ctx, gitPath, "merge", "--squash", "origin/"+changeTransferPolicy.Spec.ProposedBranch)
				Expect(err).NotTo(HaveOccurred())
				// The squash commit message intentionally carries no trailers, exactly like a merge performed in the SCM UI.
				_, err = runGitCmd(ctx, gitPath, "commit", "-m", "external squash merge")
				Expect(err).NotTo(HaveOccurred())
				_, err = runGitCmd(ctx, gitPath, "push", "origin", changeTransferPolicy.Spec.ActiveBranch)
				Expect(err).NotTo(HaveOccurred())
				squashSha, err := runGitCmd(ctx, gitPath, "rev-parse", "HEAD")
				Expect(err).NotTo(HaveOccurred())
				squashSha = strings.TrimSpace(squashSha)
				sendWebhookForPush(ctx, beforeSha, changeTransferPolicy.Spec.ActiveBranch)

				By("Marking the PR as merged on the fake SCM with the squash commit SHA")
				fakeProvider := fake.NewFakePullRequestProvider(k8sClient)
				Expect(fakeProvider.MarkMergedExternally(ctx, pr, squashSha)).To(Succeed())

				By("Triggering PR reconciliation by updating the PR spec")
				triggerPRReconcile(ctx, prKey, &pr)

				By("Waiting for the PR resource to be cleaned up")
				Eventually(func(g Gomega) {
					err := k8sClient.Get(ctx, prKey, &pr)
					g.Expect(errors.IsNotFound(err)).To(BeTrue())
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Verifying the history note exists on the squash commit")
				Eventually(func(g Gomega) {
					note, err := fetchPromotionHistoryNote(ctx, gitPath, squashSha)
					g.Expect(err).NotTo(HaveOccurred())
					g.Expect(note[constants.TrailerPullRequestID]).To(Equal([]string{prID}))
					g.Expect(note[constants.TrailerShaHydratedProposed]).To(Equal([]string{mergeSha}))
					g.Expect(note[constants.TrailerPullRequestMergeTime]).ToNot(BeEmpty())
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Verifying the ChangeTransferPolicyHistory history is populated from the note despite the trailer-less merge commit")
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, ctphNamespacedName, changeTransferPolicyHistory)).To(Succeed())
					g.Expect(changeTransferPolicyHistory.Status.History).ToNot(BeEmpty())
					entry := changeTransferPolicyHistory.Status.History[0]
					g.Expect(entry.PullRequest).ToNot(BeNil())
					g.Expect(entry.PullRequest.ID).To(Equal(prID))
					g.Expect(entry.PullRequest.PRMergeTime.IsZero()).To(BeFalse())
					g.Expect(entry.Proposed.Hydrated.Sha).To(Equal(mergeSha))
					g.Expect(entry.Active.Hydrated.Sha).To(Equal(squashSha))
					g.Expect(entry.PullRequest.MergedTargetSha).To(Equal(squashSha))
				}, constants.EventuallyTimeout).Should(Succeed())
			})

			It("skips the note but still releases the PR when it was closed without merging", Label(fakeSCMOnlyLabel), func() {
				By("Adding a pending commit")
				makeChangeAndHydrateRepo(gitPath, gitRepo, "", "")

				By("Waiting for the PR to carry trailers")
				pr := waitForPRWithTrailers()
				oldUID := pr.UID

				By("Closing the PR on the fake SCM without merging")
				fakeProvider := fake.NewFakePullRequestProvider(k8sClient)
				Expect(fakeProvider.Close(ctx, pr)).To(Succeed())

				By("Triggering PR reconciliation by updating the PR spec")
				triggerPRReconcile(ctx, prKey, &pr, oldUID)

				By("Waiting for the original PR resource to be cleaned up")
				// The CTP recreates the PR afterwards (the promotion is still pending), so accept either
				// not-found or a new resource with a different UID.
				Eventually(func(g Gomega) {
					err := k8sClient.Get(ctx, prKey, &pr)
					if errors.IsNotFound(err) {
						return
					}
					g.Expect(err).To(Succeed())
					g.Expect(pr.UID).ToNot(Equal(oldUID))
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Verifying no history note was written to the active branch head")
				// The note write happens before the finalizer is released, so by the time the original PR is
				// gone any note would already be on the remote.
				_, err := runGitCmd(ctx, gitPath, "fetch", "origin", changeTransferPolicy.Spec.ActiveBranch)
				Expect(err).NotTo(HaveOccurred())
				activeHead, err := runGitCmd(ctx, gitPath, "rev-parse", "origin/"+changeTransferPolicy.Spec.ActiveBranch)
				Expect(err).NotTo(HaveOccurred())
				activeHead = strings.TrimSpace(activeHead)

				// Seed a note on the proposed branch head so the notes ref provably exists on the remote.
				// Without it the assertion below would also pass when the ref is missing entirely, i.e. it
				// would stay green even if note writing were removed from the controller.
				_, err = runGitCmd(ctx, gitPath, "fetch", "origin", changeTransferPolicy.Spec.ProposedBranch)
				Expect(err).NotTo(HaveOccurred())
				proposedHead, err := runGitCmd(ctx, gitPath, "rev-parse", "origin/"+changeTransferPolicy.Spec.ProposedBranch)
				Expect(err).NotTo(HaveOccurred())
				proposedHead = strings.TrimSpace(proposedHead)
				Expect(proposedHead).ToNot(Equal(activeHead))
				seedPromotionHistoryNote(gitPath, proposedHead)
				_, err = fetchPromotionHistoryNote(ctx, gitPath, proposedHead)
				Expect(err).NotTo(HaveOccurred(), "the seeded note must be readable, otherwise the check below is vacuous")

				_, err = fetchPromotionHistoryNote(ctx, gitPath, activeHead)
				Expect(err).To(MatchError(ContainSubstring("no note found")),
					"a closed-not-merged PR must leave the merge target without a history note")
			})
		})

		Context("When an open PR is in steady state", func() {
			var (
				name                 string
				scmSecret            *v1.Secret
				scmProvider          *promoterv1alpha1.ScmProvider
				gitRepo              *promoterv1alpha1.GitRepository
				changeTransferPolicy *promoterv1alpha1.ChangeTransferPolicy
				ctpKey               types.NamespacedName
				prKey                types.NamespacedName
				gitPath              string
				prName               string
			)

			BeforeEach(func() {
				var err error
				name, scmSecret, scmProvider, gitRepo, _, changeTransferPolicy = changeTransferPolicyResources(ctx, "ctp-open-pr-steady", "default")

				ctpKey = types.NamespacedName{Name: name, Namespace: "default"}
				changeTransferPolicy.Spec.ProposedBranch = testBranchDevelopmentNext
				changeTransferPolicy.Spec.ActiveBranch = testBranchDevelopment
				changeTransferPolicy.Spec.AutoMerge = new(false)

				Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
				Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
				Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
				Expect(k8sClient.Create(ctx, changeTransferPolicy)).To(Succeed())

				prName = scmTarget.prName(gitRepo, changeTransferPolicy.Spec.ProposedBranch, changeTransferPolicy.Spec.ActiveBranch)
				prKey = types.NamespacedName{Name: prName, Namespace: "default"}

				gitPath, err = os.MkdirTemp("", "*")
				Expect(err).NotTo(HaveOccurred())
			})

			AfterEach(func() {
				Expect(ctrlclient.IgnoreNotFound(k8sClient.Delete(ctx, changeTransferPolicy))).To(Succeed())
				Expect(k8sClient.Delete(ctx, gitRepo)).To(Succeed())
				Expect(k8sClient.Delete(ctx, scmProvider)).To(Succeed())
				Expect(k8sClient.Delete(ctx, scmSecret)).To(Succeed())
				_ = os.RemoveAll(gitPath)
			})

			waitForOpenPRWithID := func() (promoterv1alpha1.PullRequest, int64) {
				var pr promoterv1alpha1.PullRequest
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, prKey, &pr)).To(Succeed())
					g.Expect(pr.Status.State).To(Equal(promoterv1alpha1.PullRequestOpen))
					g.Expect(pr.Status.ID).NotTo(BeEmpty())
					g.Expect(k8sClient.Get(ctx, ctpKey, changeTransferPolicy)).To(Succeed())
					g.Expect(changeTransferPolicy.Status.PullRequest).NotTo(BeNil())
					g.Expect(changeTransferPolicy.Status.PullRequest.ID).To(Equal(pr.Status.ID))
				}, constants.EventuallyTimeout).Should(Succeed())
				return pr, pr.Generation
			}

			// Regression for open-PR steady state with blocked promotion: routine PR status
			// writes used to Owns(PullRequest)-enqueue CTP, which SSA-reapplied the PR and
			// retriggered PR controller SCM sync in a CTP→PR→CTP feedback loop.
			It("should not enter a CTP→PR SCM feedback loop when PR status churns in steady state", Label(fakeSCMOnlyLabel), func() {
				By("Creating a pending promotion with an open PR")
				_, _ = makeChangeAndHydrateRepo(gitPath, gitRepo, "", "")
				pr, _ := waitForOpenPRWithID()

				fake.ResetPullRequestCallCounts(pr.UID)

				By("Simulating routine PR controller status-only writes that used to re-enqueue CTP")
				for poke := range 3 {
					Eventually(func(g Gomega) {
						g.Expect(k8sClient.Get(ctx, prKey, &pr)).To(Succeed())
						pr.Status.Url = fmt.Sprintf("https://fake.example/pr/%s?poke=%d", pr.Status.ID, poke)
						g.Expect(k8sClient.Status().Update(ctx, &pr)).To(Succeed())
					}, constants.EventuallyTimeout).Should(Succeed())
				}

				By("Waiting for the last status poke to land on the PR")
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, prKey, &pr)).To(Succeed())
					g.Expect(pr.Status.Url).To(Equal(fmt.Sprintf("https://fake.example/pr/%s?poke=2", pr.Status.ID)))
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Polling SCM for an unrelated PullRequest, which must not count against this one")
				// Specs share the fake provider's counters, and a PullRequest left behind by an
				// earlier spec keeps polling FindOpen every requeue interval for the rest of the
				// suite. Prove those calls land on their own UID's counters.
				foreignPR := *pr.DeepCopy()
				foreignPR.UID = "unrelated-uid"
				_, err := fake.NewFakePullRequestProvider(k8sClient).FindOpen(ctx, foreignPR)
				Expect(err).NotTo(HaveOccurred())

				By("Verifying status churn does not drive SCM polling in a tight loop")
				// With the fix, three status-only pokes produce 0 SCM calls after reset.
				// Without it, the loop reaches 1+ FindOpen/Update pairs within ~0.5s.
				// Do not assert PR.Generation stays fixed: CTP's own RequeueAfter can still
				// rewrite Spec (and bump generation) independently of the status feedback loop.
				Consistently(func(g Gomega) {
					g.Expect(fake.FindOpenCallCount(pr.UID)).To(BeZero())
					g.Expect(fake.UpdateCallCount(pr.UID)).To(BeZero())
					g.Expect(fake.PullRequestSCMCallCount(pr.UID)).To(BeZero())
				}, 3*time.Second, 100*time.Millisecond).Should(Succeed())
			})

			It("should still hit SCM when the PR spec changes", Label(fakeSCMOnlyLabel), func() {
				By("Creating a pending promotion with an open PR")
				_, _ = makeChangeAndHydrateRepo(gitPath, gitRepo, "", "")
				pr, _ := waitForOpenPRWithID()

				fake.ResetPullRequestCallCounts(pr.UID)
				baselineFindOpen := fake.FindOpenCallCount(pr.UID)
				baselineLabel := fake.LabelCallCount(pr.UID)

				// Add a label rather than editing the title: CTP owns title/description via SSA
				// with ForceOwnership and re-templates them on its next reconcile, so a direct
				// title edit can be reverted before the PR controller observes it, leaving only a
				// non-SCM generation bump that shouldSkipSCMSync correctly skips. This CTP has no
				// spec.pullRequest.labels expression, so CTP copies the live PR's labels into its
				// apply and a manually added label survives.
				By("Adding a PR label so the PR controller must sync to SCM")
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, prKey, &pr)).To(Succeed())
					pr.Spec.Labels = append(pr.Spec.Labels, "steady-state-scm-sync")
					g.Expect(k8sClient.Update(ctx, &pr)).To(Succeed())
				}, constants.EventuallyTimeout).Should(Succeed())

				Eventually(func(g Gomega) {
					g.Expect(fake.FindOpenCallCount(pr.UID)).To(BeNumerically(">", baselineFindOpen))
					g.Expect(fake.LabelCallCount(pr.UID)).To(BeNumerically(">", baselineLabel))
				}, constants.EventuallyTimeout).Should(Succeed())
			})
		})

		// Regression guard for kubernetes/kubernetes#135841: when SSA re-applies a
		// previously-populated nested object as the empty object {}, structured-merge
		// converts the empty object to JSON null during typed merge, and OpenAPI
		// rejects null against a non-nullable type=object field. The promoter
		// triggered this whenever setCommitMetadata wrote
		//
		//	ctp.Status.Proposed.Note = &HydratorMetadata{DrySha: ""}
		//
		// after a previous reconcile populated the same field. Every HydratorMetadata
		// field is JSON omitempty, so the SSA body serialized proposed.note as {}.
		// https://github.com/kubernetes/kubernetes/issues/134902
		Context("When proposed.note transitions populated → empty across reconciles", func() {
			var (
				name                 string
				scmSecret            *v1.Secret
				scmProvider          *promoterv1alpha1.ScmProvider
				gitRepo              *promoterv1alpha1.GitRepository
				changeTransferPolicy *promoterv1alpha1.ChangeTransferPolicy
				ctpKey               types.NamespacedName
				gitPath              string
				err                  error
			)

			BeforeEach(func() {
				name, scmSecret, scmProvider, gitRepo, _, changeTransferPolicy = changeTransferPolicyResources(ctx, "ctp-note-empty-regression", "default")

				ctpKey = types.NamespacedName{Name: name, Namespace: "default"}
				changeTransferPolicy.Spec.ProposedBranch = testBranchDevelopmentNext
				changeTransferPolicy.Spec.ActiveBranch = testBranchDevelopment
				// Avoid auto-merging so the proposed branch keeps advancing across the two
				// hydrations the test drives.
				changeTransferPolicy.Spec.AutoMerge = new(false)

				Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
				Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
				Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
				Expect(k8sClient.Create(ctx, changeTransferPolicy)).To(Succeed())

				gitPath, err = cloneTestRepo(ctx, gitRepo)
				Expect(err).NotTo(HaveOccurred())
			})

			AfterEach(func() {
				By("Cleaning up resources")
				Expect(k8sClient.Delete(ctx, changeTransferPolicy)).To(Succeed())
				Expect(k8sClient.Delete(ctx, gitRepo)).To(Succeed())
				Expect(k8sClient.Delete(ctx, scmProvider)).To(Succeed())
				Expect(k8sClient.Delete(ctx, scmSecret)).To(Succeed())
				_ = os.RemoveAll(gitPath)
			})

			It("should not surface a status.proposed.note SSA validation error", func() {
				By("Hydrating the proposed branch with a git note so proposed.note.drySha is populated")
				firstDrySha, err := makeDryCommit(ctx, gitPath, "first dry commit")
				Expect(err).NotTo(HaveOccurred())
				Expect(hydrateEnvironment(ctx, gitPath, testBranchDevelopmentNext, firstDrySha, "hydrate dev for first dry sha")).To(Succeed())

				By("Waiting for the controller to record the populated proposed.note.drySha")
				Eventually(func(g Gomega) {
					var ctp promoterv1alpha1.ChangeTransferPolicy
					g.Expect(k8sClient.Get(ctx, ctpKey, &ctp)).To(Succeed())
					g.Expect(ctp.Status.Proposed.Note).NotTo(BeNil())
					g.Expect(ctp.Status.Proposed.Note.DrySha).To(Equal(firstDrySha))
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Hydrating again, advancing the proposed branch to a new hydrated commit with NO git note")
				// makeChangeAndHydrateRepo creates a new dry commit and hydrates each
				// environment branch with a fresh hydrated commit, but does not add a
				// git note to those commits. GetHydratorNote therefore returns
				// HydratorMetadata{} on the next reconcile, and setCommitMetadata
				// serializes the SSA body with "note":{} — the populated → empty
				// transition that triggers #135841 without the schema fix.
				secondDrySha, _ := makeChangeAndHydrateRepo(gitPath, gitRepo, "second dry commit", "")
				Expect(secondDrySha).NotTo(Equal(firstDrySha))

				By("Waiting for the full status apply to record the transition without an SSA validation error")
				// Without the fix the full status SSA is rejected with 422 and the
				// conditions-only fallback leaves Proposed.Dry on the previous SHA,
				// leaves Proposed.Note populated, and writes Ready=False with the
				// apiserver error in the message. The positive signal is that full
				// status landing: Dry advances and Note is cleared. Ready=True is the
				// wrong signal here — the CTP inherits PullRequestNotReady whenever
				// the pull request reconcile is still retrying, which is routine
				// under SCM or apiserver faults and is unrelated to this apply bug.
				Eventually(func(g Gomega) {
					var ctp promoterv1alpha1.ChangeTransferPolicy
					g.Expect(k8sClient.Get(ctx, ctpKey, &ctp)).To(Succeed())

					ready := meta.FindStatusCondition(ctp.Status.Conditions, string(promoterConditions.Ready))
					g.Expect(ready).NotTo(BeNil(), "Ready condition should be present")
					g.Expect(ready.Message).NotTo(ContainSubstring("status.proposed.note"),
						"Ready message should not surface the kubernetes/kubernetes#135841 SSA validation error: %s", ready.Message)
					g.Expect(ready.Message).NotTo(ContainSubstring("must be of type object"),
						"Ready message should not surface the kubernetes/kubernetes#135841 SSA validation error: %s", ready.Message)

					// A conditions-only fallback cannot change these fields, so both
					// landing means the full status apply was accepted.
					g.Expect(ctp.Status.Proposed.Dry.Sha).To(Equal(secondDrySha),
						"controller should have advanced Proposed.Dry.Sha to the new dry commit")
					g.Expect(ctp.Status.Proposed.Note).To(BeNil(),
						"Status.Proposed.Note must be cleared when the new proposed hydrated commit has no git note")
				}, constants.EventuallyTimeout).Should(Succeed())
			})
		})

		// Regression guard: when the proposed branch advances to a new hydrated
		// commit that has no git note yet, setCommitMetadata must clear
		// Status.Proposed.Note so it does not retain the previous reconcile's
		// drySha. PromotionStrategy.updateDependentsSuccessfulCommitStatus uses
		// getEffectiveHydratedDrySha (note-first) to compute targetDrySha for
		// the DAG ordering gate; a stale Proposed.Note pointing at the
		// previous dry SHA causes the gate to compare against the wrong target
		// and mark success against an older dry, allowing e.g. production to
		// merge ahead of dev/staging before their hydrators have caught up.
		Context("When a new proposed hydrated commit arrives with no git note", func() {
			var (
				name                 string
				scmSecret            *v1.Secret
				scmProvider          *promoterv1alpha1.ScmProvider
				gitRepo              *promoterv1alpha1.GitRepository
				changeTransferPolicy *promoterv1alpha1.ChangeTransferPolicy
				ctpKey               types.NamespacedName
				gitPath              string
				err                  error
			)

			BeforeEach(func() {
				name, scmSecret, scmProvider, gitRepo, _, changeTransferPolicy = changeTransferPolicyResources(ctx, "ctp-note-stale-clear", "default")

				ctpKey = types.NamespacedName{Name: name, Namespace: "default"}
				changeTransferPolicy.Spec.ProposedBranch = testBranchDevelopmentNext
				changeTransferPolicy.Spec.ActiveBranch = testBranchDevelopment
				// Avoid auto-merging so the proposed branch keeps advancing across the two
				// hydrations the test drives.
				changeTransferPolicy.Spec.AutoMerge = new(false)

				Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
				Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
				Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
				Expect(k8sClient.Create(ctx, changeTransferPolicy)).To(Succeed())

				gitPath, err = cloneTestRepo(ctx, gitRepo)
				Expect(err).NotTo(HaveOccurred())
			})

			AfterEach(func() {
				By("Cleaning up resources")
				Expect(k8sClient.Delete(ctx, changeTransferPolicy)).To(Succeed())
				Expect(k8sClient.Delete(ctx, gitRepo)).To(Succeed())
				Expect(k8sClient.Delete(ctx, scmProvider)).To(Succeed())
				Expect(k8sClient.Delete(ctx, scmSecret)).To(Succeed())
				_ = os.RemoveAll(gitPath)
			})

			It("should clear Status.Proposed.Note when the new proposed hydrated commit has no git note", func() {
				By("Hydrating the proposed branch with a git note so proposed.note.drySha is populated")
				firstDrySha, err := makeDryCommit(ctx, gitPath, "first dry commit")
				Expect(err).NotTo(HaveOccurred())
				Expect(hydrateEnvironment(ctx, gitPath, testBranchDevelopmentNext, firstDrySha, "hydrate dev for first dry sha")).To(Succeed())

				By("Waiting for the controller to record the populated proposed.note.drySha")
				Eventually(func(g Gomega) {
					var ctp promoterv1alpha1.ChangeTransferPolicy
					g.Expect(k8sClient.Get(ctx, ctpKey, &ctp)).To(Succeed())
					g.Expect(ctp.Status.Proposed.Note).NotTo(BeNil())
					g.Expect(ctp.Status.Proposed.Note.DrySha).To(Equal(firstDrySha))
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Advancing the proposed branch to a new hydrated commit with NO git note")
				// makeChangeAndHydrateRepo creates a new dry commit and rehydrates
				// each environment's proposed branch with a fresh hydrated commit
				// but does NOT write a git note for the new hydrated commit. The
				// next CTP reconcile must therefore see no note for the new
				// proposed hydrated SHA and clear Status.Proposed.Note rather
				// than leaving the stale firstDrySha in place.
				secondDrySha, _ := makeChangeAndHydrateRepo(gitPath, gitRepo, "second dry commit", "")
				Expect(secondDrySha).NotTo(Equal(firstDrySha))

				By("Waiting for the controller to advance Proposed.Dry to the second dry SHA and clear the stale Proposed.Note")
				Eventually(func(g Gomega) {
					var ctp promoterv1alpha1.ChangeTransferPolicy
					g.Expect(k8sClient.Get(ctx, ctpKey, &ctp)).To(Succeed())

					// Confirm the reconcile actually advanced past the first dry.
					// Without this guard, a stale (still-pending) reconcile could
					// trivially satisfy the note assertion below by virtue of
					// never having moved.
					g.Expect(ctp.Status.Proposed.Dry.Sha).To(Equal(secondDrySha),
						"controller should have advanced Proposed.Dry.Sha to the new dry commit")

					// The new proposed hydrated commit has no git note, and
					// makeChangeAndHydrateRepo never writes one. setCommitMetadata
					// must therefore clear Status.Proposed.Note to nil so
					// downstream gates (getEffectiveHydratedDrySha) do not trust
					// the firstDrySha as the current env's "effective" hydrated
					// dry. Asserting nil directly (rather than guarding with an
					// if) also pins the contract that "no note" is
					// represented as nil, not &HydratorMetadata{}.
					g.Expect(ctp.Status.Proposed.Note).To(BeNil(),
						"Status.Proposed.Note must be cleared when the new proposed hydrated commit has no git note; leaving the previous reconcile's drySha (%q) lets PromotionStrategy compute targetDrySha from a stale note and merge production ahead of dev/staging", firstDrySha)
				}, constants.EventuallyTimeout).Should(Succeed())
			})
		})

		// Regression test for the "stale PullRequest.spec.mergeSha after auto-resolved conflict" bug.
		//
		// Reproduction shape:
		//   1. Pre-populate the git server so the active branch and the proposed branch already
		//      have a content/content conflict on the same file before any CTP exists. Both
		//      branches share a merge-base from the initial test setup; both modify
		//      manifests-fake.yaml to different content; only the proposed branch ships an
		//      updated hydrator.metadata so a real promotion is needed.
		//   2. Create the CTP with AutoMerge=true.
		//   3. The first reconcile reads the proposed branch tip S_old, detects a conflict,
		//      runs MergeWithOursStrategy (which pushes a new merge commit S_new on the
		//      proposed branch), and *in the same reconcile cycle* calls
		//      createOrUpdatePullRequest with PR.Spec.MergeSha = ctp.Status.Proposed.Hydrated.Sha
		//      = S_old (the value calculateStatus set before the merge ran). mergePullRequests
		//      then flips PR.Spec.State to merged.
		//   4. The PullRequest controller picks up state=merged and asks the SCM provider to
		//      merge. The SCM provider compares actualSha (origin/<proposed> = S_new) against
		//      PR.Spec.MergeSha (S_old) and rejects the merge. We count this in the fake SCM
		//      via fake.MergeShaMismatchCount.
		//   5. Eventually a follow-up CTP reconcile (triggered by the PR Owns watch) re-derives
		//      Status.Proposed from the now-resolved tip and updates PR.Spec.MergeSha to S_new,
		//      after which the next merge attempt succeeds and the active branch advances.
		//
		// The merge does eventually land, but the bug burns at least one extra
		// SCM merge call per conflict-resolved promotion. The fix is
		// to short-circuit the rest of this reconcile when MergeWithOursStrategy rewrites the
		// proposed branch and requeue immediately so the next reconcile creates/updates the PR
		// with the correct mergeSha on the very next attempt.
		Context("When the active and proposed branches conflict and auto-merge is on", func() {
			var name string
			var gitRepo *promoterv1alpha1.GitRepository
			var changeTransferPolicy *promoterv1alpha1.ChangeTransferPolicy
			var typeNamespacedName types.NamespacedName
			var scmSecret *v1.Secret
			var scmProvider *promoterv1alpha1.ScmProvider

			BeforeEach(func() {
				name, scmSecret, scmProvider, gitRepo, _, changeTransferPolicy = changeTransferPolicyResources(ctx, "ctp-conflict-auto-merge", "default")

				typeNamespacedName = types.NamespacedName{
					Name:      name,
					Namespace: "default",
				}

				changeTransferPolicy.Spec.ProposedBranch = testBranchDevelopmentNext
				changeTransferPolicy.Spec.ActiveBranch = testBranchDevelopment
				changeTransferPolicy.Spec.AutoMerge = new(true)

				Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
				Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
				Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
				// Intentionally do not create the CTP here — the test pushes conflicting commits
				// to the git server first so that the very first CTP reconcile observes the
				// conflict.
			})

			AfterEach(func() {
				By("Cleaning up resources")
				_ = k8sClient.Delete(ctx, changeTransferPolicy)
			})

			It("does not call SCM Merge with a stale PullRequest.spec.mergeSha", Label(fakeSCMOnlyLabel), func() {
				gitPath, err := os.MkdirTemp("", "*")
				Expect(err).NotTo(HaveOccurred())
				defer func() { _ = os.RemoveAll(gitPath) }()

				By("Pre-populating the active and proposed branches with conflicting content")
				_, err = runGitCmd(ctx, gitPath, "clone", testGitRepoCloneURL(gitRepo), ".")
				Expect(err).NotTo(HaveOccurred())
				_, err = runGitCmd(ctx, gitPath, "config", "user.name", "testuser")
				Expect(err).NotTo(HaveOccurred())
				_, err = runGitCmd(ctx, gitPath, "config", "user.email", "testmail@test.com")
				Expect(err).NotTo(HaveOccurred())

				// Active branch: write a manifests-fake.yaml with content X.
				_, err = runGitCmd(ctx, gitPath, "checkout", "-B", testBranchDevelopment, "origin/"+testBranchDevelopment)
				Expect(err).NotTo(HaveOccurred())
				Expect(os.WriteFile(path.Join(gitPath, "manifests-fake.yaml"), []byte("{\"side\": \"active\"}\n"), 0o644)).To(Succeed())
				_, err = runGitCmd(ctx, gitPath, "add", "manifests-fake.yaml")
				Expect(err).NotTo(HaveOccurred())
				_, err = runGitCmd(ctx, gitPath, "commit", "-m", "active manifest")
				Expect(err).NotTo(HaveOccurred())
				_, err = runGitCmd(ctx, gitPath, "push", "origin", testBranchDevelopment)
				Expect(err).NotTo(HaveOccurred())

				// Proposed branch: write a *different* manifests-fake.yaml (content Y) plus an
				// updated hydrator.metadata so the controller sees this as a real promotion.
				const proposedDrySha = "deadbeefcafefacefeedbabe1234567890abcdef"
				_, err = runGitCmd(ctx, gitPath, "checkout", "-B", testBranchDevelopmentNext, "origin/"+testBranchDevelopmentNext)
				Expect(err).NotTo(HaveOccurred())
				Expect(os.WriteFile(path.Join(gitPath, "manifests-fake.yaml"), []byte("{\"side\": \"proposed\"}\n"), 0o644)).To(Succeed())
				Expect(os.WriteFile(path.Join(gitPath, "hydrator.metadata"),
					fmt.Appendf(nil, "{\"drySha\": %q}", proposedDrySha), 0o644)).To(Succeed())
				_, err = runGitCmd(ctx, gitPath, "add", "manifests-fake.yaml", "hydrator.metadata")
				Expect(err).NotTo(HaveOccurred())
				_, err = runGitCmd(ctx, gitPath, "commit", "-m", "proposed hydrated commit")
				Expect(err).NotTo(HaveOccurred())
				hydratedSha, err := runGitCmd(ctx, gitPath, "rev-parse", "HEAD")
				Expect(err).NotTo(HaveOccurred())
				_, err = runGitCmd(ctx, gitPath, "push", "origin", testBranchDevelopmentNext)
				Expect(err).NotTo(HaveOccurred())
				By("Attaching a hydrator git note to the proposed hydrated commit (ours-merge will leave the tip without a note)")
				Expect(pushGitNote(ctx, gitPath, strings.TrimSpace(hydratedSha), proposedDrySha)).To(Succeed())

				prKey := types.NamespacedName{
					Name: scmTarget.prName(gitRepo, changeTransferPolicy.Spec.ProposedBranch,
						changeTransferPolicy.Spec.ActiveBranch,
					),
					Namespace: "default",
				}

				By("Creating the CTP so its very first reconcile sees the pre-existing conflict")
				Expect(k8sClient.Create(ctx, changeTransferPolicy)).To(Succeed())

				var prUID types.UID
				Eventually(func(g Gomega) {
					var pr promoterv1alpha1.PullRequest
					g.Expect(k8sClient.Get(ctx, prKey, &pr)).To(Succeed())
					g.Expect(pr.UID).NotTo(BeEmpty())
					prUID = pr.UID
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Waiting for the conflict-resolved PR to merge into active")
				Eventually(func(g Gomega) {
					err := k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)
					g.Expect(err).To(Succeed())
					g.Expect(changeTransferPolicy.Status.Active.Dry.Sha).To(Equal(proposedDrySha),
						"active branch should be promoted to the proposed dry SHA after auto-resolved conflict")
					g.Expect(changeTransferPolicy.Status.Proposed.Note).NotTo(BeNil(),
						"Proposed.Note must be populated after ours-merge adopts the hydrator note from the first-parent hydrated commit")
					g.Expect(changeTransferPolicy.Status.Proposed.Note.DrySha).To(Equal(proposedDrySha),
						"Proposed.Note.DrySha must match hydrator.metadata even when the proposed branch tip is an ours-merge commit with no note of its own")
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Asserting the SCM was never asked to merge with a stale mergeSha")
				Expect(fake.MergeShaMismatchCount(prUID)).To(BeNumerically("==", 0),
					"PR.Spec.MergeSha must not lag origin/<proposedBranch> after gitMergeStrategyOurs "+
						"rewrites the proposed branch tip; otherwise the PullRequest controller asks "+
						"the SCM to merge a sha origin no longer has on the source branch")
			})
		})

		// Reproduction of hydrator + pre-created -next (e.g. SCM branch protection creating
		// the proposed ref from the default branch) leaving active and proposed with no
		// merge-base. Argo CD CheckoutOrOrphan initializes the missing sync/active branch as
		// an empty orphan, then CheckoutOrNew checks out the already-existing proposed
		// branch instead of branching it from active. git merge-tree then fails with
		// "fatal: refusing to merge unrelated histories".
		Context("When active and proposed branches have unrelated histories", func() {
			var name string
			var gitRepo *promoterv1alpha1.GitRepository
			var changeTransferPolicy *promoterv1alpha1.ChangeTransferPolicy
			var typeNamespacedName types.NamespacedName
			var scmSecret *v1.Secret
			var scmProvider *promoterv1alpha1.ScmProvider

			BeforeEach(func() {
				name, scmSecret, scmProvider, gitRepo, _, changeTransferPolicy = changeTransferPolicyResources(ctx, "ctp-unrelated-histories", "default")

				typeNamespacedName = types.NamespacedName{
					Name:      name,
					Namespace: "default",
				}

				changeTransferPolicy.Spec.ProposedBranch = testBranchDevelopmentNext
				changeTransferPolicy.Spec.ActiveBranch = testBranchDevelopment
				changeTransferPolicy.Spec.AutoMerge = new(true)

				Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
				Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
				Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
			})

			AfterEach(func() {
				By("Cleaning up resources")
				_ = k8sClient.Delete(ctx, changeTransferPolicy)
			})

			It("establishes a merge-base and promotes onto the orphaned active branch", func() {
				gitPath, err := os.MkdirTemp("", "*")
				Expect(err).NotTo(HaveOccurred())
				defer func() { _ = os.RemoveAll(gitPath) }()

				_, err = runGitCmd(ctx, gitPath, "clone", testGitRepoCloneURL(gitRepo), ".")
				Expect(err).NotTo(HaveOccurred())
				_, err = runGitCmd(ctx, gitPath, "config", "user.name", "testuser")
				Expect(err).NotTo(HaveOccurred())
				_, err = runGitCmd(ctx, gitPath, "config", "user.email", "testmail@test.com")
				Expect(err).NotTo(HaveOccurred())

				By("Initializing the active branch as an empty hydrator orphan, independent of the default branch")
				_, err = runGitCmd(ctx, gitPath, "checkout", "--orphan", testBranchDevelopment)
				Expect(err).NotTo(HaveOccurred())
				_, err = runGitCmd(ctx, gitPath, "rm", "-rf", "--ignore-unmatch", ".")
				Expect(err).NotTo(HaveOccurred())
				_, err = runGitCmd(ctx, gitPath, "commit", "--allow-empty", "-m", "Initial commit for "+testBranchDevelopment)
				Expect(err).NotTo(HaveOccurred())
				_, err = runGitCmd(ctx, gitPath, "push", "--force", "origin", testBranchDevelopment)
				Expect(err).NotTo(HaveOccurred())

				By("Creating the proposed branch from the default branch (as branch-protection bootstrap does) and hydrating onto it")
				defaultBranch, err := runGitCmd(ctx, gitPath, "rev-parse", "--abbrev-ref", "origin/HEAD")
				Expect(err).NotTo(HaveOccurred())
				defaultBranch, _ = strings.CutPrefix(strings.TrimSpace(defaultBranch), "origin/")
				_, err = runGitCmd(ctx, gitPath, "checkout", "-B", testBranchDevelopmentNext, "origin/"+defaultBranch)
				Expect(err).NotTo(HaveOccurred())
				const proposedDrySha = "aabbccddeeff00112233445566778899aabbccdd"
				Expect(os.WriteFile(path.Join(gitPath, "README.md"), []byte("from default branch\n"), 0o644)).To(Succeed())
				Expect(os.WriteFile(path.Join(gitPath, "manifests-fake.yaml"), []byte("{\"side\": \"proposed\"}\n"), 0o644)).To(Succeed())
				Expect(os.WriteFile(path.Join(gitPath, "hydrator.metadata"),
					fmt.Appendf(nil, "{\"drySha\": %q}", proposedDrySha), 0o644)).To(Succeed())
				_, err = runGitCmd(ctx, gitPath, "add", "README.md", "manifests-fake.yaml", "hydrator.metadata")
				Expect(err).NotTo(HaveOccurred())
				_, err = runGitCmd(ctx, gitPath, "commit", "-m", "proposed hydrated commit")
				Expect(err).NotTo(HaveOccurred())
				hydratedSha, err := runGitCmd(ctx, gitPath, "rev-parse", "HEAD")
				Expect(err).NotTo(HaveOccurred())
				_, err = runGitCmd(ctx, gitPath, "push", "--force", "origin", testBranchDevelopmentNext)
				Expect(err).NotTo(HaveOccurred())
				Expect(pushGitNote(ctx, gitPath, strings.TrimSpace(hydratedSha), proposedDrySha)).To(Succeed())

				By("Confirming git merge-tree refuses the two branches the same way as production")
				_, err = runGitCmd(ctx, gitPath, "fetch", "origin")
				Expect(err).NotTo(HaveOccurred())
				_, err = runGitCmd(ctx, gitPath, "merge-tree", "--write-tree", "origin/"+testBranchDevelopment, "origin/"+testBranchDevelopmentNext)
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring("unrelated histories"))

				By("Creating the CTP so its first reconcile sees the unrelated histories")
				Expect(k8sClient.Create(ctx, changeTransferPolicy)).To(Succeed())

				By("Waiting for Promoter to join the histories and promote onto active")
				Eventually(func(g Gomega) {
					err := k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)
					g.Expect(err).To(Succeed())
					ready := meta.FindStatusCondition(changeTransferPolicy.Status.Conditions, string(promoterConditions.Ready))
					g.Expect(ready).NotTo(BeNil())
					g.Expect(ready.Status).To(Equal(metav1.ConditionTrue), ready.Message)
					g.Expect(changeTransferPolicy.Status.Active.Dry.Sha).To(Equal(proposedDrySha),
						"active branch should be promoted to the proposed dry SHA after unrelated histories are joined")
				}, constants.EventuallyTimeout).Should(Succeed())

				_, err = runGitCmd(ctx, gitPath, "fetch", "origin")
				Expect(err).NotTo(HaveOccurred())
				mergeBase, err := runGitCmd(ctx, gitPath, "merge-base", "origin/"+testBranchDevelopment, "origin/"+testBranchDevelopmentNext)
				Expect(err).NotTo(HaveOccurred())
				Expect(strings.TrimSpace(mergeBase)).NotTo(BeEmpty())

				By("Hydrating and promoting a subsequent change over the repaired history")
				secondDrySha, err := makeDryCommit(ctx, gitPath, "second dry commit")
				Expect(err).NotTo(HaveOccurred())
				beforeSha, _, err := pushHydratedBranch(ctx, gitPath, testBranchDevelopmentNext, secondDrySha, "second hydrated commit")
				Expect(err).NotTo(HaveOccurred())
				sendWebhookForPush(ctx, beforeSha, testBranchDevelopmentNext)

				Eventually(func(g Gomega) {
					err := k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)
					g.Expect(err).To(Succeed())
					ready := meta.FindStatusCondition(changeTransferPolicy.Status.Conditions, string(promoterConditions.Ready))
					g.Expect(ready).NotTo(BeNil())
					g.Expect(ready.Status).To(Equal(metav1.ConditionTrue), ready.Message)
					g.Expect(changeTransferPolicy.Status.Active.Dry.Sha).To(Equal(secondDrySha),
						"the next ordinary promotion should succeed after the unrelated histories are repaired")
				}, constants.EventuallyTimeout).Should(Succeed())
			})
		})

		// Issue #2371: on GitHub, a repository forked from a parent with the same owner and the same environment branch
		// names. GitHub resolves an "owner:branch" head filter to the parent's branch, so when FindOpen used that filter
		// the promoter never found the pull request it opened on the fork. It treated the pull request as externally
		// merged or closed, closed it, and the ChangeTransferPolicy opened another one, until GitHub refused more than 100
		// pull requests for the head SHA.
		Context("When the repository is a GitHub fork owned by its parent's owner", func() {
			var (
				scmSecret            *v1.Secret
				scmProvider          *promoterv1alpha1.ScmProvider
				gitRepo              *promoterv1alpha1.GitRepository
				changeTransferPolicy *promoterv1alpha1.ChangeTransferPolicy
				fork                 testRepo
			)

			BeforeEach(func() {
				if scmTarget.provider != scmserver.GitHub {
					Skip("needs the GitHub scmserver, the only provider that models fork networks")
				}

				name := "gh-fork-" + utils.KubeSafeUniqueName(randomString(15))
				parent := scmTarget.newRepo(ctx, name)
				By("giving the parent the environment branches the fork will also use")
				setupInitialTestGitRepoOnServer(ctx, &promoterv1alpha1.GitRepository{
					Spec: scmTarget.gitRepositorySpec(parent, promoterv1alpha1.ScmProviderObjectReference{}),
				})
				fork = scmTarget.newFork(ctx, parent)

				scmSecret = &v1.Secret{Name: name, Namespace: "default", Data: scmTarget.secretData(fork)}
				scmProvider = &promoterv1alpha1.ScmProvider{
					Name:      name,
					Namespace: "default",
					Spec:      scmTarget.scmProviderSpec(fork, name),
				}
				gitRepo = &promoterv1alpha1.GitRepository{
					Name:      name,
					Namespace: "default",
					Spec: scmTarget.gitRepositorySpec(fork, promoterv1alpha1.ScmProviderObjectReference{
						Kind: promoterv1alpha1.ScmProviderKind,
						Name: name,
					}),
				}
				changeTransferPolicy = &promoterv1alpha1.ChangeTransferPolicy{
					Name:      name,
					Namespace: "default",
					Spec: promoterv1alpha1.ChangeTransferPolicySpec{
						RepositoryReference: promoterv1alpha1.ObjectReference{Name: name},
						ProposedBranch:      testBranchDevelopmentNext,
						ActiveBranch:        testBranchDevelopment,
						AutoMerge:           new(false),
					},
				}

				Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
				Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
				Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
				Expect(k8sClient.Create(ctx, changeTransferPolicy)).To(Succeed())
			})

			AfterEach(func() {
				if scmTarget.provider != scmserver.GitHub {
					return
				}
				Expect(k8sClient.Delete(ctx, changeTransferPolicy)).To(Succeed())
				Expect(k8sClient.Delete(ctx, gitRepo)).To(Succeed())
				Expect(k8sClient.Delete(ctx, scmProvider)).To(Succeed())
				Expect(k8sClient.Delete(ctx, scmSecret)).To(Succeed())
			})

			It("keeps the pull request it opened instead of closing and recreating it", func() {
				// Any FindOpen after the create starts the loop. Nothing in this spec changes the PullRequest after it is
				// opened, so make the periodic resync (5m by default) come around within the Consistently window.
				setPullRequestRequeueDuration(ctx, time.Second)
				gitPath := GinkgoT().TempDir()
				By("hydrating a change on the fork")
				_, _ = makeChangeAndHydrateRepo(gitPath, gitRepo, "", "")

				prKey := types.NamespacedName{
					Name:      scmTarget.prName(gitRepo, testBranchDevelopmentNext, testBranchDevelopment),
					Namespace: "default",
				}
				By("waiting for the promoter to open a pull request on the fork")
				var firstID string
				Eventually(func(g Gomega) {
					var pr promoterv1alpha1.PullRequest
					g.Expect(k8sClient.Get(ctx, prKey, &pr)).To(Succeed())
					g.Expect(pr.Status.State).To(Equal(promoterv1alpha1.PullRequestOpen))
					g.Expect(pr.Status.ID).NotTo(BeEmpty())
					firstID = pr.Status.ID
				}, constants.EventuallyTimeout).Should(Succeed())

				By("checking that the promoter keeps that pull request open and opens no other")
				Consistently(func(g Gomega) {
					prs, err := scmTarget.admin.PullRequests(ctx, fork.ID, "")
					g.Expect(err).NotTo(HaveOccurred())
					g.Expect(prs).To(HaveLen(1), "the promoter closed its pull request and opened another")
					g.Expect(prs[0].State).To(Equal("open"))

					var pr promoterv1alpha1.PullRequest
					g.Expect(k8sClient.Get(ctx, prKey, &pr)).To(Succeed())
					g.Expect(pr.Status.ID).To(Equal(firstID))
				}, 15*time.Second, 250*time.Millisecond).Should(Succeed())
			})
		})
	})
})

var _ = Describe("TemplatePullRequest", func() {
	Context("PR template with ChangeTransferPolicy and optional PromotionStrategy", func() {
		It("renders description with only CTP when PromotionStrategy is absent", func() {
			ctp := &promoterv1alpha1.ChangeTransferPolicy{
				Spec: promoterv1alpha1.ChangeTransferPolicySpec{
					ActiveBranch:   testBranchDevelopment,
					ProposedBranch: testBranchDevelopmentNext,
				},
				Status: promoterv1alpha1.ChangeTransferPolicyStatus{
					Proposed: promoterv1alpha1.CommitBranchState{
						Dry: promoterv1alpha1.CommitShaState{Sha: "abc1234"},
					},
				},
			}
			template := promoterv1alpha1.PullRequestTemplate{
				Title:       "Promote {{ trunc 7 .ChangeTransferPolicy.Status.Proposed.Dry.Sha }} to `{{ .ChangeTransferPolicy.Spec.ActiveBranch }}`",
				Description: "Promote to {{ .ChangeTransferPolicy.Spec.ActiveBranch }}{{ if .PromotionStrategy }} Strategy: {{ .PromotionStrategy.Name }}{{ end }}",
			}
			data := map[string]any{"ChangeTransferPolicy": ctp}
			title, description, err := TemplatePullRequest(template, data)
			Expect(err).NotTo(HaveOccurred())
			Expect(title).To(Equal("Promote abc1234 to `" + testBranchDevelopment + "`"))
			Expect(description).To(Equal("Promote to " + testBranchDevelopment))
			Expect(description).NotTo(ContainSubstring("Strategy:"))
		})

		It("renders description with CTP and PromotionStrategy when PromotionStrategy is present", func() {
			ctp := &promoterv1alpha1.ChangeTransferPolicy{
				Spec: promoterv1alpha1.ChangeTransferPolicySpec{
					ActiveBranch:   testBranchDevelopment,
					ProposedBranch: testBranchDevelopmentNext,
				},
				Status: promoterv1alpha1.ChangeTransferPolicyStatus{
					Proposed: promoterv1alpha1.CommitBranchState{
						Dry: promoterv1alpha1.CommitShaState{Sha: "def5678"},
					},
				},
			}
			psName := "my-promotion-strategy"
			ps := &promoterv1alpha1.PromotionStrategy{
				Name: psName, Namespace: "default",
				Spec: promoterv1alpha1.PromotionStrategySpec{
					RepositoryReference: promoterv1alpha1.ObjectReference{Name: "test-repo"},
					Environments:        []promoterv1alpha1.Environment{{Branch: testBranchDevelopment}},
				},
			}
			template := promoterv1alpha1.PullRequestTemplate{
				Title:       "Promote {{ trunc 7 .ChangeTransferPolicy.Status.Proposed.Dry.Sha }} to `{{ .ChangeTransferPolicy.Spec.ActiveBranch }}`",
				Description: "Promote to {{ .ChangeTransferPolicy.Spec.ActiveBranch }}{{ if .PromotionStrategy }} Strategy: {{ .PromotionStrategy.Name }}{{ end }}",
			}
			data := map[string]any{
				"ChangeTransferPolicy": ctp,
				"PromotionStrategy":    ps,
			}
			title, description, err := TemplatePullRequest(template, data)
			Expect(err).NotTo(HaveOccurred())
			Expect(title).To(Equal("Promote def5678 to `" + testBranchDevelopment + "`"))
			Expect(description).To(ContainSubstring("Strategy: " + psName))
			Expect(description).To(ContainSubstring("Promote to " + testBranchDevelopment))
		})
	})

	Context("shipped default PR description template", func() {
		const (
			activeDrySha   = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
			proposedDrySha = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
			baseRefSha     = "cccccccccccccccccccccccccccccccccccccccc"
			headRefSha     = "dddddddddddddddddddddddddddddddddddddddd"
			gitopsRepoURL  = "https://github.com/example/gitops/"
			codeRepoURL    = "https://github.com/example/app/"
		)

		makeRevisionReference := func(sha, subject, repoURL string) promoterv1alpha1.RevisionReference {
			return promoterv1alpha1.RevisionReference{
				Commit: &promoterv1alpha1.CommitMetadata{
					Sha:     sha,
					Subject: subject,
					RepoURL: repoURL,
				},
			}
		}

		It("renders the full shipped default template with all sections", func() {
			cc, err := loadShippedControllerConfigurationForTests("shipped-pr-template-test")
			Expect(err).NotTo(HaveOccurred())

			psName := "argocon-demo"
			activeSubject := "fix: a | b"
			proposedSubject := "feat: c | d"
			ctp := &promoterv1alpha1.ChangeTransferPolicy{
				Spec: promoterv1alpha1.ChangeTransferPolicySpec{
					ActivePath:     "apps/demo",
					ActiveBranch:   testBranchDevelopment,
					ProposedBranch: testBranchDevelopmentNext,
				},
				Status: promoterv1alpha1.ChangeTransferPolicyStatus{
					Active: promoterv1alpha1.CommitBranchState{
						Dry: promoterv1alpha1.CommitShaState{
							Sha:     activeDrySha,
							RepoURL: gitopsRepoURL,
							Subject: activeSubject,
							References: []promoterv1alpha1.RevisionReference{
								makeRevisionReference(baseRefSha, "chore(deps): bump foo", codeRepoURL),
							},
						},
					},
					Proposed: promoterv1alpha1.CommitBranchState{
						Dry: promoterv1alpha1.CommitShaState{
							Sha:     proposedDrySha,
							RepoURL: gitopsRepoURL,
							Subject: proposedSubject,
							References: []promoterv1alpha1.RevisionReference{
								makeRevisionReference(headRefSha, "chore(deps): bump bar", codeRepoURL),
							},
						},
					},
				},
			}
			ps := &promoterv1alpha1.PromotionStrategy{
				Name: psName, Namespace: "default",
				Status: promoterv1alpha1.PromotionStrategyStatus{
					Environments: []promoterv1alpha1.EnvironmentStatus{
						{
							Branch: testBranchDevelopment,
							Active: promoterv1alpha1.CommitBranchState{
								Dry: promoterv1alpha1.CommitShaState{Sha: activeDrySha},
							},
							Proposed: promoterv1alpha1.CommitBranchState{
								Dry: promoterv1alpha1.CommitShaState{Sha: proposedDrySha},
							},
							PullRequest: &promoterv1alpha1.PullRequestCommonStatus{
								ID:  "42",
								Url: "https://github.com/example/gitops/pull/42",
							},
						},
						{
							Branch: testBranchStaging,
							Active: promoterv1alpha1.CommitBranchState{
								Dry: promoterv1alpha1.CommitShaState{Sha: activeDrySha},
							},
							Proposed: promoterv1alpha1.CommitBranchState{
								Dry: promoterv1alpha1.CommitShaState{Sha: proposedDrySha},
							},
						},
					},
				},
			}

			title, description, err := TemplatePullRequest(cc.Spec.PullRequest.Template, map[string]any{
				"ChangeTransferPolicy": ctp,
				"PromotionStrategy":    ps,
			})
			Expect(err).NotTo(HaveOccurred())

			Expect(title).To(Equal(fmt.Sprintf("Promote `apps/demo` (bbbbb) to `%s`", testBranchDevelopment)))

			Expect(description).To(ContainSubstring(fmt.Sprintf("This PR promotes changes to **`%s`** (PromotionStrategy `%s`)", testBranchDevelopment, psName)))
			Expect(description).To(ContainSubstring("### Deployment commit"))
			Expect(description).To(ContainSubstring(fmt.Sprintf("[%s](%s/commit/%s)", activeDrySha[:7], strings.TrimSuffix(gitopsRepoURL, "/"), activeDrySha)))
			Expect(description).To(ContainSubstring(fmt.Sprintf("[%s](%s/commit/%s)", proposedDrySha[:7], strings.TrimSuffix(gitopsRepoURL, "/"), proposedDrySha)))
			Expect(description).To(ContainSubstring(`fix: a \| b`))
			Expect(description).To(ContainSubstring(`feat: c \| d`))
			Expect(description).NotTo(ContainSubstring("fix: a | b"))
			Expect(description).NotTo(ContainSubstring("feat: c | d"))

			Expect(description).To(ContainSubstring("### Code reference"))
			Expect(description).To(ContainSubstring(fmt.Sprintf("[%s](%s/commit/%s)", baseRefSha[:7], strings.TrimSuffix(codeRepoURL, "/"), baseRefSha)))
			Expect(description).To(ContainSubstring(fmt.Sprintf("[%s](%s/commit/%s)", headRefSha[:7], strings.TrimSuffix(codeRepoURL, "/"), headRefSha)))
			Expect(description).To(ContainSubstring("chore(deps): bump foo"))
			Expect(description).To(ContainSubstring("chore(deps): bump bar"))
			Expect(description).To(ContainSubstring(fmt.Sprintf("[%s...%s](%s/compare/%s...%s)",
				baseRefSha[:7], headRefSha[:7], strings.TrimSuffix(codeRepoURL, "/"), baseRefSha, headRefSha)))

			Expect(description).To(ContainSubstring("### Promotion pipeline"))
			Expect(description).To(ContainSubstring(fmt.Sprintf("`%s` **(this PR)**", testBranchDevelopment)))
			Expect(description).To(ContainSubstring("[#42](https://github.com/example/gitops/pull/42)"))
			Expect(description).To(ContainSubstring(fmt.Sprintf("| `%s` | %s | %s | — |", testBranchStaging, activeDrySha[:7], proposedDrySha[:7])))

			commitMessage, err := TemplateCommitMessage(cc.Spec.PullRequest.Template, map[string]any{
				"ChangeTransferPolicy": ctp,
				"PromotionStrategy":    ps,
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(cc.Spec.PullRequest.Template.CommitMessage).NotTo(BeEmpty())
			Expect(strings.SplitN(commitMessage, "\n", 2)[0]).To(Equal(fmt.Sprintf("Promote apps/demo (%s) to %s", proposedDrySha[:5], testBranchDevelopment)))
			Expect(commitMessage).To(ContainSubstring(fmt.Sprintf("This commit promotes changes to %s (PromotionStrategy %s).", testBranchDevelopment, psName)))
			Expect(commitMessage).To(ContainSubstring("Deployment commit"))
			Expect(commitMessage).To(ContainSubstring("Active (deployed): " + activeDrySha[:7]))
			Expect(commitMessage).To(ContainSubstring("Proposed: " + proposedDrySha[:7]))
			Expect(commitMessage).NotTo(ContainSubstring(fmt.Sprintf("%s/commit/%s", strings.TrimSuffix(gitopsRepoURL, "/"), activeDrySha)))
			Expect(commitMessage).NotTo(ContainSubstring(fmt.Sprintf("%s/commit/%s", strings.TrimSuffix(gitopsRepoURL, "/"), proposedDrySha)))
			Expect(commitMessage).To(ContainSubstring(activeSubject))
			Expect(commitMessage).To(ContainSubstring(proposedSubject))
			Expect(commitMessage).To(ContainSubstring("Code reference"))
			Expect(commitMessage).To(ContainSubstring(fmt.Sprintf("Active: %s/commit/%s", strings.TrimSuffix(codeRepoURL, "/"), baseRefSha)))
			Expect(commitMessage).To(ContainSubstring(fmt.Sprintf("Proposed: %s/commit/%s", strings.TrimSuffix(codeRepoURL, "/"), headRefSha)))
			Expect(commitMessage).To(ContainSubstring("chore(deps): bump foo"))
			Expect(commitMessage).To(ContainSubstring("chore(deps): bump bar"))
			Expect(commitMessage).NotTo(ContainSubstring(fmt.Sprintf("Active: %s ", baseRefSha[:7])))
			Expect(commitMessage).NotTo(ContainSubstring(fmt.Sprintf("Proposed: %s ", headRefSha[:7])))
			Expect(commitMessage).To(ContainSubstring(fmt.Sprintf("%s/compare/%s...%s", strings.TrimSuffix(codeRepoURL, "/"), baseRefSha, headRefSha)))
			Expect(commitMessage).NotTo(ContainSubstring("**"))
			Expect(commitMessage).NotTo(ContainSubstring("]("))
			Expect(commitMessage).NotTo(ContainSubstring("###"))
			Expect(commitMessage).NotTo(ContainSubstring("Promotion pipeline"))
			Expect(commitMessage).NotTo(ContainSubstring(testBranchStaging))
			Expect(commitMessage).NotTo(ContainSubstring("https://github.com/example/gitops/pull/42"))
		})

		It("omits optional sections when PromotionStrategy and code references are absent", func() {
			cc, err := loadShippedControllerConfigurationForTests("shipped-pr-template-minimal-test")
			Expect(err).NotTo(HaveOccurred())

			ctp := &promoterv1alpha1.ChangeTransferPolicy{
				Spec: promoterv1alpha1.ChangeTransferPolicySpec{
					ActiveBranch:   testBranchDevelopment,
					ProposedBranch: testBranchDevelopmentNext,
				},
				Status: promoterv1alpha1.ChangeTransferPolicyStatus{
					Active: promoterv1alpha1.CommitBranchState{
						Dry: promoterv1alpha1.CommitShaState{
							Sha:     activeDrySha,
							Subject: "currently deployed",
						},
					},
					Proposed: promoterv1alpha1.CommitBranchState{
						Dry: promoterv1alpha1.CommitShaState{
							Sha:     proposedDrySha,
							Subject: "proposed update",
						},
					},
				},
			}

			title, description, err := TemplatePullRequest(cc.Spec.PullRequest.Template, map[string]any{
				"ChangeTransferPolicy": ctp,
			})
			Expect(err).NotTo(HaveOccurred())

			Expect(title).To(Equal(fmt.Sprintf("Promote (bbbbb) to `%s`", testBranchDevelopment)))
			Expect(description).To(ContainSubstring(fmt.Sprintf("This PR promotes changes to **`%s`**.", testBranchDevelopment)))
			Expect(description).NotTo(ContainSubstring("PromotionStrategy"))
			Expect(description).To(ContainSubstring("### Deployment commit"))
			Expect(description).To(ContainSubstring("| currently deployed | proposed update |"))
			Expect(description).NotTo(ContainSubstring("### Code reference"))
			Expect(description).NotTo(ContainSubstring("### Promotion pipeline"))

			commitMessage, err := TemplateCommitMessage(cc.Spec.PullRequest.Template, map[string]any{
				"ChangeTransferPolicy": ctp,
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(strings.SplitN(commitMessage, "\n", 2)[0]).To(Equal(fmt.Sprintf("Promote (%s) to %s", proposedDrySha[:5], testBranchDevelopment)))
			Expect(commitMessage).To(ContainSubstring(fmt.Sprintf("This commit promotes changes to %s.", testBranchDevelopment)))
			Expect(commitMessage).To(ContainSubstring("Deployment commit"))
			Expect(commitMessage).To(ContainSubstring("Active (deployed): " + activeDrySha[:7]))
			Expect(commitMessage).To(ContainSubstring("Proposed: " + proposedDrySha[:7]))
			Expect(commitMessage).To(ContainSubstring("currently deployed"))
			Expect(commitMessage).To(ContainSubstring("proposed update"))
			Expect(commitMessage).NotTo(ContainSubstring("Code reference"))
			Expect(commitMessage).NotTo(ContainSubstring("Promotion pipeline"))
			Expect(commitMessage).NotTo(ContainSubstring("PromotionStrategy"))
			Expect(commitMessage).NotTo(ContainSubstring("**"))
			Expect(commitMessage).NotTo(ContainSubstring("|"))
		})
	})
})

var _ = Describe("TemplateCommitMessage", func() {
	Context("Commit message template with ChangeTransferPolicy and optional PromotionStrategy", func() {
		ctp := &promoterv1alpha1.ChangeTransferPolicy{
			Spec: promoterv1alpha1.ChangeTransferPolicySpec{
				ActiveBranch:   testBranchDevelopment,
				ProposedBranch: testBranchDevelopmentNext,
			},
			Status: promoterv1alpha1.ChangeTransferPolicyStatus{
				Proposed: promoterv1alpha1.CommitBranchState{
					Dry: promoterv1alpha1.CommitShaState{
						Sha:     "abc1234def",
						Subject: "feat: add new feature",
					},
				},
			},
		}

		It("returns an empty string when no commit message template is configured", func() {
			template := promoterv1alpha1.PullRequestTemplate{
				Title:       "some title",
				Description: "some description",
			}
			commitMessage, err := TemplateCommitMessage(template, map[string]any{"ChangeTransferPolicy": ctp})
			Expect(err).NotTo(HaveOccurred())
			Expect(commitMessage).To(BeEmpty())
		})

		It("renders the commit message with only CTP when PromotionStrategy is absent", func() {
			template := promoterv1alpha1.PullRequestTemplate{
				Title:         "some title",
				Description:   "some description",
				CommitMessage: "{{ .ChangeTransferPolicy.Status.Proposed.Dry.Subject }} (dry: {{ trunc 7 .ChangeTransferPolicy.Status.Proposed.Dry.Sha }}){{ if .PromotionStrategy }} Strategy: {{ .PromotionStrategy.Name }}{{ end }}",
			}
			commitMessage, err := TemplateCommitMessage(template, map[string]any{"ChangeTransferPolicy": ctp})
			Expect(err).NotTo(HaveOccurred())
			Expect(commitMessage).To(Equal("feat: add new feature (dry: abc1234)"))
		})

		It("renders the commit message with CTP and PromotionStrategy when PromotionStrategy is present", func() {
			psName := "my-promotion-strategy"
			ps := &promoterv1alpha1.PromotionStrategy{
				Name: psName, Namespace: "default",
				Spec: promoterv1alpha1.PromotionStrategySpec{
					RepositoryReference: promoterv1alpha1.ObjectReference{Name: "test-repo"},
					Environments:        []promoterv1alpha1.Environment{{Branch: testBranchDevelopment}},
				},
			}
			template := promoterv1alpha1.PullRequestTemplate{
				Title:         "some title",
				Description:   "some description",
				CommitMessage: "{{ .ChangeTransferPolicy.Status.Proposed.Dry.Subject }}{{ if .PromotionStrategy }} Strategy: {{ .PromotionStrategy.Name }}{{ end }}",
			}
			commitMessage, err := TemplateCommitMessage(template, map[string]any{
				"ChangeTransferPolicy": ctp,
				"PromotionStrategy":    ps,
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(commitMessage).To(Equal("feat: add new feature Strategy: " + psName))
		})

		It("returns an error when the commit message template is invalid", func() {
			template := promoterv1alpha1.PullRequestTemplate{
				Title:         "some title",
				Description:   "some description",
				CommitMessage: "{{ .Invalid",
			}
			_, err := TemplateCommitMessage(template, map[string]any{"ChangeTransferPolicy": ctp})
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("failed to render pull request commit message template"))
		})
	})
})

var _ = Describe("assembleCommitMessageWithTrailers", func() {
	It("keeps the trailer block as the final paragraph after a non-empty base", func() {
		base := "promote: feat\n\n"
		commitTrailers := trailers{
			constants.TrailerPullRequestID:  "42",
			constants.TrailerShaDryProposed: "abc",
		}
		trimmed := strings.TrimRight(base, "\n")
		got := assembleCommitMessageWithTrailers(trimmed, commitTrailers)
		Expect(got).To(HavePrefix("promote: feat\n\n"))
		Expect(got).To(ContainSubstring(constants.TrailerPullRequestID + ": 42"))
		Expect(got).To(ContainSubstring(constants.TrailerShaDryProposed + ": abc"))
		Expect(got).NotTo(ContainSubstring("some title"))
		Expect(got).NotTo(ContainSubstring("some description"))
		Expect(strings.HasSuffix(strings.TrimRight(got, "\n"), constants.TrailerShaDryProposed+": abc")).To(BeTrue())
	})

	It("adds a minimal subject when the base is empty so the trailers stay parseable", func() {
		commitTrailers := trailers{
			constants.TrailerPullRequestID:           "7",
			constants.TrailerPullRequestTargetBranch: testBranchDevelopment,
			constants.TrailerShaDryProposed:          "abc",
		}
		got := assembleCommitMessageWithTrailers("", commitTrailers)
		Expect(got).To(Equal("Promote to `" + testBranchDevelopment + "`\n\n" + commitTrailers.String()))

		parsed, err := git.ParseTrailersFromMessage(context.Background(), got)
		Expect(err).NotTo(HaveOccurred())
		Expect(parsed).To(HaveKeyWithValue(constants.TrailerPullRequestID, []string{"7"}))
		Expect(parsed).To(HaveKeyWithValue(constants.TrailerPullRequestTargetBranch, []string{testBranchDevelopment}))
		Expect(parsed).To(HaveKeyWithValue(constants.TrailerShaDryProposed, []string{"abc"}))
	})

	It("uses a generic subject when the base is empty and no target branch trailer is set", func() {
		commitTrailers := trailers{constants.TrailerPullRequestID: "7"}
		got := assembleCommitMessageWithTrailers("", commitTrailers)
		Expect(got).To(Equal("Promote\n\n" + commitTrailers.String()))

		parsed, err := git.ParseTrailersFromMessage(context.Background(), got)
		Expect(err).NotTo(HaveOccurred())
		Expect(parsed).To(HaveKeyWithValue(constants.TrailerPullRequestID, []string{"7"}))
	})

	It("keeps trailers parseable after a non-empty base", func() {
		commitTrailers := trailers{constants.TrailerPullRequestID: "42"}
		got := assembleCommitMessageWithTrailers("promote: feat\n\nsome body", commitTrailers)
		parsed, err := git.ParseTrailersFromMessage(context.Background(), got)
		Expect(err).NotTo(HaveOccurred())
		Expect(parsed).To(HaveKeyWithValue(constants.TrailerPullRequestID, []string{"42"}))
	})

	It("returns an empty string when both the base and trailers are empty", func() {
		Expect(assembleCommitMessageWithTrailers("", trailers{})).To(BeEmpty())
	})
})

var _ = Describe("pullRequestUpdateEnqueuesChangeTransferPolicyPredicate", func() {
	pred := pullRequestUpdateEnqueuesChangeTransferPolicyPredicate()

	It("ignores status-only URL updates", func() {
		oldPR := &promoterv1alpha1.PullRequest{
			Generation: 1,
			Status:     promoterv1alpha1.PullRequestStatus{State: promoterv1alpha1.PullRequestOpen, ID: "1"},
		}
		newPR := oldPR.DeepCopy()
		newPR.Status.Url = "https://example/pr/1"
		Expect(pred.Update(event.UpdateEvent{ObjectOld: oldPR, ObjectNew: newPR})).To(BeFalse())
	})

	It("enqueues on spec generation change", func() {
		oldPR := &promoterv1alpha1.PullRequest{Generation: 1}
		newPR := oldPR.DeepCopy()
		newPR.Generation = 2
		Expect(pred.Update(event.UpdateEvent{ObjectOld: oldPR, ObjectNew: newPR})).To(BeTrue())
	})

	It("enqueues when the PR ID is first set", func() {
		oldPR := &promoterv1alpha1.PullRequest{
			Generation: 1,
			Status:     promoterv1alpha1.PullRequestStatus{State: promoterv1alpha1.PullRequestOpen},
		}
		newPR := oldPR.DeepCopy()
		newPR.Status.ID = "42"
		Expect(pred.Update(event.UpdateEvent{ObjectOld: oldPR, ObjectNew: newPR})).To(BeTrue())
	})

	It("enqueues on terminal state change", func() {
		oldPR := &promoterv1alpha1.PullRequest{
			Generation: 1,
			Status:     promoterv1alpha1.PullRequestStatus{State: promoterv1alpha1.PullRequestOpen, ID: "1"},
		}
		newPR := oldPR.DeepCopy()
		newPR.Status.State = promoterv1alpha1.PullRequestMerged
		Expect(pred.Update(event.UpdateEvent{ObjectOld: oldPR, ObjectNew: newPR})).To(BeTrue())
	})

	It("enqueues when merged-or-closed status is set", func() {
		oldPR := &promoterv1alpha1.PullRequest{
			Generation: 1,
			Status:     promoterv1alpha1.PullRequestStatus{State: promoterv1alpha1.PullRequestOpen, ID: "1"},
		}
		newPR := oldPR.DeepCopy()
		newPR.Status.State = promoterv1alpha1.PullRequestMergedOrClosed
		Expect(pred.Update(event.UpdateEvent{ObjectOld: oldPR, ObjectNew: newPR})).To(BeTrue())
	})

	It("enqueues when the merge commit SHA is recorded on a merged PR", func() {
		// SCMs that do not return the merge commit SHA from a merge leave it empty until the PullRequest
		// controller reads it back after the delete. status.state stays merged across that update.
		oldPR := &promoterv1alpha1.PullRequest{
			Generation: 2,
			Finalizers: []string{promoterv1alpha1.ChangeTransferPolicyPullRequestFinalizer},
			Status:     promoterv1alpha1.PullRequestStatus{State: promoterv1alpha1.PullRequestMerged, ID: "1"},
		}
		newPR := oldPR.DeepCopy()
		newPR.Status.MergedTargetSha = "0123456789abcdef0123456789abcdef01234567"
		Expect(pred.Update(event.UpdateEvent{ObjectOld: oldPR, ObjectNew: newPR})).To(BeTrue())
	})

	It("enqueues when the CTP finalizer is removed even if another finalizer is added", func() {
		oldPR := &promoterv1alpha1.PullRequest{
			Generation: 1,
			Finalizers: []string{promoterv1alpha1.ChangeTransferPolicyPullRequestFinalizer},
		}
		newPR := oldPR.DeepCopy()
		newPR.Finalizers = []string{promoterv1alpha1.PullRequestFinalizer}
		Expect(pred.Update(event.UpdateEvent{ObjectOld: oldPR, ObjectNew: newPR})).To(BeTrue())
	})

	readyPR := func(status metav1.ConditionStatus, reason string) *promoterv1alpha1.PullRequest {
		return &promoterv1alpha1.PullRequest{
			Generation: 1,
			Status: promoterv1alpha1.PullRequestStatus{
				State: promoterv1alpha1.PullRequestOpen,
				ID:    "1",
				Conditions: []metav1.Condition{
					{Type: string(promoterConditions.Ready), Status: status, Reason: reason, ObservedGeneration: 1},
				},
			},
		}
	}

	It("enqueues when the Ready condition recovers", func() {
		oldPR := readyPR(metav1.ConditionFalse, string(promoterConditions.ReconciliationError))
		newPR := readyPR(metav1.ConditionTrue, string(promoterConditions.ReconciliationSuccess))
		Expect(pred.Update(event.UpdateEvent{ObjectOld: oldPR, ObjectNew: newPR})).To(BeTrue())
	})

	It("enqueues when the Ready condition fails", func() {
		oldPR := readyPR(metav1.ConditionTrue, string(promoterConditions.ReconciliationSuccess))
		newPR := readyPR(metav1.ConditionFalse, string(promoterConditions.ReconciliationError))
		Expect(pred.Update(event.UpdateEvent{ObjectOld: oldPR, ObjectNew: newPR})).To(BeTrue())
	})

	It("enqueues when the Ready condition first appears", func() {
		oldPR := readyPR(metav1.ConditionTrue, string(promoterConditions.ReconciliationSuccess))
		oldPR.Status.Conditions = nil
		newPR := readyPR(metav1.ConditionTrue, string(promoterConditions.ReconciliationSuccess))
		Expect(pred.Update(event.UpdateEvent{ObjectOld: oldPR, ObjectNew: newPR})).To(BeTrue())
	})

	It("ignores Ready reason and message churn when the status is unchanged", func() {
		oldPR := readyPR(metav1.ConditionFalse, string(promoterConditions.ReconciliationError))
		oldPR.Status.Conditions[0].Message = "first failure"
		newPR := oldPR.DeepCopy()
		newPR.Status.Conditions[0].Message = "second failure"
		newPR.Status.Conditions[0].LastTransitionTime = metav1.Now()
		Expect(pred.Update(event.UpdateEvent{ObjectOld: oldPR, ObjectNew: newPR})).To(BeFalse())
	})

	It("enqueues when the Ready condition catches up to the current generation", func() {
		oldPR := readyPR(metav1.ConditionTrue, string(promoterConditions.ReconciliationSuccess))
		oldPR.Generation = 2
		newPR := oldPR.DeepCopy()
		newPR.Status.Conditions[0].ObservedGeneration = 2
		Expect(pred.Update(event.UpdateEvent{ObjectOld: oldPR, ObjectNew: newPR})).To(BeTrue())
	})

	It("ignores Ready observedGeneration changes while the condition is still behind", func() {
		oldPR := readyPR(metav1.ConditionTrue, string(promoterConditions.ReconciliationSuccess))
		oldPR.Generation = 3
		newPR := oldPR.DeepCopy()
		newPR.Status.Conditions[0].ObservedGeneration = 2
		Expect(pred.Update(event.UpdateEvent{ObjectOld: oldPR, ObjectNew: newPR})).To(BeFalse())
	})

	It("ignores Ready updates when the condition was already current", func() {
		oldPR := readyPR(metav1.ConditionTrue, string(promoterConditions.ReconciliationSuccess))
		newPR := oldPR.DeepCopy()
		newPR.Status.Conditions[0].LastTransitionTime = metav1.Now()
		Expect(pred.Update(event.UpdateEvent{ObjectOld: oldPR, ObjectNew: newPR})).To(BeFalse())
	})

	It("ignores unrelated finalizer changes when the CTP finalizer is unchanged", func() {
		oldPR := &promoterv1alpha1.PullRequest{
			Generation: 1,
			Finalizers: []string{promoterv1alpha1.ChangeTransferPolicyPullRequestFinalizer},
			Status:     promoterv1alpha1.PullRequestStatus{State: promoterv1alpha1.PullRequestOpen, ID: "1"},
		}
		newPR := oldPR.DeepCopy()
		newPR.Finalizers = append(slices.Clone(newPR.Finalizers), promoterv1alpha1.PullRequestFinalizer)
		Expect(pred.Update(event.UpdateEvent{ObjectOld: oldPR, ObjectNew: newPR})).To(BeFalse())
	})
})

var _ = Describe("changeTransferPolicyPredicate", func() {
	p := changeTransferPolicyPredicate()

	policy := func(activeSha string, state promoterv1alpha1.RestoreState) *promoterv1alpha1.ChangeTransferPolicy {
		ctp := &promoterv1alpha1.ChangeTransferPolicy{Generation: 1}
		ctp.Status.Active.Hydrated.Sha = activeSha
		if state != "" {
			ctp.Status.Restore = &promoterv1alpha1.ChangeTransferPolicyRestoreStatus{State: state}
		}
		return ctp
	}

	// The reconcile that first records a restore cannot release its RestoreActiveCommit, and the
	// RestoreActiveCommit's own events can all have arrived before that status write. The write is then
	// the only thing left to start the reconcile that releases it.
	DescribeTable("filters status-only updates to the write that records a restore being held",
		func(oldCTP, newCTP *promoterv1alpha1.ChangeTransferPolicy, want bool) {
			Expect(p.Update(event.UpdateEvent{ObjectOld: oldCTP, ObjectNew: newCTP})).To(Equal(want))
		},
		Entry("active SHA moves while a RestoreActiveCommit is held",
			policy("abc", promoterv1alpha1.RestoreStateRestoring),
			policy("def", promoterv1alpha1.RestoreStateRestoring), true),
		Entry("active SHA moves in the write that starts holding",
			policy("abc", ""),
			policy("def", promoterv1alpha1.RestoreStateRestoring), true),
		Entry("first active SHA while a RestoreActiveCommit is held",
			policy("", promoterv1alpha1.RestoreStateRestoring),
			policy("def", promoterv1alpha1.RestoreStateRestoring), true),
		Entry("active SHA moves with no restore, an ordinary promotion",
			policy("abc", ""),
			policy("def", ""), false),
		Entry("active SHA moves under a rollback that is in force",
			policy("abc", promoterv1alpha1.RestoreStateRestored),
			policy("def", promoterv1alpha1.RestoreStateRestored), false),
		Entry("active SHA moves under a released rollback",
			policy("abc", promoterv1alpha1.RestoreStateReleased),
			policy("def", promoterv1alpha1.RestoreStateReleased), false),
		Entry("holding starts with the active SHA unchanged",
			policy("abc", ""),
			policy("abc", promoterv1alpha1.RestoreStateRestoring), false),
		Entry("the RestoreActiveCommit is released with the active SHA unchanged",
			policy("abc", promoterv1alpha1.RestoreStateRestoring),
			policy("abc", promoterv1alpha1.RestoreStateRestored), false),
		Entry("nothing changes",
			policy("abc", promoterv1alpha1.RestoreStateRestoring),
			policy("abc", promoterv1alpha1.RestoreStateRestoring), false),
	)

	It("still passes spec and annotation changes", func() {
		oldCTP := policy("abc", "")
		specChanged := oldCTP.DeepCopy()
		specChanged.Generation = 2
		Expect(p.Update(event.UpdateEvent{ObjectOld: oldCTP, ObjectNew: specChanged})).To(BeTrue())

		annotated := oldCTP.DeepCopy()
		annotated.Annotations = map[string]string{"example": "1"}
		Expect(p.Update(event.UpdateEvent{ObjectOld: oldCTP, ObjectNew: annotated})).To(BeTrue())
	})

	It("still passes creates and deletes", func() {
		ctp := policy("abc", "")
		Expect(p.Create(event.CreateEvent{Object: ctp})).To(BeTrue())
		Expect(p.Delete(event.DeleteEvent{Object: ctp})).To(BeTrue())
	})
})

var _ = Describe("commitStatusPhaseChangedPredicate", func() {
	p := commitStatusPhaseChangedPredicate()

	commitStatus := func(sha string, phase promoterv1alpha1.CommitStatusPhase, key, description string) *promoterv1alpha1.CommitStatus {
		return &promoterv1alpha1.CommitStatus{
			Labels: map[string]string{promoterv1alpha1.CommitStatusLabel: key},
			Spec: promoterv1alpha1.CommitStatusSpec{
				Sha:         sha,
				Phase:       phase,
				Description: description,
			},
		}
	}

	It("passes creates except those from the informer's initial list", func() {
		cs := commitStatus("abc", promoterv1alpha1.CommitPhaseSuccess, "k", "")
		Expect(p.Create(event.CreateEvent{Object: cs})).To(BeTrue())
		Expect(p.Create(event.CreateEvent{Object: cs, IsInInitialList: true})).To(BeFalse())
	})

	DescribeTable("filters updates to the changes a ChangeTransferPolicy acts on",
		func(oldCS, newCS *promoterv1alpha1.CommitStatus, want bool) {
			Expect(p.Update(event.UpdateEvent{ObjectOld: oldCS, ObjectNew: newCS})).To(Equal(want))
		},
		Entry("pending to success",
			commitStatus("abc", promoterv1alpha1.CommitPhasePending, "k", ""),
			commitStatus("abc", promoterv1alpha1.CommitPhaseSuccess, "k", ""), true),
		Entry("success to failure",
			commitStatus("abc", promoterv1alpha1.CommitPhaseSuccess, "k", ""),
			commitStatus("abc", promoterv1alpha1.CommitPhaseFailure, "k", ""), true),
		Entry("success to pending",
			commitStatus("abc", promoterv1alpha1.CommitPhaseSuccess, "k", ""),
			commitStatus("abc", promoterv1alpha1.CommitPhasePending, "k", ""), true),
		Entry("pending to failure, which does not cross the success boundary",
			commitStatus("abc", promoterv1alpha1.CommitPhasePending, "k", ""),
			commitStatus("abc", promoterv1alpha1.CommitPhaseFailure, "k", ""), false),
		Entry("failure to pending, which does not cross the success boundary",
			commitStatus("abc", promoterv1alpha1.CommitPhaseFailure, "k", ""),
			commitStatus("abc", promoterv1alpha1.CommitPhasePending, "k", ""), false),
		Entry("failure to success",
			commitStatus("abc", promoterv1alpha1.CommitPhaseFailure, "k", ""),
			commitStatus("abc", promoterv1alpha1.CommitPhaseSuccess, "k", ""), true),
		Entry("same phase on a new SHA",
			commitStatus("abc", promoterv1alpha1.CommitPhaseSuccess, "k", ""),
			commitStatus("def", promoterv1alpha1.CommitPhaseSuccess, "k", ""), true),
		Entry("commit-status key label change",
			commitStatus("abc", promoterv1alpha1.CommitPhaseSuccess, "k", ""),
			commitStatus("abc", promoterv1alpha1.CommitPhaseSuccess, "other", ""), true),
		Entry("description-only change",
			commitStatus("abc", promoterv1alpha1.CommitPhasePending, "k", "1/3 healthy"),
			commitStatus("abc", promoterv1alpha1.CommitPhasePending, "k", "2/3 healthy"), false),
		Entry("no change (for example a status-only write)",
			commitStatus("abc", promoterv1alpha1.CommitPhaseSuccess, "k", ""),
			commitStatus("abc", promoterv1alpha1.CommitPhaseSuccess, "k", ""), false),
	)

	It("passes deletes and drops generic events", func() {
		cs := commitStatus("abc", promoterv1alpha1.CommitPhaseSuccess, "k", "")
		Expect(p.Delete(event.DeleteEvent{Object: cs})).To(BeTrue())
		Expect(p.Generic(event.GenericEvent{Object: cs})).To(BeFalse())
	})
})

var _ = Describe("changeTransferPoliciesForShas", func() {
	var (
		ctx context.Context
		c   ctrlclient.Client
	)

	ctp := func(namespace, name, activeSha, proposedSha string) *promoterv1alpha1.ChangeTransferPolicy {
		policy := &promoterv1alpha1.ChangeTransferPolicy{}
		policy.Namespace = namespace
		policy.Name = name
		policy.Status.Active.Hydrated.Sha = activeSha
		policy.Status.Proposed.Hydrated.Sha = proposedSha
		return policy
	}

	BeforeEach(func() {
		ctx = context.Background()
		scheme := runtime.NewScheme()
		Expect(promoterv1alpha1.AddToScheme(scheme)).To(Succeed())
		c = ctrlfake.NewClientBuilder().WithScheme(scheme).
			WithIndex(&promoterv1alpha1.ChangeTransferPolicy{}, ctpActiveHydratedShaIndex, func(o ctrlclient.Object) []string {
				return []string{o.(*promoterv1alpha1.ChangeTransferPolicy).Status.Active.Hydrated.Sha} //nolint:forcetypeassert // test index
			}).
			WithIndex(&promoterv1alpha1.ChangeTransferPolicy{}, ctpProposedHydratedShaIndex, func(o ctrlclient.Object) []string {
				return []string{o.(*promoterv1alpha1.ChangeTransferPolicy).Status.Proposed.Hydrated.Sha} //nolint:forcetypeassert // test index
			}).
			WithObjects(
				ctp("ns1", "active-abc", "abc", "zzz"),
				ctp("ns2", "proposed-abc", "yyy", "abc"),
				ctp("ns1", "both-abc", "abc", "abc"),
				ctp("ns1", "on-def", "def", "xxx"),
				ctp("ns1", "unstarted", "", ""),
			).Build()
	})

	It("returns each policy whose active or proposed SHA matches, once, across namespaces", func() {
		Expect(changeTransferPoliciesForShas(ctx, c, "abc")).To(ConsistOf(
			types.NamespacedName{Namespace: "ns1", Name: "active-abc"},
			types.NamespacedName{Namespace: "ns2", Name: "proposed-abc"},
			types.NamespacedName{Namespace: "ns1", Name: "both-abc"},
		))
	})

	It("covers both the previous and the current SHA of a moved CommitStatus", func() {
		Expect(changeTransferPoliciesForShas(ctx, c, "abc", "def")).To(ConsistOf(
			types.NamespacedName{Namespace: "ns1", Name: "active-abc"},
			types.NamespacedName{Namespace: "ns2", Name: "proposed-abc"},
			types.NamespacedName{Namespace: "ns1", Name: "both-abc"},
			types.NamespacedName{Namespace: "ns1", Name: "on-def"},
		))
	})

	It("never looks up an empty SHA", func() {
		Expect(changeTransferPoliciesForShas(ctx, c, "")).To(BeEmpty())
		Expect(changeTransferPoliciesForShas(ctx, c, "", "def")).To(ConsistOf(
			types.NamespacedName{Namespace: "ns1", Name: "on-def"},
		))
	})
})

var _ = Describe("setCommitStatusState", func() {
	const sha = "0123456789abcdef0123456789abcdef01234567"

	var r *ChangeTransferPolicyReconciler

	commitStatus := func(name, keyLabel string, phase promoterv1alpha1.CommitStatusPhase) *promoterv1alpha1.CommitStatus {
		return &promoterv1alpha1.CommitStatus{
			Name:      name,
			Namespace: "default",
			Labels:    map[string]string{promoterv1alpha1.CommitStatusLabel: keyLabel},
			Spec:      promoterv1alpha1.CommitStatusSpec{Sha: sha, Phase: phase},
		}
	}

	newReconciler := func(objs ...ctrlclient.Object) *ChangeTransferPolicyReconciler {
		scheme := runtime.NewScheme()
		Expect(promoterv1alpha1.AddToScheme(scheme)).To(Succeed())
		c := ctrlfake.NewClientBuilder().WithScheme(scheme).
			WithIndex(&promoterv1alpha1.CommitStatus{}, ".spec.sha", func(o ctrlclient.Object) []string {
				return []string{o.(*promoterv1alpha1.CommitStatus).Spec.Sha} //nolint:forcetypeassert // test index
			}).
			WithObjects(objs...).Build()
		return &ChangeTransferPolicyReconciler{Client: c}
	}

	phases := func(keys ...string) map[string]string {
		state := &promoterv1alpha1.CommitBranchState{}
		state.Hydrated.Sha = sha
		selectors := make([]promoterv1alpha1.CommitStatusSelector, 0, len(keys))
		for _, key := range keys {
			selectors = append(selectors, promoterv1alpha1.CommitStatusSelector{Key: key})
		}
		Expect(r.setCommitStatusState(context.Background(), state, selectors)).To(Succeed())
		got := map[string]string{}
		for _, cs := range state.CommitStatuses {
			got[cs.Key] = cs.Phase
		}
		return got
	}

	It("matches a key containing '.' or '_' against the same label value", func() {
		r = newReconciler(
			commitStatus("soak", "soak.time", promoterv1alpha1.CommitPhaseSuccess),
			commitStatus("check", "my_check", promoterv1alpha1.CommitPhaseFailure),
		)
		Expect(phases("soak.time", "my_check")).To(Equal(map[string]string{
			"soak.time": string(promoterv1alpha1.CommitPhaseSuccess),
			"my_check":  string(promoterv1alpha1.CommitPhaseFailure),
		}))
	})

	It("matches a gate key with consecutive hyphens against the label the gate stamps", func() {
		r = newReconciler(commitStatus("gate", "a--b", promoterv1alpha1.CommitPhaseSuccess))
		Expect(phases("a--b")).To(Equal(map[string]string{"a--b": string(promoterv1alpha1.CommitPhaseSuccess)}))
	})

	It("does not let keys that differ only in punctuation read each other's CommitStatus", func() {
		r = newReconciler(commitStatus("hyphen", "my-check", promoterv1alpha1.CommitPhaseSuccess))
		Expect(phases("my_check", "my.check", "my-check")).To(Equal(map[string]string{
			"my_check": string(promoterv1alpha1.CommitPhasePending),
			"my.check": string(promoterv1alpha1.CommitPhasePending),
			"my-check": string(promoterv1alpha1.CommitPhaseSuccess),
		}))
	})
})

var _ = Describe("ChangeTransferPolicy pullRequestName", func() {
	const namespace = "default"

	var (
		gitRepo    *promoterv1alpha1.GitRepository
		ctp        *promoterv1alpha1.ChangeTransferPolicy
		newName    string
		legacyName string
	)

	BeforeEach(func() {
		gitRepo = &promoterv1alpha1.GitRepository{
			Name:      "repo",
			Namespace: namespace,
			Spec:      promoterv1alpha1.GitRepositorySpec{GitHub: &promoterv1alpha1.GitHubRepo{Owner: "org", Name: "app"}},
		}
		ctp = &promoterv1alpha1.ChangeTransferPolicy{
			Name:      "ctp",
			Namespace: namespace,
			UID:       "ctp-uid",
			Spec: promoterv1alpha1.ChangeTransferPolicySpec{
				ProposedBranch: "environment/dev-next",
				ActiveBranch:   "environment/dev",
			},
		}
		var err error
		newName, err = utils.PullRequestName(gitRepo, ctp.Spec.ProposedBranch, ctp.Spec.ActiveBranch)
		Expect(err).NotTo(HaveOccurred())
		legacyName, err = utils.LegacyPullRequestName(gitRepo, ctp.Spec.ProposedBranch, ctp.Spec.ActiveBranch)
		Expect(err).NotTo(HaveOccurred())
		Expect(newName).NotTo(Equal(legacyName))
	})

	pullRequest := func(name string, controller *promoterv1alpha1.ChangeTransferPolicy) *promoterv1alpha1.PullRequest {
		return &promoterv1alpha1.PullRequest{
			Name:      name,
			Namespace: namespace,
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: promoterv1alpha1.GroupVersion.String(),
				Kind:       "ChangeTransferPolicy",
				Name:       controller.Name,
				UID:        controller.UID,
				Controller: new(true),
			}},
		}
	}

	resolve := func(objs ...ctrlclient.Object) string {
		GinkgoHelper()
		scheme := runtime.NewScheme()
		Expect(promoterv1alpha1.AddToScheme(scheme)).To(Succeed())
		r := &ChangeTransferPolicyReconciler{Client: ctrlfake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build()}
		got, err := r.pullRequestName(context.Background(), ctp, gitRepo)
		Expect(err).NotTo(HaveOccurred())
		return got
	}

	It("uses the new name when no PullRequest exists", func() {
		Expect(resolve()).To(Equal(newName))
	})

	It("keeps using a PullRequest this policy controls under its legacy name", func() {
		Expect(resolve(pullRequest(legacyName, ctp))).To(Equal(legacyName))
	})

	It("does not adopt a legacy-named PullRequest that another policy controls", func() {
		other := &promoterv1alpha1.ChangeTransferPolicy{Name: "other", Namespace: namespace, UID: "other-uid"}
		Expect(resolve(pullRequest(legacyName, other))).To(Equal(newName))
	})

	It("prefers the new name once a PullRequest exists under it", func() {
		Expect(resolve(pullRequest(newName, ctp), pullRequest(legacyName, ctp))).To(Equal(newName))
	})
})

var _ = Describe("tooManyPRsError", func() {
	Context("When formatting tooManyPRsError", func() {
		It("returns an error listing all PR names if 3 or fewer", func() {
			prList := &promoterv1alpha1.PullRequestList{
				Items: []promoterv1alpha1.PullRequest{
					{Name: "pr-101", Status: promoterv1alpha1.PullRequestStatus{ID: "101"}},
					{Name: "pr-102", Status: promoterv1alpha1.PullRequestStatus{ID: "102"}},
					{Name: "pr-103", Status: promoterv1alpha1.PullRequestStatus{ID: "103"}},
				},
			}
			err := tooManyPRsError(prList)
			Expect(err).To(HaveOccurred())
			msg := err.Error()
			Expect(msg).To(Equal("found more than one open PullRequest: pr-101, pr-102, pr-103"))
		})

		It("returns an error listing first 3 PR names and count of remaining if more than 3", func() {
			prList := &promoterv1alpha1.PullRequestList{
				Items: []promoterv1alpha1.PullRequest{
					{Name: "pr-201", Status: promoterv1alpha1.PullRequestStatus{ID: "201"}},
					{Name: "pr-202", Status: promoterv1alpha1.PullRequestStatus{ID: "202"}},
					{Name: "pr-203", Status: promoterv1alpha1.PullRequestStatus{ID: "203"}},
					{Name: "pr-204", Status: promoterv1alpha1.PullRequestStatus{ID: "204"}},
					{Name: "pr-205", Status: promoterv1alpha1.PullRequestStatus{ID: "205"}},
				},
			}
			err := tooManyPRsError(prList)
			Expect(err).To(HaveOccurred())
			msg := err.Error()
			Expect(msg).To(Equal("found more than one open PullRequest: pr-201, pr-202, pr-203 and 2 more"))
		})
	})
})

var _ = Describe("emitPromotionLifecycleEvents", func() {
	var recorder *events.FakeRecorder
	var reconciler *ChangeTransferPolicyReconciler
	var ctp *promoterv1alpha1.ChangeTransferPolicy

	BeforeEach(func() {
		recorder = events.NewFakeRecorder(100)
		reconciler = &ChangeTransferPolicyReconciler{Recorder: recorder}
		ctp = &promoterv1alpha1.ChangeTransferPolicy{
			Name: "test-ctp", Namespace: "default",
			Spec: promoterv1alpha1.ChangeTransferPolicySpec{ActiveBranch: "environment/development"},
		}
	})

	drainEvents := func() string {
		var sb strings.Builder
		for {
			select {
			case e := <-recorder.Events:
				sb.WriteString(e)
				sb.WriteString("\n")
			default:
				return sb.String()
			}
		}
	}

	gate := func(key, phase string) promoterv1alpha1.ChangeRequestPolicyCommitStatusPhase {
		return promoterv1alpha1.ChangeRequestPolicyCommitStatusPhase{Key: key, Phase: phase}
	}
	ctpStatus := func(activeDry, proposedDry string, proposedGates ...promoterv1alpha1.ChangeRequestPolicyCommitStatusPhase) promoterv1alpha1.ChangeTransferPolicyStatus {
		return promoterv1alpha1.ChangeTransferPolicyStatus{
			Active:   promoterv1alpha1.CommitBranchState{Dry: promoterv1alpha1.CommitShaState{Sha: activeDry}},
			Proposed: promoterv1alpha1.CommitBranchState{Dry: promoterv1alpha1.CommitShaState{Sha: proposedDry}, CommitStatuses: proposedGates},
		}
	}

	Context("When comparing the previous and current status", func() {
		DescribeTable("emits events only on transitions",
			func(prev, cur promoterv1alpha1.ChangeTransferPolicyStatus, expected, unexpected []string) {
				ctp.Status = cur
				reconciler.emitPromotionLifecycleEvents(ctp, &prev)
				emitted := drainEvents()
				for _, want := range expected {
					Expect(emitted).To(ContainSubstring(want))
				}
				for _, dontWant := range unexpected {
					Expect(emitted).NotTo(ContainSubstring(dontWant))
				}
			},
			Entry("new proposed dry sha emits PromotionStarted",
				ctpStatus("sha-a", "sha-a"), ctpStatus("sha-a", "sha-b"),
				[]string{constants.PromotionStartedReason}, []string{constants.PromotionBlockedReason, constants.PromotionCompletedReason}),
			Entry("unchanged pending promotion emits nothing",
				ctpStatus("sha-a", "sha-b", gate("gate", "pending")), ctpStatus("sha-a", "sha-b", gate("gate", "pending")),
				nil, []string{constants.PromotionStartedReason, constants.PromotionBlockedReason, constants.PromotionCompletedReason}),
			Entry("a newer change superseding the in-flight one emits PromotionStarted again",
				ctpStatus("sha-a", "sha-b"), ctpStatus("sha-a", "sha-c"),
				[]string{constants.PromotionStartedReason}, nil),
			Entry("pending gate on a new attempt emits PromotionStarted and PromotionBlocked",
				ctpStatus("sha-a", "sha-a"), ctpStatus("sha-a", "sha-b", gate("gate", "pending")),
				[]string{constants.PromotionStartedReason, constants.PromotionBlockedReason}, []string{constants.PromotionCompletedReason}),
			Entry("gate phase change pending to failure emits a Warning PromotionBlocked",
				ctpStatus("sha-a", "sha-b", gate("gate", "pending")), ctpStatus("sha-a", "sha-b", gate("gate", "failure")),
				[]string{"Warning", constants.PromotionBlockedReason, "failure"}, []string{constants.PromotionStartedReason}),
			Entry("gate stuck in the same phase emits nothing",
				ctpStatus("sha-a", "sha-b", gate("gate", "failure")), ctpStatus("sha-a", "sha-b", gate("gate", "failure")),
				nil, []string{constants.PromotionBlockedReason}),
			Entry("successful gates do not emit PromotionBlocked",
				ctpStatus("sha-a", "sha-a"), ctpStatus("sha-a", "sha-b", gate("health-check", "success")),
				[]string{constants.PromotionStartedReason}, []string{constants.PromotionBlockedReason}),
			Entry("active dry sha advancing emits PromotionCompleted",
				ctpStatus("sha-a", "sha-b"), ctpStatus("sha-b", "sha-b"),
				[]string{constants.PromotionCompletedReason}, []string{constants.PromotionStartedReason, constants.PromotionBlockedReason}),
			Entry("first-ever status population does not emit PromotionCompleted",
				ctpStatus("", ""), ctpStatus("sha-a", "sha-a"),
				nil, []string{constants.PromotionCompletedReason, constants.PromotionStartedReason}),
		)
	})

	Describe("ChangeTransferPolicy proposed dry metadata validation", Label("e2e"), func() {
		const (
			activePathApp = "apps/app-one"
			wrongPath     = activePathApp + "/overlay/stag"
			testNamespace = "default"
		)

		var ctx context.Context

		BeforeEach(func() {
			ctx = context.Background()
		})

		Context("with activePath", func() {
			var (
				gitRepo              *promoterv1alpha1.GitRepository
				promotionStrategy    *promoterv1alpha1.PromotionStrategy
				changeTransferPolicy promoterv1alpha1.ChangeTransferPolicy
				ctpNamespacedName    types.NamespacedName
				proposedBranch       string
			)

			BeforeEach(func() {
				var scmSecret *v1.Secret
				var scmProvider *promoterv1alpha1.ScmProvider
				_, scmSecret, scmProvider, gitRepo, _, _, promotionStrategy = promotionStrategyResource(ctx, "ctp-proposed-dry", testNamespace)
				setupInitialTestGitRepoForActivePath(ctx, gitRepo)

				promotionStrategy.Spec.ActivePath = activePathApp
				promotionStrategy.Spec.Environments = []promoterv1alpha1.Environment{
					{Branch: testBranchDevelopment, AutoMerge: new(false)},
				}

				Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
				Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
				Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
				declareDependentsSuccessfulGate(promotionStrategy)
				Expect(k8sClient.Create(ctx, promotionStrategy)).To(Succeed())
				createDependentsSuccessfulCommitStatus(ctx, promotionStrategy)

				ctpNamespacedName = types.NamespacedName{
					Name:      utils.KubeSafeUniqueName(utils.GetChangeTransferPolicyName(promotionStrategy.Name, testBranchDevelopment)),
					Namespace: testNamespace,
				}

				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, ctpNamespacedName, &changeTransferPolicy)).To(Succeed())
					g.Expect(changeTransferPolicy.Spec.ActivePath).To(Equal(activePathApp))
					proposedBranch = changeTransferPolicy.Spec.ProposedBranch
					g.Expect(proposedBranch).To(Equal(path.Join(testBranchDevelopmentNext, activePathApp)))
				}, constants.EventuallyTimeout).Should(Succeed())
			})

			AfterEach(func() {
				_ = k8sClient.Delete(ctx, promotionStrategy)
			})

			It("opens a PR when the hydrator writes metadata at activePath", func() {
				gitPath, err := cloneTestRepo(ctx, gitRepo)
				Expect(err).NotTo(HaveOccurred())
				defer func() { _ = os.RemoveAll(gitPath) }()

				drySha, err := makeDryCommit(ctx, gitPath, "dry commit at activePath")
				Expect(err).NotTo(HaveOccurred())

				beforeSha, hydratedSha, err := pushHydratedBranchForPath(ctx, gitPath, proposedBranch,
					activePathApp, testBranchDevelopment, drySha, "hydrated at activePath")
				Expect(err).NotTo(HaveOccurred())
				Expect(pushGitNote(ctx, gitPath, hydratedSha, drySha)).To(Succeed())
				sendWebhookForPush(ctx, beforeSha, proposedBranch)

				prName := scmTarget.prName(gitRepo, changeTransferPolicy.Spec.ProposedBranch, changeTransferPolicy.Spec.ActiveBranch)

				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, ctpNamespacedName, &changeTransferPolicy)).To(Succeed())

					ready := meta.FindStatusCondition(changeTransferPolicy.Status.Conditions, string(promoterConditions.Ready))
					g.Expect(ready).NotTo(BeNil())
					g.Expect(ready.Status).To(Equal(metav1.ConditionTrue))

					g.Expect(changeTransferPolicy.Status.Proposed.Dry.Sha).To(Equal(drySha))
					g.Expect(changeTransferPolicy.Status.Proposed.Hydrated.Sha).To(Equal(hydratedSha))
					g.Expect(changeTransferPolicy.Status.Proposed.Hydrated.Sha).NotTo(Equal(changeTransferPolicy.Status.Active.Hydrated.Sha))

					err := k8sClient.Get(ctx, types.NamespacedName{Name: prName, Namespace: testNamespace}, &promoterv1alpha1.PullRequest{})
					g.Expect(err).NotTo(HaveOccurred())
				}, constants.EventuallyTimeout).Should(Succeed())
			})

			It("reconciles successfully when proposed matches active before any new hydration", func() {
				gitPath, err := cloneTestRepo(ctx, gitRepo)
				Expect(err).NotTo(HaveOccurred())
				defer func() { _ = os.RemoveAll(gitPath) }()

				_, err = runGitCmd(ctx, gitPath, "fetch", "origin")
				Expect(err).NotTo(HaveOccurred())
				_, err = runGitCmd(ctx, gitPath, "checkout", "-B", proposedBranch, "origin/"+testBranchDevelopment)
				Expect(err).NotTo(HaveOccurred())
				beforeSha, err := runGitCmd(ctx, gitPath, "rev-parse", proposedBranch)
				Expect(err).NotTo(HaveOccurred())
				_, err = runGitCmd(ctx, gitPath, "push", "-u", "origin", proposedBranch)
				Expect(err).NotTo(HaveOccurred())
				sendWebhookForPush(ctx, strings.TrimSpace(beforeSha), proposedBranch)

				prName := scmTarget.prName(gitRepo, changeTransferPolicy.Spec.ProposedBranch, changeTransferPolicy.Spec.ActiveBranch)

				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, ctpNamespacedName, &changeTransferPolicy)).To(Succeed())

					ready := meta.FindStatusCondition(changeTransferPolicy.Status.Conditions, string(promoterConditions.Ready))
					g.Expect(ready).NotTo(BeNil())
					g.Expect(ready.Status).To(Equal(metav1.ConditionTrue))

					g.Expect(changeTransferPolicy.Status.Proposed.Dry.Sha).To(BeEmpty())
					g.Expect(changeTransferPolicy.Status.Active.Dry.Sha).To(BeEmpty())
					g.Expect(changeTransferPolicy.Status.Proposed.Hydrated.Sha).To(Equal(changeTransferPolicy.Status.Active.Hydrated.Sha))

					err := k8sClient.Get(ctx, types.NamespacedName{Name: prName, Namespace: testNamespace}, &promoterv1alpha1.PullRequest{})
					g.Expect(errors.IsNotFound(err)).To(BeTrue())
				}, constants.EventuallyTimeout).Should(Succeed())
			})

			It("fails reconciliation when the hydrator writes metadata outside activePath", func() {
				gitPath, err := cloneTestRepo(ctx, gitRepo)
				Expect(err).NotTo(HaveOccurred())
				defer func() { _ = os.RemoveAll(gitPath) }()

				drySha, err := makeDryCommit(ctx, gitPath, "dry commit at wrong path")
				Expect(err).NotTo(HaveOccurred())

				beforeSha, hydratedSha, err := pushHydratedBranchForPath(ctx, gitPath, proposedBranch,
					wrongPath, testBranchDevelopment, drySha, "hydrated outside activePath")
				Expect(err).NotTo(HaveOccurred())
				Expect(pushGitNote(ctx, gitPath, hydratedSha, drySha)).To(Succeed())
				sendWebhookForPush(ctx, beforeSha, proposedBranch)

				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, ctpNamespacedName, &changeTransferPolicy)).To(Succeed())

					ready := meta.FindStatusCondition(changeTransferPolicy.Status.Conditions, string(promoterConditions.Ready))
					g.Expect(ready).NotTo(BeNil())
					g.Expect(ready.Status).To(Equal(metav1.ConditionFalse))
					g.Expect(ready.Reason).To(Equal(string(promoterConditions.ReconciliationError)))

					metadataPath := path.Join(activePathApp, "hydrator.metadata")
					g.Expect(ready.Message).To(Equal(fmt.Sprintf(
						"Reconciliation failed: failed to calculate ChangeTransferPolicy status: proposed branch %q has hydrated commit %s but no dry SHA from %q on that commit; ensure the hydrator writes hydrator.metadata under activePath %q (git note reports dry SHA %s, confirming hydration ran)",
						changeTransferPolicy.Spec.ProposedBranch,
						changeTransferPolicy.Status.Proposed.Hydrated.Sha,
						metadataPath,
						activePathApp,
						drySha,
					)))

					g.Expect(changeTransferPolicy.Status.Proposed.Dry.Sha).To(BeEmpty())
					g.Expect(changeTransferPolicy.Status.Proposed.Hydrated.Sha).NotTo(BeEmpty())
					g.Expect(changeTransferPolicy.Status.Proposed.Hydrated.Sha).NotTo(Equal(changeTransferPolicy.Status.Active.Hydrated.Sha))

					var eventList v1.EventList
					g.Expect(k8sClient.List(ctx, &eventList, ctrlclient.InNamespace(changeTransferPolicy.Namespace))).To(Succeed())
					expectedEventMsg := fmt.Sprintf(constants.MissingProposedHydratorMetadataMessage,
						changeTransferPolicy.Spec.ProposedBranch,
						changeTransferPolicy.Status.Proposed.Hydrated.Sha,
						metadataPath,
					)
					expectEventEmitted(g, slices.ContainsFunc(eventList.Items, func(e v1.Event) bool {
						return e.InvolvedObject.Name == changeTransferPolicy.Name &&
							e.Reason == constants.MissingProposedHydratorMetadataReason &&
							e.Message == expectedEventMsg
					}))

					prList := promoterv1alpha1.PullRequestList{}
					g.Expect(k8sClient.List(ctx, &prList, ctrlclient.InNamespace(changeTransferPolicy.Namespace), ctrlclient.MatchingLabels(map[string]string{
						promoterv1alpha1.ChangeTransferPolicyLabel: utils.KubeSafeLabel(changeTransferPolicy.Name),
					}))).To(Succeed())
					g.Expect(prList.Items).To(BeEmpty())
				}, constants.EventuallyTimeout).Should(Succeed())
			})

			It("fails reconciliation when metadata is outside activePath and no git note exists", func() {
				gitPath, err := cloneTestRepo(ctx, gitRepo)
				Expect(err).NotTo(HaveOccurred())
				defer func() { _ = os.RemoveAll(gitPath) }()

				drySha, err := makeDryCommit(ctx, gitPath, "dry commit without note")
				Expect(err).NotTo(HaveOccurred())

				beforeSha, _, err := pushHydratedBranchForPath(ctx, gitPath, proposedBranch,
					wrongPath, testBranchDevelopment, drySha, "hydrated outside activePath without note")
				Expect(err).NotTo(HaveOccurred())
				sendWebhookForPush(ctx, beforeSha, proposedBranch)

				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, ctpNamespacedName, &changeTransferPolicy)).To(Succeed())

					ready := meta.FindStatusCondition(changeTransferPolicy.Status.Conditions, string(promoterConditions.Ready))
					g.Expect(ready).NotTo(BeNil())
					g.Expect(ready.Status).To(Equal(metav1.ConditionFalse))
					g.Expect(ready.Reason).To(Equal(string(promoterConditions.ReconciliationError)))

					metadataPath := path.Join(activePathApp, "hydrator.metadata")
					g.Expect(ready.Message).To(Equal(fmt.Sprintf(
						"Reconciliation failed: failed to calculate ChangeTransferPolicy status: proposed branch %q has hydrated commit %s but no dry SHA from %q on that commit; ensure the hydrator writes hydrator.metadata under activePath %q",
						changeTransferPolicy.Spec.ProposedBranch,
						changeTransferPolicy.Status.Proposed.Hydrated.Sha,
						metadataPath,
						activePathApp,
					)))

					g.Expect(changeTransferPolicy.Status.Proposed.Dry.Sha).To(BeEmpty())
					g.Expect(changeTransferPolicy.Status.Proposed.Hydrated.Sha).NotTo(BeEmpty())
					g.Expect(changeTransferPolicy.Status.Proposed.Hydrated.Sha).NotTo(Equal(changeTransferPolicy.Status.Active.Hydrated.Sha))

					var eventList v1.EventList
					g.Expect(k8sClient.List(ctx, &eventList, ctrlclient.InNamespace(changeTransferPolicy.Namespace))).To(Succeed())
					expectedEventMsg := fmt.Sprintf(constants.MissingProposedHydratorMetadataMessage,
						changeTransferPolicy.Spec.ProposedBranch,
						changeTransferPolicy.Status.Proposed.Hydrated.Sha,
						metadataPath,
					)
					expectEventEmitted(g, slices.ContainsFunc(eventList.Items, func(e v1.Event) bool {
						return e.InvolvedObject.Name == changeTransferPolicy.Name &&
							e.Reason == constants.MissingProposedHydratorMetadataReason &&
							e.Message == expectedEventMsg
					}))

					prList := promoterv1alpha1.PullRequestList{}
					g.Expect(k8sClient.List(ctx, &prList, ctrlclient.InNamespace(changeTransferPolicy.Namespace), ctrlclient.MatchingLabels(map[string]string{
						promoterv1alpha1.ChangeTransferPolicyLabel: utils.KubeSafeLabel(changeTransferPolicy.Name),
					}))).To(Succeed())
					g.Expect(prList.Items).To(BeEmpty())
				}, constants.EventuallyTimeout).Should(Succeed())
			})
		})

		Context("without activePath", func() {
			var (
				gitRepo              *promoterv1alpha1.GitRepository
				changeTransferPolicy *promoterv1alpha1.ChangeTransferPolicy
				ctpNamespacedName    types.NamespacedName
			)

			BeforeEach(func() {
				var scmSecret *v1.Secret
				var scmProvider *promoterv1alpha1.ScmProvider
				var name string
				name, scmSecret, scmProvider, gitRepo, _, changeTransferPolicy = changeTransferPolicyResources(ctx, "ctp-proposed-dry-no-path", testNamespace)

				changeTransferPolicy.Spec.ProposedBranch = testBranchDevelopmentNext
				changeTransferPolicy.Spec.ActiveBranch = testBranchDevelopment
				changeTransferPolicy.Spec.AutoMerge = new(false)

				ctpNamespacedName = types.NamespacedName{Name: name, Namespace: testNamespace}

				Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
				Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
				Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
				Expect(k8sClient.Create(ctx, changeTransferPolicy)).To(Succeed())

				// Wait for the initial reconcile so status.proposed.hydrated.sha is set.
				// Webhook matching uses that field as the push "before" SHA.
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, ctpNamespacedName, changeTransferPolicy)).To(Succeed())
					g.Expect(changeTransferPolicy.Status.Proposed.Hydrated.Sha).NotTo(BeEmpty())
					g.Expect(changeTransferPolicy.Status.Proposed.Hydrated.Sha).
						To(Equal(changeTransferPolicy.Status.Active.Hydrated.Sha))
				}, constants.EventuallyTimeout).Should(Succeed())
			})

			AfterEach(func() {
				_ = k8sClient.Delete(ctx, changeTransferPolicy)
			})

			It("opens a PR when the hydrator writes metadata at the repository root", func() {
				gitPath, err := os.MkdirTemp("", "*")
				Expect(err).NotTo(HaveOccurred())
				defer func() { _ = os.RemoveAll(gitPath) }()

				fullSha, _ := makeChangeAndHydrateRepo(gitPath, gitRepo, "", "")

				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, ctpNamespacedName, changeTransferPolicy)).To(Succeed())

					ready := meta.FindStatusCondition(changeTransferPolicy.Status.Conditions, string(promoterConditions.Ready))
					g.Expect(ready).NotTo(BeNil())
					g.Expect(ready.Status).To(Equal(metav1.ConditionTrue))
					g.Expect(changeTransferPolicy.Status.Proposed.Dry.Sha).To(Equal(fullSha))
				}, constants.EventuallyTimeout).Should(Succeed())
			})

			It("fails reconciliation when metadata is not at the repository root", func() {
				gitPath, err := cloneTestRepo(ctx, gitRepo)
				Expect(err).NotTo(HaveOccurred())
				defer func() { _ = os.RemoveAll(gitPath) }()

				drySha, err := makeDryCommit(ctx, gitPath, "dry commit for misplaced root metadata")
				Expect(err).NotTo(HaveOccurred())

				beforeSha, _, err := pushHydratedBranchWithMetadataAtOnly(ctx, gitPath, testBranchDevelopmentNext,
					testBranchDevelopment, "apps/nested/hydrator.metadata", drySha, "hydrated under apps/nested")
				Expect(err).NotTo(HaveOccurred())
				sendWebhookForPush(ctx, beforeSha, testBranchDevelopmentNext)

				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, ctpNamespacedName, changeTransferPolicy)).To(Succeed())

					ready := meta.FindStatusCondition(changeTransferPolicy.Status.Conditions, string(promoterConditions.Ready))
					g.Expect(ready).NotTo(BeNil())
					g.Expect(ready.Status).To(Equal(metav1.ConditionFalse))
					g.Expect(ready.Reason).To(Equal(string(promoterConditions.ReconciliationError)))

					metadataPath := "hydrator.metadata"
					g.Expect(ready.Message).To(Equal(fmt.Sprintf(
						"Reconciliation failed: failed to calculate ChangeTransferPolicy status: proposed branch %q has hydrated commit %s but no dry SHA from %q on that commit",
						changeTransferPolicy.Spec.ProposedBranch,
						changeTransferPolicy.Status.Proposed.Hydrated.Sha,
						metadataPath,
					)))

					g.Expect(changeTransferPolicy.Status.Proposed.Dry.Sha).To(BeEmpty())
					g.Expect(changeTransferPolicy.Status.Proposed.Hydrated.Sha).NotTo(BeEmpty())
					g.Expect(changeTransferPolicy.Status.Proposed.Hydrated.Sha).NotTo(Equal(changeTransferPolicy.Status.Active.Hydrated.Sha))

					var eventList v1.EventList
					g.Expect(k8sClient.List(ctx, &eventList, ctrlclient.InNamespace(changeTransferPolicy.Namespace))).To(Succeed())
					expectedEventMsg := fmt.Sprintf(constants.MissingProposedHydratorMetadataMessage,
						changeTransferPolicy.Spec.ProposedBranch,
						changeTransferPolicy.Status.Proposed.Hydrated.Sha,
						metadataPath,
					)
					expectEventEmitted(g, slices.ContainsFunc(eventList.Items, func(e v1.Event) bool {
						return e.InvolvedObject.Name == changeTransferPolicy.Name &&
							e.Reason == constants.MissingProposedHydratorMetadataReason &&
							e.Message == expectedEventMsg
					}))

					prList := promoterv1alpha1.PullRequestList{}
					g.Expect(k8sClient.List(ctx, &prList, ctrlclient.InNamespace(changeTransferPolicy.Namespace), ctrlclient.MatchingLabels(map[string]string{
						promoterv1alpha1.ChangeTransferPolicyLabel: utils.KubeSafeLabel(changeTransferPolicy.Name),
					}))).To(Succeed())
					g.Expect(prList.Items).To(BeEmpty())
				}, constants.EventuallyTimeout).Should(Succeed())
			})
		})

		Context("before the hydrator creates the proposed branch", func() {
			var (
				gitRepo              *promoterv1alpha1.GitRepository
				promotionStrategy    *promoterv1alpha1.PromotionStrategy
				changeTransferPolicy promoterv1alpha1.ChangeTransferPolicy
				ctpNamespacedName    types.NamespacedName
			)

			BeforeEach(func() {
				var scmSecret *v1.Secret
				var scmProvider *promoterv1alpha1.ScmProvider
				_, scmSecret, scmProvider, gitRepo, _, _, promotionStrategy = promotionStrategyResource(ctx, "ctp-proposed-dry-wait", testNamespace)
				setupInitialTestGitRepoForActivePath(ctx, gitRepo)

				promotionStrategy.Spec.ActivePath = activePathApp
				promotionStrategy.Spec.Environments = []promoterv1alpha1.Environment{
					{Branch: testBranchDevelopment, AutoMerge: new(false)},
				}

				Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
				Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
				Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
				declareDependentsSuccessfulGate(promotionStrategy)
				Expect(k8sClient.Create(ctx, promotionStrategy)).To(Succeed())
				createDependentsSuccessfulCommitStatus(ctx, promotionStrategy)

				ctpNamespacedName = types.NamespacedName{
					Name:      utils.KubeSafeUniqueName(utils.GetChangeTransferPolicyName(promotionStrategy.Name, testBranchDevelopment)),
					Namespace: testNamespace,
				}
			})

			AfterEach(func() {
				_ = k8sClient.Delete(ctx, promotionStrategy)
			})

			It("reports the missing proposed branch instead of MissingProposedHydratorMetadata", func() {
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, ctpNamespacedName, &changeTransferPolicy)).To(Succeed())

					ready := meta.FindStatusCondition(changeTransferPolicy.Status.Conditions, string(promoterConditions.Ready))
					g.Expect(ready).NotTo(BeNil())
					g.Expect(ready.Status).To(Equal(metav1.ConditionFalse))
					g.Expect(ready.Reason).To(Equal(string(promoterConditions.ReconciliationError)))
					g.Expect(ready.Message).To(ContainSubstring("branch may not exist yet"))

					var eventList v1.EventList
					g.Expect(k8sClient.List(ctx, &eventList, ctrlclient.InNamespace(testNamespace))).To(Succeed())
					g.Expect(hasEventWithReason(eventList, changeTransferPolicy.Name, constants.MissingProposedHydratorMetadataReason)).To(BeFalse())
				}, constants.EventuallyTimeout).Should(Succeed())
			})
		})
	})
})

// liveRestoreActiveCommitsForPolicy lists RestoreActiveCommits the ChangeTransferPolicy controller
// treats as live for ctp. Specs on one ginkgo process share an envtest, so a cluster-wide list
// also returns restores adopted by earlier specs.
func liveRestoreActiveCommitsForPolicy(ctx context.Context, g Gomega, ctp *promoterv1alpha1.ChangeTransferPolicy) []promoterv1alpha1.RestoreActiveCommit {
	GinkgoHelper()
	var racList promoterv1alpha1.RestoreActiveCommitList
	g.Expect(k8sClient.List(ctx, &racList, ctrlclient.InNamespace(ctp.Namespace))).To(Succeed())
	matched := make([]promoterv1alpha1.RestoreActiveCommit, 0, len(racList.Items))
	for i := range racList.Items {
		rc := &racList.Items[i]
		if changeTransferPolicyNameForRevert(rc) != ctp.Name || !rc.DeletionTimestamp.IsZero() {
			continue
		}
		matched = append(matched, *rc)
	}
	return matched
}

// deleteRestoreActiveCommitsForPolicy deletes every RestoreActiveCommit that selects ctpName, including
// one the controller adopted after a test deleted the object it created. Best-effort: the finalizer
// releases on the following reconcile.
func deleteRestoreActiveCommitsForPolicy(ctx context.Context, ctpName, namespace string) {
	var racList promoterv1alpha1.RestoreActiveCommitList
	if err := k8sClient.List(ctx, &racList, ctrlclient.InNamespace(namespace)); err != nil {
		return
	}
	for i := range racList.Items {
		rc := &racList.Items[i]
		if changeTransferPolicyNameForRevert(rc) != ctpName {
			continue
		}
		_ = k8sClient.Delete(ctx, rc)
	}
}

// expectEventEmitted asserts found, which says whether a spec's expected event is present. Events are
// best-effort, so with faults injected it asserts nothing: a faulted Event write is dropped for good, and an
// injected failure can change which events a controller emits (one sent only on a healthy-to-failed
// transition, for example, is skipped when an injected fault already failed the object).
func expectEventEmitted(g Gomega, found bool) {
	if faultsInjected {
		return
	}
	g.Expect(found).To(BeTrue(), "expected event was not emitted")
}

// hasEventWithReason reports whether eventList contains an event for the named involved object
// with the given reason.
func hasEventWithReason(eventList v1.EventList, involvedName, reason string) bool {
	return hasEventWithReasonAndMessage(eventList, involvedName, reason, "")
}

// hasEventWithReasonAndMessage is hasEventWithReason narrowed to events whose message contains
// the given substring.
func hasEventWithReasonAndMessage(eventList v1.EventList, involvedName, reason, messageSubstring string) bool {
	return slices.ContainsFunc(eventList.Items, func(e v1.Event) bool {
		return e.InvolvedObject.Name == involvedName && e.Reason == reason && strings.Contains(e.Message, messageSubstring)
	})
}

//nolint:unparam // namespace is always "default" in tests but kept for consistency with other test helpers
func changeTransferPolicyResources(ctx context.Context, name, namespace string) (string, *v1.Secret, *promoterv1alpha1.ScmProvider, *promoterv1alpha1.GitRepository, *promoterv1alpha1.CommitStatus, *promoterv1alpha1.ChangeTransferPolicy) {
	name = name + "-" + utils.KubeSafeUniqueName(randomString(15))
	repo := scmTarget.newRepo(ctx, name)
	gitRepo := &promoterv1alpha1.GitRepository{
		Name:      name,
		Namespace: namespace,
		Spec: scmTarget.gitRepositorySpec(repo, promoterv1alpha1.ScmProviderObjectReference{
			Kind: promoterv1alpha1.ScmProviderKind,
			Name: name,
		}),
	}
	setupInitialTestGitRepoOnServer(ctx, gitRepo)

	scmSecret := &v1.Secret{
		TypeMeta:  metav1.TypeMeta{},
		Name:      name,
		Namespace: namespace,
		Data:      scmTarget.secretData(repo),
	}

	scmProvider := &promoterv1alpha1.ScmProvider{
		TypeMeta:  metav1.TypeMeta{},
		Name:      name,
		Namespace: namespace,
		Spec:      scmTarget.scmProviderSpec(repo, name),
		Status:    promoterv1alpha1.ScmProviderStatus{},
	}

	commitStatus := &promoterv1alpha1.CommitStatus{
		TypeMeta:  metav1.TypeMeta{},
		Name:      name,
		Namespace: namespace,
		Spec: promoterv1alpha1.CommitStatusSpec{
			RepositoryReference: promoterv1alpha1.ObjectReference{
				Name: name,
			},
			Sha:         "",
			Name:        "",
			Description: "",
			Phase:       promoterv1alpha1.CommitPhasePending,
			Url:         "",
		},
	}

	changeTransferPolicy := &promoterv1alpha1.ChangeTransferPolicy{
		Name:      name,
		Namespace: namespace,
		Spec: promoterv1alpha1.ChangeTransferPolicySpec{
			RepositoryReference: promoterv1alpha1.ObjectReference{
				Name: name,
			},
		},
	}

	return name, scmSecret, scmProvider, gitRepo, commitStatus, changeTransferPolicy
}

// fetchPromotionHistoryNote fetches the promotion-history notes ref into the given clone and returns the
// parsed note for sha. Errors when the notes ref does not exist on the remote or no note exists for sha.
func fetchPromotionHistoryNote(ctx context.Context, gitPath, sha string) (map[string][]string, error) {
	if _, err := runGitCmd(ctx, gitPath, "fetch", "origin", "+"+git.PromoterHistoryNotesRef+":"+git.PromoterHistoryNotesRef); err != nil {
		return nil, err
	}
	out, err := runGitCmd(ctx, gitPath, "notes", "--ref="+git.PromoterHistoryNotesRef, "show", sha)
	if err != nil {
		return nil, err
	}
	var note map[string][]string
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &note); err != nil {
		return nil, fmt.Errorf("failed to unmarshal history note: %w", err)
	}
	return note, nil
}

// seedPromotionHistoryNote writes a note on sha from the given clone and pushes the promotion-history notes
// ref, so that a later "there is no note for X" assertion fails on a missing note rather than on a missing
// notes ref.
func seedPromotionHistoryNote(gitPath, sha string) {
	GinkgoHelper()
	_, err := runGitCmd(ctx, gitPath, "notes", "--ref="+git.PromoterHistoryNotesRef, "add", "-f", "-m", `{"Seeded":["true"]}`, sha)
	Expect(err).NotTo(HaveOccurred())
	_, err = runGitCmd(ctx, gitPath, "push", "origin", git.PromoterHistoryNotesRef)
	Expect(err).NotTo(HaveOccurred())
}

// localGitProvider points EnvironmentOperations at a local bare repository, bypassing the test git server.
type localGitProvider struct{ repoPath string }

func (l *localGitProvider) GetGitHttpsRepoUrl(_ promoterv1alpha1.GitRepository) string {
	return l.repoPath
}
func (l *localGitProvider) GetUser(_ context.Context) (string, error)  { return "user", nil }
func (l *localGitProvider) GetToken(_ context.Context) (string, error) { return "token", nil }

var _ = Describe("buildHistoryEntry trailer sources", func() {
	var workDir string
	var bareDir string
	var branch string
	var commitSha string
	var gitOps *git.EnvironmentOperations

	mustRunGit := func(dir string, args ...string) string {
		GinkgoHelper()
		out, err := runGitCmd(ctx, dir, args...)
		Expect(err).NotTo(HaveOccurred())
		return strings.TrimSpace(out)
	}

	BeforeEach(func() {
		var err error
		bareDir, err = os.MkdirTemp("", "history-entry-bare-*")
		Expect(err).NotTo(HaveOccurred())
		mustRunGit(bareDir, "init", "--bare")

		workDir, err = os.MkdirTemp("", "history-entry-work-*")
		Expect(err).NotTo(HaveOccurred())
		mustRunGit(workDir, "clone", bareDir, ".")
		mustRunGit(workDir, "config", "user.name", "Test User")
		mustRunGit(workDir, "config", "user.email", "test@example.com")
		mustRunGit(workDir, "config", "commit.gpgsign", "false")

		Expect(os.WriteFile(path.Join(workDir, "file.txt"), []byte("content"), 0o644)).To(Succeed())
		mustRunGit(workDir, "add", "-A")
		// The commit message carries a trailer block, like a controller-performed merge commit.
		mustRunGit(workDir, "commit", "-m", "Promote something\n\n"+constants.TrailerPullRequestID+": 77\n"+constants.TrailerPullRequestUrl+": https://example.com/pr/77")
		commitSha = mustRunGit(workDir, "rev-parse", "HEAD")
		branch = mustRunGit(workDir, "rev-parse", "--abbrev-ref", "HEAD")
		mustRunGit(workDir, "push", "-u", "origin", branch)

		gitRepo := &promoterv1alpha1.GitRepository{
			Name: "history-entry-repo", Namespace: "default",
			Spec: promoterv1alpha1.GitRepositorySpec{
				Fake: &promoterv1alpha1.FakeRepo{Owner: "test-owner", Name: "history-entry-repo"},
			},
		}
		gitOps = git.NewEnvironmentOperations(gitRepo, &localGitProvider{repoPath: bareDir}, "default/history-entry-"+commitSha)
		Expect(gitOps.CloneRepo(ctx)).To(Succeed())
		Expect(gitOps.FetchBranch(ctx, branch)).To(Succeed())
		Expect(gitOps.FetchNotes(ctx)).To(Succeed())
	})

	AfterEach(func() {
		_ = os.RemoveAll(bareDir)
		_ = os.RemoveAll(workDir)
	})

	It("falls back to commit message trailers when no history note exists", func() {
		entry, err := buildHistoryEntry(ctx, commitSha, "", nil, gitOps)
		Expect(err).NotTo(HaveOccurred())
		Expect(entry.PullRequest.ID).To(Equal("77"))
		Expect(entry.PullRequest.Url).To(Equal("https://example.com/pr/77"))
	})

	It("prefers the history note over commit message trailers", func() {
		mustRunGit(workDir, "notes", "--ref="+git.PromoterHistoryNotesRef, "add", "-m",
			`{"`+constants.TrailerPullRequestID+`":["88"],"`+constants.TrailerPullRequestUrl+`":["https://example.com/pr/88"]}`, commitSha)
		mustRunGit(workDir, "push", "origin", git.PromoterHistoryNotesRef)
		Expect(gitOps.FetchNotes(ctx)).To(Succeed())

		entry, err := buildHistoryEntry(ctx, commitSha, "", nil, gitOps)
		Expect(err).NotTo(HaveOccurred())
		Expect(entry.PullRequest.ID).To(Equal("88"), "the note must win over the commit message trailers")
		Expect(entry.PullRequest.Url).To(Equal("https://example.com/pr/88"))
	})

	It("reads the restored-from trailer so a manual restore is distinguishable from a promotion", func() {
		// The dashboard's restore snippet copies the restored version's note and stamps this
		// trailer onto it. Without it the entry is identical to the original promotion and the
		// UI silently folds the restore into that version's existing row.
		mustRunGit(workDir, "notes", "--ref="+git.PromoterHistoryNotesRef, "add", "-f", "-m",
			`{"`+constants.TrailerPullRequestID+`":["77"],"`+
				constants.TrailerPullRequestMergeTime+`":["2020-01-01T00:00:00Z"],"`+
				constants.TrailerRestoredFrom+`":["`+commitSha+`"]}`, commitSha)
		mustRunGit(workDir, "push", "origin", git.PromoterHistoryNotesRef)
		Expect(gitOps.FetchNotes(ctx)).To(Succeed())

		entry, err := buildHistoryEntry(ctx, commitSha, "", nil, gitOps)
		Expect(err).NotTo(HaveOccurred())
		Expect(entry.RestoredFrom).To(Equal(commitSha))
		Expect(entry.RestoreUnblockedAt).To(BeNil())
		Expect(entry.PullRequest.PRMergeTime.UTC().Format(time.RFC3339)).To(Equal("2020-01-01T00:00:00Z"),
			"the original promotion's merge time is kept on a restore entry")
		// git prints a zero offset as +00:00 where Go's RFC3339 prints Z, so compare instants, not strings.
		committed, err := time.Parse(time.RFC3339, strings.TrimSpace(mustRunGit(workDir, "show", "-s", "--format=%cI", commitSha)))
		Expect(err).NotTo(HaveOccurred())
		Expect(entry.Active.Hydrated.CommitTime.Time).To(BeTemporally("==", committed),
			"the entry's own commit time is what readers use as the restore time")
	})

	It("reads Promoter-restore-unblocked-at into restoreUnblockedAt", func() {
		mustRunGit(workDir, "notes", "--ref="+git.PromoterHistoryNotesRef, "add", "-f", "-m",
			`{"`+constants.TrailerRestoredFrom+`":["`+commitSha+`"],"`+
				constants.TrailerRestoreUnblockedAt+`":["2024-06-01T12:00:00Z"]}`, commitSha)
		mustRunGit(workDir, "push", "origin", git.PromoterHistoryNotesRef)
		Expect(gitOps.FetchNotes(ctx)).To(Succeed())

		entry, err := buildHistoryEntry(ctx, commitSha, "", nil, gitOps)
		Expect(err).NotTo(HaveOccurred())
		Expect(entry.RestoredFrom).To(Equal(commitSha))
		Expect(entry.RestoreUnblockedAt).NotTo(BeNil())
		Expect(entry.RestoreUnblockedAt.UTC().Format(time.RFC3339)).To(Equal("2024-06-01T12:00:00Z"))
	})

	It("leaves restoredFrom empty for an ordinary promotion", func() {
		entry, err := buildHistoryEntry(ctx, commitSha, "", nil, gitOps)
		Expect(err).NotTo(HaveOccurred())
		Expect(entry.RestoredFrom).To(BeEmpty())
	})

	It("attributes active commit statuses to the commit they were observed on, not the commit that replaced it", func() {
		By("Recording a failing active check on the first commit in the note of the commit that replaced it")
		mustRunGit(workDir, "notes", "--ref="+git.PromoterHistoryNotesRef, "add", "-f", "-m",
			`{"`+constants.TrailerPullRequestID+`":["77"],"`+
				constants.TrailerCommitStatusProposedPrefix+`gate-phase":["success"]}`, commitSha)
		Expect(os.WriteFile(path.Join(workDir, "file.txt"), []byte("fixed"), 0o644)).To(Succeed())
		mustRunGit(workDir, "add", "-A")
		mustRunGit(workDir, "commit", "-m", "Promote the fix")
		fixSha := mustRunGit(workDir, "rev-parse", "HEAD")
		mustRunGit(workDir, "notes", "--ref="+git.PromoterHistoryNotesRef, "add", "-m",
			`{"`+constants.TrailerPullRequestID+`":["78"],"`+
				constants.TrailerShaHydratedActive+`":["`+commitSha+`"],"`+
				constants.TrailerCommitStatusActivePrefix+`flux-health-phase":["failure"],"`+
				constants.TrailerCommitStatusActivePrefix+`flux-health-description":["\"Flux failed\""],"`+
				constants.TrailerCommitStatusProposedPrefix+`gate-phase":["success"]}`, fixSha)
		mustRunGit(workDir, "push", "origin", branch, git.PromoterHistoryNotesRef)
		Expect(gitOps.FetchBranch(ctx, branch)).To(Succeed())

		history, err := calculateHistory(ctx, branch, "", gitOps)
		Expect(err).NotTo(HaveOccurred())
		Expect(history).To(HaveLen(2))

		Expect(history[0].Active.Hydrated.Sha).To(Equal(fixSha))
		Expect(history[0].Active.CommitStatuses).To(BeEmpty(), "the active tip has not been replaced, so no snapshot describes it yet")
		Expect(history[0].Proposed.CommitStatuses).To(ConsistOf(HaveField("Key", "gate")))

		Expect(history[1].Active.Hydrated.Sha).To(Equal(commitSha))
		Expect(history[1].Active.CommitStatuses).To(HaveLen(1))
		Expect(history[1].Active.CommitStatuses[0].Key).To(Equal("flux-health"))
		Expect(history[1].Active.CommitStatuses[0].Phase).To(Equal("failure"))
		Expect(history[1].Active.CommitStatuses[0].Description).To(Equal("Flux failed"))
		Expect(history[1].Proposed.CommitStatuses).To(ConsistOf(HaveField("Key", "gate")))
	})

	It("ignores the replacing commit's active snapshot when it was taken against a different commit", func() {
		replacerTrailers := map[string][]string{
			constants.TrailerShaHydratedActive:                              {"2222222222222222222222222222222222222222"},
			constants.TrailerCommitStatusActivePrefix + "flux-health-phase": {"failure"},
		}
		entry, err := buildHistoryEntry(ctx, commitSha, "", replacerTrailers, gitOps)
		Expect(err).NotTo(HaveOccurred())
		Expect(entry.Active.CommitStatuses).To(BeEmpty())
	})

	It("uses the newest active snapshot that names a commit, even when another commit sits between them", func() {
		By("Recording a pending snapshot on the middle commit and a later failure on the tip, both naming the first commit")
		Expect(os.WriteFile(path.Join(workDir, "file.txt"), []byte("middle"), 0o644)).To(Succeed())
		mustRunGit(workDir, "add", "-A")
		mustRunGit(workDir, "commit", "-m", "Land an unrelated commit on the active branch")
		middleSha := mustRunGit(workDir, "rev-parse", "HEAD")
		mustRunGit(workDir, "notes", "--ref="+git.PromoterHistoryNotesRef, "add", "-m",
			`{"`+constants.TrailerShaHydratedActive+`":["`+commitSha+`"],"`+
				constants.TrailerCommitStatusActivePrefix+`flux-health-phase":["pending"]}`, middleSha)

		Expect(os.WriteFile(path.Join(workDir, "file.txt"), []byte("tip"), 0o644)).To(Succeed())
		mustRunGit(workDir, "add", "-A")
		mustRunGit(workDir, "commit", "-m", "Promote the next change")
		tipSha := mustRunGit(workDir, "rev-parse", "HEAD")
		mustRunGit(workDir, "notes", "--ref="+git.PromoterHistoryNotesRef, "add", "-m",
			`{"`+constants.TrailerPullRequestID+`":["79"],"`+
				constants.TrailerShaHydratedActive+`":["`+commitSha+`"],"`+
				constants.TrailerCommitStatusActivePrefix+`flux-health-phase":["failure"],"`+
				constants.TrailerCommitStatusActivePrefix+`flux-health-description":["\"Flux failed\""],"`+
				constants.TrailerCommitStatusProposedPrefix+`gate-phase":["success"]}`, tipSha)
		mustRunGit(workDir, "push", "origin", branch, git.PromoterHistoryNotesRef)
		Expect(gitOps.FetchBranch(ctx, branch)).To(Succeed())

		history, err := calculateHistory(ctx, branch, "", gitOps)
		Expect(err).NotTo(HaveOccurred())
		Expect(history).To(HaveLen(3))

		Expect(history[0].Active.Hydrated.Sha).To(Equal(tipSha))
		Expect(history[0].Active.CommitStatuses).To(BeEmpty(), "the active tip has not been replaced, so no snapshot describes it yet")
		Expect(history[0].Proposed.CommitStatuses).To(ConsistOf(HaveField("Key", "gate")))

		Expect(history[1].Active.Hydrated.Sha).To(Equal(middleSha))
		Expect(history[1].Active.CommitStatuses).To(BeEmpty(), "the tip's snapshot names the first commit, not this one")

		Expect(history[2].Active.Hydrated.Sha).To(Equal(commitSha))
		Expect(history[2].Active.CommitStatuses).To(Equal([]promoterv1alpha1.ChangeRequestPolicyCommitStatusPhase{{
			Key:         "flux-health",
			Phase:       "failure",
			Description: "Flux failed",
		}}), "the newer snapshot replaces the pending one recorded on the middle commit")
	})

	It("does not let a copied restore snapshot replace the active statuses recorded for that commit", func() {
		By("Recording a successful active check on the first commit in the note of the promotion that replaced it")
		Expect(os.WriteFile(path.Join(workDir, "file.txt"), []byte("promoted"), 0o644)).To(Succeed())
		mustRunGit(workDir, "add", "-A")
		mustRunGit(workDir, "commit", "-m", "Promote the change")
		promotionSha := mustRunGit(workDir, "rev-parse", "HEAD")
		mustRunGit(workDir, "notes", "--ref="+git.PromoterHistoryNotesRef, "add", "-m",
			`{"`+constants.TrailerShaHydratedActive+`":["`+commitSha+`"],"`+
				constants.TrailerCommitStatusActivePrefix+`flux-health-phase":["success"]}`, promotionSha)

		By("Restoring with a copied note that names the same commit but records a failure")
		Expect(os.WriteFile(path.Join(workDir, "file.txt"), []byte("restored"), 0o644)).To(Succeed())
		mustRunGit(workDir, "add", "-A")
		mustRunGit(workDir, "commit", "-m", "Restore the active branch")
		restoreSha := mustRunGit(workDir, "rev-parse", "HEAD")
		mustRunGit(workDir, "notes", "--ref="+git.PromoterHistoryNotesRef, "add", "-m",
			`{"`+constants.TrailerShaHydratedActive+`":["`+commitSha+`"],"`+
				constants.TrailerCommitStatusActivePrefix+`flux-health-phase":["failure"],"`+
				constants.TrailerRestoredFrom+`":["`+promotionSha+`"]}`, restoreSha)
		mustRunGit(workDir, "push", "origin", branch, git.PromoterHistoryNotesRef)
		Expect(gitOps.FetchBranch(ctx, branch)).To(Succeed())

		history, err := calculateHistory(ctx, branch, "", gitOps)
		Expect(err).NotTo(HaveOccurred())
		Expect(history).To(HaveLen(3))

		Expect(history[0].Active.Hydrated.Sha).To(Equal(restoreSha))
		Expect(history[0].RestoredFrom).To(Equal(promotionSha))
		Expect(history[0].Active.CommitStatuses).To(BeEmpty(), "nothing has snapshotted the restore commit itself")

		Expect(history[1].Active.Hydrated.Sha).To(Equal(promotionSha))
		Expect(history[1].Active.CommitStatuses).To(BeEmpty())

		Expect(history[2].Active.Hydrated.Sha).To(Equal(commitSha))
		Expect(history[2].Active.CommitStatuses).To(Equal([]promoterv1alpha1.ChangeRequestPolicyCommitStatusPhase{{
			Key:   "flux-health",
			Phase: "success",
		}}), "the copied restore note must not override the snapshot recorded when this commit was replaced")
	})
})

var _ = Describe("writePromotionHistoryNote merge commit snapshot mismatch", func() {
	var workDir string
	var bareDir string
	var gitOps *git.EnvironmentOperations
	var ctp *promoterv1alpha1.ChangeTransferPolicy
	var p1Sha, p2Sha, mergeSha string

	const (
		activeBranch   = "env-active"
		proposedBranch = "env-proposed"
		dryOne         = "dry-1-sha"
		dryTwo         = "dry-2-sha"
	)

	mustRunGit := func(dir string, args ...string) string {
		GinkgoHelper()
		out, err := runGitCmd(ctx, dir, args...)
		Expect(err).NotTo(HaveOccurred())
		return strings.TrimSpace(out)
	}

	writeMeta := func(drySha string) {
		GinkgoHelper()
		Expect(os.WriteFile(path.Join(workDir, "hydrator.metadata"), []byte(`{"drySha":"`+drySha+`"}`), 0o644)).To(Succeed())
		mustRunGit(workDir, "add", "-A")
	}

	// buildLivePR returns a finalizing, externally-merged PullRequest whose spec.commit.message records the
	// snapshotDry proposed dry sha and p1Sha as the proposed hydrated sha — i.e. the state the promoter last
	// wrote before the proposed branch advanced.
	buildLivePR := func(snapshotDry string) *promoterv1alpha1.PullRequest {
		msg := "Promote change\n\n" +
			constants.TrailerPullRequestID + ": 99\n" +
			constants.TrailerShaHydratedProposed + ": " + p1Sha + "\n" +
			constants.TrailerShaDryProposed + ": " + snapshotDry + "\n" +
			constants.TrailerCommitStatusProposedPrefix + "example-key-phase: success"
		return &promoterv1alpha1.PullRequest{
			Status: promoterv1alpha1.PullRequestStatus{
				ID:              "99",
				State:           promoterv1alpha1.PullRequestMerged,
				MergedTargetSha: mergeSha,
			},
			Spec: promoterv1alpha1.PullRequestSpec{
				MergeSha: p1Sha, // stale: the proposed tip the promoter recorded, before it advanced to p2
				Commit:   promoterv1alpha1.CommitConfiguration{Message: msg},
			},
		}
	}

	BeforeEach(func() {
		var err error
		bareDir, err = os.MkdirTemp("", "drift-bare-*")
		Expect(err).NotTo(HaveOccurred())
		mustRunGit(bareDir, "init", "--bare")

		workDir, err = os.MkdirTemp("", "drift-work-*")
		Expect(err).NotTo(HaveOccurred())
		mustRunGit(workDir, "clone", bareDir, ".")
		mustRunGit(workDir, "config", "user.name", "Test User")
		mustRunGit(workDir, "config", "user.email", "test@example.com")
		mustRunGit(workDir, "config", "commit.gpgsign", "false")

		// Base commit shared by both branches.
		writeMeta("dry-0-sha")
		mustRunGit(workDir, "commit", "-m", "base")
		defaultBranch := mustRunGit(workDir, "rev-parse", "--abbrev-ref", "HEAD")
		mustRunGit(workDir, "push", "-u", "origin", defaultBranch)

		// Active branch starts at the base.
		mustRunGit(workDir, "checkout", "-B", activeBranch, defaultBranch)
		mustRunGit(workDir, "push", "-u", "origin", activeBranch)

		// Proposed branch advances: p1 (dry-1) then p2 (dry-2). The promoter recorded p1/dry-1; p2/dry-2 is
		// what actually merged.
		mustRunGit(workDir, "checkout", "-B", proposedBranch, defaultBranch)
		writeMeta(dryOne)
		mustRunGit(workDir, "commit", "-m", "p1")
		p1Sha = mustRunGit(workDir, "rev-parse", "HEAD")
		writeMeta(dryTwo)
		mustRunGit(workDir, "commit", "-m", "p2")
		p2Sha = mustRunGit(workDir, "rev-parse", "HEAD")
		mustRunGit(workDir, "push", "-u", "origin", proposedBranch)

		// A real (non-fast-forward) merge of the advanced proposed tip into the active branch, as an external
		// merge would produce: second parent is p2, tree carries dry-2.
		mustRunGit(workDir, "checkout", activeBranch)
		mustRunGit(workDir, "merge", "--no-ff", proposedBranch, "-m", "Merge pull request #99")
		mergeSha = mustRunGit(workDir, "rev-parse", "HEAD")
		mustRunGit(workDir, "push", "origin", activeBranch)

		gitRepo := &promoterv1alpha1.GitRepository{
			Name: "drift-repo", Namespace: "default",
			Spec: promoterv1alpha1.GitRepositorySpec{
				Fake: &promoterv1alpha1.FakeRepo{Owner: "test-owner", Name: "drift-repo"},
			},
		}
		gitOps = git.NewEnvironmentOperations(gitRepo, &localGitProvider{repoPath: bareDir}, "default/drift-"+mergeSha)
		Expect(gitOps.CloneRepo(ctx)).To(Succeed())
		Expect(gitOps.FetchBranch(ctx, activeBranch)).To(Succeed())
		Expect(gitOps.FetchBranch(ctx, proposedBranch)).To(Succeed())
		Expect(gitOps.FetchNotes(ctx)).To(Succeed())

		ctp = &promoterv1alpha1.ChangeTransferPolicy{
			Spec: promoterv1alpha1.ChangeTransferPolicySpec{
				ActiveBranch:   activeBranch,
				ProposedBranch: proposedBranch,
				ActivePath:     "",
			},
		}
	})

	AfterEach(func() {
		_ = os.RemoveAll(bareDir)
		_ = os.RemoveAll(workDir)
	})

	It("rewrites the proposed trailers from the merge commit and flags mergeCommitSnapshotMismatch", func() {
		recorder := events.NewFakeRecorder(100)
		r := &ChangeTransferPolicyReconciler{Recorder: recorder}

		err := r.writePromotionHistoryNote(ctx, ctp, gitOps, buildLivePR(dryOne))
		Expect(err).NotTo(HaveOccurred())

		By("Verifying the note on the merge commit uses the merged dry sha, not the stale snapshot")
		note, err := fetchPromotionHistoryNote(ctx, workDir, mergeSha)
		Expect(err).NotTo(HaveOccurred())
		Expect(note[constants.TrailerShaDryProposed]).To(Equal([]string{dryTwo}), "the dry sha must be corrected to what actually merged")
		Expect(note[constants.TrailerShaHydratedProposed]).To(Equal([]string{p2Sha}), "the hydrated sha must be the merge commit's second parent")
		Expect(note[constants.TrailerMergeCommitSnapshotMismatch]).To(Equal([]string{"true"}))
		Expect(note[constants.TrailerPullRequestID]).To(Equal([]string{"99"}), "unrelated trailers are preserved")

		By("Verifying a merge commit snapshot mismatch warning event was emitted")
		Eventually(recorder.Events).Should(Receive(ContainSubstring(constants.PromotionHistoryNoteMergeCommitSnapshotMismatchReason)))

		By("Verifying the rebuilt history entry is flagged with mergeCommitSnapshotMismatch")
		entry, err := buildHistoryEntry(ctx, mergeSha, "", nil, gitOps)
		Expect(err).NotTo(HaveOccurred())
		Expect(entry.MergeCommitSnapshotMismatch).To(BeTrue())
		Expect(entry.PullRequest.ID).To(Equal("99"))
	})

	It("does not flag mergeCommitSnapshotMismatch when the merged dry sha matches the snapshot", func() {
		recorder := events.NewFakeRecorder(100)
		r := &ChangeTransferPolicyReconciler{Recorder: recorder}

		// Snapshot already records dry-2, i.e. exactly what merged: no mismatch.
		err := r.writePromotionHistoryNote(ctx, ctp, gitOps, buildLivePR(dryTwo))
		Expect(err).NotTo(HaveOccurred())

		note, err := fetchPromotionHistoryNote(ctx, workDir, mergeSha)
		Expect(err).NotTo(HaveOccurred())
		Expect(note[constants.TrailerShaDryProposed]).To(Equal([]string{dryTwo}))
		Expect(note).ToNot(HaveKey(constants.TrailerMergeCommitSnapshotMismatch))
		Expect(note[constants.TrailerShaHydratedProposed]).To(Equal([]string{p1Sha}), "the snapshot hydrated sha is left untouched when there is no mismatch")

		Consistently(recorder.Events).ShouldNot(Receive())

		entry, err := buildHistoryEntry(ctx, mergeSha, "", nil, gitOps)
		Expect(err).NotTo(HaveOccurred())
		Expect(entry.MergeCommitSnapshotMismatch).To(BeFalse())
	})

	// Backfill or a release can mistake a promotion of older content for a rollback and write a restore
	// note on its merge commit before the pull request's own note is written.
	It("replaces a restore note on the pull request's merge commit with the promotion note (N2)", func() {
		r := &ChangeTransferPolicyReconciler{Recorder: events.NewFakeRecorder(100)}
		Expect(gitOps.SetHistoryNote(ctx, mergeSha, map[string][]string{
			constants.TrailerRestoredFrom:       {p1Sha},
			constants.TrailerRestoreUnblockedAt: {"2026-01-01T00:00:00Z"},
		})).To(Succeed())
		Expect(gitOps.FetchNotes(ctx)).To(Succeed())

		Expect(r.ensurePromotionHistoryNote(ctx, ctp, gitOps, buildLivePR(dryTwo))).To(Succeed())

		note, err := fetchPromotionHistoryNote(ctx, workDir, mergeSha)
		Expect(err).NotTo(HaveOccurred())
		Expect(note[constants.TrailerPullRequestID]).To(Equal([]string{"99"}))
		Expect(note).NotTo(HaveKey(constants.TrailerRestoredFrom))
		Expect(note).NotTo(HaveKey(constants.TrailerRestoreUnblockedAt))
	})

	It("reuses a promotion note already on the merge commit", func() {
		r := &ChangeTransferPolicyReconciler{Recorder: events.NewFakeRecorder(100)}
		existing := map[string][]string{constants.TrailerPullRequestID: {"7"}}
		Expect(gitOps.SetHistoryNote(ctx, mergeSha, existing)).To(Succeed())
		Expect(gitOps.FetchNotes(ctx)).To(Succeed())

		Expect(r.ensurePromotionHistoryNote(ctx, ctp, gitOps, buildLivePR(dryTwo))).To(Succeed())

		note, err := fetchPromotionHistoryNote(ctx, workDir, mergeSha)
		Expect(err).NotTo(HaveOccurred())
		Expect(note).To(Equal(existing))
	})
})

var _ = Describe("handlePRFinalizerRemoval early promotion history note", func() {
	var workDir string
	var bareDir string
	var gitOps *git.EnvironmentOperations
	var ctp *promoterv1alpha1.ChangeTransferPolicy
	var enqueuedCTPH []string
	var proposedSha, squashSha string

	const (
		activeBranch   = "env-active"
		proposedBranch = "env-proposed"
		prID           = "77"
		drySha         = "dry-1-sha"
	)

	mustRunGit := func(dir string, args ...string) string {
		GinkgoHelper()
		out, err := runGitCmd(ctx, dir, args...)
		Expect(err).NotTo(HaveOccurred())
		return strings.TrimSpace(out)
	}

	// newPR returns a terminating PullRequest that still carries the CTP finalizer, in the given SCM state.
	// Its spec.commit.message carries the trailers the promoter wrote before the merge, exactly what the
	// history note is built from.
	newPR := func(state promoterv1alpha1.PullRequestState, mergedTargetSha string) *promoterv1alpha1.PullRequest {
		msg := "Promote change\n\n" +
			constants.TrailerPullRequestID + ": " + prID + "\n" +
			constants.TrailerShaHydratedProposed + ": " + proposedSha + "\n" +
			constants.TrailerShaDryProposed + ": " + drySha
		return &promoterv1alpha1.PullRequest{
			Name:      "early-note-pr",
			Namespace: ctp.Namespace,
			Labels: map[string]string{
				promoterv1alpha1.PromotionStrategyLabel:    utils.KubeSafeLabel(ctp.Labels[promoterv1alpha1.PromotionStrategyLabel]),
				promoterv1alpha1.ChangeTransferPolicyLabel: utils.KubeSafeLabel(ctp.Name),
				promoterv1alpha1.EnvironmentLabel:          utils.KubeSafeLabel(activeBranch),
			},
			Finalizers:        []string{promoterv1alpha1.ChangeTransferPolicyPullRequestFinalizer},
			DeletionTimestamp: &metav1.Time{Time: time.Now()},
			Spec: promoterv1alpha1.PullRequestSpec{
				RepositoryReference: promoterv1alpha1.ObjectReference{Name: "early-note-repo"},
				MergeSha:            proposedSha,
				Commit:              promoterv1alpha1.CommitConfiguration{Message: msg},
			},
			Status: promoterv1alpha1.PullRequestStatus{
				ID:              prID,
				State:           state,
				MergedTargetSha: mergedTargetSha,
			},
		}
	}

	newReconciler := func(pr *promoterv1alpha1.PullRequest) *ChangeTransferPolicyReconciler {
		c := ctrlfake.NewClientBuilder().WithScheme(k8sClient.Scheme()).WithObjects(pr).Build()
		return &ChangeTransferPolicyReconciler{
			Client:   c,
			Recorder: events.NewFakeRecorder(100),
			EnqueueCTPH: func(namespace, name string) {
				enqueuedCTPH = append(enqueuedCTPH, namespace+"/"+name)
			},
		}
	}

	notesRefSha := func() string {
		GinkgoHelper()
		return mustRunGit(bareDir, "rev-parse", git.PromoterHistoryNotesRef)
	}

	BeforeEach(func() {
		var err error
		bareDir, err = os.MkdirTemp("", "early-note-bare-*")
		Expect(err).NotTo(HaveOccurred())
		mustRunGit(bareDir, "init", "--bare")

		workDir, err = os.MkdirTemp("", "early-note-work-*")
		Expect(err).NotTo(HaveOccurred())
		mustRunGit(workDir, "clone", bareDir, ".")
		mustRunGit(workDir, "config", "user.name", "Test User")
		mustRunGit(workDir, "config", "user.email", "test@example.com")
		mustRunGit(workDir, "config", "commit.gpgsign", "false")

		Expect(os.WriteFile(path.Join(workDir, "hydrator.metadata"), []byte(`{"drySha":"dry-0-sha"}`), 0o644)).To(Succeed())
		mustRunGit(workDir, "add", "-A")
		mustRunGit(workDir, "commit", "-m", "base")
		defaultBranch := mustRunGit(workDir, "rev-parse", "--abbrev-ref", "HEAD")
		mustRunGit(workDir, "push", "-u", "origin", defaultBranch)

		mustRunGit(workDir, "checkout", "-B", activeBranch, defaultBranch)
		mustRunGit(workDir, "push", "-u", "origin", activeBranch)

		mustRunGit(workDir, "checkout", "-B", proposedBranch, defaultBranch)
		Expect(os.WriteFile(path.Join(workDir, "hydrator.metadata"), []byte(`{"drySha":"`+drySha+`"}`), 0o644)).To(Succeed())
		mustRunGit(workDir, "add", "-A")
		mustRunGit(workDir, "commit", "-m", "p1")
		proposedSha = mustRunGit(workDir, "rev-parse", "HEAD")
		mustRunGit(workDir, "push", "-u", "origin", proposedBranch)

		environmentLabels := map[string]string{
			promoterv1alpha1.PromotionStrategyLabel: "early-note-ps",
			promoterv1alpha1.EnvironmentLabel:       utils.KubeSafeLabel(activeBranch),
		}
		ctp = &promoterv1alpha1.ChangeTransferPolicy{
			Name:      "early-note-ctp",
			Namespace: "default",
			Labels:    environmentLabels,
			Spec: promoterv1alpha1.ChangeTransferPolicySpec{
				ActiveBranch:   activeBranch,
				ProposedBranch: proposedBranch,
			},
			// The CTP has not yet copied the merged state from the PullRequest. This is the window in which
			// the finalizer must stay put but the note can already be written.
			Status: promoterv1alpha1.ChangeTransferPolicyStatus{
				PullRequest: &promoterv1alpha1.PullRequestCommonStatus{ID: prID, State: promoterv1alpha1.PullRequestOpen},
			},
		}

		enqueuedCTPH = nil

		// Clone for the controller BEFORE the external merge lands, so the merge commit is not in the local
		// clone yet: handlePRFinalizerRemoval runs before calculateStatus fetches the active branch.
		gitRepo := &promoterv1alpha1.GitRepository{
			Name: "early-note-repo", Namespace: "default",
			Spec: promoterv1alpha1.GitRepositorySpec{
				Fake: &promoterv1alpha1.FakeRepo{Owner: "test-owner", Name: "early-note-repo"},
			},
		}
		gitOps = git.NewEnvironmentOperations(gitRepo, &localGitProvider{repoPath: bareDir}, "default/early-note-"+proposedSha)
		Expect(gitOps.CloneRepo(ctx)).To(Succeed())
		Expect(gitOps.FetchNotes(ctx)).To(Succeed())

		// An external squash merge: the commit message carries no trailers, exactly like a merge performed
		// in the SCM UI.
		mustRunGit(workDir, "checkout", activeBranch)
		mustRunGit(workDir, "merge", "--squash", proposedBranch)
		mustRunGit(workDir, "commit", "-m", "external squash merge")
		squashSha = mustRunGit(workDir, "rev-parse", "HEAD")
		mustRunGit(workDir, "push", "origin", activeBranch)
	})

	AfterEach(func() {
		_ = os.RemoveAll(bareDir)
		_ = os.RemoveAll(workDir)
	})

	It("writes the note as soon as the PR reports the merge, without releasing the finalizer", func() {
		By("Confirming the controller's clone has not fetched the merge yet")
		// The clone predates the external merge. The tracking ref is either absent or still the
		// pre-merge tip; it only advances when FetchBranch runs.
		activeTip, err := runGitCmd(ctx, gitOps.ClonePath(), "rev-parse", "--verify", "--quiet", "origin/"+activeBranch)
		if err == nil {
			Expect(strings.TrimSpace(activeTip)).NotTo(Equal(squashSha))
		}

		pr := newPR(promoterv1alpha1.PullRequestMerged, squashSha)
		r := newReconciler(pr)

		err = r.handlePRFinalizerRemoval(ctx, ctp, gitOps)
		Expect(err).NotTo(HaveOccurred())

		By("Verifying the active branch was fetched so the merge commit could be read")
		Expect(mustRunGit(gitOps.ClonePath(), "rev-parse", "origin/"+activeBranch)).To(Equal(squashSha))

		By("Verifying the note is on the remote with the PR's trailers")
		note, err := fetchPromotionHistoryNote(ctx, workDir, squashSha)
		Expect(err).NotTo(HaveOccurred())
		Expect(note[constants.TrailerPullRequestID]).To(Equal([]string{prID}))
		Expect(note[constants.TrailerShaHydratedProposed]).To(Equal([]string{proposedSha}))
		Expect(note[constants.TrailerPullRequestMergeTime]).ToNot(BeEmpty())

		By("Verifying the owned ChangeTransferPolicyHistory was enqueued for a rebuild in this same reconcile")
		Expect(enqueuedCTPH).To(ConsistOf("default/" + utils.GetChangeTransferPolicyHistoryName("early-note-ctp")))

		By("Verifying the finalizer is still held because the CTP status has not caught up")
		var livePR promoterv1alpha1.PullRequest
		Expect(r.Get(ctx, ctrlclient.ObjectKeyFromObject(pr), &livePR)).To(Succeed())
		Expect(livePR.Finalizers).To(ContainElement(promoterv1alpha1.ChangeTransferPolicyPullRequestFinalizer))
	})

	It("reuses an existing note on later passes instead of rewriting it", func() {
		r := newReconciler(newPR(promoterv1alpha1.PullRequestMerged, squashSha))

		err := r.handlePRFinalizerRemoval(ctx, ctp, gitOps)
		Expect(err).NotTo(HaveOccurred())
		firstNotesRef := notesRefSha()

		err = r.handlePRFinalizerRemoval(ctx, ctp, gitOps)
		Expect(err).NotTo(HaveOccurred())
		Expect(notesRefSha()).To(Equal(firstNotesRef), "the notes ref must not be pushed again for an unchanged note")
		Expect(enqueuedCTPH).To(HaveLen(1), "an existing note must not trigger another ChangeTransferPolicyHistory enqueue")
	})

	It("writes nothing while the SCM has not reported the merge commit", func() {
		r := newReconciler(newPR(promoterv1alpha1.PullRequestMerged, ""))

		err := r.handlePRFinalizerRemoval(ctx, ctp, gitOps)
		Expect(err).NotTo(HaveOccurred())
		Expect(enqueuedCTPH).To(BeEmpty())
		_, err = fetchPromotionHistoryNote(ctx, workDir, squashSha)
		Expect(err).To(HaveOccurred(), "no notes ref should exist yet")
	})

	It("writes nothing for a PR closed without merging", func() {
		r := newReconciler(newPR(promoterv1alpha1.PullRequestClosed, ""))

		err := r.handlePRFinalizerRemoval(ctx, ctp, gitOps)
		Expect(err).NotTo(HaveOccurred())
		Expect(enqueuedCTPH).To(BeEmpty())
		_, err = fetchPromotionHistoryNote(ctx, workDir, squashSha)
		Expect(err).To(HaveOccurred(), "no notes ref should exist")
	})
})

var _ = Describe("createOrUpdatePullRequest with a merged or terminating PullRequest", func() {
	var name string
	var scmSecret *v1.Secret
	var scmProvider *promoterv1alpha1.ScmProvider
	var gitRepo *promoterv1alpha1.GitRepository
	var ctp *promoterv1alpha1.ChangeTransferPolicy
	var pr *promoterv1alpha1.PullRequest
	var prKey types.NamespacedName
	var reconciler *ChangeTransferPolicyReconciler
	var gitOps *git.EnvironmentOperations
	var gitPath string
	var originalMergeSha string

	originalCommitMessage := "original commit message"

	BeforeEach(func() {
		name, scmSecret, scmProvider, gitRepo, _, ctp = changeTransferPolicyResources(ctx, "ctp-merged-pr-guard", "default")

		ctp.Spec.ProposedBranch = testBranchDevelopmentNext
		ctp.Spec.ActiveBranch = testBranchDevelopment

		Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
		Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
		Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())

		// The fake SCM performs a real git merge, so the active branch must exist on the test git server and
		// spec.mergeSha must be the real head of the proposed branch.
		var err error
		gitPath, err = os.MkdirTemp("", "*")
		Expect(err).NotTo(HaveOccurred())
		_, err = runGitCmd(ctx, gitPath, "clone", testGitRepoCloneURL(gitRepo), ".")
		Expect(err).NotTo(HaveOccurred())
		_, err = runGitCmd(ctx, gitPath, "checkout", "-b", ctp.Spec.ActiveBranch, "origin/"+ctp.Spec.ProposedBranch)
		Expect(err).NotTo(HaveOccurred())
		_, err = runGitCmd(ctx, gitPath, "push", "origin", ctp.Spec.ActiveBranch)
		Expect(err).NotTo(HaveOccurred())
		// SCMs refuse to open a PR when the source branch has no commits the target lacks.
		_, err = runGitCmd(ctx, gitPath, "checkout", ctp.Spec.ProposedBranch)
		Expect(err).NotTo(HaveOccurred())
		_, err = runGitCmd(ctx, gitPath, "-c", "user.name=testuser", "-c", "user.email=testemail@test.com", "commit", "--allow-empty", "-m", "diverge from "+ctp.Spec.ActiveBranch)
		Expect(err).NotTo(HaveOccurred())
		_, err = runGitCmd(ctx, gitPath, "push", "origin", ctp.Spec.ProposedBranch)
		Expect(err).NotTo(HaveOccurred())
		originalMergeSha, err = runGitCmd(ctx, gitPath, "rev-parse", ctp.Spec.ProposedBranch)
		Expect(err).NotTo(HaveOccurred())
		originalMergeSha = strings.TrimSpace(originalMergeSha)

		// The CTP is deliberately NOT created in the cluster: the method under test is called directly so the
		// live CTP controller cannot interleave with the exact state this test constructs. Status models the
		// race: the previous promotion (originalMergeSha) merged, then a NEW dry commit hydrated proposed
		// before the merged PullRequest finished finalizing. The UID is faked because owner references built
		// from the CTP must be non-empty for SSA to accept them.
		ctp.UID = types.UID("11111111-1111-1111-1111-111111111111")
		ctp.Status.Active.Dry.Sha = strings.Repeat("c", 40)
		ctp.Status.Active.Hydrated.Sha = originalMergeSha
		ctp.Status.Proposed.Dry.Sha = strings.Repeat("d", 40)
		ctp.Status.Proposed.Hydrated.Sha = strings.Repeat("b", 40)

		prName := scmTarget.prName(gitRepo, ctp.Spec.ProposedBranch, ctp.Spec.ActiveBranch)
		prKey = types.NamespacedName{Name: prName, Namespace: "default"}
		pr = &promoterv1alpha1.PullRequest{
			Name:       prName,
			Namespace:  "default",
			Finalizers: []string{promoterv1alpha1.ChangeTransferPolicyPullRequestFinalizer},
			Spec: promoterv1alpha1.PullRequestSpec{
				RepositoryReference: promoterv1alpha1.ObjectReference{Name: name},
				Title:               "previous promotion",
				TargetBranch:        ctp.Spec.ActiveBranch,
				SourceBranch:        ctp.Spec.ProposedBranch,
				Commit:              promoterv1alpha1.CommitConfiguration{Message: originalCommitMessage},
				MergeSha:            originalMergeSha,
				State:               promoterv1alpha1.PullRequestOpen,
			},
		}
		Expect(k8sClient.Create(ctx, pr)).To(Succeed())

		// Wait for the live PullRequest controller to open the PR on the fake SCM and populate status.id.
		Eventually(func(g Gomega) {
			var livePR promoterv1alpha1.PullRequest
			g.Expect(k8sClient.Get(ctx, prKey, &livePR)).To(Succeed())
			g.Expect(livePR.Status.ID).NotTo(BeEmpty())
		}, constants.EventuallyTimeout).Should(Succeed())

		reconciler = &ChangeTransferPolicyReconciler{
			Client:      k8sClient,
			Scheme:      k8sClient.Scheme(),
			SettingsMgr: settings.NewManager(k8sClient, k8sClient, settings.ManagerConfig{ControllerNamespace: "default"}),
		}
		// No RestoreActiveCommit, and the active tip is an ordinary commit, so the restore-marker read
		// returns false and the ancestor check is not reached.
		gitOps = git.NewEnvironmentOperations(gitRepo, &localGitProvider{repoPath: gitPath}, "default/"+name)
		Expect(gitOps.CloneRepo(ctx)).To(Succeed())
		Expect(gitOps.FetchNotes(ctx)).To(Succeed())
	})

	AfterEach(func() {
		// Strip finalizers so the PullRequest can actually go away, then best-effort delete everything.
		Eventually(func(g Gomega) {
			var livePR promoterv1alpha1.PullRequest
			err := k8sClient.Get(ctx, prKey, &livePR)
			if errors.IsNotFound(err) {
				return
			}
			g.Expect(err).NotTo(HaveOccurred())
			livePR.Finalizers = nil
			g.Expect(k8sClient.Update(ctx, &livePR)).To(Succeed())
			g.Expect(ctrlclient.IgnoreNotFound(k8sClient.Delete(ctx, &livePR))).To(Succeed())
		}, constants.EventuallyTimeout).Should(Succeed())
		Expect(k8sClient.Delete(ctx, gitRepo)).To(Succeed())
		Expect(k8sClient.Delete(ctx, scmProvider)).To(Succeed())
		Expect(k8sClient.Delete(ctx, scmSecret)).To(Succeed())
		if gitOps != nil {
			_ = gitOps.RemoveClone()
		}
		_ = os.RemoveAll(gitPath)
	})

	// expectSpecUntouched asserts the merged PullRequest kept the spec of the promotion it actually performed,
	// so the finalizer's note-writing logic still looks for the right merge commit.
	expectSpecUntouched := func() {
		GinkgoHelper()
		var livePR promoterv1alpha1.PullRequest
		Expect(k8sClient.Get(ctx, prKey, &livePR)).To(Succeed())
		Expect(livePR.Spec.MergeSha).To(Equal(originalMergeSha))
		Expect(livePR.Spec.Commit.Message).To(Equal(originalCommitMessage))
	}

	It("does not overwrite the spec of a merged PullRequest when a newer dry commit is pending", func() {
		By("Merging the PullRequest for real via the fake SCM")
		Eventually(func(g Gomega) {
			var livePR promoterv1alpha1.PullRequest
			g.Expect(k8sClient.Get(ctx, prKey, &livePR)).To(Succeed())
			if livePR.Spec.State != promoterv1alpha1.PullRequestMerged {
				livePR.Spec.State = promoterv1alpha1.PullRequestMerged
				g.Expect(k8sClient.Update(ctx, &livePR)).To(Succeed())
			}
			g.Expect(k8sClient.Get(ctx, prKey, &livePR)).To(Succeed())
			g.Expect(livePR.Status.State).To(Equal(promoterv1alpha1.PullRequestMerged))
		}, constants.EventuallyTimeout).Should(Succeed())

		returnedPR, err := reconciler.createOrUpdatePullRequest(ctx, ctp, gitOps, revertGate{})
		Expect(err).NotTo(HaveOccurred())
		Expect(returnedPR).NotTo(BeNil())
		Expect(returnedPR.Name).To(Equal(prKey.Name))
		expectSpecUntouched()
	})

	It("does not overwrite the spec of a terminating PullRequest when a newer dry commit is pending", func() {
		By("Deleting the still-open PullRequest so it is held Terminating by the CTP finalizer")
		Expect(k8sClient.Delete(ctx, pr)).To(Succeed())
		Eventually(func(g Gomega) {
			var livePR promoterv1alpha1.PullRequest
			g.Expect(k8sClient.Get(ctx, prKey, &livePR)).To(Succeed())
			g.Expect(livePR.DeletionTimestamp.IsZero()).To(BeFalse())
		}, constants.EventuallyTimeout).Should(Succeed())

		returnedPR, err := reconciler.createOrUpdatePullRequest(ctx, ctp, gitOps, revertGate{})
		Expect(err).NotTo(HaveOccurred())
		Expect(returnedPR).NotTo(BeNil())
		Expect(returnedPR.Name).To(Equal(prKey.Name))
		expectSpecUntouched()
	})

	It("does not overwrite the spec of a merged-or-closed PullRequest when a newer dry commit is pending", func() {
		Eventually(func(g Gomega) {
			var livePR promoterv1alpha1.PullRequest
			g.Expect(k8sClient.Get(ctx, prKey, &livePR)).To(Succeed())
			livePR.Status.State = promoterv1alpha1.PullRequestMergedOrClosed
			g.Expect(k8sClient.Status().Update(ctx, &livePR)).To(Succeed())
		}, constants.EventuallyTimeout).Should(Succeed())

		returnedPR, err := reconciler.createOrUpdatePullRequest(ctx, ctp, gitOps, revertGate{})
		Expect(err).NotTo(HaveOccurred())
		Expect(returnedPR).NotTo(BeNil())
		Expect(returnedPR.Name).To(Equal(prKey.Name))
		expectSpecUntouched()
	})
})

var _ = Describe("commit status description trailers", func() {
	var ctx context.Context

	BeforeEach(func() {
		ctx = context.Background()
	})

	It("round-trips plain text, newlines, and embedded quotes", func() {
		for _, original := range []string{
			"Waiting for approval",
			"line1\nline2",
			`say "hello"`,
		} {
			encoded, err := encodeTrailerDescription(original)
			Expect(err).NotTo(HaveOccurred())
			Expect(decodeTrailerDescription(ctx, encoded)).To(Equal(original))
		}
	})

	It("returns empty string for empty or malformed encoded values", func() {
		Expect(decodeTrailerDescription(ctx, "")).To(Equal(""))
		Expect(decodeTrailerDescription(ctx, "not-json")).To(Equal(""))
	})

	It("extracts commit status keys from phase, url, and description trailers", func() {
		trailers := map[string][]string{
			constants.TrailerCommitStatusActivePrefix + "argocd-health-phase":            {"success"},
			constants.TrailerCommitStatusActivePrefix + "argocd-health-url":              {"https://example.com"},
			constants.TrailerCommitStatusActivePrefix + "argocd-health-description":      {`"healthy"`},
			constants.TrailerCommitStatusProposedPrefix + "no-deployments-allowed-phase": {"pending"},
		}
		activeKeys, proposedKeys := getCommitStatusKeysFromTrailers(ctx, trailers)
		Expect(activeKeys).To(ConsistOf("argocd-health"))
		Expect(proposedKeys).To(ConsistOf("no-deployments-allowed"))
	})

	It("populates history commit status descriptions from JSON-encoded trailers", func() {
		description := "Waiting for hydrator\nsecond line"
		encoded, err := encodeTrailerDescription(description)
		Expect(err).NotTo(HaveOccurred())

		const replacedSha = "1111111111111111111111111111111111111111"
		trailers := map[string][]string{
			constants.TrailerShaHydratedActive:                                            {replacedSha},
			constants.TrailerCommitStatusActivePrefix + healthCheckCSKey + "-phase":       {"success"},
			constants.TrailerCommitStatusActivePrefix + healthCheckCSKey + "-url":         {"https://example.com/check"},
			constants.TrailerCommitStatusActivePrefix + healthCheckCSKey + "-description": {encoded},
			constants.TrailerCommitStatusProposedPrefix + "gate-phase":                    {"pending"},
			constants.TrailerCommitStatusProposedPrefix + "gate-description":              {`"proposed description"`},
		}

		history := promoterv1alpha1.History{}
		populateProposedCommitStatuses(ctx, &history, trailers)
		populateActiveCommitStatuses(ctx, &history, replacedSha, trailers)

		Expect(history.Active.CommitStatuses).To(HaveLen(1))
		Expect(history.Active.CommitStatuses[0].Key).To(Equal(healthCheckCSKey))
		Expect(history.Active.CommitStatuses[0].Description).To(Equal(description))

		Expect(history.Proposed.CommitStatuses).To(HaveLen(1))
		Expect(history.Proposed.CommitStatuses[0].Key).To(Equal("gate"))
		Expect(history.Proposed.CommitStatuses[0].Description).To(Equal("proposed description"))
	})
})

var _ = Describe("commitNotInClone", func() {
	DescribeTable("matches only a commit git could not resolve",
		func(msg string, want bool) {
			var err error
			if msg != "" {
				err = fmt.Errorf("%s", msg)
			}
			Expect(commitNotInClone(err)).To(Equal(want))
		},
		Entry("no error", "", false),
		Entry("missing object", "fatal: Not a valid object name abc", true),
		Entry("missing commit after a partial-clone fetch", "fatal: Not a valid commit name abc", true),
		Entry("promisor remote does not have the commit", "fatal: git upload-pack: not our ref abc", true),
		Entry("some other git failure", "failed to start git command: executable file not found", false),
	)
})

var _ = Describe("skipPullRequestAfterRevert", func() {
	const proposedDry = "3333333333333333333333333333333333333333"

	reconcilerWith := func(objs ...ctrlclient.Object) *ChangeTransferPolicyReconciler {
		c := ctrlfake.NewClientBuilder().WithScheme(k8sClient.Scheme()).WithObjects(objs...).Build()
		return &ChangeTransferPolicyReconciler{Client: c, Recorder: events.NewFakeRecorder(100)}
	}

	It("blocks without touching git while a RestoreActiveCommit holds the policy (G1′)", func() {
		ctx := context.Background()
		ctp := &promoterv1alpha1.ChangeTransferPolicy{
			Name:      utils.ChangeTransferPolicyNameForEnvironment("skip-ps", "environment/dev"),
			Namespace: "default",
			Spec:      promoterv1alpha1.ChangeTransferPolicySpec{ActiveBranch: "environment/dev"},
		}
		ctp.Status.Proposed.Dry.Sha = proposedDry
		// Never cloned. Reaching CommitIsAncestor or RestoreBlockState would fail this call.
		gitRepo := &promoterv1alpha1.GitRepository{Name: "repo", Namespace: "default"}
		gitOps := git.NewEnvironmentOperations(gitRepo, &localGitProvider{repoPath: "/nonexistent/skip-after-revert"}, "default/skip-after-revert-pending")
		rc := &promoterv1alpha1.RestoreActiveCommit{
			Name: "restore-dev", Namespace: "default",
			Spec: promoterv1alpha1.RestoreActiveCommitSpec{
				PromotionStrategyRef: promoterv1alpha1.ObjectReference{Name: "skip-ps"},
				Branch:               "environment/dev",
				Sha:                  "4444444444444444444444444444444444444444",
			},
		}

		gate, err := evaluateRevertGate(ctx, ctp, []promoterv1alpha1.RestoreActiveCommit{*rc}, nil, gitOps)
		Expect(err).NotTo(HaveOccurred())
		Expect(gate.pendingRevert).To(Equal(rc.Name))

		skip, err := reconcilerWith(rc).skipPullRequestAfterRevert(ctx, ctp, gate, gitOps)
		Expect(err).NotTo(HaveOccurred())
		Expect(skip).To(BeTrue())
	})

	// A pull request opened for the blocked dry SHA before the restore stays open (the restore only stops
	// new ones from being opened). Releasing the restore lifts the auto-merge hold, but it must not let
	// that pull request merge the version the restore rolled back.
	It("does not auto-merge an open pull request for the blocked dry SHA after the restore is released", func() {
		ctx := context.Background()
		ctp := &promoterv1alpha1.ChangeTransferPolicy{
			Name:      utils.ChangeTransferPolicyNameForEnvironment("merge-ps", "environment/dev"),
			Namespace: "default",
			Labels:    map[string]string{promoterv1alpha1.PromotionStrategyLabel: "merge-ps"},
			Spec: promoterv1alpha1.ChangeTransferPolicySpec{
				ActiveBranch: "environment/dev",
				AutoMerge:    ptr.To(true),
			},
		}
		ctp.Status.Proposed.Dry.Sha = proposedDry
		pr := &promoterv1alpha1.PullRequest{
			Name:      "merge-ps-dev",
			Namespace: "default",
			Labels: map[string]string{
				promoterv1alpha1.PromotionStrategyLabel:    utils.KubeSafeLabel("merge-ps"),
				promoterv1alpha1.ChangeTransferPolicyLabel: utils.KubeSafeLabel(ctp.Name),
				promoterv1alpha1.EnvironmentLabel:          utils.KubeSafeLabel("environment/dev"),
			},
			Spec: promoterv1alpha1.PullRequestSpec{State: promoterv1alpha1.PullRequestOpen},
		}
		pr.Status.State = promoterv1alpha1.PullRequestOpen
		pr.Status.ID = "1"
		r := reconcilerWith(pr)
		gate := revertGate{isRestore: true, unblocked: true, blockedDryShas: []string{proposedDry}}

		merged, err := r.mergePullRequests(ctx, ctp, gate)
		Expect(err).NotTo(HaveOccurred())
		Expect(merged).To(BeNil())
		got := &promoterv1alpha1.PullRequest{}
		Expect(r.Get(ctx, ctrlclient.ObjectKeyFromObject(pr), got)).To(Succeed())
		Expect(got.Spec.State).To(Equal(promoterv1alpha1.PullRequestOpen))
	})

	// The ancestor decision and the restore marker both come from the clone. parentSha is an
	// ancestor of activeSha; sideSha is not. A status body that merely contains the trailer is
	// not a restore: the marker is the history note, then the commit trailers.
	Context("when the active tip is read from git", func() {
		var (
			ctx       context.Context
			bareDir   string
			workDir   string
			branch    string
			parentSha string
			activeSha string
			sideSha   string
			ctp       *promoterv1alpha1.ChangeTransferPolicy
			gitOps    *git.EnvironmentOperations
		)

		mustRunGit := func(dir string, args ...string) string {
			GinkgoHelper()
			out, err := runGitCmd(ctx, dir, args...)
			Expect(err).NotTo(HaveOccurred())
			return strings.TrimSpace(out)
		}

		gateFromGit := func() revertGate {
			GinkgoHelper()
			state, err := gitOps.RestoreBlockState(ctx, ctp.Status.Active.Hydrated.Sha, ctp.Spec.ActiveBranch, ctp.Spec.ActivePath, "")
			Expect(err).NotTo(HaveOccurred())
			return revertGate{
				isRestore:      state.IsRestore,
				unblocked:      state.Unblocked,
				blockedDryShas: state.BlockedDryShas,
			}
		}

		BeforeEach(func() {
			ctx = context.Background()
			var err error
			bareDir, err = os.MkdirTemp("", "skip-revert-bare-*")
			Expect(err).NotTo(HaveOccurred())
			mustRunGit(bareDir, "init", "--bare")

			workDir, err = os.MkdirTemp("", "skip-revert-work-*")
			Expect(err).NotTo(HaveOccurred())
			mustRunGit(workDir, "clone", bareDir, ".")
			mustRunGit(workDir, "config", "user.name", "Test User")
			mustRunGit(workDir, "config", "user.email", "test@example.com")
			mustRunGit(workDir, "config", "commit.gpgsign", "false")

			Expect(os.WriteFile(path.Join(workDir, "file.txt"), []byte("parent"), 0o644)).To(Succeed())
			mustRunGit(workDir, "add", "-A")
			mustRunGit(workDir, "commit", "-m", "parent")
			parentSha = mustRunGit(workDir, "rev-parse", "HEAD")
			branch = mustRunGit(workDir, "rev-parse", "--abbrev-ref", "HEAD")

			mustRunGit(workDir, "checkout", "-b", "side")
			Expect(os.WriteFile(path.Join(workDir, "file.txt"), []byte("side"), 0o644)).To(Succeed())
			mustRunGit(workDir, "add", "-A")
			mustRunGit(workDir, "commit", "-m", "side")
			sideSha = mustRunGit(workDir, "rev-parse", "HEAD")

			mustRunGit(workDir, "checkout", branch)
			Expect(os.WriteFile(path.Join(workDir, "file.txt"), []byte("active"), 0o644)).To(Succeed())
			mustRunGit(workDir, "add", "-A")
			mustRunGit(workDir, "commit", "-m", "active")
			activeSha = mustRunGit(workDir, "rev-parse", "HEAD")

			mustRunGit(workDir, "push", "-u", "origin", branch)
			mustRunGit(workDir, "push", "origin", "side")

			gitRepo := &promoterv1alpha1.GitRepository{
				Name: "skip-revert-repo", Namespace: "default",
				Spec: promoterv1alpha1.GitRepositorySpec{
					Fake: &promoterv1alpha1.FakeRepo{Owner: "test-owner", Name: "skip-revert-repo"},
				},
			}
			gitOps = git.NewEnvironmentOperations(gitRepo, &localGitProvider{repoPath: bareDir}, "default/skip-revert-"+activeSha)
			Expect(gitOps.CloneRepo(ctx)).To(Succeed())
			Expect(gitOps.FetchBranch(ctx, branch)).To(Succeed())
			Expect(gitOps.FetchBranch(ctx, "side")).To(Succeed())
			Expect(gitOps.FetchNotes(ctx)).To(Succeed())

			ctp = &promoterv1alpha1.ChangeTransferPolicy{
				Name:      utils.ChangeTransferPolicyNameForEnvironment("skip-ps", branch),
				Namespace: "default",
				Spec:      promoterv1alpha1.ChangeTransferPolicySpec{ActiveBranch: branch},
			}
			ctp.Status.Active.Hydrated.Sha = activeSha
			ctp.Status.Proposed.Hydrated.Sha = parentSha
			ctp.Status.Proposed.Dry.Sha = proposedDry
		})

		AfterEach(func() {
			if gitOps != nil {
				_ = gitOps.RemoveClone()
			}
			_ = os.RemoveAll(bareDir)
			_ = os.RemoveAll(workDir)
		})

		pushNote := func(sha, payload string) {
			GinkgoHelper()
			mustRunGit(workDir, "notes", "--ref="+git.PromoterHistoryNotesRef, "add", "-f", "-m", payload, sha)
			mustRunGit(workDir, "push", "origin", git.PromoterHistoryNotesRef)
			Expect(gitOps.FetchNotes(ctx)).To(Succeed())
		}

		It("does not skip when the active tip is an ordinary commit, even if proposed is already contained", func() {
			skip, err := reconcilerWith().skipPullRequestAfterRevert(ctx, ctp, gateFromGit(), gitOps)
			Expect(err).NotTo(HaveOccurred())
			Expect(skip).To(BeFalse())
		})

		It("ignores a restore trailer in the status body when the commit itself is not a restore", func() {
			ctp.Status.Active.Hydrated.Body = constants.TrailerRestoredFrom + ": " + parentSha
			skip, err := reconcilerWith().skipPullRequestAfterRevert(ctx, ctp, gateFromGit(), gitOps)
			Expect(err).NotTo(HaveOccurred())
			Expect(skip).To(BeFalse())
		})

		It("skips when the history note marks the active tip as a restore and proposed is contained", func() {
			pushNote(activeSha, fmt.Sprintf(`{"%s":["%s"]}`, constants.TrailerRestoredFrom, parentSha))
			skip, err := reconcilerWith().skipPullRequestAfterRevert(ctx, ctp, gateFromGit(), gitOps)
			Expect(err).NotTo(HaveOccurred())
			Expect(skip).To(BeTrue())
		})

		It("does not skip a restore tip when proposed is not contained in active", func() {
			pushNote(activeSha, fmt.Sprintf(`{"%s":["%s"]}`, constants.TrailerRestoredFrom, parentSha))
			ctp.Status.Proposed.Hydrated.Sha = sideSha
			ctp.Status.Proposed.Dry.Sha = "6666666666666666666666666666666666666666"
			skip, err := reconcilerWith().skipPullRequestAfterRevert(ctx, ctp, gateFromGit(), gitOps)
			Expect(err).NotTo(HaveOccurred())
			Expect(skip).To(BeFalse())
		})

		It("falls back to commit message trailers when the active tip has no history note", func() {
			msg := fmt.Sprintf("Revert %s\n\n%s: %s\n", branch, constants.TrailerRestoredFrom, parentSha)
			mustRunGit(workDir, "commit", "--allow-empty", "-m", msg)
			restoreSha := mustRunGit(workDir, "rev-parse", "HEAD")
			mustRunGit(workDir, "push", "origin", "HEAD:"+branch)
			Expect(gitOps.FetchBranch(ctx, branch)).To(Succeed())

			ctp.Status.Active.Hydrated.Sha = restoreSha
			skip, err := reconcilerWith().skipPullRequestAfterRevert(ctx, ctp, gateFromGit(), gitOps)
			Expect(err).NotTo(HaveOccurred())
			Expect(skip).To(BeTrue())
		})

		It("trusts a history note without the restore marker over a commit message and status body that have it", func() {
			msg := fmt.Sprintf("Revert %s\n\n%s: %s\n", branch, constants.TrailerRestoredFrom, parentSha)
			mustRunGit(workDir, "commit", "--allow-empty", "-m", msg)
			restoreSha := mustRunGit(workDir, "rev-parse", "HEAD")
			mustRunGit(workDir, "push", "origin", "HEAD:"+branch)
			Expect(gitOps.FetchBranch(ctx, branch)).To(Succeed())
			pushNote(restoreSha, `{"`+constants.TrailerPullRequestID+`":["1"]}`)

			ctp.Status.Active.Hydrated.Sha = restoreSha
			ctp.Status.Active.Hydrated.Body = constants.TrailerRestoredFrom + ": " + parentSha
			skip, err := reconcilerWith().skipPullRequestAfterRevert(ctx, ctp, gateFromGit(), gitOps)
			Expect(err).NotTo(HaveOccurred())
			Expect(skip).To(BeFalse())
		})

		It("blocks the blocked dry SHA on a restore tip that lacks Promoter-restore-unblocked-at", func() {
			Expect(os.WriteFile(path.Join(workDir, "hydrator.metadata"), []byte(`{"drySha":"`+proposedDry+`"}`), 0o644)).To(Succeed())
			mustRunGit(workDir, "add", "-A")
			mustRunGit(workDir, "commit", "-m", "active with dry")
			// The restore changes content: an empty restore moves the branch off nothing and blocks no dry SHA.
			Expect(os.WriteFile(path.Join(workDir, "file.txt"), []byte("parent"), 0o644)).To(Succeed())
			mustRunGit(workDir, "add", "-A")
			mustRunGit(workDir, "commit", "-m", fmt.Sprintf("restore\n\n%s: %s\n", constants.TrailerRestoredFrom, parentSha))
			restoreSha := mustRunGit(workDir, "rev-parse", "HEAD")
			mustRunGit(workDir, "push", "origin", "HEAD:"+branch)
			Expect(gitOps.FetchBranch(ctx, branch)).To(Succeed())
			pushNote(restoreSha, fmt.Sprintf(`{"%s":["%s"]}`, constants.TrailerRestoredFrom, parentSha))

			ctp.Status.Active.Hydrated.Sha = restoreSha
			ctp.Status.Proposed.Hydrated.Sha = sideSha
			ctp.Status.Proposed.Dry.Sha = proposedDry

			gate := gateFromGit()
			Expect(gate.isRestore).To(BeTrue())
			Expect(gate.unblocked).To(BeFalse())
			Expect(gate.blockedDryShas).To(Equal([]string{proposedDry}))

			skip, err := reconcilerWith().skipPullRequestAfterRevert(ctx, ctp, gate, gitOps)
			Expect(err).NotTo(HaveOccurred())
			Expect(skip).To(BeTrue())
		})

		// The proposed hydrated commit (sideSha) is not in the active history, which is what a squash
		// promotion looks like: the active branch holds a new squash commit, not the proposed commit.
		// Releasing the hold must not let the dry SHA the restore moved off be proposed again.
		It("keeps blocking the blocked dry SHA after Promoter-restore-unblocked-at, even when proposed is not contained", func() {
			Expect(os.WriteFile(path.Join(workDir, "hydrator.metadata"), []byte(`{"drySha":"`+proposedDry+`"}`), 0o644)).To(Succeed())
			mustRunGit(workDir, "add", "-A")
			mustRunGit(workDir, "commit", "-m", "active with dry")
			// The restore changes content: an empty restore moves the branch off nothing and blocks no dry SHA.
			Expect(os.WriteFile(path.Join(workDir, "file.txt"), []byte("parent"), 0o644)).To(Succeed())
			mustRunGit(workDir, "add", "-A")
			mustRunGit(workDir, "commit", "-m", fmt.Sprintf("restore\n\n%s: %s\n", constants.TrailerRestoredFrom, parentSha))
			restoreSha := mustRunGit(workDir, "rev-parse", "HEAD")
			mustRunGit(workDir, "push", "origin", "HEAD:"+branch)
			Expect(gitOps.FetchBranch(ctx, branch)).To(Succeed())
			pushNote(restoreSha, fmt.Sprintf(`{"%s":["%s"],"%s":["2024-01-01T00:00:00Z"]}`,
				constants.TrailerRestoredFrom, parentSha, constants.TrailerRestoreUnblockedAt))

			ctp.Status.Active.Hydrated.Sha = restoreSha
			ctp.Status.Proposed.Hydrated.Sha = sideSha
			ctp.Status.Proposed.Dry.Sha = proposedDry

			gate := gateFromGit()
			Expect(gate.isRestore).To(BeTrue())
			Expect(gate.unblocked).To(BeTrue())

			skip, err := reconcilerWith().skipPullRequestAfterRevert(ctx, ctp, gate, gitOps)
			Expect(err).NotTo(HaveOccurred())
			Expect(skip).To(BeTrue())
		})
	})
})

// A rollback of activePath with a later commit on top that leaves activePath alone, as another app
// on a shared branch or a file outside activePath would. The rollback is still what the environment
// runs, so it is the commit every restore decision reads.
var _ = Describe("restore decisions under later commits that leave activePath alone", func() {
	var (
		ctx         context.Context
		bareDir     string
		workDir     string
		rollbackSha string
		tipSha      string
		ctp         *promoterv1alpha1.ChangeTransferPolicy
		gitOps      *git.EnvironmentOperations
	)

	mustRunGit := func(dir string, args ...string) string {
		GinkgoHelper()
		out, err := runGitCmd(ctx, dir, args...)
		Expect(err).NotTo(HaveOccurred())
		return strings.TrimSpace(out)
	}
	commitFile := func(name, content, message string) string {
		GinkgoHelper()
		Expect(os.MkdirAll(path.Dir(path.Join(workDir, name)), 0o755)).To(Succeed())
		Expect(os.WriteFile(path.Join(workDir, name), []byte(content), 0o644)).To(Succeed())
		mustRunGit(workDir, "add", "-A")
		mustRunGit(workDir, "commit", "-m", message)
		return mustRunGit(workDir, "rev-parse", "HEAD")
	}
	hasNote := func(sha string) bool {
		GinkgoHelper()
		_, err := runGitCmd(ctx, workDir, "notes", "--ref="+git.PromoterHistoryNotesRef, "show", sha)
		return err == nil
	}

	BeforeEach(func() {
		ctx = context.Background()
		gitOps = nil
		var err error
		bareDir, err = os.MkdirTemp("", "neutral-restore-bare-*")
		Expect(err).NotTo(HaveOccurred())
		mustRunGit(bareDir, "init", "--bare")
		workDir, err = os.MkdirTemp("", "neutral-restore-work-*")
		Expect(err).NotTo(HaveOccurred())
		mustRunGit(workDir, "clone", bareDir, ".")
		mustRunGit(workDir, "config", "user.name", "Test User")
		mustRunGit(workDir, "config", "user.email", "test@example.com")
		mustRunGit(workDir, "config", "commit.gpgsign", "false")
		mustRunGit(workDir, "checkout", "-b", "environment/dev")

		commitFile("app/version.txt", "v1\n", "app v1")
		commitFile("app/hydrator.metadata", `{"drySha":"`+strings.Repeat("b", 40)+`"}`, "app v2 metadata")
		commitFile("app/version.txt", "v2\n", "app v2")
		Expect(os.Remove(path.Join(workDir, "app", "hydrator.metadata"))).To(Succeed())
		rollbackSha = commitFile("app/version.txt", "v1\n", "roll app back to v1 outside Promoter")
		tipSha = commitFile("other/version.txt", "unrelated\n", "another app changes")
		mustRunGit(workDir, "push", "-u", "origin", "environment/dev")

		gitRepo := &promoterv1alpha1.GitRepository{
			Name: "neutral-restore-repo", Namespace: "default",
			Spec: promoterv1alpha1.GitRepositorySpec{
				Fake: &promoterv1alpha1.FakeRepo{Owner: "test-owner", Name: "neutral-restore-repo"},
			},
		}
		gitOps = git.NewEnvironmentOperations(gitRepo, &localGitProvider{repoPath: bareDir}, "default/neutral-restore-"+tipSha)
		Expect(gitOps.CloneRepo(ctx)).To(Succeed())
		Expect(gitOps.FetchBranch(ctx, "environment/dev")).To(Succeed())
		Expect(gitOps.FetchNotes(ctx)).To(Succeed())

		ctp = &promoterv1alpha1.ChangeTransferPolicy{
			Name:      utils.ChangeTransferPolicyNameForEnvironment("neutral-ps", "environment/dev"),
			Namespace: "default",
			Spec:      promoterv1alpha1.ChangeTransferPolicySpec{ActiveBranch: "environment/dev", ActivePath: "app"},
		}
		ctp.Status.Active.Hydrated.Sha = tipSha
	})

	AfterEach(func() {
		if gitOps != nil {
			_ = gitOps.RemoveClone()
		}
		_ = os.RemoveAll(bareDir)
		_ = os.RemoveAll(workDir)
	})

	It("marks the rollback, not the later commit, and holds it without any PromotionStrategy owner (D2, B1′)", func() {
		r := &ChangeTransferPolicyReconciler{
			Client:   ctrlfake.NewClientBuilder().WithScheme(k8sClient.Scheme()).Build(),
			Recorder: events.NewFakeRecorder(10),
		}
		gate, err := evaluateRevertGate(ctx, ctp, nil, nil, gitOps)
		Expect(err).NotTo(HaveOccurred())
		Expect(gate.isRestore).To(BeTrue())
		Expect(gate.restoreStatus().RestoreSha).To(Equal(rollbackSha))
		Expect(gate.restoreStatus().State).To(Equal(promoterv1alpha1.RestoreStateRestored))

		r.markRollbackInForce(ctx, ctp, gate, gitOps)
		mustRunGit(workDir, "fetch", "origin", "+"+git.PromoterHistoryNotesRef+":"+git.PromoterHistoryNotesRef)
		Expect(hasNote(rollbackSha)).To(BeTrue(), "the rollback carries the restore note")
		Expect(hasNote(tipSha)).To(BeFalse(), "the later commit is left alone")
	})

	// The note is only for history and the UI. Failing the reconcile on it would stop a pull request
	// for a new dry SHA from opening while the rollback is in force.
	It("reports a rollback it cannot mark as a Warning event and keeps the hold", func() {
		By("Making the remote reject every push")
		hook := path.Join(bareDir, "hooks", "pre-receive")
		Expect(os.MkdirAll(path.Dir(hook), 0o755)).To(Succeed())
		Expect(os.WriteFile(hook, []byte("#!/bin/sh\nexit 1\n"), 0o755)).To(Succeed())

		recorder := events.NewFakeRecorder(10)
		r := &ChangeTransferPolicyReconciler{
			Client:   ctrlfake.NewClientBuilder().WithScheme(k8sClient.Scheme()).Build(),
			Recorder: recorder,
		}
		gate, err := evaluateRevertGate(ctx, ctp, nil, nil, gitOps)
		Expect(err).NotTo(HaveOccurred())
		Expect(gate.isRestore).To(BeTrue())

		r.markRollbackInForce(ctx, ctp, gate, gitOps)
		Expect(recorder.Events).To(Receive(And(
			HavePrefix("Warning "+constants.RollbackMarkFailedReason),
			ContainSubstring(rollbackSha),
		)))
		Expect(recorder.Events).NotTo(Receive(), "no RollbackMarked event")

		By("Fetching notes as the next reconcile does: still held, still unmarked, so it tries again")
		Expect(gitOps.FetchNotes(ctx)).To(Succeed())
		gate, err = evaluateRevertGate(ctx, ctp, nil, nil, gitOps)
		Expect(err).NotTo(HaveOccurred())
		Expect(gate.restoreStatus().State).To(Equal(promoterv1alpha1.RestoreStateRestored))
		Expect(gate.state.Marked).To(BeFalse())
	})

	It("does not hold a rollback that is the merge commit of a merged pull request whose note is pending (N1)", func() {
		ctp.Status.Active.Hydrated.Sha = rollbackSha
		state, err := restoreState(ctx, ctp, []string{"", rollbackSha}, gitOps)
		Expect(err).NotTo(HaveOccurred())
		Expect(state).To(Equal(git.RestoreBlock{}))

		By("Backfilling from a later commit that changed app, which would otherwise annotate the rollback")
		laterTip := commitFile("app/version.txt", "v3\n", "app v3")
		mustRunGit(workDir, "push", "origin", "environment/dev")
		Expect(gitOps.FetchBranch(ctx, "environment/dev")).To(Succeed())
		marked, err := gitOps.BackfillRestoreNotes(ctx, laterTip, "environment/dev", "app", rollbackSha)
		Expect(err).NotTo(HaveOccurred())
		Expect(marked).To(BeZero())
		// Nothing was written, so the notes ref may not exist on the remote at all.
		_, _ = runGitCmd(ctx, workDir, "fetch", "origin", "+"+git.PromoterHistoryNotesRef+":"+git.PromoterHistoryNotesRef)
		Expect(hasNote(rollbackSha)).To(BeFalse())
	})

	It("annotates that rollback from a later commit when it is not a known promotion (B1′)", func() {
		// Different content from the N1 spec: backfill remembers each (tip, path) it finished, and
		// identical commits made within the same second share a SHA.
		laterTip := commitFile("app/version.txt", "v4\n", "app v4")
		mustRunGit(workDir, "push", "origin", "environment/dev")
		Expect(gitOps.FetchBranch(ctx, "environment/dev")).To(Succeed())
		marked, err := gitOps.BackfillRestoreNotes(ctx, laterTip, "environment/dev", "app")
		Expect(err).NotTo(HaveOccurred())
		Expect(marked).To(Equal(1))
		mustRunGit(workDir, "fetch", "origin", "+"+git.PromoterHistoryNotesRef+":"+git.PromoterHistoryNotesRef)
		Expect(hasNote(rollbackSha)).To(BeTrue())
	})

	// A → B → A where B's hydrator.metadata is unreadable, and the proposed branch renders A: the tip is
	// that promotion being merged, so B's metadata is never needed and must not fail the gate.
	It("does not read the moved-off metadata of a tip that has the proposed commit's content", func() {
		commitFile("app/hydrator.metadata", "not json", "app v3 metadata")
		commitFile("app/version.txt", "v3\n", "app v3")
		Expect(os.Remove(path.Join(workDir, "app", "hydrator.metadata"))).To(Succeed())
		tip := commitFile("app/version.txt", "v1\n", "promote v1 again")
		mustRunGit(workDir, "push", "origin", "environment/dev")
		Expect(gitOps.FetchBranch(ctx, "environment/dev")).To(Succeed())

		ctp.Status.Active.Hydrated.Sha = tip
		ctp.Status.Proposed.Hydrated.Sha = rollbackSha
		state, err := restoreState(ctx, ctp, []string{ctp.Status.Proposed.Hydrated.Sha}, gitOps)
		Expect(err).NotTo(HaveOccurred())
		Expect(state).To(Equal(git.RestoreBlock{}))
	})

	// A fast-forward promotion (GitLab, for example) makes the active tip the proposed commit itself,
	// before Promoter has written its promotion-history note.
	It("does not hold a tip that is the proposed commit", func() {
		ctp.Status.Proposed.Hydrated.Sha = tipSha
		state, err := restoreState(ctx, ctp, []string{tipSha}, gitOps)
		Expect(err).NotTo(HaveOccurred())
		Expect(state).To(Equal(git.RestoreBlock{}))
	})
})

// Two policies can share a repository, tip and activePath. Only the first one to reconcile writes the
// backfilled notes, but both histories read them.
var _ = Describe("firstBackfillWake", func() {
	It("wakes each policy's history once per tip, whichever policy wrote the notes", func() {
		a := ctrlclient.ObjectKey{Namespace: "default", Name: "backfill-wake-a-" + randomString(8)}
		b := ctrlclient.ObjectKey{Namespace: "default", Name: "backfill-wake-b-" + randomString(8)}
		tip := strings.Repeat("a", 40)

		Expect(firstBackfillWake(a, tip)).To(BeTrue())
		Expect(firstBackfillWake(b, tip)).To(BeTrue(), "the policy that did not write the notes still wakes its history")
		Expect(firstBackfillWake(a, tip)).To(BeFalse())
		Expect(firstBackfillWake(b, tip)).To(BeFalse())
		Expect(firstBackfillWake(a, strings.Repeat("b", 40))).To(BeTrue(), "a new tip wakes again")
	})
})

var _ = Describe("setPullRequestState with a not-yet-reconciled successor PR", func() {
	It("clears the last-known PullRequest status instead of overwriting it with an all-empty one", func() {
		ctp := &promoterv1alpha1.ChangeTransferPolicy{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "stale-pr-status-ctp",
				Namespace: "default",
				Labels: map[string]string{
					promoterv1alpha1.PromotionStrategyLabel: "stale-pr-status-ps",
				},
			},
			Spec: promoterv1alpha1.ChangeTransferPolicySpec{
				ActiveBranch: "environment/development",
			},
			Status: promoterv1alpha1.ChangeTransferPolicyStatus{
				// Last-known status from the previous PR, which has since been merged/closed and
				// replaced by a new PR object below.
				PullRequest: &promoterv1alpha1.PullRequestCommonStatus{
					ID:    "41",
					State: promoterv1alpha1.PullRequestMerged,
				},
			},
		}

		// A brand new PullRequest was just created for this CTP. Its status hasn't been populated
		// by the PullRequest controller yet, so Status.ID/State/etc. are all still zero-valued -
		// this is the race window the bug lives in.
		pr := &promoterv1alpha1.PullRequest{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "stale-pr-status-pr",
				Namespace: ctp.Namespace,
				Labels: map[string]string{
					promoterv1alpha1.PromotionStrategyLabel:    utils.KubeSafeLabel(ctp.Labels[promoterv1alpha1.PromotionStrategyLabel]),
					promoterv1alpha1.ChangeTransferPolicyLabel: utils.KubeSafeLabel(ctp.Name),
					promoterv1alpha1.EnvironmentLabel:          utils.KubeSafeLabel(ctp.Spec.ActiveBranch),
				},
			},
			Spec: promoterv1alpha1.PullRequestSpec{
				State: promoterv1alpha1.PullRequestOpen,
			},
		}

		c := ctrlfake.NewClientBuilder().WithScheme(k8sClient.Scheme()).WithObjects(pr).Build()
		r := &ChangeTransferPolicyReconciler{Client: c, Recorder: events.NewFakeRecorder(10)}

		Expect(r.setPullRequestState(ctx, ctp)).To(Succeed())

		// Regression guard for kubernetes/kubernetes#135841: an all-empty PullRequestCommonStatus
		// (every field is omitempty) marshals to "{}" in the server-side-apply body, which
		// structured-merge turns into a JSON null on re-apply. Unlike status.proposed.dry (marked
		// +nullable), the CRD schema for status.pullRequest rejects a null value, so the apply is
		// rejected by the API server. The CTP must clear the field to nil - not copy the new PR's
		// still-empty status over the last-known one - so the apply stays valid until the
		// PullRequest controller populates the new PR's status (which re-triggers a CTP reconcile).
		Expect(ctp.Status.PullRequest).To(BeNil())
	})
})

var _ = Describe("setPullRequestState with a terminating PullRequest", func() {
	const mergeSha = "0123456789abcdef0123456789abcdef01234567"

	DescribeTable("enqueues the ChangeTransferPolicy only once the PullRequest's deletion outcome is recorded",
		func(state promoterv1alpha1.PullRequestState, mergedTargetSha string, wantEnqueue bool) {
			ctp := &promoterv1alpha1.ChangeTransferPolicy{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "terminating-pr-ctp",
					Namespace: "default",
					Labels: map[string]string{
						promoterv1alpha1.PromotionStrategyLabel: "terminating-pr-ps",
					},
				},
				Spec: promoterv1alpha1.ChangeTransferPolicySpec{
					ActiveBranch: "environment/development",
				},
				Status: promoterv1alpha1.ChangeTransferPolicyStatus{
					PullRequest: &promoterv1alpha1.PullRequestCommonStatus{ID: "7", State: promoterv1alpha1.PullRequestOpen},
				},
			}
			pr := &promoterv1alpha1.PullRequest{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "terminating-pr",
					Namespace: ctp.Namespace,
					Labels: map[string]string{
						promoterv1alpha1.PromotionStrategyLabel:    utils.KubeSafeLabel(ctp.Labels[promoterv1alpha1.PromotionStrategyLabel]),
						promoterv1alpha1.ChangeTransferPolicyLabel: utils.KubeSafeLabel(ctp.Name),
						promoterv1alpha1.EnvironmentLabel:          utils.KubeSafeLabel(ctp.Spec.ActiveBranch),
					},
					Finalizers:        []string{promoterv1alpha1.ChangeTransferPolicyPullRequestFinalizer},
					DeletionTimestamp: &metav1.Time{Time: time.Now()},
				},
				Status: promoterv1alpha1.PullRequestStatus{ID: "7", State: state, MergedTargetSha: mergedTargetSha},
			}

			c := ctrlfake.NewClientBuilder().WithScheme(k8sClient.Scheme()).WithObjects(pr).Build()
			var enqueued []string
			r := &ChangeTransferPolicyReconciler{Client: c, Recorder: events.NewFakeRecorder(10)}
			r.enqueueFunc = func(namespace, name string) { enqueued = append(enqueued, namespace+"/"+name) }

			Expect(r.setPullRequestState(ctx, ctp)).To(Succeed())

			// The status is copied either way: it is what handlePRFinalizerRemoval compares on the next reconcile.
			Expect(ctp.Status.PullRequest).NotTo(BeNil())
			Expect(ctp.Status.PullRequest.State).To(Equal(state))
			Expect(ctp.Status.PullRequest.MergedTargetSha).To(Equal(mergedTargetSha))
			if wantEnqueue {
				Expect(enqueued).To(Equal([]string{ctp.Namespace + "/" + ctp.Name}))
			} else {
				Expect(enqueued).To(BeEmpty())
			}
		},
		Entry("merged, merge commit SHA recorded", promoterv1alpha1.PullRequestMerged, mergeSha, true),
		Entry("closed", promoterv1alpha1.PullRequestClosed, "", true),
		Entry("unknown to the SCM", promoterv1alpha1.PullRequestUnknown, "", true),
		Entry("merged, merge commit SHA not read back from the SCM yet", promoterv1alpha1.PullRequestMerged, "", false),
		Entry("merged or closed, not read back from the SCM yet", promoterv1alpha1.PullRequestMergedOrClosed, "", false),
		Entry("still open on the SCM", promoterv1alpha1.PullRequestOpen, "", false),
	)
})
