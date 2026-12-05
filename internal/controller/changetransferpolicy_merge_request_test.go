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
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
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
	"k8s.io/apimachinery/pkg/types"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
)

// unreportedRequiredStatus is the status scmserver's branch protection requires on the active branch.
// Nothing reports it, so the provider keeps refusing the merge until the protection is removed.
const unreportedRequiredStatus = "scm-merge-gate"

var _ = Describe("replaceProposedHydratedShaTrailer", func() {
	It("changes only the proposed hydrated SHA trailer that names the old commit", func() {
		message := "Promote to `env`\n\n" + trailers{
			constants.TrailerShaHydratedActive:   "aaa",
			constants.TrailerShaHydratedProposed: "aaa",
			constants.TrailerShaDryProposed:      "ddd",
		}.String()

		Expect(replaceProposedHydratedShaTrailer(message, "aaa", "bbb")).To(Equal(
			"Promote to `env`\n\n" + trailers{
				constants.TrailerShaHydratedActive:   "aaa",
				constants.TrailerShaHydratedProposed: "bbb",
				constants.TrailerShaDryProposed:      "ddd",
			}.String()))
	})

	It("leaves the message alone when the trailer names another value or is missing", func() {
		message := "Promote\n\n" + trailers{constants.TrailerShaHydratedProposed: "ccc"}.String()
		Expect(replaceProposedHydratedShaTrailer(message, "aaa", "bbb")).To(Equal(message))
		Expect(replaceProposedHydratedShaTrailer("Promote", "aaa", "bbb")).To(Equal("Promote"))
	})
})

var _ = DescribeTable("restoreHoldsPromotion",
	func(gate revertGate, holds bool) {
		Expect(restoreHoldsPromotion(gate)).To(Equal(holds))
	},
	Entry("no restore", revertGate{}, false),
	Entry("a pending restore", revertGate{pendingRevert: "restore-1"}, true),
	Entry("a restore tip that is not unblocked", revertGate{isRestoreTip: true}, true),
	Entry("a restore tip that is not unblocked, for another dry SHA", revertGate{isRestoreTip: true, blockedDrySha: "other"}, true),
	Entry("a restore tip that is unblocked", revertGate{isRestoreTip: true, unblocked: true}, false),
)

var _ = Describe("ChangeTransferPolicy merge requests", Serial, func() {
	const gateKey = "review-gate"

	var (
		name                 string
		scmSecret            *v1.Secret
		scmProvider          *promoterv1alpha1.ScmProvider
		gitRepo              *promoterv1alpha1.GitRepository
		commitStatus         *promoterv1alpha1.CommitStatus
		changeTransferPolicy *promoterv1alpha1.ChangeTransferPolicy
		restoreStrategyName  string
		ctpKey               types.NamespacedName
		prKey                types.NamespacedName
		protectionFlag       string
		// pushAllowance names a file in the fake bare repo. While it holds a commit SHA, the active
		// branch protection still accepts a push of exactly that commit.
		pushAllowance string
	)

	branchTip := func(g Gomega, branch string) string {
		GinkgoHelper()
		out, err := runGitCmd(ctx, "", "ls-remote", testGitRepoCloneURL(gitRepo), "refs/heads/"+branch)
		g.Expect(err).NotTo(HaveOccurred())
		fields := strings.Fields(out)
		g.Expect(fields).NotTo(BeEmpty())
		return fields[0]
	}

	protectActiveBranch := func() {
		GinkgoHelper()
		if !scmTarget.isFake() {
			Expect(scmTarget.admin.SetProtection(ctx, scmTarget.repoID(gitRepo), testBranchDevelopment,
				scmserver.ProtectionRequest{RequiredStatuses: []string{unreportedRequiredStatus}})).To(Succeed())
			return
		}
		bareRepo := filepath.Join(gitStoragePath, gitRepo.Spec.Fake.Owner, gitRepo.Spec.Fake.Name)
		protectionFlag = filepath.Join(bareRepo, "active-branch-protected")
		pushAllowance = filepath.Join(bareRepo, "active-branch-push-allowance")
		hook := fmt.Sprintf("#!/bin/sh\nif [ -f %q ] && [ \"$3\" = \"$(cat %q)\" ]; then\n  exit 0\nfi\nif [ \"$1\" = \"refs/heads/%s\" ] && [ -f %q ]; then\n  echo 'protected branch: merge not allowed yet' >&2\n  exit 1\nfi\nexit 0\n",
			pushAllowance, pushAllowance, testBranchDevelopment, protectionFlag)
		Expect(os.WriteFile(protectionFlag, []byte("1"), 0o644)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(bareRepo, "hooks", "update"), []byte(hook), 0o755)).To(Succeed())
	}

	// liftActiveBranchProtection undoes protectActiveBranch, so the SCM accepts the merge again.
	liftActiveBranchProtection := func() {
		GinkgoHelper()
		if !scmTarget.isFake() {
			Expect(scmTarget.admin.SetProtection(ctx, scmTarget.repoID(gitRepo), testBranchDevelopment,
				scmserver.ProtectionRequest{})).To(Succeed())
			return
		}
		Expect(os.Remove(protectionFlag)).To(Succeed())
	}

	// cloneRepo clones the test repository into a temporary directory and returns its path.
	cloneRepo := func() string {
		GinkgoHelper()
		clone, err := os.MkdirTemp("", "*")
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { _ = os.RemoveAll(clone) })
		_, err = runGitCmd(ctx, clone, "clone", testGitRepoCloneURL(gitRepo), ".")
		Expect(err).NotTo(HaveOccurred())
		return clone
	}

	// pushConflictToActiveBranch commits a change to the active branch that conflicts with the proposed
	// branch, and pushes it while the active branch protection keeps refusing the promoter's merge.
	// scmserver's protection only gates merges, so a push goes through; the fake SCM's update hook
	// gates pushes too, and is told to let exactly this commit through.
	pushConflictToActiveBranch := func() {
		GinkgoHelper()
		clone := cloneRepo()
		var err error
		for _, args := range [][]string{
			{"config", "user.name", "testuser"},
			{"config", "user.email", "testmail@test.com"},
			{"checkout", "-B", testBranchDevelopment, "origin/" + testBranchDevelopment},
		} {
			_, err = runGitCmd(ctx, clone, args...)
			Expect(err).NotTo(HaveOccurred())
		}
		// The hydrated commits write manifests-fake.yaml on the proposed branch, so a different
		// version on the active branch conflicts with them. Nothing has been promoted yet, so the
		// file is new on the active branch.
		Expect(os.WriteFile(filepath.Join(clone, "manifests-fake.yaml"), []byte("{\"side\": \"active\"}\n"), 0o644)).To(Succeed())
		_, err = runGitCmd(ctx, clone, "add", "manifests-fake.yaml")
		Expect(err).NotTo(HaveOccurred())
		_, err = runGitCmd(ctx, clone, "commit", "-m", "conflicting change made directly on the active branch")
		Expect(err).NotTo(HaveOccurred())
		sha, err := runGitCmd(ctx, clone, "rev-parse", "HEAD")
		Expect(err).NotTo(HaveOccurred())

		if scmTarget.isFake() {
			Expect(pushAllowance).NotTo(BeEmpty(), "protectActiveBranch must run first")
			Expect(os.WriteFile(pushAllowance, []byte(strings.TrimSpace(sha)), 0o644)).To(Succeed())
			defer func() { _ = os.Remove(pushAllowance) }()
		}
		_, err = runGitCmd(ctx, clone, "push", "origin", testBranchDevelopment)
		Expect(err).NotTo(HaveOccurred())
	}

	hydrate := func() (string, string) {
		GinkgoHelper()
		var previousProposed string
		{
			var ctp promoterv1alpha1.ChangeTransferPolicy
			if err := k8sClient.Get(ctx, ctpKey, &ctp); err == nil {
				previousProposed = ctp.Status.Proposed.Hydrated.Sha
			}
		}

		clone, err := os.MkdirTemp("", "*")
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { _ = os.RemoveAll(clone) })
		_, _ = makeChangeAndHydrateRepo(clone, gitRepo, "", "")

		var drySha string
		var proposedSha string
		Eventually(func(g Gomega) {
			var ctp promoterv1alpha1.ChangeTransferPolicy
			g.Expect(k8sClient.Get(ctx, ctpKey, &ctp)).To(Succeed())
			drySha = ctp.Status.Proposed.Dry.Sha
			g.Expect(drySha).NotTo(BeEmpty())
			proposedSha = ctp.Status.Proposed.Hydrated.Sha
			g.Expect(proposedSha).NotTo(BeEmpty())
			if previousProposed != "" {
				g.Expect(proposedSha).NotTo(Equal(previousProposed))
			}
			var pr promoterv1alpha1.PullRequest
			g.Expect(k8sClient.Get(ctx, prKey, &pr)).To(Succeed())
			g.Expect(pr.Status.ID).NotTo(BeEmpty())
		}, constants.EventuallyTimeout).Should(Succeed())
		return drySha, proposedSha
	}

	reportGate := func(sha string, phase promoterv1alpha1.CommitStatusPhase, description string) {
		GinkgoHelper()
		Eventually(func(g Gomega) {
			var cs promoterv1alpha1.CommitStatus
			err := k8sClient.Get(ctx, ctrlclient.ObjectKeyFromObject(commitStatus), &cs)
			if errors.IsNotFound(err) {
				created := commitStatus.DeepCopy()
				created.Spec.Sha, created.Spec.Phase, created.Spec.Description = sha, phase, description
				g.Expect(k8sClient.Create(ctx, created)).To(Succeed())
				return
			}
			g.Expect(err).NotTo(HaveOccurred())
			cs.Spec.Sha, cs.Spec.Phase, cs.Spec.Description = sha, phase, description
			g.Expect(k8sClient.Update(ctx, &cs)).To(Succeed())
		}, constants.EventuallyTimeout).Should(Succeed())
		enqueueCTP(ctpKey.Namespace, ctpKey.Name)

		Eventually(func(g Gomega) {
			var ctp promoterv1alpha1.ChangeTransferPolicy
			g.Expect(k8sClient.Get(ctx, ctpKey, &ctp)).To(Succeed())
			if ctp.Status.Proposed.Hydrated.Sha != sha {
				return
			}
			g.Expect(ctp.Status.Proposed.CommitStatuses).To(HaveLen(1))
			g.Expect(ctp.Status.Proposed.CommitStatuses[0].Phase).To(Equal(string(phase)))
			g.Expect(ctp.Status.Proposed.CommitStatuses[0].Description).To(Equal(description))
		}, constants.EventuallyTimeout).Should(Succeed())
	}

	expectMergeRefused := func(mergeSha string) {
		GinkgoHelper()
		Eventually(func(g Gomega) {
			var pr promoterv1alpha1.PullRequest
			g.Expect(k8sClient.Get(ctx, prKey, &pr)).To(Succeed())
			g.Expect(pr.Spec.State).To(Equal(promoterv1alpha1.PullRequestMerged))
			g.Expect(pr.Spec.MergeSha).To(Equal(mergeSha))
			g.Expect(pr.Status.State).To(Equal(promoterv1alpha1.PullRequestOpen))
			ready := meta.FindStatusCondition(pr.Status.Conditions, string(promoterConditions.Ready))
			g.Expect(ready).NotTo(BeNil())
			g.Expect(ready.ObservedGeneration).To(Equal(pr.Generation))
			g.Expect(ready.Status).To(Equal(metav1.ConditionFalse), "the SCM was expected to refuse the merge")
		}, constants.EventuallyTimeout).Should(Succeed())
	}

	expectMergeRequestWithdrawn := func(mergeSha, because string) {
		GinkgoHelper()
		Eventually(func(g Gomega) {
			var pr promoterv1alpha1.PullRequest
			g.Expect(k8sClient.Get(ctx, prKey, &pr)).To(Succeed())
			g.Expect(pr.Spec.MergeSha).To(Equal(mergeSha))
			g.Expect(pr.Spec.State).To(Equal(promoterv1alpha1.PullRequestOpen),
				"the pull request still asks the SCM to merge %s", mergeSha)
			g.Expect(pr.Status.State).To(Equal(promoterv1alpha1.PullRequestOpen))
			g.Expect(pr.Status.ObservedGeneration).To(Equal(pr.Generation))

			var eventList v1.EventList
			g.Expect(k8sClient.List(ctx, &eventList, ctrlclient.InNamespace("default"))).To(Succeed())
			expectEventEmitted(g, hasEventWithReasonAndMessage(eventList, ctpKey.Name, constants.PullRequestMergeWithdrawnReason, because))
		}, constants.EventuallyTimeout).Should(Succeed())
	}

	expectMergeRequestKept := func(mergeSha string) {
		GinkgoHelper()
		Consistently(func(g Gomega) {
			var pr promoterv1alpha1.PullRequest
			g.Expect(k8sClient.Get(ctx, prKey, &pr)).To(Succeed())
			g.Expect(pr.Spec.State).To(Equal(promoterv1alpha1.PullRequestMerged))
			g.Expect(pr.Spec.MergeSha).To(Equal(mergeSha))
		}, 5*time.Second, 250*time.Millisecond).Should(Succeed())
	}

	expectPromoted := func(drySha string) {
		GinkgoHelper()
		Eventually(func(g Gomega) {
			var ctp promoterv1alpha1.ChangeTransferPolicy
			g.Expect(k8sClient.Get(ctx, ctpKey, &ctp)).To(Succeed())
			g.Expect(ctp.Status.Active.Dry.Sha).To(Equal(drySha))
		}, constants.EventuallyTimeout).Should(Succeed())
	}

	BeforeEach(func() {
		name, scmSecret, scmProvider, gitRepo, commitStatus, changeTransferPolicy = changeTransferPolicyResources(ctx, "ctp-gating-invariant", "default")

		restoreStrategyName = name + "-ps"
		changeTransferPolicy.Name = utils.ChangeTransferPolicyNameForEnvironment(restoreStrategyName, testBranchDevelopment)
		ctpKey = types.NamespacedName{Name: changeTransferPolicy.Name, Namespace: "default"}

		changeTransferPolicy.Spec.ProposedBranch = testBranchDevelopmentNext
		changeTransferPolicy.Spec.ActiveBranch = testBranchDevelopment
		changeTransferPolicy.Spec.AutoMerge = new(true)
		changeTransferPolicy.Spec.ProposedCommitStatuses = []promoterv1alpha1.CommitStatusSelector{{Key: gateKey}}

		commitStatus.Spec.Name = gateKey
		commitStatus.Labels = map[string]string{promoterv1alpha1.CommitStatusLabel: gateKey}

		Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
		Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
		Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
		Expect(k8sClient.Create(ctx, changeTransferPolicy)).To(Succeed())

		prKey = types.NamespacedName{
			Name:      utils.KubeSafeUniqueName(scmTarget.prName(gitRepo, testBranchDevelopmentNext, testBranchDevelopment)),
			Namespace: "default",
		}
	})

	AfterEach(func() {
		deleteRestoreActiveCommitsForPolicy(ctx, changeTransferPolicy.Name, changeTransferPolicy.Namespace)
		if protectionFlag != "" {
			_ = os.Remove(protectionFlag)
		}
		if pushAllowance != "" {
			_ = os.Remove(pushAllowance)
		}
		_ = k8sClient.Delete(ctx, &promoterv1alpha1.PullRequest{
			ObjectMeta: metav1.ObjectMeta{
				Name:      prKey.Name,
				Namespace: prKey.Namespace,
			},
		})
		_ = k8sClient.Delete(ctx, changeTransferPolicy)
		_ = k8sClient.Delete(ctx, commitStatus)
		_ = k8sClient.Delete(ctx, gitRepo)
		_ = k8sClient.Delete(ctx, scmProvider)
		_ = k8sClient.Delete(ctx, scmSecret)
	})

	Context("when the SCM has not completed a merge the promoter asked for", func() {
		var firstDrySha, firstProposedSha string

		BeforeEach(func() {
			By("Hydrating a first change: the pull request opens and waits on the gate")
			firstDrySha, firstProposedSha = hydrate()

			By("Keeping the SCM from completing a merge, then passing the gate for the first commit")
			protectActiveBranch()
			reportGate(firstProposedSha, promoterv1alpha1.CommitPhaseSuccess, "")

			By("Waiting for the promoter to ask for the merge of the first commit, and for the SCM to refuse it")
			expectMergeRefused(firstProposedSha)
		})

		It("does not carry a merge request over to a newer proposed commit whose gate is pending", func() {
			By("Hydrating a second change: nothing has reported the gate for this commit")
			_, secondProposedSha := hydrate()
			Expect(secondProposedSha).NotTo(Equal(firstProposedSha))

			expectMergeRequestWithdrawn(secondProposedSha, "proposed commit moved from")
		})

		It("does not withdraw the merge request when the gate stops passing for the same commit", func() {
			reportGate(firstProposedSha, promoterv1alpha1.CommitPhaseFailure, "")
			expectMergeRequestKept(firstProposedSha)
		})

		It("does not withdraw the merge request when autoMerge is turned off", func() {
			Eventually(func(g Gomega) {
				var ctp promoterv1alpha1.ChangeTransferPolicy
				g.Expect(k8sClient.Get(ctx, ctpKey, &ctp)).To(Succeed())
				ctp.Spec.AutoMerge = new(false)
				g.Expect(k8sClient.Update(ctx, &ctp)).To(Succeed())
			}, constants.EventuallyTimeout).Should(Succeed())
			expectMergeRequestKept(firstProposedSha)
		})

		// With autoMerge off, nothing would ask for the merge again, so this is the same state as a
		// merge request a person made by hand.
		It("carries the merge request over the commit that resolves a conflict with the active branch", func() {
			By("Turning autoMerge off, so only the existing merge request can promote the change")
			Eventually(func(g Gomega) {
				var ctp promoterv1alpha1.ChangeTransferPolicy
				g.Expect(k8sClient.Get(ctx, ctpKey, &ctp)).To(Succeed())
				ctp.Spec.AutoMerge = new(false)
				g.Expect(k8sClient.Update(ctx, &ctp)).To(Succeed())
			}, constants.EventuallyTimeout).Should(Succeed())

			By("Pushing a conflicting change to the active branch while the merge is still refused")
			pushConflictToActiveBranch()
			enqueueCTP(ctpKey.Namespace, ctpKey.Name)

			By("Waiting for the promoter to resolve the conflict on the proposed branch")
			var resolvedSha string
			Eventually(func(g Gomega) {
				var ctp promoterv1alpha1.ChangeTransferPolicy
				g.Expect(k8sClient.Get(ctx, ctpKey, &ctp)).To(Succeed())
				resolvedSha = ctp.Status.Proposed.Hydrated.Sha
				g.Expect(resolvedSha).NotTo(Equal(firstProposedSha))
				g.Expect(ctp.Status.Proposed.Dry.Sha).To(Equal(firstDrySha), "only the hydrated commit was expected to move")
			}, constants.EventuallyTimeout).Should(Succeed())
			firstParent, err := runGitCmd(ctx, cloneRepo(), "rev-parse", resolvedSha+"^1")
			Expect(err).NotTo(HaveOccurred())
			Expect(strings.TrimSpace(firstParent)).To(Equal(firstProposedSha), "the new proposed commit must be the conflict resolution built on the requested commit")

			By("Checking the merge request now names the resolution commit, and was not withdrawn")
			expectMergeRequestKept(resolvedSha)
			var eventList v1.EventList
			Expect(k8sClient.List(ctx, &eventList, ctrlclient.InNamespace("default"))).To(Succeed())
			Expect(hasEventWithReasonAndMessage(eventList, ctpKey.Name, constants.PullRequestMergeWithdrawnReason, "")).To(BeFalse(),
				"the merge request was withdrawn at some point")

			By("Lifting the protection: the carried request promotes the change")
			liftActiveBranchProtection()
			// Lifting the protection is invisible to the cluster, so wake the PullRequest controller
			// rather than wait out its error backoff.
			enqueuePR(prKey.Namespace, prKey.Name)
			expectPromoted(firstDrySha)
		})
	})

	It("withdraws a merge request the SCM has not completed when a RestoreActiveCommit is created", Label(fakeSCMOnlyLabel), func() {
		By("Promoting a first change, so the active branch has an earlier commit to restore")
		restoreTo := branchTip(Default, testBranchDevelopment)
		firstDrySha, firstProposedSha := hydrate()
		reportGate(firstProposedSha, promoterv1alpha1.CommitPhaseSuccess, "")
		expectPromoted(firstDrySha)
		Eventually(func(g Gomega) {
			var pr promoterv1alpha1.PullRequest
			g.Expect(errors.IsNotFound(k8sClient.Get(ctx, prKey, &pr))).To(BeTrue())
		}, constants.EventuallyTimeout).Should(Succeed())

		By("Hydrating a second change and passing its gate while the SCM refuses the merge")
		_, secondProposedSha := hydrate()
		protectActiveBranch()
		reportGate(secondProposedSha, promoterv1alpha1.CommitPhaseSuccess, "")
		expectMergeRefused(secondProposedSha)

		By("Asking for the active branch to be restored: the restore cannot be pushed yet either")
		ps := promotionStrategyForRestore(restoreStrategyName, gitRepo.Name, testBranchDevelopment)
		Expect(k8sClient.Create(ctx, ps)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, ps) })
		rc := &promoterv1alpha1.RestoreActiveCommit{
			Name: name + "-restore", Namespace: "default",
			Spec: promoterv1alpha1.RestoreActiveCommitSpec{
				PromotionStrategyRef: promoterv1alpha1.ObjectReference{Name: restoreStrategyName},
				Branch:               testBranchDevelopment,
				Sha:                  restoreTo,
			},
		}
		Expect(k8sClient.Create(ctx, rc)).To(Succeed())

		By("Hydrating a third change while the restore hold still skips pull-request apply")
		_, thirdProposedSha := hydrate()
		Expect(thirdProposedSha).NotTo(Equal(secondProposedSha))

		// Skip-path withdrawal only takes Spec.State back to open; it does not re-point
		// MergeSha at the newer proposed commit, because createOrUpdatePullRequest did not apply.
		expectMergeRequestWithdrawn(secondProposedSha, "proposed commit moved from")

		Expect(k8sClient.Get(ctx, ctrlclient.ObjectKeyFromObject(rc), rc)).To(Succeed())
		Expect(rc.Status.RestoredFrom).To(BeEmpty(), "the restore was expected to still be pending")
	})
})

var _ = Describe("ChangeTransferPolicy pull request state decisions", func() {
	policy := func() *promoterv1alpha1.ChangeTransferPolicy {
		ctp := &promoterv1alpha1.ChangeTransferPolicy{}
		ctp.Status.Proposed.Hydrated.Sha = "proposed-sha"
		return ctp
	}

	pullRequest := func(state promoterv1alpha1.PullRequestState, mergeSha string) *promoterv1alpha1.PullRequest {
		pr := &promoterv1alpha1.PullRequest{}
		pr.Spec.State = state
		pr.Spec.MergeSha = mergeSha
		return pr
	}

	DescribeTable("pullRequestSpecState withdraws only a stale merge request",
		func(existing *promoterv1alpha1.PullRequest, ctp *promoterv1alpha1.ChangeTransferPolicy, wantState promoterv1alpha1.PullRequestState, wantWithdrawn bool) {
			state, withdrawReason := pullRequestSpecState(ctp, existing, existing != nil)
			Expect(state).To(Equal(wantState))
			if wantWithdrawn {
				Expect(withdrawReason).To(ContainSubstring("proposed commit moved from"))
			} else {
				Expect(withdrawReason).To(BeEmpty())
			}
		},
		Entry("a new pull request starts open",
			nil, policy(), promoterv1alpha1.PullRequestOpen, false),
		Entry("an open pull request stays open even when its mergeSha is older",
			pullRequest(promoterv1alpha1.PullRequestOpen, "earlier-proposed-sha"), policy(), promoterv1alpha1.PullRequestOpen, false),
		Entry("a merge request is kept while it still names the current proposed commit",
			pullRequest(promoterv1alpha1.PullRequestMerged, "proposed-sha"), policy(), promoterv1alpha1.PullRequestMerged, false),
		Entry("a merge request is withdrawn when the proposed commit has moved",
			pullRequest(promoterv1alpha1.PullRequestMerged, "earlier-proposed-sha"), policy(), promoterv1alpha1.PullRequestOpen, true),
		Entry("a closed pull request stays closed",
			pullRequest(promoterv1alpha1.PullRequestClosed, "earlier-proposed-sha"), policy(), promoterv1alpha1.PullRequestClosed, false),
	)
})
