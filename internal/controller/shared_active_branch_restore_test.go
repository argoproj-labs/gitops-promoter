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
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
)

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

	restoresFor := func(g Gomega, ps *promoterv1alpha1.PromotionStrategy) []string {
		GinkgoHelper()
		var restores promoterv1alpha1.RestoreActiveCommitList
		g.Expect(k8sClient.List(ctx, &restores, client.InNamespace(ps.Namespace))).To(Succeed())
		names := []string{}
		for _, item := range restores.Items {
			if item.Spec.PromotionStrategyRef.Name == ps.Name {
				names = append(names, item.Name)
			}
		}
		return names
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
		Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, &promotionStrategyOne))).To(Succeed())
		Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, &promotionStrategyTwo))).To(Succeed())
		Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, gitRepo))).To(Succeed())
		Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, scmProvider))).To(Succeed())
		Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, scmSecret))).To(Succeed())
	})

	It("restores and holds only its own PromotionStrategy, until that one is unblocked", func() {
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
		restoreKey := client.ObjectKeyFromObject(restore)

		var restoreSha string
		Eventually(func(g Gomega) {
			var current promoterv1alpha1.RestoreActiveCommit
			g.Expect(k8sClient.Get(ctx, restoreKey, &current)).To(Succeed())
			g.Expect(current.Status.RestoredFrom).To(Equal(firstActive))
			g.Expect(current.Status.ActiveSha).NotTo(BeEmpty())
			restoreSha = current.Status.ActiveSha
		}, constants.EventuallyTimeout).Should(Succeed())
		Expect(manifestAt(Default, gitPath, restoreSha, activePathOne)).To(ContainSubstring(dryOneV1))
		Expect(manifestAt(Default, gitPath, restoreSha, activePathTwo)).To(ContainSubstring(dryTwoV2))

		By("Reconciling both: application two is not restored, and application one keeps its RestoreActiveCommit")
		Consistently(func(g Gomega) {
			nudge()
			tip := activeTip(g, gitPath)
			g.Expect(manifestAt(g, gitPath, tip, activePathTwo)).To(ContainSubstring(dryTwoV2),
				"application two was rolled back on the active branch by commit %s", tip)
			g.Expect(restoresFor(g, &promotionStrategyTwo)).To(BeEmpty())
			g.Expect(restoresFor(g, &promotionStrategyOne)).To(ConsistOf(restore.Name))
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
			g.Expect(restoresFor(g, &promotionStrategyOne)).To(ConsistOf(restore.Name))
		}, 5*time.Second, 500*time.Millisecond).Should(Succeed())

		By("Unblocking application one, which then promotes its new version")
		clearRevertBlockEnvironment(ctx, restoreKey)
		Eventually(func(g Gomega) {
			nudge()
			g.Expect(getCTP(g, &promotionStrategyOne).Status.Active.Dry.Sha).To(Equal(dryOneV3))
			err := k8sClient.Get(ctx, restoreKey, &promoterv1alpha1.RestoreActiveCommit{})
			g.Expect(errors.IsNotFound(err)).To(BeTrue())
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

	reconcilerWith := func(objs ...client.Object) *ChangeTransferPolicyReconciler {
		return &ChangeTransferPolicyReconciler{
			Client:   ctrlfake.NewClientBuilder().WithScheme(k8sClient.Scheme()).WithObjects(objs...).Build(),
			Recorder: events.NewFakeRecorder(100),
		}
	}

	// restoreGate is the restore hold the ChangeTransferPolicy controller computes for ctp once every
	// RestoreActiveCommit has recorded its restore, so the answer comes from git.
	restoreGate := func(ctp *promoterv1alpha1.ChangeTransferPolicy) revertGate {
		GinkgoHelper()
		gate, err := reconcilerWith().evaluateRevertGate(localCtx, ctp, gitOps)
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
		Expect(gate.blockedDrySha).To(Equal(dryOneV2))

		Expect(restoreGate(policy("app-two", activePathTwo, restoreSha))).To(Equal(revertGate{}))
	})

	It("still holds application one after application two is promoted", func() {
		tip := pushOnTip(func() string { return commitApp(activePathTwo, dryTwoV3) })

		gate := restoreGate(policy("app-one", activePathOne, tip))
		Expect(gate.isRestore).To(BeTrue())
		Expect(gate.unblocked).To(BeFalse())
		Expect(gate.blockedDrySha).To(Equal(dryOneV2))
	})

	It("adopts application one's restore for application one only", func() {
		// Adoption needs the PromotionStrategy that owns the ChangeTransferPolicy.
		owned := func(strategy, activePath string) (*promoterv1alpha1.PromotionStrategy, *promoterv1alpha1.ChangeTransferPolicy) {
			ps := &promoterv1alpha1.PromotionStrategy{Name: strategy, Namespace: "default"}
			ctp := policy(strategy, activePath, restoreSha)
			ctp.OwnerReferences = []metav1.OwnerReference{{
				APIVersion: promoterv1alpha1.GroupVersion.String(), Kind: "PromotionStrategy", Name: strategy, Controller: new(true),
			}}
			return ps, ctp
		}
		psOne, ctpOne := owned("app-one", activePathOne)
		psTwo, ctpTwo := owned("app-two", activePathTwo)
		reconciler := reconcilerWith(psOne, psTwo)

		Expect(reconciler.ensureRestoreActiveCommitForRestoreTip(localCtx, ctpTwo, gitOps)).To(Succeed())
		Expect(reconciler.ensureRestoreActiveCommitForRestoreTip(localCtx, ctpOne, gitOps)).To(Succeed())

		var restores promoterv1alpha1.RestoreActiveCommitList
		Expect(reconciler.List(localCtx, &restores)).To(Succeed())
		Expect(restores.Items).To(HaveLen(1))
		Expect(restores.Items[0].Spec.PromotionStrategyRef.Name).To(Equal("app-one"))
		Expect(restores.Items[0].Spec.Sha).To(Equal(firstSha))
	})

	It("keeps application one's RestoreActiveCommit until a commit changes application one", func() {
		restore := &promoterv1alpha1.RestoreActiveCommit{
			Name: "app-one-restore", Namespace: "default",
			Spec: promoterv1alpha1.RestoreActiveCommitSpec{
				PromotionStrategyRef: promoterv1alpha1.ObjectReference{Name: "app-one"},
				Branch:               branch,
				Sha:                  firstSha,
			},
			Status: promoterv1alpha1.RestoreActiveCommitStatus{RestoredFrom: firstSha, ActiveSha: restoreSha, BlockedDrySha: dryOneV2},
		}
		reconciler := reconcilerWith(restore)
		key := client.ObjectKeyFromObject(restore)

		By("Promoting application two on top of the restore")
		other := pushOnTip(func() string { return commitApp(activePathTwo, dryTwoV3) })
		Expect(reconciler.deleteSupersededRestoreActiveCommits(localCtx, policy("app-one", activePathOne, other), gitOps)).To(Succeed())
		Expect(reconciler.Get(localCtx, key, &promoterv1alpha1.RestoreActiveCommit{})).To(Succeed())

		By("Promoting application one")
		own := pushOnTip(func() string { return commitApp(activePathOne, dryOneV3) })
		Expect(reconciler.deleteSupersededRestoreActiveCommits(localCtx, policy("app-one", activePathOne, own), gitOps)).To(Succeed())
		err := reconciler.Get(localCtx, key, &promoterv1alpha1.RestoreActiveCommit{})
		Expect(errors.IsNotFound(err)).To(BeTrue(), "got %v", err)
	})
})
