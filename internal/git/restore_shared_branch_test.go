package git_test

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/git"
)

// Two applications share environment/development, each in its own activePath, the way several
// PromotionStrategies share one active branch. first holds version 1 of both, and the tip holds
// version 2 of both. Application one is then restored to first.
var _ = Describe("Restore state on a shared active branch", func() {
	const (
		branch   = "environment/development"
		appOne   = "apps/app-one"
		appTwo   = "apps/app-two"
		dryOneV1 = "1111111111111111111111111111111111111111"
		dryOneV2 = "2222222222222222222222222222222222222222"
		dryOneV3 = "3333333333333333333333333333333333333333"
		dryTwoV1 = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		dryTwoV2 = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
		dryTwoV3 = "cccccccccccccccccccccccccccccccccccccccc"
	)

	var (
		tempRepoDir string
		workDir     string
		first       string
		g           *git.EnvironmentOperations
		restored    git.RestoreResult
	)

	// writeApp writes one application's manifest and hydrator.metadata into the work tree and stages them.
	writeApp := func(activePath, drySha string) {
		GinkgoHelper()
		dir := filepath.Join(workDir, filepath.FromSlash(activePath))
		Expect(os.MkdirAll(dir, 0o755)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(dir, "manifest.yaml"), []byte("drySha: "+drySha+"\n"), 0o644)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(dir, "hydrator.metadata"), fmt.Appendf(nil, `{"drySha":%q}`, drySha), 0o644)).To(Succeed())
		mustGit(workDir, "add", "-A")
	}

	commitApp := func(activePath, drySha string) string {
		GinkgoHelper()
		writeApp(activePath, drySha)
		mustGit(workDir, "commit", "-m", "promote "+activePath+" "+drySha[:7])
		return strings.TrimSpace(mustGit(workDir, "rev-parse", "HEAD"))
	}

	// pushTip pushes sha as the active branch tip and fetches it into the controller's clone.
	pushTip := func(sha string) {
		GinkgoHelper()
		mustGit(workDir, "push", "origin", sha+":refs/heads/"+branch)
		Expect(g.FetchBranch(GinkgoT().Context(), branch)).To(Succeed())
	}

	// checkoutTip moves the work tree to the active branch as the controller left it.
	checkoutTip := func() {
		GinkgoHelper()
		mustGit(workDir, "fetch", "origin", branch)
		mustGit(workDir, "checkout", "-q", "-B", branch, "origin/"+branch)
	}

	state := func(sha, activePath string) git.RestoreBlock {
		GinkgoHelper()
		block, err := g.RestoreBlockState(GinkgoT().Context(), sha, activePath)
		Expect(err).NotTo(HaveOccurred())
		return block
	}

	BeforeEach(func() {
		var err error
		tempRepoDir, err = os.MkdirTemp("", "git-shared-restore-bare-*")
		Expect(err).NotTo(HaveOccurred())
		mustGit(tempRepoDir, "init", "--bare")

		workDir, err = os.MkdirTemp("", "git-shared-restore-work-*")
		Expect(err).NotTo(HaveOccurred())
		mustGit(workDir, "clone", tempRepoDir, ".")
		mustGit(workDir, "config", "user.name", "Test User")
		mustGit(workDir, "config", "user.email", "test@example.com")
		mustGit(workDir, "config", "commit.gpgsign", "false")
		mustGit(workDir, "checkout", "-q", "-b", branch)

		commitApp(appOne, dryOneV1)
		first = commitApp(appTwo, dryTwoV1)
		commitApp(appOne, dryOneV2)
		commitApp(appTwo, dryTwoV2)
		mustGit(workDir, "push", "-u", "origin", branch)

		repo := &v1alpha1.GitRepository{
			Name: "testrepo", Namespace: "default",
			Spec: v1alpha1.GitRepositorySpec{
				Fake:           &v1alpha1.FakeRepo{Owner: "test-owner", Name: "testrepo"},
				ScmProviderRef: v1alpha1.ScmProviderObjectReference{Kind: "ScmProvider", Name: "testprovider"},
			},
		}
		g = git.NewEnvironmentOperations(repo, &fakeGitProvider{tempDirPath: tempRepoDir}, "default/shared-restore-"+first)
		Expect(g.CloneRepo(GinkgoT().Context())).To(Succeed())

		restored, err = g.RestoreActiveBranch(GinkgoT().Context(), branch, appOne, first)
		Expect(err).NotTo(HaveOccurred())
		Expect(restored.BlockedDrySha).To(Equal(dryOneV2))
		Expect(g.FetchNotes(GinkgoT().Context())).To(Succeed())
		checkoutTip()
	})

	AfterEach(func() {
		_ = g.RemoveClone()
		Expect(os.RemoveAll(tempRepoDir)).To(Succeed())
		Expect(os.RemoveAll(workDir)).To(Succeed())
	})

	inForce := func() git.RestoreBlock {
		return git.RestoreBlock{IsRestore: true, RestoreSha: restored.ActiveSha, RestoredFrom: first, BlockedDrySha: dryOneV2}
	}

	It("reports the restore only for the path it changed", func() {
		Expect(state(restored.ActiveSha, appOne)).To(Equal(inForce()))
		Expect(state(restored.ActiveSha, appTwo)).To(Equal(git.RestoreBlock{}))
	})

	It("keeps the restore in force under a commit that changes another path", func() {
		later := commitApp(appTwo, dryTwoV3)
		pushTip(later)

		Expect(state(later, appOne)).To(Equal(inForce()))
		Expect(state(later, appTwo)).To(Equal(git.RestoreBlock{}))
	})

	It("keeps the restore in force through a merge commit that brought in another path", func() {
		// The other application's pull request was opened before the restore and merged after it.
		mustGit(workDir, "checkout", "-q", "-b", "next", restored.ActiveSha+"^")
		commitApp(appTwo, dryTwoV3)
		mustGit(workDir, "checkout", "-q", branch)
		mustGit(workDir, "merge", "--no-ff", "-q", "-m", "Merge app-two", "next")
		merge := strings.TrimSpace(mustGit(workDir, "rev-parse", "HEAD"))
		pushTip(merge)

		Expect(state(merge, appOne)).To(Equal(inForce()))
		Expect(state(merge, appTwo)).To(Equal(git.RestoreBlock{}))
	})

	It("keeps the restore in force when the restore is the second parent of a fast-forwarded merge", func() {
		// Path-scoped conflict resolution builds a commit on the proposed branch whose parents are
		// [proposed, active]. A fast-forward merge then puts it on the active branch, so the restore
		// is no longer on the first-parent line.
		mustGit(workDir, "checkout", "-q", "-b", "next", restored.ActiveSha+"^")
		proposed := commitApp(appTwo, dryTwoV3)
		mustGit(workDir, "checkout", "-q", branch)
		writeApp(appTwo, dryTwoV3)
		tree := strings.TrimSpace(mustGit(workDir, "write-tree"))
		resolved := strings.TrimSpace(mustGit(workDir, "commit-tree", tree, "-p", proposed, "-p", restored.ActiveSha, "-m", "Resolve conflicts for "+appTwo))
		pushTip(resolved)

		Expect(state(resolved, appOne)).To(Equal(inForce()))
		Expect(state(resolved, appTwo)).To(Equal(git.RestoreBlock{}))
	})

	It("ends the restore when a later commit changes its path", func() {
		later := commitApp(appTwo, dryTwoV3)
		own := commitApp(appOne, dryOneV3)
		pushTip(own)

		Expect(state(own, appOne)).To(Equal(git.RestoreBlock{}))
		Expect(state(later, appOne)).To(Equal(inForce()))
	})

	It("ends the restore under any later commit when there is no activePath", func() {
		later := commitApp(appTwo, dryTwoV3)
		pushTip(later)

		Expect(state(restored.ActiveSha, "").IsRestore).To(BeTrue())
		Expect(state(later, "")).To(Equal(git.RestoreBlock{}))
	})

	It("finds the restore again under another path's commit, and refuses it once released", func() {
		later := commitApp(appTwo, dryTwoV3)
		pushTip(later)

		By("Repeating the restore: nothing is written and the existing restore commit is returned")
		again, err := g.RestoreActiveBranch(GinkgoT().Context(), branch, appOne, first)
		Expect(err).NotTo(HaveOccurred())
		Expect(again).To(Equal(restored))
		Expect(strings.TrimSpace(mustGit(tempRepoDir, "rev-parse", "refs/heads/"+branch))).To(Equal(later))

		By("Releasing the restore and asking for it again")
		wrote, err := g.UnblockRestore(GinkgoT().Context(), restored.ActiveSha, time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC))
		Expect(err).NotTo(HaveOccurred())
		Expect(wrote).To(BeTrue())
		Expect(state(later, appOne).Unblocked).To(BeTrue())

		_, err = g.RestoreActiveBranch(GinkgoT().Context(), branch, appOne, first)
		var released *git.RestoreAlreadyReleasedError
		Expect(errors.As(err, &released)).To(BeTrue(), "got %v", err)
		Expect(released.RestoreSha).To(Equal(restored.ActiveSha))
		Expect(strings.TrimSpace(mustGit(tempRepoDir, "rev-parse", "refs/heads/"+branch))).To(Equal(later))
	})
})
