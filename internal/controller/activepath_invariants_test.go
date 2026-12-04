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
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/git"
	"github.com/argoproj-labs/gitops-promoter/internal/types/constants"
	"github.com/argoproj-labs/gitops-promoter/internal/utils"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// These specs state invariants for PromotionStrategies that share one active branch per environment
// through spec.activePath (INVARIANTS.md, "Shared active branches", and R9 and R10 under "Restore and
// rollback"). The ones labelled known-violation currently fail.

// Two PromotionStrategies, one per application directory, promote onto one active branch.
var _ = Describe("Shared active branch invariants", func() {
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

	// promote hydrates a new version of the given applications and waits until each is on the
	// active branch. It returns the dry SHA of each, in the order given, and the active tip.
	promote := func(gitPath, version string, strategies ...*promoterv1alpha1.PromotionStrategy) (drySHAs []string, tip string) {
		GinkgoHelper()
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

		Eventually(func(g Gomega) {
			for _, ps := range strategies {
				enqueueCTP(ps.Namespace, ctpName(ps))
			}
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
		_, scmSecret, scmProvider, gitRepo, _, _, baseStrategy = promotionStrategyResource(ctx, "shared-branch", "default")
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
		Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, &promotionStrategyOne))).To(Succeed())
		Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, &promotionStrategyTwo))).To(Succeed())
		Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, gitRepo))).To(Succeed())
		Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, scmProvider))).To(Succeed())
		Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, scmSecret))).To(Succeed())
	})

	// INVARIANTS.md R9: a restore made for one PromotionStrategy does not restore or hold any other
	// PromotionStrategy on the branch.
	It("restores one PromotionStrategy and leaves the other one's directory alone", Label(knownViolationLabel), func() {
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

		var restoreSha string
		Eventually(func(g Gomega) {
			var current promoterv1alpha1.RestoreActiveCommit
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(restore), &current)).To(Succeed())
			g.Expect(current.Status.RestoredFrom).To(Equal(firstActive))
			g.Expect(current.Status.ActiveSha).NotTo(BeEmpty())
			restoreSha = current.Status.ActiveSha
		}, constants.EventuallyTimeout).Should(Succeed())

		By("Checking the restore commit itself: application one is back, application two is untouched")
		Expect(activeTip(Default, gitPath)).To(Equal(restoreSha))
		Expect(manifestAt(Default, gitPath, restoreSha, activePathOne)).To(ContainSubstring(dryOneV1))
		Expect(manifestAt(Default, gitPath, restoreSha, activePathTwo)).To(ContainSubstring(dryTwoV2))

		By("Reconciling application two: nobody asked to restore it, so it stays on its second version")
		Consistently(func(g Gomega) {
			enqueueCTP(promotionStrategyTwo.Namespace, ctpName(&promotionStrategyTwo))
			tip := activeTip(g, gitPath)
			g.Expect(manifestAt(g, gitPath, tip, activePathTwo)).To(ContainSubstring(dryTwoV2),
				"application two was rolled back on the active branch by commit %s", tip)
		}, 15*time.Second, time.Second).Should(Succeed())

		var restores promoterv1alpha1.RestoreActiveCommitList
		Expect(k8sClient.List(ctx, &restores, client.InNamespace(promotionStrategyTwo.Namespace))).To(Succeed())
		for _, item := range restores.Items {
			Expect(item.Spec.PromotionStrategyRef.Name).NotTo(Equal(promotionStrategyTwo.Name),
				"RestoreActiveCommit %q restores application two to %s, which nobody asked for", item.Name, item.Spec.Sha)
		}
	})

	// INVARIANTS.md A2: the time one PromotionStrategy's version has been active is not reset by
	// another PromotionStrategy's promotion.
	It("keeps one PromotionStrategy's Timed gate running while the other one promotes", Label(knownViolationLabel), func() {
		gitPath, err := cloneTestRepo(ctx, gitRepo)
		Expect(err).NotTo(HaveOccurred())
		defer func() { _ = os.RemoveAll(gitPath) }()

		timer := &promoterv1alpha1.TimedCommitStatus{
			Name: promotionStrategyOne.Name, Namespace: promotionStrategyOne.Namespace,
			Spec: promoterv1alpha1.TimedCommitStatusSpec{
				PromotionStrategyRef: promoterv1alpha1.ObjectReference{Name: promotionStrategyOne.Name},
				Environments: []promoterv1alpha1.TimedCommitStatusEnvironments{
					{Branch: testBranchDevelopment, Duration: metav1.Duration{Duration: time.Hour}},
				},
			},
		}
		Expect(k8sClient.Create(ctx, timer)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, timer) })

		timerStatus := func(g Gomega) promoterv1alpha1.TimedCommitStatusEnvironmentsStatus {
			GinkgoHelper()
			var current promoterv1alpha1.TimedCommitStatus
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(timer), &current)).To(Succeed())
			g.Expect(current.Status.Environments).To(HaveLen(1))
			return current.Status.Environments[0]
		}

		By("Promoting a first version of both applications, which starts application one's timer")
		_, firstActive := promote(gitPath, "v1", &promotionStrategyOne, &promotionStrategyTwo)
		var started time.Time
		Eventually(func(g Gomega) {
			status := timerStatus(g)
			g.Expect(status.Sha).To(Equal(firstActive))
			started = status.CommitTime.Time
		}, constants.EventuallyTimeout).Should(Succeed())

		// Commit times have one-second resolution. Let the clock move on so the next commit on the
		// branch has a later time than the one the timer started from.
		Eventually(time.Now, 10*time.Second, 100*time.Millisecond).Should(BeTemporally(">", started.Add(2*time.Second)))

		By("Promoting a second version of application two only")
		promote(gitPath, "v2", &promotionStrategyTwo)

		By("Reconciling application one: its version has been active since the first promotion")
		Consistently(func(g Gomega) {
			enqueueCTP(promotionStrategyOne.Namespace, ctpName(&promotionStrategyOne))
			status := timerStatus(g)
			g.Expect(status.CommitTime.Time).To(BeTemporally("==", started),
				"application one has not changed since %s, but its timer now counts from %s (commit %s)",
				started.UTC().Format(time.RFC3339), status.CommitTime.UTC().Format(time.RFC3339), status.Sha)
		}, 10*time.Second, 500*time.Millisecond).Should(Succeed())
	})
})

// The same two properties, and the spelling of activePath, checked against a local repository. Two
// applications share environment/development: c1 holds the first version of both, c2 the second.
var _ = Describe("Shared active branch restore state", func() {
	const (
		branch        = "environment/development"
		activePathOne = "apps/app-one"
		activePathTwo = "apps/app-two"
		dryOneV1      = "1111111111111111111111111111111111111111"
		dryOneV2      = "2222222222222222222222222222222222222222"
		dryTwoV1      = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		dryTwoV2      = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
		dryTwoV3      = "cccccccccccccccccccccccccccccccccccccccc"
	)

	var (
		localCtx context.Context
		bareDir  string
		workDir  string
		firstSha string
		gitOps   *git.EnvironmentOperations
	)

	mustRunGit := func(dir string, args ...string) string {
		GinkgoHelper()
		out, err := runGitCmd(localCtx, dir, args...)
		Expect(err).NotTo(HaveOccurred())
		return strings.TrimSpace(out)
	}

	// commitApp writes one application's manifest and hydrator.metadata and commits them.
	commitApp := func(activePath, drySha, message string) {
		GinkgoHelper()
		dir := filepath.Join(workDir, filepath.FromSlash(activePath))
		Expect(os.MkdirAll(dir, 0o755)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(dir, "manifest.yaml"), []byte("drySha: "+drySha+"\n"), 0o644)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(dir, "hydrator.metadata"), fmt.Appendf(nil, `{"drySha":%q}`, drySha), 0o644)).To(Succeed())
		mustRunGit(workDir, "add", "-A")
		mustRunGit(workDir, "commit", "-m", message)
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

	// restoreGate is the restore hold the ChangeTransferPolicy controller computes for ctp. No
	// RestoreActiveCommit exists, so the answer comes from the active commit alone.
	restoreGate := func(ctp *promoterv1alpha1.ChangeTransferPolicy) revertGate {
		GinkgoHelper()
		reconciler := &ChangeTransferPolicyReconciler{
			Client:   ctrlfake.NewClientBuilder().WithScheme(k8sClient.Scheme()).Build(),
			Recorder: events.NewFakeRecorder(100),
		}
		gate, err := reconciler.evaluateRevertGate(localCtx, ctp, gitOps)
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

		commitApp(activePathOne, dryOneV1, "promote app-one v1")
		commitApp(activePathTwo, dryTwoV1, "promote app-two v1")
		firstSha = mustRunGit(workDir, "rev-parse", "HEAD")
		commitApp(activePathOne, dryOneV2, "promote app-one v2")
		commitApp(activePathTwo, dryTwoV2, "promote app-two v2")
		mustRunGit(workDir, "push", "-u", "origin", branch)

		gitRepo := &promoterv1alpha1.GitRepository{
			Name: "shared-branch-repo", Namespace: "default",
			Spec: promoterv1alpha1.GitRepositorySpec{
				Fake: &promoterv1alpha1.FakeRepo{Owner: "test-owner", Name: "shared-branch-repo"},
			},
		}
		gitOps = git.NewEnvironmentOperations(gitRepo, &localGitProvider{repoPath: bareDir}, "default/shared-branch-"+firstSha)
		Expect(gitOps.CloneRepo(localCtx)).To(Succeed())
	})

	AfterEach(func() {
		if gitOps != nil {
			_ = gitOps.RemoveClone()
		}
		_ = os.RemoveAll(bareDir)
		_ = os.RemoveAll(workDir)
	})

	Context("after application one is restored to its first version", func() {
		var restoreSha string

		BeforeEach(func() {
			restored, err := gitOps.RestoreActiveBranch(localCtx, branch, activePathOne, firstSha)
			Expect(err).NotTo(HaveOccurred())
			Expect(restored.BlockedDrySha).To(Equal(dryOneV2))
			restoreSha = restored.ActiveSha
		})

		// The assertions below compare the whole gate, or read unblocked and blockedDrySha, which is set
		// only when a restore is found. That keeps them independent of what the restore field is called.
		It("holds application one", func() {
			gate := restoreGate(policy("app-one", activePathOne, restoreSha))
			Expect(gate.unblocked).To(BeFalse())
			Expect(gate.blockedDrySha).To(Equal(dryOneV2))
		})

		// INVARIANTS.md R9.
		It("does not hold application two", Label(knownViolationLabel), func() {
			gate := restoreGate(policy("app-two", activePathTwo, restoreSha))
			Expect(gate).To(Equal(revertGate{}), "application one's restore blocks auto-merge for application two")
		})

		// INVARIANTS.md R10.
		It("still holds application one after application two is promoted", Label(knownViolationLabel), func() {
			mustRunGit(workDir, "fetch", "origin", branch)
			mustRunGit(workDir, "reset", "--hard", "origin/"+branch)
			Expect(mustRunGit(workDir, "rev-parse", "HEAD")).To(Equal(restoreSha))
			commitApp(activePathTwo, dryTwoV3, "promote app-two v3")
			mustRunGit(workDir, "push", "origin", branch)
			tip := mustRunGit(workDir, "rev-parse", "HEAD")
			Expect(gitOps.FetchBranch(localCtx, branch)).To(Succeed())

			gate := restoreGate(policy("app-one", activePathOne, tip))
			Expect(gate.unblocked).To(BeFalse())
			Expect(gate.blockedDrySha).To(Equal(dryOneV2),
				"application two's promotion released application one's restore: nobody set blockEnvironment to false")
		})
	})

	// INVARIANTS.md A1: every use of activePath resolves to the same directory. The proposed branch
	// name and the hydrator.metadata path are cleaned with path.Join, so these spellings promote like
	// the plain one. Conflict resolution and restore must then work for them too. Rejecting these
	// spellings in the API is as good a fix: the labelled entries then become a check that the API
	// refuses them.
	DescribeTable("restores the directory an activePath names, however the path is spelled",
		func(spelling string) {
			Expect(path.Join(branch+"-next", spelling)).To(Equal(path.Join(branch+"-next", activePathOne)),
				"this spelling is expected to name the same proposed branch")
			tip, err := gitOps.GetBranchSha(localCtx, branch, "")
			Expect(err).NotTo(HaveOccurred())
			metadata, err := gitOps.GetShaMetadataFromFile(localCtx, tip, spelling)
			Expect(err).NotTo(HaveOccurred())
			Expect(metadata.Sha).To(Equal(dryOneV2), "this spelling is expected to read the same hydrator.metadata")

			restored, err := gitOps.RestoreActiveBranch(localCtx, branch, spelling, firstSha)
			Expect(err).NotTo(HaveOccurred())
			mustRunGit(workDir, "fetch", "origin", branch)
			Expect(mustRunGit(workDir, "show", restored.ActiveSha+":"+activePathOne+"/manifest.yaml")).To(ContainSubstring(dryOneV1))
			Expect(mustRunGit(workDir, "show", restored.ActiveSha+":"+activePathTwo+"/manifest.yaml")).To(ContainSubstring(dryTwoV2))
		},
		Entry("as documented", activePathOne),
		Entry("with a trailing slash", activePathOne+"/", Label(knownViolationLabel)),
		Entry("with a leading ./", "./"+activePathOne, Label(knownViolationLabel)),
	)
})
