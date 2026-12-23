package git_test

import (
	"encoding/json"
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
	"github.com/argoproj-labs/gitops-promoter/internal/types/constants"
)

var _ = Describe("RestoreActiveBranch", func() {
	var tempRepoDir string
	var workDir string
	var repo *v1alpha1.GitRepository

	commitFile := func(name, content, message string) string {
		GinkgoHelper()
		Expect(os.WriteFile(filepath.Join(workDir, name), []byte(content), 0o644)).To(Succeed())
		mustGit(workDir, "add", name)
		mustGit(workDir, "commit", "-m", message)
		return strings.TrimSpace(mustGit(workDir, "rev-parse", "HEAD"))
	}

	newOps := func() *git.EnvironmentOperations {
		GinkgoHelper()
		g := git.NewEnvironmentOperations(repo, &fakeGitProvider{tempDirPath: tempRepoDir}, "default/restore-"+strings.TrimSpace(mustGit(workDir, "rev-parse", "HEAD")))
		Expect(g.CloneRepo(GinkgoT().Context())).To(Succeed())
		DeferCleanup(func() { _ = g.RemoveClone() })
		return g
	}

	BeforeEach(func() {
		var err error
		tempRepoDir, err = os.MkdirTemp("", "git-restore-bare-*")
		Expect(err).NotTo(HaveOccurred())
		mustGit(tempRepoDir, "init", "--bare")

		workDir, err = os.MkdirTemp("", "git-restore-work-*")
		Expect(err).NotTo(HaveOccurred())
		mustGit(workDir, "clone", tempRepoDir, ".")
		mustGit(workDir, "config", "user.name", "Test User")
		mustGit(workDir, "config", "user.email", "test@example.com")
		mustGit(workDir, "config", "commit.gpgsign", "false")

		repo = &v1alpha1.GitRepository{
			Name: "testrepo", Namespace: "default",
			Spec: v1alpha1.GitRepositorySpec{
				Fake:           &v1alpha1.FakeRepo{Owner: "test-owner", Name: "testrepo"},
				ScmProviderRef: v1alpha1.ScmProviderObjectReference{Kind: "ScmProvider", Name: "testprovider"},
			},
		}
	})

	AfterEach(func() {
		Expect(os.RemoveAll(tempRepoDir)).To(Succeed())
		Expect(os.RemoveAll(workDir)).To(Succeed())
	})

	// Tags named origin/<branch> must not change which active tip a restore builds on.
	It("restores from the active branch tip, not a tag named origin/<branch>", func() {
		first := commitFile("version.txt", "one\n", "first")
		second := commitFile("version.txt", "two\n", "second")
		third := commitFile("version.txt", "three\n", "third")
		mustGit(workDir, "branch", "-M", "environment/development")
		mustGit(workDir, "push", "-u", "origin", "environment/development")
		mustGit(workDir, "tag", "origin/environment/development", second)
		mustGit(workDir, "push", "origin", "refs/tags/origin/environment/development")

		g := newOps()
		restored, err := g.RestoreActiveBranch(GinkgoT().Context(), "environment/development", "", first)
		Expect(err).NotTo(HaveOccurred())
		Expect(strings.TrimSpace(mustGit(tempRepoDir, "rev-parse", "refs/heads/environment/development"))).To(Equal(restored.ActiveSha))
		Expect(strings.TrimSpace(mustGit(tempRepoDir, "rev-parse", restored.ActiveSha+"^1"))).To(Equal(third))
		Expect(mustGit(tempRepoDir, "show", restored.ActiveSha+":version.txt")).To(Equal("one\n"))
	})

	It("restores the active tree, copies the trailers and history note, and leaves proposed in place", func() {
		v1 := commitFile("version.txt", "v1\n", "version v1\n\nPull-request-id: 9\nPull-request-url: https://example.com/pr/9\nSigned-off-by: A <a@example.com>\nSigned-off-by: B <b@example.com>\n")
		mustGit(workDir, "branch", "-M", "environment/development")
		mustGit(workDir, "push", "-u", "origin", "environment/development")
		mustGit(workDir, "push", "origin", "HEAD:refs/heads/environment/development-next")

		note := `{"Pull-request-id":["9"],"Pull-request-merge-time":["2020-01-01T00:00:00Z"]}`
		mustGit(workDir, "notes", "--ref="+git.PromoterHistoryNotesRef, "add", "-m", note, v1)
		mustGit(workDir, "push", "origin", git.PromoterHistoryNotesRef)

		activeDry := "5555555555555555555555555555555555555555"
		Expect(os.WriteFile(filepath.Join(workDir, "hydrator.metadata"), []byte(`{"drySha":"`+activeDry+`"}`), 0o644)).To(Succeed())
		mustGit(workDir, "add", "hydrator.metadata")
		v2 := commitFile("version.txt", "v2\n", "version v2")
		mustGit(workDir, "push", "origin", "HEAD:refs/heads/environment/development")

		mustGit(workDir, "checkout", "-B", "environment/development-next", "origin/environment/development-next")
		Expect(os.WriteFile(filepath.Join(workDir, "hydrator.metadata"), []byte(`{"drySha":"4444444444444444444444444444444444444444"}`), 0o644)).To(Succeed())
		mustGit(workDir, "add", "hydrator.metadata")
		extra := commitFile("extra.txt", "keep\n", "proposed only")
		mustGit(workDir, "push", "origin", "HEAD:refs/heads/environment/development-next")

		g := newOps()
		restored, err := g.RestoreActiveBranch(GinkgoT().Context(), "environment/development", "", v1)
		Expect(err).NotTo(HaveOccurred())

		Expect(restored.ActiveSha).NotTo(Equal(v1))
		Expect(strings.TrimSpace(mustGit(tempRepoDir, "rev-parse", restored.ActiveSha+"^"))).To(Equal(v2))
		Expect(strings.TrimSpace(mustGit(tempRepoDir, "rev-parse", restored.ActiveSha+"^{tree}"))).To(Equal(strings.TrimSpace(mustGit(tempRepoDir, "rev-parse", v1+"^{tree}"))))
		Expect(strings.TrimSpace(mustGit(tempRepoDir, "rev-parse", "refs/heads/environment/development"))).To(Equal(restored.ActiveSha))

		Expect(restored.BlockedDrySha).To(Equal(activeDry))
		Expect(strings.TrimSpace(mustGit(tempRepoDir, "rev-parse", "refs/heads/environment/development-next"))).To(Equal(extra))

		// The restore commit message carries the target's trailers plus the restore marker, the same way
		// the note is copied from the target with only that key added.
		Expect(strings.TrimSpace(mustGit(tempRepoDir, "log", "-1", "--format=%s", restored.ActiveSha))).To(Equal("Restore environment/development to " + v1[:7]))
		messageTrailers, err := g.GetTrailers(GinkgoT().Context(), restored.ActiveSha)
		Expect(err).NotTo(HaveOccurred())
		Expect(messageTrailers).To(Equal(map[string][]string{
			constants.TrailerPullRequestID:  {"9"},
			constants.TrailerPullRequestUrl: {"https://example.com/pr/9"},
			"Signed-off-by":                 {"A <a@example.com>", "B <b@example.com>"},
			constants.TrailerRestoredFrom:   {v1},
		}))
		Expect(strings.TrimSpace(mustGit(tempRepoDir, "log", "-1", "--format=%B", restored.ActiveSha))).To(HaveSuffix(constants.TrailerRestoredFrom+": "+v1), "the restore marker is the last trailer")

		Expect(g.FetchNotes(GinkgoT().Context())).To(Succeed())
		got, err := g.GetHistoryNote(GinkgoT().Context(), restored.ActiveSha)
		Expect(err).NotTo(HaveOccurred())
		Expect(got[constants.TrailerRestoredFrom]).To(Equal([]string{v1}))
		Expect(got[constants.TrailerPullRequestID]).To(Equal([]string{"9"}))
		Expect(got[constants.TrailerPullRequestMergeTime]).To(Equal([]string{"2020-01-01T00:00:00Z"}), "the original promotion's merge time is kept")

		restoreMeta, err := g.GetShaMetadataFromGit(GinkgoT().Context(), restored.ActiveSha)
		Expect(err).NotTo(HaveOccurred())
		Expect(restoreMeta.CommitTime.Time).To(BeTemporally("~", time.Now(), time.Minute), "the restore commit's own time is the restore time")

		again, err := g.RestoreActiveBranch(GinkgoT().Context(), "environment/development", "", v1)
		Expect(err).NotTo(HaveOccurred())
		Expect(again).To(Equal(restored))
	})

	It("copies the target's commit trailers into the note when the target has no history note", func() {
		v1 := commitFile("version.txt", "v1\n", "version v1\n\nPull-request-id: 9\nPull-request-url: https://example.com/pr/9\n")
		mustGit(workDir, "branch", "-M", "environment/development")
		mustGit(workDir, "push", "-u", "origin", "environment/development")

		commitFile("version.txt", "v2\n", "version v2")
		mustGit(workDir, "push", "origin", "HEAD:refs/heads/environment/development")

		g := newOps()
		restored, err := g.RestoreActiveBranch(GinkgoT().Context(), "environment/development", "", v1)
		Expect(err).NotTo(HaveOccurred())

		Expect(g.FetchNotes(GinkgoT().Context())).To(Succeed())
		got, err := g.GetHistoryNote(GinkgoT().Context(), restored.ActiveSha)
		Expect(err).NotTo(HaveOccurred())
		Expect(got).To(Equal(map[string][]string{
			constants.TrailerPullRequestID:  {"9"},
			constants.TrailerPullRequestUrl: {"https://example.com/pr/9"},
			constants.TrailerRestoredFrom:   {v1},
		}))

		// The marker is added to a copy, so the target's own trailers are unchanged.
		targetTrailers, err := g.GetTrailers(GinkgoT().Context(), v1)
		Expect(err).NotTo(HaveOccurred())
		Expect(targetTrailers).NotTo(HaveKey(constants.TrailerRestoredFrom))
	})

	It("replaces only activePath and keeps the rest of the active tree", func() {
		Expect(os.MkdirAll(filepath.Join(workDir, "apps", "demo"), 0o755)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(workDir, "apps", "demo", "config.yaml"), []byte("old\n"), 0o644)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(workDir, "other.txt"), []byte("drop\n"), 0o644)).To(Succeed())
		mustGit(workDir, "add", "-A")
		mustGit(workDir, "commit", "-m", "old")
		target := strings.TrimSpace(mustGit(workDir, "rev-parse", "HEAD"))
		mustGit(workDir, "branch", "-M", "environment/development")
		mustGit(workDir, "push", "-u", "origin", "environment/development")
		mustGit(workDir, "push", "origin", "HEAD:refs/heads/environment/development-next")

		Expect(os.WriteFile(filepath.Join(workDir, "apps", "demo", "config.yaml"), []byte("new\n"), 0o644)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(workDir, "other.txt"), []byte("keep\n"), 0o644)).To(Succeed())
		mustGit(workDir, "add", "-A")
		mustGit(workDir, "commit", "-m", "new")
		mustGit(workDir, "push", "origin", "HEAD:refs/heads/environment/development")

		g := newOps()
		restored, err := g.RestoreActiveBranch(GinkgoT().Context(), "environment/development", "apps/demo", target)
		Expect(err).NotTo(HaveOccurred())

		Expect(strings.TrimSpace(mustGit(tempRepoDir, "show", restored.ActiveSha+":apps/demo/config.yaml"))).To(Equal("old"))
		Expect(strings.TrimSpace(mustGit(tempRepoDir, "show", restored.ActiveSha+":other.txt"))).To(Equal("keep"))
	})

	It("refuses a commit that carries Promoter-restored-from", func() {
		v1 := commitFile("version.txt", "v1\n", "version v1")
		mustGit(workDir, "branch", "-M", "environment/development")
		mustGit(workDir, "push", "-u", "origin", "environment/development")

		v2 := commitFile("version.txt", "v2\n", "version v2")
		mustGit(workDir, "push", "origin", "HEAD:refs/heads/environment/development")

		g := newOps()
		restored, err := g.RestoreActiveBranch(GinkgoT().Context(), "environment/development", "", v1)
		Expect(err).NotTo(HaveOccurred())

		mustGit(workDir, "fetch", "origin", "environment/development")
		mustGit(workDir, "checkout", "-B", "environment/development", "origin/environment/development")
		v3 := commitFile("version.txt", "v3\n", "version v3")
		mustGit(workDir, "push", "origin", "HEAD:refs/heads/environment/development")

		_, err = g.RestoreActiveBranch(GinkgoT().Context(), "environment/development", "", restored.ActiveSha)
		Expect(err).To(MatchError(ContainSubstring(constants.TrailerRestoredFrom)))
		Expect(strings.TrimSpace(mustGit(tempRepoDir, "rev-parse", "refs/heads/environment/development"))).To(Equal(v3))

		// The commit the restore moved off does not carry the trailer, so it stays eligible.
		movedOff, err := g.RestoreActiveBranch(GinkgoT().Context(), "environment/development", "", v2)
		Expect(err).NotTo(HaveOccurred())
		Expect(strings.TrimSpace(mustGit(tempRepoDir, "rev-parse", movedOff.ActiveSha+"^{tree}"))).To(Equal(strings.TrimSpace(mustGit(tempRepoDir, "rev-parse", v2+"^{tree}"))))
	})

	It("restores the commit a restore just moved off while that restore is still the tip", func() {
		v1 := commitFile("version.txt", "v1\n", "version v1")
		mustGit(workDir, "branch", "-M", "environment/development")
		mustGit(workDir, "push", "-u", "origin", "environment/development")

		v2 := commitFile("version.txt", "v2\n", "version v2")
		mustGit(workDir, "push", "origin", "HEAD:refs/heads/environment/development")

		g := newOps()
		restored, err := g.RestoreActiveBranch(GinkgoT().Context(), "environment/development", "", v1)
		Expect(err).NotTo(HaveOccurred())

		undone, err := g.RestoreActiveBranch(GinkgoT().Context(), "environment/development", "", v2)
		Expect(err).NotTo(HaveOccurred())
		Expect(strings.TrimSpace(mustGit(tempRepoDir, "rev-parse", undone.ActiveSha+"^"))).To(Equal(restored.ActiveSha))
		Expect(strings.TrimSpace(mustGit(tempRepoDir, "rev-parse", undone.ActiveSha+"^{tree}"))).To(Equal(strings.TrimSpace(mustGit(tempRepoDir, "rev-parse", v2+"^{tree}"))))
	})

	It("refuses a target that was never on the active branch", func() {
		v1 := commitFile("version.txt", "v1\n", "version v1")
		mustGit(workDir, "branch", "-M", "environment/development")
		mustGit(workDir, "push", "-u", "origin", "environment/development")
		mustGit(workDir, "push", "origin", "HEAD:refs/heads/environment/development-next")

		// A commit that exists on the remote, but only on another branch.
		mustGit(workDir, "checkout", "-b", "elsewhere")
		target := commitFile("version.txt", "elsewhere\n", "elsewhere")
		mustGit(workDir, "push", "origin", "HEAD:refs/heads/elsewhere")
		mustGit(workDir, "checkout", "environment/development")

		g := newOps()
		_, err := g.RestoreActiveBranch(GinkgoT().Context(), "environment/development", "", target)
		Expect(err).To(MatchError(ContainSubstring("is not in the history of active branch")))
		Expect(strings.TrimSpace(mustGit(tempRepoDir, "rev-parse", "refs/heads/environment/development"))).To(Equal(v1))
	})

	It("writes nothing when the target is the active tip", func() {
		v1 := commitFile("version.txt", "v1\n", "version v1")
		mustGit(workDir, "branch", "-M", "environment/development")
		mustGit(workDir, "push", "-u", "origin", "environment/development")
		mustGit(workDir, "push", "origin", "HEAD:refs/heads/environment/development-next")

		g := newOps()
		restored, err := g.RestoreActiveBranch(GinkgoT().Context(), "environment/development", "", v1)
		Expect(err).NotTo(HaveOccurred())
		Expect(restored).To(Equal(git.RestoreResult{ActiveSha: v1, Unchanged: true}))
		Expect(strings.TrimSpace(mustGit(tempRepoDir, "rev-parse", "refs/heads/environment/development"))).To(Equal(v1))
	})

	It("writes nothing and blocks nothing when the active tree already matches an older target", func() {
		Expect(os.WriteFile(filepath.Join(workDir, "hydrator.metadata"), []byte(`{"drySha":"5555555555555555555555555555555555555555"}`), 0o644)).To(Succeed())
		mustGit(workDir, "add", "hydrator.metadata")
		v1 := commitFile("version.txt", "v1\n", "version v1")
		mustGit(workDir, "branch", "-M", "environment/development")
		// Same content, new commit: the branch runs v1's version already.
		mustGit(workDir, "commit", "--allow-empty", "-m", "no-op promotion")
		tip := strings.TrimSpace(mustGit(workDir, "rev-parse", "HEAD"))
		mustGit(workDir, "push", "-u", "origin", "environment/development")

		g := newOps()
		restored, err := g.RestoreActiveBranch(GinkgoT().Context(), "environment/development", "", v1)
		Expect(err).NotTo(HaveOccurred())
		Expect(restored).To(Equal(git.RestoreResult{ActiveSha: tip, Unchanged: true}))
		Expect(strings.TrimSpace(mustGit(tempRepoDir, "rev-parse", "refs/heads/environment/development"))).To(Equal(tip))

		again, err := g.RestoreActiveBranch(GinkgoT().Context(), "environment/development", "", v1)
		Expect(err).NotTo(HaveOccurred())
		Expect(again).To(Equal(restored))
	})

	It("removes the clone and forgets it", func() {
		commitFile("version.txt", "v1\n", "version v1")
		mustGit(workDir, "branch", "-M", "environment/development")
		mustGit(workDir, "push", "-u", "origin", "environment/development")

		g := newOps()
		path := g.ClonePath()
		Expect(path).NotTo(BeEmpty())

		Expect(g.RemoveClone()).To(Succeed())
		Expect(g.ClonePath()).To(BeEmpty())
		_, err := os.Stat(path)
		Expect(os.IsNotExist(err)).To(BeTrue())

		// A second call has nothing to remove.
		Expect(g.RemoveClone()).To(Succeed())
	})

	It("returns an error when the target is not a commit", func() {
		sha := commitFile("version.txt", "v1\n", "version v1")
		mustGit(workDir, "branch", "-M", "environment/development")
		mustGit(workDir, "push", "-u", "origin", "environment/development")
		mustGit(workDir, "push", "origin", "HEAD:refs/heads/environment/development-next")
		tree := strings.TrimSpace(mustGit(workDir, "rev-parse", sha+"^{tree}"))

		g := newOps()
		_, err := g.RestoreActiveBranch(GinkgoT().Context(), "environment/development", "", tree)
		Expect(err).To(MatchError(ContainSubstring("is not a commit")))
		Expect(strings.TrimSpace(mustGit(tempRepoDir, "rev-parse", "refs/heads/environment/development"))).To(Equal(sha))
	})

	It("returns an error when the target commit does not exist", func() {
		sha := commitFile("version.txt", "v1\n", "version v1")
		mustGit(workDir, "branch", "-M", "environment/development")
		mustGit(workDir, "push", "-u", "origin", "environment/development")
		mustGit(workDir, "push", "origin", "HEAD:refs/heads/environment/development-next")

		g := newOps()
		_, err := g.RestoreActiveBranch(GinkgoT().Context(), "environment/development", "", "0123456789abcdef0123456789abcdef01234567")
		Expect(err).To(HaveOccurred())
		Expect(strings.TrimSpace(mustGit(tempRepoDir, "rev-parse", "refs/heads/environment/development"))).To(Equal(sha))
	})

	It("UnblockRestore stamps Promoter-restore-unblocked-at and is idempotent", func() {
		v1 := commitFile("version.txt", "v1\n", "version v1\n\nPull-request-id: 9\n")
		mustGit(workDir, "branch", "-M", "environment/development")
		mustGit(workDir, "push", "-u", "origin", "environment/development")

		Expect(os.WriteFile(filepath.Join(workDir, "hydrator.metadata"), []byte(`{"drySha":"5555555555555555555555555555555555555555"}`), 0o644)).To(Succeed())
		mustGit(workDir, "add", "hydrator.metadata")
		commitFile("version.txt", "v2\n", "version v2")
		mustGit(workDir, "push", "origin", "HEAD:refs/heads/environment/development")

		g := newOps()
		restored, err := g.RestoreActiveBranch(GinkgoT().Context(), "environment/development", "", v1)
		Expect(err).NotTo(HaveOccurred())

		at := time.Date(2024, 6, 1, 12, 0, 0, 0, time.UTC)
		wrote, err := g.UnblockRestore(GinkgoT().Context(), restored.ActiveSha, "", at)
		Expect(err).NotTo(HaveOccurred())
		Expect(wrote).To(BeTrue())

		Expect(g.FetchNotes(GinkgoT().Context())).To(Succeed())
		got, err := g.GetHistoryNote(GinkgoT().Context(), restored.ActiveSha)
		Expect(err).NotTo(HaveOccurred())
		Expect(got[constants.TrailerRestoreUnblockedAt]).To(Equal([]string{"2024-06-01T12:00:00Z"}))
		Expect(got[constants.TrailerRestoredFrom]).To(Equal([]string{v1}))

		again, err := g.UnblockRestore(GinkgoT().Context(), restored.ActiveSha, "", at.Add(time.Hour))
		Expect(err).NotTo(HaveOccurred())
		Expect(again).To(BeTrue())
		Expect(g.FetchNotes(GinkgoT().Context())).To(Succeed())
		got, err = g.GetHistoryNote(GinkgoT().Context(), restored.ActiveSha)
		Expect(err).NotTo(HaveOccurred())
		Expect(got[constants.TrailerRestoreUnblockedAt]).To(Equal([]string{"2024-06-01T12:00:00Z"}), "idempotent: first timestamp kept")
	})

	It("UnblockRestore builds a note from commit trailers when the restore has no history note", func() {
		v1 := commitFile("version.txt", "v1\n", "version v1")
		mustGit(workDir, "branch", "-M", "environment/development")
		mustGit(workDir, "push", "-u", "origin", "environment/development")
		commitFile("version.txt", "v2\n", "version v2")
		mustGit(workDir, "push", "origin", "HEAD:refs/heads/environment/development")

		g := newOps()
		restored, err := g.RestoreActiveBranch(GinkgoT().Context(), "environment/development", "", v1)
		Expect(err).NotTo(HaveOccurred())

		// Drop the note the restore wrote so UnblockRestore falls back to commit trailers.
		mustGit(workDir, "fetch", "origin", "+"+git.PromoterHistoryNotesRef+":"+git.PromoterHistoryNotesRef)
		mustGit(workDir, "notes", "--ref="+git.PromoterHistoryNotesRef, "remove", "--ignore-missing", restored.ActiveSha)
		mustGit(workDir, "push", "origin", git.PromoterHistoryNotesRef)
		Expect(g.FetchNotes(GinkgoT().Context())).To(Succeed())

		wrote, err := g.UnblockRestore(GinkgoT().Context(), restored.ActiveSha, "", time.Date(2024, 7, 1, 0, 0, 0, 0, time.UTC))
		Expect(err).NotTo(HaveOccurred())
		Expect(wrote).To(BeTrue())
		Expect(g.FetchNotes(GinkgoT().Context())).To(Succeed())
		got, err := g.GetHistoryNote(GinkgoT().Context(), restored.ActiveSha)
		Expect(err).NotTo(HaveOccurred())
		Expect(got[constants.TrailerRestoredFrom]).To(Equal([]string{v1}))
		Expect(got[constants.TrailerRestoreUnblockedAt]).To(Equal([]string{"2024-07-01T00:00:00Z"}))
	})

	It("UnblockRestore is a no-op for a non-restore commit", func() {
		v1 := commitFile("version.txt", "v1\n", "version v1")
		mustGit(workDir, "branch", "-M", "environment/development")
		mustGit(workDir, "push", "-u", "origin", "environment/development")

		g := newOps()
		wrote, err := g.UnblockRestore(GinkgoT().Context(), v1, "", time.Now())
		Expect(err).NotTo(HaveOccurred())
		Expect(wrote).To(BeFalse())
		// With no marker and no restored commit there is no restore note to build, so nothing is pushed.
		Expect(g.FetchNotes(GinkgoT().Context())).To(Succeed())
		got, err := g.GetHistoryNote(GinkgoT().Context(), v1)
		Expect(err).NotTo(HaveOccurred())
		Expect(got).To(BeEmpty())
	})

	It("RestoreBlockState reports blocked dry SHA and unblock state", func() {
		v1 := commitFile("version.txt", "v1\n", "version v1")
		mustGit(workDir, "branch", "-M", "environment/development")
		mustGit(workDir, "push", "-u", "origin", "environment/development")

		activeDry := "5555555555555555555555555555555555555555"
		Expect(os.WriteFile(filepath.Join(workDir, "hydrator.metadata"), []byte(`{"drySha":"`+activeDry+`"}`), 0o644)).To(Succeed())
		mustGit(workDir, "add", "hydrator.metadata")
		commitFile("version.txt", "v2\n", "version v2")
		mustGit(workDir, "push", "origin", "HEAD:refs/heads/environment/development")

		g := newOps()
		restored, err := g.RestoreActiveBranch(GinkgoT().Context(), "environment/development", "", v1)
		Expect(err).NotTo(HaveOccurred())

		gate, err := g.RestoreBlockState(GinkgoT().Context(), restored.ActiveSha, "environment/development", "", "")
		Expect(err).NotTo(HaveOccurred())
		Expect(gate).To(Equal(git.RestoreBlock{IsRestore: true, Marked: true, RestoredFrom: v1, RestoreSha: restored.ActiveSha, BlockedDrySha: activeDry, BlockedDryShas: []string{activeDry}}))

		_, err = g.UnblockRestore(GinkgoT().Context(), restored.ActiveSha, "", time.Date(2024, 8, 1, 0, 0, 0, 0, time.UTC))
		Expect(err).NotTo(HaveOccurred())
		Expect(g.FetchNotes(GinkgoT().Context())).To(Succeed())

		gate, err = g.RestoreBlockState(GinkgoT().Context(), restored.ActiveSha, "environment/development", "", "")
		Expect(err).NotTo(HaveOccurred())
		Expect(gate).To(Equal(git.RestoreBlock{IsRestore: true, Marked: true, RestoredFrom: v1, RestoreSha: restored.ActiveSha, Unblocked: true, UnblockedAt: time.Date(2024, 8, 1, 0, 0, 0, 0, time.UTC), BlockedDrySha: activeDry, BlockedDryShas: []string{activeDry}}))

		ordinary, err := g.RestoreBlockState(GinkgoT().Context(), v1, "environment/development", "", "")
		Expect(err).NotTo(HaveOccurred())
		Expect(ordinary).To(Equal(git.RestoreBlock{}))
	})

	Describe("restoring a version after a rollback", func() {
		dryA := strings.Repeat("a", 40)
		dryB := strings.Repeat("b", 40)
		dryC := strings.Repeat("c", 40)
		// commitDry commits hydrator.metadata for dry and returns the commit.
		commitDry := func(dry string) string {
			GinkgoHelper()
			return commitFile("hydrator.metadata", `{"drySha":"`+dry+`"}`, "promote "+dry[:7])
		}

		It("holds and blocks the version it moved off of when it puts back the version a rollback moved off of (A, B, A, B)", func() {
			mustGit(workDir, "checkout", "-b", "environment/development")
			commitDry(dryA)
			b := commitDry(dryB)
			mustGit(workDir, "push", "-u", "origin", "environment/development")

			g := newOps()
			back, err := g.RestoreActiveBranch(GinkgoT().Context(), "environment/development", "", strings.TrimSpace(mustGit(workDir, "rev-parse", "HEAD~1")))
			Expect(err).NotTo(HaveOccurred())
			Expect(back.BlockedDrySha).To(Equal(dryB))

			again, err := g.RestoreActiveBranch(GinkgoT().Context(), "environment/development", "", b)
			Expect(err).NotTo(HaveOccurred())
			Expect(again.BlockedDrySha).To(Equal(dryA))

			gate, err := g.RestoreBlockState(GinkgoT().Context(), again.ActiveSha, "environment/development", "", "")
			Expect(err).NotTo(HaveOccurred())
			Expect(gate).To(Equal(git.RestoreBlock{IsRestore: true, Marked: true, RestoredFrom: b, RestoreSha: again.ActiveSha, BlockedDrySha: dryA, BlockedDryShas: []string{dryA}}))
		})

		It("keeps the newer version blocked when it puts back an in-between version (A, B, C, A, B)", func() {
			mustGit(workDir, "checkout", "-b", "environment/development")
			a := commitDry(dryA)
			b := commitDry(dryB)
			commitDry(dryC)
			mustGit(workDir, "push", "-u", "origin", "environment/development")

			g := newOps()
			back, err := g.RestoreActiveBranch(GinkgoT().Context(), "environment/development", "", a)
			Expect(err).NotTo(HaveOccurred())
			Expect(back.BlockedDrySha).To(Equal(dryC))

			partial, err := g.RestoreActiveBranch(GinkgoT().Context(), "environment/development", "", b)
			Expect(err).NotTo(HaveOccurred())
			Expect(partial.BlockedDrySha).To(Equal(dryC))

			gate, err := g.RestoreBlockState(GinkgoT().Context(), partial.ActiveSha, "environment/development", "", "")
			Expect(err).NotTo(HaveOccurred())
			Expect(gate).To(Equal(git.RestoreBlock{IsRestore: true, Marked: true, RestoredFrom: b, RestoreSha: partial.ActiveSha, BlockedDrySha: dryC, BlockedDryShas: []string{dryC}}))
		})

		It("keeps the newest version blocked when an in-between version is put back and rolled back again (A, B, C, A, B, A)", func() {
			mustGit(workDir, "checkout", "-b", "environment/development")
			a := commitDry(dryA)
			b := commitDry(dryB)
			commitDry(dryC)
			mustGit(workDir, "push", "-u", "origin", "environment/development")

			g := newOps()
			_, err := g.RestoreActiveBranch(GinkgoT().Context(), "environment/development", "", a)
			Expect(err).NotTo(HaveOccurred())
			_, err = g.RestoreActiveBranch(GinkgoT().Context(), "environment/development", "", b)
			Expect(err).NotTo(HaveOccurred())
			again, err := g.RestoreActiveBranch(GinkgoT().Context(), "environment/development", "", a)
			Expect(err).NotTo(HaveOccurred())
			Expect(again.BlockedDrySha).To(Equal(dryB))

			gate, err := g.RestoreBlockState(GinkgoT().Context(), again.ActiveSha, "environment/development", "", "")
			Expect(err).NotTo(HaveOccurred())
			Expect(gate.IsRestore).To(BeTrue())
			Expect(gate.BlockedDrySha).To(Equal(dryB))
			Expect(gate.BlockedDryShas).To(Equal([]string{dryB, dryC}))
		})
	})

	Describe("BackfillRestoreNotes", func() {
		dryA := strings.Repeat("a", 40)
		dryB := strings.Repeat("b", 40)
		dryC := strings.Repeat("c", 40)
		writeDry := func(dry, message string) string {
			GinkgoHelper()
			return commitFile("hydrator.metadata", `{"drySha":"`+dry+`"}`, message)
		}

		It("marks a rollback below the tip, leaves promotions alone, and does the walk once per tip", func() {
			mustGit(workDir, "checkout", "-b", "environment/development")
			a := writeDry(dryA, "promote a\n\nPull-request-id: 1\n")
			writeDry(dryB, "promote b\n\nPull-request-id: 2\n")
			revert := writeDry(dryA, "Revert b\n\nSigned-off-by: Someone <someone@example.com>\n")
			writeDry(dryC, "promote c\n\nPull-request-id: 3\n")
			mustGit(workDir, "push", "-u", "origin", "environment/development")
			tip := strings.TrimSpace(mustGit(workDir, "rev-parse", "HEAD"))

			g := newOps()
			marked, err := g.BackfillRestoreNotes(GinkgoT().Context(), tip, "environment/development", "")
			Expect(err).NotTo(HaveOccurred())
			Expect(marked).To(Equal(1))

			Expect(g.FetchNotes(GinkgoT().Context())).To(Succeed())
			note, err := g.GetHistoryNote(GinkgoT().Context(), revert)
			Expect(err).NotTo(HaveOccurred())
			Expect(note).To(HaveKeyWithValue(constants.TrailerRestoredFrom, []string{a}))
			Expect(note).To(HaveKeyWithValue(constants.TrailerPullRequestID, []string{"1"}))
			Expect(note).NotTo(HaveKey(constants.TrailerRestoreUnblockedAt))

			gate, err := g.RestoreBlockState(GinkgoT().Context(), tip, "environment/development", "", "")
			Expect(err).NotTo(HaveOccurred())
			Expect(gate).To(Equal(git.RestoreBlock{}))

			// A second call (for example from another policy sharing this tip) writes nothing, but still
			// reports the notes for this tip, so that policy can wake its own history.
			before := mustGit(workDir, "ls-remote", "origin", git.PromoterHistoryNotesRef)
			again, err := g.BackfillRestoreNotes(GinkgoT().Context(), tip, "environment/development", "")
			Expect(err).NotTo(HaveOccurred())
			Expect(again).To(Equal(marked))
			Expect(mustGit(workDir, "ls-remote", "origin", git.PromoterHistoryNotesRef)).To(Equal(before), "nothing pushed again")
		})

		It("backfills the same tip again in another repository", func() {
			mustGit(workDir, "checkout", "-b", "environment/development")
			a := writeDry(dryA, "promote a")
			writeDry(dryB, "promote b")
			revert := writeDry(dryA, "Revert b")
			writeDry(dryC, "promote c")
			mustGit(workDir, "push", "-u", "origin", "environment/development")
			tip := strings.TrimSpace(mustGit(workDir, "rev-parse", "HEAD"))

			By("Pushing the same commits to a second repository, which has its own notes ref")
			mirrorDir, err := os.MkdirTemp("", "git-restore-mirror-*")
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(func() { _ = os.RemoveAll(mirrorDir) })
			mustGit(mirrorDir, "init", "--bare")
			mustGit(workDir, "push", mirrorDir, "environment/development")

			marked, err := newOps().BackfillRestoreNotes(GinkgoT().Context(), tip, "environment/development", "")
			Expect(err).NotTo(HaveOccurred())
			Expect(marked).To(Equal(1))

			mirror := git.NewEnvironmentOperations(repo, &fakeGitProvider{tempDirPath: mirrorDir}, "default/restore-mirror-"+tip)
			Expect(mirror.CloneRepo(GinkgoT().Context())).To(Succeed())
			DeferCleanup(func() { _ = mirror.RemoveClone() })
			marked, err = mirror.BackfillRestoreNotes(GinkgoT().Context(), tip, "environment/development", "")
			Expect(err).NotTo(HaveOccurred())
			Expect(marked).To(Equal(1))

			Expect(mirror.FetchNotes(GinkgoT().Context())).To(Succeed())
			note, err := mirror.GetHistoryNote(GinkgoT().Context(), revert)
			Expect(err).NotTo(HaveOccurred())
			Expect(note).To(HaveKeyWithValue(constants.TrailerRestoredFrom, []string{a}))
		})

		It("reuses the rollback-detection walk for the same tip on the same instance", func() {
			mustGit(workDir, "checkout", "-b", "environment/development")
			first := writeDry(dryA, "promote a")
			writeDry(dryB, "promote b")
			mustGit(workDir, "push", "-u", "origin", "environment/development")
			tip := strings.TrimSpace(mustGit(workDir, "rev-parse", "HEAD"))

			g := newOps()
			commits, contents, err := g.RollbackWalk(GinkgoT().Context(), tip, "")
			Expect(err).NotTo(HaveOccurred())
			Expect(commits).To(HaveLen(len(contents)))
			Expect(commits).To(ContainElement(first))

			By("Removing the clone's objects, so any further git read fails")
			Expect(os.RemoveAll(filepath.Join(g.ClonePath(), "objects"))).To(Succeed())

			again, againContents, err := g.RollbackWalk(GinkgoT().Context(), tip, "")
			Expect(err).NotTo(HaveOccurred())
			Expect(again).To(Equal(commits))
			Expect(againContents).To(Equal(contents))

			_, _, err = g.RollbackWalk(GinkgoT().Context(), first, "")
			Expect(err).To(HaveOccurred())
		})

		It("does not mark a rollback that carries Promoter trailers or already has a note", func() {
			mustGit(workDir, "checkout", "-b", "environment/development")
			writeDry(dryA, "promote a")
			writeDry(dryB, "promote b")
			promoted := writeDry(dryA, "promote a again\n\nPull-request-id: 7\nPull-request-target-branch: environment/development\nSha-dry-proposed: "+dryA+"\n")
			writeDry(dryB, "promote b again")
			noted := writeDry(dryA, "promote a a third time")
			writeDry(dryC, "promote c")
			mustGit(workDir, "push", "-u", "origin", "environment/development")
			tip := strings.TrimSpace(mustGit(workDir, "rev-parse", "HEAD"))

			g := newOps()
			existing := map[string][]string{"Some-key": {"kept"}}
			Expect(g.SetHistoryNote(GinkgoT().Context(), noted, existing)).To(Succeed())

			marked, err := g.BackfillRestoreNotes(GinkgoT().Context(), tip, "environment/development", "")
			Expect(err).NotTo(HaveOccurred())
			// "promote b again" puts B back after A, B, A: a forward move, which is marked too.
			Expect(marked).To(Equal(1))

			Expect(g.FetchNotes(GinkgoT().Context())).To(Succeed())
			note, err := g.GetHistoryNote(GinkgoT().Context(), promoted)
			Expect(err).NotTo(HaveOccurred())
			Expect(note).To(BeEmpty())
			note, err = g.GetHistoryNote(GinkgoT().Context(), noted)
			Expect(err).NotTo(HaveOccurred())
			Expect(note).To(Equal(existing))
		})

		It("marks a rollback whose commit message copies an earlier promotion's trailers (D3, B1′)", func() {
			mustGit(workDir, "checkout", "-b", "environment/development")
			promotion := "\n\nPull-request-id: 1\nPull-request-target-branch: environment/development\nSha-dry-proposed: " + dryA + "\n"
			writeDry(dryA, "promote a"+promotion)
			writeDry(dryB, "promote b\n\nPull-request-id: 2\n")
			copied := writeDry(dryA, "promote a"+promotion)
			writeDry(dryC, "promote c\n\nPull-request-id: 3\n")
			mustGit(workDir, "push", "-u", "origin", "environment/development")
			tip := strings.TrimSpace(mustGit(workDir, "rev-parse", "HEAD"))

			g := newOps()
			marked, err := g.BackfillRestoreNotes(GinkgoT().Context(), tip, "environment/development", "")
			Expect(err).NotTo(HaveOccurred())
			Expect(marked).To(Equal(1))
			Expect(g.FetchNotes(GinkgoT().Context())).To(Succeed())
			note, err := g.GetHistoryNote(GinkgoT().Context(), copied)
			Expect(err).NotTo(HaveOccurred())
			Expect(note).To(HaveKey(constants.TrailerRestoredFrom))
		})

		// pushNote writes note on sha from another clone, as another writer would.
		pushNote := func(sha, note string) {
			GinkgoHelper()
			mustGit(workDir, "notes", "--ref="+git.PromoterHistoryNotesRef, "add", "-f", "-m", note, sha)
			mustGit(workDir, "push", "--no-verify", "origin", "+"+git.PromoterHistoryNotesRef+":"+git.PromoterHistoryNotesRef)
		}
		// pushNoteDuringNextPush has another clone write note on sha while g's next push is in flight, so
		// that push is rejected and g has to retry on top of it.
		pushNoteDuringNextPush := func(g *git.EnvironmentOperations, sha, note string) (raced string) {
			GinkgoHelper()
			raced = filepath.Join(GinkgoT().TempDir(), "raced")
			hooks := strings.TrimSpace(mustGit(g.ClonePath(), "rev-parse", "--git-path", "hooks"))
			if !filepath.IsAbs(hooks) {
				hooks = filepath.Join(g.ClonePath(), hooks)
			}
			Expect(os.MkdirAll(hooks, 0o755)).To(Succeed())
			ref := git.PromoterHistoryNotesRef
			script := "#!/bin/sh\nset -e\n[ -e '" + raced + "' ] && exit 0\n" +
				"unset $(git rev-parse --local-env-vars)\ncd '" + workDir + "'\n" +
				"git notes --ref=" + ref + " add -f -m '" + note + "' " + sha + "\n" +
				"git push --no-verify origin +" + ref + ":" + ref + "\ntouch '" + raced + "'\n"
			Expect(os.WriteFile(filepath.Join(hooks, "pre-push"), []byte(script), 0o755)).To(Succeed())
			return raced
		}
		readNote := func(sha string) map[string][]string {
			GinkgoHelper()
			reader := newOps()
			Expect(reader.FetchNotes(GinkgoT().Context())).To(Succeed())
			note, err := reader.GetHistoryNote(GinkgoT().Context(), sha)
			Expect(err).NotTo(HaveOccurred())
			return note
		}
		stamp := `{"` + constants.TrailerRestoreUnblockedAt + `":["2024-08-01T00:00:00Z"]}`

		It("keeps a release pushed after the caller read the rollback's note", func() {
			v1 := commitFile("version.txt", "v1\n", "version v1")
			v2 := commitFile("version.txt", "v2\n", "version v2")
			mustGit(workDir, "branch", "-M", "environment/development")
			mustGit(workDir, "push", "-u", "origin", "environment/development")

			g := newOps()
			pushNote(v2, `{"Some-key":["old"]}`)
			Expect(g.FetchNotes(GinkgoT().Context())).To(Succeed())
			Expect(g.LoadHistoryNotes(GinkgoT().Context(), v2)).To(Succeed())
			pushNote(v2, stamp)

			Expect(g.WriteRestoreNote(GinkgoT().Context(), v2, v1)).To(Succeed())
			Expect(readNote(v2)).To(Equal(map[string][]string{
				constants.TrailerRestoredFrom:       {v1},
				constants.TrailerRestoreUnblockedAt: {"2024-08-01T00:00:00Z"},
			}))
		})

		It("keeps a release pushed while the restore note's own push is in flight", func() {
			v1 := commitFile("version.txt", "v1\n", "version v1")
			v2 := commitFile("version.txt", "v2\n", "version v2")
			mustGit(workDir, "branch", "-M", "environment/development")
			mustGit(workDir, "push", "-u", "origin", "environment/development")

			g := newOps()
			raced := pushNoteDuringNextPush(g, v2, stamp)
			Expect(g.WriteRestoreNote(GinkgoT().Context(), v2, v1)).To(Succeed())
			Expect(raced).To(BeAnExistingFile())
			Expect(readNote(v2)).To(Equal(map[string][]string{
				constants.TrailerRestoredFrom:       {v1},
				constants.TrailerRestoreUnblockedAt: {"2024-08-01T00:00:00Z"},
			}))
		})

		It("does not replace a note pushed while the backfill's push is in flight", func() {
			mustGit(workDir, "checkout", "-b", "environment/development")
			a := writeDry(dryA, "promote a")
			writeDry(dryB, "promote b")
			first := writeDry(dryA, "Revert b")
			writeDry(dryC, "promote c")
			second := writeDry(dryA, "Revert c")
			writeDry(strings.Repeat("d", 40), "promote d")
			mustGit(workDir, "push", "-u", "origin", "environment/development")
			tip := strings.TrimSpace(mustGit(workDir, "rev-parse", "HEAD"))

			g := newOps()
			raced := pushNoteDuringNextPush(g, first, stamp)
			_, err := g.BackfillRestoreNotes(GinkgoT().Context(), tip, "environment/development", "")
			Expect(err).NotTo(HaveOccurred())
			Expect(raced).To(BeAnExistingFile())
			Expect(readNote(first)).To(Equal(map[string][]string{constants.TrailerRestoreUnblockedAt: {"2024-08-01T00:00:00Z"}}))
			Expect(readNote(second)).To(HaveKey(constants.TrailerRestoredFrom))
			Expect(readNote(a)).To(BeEmpty())
		})

		It("replaces the whole note, release included, when a promotion's note is written (N2)", func() {
			v1 := commitFile("version.txt", "v1\n", "version v1")
			mustGit(workDir, "branch", "-M", "environment/development")
			mustGit(workDir, "push", "-u", "origin", "environment/development")

			g := newOps()
			pushNote(v1, stamp)
			promotion := map[string][]string{constants.TrailerPullRequestID: {"9"}}
			Expect(g.SetHistoryNote(GinkgoT().Context(), v1, promotion)).To(Succeed())
			Expect(readNote(v1)).To(Equal(promotion))
		})

		It("does not carry a released restore's Promoter-restore-unblocked-at to the restore that copies it", func() {
			v1 := commitFile("version.txt", "v1\n", "version v1")
			v2 := commitFile("version.txt", "v2\n", "version v2")
			mustGit(workDir, "branch", "-M", "environment/development")
			mustGit(workDir, "push", "-u", "origin", "environment/development")

			g := newOps()
			Expect(g.SetHistoryNote(GinkgoT().Context(), v1, map[string][]string{
				constants.TrailerPullRequestID:      {"9"},
				constants.TrailerRestoredFrom:       {strings.Repeat("e", 40)},
				constants.TrailerRestoreUnblockedAt: {"2024-08-01T00:00:00Z"},
			})).To(Succeed())
			Expect(g.WriteRestoreNote(GinkgoT().Context(), v2, v1)).To(Succeed())

			Expect(g.FetchNotes(GinkgoT().Context())).To(Succeed())
			note, err := g.GetHistoryNote(GinkgoT().Context(), v2)
			Expect(err).NotTo(HaveOccurred())
			Expect(note).To(Equal(map[string][]string{
				constants.TrailerPullRequestID: {"9"},
				constants.TrailerRestoredFrom:  {v1},
			}))
		})
	})

	It("RestoreBlockState treats a git revert of the last promotion as a rollback", func() {
		mustGit(workDir, "checkout", "-b", "environment/development")
		Expect(os.WriteFile(filepath.Join(workDir, "hydrator.metadata"), []byte(`{"drySha":"`+strings.Repeat("a", 40)+`"}`), 0o644)).To(Succeed())
		mustGit(workDir, "add", "hydrator.metadata")
		v1 := commitFile("version.txt", "v1\n", "version v1")
		badDry := strings.Repeat("b", 40)
		Expect(os.WriteFile(filepath.Join(workDir, "hydrator.metadata"), []byte(`{"drySha":"`+badDry+`"}`), 0o644)).To(Succeed())
		mustGit(workDir, "add", "hydrator.metadata")
		commitFile("version.txt", "v2\n", "version v2")
		mustGit(workDir, "revert", "--no-edit", "HEAD")
		revertSha := strings.TrimSpace(mustGit(workDir, "rev-parse", "HEAD"))
		mustGit(workDir, "push", "-u", "origin", "environment/development")

		g := newOps()
		Expect(g.FetchBranch(GinkgoT().Context(), "environment/development")).To(Succeed())
		Expect(g.FetchNotes(GinkgoT().Context())).To(Succeed())
		gate, err := g.RestoreBlockState(GinkgoT().Context(), revertSha, "environment/development", "", "")
		Expect(err).NotTo(HaveOccurred())
		Expect(gate).To(Equal(git.RestoreBlock{IsRestore: true, RestoredFrom: v1, RestoreSha: revertSha, BlockedDrySha: badDry, BlockedDryShas: []string{badDry}}))
	})

	DescribeTable("RestoreBlockState decides from verified trailers whether older content is a promotion or a rollback (D3)",
		func(trailers func(original string) string, rollback bool) {
			dryA, dryB := strings.Repeat("a", 40), strings.Repeat("b", 40)
			mustGit(workDir, "checkout", "-b", "environment/development")
			original := commitFile("hydrator.metadata", `{"drySha":"`+dryA+`"}`,
				"promote a\n\nPull-request-id: 1\nPull-request-target-branch: environment/development\nSha-dry-proposed: "+dryA+"\nSha-hydrated-active: "+strings.Repeat("1", 40)+"\n")
			commitFile("hydrator.metadata", `{"drySha":"`+dryB+`"}`,
				"promote b\n\nPull-request-id: 2\nPull-request-target-branch: environment/development\nSha-dry-proposed: "+dryB+"\nSha-hydrated-active: "+original+"\n")
			sha := commitFile("hydrator.metadata", `{"drySha":"`+dryA+`"}`, "promote a again\n\n"+trailers(original))
			mustGit(workDir, "push", "-u", "origin", "environment/development")

			g := newOps()
			Expect(g.FetchBranch(GinkgoT().Context(), "environment/development")).To(Succeed())
			Expect(g.FetchNotes(GinkgoT().Context())).To(Succeed())
			gate, err := g.RestoreBlockState(GinkgoT().Context(), sha, "environment/development", "", "")
			Expect(err).NotTo(HaveOccurred())
			Expect(gate.IsRestore).To(Equal(rollback))
		},
		Entry("a new pull request promoting the rewound DRY SHA is a promotion",
			func(string) string {
				return "Pull-request-id: 9\nPull-request-target-branch: environment/development\nSha-dry-proposed: " + strings.Repeat("a", 40) + "\nSha-hydrated-active: " + strings.Repeat("2", 40) + "\n"
			}, false),
		Entry("Sha-hydrated-active without a pull request ID is enough to identify a promotion",
			func(string) string {
				return "Sha-dry-proposed: " + strings.Repeat("a", 40) + "\nSha-hydrated-active: " + strings.Repeat("2", 40) + "\n"
			}, false),
		Entry("a pull request ID alone is not a promotion",
			func(string) string { return "Pull-request-id: 9\n" }, true),
		Entry("a commit message copied from the original promotion (git cherry-pick) is a rollback",
			func(string) string {
				return "Pull-request-id: 1\nPull-request-target-branch: environment/development\nSha-dry-proposed: " + strings.Repeat("a", 40) + "\nSha-hydrated-active: " + strings.Repeat("1", 40) + "\n"
			}, true),
		Entry("trailers copied from another environment's promotion are a rollback",
			func(string) string {
				return "Pull-request-id: 9\nPull-request-target-branch: environment/production\nSha-dry-proposed: " + strings.Repeat("a", 40) + "\nSha-hydrated-active: " + strings.Repeat("2", 40) + "\n"
			}, true),
		Entry("trailers that describe other content are a rollback",
			func(string) string {
				return "Pull-request-id: 9\nPull-request-target-branch: environment/development\nSha-dry-proposed: " + strings.Repeat("b", 40) + "\nSha-hydrated-active: " + strings.Repeat("2", 40) + "\n"
			}, true),
		Entry("a pull request that carries Promoter-restored-from is a restore, however it landed",
			func(original string) string {
				return "Pull-request-id: 9\nPull-request-target-branch: environment/development\nSha-dry-proposed: " + strings.Repeat("a", 40) + "\nSha-hydrated-active: " + strings.Repeat("2", 40) + "\nPromoter-restored-from: " + original + "\n"
			}, true),
	)

	It("DetectRollback compares only the activePath subtree", func() {
		mustGit(workDir, "checkout", "-b", "environment/development")
		Expect(os.MkdirAll(filepath.Join(workDir, "app"), 0o755)).To(Succeed())
		v1 := commitFile("app/version.txt", "v1\n", "app v1")
		commitFile("app/version.txt", "v2\n", "app v2")
		commitFile("other.txt", "unrelated\n", "another app changes")
		Expect(os.WriteFile(filepath.Join(workDir, "app", "version.txt"), []byte("v1\n"), 0o644)).To(Succeed())
		mustGit(workDir, "add", "app/version.txt")
		mustGit(workDir, "commit", "-m", "app back to v1")
		tip := strings.TrimSpace(mustGit(workDir, "rev-parse", "HEAD"))
		mustGit(workDir, "push", "-u", "origin", "environment/development")

		g := newOps()
		Expect(g.FetchBranch(GinkgoT().Context(), "environment/development")).To(Succeed())
		rollback, found, err := g.DetectRollback(GinkgoT().Context(), tip, "app")
		Expect(err).NotTo(HaveOccurred())
		Expect(found).To(BeTrue())
		Expect(rollback.RestoredFrom).To(Equal(v1))

		// A strategy can spell its path differently from how git names the tree; the hydrator.metadata
		// lookup cleans it, so the walk must too.
		for _, spelled := range []string{"./app", "app/", "app//", "/app"} {
			_, found, err = g.DetectRollback(GinkgoT().Context(), tip, spelled)
			Expect(err).NotTo(HaveOccurred())
			Expect(found).To(BeTrue(), "activePath %q", spelled)
		}

		_, found, err = g.DetectRollback(GinkgoT().Context(), tip, "")
		Expect(err).NotTo(HaveOccurred())
		Expect(found).To(BeFalse(), "the whole tree never had this content before")
	})

	// A commit that leaves activePath alone (another app on a shared branch, a README edit) does not
	// change what the environment runs, so the restore that put that content there is still what
	// decides the hold, and its release still holds.
	It("RestoreBlockState reads a restore's markers through later commits that do not change activePath", func() {
		mustGit(workDir, "checkout", "-b", "environment/development")
		Expect(os.MkdirAll(filepath.Join(workDir, "app"), 0o755)).To(Succeed())
		v1 := commitFile("app/version.txt", "v1\n", "app v1")
		badDry := strings.Repeat("b", 40)
		Expect(os.WriteFile(filepath.Join(workDir, "app", "hydrator.metadata"), []byte(`{"drySha":"`+badDry+`"}`), 0o644)).To(Succeed())
		mustGit(workDir, "add", "app/hydrator.metadata")
		commitFile("app/version.txt", "v2\n", "app v2")
		mustGit(workDir, "push", "-u", "origin", "environment/development")

		g := newOps()
		ctx := GinkgoT().Context()
		restored, err := g.RestoreActiveBranch(ctx, "environment/development", "app", v1)
		Expect(err).NotTo(HaveOccurred())
		mustGit(workDir, "pull", "--ff-only", "origin", "environment/development")
		tip := commitFile("other.txt", "unrelated\n", "another app changes")
		mustGit(workDir, "push", "origin", "environment/development")
		Expect(g.FetchBranch(ctx, "environment/development")).To(Succeed())

		held := git.RestoreBlock{IsRestore: true, Marked: true, RestoredFrom: v1, RestoreSha: restored.ActiveSha, BlockedDrySha: badDry, BlockedDryShas: []string{badDry}}
		gate, err := g.RestoreBlockState(ctx, tip, "environment/development", "app", "")
		Expect(err).NotTo(HaveOccurred())
		Expect(gate).To(Equal(held), "the restore still holds")

		again, err := g.RestoreActiveBranch(ctx, "environment/development", "app", v1)
		Expect(err).NotTo(HaveOccurred())
		Expect(again).To(Equal(git.RestoreResult{ActiveSha: restored.ActiveSha, BlockedDrySha: badDry}), "a repeat call finds the restore under the later commit")

		_, err = g.UnblockRestore(ctx, restored.ActiveSha, "", time.Date(2024, 8, 1, 0, 0, 0, 0, time.UTC))
		Expect(err).NotTo(HaveOccurred())
		Expect(g.FetchNotes(ctx)).To(Succeed())
		released := held
		released.Unblocked = true
		released.UnblockedAt = time.Date(2024, 8, 1, 0, 0, 0, 0, time.UTC)
		gate, err = g.RestoreBlockState(ctx, tip, "environment/development", "app", "")
		Expect(err).NotTo(HaveOccurred())
		Expect(gate).To(Equal(released), "the release is not lost under the later commit")
	})

	// The rollback walk stops after 100 commits, so a restore under more neighbours' commits than that
	// is only found by looking for the last commit that changed activePath.
	It("RestoreBlockState keeps holding a restore under more than 100 commits that do not change activePath", func() {
		mustGit(workDir, "checkout", "-b", "environment/development")
		Expect(os.MkdirAll(filepath.Join(workDir, "app"), 0o755)).To(Succeed())
		v1 := commitFile("app/version.txt", "v1\n", "app v1")
		badDry := strings.Repeat("b", 40)
		Expect(os.WriteFile(filepath.Join(workDir, "app", "hydrator.metadata"), []byte(`{"drySha":"`+badDry+`"}`), 0o644)).To(Succeed())
		mustGit(workDir, "add", "app/hydrator.metadata")
		commitFile("app/version.txt", "v2\n", "app v2")
		mustGit(workDir, "push", "-u", "origin", "environment/development")

		g := newOps()
		ctx := GinkgoT().Context()
		restored, err := g.RestoreActiveBranch(ctx, "environment/development", "app", v1)
		Expect(err).NotTo(HaveOccurred())
		mustGit(workDir, "pull", "--ff-only", "origin", "environment/development")
		for i := range 101 {
			mustGit(workDir, "commit", "-q", "--allow-empty", "-m", fmt.Sprintf("another app %d", i))
		}
		tip := strings.TrimSpace(mustGit(workDir, "rev-parse", "HEAD"))
		mustGit(workDir, "push", "origin", "environment/development")
		Expect(g.FetchBranch(ctx, "environment/development")).To(Succeed())

		gate, err := g.RestoreBlockState(ctx, tip, "environment/development", "app", "")
		Expect(err).NotTo(HaveOccurred())
		Expect(gate).To(Equal(git.RestoreBlock{IsRestore: true, Marked: true, RestoredFrom: v1, RestoreSha: restored.ActiveSha, BlockedDrySha: badDry, BlockedDryShas: []string{badDry}}))
	})

	// A restore that puts back the content activePath already has (here written by hand as an empty
	// commit on top of a released restore) does not change activePath, so the last commit that did is the
	// older, released restore. The newer restore is the one in force: its hold is not released.
	It("RestoreBlockState prefers a newer restore that left activePath unchanged over the released one under it", func() {
		mustGit(workDir, "checkout", "-b", "environment/development")
		Expect(os.MkdirAll(filepath.Join(workDir, "app"), 0o755)).To(Succeed())
		v1 := commitFile("app/version.txt", "v1\n", "app v1")
		badDry := strings.Repeat("b", 40)
		Expect(os.WriteFile(filepath.Join(workDir, "app", "hydrator.metadata"), []byte(`{"drySha":"`+badDry+`"}`), 0o644)).To(Succeed())
		mustGit(workDir, "add", "app/hydrator.metadata")
		commitFile("app/version.txt", "v2\n", "app v2")
		mustGit(workDir, "push", "-u", "origin", "environment/development")

		g := newOps()
		ctx := GinkgoT().Context()
		restored, err := g.RestoreActiveBranch(ctx, "environment/development", "app", v1)
		Expect(err).NotTo(HaveOccurred())
		_, err = g.UnblockRestore(ctx, restored.ActiveSha, "", time.Date(2024, 8, 1, 0, 0, 0, 0, time.UTC))
		Expect(err).NotTo(HaveOccurred())
		mustGit(workDir, "pull", "--ff-only", "origin", "environment/development")
		mustGit(workDir, "commit", "-q", "--allow-empty", "-m", "Restore by hand\n\n"+constants.TrailerRestoredFrom+": "+v1)
		newer := strings.TrimSpace(mustGit(workDir, "rev-parse", "HEAD"))
		tip := commitFile("other.txt", "unrelated\n", "another app changes")
		mustGit(workDir, "push", "origin", "environment/development")
		Expect(g.FetchBranch(ctx, "environment/development")).To(Succeed())
		Expect(g.FetchNotes(ctx)).To(Succeed())

		gate, err := g.RestoreBlockState(ctx, tip, "environment/development", "app", "")
		Expect(err).NotTo(HaveOccurred())
		Expect(gate).To(Equal(git.RestoreBlock{IsRestore: true, Marked: true, RestoredFrom: v1, RestoreSha: newer, BlockedDrySha: badDry, BlockedDryShas: []string{badDry}}))
	})

	// A restore written by hand as an empty commit on a version that is not a rollback holds auto-merge
	// but moved the branch off nothing: the version under it is the one still running, so its dry SHA
	// must not be blocked.
	It("RestoreBlockState blocks no dry SHA for an empty restore of the running version", func() {
		mustGit(workDir, "checkout", "-b", "environment/development")
		Expect(os.MkdirAll(filepath.Join(workDir, "app"), 0o755)).To(Succeed())
		commitFile("app/version.txt", "v1\n", "app v1")
		runningDry := strings.Repeat("b", 40)
		Expect(os.WriteFile(filepath.Join(workDir, "app", "hydrator.metadata"), []byte(`{"drySha":"`+runningDry+`"}`), 0o644)).To(Succeed())
		mustGit(workDir, "add", "app/hydrator.metadata")
		v2 := commitFile("app/version.txt", "v2\n", "app v2")
		mustGit(workDir, "commit", "-q", "--allow-empty", "-m", "Hold by hand\n\n"+constants.TrailerRestoredFrom+": "+v2)
		restore := strings.TrimSpace(mustGit(workDir, "rev-parse", "HEAD"))
		tip := commitFile("other.txt", "unrelated\n", "another app changes")
		mustGit(workDir, "push", "-u", "origin", "environment/development")

		g := newOps()
		ctx := GinkgoT().Context()
		Expect(g.FetchBranch(ctx, "environment/development")).To(Succeed())
		Expect(g.FetchNotes(ctx)).To(Succeed())

		gate, err := g.RestoreBlockState(ctx, tip, "environment/development", "app", "")
		Expect(err).NotTo(HaveOccurred())
		Expect(gate).To(Equal(git.RestoreBlock{IsRestore: true, Marked: true, RestoredFrom: v2, RestoreSha: restore}))
	})

	// A → B → R1(A) → C → R2(A): R2 is adopted as a restore of R1, the newest earlier commit with that
	// content. R1 was released, but nobody released R2, so its note must not inherit R1's release.
	It("WriteRestoreNote does not copy the restored version's release", func() {
		v1 := commitFile("version.txt", "v1\n", "version v1")
		mustGit(workDir, "branch", "-M", "environment/development")
		commitFile("version.txt", "v2\n", "version v2")
		mustGit(workDir, "push", "-u", "origin", "environment/development")

		g := newOps()
		ctx := GinkgoT().Context()
		r1, err := g.RestoreActiveBranch(ctx, "environment/development", "", v1)
		Expect(err).NotTo(HaveOccurred())
		_, err = g.UnblockRestore(ctx, r1.ActiveSha, "", time.Date(2024, 8, 1, 0, 0, 0, 0, time.UTC))
		Expect(err).NotTo(HaveOccurred())
		mustGit(workDir, "pull", "--ff-only", "origin", "environment/development")
		commitFile("version.txt", "v3\n", "version v3")
		r2 := commitFile("version.txt", "v1\n", "back to v1 outside Promoter")
		mustGit(workDir, "push", "origin", "environment/development")
		Expect(g.FetchBranch(ctx, "environment/development")).To(Succeed())

		Expect(g.WriteRestoreNote(ctx, r2, r1.ActiveSha)).To(Succeed())
		Expect(g.FetchNotes(ctx)).To(Succeed())
		note, err := g.GetHistoryNote(ctx, r2)
		Expect(err).NotTo(HaveOccurred())
		Expect(note[constants.TrailerRestoredFrom]).To(Equal([]string{r1.ActiveSha}))
		Expect(note).NotTo(HaveKey(constants.TrailerRestoreUnblockedAt))
	})

	// Only the commit the rollback moved off of has to be readable. An older version further back in a
	// rollback chain with unreadable hydrator.metadata must not stop the environment from ever resuming.
	It("RestoreBlockState skips unreadable hydrator.metadata on older versions a rollback chain moved off of", func() {
		mustGit(workDir, "checkout", "-b", "environment/development")
		writeDry := func(content string) {
			Expect(os.WriteFile(filepath.Join(workDir, "hydrator.metadata"), []byte(content), 0o644)).To(Succeed())
			mustGit(workDir, "add", "hydrator.metadata")
		}
		writeDry(`{"drySha":"` + strings.Repeat("a", 40) + `"}`)
		commitFile("version.txt", "A\n", "A")
		bDry := strings.Repeat("b", 40)
		writeDry(`{"drySha":"` + bDry + `"}`)
		commitFile("version.txt", "B\n", "B")
		writeDry(`not json`)
		commitFile("version.txt", "C\n", "C with unreadable metadata")
		writeDry(`{"drySha":"` + bDry + `"}`)
		commitFile("version.txt", "B\n", "back to B")
		writeDry(`{"drySha":"` + strings.Repeat("a", 40) + `"}`)
		tip := commitFile("version.txt", "A\n", "back to A")
		mustGit(workDir, "push", "-u", "origin", "environment/development")

		g := newOps()
		Expect(g.FetchBranch(GinkgoT().Context(), "environment/development")).To(Succeed())
		gate, err := g.RestoreBlockState(GinkgoT().Context(), tip, "environment/development", "", "")
		Expect(err).NotTo(HaveOccurred())
		Expect(gate.IsRestore).To(BeTrue())
		Expect(gate.BlockedDryShas).To(Equal([]string{bDry}))
	})

	// The status fields the blocked dry SHAs go into only accept a full SHA. A value that is not one would
	// get the whole ChangeTransferPolicy status update rejected while the rollback is in force.
	It("RestoreBlockState leaves out a dry SHA that is not a full commit SHA", func() {
		mustGit(workDir, "checkout", "-b", "environment/development")
		writeDry := func(content string) {
			Expect(os.WriteFile(filepath.Join(workDir, "hydrator.metadata"), []byte(content), 0o644)).To(Succeed())
			mustGit(workDir, "add", "hydrator.metadata")
		}
		writeDry(`{"drySha":"` + strings.Repeat("a", 40) + `"}`)
		commitFile("version.txt", "A\n", "A")
		bDry := strings.Repeat("b", 40)
		writeDry(`{"drySha":"` + bDry + `"}`)
		commitFile("version.txt", "B\n", "B")
		writeDry(`{"drySha":"not-a-sha"}`)
		commitFile("version.txt", "C\n", "C with a dry SHA that is not a SHA")
		writeDry(`{"drySha":"` + bDry + `"}`)
		commitFile("version.txt", "B\n", "back to B")
		writeDry(`{"drySha":"` + strings.Repeat("a", 40) + `"}`)
		tip := commitFile("version.txt", "A\n", "back to A")
		mustGit(workDir, "push", "-u", "origin", "environment/development")

		g := newOps()
		Expect(g.FetchBranch(GinkgoT().Context(), "environment/development")).To(Succeed())
		gate, err := g.RestoreBlockState(GinkgoT().Context(), tip, "environment/development", "", "")
		Expect(err).NotTo(HaveOccurred())
		Expect(gate.IsRestore).To(BeTrue())
		Expect(gate.BlockedDrySha).To(Equal(bDry))
		Expect(gate.BlockedDryShas).To(Equal([]string{bDry}))
	})

	It("RestoreBlockState leaves the newest blocked dry SHA empty when it is not a full commit SHA", func() {
		mustGit(workDir, "checkout", "-b", "environment/development")
		writeDry := func(content string) {
			Expect(os.WriteFile(filepath.Join(workDir, "hydrator.metadata"), []byte(content), 0o644)).To(Succeed())
			mustGit(workDir, "add", "hydrator.metadata")
		}
		writeDry(`{"drySha":"` + strings.Repeat("a", 40) + `"}`)
		commitFile("version.txt", "A\n", "A")
		writeDry(`{"drySha":"not-a-sha"}`)
		commitFile("version.txt", "B\n", "B with a dry SHA that is not a SHA")
		writeDry(`{"drySha":"` + strings.Repeat("a", 40) + `"}`)
		tip := commitFile("version.txt", "A\n", "back to A")
		mustGit(workDir, "push", "-u", "origin", "environment/development")

		g := newOps()
		Expect(g.FetchBranch(GinkgoT().Context(), "environment/development")).To(Succeed())
		gate, err := g.RestoreBlockState(GinkgoT().Context(), tip, "environment/development", "", "")
		Expect(err).NotTo(HaveOccurred())
		Expect(gate.IsRestore).To(BeTrue())
		Expect(gate.BlockedDrySha).To(BeEmpty())
		Expect(gate.BlockedDryShas).To(BeEmpty())
	})

	// The restore is already on the branch when the dry SHA it moved off of is looked up. The lookup only
	// fills an informational field, so its failure must not keep the caller from recording the restore.
	It("reports a restore that is in place when the version it moved off of cannot be read", func() {
		v1 := commitFile("version.txt", "v1\n", "version v1")
		mustGit(workDir, "branch", "-M", "environment/development")
		mustGit(workDir, "push", "-u", "origin", "environment/development")

		Expect(os.WriteFile(filepath.Join(workDir, "hydrator.metadata"), []byte(`{"drySha":"5555555555555555555555555555555555555555"}`), 0o644)).To(Succeed())
		mustGit(workDir, "add", "hydrator.metadata")
		v2 := commitFile("version.txt", "v2\n", "version v2")
		mustGit(workDir, "push", "origin", "HEAD:refs/heads/environment/development")

		// Lets the clone be the blob-less partial clone it is against a real SCM, so the blob is fetched
		// on demand and not with the branch.
		mustGit(tempRepoDir, "config", "uploadpack.allowFilter", "true")
		g := newOps()
		restored, err := g.RestoreActiveBranch(GinkgoT().Context(), "environment/development", "", v1)
		Expect(err).NotTo(HaveOccurred())
		Expect(restored.BlockedDrySha).To(Equal("5555555555555555555555555555555555555555"))

		By("Removing the hydrator.metadata blob from the remote, so a fresh partial clone cannot fetch it")
		blob := strings.TrimSpace(mustGit(workDir, "rev-parse", v2+":hydrator.metadata"))
		Expect(os.Remove(filepath.Join(tempRepoDir, "objects", blob[:2], blob[2:]))).To(Succeed())
		Expect(g.RemoveClone()).To(Succeed())

		again, err := newOps().RestoreActiveBranch(GinkgoT().Context(), "environment/development", "", v1)
		Expect(err).NotTo(HaveOccurred())
		Expect(again.ActiveSha).To(Equal(restored.ActiveSha))
		Expect(again.BlockedDrySha).To(BeEmpty())
	})

	It("refuses a restore of a tip that already carries Promoter-restore-unblocked-at", func() {
		v1 := commitFile("version.txt", "v1\n", "version v1")
		mustGit(workDir, "branch", "-M", "environment/development")
		mustGit(workDir, "push", "-u", "origin", "environment/development")

		Expect(os.WriteFile(filepath.Join(workDir, "hydrator.metadata"), []byte(`{"drySha":"5555555555555555555555555555555555555555"}`), 0o644)).To(Succeed())
		mustGit(workDir, "add", "hydrator.metadata")
		commitFile("version.txt", "v2\n", "version v2")
		mustGit(workDir, "push", "origin", "HEAD:refs/heads/environment/development")

		g := newOps()
		restored, err := g.RestoreActiveBranch(GinkgoT().Context(), "environment/development", "", v1)
		Expect(err).NotTo(HaveOccurred())
		_, err = g.UnblockRestore(GinkgoT().Context(), restored.ActiveSha, "", time.Date(2024, 9, 1, 0, 0, 0, 0, time.UTC))
		Expect(err).NotTo(HaveOccurred())

		// The tip is already this restore and the previous RestoreActiveCommit was released.
		// A new restore of the same target is refused, and the unblock trailer stays on the note.
		_, err = g.RestoreActiveBranch(GinkgoT().Context(), "environment/development", "", v1)
		var released *git.RestoreAlreadyReleasedError
		Expect(errors.As(err, &released)).To(BeTrue())
		Expect(released.RestoreSha).To(Equal(restored.ActiveSha))
		Expect(released.TargetSha).To(Equal(v1))
		Expect(strings.TrimSpace(mustGit(tempRepoDir, "rev-parse", "refs/heads/environment/development"))).To(Equal(restored.ActiveSha))

		Expect(g.FetchNotes(GinkgoT().Context())).To(Succeed())
		got, err := g.GetHistoryNote(GinkgoT().Context(), restored.ActiveSha)
		Expect(err).NotTo(HaveOccurred())
		Expect(got[constants.TrailerRestoreUnblockedAt]).To(Equal([]string{"2024-09-01T00:00:00Z"}))
		Expect(got[constants.TrailerRestoredFrom]).To(Equal([]string{v1}))

		gate, err := g.RestoreBlockState(GinkgoT().Context(), restored.ActiveSha, "environment/development", "", "")
		Expect(err).NotTo(HaveOccurred())
		Expect(gate.IsRestore).To(BeTrue())
		Expect(gate.Unblocked).To(BeTrue())
	})

	It("blocks and unblocks when restore and unblock are done only with git commands", func() {
		v1 := commitFile("version.txt", "v1\n", "version v1")
		mustGit(workDir, "branch", "-M", "environment/development")
		mustGit(workDir, "push", "-u", "origin", "environment/development")

		activeDry := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		Expect(os.WriteFile(filepath.Join(workDir, "hydrator.metadata"), []byte(`{"drySha":"`+activeDry+`"}`), 0o644)).To(Succeed())
		mustGit(workDir, "add", "hydrator.metadata")
		commitFile("version.txt", "v2\n", "version v2")
		mustGit(workDir, "push", "origin", "HEAD:refs/heads/environment/development")

		mustGit(workDir, "fetch", "origin", "environment/development")
		activeTip := strings.TrimSpace(mustGit(workDir, "rev-parse", "origin/environment/development"))
		tree := strings.TrimSpace(mustGit(workDir, "rev-parse", v1+"^{tree}"))
		message := "Restore environment/development to " + v1[:7] + "\n\n" + constants.TrailerRestoredFrom + ": " + v1 + "\n"
		restoreSha := strings.TrimSpace(mustGit(workDir, "commit-tree", tree, "-p", activeTip, "-m", message))

		notePayload, err := json.Marshal(map[string][]string{constants.TrailerRestoredFrom: {v1}})
		Expect(err).NotTo(HaveOccurred())
		mustGit(workDir, "notes", "--ref="+git.PromoterHistoryNotesRef, "add", "-f", "-m", string(notePayload), restoreSha)
		mustGit(workDir, "push", "origin", git.PromoterHistoryNotesRef+":"+git.PromoterHistoryNotesRef)
		mustGit(workDir, "push", "--force-with-lease=refs/heads/environment/development:"+activeTip, "origin", restoreSha+":refs/heads/environment/development")

		g := newOps()
		Expect(g.FetchNotes(GinkgoT().Context())).To(Succeed())
		gate, err := g.RestoreBlockState(GinkgoT().Context(), restoreSha, "environment/development", "", "")
		Expect(err).NotTo(HaveOccurred())
		Expect(gate).To(Equal(git.RestoreBlock{IsRestore: true, Marked: true, RestoredFrom: v1, RestoreSha: restoreSha, BlockedDrySha: activeDry, BlockedDryShas: []string{activeDry}}))

		unblockPayload, err := json.Marshal(map[string][]string{
			constants.TrailerRestoredFrom:       {v1},
			constants.TrailerRestoreUnblockedAt: {"2024-10-02T18:00:00Z"},
		})
		Expect(err).NotTo(HaveOccurred())
		mustGit(workDir, "fetch", "origin", "+"+git.PromoterHistoryNotesRef+":"+git.PromoterHistoryNotesRef)
		mustGit(workDir, "notes", "--ref="+git.PromoterHistoryNotesRef, "add", "-f", "-m", string(unblockPayload), restoreSha)
		mustGit(workDir, "push", "origin", git.PromoterHistoryNotesRef+":"+git.PromoterHistoryNotesRef)

		Expect(g.FetchNotes(GinkgoT().Context())).To(Succeed())
		gate, err = g.RestoreBlockState(GinkgoT().Context(), restoreSha, "environment/development", "", "")
		Expect(err).NotTo(HaveOccurred())
		Expect(gate).To(Equal(git.RestoreBlock{IsRestore: true, Marked: true, RestoredFrom: v1, RestoreSha: restoreSha, Unblocked: true, UnblockedAt: time.Date(2024, 10, 2, 18, 0, 0, 0, time.UTC), BlockedDrySha: activeDry, BlockedDryShas: []string{activeDry}}))
	})
})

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
		block, err := g.RestoreBlockState(GinkgoT().Context(), sha, "environment/development", activePath, "")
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
		return git.RestoreBlock{IsRestore: true, Marked: true, RestoredFrom: first, RestoreSha: restored.ActiveSha, BlockedDrySha: dryOneV2, BlockedDryShas: []string{dryOneV2}}
	}

	It("reports the restore only for the path it changed", func() {
		Expect(state(restored.ActiveSha, appOne)).To(Equal(inForce()))
		Expect(state(restored.ActiveSha, appTwo)).To(Equal(git.RestoreBlock{}))
	})

	It("does not report another path's restore for a path that was never on the branch", func() {
		// A new application's first promotion must not be held by the restore at the tip.
		const appThree = "apps/app-three"
		Expect(state(restored.ActiveSha, appThree)).To(Equal(git.RestoreBlock{}))

		By("Leaving other commits on top of the restore")
		later := commitApp(appTwo, dryTwoV3)
		pushTip(later)
		Expect(state(later, appThree)).To(Equal(git.RestoreBlock{}))
		Expect(state(later, appOne)).To(Equal(inForce()))
	})

	It("does not report a restore for a path that is unchanged since the restore target", func() {
		// Application two is on the same version at the restore target and at the tip, so its content
		// matches the target's although the restore never touched it.
		target := commitApp(appOne, dryOneV2)
		pushTip(commitApp(appOne, dryOneV3))

		again, err := g.RestoreActiveBranch(GinkgoT().Context(), branch, appOne, target)
		Expect(err).NotTo(HaveOccurred())
		Expect(again.BlockedDrySha).To(Equal(dryOneV3))
		Expect(g.FetchNotes(GinkgoT().Context())).To(Succeed())

		one := state(again.ActiveSha, appOne)
		Expect(one.IsRestore).To(BeTrue())
		Expect(one.RestoreSha).To(Equal(again.ActiveSha))
		Expect(one.RestoredFrom).To(Equal(target))
		Expect(state(again.ActiveSha, appTwo)).To(Equal(git.RestoreBlock{}))
	})

	Describe("when one commit written outside Promoter changes both paths", func() {
		// commitBoth commits a version of each application in one commit.
		commitBoth := func(dryOne, dryTwo, message string) string {
			GinkgoHelper()
			writeApp(appOne, dryOne)
			writeApp(appTwo, dryTwo)
			mustGit(workDir, "commit", "-q", "-m", message)
			return strings.TrimSpace(mustGit(workDir, "rev-parse", "HEAD"))
		}

		It("holds only the path it rolled back once that rollback is marked", func() {
			commitApp(appOne, dryOneV3)
			mixed := commitBoth(dryOneV1, dryTwoV3, "Roll application one back and move application two forward")
			pushTip(mixed)
			Expect(state(mixed, appTwo)).To(Equal(git.RestoreBlock{}))

			one := state(mixed, appOne)
			Expect(one.IsRestore).To(BeTrue())
			Expect(one.Marked).To(BeFalse())
			Expect(g.WriteRestoreNote(GinkgoT().Context(), one.RestoreSha, one.RestoredFrom)).To(Succeed())
			Expect(g.FetchNotes(GinkgoT().Context())).To(Succeed())

			one.Marked = true
			Expect(state(mixed, appOne)).To(Equal(one))
			Expect(state(mixed, appTwo)).To(Equal(git.RestoreBlock{}))
		})

		It("does not hold the other path when backfill marks the commit later", func() {
			commitApp(appOne, dryOneV2)
			mixed := commitBoth(dryOneV1, dryTwoV3, "Roll application one back and move application two forward")
			// Application one has moved on. The commit is still the latest that changed application two.
			later := commitApp(appOne, dryOneV3)
			pushTip(later)

			marked, err := g.BackfillRestoreNotes(GinkgoT().Context(), later, branch, appOne)
			Expect(err).NotTo(HaveOccurred())
			Expect(marked).To(BeNumerically(">", 0))
			Expect(g.FetchNotes(GinkgoT().Context())).To(Succeed())
			isRestore, err := g.CommitIsRestore(GinkgoT().Context(), mixed)
			Expect(err).NotTo(HaveOccurred())
			Expect(isRestore).To(BeTrue(), "backfill has to mark the commit for this spec to test anything")

			Expect(state(later, appOne)).To(Equal(git.RestoreBlock{}))
			Expect(state(later, appTwo)).To(Equal(git.RestoreBlock{}))
		})

		It("holds both paths, and marks the commit once, when it puts them back from different commits", func() {
			const (
				dryOneV4 = "4444444444444444444444444444444444444444"
				dryTwoV4 = "dddddddddddddddddddddddddddddddddddddddd"
			)
			sourceOne := commitBoth(dryOneV3, dryTwoV1, "one v3, two v1")
			sourceTwo := commitBoth(dryOneV2, dryTwoV3, "one v2, two v3")
			commitBoth(dryOneV4, dryTwoV4, "one v4, two v4")
			back := commitBoth(dryOneV3, dryTwoV3, "Put both back")
			pushTip(back)

			one := state(back, appOne)
			Expect(one.IsRestore).To(BeTrue())
			Expect(one.RestoredFrom).To(Equal(sourceOne))
			Expect(g.WriteRestoreNote(GinkgoT().Context(), one.RestoreSha, one.RestoredFrom)).To(Succeed())
			Expect(g.FetchNotes(GinkgoT().Context())).To(Succeed())

			// Marked for both, or each policy would replace the other's note on every reconcile.
			for activePath, source := range map[string]string{appOne: sourceOne, appTwo: sourceTwo} {
				block := state(back, activePath)
				Expect(block.IsRestore).To(BeTrue(), activePath)
				Expect(block.Unblocked).To(BeFalse(), activePath)
				Expect(block.Marked).To(BeTrue(), activePath)
				Expect(block.RestoredFrom).To(Equal(source), activePath)
			}
			Expect(state(back, appTwo).BlockedDrySha).To(Equal(dryTwoV4))
		})
	})

	It("holds a path restored to a commit from before it was on the branch", func() {
		const (
			appThree = "apps/app-three"
			dryThree = "9999999999999999999999999999999999999999"
		)
		pushTip(commitApp(appThree, dryThree))
		removed, err := g.RestoreActiveBranch(GinkgoT().Context(), branch, appThree, first)
		Expect(err).NotTo(HaveOccurred())
		Expect(g.FetchNotes(GinkgoT().Context())).To(Succeed())
		held := git.RestoreBlock{IsRestore: true, Marked: true, RestoredFrom: first, RestoreSha: removed.ActiveSha, BlockedDrySha: dryThree, BlockedDryShas: []string{dryThree}}
		Expect(state(removed.ActiveSha, appThree)).To(Equal(held))
		Expect(state(removed.ActiveSha, appTwo)).To(Equal(git.RestoreBlock{}))

		By("Promoting another application on top of the restore")
		checkoutTip()
		later := commitApp(appTwo, dryTwoV3)
		pushTip(later)
		Expect(state(later, appThree)).To(Equal(held))
	})

	It("reports a restore written as an empty commit for every path whose content matches", func() {
		// An empty commit names no path, so it restores each path that has the target's content.
		mustGit(workDir, "commit", "-q", "--allow-empty", "-m", "Restore by hand\n\n"+constants.TrailerRestoredFrom+": "+restored.ActiveSha)
		empty := strings.TrimSpace(mustGit(workDir, "rev-parse", "HEAD"))
		pushTip(empty)

		for _, activePath := range []string{appOne, appTwo} {
			block := state(empty, activePath)
			Expect(block.IsRestore).To(BeTrue(), activePath)
			Expect(block.RestoreSha).To(Equal(empty), activePath)
		}
	})

	Describe("with more commits for another path than the detection walk compares", func() {
		const (
			dryOneV4 = "4444444444444444444444444444444444444444"
			dryOneV5 = "5555555555555555555555555555555555555555"
			dryOneV6 = "6666666666666666666666666666666666666666"
		)

		// otherAppCommits lands more commits for application two than detectRollback walks.
		otherAppCommits := func() {
			GinkgoHelper()
			for i := range 101 {
				commitApp(appTwo, fmt.Sprintf("%040x", 0xd00000+i))
			}
		}

		It("keeps the version an earlier restore moved off of blocked", func() {
			a := commitApp(appOne, dryOneV4)
			b := commitApp(appOne, dryOneV5)
			pushTip(commitApp(appOne, dryOneV6))

			_, err := g.RestoreActiveBranch(GinkgoT().Context(), branch, appOne, b)
			Expect(err).NotTo(HaveOccurred())
			checkoutTip()
			otherAppCommits()
			pushTip(strings.TrimSpace(mustGit(workDir, "rev-parse", "HEAD")))

			again, err := g.RestoreActiveBranch(GinkgoT().Context(), branch, appOne, a)
			Expect(err).NotTo(HaveOccurred())
			Expect(g.FetchNotes(GinkgoT().Context())).To(Succeed())

			block := state(again.ActiveSha, appOne)
			Expect(block.IsRestore).To(BeTrue())
			Expect(block.RestoreSha).To(Equal(again.ActiveSha))
			Expect(block.BlockedDryShas).To(Equal([]string{dryOneV5, dryOneV6}))
		})

		It("recognizes a rollback that does not carry the marker", func() {
			a := commitApp(appOne, dryOneV4)
			commitApp(appOne, dryOneV5)
			otherAppCommits()
			writeApp(appOne, dryOneV4)
			mustGit(workDir, "commit", "-q", "-m", "Revert app-one by hand")
			revert := strings.TrimSpace(mustGit(workDir, "rev-parse", "HEAD"))
			pushTip(revert)

			block := state(revert, appOne)
			Expect(block.IsRestore).To(BeTrue())
			Expect(block.Marked).To(BeFalse())
			Expect(block.RestoreSha).To(Equal(revert))
			Expect(block.RestoredFrom).To(Equal(a))
			Expect(block.BlockedDryShas).To(Equal([]string{dryOneV5}))
		})
	})

	It("recognizes a rollback at a path whose name reads as pathspec magic", func() {
		const (
			magicPath = ":(glob)app"
			dryV1     = "7777777777777777777777777777777777777777"
			dryV2     = "8888888888888888888888888888888888888888"
		)
		target := commitApp(magicPath, dryV1)
		commitApp(magicPath, dryV2)
		writeApp(magicPath, dryV1)
		mustGit(workDir, "commit", "-q", "-m", "Revert by hand")
		revert := strings.TrimSpace(mustGit(workDir, "rev-parse", "HEAD"))
		pushTip(revert)

		block := state(revert, magicPath)
		Expect(block.IsRestore).To(BeTrue())
		Expect(block.RestoreSha).To(Equal(revert))
		Expect(block.RestoredFrom).To(Equal(target))
		Expect(block.BlockedDryShas).To(Equal([]string{dryV2}))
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

	It("does not report a restore whose content a merge left out of the active branch", func() {
		// Application one moved on to a new version on a line that does not contain the restore, and a
		// merge that keeps that line's content (git merge -s ours) then brought the restore commit into
		// the history. The restore is reachable from the tip, but what it restored never became live.
		mustGit(workDir, "checkout", "-q", "-b", "next", restored.ActiveSha+"^")
		kept := commitApp(appOne, dryOneV3)
		tree := strings.TrimSpace(mustGit(workDir, "rev-parse", kept+"^{tree}"))
		merge := strings.TrimSpace(mustGit(workDir, "commit-tree", tree, "-p", kept, "-p", restored.ActiveSha, "-m", "Merge the active branch, keeping ours"))
		pushTip(merge)

		Expect(state(merge, appOne)).To(Equal(git.RestoreBlock{}))
		Expect(state(merge, appTwo)).To(Equal(git.RestoreBlock{}))
	})

	It("keeps the restore in force when both parents of a fast-forwarded merge match it at its path", func() {
		// The proposed branch was cut while application one was still on the version it is restored
		// to, so the resolution's parents [proposed, restore] agree at appOne. Git's default history
		// simplification then follows the first parent and never reaches the restore.
		mustGit(workDir, "checkout", "-q", "-b", "next", first)
		proposed := commitApp(appTwo, dryTwoV3)
		mustGit(workDir, "checkout", "-q", branch)
		writeApp(appTwo, dryTwoV3)
		tree := strings.TrimSpace(mustGit(workDir, "write-tree"))
		resolved := strings.TrimSpace(mustGit(workDir, "commit-tree", tree, "-p", proposed, "-p", restored.ActiveSha, "-m", "Resolve conflicts for "+appTwo))
		Expect(mustGit(workDir, "diff", "--quiet", proposed, restored.ActiveSha, "--", appOne)).To(BeEmpty(), "both parents must match at appOne")
		pushTip(resolved)

		Expect(state(resolved, appOne)).To(Equal(inForce()))
		Expect(state(resolved, appTwo)).To(Equal(git.RestoreBlock{}))
	})

	It("keeps the restore in force under a merge that only carries its path over from a parent", func() {
		// Both branches start after the restore. The proposed side changes appOne, and the
		// resolution [proposed, active] keeps the active side's appOne, which is still the restore's.
		mustGit(workDir, "checkout", "-q", "-b", "next", restored.ActiveSha)
		proposed := commitApp(appOne, dryOneV3)
		mustGit(workDir, "checkout", "-q", branch)
		active := commitApp(appTwo, dryTwoV3)
		tree := strings.TrimSpace(mustGit(workDir, "write-tree"))
		resolved := strings.TrimSpace(mustGit(workDir, "commit-tree", tree, "-p", proposed, "-p", active, "-m", "Resolve conflicts for "+appTwo))
		pushTip(resolved)

		Expect(state(resolved, appOne)).To(Equal(inForce()))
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
		wrote, err := g.UnblockRestore(GinkgoT().Context(), restored.ActiveSha, "", time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC))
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

var _ = Describe("rollbackFromHistory", func() {
	// commits are named after their content so a row reads as the first-parent walk, newest first.
	walk := func(contents ...string) ([]string, []string) {
		commits := make([]string, len(contents))
		for i, c := range contents {
			commits[i] = fmt.Sprintf("%s@%d", c, i)
		}
		return commits, contents
	}

	DescribeTable("decides from the order states first appeared",
		func(contents []string, wantFound bool, wantRestoredFrom string, wantMovedOff []string) {
			commits, ids := walk(contents...)
			rollback, found, err := git.RollbackFromHistory(commits, ids)
			Expect(err).NotTo(HaveOccurred())
			Expect(found).To(Equal(wantFound))
			Expect(rollback.RestoredFrom).To(Equal(wantRestoredFrom))
			Expect(rollback.RolledBackFrom).To(Equal(wantMovedOff))
		},
		Entry("forward promotion", []string{"B", "A"}, false, "", nil),
		Entry("A>B>A", []string{"A", "B", "A"}, true, "A@2", []string{"B@1"}),
		Entry("A>B>C>A", []string{"A", "C", "B", "A"}, true, "A@3", []string{"C@1"}),
		Entry("A>B>A>B puts B back, which is not a rollback", []string{"B", "A", "B", "A"}, false, "B@2", nil),
		Entry("A>B>A>B>A rolls back again", []string{"A", "B", "A", "B", "A"}, true, "A@2", []string{"B@1"}),
		Entry("A>B>C>A>B puts B back but keeps C rolled back", []string{"B", "A", "C", "B", "A"}, true, "B@3", []string{"C@2"}),
		Entry("A>B>C>B>A>C puts C back, which is not a rollback", []string{"C", "A", "B", "C", "B", "A"}, false, "C@3", nil),
		Entry("rolling back twice keeps both versions moved off", []string{"A", "B", "C", "B", "A"}, true, "A@4", []string{"B@1", "C@2"}),
		Entry("A>B>C>A>B>A keeps C rolled back after B is put back and rolled back again", []string{"A", "B", "A", "C", "B", "A"}, true, "A@2", []string{"B@1", "C@3"}),
		Entry("A>B>C>D>B>C>A keeps every newer version rolled back", []string{"A", "C", "B", "D", "C", "B", "A"}, true, "A@6", []string{"C@1", "B@2", "D@3"}),
		Entry("A>B>A>C>A drops B once the promotion of C followed its rollback", []string{"A", "C", "A", "B", "A"}, true, "A@2", []string{"C@1"}),
		Entry("a commit that does not change content stays part of the rollback", []string{"A", "A", "B", "A"}, true, "A@3", []string{"B@2"}),
		Entry("only one state", []string{"A", "A"}, false, "", nil),
		Entry("missing subtree ends the walk", []string{"A", "B", "", "A"}, false, "", nil),
		Entry("missing subtree at the tip", []string{"", "B", "A"}, false, "", nil),
		Entry("rollback found before the walk ends", []string{"A", "B", "A", ""}, true, "A@2", []string{"B@1"}),
	)

	DescribeTable("finds every commit below the tip that put earlier content back",
		func(contents []string, want [][2]string) {
			commits, ids := walk(contents...)
			found, err := git.RestoresInWindow(commits, ids)
			Expect(err).NotTo(HaveOccurred())
			if want == nil {
				Expect(found).To(BeEmpty())
				return
			}
			Expect(found).To(Equal(want))
		},
		Entry("nothing put back", []string{"C", "B", "A"}, nil),
		Entry("a rollback below the tip", []string{"C", "A", "B", "A"}, [][2]string{{"A@1", "A@3"}}),
		Entry("the tip itself is left out", []string{"A", "B", "A"}, nil),
		Entry("commits under the tip that left its content alone are left out", []string{"A", "A", "B", "A"}, nil),
		Entry("a rollback and a forward move below the tip", []string{"D", "B", "A", "B", "A"}, [][2]string{{"B@1", "B@3"}, {"A@2", "A@4"}}),
		Entry("missing subtree ends the walk", []string{"C", "A", "", "A"}, nil),
	)

	It("reports a bug when the content IDs do not line up with the commits", func() {
		_, _, err := git.RollbackFromHistory([]string{"a", "b"}, []string{"x"})
		Expect(err).To(MatchError(ContainSubstring("please report a bug")))
	})
})
