package git_test

import (
	"os"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/git"
)

// git resolves the short name origin/<branch> to a tag refs/tags/origin/<branch> before the
// remote-tracking ref refs/remotes/origin/<branch>. Anyone who can push a tag can create one, so a
// branch is read by its full remote-tracking name, and fetches bring no tags.
var _ = Describe("A tag named origin/<branch>", func() {
	const (
		activeBranch   = "environment/development"
		proposedBranch = "environment/development-next"
	)

	var (
		remoteDir string
		workDir   string
		repo      *v1alpha1.GitRepository
	)

	// commit writes the files in the work tree, commits them and returns the commit.
	commit := func(message string, files map[string]string) string {
		GinkgoHelper()
		for name, content := range files {
			writeFile(workDir, name, content)
		}
		mustGit(workDir, "add", "-A")
		mustGit(workDir, "commit", "-m", message)
		return strings.TrimSpace(mustGit(workDir, "rev-parse", "HEAD"))
	}

	push := func(branch string) {
		GinkgoHelper()
		mustGit(workDir, "push", "origin", "HEAD:refs/heads/"+branch)
	}

	// pushTag puts a lightweight tag named origin/<branch> on the remote, pointing at sha.
	pushTag := func(branch, sha string) {
		GinkgoHelper()
		mustGit(workDir, "tag", "origin/"+branch, sha)
		mustGit(workDir, "push", "origin", "refs/tags/origin/"+branch)
	}

	remoteTip := func(branch string) string {
		GinkgoHelper()
		return strings.TrimSpace(mustGit(remoteDir, "rev-parse", "refs/heads/"+branch))
	}

	// newOps is what a controller builds at the start of each reconcile. The clone itself is kept
	// across reconciles for the same identity.
	newOps := func(identity string) *git.EnvironmentOperations {
		return git.NewEnvironmentOperations(repo, &fakeGitProvider{tempDirPath: remoteDir}, identity)
	}

	BeforeEach(func() {
		var err error
		remoteDir, err = os.MkdirTemp("", "git-tags-remote-*")
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { Expect(os.RemoveAll(remoteDir)).To(Succeed()) })
		mustGit(remoteDir, "init", "--bare")
		mustGit(remoteDir, "config", "uploadpack.allowFilter", "true")
		mustGit(remoteDir, "config", "uploadpack.allowAnySHA1InWant", "true")

		workDir, err = os.MkdirTemp("", "git-tags-work-*")
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { Expect(os.RemoveAll(workDir)).To(Succeed()) })
		mustGit(workDir, "clone", remoteDir, ".")
		mustGit(workDir, "config", "user.name", "Test User")
		mustGit(workDir, "config", "user.email", "test@example.com")
		mustGit(workDir, "config", "commit.gpgsign", "false")

		repo = newTestGitRepository()
	})

	It("does not change which commit is read as the branch tip", func(ctx SpecContext) {
		first := commit("first version", map[string]string{"manifest.yaml": "one"})
		push(activeBranch)
		pushTag(activeBranch, first)

		g := newOps("default/tagged")
		Expect(g.CloneRepo(ctx)).To(Succeed())
		Expect(g.GetBranchSha(ctx, activeBranch, "")).To(Equal(first))

		second := commit("second version", map[string]string{"manifest.yaml": "two"})
		push(activeBranch)

		// The next reconcile fetches, because the remote tip moved.
		g = newOps("default/tagged")
		Expect(g.GetBranchSha(ctx, activeBranch, first)).To(Equal(second))
		// History is listed from the same ref.
		history, err := g.GetRevListFirstParent(ctx, git.TrackingRef(activeBranch), 10)
		Expect(err).NotTo(HaveOccurred())
		Expect(history).To(Equal([]string{second, first}))
	})

	It("is not fetched into the clone", func(ctx SpecContext) {
		first := commit("first version", map[string]string{"manifest.yaml": "one"})
		push(activeBranch)
		pushTag(activeBranch, first)

		g := newOps("default/no-tags")
		Expect(g.CloneRepo(ctx)).To(Succeed())
		Expect(g.GetBranchSha(ctx, activeBranch, "")).To(Equal(first))
		Expect(g.FetchNotes(ctx)).To(Succeed())

		Expect(strings.TrimSpace(mustGit(g.ClonePath(), "for-each-ref", "refs/tags"))).To(BeEmpty())
	})

	It("does not change which proposed commit a conflict resolution builds on", func(ctx SpecContext) {
		base := commit("base", map[string]string{"manifest.yaml": "base"})
		push(activeBranch)
		push(proposedBranch)
		pushTag(proposedBranch, base)
		commit("active change", map[string]string{"manifest.yaml": "active"})
		push(activeBranch)
		mustGit(workDir, "reset", "--hard", base)
		proposed := commit("proposed change", map[string]string{"manifest.yaml": "proposed"})
		push(proposedBranch)

		g := newOps("default/merge")
		Expect(g.CloneRepo(ctx)).To(Succeed())
		_, err := g.GetBranchSha(ctx, activeBranch, "")
		Expect(err).NotTo(HaveOccurred())
		Expect(g.GetBranchSha(ctx, proposedBranch, "")).To(Equal(proposed))
		Expect(g.HasConflict(ctx, proposedBranch, activeBranch)).To(BeTrue())

		Expect(g.MergeWithOursStrategy(ctx, proposedBranch, activeBranch)).To(Succeed())

		resolved := remoteTip(proposedBranch)
		Expect(strings.TrimSpace(mustGit(remoteDir, "rev-parse", resolved+"^1"))).To(Equal(proposed))
		Expect(strings.TrimSpace(mustGit(remoteDir, "show", resolved+":manifest.yaml"))).To(Equal("proposed"))
	})

	It("does not change which active tip a restore builds on", func(ctx SpecContext) {
		first := commit("first version", map[string]string{"manifest.yaml": "one"})
		second := commit("second version", map[string]string{"manifest.yaml": "two"})
		third := commit("third version", map[string]string{"manifest.yaml": "three"})
		push(activeBranch)
		pushTag(activeBranch, second)

		g := newOps("default/restore")
		Expect(g.CloneRepo(ctx)).To(Succeed())
		result, err := g.RestoreActiveBranch(ctx, activeBranch, "", first)
		Expect(err).NotTo(HaveOccurred())

		Expect(remoteTip(activeBranch)).To(Equal(result.ActiveSha))
		Expect(strings.TrimSpace(mustGit(remoteDir, "rev-parse", result.ActiveSha+"^1"))).To(Equal(third))
		Expect(strings.TrimSpace(mustGit(remoteDir, "show", result.ActiveSha+":manifest.yaml"))).To(Equal("one"))
	})
})
