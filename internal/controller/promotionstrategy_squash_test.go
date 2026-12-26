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
	"errors"
	"fmt"
	"os"
	"os/exec"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/types/constants"
	"github.com/argoproj-labs/gitops-promoter/internal/utils"
)

var _ = Describe("PromotionStrategy squash merge", func() {
	var (
		ctx               context.Context
		scmSecret         *v1.Secret
		scmProvider       *promoterv1alpha1.ScmProvider
		gitRepo           *promoterv1alpha1.GitRepository
		promotionStrategy *promoterv1alpha1.PromotionStrategy
	)

	BeforeEach(func() {
		ctx = context.Background()
	})

	AfterEach(func() {
		if promotionStrategy != nil {
			_ = k8sClient.Delete(ctx, promotionStrategy)
		}
		if gitRepo != nil {
			_ = k8sClient.Delete(ctx, gitRepo)
		}
		if scmProvider != nil {
			_ = k8sClient.Delete(ctx, scmProvider)
		}
		if scmSecret != nil {
			_ = k8sClient.Delete(ctx, scmSecret)
		}
	})

	It("copies spec.pullRequest.merge to each ChangeTransferPolicy and squash merges every promotion", func() {
		var name string
		name, scmSecret, scmProvider, gitRepo, _, _, promotionStrategy = promotionStrategyResource(ctx, "squash-merge", "default")
		setupInitialTestGitRepoOnServer(ctx, gitRepo)

		promotionStrategy.Spec.PullRequest = &promoterv1alpha1.PullRequestPolicySpec{
			Merge: &promoterv1alpha1.PullRequestMergeSpec{Method: promoterv1alpha1.PullRequestMergeMethodSquash},
		}

		Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
		Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
		Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
		declareDependentsSuccessfulGate(promotionStrategy)
		Expect(k8sClient.Create(ctx, promotionStrategy)).To(Succeed())
		createDependentsSuccessfulCommitStatus(ctx, promotionStrategy)

		ctpKey := func(branch string) types.NamespacedName {
			return types.NamespacedName{
				Name:      utils.KubeSafeUniqueName(utils.GetChangeTransferPolicyName(name, branch)),
				Namespace: "default",
			}
		}

		By("checking that every ChangeTransferPolicy carries the squash merge method")
		Eventually(func(g Gomega) {
			for _, env := range promotionStrategy.Spec.Environments {
				var ctp promoterv1alpha1.ChangeTransferPolicy
				g.Expect(k8sClient.Get(ctx, ctpKey(env.Branch), &ctp)).To(Succeed())
				g.Expect(ctp.Spec.PullRequest).NotTo(BeNil())
				g.Expect(ctp.Spec.PullRequest.Merge).NotTo(BeNil())
				g.Expect(ctp.Spec.PullRequest.Merge.Method).To(Equal(promoterv1alpha1.PullRequestMergeMethodSquash))
			}
		}, constants.EventuallyTimeout).Should(Succeed())

		gitPath, err := cloneTestRepo(ctx, gitRepo)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { _ = os.RemoveAll(gitPath) })

		// Several promotions in a row: after the first squash the environment branches no longer contain the proposed
		// branches' history, so later promotions depend on the controller merging the active branch back into the
		// proposed branch before the next squash.
		const promotions = 3
		for i := 1; i <= promotions; i++ {
			label := fmt.Sprintf("(promotion %d/%d)", i, promotions)

			By("hydrating a new dry commit to every environment " + label)
			drySha, err := makeDryCommit(ctx, gitPath, fmt.Sprintf("squash dry commit %d", i))
			Expect(err).NotTo(HaveOccurred())
			Expect(hydrateEnvironmentsBatched(ctx, gitRepo,
				[]string{testBranchDevelopmentNext, testBranchStagingNext, testBranchProductionNext},
				drySha, "hydrate for dry sha "+drySha, 0)).To(Succeed())

			By("waiting for every environment to promote the dry commit " + label)
			Eventually(func(g Gomega) {
				for _, env := range promotionStrategy.Spec.Environments {
					var ctp promoterv1alpha1.ChangeTransferPolicy
					g.Expect(k8sClient.Get(ctx, ctpKey(env.Branch), &ctp)).To(Succeed())
					g.Expect(ctp.Status.Active.Dry.Sha).To(Equal(drySha), "environment %s", env.Branch)
				}
			}, constants.EventuallyTimeout).Should(Succeed())

			// A squash leaves the merged proposed commit out of the environment branch's history, whereas a merge commit
			// makes it an ancestor. This holds whether the provider lands the squash commit directly or, like GitLab with
			// merge commits enabled, wraps it in a merge commit whose second parent is the squash commit.
			By("checking that each environment branch does not contain the merged proposed commit " + label)
			_, err = runGitCmd(ctx, gitPath, "fetch", "origin")
			Expect(err).NotTo(HaveOccurred())
			for _, env := range promotionStrategy.Spec.Environments {
				var ctp promoterv1alpha1.ChangeTransferPolicy
				Expect(k8sClient.Get(ctx, ctpKey(env.Branch), &ctp)).To(Succeed())
				// git merge-base --is-ancestor exits 0 for an ancestor and 1 for a non-ancestor; any other exit (for example
				// 128 for an unknown commit) is an error that must fail the test rather than pass it.
				cmd := exec.CommandContext(ctx, "git", "merge-base", "--is-ancestor", ctp.Status.Proposed.Hydrated.Sha, ctp.Status.Active.Hydrated.Sha)
				cmd.Dir = gitPath
				out, err := cmd.CombinedOutput()
				var exitErr *exec.ExitError
				Expect(errors.As(err, &exitErr)).To(BeTrue(),
					"environment %s: proposed commit %s should not be an ancestor of the squashed tip %s (err: %v, output: %s)",
					env.Branch, ctp.Status.Proposed.Hydrated.Sha, ctp.Status.Active.Hydrated.Sha, err, out)
				Expect(exitErr.ExitCode()).To(Equal(1), "git merge-base --is-ancestor failed: %s", out)
			}
		}
	})
})
