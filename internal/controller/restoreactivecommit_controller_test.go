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
	"path/filepath"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"k8s.io/client-go/util/retry"

	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
	ctrlfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/git"
	promoterConditions "github.com/argoproj-labs/gitops-promoter/internal/types/conditions"
	"github.com/argoproj-labs/gitops-promoter/internal/types/constants"
	"github.com/argoproj-labs/gitops-promoter/internal/utils"
)

//go:embed testdata/RestoreActiveCommit.yaml
var testRestoreActiveCommitYAML string

var _ = Describe("RestoreActiveCommit Controller", func() {
	Context("When unmarshalling the test data", func() {
		It("should unmarshal the RestoreActiveCommit resource", func() {
			Expect(unmarshalYamlStrict(testRestoreActiveCommitYAML, &promoterv1alpha1.RestoreActiveCommit{})).To(Succeed())
		})
	})

	Context("When the PromotionStrategy does not exist", func() {
		It("reports the missing strategy on the Ready condition", func() {
			ctx := context.Background()
			name := "restore-missing-" + utils.KubeSafeUniqueName(randomString(10))
			rc := &promoterv1alpha1.RestoreActiveCommit{
				Name: name, Namespace: "default",
				Spec: promoterv1alpha1.RestoreActiveCommitSpec{
					PromotionStrategyRef: promoterv1alpha1.ObjectReference{Name: "does-not-exist"},
					Branch:               testBranchDevelopment,
					Sha:                  "abcdef1234567890abcdef1234567890abcdef12",
				},
			}
			Expect(k8sClient.Create(ctx, rc)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, rc) })

			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: "default"}, rc)).To(Succeed())
				cond := meta.FindStatusCondition(rc.Status.Conditions, string(promoterConditions.Ready))
				g.Expect(cond).NotTo(BeNil())
				g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
				g.Expect(cond.Message).To(ContainSubstring("does-not-exist"))
			}, constants.EventuallyTimeout).Should(Succeed())
		})
	})

	Context("When the branch is not on the PromotionStrategy", func() {
		It("reports the missing branch on the Ready condition", func() {
			ctx := context.Background()
			name := "restore-branch-" + utils.KubeSafeUniqueName(randomString(10))
			ps := promotionStrategyForRestore(name+"-ps", name+"-gr", testBranchStaging)
			Expect(k8sClient.Create(ctx, ps)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, ps) })

			rc := &promoterv1alpha1.RestoreActiveCommit{
				Name: name, Namespace: "default",
				Spec: promoterv1alpha1.RestoreActiveCommitSpec{
					PromotionStrategyRef: promoterv1alpha1.ObjectReference{Name: ps.Name},
					Branch:               testBranchDevelopment,
					Sha:                  "abcdef1234567890abcdef1234567890abcdef12",
				},
			}
			Expect(k8sClient.Create(ctx, rc)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, rc) })

			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: "default"}, rc)).To(Succeed())
				cond := meta.FindStatusCondition(rc.Status.Conditions, string(promoterConditions.Ready))
				g.Expect(cond).NotTo(BeNil())
				g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
				g.Expect(cond.Message).To(ContainSubstring(testBranchDevelopment))
				g.Expect(cond.Message).To(ContainSubstring(ps.Name))
			}, constants.EventuallyTimeout).Should(Succeed())
		})
	})

	Context("When the spec is updated", func() {
		It("rejects changes to spec.sha, spec.promotionStrategyRef, and spec.branch", func() {
			ctx := context.Background()
			name := "restore-immutable-" + utils.KubeSafeUniqueName(randomString(10))
			rc := &promoterv1alpha1.RestoreActiveCommit{
				Name: name, Namespace: "default",
				Spec: promoterv1alpha1.RestoreActiveCommitSpec{
					PromotionStrategyRef: promoterv1alpha1.ObjectReference{Name: "does-not-exist"},
					Branch:               testBranchDevelopment,
					Sha:                  "abcdef1234567890abcdef1234567890abcdef12",
				},
			}
			Expect(k8sClient.Create(ctx, rc)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, rc) })
			key := types.NamespacedName{Name: name, Namespace: "default"}

			// The controller patches ownerReferences and status right after create, so retry
			// resourceVersion conflicts until the update reaches the validation rule.
			updateSpec := func(mutate func(*promoterv1alpha1.RestoreActiveCommitSpec)) error {
				return retry.RetryOnConflict(retry.DefaultRetry, func() error {
					var live promoterv1alpha1.RestoreActiveCommit
					Expect(k8sClient.Get(ctx, key, &live)).To(Succeed())
					mutate(&live.Spec)
					if err := k8sClient.Update(ctx, &live); err != nil {
						return fmt.Errorf("update RestoreActiveCommit spec: %w", err)
					}
					return nil
				})
			}

			err := updateSpec(func(spec *promoterv1alpha1.RestoreActiveCommitSpec) {
				spec.Sha = "1234567890abcdef1234567890abcdef12345678"
			})
			Expect(err).To(MatchError(ContainSubstring("spec is immutable")))

			err = updateSpec(func(spec *promoterv1alpha1.RestoreActiveCommitSpec) {
				spec.PromotionStrategyRef.Name = "another-strategy"
			})
			Expect(err).To(MatchError(ContainSubstring("spec is immutable")))

			err = updateSpec(func(spec *promoterv1alpha1.RestoreActiveCommitSpec) {
				spec.Branch = testBranchStaging
			})
			Expect(err).To(MatchError(ContainSubstring("spec is immutable")))

			By("still allowing metadata changes")
			Eventually(func(g Gomega) {
				var live promoterv1alpha1.RestoreActiveCommit
				g.Expect(k8sClient.Get(ctx, key, &live)).To(Succeed())
				if live.Labels == nil {
					live.Labels = map[string]string{}
				}
				live.Labels["example"] = "value"
				g.Expect(k8sClient.Update(ctx, &live)).To(Succeed())
			}, constants.EventuallyTimeout).Should(Succeed())
		})
	})

	Context("When restoring an active branch", func() {
		It("pushes a restore commit, leaves the proposed branch in place, and deletes itself once the ChangeTransferPolicy records it (R8, R9, F2b)", func() {
			ctx := context.Background()
			name, scmSecret, scmProvider, gitRepo, _, ctp := changeTransferPolicyResources(ctx, "restore-active", "default")
			strategyName := name + "-ps"
			ctp.Name = utils.ChangeTransferPolicyNameForEnvironment(strategyName, testBranchDevelopment)
			ctp.Spec.ActiveBranch = testBranchDevelopment
			ctp.Spec.ProposedBranch = testBranchDevelopmentNext
			autoMerge := false
			ctp.Spec.AutoMerge = &autoMerge

			Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
			Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
			Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
			Expect(k8sClient.Create(ctx, ctp)).To(Succeed())
			DeferCleanup(func() {
				_ = k8sClient.Delete(ctx, ctp)
				_ = k8sClient.Delete(ctx, gitRepo)
				_ = k8sClient.Delete(ctx, scmProvider)
				_ = k8sClient.Delete(ctx, scmSecret)
			})

			gitPath, err := os.MkdirTemp("", "restore-active-commit-*")
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(func() { _ = os.RemoveAll(gitPath) })

			mustRun := func(args ...string) string {
				GinkgoHelper()
				out, err := runGitCmd(ctx, gitPath, args...)
				Expect(err).NotTo(HaveOccurred())
				return strings.TrimSpace(out)
			}

			mustRun("clone", testGitRepoCloneURL(gitRepo), ".")
			mustRun("config", "user.name", "testuser")
			mustRun("config", "user.email", "testemail@test.com")
			mustRun("config", "commit.gpgsign", "false")
			mustRun("checkout", testBranchDevelopment)

			Expect(os.WriteFile(path.Join(gitPath, "version.txt"), []byte("v1\n"), 0o644)).To(Succeed())
			mustRun("add", "version.txt")
			mustRun("commit", "-m", "version v1")
			v1Sha := mustRun("rev-parse", "HEAD")
			mustRun("push", "origin", "HEAD:refs/heads/"+testBranchDevelopment)
			mustRun("push", "origin", "HEAD:refs/heads/"+testBranchDevelopmentNext)

			note := `{"Pull-request-id":["9"],"Pull-request-merge-time":["2020-01-01T00:00:00Z"]}`
			mustRun("notes", "--ref="+git.PromoterHistoryNotesRef, "add", "-m", note, v1Sha)
			mustRun("push", "origin", git.PromoterHistoryNotesRef)

			activeDry := "5555555555555555555555555555555555555555"
			Expect(os.WriteFile(path.Join(gitPath, "version.txt"), []byte("v2\n"), 0o644)).To(Succeed())
			Expect(os.WriteFile(path.Join(gitPath, "hydrator.metadata"), []byte(`{"drySha":"`+activeDry+`"}`), 0o644)).To(Succeed())
			mustRun("add", "version.txt", "hydrator.metadata")
			mustRun("commit", "-m", "version v2")
			v2Sha := mustRun("rev-parse", "HEAD")
			mustRun("push", "origin", "HEAD:refs/heads/"+testBranchDevelopment)

			mustRun("checkout", "-B", testBranchDevelopmentNext, "origin/"+testBranchDevelopmentNext)
			Expect(os.WriteFile(path.Join(gitPath, "extra.txt"), []byte("keep\n"), 0o644)).To(Succeed())
			mustRun("add", "extra.txt")
			mustRun("commit", "-m", "proposed only")
			proposedTip := mustRun("rev-parse", "HEAD")
			mustRun("push", "origin", "HEAD:refs/heads/"+testBranchDevelopmentNext)

			ps := promotionStrategyForRestore(strategyName, gitRepo.Name, testBranchDevelopment)
			Expect(k8sClient.Create(ctx, ps)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, ps) })

			rcName := name + "-rc"
			rc := &promoterv1alpha1.RestoreActiveCommit{
				Name: rcName, Namespace: "default",
				Spec: promoterv1alpha1.RestoreActiveCommitSpec{
					PromotionStrategyRef: promoterv1alpha1.ObjectReference{Name: strategyName},
					Branch:               testBranchDevelopment,
					Sha:                  v1Sha,
				},
			}
			Expect(k8sClient.Create(ctx, rc)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, rc) })

			// The finalizers and the owner reference are not checked here: the object restores and deletes
			// itself, so a poll can miss it. See "has both finalizers and the owner reference before any
			// git work".
			waitRestoreActiveCommitGone(ctx, types.NamespacedName{Name: rcName, Namespace: "default"})

			mustRun("fetch", "origin", testBranchDevelopment, testBranchDevelopmentNext)
			mustRun("fetch", "origin", "+"+git.PromoterHistoryNotesRef+":"+git.PromoterHistoryNotesRef)

			activeSha := mustRun("rev-parse", "origin/"+testBranchDevelopment)
			Expect(activeSha).NotTo(Equal(v1Sha))
			Expect(mustRun("rev-parse", activeSha+"^")).To(Equal(v2Sha))
			Expect(mustRun("rev-parse", activeSha+"^{tree}")).To(Equal(mustRun("rev-parse", v1Sha+"^{tree}")))
			Expect(mustRun("show", activeSha+":version.txt")).To(Equal("v1"))

			proposedSha := mustRun("rev-parse", "origin/"+testBranchDevelopmentNext)
			Expect(proposedSha).To(Equal(proposedTip))
			Expect(mustRun("show", proposedSha+":extra.txt")).To(Equal("keep"))

			rawNote := mustRun("notes", "--ref="+git.PromoterHistoryNotesRef, "show", activeSha)
			var got map[string][]string
			Expect(json.Unmarshal([]byte(rawNote), &got)).To(Succeed())
			Expect(got[constants.TrailerRestoredFrom]).To(Equal([]string{v1Sha}))
			Expect(got[constants.TrailerPullRequestID]).To(Equal([]string{"9"}))
			Expect(got[constants.TrailerPullRequestMergeTime]).To(Equal([]string{"2020-01-01T00:00:00Z"}))

			ctpKey := types.NamespacedName{Name: ctp.Name, Namespace: "default"}
			By("Recording the held restore on the ChangeTransferPolicy")
			Eventually(func(g Gomega) {
				var live promoterv1alpha1.ChangeTransferPolicy
				g.Expect(k8sClient.Get(ctx, ctpKey, &live)).To(Succeed())
				g.Expect(live.Status.Restore).NotTo(BeNil())
				g.Expect(live.Status.Restore.RestoreSha).To(Equal(activeSha))
				g.Expect(live.Status.Restore.RestoredFrom).To(Equal(v1Sha))
				g.Expect(live.Status.Restore.BlockedDryShas).To(ContainElement(activeDry))
				g.Expect(live.Status.Restore.State).To(Equal(promoterv1alpha1.RestoreStateRestored))
				g.Expect(live.Status.Restore.ReleasedAt).To(BeNil())
			}, constants.EventuallyTimeout).Should(Succeed())

			By("Releasing it with a ReleaseRestoredCommit, which stamps Promoter-restore-unblocked-at (R4′, X1, X3)")
			releaseRestore(ctx, strategyName)

			mustRun("fetch", "origin", "+"+git.PromoterHistoryNotesRef+":"+git.PromoterHistoryNotesRef)
			rawNote = mustRun("notes", "--ref="+git.PromoterHistoryNotesRef, "show", activeSha)
			Expect(json.Unmarshal([]byte(rawNote), &got)).To(Succeed())
			Expect(got[constants.TrailerRestoredFrom]).To(Equal([]string{v1Sha}))
			Expect(got[constants.TrailerRestoreUnblockedAt]).To(HaveLen(1))
			_, err = time.Parse(time.RFC3339, got[constants.TrailerRestoreUnblockedAt][0])
			Expect(err).NotTo(HaveOccurred())

			Eventually(func(g Gomega) {
				var live promoterv1alpha1.ChangeTransferPolicy
				g.Expect(k8sClient.Get(ctx, ctpKey, &live)).To(Succeed())
				g.Expect(live.Status.Restore).NotTo(BeNil())
				g.Expect(live.Status.Restore.State).To(Equal(promoterv1alpha1.RestoreStateReleased))
				g.Expect(live.Status.Restore.ReleasedAt).NotTo(BeNil())
				g.Expect(live.Status.Restore.BlockedDryShas).To(ContainElement(activeDry), "a release does not unblock the rolled-back dry SHA (G2)")
			}, constants.EventuallyTimeout).Should(Succeed())
		})

		It("writes nothing and deletes itself when its target is already the released restore in force (R6′)", func() {
			ctx := context.Background()
			name, scmSecret, scmProvider, gitRepo, _, ctp := changeTransferPolicyResources(ctx, "restore-released", "default")
			strategyName := name + "-ps"
			ctp.Name = utils.ChangeTransferPolicyNameForEnvironment(strategyName, testBranchDevelopment)
			ctp.Spec.ActiveBranch = testBranchDevelopment
			ctp.Spec.ProposedBranch = testBranchDevelopmentNext
			autoMerge := false
			ctp.Spec.AutoMerge = &autoMerge

			Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
			Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
			Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
			Expect(k8sClient.Create(ctx, ctp)).To(Succeed())
			DeferCleanup(func() {
				_ = k8sClient.Delete(ctx, ctp)
				_ = k8sClient.Delete(ctx, gitRepo)
				_ = k8sClient.Delete(ctx, scmProvider)
				_ = k8sClient.Delete(ctx, scmSecret)
			})

			gitPath, err := os.MkdirTemp("", "restore-released-*")
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(func() { _ = os.RemoveAll(gitPath) })

			mustRun := func(args ...string) string {
				GinkgoHelper()
				out, err := runGitCmd(ctx, gitPath, args...)
				Expect(err).NotTo(HaveOccurred())
				return strings.TrimSpace(out)
			}

			mustRun("clone", testGitRepoCloneURL(gitRepo), ".")
			mustRun("config", "user.name", "testuser")
			mustRun("config", "user.email", "testemail@test.com")
			mustRun("config", "commit.gpgsign", "false")
			mustRun("checkout", testBranchDevelopment)

			Expect(os.WriteFile(path.Join(gitPath, "version.txt"), []byte("v1\n"), 0o644)).To(Succeed())
			mustRun("add", "version.txt")
			mustRun("commit", "-m", "version v1")
			v1Sha := mustRun("rev-parse", "HEAD")
			mustRun("push", "origin", "HEAD:refs/heads/"+testBranchDevelopment)

			Expect(os.WriteFile(path.Join(gitPath, "version.txt"), []byte("v2\n"), 0o644)).To(Succeed())
			mustRun("add", "version.txt")
			mustRun("commit", "-m", "version v2")
			mustRun("push", "origin", "HEAD:refs/heads/"+testBranchDevelopment)

			// The tip is already this restore and already unblocked, the state a ChangeTransferPolicy
			// adopt can observe after a RestoreActiveCommit stamped the note and deleted itself.
			restoreSha := restoreActiveBranchViaGit(ctx, gitPath, testBranchDevelopment, v1Sha, true)
			unblockAt := time.Date(2026, 10, 2, 18, 0, 0, 0, time.UTC)
			unblockRestoreViaGit(ctx, gitPath, restoreSha, unblockAt)

			ps := promotionStrategyForRestore(strategyName, gitRepo.Name, testBranchDevelopment)
			Expect(k8sClient.Create(ctx, ps)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, ps) })

			rcName := name + "-rc"
			rc := &promoterv1alpha1.RestoreActiveCommit{
				Name: rcName, Namespace: "default",
				Spec: promoterv1alpha1.RestoreActiveCommitSpec{
					PromotionStrategyRef: promoterv1alpha1.ObjectReference{Name: strategyName},
					Branch:               testBranchDevelopment,
					Sha:                  v1Sha,
				},
			}
			Expect(k8sClient.Create(ctx, rc)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, rc) })

			By("Deleting the RestoreActiveCommit without rewriting the existing unblock stamp")
			Eventually(func(g Gomega) {
				err := k8sClient.Get(ctx, types.NamespacedName{Name: rcName, Namespace: "default"}, &promoterv1alpha1.RestoreActiveCommit{})
				g.Expect(errors.IsNotFound(err)).To(BeTrue())
			}, constants.EventuallyTimeout).Should(Succeed())

			mustRun("fetch", "origin", testBranchDevelopment)
			mustRun("fetch", "origin", "+"+git.PromoterHistoryNotesRef+":"+git.PromoterHistoryNotesRef)
			Expect(mustRun("rev-parse", "origin/"+testBranchDevelopment)).To(Equal(restoreSha))

			rawNote := mustRun("notes", "--ref="+git.PromoterHistoryNotesRef, "show", restoreSha)
			var got map[string][]string
			Expect(json.Unmarshal([]byte(rawNote), &got)).To(Succeed())
			Expect(got[constants.TrailerRestoredFrom]).To(Equal([]string{v1Sha}))
			Expect(got[constants.TrailerRestoreUnblockedAt]).To(Equal([]string{unblockAt.Format(time.RFC3339)}))
		})

		It("drops both finalizers when it is deleted and its ChangeTransferPolicy is gone (F3)", func() {
			ctx := context.Background()
			name, scmSecret, scmProvider, gitRepo, _, ctp := changeTransferPolicyResources(ctx, "restore-gone-ctp", "default")
			strategyName := name + "-ps"
			ctp.Name = utils.ChangeTransferPolicyNameForEnvironment(strategyName, testBranchDevelopment)
			ctp.Spec.ActiveBranch = testBranchDevelopment
			ctp.Spec.ProposedBranch = testBranchDevelopmentNext
			autoMerge := false
			ctp.Spec.AutoMerge = &autoMerge

			Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
			Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
			Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
			// The ChangeTransferPolicy is never created, so the RestoreActiveCommit cannot restore
			// anything: it adds both finalizers, then fails to resolve the policy.
			DeferCleanup(func() {
				_ = k8sClient.Delete(ctx, gitRepo)
				_ = k8sClient.Delete(ctx, scmProvider)
				_ = k8sClient.Delete(ctx, scmSecret)
			})

			gitPath, err := os.MkdirTemp("", "restore-gone-ctp-*")
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(func() { _ = os.RemoveAll(gitPath) })

			mustRun := func(args ...string) string {
				GinkgoHelper()
				out, err := runGitCmd(ctx, gitPath, args...)
				Expect(err).NotTo(HaveOccurred())
				return strings.TrimSpace(out)
			}
			mustRun("clone", testGitRepoCloneURL(gitRepo), ".")
			mustRun("config", "user.name", "testuser")
			mustRun("config", "user.email", "testemail@test.com")
			mustRun("config", "commit.gpgsign", "false")
			mustRun("checkout", testBranchDevelopment)
			Expect(os.WriteFile(path.Join(gitPath, "version.txt"), []byte("v1\n"), 0o644)).To(Succeed())
			mustRun("add", "version.txt")
			mustRun("commit", "-m", "version v1")
			v1Sha := mustRun("rev-parse", "HEAD")
			mustRun("push", "origin", "HEAD:refs/heads/"+testBranchDevelopment)

			Expect(os.WriteFile(path.Join(gitPath, "version.txt"), []byte("v2\n"), 0o644)).To(Succeed())
			mustRun("add", "version.txt")
			mustRun("commit", "-m", "version v2")
			v2Sha := mustRun("rev-parse", "HEAD")
			mustRun("push", "origin", "HEAD:refs/heads/"+testBranchDevelopment)

			ps := promotionStrategyForRestore(strategyName, gitRepo.Name, testBranchDevelopment)
			Expect(k8sClient.Create(ctx, ps)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, ps) })

			rc := &promoterv1alpha1.RestoreActiveCommit{
				Name: name + "-rc", Namespace: "default",
				Spec: promoterv1alpha1.RestoreActiveCommitSpec{
					PromotionStrategyRef: promoterv1alpha1.ObjectReference{Name: strategyName},
					Branch:               testBranchDevelopment,
					Sha:                  v1Sha,
				},
			}
			Expect(k8sClient.Create(ctx, rc)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, rc) })

			By("Seeing both finalizers")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: rc.Name, Namespace: "default"}, rc)).To(Succeed())
				g.Expect(rc.Finalizers).To(ContainElements(
					promoterv1alpha1.RestoreActiveCommitFinalizer, promoterv1alpha1.ChangeTransferPolicyRestoreFinalizer))
			}, constants.EventuallyTimeout).Should(Succeed())

			By("Deleting the RestoreActiveCommit, which drops the finalizer the missing policy would release and writes nothing (R5′)")
			Expect(k8sClient.Delete(ctx, rc)).To(Succeed())
			waitRestoreActiveCommitGone(ctx, types.NamespacedName{Name: rc.Name, Namespace: "default"})
			mustRun("fetch", "origin", testBranchDevelopment)
			Expect(mustRun("rev-parse", "origin/"+testBranchDevelopment)).To(Equal(v2Sha))
		})
		It("drops the policy's finalizer when it is deleted and the ChangeTransferPolicy that owns it is terminating", func() {
			ctx := context.Background()
			name, _, _, _, _, ctp := changeTransferPolicyResources(ctx, "restore-terminating-ctp", "default")
			strategyName := name + "-ps"
			ctp.Name = utils.ChangeTransferPolicyNameForEnvironment(strategyName, testBranchDevelopment)
			ctp.Spec.ActiveBranch = testBranchDevelopment
			ctp.Spec.ProposedBranch = testBranchDevelopmentNext
			ctp.Spec.AutoMerge = new(false)
			// Stands in for the foregroundDeletion finalizer: the policy stays, terminating, until its
			// dependents are gone. envtest runs no garbage collector.
			const holdFinalizer = "test.promoter.argoproj.io/hold"
			ctp.Finalizers = []string{holdFinalizer}
			ctpKey := types.NamespacedName{Name: ctp.Name, Namespace: "default"}

			// Its GitRepository is never created, so the policy's reconcile fails before it releases any
			// RestoreActiveCommit, and there is no PromotionStrategy, so nothing is restored.
			Expect(k8sClient.Create(ctx, ctp)).To(Succeed())
			DeferCleanup(func() {
				Eventually(func(g Gomega) {
					live := &promoterv1alpha1.ChangeTransferPolicy{}
					err := k8sClient.Get(ctx, ctpKey, live)
					if errors.IsNotFound(err) {
						return
					}
					g.Expect(err).NotTo(HaveOccurred())
					controllerutil.RemoveFinalizer(live, holdFinalizer)
					g.Expect(k8sClient.Update(ctx, live)).To(Succeed())
					_ = k8sClient.Delete(ctx, live)
				}, constants.EventuallyTimeout).Should(Succeed())
			})

			rc := &promoterv1alpha1.RestoreActiveCommit{
				ObjectMeta: metav1.ObjectMeta{
					Name: name + "-rc", Namespace: "default",
					OwnerReferences: []metav1.OwnerReference{{
						APIVersion:         promoterv1alpha1.GroupVersion.String(),
						Kind:               "ChangeTransferPolicy",
						Name:               ctp.Name,
						UID:                ctp.UID,
						Controller:         new(true),
						BlockOwnerDeletion: new(true),
					}},
				},
				Spec: promoterv1alpha1.RestoreActiveCommitSpec{
					PromotionStrategyRef: promoterv1alpha1.ObjectReference{Name: strategyName},
					Branch:               testBranchDevelopment,
					Sha:                  strings.Repeat("a", 40),
				},
			}
			rcKey := types.NamespacedName{Name: rc.Name, Namespace: "default"}
			Expect(k8sClient.Create(ctx, rc)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, rc) })

			By("Seeing both finalizers")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, rcKey, rc)).To(Succeed())
				g.Expect(rc.Finalizers).To(ContainElements(
					promoterv1alpha1.RestoreActiveCommitFinalizer, promoterv1alpha1.ChangeTransferPolicyRestoreFinalizer))
			}, constants.EventuallyTimeout).Should(Succeed())

			By("Recording a restore on it, so only a policy whose status has caught up can release it")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, rcKey, rc)).To(Succeed())
				rc.Status.ActiveSha = strings.Repeat("b", 40)
				g.Expect(k8sClient.Status().Update(ctx, rc)).To(Succeed())
			}, constants.EventuallyTimeout).Should(Succeed())

			By("Deleting the RestoreActiveCommit, which waits on the live policy")
			Expect(ctrlclient.IgnoreNotFound(k8sClient.Delete(ctx, rc))).To(Succeed())
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, rcKey, rc)).To(Succeed())
				g.Expect(rc.Finalizers).To(Equal([]string{promoterv1alpha1.ChangeTransferPolicyRestoreFinalizer}))
			}, constants.EventuallyTimeout).Should(Succeed())
			Consistently(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, rcKey, rc)).To(Succeed())
				g.Expect(rc.Finalizers).To(Equal([]string{promoterv1alpha1.ChangeTransferPolicyRestoreFinalizer}))
			}, 2*time.Second, 100*time.Millisecond).Should(Succeed())

			By("Deleting the policy, which stays terminating and wakes the RestoreActiveCommit")
			Expect(k8sClient.Delete(ctx, ctp)).To(Succeed())
			waitRestoreActiveCommitGone(ctx, rcKey)

			live := &promoterv1alpha1.ChangeTransferPolicy{}
			Expect(k8sClient.Get(ctx, ctpKey, live)).To(Succeed())
			Expect(live.DeletionTimestamp.IsZero()).To(BeFalse())
		})

		It("is released when it is deleted before it wrote anything, even though the policy cannot reach git", func() {
			ctx := context.Background()
			name, _, _, _, _, ctp := changeTransferPolicyResources(ctx, "restore-cancel-no-git", "default")
			strategyName := name + "-ps"
			ctp.Name = utils.ChangeTransferPolicyNameForEnvironment(strategyName, testBranchDevelopment)
			ctp.Spec.ActiveBranch = testBranchDevelopment
			ctp.Spec.ProposedBranch = testBranchDevelopmentNext
			ctp.Spec.AutoMerge = new(false)

			// Its GitRepository is never created, so every reconcile of the policy fails before it reads
			// git, and there is no PromotionStrategy, so nothing is restored.
			Expect(k8sClient.Create(ctx, ctp)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, ctp) })

			rc := &promoterv1alpha1.RestoreActiveCommit{
				ObjectMeta: metav1.ObjectMeta{Name: name + "-rc", Namespace: "default"},
				Spec: promoterv1alpha1.RestoreActiveCommitSpec{
					PromotionStrategyRef: promoterv1alpha1.ObjectReference{Name: strategyName},
					Branch:               testBranchDevelopment,
					Sha:                  strings.Repeat("a", 40),
				},
			}
			rcKey := types.NamespacedName{Name: rc.Name, Namespace: "default"}
			Expect(k8sClient.Create(ctx, rc)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, rc) })

			By("Seeing both finalizers")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, rcKey, rc)).To(Succeed())
				g.Expect(rc.Finalizers).To(ContainElements(
					promoterv1alpha1.RestoreActiveCommitFinalizer, promoterv1alpha1.ChangeTransferPolicyRestoreFinalizer))
			}, constants.EventuallyTimeout).Should(Succeed())

			By("Deleting the RestoreActiveCommit, which the live policy releases without git")
			Expect(k8sClient.Delete(ctx, rc)).To(Succeed())
			waitRestoreActiveCommitGone(ctx, rcKey)
		})

		It("has both finalizers and the owner reference before any git work", func() {
			ctx := context.Background()
			name, _, _, gitRepo, _, ctp := changeTransferPolicyResources(ctx, "restore-before-git", "default")
			strategyName := name + "-ps"
			ctp.Name = utils.ChangeTransferPolicyNameForEnvironment(strategyName, testBranchDevelopment)
			ctp.Spec.ActiveBranch = testBranchDevelopment
			ctp.Spec.ProposedBranch = testBranchDevelopmentNext
			ctp.Spec.AutoMerge = new(false)

			// The PromotionStrategy and the policy exist, so the RestoreActiveCommit resolves its policy.
			// Their GitRepository is never created, so the restore stops before it clones: the object
			// stays as it was when git work would have started.
			Expect(k8sClient.Create(ctx, ctp)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, ctp) })
			ps := promotionStrategyForRestore(strategyName, gitRepo.Name, testBranchDevelopment)
			Expect(k8sClient.Create(ctx, ps)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, ps) })

			rc := &promoterv1alpha1.RestoreActiveCommit{
				ObjectMeta: metav1.ObjectMeta{Name: name + "-rc", Namespace: "default"},
				Spec: promoterv1alpha1.RestoreActiveCommitSpec{
					PromotionStrategyRef: promoterv1alpha1.ObjectReference{Name: strategyName},
					Branch:               testBranchDevelopment,
					Sha:                  strings.Repeat("a", 40),
				},
			}
			rcKey := types.NamespacedName{Name: rc.Name, Namespace: "default"}
			Expect(k8sClient.Create(ctx, rc)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, rc) })

			By("Seeing both finalizers and the owner reference while nothing has been restored")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, rcKey, rc)).To(Succeed())
				g.Expect(rc.Finalizers).To(ContainElements(
					promoterv1alpha1.RestoreActiveCommitFinalizer, promoterv1alpha1.ChangeTransferPolicyRestoreFinalizer))
				g.Expect(rc.OwnerReferences).To(HaveLen(1))
				g.Expect(rc.OwnerReferences[0].Name).To(Equal(ctp.Name))
				g.Expect(rc.OwnerReferences[0].UID).To(Equal(ctp.UID))
				g.Expect(rc.OwnerReferences[0].Controller).To(HaveValue(BeTrue()))
				g.Expect(rc.Status.ActiveSha).To(BeEmpty())
			}, constants.EventuallyTimeout).Should(Succeed())

			By("Deleting the RestoreActiveCommit, which the live policy releases without git")
			Expect(k8sClient.Delete(ctx, rc)).To(Succeed())
			waitRestoreActiveCommitGone(ctx, rcKey)
		})
	})

	Context("When a PromotionStrategy owns the policy", func() {
		It("restores one environment after a real promotion and blocks the next one", func() {
			ctx := context.Background()
			s := setupRestoredPromotionStrategy()

			s.mustRun("fetch", "origin", testBranchDevelopment, testBranchDevelopmentNext)
			s.mustRun("fetch", "origin", "+"+git.PromoterHistoryNotesRef+":"+git.PromoterHistoryNotesRef)
			activeSha := s.mustRun("rev-parse", "origin/"+testBranchDevelopment)
			Expect(activeSha).To(Equal(s.restoreSha))
			Expect(s.mustRun("rev-parse", activeSha+"^")).To(Equal(s.rolledOff))
			Expect(s.mustRun("rev-parse", activeSha+"^{tree}")).To(Equal(s.mustRun("rev-parse", s.restoreTo+"^{tree}")))
			Expect(s.mustRun("rev-parse", "origin/"+testBranchDevelopmentNext)).To(Equal(s.proposedTip))

			rawNote := s.mustRun("notes", "--ref="+git.PromoterHistoryNotesRef, "show", activeSha)
			var got map[string][]string
			Expect(json.Unmarshal([]byte(rawNote), &got)).To(Succeed())
			Expect(got[constants.TrailerRestoredFrom]).To(Equal([]string{s.restoreTo}))
			Expect(got[constants.TrailerPullRequestID]).To(Equal(s.firstNote[constants.TrailerPullRequestID]))
			Expect(got[constants.TrailerPullRequestMergeTime]).To(Equal(s.firstNote[constants.TrailerPullRequestMergeTime]))

			By("Leaving no pull request open: the blocked dry SHA is already contained in active")
			prKey := s.developmentPRKey()
			Consistently(func(g Gomega) {
				err := k8sClient.Get(ctx, prKey, &promoterv1alpha1.PullRequest{})
				g.Expect(errors.IsNotFound(err)).To(BeTrue())
			}, 3*time.Second, 100*time.Millisecond).Should(Succeed())

			By("Hydrating a later dry SHA, which opens a development pull request but does not auto-merge")
			laterDrySha := s.hydrate("a later dry commit")
			var pr promoterv1alpha1.PullRequest
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, s.devKey, &s.ctpDev)).To(Succeed())
				g.Expect(s.ctpDev.Status.Proposed.Dry.Sha).To(Equal(laterDrySha))
				g.Expect(k8sClient.Get(ctx, prKey, &pr)).To(Succeed())
				g.Expect(pr.Status.State).To(Equal(promoterv1alpha1.PullRequestOpen))
			}, constants.EventuallyTimeout).Should(Succeed())

			Consistently(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, prKey, &pr)).To(Succeed())
				g.Expect(pr.Status.State).To(Equal(promoterv1alpha1.PullRequestOpen))
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: s.promotionStrategy.Name, Namespace: "default"}, s.promotionStrategy)).To(Succeed())
				expectPromotionStrategyActiveDry(g, s.promotionStrategy, s.drySha1, s.drySha2)
			}, 3*time.Second, 100*time.Millisecond).Should(Succeed())

			By("Releasing the restore so the later dry SHA can promote through every environment")
			releaseRestore(ctx, s.promotionStrategy.Name)

			s.mustRun("fetch", "origin", "+"+git.PromoterHistoryNotesRef+":"+git.PromoterHistoryNotesRef)
			rawNote = s.mustRun("notes", "--ref="+git.PromoterHistoryNotesRef, "show", activeSha)
			Expect(json.Unmarshal([]byte(rawNote), &got)).To(Succeed())
			Expect(got[constants.TrailerRestoreUnblockedAt]).To(HaveLen(1))

			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: s.promotionStrategy.Name, Namespace: "default"}, s.promotionStrategy)).To(Succeed())
				g.Expect(s.promotionStrategy.Status.Environments).To(HaveLen(3))
				for _, env := range s.promotionStrategy.Status.Environments {
					g.Expect(env.Active.Dry.Sha).To(Equal(laterDrySha))
				}
			}, constants.EventuallyTimeout).Should(Succeed())
		})
		It("does not promote the blocked dry SHA after the restore is released (G2, G4)", func() {
			ctx := context.Background()
			s := setupRestoredPromotionStrategy()

			By("Confirming the proposed branch is still the blocked dry SHA")
			Expect(k8sClient.Get(ctx, s.devKey, &s.ctpDev)).To(Succeed())
			Expect(s.ctpDev.Status.Proposed.Dry.Sha).To(Equal(s.drySha2))
			Expect(s.ctpDev.Status.Active.Dry.Sha).To(Equal(s.drySha1))

			By("Releasing the restore without hydrating a new proposed commit")
			releaseRestore(ctx, s.promotionStrategy.Name)

			By("Leaving that dry SHA unpromoted, because the proposed commit is already contained in the restore")
			prKey := s.developmentPRKey()
			Consistently(func(g Gomega) {
				err := k8sClient.Get(ctx, prKey, &promoterv1alpha1.PullRequest{})
				g.Expect(errors.IsNotFound(err)).To(BeTrue())
				g.Expect(k8sClient.Get(ctx, s.devKey, &s.ctpDev)).To(Succeed())
				g.Expect(s.ctpDev.Status.Proposed.Dry.Sha).To(Equal(s.drySha2))
				g.Expect(s.ctpDev.Status.Active.Dry.Sha).To(Equal(s.drySha1))
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: s.promotionStrategy.Name, Namespace: "default"}, s.promotionStrategy)).To(Succeed())
				expectPromotionStrategyActiveDry(g, s.promotionStrategy, s.drySha1, s.drySha2)
			}, 3*time.Second, 100*time.Millisecond).Should(Succeed())

			s.mustRun("fetch", "origin", testBranchDevelopment, testBranchDevelopmentNext)
			Expect(s.mustRun("rev-parse", "origin/"+testBranchDevelopment)).To(Equal(s.restoreSha))
			Expect(s.mustRun("rev-parse", "origin/"+testBranchDevelopmentNext)).To(Equal(s.proposedTip))
		})

		It("holds the environment when it restores the version the earlier restore rolled back, until it is released (D7)", func() {
			ctx := context.Background()
			s := setupRestoredPromotionStrategy()

			By("Restoring development to the second promotion, which the first restore moved off of")
			again := &promoterv1alpha1.RestoreActiveCommit{
				Name: s.promotionStrategy.Name + "-again", Namespace: "default",
				Spec: promoterv1alpha1.RestoreActiveCommitSpec{
					PromotionStrategyRef: promoterv1alpha1.ObjectReference{Name: s.promotionStrategy.Name},
					Branch:               testBranchDevelopment,
					Sha:                  s.rolledOff,
				},
			}
			Expect(k8sClient.Create(ctx, again)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, again) })

			By("Recording the restore, blocking the first promotion's dry SHA, and holding development")
			againKey := types.NamespacedName{Name: again.Name, Namespace: "default"}
			waitRestoreActiveCommitGone(ctx, againKey)
			var againSha string
			Eventually(func(g Gomega) {
				_, err := runGitCmd(ctx, s.gitPath, "fetch", "origin", testBranchDevelopment)
				g.Expect(err).NotTo(HaveOccurred())
				tip, err := runGitCmd(ctx, s.gitPath, "rev-parse", "origin/"+testBranchDevelopment)
				g.Expect(err).NotTo(HaveOccurred())
				againSha = strings.TrimSpace(tip)
				parent, err := runGitCmd(ctx, s.gitPath, "rev-parse", againSha+"^")
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(strings.TrimSpace(parent)).To(Equal(s.restoreSha))

				g.Expect(k8sClient.Get(ctx, s.devKey, &s.ctpDev)).To(Succeed())
				g.Expect(s.ctpDev.Status.Active.Hydrated.Sha).To(Equal(againSha))
				g.Expect(s.ctpDev.Status.Active.Dry.Sha).To(Equal(s.drySha2))
				g.Expect(s.ctpDev.Status.Restore).To(Equal(&promoterv1alpha1.ChangeTransferPolicyRestoreStatus{
					RestoreSha:     againSha,
					RestoredFrom:   s.rolledOff,
					BlockedDryShas: []string{s.drySha1},
					State:          promoterv1alpha1.RestoreStateRestored,
				}))
			}, constants.EventuallyTimeout).Should(Succeed())

			By("Opening but not auto-merging a later dry SHA while the restore holds development")
			laterDrySha := s.hydrate("a later dry commit")
			prKey := s.developmentPRKey()
			var pr promoterv1alpha1.PullRequest
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, s.devKey, &s.ctpDev)).To(Succeed())
				g.Expect(s.ctpDev.Status.Proposed.Dry.Sha).To(Equal(laterDrySha))
				g.Expect(k8sClient.Get(ctx, prKey, &pr)).To(Succeed())
				g.Expect(pr.Status.State).To(Equal(promoterv1alpha1.PullRequestOpen))
			}, constants.EventuallyTimeout).Should(Succeed())
			Consistently(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, prKey, &pr)).To(Succeed())
				g.Expect(pr.Status.State).To(Equal(promoterv1alpha1.PullRequestOpen))
			}, 3*time.Second, 100*time.Millisecond).Should(Succeed())

			By("Promoting the later dry SHA everywhere once the restore is released")
			releaseRestore(ctx, s.promotionStrategy.Name)
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: s.promotionStrategy.Name, Namespace: "default"}, s.promotionStrategy)).To(Succeed())
				g.Expect(s.promotionStrategy.Status.Environments).To(HaveLen(3))
				for _, env := range s.promotionStrategy.Status.Environments {
					g.Expect(env.Active.Dry.Sha).To(Equal(laterDrySha))
				}
			}, constants.EventuallyTimeout).Should(Succeed())
		})
	})
})

// restoredPromotionStrategy is a PromotionStrategy whose development environment has been promoted
// twice and then restored to the first promotion by a RestoreActiveCommit, which has since deleted
// itself. restoreSha is the restore commit. drySha2 is the dry SHA the restore moved off
// development; staging and production are still running it. The proposed branch was left in place,
// so it still carries drySha2 and that commit is an ancestor of the restore commit.
type restoredPromotionStrategy struct {
	ctpDev            promoterv1alpha1.ChangeTransferPolicy
	hydrate           func(message string) string
	promotionStrategy *promoterv1alpha1.PromotionStrategy
	mustRun           func(args ...string) string
	gitRepo           *promoterv1alpha1.GitRepository
	gitPath           string
	firstNote         map[string][]string
	restoreSha        string
	devKey            types.NamespacedName
	drySha1           string
	drySha2           string
	restoreTo         string
	rolledOff         string
	proposedTip       string
}

func (s restoredPromotionStrategy) developmentPRKey() types.NamespacedName {
	return types.NamespacedName{
		Name:      scmTarget.prName(s.gitRepo, s.ctpDev.Spec.ProposedBranch, s.ctpDev.Spec.ActiveBranch),
		Namespace: "default",
	}
}

func expectPromotionStrategyActiveDry(g Gomega, ps *promoterv1alpha1.PromotionStrategy, development, others string) {
	g.Expect(ps.Status.Environments).To(HaveLen(3))
	for _, env := range ps.Status.Environments {
		switch env.Branch {
		case testBranchDevelopment:
			g.Expect(env.Active.Dry.Sha).To(Equal(development))
		case testBranchStaging, testBranchProduction:
			g.Expect(env.Active.Dry.Sha).To(Equal(others))
		default:
			g.Expect(env.Branch).To(BeElementOf(testBranchDevelopment, testBranchStaging, testBranchProduction))
		}
	}
}

func setupRestoredPromotionStrategy() restoredPromotionStrategy {
	GinkgoHelper()
	ctx := context.Background()
	name, scmSecret, scmProvider, gitRepo, _, _, promotionStrategy := promotionStrategyResource(ctx, "restore-ps", "default")
	setupInitialTestGitRepoOnServer(ctx, gitRepo)

	Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
	Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
	Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
	declareDependentsSuccessfulGate(promotionStrategy)
	Expect(k8sClient.Create(ctx, promotionStrategy)).To(Succeed())
	createDependentsSuccessfulCommitStatus(ctx, promotionStrategy)
	DeferCleanup(func() {
		_ = k8sClient.Delete(ctx, promotionStrategy)
		_ = k8sClient.Delete(ctx, &promoterv1alpha1.DependentsSuccessfulCommitStatus{
			Name: promotionStrategy.Name, Namespace: "default",
		})
		_ = k8sClient.Delete(ctx, gitRepo)
		_ = k8sClient.Delete(ctx, scmProvider)
		_ = k8sClient.Delete(ctx, scmSecret)
	})

	ctpKey := func(branch string) types.NamespacedName {
		return types.NamespacedName{
			Name:      utils.ChangeTransferPolicyNameForEnvironment(promotionStrategy.Name, branch),
			Namespace: "default",
		}
	}
	devKey := ctpKey(testBranchDevelopment)
	stagingKey := ctpKey(testBranchStaging)
	prodKey := ctpKey(testBranchProduction)

	var ctpDev, ctpStaging, ctpProd promoterv1alpha1.ChangeTransferPolicy
	By("Waiting for the PromotionStrategy to create a ChangeTransferPolicy per environment")
	Eventually(func(g Gomega) {
		g.Expect(k8sClient.Get(ctx, devKey, &ctpDev)).To(Succeed())
		g.Expect(ctpDev.Spec.ActiveBranch).To(Equal(testBranchDevelopment))
		g.Expect(ctpDev.Spec.ProposedBranch).To(Equal(testBranchDevelopmentNext))
		g.Expect(ctpDev.OwnerReferences).To(HaveLen(1))
		g.Expect(ctpDev.OwnerReferences[0].Name).To(Equal(promotionStrategy.Name))
		g.Expect(ctpDev.OwnerReferences[0].Kind).To(Equal("PromotionStrategy"))
		g.Expect(k8sClient.Get(ctx, stagingKey, &ctpStaging)).To(Succeed())
		g.Expect(k8sClient.Get(ctx, prodKey, &ctpProd)).To(Succeed())
		g.Expect(ctpDev.Status.Active.Dry.Sha).NotTo(BeEmpty())
		g.Expect(ctpStaging.Status.Active.Dry.Sha).NotTo(BeEmpty())
		g.Expect(ctpProd.Status.Active.Dry.Sha).NotTo(BeEmpty())
	}, constants.EventuallyTimeout).Should(Succeed())

	gitPath, err := os.MkdirTemp("", "restore-ps-*")
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(func() { _ = os.RemoveAll(gitPath) })

	mustRun := func(args ...string) string {
		GinkgoHelper()
		out, err := runGitCmd(ctx, gitPath, args...)
		Expect(err).NotTo(HaveOccurred())
		return strings.TrimSpace(out)
	}
	mustRun("clone", testGitRepoCloneURL(gitRepo), ".")
	mustRun("config", "user.name", "testuser")
	mustRun("config", "user.email", "testemail@test.com")
	mustRun("config", "commit.gpgsign", "false")

	hydrate := func(message string) string {
		GinkgoHelper()
		dir, err := os.MkdirTemp("", "restore-ps-hydrate-*")
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { _ = os.RemoveAll(dir) })
		drySha, _ := makeChangeAndHydrateRepo(dir, gitRepo, message, "")
		return drySha
	}

	waitUntilActiveDry := func(drySha string) {
		GinkgoHelper()
		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(ctx, devKey, &ctpDev)).To(Succeed())
			g.Expect(ctpDev.Status.Active.Dry.Sha).To(Equal(drySha))
			g.Expect(k8sClient.Get(ctx, stagingKey, &ctpStaging)).To(Succeed())
			g.Expect(ctpStaging.Status.Active.Dry.Sha).To(Equal(drySha))
			g.Expect(k8sClient.Get(ctx, prodKey, &ctpProd)).To(Succeed())
			g.Expect(ctpProd.Status.Active.Dry.Sha).To(Equal(drySha))
		}, constants.EventuallyTimeout).Should(Succeed())
	}

	By("Promoting a first commit so the restore target carries a real history note")
	drySha1 := hydrate("first promotion")
	var restoreTo string
	var firstNote map[string][]string
	Eventually(func(g Gomega) {
		g.Expect(k8sClient.Get(ctx, devKey, &ctpDev)).To(Succeed())
		g.Expect(ctpDev.Status.Active.Dry.Sha).To(Equal(drySha1))
		restoreTo = ctpDev.Status.Active.Hydrated.Sha
		g.Expect(restoreTo).NotTo(BeEmpty())
		_, err := runGitCmd(ctx, gitPath, "fetch", "origin", testBranchDevelopment)
		g.Expect(err).NotTo(HaveOccurred())
		firstNote, err = fetchPromotionHistoryNote(ctx, gitPath, restoreTo)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(firstNote[constants.TrailerPullRequestID]).NotTo(BeEmpty())
		g.Expect(firstNote[constants.TrailerPullRequestMergeTime]).NotTo(BeEmpty())
	}, constants.EventuallyTimeout).Should(Succeed())
	waitUntilActiveDry(drySha1)

	By("Promoting a second commit, which is the dry SHA the restore will block")
	drySha2 := hydrate("second promotion")
	waitUntilActiveDry(drySha2)

	mustRun("fetch", "origin", testBranchDevelopment, testBranchDevelopmentNext)
	rolledOff := mustRun("rev-parse", "origin/"+testBranchDevelopment)
	proposedTip := mustRun("rev-parse", "origin/"+testBranchDevelopmentNext)
	Expect(k8sClient.Get(ctx, devKey, &ctpDev)).To(Succeed())
	Expect(ctpDev.Status.Active.Hydrated.Sha).To(Equal(rolledOff))
	Expect(rolledOff).NotTo(Equal(restoreTo))

	By("Restoring development to the first promotion")
	rc := &promoterv1alpha1.RestoreActiveCommit{
		Name: name + "-rc", Namespace: "default",
		Spec: promoterv1alpha1.RestoreActiveCommitSpec{
			PromotionStrategyRef: promoterv1alpha1.ObjectReference{Name: promotionStrategy.Name},
			Branch:               testBranchDevelopment,
			Sha:                  restoreTo,
		},
	}
	Expect(k8sClient.Create(ctx, rc)).To(Succeed())
	DeferCleanup(func() { _ = k8sClient.Delete(ctx, rc) })

	waitRestoreActiveCommitGone(ctx, types.NamespacedName{Name: rc.Name, Namespace: "default"})

	var restoreSha string
	Eventually(func(g Gomega) {
		g.Expect(k8sClient.Get(ctx, devKey, &ctpDev)).To(Succeed())
		g.Expect(ctpDev.Status.Restore).NotTo(BeNil())
		g.Expect(ctpDev.Status.Restore.RestoredFrom).To(Equal(restoreTo))
		g.Expect(ctpDev.Status.Restore.BlockedDryShas).To(Equal([]string{drySha2}))
		g.Expect(ctpDev.Status.Restore.State).To(Equal(promoterv1alpha1.RestoreStateRestored))
		restoreSha = ctpDev.Status.Restore.RestoreSha
		g.Expect(ctpDev.Status.Active.Hydrated.Sha).To(Equal(restoreSha))

		g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: promotionStrategy.Name, Namespace: "default"}, promotionStrategy)).To(Succeed())
		expectPromotionStrategyActiveDry(g, promotionStrategy, drySha1, drySha2)
		var devEnv *promoterv1alpha1.EnvironmentStatus
		for i := range promotionStrategy.Status.Environments {
			if promotionStrategy.Status.Environments[i].Branch == testBranchDevelopment {
				devEnv = &promotionStrategy.Status.Environments[i]
			}
		}
		g.Expect(devEnv).NotTo(BeNil())
		g.Expect(devEnv.Restore).To(Equal(ctpDev.Status.Restore), "the PromotionStrategy mirrors status.restore per environment")
	}, constants.EventuallyTimeout).Should(Succeed())

	return restoredPromotionStrategy{
		gitRepo:           gitRepo,
		gitPath:           gitPath,
		promotionStrategy: promotionStrategy,
		ctpDev:            ctpDev,
		devKey:            devKey,
		mustRun:           mustRun,
		hydrate:           hydrate,
		drySha1:           drySha1,
		drySha2:           drySha2,
		restoreTo:         restoreTo,
		firstNote:         firstNote,
		rolledOff:         rolledOff,
		proposedTip:       proposedTip,
		restoreSha:        restoreSha,
	}
}

// waitRestoreActiveCommitGone waits until the RestoreActiveCommit has finished: it deleted itself
// after recording its restore, and the ChangeTransferPolicy released its finalizer.
func waitRestoreActiveCommitGone(ctx context.Context, key types.NamespacedName) {
	GinkgoHelper()
	Eventually(func(g Gomega) {
		var live promoterv1alpha1.RestoreActiveCommit
		err := k8sClient.Get(ctx, key, &live)
		g.Expect(errors.IsNotFound(err)).To(BeTrue(), "RestoreActiveCommit %s still exists: finalizers %v, activeSha %q, conditions %v",
			key, live.Finalizers, live.Status.ActiveSha, live.Status.Conditions)
	}, constants.EventuallyTimeout).Should(Succeed())
}

// releaseRestore creates a ReleaseRestoredCommit for strategy's development environment and waits until it has deleted
// itself, which it does once the rollback in force carries Promoter-restore-unblocked-at (or there is
// nothing to release).
func releaseRestore(ctx context.Context, strategy string) {
	GinkgoHelper()
	rrc := &promoterv1alpha1.ReleaseRestoredCommit{
		Name: utils.KubeSafeUniqueName(strategy + "-release-" + randomString(5)), Namespace: "default",
		Spec: promoterv1alpha1.ReleaseRestoredCommitSpec{
			PromotionStrategyRef: promoterv1alpha1.ObjectReference{Name: strategy},
			Branch:               testBranchDevelopment,
		},
	}
	Expect(k8sClient.Create(ctx, rrc)).To(Succeed())
	DeferCleanup(func() { _ = k8sClient.Delete(ctx, rrc) })
	key := ctrlclient.ObjectKeyFromObject(rrc)
	Eventually(func(g Gomega) {
		var live promoterv1alpha1.ReleaseRestoredCommit
		err := k8sClient.Get(ctx, key, &live)
		g.Expect(errors.IsNotFound(err)).To(BeTrue(), "ReleaseRestoredCommit %s still exists: conditions %v", key, live.Status.Conditions)
	}, constants.EventuallyTimeout).Should(Succeed())
}

// promotionStrategyForRestore is a PromotionStrategy the RestoreActiveCommit controller can resolve, whose
// orderCommitStatusRef does not exist. The PromotionStrategy controller stops before it upserts a
// ChangeTransferPolicy, so a test can own that policy itself.
func promotionStrategyForRestore(name, repoName, branch string) *promoterv1alpha1.PromotionStrategy {
	return &promoterv1alpha1.PromotionStrategy{
		Name: name, Namespace: "default",
		Spec: promoterv1alpha1.PromotionStrategySpec{
			RepositoryReference: promoterv1alpha1.ObjectReference{Name: repoName},
			OrderCommitStatusRef: promoterv1alpha1.OrderCommitStatusRef{
				Group: promoterv1alpha1.SchemeGroupVersion.Group,
				Kind:  "DependentsSuccessfulCommitStatus",
				Name:  "missing-order-gate",
			},
			Environments: []promoterv1alpha1.Environment{{Branch: branch}},
		},
	}
}

//go:embed testdata/ReleaseRestoredCommit.yaml
var testReleaseRestoredCommitYAML string

var _ = Describe("ReleaseRestoredCommit Controller", func() {
	Context("When unmarshalling the test data", func() {
		It("should unmarshal the ReleaseRestoredCommit resource", func() {
			Expect(unmarshalYamlStrict(testReleaseRestoredCommitYAML, &promoterv1alpha1.ReleaseRestoredCommit{})).To(Succeed())
		})
	})

	Context("When the spec is updated", func() {
		It("rejects changes to spec.promotionStrategyRef and spec.branch", func() {
			ctx := context.Background()
			rrc := &promoterv1alpha1.ReleaseRestoredCommit{
				Name: "release-immutable-" + utils.KubeSafeUniqueName(randomString(10)), Namespace: "default",
				Spec: promoterv1alpha1.ReleaseRestoredCommitSpec{
					PromotionStrategyRef: promoterv1alpha1.ObjectReference{Name: "does-not-exist"},
					Branch:               testBranchDevelopment,
				},
			}
			Expect(k8sClient.Create(ctx, rrc)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, rrc) })
			err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
				var live promoterv1alpha1.ReleaseRestoredCommit
				Expect(k8sClient.Get(ctx, ctrlclient.ObjectKeyFromObject(rrc), &live)).To(Succeed())
				live.Spec.Branch = testBranchStaging
				if err := k8sClient.Update(ctx, &live); err != nil {
					return fmt.Errorf("update ReleaseRestoredCommit spec: %w", err)
				}
				return nil
			})
			Expect(err).To(MatchError(ContainSubstring("immutable")))
		})
	})

	Context("When no rollback is in force", func() {
		It("writes nothing and deletes itself (X3)", func() {
			ctx := context.Background()
			name, scmSecret, scmProvider, gitRepo, _, ctp := changeTransferPolicyResources(ctx, "release-nothing", "default")
			strategyName := name + "-ps"
			ctp.Name = utils.ChangeTransferPolicyNameForEnvironment(strategyName, testBranchDevelopment)
			ctp.Spec.ActiveBranch = testBranchDevelopment
			ctp.Spec.ProposedBranch = testBranchDevelopmentNext
			ctp.Spec.AutoMerge = new(false)
			Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
			Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
			Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
			Expect(k8sClient.Create(ctx, ctp)).To(Succeed())
			DeferCleanup(func() {
				_ = k8sClient.Delete(ctx, ctp)
				_ = k8sClient.Delete(ctx, gitRepo)
				_ = k8sClient.Delete(ctx, scmProvider)
				_ = k8sClient.Delete(ctx, scmSecret)
			})
			ps := promotionStrategyForRestore(strategyName, gitRepo.Name, testBranchDevelopment)
			Expect(k8sClient.Create(ctx, ps)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, ps) })

			gitPath, err := os.MkdirTemp("", "release-nothing-*")
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(func() { _ = os.RemoveAll(gitPath) })
			mustRun := func(args ...string) string {
				GinkgoHelper()
				out, err := runGitCmd(ctx, gitPath, args...)
				Expect(err).NotTo(HaveOccurred())
				return strings.TrimSpace(out)
			}
			mustRun("clone", testGitRepoCloneURL(gitRepo), ".")
			mustRun("config", "user.name", "testuser")
			mustRun("config", "user.email", "testemail@test.com")
			mustRun("config", "commit.gpgsign", "false")
			mustRun("checkout", testBranchDevelopment)
			Expect(os.WriteFile(path.Join(gitPath, "version.txt"), []byte("v1\n"), 0o644)).To(Succeed())
			mustRun("add", "version.txt")
			mustRun("commit", "-m", "version v1")
			tip := mustRun("rev-parse", "HEAD")
			mustRun("push", "origin", "HEAD:refs/heads/"+testBranchDevelopment)

			releaseRestore(ctx, strategyName)

			mustRun("fetch", "origin", testBranchDevelopment)
			Expect(mustRun("rev-parse", "origin/"+testBranchDevelopment)).To(Equal(tip))
			_, err = fetchPromotionHistoryNote(ctx, gitPath, tip)
			Expect(err).To(HaveOccurred(), "no promotion-history note should be written on a commit that is not a rollback")
		})
	})

	Context("When the request ended but could not be deleted", func() {
		It("does not release a rollback made since then", func() {
			ctx := context.Background()
			name, scmSecret, scmProvider, gitRepo, _, ctp := changeTransferPolicyResources(ctx, "release-ended", "default")
			strategyName := name + "-ps"
			ctp.Name = utils.ChangeTransferPolicyNameForEnvironment(strategyName, testBranchDevelopment)
			ctp.Spec.ActiveBranch = testBranchDevelopment
			ctp.Spec.ProposedBranch = testBranchDevelopmentNext
			ctp.Spec.AutoMerge = new(false)

			gitPath, err := os.MkdirTemp("", "release-ended-*")
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(func() { _ = os.RemoveAll(gitPath) })
			mustRun := func(args ...string) string {
				GinkgoHelper()
				out, err := runGitCmd(ctx, gitPath, args...)
				Expect(err).NotTo(HaveOccurred())
				return strings.TrimSpace(out)
			}
			mustRun("clone", testGitRepoCloneURL(gitRepo), ".")
			mustRun("config", "user.name", "testuser")
			mustRun("config", "user.email", "testemail@test.com")
			mustRun("config", "commit.gpgsign", "false")
			mustRun("checkout", testBranchDevelopment)
			for _, version := range []string{"v1", "v2", "v1"} {
				Expect(os.WriteFile(path.Join(gitPath, "version.txt"), []byte(version+"\n"), 0o644)).To(Succeed())
				mustRun("add", "version.txt")
				mustRun("commit", "-m", "version "+version)
			}
			rollback := mustRun("rev-parse", "HEAD")
			mustRun("push", "origin", "HEAD:refs/heads/"+testBranchDevelopment)

			for _, obj := range []ctrlclient.Object{scmSecret, scmProvider, gitRepo, ctp} {
				Expect(k8sClient.Create(ctx, obj)).To(Succeed())
				DeferCleanup(func() { _ = k8sClient.Delete(ctx, obj) })
			}
			expectHeld := func() {
				GinkgoHelper()
				Eventually(func(g Gomega) {
					var live promoterv1alpha1.ChangeTransferPolicy
					g.Expect(k8sClient.Get(ctx, ctrlclient.ObjectKeyFromObject(ctp), &live)).To(Succeed())
					g.Expect(live.Status.Restore).NotTo(BeNil())
					g.Expect(live.Status.Restore.RestoreSha).To(Equal(rollback))
					g.Expect(live.Status.Restore.State).To(Equal(promoterv1alpha1.RestoreStateRestored))
				}, constants.EventuallyTimeout).Should(Succeed())
			}
			expectHeld()

			By("Leaving a request that found nothing to release before the rollback was made")
			// Without its PromotionStrategy the request waits, which leaves time to put it in the state it
			// is in after its delete failed.
			rrc := &promoterv1alpha1.ReleaseRestoredCommit{
				ObjectMeta: metav1.ObjectMeta{Name: name + "-rrc", Namespace: "default"},
				Spec: promoterv1alpha1.ReleaseRestoredCommitSpec{
					PromotionStrategyRef: promoterv1alpha1.ObjectReference{Name: strategyName},
					Branch:               testBranchDevelopment,
				},
			}
			Expect(k8sClient.Create(ctx, rrc)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, rrc) })
			ended := rrc.DeepCopy()
			ended.Status.State = promoterv1alpha1.ReleaseStateNothingToRelease
			Expect(k8sClient.Status().Patch(ctx, ended, ctrlclient.MergeFrom(rrc))).To(Succeed())

			By("Letting the request be retried")
			ps := promotionStrategyForRestore(strategyName, gitRepo.Name, testBranchDevelopment)
			Expect(k8sClient.Create(ctx, ps)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, ps) })
			Eventually(func(g Gomega) {
				err := k8sClient.Get(ctx, ctrlclient.ObjectKeyFromObject(rrc), &promoterv1alpha1.ReleaseRestoredCommit{})
				g.Expect(errors.IsNotFound(err)).To(BeTrue(), "the request still exists")
			}, constants.EventuallyTimeout).Should(Succeed())

			note, err := fetchPromotionHistoryNote(ctx, gitPath, rollback)
			Expect(err).NotTo(HaveOccurred())
			Expect(note).NotTo(HaveKey(constants.TrailerRestoreUnblockedAt), "a request that had ended released a later rollback")
			expectHeld()
		})
	})

	Context("When the release cannot reach git", func() {
		It("is owned by its ChangeTransferPolicy, so a release that keeps failing is garbage-collected with the policy", func() {
			ctx := context.Background()
			name, _, _, _, _, ctp := changeTransferPolicyResources(ctx, "release-owner", "default")
			strategyName := name + "-ps"
			ctp.Name = utils.ChangeTransferPolicyNameForEnvironment(strategyName, testBranchDevelopment)
			ctp.Spec.ActiveBranch = testBranchDevelopment
			ctp.Spec.ProposedBranch = testBranchDevelopmentNext
			ctp.Spec.AutoMerge = new(false)

			// Its GitRepository is never created, so the release finds the policy and then fails before
			// it reads git, and stays in place.
			Expect(k8sClient.Create(ctx, ctp)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, ctp) })
			ps := promotionStrategyForRestore(strategyName, ctp.Spec.RepositoryReference.Name, testBranchDevelopment)
			Expect(k8sClient.Create(ctx, ps)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, ps) })

			rrc := &promoterv1alpha1.ReleaseRestoredCommit{
				ObjectMeta: metav1.ObjectMeta{Name: name + "-rrc", Namespace: "default"},
				Spec: promoterv1alpha1.ReleaseRestoredCommitSpec{
					PromotionStrategyRef: promoterv1alpha1.ObjectReference{Name: strategyName},
					Branch:               testBranchDevelopment,
				},
			}
			Expect(k8sClient.Create(ctx, rrc)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, rrc) })

			Eventually(func(g Gomega) {
				var live promoterv1alpha1.ReleaseRestoredCommit
				g.Expect(k8sClient.Get(ctx, ctrlclient.ObjectKeyFromObject(rrc), &live)).To(Succeed())
				g.Expect(live.OwnerReferences).To(HaveLen(1))
				g.Expect(live.OwnerReferences[0].Kind).To(Equal("ChangeTransferPolicy"))
				g.Expect(live.OwnerReferences[0].Name).To(Equal(ctp.Name))
				g.Expect(live.OwnerReferences[0].UID).To(Equal(ctp.UID))
				g.Expect(live.OwnerReferences[0].Controller).To(HaveValue(BeTrue()))
				ready := meta.FindStatusCondition(live.Status.Conditions, string(promoterConditions.Ready))
				g.Expect(ready).NotTo(BeNil())
				g.Expect(ready.Status).To(Equal(metav1.ConditionFalse))
				g.Expect(ready.Message).To(ContainSubstring(ctp.Spec.RepositoryReference.Name))
			}, constants.EventuallyTimeout).Should(Succeed())
		})
	})
})

// Two PromotionStrategies, one per application directory, share one active branch through
// spec.activePath. A restore of one of them must not restore or hold the other, and commits the
// other one puts on the branch must not end it.
var _ = Describe("Restore on a shared active branch", func() {
	const (
		activePathOne = "apps/app-one"
		activePathTwo = "apps/app-two"
		activeRef     = "origin/" + testBranchDevelopment
	)

	var (
		gitRepo              *promoterv1alpha1.GitRepository
		scmSecret            *v1.Secret
		scmProvider          *promoterv1alpha1.ScmProvider
		promotionStrategyOne promoterv1alpha1.PromotionStrategy
		promotionStrategyTwo promoterv1alpha1.PromotionStrategy
	)

	ctpName := func(ps *promoterv1alpha1.PromotionStrategy) string {
		return utils.KubeSafeUniqueName(utils.GetChangeTransferPolicyName(ps.Name, testBranchDevelopment))
	}

	getCTP := func(g Gomega, ps *promoterv1alpha1.PromotionStrategy) promoterv1alpha1.ChangeTransferPolicy {
		var ctp promoterv1alpha1.ChangeTransferPolicy
		g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: ctpName(ps), Namespace: ps.Namespace}, &ctp)).To(Succeed())
		return ctp
	}

	nudge := func() {
		enqueueCTP(promotionStrategyOne.Namespace, ctpName(&promotionStrategyOne))
		enqueueCTP(promotionStrategyTwo.Namespace, ctpName(&promotionStrategyTwo))
	}

	// activeTip fetches the active branch into gitPath and returns its tip.
	activeTip := func(g Gomega, gitPath string) string {
		GinkgoHelper()
		_, err := runGitCmd(ctx, gitPath, "fetch", "origin", testBranchDevelopment)
		g.Expect(err).NotTo(HaveOccurred())
		tip, err := runGitCmd(ctx, gitPath, "rev-parse", activeRef)
		g.Expect(err).NotTo(HaveOccurred())
		return strings.TrimSpace(tip)
	}

	// manifestAt returns an application's manifest at revision.
	manifestAt := func(g Gomega, gitPath, revision, activePath string) string {
		GinkgoHelper()
		manifest, err := gitShowPathAtRef(ctx, gitPath, revision, path.Join(activePath, "manifests-fake.yaml"))
		g.Expect(err).NotTo(HaveOccurred())
		return manifest
	}

	// hydrate makes a new dry commit for each application and hydrates it onto that application's
	// proposed branch. It returns the dry SHAs in the order given.
	hydrate := func(gitPath, version string, strategies ...*promoterv1alpha1.PromotionStrategy) []string {
		GinkgoHelper()
		drySHAs := make([]string, 0, len(strategies))
		targets := make([]BatchedHydrationTarget, 0, len(strategies))
		for _, ps := range strategies {
			drySha, err := makeDryCommit(ctx, gitPath, "dry "+ps.Spec.ActivePath+" "+version)
			Expect(err).NotTo(HaveOccurred())
			drySHAs = append(drySHAs, drySha)
			targets = append(targets, BatchedHydrationTarget{
				Branch:          path.Join(testBranchDevelopmentNext, ps.Spec.ActivePath),
				ActivePath:      ps.Spec.ActivePath,
				BootstrapBranch: testBranchDevelopment,
				DrySha:          drySha,
			})
		}
		Expect(hydrateEnvironmentsBatchedTargets(ctx, gitRepo, targets, "hydrate "+version, 0)).To(Succeed())
		return drySHAs
	}

	// promote hydrates a new version of the given applications and waits until each is on the
	// active branch. It returns the dry SHAs in the order given, and the active tip.
	promote := func(gitPath, version string, strategies ...*promoterv1alpha1.PromotionStrategy) (drySHAs []string, tip string) {
		GinkgoHelper()
		drySHAs = hydrate(gitPath, version, strategies...)
		Eventually(func(g Gomega) {
			nudge()
			tip = activeTip(g, gitPath)
			for i, ps := range strategies {
				g.Expect(getCTP(g, ps).Status.Active.Dry.Sha).To(Equal(drySHAs[i]))
				g.Expect(manifestAt(g, gitPath, tip, ps.Spec.ActivePath)).To(ContainSubstring(drySHAs[i]))
			}
		}, constants.EventuallyTimeout).Should(Succeed())
		return drySHAs, tip
	}

	BeforeEach(func() {
		var baseStrategy *promoterv1alpha1.PromotionStrategy
		_, scmSecret, scmProvider, gitRepo, _, _, baseStrategy = promotionStrategyResource(ctx, "shared-branch-restore", "default")
		setupInitialTestGitRepoForActivePath(ctx, gitRepo)

		Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
		Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
		Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())

		newStrategy := func(suffix, activePath string) promoterv1alpha1.PromotionStrategy {
			ps := baseStrategy.DeepCopy()
			ps.Name = baseStrategy.Name + suffix
			ps.Spec.ActivePath = activePath
			ps.Spec.Environments = []promoterv1alpha1.Environment{
				{Branch: testBranchDevelopment, AutoMerge: new(true)},
			}
			declareDependentsSuccessfulGate(ps)
			Expect(k8sClient.Create(ctx, ps)).To(Succeed())
			createDependentsSuccessfulCommitStatus(ctx, ps)
			return *ps
		}
		promotionStrategyOne = newStrategy("-app-one", activePathOne)
		promotionStrategyTwo = newStrategy("-app-two", activePathTwo)

		Eventually(func(g Gomega) {
			g.Expect(getCTP(g, &promotionStrategyOne).Spec.ProposedBranch).To(Equal(path.Join(testBranchDevelopmentNext, activePathOne)))
			g.Expect(getCTP(g, &promotionStrategyTwo).Spec.ProposedBranch).To(Equal(path.Join(testBranchDevelopmentNext, activePathTwo)))
		}, constants.EventuallyTimeout).Should(Succeed())
	})

	AfterEach(func() {
		Expect(ctrlclient.IgnoreNotFound(k8sClient.Delete(ctx, &promotionStrategyOne))).To(Succeed())
		Expect(ctrlclient.IgnoreNotFound(k8sClient.Delete(ctx, &promotionStrategyTwo))).To(Succeed())
		// The ordering gates have no owner reference, so deleting the strategies leaves them behind.
		for _, ps := range []*promoterv1alpha1.PromotionStrategy{&promotionStrategyOne, &promotionStrategyTwo} {
			Expect(ctrlclient.IgnoreNotFound(k8sClient.Delete(ctx, &promoterv1alpha1.DependentsSuccessfulCommitStatus{
				Name: ps.Spec.OrderCommitStatusRef.Name, Namespace: ps.Namespace,
			}))).To(Succeed())
		}
		Expect(ctrlclient.IgnoreNotFound(k8sClient.Delete(ctx, gitRepo))).To(Succeed())
		Expect(ctrlclient.IgnoreNotFound(k8sClient.Delete(ctx, scmProvider))).To(Succeed())
		Expect(ctrlclient.IgnoreNotFound(k8sClient.Delete(ctx, scmSecret))).To(Succeed())
	})

	It("restores and holds only its own PromotionStrategy, until a ReleaseRestoredCommit releases it under the other's commits (D1, D2, X1)", func() {
		gitPath, err := cloneTestRepo(ctx, gitRepo)
		Expect(err).NotTo(HaveOccurred())
		defer func() { _ = os.RemoveAll(gitPath) }()

		By("Promoting a first and then a second version of both applications")
		first, firstActive := promote(gitPath, "v1", &promotionStrategyOne, &promotionStrategyTwo)
		second, _ := promote(gitPath, "v2", &promotionStrategyOne, &promotionStrategyTwo)
		dryOneV1, dryTwoV2 := first[0], second[1]

		By("Restoring application one, and only application one, to the first version")
		restore := &promoterv1alpha1.RestoreActiveCommit{
			Name: utils.KubeSafeUniqueName(promotionStrategyOne.Name + "-restore"), Namespace: promotionStrategyOne.Namespace,
			Spec: promoterv1alpha1.RestoreActiveCommitSpec{
				PromotionStrategyRef: promoterv1alpha1.ObjectReference{Name: promotionStrategyOne.Name},
				Branch:               testBranchDevelopment,
				Sha:                  firstActive,
			},
		}
		Expect(k8sClient.Create(ctx, restore)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, restore) })
		restoreKey := ctrlclient.ObjectKeyFromObject(restore)

		waitRestoreActiveCommitGone(ctx, restoreKey)
		var restoreSha string
		Eventually(func(g Gomega) {
			nudge()
			restore := getCTP(g, &promotionStrategyOne).Status.Restore
			g.Expect(restore).NotTo(BeNil())
			g.Expect(restore.RestoredFrom).To(Equal(firstActive))
			g.Expect(restore.State).To(Equal(promoterv1alpha1.RestoreStateRestored))
			restoreSha = restore.RestoreSha
			g.Expect(restoreSha).NotTo(BeEmpty())
		}, constants.EventuallyTimeout).Should(Succeed())
		Expect(manifestAt(Default, gitPath, restoreSha, activePathOne)).To(ContainSubstring(dryOneV1))
		Expect(manifestAt(Default, gitPath, restoreSha, activePathTwo)).To(ContainSubstring(dryTwoV2))

		By("Reconciling both: application two is not restored or held")
		Consistently(func(g Gomega) {
			nudge()
			tip := activeTip(g, gitPath)
			g.Expect(manifestAt(g, gitPath, tip, activePathTwo)).To(ContainSubstring(dryTwoV2),
				"application two was rolled back on the active branch by commit %s", tip)
			g.Expect(getCTP(g, &promotionStrategyTwo).Status.Restore).To(BeNil())
			g.Expect(getCTP(g, &promotionStrategyOne).Status.Restore.State).To(Equal(promoterv1alpha1.RestoreStateRestored))
		}, 5*time.Second, 500*time.Millisecond).Should(Succeed())

		By("Promoting application two: application one's restore does not hold it")
		promote(gitPath, "v3", &promotionStrategyTwo)

		By("Hydrating application one: its new version is proposed but not auto-merged while the restore holds it")
		dryOneV3 := hydrate(gitPath, "v3", &promotionStrategyOne)[0]
		Eventually(func(g Gomega) {
			nudge()
			g.Expect(getCTP(g, &promotionStrategyOne).Status.Proposed.Dry.Sha).To(Equal(dryOneV3))
		}, constants.EventuallyTimeout).Should(Succeed())
		Consistently(func(g Gomega) {
			nudge()
			g.Expect(getCTP(g, &promotionStrategyOne).Status.Active.Dry.Sha).To(Equal(dryOneV1),
				"application two's promotion ended application one's restore")
			g.Expect(getCTP(g, &promotionStrategyOne).Status.Restore.RestoreSha).To(Equal(restoreSha))
		}, 5*time.Second, 500*time.Millisecond).Should(Succeed())

		By("Releasing application one, which stamps its restore commit rather than the tip, and then promotes its new version")
		releaseRestore(ctx, promotionStrategyOne.Name)
		note, err := fetchPromotionHistoryNote(ctx, gitPath, restoreSha)
		Expect(err).NotTo(HaveOccurred())
		Expect(note[constants.TrailerRestoreUnblockedAt]).To(HaveLen(1))
		Eventually(func(g Gomega) {
			nudge()
			g.Expect(getCTP(g, &promotionStrategyOne).Status.Active.Dry.Sha).To(Equal(dryOneV3))
		}, constants.EventuallyTimeout).Should(Succeed())
	})
})

// The same, against a local repository and the controller functions directly. Two applications share
// environment/development: firstSha holds the first version of both, the tip the second. Application
// one is then restored to firstSha.
var _ = Describe("Restore state on a shared active branch", func() {
	const (
		branch        = "environment/development"
		activePathOne = "apps/app-one"
		activePathTwo = "apps/app-two"
		dryOneV1      = "1111111111111111111111111111111111111111"
		dryOneV2      = "2222222222222222222222222222222222222222"
		dryOneV3      = "3333333333333333333333333333333333333333"
		dryTwoV1      = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		dryTwoV2      = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
		dryTwoV3      = "cccccccccccccccccccccccccccccccccccccccc"
	)

	var (
		localCtx   context.Context
		bareDir    string
		workDir    string
		firstSha   string
		restoreSha string
		gitOps     *git.EnvironmentOperations
	)

	mustRunGit := func(dir string, args ...string) string {
		GinkgoHelper()
		out, err := runGitCmd(localCtx, dir, args...)
		Expect(err).NotTo(HaveOccurred())
		return strings.TrimSpace(out)
	}

	// commitApp writes one application's manifest and hydrator.metadata and commits them.
	commitApp := func(activePath, drySha string) string {
		GinkgoHelper()
		dir := filepath.Join(workDir, filepath.FromSlash(activePath))
		Expect(os.MkdirAll(dir, 0o755)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(dir, "manifest.yaml"), []byte("drySha: "+drySha+"\n"), 0o644)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(dir, "hydrator.metadata"), fmt.Appendf(nil, `{"drySha":%q}`, drySha), 0o644)).To(Succeed())
		mustRunGit(workDir, "add", "-A")
		mustRunGit(workDir, "commit", "-m", "promote "+activePath+" "+drySha[:7])
		return mustRunGit(workDir, "rev-parse", "HEAD")
	}

	// pushOnTip makes commits on top of the active branch as it is on the remote (the restore commit
	// or later), pushes them, and returns the new tip.
	pushOnTip := func(commits func() string) string {
		GinkgoHelper()
		mustRunGit(workDir, "fetch", "origin", branch)
		mustRunGit(workDir, "reset", "-q", "--hard", "origin/"+branch)
		tip := commits()
		mustRunGit(workDir, "push", "origin", branch)
		Expect(gitOps.FetchBranch(localCtx, branch)).To(Succeed())
		return tip
	}

	policy := func(strategy, activePath, activeSha string) *promoterv1alpha1.ChangeTransferPolicy {
		ctp := &promoterv1alpha1.ChangeTransferPolicy{
			Name:      utils.ChangeTransferPolicyNameForEnvironment(strategy, branch),
			Namespace: "default",
			Spec:      promoterv1alpha1.ChangeTransferPolicySpec{ActiveBranch: branch, ActivePath: activePath},
		}
		ctp.Status.Active.Hydrated.Sha = activeSha
		return ctp
	}

	reconcilerWith := func(objs ...ctrlclient.Object) *ChangeTransferPolicyReconciler {
		return &ChangeTransferPolicyReconciler{
			Client:   ctrlfake.NewClientBuilder().WithScheme(k8sClient.Scheme()).WithObjects(objs...).Build(),
			Recorder: events.NewFakeRecorder(100),
		}
	}

	// restoreGate is the restore hold the ChangeTransferPolicy controller computes for ctp once no
	// RestoreActiveCommit holds it, so the answer comes from git.
	restoreGate := func(ctp *promoterv1alpha1.ChangeTransferPolicy) revertGate {
		GinkgoHelper()
		gate, err := evaluateRevertGate(localCtx, ctp, nil, nil, gitOps)
		Expect(err).NotTo(HaveOccurred())
		return gate
	}

	BeforeEach(func() {
		localCtx = context.Background()
		var err error
		bareDir, err = os.MkdirTemp("", "shared-branch-bare-*")
		Expect(err).NotTo(HaveOccurred())
		mustRunGit(bareDir, "init", "--bare")

		workDir, err = os.MkdirTemp("", "shared-branch-work-*")
		Expect(err).NotTo(HaveOccurred())
		mustRunGit(workDir, "clone", bareDir, ".")
		mustRunGit(workDir, "config", "user.name", "Test User")
		mustRunGit(workDir, "config", "user.email", "test@example.com")
		mustRunGit(workDir, "config", "commit.gpgsign", "false")
		mustRunGit(workDir, "checkout", "-b", branch)

		commitApp(activePathOne, dryOneV1)
		firstSha = commitApp(activePathTwo, dryTwoV1)
		commitApp(activePathOne, dryOneV2)
		commitApp(activePathTwo, dryTwoV2)
		mustRunGit(workDir, "push", "-u", "origin", branch)

		gitRepo := &promoterv1alpha1.GitRepository{
			Name: "shared-branch-repo", Namespace: "default",
			Spec: promoterv1alpha1.GitRepositorySpec{
				Fake: &promoterv1alpha1.FakeRepo{Owner: "test-owner", Name: "shared-branch-repo"},
			},
		}
		gitOps = git.NewEnvironmentOperations(gitRepo, &localGitProvider{repoPath: bareDir}, "default/shared-branch-"+firstSha)
		Expect(gitOps.CloneRepo(localCtx)).To(Succeed())

		restored, err := gitOps.RestoreActiveBranch(localCtx, branch, activePathOne, firstSha)
		Expect(err).NotTo(HaveOccurred())
		Expect(restored.BlockedDrySha).To(Equal(dryOneV2))
		restoreSha = restored.ActiveSha
	})

	AfterEach(func() {
		if gitOps != nil {
			_ = gitOps.RemoveClone()
		}
		_ = os.RemoveAll(bareDir)
		_ = os.RemoveAll(workDir)
	})

	It("holds application one and not application two", func() {
		gate := restoreGate(policy("app-one", activePathOne, restoreSha))
		Expect(gate.isRestore).To(BeTrue())
		Expect(gate.unblocked).To(BeFalse())
		Expect(gate.blockedDryShas).To(ConsistOf(dryOneV2))

		Expect(restoreGate(policy("app-two", activePathTwo, restoreSha)).isRestore).To(BeFalse())
		Expect(restoreGate(policy("app-two", activePathTwo, restoreSha)).restoreStatus()).To(BeNil())
	})

	It("still holds application one after application two is promoted", func() {
		tip := pushOnTip(func() string { return commitApp(activePathTwo, dryTwoV3) })

		gate := restoreGate(policy("app-one", activePathOne, tip))
		Expect(gate.isRestore).To(BeTrue())
		Expect(gate.unblocked).To(BeFalse())
		Expect(gate.blockedDryShas).To(ConsistOf(dryOneV2))
	})

	// releaseWith runs the ChangeTransferPolicy's finalizer release for one terminating
	// RestoreActiveCommit with recorded as the persisted active tip, and reports whether it released it.
	releaseWith := func(activeSha, recorded string, finalizers ...string) bool {
		GinkgoHelper()
		now := metav1.Now()
		restore := &promoterv1alpha1.RestoreActiveCommit{
			Name: "app-one-restore", Namespace: "default",
			DeletionTimestamp: &now,
			Finalizers:        finalizers,
			Spec: promoterv1alpha1.RestoreActiveCommitSpec{
				PromotionStrategyRef: promoterv1alpha1.ObjectReference{Name: "app-one"},
				Branch:               branch,
				Sha:                  firstSha,
			},
			Status: promoterv1alpha1.RestoreActiveCommitStatus{ActiveSha: activeSha},
		}
		reconciler := reconcilerWith(restore)
		ctp := policy("app-one", activePathOne, recorded)
		holding, err := reconciler.releaseRestoreActiveCommits(localCtx, ctp, &ctp.Status, gitOps)
		Expect(err).NotTo(HaveOccurred())
		return len(holding) == 0
	}

	It("releases a RestoreActiveCommit once the recorded tip is its restore or a descendant (F2b)", func() {
		Expect(releaseWith(restoreSha, restoreSha, promoterv1alpha1.ChangeTransferPolicyRestoreFinalizer)).To(BeTrue())

		other := pushOnTip(func() string { return commitApp(activePathTwo, dryTwoV3) })
		Expect(releaseWith(restoreSha, other, promoterv1alpha1.ChangeTransferPolicyRestoreFinalizer)).To(BeTrue(),
			"a commit for another path on top still records the restore")
	})

	It("keeps a RestoreActiveCommit whose restore the recorded tip does not contain yet (F2b)", func() {
		Expect(releaseWith(restoreSha, firstSha, promoterv1alpha1.ChangeTransferPolicyRestoreFinalizer)).To(BeFalse())
	})

	It("keeps a RestoreActiveCommit that still holds its own finalizer (F2)", func() {
		Expect(releaseWith(restoreSha, restoreSha,
			promoterv1alpha1.RestoreActiveCommitFinalizer, promoterv1alpha1.ChangeTransferPolicyRestoreFinalizer)).To(BeFalse())
	})

	It("releases a RestoreActiveCommit deleted before it recorded anything (F2a)", func() {
		Expect(releaseWith("", firstSha, promoterv1alpha1.ChangeTransferPolicyRestoreFinalizer)).To(BeTrue())
	})

	It("holds every proposed SHA while a RestoreActiveCommit holds the policy, without reading git (G1′)", func() {
		pending := promoterv1alpha1.RestoreActiveCommit{Name: "app-one-pending", Namespace: "default"}
		gate, err := evaluateRevertGate(localCtx, policy("app-one", activePathOne, restoreSha), []promoterv1alpha1.RestoreActiveCommit{pending}, nil, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(gate.pendingRevert).To(Equal("app-one-pending"))
		Expect(gate.restoreStatus()).To(Equal(&promoterv1alpha1.ChangeTransferPolicyRestoreStatus{State: promoterv1alpha1.RestoreStateRestoring}))
	})
})

var _ = Describe("ReleaseRestoredCommit on a merged promotion whose note is pending", func() {
	const (
		activeBranch   = "env-active"
		proposedBranch = "env-proposed"
	)
	var workDir, bareDir string
	var gitOps *git.EnvironmentOperations
	var ctp *promoterv1alpha1.ChangeTransferPolicy
	var rrc *promoterv1alpha1.ReleaseRestoredCommit
	var firstSha, mergeSha string

	mustRunGit := func(dir string, args ...string) string {
		GinkgoHelper()
		out, err := runGitCmd(ctx, dir, args...)
		Expect(err).NotTo(HaveOccurred())
		return strings.TrimSpace(out)
	}

	commitVersion := func(drySha, message string) string {
		GinkgoHelper()
		Expect(os.WriteFile(path.Join(workDir, "hydrator.metadata"), []byte(`{"drySha":"`+drySha+`"}`), 0o644)).To(Succeed())
		mustRunGit(workDir, "add", "-A")
		mustRunGit(workDir, "commit", "-m", message)
		return mustRunGit(workDir, "rev-parse", "HEAD")
	}

	// mergedPR is the pull request that put mergeSha on the active branch. With the finalizer, the
	// ChangeTransferPolicy has not recorded the merge yet, so its promotion-history note is still pending.
	mergedPR := func(finalizers ...string) *promoterv1alpha1.PullRequest {
		return &promoterv1alpha1.PullRequest{
			Name:      "pending-note-pr",
			Namespace: ctp.Namespace,
			Labels: map[string]string{
				promoterv1alpha1.PromotionStrategyLabel:    utils.KubeSafeLabel(ctp.Labels[promoterv1alpha1.PromotionStrategyLabel]),
				promoterv1alpha1.ChangeTransferPolicyLabel: utils.KubeSafeLabel(ctp.Name),
				promoterv1alpha1.EnvironmentLabel:          utils.KubeSafeLabel(activeBranch),
			},
			Finalizers: finalizers,
			Status: promoterv1alpha1.PullRequestStatus{
				ID:              "42",
				State:           promoterv1alpha1.PullRequestMerged,
				MergedTargetSha: mergeSha,
			},
		}
	}

	release := func(pr *promoterv1alpha1.PullRequest) error {
		r := &ReleaseRestoredCommitReconciler{
			Client:   ctrlfake.NewClientBuilder().WithScheme(k8sClient.Scheme()).WithObjects(pr).Build(),
			Recorder: events.NewFakeRecorder(10),
		}
		// The first pass records the rollback, the second one stamps it.
		err := r.releaseRollback(ctx, rrc, ctp, gitOps)
		if err != nil || rrc.Status.State != promoterv1alpha1.ReleaseStateReleasing {
			return err
		}
		Expect(rrc.Status.RestoreSha).NotTo(BeEmpty())
		err = r.releaseRollback(ctx, rrc, ctp, gitOps)
		if err == nil {
			Expect(rrc.Status.State).NotTo(Equal(promoterv1alpha1.ReleaseStateReleasing))
		}
		return err
	}

	BeforeEach(func() {
		var err error
		bareDir, err = os.MkdirTemp("", "release-promotion-bare-*")
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { _ = os.RemoveAll(bareDir) })
		mustRunGit(bareDir, "init", "--bare")

		workDir, err = os.MkdirTemp("", "release-promotion-work-*")
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { _ = os.RemoveAll(workDir) })
		mustRunGit(workDir, "clone", bareDir, ".")
		mustRunGit(workDir, "config", "user.name", "Test User")
		mustRunGit(workDir, "config", "user.email", "test@example.com")
		mustRunGit(workDir, "config", "commit.gpgsign", "false")

		// The active branch runs dry-1, then dry-2, then a pull request merges dry-1 again (the DRY branch
		// was reset and promoted). The merge commit carries no promotion trailers and no note yet.
		firstSha = commitVersion("dry-1-sha", "v1")
		mustRunGit(workDir, "branch", "-M", activeBranch)
		commitVersion("dry-2-sha", "v2")
		mergeSha = commitVersion("dry-1-sha", "Merge pull request #42")
		mustRunGit(workDir, "push", "-u", "origin", activeBranch)

		// The hydrator has since pushed a newer proposed commit, so the proposed commit no longer has
		// the merged content.
		mustRunGit(workDir, "checkout", "-B", proposedBranch)
		proposedSha := commitVersion("dry-3-sha", "v3")
		mustRunGit(workDir, "push", "-u", "origin", proposedBranch)

		gitRepo := &promoterv1alpha1.GitRepository{
			Name: "release-promotion-repo", Namespace: "default",
			Spec: promoterv1alpha1.GitRepositorySpec{
				Fake: &promoterv1alpha1.FakeRepo{Owner: "test-owner", Name: "release-promotion-repo"},
			},
		}
		gitOps = git.NewEnvironmentOperations(gitRepo, &localGitProvider{repoPath: bareDir}, "default/release-promotion-"+mergeSha)
		Expect(gitOps.CloneRepo(ctx)).To(Succeed())
		DeferCleanup(func() { _ = gitOps.RemoveClone() })
		Expect(gitOps.FetchBranch(ctx, activeBranch)).To(Succeed())
		Expect(gitOps.FetchBranch(ctx, proposedBranch)).To(Succeed())
		Expect(gitOps.FetchNotes(ctx)).To(Succeed())

		ctp = &promoterv1alpha1.ChangeTransferPolicy{
			Name:      "release-promotion-ctp",
			Namespace: "default",
			Labels:    map[string]string{promoterv1alpha1.PromotionStrategyLabel: "release-promotion-ps"},
			Spec: promoterv1alpha1.ChangeTransferPolicySpec{
				ActiveBranch:   activeBranch,
				ProposedBranch: proposedBranch,
			},
		}
		ctp.Status.Proposed.Hydrated.Sha = proposedSha
		rrc = &promoterv1alpha1.ReleaseRestoredCommit{
			Name: "release-promotion", Namespace: "default",
			Spec: promoterv1alpha1.ReleaseRestoredCommitSpec{
				PromotionStrategyRef: promoterv1alpha1.ObjectReference{Name: "release-promotion-ps"},
				Branch:               activeBranch,
			},
		}
	})

	It("does not stamp the merge commit of a pull request the ChangeTransferPolicy still holds", func() {
		Expect(release(mergedPR(promoterv1alpha1.ChangeTransferPolicyPullRequestFinalizer))).To(Succeed())
		Expect(rrc.Status.State).To(Equal(promoterv1alpha1.ReleaseStateNothingToRelease))

		Expect(gitOps.FetchNotes(ctx)).To(Succeed())
		note, err := gitOps.GetHistoryNote(ctx, mergeSha)
		Expect(err).NotTo(HaveOccurred())
		Expect(note).To(BeEmpty(), "a release marked a promotion as a restore")
	})

	It("leaves a promotion note written after its clone last fetched notes", func() {
		// The ChangeTransferPolicy has written the promotion's note and removed its finalizer since this
		// clone fetched notes, so the pull request no longer exempts the commit: only the note does.
		promotion := map[string][]string{
			constants.TrailerPullRequestID:  {"42"},
			constants.TrailerShaDryProposed: {"dry-1-sha"},
		}
		payload, err := json.Marshal(promotion)
		Expect(err).NotTo(HaveOccurred())
		mustRunGit(workDir, "notes", "--ref="+git.PromoterHistoryNotesRef, "add", "-f", "-m", string(payload), mergeSha)
		mustRunGit(workDir, "push", "origin", git.PromoterHistoryNotesRef)

		Expect(release(mergedPR())).To(Succeed())

		note, err := fetchPromotionHistoryNote(ctx, workDir, mergeSha)
		Expect(err).NotTo(HaveOccurred())
		Expect(note).To(Equal(promotion), "a release overwrote a promotion's note")
	})

	It("reads the proposed commit from git, not from a status that has fallen behind", func() {
		// The status still names a proposed commit with the rollback's content; the proposed branch has
		// since moved to dry-3. The ChangeTransferPolicy's gate reads the branch, so it holds this rollback.
		ctp.Status.Proposed.Hydrated.Sha = firstSha

		Expect(release(mergedPR())).To(Succeed())

		note, err := fetchPromotionHistoryNote(ctx, workDir, mergeSha)
		Expect(err).NotTo(HaveOccurred())
		Expect(note).To(HaveKey(constants.TrailerRestoreUnblockedAt))
	})

	It("releases the same commit when no pull request accounts for it", func() {
		// Without the finalizer the pull request is one the ChangeTransferPolicy has finished with, so
		// nothing says this commit is a promotion: it is a rollback, and the release stamps it.
		Expect(release(mergedPR())).To(Succeed())

		Expect(gitOps.FetchNotes(ctx)).To(Succeed())
		note, err := gitOps.GetHistoryNote(ctx, mergeSha)
		Expect(err).NotTo(HaveOccurred())
		Expect(note).To(HaveKey(constants.TrailerRestoreUnblockedAt))
		Expect(note).To(HaveKey(constants.TrailerRestoredFrom))
	})

	It("does not release a rollback made after the one it recorded", func() {
		// The release stamped mergeSha, but status.state could not be stored. Another rollback lands
		// before the retry.
		Expect(release(mergedPR())).To(Succeed())
		Expect(rrc.Status.RestoreSha).To(Equal(mergeSha))
		Expect(rrc.Status.State).To(Equal(promoterv1alpha1.ReleaseStateReleased))
		rrc.Status.State = promoterv1alpha1.ReleaseStateReleasing
		mustRunGit(workDir, "checkout", activeBranch)
		commitVersion("dry-4-sha", "v4")
		newRollback := commitVersion("dry-1-sha", "Roll back v4")
		mustRunGit(workDir, "push", "origin", activeBranch)
		Expect(gitOps.FetchBranch(ctx, activeBranch)).To(Succeed())

		Expect(release(mergedPR())).To(Succeed())
		Expect(rrc.Status.State).To(Equal(promoterv1alpha1.ReleaseStateSuperseded))
		Expect(rrc.Status.RestoreSha).To(Equal(mergeSha), "the request stays on the rollback it recorded")

		Expect(gitOps.FetchNotes(ctx)).To(Succeed())
		note, err := gitOps.GetHistoryNote(ctx, newRollback)
		Expect(err).NotTo(HaveOccurred())
		Expect(note).NotTo(HaveKey(constants.TrailerRestoreUnblockedAt), "a retry released a rollback nobody asked to release")
		state, err := gitOps.RestoreBlockState(ctx, newRollback, activeBranch, "")
		Expect(err).NotTo(HaveOccurred())
		Expect(state.IsRestore).To(BeTrue())
		Expect(state.Unblocked).To(BeFalse())
	})

	It("ends as released when it stamped the rollback but could not store that", func() {
		Expect(release(mergedPR())).To(Succeed())
		released, err := fetchPromotionHistoryNote(ctx, workDir, mergeSha)
		Expect(err).NotTo(HaveOccurred())
		rrc.Status.State = promoterv1alpha1.ReleaseStateReleasing

		Expect(release(mergedPR())).To(Succeed())
		Expect(rrc.Status.State).To(Equal(promoterv1alpha1.ReleaseStateReleased))
		note, err := fetchPromotionHistoryNote(ctx, workDir, mergeSha)
		Expect(err).NotTo(HaveOccurred())
		Expect(note).To(Equal(released), "the release stamp was rewritten")
	})

	It("writes nothing and is done when the rollback in force is already released", func() {
		Expect(release(mergedPR())).To(Succeed())
		released, err := fetchPromotionHistoryNote(ctx, workDir, mergeSha)
		Expect(err).NotTo(HaveOccurred())
		Expect(released).To(HaveKey(constants.TrailerRestoreUnblockedAt))

		// A second request for the same environment, for example the Release command run twice.
		recorder := events.NewFakeRecorder(10)
		r := &ReleaseRestoredCommitReconciler{
			Client:   ctrlfake.NewClientBuilder().WithScheme(k8sClient.Scheme()).WithObjects(mergedPR()).Build(),
			Recorder: recorder,
		}
		again := &promoterv1alpha1.ReleaseRestoredCommit{
			Name: "release-promotion-again", Namespace: "default",
			Spec: rrc.Spec,
		}
		Expect(r.releaseRollback(ctx, again, ctp, gitOps)).To(Succeed())
		Expect(again.Status.State).To(Equal(promoterv1alpha1.ReleaseStateNothingToRelease),
			"an already released rollback leaves nothing to do, so the object deletes itself")
		Expect(again.Status.RestoreSha).To(BeEmpty(), "nothing is recorded for a rollback that needs no release")
		Expect(recorder.Events).To(Receive(ContainSubstring(constants.RestoreAlreadyReleasedReason)))

		note, err := fetchPromotionHistoryNote(ctx, workDir, mergeSha)
		Expect(err).NotTo(HaveOccurred())
		Expect(note).To(Equal(released), "the release stamp was rewritten")
	})

	It("writes nothing until the rollback it releases is recorded", func() {
		r := &ReleaseRestoredCommitReconciler{
			Client:   ctrlfake.NewClientBuilder().WithScheme(k8sClient.Scheme()).Build(),
			Recorder: events.NewFakeRecorder(10),
		}
		Expect(r.releaseRollback(ctx, rrc, ctp, gitOps)).To(Succeed())
		Expect(rrc.Status.State).To(Equal(promoterv1alpha1.ReleaseStateReleasing))
		Expect(rrc.Status.RestoreSha).To(Equal(mergeSha))
		Expect(gitOps.FetchNotes(ctx)).To(Succeed())
		note, err := gitOps.GetHistoryNote(ctx, mergeSha)
		Expect(err).NotTo(HaveOccurred())
		Expect(note).To(BeEmpty())
	})
})
