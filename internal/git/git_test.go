package git_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/git"
	"github.com/prometheus/client_golang/prometheus/testutil"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
)

func TestGit(t *testing.T) {
	t.Parallel()
	RegisterFailHandler(Fail)
	RunSpecs(t, "Git Suite")
}

// Helper function to run git commands
func runGitCmd(dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(context.Background(), "git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	output, err := cmd.CombinedOutput()
	return string(output), err
}

var _ = Describe("GetBranchSha", func() {
	var tempRepoDir string

	BeforeEach(func() {
		// Create a temporary directory for the test repository
		var err error
		tempRepoDir, err = os.MkdirTemp("", "git-test-*")
		Expect(err).NotTo(HaveOccurred())
	})

	AfterEach(func() {
		if tempRepoDir != "" {
			Expect(os.RemoveAll(tempRepoDir)).To(Succeed())
		}
	})

	Context("When the branch does not exist on the remote", func() {
		It("should provide a clear error message from GetBranchSha", func() {
			By("Setting up a bare git repository")
			_, err := runGitCmd(tempRepoDir, "init", "--bare")
			Expect(err).NotTo(HaveOccurred())

			By("Creating an initial commit")
			workDir, err := os.MkdirTemp("", "git-work-*")
			Expect(err).NotTo(HaveOccurred())
			defer func() {
				Expect(os.RemoveAll(workDir)).To(Succeed())
			}()

			_, err = runGitCmd(workDir, "clone", tempRepoDir, ".")
			Expect(err).NotTo(HaveOccurred())

			_, err = runGitCmd(workDir, "config", "user.name", "Test User")
			Expect(err).NotTo(HaveOccurred())
			_, err = runGitCmd(workDir, "config", "user.email", "test@example.com")
			Expect(err).NotTo(HaveOccurred())
			_, err = runGitCmd(workDir, "config", "commit.gpgsign", "false")
			Expect(err).NotTo(HaveOccurred())

			err = os.WriteFile(filepath.Join(workDir, "hydrator.metadata"), []byte(`{"drySha": "abc123"}`), 0o644)
			Expect(err).NotTo(HaveOccurred())
			_, err = runGitCmd(workDir, "add", "hydrator.metadata")
			Expect(err).NotTo(HaveOccurred())
			_, err = runGitCmd(workDir, "commit", "-m", "Initial commit")
			Expect(err).NotTo(HaveOccurred())

			defaultBranch, err := runGitCmd(workDir, "rev-parse", "--abbrev-ref", "HEAD")
			Expect(err).NotTo(HaveOccurred())
			defaultBranch = strings.TrimSpace(defaultBranch)

			_, err = runGitCmd(workDir, "push", "origin", defaultBranch)
			Expect(err).NotTo(HaveOccurred())

			// Prepare EnvironmentOperations
			repo := &v1alpha1.GitRepository{
				Spec: v1alpha1.GitRepositorySpec{
					GitHub: &v1alpha1.GitHubRepo{
						Owner: "test-owner",
						Name:  "testrepo",
					},
					ScmProviderRef: v1alpha1.ScmProviderObjectReference{
						Kind: "ScmProvider",
						Name: "testprovider",
					},
				},
				Name:      "testrepo",
				Namespace: "default",
			}
			gap := &fakeGitProvider{tempDirPath: tempRepoDir}
			g := git.NewEnvironmentOperations(repo, gap, "default/testrepo")
			Expect(g.CloneRepo(GinkgoT().Context())).To(Succeed())

			// Call GetBranchSha with a non-existent branch
			_, err = g.GetBranchSha(GinkgoT().Context(), "environments/qal-usw2-eks-next", "")
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("failed to fetch branch"))

			// Having a missing branch is a common error, so we're ensuring the error message is clear.
			Expect(err.Error()).To(ContainSubstring("couldn't find remote ref"))
		})
	})

	It("does not store a branch until that branch is fetched", func() {
		bareDir, err := os.MkdirTemp("", "clone-refs-bare-*")
		Expect(err).NotTo(HaveOccurred())
		workDir, err := os.MkdirTemp("", "clone-refs-work-*")
		Expect(err).NotTo(HaveOccurred())
		defer func() {
			Expect(os.RemoveAll(bareDir)).To(Succeed())
			Expect(os.RemoveAll(workDir)).To(Succeed())
		}()

		_, err = runGitCmd(bareDir, "init", "--bare", "-b", "master")
		Expect(err).NotTo(HaveOccurred())
		_, err = runGitCmd(workDir, "clone", bareDir, ".")
		Expect(err).NotTo(HaveOccurred())
		_, err = runGitCmd(workDir, "config", "user.name", "Test User")
		Expect(err).NotTo(HaveOccurred())
		_, err = runGitCmd(workDir, "config", "user.email", "test@example.com")
		Expect(err).NotTo(HaveOccurred())

		Expect(os.WriteFile(filepath.Join(workDir, "dev.txt"), []byte("dev"), 0o644)).To(Succeed())
		_, err = runGitCmd(workDir, "add", "dev.txt")
		Expect(err).NotTo(HaveOccurred())
		_, err = runGitCmd(workDir, "commit", "-m", "dev")
		Expect(err).NotTo(HaveOccurred())
		_, err = runGitCmd(workDir, "branch", "-M", "env/dev")
		Expect(err).NotTo(HaveOccurred())
		_, err = runGitCmd(workDir, "push", "-u", "origin", "env/dev")
		Expect(err).NotTo(HaveOccurred())
		devSha := strings.TrimSpace(mustGit(workDir, "rev-parse", "HEAD"))

		_, err = runGitCmd(workDir, "checkout", "--orphan", "env/other")
		Expect(err).NotTo(HaveOccurred())
		_, err = runGitCmd(workDir, "rm", "-rf", ".")
		Expect(err).NotTo(HaveOccurred())
		Expect(os.WriteFile(filepath.Join(workDir, "other.txt"), []byte("other"), 0o644)).To(Succeed())
		_, err = runGitCmd(workDir, "add", "other.txt")
		Expect(err).NotTo(HaveOccurred())
		_, err = runGitCmd(workDir, "commit", "-m", "other")
		Expect(err).NotTo(HaveOccurred())
		_, err = runGitCmd(workDir, "push", "-u", "origin", "env/other")
		Expect(err).NotTo(HaveOccurred())
		otherSha := strings.TrimSpace(mustGit(workDir, "rev-parse", "HEAD"))

		repo := &v1alpha1.GitRepository{
			Spec: v1alpha1.GitRepositorySpec{
				GitHub:         &v1alpha1.GitHubRepo{Owner: "test-owner", Name: "testrepo"},
				ScmProviderRef: v1alpha1.ScmProviderObjectReference{Kind: "ScmProvider", Name: "testprovider"},
			},
			Name:      "testrepo",
			Namespace: "default",
		}
		ops := git.NewEnvironmentOperations(repo, &fakeGitProvider{tempDirPath: bareDir}, "default/clone-branches")
		defer func() {
			Expect(ops.RemoveClone()).To(Succeed())
		}()

		Expect(ops.CloneRepo(GinkgoT().Context())).To(Succeed())
		clonePath := ops.ClonePath()

		Expect(gitObjectPresent(clonePath, devSha)).To(BeFalse())
		Expect(gitObjectPresent(clonePath, otherSha)).To(BeFalse())
		_, err = runGitCmd(clonePath, "rev-parse", "--verify", "--quiet", ops.TrackingRef("env/other"))
		Expect(err).To(HaveOccurred())

		Expect(ops.FetchBranch(GinkgoT().Context(), "env/dev")).To(Succeed())

		Expect(gitObjectPresent(clonePath, devSha)).To(BeTrue())
		Expect(strings.TrimSpace(mustGit(clonePath, "rev-parse", ops.TrackingRef("env/dev")))).To(Equal(devSha))
		Expect(gitObjectPresent(clonePath, otherSha)).To(BeFalse())
		_, err = runGitCmd(clonePath, "rev-parse", "--verify", "--quiet", ops.TrackingRef("env/other"))
		Expect(err).To(HaveOccurred())
	})

	It("stores the commit and none of its file contents", func() {
		sourceDir, err := os.MkdirTemp("", "clone-contents-src-*")
		Expect(err).NotTo(HaveOccurred())
		defer func() {
			Expect(os.RemoveAll(sourceDir)).To(Succeed())
		}()

		_, err = runGitCmd(sourceDir, "init", "-b", "master")
		Expect(err).NotTo(HaveOccurred())
		// A partial clone only omits blobs when the server agrees to filter. GitHub does;
		// a local source does not unless this is set.
		_, err = runGitCmd(sourceDir, "config", "uploadpack.allowFilter", "true")
		Expect(err).NotTo(HaveOccurred())
		_, err = runGitCmd(sourceDir, "config", "user.name", "Test User")
		Expect(err).NotTo(HaveOccurred())
		_, err = runGitCmd(sourceDir, "config", "user.email", "test@example.com")
		Expect(err).NotTo(HaveOccurred())

		Expect(os.MkdirAll(filepath.Join(sourceDir, "apps", "demo"), 0o755)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(sourceDir, "apps", "demo", "payload.txt"), []byte("file-contents-that-must-not-be-stored"), 0o644)).To(Succeed())
		_, err = runGitCmd(sourceDir, "add", "-A")
		Expect(err).NotTo(HaveOccurred())
		_, err = runGitCmd(sourceDir, "commit", "-m", "add payload")
		Expect(err).NotTo(HaveOccurred())

		repo := &v1alpha1.GitRepository{
			Spec: v1alpha1.GitRepositorySpec{
				GitHub:         &v1alpha1.GitHubRepo{Owner: "test-owner", Name: "testrepo"},
				ScmProviderRef: v1alpha1.ScmProviderObjectReference{Kind: "ScmProvider", Name: "testprovider"},
			},
			Name:      "testrepo",
			Namespace: "default",
		}
		ops := git.NewEnvironmentOperations(repo, &fakeGitProvider{tempDirPath: "file://" + sourceDir}, "default/clone-contents")
		defer func() {
			Expect(ops.RemoveClone()).To(Succeed())
		}()

		Expect(ops.CloneRepo(GinkgoT().Context())).To(Succeed())
		Expect(ops.FetchBranch(GinkgoT().Context(), "master")).To(Succeed())
		clonePath := ops.ClonePath()

		commitSha := strings.TrimSpace(mustGit(sourceDir, "rev-parse", "HEAD"))
		blobSha := strings.TrimSpace(mustGit(sourceDir, "rev-parse", "HEAD:apps/demo/payload.txt"))

		Expect(gitObjectPresent(clonePath, commitSha)).To(BeTrue())
		Expect(gitObjectPresent(clonePath, blobSha)).To(BeFalse())
	})

	It("removes an incomplete clone when initialization fails", func() {
		tempRoot, err := os.MkdirTemp("", "clone-failure-*")
		Expect(err).NotTo(HaveOccurred())
		defer func() {
			Expect(os.RemoveAll(tempRoot)).To(Succeed())
		}()
		GinkgoT().Setenv("TMPDIR", tempRoot)

		repo := &v1alpha1.GitRepository{
			Spec: v1alpha1.GitRepositorySpec{
				GitHub:         &v1alpha1.GitHubRepo{Owner: "test-owner", Name: "testrepo"},
				ScmProviderRef: v1alpha1.ScmProviderObjectReference{Kind: "ScmProvider", Name: "testprovider"},
			},
			Name:      "testrepo",
			Namespace: "default",
		}
		ops := git.NewEnvironmentOperations(repo, &fakeGitProvider{
			tempDirPath: "/unused",
			userErr:     errors.New("test credential failure"),
		}, "default/clone-failure")

		Expect(ops.CloneRepo(GinkgoT().Context())).To(MatchError(ContainSubstring("test credential failure")))
		Expect(ops.ClonePath()).To(BeEmpty())
		entries, err := os.ReadDir(tempRoot)
		Expect(err).NotTo(HaveOccurred())
		Expect(entries).To(BeEmpty())
	})

	It("stores a remote URL without letting it change other config", func() {
		hostileURL := "https://example.com/repo.git\"\n[core]\n\thooksPath = /tmp/pwned\n"
		repo := &v1alpha1.GitRepository{
			Spec: v1alpha1.GitRepositorySpec{
				GitHub:         &v1alpha1.GitHubRepo{Owner: "test-owner", Name: "testrepo"},
				ScmProviderRef: v1alpha1.ScmProviderObjectReference{Kind: "ScmProvider", Name: "testprovider"},
			},
			Name:      "testrepo",
			Namespace: "default",
		}
		ops := git.NewEnvironmentOperations(repo, &fakeGitProvider{tempDirPath: hostileURL}, "default/clone-url")
		defer func() {
			Expect(ops.RemoveClone()).To(Succeed())
		}()

		Expect(ops.CloneRepo(GinkgoT().Context())).To(Succeed())
		clonePath := ops.ClonePath()

		_, err := runGitCmd(clonePath, "config", "--get", "core.hooksPath")
		Expect(err).To(HaveOccurred())
		storedURL, err := runGitCmd(clonePath, "config", "--get", "remote.origin.url")
		Expect(err).NotTo(HaveOccurred())
		Expect(strings.TrimSuffix(storedURL, "\n")).To(Equal(hostileURL))
		_, err = runGitCmd(clonePath, "config", "--get", "remote.origin.promisor")
		Expect(err).NotTo(HaveOccurred())
	})
})

var _ = Describe("GetBranchSha skip-fetch behavior", func() {
	var tempRepoDir string
	var workDir string
	var branch string
	var repo *v1alpha1.GitRepository
	var gap *fakeGitProvider
	var g *git.EnvironmentOperations

	BeforeEach(func() {
		var err error
		tempRepoDir, err = os.MkdirTemp("", "git-test-*")
		Expect(err).NotTo(HaveOccurred())

		By("Setting up a bare git repository with a commit and hydrator.metadata")
		_, err = runGitCmd(tempRepoDir, "init", "--bare")
		Expect(err).NotTo(HaveOccurred())

		workDir, err = os.MkdirTemp("", "git-work-*")
		Expect(err).NotTo(HaveOccurred())

		_, err = runGitCmd(workDir, "clone", tempRepoDir, ".")
		Expect(err).NotTo(HaveOccurred())
		_, err = runGitCmd(workDir, "config", "user.name", "Test User")
		Expect(err).NotTo(HaveOccurred())
		_, err = runGitCmd(workDir, "config", "user.email", "test@example.com")
		Expect(err).NotTo(HaveOccurred())
		_, err = runGitCmd(workDir, "config", "commit.gpgsign", "false")
		Expect(err).NotTo(HaveOccurred())

		Expect(os.WriteFile(filepath.Join(workDir, "hydrator.metadata"), []byte(`{"drySha": "dry-sha-1"}`), 0o644)).To(Succeed())
		_, err = runGitCmd(workDir, "add", "hydrator.metadata")
		Expect(err).NotTo(HaveOccurred())
		_, err = runGitCmd(workDir, "commit", "-m", "Initial commit")
		Expect(err).NotTo(HaveOccurred())

		defaultBranch, err := runGitCmd(workDir, "rev-parse", "--abbrev-ref", "HEAD")
		Expect(err).NotTo(HaveOccurred())
		branch = strings.TrimSpace(defaultBranch)

		_, err = runGitCmd(workDir, "push", "origin", branch)
		Expect(err).NotTo(HaveOccurred())

		repo = &v1alpha1.GitRepository{
			Spec: v1alpha1.GitRepositorySpec{
				GitHub: &v1alpha1.GitHubRepo{
					Owner: "test-owner",
					Name:  "testrepo",
				},
				ScmProviderRef: v1alpha1.ScmProviderObjectReference{
					Kind: "ScmProvider",
					Name: "testprovider",
				},
			},
			Name:      "testrepo",
			Namespace: "default",
		}
		gap = &fakeGitProvider{tempDirPath: tempRepoDir}
		g = git.NewEnvironmentOperations(repo, gap, "default/skip-fetch-test")
		Expect(g.CloneRepo(GinkgoT().Context())).To(Succeed())
	})

	AfterEach(func() {
		if tempRepoDir != "" {
			Expect(os.RemoveAll(tempRepoDir)).To(Succeed())
		}
		if workDir != "" {
			Expect(os.RemoveAll(workDir)).To(Succeed())
		}
	})

	It("skips the fetch only when the clone's origin ref already matches the live remote tip", func() {
		ctx := GinkgoT().Context()

		By("Fetching normally once to establish the baseline (this is the only real fetch)")
		baseline, err := g.GetBranchSha(ctx, branch, "")
		Expect(err).NotTo(HaveOccurred())
		Expect(baseline).NotTo(BeEmpty())

		By("Breaking the clone's configured 'origin' remote so a real `git fetch` fails, while gap still points ls-remote at the real, reachable repo (they resolve independently: fetch uses the clone's local git config, ls-remote uses gap.GetGitHttpsRepoUrl directly)")
		_, err = runGitCmd(g.ClonePath(), "remote", "set-url", "origin", filepath.Join(tempRepoDir, "does-not-exist"))
		Expect(err).NotTo(HaveOccurred())

		By("An empty lastKnownHydratedSha without a snapshot always attempts a real fetch, which now fails (control case)")
		_, err = g.GetBranchSha(ctx, branch, "")
		Expect(err).To(HaveOccurred(), "an unconditional fetch against the broken origin must fail, proving the control case actually exercises git fetch")

		By("A non-empty lastKnownHydratedSha probes the remote; the clone already has the tip, so the fetch is skipped even when the hint is stale")
		sha, err := g.GetBranchSha(ctx, branch, "not-the-real-sha")
		Expect(err).NotTo(HaveOccurred())
		Expect(sha).To(Equal(baseline))
		sha, err = g.GetBranchSha(ctx, branch, baseline)
		Expect(err).NotTo(HaveOccurred())
		Expect(sha).To(Equal(baseline))

		By("Once the remote moves past the clone's origin ref, the fetch is attempted again, whatever the hint says")
		Expect(os.WriteFile(filepath.Join(workDir, "hydrator.metadata"), []byte(`{"drySha": "dry-sha-2"}`), 0o644)).To(Succeed())
		_, err = runGitCmd(workDir, "commit", "-am", "Second commit")
		Expect(err).NotTo(HaveOccurred())
		_, err = runGitCmd(workDir, "push", "origin", branch)
		Expect(err).NotTo(HaveOccurred())
		_, err = g.GetBranchSha(ctx, branch, baseline)
		Expect(err).To(HaveOccurred(), "a remote tip the clone does not have must be fetched")
	})

	It("uses the SnapshotRemoteRefs snapshot instead of probing, and fetches when the snapshot shows a newer tip", func() {
		ctx := GinkgoT().Context()

		baseline, err := g.GetBranchSha(ctx, branch, "")
		Expect(err).NotTo(HaveOccurred())

		Expect(g.SnapshotRemoteRefs(ctx, branch)).To(Succeed())
		_, err = runGitCmd(g.ClonePath(), "remote", "set-url", "origin", filepath.Join(tempRepoDir, "does-not-exist"))
		Expect(err).NotTo(HaveOccurred())

		By("The snapshot matches the clone, so even an empty hint skips the fetch")
		sha, err := g.GetBranchSha(ctx, branch, "")
		Expect(err).NotTo(HaveOccurred())
		Expect(sha).To(Equal(baseline))

		By("A snapshot taken after the remote moved triggers a fetch")
		Expect(os.WriteFile(filepath.Join(workDir, "hydrator.metadata"), []byte(`{"drySha": "dry-sha-2"}`), 0o644)).To(Succeed())
		_, err = runGitCmd(workDir, "commit", "-am", "Second commit")
		Expect(err).NotTo(HaveOccurred())
		_, err = runGitCmd(workDir, "push", "origin", branch)
		Expect(err).NotTo(HaveOccurred())
		Expect(g.SnapshotRemoteRefs(ctx, branch)).To(Succeed())
		_, err = g.GetBranchSha(ctx, branch, baseline)
		Expect(err).To(HaveOccurred(), "a snapshot tip the clone does not have must be fetched")
	})

	It("falls back to a real fetch when the snapshot shows the branch missing on the remote", func() {
		ctx := GinkgoT().Context()
		Expect(g.SnapshotRemoteRefs(ctx, "does-not-exist")).To(Succeed())
		_, err := g.GetBranchSha(ctx, "does-not-exist", "some-sha")
		Expect(err).To(MatchError(ContainSubstring("couldn't find remote ref")))
	})

	It("counts git subprocesses per subcommand, with failures", func() {
		ctx := GinkgoT().Context()
		before := git.Stats()

		_, err := g.GetBranchSha(ctx, branch, "")
		Expect(err).NotTo(HaveOccurred())
		_, err = g.GetBranchSha(ctx, "does-not-exist", "")
		Expect(err).To(HaveOccurred())

		after := git.Stats()
		Expect(after["fetch"].Count - before["fetch"].Count).To(BeEquivalentTo(2))
		Expect(after["fetch"].Failures - before["fetch"].Failures).To(BeEquivalentTo(1))
		Expect(after["fetch"].Wall).To(BeNumerically(">", before["fetch"].Wall))
		Expect(after["rev-parse"].Count).To(Equal(before["rev-parse"].Count), "the fetch reports the tip, so reading it needs no rev-parse")

		// The same subprocesses are exported to the controller's metrics registry.
		Expect(testutil.GatherAndCount(ctrlmetrics.Registry, "git_subprocesses_total")).To(BeNumerically(">", 0))
	})

	// git resolves origin/<branch> to a tag named origin/<branch> before the remote-tracking ref, and anyone
	// who can push a tag can create one. A branch is read by the full name of its tracking ref (TrackingRef),
	// and fetches bring no tags.
	It("reads the branch tip, not a tag named origin/<branch>", func() {
		ctx := GinkgoT().Context()
		first := strings.TrimSpace(mustGit(workDir, "rev-parse", "HEAD"))
		mustGit(workDir, "tag", "origin/"+branch, first)
		mustGit(workDir, "push", "origin", "refs/tags/origin/"+branch)

		Expect(os.WriteFile(filepath.Join(workDir, "hydrator.metadata"), []byte(`{"drySha": "dry-sha-2"}`), 0o644)).To(Succeed())
		mustGit(workDir, "commit", "-am", "Second commit")
		second := strings.TrimSpace(mustGit(workDir, "rev-parse", "HEAD"))
		mustGit(workDir, "push", "origin", branch)

		sha, err := g.GetBranchSha(ctx, branch, "")
		Expect(err).NotTo(HaveOccurred())
		Expect(sha).To(Equal(second))
		history, err := g.GetRevListFirstParent(ctx, g.TrackingRef(branch), 10)
		Expect(err).NotTo(HaveOccurred())
		Expect(history).To(Equal([]string{second, first}))
	})

	It("does not fetch a tag named origin/<branch> into the clone", func() {
		ctx := GinkgoT().Context()
		Expect(os.WriteFile(filepath.Join(workDir, "hydrator.metadata"), []byte(`{"drySha": "dry-sha-2"}`), 0o644)).To(Succeed())
		mustGit(workDir, "commit", "-am", "Second commit")
		second := strings.TrimSpace(mustGit(workDir, "rev-parse", "HEAD"))
		mustGit(workDir, "push", "origin", branch)
		mustGit(workDir, "tag", "origin/"+branch, second)
		mustGit(workDir, "push", "origin", "refs/tags/origin/"+branch)

		sha, err := g.GetBranchSha(ctx, branch, "")
		Expect(err).NotTo(HaveOccurred())
		Expect(sha).To(Equal(second))
		Expect(strings.TrimSpace(mustGit(g.ClonePath(), "for-each-ref", "refs/tags"))).To(BeEmpty())
	})
})

var _ = Describe("LsRemote", func() {
	var tempRepoDir string
	var workDir string

	BeforeEach(func() {
		// Create a temporary directory for the test repository
		var err error
		tempRepoDir, err = os.MkdirTemp("", "git-test-*")
		Expect(err).NotTo(HaveOccurred())

		By("Setting up a bare git repository")
		_, err = runGitCmd(tempRepoDir, "init", "--bare")
		Expect(err).NotTo(HaveOccurred())

		By("Creating a working directory with initial commit")
		workDir, err = os.MkdirTemp("", "git-work-*")
		Expect(err).NotTo(HaveOccurred())

		_, err = runGitCmd(workDir, "clone", tempRepoDir, ".")
		Expect(err).NotTo(HaveOccurred())

		_, err = runGitCmd(workDir, "config", "user.name", "Test User")
		Expect(err).NotTo(HaveOccurred())
		_, err = runGitCmd(workDir, "config", "user.email", "test@example.com")
		Expect(err).NotTo(HaveOccurred())
		_, err = runGitCmd(workDir, "config", "commit.gpgsign", "false")
		Expect(err).NotTo(HaveOccurred())

		err = os.WriteFile(filepath.Join(workDir, "README.md"), []byte("# Test Repo"), 0o644)
		Expect(err).NotTo(HaveOccurred())
		_, err = runGitCmd(workDir, "add", "README.md")
		Expect(err).NotTo(HaveOccurred())
		_, err = runGitCmd(workDir, "commit", "-m", "Initial commit")
		Expect(err).NotTo(HaveOccurred())

		defaultBranch, err := runGitCmd(workDir, "rev-parse", "--abbrev-ref", "HEAD")
		Expect(err).NotTo(HaveOccurred())
		defaultBranch = strings.TrimSpace(defaultBranch)

		_, err = runGitCmd(workDir, "push", "origin", defaultBranch)
		Expect(err).NotTo(HaveOccurred())
	})

	AfterEach(func() {
		if tempRepoDir != "" {
			Expect(os.RemoveAll(tempRepoDir)).To(Succeed())
		}
		if workDir != "" {
			Expect(os.RemoveAll(workDir)).To(Succeed())
		}
	})

	Context("When some branches are missing", func() {
		It("should provide a clear error message indicating which branches don't exist", func() {
			By("Creating only development and staging branches")
			_, err := runGitCmd(workDir, "checkout", "-b", "environment/development")
			Expect(err).NotTo(HaveOccurred())
			err = os.WriteFile(filepath.Join(workDir, "dev.txt"), []byte("dev"), 0o644)
			Expect(err).NotTo(HaveOccurred())
			_, err = runGitCmd(workDir, "add", "dev.txt")
			Expect(err).NotTo(HaveOccurred())
			_, err = runGitCmd(workDir, "commit", "-m", "Dev commit")
			Expect(err).NotTo(HaveOccurred())
			_, err = runGitCmd(workDir, "push", "origin", "environment/development")
			Expect(err).NotTo(HaveOccurred())

			_, err = runGitCmd(workDir, "checkout", "-b", "environment/staging")
			Expect(err).NotTo(HaveOccurred())
			err = os.WriteFile(filepath.Join(workDir, "staging.txt"), []byte("staging"), 0o644)
			Expect(err).NotTo(HaveOccurred())
			_, err = runGitCmd(workDir, "add", "staging.txt")
			Expect(err).NotTo(HaveOccurred())
			_, err = runGitCmd(workDir, "commit", "-m", "Staging commit")
			Expect(err).NotTo(HaveOccurred())
			_, err = runGitCmd(workDir, "push", "origin", "environment/staging")
			Expect(err).NotTo(HaveOccurred())

			By("Calling LsRemote with development, staging, and prod branches (prod doesn't exist)")
			repo := &v1alpha1.GitRepository{
				Spec: v1alpha1.GitRepositorySpec{
					GitHub: &v1alpha1.GitHubRepo{
						Owner: "test-owner",
						Name:  "testrepo",
					},
					ScmProviderRef: v1alpha1.ScmProviderObjectReference{
						Kind: "ScmProvider",
						Name: "testprovider",
					},
				},
				Name:      "testrepo",
				Namespace: "default",
			}
			gap := &fakeGitProvider{tempDirPath: tempRepoDir}

			_, err = git.LsRemote(
				context.Background(),
				gap,
				repo,
				"environment/development",
				"environment/prod",
				"environment/staging",
			)
			Expect(err).To(HaveOccurred())

			By("Verifying the error message is helpful")
			Expect(err.Error()).To(ContainSubstring("missing branches: [environment/prod]"))
			Expect(err.Error()).To(ContainSubstring("(these branches may not exist yet"))
			Expect(err.Error()).To(ContainSubstring("check your PromotionStrategy"))
		})
	})

	Context("When multiple branches are missing", func() {
		It("should list all missing branches in the error message", func() {
			By("Creating only the development branch")
			_, err := runGitCmd(workDir, "checkout", "-b", "environment/development")
			Expect(err).NotTo(HaveOccurred())
			err = os.WriteFile(filepath.Join(workDir, "dev.txt"), []byte("dev"), 0o644)
			Expect(err).NotTo(HaveOccurred())
			_, err = runGitCmd(workDir, "add", "dev.txt")
			Expect(err).NotTo(HaveOccurred())
			_, err = runGitCmd(workDir, "commit", "-m", "Dev commit")
			Expect(err).NotTo(HaveOccurred())
			_, err = runGitCmd(workDir, "push", "origin", "environment/development")
			Expect(err).NotTo(HaveOccurred())

			By("Calling LsRemote with development, staging, and prod branches")
			repo := &v1alpha1.GitRepository{
				Spec: v1alpha1.GitRepositorySpec{
					GitHub: &v1alpha1.GitHubRepo{
						Owner: "test-owner",
						Name:  "testrepo",
					},
					ScmProviderRef: v1alpha1.ScmProviderObjectReference{
						Kind: "ScmProvider",
						Name: "testprovider",
					},
				},
				Name:      "testrepo",
				Namespace: "default",
			}
			gap := &fakeGitProvider{tempDirPath: tempRepoDir}

			_, err = git.LsRemote(
				context.Background(),
				gap,
				repo,
				"environment/development",
				"environment/prod",
				"environment/staging",
			)
			Expect(err).To(HaveOccurred())

			By("Verifying all missing branches are listed")
			Expect(err.Error()).To(ContainSubstring("missing branches:"))
			Expect(err.Error()).To(ContainSubstring("environment/prod"))
			Expect(err.Error()).To(ContainSubstring("environment/staging"))
		})
	})

	// ls-remote matches a pattern against the tail of each ref name, so a bare branch name also
	// selects every branch whose name ends with it.
	Context("When another branch's name ends with a requested branch", func() {
		repo := &v1alpha1.GitRepository{
			Spec: v1alpha1.GitRepositorySpec{
				GitHub:         &v1alpha1.GitHubRepo{Owner: "test-owner", Name: "testrepo"},
				ScmProviderRef: v1alpha1.ScmProviderObjectReference{Kind: "ScmProvider", Name: "testprovider"},
			},
			Name:      "testrepo",
			Namespace: "default",
		}

		pushBranch := func(branch, file string) string {
			GinkgoHelper()
			_, err := runGitCmd(workDir, "checkout", "-b", branch)
			Expect(err).NotTo(HaveOccurred())
			Expect(os.WriteFile(filepath.Join(workDir, file), []byte(branch), 0o644)).To(Succeed())
			_, err = runGitCmd(workDir, "add", file)
			Expect(err).NotTo(HaveOccurred())
			_, err = runGitCmd(workDir, "commit", "-m", "Commit on "+branch)
			Expect(err).NotTo(HaveOccurred())
			_, err = runGitCmd(workDir, "push", "origin", branch)
			Expect(err).NotTo(HaveOccurred())
			sha, err := runGitCmd(workDir, "rev-parse", "HEAD")
			Expect(err).NotTo(HaveOccurred())
			return strings.TrimSpace(sha)
		}

		It("finds a branch when another branch's name ends with it", func() {
			devSha := pushBranch("environment/development", "dev.txt")
			teamSha := pushBranch("team/environment/development", "team.txt")
			Expect(teamSha).NotTo(Equal(devSha))
			gap := &fakeGitProvider{tempDirPath: tempRepoDir}

			shas, err := git.LsRemote(context.Background(), gap, repo, "environment/development")
			Expect(err).NotTo(HaveOccurred())
			Expect(shas).To(Equal(map[string]string{"environment/development": devSha}))

			shas, err = git.LsRemote(context.Background(), gap, repo, "team/environment/development", "environment/development")
			Expect(err).NotTo(HaveOccurred())
			Expect(shas).To(Equal(map[string]string{
				"environment/development":      devSha,
				"team/environment/development": teamSha,
			}))
		})

		It("reports a branch as missing when only a longer branch name ends with it", func() {
			pushBranch("team/environment/prod", "team.txt")
			gap := &fakeGitProvider{tempDirPath: tempRepoDir}

			_, err := git.LsRemote(context.Background(), gap, repo, "environment/prod")
			Expect(err).To(MatchError(ContainSubstring("missing branches: [environment/prod]")))
		})
	})
})

var _ = Describe("HasConflict", func() {
	var tempRepoDir string
	var workDir string
	var defaultBranch string
	var repo *v1alpha1.GitRepository
	var g *git.EnvironmentOperations

	BeforeEach(func() {
		var err error
		tempRepoDir, err = os.MkdirTemp("", "git-test-*")
		Expect(err).NotTo(HaveOccurred())

		_, err = runGitCmd(tempRepoDir, "init", "--bare")
		Expect(err).NotTo(HaveOccurred())

		workDir, err = os.MkdirTemp("", "git-work-*")
		Expect(err).NotTo(HaveOccurred())

		_, err = runGitCmd(workDir, "clone", tempRepoDir, ".")
		Expect(err).NotTo(HaveOccurred())

		_, err = runGitCmd(workDir, "config", "user.name", "Test User")
		Expect(err).NotTo(HaveOccurred())
		_, err = runGitCmd(workDir, "config", "user.email", "test@example.com")
		Expect(err).NotTo(HaveOccurred())
		_, err = runGitCmd(workDir, "config", "commit.gpgsign", "false")
		Expect(err).NotTo(HaveOccurred())

		Expect(os.MkdirAll(filepath.Join(workDir, "apps", "app-one"), 0o755)).To(Succeed())
		Expect(os.MkdirAll(filepath.Join(workDir, "apps", "app-two"), 0o755)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(workDir, "apps", "app-one", "config.yaml"), []byte("version: base\n"), 0o644)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(workDir, "apps", "app-two", "config.yaml"), []byte("version: base\n"), 0o644)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(workDir, "hydrator.metadata"), []byte(`{"drySha":"base"}`), 0o644)).To(Succeed())
		_, err = runGitCmd(workDir, "add", "-A")
		Expect(err).NotTo(HaveOccurred())
		_, err = runGitCmd(workDir, "commit", "-m", "base")
		Expect(err).NotTo(HaveOccurred())

		out, err := runGitCmd(workDir, "rev-parse", "--abbrev-ref", "HEAD")
		Expect(err).NotTo(HaveOccurred())
		defaultBranch = strings.TrimSpace(out)

		_, err = runGitCmd(workDir, "push", "-u", "origin", defaultBranch)
		Expect(err).NotTo(HaveOccurred())

		repo = &v1alpha1.GitRepository{
			Spec: v1alpha1.GitRepositorySpec{
				GitHub: &v1alpha1.GitHubRepo{
					Owner: "test-owner",
					Name:  "testrepo",
				},
				ScmProviderRef: v1alpha1.ScmProviderObjectReference{
					Kind: "ScmProvider",
					Name: "testprovider",
				},
			},
			Name:      "testrepo",
			Namespace: "default",
		}
	})

	AfterEach(func() {
		if tempRepoDir != "" {
			Expect(os.RemoveAll(tempRepoDir)).To(Succeed())
		}
		if workDir != "" {
			Expect(os.RemoveAll(workDir)).To(Succeed())
		}
	})

	createBranch := func(branch string, files map[string]string, commitMessage string) {
		_, err := runGitCmd(workDir, "checkout", "-b", branch, defaultBranch)
		Expect(err).NotTo(HaveOccurred())
		for relPath, content := range files {
			full := filepath.Join(workDir, relPath)
			Expect(os.MkdirAll(filepath.Dir(full), 0o755)).To(Succeed())
			Expect(os.WriteFile(full, []byte(content), 0o644)).To(Succeed())
		}
		_, err = runGitCmd(workDir, "add", "-A")
		Expect(err).NotTo(HaveOccurred())
		_, err = runGitCmd(workDir, "commit", "-m", commitMessage)
		Expect(err).NotTo(HaveOccurred())
		_, err = runGitCmd(workDir, "push", "-u", "origin", branch)
		Expect(err).NotTo(HaveOccurred())
		_, err = runGitCmd(workDir, "checkout", defaultBranch)
		Expect(err).NotTo(HaveOccurred())
	}

	prepareEnvOps := func() {
		gap := &fakeGitProvider{tempDirPath: tempRepoDir}
		g = git.NewEnvironmentOperations(repo, gap, "default/testrepo")
		Expect(g.CloneRepo(GinkgoT().Context())).To(Succeed())
		_, err := g.GetBranchSha(GinkgoT().Context(), "active", "")
		Expect(err).NotTo(HaveOccurred())
		_, err = g.GetBranchSha(GinkgoT().Context(), "proposed", "")
		Expect(err).NotTo(HaveOccurred())
	}

	It("returns false when active and proposed touch disjoint files", func() {
		createBranch("active", map[string]string{
			"apps/app-one/config.yaml": "version: active\n",
		}, "active app-one")
		createBranch("proposed", map[string]string{
			"apps/app-two/config.yaml": "version: proposed\n",
		}, "proposed app-two")

		prepareEnvOps()

		hasConflict, err := g.HasConflict(GinkgoT().Context(), "proposed", "active")
		Expect(err).NotTo(HaveOccurred())
		Expect(hasConflict).To(BeFalse())
	})

	It("returns true when active and proposed both modify the same file", func() {
		createBranch("active", map[string]string{
			"apps/app-one/config.yaml": "version: active\n",
		}, "active app-one")
		createBranch("proposed", map[string]string{
			"apps/app-one/config.yaml": "version: proposed\n",
		}, "proposed app-one")

		prepareEnvOps()

		hasConflict, err := g.HasConflict(GinkgoT().Context(), "proposed", "active")
		Expect(err).NotTo(HaveOccurred())
		Expect(hasConflict).To(BeTrue())
	})

	It("returns true when active and proposed have unrelated histories", func() {
		_, err := runGitCmd(workDir, "checkout", "--orphan", "active")
		Expect(err).NotTo(HaveOccurred())
		_, err = runGitCmd(workDir, "rm", "-rf", "--ignore-unmatch", ".")
		Expect(err).NotTo(HaveOccurred())
		_, err = runGitCmd(workDir, "commit", "--allow-empty", "-m", "orphaned active")
		Expect(err).NotTo(HaveOccurred())
		_, err = runGitCmd(workDir, "push", "-u", "origin", "active")
		Expect(err).NotTo(HaveOccurred())
		_, err = runGitCmd(workDir, "checkout", defaultBranch)
		Expect(err).NotTo(HaveOccurred())

		createBranch("proposed", map[string]string{
			"apps/app-one/config.yaml": "version: proposed\n",
		}, "proposed from default")

		prepareEnvOps()

		hasConflict, err := g.HasConflict(GinkgoT().Context(), "proposed", "active")
		Expect(err).NotTo(HaveOccurred())
		Expect(hasConflict).To(BeTrue())
	})

	It("returns true when disjoint app paths share modifications to root hydrator.metadata", func() {
		createBranch("active", map[string]string{
			"apps/app-one/config.yaml": "version: active\n",
			"hydrator.metadata":        `{"drySha":"dry-one"}`,
		}, "active app-one + root metadata")
		createBranch("proposed", map[string]string{
			"apps/app-two/config.yaml": "version: proposed\n",
			"hydrator.metadata":        `{"drySha":"dry-two"}`,
		}, "proposed app-two + root metadata")

		prepareEnvOps()

		hasConflict, err := g.HasConflict(GinkgoT().Context(), "proposed", "active")
		Expect(err).NotTo(HaveOccurred())
		Expect(hasConflict).To(BeTrue())
	})

	It("returns true when a sibling branch still has different root hydrator.metadata after another sibling has merged into active", func() {
		_, err := runGitCmd(workDir, "checkout", "-b", "active", defaultBranch)
		Expect(err).NotTo(HaveOccurred())
		Expect(os.Remove(filepath.Join(workDir, "hydrator.metadata"))).To(Succeed())
		_, err = runGitCmd(workDir, "add", "-A")
		Expect(err).NotTo(HaveOccurred())
		_, err = runGitCmd(workDir, "commit", "-m", "active: empty base")
		Expect(err).NotTo(HaveOccurred())
		_, err = runGitCmd(workDir, "push", "-u", "origin", "active")
		Expect(err).NotTo(HaveOccurred())

		_, err = runGitCmd(workDir, "checkout", "-b", "first", "active")
		Expect(err).NotTo(HaveOccurred())
		Expect(os.WriteFile(filepath.Join(workDir, "hydrator.metadata"), []byte(`{"drySha":"first-dry"}`), 0o644)).To(Succeed())
		_, err = runGitCmd(workDir, "add", "-A")
		Expect(err).NotTo(HaveOccurred())
		_, err = runGitCmd(workDir, "commit", "-m", "first adds root metadata")
		Expect(err).NotTo(HaveOccurred())
		_, err = runGitCmd(workDir, "push", "-u", "origin", "first")
		Expect(err).NotTo(HaveOccurred())

		_, err = runGitCmd(workDir, "checkout", "-b", "second", "active")
		Expect(err).NotTo(HaveOccurred())
		Expect(os.WriteFile(filepath.Join(workDir, "hydrator.metadata"), []byte(`{"drySha":"second-dry"}`), 0o644)).To(Succeed())
		_, err = runGitCmd(workDir, "add", "-A")
		Expect(err).NotTo(HaveOccurred())
		_, err = runGitCmd(workDir, "commit", "-m", "second adds root metadata")
		Expect(err).NotTo(HaveOccurred())
		_, err = runGitCmd(workDir, "push", "-u", "origin", "second")
		Expect(err).NotTo(HaveOccurred())

		_, err = runGitCmd(workDir, "checkout", "active")
		Expect(err).NotTo(HaveOccurred())
		_, err = runGitCmd(workDir, "merge", "--no-ff", "-m", "merge first into active", "first")
		Expect(err).NotTo(HaveOccurred())
		_, err = runGitCmd(workDir, "push", "origin", "active")
		Expect(err).NotTo(HaveOccurred())

		gap := &fakeGitProvider{tempDirPath: tempRepoDir}
		g = git.NewEnvironmentOperations(repo, gap, "default/testrepo")
		Expect(g.CloneRepo(GinkgoT().Context())).To(Succeed())
		_, err = g.GetBranchSha(GinkgoT().Context(), "active", "")
		Expect(err).NotTo(HaveOccurred())
		_, err = g.GetBranchSha(GinkgoT().Context(), "second", "")
		Expect(err).NotTo(HaveOccurred())

		hasConflict, err := g.HasConflict(GinkgoT().Context(), "second", "active")
		Expect(err).NotTo(HaveOccurred())
		Expect(hasConflict).To(BeTrue())
	})

	// Tags named origin/<branch> must not change which commit a conflict is resolved against.
	It("resolves the conflict on the proposed branch, not on a tag named origin/<branch>", func() {
		createBranch("active", map[string]string{
			"apps/app-one/config.yaml": "version: active\n",
		}, "active app-one")
		createBranch("proposed", map[string]string{
			"apps/app-one/config.yaml": "version: proposed\n",
		}, "proposed app-one")
		mustGit(workDir, "tag", "origin/proposed", "HEAD")
		mustGit(workDir, "push", "origin", "refs/tags/origin/proposed")

		prepareEnvOps()
		proposed := strings.TrimSpace(mustGit(tempRepoDir, "rev-parse", "refs/heads/proposed"))

		hasConflict, err := g.HasConflict(GinkgoT().Context(), "proposed", "active")
		Expect(err).NotTo(HaveOccurred())
		Expect(hasConflict).To(BeTrue())

		Expect(g.MergeWithOursStrategy(GinkgoT().Context(), "proposed", "active")).To(Succeed())

		resolved := strings.TrimSpace(mustGit(tempRepoDir, "rev-parse", "refs/heads/proposed"))
		Expect(strings.TrimSpace(mustGit(tempRepoDir, "rev-parse", resolved+"^1"))).To(Equal(proposed))
		Expect(mustGit(tempRepoDir, "show", resolved+":apps/app-one/config.yaml")).To(Equal("version: proposed\n"))
	})
})

var _ = Describe("ActivePath support", func() {
	var tempRepoDir string
	var workDir string
	var repo *v1alpha1.GitRepository
	var g *git.EnvironmentOperations

	BeforeEach(func() {
		var err error
		tempRepoDir, err = os.MkdirTemp("", "git-test-*")
		Expect(err).NotTo(HaveOccurred())

		_, err = runGitCmd(tempRepoDir, "init", "--bare")
		Expect(err).NotTo(HaveOccurred())

		workDir, err = os.MkdirTemp("", "git-work-*")
		Expect(err).NotTo(HaveOccurred())

		_, err = runGitCmd(workDir, "clone", tempRepoDir, ".")
		Expect(err).NotTo(HaveOccurred())
		_, err = runGitCmd(workDir, "config", "user.name", "Test User")
		Expect(err).NotTo(HaveOccurred())
		_, err = runGitCmd(workDir, "config", "user.email", "test@example.com")
		Expect(err).NotTo(HaveOccurred())
		_, err = runGitCmd(workDir, "config", "commit.gpgsign", "false")
		Expect(err).NotTo(HaveOccurred())

		repo = &v1alpha1.GitRepository{
			Spec: v1alpha1.GitRepositorySpec{
				GitHub: &v1alpha1.GitHubRepo{Owner: "test-owner", Name: "testrepo"},
				ScmProviderRef: v1alpha1.ScmProviderObjectReference{
					Kind: "ScmProvider",
					Name: "testprovider",
				},
			},
			Name: "testrepo", Namespace: "default",
		}
	})

	AfterEach(func() {
		if tempRepoDir != "" {
			Expect(os.RemoveAll(tempRepoDir)).To(Succeed())
		}
		if workDir != "" {
			Expect(os.RemoveAll(workDir)).To(Succeed())
		}
	})

	It("reads activePath hydrator.metadata from the branch tip via GetShaMetadataFromFile", func() {
		err := os.WriteFile(filepath.Join(workDir, "README.md"), []byte("root"), 0o644)
		Expect(err).NotTo(HaveOccurred())
		Expect(os.MkdirAll(filepath.Join(workDir, "apps", "app-one"), 0o755)).To(Succeed())
		err = os.WriteFile(filepath.Join(workDir, "hydrator.metadata"), []byte(`{"drySha":"root-sha"}`), 0o644)
		Expect(err).NotTo(HaveOccurred())
		err = os.WriteFile(filepath.Join(workDir, "apps", "app-one", "hydrator.metadata"), []byte(`{"drySha":"app-sha"}`), 0o644)
		Expect(err).NotTo(HaveOccurred())
		_, err = runGitCmd(workDir, "add", "-A")
		Expect(err).NotTo(HaveOccurred())
		_, err = runGitCmd(workDir, "commit", "-m", "init")
		Expect(err).NotTo(HaveOccurred())
		_, err = runGitCmd(workDir, "branch", "-M", "environment/development")
		Expect(err).NotTo(HaveOccurred())
		_, err = runGitCmd(workDir, "push", "-u", "origin", "environment/development")
		Expect(err).NotTo(HaveOccurred())

		gap := &fakeGitProvider{tempDirPath: tempRepoDir}
		g = git.NewEnvironmentOperations(repo, gap, "default/testrepo")
		Expect(g.CloneRepo(GinkgoT().Context())).To(Succeed())

		branchSha, err := g.GetBranchSha(GinkgoT().Context(), "environment/development", "")
		Expect(err).NotTo(HaveOccurred())
		Expect(branchSha).NotTo(BeEmpty())

		Expect(g.LoadCommitAndMetadataBlobs(GinkgoT().Context(), "apps/app-one", branchSha)).To(Succeed())

		metadata, err := g.GetShaMetadataFromFile(GinkgoT().Context(), branchSha, "apps/app-one")
		Expect(err).NotTo(HaveOccurred())
		Expect(metadata.Sha).To(Equal("app-sha"))

		commitSha, err := runGitCmd(workDir, "rev-parse", "environment/development")
		Expect(err).NotTo(HaveOccurred())
		Expect(strings.TrimSpace(commitSha)).To(Equal(branchSha))
	})

	It("GetShaMetadataFromFile returns empty without error when the path is absent from the commit", func() {
		Expect(os.MkdirAll(filepath.Join(workDir, "apps", "app-one"), 0o755)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(workDir, "apps", "app-one", "config.yaml"), []byte("version: active\n"), 0o644)).To(Succeed())
		_, err := runGitCmd(workDir, "add", "-A")
		Expect(err).NotTo(HaveOccurred())
		_, err = runGitCmd(workDir, "commit", "-m", "active without app-one metadata")
		Expect(err).NotTo(HaveOccurred())
		_, err = runGitCmd(workDir, "branch", "-M", "active")
		Expect(err).NotTo(HaveOccurred())
		_, err = runGitCmd(workDir, "push", "-u", "origin", "active")
		Expect(err).NotTo(HaveOccurred())

		gap := &fakeGitProvider{tempDirPath: tempRepoDir}
		g = git.NewEnvironmentOperations(repo, gap, "default/testrepo")
		Expect(g.CloneRepo(GinkgoT().Context())).To(Succeed())
		_, err = g.GetBranchSha(GinkgoT().Context(), "active", "")
		Expect(err).NotTo(HaveOccurred())

		commitSha, err := runGitCmd(workDir, "rev-parse", "active")
		Expect(err).NotTo(HaveOccurred())
		commitSha = strings.TrimSpace(commitSha)

		metadata, err := g.GetShaMetadataFromFile(GinkgoT().Context(), commitSha, "apps/app-one")
		Expect(err).NotTo(HaveOccurred(), "a missing path in the commit tree must degrade to empty metadata")
		Expect(metadata.Sha).To(BeEmpty())
	})

	It("GetShaMetadataFromFile returns an error for an unknown commit sha", func() {
		Expect(os.WriteFile(filepath.Join(workDir, "hydrator.metadata"), []byte(`{"drySha":"abc123"}`), 0o644)).To(Succeed())
		_, err := runGitCmd(workDir, "add", "hydrator.metadata")
		Expect(err).NotTo(HaveOccurred())
		_, err = runGitCmd(workDir, "commit", "-m", "init")
		Expect(err).NotTo(HaveOccurred())
		defaultBranch, err := runGitCmd(workDir, "rev-parse", "--abbrev-ref", "HEAD")
		Expect(err).NotTo(HaveOccurred())
		_, err = runGitCmd(workDir, "push", "-u", "origin", strings.TrimSpace(defaultBranch))
		Expect(err).NotTo(HaveOccurred())

		gap := &fakeGitProvider{tempDirPath: tempRepoDir}
		g = git.NewEnvironmentOperations(repo, gap, "default/testrepo")
		Expect(g.CloneRepo(GinkgoT().Context())).To(Succeed())

		_, err = g.GetShaMetadataFromFile(GinkgoT().Context(), "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef", "")
		Expect(err).To(HaveOccurred(), "unknown revisions must not be treated as a missing path")
		_, isMalformed := errors.AsType[*git.MalformedHydratorMetadataError](err)
		Expect(isMalformed).To(BeFalse(), "an unreadable revision is not a malformed-metadata failure")
	})

	It("GetShaMetadataFromFile returns a typed error when the metadata blob does not parse", func() {
		Expect(os.WriteFile(filepath.Join(workDir, "hydrator.metadata"), []byte("this is not json"), 0o644)).To(Succeed())
		_, err := runGitCmd(workDir, "add", "hydrator.metadata")
		Expect(err).NotTo(HaveOccurred())
		_, err = runGitCmd(workDir, "commit", "-m", "malformed metadata")
		Expect(err).NotTo(HaveOccurred())
		defaultBranch, err := runGitCmd(workDir, "rev-parse", "--abbrev-ref", "HEAD")
		Expect(err).NotTo(HaveOccurred())
		_, err = runGitCmd(workDir, "push", "-u", "origin", strings.TrimSpace(defaultBranch))
		Expect(err).NotTo(HaveOccurred())

		gap := &fakeGitProvider{tempDirPath: tempRepoDir}
		g = git.NewEnvironmentOperations(repo, gap, "default/testrepo")
		Expect(g.CloneRepo(GinkgoT().Context())).To(Succeed())
		_, err = g.GetBranchSha(GinkgoT().Context(), strings.TrimSpace(defaultBranch), "")
		Expect(err).NotTo(HaveOccurred())

		commitSha, err := runGitCmd(workDir, "rev-parse", "HEAD")
		Expect(err).NotTo(HaveOccurred())
		commitSha = strings.TrimSpace(commitSha)

		_, err = g.GetShaMetadataFromFile(GinkgoT().Context(), commitSha, "")
		Expect(err).To(HaveOccurred())
		malformed, isMalformed := errors.AsType[*git.MalformedHydratorMetadataError](err)
		Expect(isMalformed).To(BeTrue(), "callers discriminate on the type, not the message")
		Expect(malformed.Revision).To(Equal(commitSha))
		Expect(malformed.Path).To(Equal("hydrator.metadata"))
		Expect(malformed.Unwrap()).To(HaveOccurred(), "the decode failure stays in the chain")
	})

	It("path-scoped merge: proposed wins inside activePath, active wins outside on conflict", func() {
		base := map[string]string{
			"apps/app-one/config.yaml": "version: base\n",
			"apps/app-two/config.yaml": "version: base\n",
		}
		for filePath, content := range base {
			Expect(os.MkdirAll(filepath.Dir(filepath.Join(workDir, filePath)), 0o755)).To(Succeed())
			Expect(os.WriteFile(filepath.Join(workDir, filePath), []byte(content), 0o644)).To(Succeed())
		}
		metadata := map[string]string{"drySha": "base"}
		m, err := json.Marshal(metadata)
		Expect(err).NotTo(HaveOccurred())
		Expect(os.WriteFile(filepath.Join(workDir, "apps", "app-one", "hydrator.metadata"), m, 0o644)).To(Succeed())
		_, err = runGitCmd(workDir, "add", "-A")
		Expect(err).NotTo(HaveOccurred())
		_, err = runGitCmd(workDir, "commit", "-m", "base")
		Expect(err).NotTo(HaveOccurred())
		_, err = runGitCmd(workDir, "branch", "-M", "active")
		Expect(err).NotTo(HaveOccurred())
		_, err = runGitCmd(workDir, "push", "-u", "origin", "active")
		Expect(err).NotTo(HaveOccurred())

		_, err = runGitCmd(workDir, "checkout", "-b", "proposed-app-one-next")
		Expect(err).NotTo(HaveOccurred())
		Expect(os.WriteFile(filepath.Join(workDir, "apps", "app-one", "config.yaml"), []byte("version: proposed\n"), 0o644)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(workDir, "apps", "app-two", "config.yaml"), []byte("version: proposed\n"), 0o644)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(workDir, "hydrator.metadata"), []byte(`{"drySha":"proposed-root"}`), 0o644)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(workDir, "apps", "app-one", "hydrator.metadata"), []byte(`{"drySha":"proposed"}`), 0o644)).To(Succeed())
		_, err = runGitCmd(workDir, "add", "-A")
		Expect(err).NotTo(HaveOccurred())
		_, err = runGitCmd(workDir, "commit", "-m", "proposed")
		Expect(err).NotTo(HaveOccurred())
		_, err = runGitCmd(workDir, "push", "-u", "origin", "proposed-app-one-next")
		Expect(err).NotTo(HaveOccurred())

		_, err = runGitCmd(workDir, "checkout", "active")
		Expect(err).NotTo(HaveOccurred())
		Expect(os.WriteFile(filepath.Join(workDir, "hydrator.metadata"), []byte(`{"drySha":"active-root"}`), 0o644)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(workDir, "apps", "app-one", "config.yaml"), []byte("version: active\n"), 0o644)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(workDir, "apps", "app-two", "config.yaml"), []byte("version: active\n"), 0o644)).To(Succeed())
		_, err = runGitCmd(workDir, "add", "-A")
		Expect(err).NotTo(HaveOccurred())
		_, err = runGitCmd(workDir, "commit", "-m", "active")
		Expect(err).NotTo(HaveOccurred())
		_, err = runGitCmd(workDir, "push", "origin", "active")
		Expect(err).NotTo(HaveOccurred())

		proposedTip := strings.TrimSpace(mustGit(workDir, "rev-parse", "proposed-app-one-next"))
		activeTip := strings.TrimSpace(mustGit(workDir, "rev-parse", "active"))

		gap := &fakeGitProvider{tempDirPath: tempRepoDir}
		g = git.NewEnvironmentOperations(repo, gap, "default/testrepo")
		Expect(g.CloneRepo(GinkgoT().Context())).To(Succeed())
		_, err = g.GetBranchSha(GinkgoT().Context(), "proposed-app-one-next", "")
		Expect(err).NotTo(HaveOccurred())
		_, err = g.GetBranchSha(GinkgoT().Context(), "active", "")
		Expect(err).NotTo(HaveOccurred())

		err = g.MergeWithOursStrategyForPath(GinkgoT().Context(), "proposed-app-one-next", "active", "apps/app-one")
		Expect(err).NotTo(HaveOccurred())

		_, err = runGitCmd(workDir, "fetch", "origin")
		Expect(err).NotTo(HaveOccurred())

		// The pushed commit must record proposed and active as its two parents (ours-style topology).
		parents := strings.Fields(mustGit(workDir, "rev-list", "--parents", "-n", "1", "origin/proposed-app-one-next"))
		Expect(parents[1:]).To(ConsistOf(proposedTip, activeTip), "merge commit parents must be [proposed, active]")

		_, err = runGitCmd(workDir, "checkout", "-B", "proposed-app-one-next", "origin/proposed-app-one-next")
		Expect(err).NotTo(HaveOccurred())

		appOneContent, err := os.ReadFile(filepath.Join(workDir, "apps", "app-one", "config.yaml"))
		Expect(err).NotTo(HaveOccurred())
		Expect(strings.TrimSpace(string(appOneContent))).To(Equal("version: proposed"),
			"inside activePath, proposed wins")

		appTwoContent, err := os.ReadFile(filepath.Join(workDir, "apps", "app-two", "config.yaml"))
		Expect(err).NotTo(HaveOccurred())
		Expect(strings.TrimSpace(string(appTwoContent))).To(Equal("version: active"),
			"outside activePath, active wins on conflict")

		rootMetadata, err := os.ReadFile(filepath.Join(workDir, "hydrator.metadata"))
		Expect(err).NotTo(HaveOccurred())
		Expect(strings.TrimSpace(string(rootMetadata))).To(ContainSubstring("active-root"),
			"root hydrator.metadata is no longer special-cased: outside activePath, active wins on conflict")

		// The push leaves origin/<proposed> at the pre-push tip. HasConflict reads that ref.
		Expect(g.FetchBranch(GinkgoT().Context(), "proposed-app-one-next")).To(Succeed())
		hasConflict, err := g.HasConflict(GinkgoT().Context(), "proposed-app-one-next", "active")
		Expect(err).NotTo(HaveOccurred())
		Expect(hasConflict).To(BeFalse(), "resolved proposed branch should merge cleanly into active for SCM")
	})

	It("removes files deleted in the proposed branch from activePath during conflict resolution", func() {
		base := map[string]string{
			"apps/app-one/config.yaml": "version: base\n",
			"apps/app-one/extra.yaml":  "extra: base\n",
			"apps/app-two/config.yaml": "version: base\n",
		}
		for filePath, content := range base {
			Expect(os.MkdirAll(filepath.Dir(filepath.Join(workDir, filePath)), 0o755)).To(Succeed())
			Expect(os.WriteFile(filepath.Join(workDir, filePath), []byte(content), 0o644)).To(Succeed())
		}
		metadata := map[string]string{"drySha": "base"}
		m, err := json.Marshal(metadata)
		Expect(err).NotTo(HaveOccurred())
		Expect(os.WriteFile(filepath.Join(workDir, "apps", "app-one", "hydrator.metadata"), m, 0o644)).To(Succeed())
		_, err = runGitCmd(workDir, "add", "-A")
		Expect(err).NotTo(HaveOccurred())
		_, err = runGitCmd(workDir, "commit", "-m", "base")
		Expect(err).NotTo(HaveOccurred())
		_, err = runGitCmd(workDir, "branch", "-M", "active")
		Expect(err).NotTo(HaveOccurred())
		_, err = runGitCmd(workDir, "push", "-u", "origin", "active")
		Expect(err).NotTo(HaveOccurred())

		// Proposed branch: extra.yaml is deleted from apps/app-one
		_, err = runGitCmd(workDir, "checkout", "-b", "proposed-app-one-next")
		Expect(err).NotTo(HaveOccurred())
		Expect(os.WriteFile(filepath.Join(workDir, "apps", "app-one", "config.yaml"), []byte("version: proposed\n"), 0o644)).To(Succeed())
		Expect(os.Remove(filepath.Join(workDir, "apps", "app-one", "extra.yaml"))).To(Succeed())
		_, err = runGitCmd(workDir, "add", "-A")
		Expect(err).NotTo(HaveOccurred())
		_, err = runGitCmd(workDir, "commit", "-m", "proposed")
		Expect(err).NotTo(HaveOccurred())
		_, err = runGitCmd(workDir, "push", "-u", "origin", "proposed-app-one-next")
		Expect(err).NotTo(HaveOccurred())

		// Advance active branch so a conflict exists
		_, err = runGitCmd(workDir, "checkout", "active")
		Expect(err).NotTo(HaveOccurred())
		Expect(os.WriteFile(filepath.Join(workDir, "apps", "app-one", "config.yaml"), []byte("version: active\n"), 0o644)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(workDir, "apps", "app-two", "config.yaml"), []byte("version: active\n"), 0o644)).To(Succeed())
		_, err = runGitCmd(workDir, "add", "-A")
		Expect(err).NotTo(HaveOccurred())
		_, err = runGitCmd(workDir, "commit", "-m", "active advance")
		Expect(err).NotTo(HaveOccurred())
		_, err = runGitCmd(workDir, "push", "origin", "active")
		Expect(err).NotTo(HaveOccurred())

		gap := &fakeGitProvider{tempDirPath: tempRepoDir}
		g = git.NewEnvironmentOperations(repo, gap, "default/testrepo")
		Expect(g.CloneRepo(GinkgoT().Context())).To(Succeed())
		_, err = g.GetBranchSha(GinkgoT().Context(), "proposed-app-one-next", "")
		Expect(err).NotTo(HaveOccurred())
		_, err = g.GetBranchSha(GinkgoT().Context(), "active", "")
		Expect(err).NotTo(HaveOccurred())

		err = g.MergeWithOursStrategyForPath(GinkgoT().Context(), "proposed-app-one-next", "active", "apps/app-one")
		Expect(err).NotTo(HaveOccurred())

		_, err = runGitCmd(workDir, "fetch", "origin")
		Expect(err).NotTo(HaveOccurred())
		_, err = runGitCmd(workDir, "checkout", "-B", "proposed-app-one-next", "origin/proposed-app-one-next")
		Expect(err).NotTo(HaveOccurred())

		// extra.yaml was deleted in proposed branch — must not be present after merge
		_, err = os.Stat(filepath.Join(workDir, "apps", "app-one", "extra.yaml"))
		Expect(os.IsNotExist(err)).To(BeTrue(), "extra.yaml deleted in proposed branch should not exist after merge")

		// config.yaml should carry proposed content
		appOneContent, err := os.ReadFile(filepath.Join(workDir, "apps", "app-one", "config.yaml"))
		Expect(err).NotTo(HaveOccurred())
		Expect(strings.TrimSpace(string(appOneContent))).To(Equal("version: proposed"))

		// app-two is outside activePath — must keep active content
		appTwoContent, err := os.ReadFile(filepath.Join(workDir, "apps", "app-two", "config.yaml"))
		Expect(err).NotTo(HaveOccurred())
		Expect(strings.TrimSpace(string(appTwoContent))).To(Equal("version: active"))
	})
})

var _ = Describe("gitHTTPHeaderEnv", func() {
	It("sets a URL-scoped extraHeader through env-based git config", func() {
		Expect(git.GitHTTPHeaderEnv("https://scm.example.com/", "Authorization: Bearer s3cret")).To(Equal([]string{
			"GIT_CONFIG_COUNT=1",
			"GIT_CONFIG_KEY_0=http.https://scm.example.com/.extraHeader",
			"GIT_CONFIG_VALUE_0=Authorization: Bearer s3cret",
		}))
	})
})

var _ = Describe("gitChildEnv", func() {
	proxyEnvKeys := []string{
		"HTTPS_PROXY", "https_proxy",
		"HTTP_PROXY", "http_proxy",
		"NO_PROXY", "no_proxy",
		"GIT_SSL_CAINFO", "SSL_CERT_FILE",
	}

	clearProxyEnv := func() {
		for _, key := range proxyEnvKeys {
			GinkgoT().Setenv(key, "")
		}
	}

	envMap := func(env []string) map[string]string {
		got := make(map[string]string, len(env))
		for _, entry := range env {
			key, val, ok := strings.Cut(entry, "=")
			Expect(ok).To(BeTrue(), "invalid env entry %q", entry)
			got[key] = val
		}
		return got
	}

	It("includes auth vars and PATH and omits unset proxy keys", func() {
		GinkgoT().Setenv("PATH", "/custom/bin")
		clearProxyEnv()

		got := envMap(git.GitChildEnv("alice", "s3cret", nil))
		Expect(got["GIT_ASKPASS"]).To(Equal("promoter_askpass.sh"))
		Expect(got["GIT_USERNAME"]).To(Equal("alice"))
		Expect(got["GIT_PASSWORD"]).To(Equal("s3cret"))
		Expect(got["PATH"]).To(Equal("/custom/bin"))
		Expect(got["GIT_TERMINAL_PROMPT"]).To(Equal("0"))
		for _, key := range proxyEnvKeys {
			Expect(got).NotTo(HaveKey(key))
		}
	})

	It("forwards proxy and TLS env vars", func() {
		clearProxyEnv()
		want := map[string]string{
			"HTTPS_PROXY":    "http://proxy.test:8443",
			"HTTP_PROXY":     "http://proxy.test:8080",
			"NO_PROXY":       "localhost,127.0.0.1",
			"GIT_SSL_CAINFO": "/tmp/test-ca.pem",
			"SSL_CERT_FILE":  "/tmp/test-cert.pem",
		}
		for key, val := range want {
			GinkgoT().Setenv(key, val)
		}

		got := envMap(git.GitChildEnv("user", "token", nil))
		for key, val := range want {
			Expect(got[key]).To(Equal(val), "proxy env var %s", key)
		}
	})

	It("forwards lowercase proxy env vars", func() {
		clearProxyEnv()
		GinkgoT().Setenv("https_proxy", "http://lower-https:8443")
		GinkgoT().Setenv("http_proxy", "http://lower-http:8080")
		GinkgoT().Setenv("no_proxy", "example.internal")

		got := envMap(git.GitChildEnv("user", "token", nil))
		Expect(got["https_proxy"]).To(Equal("http://lower-https:8443"))
		Expect(got["http_proxy"]).To(Equal("http://lower-http:8080"))
		Expect(got["no_proxy"]).To(Equal("example.internal"))
	})

	It("appends extraEnv after auth vars", func() {
		clearProxyEnv()
		env := git.GitChildEnv("user", "token", []string{"GIT_INDEX_FILE=/tmp/index"})
		Expect(env).To(ContainElement("GIT_INDEX_FILE=/tmp/index"))
		Expect(slices.Index(env, "GIT_INDEX_FILE=/tmp/index")).To(BeNumerically(">", slices.Index(env, "GIT_ASKPASS=promoter_askpass.sh")))
	})
})

// FindMatchingHydratorNote exercises adoption of hydrator git notes when the proposed branch tip
// is an ours-merge commit with no note of its own. The fixture mirrors production-usw-next after
// conflict resolution: first-parent history is
//
//	merge (no note) → hydrated@currentDry (note) → hydrated@staleDry (note) → …
//
// FindMatchingHydratorNote must return the note for currentDry (matching hydrator.metadata on the
// tip), not the stale ancestor note.
var _ = Describe("FindMatchingHydratorNote", func() {
	var (
		tempRepoDir string
		workDir     string
		g           *git.EnvironmentOperations
		repo        *v1alpha1.GitRepository
	)

	BeforeEach(func() {
		var err error
		tempRepoDir, err = os.MkdirTemp("", "git-note-walk-*")
		Expect(err).NotTo(HaveOccurred())

		_, err = runGitCmd(tempRepoDir, "init", "--bare")
		Expect(err).NotTo(HaveOccurred())

		workDir, err = os.MkdirTemp("", "git-note-walk-work-*")
		Expect(err).NotTo(HaveOccurred())

		_, err = runGitCmd(workDir, "clone", tempRepoDir, ".")
		Expect(err).NotTo(HaveOccurred())
		for _, cfg := range [][]string{
			{"config", "user.name", "Test User"},
			{"config", "user.email", "test@example.com"},
			{"config", "commit.gpgsign", "false"},
		} {
			_, err = runGitCmd(workDir, cfg...)
			Expect(err).NotTo(HaveOccurred())
		}

		repo = &v1alpha1.GitRepository{
			Name: "testrepo", Namespace: "default",
			Spec: v1alpha1.GitRepositorySpec{
				GitHub:         &v1alpha1.GitHubRepo{Owner: "test-owner", Name: "testrepo"},
				ScmProviderRef: v1alpha1.ScmProviderObjectReference{Kind: "ScmProvider", Name: "testprovider"},
			},
		}
		gap := &fakeGitProvider{tempDirPath: tempRepoDir}
		g = git.NewEnvironmentOperations(repo, gap, "default/testrepo")
		Expect(g.CloneRepo(GinkgoT().Context())).To(Succeed())
	})

	AfterEach(func() {
		if workDir != "" {
			_ = os.RemoveAll(workDir)
		}
		if tempRepoDir != "" {
			_ = os.RemoveAll(tempRepoDir)
		}
	})

	It("adopts a matching hydrator note from a first-parent ancestor after ours-merge", func() {
		const currentDry = "0c9ff02a8f23a7bb85e92e0ab395af91c530f18c"
		const staleDry = "f1b84ed4df293385f9904b6934d14e784762fecd"

		By("bootstrapping active with a base hydrator.metadata commit")
		Expect(os.WriteFile(filepath.Join(workDir, "hydrator.metadata"), []byte(`{"drySha":"base"}`), 0o644)).To(Succeed())
		_, err := runGitCmd(workDir, "add", "hydrator.metadata")
		Expect(err).NotTo(HaveOccurred())
		_, err = runGitCmd(workDir, "commit", "-m", "base")
		Expect(err).NotTo(HaveOccurred())
		_, err = runGitCmd(workDir, "branch", "-M", "active")
		Expect(err).NotTo(HaveOccurred())
		_, err = runGitCmd(workDir, "push", "-u", "origin", "active")
		Expect(err).NotTo(HaveOccurred())

		By("building proposed-next with two hydrated commits and distinct git notes")
		_, err = runGitCmd(workDir, "checkout", "-b", "proposed-next")
		Expect(err).NotTo(HaveOccurred())
		Expect(os.WriteFile(filepath.Join(workDir, "hydrator.metadata"), []byte(`{"drySha":"`+staleDry+`"}`), 0o644)).To(Succeed())
		_, err = runGitCmd(workDir, "add", "hydrator.metadata")
		Expect(err).NotTo(HaveOccurred())
		_, err = runGitCmd(workDir, "commit", "-m", "319fb00: older hydrated")
		Expect(err).NotTo(HaveOccurred())
		staleSha, err := runGitCmd(workDir, "rev-parse", "HEAD")
		Expect(err).NotTo(HaveOccurred())
		staleSha = strings.TrimSpace(staleSha)

		Expect(os.WriteFile(filepath.Join(workDir, "hydrator.metadata"), []byte(`{"drySha":"`+currentDry+`"}`), 0o644)).To(Succeed())
		_, err = runGitCmd(workDir, "add", "hydrator.metadata")
		Expect(err).NotTo(HaveOccurred())
		_, err = runGitCmd(workDir, "commit", "-m", "0c9ff02: hydrated")
		Expect(err).NotTo(HaveOccurred())
		hydratedSha, err := runGitCmd(workDir, "rev-parse", "HEAD")
		Expect(err).NotTo(HaveOccurred())
		hydratedSha = strings.TrimSpace(hydratedSha)

		_, err = runGitCmd(workDir, "notes", "--ref="+git.HydratorNotesRef, "add", "-f", "-m", `{"drySha":"`+staleDry+`"}`, staleSha)
		Expect(err).NotTo(HaveOccurred())
		_, err = runGitCmd(workDir, "notes", "--ref="+git.HydratorNotesRef, "add", "-f", "-m", `{"drySha":"`+currentDry+`"}`, hydratedSha)
		Expect(err).NotTo(HaveOccurred())
		_, err = runGitCmd(workDir, "push", "-u", "origin", "proposed-next")
		Expect(err).NotTo(HaveOccurred())
		_, err = runGitCmd(workDir, "push", "origin", git.HydratorNotesRef+":"+git.HydratorNotesRef)
		Expect(err).NotTo(HaveOccurred())

		By("advancing active so Promoter's ours-merge has something to merge")
		_, err = runGitCmd(workDir, "checkout", "active")
		Expect(err).NotTo(HaveOccurred())
		Expect(os.WriteFile(filepath.Join(workDir, "hydrator.metadata"), []byte(`{"drySha":"active-advanced"}`), 0o644)).To(Succeed())
		_, err = runGitCmd(workDir, "add", "hydrator.metadata")
		Expect(err).NotTo(HaveOccurred())
		_, err = runGitCmd(workDir, "commit", "-m", "active advance")
		Expect(err).NotTo(HaveOccurred())
		_, err = runGitCmd(workDir, "push", "origin", "active")
		Expect(err).NotTo(HaveOccurred())

		By("running ours-merge on proposed-next; the merge commit has no hydrator note")
		clonePath := g.ClonePath()
		Expect(g.FetchBranch(GinkgoT().Context(), "proposed-next")).To(Succeed())
		Expect(g.FetchBranch(GinkgoT().Context(), "active")).To(Succeed())
		Expect(g.FetchNotes(GinkgoT().Context())).To(Succeed())
		Expect(g.MergeWithOursStrategy(GinkgoT().Context(), "proposed-next", "active")).To(Succeed())

		Expect(g.FetchBranch(GinkgoT().Context(), "proposed-next")).To(Succeed())
		mergeSha, err := runGitCmd(clonePath, "rev-parse", g.TrackingRef("proposed-next"))
		Expect(err).NotTo(HaveOccurred())
		mergeSha = strings.TrimSpace(mergeSha)

		directNote, err := g.GetHydratorNote(GinkgoT().Context(), mergeSha)
		Expect(err).NotTo(HaveOccurred())
		Expect(directNote).To(BeNil())

		By("walking first-parent ancestors for a note whose drySha matches hydrator.metadata on the tip")
		note, err := g.FindMatchingHydratorNote(GinkgoT().Context(), mergeSha, currentDry, git.MaxHydratorNoteFirstParentWalk)
		Expect(err).NotTo(HaveOccurred())
		Expect(note).NotTo(BeNil())
		Expect(note.DrySha).To(Equal(currentDry))

		By("returning nil when no ancestor note matches the expected dry SHA")
		mismatch, err := g.FindMatchingHydratorNote(GinkgoT().Context(), mergeSha, "does-not-exist", git.MaxHydratorNoteFirstParentWalk)
		Expect(err).NotTo(HaveOccurred())
		Expect(mismatch).To(BeNil())
	})

	It("returns a tip git note even when its drySha differs from expectedDrySha", func() {
		const metadataDry = "0c9ff02a8f23a7bb85e92e0ab395af91c530f18c"
		const noteDry = "f1b84ed4df293385f9904b6934d14e784762fecd"

		_, err := runGitCmd(workDir, "checkout", "-b", "proposed-next")
		Expect(err).NotTo(HaveOccurred())
		Expect(os.WriteFile(filepath.Join(workDir, "hydrator.metadata"), []byte(`{"drySha":"`+metadataDry+`"}`), 0o644)).To(Succeed())
		_, err = runGitCmd(workDir, "add", "hydrator.metadata")
		Expect(err).NotTo(HaveOccurred())
		_, err = runGitCmd(workDir, "commit", "-m", "hydrated")
		Expect(err).NotTo(HaveOccurred())
		hydratedSha, err := runGitCmd(workDir, "rev-parse", "HEAD")
		Expect(err).NotTo(HaveOccurred())
		hydratedSha = strings.TrimSpace(hydratedSha)
		_, err = runGitCmd(workDir, "notes", "--ref="+git.HydratorNotesRef, "add", "-f", "-m", `{"drySha":"`+noteDry+`"}`, hydratedSha)
		Expect(err).NotTo(HaveOccurred())
		_, err = runGitCmd(workDir, "push", "-u", "origin", "proposed-next")
		Expect(err).NotTo(HaveOccurred())
		_, err = runGitCmd(workDir, "push", "origin", git.HydratorNotesRef+":"+git.HydratorNotesRef)
		Expect(err).NotTo(HaveOccurred())

		clonePath := g.ClonePath()
		Expect(g.FetchBranch(GinkgoT().Context(), "proposed-next")).To(Succeed())
		Expect(g.FetchNotes(GinkgoT().Context())).To(Succeed())
		tipSha, err := runGitCmd(clonePath, "rev-parse", g.TrackingRef("proposed-next"))
		Expect(err).NotTo(HaveOccurred())
		tipSha = strings.TrimSpace(tipSha)

		note, err := g.FindMatchingHydratorNote(GinkgoT().Context(), tipSha, metadataDry, git.MaxHydratorNoteFirstParentWalk)
		Expect(err).NotTo(HaveOccurred())
		Expect(note).NotTo(BeNil())
		Expect(note.DrySha).To(Equal(noteDry))
	})
})

var _ = Describe("GetShaMetadataFromFile reference sanitization", func() {
	var tempRepoDir string
	var workDir string
	var defaultBranch string
	var repo *v1alpha1.GitRepository

	BeforeEach(func() {
		var err error
		tempRepoDir, err = os.MkdirTemp("", "git-metadata-test-bare-*")
		Expect(err).NotTo(HaveOccurred())

		_, err = runGitCmd(tempRepoDir, "init", "--bare")
		Expect(err).NotTo(HaveOccurred())

		workDir, err = os.MkdirTemp("", "git-metadata-test-work-*")
		Expect(err).NotTo(HaveOccurred())

		_, err = runGitCmd(workDir, "clone", tempRepoDir, ".")
		Expect(err).NotTo(HaveOccurred())

		_, err = runGitCmd(workDir, "config", "user.name", "Test User")
		Expect(err).NotTo(HaveOccurred())
		_, err = runGitCmd(workDir, "config", "user.email", "test@example.com")
		Expect(err).NotTo(HaveOccurred())
		_, err = runGitCmd(workDir, "config", "commit.gpgsign", "false")
		Expect(err).NotTo(HaveOccurred())

		err = os.WriteFile(filepath.Join(workDir, "README.md"), []byte("# Test"), 0o644)
		Expect(err).NotTo(HaveOccurred())
		_, err = runGitCmd(workDir, "add", "README.md")
		Expect(err).NotTo(HaveOccurred())
		_, err = runGitCmd(workDir, "commit", "-m", "Initial commit")
		Expect(err).NotTo(HaveOccurred())

		defaultBranch, err = runGitCmd(workDir, "rev-parse", "--abbrev-ref", "HEAD")
		Expect(err).NotTo(HaveOccurred())
		defaultBranch = strings.TrimSpace(defaultBranch)
		_, err = runGitCmd(workDir, "push", "-u", "origin", defaultBranch)
		Expect(err).NotTo(HaveOccurred())

		repo = &v1alpha1.GitRepository{
			Spec: v1alpha1.GitRepositorySpec{
				GitHub: &v1alpha1.GitHubRepo{
					Owner: "test-owner",
					Name:  "testrepo",
				},
				ScmProviderRef: v1alpha1.ScmProviderObjectReference{
					Kind: "ScmProvider",
					Name: "testprovider",
				},
			},
			ObjectMeta: metav1.ObjectMeta{
				Name:      "testrepo",
				Namespace: "default",
			},
		}
	})

	AfterEach(func() {
		if tempRepoDir != "" {
			Expect(os.RemoveAll(tempRepoDir)).To(Succeed())
		}
		if workDir != "" {
			Expect(os.RemoveAll(workDir)).To(Succeed())
		}
	})

	readMetadata := func(metadata []byte) v1alpha1.CommitShaState {
		GinkgoHelper()
		err := os.WriteFile(filepath.Join(workDir, "hydrator.metadata"), metadata, 0o644)
		Expect(err).NotTo(HaveOccurred())
		_, err = runGitCmd(workDir, "add", "hydrator.metadata")
		Expect(err).NotTo(HaveOccurred())
		_, err = runGitCmd(workDir, "commit", "-m", "Add hydrator metadata")
		Expect(err).NotTo(HaveOccurred())
		_, err = runGitCmd(workDir, "push", "origin", defaultBranch)
		Expect(err).NotTo(HaveOccurred())

		headSha, err := runGitCmd(workDir, "rev-parse", "HEAD")
		Expect(err).NotTo(HaveOccurred())
		headSha = strings.TrimSpace(headSha)

		gap := &fakeGitProvider{tempDirPath: tempRepoDir}
		g := git.NewEnvironmentOperations(repo, gap, "default/testrepo")
		Expect(g.CloneRepo(GinkgoT().Context())).To(Succeed())
		Expect(g.LoadCommitAndMetadataBlobs(GinkgoT().Context(), "", headSha)).To(Succeed())

		state, err := g.GetShaMetadataFromFile(GinkgoT().Context(), headSha, "")
		Expect(err).NotTo(HaveOccurred())
		return state
	}

	It("clears only invalid fields and keeps the reference item", func() {
		state := readMetadata([]byte(`{
	"drySha": "c4c862564afe56abf8cc8ac683eee3dc8bf96108",
	"references": [
		{
			"commit": {
				"sha": "not-a-valid-sha",
				"repoURL": "ftp://invalid.example.com/repo",
				"subject": "Bad ref"
			}
		}
	]}`))

		Expect(state.References).To(HaveLen(1))
		Expect(state.References[0].Commit).ToNot(BeNil())
		Expect(state.References[0].Commit.Sha).To(BeEmpty())
		Expect(state.References[0].Commit.RepoURL).To(BeEmpty())
		Expect(state.References[0].Commit.Subject).To(Equal("Bad ref"))
	})

	It("preserves valid references in the returned CommitShaState", func() {
		state := readMetadata([]byte(`{
	"drySha": "c4c862564afe56abf8cc8ac683eee3dc8bf96108",
	"references": [
		{
			"commit": {
				"sha": "c4c862564afe56abf8cc8ac683eee3dc8bf96108",
				"repoURL": "https://github.com/upstream/repo",
				"subject": "Valid ref"
			}
		}
	]}`))

		Expect(state.References).To(HaveLen(1))
		Expect(state.References[0].Commit).NotTo(BeNil())
		Expect(state.References[0].Commit.Sha).To(Equal("c4c862564afe56abf8cc8ac683eee3dc8bf96108"))
		Expect(state.References[0].Commit.RepoURL).To(Equal("https://github.com/upstream/repo"))
	})
})

var _ = Describe("sanitizeReferences", func() {
	ctx := context.Background()

	const sha40 = "c4c862564bcd56bb78cc8bc683eee3dc8bf96108"
	const sha64 = "c4c862564bcd56bb78cc8ac683eee3dc8bf96108c4c862564bcd56bb78cc8bc6"

	DescribeTable("Sha validation",
		func(sha string, expectCleared bool) {
			refs := []v1alpha1.RevisionReference{
				{
					Commit: &v1alpha1.CommitMetadata{
						Sha:     sha,
						RepoURL: "https://github.com/example/repo",
					},
				},
			}
			result := git.SanitizeReferences(ctx, refs)
			Expect(result).To(HaveLen(1))
			Expect(result[0].Commit).NotTo(BeNil())
			if expectCleared {
				Expect(result[0].Commit.Sha).To(BeEmpty(), "expected Sha to be cleared for value %q", sha)
			} else {
				Expect(result[0].Commit.Sha).To(Equal(sha), "expected Sha to be preserved for value %q", sha)
			}
		},
		Entry("valid SHA-1 (40 hex chars) is preserved", sha40, false),
		Entry("valid SHA-256 (64 hex chars) is preserved", sha64, false),
		Entry("invalid: too short is cleared", "abc123", true),
		Entry("invalid: uppercase hex is cleared", "C4C862564BCD56BB78CC8BC683EEE3DC8BF96108", true),
		Entry("invalid: non-hex chars is cleared", "not-a-valid-sha-at-all-xxxxxxxxxxxxxxxxxxxx", true),
		Entry("invalid: 39 hex chars is cleared", "c4c862564bcd56bb78cc8bc683eee3dc8bf9610", true),
		Entry("invalid: 41 hex chars is cleared", "c4c862564bcd56bb78cc8bc683eee3dc8bf961080", true),
		Entry("empty Sha is preserved as-is (no change)", "", false),
	)

	DescribeTable("RepoURL validation",
		func(repoURL string, expectCleared bool) {
			refs := []v1alpha1.RevisionReference{
				{
					Commit: &v1alpha1.CommitMetadata{
						Sha:     sha40,
						RepoURL: repoURL,
					},
				},
			}
			result := git.SanitizeReferences(ctx, refs)
			Expect(result).To(HaveLen(1))
			Expect(result[0].Commit).NotTo(BeNil())
			if expectCleared {
				Expect(result[0].Commit.RepoURL).To(BeEmpty(), "expected RepoURL to be cleared for value %q", repoURL)
			} else {
				Expect(result[0].Commit.RepoURL).To(Equal(repoURL), "expected RepoURL to be preserved for value %q", repoURL)
			}
		},
		Entry("valid https URL is preserved", "https://github.com/example/repo", false),
		Entry("valid http URL is preserved", "http://github.example.com/example/repo", false),
		Entry("empty RepoURL is preserved as-is (no change)", "", false),
		Entry("ftp URL is cleared", "ftp://invalid.example.com/repo", true),
		Entry("ssh URL is cleared", "ssh://git@github.com/example/repo", true),
		Entry("git protocol URL is cleared", "git://github.com/example/repo", true),
		Entry("relative path is cleared", "example/repo", true),
		Entry("bare hostname without scheme is cleared", "github.com/example/repo", true),
		Entry("https URL with no path is preserved", "https://", false),
	)

	It("returns nil for a nil refs slice", func() {
		Expect(git.SanitizeReferences(ctx, nil)).To(BeNil())
	})

	It("returns an empty slice for an empty refs slice", func() {
		Expect(git.SanitizeReferences(ctx, []v1alpha1.RevisionReference{})).To(BeEmpty())
	})

	It("skips nil Commit entries without panicking", func() {
		refs := []v1alpha1.RevisionReference{{Commit: nil}}
		result := git.SanitizeReferences(ctx, refs)
		Expect(result).To(HaveLen(1))
		Expect(result[0].Commit).To(BeNil())
	})

	It("clears both invalid fields but keeps other commit metadata", func() {
		refs := []v1alpha1.RevisionReference{
			{
				Commit: &v1alpha1.CommitMetadata{
					Sha:     "not-a-valid-sha",
					RepoURL: "ftp://bad.example.com",
					Subject: "Keep me",
					Author:  "Someone <someone@example.com>",
					Body:    "Keep body too",
					Date:    func() *metav1.Time { t := metav1.Now(); return &t }(),
				},
			},
		}
		result := git.SanitizeReferences(ctx, refs)
		Expect(result).To(HaveLen(1))
		c := result[0].Commit
		Expect(c).NotTo(BeNil())
		Expect(c.Sha).To(BeEmpty())
		Expect(c.RepoURL).To(BeEmpty())
		Expect(c.Subject).To(Equal("Keep me"))
		Expect(c.Author).To(Equal("Someone <someone@example.com>"))
		Expect(c.Body).To(Equal("Keep body too"))
		Expect(c.Date).NotTo(BeNil())
	})

	It("sanitizes only invalid entries in a mixed refs slice", func() {
		refs := []v1alpha1.RevisionReference{
			{
				Commit: &v1alpha1.CommitMetadata{
					Sha:     sha40,
					RepoURL: "https://github.com/valid/repo",
					Subject: "Valid entry",
				},
			},
			{
				Commit: &v1alpha1.CommitMetadata{
					Sha:     "bad-sha",
					RepoURL: "ftp://bad.example.com",
					Subject: "Invalid entry",
				},
			},
			{Commit: nil},
		}
		result := git.SanitizeReferences(ctx, refs)
		Expect(result).To(HaveLen(3))
		Expect(result[0].Commit.Sha).To(Equal(sha40))
		Expect(result[0].Commit.RepoURL).To(Equal("https://github.com/valid/repo"))
		Expect(result[1].Commit.Sha).To(BeEmpty())
		Expect(result[1].Commit.RepoURL).To(BeEmpty())
		Expect(result[2].Commit).To(BeNil())
	})
})

var _ = Describe("gitBin", func() {
	It("is resolved to an existing executable at init", func() {
		Expect(git.GitBin).NotTo(BeEmpty())
		_, err := os.Stat(git.GitBin)
		Expect(err).NotTo(HaveOccurred())
	})
})

// gitObjectPresent reports whether sha is stored in dir. Lazy fetch is disabled so a missing
// object stays missing instead of being downloaded in order to answer the question.
func gitObjectPresent(dir, sha string) bool {
	GinkgoHelper()
	cmd := exec.CommandContext(context.Background(), "git", "cat-file", "-e", sha)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_NO_LAZY_FETCH=1", "GIT_TERMINAL_PROMPT=0")
	return cmd.Run() == nil
}

type fakeGitProvider struct {
	tempDirPath string
	userErr     error
}

func (f *fakeGitProvider) GetGitHttpsRepoUrl(repo v1alpha1.GitRepository) string {
	// Return the local bare repo path for testing
	return f.tempDirPath
}

func (f *fakeGitProvider) GetUser(ctx context.Context) (string, error) {
	if f.userErr != nil {
		return "", f.userErr
	}
	return "user", nil
}

func (f *fakeGitProvider) GetToken(ctx context.Context) (string, error) { return "token", nil }

type headerGitAuthProvider struct {
	urlPrefix string
}

func (headerGitAuthProvider) GetGitHttpsRepoUrl(v1alpha1.GitRepository) string { return "" }
func (headerGitAuthProvider) GetToken(context.Context) (string, error)         { return "the-token", nil }
func (headerGitAuthProvider) GetUser(context.Context) (string, error)          { return "git", nil }
func (p headerGitAuthProvider) GetGitHTTPHeader(context.Context) (string, string, error) {
	if p.urlPrefix == "" {
		return "", "", nil
	}
	return p.urlPrefix, "Authorization: Bearer the-token", nil
}

var _ = Describe("git HTTP header auth", func() {
	var (
		server  *httptest.Server
		headers chan string
	)

	BeforeEach(func() {
		headers = make(chan string, 10)
		server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			headers <- r.Header.Get("Authorization")
			w.WriteHeader(http.StatusNotFound)
		}))
	})

	AfterEach(func() {
		server.Close()
	})

	It("sends the header from the provider to the matching URL", func() {
		_, _, err := git.RunCmdWithEnv(context.Background(), headerGitAuthProvider{urlPrefix: server.URL + "/"}, GinkgoT().TempDir(), nil, "ls-remote", server.URL+"/repo")
		Expect(err).To(HaveOccurred())
		Expect(headers).To(Receive(Equal("Bearer the-token")))
	})

	It("does not send a header when the provider returns none", func() {
		_, _, err := git.RunCmdWithEnv(context.Background(), headerGitAuthProvider{}, GinkgoT().TempDir(), nil, "ls-remote", server.URL+"/repo")
		Expect(err).To(HaveOccurred())
		Expect(headers).To(Receive(BeEmpty()))
	})
})

var _ = Describe("fetchedSha", func() {
	const ref = "refs/promoter/0123/heads/main"
	const oldSha = "8a96e3efa057e2f972c23f538007ba95a671fd7f"
	const newSha = "1470cc51a7d061cb697cb9125ee10a2a37b4d832"
	DescribeTable("reads the new commit of the requested ref from fetch --porcelain output",
		func(stdout, want string) {
			Expect(git.FetchedSha(stdout, ref)).To(Equal(want))
		},
		Entry("a new ref", "* 0000000000000000000000000000000000000000 "+newSha+" "+ref+"\n", newSha),
		Entry("a fast-forward, whose flag is a space", "  "+oldSha+" "+newSha+" "+ref+"\n", newSha),
		Entry("a forced update", "+ "+oldSha+" "+newSha+" "+ref+"\n", newSha),
		Entry("an up-to-date ref", "= "+newSha+" "+newSha+" "+ref+"\n", newSha),
		Entry("another ref only", "* 0000000000000000000000000000000000000000 "+newSha+" refs/promoter/other\n", ""),
		Entry("no output", "", ""),
	)
})
