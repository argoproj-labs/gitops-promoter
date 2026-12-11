package git_test

import (
	"context"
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

// These specs guard against the most common races described in gitops-promoter#1495. Each goroutine
// models a distinct ChangeTransferPolicy (its own EnvironmentOperations) that targets the same
// repo + activeBranch. They all work in the repository's one shared clone, whose lock runs their git
// operations one at a time. The specs assert the SAFE invariants this guarantees (a healthy repo,
// consistent reads); they would fail if an operation ran in the clone without taking the lock.
var _ = Describe("Concurrency (gitops-promoter#1495)", func() {
	var (
		s   *sharedRepo
		ctx context.Context
	)

	BeforeEach(func() {
		s = buildConflictRepo()
		ctx = context.Background()
	})

	It("creates one clone for callers that clone the same repository at once", func() {
		const callers = 8
		envs := make([]*git.EnvironmentOperations, callers)
		for i := range envs {
			envs[i] = s.newEnv(fmt.Sprintf("tenant-%d/ctp", i))
		}
		DeferCleanup(func() { Expect(envs[0].RemoveClone()).To(Succeed()) })

		// Comparing paths alone would pass if every caller made a clone and the last one replaced the
		// registry entry, so count the git init commands as well.
		initsBefore := git.Stats()["init"].Count
		errs := runConcurrently(callers, func(i int) error { return envs[i].CloneRepo(ctx) })
		for i, err := range errs {
			Expect(err).NotTo(HaveOccurred(), "caller %d clone", i)
		}
		Expect(git.Stats()["init"].Count-initsBefore).To(BeEquivalentTo(1), "clones initialized")
		for i, env := range envs {
			Expect(env.ClonePath()).To(Equal(envs[0].ClonePath()), "caller %d", i)
		}
		Expect(envs[0].ClonePath()).NotTo(BeEmpty())
	})

	// Heavy corruption case: multiple CTPs reconciling against the same repo + activeBranch. Each CTP
	// has its own proposed branch (so pushes target different remote refs and there is no remote-push
	// contention). They all fetch the active branch into the same tracking ref and merge in the same
	// clone, and the clone must stay healthy.
	It("keeps the shared clone healthy under concurrent merges", func() {
		const (
			goroutines = 8
			iterations = 3
		)

		// Each goroutine is a distinct CTP: its own instance and its own proposed branch. Create the
		// branches, then pre-clone sequentially so the concurrent phase exercises only merge races,
		// not clone or remote-push races.
		proposedBranches := make([]string, goroutines)
		for i := range proposedBranches {
			branch := fmt.Sprintf("proposed-%d", i)
			s.addProposedBranch(branch)
			proposedBranches[i] = branch
		}
		envs := make([]*git.EnvironmentOperations, goroutines)
		for i := range envs {
			envs[i] = s.newEnv(fmt.Sprintf("tenant-%d/ctp", i))
			Expect(envs[i].CloneRepo(ctx)).To(Succeed())
		}

		errs := runConcurrently(goroutines, func(i int) error {
			env := envs[i]
			proposed := proposedBranches[i]
			for range iterations {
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

		for i, env := range envs {
			path := env.ClonePath()
			Expect(path).NotTo(BeEmpty(), "CTP %d has no registered clone", i)
			assertHealthy(path)
		}
	})

	// Mixed-version read case: resolving the branch tip and reading hydrator.metadata for that tip
	// are separate git steps, and another goroutine's fetch moves origin/<branch> in the shared clone
	// between them. The tip is resolved under the clone lock and the metadata is then read by that
	// SHA, not through the ref, so every snapshot is self-consistent even as the remote advances.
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

		// Each reader is a distinct CTP. Pre-clone sequentially so the concurrent phase
		// exercises only fetch races, not clone races.
		envs := make([]*git.EnvironmentOperations, readers)
		for i := range envs {
			envs[i] = s.newEnv(fmt.Sprintf("tenant-%d/ctp", i))
			Expect(envs[i].CloneRepo(ctx)).To(Succeed())
		}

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

		for i, env := range envs {
			path := env.ClonePath()
			Expect(path).NotTo(BeEmpty(), "CTP %d has no registered clone", i)
			assertHealthy(path)
		}
	})
})

var _ = Describe("Shared clone", func() {
	var (
		s   *sharedRepo
		ctx context.Context
	)

	BeforeEach(func() {
		s = buildConflictRepo()
		ctx = context.Background()
	})

	It("skips the fetch of a tip another caller has fetched", func() {
		a := s.newEnv("default/a")
		Expect(a.CloneRepo(ctx)).To(Succeed())
		DeferCleanup(func() { Expect(a.RemoveClone()).To(Succeed()) })
		second, err := s.advanceProposed(1)
		Expect(err).NotTo(HaveOccurred())

		By("a fetching a tip the clone does not have")
		Expect(a.SnapshotRemoteRefs(ctx, s.proposed)).To(Succeed())
		before := git.Stats()["fetch"].Count
		got, err := a.GetBranchSha(ctx, s.proposed, "")
		Expect(err).NotTo(HaveOccurred())
		Expect(got).To(Equal(second))
		Expect(git.Stats()["fetch"].Count).To(Equal(before + 1))

		By("b reading it without a fetch")
		b := s.newEnv("default/b")
		Expect(b.SnapshotRemoteRefs(ctx, s.proposed)).To(Succeed())
		before = git.Stats()["fetch"].Count
		got, err = b.GetBranchSha(ctx, s.proposed, "")
		Expect(err).NotTo(HaveOccurred())
		Expect(got).To(Equal(second))
		Expect(git.Stats()["fetch"].Count).To(Equal(before))

		By("the same for notes another caller has fetched")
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

	// A caller that took its snapshot before another caller fetched the branch holds a stale cached tip.
	// It must look at the ref again before it decides to fetch.
	It("skips the fetch when another caller fetched the tip after this caller's snapshot", func() {
		a := s.newEnv("default/a")
		b := s.newEnv("default/b")
		Expect(a.CloneRepo(ctx)).To(Succeed())
		DeferCleanup(func() { Expect(a.RemoveClone()).To(Succeed()) })
		_, err := a.GetBranchSha(ctx, s.proposed, "")
		Expect(err).NotTo(HaveOccurred())
		second, err := s.advanceProposed(1)
		Expect(err).NotTo(HaveOccurred())

		Expect(b.SnapshotRemoteRefs(ctx, s.proposed)).To(Succeed())
		_, err = a.GetBranchSha(ctx, s.proposed, "")
		Expect(err).NotTo(HaveOccurred())

		before := git.Stats()["fetch"].Count
		got, err := b.GetBranchSha(ctx, s.proposed, "")
		Expect(err).NotTo(HaveOccurred())
		Expect(got).To(Equal(second))
		Expect(git.Stats()["fetch"].Count).To(Equal(before))
	})

	// The lock covers one call, so another caller can fetch a branch between two calls of this one. The
	// later calls must keep working on the tip the first one returned.
	It("keeps a caller on the branch tip it read when another caller fetches a newer one", func() {
		a := s.newEnv("default/a")
		b := s.newEnv("default/b")
		Expect(a.CloneRepo(ctx)).To(Succeed())
		DeferCleanup(func() { Expect(a.RemoveClone()).To(Succeed()) })
		first, err := a.GetBranchSha(ctx, s.proposed, "")
		Expect(err).NotTo(HaveOccurred())
		_, err = a.GetBranchSha(ctx, s.active, "")
		Expect(err).NotTo(HaveOccurred())

		second, err := s.advanceProposed(1)
		Expect(err).NotTo(HaveOccurred())
		got, err := b.GetBranchSha(ctx, s.proposed, "")
		Expect(err).NotTo(HaveOccurred())
		Expect(got).To(Equal(second))
		Expect(strings.TrimSpace(mustGit(a.ClonePath(), "rev-parse", git.TrackingRef(s.proposed)))).To(Equal(second))

		By("a reading the branch through its tracking ref")
		shas, err := a.GetRevListFirstParent(ctx, git.TrackingRef(s.proposed), 1)
		Expect(err).NotTo(HaveOccurred())
		Expect(shas).To(Equal([]string{first}))
		shas, err = b.GetRevListFirstParent(ctx, git.TrackingRef(s.proposed), 1)
		Expect(err).NotTo(HaveOccurred())
		Expect(shas).To(Equal([]string{second}))

		By("a merging the tips it checked, which the remote rejects because the branch moved")
		conflict, err := a.HasConflict(ctx, s.proposed, s.active)
		Expect(err).NotTo(HaveOccurred())
		Expect(conflict).To(BeTrue())
		Expect(a.MergeWithOursStrategy(ctx, s.proposed, s.active)).NotTo(Succeed())
		Expect(strings.TrimSpace(mustGit(s.bareRepo, "rev-parse", "refs/heads/"+s.proposed))).To(Equal(second))

		By("a reading the new tip once it asks for the branch again")
		got, err = a.GetBranchSha(ctx, s.proposed, first)
		Expect(err).NotTo(HaveOccurred())
		Expect(got).To(Equal(second))
		Expect(a.MergeWithOursStrategy(ctx, s.proposed, s.active)).To(Succeed())
		assertHealthy(a.ClonePath())
	})

	It("uses separate clones for the same URL through different SCM providers", func() {
		a := s.newEnv("default/a")
		otherRepo := s.repo.DeepCopy()
		otherRepo.Namespace = "tenant-b"
		otherRepo.Spec.ScmProviderRef.Name = "other-provider"
		b := git.NewEnvironmentOperations(otherRepo, s.gap, "tenant-b/a")
		Expect(a.CloneRepo(ctx)).To(Succeed())
		Expect(b.CloneRepo(ctx)).To(Succeed())
		DeferCleanup(func() {
			Expect(a.RemoveClone()).To(Succeed())
			Expect(b.RemoveClone()).To(Succeed())
		})
		Expect(a.ClonePath()).NotTo(Equal(b.ClonePath()))
	})

	// Every caller pushes the one remote history notes ref. In clones of their own, concurrent writers
	// reject each other's pushes and use up their retries. In the shared clone they take turns.
	It("lets callers write history notes at once without rejecting each other's pushes", func() {
		const callers = 8
		envs := make([]*git.EnvironmentOperations, callers)
		shas := make([]string, callers)
		for i := range envs {
			branch := fmt.Sprintf("proposed-%d", i)
			s.addProposedBranch(branch)
			envs[i] = s.newEnv(fmt.Sprintf("default/ctp-%d", i))
			Expect(envs[i].CloneRepo(ctx)).To(Succeed())
			sha, err := envs[i].GetBranchSha(ctx, branch, "")
			Expect(err).NotTo(HaveOccurred())
			shas[i] = sha
		}
		DeferCleanup(func() { Expect(envs[0].RemoveClone()).To(Succeed()) })

		before := git.Stats()["push"]
		errs := runConcurrently(callers, func(i int) error {
			if err := envs[i].SetHistoryNote(ctx, shas[i], map[string][]string{"Writer": {strconv.Itoa(i)}}); err != nil {
				return fmt.Errorf("caller %d: %w", i, err)
			}
			return nil
		})
		for i, err := range errs {
			Expect(err).NotTo(HaveOccurred(), "caller %d", i)
		}
		after := git.Stats()["push"]
		Expect(after.Count-before.Count).To(BeEquivalentTo(callers), "one push per note")
		Expect(after.Failures - before.Failures).To(BeZero())

		for i, sha := range shas {
			note := mustGit(s.bareRepo, "notes", "--ref="+git.PromoterHistoryNotesRef, "show", sha)
			Expect(strings.TrimSpace(note)).To(Equal(fmt.Sprintf(`{"Writer":["%d"]}`, i)))
			// Any caller reads any note: the notes ref is shared.
			read, err := envs[(i+1)%callers].GetHistoryNote(ctx, sha)
			Expect(err).NotTo(HaveOccurred())
			Expect(read).To(Equal(map[string][]string{"Writer": {strconv.Itoa(i)}}))
		}
		assertHealthy(envs[0].ClonePath())
	})

	// SetHistoryNote adds the note to the shared notes ref before it pushes. A note whose push failed must
	// not stay there: another caller would read it as written.
	It("leaves no note in the shared notes ref when its push fails", func() {
		a := s.newEnv("default/a")
		b := s.newEnv("default/b")
		Expect(a.CloneRepo(ctx)).To(Succeed())
		DeferCleanup(func() { Expect(a.RemoveClone()).To(Succeed()) })
		tip, err := a.GetBranchSha(ctx, s.active, "")
		Expect(err).NotTo(HaveOccurred())
		Expect(a.SetHistoryNote(ctx, tip, map[string][]string{"Pushed": {"yes"}})).To(Succeed())
		pushed := strings.TrimSpace(mustGit(s.bareRepo, "rev-parse", git.PromoterHistoryNotesRef))

		By("the remote refusing every push")
		hook := filepath.Join(s.bareRepo, "hooks", "pre-receive")
		Expect(os.MkdirAll(filepath.Dir(hook), 0o755)).To(Succeed())
		Expect(os.WriteFile(hook, []byte("#!/bin/sh\nexit 1\n"), 0o755)).To(Succeed())
		proposed, err := a.GetBranchSha(ctx, s.proposed, "")
		Expect(err).NotTo(HaveOccurred())
		Expect(a.SetHistoryNote(ctx, proposed, map[string][]string{"Pushed": {"no"}})).NotTo(Succeed())

		Expect(strings.TrimSpace(mustGit(a.ClonePath(), "rev-parse", git.PromoterHistoryNotesRef))).To(Equal(pushed))
		for _, env := range []*git.EnvironmentOperations{a, b} {
			note, err := env.GetHistoryNote(ctx, proposed)
			Expect(err).NotTo(HaveOccurred())
			Expect(note).To(BeNil())
			note, err = env.GetHistoryNote(ctx, tip)
			Expect(err).NotTo(HaveOccurred())
			Expect(note).To(Equal(map[string][]string{"Pushed": {"yes"}}))
		}

		By("the first note of a repository, where there is no fetched notes ref to go back to")
		fresh := buildConflictRepo()
		c := fresh.newEnv("default/c")
		Expect(c.CloneRepo(ctx)).To(Succeed())
		DeferCleanup(func() { Expect(c.RemoveClone()).To(Succeed()) })
		tip, err = c.GetBranchSha(ctx, fresh.active, "")
		Expect(err).NotTo(HaveOccurred())
		hook = filepath.Join(fresh.bareRepo, "hooks", "pre-receive")
		Expect(os.MkdirAll(filepath.Dir(hook), 0o755)).To(Succeed())
		Expect(os.WriteFile(hook, []byte("#!/bin/sh\nexit 1\n"), 0o755)).To(Succeed())
		Expect(c.SetHistoryNote(ctx, tip, map[string][]string{"Pushed": {"no"}})).NotTo(Succeed())
		Expect(gitErr(c.ClonePath(), "rev-parse", "--verify", "--quiet", git.PromoterHistoryNotesRef)).To(HaveOccurred())
	})

	It("removes a stale packed-refs.lock that a killed git left behind and carries on", func() {
		a := s.newEnv("default/a")
		Expect(a.CloneRepo(ctx)).To(Succeed())
		DeferCleanup(func() { Expect(a.RemoveClone()).To(Succeed()) })
		Expect(a.FetchNotes(ctx)).To(Succeed())
		path := a.ClonePath()
		mustGit(path, "rev-parse", "--verify", git.HydratorNotesRef)
		mustGit(path, "pack-refs", "--all")
		// Do not wait the clone's ten seconds for a lock nothing holds.
		mustGit(path, "config", "core.packedRefsTimeout", "100")

		lock := filepath.Join(path, "packed-refs.lock")
		Expect(os.WriteFile(lock, nil, 0o644)).To(Succeed())
		old := time.Now().Add(-2 * time.Minute)
		Expect(os.Chtimes(lock, old, old)).To(Succeed())

		By("the notes ref going away on the remote, so the next FetchNotes deletes the packed local ref")
		mustGit(s.workDir, "push", "origin", ":"+git.HydratorNotesRef)
		Expect(s.newEnv("default/b").FetchNotes(ctx)).To(Succeed())
		Expect(lock).NotTo(BeAnExistingFile())
		Expect(gitErr(path, "rev-parse", "--verify", "--quiet", git.HydratorNotesRef)).To(HaveOccurred())
	})

	// Automatic gc is what keeps packs and loose refs in check in a clone every caller fetches into. A gc
	// that fails, here because git cannot write a bitmap for a partial clone, leaves gc.log behind, and git
	// then skips automatic gc until the log expires.
	It("lets gc repack the shared clone and pack its refs", func() {
		// Without this the source ignores the blob:none filter and sends every blob, and the clone is not
		// the partial clone this spec is about.
		mustGit(s.bareRepo, "config", "uploadpack.allowFilter", "true")
		a := s.newEnv("default/a")
		b := s.newEnv("default/b")
		Expect(a.CloneRepo(ctx)).To(Succeed())
		DeferCleanup(func() { Expect(a.RemoveClone()).To(Succeed()) })
		active, err := a.GetBranchSha(ctx, s.active, "")
		Expect(err).NotTo(HaveOccurred())
		proposed, err := b.GetBranchSha(ctx, s.proposed, "")
		Expect(err).NotTo(HaveOccurred())

		By("writing history notes on top of one written elsewhere, so the clone makes a commit whose parent it fetched")
		mustGit(s.workDir, "notes", "--ref="+git.PromoterHistoryNotesRef, "add", "-m", "{}", s.base)
		mustGit(s.workDir, "push", "origin", git.PromoterHistoryNotesRef+":"+git.PromoterHistoryNotesRef)
		Expect(a.SetHistoryNote(ctx, active, map[string][]string{"k": {"1"}})).To(Succeed())
		Expect(b.SetHistoryNote(ctx, proposed, map[string][]string{"k": {"2"}})).To(Succeed())
		path := a.ClonePath()
		blob := strings.TrimSpace(mustGit(s.workDir, "rev-parse", s.active+":apps/app-one/config.yaml"))
		Expect(gitObjectPresent(path, blob)).To(BeFalse(), "the clone holds a branch blob, so it is not blob-less")

		mustGit(path, "gc", "--quiet")
		Expect(filepath.Join(path, "gc.log")).NotTo(BeAnExistingFile())
		packs, err := filepath.Glob(filepath.Join(path, "objects", "pack", "*.pack"))
		Expect(err).NotTo(HaveOccurred())
		// A partial clone keeps what it fetched in a promisor pack, apart from the objects it made itself.
		Expect(len(packs)).To(BeNumerically("<=", 2))
		refs, err := runGitCmd(path, "for-each-ref", "--format=%(refname)", "refs/")
		Expect(err).NotTo(HaveOccurred())
		for ref := range strings.SplitSeq(strings.TrimSpace(refs), "\n") {
			Expect(filepath.Join(path, filepath.FromSlash(ref))).NotTo(BeAnExistingFile(), "ref %s is still loose", ref)
		}
		assertHealthy(path)
	})
})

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
		lock := filepath.Join(dir, "refs", "remotes", "origin", "main.lock")
		writeLock(lock, 2*time.Minute)
		Expect(git.RemoveStaleLock(context.Background(), dir, "cannot lock ref 'x': "+message(dir+"/./refs/remotes/origin/main.lock"))).To(BeTrue())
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
// Each goroutine models a distinct ChangeTransferPolicy identity; because the clone key includes
// identity, multiple EnvironmentOperations against the same repo get distinct on-disk clones.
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

// newEnv returns an EnvironmentOperations for a distinct CTP (namespace/name) against the same
// repo + activeBranch. Every env works in the repository's one shared clone.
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
	for _, lock := range []string{
		filepath.Join(path, ".git", "index.lock"),
		filepath.Join(path, ".git", "HEAD.lock"),
	} {
		_, err := os.Stat(lock)
		Expect(os.IsNotExist(err)).To(BeTrue(), "stale lock file present: %s", lock)
	}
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
