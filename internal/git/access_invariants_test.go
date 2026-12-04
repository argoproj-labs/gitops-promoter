package git_test

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/git"
)

// Specs for the invariants under "Git access" in INVARIANTS.md: how the controllers clone, fetch,
// read and push. Each one names the invariant it covers. The ones labelled known-violation fail
// until that violation is fixed.

// knownViolationLabel marks a spec that reproduces an open violation. See the constant of the same
// name in internal/controller.
const knownViolationLabel = "known-violation"

// httpGitProvider points git at a URL instead of a local directory.
type httpGitProvider struct{ url string }

func (p *httpGitProvider) GetGitHttpsRepoUrl(v1alpha1.GitRepository) string { return p.url }
func (p *httpGitProvider) GetUser(context.Context) (string, error)          { return "user", nil }
func (p *httpGitProvider) GetToken(context.Context) (string, error)         { return "token", nil }

var _ = Describe("Git access invariants", func() {
	const (
		activeBranch   = "environment/development"
		proposedBranch = "environment/development-next"
		dryOne         = "1111111111111111111111111111111111111111"
		dryTwo         = "2222222222222222222222222222222222222222"
		dryThree       = "3333333333333333333333333333333333333333"
	)

	var (
		remoteDir string
		workDir   string
		repo      *v1alpha1.GitRepository
	)

	metadata := func(drySha string) string { return `{"drySha":"` + drySha + `"}` }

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

	// push puts the work tree's HEAD on a branch of the remote.
	push := func(branch string) {
		GinkgoHelper()
		mustGit(workDir, "push", "origin", "HEAD:refs/heads/"+branch)
	}

	remoteTip := func(branch string) string {
		GinkgoHelper()
		return strings.TrimSpace(mustGit(remoteDir, "rev-parse", "refs/heads/"+branch))
	}

	// newClone is what a controller gets at the start of a reconcile: its own clone of the remote.
	newClone := func(ctx context.Context, identity string) *git.EnvironmentOperations {
		GinkgoHelper()
		g := git.NewEnvironmentOperations(repo, &fakeGitProvider{tempDirPath: remoteDir}, identity)
		Expect(g.CloneRepo(ctx)).To(Succeed())
		return g
	}

	// loseRemote makes every later fetch from the remote fail, as an outage would.
	loseRemote := func() {
		GinkgoHelper()
		Expect(os.Rename(remoteDir, remoteDir+".unreachable")).To(Succeed())
		DeferCleanup(func() { Expect(os.Rename(remoteDir+".unreachable", remoteDir)).To(Succeed()) })
	}

	BeforeEach(func() {
		var err error
		remoteDir, err = os.MkdirTemp("", "git-access-remote-*")
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { Expect(os.RemoveAll(remoteDir)).To(Succeed()) })
		mustGit(remoteDir, "init", "--bare")
		// The controller's clones leave file contents on the remote until something reads them.
		mustGit(remoteDir, "config", "uploadpack.allowFilter", "true")
		mustGit(remoteDir, "config", "uploadpack.allowAnySHA1InWant", "true")

		workDir, err = os.MkdirTemp("", "git-access-work-*")
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { Expect(os.RemoveAll(workDir)).To(Succeed()) })
		mustGit(workDir, "clone", remoteDir, ".")
		mustGit(workDir, "config", "user.name", "Test User")
		mustGit(workDir, "config", "user.email", "test@example.com")
		mustGit(workDir, "config", "commit.gpgsign", "false")

		repo = newTestGitRepository()
	})

	// INVARIANTS.md F2. The Argo CD gate resolves its environment branches with LsRemote. git ls-remote
	// matches a name against the end of every ref, so "environment/development" also selects
	// "team/environment/development", and LsRemote then fails for all the branches it was asked for.
	It("finds a branch when another branch's name ends with it", Label(knownViolationLabel), func(ctx SpecContext) {
		tip := commit("hydrate", map[string]string{"hydrator.metadata": metadata(dryOne)})
		push(activeBranch)
		push("team/" + activeBranch)

		shas, err := git.LsRemote(ctx, &fakeGitProvider{tempDirPath: remoteDir}, repo, activeBranch)

		Expect(err).NotTo(HaveOccurred(), "a branch named team/%s made the lookup of %s fail", activeBranch, activeBranch)
		Expect(shas).To(Equal(map[string]string{activeBranch: tip}))
	})

	// INVARIANTS.md F2. A fetch of a branch also brings every tag that points into it, and git reads
	// "origin/<branch>" as a tag of that name before it reads the fetched branch.
	It("reads a branch, not a tag named origin/<branch>", Label(knownViolationLabel), func(ctx SpecContext) {
		first := commit("first version", map[string]string{"hydrator.metadata": metadata(dryOne)})
		push(activeBranch)
		mustGit(workDir, "tag", "origin/"+activeBranch, first)
		mustGit(workDir, "push", "origin", "refs/tags/origin/"+activeBranch)

		g := newClone(ctx, "default/tagged")
		Expect(g.GetBranchSha(ctx, activeBranch, "")).To(Equal(first))

		second := commit("second version", map[string]string{"hydrator.metadata": metadata(dryTwo)})
		push(activeBranch)

		// The next reconcile, on the same clone.
		tip, err := git.NewEnvironmentOperations(repo, &fakeGitProvider{tempDirPath: remoteDir}, "default/tagged").
			GetBranchSha(ctx, activeBranch, first)
		Expect(err).NotTo(HaveOccurred())
		Expect(tip).To(Equal(second), "the tag origin/%s was read instead of the branch", activeBranch)
	})

	// INVARIANTS.md F4. Conflict resolution builds on the proposed tip it fetched. If the hydrator
	// pushes in between, the push fails and the hydrator's commit stays.
	It("leaves a proposed branch that moved after it was read", func(ctx SpecContext) {
		commit("base", map[string]string{"manifest.yaml": "base", "hydrator.metadata": metadata(dryOne)})
		push(activeBranch)
		push(proposedBranch)
		base := strings.TrimSpace(mustGit(workDir, "rev-parse", "HEAD"))
		commit("active change", map[string]string{"manifest.yaml": "active", "hydrator.metadata": metadata(dryTwo)})
		push(activeBranch)
		mustGit(workDir, "reset", "--hard", base)
		commit("proposed change", map[string]string{"manifest.yaml": "proposed", "hydrator.metadata": metadata(dryThree)})
		push(proposedBranch)

		g := newClone(ctx, "default/merge")
		_, err := g.GetBranchSha(ctx, activeBranch, "")
		Expect(err).NotTo(HaveOccurred())
		_, err = g.GetBranchSha(ctx, proposedBranch, "")
		Expect(err).NotTo(HaveOccurred())
		Expect(g.HasConflict(ctx, proposedBranch, activeBranch)).To(BeTrue())

		hydrated := commit("the hydrator moved on", map[string]string{"manifest.yaml": "proposed again"})
		push(proposedBranch)

		Expect(g.MergeWithOursStrategy(ctx, proposedBranch, activeBranch)).NotTo(Succeed())
		Expect(remoteTip(proposedBranch)).To(Equal(hydrated))
	})

	// INVARIANTS.md F4 and R8. A restore is pushed with a lease on the tip it read. Here someone
	// removes the newest commit from the active branch after the restore read it. A plain push would
	// fast-forward from the older tip and put the removed commit back.
	It("leaves an active branch that was rewound after it was read", func(ctx SpecContext) {
		first := commit("first version", map[string]string{"manifest.yaml": "one", "hydrator.metadata": metadata(dryOne)})
		second := commit("second version", map[string]string{"manifest.yaml": "two", "hydrator.metadata": metadata(dryTwo)})
		commit("third version", map[string]string{"manifest.yaml": "three", "hydrator.metadata": metadata(dryThree)})
		push(activeBranch)

		// The restore pushes its history note before the branch. This hook runs on the remote once
		// that note has arrived, which is after the restore read the branch and before it pushes it.
		hook := "#!/bin/sh\nwhile read -r old new ref; do\n" +
			"  if [ \"$ref\" = \"" + git.PromoterHistoryNotesRef + "\" ]; then\n" +
			"    git update-ref refs/heads/" + activeBranch + " " + second + "\n" +
			"  fi\ndone\n"
		Expect(os.WriteFile(filepath.Join(remoteDir, "hooks", "post-receive"), []byte(hook), 0o755)).To(Succeed())

		g := newClone(ctx, "default/restore")
		_, err := g.RestoreActiveBranch(ctx, activeBranch, "", first)

		Expect(err).To(HaveOccurred())
		Expect(remoteTip(activeBranch)).To(Equal(second))
	})

	// INVARIANTS.md F5. A clone holds no file contents until something reads them, so reading
	// hydrator.metadata downloads it. If that download fails, the answer must not be "this commit has
	// no hydrator.metadata", which is what a commit made before the directory existed gives.
	It("reports hydrator metadata it could not download as an error", func(ctx SpecContext) {
		tip := commit("hydrate", map[string]string{"hydrator.metadata": metadata(dryOne)})
		push(activeBranch)
		g := newClone(ctx, "default/metadata")
		Expect(g.GetBranchSha(ctx, activeBranch, "")).To(Equal(tip))
		Expect(gitObjectPresent(g.ClonePath(), tip+":hydrator.metadata")).To(BeFalse(), "the file is expected to be on the remote only")

		loseRemote()

		Expect(g.LoadCommitAndMetadataBlobs(ctx, "", tip)).NotTo(Succeed())
		state, err := g.GetShaMetadataFromFile(ctx, tip, "")
		Expect(err).To(HaveOccurred())
		Expect(state.Sha).To(BeEmpty())
	})

	// INVARIANTS.md F5. The same for a promotion-history note. "No note" makes the readers fall back to
	// the commit's trailers, and for a restore it reads as "not unblocked".
	It("reports a promotion-history note it could not download as an error", func(ctx SpecContext) {
		tip := commit("hydrate", map[string]string{"hydrator.metadata": metadata(dryOne)})
		push(activeBranch)
		mustGit(workDir, "notes", "--ref="+git.PromoterHistoryNotesRef, "add", "-m", `{"Pull-request-id":["7"]}`, tip)
		mustGit(workDir, "push", "origin", git.PromoterHistoryNotesRef)

		g := newClone(ctx, "default/note")
		Expect(g.GetBranchSha(ctx, activeBranch, "")).To(Equal(tip))
		Expect(g.FetchNotes(ctx)).To(Succeed())

		loseRemote()

		// The batched read is best effort, so it does not fail. The read that follows must.
		Expect(g.LoadHistoryNotes(ctx, tip)).To(Succeed())
		note, err := g.GetHistoryNote(ctx, tip)
		Expect(err).To(HaveOccurred())
		Expect(note).To(BeEmpty())
	})

	// INVARIANTS.md F6. spec.activePath only has to be non-empty. The ChangeTransferPolicy controller
	// asks for the active and the proposed commit's metadata in one batch, one request per line, so a
	// line break in the path turns two requests into four and the answers no longer line up.
	It("reads the commit it was asked about when activePath has a line break", Label(knownViolationLabel), func(ctx SpecContext) {
		active := commit("active", map[string]string{
			"apps/one/hydrator.metadata": metadata(dryOne),
			"apps/two/hydrator.metadata": metadata(dryTwo),
		})
		push(activeBranch)
		proposed := commit("proposed", map[string]string{"apps/one/hydrator.metadata": metadata(dryThree)})
		push(proposedBranch)

		g := newClone(ctx, "default/line-break")
		_, err := g.GetBranchSha(ctx, activeBranch, "")
		Expect(err).NotTo(HaveOccurred())
		_, err = g.GetBranchSha(ctx, proposedBranch, "")
		Expect(err).NotTo(HaveOccurred())

		// No such directory exists on either commit. An error or "no metadata" are both right answers.
		activePath := "apps/one/hydrator.metadata\n" + active + ":apps/two"
		_ = g.LoadCommitAndMetadataBlobs(ctx, activePath, active, proposed)
		state, _ := g.GetShaMetadataFromFile(ctx, proposed, activePath)

		Expect(state.Sha).To(BeEmpty(), "the proposed commit was reported with the dry SHA of apps/two on the active commit")
	})

	// INVARIANTS.md F7. No caller gives a git command a deadline, and this spec shows that one would
	// not help yet: when the context ends only the git process is killed, and the call keeps waiting
	// for the helper process that holds the connection.
	It("stops when its context ends while the remote does not answer", Label(knownViolationLabel), func() {
		// A remote that accepts the connection and then says nothing.
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		Expect(err).NotTo(HaveOccurred())
		var (
			mu          sync.Mutex
			connections []net.Conn
		)
		go func() {
			for {
				connection, acceptErr := listener.Accept()
				if acceptErr != nil {
					return
				}
				mu.Lock()
				connections = append(connections, connection)
				mu.Unlock()
			}
		}()
		returned := make(chan error, 1)
		DeferCleanup(func() {
			// Hanging up lets a call that is still waiting return.
			Expect(listener.Close()).To(Succeed())
			mu.Lock()
			for _, connection := range connections {
				_ = connection.Close()
			}
			mu.Unlock()
			Eventually(returned, time.Minute).Should(Receive())
		})

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		go func() {
			_, lsErr := git.LsRemote(ctx, &httpGitProvider{url: "http://" + listener.Addr().String() + "/owner/repo.git"}, repo, activeBranch)
			returned <- lsErr
		}()

		var lsErr error
		Eventually(returned, 15*time.Second).Should(Receive(&lsErr), "git ls-remote was still running 13 seconds after its context ended")
		returned <- lsErr // for the cleanup above
		Expect(lsErr).To(HaveOccurred())
	})
})
