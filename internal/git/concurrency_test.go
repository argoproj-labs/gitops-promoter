package git_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/git"
)

// These specs guard against the races described in gitops-promoter#1495. Each goroutine models a
// distinct owner (its own identity) that targets the same repo + activeBranch. Every identity shares
// the repository's one on-disk clone but has its own refs in it, so concurrent reconciles never move
// each other's refs. The specs assert the invariants this guarantees: one healthy repository, refs
// only in the identities' own namespaces, and consistent reads. They would fail if an identity wrote
// a shared ref (for example refs/remotes/origin/*, a public notes ref, FETCH_HEAD or a tag).
var _ = Describe("Concurrency (gitops-promoter#1495)", func() {
	var (
		s   *sharedRepo
		ctx context.Context
	)

	BeforeEach(func() {
		s = buildConflictRepo()
		ctx = context.Background()
	})

	It("creates one clone for identities that clone the same repository at once", func() {
		const identities = 8
		envs := make([]*git.EnvironmentOperations, identities)
		for i := range envs {
			envs[i] = s.newEnv(fmt.Sprintf("ChangeTransferPolicy/tenant-%d/ctp", i))
		}
		DeferCleanup(func() { Expect(envs[0].RemoveClone()).To(Succeed()) })

		// Comparing paths alone would pass if every identity made a clone and the last one replaced the
		// registry entry, so count the git init commands as well.
		initsBefore := git.Stats()["init"].Count
		errs := runConcurrently(identities, func(i int) error { return envs[i].CloneRepo(ctx) })
		for i, err := range errs {
			Expect(err).NotTo(HaveOccurred(), "identity %d clone", i)
		}
		Expect(git.Stats()["init"].Count-initsBefore).To(BeEquivalentTo(1), "clones initialized")
		for i, env := range envs {
			Expect(env.ClonePath()).To(Equal(envs[0].ClonePath()), "identity %d", i)
		}
		Expect(envs[0].ClonePath()).NotTo(BeEmpty())
	})

	// Heavy case: multiple CTPs reconciling against the same repo + activeBranch, each with its own
	// proposed branch (so pushes target different remote refs and there is no remote-push contention).
	// The concurrent fetches, merges and pushes all run in the one shared clone.
	It("keeps the shared clone healthy under concurrent merges, with refs only in each identity's namespace", func() {
		const (
			goroutines = 8
			iterations = 3
		)

		// Each goroutine is a distinct CTP: its own identity and its own proposed branch. Create the
		// branches, then clone once so the concurrent phase exercises only merge races.
		proposedBranches := make([]string, goroutines)
		for i := range proposedBranches {
			branch := fmt.Sprintf("proposed-%d", i)
			s.addProposedBranch(branch)
			proposedBranches[i] = branch
		}
		envs := make([]*git.EnvironmentOperations, goroutines)
		for i := range envs {
			envs[i] = s.newEnv(fmt.Sprintf("ChangeTransferPolicy/tenant-%d/ctp", i))
			Expect(envs[i].CloneRepo(ctx)).To(Succeed())
		}
		DeferCleanup(func() { Expect(envs[0].RemoveClone()).To(Succeed()) })

		errs := runConcurrently(goroutines, func(i int) error {
			env := envs[i]
			proposed := proposedBranches[i]
			for range iterations {
				if err := env.FetchNotes(ctx); err != nil {
					return fmt.Errorf("fetch notes: %w", err)
				}
				if _, err := env.GetBranchSha(ctx, proposed, ""); err != nil {
					return fmt.Errorf("get proposed shas: %w", err)
				}
				if _, err := env.GetBranchSha(ctx, s.active, ""); err != nil {
					return fmt.Errorf("get active shas: %w", err)
				}
				if err := env.MergeWithOursStrategy(ctx, proposed, s.active); err != nil {
					return fmt.Errorf("merge: %w", err)
				}
			}
			return nil
		})
		for i, err := range errs {
			Expect(err).NotTo(HaveOccurred(), "goroutine %d reconcile", i)
		}

		path := envs[0].ClonePath()
		Expect(path).NotTo(BeEmpty())
		for i, env := range envs {
			Expect(env.ClonePath()).To(Equal(path), "CTP %d uses another clone", i)
		}
		assertHealthy(path)

		By("Finding only the identities' own refs, and no FETCH_HEAD")
		Expect(filepath.Join(path, "FETCH_HEAD")).NotTo(BeAnExistingFile())
		allowed := map[string]bool{}
		for i, env := range envs {
			allowed[env.TrackingRef(proposedBranches[i])] = true
			allowed[env.TrackingRef(s.active)] = true
			allowed[env.LocalNotesRef(git.HydratorNotesRef)] = true
		}
		for _, ref := range strings.Fields(mustGit(path, "for-each-ref", "--format=%(refname)")) {
			Expect(allowed).To(HaveKey(ref), "unexpected ref in the shared clone")
		}
	})

	// Mixed-version read case: resolving the branch tip and reading hydrator.metadata for that tip
	// are separate git steps. If identities shared a tracking ref, another goroutine's fetch could
	// move it between those steps, returning a tip and dry SHA from different commits. Each identity
	// fetches into its own tracking ref, so every snapshot is self-consistent even as the remote
	// advances and other identities fetch into the same clone.
	//
	// Each commit publishes hydrator.metadata drySha "dry-proposed-<n>" alongside its tip SHA,
	// recorded in publishedPairs. The safe invariant: any (Hydrated, Dry) a reader observes must be
	// a pair that was actually published together.
	It("does not produce mixed-version reads while the remote advances", func() {
		const (
			readers    = 12
			iterations = 6
			writes     = 12
		)

		envs := make([]*git.EnvironmentOperations, readers)
		for i := range envs {
			envs[i] = s.newEnv(fmt.Sprintf("ChangeTransferPolicy/tenant-%d/ctp", i))
			Expect(envs[i].CloneRepo(ctx)).To(Succeed())
		}
		DeferCleanup(func() { Expect(envs[0].RemoveClone()).To(Succeed()) })

		var (
			mu             sync.Mutex
			publishedPairs = map[string]string{} // tip SHA -> drySha published with it
			violations     []string
		)
		record := func(sha, dry string) {
			mu.Lock()
			publishedPairs[sha] = dry
			mu.Unlock()
		}
		record(strings.TrimSpace(mustGit(s.workDir, "rev-parse", s.proposed)), "dry-proposed-0")

		start := make(chan struct{})
		var wg sync.WaitGroup
		var writerErr error
		readerErrs := make([]error, readers)

		// Writer: advance the proposed tip on the remote, recording each published pair.
		wg.Go(func() {
			<-start
			for n := 1; n <= writes; n++ {
				sha, err := s.advanceProposed(n)
				if err != nil {
					writerErr = err
					return
				}
				record(sha, fmt.Sprintf("dry-proposed-%d", n))
			}
		})

		// Readers: fetch and verify each GetBranchSha + GetShaMetadataFromFile snapshot is self-consistent.
		for i := range readers {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				<-start
				env := envs[i]
				for range iterations {
					if err := env.FetchNotes(ctx); err != nil {
						readerErrs[i] = err
						return
					}
					branchSha, err := env.GetBranchSha(ctx, s.proposed, "")
					if err != nil {
						readerErrs[i] = err
						return
					}
					if branchSha == "" {
						continue
					}
					metadata, err := env.GetShaMetadataFromFile(ctx, branchSha, "")
					if err != nil {
						readerErrs[i] = err
						return
					}
					mu.Lock()
					if wantDry, known := publishedPairs[branchSha]; known && metadata.Sha != wantDry {
						violations = append(violations, fmt.Sprintf(
							"reader %d torn read: tip %s reported Dry %q but was published with %q",
							i, branchSha, metadata.Sha, wantDry))
					}
					mu.Unlock()
				}
			}(i)
		}
		close(start)
		wg.Wait()

		Expect(writerErr).NotTo(HaveOccurred())
		for i, err := range readerErrs {
			Expect(err).NotTo(HaveOccurred(), "reader %d", i)
		}
		Expect(violations).To(BeEmpty())
		assertHealthy(envs[0].ClonePath())
	})
})

var _ = Describe("Shared clone isolation", func() {
	var (
		s   *sharedRepo
		ctx context.Context
	)

	BeforeEach(func() {
		s = buildConflictRepo()
		ctx = context.Background()
	})

	It("does not move another identity's tracking ref, and reuses the objects it fetched", func() {
		a := s.newEnv("ChangeTransferPolicy/default/a")
		b := s.newEnv("ChangeTransferPolicy/default/b")
		Expect(a.CloneRepo(ctx)).To(Succeed())
		Expect(b.CloneRepo(ctx)).To(Succeed())
		DeferCleanup(func() { Expect(a.RemoveClone()).To(Succeed()) })
		Expect(a.ClonePath()).To(Equal(b.ClonePath()))

		first, err := a.GetBranchSha(ctx, s.proposed, "")
		Expect(err).NotTo(HaveOccurred())
		second, err := s.advanceProposed(1)
		Expect(err).NotTo(HaveOccurred())

		got, err := b.GetBranchSha(ctx, s.proposed, "")
		Expect(err).NotTo(HaveOccurred())
		Expect(got).To(Equal(second))
		Expect(strings.TrimSpace(mustGit(a.ClonePath(), "rev-parse", a.TrackingRef(s.proposed)))).To(Equal(first),
			"b's fetch moved a's tracking ref")

		By("a fetching the tip b already has finds every object present")
		got, err = a.GetBranchSha(ctx, s.proposed, "")
		Expect(err).NotTo(HaveOccurred())
		Expect(got).To(Equal(second))
	})

	It("moves its tracking ref without fetching when another identity has fetched the remote tip", func() {
		a := s.newEnv("ChangeTransferPolicy/default/a")
		b := s.newEnv("ChangeTransferPolicy/default/b")
		Expect(a.CloneRepo(ctx)).To(Succeed())
		Expect(b.CloneRepo(ctx)).To(Succeed())
		DeferCleanup(func() { Expect(a.RemoveClone()).To(Succeed()) })
		_, err := b.GetBranchSha(ctx, s.proposed, "")
		Expect(err).NotTo(HaveOccurred())
		second, err := s.advanceProposed(1)
		Expect(err).NotTo(HaveOccurred())

		By("a fetching a tip no ref in the clone points at")
		Expect(a.SnapshotRemoteRefs(ctx, s.proposed)).To(Succeed())
		before := git.Stats()["fetch"].Count
		got, err := a.GetBranchSha(ctx, s.proposed, "")
		Expect(err).NotTo(HaveOccurred())
		Expect(got).To(Equal(second))
		Expect(git.Stats()["fetch"].Count).To(Equal(before + 1))

		By("b reusing it without a fetch")
		Expect(b.SnapshotRemoteRefs(ctx, s.proposed)).To(Succeed())
		before = git.Stats()["fetch"].Count
		got, err = b.GetBranchSha(ctx, s.proposed, "")
		Expect(err).NotTo(HaveOccurred())
		Expect(got).To(Equal(second))
		Expect(git.Stats()["fetch"].Count).To(Equal(before))
		Expect(strings.TrimSpace(mustGit(b.ClonePath(), "rev-parse", b.TrackingRef(s.proposed)))).To(Equal(second))

		By("the same for the history notes another identity has fetched")
		mustGit(s.workDir, "notes", "--ref="+git.PromoterHistoryNotesRef, "add", "-f", "-m", `{"Remote":["x"]}`, second)
		mustGit(s.workDir, "push", "-f", "origin", git.PromoterHistoryNotesRef+":"+git.PromoterHistoryNotesRef)
		Expect(a.SnapshotRemoteRefs(ctx, s.proposed)).To(Succeed())
		Expect(a.FetchNotes(ctx)).To(Succeed())
		Expect(b.SnapshotRemoteRefs(ctx, s.proposed)).To(Succeed())
		before = git.Stats()["fetch"].Count
		Expect(b.FetchNotes(ctx)).To(Succeed())
		Expect(git.Stats()["fetch"].Count).To(Equal(before))
		note, err := b.GetHistoryNote(ctx, second)
		Expect(err).NotTo(HaveOccurred())
		Expect(note).To(Equal(map[string][]string{"Remote": {"x"}}))
		assertHealthy(b.ClonePath())
	})

	It("keeps a note one identity added locally when another identity fetches notes", func() {
		a := s.newEnv("ChangeTransferPolicy/default/a")
		b := s.newEnv("ChangeTransferPolicy/default/b")
		Expect(a.CloneRepo(ctx)).To(Succeed())
		Expect(b.CloneRepo(ctx)).To(Succeed())
		DeferCleanup(func() { Expect(a.RemoveClone()).To(Succeed()) })

		baseSha := strings.TrimSpace(mustGit(s.workDir, "rev-parse", s.base))
		_, err := a.GetBranchSha(ctx, s.base, "")
		Expect(err).NotTo(HaveOccurred())
		Expect(a.FetchNotes(ctx)).To(Succeed())

		By("a adding a history note it has not pushed")
		path := a.ClonePath()
		mustGit(path, "notes", "--ref="+a.LocalNotesRef(git.PromoterHistoryNotesRef), "add", "-m", `{"Local":["a"]}`, baseSha)

		By("the remote's history notes moving, and b fetching them")
		mustGit(s.workDir, "notes", "--ref="+git.PromoterHistoryNotesRef, "add", "-f", "-m", `{"Remote":["x"]}`, baseSha)
		mustGit(s.workDir, "push", "-f", "origin", git.PromoterHistoryNotesRef+":"+git.PromoterHistoryNotesRef)
		Expect(b.FetchNotes(ctx)).To(Succeed())

		aNote, err := a.GetHistoryNote(ctx, baseSha)
		Expect(err).NotTo(HaveOccurred())
		Expect(aNote).To(Equal(map[string][]string{"Local": {"a"}}))
		bNote, err := b.GetHistoryNote(ctx, baseSha)
		Expect(err).NotTo(HaveOccurred())
		Expect(bNote).To(Equal(map[string][]string{"Remote": {"x"}}))
	})

	It("uses separate clones for the same URL through different SCM providers", func() {
		a := s.newEnv("ChangeTransferPolicy/default/a")
		otherRepo := s.repo.DeepCopy()
		otherRepo.Namespace = "tenant-b"
		otherRepo.Spec.ScmProviderRef.Name = "other-provider"
		b := git.NewEnvironmentOperations(otherRepo, s.gap, "ChangeTransferPolicy/tenant-b/a")
		Expect(a.CloneRepo(ctx)).To(Succeed())
		Expect(b.CloneRepo(ctx)).To(Succeed())
		DeferCleanup(func() {
			Expect(a.RemoveClone()).To(Succeed())
			Expect(b.RemoveClone()).To(Succeed())
		})
		Expect(a.ClonePath()).NotTo(Equal(b.ClonePath()))
	})

	It("works for an identity whose name ends in .lock", func() {
		env := s.newEnv("ChangeTransferPolicy/default/weird.lock")
		Expect(env.CloneRepo(ctx)).To(Succeed())
		DeferCleanup(func() { Expect(env.RemoveClone()).To(Succeed()) })

		sha, err := env.GetBranchSha(ctx, s.active, "")
		Expect(err).NotTo(HaveOccurred())
		Expect(env.FetchNotes(ctx)).To(Succeed())
		Expect(env.SetHistoryNote(ctx, sha, map[string][]string{"Key": {"value"}})).To(Succeed())
		note, err := env.GetHistoryNote(ctx, sha)
		Expect(err).NotTo(HaveOccurred())
		Expect(note).To(Equal(map[string][]string{"Key": {"value"}}))
	})

	It("releases only the identity's own refs", func() {
		a := s.newEnv("RestoreActiveCommit/default/a")
		b := s.newEnv("ChangeTransferPolicy/default/b")
		Expect(a.CloneRepo(ctx)).To(Succeed())
		Expect(b.CloneRepo(ctx)).To(Succeed())
		DeferCleanup(func() { Expect(a.RemoveClone()).To(Succeed()) })
		for _, env := range []*git.EnvironmentOperations{a, b} {
			_, err := env.GetBranchSha(ctx, s.active, "")
			Expect(err).NotTo(HaveOccurred())
			Expect(env.FetchNotes(ctx)).To(Succeed())
		}
		path := a.ClonePath()
		// Packed refs need packed-refs.lock to delete, the lock a killed git most often leaves behind.
		mustGit(path, "pack-refs", "--all")

		Expect(a.ReleaseRefs(ctx)).To(Succeed())
		refs := strings.Fields(mustGit(path, "for-each-ref", "--format=%(refname)"))
		Expect(refs).To(ConsistOf(b.TrackingRef(s.active), b.LocalNotesRef(git.HydratorNotesRef)))
		Expect(a.ReleaseRefs(ctx)).To(Succeed(), "releasing an identity with no refs is a no-op")

		By("a deleted ref no longer resolves for a, and a fetch brings it back")
		sha, err := a.GetBranchSha(ctx, s.active, "")
		Expect(err).NotTo(HaveOccurred())
		Expect(sha).To(Equal(strings.TrimSpace(mustGit(s.workDir, "rev-parse", s.active))))
	})

	It("removes a stale packed-refs.lock that a killed git left behind and carries on", func() {
		a := s.newEnv("RestoreActiveCommit/default/a")
		Expect(a.CloneRepo(ctx)).To(Succeed())
		DeferCleanup(func() { Expect(a.RemoveClone()).To(Succeed()) })
		_, err := a.GetBranchSha(ctx, s.active, "")
		Expect(err).NotTo(HaveOccurred())
		path := a.ClonePath()
		mustGit(path, "pack-refs", "--all")

		lock := filepath.Join(path, "packed-refs.lock")
		Expect(os.WriteFile(lock, nil, 0o644)).To(Succeed())
		old := time.Now().Add(-2 * time.Minute)
		Expect(os.Chtimes(lock, old, old)).To(Succeed())

		Expect(a.ReleaseRefs(ctx)).To(Succeed())
		Expect(lock).NotTo(BeAnExistingFile())
		Expect(strings.TrimSpace(mustGit(path, "for-each-ref"))).To(BeEmpty())
	})

	// Automatic gc is what keeps packs and loose refs in check in a clone many identities write to. A gc that
	// fails, here because git cannot write a bitmap for a partial clone, leaves gc.log behind, and git then
	// skips automatic gc until the log expires.
	It("lets gc repack the shared clone and pack every identity's refs", func() {
		// Without this the source ignores the blob:none filter and sends every blob, and the clone is not
		// the partial clone this spec is about.
		mustGit(s.bareRepo, "config", "uploadpack.allowFilter", "true")
		a := s.newEnv("ChangeTransferPolicy/default/a")
		b := s.newEnv("ChangeTransferPolicy/default/b")
		Expect(a.CloneRepo(ctx)).To(Succeed())
		Expect(b.CloneRepo(ctx)).To(Succeed())
		DeferCleanup(func() { Expect(a.RemoveClone()).To(Succeed()) })
		tips := make([]string, 0, 4)
		for _, env := range []*git.EnvironmentOperations{a, b} {
			for _, branch := range []string{s.active, s.proposed} {
				sha, err := env.GetBranchSha(ctx, branch, "")
				Expect(err).NotTo(HaveOccurred())
				tips = append(tips, sha)
			}
		}
		By("writing history notes on top of one written elsewhere, so the clone makes a commit whose parent it fetched")
		mustGit(s.workDir, "notes", "--ref="+git.PromoterHistoryNotesRef, "add", "-m", "{}", s.base)
		mustGit(s.workDir, "push", "origin", git.PromoterHistoryNotesRef+":"+git.PromoterHistoryNotesRef)
		Expect(a.SetHistoryNote(ctx, tips[0], map[string][]string{"k": {"1"}})).To(Succeed())
		Expect(b.SetHistoryNote(ctx, tips[1], map[string][]string{"k": {"2"}})).To(Succeed())
		path := a.ClonePath()
		blob := strings.TrimSpace(mustGit(s.workDir, "rev-parse", s.active+":apps/app-one/config.yaml"))
		Expect(gitObjectPresent(path, blob)).To(BeFalse(), "the clone holds a branch blob, so it is not blob-less")

		mustGit(path, "gc", "--quiet")
		Expect(filepath.Join(path, "gc.log")).NotTo(BeAnExistingFile())
		packs, err := filepath.Glob(filepath.Join(path, "objects", "pack", "*.pack"))
		Expect(err).NotTo(HaveOccurred())
		// A partial clone keeps what it fetched in a promisor pack, apart from the objects it made itself.
		Expect(len(packs)).To(BeNumerically("<=", 2))
		looseRefs, err := runGitCmd(path, "for-each-ref", "--format=%(refname)", "refs/")
		Expect(err).NotTo(HaveOccurred())
		for ref := range strings.SplitSeq(strings.TrimSpace(looseRefs), "\n") {
			Expect(filepath.Join(path, filepath.FromSlash(ref))).NotTo(BeAnExistingFile(), "ref %s is still loose", ref)
		}
		assertHealthy(path)
	})

	It("fetches a tip once when identities read it at the same time", func() {
		envs := make([]*git.EnvironmentOperations, 8)
		for i := range envs {
			envs[i] = s.newEnv(fmt.Sprintf("ChangeTransferPolicy/default/same-%d", i))
			Expect(envs[i].CloneRepo(ctx)).To(Succeed())
		}
		DeferCleanup(func() { Expect(envs[0].RemoveClone()).To(Succeed()) })
		for _, e := range envs {
			_, err := e.GetBranchSha(ctx, s.proposed, "")
			Expect(err).NotTo(HaveOccurred())
		}
		second, err := s.advanceProposed(1)
		Expect(err).NotTo(HaveOccurred())
		for _, e := range envs {
			Expect(e.SnapshotRemoteRefs(ctx, s.proposed)).To(Succeed())
		}

		before := git.Stats()["fetch"].Count
		start := make(chan struct{})
		var wg sync.WaitGroup
		got := make([]string, len(envs))
		errs := make([]error, len(envs))
		for i, e := range envs {
			wg.Go(func() {
				<-start
				got[i], errs[i] = e.GetBranchSha(ctx, s.proposed, "")
			})
		}
		close(start)
		wg.Wait()
		for i := range envs {
			Expect(errs[i]).NotTo(HaveOccurred())
			Expect(got[i]).To(Equal(second))
			Expect(strings.TrimSpace(mustGit(envs[i].ClonePath(), "rev-parse", envs[i].TrackingRef(s.proposed)))).To(Equal(second))
		}
		Expect(git.Stats()["fetch"].Count).To(Equal(before+1), "identities reading the same tip fetched it more than once")
		assertHealthy(envs[0].ClonePath())
	})

	It("fetches when the ref it would reuse has moved since", func() {
		a := s.newEnv("ChangeTransferPolicy/default/a")
		b := s.newEnv("ChangeTransferPolicy/default/b")
		Expect(a.CloneRepo(ctx)).To(Succeed())
		Expect(b.CloneRepo(ctx)).To(Succeed())
		DeferCleanup(func() { Expect(a.RemoveClone()).To(Succeed()) })
		first, err := b.GetBranchSha(ctx, s.proposed, "")
		Expect(err).NotTo(HaveOccurred())
		second, err := s.advanceProposed(1)
		Expect(err).NotTo(HaveOccurred())
		Expect(a.SnapshotRemoteRefs(ctx, s.proposed)).To(Succeed())
		_, err = a.GetBranchSha(ctx, s.proposed, "")
		Expect(err).NotTo(HaveOccurred())

		By("a's tracking ref moving away from the tip, outside GetBranchSha")
		mustGit(a.ClonePath(), "update-ref", a.TrackingRef(s.proposed), first)

		Expect(b.SnapshotRemoteRefs(ctx, s.proposed)).To(Succeed())
		before := git.Stats()["fetch"].Count
		got, err := b.GetBranchSha(ctx, s.proposed, "")
		Expect(err).NotTo(HaveOccurred())
		Expect(got).To(Equal(second))
		Expect(git.Stats()["fetch"].Count).To(Equal(before+1), "b reused a ref that no longer points at the tip")
		Expect(strings.TrimSpace(mustGit(b.ClonePath(), "rev-parse", b.TrackingRef(s.proposed)))).To(Equal(second))
		assertHealthy(b.ClonePath())
	})
})

var _ = Describe("History note writes", func() {
	var (
		s   *sharedRepo
		ctx context.Context
	)

	BeforeEach(func() {
		s = buildConflictRepo()
		ctx = context.Background()
	})

	// Every identity pushes the one remote history notes ref. Without batches, concurrent writers reject
	// each other's pushes and use up their retries. With them, nothing is rejected, and each identity reads
	// its own note afterwards without fetching.
	It("lets identities write history notes at once without rejecting each other's pushes", func() {
		const identities = 8
		envs := make([]*git.EnvironmentOperations, identities)
		shas := make([]string, identities)
		for i := range envs {
			branch := fmt.Sprintf("proposed-%d", i)
			s.addProposedBranch(branch)
			envs[i] = s.newEnv(fmt.Sprintf("ChangeTransferPolicy/default/ctp-%d", i))
			Expect(envs[i].CloneRepo(ctx)).To(Succeed())
			sha, err := envs[i].GetBranchSha(ctx, branch, "")
			Expect(err).NotTo(HaveOccurred())
			shas[i] = sha
		}
		DeferCleanup(func() { Expect(envs[0].RemoveClone()).To(Succeed()) })

		before := git.Stats()["push"]
		errs := runConcurrently(identities, func(i int) error {
			if err := envs[i].SetHistoryNote(ctx, shas[i], map[string][]string{"Writer": {strconv.Itoa(i)}}); err != nil {
				return fmt.Errorf("identity %d: %w", i, err)
			}
			return nil
		})
		for i, err := range errs {
			Expect(err).NotTo(HaveOccurred(), "identity %d", i)
		}
		after := git.Stats()["push"]
		Expect(after.Count-before.Count).To(BeNumerically("<=", identities), "a note was pushed more than once")
		Expect(after.Failures - before.Failures).To(BeZero())

		fetches := git.Stats()["fetch"].Count
		for i, sha := range shas {
			note := mustGit(s.bareRepo, "notes", "--ref="+git.PromoterHistoryNotesRef, "show", sha)
			Expect(strings.TrimSpace(note)).To(Equal(fmt.Sprintf(`{"Writer":["%d"]}`, i)))
			own, err := envs[i].GetHistoryNote(ctx, sha)
			Expect(err).NotTo(HaveOccurred())
			Expect(own).To(Equal(map[string][]string{"Writer": {strconv.Itoa(i)}}))
		}
		Expect(git.Stats()["fetch"].Count).To(Equal(fetches), "an identity fetched to read its own note")
		assertHealthy(envs[0].ClonePath())
	})

	It("reports a note as written when it was pushed but the identity's notes ref could not be moved", func() {
		envs := make([]*git.EnvironmentOperations, 3)
		shas := make([]string, len(envs))
		for i := range envs {
			branch := fmt.Sprintf("proposed-%d", i)
			s.addProposedBranch(branch)
			envs[i] = s.newEnv(fmt.Sprintf("ChangeTransferPolicy/default/ctp-%d", i))
			Expect(envs[i].CloneRepo(ctx)).To(Succeed())
			sha, err := envs[i].GetBranchSha(ctx, branch, "")
			Expect(err).NotTo(HaveOccurred())
			shas[i] = sha
		}
		DeferCleanup(func() { Expect(envs[0].RemoveClone()).To(Succeed()) })

		// A ref one level below envs[2]'s notes ref keeps git from creating that ref, so envs[2] cannot move it to
		// the notes commit envs[1]'s batch pushes.
		sum := sha256.Sum256([]byte("ChangeTransferPolicy/default/ctp-2"))
		blocker := "refs/notes/promoter/" + hex.EncodeToString(sum[:16]) + "/promoter.history/blocker"
		mustGit(envs[0].ClonePath(), "update-ref", blocker, shas[2])

		// envs[1] queues first, so it writes the batch that carries envs[2]'s note.
		var writers sync.WaitGroup
		release := holdNoteWriter(envs[0], &writers)
		errs := make([]chan error, len(envs))
		for i := 1; i < len(envs); i++ {
			errs[i] = make(chan error, 1)
			writers.Add(1)
			go func() {
				defer GinkgoRecover()
				defer writers.Done()
				errs[i] <- envs[i].SetHistoryNote(ctx, shas[i], map[string][]string{"Writer": {strconv.Itoa(i)}})
			}()
			Eventually(envs[0].QueuedHistoryNotes).Should(Equal(i))
		}
		release()
		for i := 1; i < len(envs); i++ {
			Eventually(errs[i]).Should(Receive(Not(HaveOccurred())), "identity %d", i)
			note := mustGit(s.bareRepo, "notes", "--ref="+git.PromoterHistoryNotesRef, "show", shas[i])
			Expect(strings.TrimSpace(note)).To(Equal(fmt.Sprintf(`{"Writer":["%d"]}`, i)))
		}

		// Once the ref can be created again, envs[2] reads its note by fetching the notes ref.
		mustGit(envs[0].ClonePath(), "update-ref", "-d", blocker)
		Expect(envs[2].SnapshotRemoteRefs(ctx, "proposed-2")).To(Succeed())
		Expect(envs[2].FetchNotes(ctx)).To(Succeed())
		note, err := envs[2].GetHistoryNote(ctx, shas[2])
		Expect(err).NotTo(HaveOccurred())
		Expect(note).To(Equal(map[string][]string{"Writer": {"2"}}))
	})

	It("lets another identity take the pushed notes commit without fetching it", func() {
		s.addProposedBranch("proposed-0")
		writer := s.newEnv("ChangeTransferPolicy/default/writer")
		reader := s.newEnv("ChangeTransferPolicy/default/reader")
		for _, env := range []*git.EnvironmentOperations{writer, reader} {
			Expect(env.CloneRepo(ctx)).To(Succeed())
		}
		DeferCleanup(func() { Expect(writer.RemoveClone()).To(Succeed()) })
		sha, err := writer.GetBranchSha(ctx, "proposed-0", "")
		Expect(err).NotTo(HaveOccurred())
		// Both identities start with every notes ref the remote has.
		for _, env := range []*git.EnvironmentOperations{writer, reader} {
			Expect(env.SnapshotRemoteRefs(ctx, "proposed-0")).To(Succeed())
			Expect(env.FetchNotes(ctx)).To(Succeed())
		}
		Expect(writer.SetHistoryNote(ctx, sha, map[string][]string{"Writer": {"writer"}})).To(Succeed())

		Expect(reader.SnapshotRemoteRefs(ctx, "proposed-0")).To(Succeed())
		before := git.Stats()["fetch"].Count
		Expect(reader.FetchNotes(ctx)).To(Succeed())
		Expect(git.Stats()["fetch"].Count).To(Equal(before), "the reader fetched the notes commit the writer pushed")
		note, err := reader.GetHistoryNote(ctx, sha)
		Expect(err).NotTo(HaveOccurred())
		Expect(note).To(Equal(map[string][]string{"Writer": {"writer"}}))
	})

	It("writes every note that queued behind a batch with one fetch and one push", func() {
		const identities = 5
		envs := make([]*git.EnvironmentOperations, identities)
		shas := make([]string, identities)
		for i := range envs {
			branch := fmt.Sprintf("proposed-%d", i)
			s.addProposedBranch(branch)
			envs[i] = s.newEnv(fmt.Sprintf("ChangeTransferPolicy/default/ctp-%d", i))
			Expect(envs[i].CloneRepo(ctx)).To(Succeed())
			sha, err := envs[i].GetBranchSha(ctx, branch, "")
			Expect(err).NotTo(HaveOccurred())
			shas[i] = sha
		}
		DeferCleanup(func() { Expect(envs[0].RemoveClone()).To(Succeed()) })

		var writers sync.WaitGroup
		release := holdNoteWriter(envs[0], &writers)
		done := make(chan []error, 1)
		writers.Add(1)
		go func() {
			defer GinkgoRecover()
			defer writers.Done()
			done <- runConcurrently(identities, func(i int) error {
				if err := envs[i].SetHistoryNote(ctx, shas[i], map[string][]string{"Writer": {strconv.Itoa(i)}}); err != nil {
					return fmt.Errorf("identity %d: %w", i, err)
				}
				return nil
			})
		}()
		Eventually(envs[0].QueuedHistoryNotes).Should(Equal(identities))

		before := git.Stats()
		release()
		var errs []error
		Eventually(done).Should(Receive(&errs))
		for i, err := range errs {
			Expect(err).NotTo(HaveOccurred(), "identity %d", i)
		}
		after := git.Stats()
		Expect(after["push"].Count - before["push"].Count).To(BeEquivalentTo(1))
		Expect(after["fetch"].Count - before["fetch"].Count).To(BeEquivalentTo(1))
		for i, sha := range shas {
			note := mustGit(s.bareRepo, "notes", "--ref="+git.PromoterHistoryNotesRef, "show", sha)
			Expect(strings.TrimSpace(note)).To(Equal(fmt.Sprintf(`{"Writer":["%d"]}`, i)))
		}
		Expect(envs[0].QueuedHistoryNotes()).To(BeZero())
	})

	It("gives up without writing anything when no batch takes its note in time, then writes once one does", func() {
		DeferCleanup(git.SetHistoryNoteMaxWait(50 * time.Millisecond))
		a := s.newEnv("ChangeTransferPolicy/default/a")
		b := s.newEnv("ChangeTransferPolicy/default/b")
		Expect(a.CloneRepo(ctx)).To(Succeed())
		Expect(b.CloneRepo(ctx)).To(Succeed())
		DeferCleanup(func() { Expect(a.RemoveClone()).To(Succeed()) })
		sha, err := b.GetBranchSha(ctx, s.active, "")
		Expect(err).NotTo(HaveOccurred())

		release := holdNoteWriter(a, nil)

		By("b's write giving up without fetching or pushing")
		before := git.Stats()
		err = b.SetHistoryNote(ctx, sha, map[string][]string{"Writer": {"b"}})
		Expect(err).To(MatchError(git.ErrHistoryNoteBusy))
		after := git.Stats()
		Expect(after["fetch"].Count).To(Equal(before["fetch"].Count))
		Expect(after["push"].Count).To(Equal(before["push"].Count))
		Expect(mustGit(s.bareRepo, "for-each-ref", git.PromoterHistoryNotesRef)).To(BeEmpty())
		Expect(b.QueuedHistoryNotes()).To(BeZero(), "the note stayed queued after b gave up")

		By("b writing once the batch in flight has ended")
		release()
		Expect(b.SetHistoryNote(ctx, sha, map[string][]string{"Writer": {"b"}})).To(Succeed())
		note, err := b.GetHistoryNote(ctx, sha)
		Expect(err).NotTo(HaveOccurred())
		Expect(note).To(Equal(map[string][]string{"Writer": {"b"}}))
	})

	It("drops the note of a queued writer that stops waiting, and writes the others", func() {
		a := s.newEnv("ChangeTransferPolicy/default/a")
		b := s.newEnv("ChangeTransferPolicy/default/b")
		Expect(a.CloneRepo(ctx)).To(Succeed())
		Expect(b.CloneRepo(ctx)).To(Succeed())
		DeferCleanup(func() { Expect(a.RemoveClone()).To(Succeed()) })
		// Distinct commits, so b's write cannot hide a note a wrote for the same commit.
		aSha, err := a.GetBranchSha(ctx, s.active, "")
		Expect(err).NotTo(HaveOccurred())
		bSha, err := b.GetBranchSha(ctx, s.proposed, "")
		Expect(err).NotTo(HaveOccurred())
		Expect(aSha).NotTo(Equal(bSha))

		var writers sync.WaitGroup
		release := holdNoteWriter(a, &writers)
		cancelled, cancel := context.WithCancel(ctx)
		DeferCleanup(cancel)
		aDone := make(chan error, 1)
		writers.Add(2)
		go func() {
			defer writers.Done()
			aDone <- a.SetHistoryNote(cancelled, aSha, map[string][]string{"Writer": {"a"}})
		}()
		Eventually(a.QueuedHistoryNotes).Should(Equal(1))
		bDone := make(chan error, 1)
		go func() {
			defer writers.Done()
			bDone <- b.SetHistoryNote(ctx, bSha, map[string][]string{"Writer": {"b"}})
		}()
		Eventually(a.QueuedHistoryNotes).Should(Equal(2))

		cancel()
		Eventually(aDone).Should(Receive(MatchError(context.Canceled)))
		Expect(a.QueuedHistoryNotes()).To(Equal(1), "a's note is still queued after a stopped waiting")
		release()
		Eventually(bDone).Should(Receive(BeNil()))
		note := mustGit(s.bareRepo, "notes", "--ref="+git.PromoterHistoryNotesRef, "show", bSha)
		Expect(strings.TrimSpace(note)).To(Equal(`{"Writer":["b"]}`))
		_, err = runGitCmd(s.bareRepo, "notes", "--ref="+git.PromoterHistoryNotesRef, "show", aSha)
		Expect(err).To(HaveOccurred(), "a's note was written after a stopped waiting")
	})

	It("indexes the notes tip its fetch wrote when the remote moved after the probe", func() {
		s.addProposedBranch("proposed-0")
		writer := s.newEnv("ChangeTransferPolicy/default/writer")
		reader := s.newEnv("ChangeTransferPolicy/default/reader")
		for _, env := range []*git.EnvironmentOperations{writer, reader} {
			Expect(env.CloneRepo(ctx)).To(Succeed())
		}
		DeferCleanup(func() { Expect(writer.RemoveClone()).To(Succeed()) })
		sha, err := writer.GetBranchSha(ctx, "proposed-0", "")
		Expect(err).NotTo(HaveOccurred())
		Expect(writer.SetHistoryNote(ctx, sha, map[string][]string{"Writer": {"v1"}})).To(Succeed())

		// The reader probes the remote at the first notes commit, which then moves on before it fetches.
		Expect(reader.SnapshotRemoteRefs(ctx, "proposed-0")).To(Succeed())
		probed := strings.TrimSpace(mustGit(s.bareRepo, "rev-parse", git.PromoterHistoryNotesRef))
		Expect(writer.SetHistoryNote(ctx, sha, map[string][]string{"Writer": {"v2"}})).To(Succeed())
		current := strings.TrimSpace(mustGit(s.bareRepo, "rev-parse", git.PromoterHistoryNotesRef))
		Expect(current).NotTo(Equal(probed))
		// No ref is indexed at the probed tip any more (the writer's moved on), so the reader fetches.
		Expect(reader.FetchNotes(ctx)).To(Succeed())
		readerRef := reader.LocalNotesRef(git.PromoterHistoryNotesRef)
		Expect(strings.TrimSpace(mustGit(reader.ClonePath(), "rev-parse", readerRef))).To(Equal(current))
		indexed, ok := git.KnownTipRef(reader.ClonePath(), current)
		Expect(ok).To(BeTrue(), "the tip the fetch wrote is not indexed")
		Expect(indexed).To(Equal(readerRef))
		_, ok = git.KnownTipRef(reader.ClonePath(), probed)
		Expect(ok).To(BeFalse(), "the probed tip is indexed under a ref that is not there")
	})

	It("reports busy, not its own failure, to the other writers of a batch whose writer stopped", func() {
		a := s.newEnv("ChangeTransferPolicy/default/a")
		Expect(a.CloneRepo(ctx)).To(Succeed())
		DeferCleanup(func() { Expect(a.RemoveClone()).To(Succeed()) })
		aSha, err := a.GetBranchSha(ctx, s.active, "")
		Expect(err).NotTo(HaveOccurred())
		bSha, err := a.GetBranchSha(ctx, s.proposed, "")
		Expect(err).NotTo(HaveOccurred())

		stopped, cancel := context.WithCancel(ctx)
		cancel()
		errs := a.WriteHistoryNoteBatch(stopped, aSha, bSha)
		Expect(errs[0]).To(MatchError(context.Canceled))
		Expect(errs[0]).NotTo(MatchError(git.ErrHistoryNoteBusy), "the stopped writer's own note")
		Expect(errs[1]).To(MatchError(git.ErrHistoryNoteBusy), "another writer's note")
	})

	It("drops cached notes when it takes another identity's notes commit", func() {
		s.addProposedBranch("proposed-0")
		writer := s.newEnv("ChangeTransferPolicy/default/writer")
		reader := s.newEnv("ChangeTransferPolicy/default/reader")
		for _, env := range []*git.EnvironmentOperations{writer, reader} {
			Expect(env.CloneRepo(ctx)).To(Succeed())
		}
		DeferCleanup(func() { Expect(writer.RemoveClone()).To(Succeed()) })
		sha, err := writer.GetBranchSha(ctx, "proposed-0", "")
		Expect(err).NotTo(HaveOccurred())
		Expect(writer.SetHistoryNote(ctx, sha, map[string][]string{"Writer": {"v1"}})).To(Succeed())

		Expect(reader.SnapshotRemoteRefs(ctx, "proposed-0")).To(Succeed())
		Expect(reader.FetchNotes(ctx)).To(Succeed())
		Expect(reader.LoadHistoryNotes(ctx, sha)).To(Succeed())

		Expect(writer.SetHistoryNote(ctx, sha, map[string][]string{"Writer": {"v2"}})).To(Succeed())
		Expect(reader.SnapshotRemoteRefs(ctx, "proposed-0")).To(Succeed())
		before := git.Stats()["fetch"].Count
		Expect(reader.FetchNotes(ctx)).To(Succeed())
		Expect(git.Stats()["fetch"].Count).To(Equal(before), "the reader fetched instead of taking the writer's notes commit")
		note, err := reader.GetHistoryNote(ctx, sha)
		Expect(err).NotTo(HaveOccurred())
		Expect(note).To(Equal(map[string][]string{"Writer": {"v2"}}))
	})

	It("does not make writers of different clones wait for each other", func() {
		a := s.newEnv("ChangeTransferPolicy/default/a")
		otherRepo := s.repo.DeepCopy()
		otherRepo.Spec.ScmProviderRef.Name = "other-provider"
		b := git.NewEnvironmentOperations(otherRepo, s.gap, "ChangeTransferPolicy/default/a")
		Expect(a.CloneRepo(ctx)).To(Succeed())
		Expect(b.CloneRepo(ctx)).To(Succeed())
		DeferCleanup(func() {
			Expect(a.RemoveClone()).To(Succeed())
			Expect(b.RemoveClone()).To(Succeed())
		})
		sha, err := b.GetBranchSha(ctx, s.active, "")
		Expect(err).NotTo(HaveOccurred())

		holdNoteWriter(a, nil)
		Expect(b.SetHistoryNote(ctx, sha, map[string][]string{"Writer": {"b"}})).To(Succeed())
	})
})

// holdNoteWriter holds env's clone's history-note writer (see HoldHistoryNoteWriter). Before any writer starts,
// it registers a cleanup that releases the hold and then waits for writers, so a failing spec never leaves a
// writer queued or running git when the clone is removed. Call it after registering the clone's removal, so the
// cleanup runs first. The returned release may be called any number of times.
func holdNoteWriter(env *git.EnvironmentOperations, writers *sync.WaitGroup) func() {
	GinkgoHelper()
	release, ok := env.HoldHistoryNoteWriter()
	Expect(ok).To(BeTrue())
	var once sync.Once
	releaseOnce := func() { once.Do(release) }
	DeferCleanup(func() {
		releaseOnce()
		if writers != nil {
			writers.Wait()
		}
	})
	return releaseOnce
}

var _ = Describe("objectDirVanished", func() {
	It("matches git's report that it could not create a loose object's temporary file", func() {
		Expect(git.ObjectDirVanished("error: unable to create temporary file: No such file or directory\nfatal: failure to merge")).To(BeTrue())
	})

	It("does not match other failures", func() {
		Expect(git.ObjectDirVanished("error: unable to create temporary file: Permission denied")).To(BeFalse())
		Expect(git.ObjectDirVanished("fatal: couldn't find remote ref refs/heads/missing")).To(BeFalse())
		Expect(git.ObjectDirVanished("")).To(BeFalse())
	})
})

var _ = Describe("removeStaleLock", func() {
	message := func(lock string) string {
		return "error: Unable to create '" + lock + "': File exists.\n\nAnother git process seems to be running"
	}
	writeLock := func(path string, age time.Duration) {
		GinkgoHelper()
		Expect(os.MkdirAll(filepath.Dir(path), 0o755)).To(Succeed())
		Expect(os.WriteFile(path, nil, 0o644)).To(Succeed())
		t := time.Now().Add(-age)
		Expect(os.Chtimes(path, t, t)).To(Succeed())
	}

	It("removes an old lock inside the clone, including a ref lock", func() {
		dir := GinkgoT().TempDir()
		lock := filepath.Join(dir, "refs", "promoter", "abc", "heads", "main.lock")
		writeLock(lock, 2*time.Minute)
		Expect(git.RemoveStaleLock(context.Background(), dir, "cannot lock ref 'x': "+message(dir+"/./refs/promoter/abc/heads/main.lock"))).To(BeTrue())
		Expect(lock).NotTo(BeAnExistingFile())
	})

	It("leaves a lock that may still be held", func() {
		dir := GinkgoT().TempDir()
		lock := filepath.Join(dir, "packed-refs.lock")
		writeLock(lock, time.Second)
		Expect(git.RemoveStaleLock(context.Background(), dir, message(lock))).To(BeFalse())
		Expect(lock).To(BeAnExistingFile())
	})

	It("never touches a lock outside the clone", func() {
		dir := GinkgoT().TempDir()
		other := GinkgoT().TempDir()
		lock := filepath.Join(other, "packed-refs.lock")
		writeLock(lock, time.Hour)
		Expect(git.RemoveStaleLock(context.Background(), dir, message(lock))).To(BeFalse())
		Expect(git.RemoveStaleLock(context.Background(), dir, message(dir+"/../"+filepath.Base(other)+"/packed-refs.lock"))).To(BeFalse())
		Expect(lock).To(BeAnExistingFile())
	})

	It("ignores errors that are not about an existing lock", func() {
		Expect(git.RemoveStaleLock(context.Background(), GinkgoT().TempDir(), "fatal: couldn't find remote ref")).To(BeFalse())
	})
})

// sharedRepo is a local bare repository with conflicting active/proposed branches.
// Each goroutine models a distinct ChangeTransferPolicy identity; every EnvironmentOperations against
// the repo shares its one on-disk clone, with its own refs in it.
type sharedRepo struct {
	gap      *fakeGitProvider
	repo     *v1alpha1.GitRepository
	bareRepo string
	workDir  string
	base     string
	active   string
	proposed string
}

// buildConflictRepo creates a bare repo with a base commit plus "active" and "proposed" branches
// that modify the same file, so HasConflict/MergeWithOursStrategy have real work to do.
func buildConflictRepo() *sharedRepo {
	GinkgoHelper()

	bareRepo := GinkgoT().TempDir()
	workDir := GinkgoT().TempDir()

	mustGit(bareRepo, "init", "--bare")
	mustGit(workDir, "clone", bareRepo, ".")
	mustGit(workDir, "config", "user.name", "Test User")
	mustGit(workDir, "config", "user.email", "test@example.com")
	mustGit(workDir, "config", "commit.gpgsign", "false")

	const appConfig = "apps/app-one/config.yaml"
	writeFile(workDir, appConfig, "version: base\n")
	writeFile(workDir, "hydrator.metadata", `{"drySha":"base"}`)
	mustGit(workDir, "add", "-A")
	mustGit(workDir, "commit", "-m", "base")

	base := strings.TrimSpace(mustGit(workDir, "rev-parse", "--abbrev-ref", "HEAD"))
	mustGit(workDir, "push", "-u", "origin", base)

	active, proposed := "active", "proposed"
	createBranch(workDir, base, active, map[string]string{
		appConfig:           "version: active\n",
		"hydrator.metadata": `{"drySha":"dry-active"}`,
	})
	createBranch(workDir, base, proposed, map[string]string{
		appConfig:           "version: proposed\n",
		"hydrator.metadata": `{"drySha":"dry-proposed-0"}`,
	})

	// Seed a hydrator notes ref so FetchNotes performs a real force-updating fetch (otherwise it
	// returns early on "couldn't find remote ref" and exercises no concurrency).
	baseSha := strings.TrimSpace(mustGit(workDir, "rev-parse", base))
	mustGit(workDir, "notes", "--ref="+git.HydratorNotesRef, "add", "-m", `{"drySha":"base"}`, baseSha)
	mustGit(workDir, "push", "origin", git.HydratorNotesRef+":"+git.HydratorNotesRef)

	return &sharedRepo{
		gap:      &fakeGitProvider{tempDirPath: bareRepo},
		bareRepo: bareRepo,
		workDir:  workDir,
		base:     base,
		active:   active,
		proposed: proposed,
		repo: &v1alpha1.GitRepository{
			Name: "testrepo", Namespace: "default",
			Spec: v1alpha1.GitRepositorySpec{
				GitHub: &v1alpha1.GitHubRepo{Owner: "test-owner", Name: "testrepo"},
				ScmProviderRef: v1alpha1.ScmProviderObjectReference{
					Kind: "ScmProvider",
					Name: "testprovider",
				},
			},
		},
	}
}

// newEnv returns an EnvironmentOperations for a distinct identity against the same repo +
// activeBranch. Every env shares the repository's clone and has its own refs in it.
func (s *sharedRepo) newEnv(identity string) *git.EnvironmentOperations {
	return git.NewEnvironmentOperations(s.repo, s.gap, identity)
}

// addProposedBranch creates a distinct proposed branch off base. Distinct CTPs have their own
// proposed branches, so concurrent merges push to different remote refs (no remote-push contention)
// while still sharing the clone.
func (s *sharedRepo) addProposedBranch(branch string) {
	GinkgoHelper()
	createBranch(s.workDir, s.base, branch, map[string]string{
		"apps/app-one/config.yaml": "version: " + branch + "\n",
		"hydrator.metadata":        fmt.Sprintf(`{"drySha":"dry-%s"}`, branch),
	})
}

// advanceProposed pushes a new commit to the proposed branch whose hydrator.metadata drySha is
// "dry-proposed-<n>", and returns the new tip SHA. It is goroutine-safe (returns errors instead of
// asserting) because it runs from a writer goroutine alongside concurrent readers.
func (s *sharedRepo) advanceProposed(n int) (string, error) {
	if err := gitErr(s.workDir, "checkout", s.proposed); err != nil {
		return "", err
	}
	files := map[string]string{
		"apps/app-one/config.yaml": fmt.Sprintf("version: proposed-%d\n", n),
		"hydrator.metadata":        fmt.Sprintf(`{"drySha":"dry-proposed-%d"}`, n),
	}
	for rel, content := range files {
		if err := os.WriteFile(filepath.Join(s.workDir, rel), []byte(content), 0o644); err != nil {
			return "", fmt.Errorf("write %s: %w", rel, err)
		}
	}
	for _, args := range [][]string{
		{"add", "-A"},
		{"commit", "-m", fmt.Sprintf("advance proposed %d", n)},
		{"push", "origin", s.proposed},
	} {
		if err := gitErr(s.workDir, args...); err != nil {
			return "", err
		}
	}
	out, err := runGitCmd(s.workDir, "rev-parse", s.proposed)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(out), nil
}

func createBranch(workDir, base, branch string, files map[string]string) {
	GinkgoHelper()
	mustGit(workDir, "checkout", "-b", branch, base)
	for rel, content := range files {
		writeFile(workDir, rel, content)
	}
	mustGit(workDir, "add", "-A")
	mustGit(workDir, "commit", "-m", branch+" change")
	mustGit(workDir, "push", "-u", "origin", branch)
	mustGit(workDir, "checkout", base)
}

func writeFile(dir, relPath, content string) {
	GinkgoHelper()
	full := filepath.Join(dir, relPath)
	Expect(os.MkdirAll(filepath.Dir(full), 0o755)).To(Succeed())
	Expect(os.WriteFile(full, []byte(content), 0o644)).To(Succeed())
}

func mustGit(dir string, args ...string) string {
	GinkgoHelper()
	out, err := runGitCmd(dir, args...)
	Expect(err).NotTo(HaveOccurred(), "git %s\n%s", strings.Join(args, " "), out)
	return out
}

// gitErr runs a git command and returns a descriptive error. Safe to call from any goroutine.
func gitErr(dir string, args ...string) error {
	if out, err := runGitCmd(dir, args...); err != nil {
		return fmt.Errorf("git %s: %w\n%s", strings.Join(args, " "), err, out)
	}
	return nil
}

// assertHealthy fails the test if the clone has leftover lock files or fails fsck.
func assertHealthy(path string) {
	GinkgoHelper()
	var locks []string
	Expect(filepath.WalkDir(path, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() && strings.HasSuffix(p, ".lock") {
			locks = append(locks, p)
		}
		return nil
	})).To(Succeed())
	Expect(locks).To(BeEmpty(), "stale lock files present")
	out, err := runGitCmd(path, "fsck", "--no-progress")
	Expect(err).NotTo(HaveOccurred(), "git fsck for %s\n%s", path, out)
}

// runConcurrently releases n goroutines simultaneously via a start gate and collects their errors.
func runConcurrently(n int, fn func(i int) error) []error {
	errs := make([]error, n)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			<-start
			errs[i] = fn(i)
		})
	}
	close(start)
	wg.Wait()
	return errs
}
