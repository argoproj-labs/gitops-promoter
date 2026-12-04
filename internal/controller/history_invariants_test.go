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
	"os"
	"path/filepath"
	"strings"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/git"
	"github.com/argoproj-labs/gitops-promoter/internal/types/constants"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// The specs in this file state the trailer and history invariants from INVARIANTS.md, and each names
// the invariant it covers. They were written from a logic review of the ChangeTransferPolicyHistory
// controller. The ones for invariants INVARIANTS.md still lists as Violated fail until that violation
// is fixed.

var _ = Describe("Promoter trailer invariants", func() {
	// INVARIANTS.md T1. A line git does not accept as a trailer makes git drop the whole block, so the
	// pull request trailer beside it is lost too. The CRD pattern for a commit status key allows every
	// key in this table.
	DescribeTable("keeps the trailer block parseable for a commit status key the CRD accepts",
		func(ctx SpecContext, key string) {
			commitTrailers := trailers{constants.TrailerPullRequestID: "7"}
			Expect(addCommitStatusTrailers(commitTrailers, constants.TrailerCommitStatusProposedPrefix,
				[]promoterv1alpha1.ChangeRequestPolicyCommitStatusPhase{{Key: key, Phase: string(promoterv1alpha1.CommitPhaseSuccess)}})).To(Succeed())

			parsed, err := git.ParseTrailersFromMessage(ctx, assembleCommitMessageWithTrailers("", commitTrailers))
			Expect(err).NotTo(HaveOccurred())
			Expect(parsed).To(HaveKeyWithValue(constants.TrailerPullRequestID, []string{"7"}))
		},
		Entry("with a hyphen", "e2e-tests"),
		Entry("with an underscore", Label(knownViolationLabel), "e2e_tests"),
		Entry("with a dot", Label(knownViolationLabel), "e2e.tests"),
	)
})

var _ = Describe("Promotion history invariants", func() {
	const (
		branch = "environment/development"
		dryA   = "1111111111111111111111111111111111111111"
		dryB   = "2222222222222222222222222222222222222222"
	)

	var (
		bareDir string
		workDir string
	)

	mustRunGit := func(dir string, args ...string) string {
		GinkgoHelper()
		out, err := runGitCmd(ctx, dir, args...)
		Expect(err).NotTo(HaveOccurred())
		return strings.TrimSpace(out)
	}

	// promote commits a hydrated change under activePath and records the promotion the way the
	// ChangeTransferPolicy controller does, in a promotion-history note on the commit.
	promote := func(activePath, drySha, pullRequestID string) string {
		GinkgoHelper()
		dir := filepath.Join(workDir, activePath)
		Expect(os.MkdirAll(dir, 0o755)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(dir, "hydrator.metadata"), []byte(`{"drySha": "`+drySha+`"}`), 0o644)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(dir, "manifest.yaml"), []byte("version: "+pullRequestID+"\n"), 0o644)).To(Succeed())
		mustRunGit(workDir, "add", "-A")
		mustRunGit(workDir, "commit", "-m", "Promote "+activePath)
		sha := mustRunGit(workDir, "rev-parse", "HEAD")
		mustRunGit(workDir, "notes", "--ref="+git.PromoterHistoryNotesRef, "add", "-m",
			`{"`+constants.TrailerPullRequestID+`":["`+pullRequestID+`"],"`+
				constants.TrailerPullRequestSourceBranch+`":["`+branch+`-next/`+activePath+`"],"`+
				constants.TrailerPullRequestTargetBranch+`":["`+branch+`"]}`, sha)
		return sha
	}

	BeforeEach(func() {
		var err error
		bareDir, err = os.MkdirTemp("", "history-invariants-bare-*")
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { _ = os.RemoveAll(bareDir) })
		mustRunGit(bareDir, "init", "--bare")

		workDir, err = os.MkdirTemp("", "history-invariants-work-*")
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { _ = os.RemoveAll(workDir) })
		mustRunGit(workDir, "clone", bareDir, ".")
		mustRunGit(workDir, "config", "user.name", "Test User")
		mustRunGit(workDir, "config", "user.email", "test@example.com")
		mustRunGit(workDir, "config", "commit.gpgsign", "false")
		mustRunGit(workDir, "checkout", "-b", branch)
	})

	// INVARIANTS.md H5. docs/structuring-your-repos.md recommends one active branch per environment for
	// large monorepos, with each PromotionStrategy scoped to its own directory by activePath.
	It("lists only its own promotions when PromotionStrategies share an active branch", Label(knownViolationLabel), func() {
		promote("apps/a", dryA, "1")
		tip := promote("apps/b", dryB, "2")
		mustRunGit(workDir, "push", "origin", branch, git.PromoterHistoryNotesRef)

		gitRepo := &promoterv1alpha1.GitRepository{
			Name: "history-invariants-repo", Namespace: "default",
			Spec: promoterv1alpha1.GitRepositorySpec{
				Fake: &promoterv1alpha1.FakeRepo{Owner: "test-owner", Name: "history-invariants-repo"},
			},
		}
		gitOps := git.NewEnvironmentOperations(gitRepo, &localGitProvider{repoPath: bareDir}, "default/history-invariants-"+tip)
		Expect(gitOps.CloneRepo(ctx)).To(Succeed())
		DeferCleanup(func() { _ = gitOps.RemoveClone() })
		Expect(gitOps.FetchBranch(ctx, branch)).To(Succeed())

		history, err := calculateHistory(ctx, branch, "apps/a", gitOps)
		Expect(err).NotTo(HaveOccurred())
		Expect(history).To(ContainElement(HaveField("PullRequest.ID", "1")), "the promotion of apps/a is in its history")
		Expect(history).NotTo(ContainElement(HaveField("PullRequest.ID", "2")),
			"pull request 2 promoted apps/b, which belongs to another PromotionStrategy")
	})
})
