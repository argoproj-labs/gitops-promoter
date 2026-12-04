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
	"path"
	"path/filepath"
	"strings"
	"time"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	promoterConditions "github.com/argoproj-labs/gitops-promoter/internal/types/conditions"
	"github.com/argoproj-labs/gitops-promoter/internal/types/constants"
	"github.com/argoproj-labs/gitops-promoter/internal/utils"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// knownViolationLabel marks a spec that reproduces a violation INVARIANTS.md lists under Known
// violations. Such a spec fails until the fix lands. `make test-parallel` leaves these specs out, and
// `make test-known-violations` runs only them, as a CI check that is not required. When the fix lands,
// remove the label so the spec joins the required run.
const knownViolationLabel = "known-violation"

// These specs state invariants the ChangeTransferPolicy controller is expected to hold. They were
// written from a logic review of the controller and currently FAIL: each one reproduces a way the
// invariant is violated.
//
// Invariant under test (INVARIANTS.md G1): a proposed hydrated commit is only merged into the active
// branch when every proposed commit status is `success` for that same commit.
var _ = Describe("ChangeTransferPolicy gating invariants", Label(fakeSCMOnlyLabel), func() {
	const gateKey = "review-gate"

	var (
		name                 string
		scmSecret            *v1.Secret
		scmProvider          *promoterv1alpha1.ScmProvider
		gitRepo              *promoterv1alpha1.GitRepository
		commitStatus         *promoterv1alpha1.CommitStatus
		changeTransferPolicy *promoterv1alpha1.ChangeTransferPolicy
		ctpKey               types.NamespacedName
		prKey                types.NamespacedName
		protectionFlag       string
		firstProposedSha     string
		secondProposedSha    string
		secondDrySha         string
	)

	proposedTip := func(g Gomega) string {
		GinkgoHelper()
		out, err := runGitCmd(ctx, "", "ls-remote", testGitRepoCloneURL(gitRepo), "refs/heads/"+testBranchDevelopmentNext)
		g.Expect(err).NotTo(HaveOccurred())
		fields := strings.Fields(out)
		g.Expect(fields).NotTo(BeEmpty())
		return fields[0]
	}

	// protectActiveBranch installs a server-side update hook that rejects pushes to the active branch
	// while a flag file exists. It stands in for anything that keeps the SCM from completing a merge
	// the promoter has asked for: branch protection, a required review, an SCM outage.
	protectActiveBranch := func() {
		GinkgoHelper()
		bareRepo := filepath.Join(gitStoragePath, gitRepo.Spec.Fake.Owner, gitRepo.Spec.Fake.Name)
		protectionFlag = filepath.Join(bareRepo, "active-branch-protected")
		hook := fmt.Sprintf("#!/bin/sh\nif [ \"$1\" = \"refs/heads/%s\" ] && [ -f %q ]; then\n  echo 'protected branch: merge not allowed yet' >&2\n  exit 1\nfi\nexit 0\n",
			testBranchDevelopment, protectionFlag)
		Expect(os.WriteFile(protectionFlag, []byte("1"), 0o644)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(bareRepo, "hooks", "update"), []byte(hook), 0o755)).To(Succeed())
	}

	unprotectActiveBranch := func() {
		GinkgoHelper()
		Expect(os.Remove(protectionFlag)).To(Succeed())
	}

	BeforeEach(func() {
		name, scmSecret, scmProvider, gitRepo, commitStatus, changeTransferPolicy = changeTransferPolicyResources(ctx, "ctp-gating-invariant", "default")
		ctpKey = types.NamespacedName{Name: name, Namespace: "default"}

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

		By("Hydrating a first change: the pull request opens and waits on the gate")
		firstClone, err := os.MkdirTemp("", "*")
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { _ = os.RemoveAll(firstClone) })
		makeChangeAndHydrateRepo(firstClone, gitRepo, "", "")

		Eventually(func(g Gomega) {
			firstProposedSha = proposedTip(g)
			var pr promoterv1alpha1.PullRequest
			g.Expect(k8sClient.Get(ctx, prKey, &pr)).To(Succeed())
			g.Expect(pr.Status.ID).NotTo(BeEmpty())
			g.Expect(pr.Status.State).To(Equal(promoterv1alpha1.PullRequestOpen))
			g.Expect(pr.Spec.State).To(Equal(promoterv1alpha1.PullRequestOpen))
			g.Expect(pr.Spec.MergeSha).To(Equal(firstProposedSha))
		}, constants.EventuallyTimeout).Should(Succeed())

		By("Keeping the SCM from completing a merge, then passing the gate for the first commit")
		protectActiveBranch()
		commitStatus.Spec.Sha = firstProposedSha
		commitStatus.Spec.Phase = promoterv1alpha1.CommitPhaseSuccess
		Expect(k8sClient.Create(ctx, commitStatus)).To(Succeed())

		By("Waiting for the promoter to ask for the merge of the first commit, which the SCM refuses")
		Eventually(func(g Gomega) {
			var pr promoterv1alpha1.PullRequest
			g.Expect(k8sClient.Get(ctx, prKey, &pr)).To(Succeed())
			g.Expect(pr.Spec.State).To(Equal(promoterv1alpha1.PullRequestMerged))
			g.Expect(pr.Spec.MergeSha).To(Equal(firstProposedSha))
			g.Expect(pr.Status.State).To(Equal(promoterv1alpha1.PullRequestOpen))
		}, constants.EventuallyTimeout).Should(Succeed())

		By("Hydrating a second change: nothing has reported the gate for this commit")
		secondClone, err := os.MkdirTemp("", "*")
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { _ = os.RemoveAll(secondClone) })
		secondDrySha, _ = makeChangeAndHydrateRepo(secondClone, gitRepo, "", "")

		Eventually(func(g Gomega) {
			secondProposedSha = proposedTip(g)
			g.Expect(secondProposedSha).NotTo(Equal(firstProposedSha))
			var ctp promoterv1alpha1.ChangeTransferPolicy
			g.Expect(k8sClient.Get(ctx, ctpKey, &ctp)).To(Succeed())
			g.Expect(ctp.Status.Proposed.Hydrated.Sha).To(Equal(secondProposedSha))
			g.Expect(ctp.Status.Proposed.CommitStatuses).To(HaveLen(1))
			g.Expect(ctp.Status.Proposed.CommitStatuses[0].Phase).To(Equal(string(promoterv1alpha1.CommitPhasePending)))
			var pr promoterv1alpha1.PullRequest
			g.Expect(k8sClient.Get(ctx, prKey, &pr)).To(Succeed())
			g.Expect(pr.Spec.MergeSha).To(Equal(secondProposedSha))
		}, constants.EventuallyTimeout).Should(Succeed())
	})

	AfterEach(func() {
		_ = os.Remove(protectionFlag)
		_ = k8sClient.Delete(ctx, changeTransferPolicy)
		_ = k8sClient.Delete(ctx, commitStatus)
		_ = k8sClient.Delete(ctx, gitRepo)
		_ = k8sClient.Delete(ctx, scmProvider)
		_ = k8sClient.Delete(ctx, scmSecret)
	})

	It("does not carry a merge request over to a newer proposed commit whose gate is pending", Label(knownViolationLabel), func() {
		var pr promoterv1alpha1.PullRequest
		Expect(k8sClient.Get(ctx, prKey, &pr)).To(Succeed())
		Expect(pr.Spec.MergeSha).To(Equal(secondProposedSha))
		Expect(pr.Spec.State).To(Equal(promoterv1alpha1.PullRequestOpen),
			"the gate passed for %s only; the pull request now asks the SCM to merge %s, whose gate is pending",
			firstProposedSha, secondProposedSha)
	})

	It("does not promote a proposed commit whose gate reports failure", Label(knownViolationLabel), func() {
		By("Reporting the gate as failed for the second commit")
		Eventually(func(g Gomega) {
			var cs promoterv1alpha1.CommitStatus
			g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: commitStatus.Name, Namespace: commitStatus.Namespace}, &cs)).To(Succeed())
			cs.Spec.Sha = secondProposedSha
			cs.Spec.Phase = promoterv1alpha1.CommitPhaseFailure
			g.Expect(k8sClient.Update(ctx, &cs)).To(Succeed())
		}, constants.EventuallyTimeout).Should(Succeed())

		Eventually(func(g Gomega) {
			var ctp promoterv1alpha1.ChangeTransferPolicy
			g.Expect(k8sClient.Get(ctx, ctpKey, &ctp)).To(Succeed())
			g.Expect(ctp.Status.Proposed.Hydrated.Sha).To(Equal(secondProposedSha))
			g.Expect(ctp.Status.Proposed.CommitStatuses).To(HaveLen(1))
			g.Expect(ctp.Status.Proposed.CommitStatuses[0].Phase).To(Equal(string(promoterv1alpha1.CommitPhaseFailure)))
		}, constants.EventuallyTimeout).Should(Succeed())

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
})

// docs/advanced-usage/multi-tenancy.md lets a gate be satisfied by a CommitStatus in any namespace
// and argues this is safe because "the worst a malicious or faulty CommitStatus can do is block an
// environment's promotion". This spec holds the controller to that statement (INVARIANTS.md G4).
var _ = Describe("ChangeTransferPolicy gating across namespaces", Label(fakeSCMOnlyLabel), func() {
	const gateKey = "compliance-gate"

	It("is not promoted by a CommitStatus that only another namespace reports", Label(knownViolationLabel), func() {
		name, scmSecret, scmProvider, gitRepo, _, changeTransferPolicy := changeTransferPolicyResources(ctx, "ctp-cross-ns-gate", "default")
		ctpKey := types.NamespacedName{Name: name, Namespace: "default"}

		changeTransferPolicy.Spec.ProposedBranch = testBranchDevelopmentNext
		changeTransferPolicy.Spec.ActiveBranch = testBranchDevelopment
		changeTransferPolicy.Spec.AutoMerge = new(true)
		changeTransferPolicy.Spec.ProposedCommitStatuses = []promoterv1alpha1.CommitStatusSelector{{Key: gateKey}}

		Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
		Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
		Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
		Expect(k8sClient.Create(ctx, changeTransferPolicy)).To(Succeed())
		DeferCleanup(func() {
			_ = k8sClient.Delete(ctx, changeTransferPolicy)
			_ = k8sClient.Delete(ctx, gitRepo)
			_ = k8sClient.Delete(ctx, scmProvider)
			_ = k8sClient.Delete(ctx, scmSecret)
		})

		clone, err := os.MkdirTemp("", "*")
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { _ = os.RemoveAll(clone) })
		drySha, _ := makeChangeAndHydrateRepo(clone, gitRepo, "", "")

		By("Waiting for the promotion to be held on the gate nobody in this namespace has reported")
		var proposedSha string
		Eventually(func(g Gomega) {
			var ctp promoterv1alpha1.ChangeTransferPolicy
			g.Expect(k8sClient.Get(ctx, ctpKey, &ctp)).To(Succeed())
			g.Expect(ctp.Status.Proposed.Dry.Sha).To(Equal(drySha))
			g.Expect(ctp.Status.Proposed.CommitStatuses).To(HaveLen(1))
			g.Expect(ctp.Status.Proposed.CommitStatuses[0].Phase).To(Equal(string(promoterv1alpha1.CommitPhasePending)))
			proposedSha = ctp.Status.Proposed.Hydrated.Sha
		}, constants.EventuallyTimeout).Should(Succeed())

		By("Reporting success for that commit from an unrelated namespace, with no access to the repository")
		otherNamespace := &v1.Namespace{}
		otherNamespace.Name = "other-tenant-" + strings.ToLower(randomString(8))
		Expect(k8sClient.Create(ctx, otherNamespace)).To(Succeed())
		foreign := &promoterv1alpha1.CommitStatus{}
		foreign.Name = "foreign-approval"
		foreign.Namespace = otherNamespace.Name
		foreign.Labels = map[string]string{promoterv1alpha1.CommitStatusLabel: gateKey}
		foreign.Spec = promoterv1alpha1.CommitStatusSpec{
			RepositoryReference: promoterv1alpha1.ObjectReference{Name: "no-such-repository"},
			Sha:                 proposedSha,
			Name:                gateKey,
			Phase:               promoterv1alpha1.CommitPhaseSuccess,
		}
		Expect(k8sClient.Create(ctx, foreign)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, foreign) })

		Consistently(func(g Gomega) {
			var ctp promoterv1alpha1.ChangeTransferPolicy
			g.Expect(k8sClient.Get(ctx, ctpKey, &ctp)).To(Succeed())
			g.Expect(ctp.Status.Active.Dry.Sha).NotTo(Equal(drySha),
				"a CommitStatus in namespace %q released the gate and the change was promoted", otherNamespace.Name)
		}, 15*time.Second, 500*time.Millisecond).Should(Succeed())
	})
})

// INVARIANTS.md H4: the gate phases in status.active and status.proposed are the ones evaluated for the
// hydrated commit recorded beside them. The promotion ordering gate reads an upstream environment's
// active phases together with its active dry SHA (INVARIANTS.md O2), so phases left over from an earlier
// commit let it report an upstream as healthy on a commit nobody has checked.
var _ = Describe("ChangeTransferPolicy status invariants", Label(fakeSCMOnlyLabel), func() {
	const healthKey = "health-gate"

	It("does not report the previous active commit's gate phases for a new active commit when the reconcile fails", Label(knownViolationLabel), func() {
		name, scmSecret, scmProvider, gitRepo, commitStatus, changeTransferPolicy := changeTransferPolicyResources(ctx, "ctp-status-invariant", "default")
		ctpKey := types.NamespacedName{Name: name, Namespace: "default"}

		changeTransferPolicy.Spec.ProposedBranch = testBranchDevelopmentNext
		changeTransferPolicy.Spec.ActiveBranch = testBranchDevelopment
		changeTransferPolicy.Spec.AutoMerge = new(false)
		changeTransferPolicy.Spec.ActiveCommitStatuses = []promoterv1alpha1.CommitStatusSelector{{Key: healthKey}}

		Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
		Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
		Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
		Expect(k8sClient.Create(ctx, changeTransferPolicy)).To(Succeed())
		DeferCleanup(func() {
			_ = k8sClient.Delete(ctx, changeTransferPolicy)
			_ = k8sClient.Delete(ctx, commitStatus)
			_ = k8sClient.Delete(ctx, gitRepo)
			_ = k8sClient.Delete(ctx, scmProvider)
			_ = k8sClient.Delete(ctx, scmSecret)
		})

		clone, err := cloneTestRepo(ctx, gitRepo)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { _ = os.RemoveAll(clone) })
		revParse := func(rev string) string {
			GinkgoHelper()
			out, err := runGitCmd(ctx, clone, "rev-parse", rev)
			Expect(err).NotTo(HaveOccurred())
			return strings.TrimSpace(out)
		}

		By("Reporting the active gate as passing for the current active commit")
		previousActive := revParse("origin/" + testBranchDevelopment)
		commitStatus.Labels = map[string]string{promoterv1alpha1.CommitStatusLabel: healthKey}
		commitStatus.Spec.Name = healthKey
		commitStatus.Spec.Sha = previousActive
		commitStatus.Spec.Phase = promoterv1alpha1.CommitPhaseSuccess
		Expect(k8sClient.Create(ctx, commitStatus)).To(Succeed())
		Eventually(func(g Gomega) {
			var ctp promoterv1alpha1.ChangeTransferPolicy
			g.Expect(k8sClient.Get(ctx, ctpKey, &ctp)).To(Succeed())
			g.Expect(ctp.Status.Active.Hydrated.Sha).To(Equal(previousActive))
			g.Expect(ctp.Status.Active.CommitStatuses).To(HaveLen(1))
			g.Expect(ctp.Status.Active.CommitStatuses[0].Phase).To(Equal(string(promoterv1alpha1.CommitPhaseSuccess)))
		}, constants.EventuallyTimeout).Should(Succeed())

		By("Leaving a proposed commit with no hydrator.metadata, which fails every reconcile after the branches are read")
		_, err = runGitCmd(ctx, clone, "checkout", "-B", testBranchDevelopmentNext, "origin/"+testBranchDevelopmentNext)
		Expect(err).NotTo(HaveOccurred())
		_, err = runGitCmd(ctx, clone, "rm", "hydrator.metadata")
		Expect(err).NotTo(HaveOccurred())
		_, err = runGitCmd(ctx, clone, "commit", "-m", "hydrated without metadata")
		Expect(err).NotTo(HaveOccurred())
		_, err = runGitCmd(ctx, clone, "push", "origin", testBranchDevelopmentNext)
		Expect(err).NotTo(HaveOccurred())

		By("Moving the active branch to a commit that no CommitStatus names")
		_, err = runGitCmd(ctx, clone, "checkout", "-B", testBranchDevelopment, "origin/"+testBranchDevelopment)
		Expect(err).NotTo(HaveOccurred())
		Expect(os.WriteFile(filepath.Join(clone, "manifests-fake.yaml"), []byte(`{"replicas": 3}`), 0o644)).To(Succeed())
		_, err = runGitCmd(ctx, clone, "add", "manifests-fake.yaml")
		Expect(err).NotTo(HaveOccurred())
		_, err = runGitCmd(ctx, clone, "commit", "-m", "a commit the health gate has not seen")
		Expect(err).NotTo(HaveOccurred())
		_, err = runGitCmd(ctx, clone, "push", "origin", testBranchDevelopment)
		Expect(err).NotTo(HaveOccurred())
		newActive := revParse("HEAD")
		sendWebhookForPush(ctx, previousActive, testBranchDevelopment)

		By("Waiting for the status to name the new active commit, written by a reconcile that failed")
		var ctp promoterv1alpha1.ChangeTransferPolicy
		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(ctx, ctpKey, &ctp)).To(Succeed())
			g.Expect(ctp.Status.Active.Hydrated.Sha).To(Equal(newActive))
			ready := meta.FindStatusCondition(ctp.Status.Conditions, string(promoterConditions.Ready))
			g.Expect(ready).NotTo(BeNil())
			g.Expect(ready.Status).To(Equal(metav1.ConditionFalse))
		}, constants.EventuallyTimeout).Should(Succeed())

		// The status is written in one patch, so the phases read here are the ones stored with newActive.
		for _, status := range ctp.Status.Active.CommitStatuses {
			Expect(status.Phase).NotTo(Equal(string(promoterv1alpha1.CommitPhaseSuccess)),
				"status.active reports %q as success for %s, but the only CommitStatus is for %s",
				status.Key, newActive, previousActive)
		}
	})
})

// INVARIANTS.md L6 (unique derived names) and T2 (no user-controlled value adds a trailer line).
var _ = Describe("ChangeTransferPolicy derived names and validation", func() {
	It("gives two PromotionStrategy/branch pairs two ChangeTransferPolicy names", Label(knownViolationLabel), func() {
		Expect(utils.ChangeTransferPolicyNameForEnvironment("payments", "api-prod")).
			NotTo(Equal(utils.ChangeTransferPolicyNameForEnvironment("payments-api", "prod")))
	})

	It("gives two branches of one PromotionStrategy two ChangeTransferPolicy names", Label(knownViolationLabel), func() {
		Expect(utils.ChangeTransferPolicyNameForEnvironment("payments", "env/prod")).
			NotTo(Equal(utils.ChangeTransferPolicyNameForEnvironment("payments", "env-prod")))
	})

	It("gives two repositories two PullRequest names", Label(knownViolationLabel), func() {
		first := utils.KubeSafeUniqueName(utils.GetPullRequestName("acme", "web-config", testBranchProductionNext, testBranchProduction))
		second := utils.KubeSafeUniqueName(utils.GetPullRequestName("acme-web", "config", testBranchProductionNext, testBranchProduction))
		Expect(first).NotTo(Equal(second))
	})

	// Two PromotionStrategies that share an active branch (spec.activePath) have proposed branches
	// that differ only in the path, in one repository and usually one namespace.
	It("gives two activePaths on one active branch two PullRequest names", Label(knownViolationLabel), func() {
		first := utils.KubeSafeUniqueName(utils.GetPullRequestName("acme", "deploy", path.Join(testBranchProductionNext, "apps/payments-api"), testBranchProduction))
		second := utils.KubeSafeUniqueName(utils.GetPullRequestName("acme", "deploy", path.Join(testBranchProductionNext, "apps/payments/api"), testBranchProduction))
		Expect(first).NotTo(Equal(second))
	})

	It("rejects a commit status key that is not a plain label-style key", Label(knownViolationLabel), func() {
		ctp := &promoterv1alpha1.ChangeTransferPolicy{}
		ctp.Name = "ctp-key-validation-" + strings.ToLower(randomString(8))
		ctp.Namespace = "default"
		ctp.Spec = promoterv1alpha1.ChangeTransferPolicySpec{
			RepositoryReference:    promoterv1alpha1.ObjectReference{Name: "no-such-repository"},
			ProposedBranch:         testBranchDevelopmentNext,
			ActiveBranch:           testBranchDevelopment,
			ProposedCommitStatuses: []promoterv1alpha1.CommitStatusSelector{{Key: "gate\nPromoter-restored-from: 0123"}},
		}
		err := k8sClient.Create(ctx, ctp)
		if err == nil {
			_ = k8sClient.Delete(ctx, ctp)
		}
		Expect(err).To(HaveOccurred(), "a key containing a newline and a trailer line was accepted")
	})
})
