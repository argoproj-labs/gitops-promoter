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

// A proposed commit is merged only if every proposed gate was `success` for that exact commit when
// the merge was requested, and a merge request does not outlive the commit it was made for. autoMerge
// turned off and a pending restore rest on the same rule: a merge request stands only while the
// controller would still make it.
//
// The specs run against the fake provider and against every scmserver provider. Only the
// RestoreActiveCommit spec is fake-only: it needs a push to the active branch to be refused, and
// scmserver's branch protection guards pull request merges, not pushes.
var _ = Describe("ChangeTransferPolicy merge requests", func() {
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
	)

	branchTip := func(g Gomega, branch string) string {
		GinkgoHelper()
		out, err := runGitCmd(ctx, "", "ls-remote", testGitRepoCloneURL(gitRepo), "refs/heads/"+branch)
		g.Expect(err).NotTo(HaveOccurred())
		fields := strings.Fields(out)
		g.Expect(fields).NotTo(BeEmpty())
		return fields[0]
	}

	// protectActiveBranch keeps the SCM from completing a merge the promoter asks for, the way branch
	// protection, a required review or an SCM outage would.
	//
	// On scmserver the active branch requires a status that nothing ever reports, so the provider
	// refuses every merge of a pull request into it with its own native error. In fake mode it installs
	// a server-side update hook that rejects pushes to the active branch while a flag file exists.
	protectActiveBranch := func() {
		GinkgoHelper()
		if !scmTarget.isFake() {
			Expect(scmTarget.admin.SetProtection(ctx, scmTarget.repoID(gitRepo), testBranchDevelopment,
				scmserver.ProtectionRequest{RequiredStatuses: []string{unreportedRequiredStatus}})).To(Succeed())
			return
		}
		bareRepo := filepath.Join(gitStoragePath, gitRepo.Spec.Fake.Owner, gitRepo.Spec.Fake.Name)
		protectionFlag = filepath.Join(bareRepo, "active-branch-protected")
		hook := fmt.Sprintf("#!/bin/sh\nif [ \"$1\" = \"refs/heads/%s\" ] && [ -f %q ]; then\n  echo 'protected branch: merge not allowed yet' >&2\n  exit 1\nfi\nexit 0\n",
			testBranchDevelopment, protectionFlag)
		Expect(os.WriteFile(protectionFlag, []byte("1"), 0o644)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(bareRepo, "hooks", "update"), []byte(hook), 0o755)).To(Succeed())
	}

	unprotectActiveBranch := func() {
		GinkgoHelper()
		if !scmTarget.isFake() {
			// No required statuses removes the protection.
			Expect(scmTarget.admin.SetProtection(ctx, scmTarget.repoID(gitRepo), testBranchDevelopment,
				scmserver.ProtectionRequest{})).To(Succeed())
			return
		}
		Expect(os.Remove(protectionFlag)).To(Succeed())
	}

	// hydrate pushes a dry change, hydrates it, and waits until the pull request names the new
	// proposed commit. It returns the dry SHA and the proposed hydrated SHA.
	hydrate := func() (string, string) {
		GinkgoHelper()
		clone, err := os.MkdirTemp("", "*")
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { _ = os.RemoveAll(clone) })
		drySha, _ := makeChangeAndHydrateRepo(clone, gitRepo, "", "")

		var proposedSha string
		Eventually(func(g Gomega) {
			proposedSha = branchTip(g, testBranchDevelopmentNext)
			var ctp promoterv1alpha1.ChangeTransferPolicy
			g.Expect(k8sClient.Get(ctx, ctpKey, &ctp)).To(Succeed())
			g.Expect(ctp.Status.Proposed.Dry.Sha).To(Equal(drySha))
			g.Expect(ctp.Status.Proposed.Hydrated.Sha).To(Equal(proposedSha))
			var pr promoterv1alpha1.PullRequest
			g.Expect(k8sClient.Get(ctx, prKey, &pr)).To(Succeed())
			g.Expect(pr.Status.ID).NotTo(BeEmpty())
			g.Expect(pr.Status.State).To(Equal(promoterv1alpha1.PullRequestOpen))
			g.Expect(pr.Spec.MergeSha).To(Equal(proposedSha))
		}, constants.EventuallyTimeout).Should(Succeed())
		return drySha, proposedSha
	}

	// reportGate makes the gate's CommitStatus report phase for sha and waits until the
	// ChangeTransferPolicy has evaluated it. A commit the CommitStatus does not name evaluates to
	// pending. Changing only the description changes the trailers in the pull request's commit
	// message, which makes the PullRequest controller reconcile at once instead of on its backoff.
	// A description edit alone does not wake the ChangeTransferPolicy, so it is enqueued here.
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
				// This commit has been promoted or replaced, so the gate is no longer evaluated for it.
				return
			}
			g.Expect(ctp.Status.Proposed.CommitStatuses).To(HaveLen(1))
			g.Expect(ctp.Status.Proposed.CommitStatuses[0].Phase).To(Equal(string(phase)))
			g.Expect(ctp.Status.Proposed.CommitStatuses[0].Description).To(Equal(description))
		}, constants.EventuallyTimeout).Should(Succeed())
	}

	// expectMergeRefused waits until the promoter has asked for the merge of mergeSha and the SCM has
	// refused it at least once. Waiting for the refusal matters: a merge attempt that is still in
	// flight when a spec lets the SCM merge again would complete, whatever the promoter decides next.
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

	// expectMergeRequestWithdrawn waits for the pull request to be back to spec.state open while it
	// names mergeSha, for the PullRequest controller to have reconciled that spec, and for the event
	// that says why. Reconciles of one object do not overlap, so once the PullRequest controller has
	// observed the open spec, no merge attempt from the earlier request is still running.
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

	// expectActiveBranchUnchanged checks that nothing is merged into the active branch for a while.
	expectActiveBranchUnchanged := func(reason string) {
		GinkgoHelper()
		before := branchTip(Default, testBranchDevelopment)
		Consistently(func(g Gomega) {
			g.Expect(branchTip(g, testBranchDevelopment)).To(Equal(before), reason)
		}, 8*time.Second, 500*time.Millisecond).Should(Succeed())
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

		// The name a PromotionStrategy would give this policy, so a RestoreActiveCommit can select it.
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
		// A RestoreActiveCommit holds a finalizer and blocks deletion of the policy that owns it.
		deleteRestoreActiveCommitsForPolicy(ctx, changeTransferPolicy.Name, changeTransferPolicy.Namespace)
		if protectionFlag != "" {
			_ = os.Remove(protectionFlag)
		}
		_ = k8sClient.Delete(ctx, changeTransferPolicy)
		_ = k8sClient.Delete(ctx, commitStatus)
		_ = k8sClient.Delete(ctx, gitRepo)
		_ = k8sClient.Delete(ctx, scmProvider)
		_ = k8sClient.Delete(ctx, scmSecret)
	})

	Context("when the SCM has not completed a merge the promoter asked for", func() {
		var (
			firstDrySha      string
			firstProposedSha string
		)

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

			expectMergeRequestWithdrawn(secondProposedSha, "is pending")
		})

		It("does not promote a proposed commit whose gate reports failure", func() {
			By("Hydrating a second change and reporting its gate as failed")
			secondDrySha, secondProposedSha := hydrate()
			reportGate(secondProposedSha, promoterv1alpha1.CommitPhaseFailure, "")

			By("Letting the SCM merge again")
			unprotectActiveBranch()
			// The pull request controller retries a refused merge on a backoff. A new hydrated commit
			// changes spec.mergeSha and wakes it at once, as any later push to the proposed branch would.
			thirdClone, err := os.MkdirTemp("", "*")
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(func() { _ = os.RemoveAll(thirdClone) })
			thirdDrySha, _ := makeChangeAndHydrateRepo(thirdClone, gitRepo, "", "")

			Consistently(func(g Gomega) {
				var ctp promoterv1alpha1.ChangeTransferPolicy
				g.Expect(k8sClient.Get(ctx, ctpKey, &ctp)).To(Succeed())
				g.Expect(ctp.Status.Active.Dry.Sha).NotTo(BeElementOf(secondDrySha, thirdDrySha),
					"a dry commit reached the active branch although its gate never reported success (gate history: success for %s, failure for %s, nothing for the third commit)",
					firstProposedSha, secondProposedSha)
			}, 20*time.Second, 500*time.Millisecond).Should(Succeed())
		})

		It("withdraws the merge request when the gate stops passing for the same commit, and makes it again when the gate passes", func() {
			By("Reporting the gate as failed for the commit whose merge is requested")
			reportGate(firstProposedSha, promoterv1alpha1.CommitPhaseFailure, "")
			expectMergeRequestWithdrawn(firstProposedSha, "is failure")

			By("Letting the SCM merge again: nothing is merged while the gate fails")
			unprotectActiveBranch()
			reportGate(firstProposedSha, promoterv1alpha1.CommitPhaseFailure, "still failing")
			expectActiveBranchUnchanged("the commit was merged while its gate reported failure")

			By("Passing the gate again: the merge is requested again and completes")
			reportGate(firstProposedSha, promoterv1alpha1.CommitPhaseSuccess, "")
			expectPromoted(firstDrySha)
		})

		It("withdraws the merge request when autoMerge is turned off", func() {
			Eventually(func(g Gomega) {
				var ctp promoterv1alpha1.ChangeTransferPolicy
				g.Expect(k8sClient.Get(ctx, ctpKey, &ctp)).To(Succeed())
				ctp.Spec.AutoMerge = new(false)
				g.Expect(k8sClient.Update(ctx, &ctp)).To(Succeed())
			}, constants.EventuallyTimeout).Should(Succeed())
			expectMergeRequestWithdrawn(firstProposedSha, "autoMerge is disabled")

			By("Letting the SCM merge again: nothing is merged, although the gate still passes")
			unprotectActiveBranch()
			reportGate(firstProposedSha, promoterv1alpha1.CommitPhaseSuccess, "still passing")
			expectActiveBranchUnchanged("the commit was merged after autoMerge was turned off")
		})

		It("keeps the merge request while the gate still passes, and the commit is promoted once the SCM allows it", func() {
			Consistently(func(g Gomega) {
				var pr promoterv1alpha1.PullRequest
				g.Expect(k8sClient.Get(ctx, prKey, &pr)).To(Succeed())
				g.Expect(pr.Spec.State).To(Equal(promoterv1alpha1.PullRequestMerged))
				g.Expect(pr.Spec.MergeSha).To(Equal(firstProposedSha))
			}, 5*time.Second, 250*time.Millisecond).Should(Succeed())

			By("Letting the SCM merge again")
			unprotectActiveBranch()
			reportGate(firstProposedSha, promoterv1alpha1.CommitPhaseSuccess, "still passing")
			expectPromoted(firstDrySha)

			var eventList v1.EventList
			Expect(k8sClient.List(ctx, &eventList, ctrlclient.InNamespace("default"))).To(Succeed())
			Expect(hasEventWithReason(eventList, ctpKey.Name, constants.PullRequestMergeWithdrawnReason)).To(BeFalse(),
				"the merge request was withdrawn although nothing blocked the merge")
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

		expectMergeRequestWithdrawn(secondProposedSha, "has not finished its restore")

		Expect(k8sClient.Get(ctx, ctrlclient.ObjectKeyFromObject(rc), rc)).To(Succeed())
		Expect(rc.Status.RestoredFrom).To(BeEmpty(), "the restore was expected to still be pending")
	})
})

// The two functions that decide whether a merge is requested and whether an earlier request stands.
var _ = Describe("ChangeTransferPolicy merge request decisions", func() {
	const gateKey = "review-gate"

	policy := func(autoMerge *bool, phases ...promoterv1alpha1.CommitStatusPhase) *promoterv1alpha1.ChangeTransferPolicy {
		ctp := &promoterv1alpha1.ChangeTransferPolicy{}
		ctp.Spec.AutoMerge = autoMerge
		ctp.Status.Proposed.Hydrated.Sha = "proposed-sha"
		ctp.Status.Active.Hydrated.Sha = "active-sha"
		for _, phase := range phases {
			ctp.Status.Proposed.CommitStatuses = append(ctp.Status.Proposed.CommitStatuses,
				promoterv1alpha1.ChangeRequestPolicyCommitStatusPhase{Key: gateKey, Phase: string(phase)})
		}
		return ctp
	}

	pullRequest := func(state promoterv1alpha1.PullRequestState) *promoterv1alpha1.PullRequest {
		pr := &promoterv1alpha1.PullRequest{}
		pr.Spec.State = state
		pr.Spec.MergeSha = "earlier-proposed-sha"
		return pr
	}

	DescribeTable("mergeBlocker decides whether a merge may be requested, or may stay requested",
		func(ctp *promoterv1alpha1.ChangeTransferPolicy, gate revertGate, wantReason string, wantRestoreHold bool) {
			reason, restoreHold := mergeBlocker(ctp, gate)
			if wantReason == "" {
				Expect(reason).To(BeEmpty())
			} else {
				Expect(reason).To(ContainSubstring(wantReason))
			}
			Expect(restoreHold).To(Equal(wantRestoreHold))
		},
		Entry("no gates, autoMerge on", policy(new(true)), revertGate{}, "", false),
		Entry("autoMerge unset counts as on, the CRD default", policy(nil), revertGate{}, "", false),
		Entry("every gate is success", policy(new(true), promoterv1alpha1.CommitPhaseSuccess, promoterv1alpha1.CommitPhaseSuccess), revertGate{}, "", false),
		Entry("a gate is pending", policy(new(true), promoterv1alpha1.CommitPhaseSuccess, promoterv1alpha1.CommitPhasePending), revertGate{}, `"review-gate" is pending for proposed-sha`, false),
		Entry("a gate is failure", policy(new(true), promoterv1alpha1.CommitPhaseFailure), revertGate{}, `"review-gate" is failure for proposed-sha`, false),
		Entry("a gate has no phase", policy(new(true), ""), revertGate{}, `"review-gate"`, false),
		Entry("autoMerge off", policy(new(false), promoterv1alpha1.CommitPhaseSuccess), revertGate{}, "autoMerge is disabled", false),
		Entry("a RestoreActiveCommit is pending", policy(new(true), promoterv1alpha1.CommitPhaseSuccess), revertGate{pendingRevert: "restore-1"}, `RestoreActiveCommit "restore-1" has not finished its restore`, true),
		Entry("the active tip is a restore that is not unblocked", policy(new(true)), revertGate{isRestoreTip: true}, "active commit active-sha is a restore that has not been unblocked", true),
		Entry("the active tip is an unblocked restore", policy(new(true)), revertGate{isRestoreTip: true, unblocked: true}, "", false),
		Entry("a failing gate is reported before a restore hold", policy(new(true), promoterv1alpha1.CommitPhaseFailure), revertGate{pendingRevert: "restore-1"}, "is failure", false),
	)

	DescribeTable("pullRequestSpecState keeps a merge request only while mergeBlocker allows the merge",
		func(existing *promoterv1alpha1.PullRequest, ctp *promoterv1alpha1.ChangeTransferPolicy, gate revertGate, wantState promoterv1alpha1.PullRequestState, wantWithdrawn bool) {
			state, withdrawReason := pullRequestSpecState(ctp, existing, existing != nil, gate)
			Expect(state).To(Equal(wantState))
			if wantWithdrawn {
				Expect(withdrawReason).NotTo(BeEmpty())
			} else {
				Expect(withdrawReason).To(BeEmpty())
			}
		},
		Entry("a new pull request starts open", nil, policy(new(true), promoterv1alpha1.CommitPhaseSuccess), revertGate{},
			promoterv1alpha1.PullRequestOpen, false),
		Entry("an open pull request stays open while a gate is pending, with nothing to withdraw",
			pullRequest(promoterv1alpha1.PullRequestOpen), policy(new(true), promoterv1alpha1.CommitPhasePending), revertGate{},
			promoterv1alpha1.PullRequestOpen, false),
		Entry("an open pull request is not set to merged here, even when every gate passes",
			pullRequest(promoterv1alpha1.PullRequestOpen), policy(new(true), promoterv1alpha1.CommitPhaseSuccess), revertGate{},
			promoterv1alpha1.PullRequestOpen, false),
		Entry("a merge request is kept while every gate passes",
			pullRequest(promoterv1alpha1.PullRequestMerged), policy(new(true), promoterv1alpha1.CommitPhaseSuccess), revertGate{},
			promoterv1alpha1.PullRequestMerged, false),
		Entry("a merge request is withdrawn when a gate is pending for the proposed commit",
			pullRequest(promoterv1alpha1.PullRequestMerged), policy(new(true), promoterv1alpha1.CommitPhasePending), revertGate{},
			promoterv1alpha1.PullRequestOpen, true),
		Entry("a merge request is withdrawn when a gate fails",
			pullRequest(promoterv1alpha1.PullRequestMerged), policy(new(true), promoterv1alpha1.CommitPhaseFailure), revertGate{},
			promoterv1alpha1.PullRequestOpen, true),
		Entry("a merge request is withdrawn when autoMerge is off",
			pullRequest(promoterv1alpha1.PullRequestMerged), policy(new(false), promoterv1alpha1.CommitPhaseSuccess), revertGate{},
			promoterv1alpha1.PullRequestOpen, true),
		Entry("a merge request is withdrawn while a RestoreActiveCommit is pending",
			pullRequest(promoterv1alpha1.PullRequestMerged), policy(new(true), promoterv1alpha1.CommitPhaseSuccess), revertGate{pendingRevert: "restore-1"},
			promoterv1alpha1.PullRequestOpen, true),
		Entry("a merge request is withdrawn while the active tip is a restore that is not unblocked",
			pullRequest(promoterv1alpha1.PullRequestMerged), policy(new(true), promoterv1alpha1.CommitPhaseSuccess), revertGate{isRestoreTip: true},
			promoterv1alpha1.PullRequestOpen, true),
		Entry("a closed pull request stays closed",
			pullRequest(promoterv1alpha1.PullRequestClosed), policy(new(true), promoterv1alpha1.CommitPhasePending), revertGate{},
			promoterv1alpha1.PullRequestClosed, false),
	)
})
