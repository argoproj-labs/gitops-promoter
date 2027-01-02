// Package git provides operations for managing Git repositories.
//
// # Clones
//
// EnvironmentOperations interacts with a single on-disk clone of a repository. Each clone is keyed by
// repo URL + a caller-supplied identity (see NewEnvironmentOperations), so every distinct identity
// gets its own clone. Operations that do not need a clone are implemented as
// package-level functions that accept a GitOperationsProvider and a GitRepository (for example
// LsRemote); prefer those when no clone is required, as they hold no state.
//
// # Concurrency
//
// EnvironmentOperations is NOT safe for concurrent use within a single identity. Its methods shell
// out to git against one bare repository (refs, FETCH_HEAD, and the object store), so concurrent
// calls for the same identity can corrupt that state or compute a result from a mix of versions.
// Callers MUST serialize all operations for a given identity. (Callers that already process one
// owner at a time, such as a controller whose work queue serializes reconciles per object, get this
// for free.)
//
// Because each identity has its own clone, EnvironmentOperations for DIFFERENT identities are
// independent and may be used concurrently. The one exception is remote operations: two identities
// targeting the same repo and branch (for example two owners pushing the same branch) can lose a
// race on the remote ref. That failure is transient and non-corrupting — git updates refs atomically
// and quarantines incoming objects — so retrying (re-fetching and recomputing) eventually succeeds.
//
// The package-level functions that do not use a clone (LsRemote, AddTrailerToCommitMessage,
// ParseTrailersFromMessage) are concurrency-safe.
//
// # Clone
//
// CloneRepo creates a bare repository: an object store and refs, with no work tree and no index.
// It downloads no branch history. Callers fetch the refs they need, and the remote has no fetch
// refspec, so a fetch cannot pull every branch by default. Blobs stay promisor objects until a
// command reads file contents.
//
//   - Read operations resolve everything from refs and the object DB (rev-parse, ls-tree, show,
//     cat-file, log, notes, rev-list, merge-tree --write-tree).
//   - The merges (MergeWithOursStrategy, MergeWithOursStrategyForPath) and RestoreActiveBranch
//     build their result in the object DB — commit-tree, and a temporary index (GIT_INDEX_FILE)
//     plus read-tree/write-tree/commit-tree when the result is path-scoped — then push the computed
//     commit straight to the remote ref.
//
// MAINTAINER NOTE: new code MUST NOT add a work tree or check out this clone (checkout, switch,
// restore, reset, pull, merge, add, commit). Prefer object-DB plumbing as the merges do.
//
// Note on freshness preconditions (a separate concern from the resting-state invariant): operations
// that read a specific ref/SHA/note assume the relevant objects were already fetched. HasConflict
// and the merges assume origin/<active> and origin/<proposed> were fetched by an earlier
// GetBranchSha; SHA-based readers (GetShaMetadataFromGit, GetShaMetadataFromFile,
// GetRevListFirstParent, GetTrailers) assume the commit is present; GetHydratorNote assumes
// FetchNotes ran. These are forward ordering requirements satisfied by the controller's call
// sequence; they are documented per method but not enforced here.
//
// # Future work
//
// The per-identity-clone model trades disk space for safety. In the future the library could be made
// concurrency-safe within a single identity (for example by serializing access to each clone with a
// lock), which would in turn allow multiple identities for the same repo to share one clone to save
// disk space. Those improvements are intentionally left for later.
package git

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/url"
	"os"
	"os/exec"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/util/wait"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/metrics"
	"github.com/argoproj-labs/gitops-promoter/internal/scms"
	"github.com/argoproj-labs/gitops-promoter/internal/types/constants"
	"github.com/argoproj-labs/gitops-promoter/internal/utils/gitpaths"
)

// EnvironmentOperations provides methods for interacting with a specific clone of a Git repository.
//
// EnvironmentOperations is NOT safe for concurrent use within a single identity: its methods operate
// on one bare on-disk repository, so callers must serialize all operations for a given identity.
// Distinct identities use distinct repositories and are independent (see the package documentation
// for details, including the remote-operation caveat).
type EnvironmentOperations struct {
	gap     scms.GitOperationsProvider
	gitRepo *v1alpha1.GitRepository
	blobs   map[string]blobObject
	commits map[string]commitObject

	// remoteRefs is a snapshot of remote ref tips, keyed by full ref name, taken by SnapshotRemoteRefs.
	// A probed ref that does not exist on the remote maps to "". Refs that were never probed, or whose
	// entry was consumed (FetchNotes) or invalidated by a push from this instance, are absent.
	remoteRefs map[string]string

	// localRefs caches local ref tips read by localRefShas, keyed by full ref name, with "" for refs
	// that do not exist locally. Entries are dropped whenever this instance changes the ref.
	localRefs map[string]string

	// historyNotes caches raw promotion-history notes by lowercase commit SHA, filled by
	// LoadHistoryNotes. "" records a commit without a note. The map lives only for this
	// EnvironmentOperations instance, which callers construct per reconcile.
	historyNotes map[string]string

	// rollbackWalks caches rollbackWalk results by tip and activePath for this instance, so rollback
	// detection and BackfillRestoreNotes in the same reconcile walk the active branch once. A commit
	// SHA fixes its first-parent history and contents, so an entry never goes stale.
	rollbackWalks map[rollbackCacheKey]rollbackWalkResult

	identity string
}

// rollbackWalkResult is one rollbackWalk: first-parent commits, newest first, and their content IDs.
type rollbackWalkResult struct {
	commits  []string
	contents []string
}

// HydratorMetadata is an alias to v1alpha1.HydratorMetadata for convenience.
type HydratorMetadata = v1alpha1.HydratorMetadata

// HydratorNotesRef is the git notes reference used by hydrators to store metadata about hydrated commits.
const HydratorNotesRef = "refs/notes/hydrator.metadata"

// CommitMetadata validation matches api/v1alpha1 CommitMetadata CRD rules so status updates do not fail API validation.
var (
	// shaValidPattern: 40 or 64 lowercase hex chars (SHA-1 or SHA-256).
	shaValidPattern = regexp.MustCompile(`^([a-f0-9]{40}|[a-f0-9]{64})$`)
	// repoURLValidPattern: empty or http(s) URL.
	repoURLValidPattern = regexp.MustCompile(`^(https?://.*)?$`)
)

// PromoterHistoryNotesRef is the git notes reference used by the ChangeTransferPolicy controller to store
// promotion-history metadata (the commit message trailers) on merge commits at pull request finalization.
// This keeps history reconstructable even when the SCM rewrites the merge commit message (e.g. squash merges
// or merges performed directly on the SCM).
const PromoterHistoryNotesRef = "refs/notes/promoter.history"

// MaxHydratorNoteFirstParentWalk bounds how many first-parent commits are inspected when the
// proposed branch tip has no hydrator note. Ours-merge conflict resolution adds one commit on
// top of the hydrated tip; a modest limit covers that without scanning deep history.
const MaxHydratorNoteFirstParentWalk = 32

// gitBin is resolved once at package init. CommandContext("git", ...) calls LookPath on every
// invocation; passing the absolute path skips that walk. Missing git is a process configuration
// error, so we panic instead of failing every later command.
var gitBin = mustLookPathGit()

func mustLookPathGit() string {
	path, err := exec.LookPath("git")
	if err != nil {
		panic("git executable not found: " + err.Error())
	}
	return path
}

func gitCommandContext(ctx context.Context, args ...string) *exec.Cmd {
	return exec.CommandContext(ctx, gitBin, args...)
}

// NewEnvironmentOperations creates a new EnvironmentOperations instance. The identity parameter is an opaque,
// caller-supplied identifier (for example the owning object's namespace/name); together with the repo URL it forms
// the clone key, so each identity gets its own on-disk clone. Each identity corresponds to a single environment, so
// the active branch is not part of the key. Callers must serialize operations for a given identity.
func NewEnvironmentOperations(gitRepo *v1alpha1.GitRepository, gap scms.GitOperationsProvider, identity string) *EnvironmentOperations {
	return &EnvironmentOperations{
		gap:          gap,
		gitRepo:      gitRepo,
		identity:     identity,
		blobs:        make(map[string]blobObject),
		commits:      make(map[string]commitObject),
		remoteRefs:   make(map[string]string),
		localRefs:    make(map[string]string),
		historyNotes: make(map[string]string),
	}
}

// cloneKey returns the gitpaths key identifying this environment's on-disk clone.
//
// The key is the repo URL plus the caller-supplied identity, so each identity gets its own clone. This keeps
// concurrent callers that share a repository from interleaving local git operations on a shared working copy.
func (g *EnvironmentOperations) cloneKey() gitpaths.Key {
	return gitpaths.Key{
		RepoURL:  g.gap.GetGitHttpsRepoUrl(*g.gitRepo),
		Identity: g.identity,
	}
}

// ClonePath returns the on-disk path of this environment's registered clone, or "" if it has not been cloned.
//
// ClonePath is concurrency-safe: it only reads from the process-wide clone registry (a sync.Map).
func (g *EnvironmentOperations) ClonePath() string {
	return gitpaths.Get(g.cloneKey())
}

// CloneRepo prepares a bare on-disk repository for this identity if one does not already exist.
// No branch history is downloaded. Callers fetch the refs they need; the remote has no fetch
// refspec, so a later fetch cannot pull every branch by default.
func (g *EnvironmentOperations) CloneRepo(ctx context.Context) error {
	if g.ClonePath() != "" {
		// Already cloned
		return nil
	}

	logger := log.FromContext(ctx)

	path, err := os.MkdirTemp("", "*")
	if err != nil {
		return fmt.Errorf("failed to create temp directory: %w", err)
	}
	logger.V(4).Info("Created directory", "directory", path)

	start := time.Now()
	stdout, stderr, err := g.initClone(ctx, path)
	metrics.RecordGitOperation(g.gitRepo, metrics.GitOperationClone, metrics.GitOperationResultFromError(err), time.Since(start))
	if err != nil {
		logger.Error(err, "Cloned repo failed", "repo", g.gap.GetGitHttpsRepoUrl(*g.gitRepo), "stdout", stdout, "stderr", stderr)
		if removeErr := os.RemoveAll(path); removeErr != nil {
			err = fmt.Errorf("%w (failed to remove incomplete clone %q: %w)", err, path, removeErr)
		}
		return err
	}

	logger.V(4).Info("Cloned repo successful", "repo", g.gap.GetGitHttpsRepoUrl(*g.gitRepo), "identity", g.identity)

	gitpaths.Set(g.cloneKey(), path)

	return nil
}

// initClone creates a bare partial clone with no configured fetch refspec. Branch objects arrive
// only through a later fetch that names them. Blobs stay promisor objects until something reads them.
// Command output is returned for the caller to log. It is not included in the error, which is what
// surfaces on the reconcile.
func (g *EnvironmentOperations) initClone(ctx context.Context, dir string) (string, string, error) {
	repoURL := g.gap.GetGitHttpsRepoUrl(*g.gitRepo)
	args := []string{"init", "--bare"}
	stdout, stderr, err := g.runCmd(ctx, dir, args...)
	if err != nil {
		return stdout, stderr, fmt.Errorf("git %s failed: %w", strings.Join(args, " "), cmdFailure(err, stderr))
	}

	// The URL is caller-controlled. git config owns its quoting; writing it with Go's %q is a
	// different escape language and can make the config file unreadable.
	stdout, stderr, err = g.runCmd(ctx, dir, "config", "remote.origin.url", repoURL)
	if err != nil {
		return stdout, stderr, fmt.Errorf("git config remote.origin.url failed: %w", cmdFailure(err, stderr))
	}

	// The remaining keys are fixed. This is a new repository, so append them directly instead of
	// paying for a subprocess and a credential lookup per key.
	config, err := os.OpenFile(path.Join(dir, "config"), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		return "", "", fmt.Errorf("failed to open clone config: %w", err)
	}
	_, writeErr := config.WriteString(`
[remote "origin"]
	promisor = true
	partialclonefilter = blob:none
[extensions]
	partialClone = origin
[user]
	name = GitOps Promoter
	email = GitOpsPromoter@argoproj.io
`)
	closeErr := config.Close()
	if writeErr != nil {
		return "", "", fmt.Errorf("failed to write clone config: %w", writeErr)
	}
	if closeErr != nil {
		return "", "", fmt.Errorf("failed to close clone config: %w", closeErr)
	}
	return "", "", nil
}

// cmdFailure drops command output from err. runCmd appends stderr to the error text, and that text
// is logged separately by the caller rather than returned to the reconcile.
func cmdFailure(err error, stderr string) error {
	if stderr == "" {
		return err
	}
	if cause := errors.Unwrap(err); cause != nil {
		return cause
	}
	return err
}

// RemoveClone deletes this environment's on-disk clone and forgets it, so a later CloneRepo for the
// same identity clones afresh. It is a no-op when there is no clone. Use it for short-lived
// identities whose clone would otherwise stay on disk for the life of the process.
func (g *EnvironmentOperations) RemoveClone() error {
	path := g.ClonePath()
	if path == "" {
		return nil
	}
	gitpaths.Delete(g.cloneKey())
	if err := os.RemoveAll(path); err != nil {
		return fmt.Errorf("failed to remove clone %q: %w", path, err)
	}
	return nil
}

func buildHydratorMetadataPath(activePath string) string {
	if activePath == "" {
		return "hydrator.metadata"
	}
	return path.Join(activePath, "hydrator.metadata")
}

// MalformedHydratorMetadataError reports that a hydrator.metadata blob was present at the requested
// revision but did not parse as hydrator metadata. It is distinct both from a missing file and from
// git or infrastructure failures, so callers that intentionally degrade on unusable metadata (for
// example promotion-history note writing, which keeps its trailer snapshot instead) can match it with
// errors.AsType rather than treating it as retryable.
type MalformedHydratorMetadataError struct {
	Err error
	// Revision is the revision the blob was read from: a commit SHA or a ref such as origin/<branch>.
	Revision string
	Path     string
}

// Error implements the error interface for MalformedHydratorMetadataError.
func (e *MalformedHydratorMetadataError) Error() string {
	return fmt.Sprintf("could not unmarshal metadata file %q at revision %q: %v", e.Path, e.Revision, e.Err)
}

// Unwrap exposes the underlying decode failure.
func (e *MalformedHydratorMetadataError) Unwrap() error { return e.Err }

// SnapshotRemoteRefs records the current remote tips of the given branches and of both notes refs
// (HydratorNotesRef, PromoterHistoryNotesRef) with a single ls-remote. Later GetBranchSha and
// FetchNotes calls on this instance use the snapshot to skip fetching refs whose local copy already
// matches the remote, so a reconcile where nothing changed costs one network round trip instead of
// one per branch and notes ref.
//
// Taking a snapshot is optional: without one, GetBranchSha and FetchNotes probe the remote
// themselves. On error the snapshot is left unchanged and callers may carry on; the later calls then
// fall back to their own probes or fetches.
//
// Read-only: queries the remote only; never touches the clone.
func (g *EnvironmentOperations) SnapshotRemoteRefs(ctx context.Context, branches ...string) error {
	refs := make([]string, 0, len(branches)+2)
	for _, branch := range branches {
		refs = append(refs, branchRef(branch))
	}
	refs = append(refs, HydratorNotesRef, PromoterHistoryNotesRef)

	snapshot, err := lsRemoteRefs(ctx, g.gap, g.gitRepo, refs...)
	if err != nil {
		return err
	}
	maps.Copy(g.remoteRefs, snapshot)

	// Read the matching local tips in one go as well, so the comparisons in GetBranchSha and FetchNotes
	// don't each spawn git. Best effort: they read whatever is missing on their own.
	if g.ClonePath() != "" {
		localRefs := make([]string, 0, len(refs))
		for _, branch := range branches {
			localRefs = append(localRefs, TrackingRef(branch))
		}
		localRefs = append(localRefs, HydratorNotesRef, PromoterHistoryNotesRef)
		if _, err := g.localRefShas(ctx, localRefs...); err != nil {
			log.FromContext(ctx).V(4).Info("failed to read local refs for snapshot", "error", err)
		}
	}
	return nil
}

// forgetRemoteRef drops a ref from the remote snapshot after this instance changed it on the remote,
// so later calls re-probe instead of trusting the pre-push value.
func (g *EnvironmentOperations) forgetRemoteRef(ref string) {
	delete(g.remoteRefs, ref)
}

// forgetLocalRef drops a ref from the local ref cache after this instance changed (or may have
// changed) it in the clone, so the next localRefShas reads it again.
func (g *EnvironmentOperations) forgetLocalRef(ref string) {
	delete(g.localRefs, ref)
}

func branchRef(branch string) string {
	return "refs/heads/" + branch
}

// TrackingRef returns the full name of the clone's remote-tracking ref for branch,
// refs/remotes/origin/<branch>, which GetBranchSha and FetchBranch keep up to date. Read a branch by
// this name, not by origin/<branch>: git resolves the short name to a tag refs/tags/origin/<branch>
// before the remote-tracking ref.
func TrackingRef(branch string) string {
	return "refs/remotes/origin/" + branch
}

// lsRemoteRefs runs a single ls-remote for the given full ref names and returns the remote SHA of each.
// Every requested ref is present in the result; refs that do not exist on the remote map to "".
//
// lsRemoteRefs is concurrency-safe: it queries the remote directly and uses no on-disk clone.
func lsRemoteRefs(ctx context.Context, gap scms.GitOperationsProvider, gitRepo *v1alpha1.GitRepository, refs ...string) (map[string]string, error) {
	logger := log.FromContext(ctx)

	start := time.Now()
	args := make([]string, 0, 2+len(refs))
	args = append(args, "ls-remote", gap.GetGitHttpsRepoUrl(*gitRepo))
	args = append(args, refs...)
	stdout, stderr, err := runCmd(ctx, gap, "", args...)
	metrics.RecordGitOperation(gitRepo, metrics.GitOperationLsRemote, metrics.GitOperationResultFromError(err), time.Since(start))
	if err != nil {
		logger.Error(err, "could not git ls-remote", "gitError", stderr)
		return nil, err
	}

	shas := make(map[string]string, len(refs))
	for _, ref := range refs {
		shas[ref] = ""
	}
	for line := range strings.SplitSeq(strings.TrimSpace(stdout), "\n") {
		sha, ref, found := strings.Cut(line, "\t")
		if !found {
			continue
		}
		// ls-remote patterns match on the ref name's tail, so keep exact matches only.
		if _, requested := shas[ref]; requested {
			shas[ref] = sha
		}
	}

	logger.V(4).Info("ls-remote snapshot", "refs", shas)
	return shas, nil
}

// localRefShas returns the local SHA of each of the given full ref names, with "" for refs that do
// not exist locally. Refs not already in the local ref cache are read with a single for-each-ref.
//
// Read-only: never mutates the clone's index/worktree/HEAD.
func (g *EnvironmentOperations) localRefShas(ctx context.Context, refs ...string) (map[string]string, error) {
	gitPath := g.ClonePath()
	if gitPath == "" {
		return nil, fmt.Errorf("no repo path found for repo %q", g.gitRepo.Name)
	}

	var uncached []string
	for _, ref := range refs {
		if _, ok := g.localRefs[ref]; !ok {
			uncached = append(uncached, ref)
		}
	}

	if len(uncached) > 0 {
		args := make([]string, 0, 2+len(uncached))
		args = append(args, "for-each-ref", "--format=%(objectname) %(refname)")
		args = append(args, uncached...)
		stdout, stderr, err := g.runCmd(ctx, gitPath, args...)
		if err != nil {
			return nil, fmt.Errorf("failed to read local refs: %w (stderr: %s)", err, stderr)
		}

		read := make(map[string]string, len(uncached))
		for _, ref := range uncached {
			read[ref] = ""
		}
		for line := range strings.SplitSeq(strings.TrimSpace(stdout), "\n") {
			sha, ref, found := strings.Cut(line, " ")
			if !found {
				continue
			}
			// for-each-ref patterns also match refs nested below them, so keep exact matches only.
			if _, requested := read[ref]; requested {
				read[ref] = sha
			}
		}
		maps.Copy(g.localRefs, read)
	}

	shas := make(map[string]string, len(refs))
	for _, ref := range refs {
		shas[ref] = g.localRefs[ref]
	}
	return shas, nil
}

// GetBranchSha fetches the given branch when needed and returns the commit SHA at origin/<branch>.
//
// The fetch is skipped when the branch's current remote SHA equals the clone's own origin/<branch>
// ref: the commit is then already present locally, so rev-parse resolves the tip without a network
// fetch. The remote SHA comes from the SnapshotRemoteRefs snapshot when the branch was part of it,
// otherwise from a live ls-remote taken here, right before the fetch would run. Comparing against the
// clone's own ref keeps the skip decision self-contained: it never relies on a SHA observed by a
// different clone/identity or recorded by an earlier reconcile.
//
// lastKnownHydratedSha is the tip the caller observed on a previous reconcile. When the branch is not
// in the snapshot and lastKnownHydratedSha is empty (no SHA has been observed yet, so a fetch is
// likely needed anyway), the ls-remote probe is skipped and the branch is always fetched.
//
// Hydrator dry metadata for the tip is not read here; callers that need it should prefetch the tip
// (for example via LoadCommitAndMetadataBlobs) and use GetShaMetadataFromFile.
//
// Read-only: fetches the branch ref and reads from refs/object DB; never mutates the clone's
// index/worktree/HEAD.
func (g *EnvironmentOperations) GetBranchSha(ctx context.Context, branch, lastKnownHydratedSha string) (string, error) {
	logger := log.FromContext(ctx)

	gitPath := g.ClonePath()
	if gitPath == "" {
		return "", fmt.Errorf("no repo path found for repo %q", g.gitRepo.Name)
	}

	logger.V(4).Info("git path", "path", gitPath)

	remoteSha, probed := g.remoteRefs[branchRef(branch)]
	if !probed && lastKnownHydratedSha != "" {
		remoteHeads, err := LsRemote(ctx, g.gap, g.gitRepo, branch)
		if err != nil {
			logger.V(4).Info("ls-remote probe failed, falling back to unconditional fetch", "branch", branch, "error", err)
		} else {
			remoteSha = remoteHeads[branch]
		}
	}

	if remoteSha != "" {
		tracking := TrackingRef(branch)
		local, err := g.localRefShas(ctx, tracking)
		if err != nil {
			return "", err
		}
		if local[tracking] == remoteSha {
			logger.V(4).Info("local branch already matches remote, skipping fetch", "branch", branch, "sha", remoteSha)
			return remoteSha, nil
		}
	}

	if err := g.FetchBranch(ctx, branch); err != nil {
		return "", err
	}

	// Get the SHA of the remote branch
	stdout, stderr, err := g.runCmd(ctx, gitPath, "rev-parse", "--verify", TrackingRef(branch))
	if err != nil {
		logger.Error(err, "could not get branch sha", "gitError", stderr)
		return "", fmt.Errorf("failed to get SHA for branch %q: %w", branch, err)
	}

	sha := strings.TrimSpace(stdout)
	logger.V(4).Info("Got branch sha", "branch", branch, "sha", sha)
	return sha, nil
}

// FetchBranch fetches the given branch from origin so origin/<branch> reflects the latest remote state.
//
// Read-only: updates the remote-tracking ref only; never mutates the clone's index/worktree/HEAD.
func (g *EnvironmentOperations) FetchBranch(ctx context.Context, branch string) error {
	logger := log.FromContext(ctx)
	gitPath := g.ClonePath()
	if gitPath == "" {
		return fmt.Errorf("no repo path found for repo %q", g.gitRepo.Name)
	}

	start := time.Now()
	// The destination is explicit because the clone has no remote.origin.fetch wildcard.
	// `git fetch origin <branch>` would store FETCH_HEAD only and leave origin/<branch> unset.
	// --no-tags: with a destination, git also fetches every tag that points into the branch, and
	// nothing here reads tags.
	refspec := "+" + branchRef(branch) + ":" + TrackingRef(branch)
	_, stderr, err := g.runCmd(ctx, gitPath, "fetch", "--no-tags", "origin", refspec)
	g.forgetLocalRef(TrackingRef(branch))
	metrics.RecordGitOperation(g.gitRepo, metrics.GitOperationFetch, metrics.GitOperationResultFromError(err), time.Since(start))
	if err != nil {
		logger.Error(err, "could not fetch branch", "gitError", stderr)
		return fmt.Errorf("failed to fetch branch %q: %w", branch, err)
	}
	logger.V(4).Info("Fetched branch", "branch", branch)

	return nil
}

// SanitizeReferences clears only the fields that fail API validation (Sha, RepoURL) so status updates succeed. Reference items are kept.
func SanitizeReferences(ctx context.Context, refs []v1alpha1.RevisionReference) []v1alpha1.RevisionReference {
	logger := log.FromContext(ctx)
	for i := range refs {
		c := refs[i].Commit
		if c == nil {
			continue
		}
		if c.Sha != "" && !shaValidPattern.MatchString(c.Sha) {
			truncatedSha := c.Sha
			if len(truncatedSha) > 64 {
				// Truncate to avoid untrusted input blowing up logs.
				truncatedSha = truncatedSha[:64]
			}
			logger.Info("Discarding invalid Sha in hydrator.metadata references", "index", i, "truncatedSha", truncatedSha)
			c.Sha = ""
		}
		if c.RepoURL == "" {
			continue
		}
		validURL := repoURLValidPattern.MatchString(c.RepoURL)
		if validURL {
			// ParseRequestURI is what k8s CEL validation uses: https://github.com/kubernetes/apiextensions-apiserver/blob/ab2ddc498e31f2701200bff261e89120b3d929c3/pkg/apiserver/schema/cel/library/urls.go#L233
			u, err := url.ParseRequestURI(c.RepoURL)
			validURL = err == nil && u != nil && (u.Scheme == "http" || u.Scheme == "https")
		}
		if validURL {
			continue
		}
		truncatedRepoURL := c.RepoURL
		if len(truncatedRepoURL) > 100 {
			// Truncate to avoid untrusted input blowing up logs.
			truncatedRepoURL = truncatedRepoURL[:100]
		}
		logger.Info("Discarding invalid RepoURL in hydrator.metadata references", "index", i, "truncatedRepoURL", truncatedRepoURL)
		c.RepoURL = ""
	}
	return refs
}

// GetShaMetadataFromFile retrieves commit metadata from the hydrator.metadata file for a given SHA.
//
// Read-only: never mutates the clone's index/worktree/HEAD. Requires the SHA's objects to have been
// fetched.
//
// When the path is absent from the commit's tree, returns an empty CommitShaState and a nil error so
// callers can degrade gracefully (for example pre-promotion commits without activePath metadata).
// Transient read failures (network, promisor/lazy-fetch, unknown revisions) are returned as errors.
func (g *EnvironmentOperations) GetShaMetadataFromFile(ctx context.Context, sha, activePath string) (v1alpha1.CommitShaState, error) {
	logger := log.FromContext(ctx)

	if g.ClonePath() == "" {
		return v1alpha1.CommitShaState{}, fmt.Errorf("no repo path found for repo %q", g.gitRepo.Name)
	}

	metaPath := buildHydratorMetadataPath(activePath)
	ref := sha + ":" + metaPath
	obj, err := g.getBlob(ctx, ref)
	if err != nil {
		return v1alpha1.CommitShaState{}, err
	}
	if obj.Missing {
		// cat-file --batch reports both "path absent from tree" and "unknown SHA" as missing.
		// Only degrade when the commit itself exists; unknown revisions must stay errors.
		// A commit already in the per-reconcile cache is known to exist without spawning git.
		_, cached := g.commits[strings.ToLower(sha)]
		if cached || g.CommitExists(ctx, sha) {
			logger.V(4).Info("hydrator metadata path not present in commit", "sha", sha, "path", metaPath)
			return v1alpha1.CommitShaState{}, nil
		}
		logger.V(4).Info("could not git cat-file blob", "sha", sha, "ref", ref)
		return v1alpha1.CommitShaState{}, fmt.Errorf("failed to read hydrator.metadata from commit %q: blob %q is missing", sha, ref)
	}
	logger.V(4).Info("Got metadata file", "sha", sha, "file", string(obj.Data))

	var hydratorFile HydratorMetadata
	err = json.Unmarshal(obj.Data, &hydratorFile)
	if err != nil {
		return v1alpha1.CommitShaState{}, &MalformedHydratorMetadataError{Revision: sha, Path: metaPath, Err: err}
	}

	// Use the HTTPS URL from the SCM provider instead of the repoURL from hydrator.metadata
	// to ensure compatibility with the UI which expects HTTP(S) URLs. ArgoCD may use SSH URLs
	// in its hydrator.metadata which won't work for creating web links.
	// Strip the .git suffix as the UI appends /commit/{sha} directly.
	httpsRepoURL := strings.TrimSuffix(g.gap.GetGitHttpsRepoUrl(*g.gitRepo), ".git")

	// Sanitize references so status updates do not fail CRD validation; clear only invalid fields.
	references := SanitizeReferences(ctx, hydratorFile.References)

	commitState := v1alpha1.CommitShaState{
		Sha:        hydratorFile.DrySha,
		CommitTime: hydratorFile.Date,
		RepoURL:    httpsRepoURL,
		Author:     hydratorFile.Author,
		Subject:    hydratorFile.Subject,
		Body:       hydratorFile.Body,
		References: references,
	}

	return commitState, nil
}

// GetShaMetadataFromGit retrieves commit metadata by running git commands for a given SHA.
//
// Read-only: never mutates the clone's index/worktree/HEAD. Requires the SHA's commit object to have
// been fetched.
func (g *EnvironmentOperations) GetShaMetadataFromGit(ctx context.Context, sha string) (v1alpha1.CommitShaState, error) {
	if g.ClonePath() == "" {
		return v1alpha1.CommitShaState{}, fmt.Errorf("no repo path found for repo %q", g.gitRepo.Name)
	}

	commit, err := g.getCommit(ctx, sha)
	if err != nil {
		return v1alpha1.CommitShaState{}, fmt.Errorf("failed to get commit metadata for hydrated SHA %q: %w", sha, err)
	}
	return commit.State, nil
}

// LsRemote returns a map of branch names to SHAs for the given branches using git ls-remote.
// Every requested branch must exist on the remote, or LsRemote returns an error naming the missing ones.
//
// Each branch is asked for by its full ref name and only exact matches are kept. ls-remote matches a
// pattern against the tail of each ref name, so a bare branch name would also select every branch
// whose name ends with it (environment/production would select team/environment/production).
//
// LsRemote is concurrency-safe: it queries the remote directly and uses no on-disk clone or other shared state.
func LsRemote(ctx context.Context, gap scms.GitOperationsProvider, gitRepo *v1alpha1.GitRepository, branches ...string) (map[string]string, error) {
	logger := log.FromContext(ctx)

	refs := make([]string, len(branches))
	for i, branch := range branches {
		refs[i] = branchRef(branch)
	}
	remoteRefs, err := lsRemoteRefs(ctx, gap, gitRepo, refs...)
	if err != nil {
		return nil, err
	}

	shas := make(map[string]string, len(branches))
	missingBranches := make([]string, 0)
	for _, branch := range branches {
		sha := remoteRefs[branchRef(branch)]
		if sha == "" {
			missingBranches = append(missingBranches, branch)
			continue
		}
		shas[branch] = sha
	}
	if len(missingBranches) > 0 {
		return nil, fmt.Errorf("missing branches: [%s] (these branches may not exist yet - check your PromotionStrategy to verify the environment branches have been created)", strings.Join(missingBranches, ", "))
	}

	logger.Info("ls-remote called", "repoUrl", gap.GetGitHttpsRepoUrl(*gitRepo), "branches", branches, "shas", shas)

	return shas, nil
}

// runCmd runs a git command in the given directory with the provided arguments and returns stdout, stderr, and error.
func (g *EnvironmentOperations) runCmd(ctx context.Context, directory string, args ...string) (string, string, error) {
	return runCmdWithEnv(ctx, g.gap, directory, nil, args...)
}

// runCmdWithEnv is like runCmd but sets additional environment variables (for example
// GIT_INDEX_FILE) on top of the standard auth env. It is used by the plumbing-based merges, which
// build trees in a temporary index so the clone's real index and worktree are never touched.
func (g *EnvironmentOperations) runCmdWithEnv(ctx context.Context, directory string, extraEnv []string, args ...string) (string, string, error) {
	return runCmdWithEnv(ctx, g.gap, directory, extraEnv, args...)
}

// runCmd runs a git command with the provided arguments and returns stdout, stderr, and error.
func runCmd(ctx context.Context, gap scms.GitOperationsProvider, directory string, args ...string) (string, string, error) {
	return runCmdWithEnv(ctx, gap, directory, nil, args...)
}

// proxyRelatedEnvVars returns proxy/TLS env vars from the current process so git subprocesses
// honor HTTPS_PROXY and GIT_SSL_CAINFO when the controller is run behind an MITM proxy.
// cmd.Env replaces the entire child environment; without this, git bypasses the proxy.
func proxyRelatedEnvVars() []string {
	var out []string
	for _, key := range []string{
		"HTTPS_PROXY", "https_proxy",
		"HTTP_PROXY", "http_proxy",
		"NO_PROXY", "no_proxy",
		"GIT_SSL_CAINFO", "SSL_CERT_FILE",
	} {
		if v := os.Getenv(key); v != "" {
			out = append(out, key+"="+v)
		}
	}
	return out
}

// gitChildEnv is the environment for git subprocesses. cmd.Env replaces the child environment
// entirely, so auth, PATH, and proxy/TLS vars from this process must be copied explicitly.
func gitChildEnv(user, token string, extraEnv []string) []string {
	env := []string{
		"GIT_ASKPASS=promoter_askpass.sh", // Needs to be on path
		"GIT_USERNAME=" + user,
		"GIT_PASSWORD=" + token,
		"PATH=" + os.Getenv("PATH"),
		"GIT_TERMINAL_PROMPT=0",
	}
	env = append(env, proxyRelatedEnvVars()...)
	return append(env, extraEnv...)
}

// gitHTTPHeaderEnv sets http.<urlPrefix>.extraHeader through git's env-based config, which keeps the header out
// of the process arguments.
func gitHTTPHeaderEnv(urlPrefix, header string) []string {
	return []string{
		"GIT_CONFIG_COUNT=1",
		"GIT_CONFIG_KEY_0=http." + urlPrefix + ".extraHeader",
		"GIT_CONFIG_VALUE_0=" + header,
	}
}

// runCmdWithEnv runs a git command, appending extraEnv to the standard auth environment, and
// returns stdout, stderr, and error.
func runCmdWithEnv(ctx context.Context, gap scms.GitOperationsProvider, directory string, extraEnv []string, args ...string) (string, string, error) {
	return runCmdWithEnvAndStdin(ctx, gap, directory, extraEnv, nil, args...)
}

// runCmdWithEnvAndStdin is the single place git subprocesses are run. It is like runCmdWithEnv but
// feeds the command stdin, which the batched readers (cat-file --batch, log --stdin) use to pass
// their request list. A nil stdin means the command reads from /dev/null.
func runCmdWithEnvAndStdin(ctx context.Context, gap scms.GitOperationsProvider, directory string, extraEnv []string, stdin io.Reader, args ...string) (string, string, error) {
	user, err := gap.GetUser(ctx)
	if err != nil {
		return "", "", fmt.Errorf("failed to get user: %w", err)
	}

	token, err := gap.GetToken(ctx)
	if err != nil {
		return "", "", fmt.Errorf("failed to get token: %w", err)
	}

	env := gitChildEnv(user, token, extraEnv)
	if headerProvider, ok := gap.(scms.GitHTTPHeaderProvider); ok {
		urlPrefix, header, err := headerProvider.GetGitHTTPHeader(ctx)
		if err != nil {
			return "", "", fmt.Errorf("failed to get git HTTP header: %w", err)
		}
		if header != "" {
			env = append(env, gitHTTPHeaderEnv(urlPrefix, header)...)
		}
	}

	cmd := gitCommandContext(ctx, args...)
	cmd.Env = env
	var stdoutBuf bytes.Buffer
	var stderrBuf bytes.Buffer
	cmd.Stdout = &stdoutBuf
	cmd.Stderr = &stderrBuf
	cmd.Stdin = stdin
	cmd.Dir = directory

	if err = cmd.Start(); err != nil {
		return "", "failed to start", fmt.Errorf("failed to start git command: %w", err)
	}

	if err = cmd.Wait(); err != nil {
		stdErr := stderrBuf.String()
		if stdErr != "" {
			return stdoutBuf.String(), stdErr, fmt.Errorf("%w: %s", err, stdErr)
		}
		return stdoutBuf.String(), stdErr, err
	}

	return stdoutBuf.String(), stderrBuf.String(), nil
}

// HasConflict checks if there is a merge conflict between the proposed branch and the active branch using git merge-tree.
//
// Read-only: uses merge-tree --write-tree, a stateless check that writes only loose objects and never
// mutates the clone's index/worktree/HEAD. Requires origin/<active> and origin/<proposed> to have
// been fetched (GetBranchSha earlier in the reconcile).
func (g *EnvironmentOperations) HasConflict(ctx context.Context, proposedBranch, activeBranch string) (bool, error) {
	logger := log.FromContext(ctx)
	repoPath := g.ClonePath()

	// The result only depends on the two tip commits, so it is memoized per repository and commit
	// pair. CTP calls this from gitMergeStrategyOurs on every reconcile where proposed ≠ active —
	// an open promotion waiting on gates, webhooks, or the periodic requeue, often with unchanged
	// tips. The first check still runs merge-tree; later reconciles in this process do not. Fully
	// synced envs never get here (the controller skips when the SHAs are equal). Tips come from
	// the local ref cache and are passed to merge-tree as SHAs so the cached answer is for exactly
	// the commits that were checked.
	activeRev, proposedRev := TrackingRef(activeBranch), TrackingRef(proposedBranch)
	var key conflictKey
	if tips, err := g.localRefShas(ctx, TrackingRef(activeBranch), TrackingRef(proposedBranch)); err == nil &&
		tips[TrackingRef(activeBranch)] != "" && tips[TrackingRef(proposedBranch)] != "" {
		activeRev, proposedRev = tips[TrackingRef(activeBranch)], tips[TrackingRef(proposedBranch)]
		key = conflictKey{repoURL: g.gap.GetGitHttpsRepoUrl(*g.gitRepo), activeSha: activeRev, proposedSha: proposedRev}
		if conflict, ok := conflicts.get(key); ok {
			logger.V(4).Info("Using cached merge-tree result", "proposedBranch", proposedBranch, "activeBranch", activeBranch, "conflict", conflict)
			return conflict, nil
		}
	}

	// Use git merge-tree --write-tree to perform a stateless merge check
	// With --write-tree, git exits with code 1 if conflicts exist, and writes conflict info to stdout
	stdout, stderr, err := g.runCmd(ctx, repoPath, "merge-tree", "--write-tree", activeRev, proposedRev)
	if err != nil {
		// Unrelated histories cannot be inspected by merge-tree, but they need the same
		// resolution as a content conflict: create an ours-style merge commit on proposed
		// that keeps its tree and records both branch tips as parents. That commit establishes
		// the merge-base required by the subsequent pull request.
		//
		// NOTE: we're intentionally taking on the risk of blowing away someone's unrelated
		// proposed branch contents when adopted by Promoter. While that's always a possibility,
		// the likelihood that we're making a mistake is higher with two branches that don't
		// even share a history.
		if strings.Contains(stderr, "refusing to merge unrelated histories") {
			logger.Info("Unrelated branch histories detected via merge-tree --write-tree", "proposedBranch", proposedBranch, "activeBranch", activeBranch)
			conflicts.put(key, true)
			return true, nil
		}
		// Exit code 1 with conflict info means conflicts were detected.
		if strings.Contains(stdout, "CONFLICT") {
			logger.V(4).Info("Merge conflict detected via merge-tree --write-tree", "proposedBranch", proposedBranch, "activeBranch", activeBranch)
			conflicts.put(key, true)
			return true, nil
		}
		// Some other error occurred
		logger.Error(err, "could not run merge-tree --write-tree", "proposedBranch", proposedBranch, "activeBranch", activeBranch, "stdout", stdout, "stderr", stderr)
		return false, fmt.Errorf("failed to run merge-tree for branches %q and %q: %w", activeBranch, proposedBranch, err)
	}

	// Exit code 0 means clean merge - stdout contains the resulting tree SHA
	logger.V(4).Info("No merge conflicts detected via merge-tree --write-tree", "proposedBranch", proposedBranch, "activeBranch", activeBranch, "mergeTreeSHA", strings.TrimSpace(stdout))
	conflicts.put(key, false)
	return false, nil
}

// conflictKey identifies one merge-tree conflict check: the repository and the two commits merged.
type conflictKey struct {
	repoURL     string
	activeSha   string
	proposedSha string
}

// maxCachedConflicts bounds the process-wide merge-tree result cache. Each entry is a few hundred
// bytes; the cache is simply reset when full since stale commit pairs are never asked about again.
const maxCachedConflicts = 4096

// conflictCache memoizes merge-tree conflict results by commit pair. It is shared by every
// EnvironmentOperations in the process and is concurrency-safe.
type conflictCache struct {
	results map[conflictKey]bool
	mu      sync.Mutex
}

var conflicts = &conflictCache{results: make(map[conflictKey]bool)}

func (c *conflictCache) get(key conflictKey) (bool, bool) {
	if key == (conflictKey{}) {
		return false, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	conflict, ok := c.results[key]
	return conflict, ok
}

func (c *conflictCache) put(key conflictKey, conflict bool) {
	if key == (conflictKey{}) {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.results) >= maxCachedConflicts {
		clear(c.results)
	}
	c.results[key] = conflict
}

// MergeWithOursStrategy merges the active branch into the proposed branch using the "ours" strategy
// and pushes the result to the proposed branch.
//
// Operates on the object DB only: it builds the merge commit with commit-tree and pushes it directly,
// never checking out or otherwise mutating the clone's worktree/index/HEAD (see the package "Clone
// state invariant" docs). Requires origin/<proposed> and origin/<active> to have been fetched
// (GetBranchSha earlier in the reconcile).
func (g *EnvironmentOperations) MergeWithOursStrategy(ctx context.Context, proposedBranch, activeBranch string) error {
	logger := log.FromContext(ctx)
	gitPath := g.ClonePath()

	proposedRef := TrackingRef(proposedBranch)
	activeRef := TrackingRef(activeBranch)

	// The "ours" strategy keeps proposed's tree wholesale and records active as a second parent. We
	// build that commit directly from the already-fetched refs, so nothing is checked out and the
	// clone's worktree/index are never touched.
	treeSha, stderr, err := g.runCmd(ctx, gitPath, "rev-parse", proposedRef+"^{tree}")
	if err != nil {
		logger.Error(err, "Failed to resolve proposed tree", "proposedBranch", proposedBranch, "stderr", stderr)
		return fmt.Errorf("failed to resolve tree for branch %q: %w (stderr: %s)", proposedBranch, err, stderr)
	}
	treeSha = strings.TrimSpace(treeSha)

	commitMessage := fmt.Sprintf("Merge %s into %s (ours)", activeBranch, proposedBranch)
	commitSha, err := g.commitTree(ctx, treeSha, []string{proposedRef, activeRef}, commitMessage)
	if err != nil {
		logger.Error(err, "Failed to create merge commit", "proposedBranch", proposedBranch, "activeBranch", activeBranch)
		return fmt.Errorf("failed to create 'ours' merge commit for branch %q: %w", proposedBranch, err)
	}

	// Push the computed commit straight to the remote proposed ref; no local branch, no checkout.
	// origin/<proposed> stays at the pre-push tip until the next fetch. This clone has no fetch
	// refspec, so git push does not move that remote-tracking ref.
	_, stderr, err = g.runCmd(ctx, gitPath, "push", "origin", commitSha+":refs/heads/"+proposedBranch)
	g.forgetRemoteRef(branchRef(proposedBranch))
	g.forgetLocalRef(TrackingRef(proposedBranch))
	if err != nil {
		logger.Error(err, "Failed to push merged branch", "proposedBranch", proposedBranch, "activeBranch", activeBranch, "stderr", stderr)
		return fmt.Errorf("failed to push merged branch %q: %w (stderr: %s)", proposedBranch, err, stderr)
	}

	logger.Info("Successfully merged branches with 'ours' strategy", "proposedBranch", proposedBranch, "activeBranch", activeBranch)
	return nil
}

// MergeWithOursStrategyForPath resolves conflicts by taking proposed branch content only within activePath and
// active branch content everywhere else, then pushes the result to the proposed branch.
//
// Operates on the object DB only: it assembles the resolved tree in a temporary index (via
// GIT_INDEX_FILE), creates the merge commit with commit-tree, and pushes it directly. The clone's
// real index/worktree/HEAD are never touched, so this cannot be wedged by — or leave behind — a
// dirty worktree or an in-progress merge (see the package "Clone state invariant" docs). Requires
// origin/<proposed> and origin/<active> to have been fetched (GetBranchShas earlier in the reconcile).
func (g *EnvironmentOperations) MergeWithOursStrategyForPath(ctx context.Context, proposedBranch, activeBranch, activePath string) error {
	logger := log.FromContext(ctx)
	gitPath := g.ClonePath()

	proposedRef := TrackingRef(proposedBranch)
	activeRef := TrackingRef(activeBranch)

	// Active wins outside activePath, proposed wins inside it (including deletions).
	treeSha, err := g.overlayPathTree(ctx, activeRef, proposedRef, activePath)
	if err != nil {
		logger.Error(err, "Failed to build path-scoped tree", "proposedBranch", proposedBranch, "activeBranch", activeBranch, "activePath", activePath)
		return fmt.Errorf("failed to build path-scoped tree for branch %q: %w", proposedBranch, err)
	}

	// Parents are [proposed, active], preserving the "ours"-style topology so the subsequent SCM
	// merge stays clean.
	commitSha, err := g.commitTree(ctx, treeSha, []string{proposedRef, activeRef}, "Resolve conflicts for "+activePath)
	if err != nil {
		logger.Error(err, "Failed to create path-scoped merge commit", "proposedBranch", proposedBranch, "activeBranch", activeBranch, "activePath", activePath)
		return fmt.Errorf("failed to create path-scoped merge commit for branch %q: %w", proposedBranch, err)
	}

	// Push the computed commit straight to the remote proposed ref; no local branch, no checkout.
	// origin/<proposed> stays at the pre-push tip until the next fetch. This clone has no fetch
	// refspec, so git push does not move that remote-tracking ref.
	_, stderr, err := g.runCmd(ctx, gitPath, "push", "origin", commitSha+":refs/heads/"+proposedBranch)
	g.forgetRemoteRef(branchRef(proposedBranch))
	g.forgetLocalRef(TrackingRef(proposedBranch))
	if err != nil {
		logger.Error(err, "Failed to push merged branch", "proposedBranch", proposedBranch, "activeBranch", activeBranch, "stderr", stderr)
		return fmt.Errorf("failed to push merged branch %q: %w (stderr: %s)", proposedBranch, err, stderr)
	}

	logger.Info("Successfully merged branches with path-scoped strategy", "proposedBranch", proposedBranch, "activeBranch", activeBranch, "activePath", activePath)
	return nil
}

// GetRevListFirstParent retrieves the first-parent commit SHAs starting at revision using git rev-list.
// revision may be a branch ref (e.g. origin/main) or a commit SHA.
//
// Read-only: never mutates the clone's index/worktree/HEAD. Requires the revision's commits to have
// been fetched.
func (g *EnvironmentOperations) GetRevListFirstParent(ctx context.Context, revision string, maxCount int) ([]string, error) {
	logger := log.FromContext(ctx)

	gitPath := g.ClonePath()
	if gitPath == "" {
		return nil, fmt.Errorf("no repo path found for repo %q", g.gitRepo.Name)
	}

	args := make([]string, 0, 4)
	args = append(args, "rev-list", "--first-parent")
	args = append(args, "--max-count="+strconv.Itoa(maxCount))
	args = append(args, revision)

	stdout, stderr, err := g.runCmd(ctx, gitPath, args...)
	if err != nil {
		logger.Error(err, "could not get rev-list first parent", "gitError", stderr, "revision", revision)
		return nil, fmt.Errorf("failed to get rev-list first parent for %q: %w", revision, err)
	}

	if strings.TrimSpace(stdout) == "" {
		return nil, nil
	}

	return strings.Split(strings.TrimSpace(stdout), "\n"), nil
}

// AddTrailerToCommitMessage adds a trailer to a commit message using git interpret-trailers.
// This ensures we follow Git's exact trailer conventions and formatting rules.
// The trailer will be appended at the end of the trailer block.
//
// AddTrailerToCommitMessage is concurrency-safe: it operates only on the provided message via stdin and uses no clone.
//
// Note: We use git interpret-trailers instead of manually parsing/formatting trailers to ensure
// we follow Git's exact trailer conventions and formatting rules. While git interpret-trailers
// doesn't provide a way to place one trailer directly after another specific trailer (the --where
// flag only accepts general positions like 'after', 'before', 'start', 'end' relative to ALL trailers,
// not a specific one), it's still the most reliable approach. The alternative would be maintaining
// complex custom parsing logic, which is error-prone and doesn't handle all of Git's trailer edge cases.
func AddTrailerToCommitMessage(ctx context.Context, commitMessage, trailerKey, trailerValue string) (string, error) {
	trailerLine := fmt.Sprintf("%s: %s", trailerKey, trailerValue)

	cmd := gitCommandContext(ctx, "interpret-trailers", "--trailer", trailerLine)
	cmd.Stdin = strings.NewReader(commitMessage)

	var stdoutBuf bytes.Buffer
	var stderrBuf bytes.Buffer
	cmd.Stdout = &stdoutBuf
	cmd.Stderr = &stderrBuf

	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("failed to run git interpret-trailers: %w (stderr: %s)", err, stderrBuf.String())
	}

	return strings.TrimSpace(stdoutBuf.String()), nil
}

// PromotionHistoryNotesSnapshot returns the tip SnapshotRemoteRefs recorded for PromoterHistoryNotesRef
// on the remote, "" when the remote has no such ref. ok is false when that ref is not in the snapshot,
// including when SnapshotRemoteRefs failed, so callers do not treat an unknown remote as unchanged.
//
// The snapshot entry is left in place. FetchNotes still consumes it when the caller goes on to rebuild.
func (g *EnvironmentOperations) PromotionHistoryNotesSnapshot() (sha string, ok bool) {
	sha, ok = g.remoteRefs[PromoterHistoryNotesRef]
	return sha, ok
}

// PromotionHistoryNotesLocal returns the tip of this clone's promotion-history notes ref, "" when the
// clone has no such ref: the notes GetHistoryNote reads.
//
// Read-only: never mutates the clone's index/worktree/HEAD.
func (g *EnvironmentOperations) PromotionHistoryNotesLocal(ctx context.Context) (string, error) {
	local, err := g.localRefShas(ctx, PromoterHistoryNotesRef)
	if err != nil {
		return "", err
	}
	return local[PromoterHistoryNotesRef], nil
}

// FetchNotes brings the local notes refs (HydratorNotesRef, PromoterHistoryNotesRef) up to date with
// the remote. A ref is only fetched when its remote tip differs from the local one; the remote tips
// come from the SnapshotRemoteRefs snapshot (used by at most one FetchNotes call), or from a single
// ls-remote taken here when there is none.
// A notes ref missing on the remote is not an error.
//
// Read-only: updates the notes refs only; never mutates the clone's index/worktree/HEAD.
func (g *EnvironmentOperations) FetchNotes(ctx context.Context) error {
	logger := log.FromContext(ctx)
	notesRefs := []string{HydratorNotesRef, PromoterHistoryNotesRef}

	// A snapshot answers one FetchNotes call: its entries are consumed here so a later call on this
	// instance probes the remote again instead of trusting an older view.
	remote := make(map[string]string, len(notesRefs))
	var unprobed []string
	for _, ref := range notesRefs {
		if sha, ok := g.remoteRefs[ref]; ok {
			remote[ref] = sha
			g.forgetRemoteRef(ref)
		} else {
			unprobed = append(unprobed, ref)
		}
	}
	if len(unprobed) > 0 {
		probed, err := lsRemoteRefs(ctx, g.gap, g.gitRepo, unprobed...)
		if err != nil {
			// Fall back to fetching every ref; fetchNotesRef reports the underlying failure.
			logger.V(4).Info("ls-remote probe for notes refs failed, fetching unconditionally", "error", err)
			for _, ref := range notesRefs {
				if err := g.fetchNotesRef(ctx, ref); err != nil {
					return err
				}
			}
			return nil
		}
		maps.Copy(remote, probed)
	}

	local, err := g.localRefShas(ctx, notesRefs...)
	if err != nil {
		return err
	}

	// Each ref is fetched in its own invocation because a multi-refspec fetch fails wholesale when any
	// single ref is missing, and either ref can legitimately be absent.
	for _, ref := range notesRefs {
		remoteSha := remote[ref]
		if remoteSha == "" {
			logger.V(4).Info("Git notes ref does not exist on remote", "ref", ref)
			if local[ref] != "" {
				if err := g.deleteLocalNotesRef(ctx, ref); err != nil {
					return err
				}
			}
			continue
		}
		if local[ref] == remoteSha {
			logger.V(4).Info("Git notes ref unchanged on remote, skipping fetch", "ref", ref)
			continue
		}
		if err := g.fetchNotesRef(ctx, ref); err != nil {
			return err
		}
	}
	return nil
}

// fetchNotesRef fetches a single notes ref from origin, tolerating a missing remote ref.
//
// Read-only: updates the notes ref only; never mutates the clone's index/worktree/HEAD.
func (g *EnvironmentOperations) fetchNotesRef(ctx context.Context, ref string) error {
	logger := log.FromContext(ctx)
	gitPath := g.ClonePath()
	if gitPath == "" {
		return fmt.Errorf("no repo path found for repo %q", g.gitRepo.Name)
	}

	// Fetch the notes ref from origin. We use + to force update in case of divergence.
	start := time.Now()
	_, stderr, err := g.runCmd(ctx, gitPath, "fetch", "--no-tags", "origin", "+"+ref+":"+ref)
	g.forgetLocalRef(ref)
	if err != nil {
		// Notes ref might not exist yet, which is fine
		if strings.Contains(stderr, "couldn't find remote ref") {
			metrics.RecordGitOperation(g.gitRepo, metrics.GitOperationFetchNotes, metrics.GitOperationResultSuccess, time.Since(start))
			logger.V(4).Info("Git notes ref does not exist on remote", "ref", ref)
			return g.deleteLocalNotesRef(ctx, ref)
		}
		metrics.RecordGitOperation(g.gitRepo, metrics.GitOperationFetchNotes, metrics.GitOperationResultFailure, time.Since(start))
		logger.Error(err, "Failed to fetch git notes", "stderr", stderr)
		return fmt.Errorf("failed to fetch git notes for ref %q: %w", ref, err)
	}
	metrics.RecordGitOperation(g.gitRepo, metrics.GitOperationFetchNotes, metrics.GitOperationResultSuccess, time.Since(start))

	logger.V(4).Info("Fetched git notes", "ref", ref)
	return nil
}

// deleteLocalNotesRef drops a notes ref that does not exist on the remote. A note added locally whose push
// failed would otherwise outlive the failure, and GetHistoryNote would report it as written. Deleting a
// ref that is already absent succeeds.
//
// Read-only with respect to the clone's index/worktree/HEAD.
func (g *EnvironmentOperations) deleteLocalNotesRef(ctx context.Context, ref string) error {
	_, stderr, err := g.runCmd(ctx, g.ClonePath(), "update-ref", "-d", ref)
	g.forgetLocalRef(ref)
	if ref == PromoterHistoryNotesRef {
		clear(g.historyNotes)
	}
	if err != nil {
		return fmt.Errorf("failed to delete local notes ref %q: %w (stderr: %s)", ref, err, stderr)
	}
	return nil
}

// GetHydratorNote reads the hydrator git note for a given commit SHA.
// Returns an empty HydratorMetadata if no note exists for the commit.
//
// Read-only: never mutates the clone's index/worktree/HEAD. Requires FetchNotes to have run.
func (g *EnvironmentOperations) GetHydratorNote(ctx context.Context, sha string) (*HydratorMetadata, error) {
	logger := log.FromContext(ctx)
	gitPath := g.ClonePath()
	if gitPath == "" {
		return nil, fmt.Errorf("no repo path found for repo %q", g.gitRepo.Name)
	}

	stdout, stderr, err := g.runCmd(ctx, gitPath, "notes", "--ref="+HydratorNotesRef, "show", sha)
	if err != nil {
		// No note for this commit is not an error - git outputs "error: no note found for object <sha>"
		if strings.Contains(strings.ToLower(stderr), "no note found") {
			logger.V(4).Info("No git note found for commit", "sha", sha)
			return nil, nil
		}
		logger.Error(err, "Failed to read git note", "sha", sha, "stderr", stderr)
		return nil, fmt.Errorf("failed to read git note for sha %q: %w", sha, err)
	}

	var note HydratorMetadata
	if err := json.Unmarshal([]byte(strings.TrimSpace(stdout)), &note); err != nil {
		logger.V(4).Info("Failed to parse git note as JSON, ignoring", "sha", sha, "content", stdout, "error", err)
		return nil, nil
	}

	logger.V(4).Info("Got hydrator note", "sha", sha, "note", note)
	return &note, nil
}

// GetHistoryNote reads the promotion-history git note for a given commit SHA from PromoterHistoryNotesRef.
// The note payload is a JSON-encoded trailers map (the same shape ParseTrailersFromMessage returns).
// Returns (nil, nil) when no note exists for the commit or the note is not valid JSON.
//
// Read-only: never mutates the clone's index/worktree/HEAD. Requires FetchNotes to have run.
func (g *EnvironmentOperations) GetHistoryNote(ctx context.Context, sha string) (map[string][]string, error) {
	logger := log.FromContext(ctx)
	gitPath := g.ClonePath()
	if gitPath == "" {
		return nil, fmt.Errorf("no repo path found for repo %q", g.gitRepo.Name)
	}

	stdout, ok := g.historyNotes[strings.ToLower(sha)]
	if !ok {
		var stderr string
		var err error
		stdout, stderr, err = g.runCmd(ctx, gitPath, "notes", "--ref="+PromoterHistoryNotesRef, "show", sha)
		if err != nil {
			// No note for this commit is not an error - git outputs "error: no note found for object <sha>"
			if strings.Contains(strings.ToLower(stderr), "no note found") {
				logger.V(4).Info("No history note found for commit", "sha", sha)
				return nil, nil
			}
			logger.Error(err, "Failed to read history note", "sha", sha, "stderr", stderr)
			return nil, fmt.Errorf("failed to read history note for sha %q: %w", sha, err)
		}
	}
	if strings.TrimSpace(stdout) == "" {
		logger.V(4).Info("No history note found for commit", "sha", sha)
		return nil, nil
	}

	var trailers map[string][]string
	if err := json.Unmarshal([]byte(strings.TrimSpace(stdout)), &trailers); err != nil {
		logger.V(4).Info("Failed to parse history note as JSON, ignoring", "sha", sha, "content", stdout, "error", err)
		return nil, nil
	}

	logger.V(4).Info("Got history note", "sha", sha, "trailers", trailers)
	return trailers, nil
}

// setHistoryNoteMaxAttempts bounds the fetch/add/push retry loop in SetHistoryNote. The notes ref is shared
// by every clone of the repository, so concurrent writers can race on the push; each retry re-fetches the
// ref and re-applies the note on top of the latest remote state.
const setHistoryNoteMaxAttempts = 3

// setHistoryNoteRetryBaseDelay is the base delay before each in-loop retry after a rejected notes push.
// Actual sleep is Jitter(base*attempt, 1.0): ~50–100ms before attempt 2, ~100–200ms before attempt 3
// (~150–300ms total sleep when all three push attempts are rejected).
const setHistoryNoteRetryBaseDelay = 50 * time.Millisecond

// SetHistoryNote attaches (or overwrites) the promotion-history note on the given commit SHA and pushes
// PromoterHistoryNotesRef to origin. The payload is JSON-encoded; GetHistoryNote is the reader.
// Retries on non-fast-forward pushes since concurrent clones of the same repository share the remote ref.
//
// Writes only the notes ref and its objects; never mutates the clone's index/worktree/HEAD.
func (g *EnvironmentOperations) SetHistoryNote(ctx context.Context, sha string, payload map[string][]string) error {
	return g.writeHistoryNotes(ctx, map[string]map[string][]string{sha: payload}, nil)
}

// historyNoteMerge returns the note to write on a commit, given the note on it as just fetched (nil when
// it has none Promoter can read) and the payload the caller built. Returning nil leaves the commit alone.
type historyNoteMerge func(current, payload map[string][]string) map[string][]string

// keepRelease is the historyNoteMerge for the restore note: payload, plus the
// Promoter-restore-unblocked-at the commit already carries. A person or a controller can release a
// rollback after the caller read its note, and that release must survive. payload is not modified.
func keepRelease(current, payload map[string][]string) map[string][]string {
	released := current[constants.TrailerRestoreUnblockedAt]
	if len(released) == 0 {
		return payload
	}
	merged := make(map[string][]string, len(payload)+1)
	maps.Copy(merged, payload)
	merged[constants.TrailerRestoreUnblockedAt] = released
	return merged
}

// keepExistingNote is the historyNoteMerge for backfill, which only annotates commits without a note.
func keepExistingNote(current, payload map[string][]string) map[string][]string {
	if len(current) > 0 {
		return nil
	}
	return payload
}

// writeHistoryNotes writes several promotion-history notes: every note is added locally and the notes
// ref is pushed once, with the fetch/add/push retry SetHistoryNote describes.
//
// Without merge, each payload replaces the commit's note whole. With merge, each note is decided from
// the one on the commit after the fetch, on every attempt, so a note another writer pushed since the
// caller built its payload is taken into account.
func (g *EnvironmentOperations) writeHistoryNotes(ctx context.Context, payloads map[string]map[string][]string, merge historyNoteMerge) error {
	logger := log.FromContext(ctx)
	if len(payloads) == 0 {
		return nil
	}
	gitPath := g.ClonePath()
	if gitPath == "" {
		return fmt.Errorf("no repo path found for repo %q", g.gitRepo.Name)
	}

	shas := slices.Sorted(maps.Keys(payloads))
	label := shas[0]
	if len(shas) > 1 {
		label = fmt.Sprintf("%s and %d more", shas[0], len(shas)-1)
	}

	var lastErr error
	for attempt := 1; attempt <= setHistoryNoteMaxAttempts; attempt++ {
		// Force-fetch deliberately discards any local note state so the add below re-applies on top of the
		// latest remote state.
		if err := g.fetchNotesRef(ctx, PromoterHistoryNotesRef); err != nil {
			return err
		}

		added := false
		for _, sha := range shas {
			// LoadHistoryNotes may have cached an earlier note for this commit. Drop it so merge reads the
			// note just fetched, and a later GetHistoryNote the one written here.
			delete(g.historyNotes, strings.ToLower(sha))
			payload := payloads[sha]
			if merge != nil {
				current, err := g.GetHistoryNote(ctx, sha)
				if err != nil {
					return err
				}
				if payload = merge(current, payload); payload == nil {
					continue
				}
			}
			encoded, err := json.Marshal(payload)
			if err != nil {
				return fmt.Errorf("failed to marshal history note payload for sha %q: %w", sha, err)
			}
			// -f overwrites an existing note, which keeps retried reconciles idempotent.
			_, stderr, err := g.runCmd(ctx, gitPath, "notes", "--ref="+PromoterHistoryNotesRef, "add", "-f", "-m", string(encoded), sha)
			g.forgetLocalRef(PromoterHistoryNotesRef)
			if err != nil {
				logger.Error(err, "Failed to add history note", "sha", sha, "stderr", stderr)
				return fmt.Errorf("failed to add history note for sha %q: %w", sha, err)
			}
			added = true
		}
		if !added {
			return nil
		}

		start := time.Now()
		_, stderr, err := g.runCmd(ctx, gitPath, "push", "origin", PromoterHistoryNotesRef+":"+PromoterHistoryNotesRef)
		metrics.RecordGitOperation(g.gitRepo, metrics.GitOperationPushNotes, metrics.GitOperationResultFromError(err), time.Since(start))
		if err == nil {
			g.forgetRemoteRef(PromoterHistoryNotesRef)
			logger.V(4).Info("Pushed history note", "sha", label, "attempt", attempt)
			return nil
		}

		lastErr = fmt.Errorf("failed to push history note for sha %q: %w", label, err)
		if !isRetryableHistoryNotePushStderr(stderr) {
			logger.Error(err, "Failed to push history note", "sha", label, "stderr", stderr)
			return lastErr
		}
		logger.V(4).Info("History note push rejected, retrying", "sha", label, "attempt", attempt, "stderr", stderr)
		if attempt < setHistoryNoteMaxAttempts {
			delay := wait.Jitter(time.Duration(attempt)*setHistoryNoteRetryBaseDelay, 1.0)
			select {
			case <-ctx.Done():
				return fmt.Errorf("failed to push history note for sha %q: %w", label, ctx.Err())
			case <-time.After(delay):
			}
		}
	}

	return fmt.Errorf("failed to push history note after %d attempts: %w", setHistoryNoteMaxAttempts, lastErr)
}

func isRetryableHistoryNotePushStderr(stderr string) bool {
	return strings.Contains(stderr, "non-fast-forward") ||
		strings.Contains(stderr, "fetch first") ||
		strings.Contains(stderr, "[rejected]") ||
		strings.Contains(stderr, "cannot lock ref") ||
		strings.Contains(stderr, "remote rejected")
}

// CommitIsAncestor reports whether ancestor is an ancestor of descendant.
// The same SHA is not an ancestor here: a pull request needs a commit that exists only on the
// proposed side. git merge-base --is-ancestor exits 1 when the relationship does not hold.
//
// Read-only. Both commits must already be present in the clone.
func (g *EnvironmentOperations) CommitIsAncestor(ctx context.Context, ancestor, descendant string) (bool, error) {
	if ancestor == "" || descendant == "" || ancestor == descendant {
		return false, nil
	}
	gitPath := g.ClonePath()
	if gitPath == "" {
		return false, fmt.Errorf("no repo path found for repo %q", g.gitRepo.Name)
	}
	_, _, err := g.runCmd(ctx, gitPath, "merge-base", "--is-ancestor", ancestor, descendant)
	if err == nil {
		return true, nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
		return false, nil
	}
	return false, fmt.Errorf("failed to check whether %q is an ancestor of %q: %w", ancestor, descendant, err)
}

// GetCommitParents returns the parent SHAs of the given commit in order (first parent first).
//
// Read-only: never mutates the clone's index/worktree/HEAD. Requires the SHA's commit object to have
// been fetched.
func (g *EnvironmentOperations) GetCommitParents(ctx context.Context, sha string) ([]string, error) {
	gitPath := g.ClonePath()
	if gitPath == "" {
		return nil, fmt.Errorf("no repo path found for repo %q", g.gitRepo.Name)
	}

	stdout, stderr, err := g.runCmd(ctx, gitPath, "log", "-1", "--format=%P", sha)
	if err != nil {
		return nil, fmt.Errorf("failed to get parents for sha %q: %w (stderr: %s)", sha, err, stderr)
	}

	return strings.Fields(stdout), nil
}

// CommitExists reports whether the given SHA resolves to a commit object in the local object database.
//
// Read-only: never mutates the clone's index/worktree/HEAD.
func (g *EnvironmentOperations) CommitExists(ctx context.Context, sha string) bool {
	gitPath := g.ClonePath()
	if gitPath == "" {
		return false
	}

	_, _, err := g.runCmd(ctx, gitPath, "cat-file", "-e", sha+"^{commit}")
	return err == nil
}

// notedObjects returns the set of object SHAs that have a note in the given notes ref, without reading
// any note contents. A missing notes ref yields an empty set.
//
// Read-only: never mutates the clone's index/worktree/HEAD.
func (g *EnvironmentOperations) notedObjects(ctx context.Context, ref string) (map[string]struct{}, error) {
	gitPath := g.ClonePath()
	if gitPath == "" {
		return nil, fmt.Errorf("no repo path found for repo %q", g.gitRepo.Name)
	}

	stdout, stderr, err := g.runCmd(ctx, gitPath, "notes", "--ref="+ref, "list")
	if err != nil {
		return nil, fmt.Errorf("failed to list notes in %q: %w (stderr: %s)", ref, err, stderr)
	}

	noted := make(map[string]struct{})
	for line := range strings.SplitSeq(strings.TrimSpace(stdout), "\n") {
		// Each line is "<note-object> <annotated-object>", both object IDs. The first is the
		// note blob's ID; the note body is not in the output.
		if _, object, found := strings.Cut(line, " "); found {
			noted[object] = struct{}{}
		}
	}
	return noted, nil
}

// FindMatchingHydratorNote returns the hydrator note for startSha, or — when the tip has
// no note — the first note on a first-parent ancestor whose DrySha equals expectedDrySha.
// A note on the branch tip is always preferred, including note-only hydrator updates where
// hydrator.metadata still references an older dry SHA. The ancestor walk (filtered by
// expectedDrySha) covers ours-merge tips that advance past the hydrated commit without a note.
func (g *EnvironmentOperations) FindMatchingHydratorNote(ctx context.Context, startSha, expectedDrySha string, maxAncestors int) (*HydratorMetadata, error) {
	tipNote, err := g.GetHydratorNote(ctx, startSha)
	if err != nil {
		return nil, err
	}
	if tipNote != nil {
		return tipNote, nil
	}

	// Without a dry SHA from hydrator.metadata we cannot tell which ancestor note belongs to the
	// current promotion; walking would risk adopting a stale note from an earlier hydrated commit.
	if expectedDrySha == "" {
		return nil, nil
	}

	// The walk is for ours-merge tips that have no note of their own. One merge on top of a
	// noted hydrated parent still costs a notes list and does not save a notes show.
	//
	// It saves work in two noteless situations:
	//   - Noteless hydrators (hydrator.metadata on the tip, empty notes ref): the old code
	//     rev-list'd and notes-show'd up to 31 ancestors that cannot have notes.
	//   - Several first-parent commits in a row with no note before the matching one, e.g.
	//     repeated ours-merges after reverts (or other noteless commits) on active. Each of
	//     those used to be a notes show miss; notes list skips them.
	//
	// notes list walks the notes tree and prints those IDs. It does not read note bodies,
	// which a blob-less clone would fetch lazily on notes show. When the list is empty we
	// skip the walk. A delayed note on the proposed tip is not this path:
	// GetHydratorNote(startSha) already ran; the next FetchNotes reconcile hits it there.
	noted, err := g.notedObjects(ctx, HydratorNotesRef)
	if err != nil {
		return nil, err
	}
	if len(noted) == 0 {
		return nil, nil
	}

	shas, err := g.GetRevListFirstParent(ctx, startSha, maxAncestors)
	if err != nil {
		return nil, err
	}

	logger := log.FromContext(ctx)
	for _, sha := range shas {
		if sha == startSha {
			continue
		}
		if _, ok := noted[sha]; !ok {
			continue
		}
		note, err := g.GetHydratorNote(ctx, sha)
		if err != nil {
			return nil, err
		}
		if note == nil || note.DrySha != expectedDrySha {
			continue
		}
		logger.V(4).Info("Adopted hydrator note from first-parent ancestor",
			"startSha", startSha,
			"noteSha", sha,
			"noteDrySha", note.DrySha)
		return note, nil
	}

	return nil, nil
}

// ParseTrailersFromMessage parses git trailers from a commit message using git interpret-trailers.
// Returns a map where each key can have multiple values (e.g., multiple "Signed-off-by" trailers).
//
// ParseTrailersFromMessage is concurrency-safe: it operates only on the provided message via stdin and uses no clone.
func ParseTrailersFromMessage(ctx context.Context, commitMessage string) (map[string][]string, error) {
	logger := log.FromContext(ctx)

	// Pipe the message to git interpret-trailers using stdin
	cmd := gitCommandContext(ctx, "interpret-trailers", "--only-trailers")
	cmd.Stdin = strings.NewReader(commitMessage)

	var stdoutBuf bytes.Buffer
	var stderrBuf bytes.Buffer
	cmd.Stdout = &stdoutBuf
	cmd.Stderr = &stderrBuf

	err := cmd.Run()
	stderr := stderrBuf.String()
	if err != nil {
		logger.Error(err, "failed to run git interpret-trailers", "stderr", stderr)
		return nil, fmt.Errorf("failed to run git interpret-trailers: %w", err)
	}
	trailers := parseTrailerLines(stdoutBuf.String())
	logger.V(4).Info("Parsed trailers from message", "trailers", trailers)
	return trailers, nil
}

// parseTrailerLines turns trailer lines ("Key: value", as printed by git interpret-trailers
// --only-trailers or the %(trailers:only) log format) into a map where each key can have multiple
// values. Lines without a colon are skipped. The result is never nil.
func parseTrailerLines(output string) map[string][]string {
	trailers := make(map[string][]string)
	for line := range strings.SplitSeq(strings.TrimSpace(output), "\n") {
		key, value, found := strings.Cut(line, ":")
		if !found {
			continue
		}
		trimmedKey := strings.TrimSpace(key)
		trailers[trimmedKey] = append(trailers[trimmedKey], strings.TrimSpace(value))
	}
	return trailers
}

// GetTrailers retrieves the trailers of the given commit, as git interpret-trailers --only-trailers would
// parse them from its message. They are extracted in the same batched git log that loads the commit.
// Returns a map where each key can have multiple values (e.g., multiple "Signed-off-by" trailers).
//
// Read-only: never mutates the clone's index/worktree/HEAD. Requires the SHA's commit object to have
// been fetched.
func (g *EnvironmentOperations) GetTrailers(ctx context.Context, sha string) (map[string][]string, error) {
	if g.ClonePath() == "" {
		return nil, fmt.Errorf("no repo path found for repo %q", g.gitRepo.Name)
	}

	trailers, err := g.getTrailers(ctx, sha)
	if err != nil {
		return nil, fmt.Errorf("failed to get commit message for sha %q: %w", sha, err)
	}

	return trailers, nil
}

// RestoreResult is what RestoreActiveBranch observed and wrote.
type RestoreResult struct {
	// ActiveSha is the restore commit: a new commit whose tree matches the restored version, or the
	// restore commit already there when this is a repeat call. With an activePath, that existing
	// commit can sit below commits that changed other paths. When Unchanged it is the untouched
	// active tip.
	ActiveSha string
	// BlockedDrySha is the dry SHA from hydrator.metadata on the active tip this restore moved off
	// of (RestoreBlockState's BlockedDrySha for the restore commit). Empty when that file is absent, or
	// when Unchanged.
	// Also empty when it could not be read after the restore was in place; the gate reads git itself.
	BlockedDrySha string
	// Unchanged is true when the active branch already had the content being restored (and no
	// restore marker for it), so nothing was written. ActiveSha is then the untouched active tip.
	Unchanged bool
}

// RestoreActiveBranch makes the active branch match targetSha (its whole tree, or only activePath
// when activePath is set). The proposed branch is not read or moved. The dry SHA returned is the
// one on the active tip being moved off of, so the caller can refuse to promote that change back.
//
// The active update is a new commit parented on the current tip, not a reset, so history stays
// fast-forwardable. The commit message and the promotion-history note both carry
// Promoter-restored-from set to targetSha. Each is copied from targetSha with only that key added:
// the message's trailer block from targetSha's commit-message trailers, the note from targetSha's
// note, so the copied Pull-request-merge-time stays the original promotion's. When targetSha has no
// note, or its note is empty or not valid JSON, the note is built from those same commit-message
// trailers. The restore's own time is the restore commit's commit time. The note is pushed before
// the branch.
//
// A repeat call is a no-op when the active tip has the matching tree, the restore marker for
// targetSha is already in place, and that restore's note does not carry
// Promoter-restore-unblocked-at. The marker is looked for on the active tip, or with activePath on
// the most recent commit that changed activePath, so commits that other PromotionStrategies put on
// a shared active branch do not hide it. That is the same restore retrying after the commit was
// already pushed. When that note does carry the trailer, the restore was already released (by a
// ReleaseRestoredCommit or by hand): the call returns RestoreAlreadyReleasedError and the note is left
// as it is, so the unblock stays in history. The branch has not moved, so there is no new commit to
// gate on. The RestoreActiveCommit controller finishes without writing on that error.
// When the active tip already has the matching tree without the restore marker, the branch is
// running that version already: nothing is written, nothing moved off the branch, and the result
// is Unchanged with an empty BlockedDrySha. Blocking the live dry SHA there would hold back the
// version the caller asked for. The branch push uses --force-with-lease against the tip this call
// observed. The notes push is a normal push.
//
// targetSha must be the active tip or one of its ancestors; anything else is refused, so only a
// version that was on the active branch before can be restored. A commit that carries
// Promoter-restored-from is itself a restore and is refused. The commit a restore moved off does
// not carry that trailer, so it can be restored again.
//
// Operates on the object DB only. Requires CloneRepo to have run. Snapshots the active branch and
// both notes refs, then fetches only the refs whose local copy differs. A clone that just ran
// already has the branch, so that fetch is skipped when the snapshot matches.
//
// The git commands run, in order (A = activeBranch, T = targetSha):
//
//	git ls-remote <url> refs/heads/A refs/notes/hydrator.metadata refs/notes/promoter.history
//	git for-each-ref ...                                                       # local tips for the snapshot
//	git fetch origin A                      && git rev-parse origin/A          # activeTip; skipped when origin/A matches the snapshot
//	git cat-file -e T^{commit}                                                 # T must be a commit
//	git merge-base --is-ancestor T <activeTip>                                 # skipped when T is activeTip
//	git fetch origin +refs/notes/hydrator.metadata:refs/notes/hydrator.metadata  # skipped when the snapshot matches
//	git fetch origin +refs/notes/promoter.history:refs/notes/promoter.history    # skipped when the snapshot matches
//	git log --no-walk=unsorted --stdin -z --no-notes --notes=refs/notes/promoter.history --pretty=format:%H%x00%N
//	                                                                         # activeTip and T; later notes show calls are served from this
//
//	# tree to restore
//	git rev-parse --verify T^{tree}                                            # no activePath
//	# with activePath, in a throwaway index (GIT_INDEX_FILE=tmp):
//	git read-tree origin/A
//	git rm -r -f --cached --ignore-unmatch -- ':(literal)<activePath>'
//	git ls-tree T -- ':(literal)<activePath>'                                  # skip overlay if absent
//	git read-tree --prefix=<activePath>/ T:<activePath>
//	git write-tree
//
//	# nothing to change? compare activeTip^{tree} with that tree. When equal, look for
//	# Promoter-restored-from: T on the history note of the restore candidate R: activeTip, or with
//	# activePath the rollback in force (restoreCommit): usually the latest commit that changed it,
//	# or a marked restore above that commit which left activePath alone. Commit trailers are read
//	# only when that note is absent, empty, or not valid JSON; a note that parses and merely lacks
//	# the key is kept.
//	# Equal tree with the marker: repeat call. If R's note also carries
//	# Promoter-restore-unblocked-at (the restore was released), refuse and leave
//	# the note unchanged. Equal tree without the marker: Unchanged, return here.
//	git rev-parse --verify <activeTip>^{tree}
//	git rev-list -n 1 <activeTip> -- ':(literal)<activePath>'                  # R, with activePath only; cached per commit and path
//	git rev-list --full-history --ancestry-path <R>..<activeTip> -- ':(literal)<activePath>' # later R hidden by a merge
//	git ls-tree <activeTip|candidate> -- ':(literal)<activePath>'             # only when that list is non-empty
//	git ls-tree <parent> -- ':(literal)<activePath>'                          # per parent of a matching merge candidate
//	# activeTip's history note comes from the prefetch above (no notes show)
//	git notes --ref=refs/notes/promoter.history show <R>                       # only when R is not activeTip
//	git log --no-walk=unsorted --stdin -z --pretty=format:... <<< <R>          # fallback: message, only when that note is absent
//	git interpret-trailers --only-trailers < message                           # fallback: trailers
//	# refuse when the marker matched and R's note has Promoter-restore-unblocked-at
//
//	# otherwise, refuse a target that carries Promoter-restored-from. That trailer is written on the
//	# restore commit only. The commit the restore moved off keeps its own note and stays eligible.
//	# target's history note comes from the prefetch above (no notes show)
//	git log --no-walk=unsorted --stdin -z --pretty=format:... <<< <target>        # fallback: message, only when that note is absent
//	git interpret-trailers --only-trailers < message                              # fallback: trailers
//
//	# otherwise create the restore commit, note, and push (note first).
//	# SetHistoryNote re-fetches before add, and retries that fetch/add/push up to 3 times.
//	# Copy T's commit-message trailers. Both commands are skipped when the refuse check already
//	# parsed them (note absent, empty, or not valid JSON). A parsed note does not read the message,
//	# so this is the first read in that case.
//	git log --no-walk=unsorted --stdin -z --pretty=format:... <<< T
//	git interpret-trailers --only-trailers < message
//	git commit-tree <tree> -p <activeTip> -m 'Revert A to <T[:7]>
//
//	<T's trailers, sorted by key>
//	Promoter-restored-from: T'
//	# copy T's note from the prefetch above
//	# when that note is absent, empty, or not valid JSON, build it from T's commit trailers (cached above)
//	git fetch origin +refs/notes/promoter.history:refs/notes/promoter.history
//	git notes --ref=refs/notes/promoter.history add -f -m '<json>' <restoreSha>
//	git push origin refs/notes/promoter.history:refs/notes/promoter.history
//	git push --force-with-lease=refs/heads/A:<activeTip> origin <restoreSha>:refs/heads/A
//
//	# dry SHA the restore keeps off active: RestoreBlockState on the restore commit (R).
//	# The blob is hydrator.metadata, or <activePath>/hydrator.metadata when activePath is set.
//	git rev-list --first-parent --max-count=100 R [-- ':(literal)<activePath>'] # rollback detection walk
//	git cat-file --batch-check <<< '<each>:<activePath>'                       # content IDs (or <each>^{tree})
//	git log -1 --format=%P R                                                   # only when the walk does not recognize R
//	git cat-file --batch <<< '<rolledBack>:<path>/hydrator.metadata'           # .drySha -> BlockedDrySha
//	git cat-file -e <rolledBack>^{commit}                                      # only if that blob is missing
func (g *EnvironmentOperations) RestoreActiveBranch(ctx context.Context, activeBranch, activePath, targetSha string) (RestoreResult, error) {
	logger := log.FromContext(ctx)
	if g.ClonePath() == "" {
		return RestoreResult{}, fmt.Errorf("no repo path found for repo %q", g.gitRepo.Name)
	}

	// One ls-remote for the branch and both notes refs. GetBranchSha and FetchNotes below skip
	// anything the clone already has. On failure they probe on their own.
	if err := g.SnapshotRemoteRefs(ctx, activeBranch); err != nil {
		logger.V(4).Info("failed to snapshot remote refs, falling back to per-ref probes", "error", err)
	}

	activeTip, err := g.GetBranchSha(ctx, activeBranch, "")
	if err != nil {
		return RestoreResult{}, err
	}
	if err := g.ensureInHistory(ctx, targetSha, activeBranch, activeTip); err != nil {
		return RestoreResult{}, err
	}
	if err := g.FetchNotes(ctx); err != nil {
		return RestoreResult{}, fmt.Errorf("failed to fetch git notes: %w", err)
	}
	// The target note is read twice (refuse, then copy) and the active tip can be read twice on a
	// repeat call. One git log fills the per-reconcile cache for both.
	if err := g.LoadHistoryNotes(ctx, activeTip, targetSha); err != nil {
		return RestoreResult{}, fmt.Errorf("failed to prefetch history notes: %w", err)
	}

	wantTree, err := g.restoreTree(ctx, TrackingRef(activeBranch), targetSha, activePath)
	if err != nil {
		return RestoreResult{}, err
	}

	tipTree, err := g.revParse(ctx, activeTip+"^{tree}")
	if err != nil {
		return RestoreResult{}, err
	}
	already := false
	restoreSha := activeTip
	if tipTree == wantTree {
		var trailers map[string][]string
		restoreSha, trailers, _, err = g.restoreCommit(ctx, activeTip, activePath)
		if err != nil {
			return RestoreResult{}, err
		}
		restoredFrom := trailers[constants.TrailerRestoredFrom]
		already = len(restoredFrom) > 0 && restoredFrom[0] == targetSha
		if !already {
			// The branch already runs this version and no restore put it there, so nothing moves
			// off the branch and there is no dry SHA to block.
			logger.Info("Active branch already matches the restore target; nothing to write", "branch", activeBranch, "target", targetSha, "activeTip", activeTip)
			return RestoreResult{ActiveSha: activeTip, Unchanged: true}, nil
		}
	}

	if !already {
		restoreSha, err = g.createRestoreCommit(ctx, activeBranch, activeTip, targetSha, wantTree)
		if err != nil {
			return RestoreResult{}, err
		}
		logger.Info("Restored active branch", "branch", activeBranch, "from", targetSha, "commit", restoreSha)
	} else if err := g.refuseReleasedRestore(ctx, restoreSha, targetSha); err != nil {
		return RestoreResult{}, err
	}

	// The dry SHA to refuse is the one this restore moved off of the active branch, not whatever is
	// on proposed. The CTP gate reads it from the restore commit the same way, so both agree, including
	// after rolling back twice or restoring an in-between version.
	//
	// The restore is on the branch by now, so a failure here is not returned: BlockedDrySha is only
	// reported, and an error would keep the caller from recording a restore that already happened,
	// on every retry for as long as the read fails (for example hydrator.metadata of an older version
	// that cannot be fetched into this partial clone). The gate reads git itself and decides there.
	state, err := g.RestoreBlockState(ctx, restoreSha, activeBranch, activePath, "")
	if err != nil {
		logger.Error(err, "Failed to read the dry SHA the restore moved off of; reporting the restore without it",
			"restore", restoreSha, "branch", activeBranch)
		return RestoreResult{ActiveSha: restoreSha}, nil
	}
	return RestoreResult{ActiveSha: restoreSha, BlockedDrySha: state.BlockedDrySha}, nil
}

// createRestoreCommit commits the restore tree, writes its history note, and pushes it onto
// activeBranch, leased against activeTip.
func (g *EnvironmentOperations) createRestoreCommit(ctx context.Context, activeBranch, activeTip, targetSha, wantTree string) (string, error) {
	if err := g.refuseRestoreTarget(ctx, targetSha); err != nil {
		return "", err
	}
	message, err := g.restoreCommitMessage(ctx, activeBranch, targetSha)
	if err != nil {
		return "", err
	}
	restoreSha, err := g.commitTree(ctx, wantTree, []string{activeTip}, message)
	if err != nil {
		return "", fmt.Errorf("failed to create restore commit for %q: %w", activeBranch, err)
	}
	// Note first, then branch. If the branch push then loses to a concurrent update, the note
	// is left on a commit that never lands, which nothing reads; the retry writes a new
	// restore commit and note. The other order could leave a restore on the active branch
	// with no note, and history would lose the pull request and checks copied from targetSha.
	if err := g.WriteRestoreNote(ctx, restoreSha, targetSha); err != nil {
		return "", err
	}
	if err := g.pushCommitWithLease(ctx, restoreSha, activeBranch, activeTip); err != nil {
		return "", err
	}
	return restoreSha, nil
}

// restoreCommitMessage builds the restore commit's message: a "Restore <branch> to <short sha>" subject
// followed by a trailer block. The trailers are copied from targetSha's commit message, the same way
// WriteRestoreNote copies targetSha's note, so the restore keeps the promotion bookkeeping of the version
// it puts back (pull request, SHAs, commit statuses) and history rebuilt from the message alone still
// describes that promotion. Copied keys are written in sorted order, each value on its own line, and
// Promoter-restored-from is appended last. Any Promoter-restored-from already on targetSha is dropped so
// the restore carries exactly one, pointing at targetSha.
func (g *EnvironmentOperations) restoreCommitMessage(ctx context.Context, activeBranch, targetSha string) (string, error) {
	copied, err := g.GetTrailers(ctx, targetSha)
	if err != nil {
		return "", fmt.Errorf("read commit trailers for %q: %w", targetSha, err)
	}
	short := targetSha
	if len(short) > 7 {
		short = short[:7]
	}
	keys := make([]string, 0, len(copied))
	for key := range copied {
		if key == constants.TrailerRestoredFrom {
			continue
		}
		keys = append(keys, key)
	}
	slices.Sort(keys)

	var message strings.Builder
	fmt.Fprintf(&message, "Restore %s to %s\n\n", activeBranch, short)
	for _, key := range keys {
		for _, value := range copied[key] {
			fmt.Fprintf(&message, "%s: %s\n", key, value)
		}
	}
	fmt.Fprintf(&message, "%s: %s\n", constants.TrailerRestoredFrom, targetSha)
	return message.String(), nil
}

// promotionTrailers returns the promotion-history note for sha. Commit-message trailers are used
// only when that note is absent, empty, or not valid JSON, and are parsed at most once per cached
// commit. A note that parses is returned as-is, even when it lacks a particular key.
func (g *EnvironmentOperations) promotionTrailers(ctx context.Context, sha string) (map[string][]string, error) {
	trailers, err := g.GetHistoryNote(ctx, sha)
	if err != nil {
		return nil, fmt.Errorf("read promotion-history note for %q: %w", sha, err)
	}
	if len(trailers) == 0 {
		trailers, err = g.GetTrailers(ctx, sha)
		if err != nil {
			return nil, err
		}
	}
	return trailers, nil
}

// CommitIsRestore reports whether sha is a commit written by a RestoreActiveCommit restore. The marker is
// Promoter-restored-from on the promotion-history note, or on the commit trailers when that note is
// absent, empty, or not valid JSON.
func (g *EnvironmentOperations) CommitIsRestore(ctx context.Context, sha string) (bool, error) {
	trailers, err := g.promotionTrailers(ctx, sha)
	if err != nil {
		return false, err
	}
	return len(trailers[constants.TrailerRestoredFrom]) > 0, nil
}

// RestoreBlock is what RestoreBlockState observed about the restore state at a commit on the active
// branch.
type RestoreBlock struct {
	// UnblockedAt is the time Promoter-restore-unblocked-at records. Zero when the rollback is not
	// released, or when the trailer's value is not an RFC 3339 time (it still counts as released).
	UnblockedAt time.Time
	// BlockedDrySha is the newest dry SHA the rollback keeps off the branch: usually hydrator.metadata on
	// the commit just before the rollback. Empty when sha is not a restore, has no parent, that file is
	// absent, or the restore is not a rollback and left the content as its parent had it (nothing was
	// moved off the branch).
	BlockedDrySha string
	// RestoredFrom is the commit whose content sha puts back: the first Promoter-restored-from value
	// (note preferred, then commit trailers), or, for a rollback found by detectRollback, the newest
	// earlier commit with the same content. Empty when sha is not a restore.
	RestoredFrom string
	// RestoreSha is the commit that holds the restore's markers (see restoreCommit). It is sha itself
	// unless later commits left activePath alone (another app on a shared branch, a file outside
	// activePath). Empty when sha is not a restore.
	RestoreSha string
	// BlockedDryShas is every dry SHA the rollback keeps off the branch, most recently on the branch
	// first. It starts with BlockedDrySha. Every version newer than the one put back that was on the
	// branch since the last ordinary promotion is listed, so rolling back twice keeps the first bad
	// version blocked too. Restoring an in-between version after a rollback (B after A, B, C, A) keeps
	// only the newer ones (C).
	BlockedDryShas []string
	// IsRestore is true when sha rolls the active branch back: it carries Promoter-restored-from, or
	// detectRollback found it.
	IsRestore bool
	// Marked is true when RestoreSha carries Promoter-restored-from, also when that marker is for another
	// activePath the same commit rolled back (RestoredFrom is then the commit detectRollback found). A
	// commit has one note, so a marked one is not marked again for a second path. A rollback that is not
	// marked was written by something other than Promoter (git revert, a pull request merged outside
	// Promoter, a push).
	Marked bool
	// Unblocked is true when the history note carries Promoter-restore-unblocked-at. The commit message is
	// never consulted: that trailer is note-only. The note counts whether or not it also carries
	// Promoter-restored-from, so a person can release a detected rollback by pushing only the stamp.
	Unblocked bool
}

// RestoreBlockState reports whether sha rolls the active branch back, whether promotion has been
// unblocked for it, and the dry SHAs that rollback moved off of. Callers that gate on a pending
// RestoreActiveCommit should not call this: that hold is decided from the CR alone.
//
// The markers are read from restoreCommit: sha, or the restore in force under commits on top that left
// activePath alone. It is a rollback when that commit carries Promoter-restored-from (read via
// promotionTrailers: note, then commit trailers) for activePath (see restoresPath), or when detectRollback,
// walking from that commit, finds that its content was on the active branch before the content it replaced.
// On a shared branch one commit can roll one path back and move another forward: the marker holds only
// the first. An unmarked commit whose trailers
// show it is a promotion Promoter merged into activeBranch (see isPromoterPromotion) is never treated as a rollback,
// even when it moves the branch to older content.
//
// A commit marked with Promoter-restored-from for activePath is always a restore, held until
// Promoter-restore-unblocked-at, even when it puts back a version newer than the one it replaced (B
// after A, B, A).
//
// Promoter-restore-unblocked-at is read from the history note only. The blocked dry SHAs come from
// hydrator.metadata on the commits detectRollback says are rolled back. A marked restore that
// detectRollback does not recognize (for example one whose content matches no earlier commit in the
// walk, or one that puts back newer content, such as restoring B after A, B, A) falls back to the first
// parent's hydrator.metadata, which blocks the version it moved off of.
//
// promotions are commits known to be promotions whose promotion-history note may not be written yet:
// the proposed commit waiting to be promoted, and the merge commits of pull requests Promoter merged
// but has not recorded a note for. An unmarked rollback that is one of them, or has its content, is
// that promotion being merged, not a rollback: for example a DRY branch reset to an older commit and
// promoted through a pull request. Empty values are ignored.
//
// hydrator.metadata that cannot be parsed on a commit the rollback moved off of, or whose drySha is not a
// full lowercase commit SHA, never fails the call: that dry SHA is left out of BlockedDrySha and
// BlockedDryShas and the rollback still holds auto-merge.
func (g *EnvironmentOperations) RestoreBlockState(ctx context.Context, sha, activeBranch, activePath string, promotions ...string) (RestoreBlock, error) {
	if sha == "" {
		return RestoreBlock{}, nil
	}
	restoreSha, trailers, restores, err := g.restoreCommit(ctx, sha, activePath)
	if err != nil {
		return RestoreBlock{}, err
	}
	// The walk starts at the restore in force: commits above it left activePath alone, and a merge
	// among them can have a first parent (a proposed side) that never ran on the branch.
	detected, found, err := g.detectRollback(ctx, restoreSha, activePath)
	if err != nil {
		return RestoreBlock{}, err
	}
	restoredFrom := trailers[constants.TrailerRestoredFrom]
	marked := len(restoredFrom) > 0
	if !restores && !found {
		return RestoreBlock{}, nil
	}
	if !restores {
		// Checked before any hydrator.metadata is read: the versions a promotion moved off of are not
		// blocked, so their metadata does not have to be readable.
		promotion, err := g.isKnownPromotion(ctx, sha, restoreSha, activeBranch, activePath, promotions)
		if err != nil {
			return RestoreBlock{}, err
		}
		if promotion != "" {
			log.FromContext(ctx).V(4).Info("Commit moves back to older content but is a promotion; treating it as a promotion",
				"sha", sha, "promotion", promotion)
			return RestoreBlock{}, nil
		}
	}

	gate := RestoreBlock{IsRestore: true, Marked: marked, RestoredFrom: detected.RestoredFrom, RestoreSha: restoreSha}
	if restores && len(restoredFrom) > 0 {
		gate.RestoredFrom = restoredFrom[0]
	}

	note, err := g.GetHistoryNote(ctx, restoreSha)
	if err != nil {
		return RestoreBlock{}, err
	}
	if values := note[constants.TrailerRestoreUnblockedAt]; len(values) > 0 {
		gate.Unblocked = true
		if at, err := time.Parse(time.RFC3339, values[0]); err == nil {
			gate.UnblockedAt = at
		}
	}

	movedOff := detected.RolledBackFrom
	if !found {
		parents, err := g.GetCommitParents(ctx, restoreSha)
		if err != nil {
			return RestoreBlock{}, err
		}
		if len(parents) == 0 {
			return gate, nil
		}
		// A restore that left the content as it was (for example one written by hand as an empty
		// commit) holds auto-merge but moved the branch off nothing: its parent is the version still
		// running, and blocking that dry SHA would keep the running version from being proposed.
		same, err := g.SameContent(ctx, restoreSha, parents[0], activePath)
		if err != nil {
			return RestoreBlock{}, err
		}
		if same {
			return gate, nil
		}
		movedOff = parents[:1]
	}
	for i, commit := range movedOff {
		meta, err := g.GetShaMetadataFromFile(ctx, commit, activePath)
		if _, malformed := errors.AsType[*MalformedHydratorMetadataError](err); malformed {
			// The rollback still holds auto-merge; losing this version's dry SHA only means it is not
			// blocked by SHA. Failing here would stop every reconcile of the policy on a bad file.
			log.FromContext(ctx).Info("Skipping unreadable hydrator.metadata on a version a rollback moved off of; its dry SHA is not blocked",
				"restore", restoreSha, "commit", commit, "error", err)
			continue
		}
		if err != nil {
			return RestoreBlock{}, fmt.Errorf("failed to read hydrator metadata for %q, which restore %q moved off of: %w", commit, restoreSha, err)
		}
		if meta.Sha != "" && !fullObjectID.MatchString(meta.Sha) {
			// The status fields these go into only accept a full SHA, so one bad value would get the
			// whole status update rejected for as long as the rollback is in force.
			log.FromContext(ctx).Info("Skipping a dry SHA that is not a full commit SHA on a version a rollback moved off of; it is not blocked",
				"restore", restoreSha, "commit", commit, "drySha", meta.Sha)
			continue
		}
		if i == 0 {
			gate.BlockedDrySha = meta.Sha
		}
		if meta.Sha != "" && !slices.Contains(gate.BlockedDryShas, meta.Sha) {
			gate.BlockedDryShas = append(gate.BlockedDryShas, meta.Sha)
		}
	}
	return gate, nil
}

// isKnownPromotion returns the commit that shows the unmarked rollback restoreSha is a promotion, or ""
// when there is none: the entry of promotions that sha or restoreSha is, or has the same activePath
// content as (empty entries are skipped), or else restoreSha itself when its trailers show Promoter
// promoted it into activeBranch (isPromoterPromotion).
//
// The content match is deliberate. A promotion merged as a squash or rebase shares only content with the
// proposed commit, and until its promotion-history note is written nothing else ties the merged commit
// to it. Requiring more would let markRollbackInForce mark such a promotion as a restore, which is not
// undone. The cost is a rollback written outside Promoter without Promoter-restored-from while the
// proposed commit renders the same content: it is treated as a promotion, with no hold and no
// status.restore, until the proposed commit changes, and is held from then on. A RestoreActiveCommit
// and a commit that carries Promoter-restored-from never reach this check.
func (g *EnvironmentOperations) isKnownPromotion(ctx context.Context, sha, restoreSha, activeBranch, activePath string, promotions []string) (string, error) {
	for _, promotion := range promotions {
		if promotion == "" {
			continue
		}
		if promotion == sha || promotion == restoreSha {
			return promotion, nil
		}
		same, err := g.SameContent(ctx, sha, promotion, activePath)
		if err != nil {
			return "", err
		}
		if same {
			return promotion, nil
		}
	}
	commits, contents, err := g.rollbackWalk(ctx, restoreSha, activePath)
	if err != nil {
		return "", err
	}
	promoted, err := g.isPromoterPromotion(ctx, commits, contents, 0, activeBranch, activePath)
	if err != nil || !promoted {
		return "", err
	}
	return restoreSha, nil
}

// RestoreStateCommit returns the commit whose restore marker decides the restore state at sha: sha
// itself without activePath, otherwise the most recent commit at or before sha that changed
// activePath. Empty when no commit in sha's history changed activePath.
//
// The search uses git's default history simplification. A merge commit that kept activePath
// unchanged from one of its parents is followed into that parent, so a restore stays found through
// merges that brought in other paths, whichever parent the restore is on.
//
// When both parents match at activePath, git follows the first and drops the second, which can hide
// a later commit on the second side, such as a restore under a path-scoped conflict resolution
// (parents [proposed, active]) whose proposed side already had the restored content. So the commits
// that changed activePath on the ancestry path from that first answer to sha are checked too: the
// most recent one whose activePath content matches sha's wins.
func (g *EnvironmentOperations) RestoreStateCommit(ctx context.Context, sha, activePath string) (string, error) {
	activePath = treePath(activePath)
	if activePath == "" {
		return sha, nil
	}
	key := pathCommitKey{repoURL: g.gap.GetGitHttpsRepoUrl(*g.gitRepo), sha: sha, path: activePath}
	if commit, ok := pathCommits.get(key); ok {
		return commit, nil
	}
	pathspec := ":(literal)" + activePath
	stdout, stderr, err := g.runCmd(ctx, g.ClonePath(), "rev-list", "-n", "1", sha, "--", pathspec)
	if err != nil {
		return "", fmt.Errorf("failed to find the latest commit that changed %q at %q: %w (stderr: %s)", activePath, sha, err, stderr)
	}
	commit := strings.TrimSpace(stdout)
	if commit != "" && commit != sha {
		commit, err = g.laterPathCommit(ctx, commit, sha, pathspec)
		if err != nil {
			return "", err
		}
	}
	pathCommits.put(key, commit)
	return commit, nil
}

// laterPathCommit returns the most recent commit that changed pathspec, descends from commit, is an
// ancestor of sha, and has sha's content at pathspec. A merge that took that content from one of its
// parents is skipped. It returns commit when there is none.
func (g *EnvironmentOperations) laterPathCommit(ctx context.Context, commit, sha, pathspec string) (string, error) {
	stdout, stderr, err := g.runCmd(ctx, g.ClonePath(), "rev-list", "--full-history", "--ancestry-path", commit+".."+sha, "--", pathspec)
	if err != nil {
		return "", fmt.Errorf("failed to list commits that changed %q between %q and %q: %w (stderr: %s)", pathspec, commit, sha, err, stderr)
	}
	candidates := strings.Fields(stdout)
	if len(candidates) == 0 {
		return commit, nil
	}
	want, err := g.pathEntry(ctx, sha, pathspec)
	if err != nil {
		return "", err
	}
	for _, candidate := range candidates {
		got, err := g.pathEntry(ctx, candidate, pathspec)
		if err != nil {
			return "", err
		}
		if got != want {
			continue
		}
		inherited, err := g.inheritsPathEntry(ctx, candidate, pathspec, got)
		if err != nil {
			return "", err
		}
		if !inherited {
			return candidate, nil
		}
	}
	return commit, nil
}

// inheritsPathEntry reports whether sha is a merge whose entry at pathspec equals one of its
// parents'. --full-history lists such a merge when it differs from another parent, but the content
// was set by an earlier commit, so the merge cannot be the restore in force.
func (g *EnvironmentOperations) inheritsPathEntry(ctx context.Context, sha, pathspec, entry string) (bool, error) {
	parents, err := g.GetCommitParents(ctx, sha)
	if err != nil {
		return false, err
	}
	if len(parents) < 2 {
		return false, nil
	}
	for _, parent := range parents {
		parentEntry, err := g.pathEntry(ctx, parent, pathspec)
		if err != nil {
			return false, err
		}
		if parentEntry == entry {
			return true, nil
		}
	}
	return false, nil
}

// pathEntry returns the ls-tree entry for pathspec at sha, or "" when sha has nothing there.
func (g *EnvironmentOperations) pathEntry(ctx context.Context, sha, pathspec string) (string, error) {
	stdout, stderr, err := g.runCmd(ctx, g.ClonePath(), "ls-tree", sha, "--", pathspec)
	if err != nil {
		return "", fmt.Errorf("failed to inspect %q at %q: %w (stderr: %s)", pathspec, sha, err, stderr)
	}
	return strings.TrimSpace(stdout), nil
}

// pathCommitKey identifies one RestoreStateCommit lookup: the repository, the commit searched from,
// and the path.
type pathCommitKey struct {
	repoURL string
	sha     string
	path    string
}

// maxCachedPathCommits bounds the process-wide RestoreStateCommit cache. The cache is reset when
// full: the ChangeTransferPolicy controller asks again for the current active tip only.
const maxCachedPathCommits = 4096

// pathCommitCache memoizes RestoreStateCommit. A commit's history cannot change, so the answer for a
// commit and a path stays valid. It is shared by every EnvironmentOperations in the process and is
// concurrency-safe.
type pathCommitCache struct {
	results map[pathCommitKey]string
	mu      sync.Mutex
}

var pathCommits = &pathCommitCache{results: make(map[pathCommitKey]string)}

func (c *pathCommitCache) get(key pathCommitKey) (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	commit, ok := c.results[key]
	return commit, ok
}

func (c *pathCommitCache) put(key pathCommitKey, commit string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.results) >= maxCachedPathCommits {
		clear(c.results)
	}
	c.results[key] = commit
}

// maxRollbackDetectionWalk bounds the first-parent walk detectRollback makes from the active tip:
// this many commits, or with an activePath this many commits that changed it. A rollback to content
// that was last on the branch further back than this is not detected; a restore written by Promoter
// is still recognized by its Promoter-restored-from marker.
const maxRollbackDetectionWalk = 100

// rollback is what detectRollback found about the active tip.
type rollback struct {
	// RestoredFrom is the newest earlier commit, before the content the tip replaced, whose content
	// the tip puts back. It is also set when the tip puts back content without rolling back (A, B, A,
	// B), in which case detectRollback reports not found.
	RestoredFrom string
	// RolledBackFrom lists the commits whose content is rolled back while the tip is on the branch,
	// most recently on the branch first: one commit for each version newer than the tip's content
	// that was on the branch since the newest ordinary promotion, that promotion included.
	RolledBackFrom []string
}

// rollbackCacheKey identifies a detectRollback result. A commit SHA fixes its whole first-parent
// history, so the result never changes for a given tip and activePath.
type rollbackCacheKey struct {
	tip        string
	activePath string
}

type rollbackCacheEntry struct {
	rollback rollback
	found    bool
}

// rollbackCache holds detectRollback results across reconciles, so the walk costs two git commands
// each time an active branch moves rather than on every reconcile. It is reset when it reaches
// rollbackCacheMaxEntries; entries are small and recomputing one is cheap.
var (
	rollbackCacheMu sync.Mutex
	rollbackCache   = map[rollbackCacheKey]rollbackCacheEntry{}
)

const rollbackCacheMaxEntries = 10000

// detectRollback reports whether tip moves the active branch back to content it had before. It walks
// up to maxRollbackDetectionWalk first-parent commits from tip (with an activePath, the ones that
// changed it) and compares the object ID of each
// commit's activePath subtree (the whole tree when activePath is empty). That subtree holds
// hydrator.metadata, so equal IDs mean the same rendered manifests from the same dry SHA. Only commit
// and tree objects are read, which a blob-less partial clone already has, so no blobs are fetched.
//
// Consecutive commits with the same content form one state. A state's age is its oldest appearance
// in the walk. tip is a rollback when its state is older than the state just before it:
// A, B, A and A, B, C, A are rollbacks; A, B, A, B is not, because B came after A, so putting B back
// moves the branch forward again; RestoredFrom is still set for it. A tip that moves forward from a rollback is still a
// rollback when that earlier rollback moved off of content newer than the tip's: in A, B, C, A, B the
// tip puts B back but C stays rolled back. A rollback found this way does not depend on who wrote the commit
// or on the merge strategy, so a git revert or a squash-merged pull request is found the same way as
// a Promoter restore.
//
// Every version newer than tip's content that was on the branch since the newest ordinary promotion
// is reported in RolledBackFrom, so rolling back twice (A, B, C, B, A) reports both B and C, and so
// does rolling back, putting B back and rolling back again (A, B, C, A, B, A). The walk stops at the
// first commit that has no activePath subtree.
func (g *EnvironmentOperations) detectRollback(ctx context.Context, tip, activePath string) (rollback, bool, error) {
	key := rollbackCacheKey{tip: strings.ToLower(tip), activePath: activePath}
	rollbackCacheMu.Lock()
	cached, ok := rollbackCache[key]
	rollbackCacheMu.Unlock()
	if ok {
		return cached.rollback, cached.found, nil
	}

	result, found, err := g.walkRollback(ctx, tip, activePath)
	if err != nil {
		return rollback{}, false, err
	}
	rollbackCacheMu.Lock()
	if len(rollbackCache) >= rollbackCacheMaxEntries {
		clear(rollbackCache)
	}
	rollbackCache[key] = rollbackCacheEntry{rollback: result, found: found}
	rollbackCacheMu.Unlock()
	return result, found, nil
}

func (g *EnvironmentOperations) walkRollback(ctx context.Context, tip, activePath string) (rollback, bool, error) {
	commits, contents, err := g.rollbackWalk(ctx, tip, activePath)
	if err != nil {
		return rollback{}, false, err
	}
	return rollbackFromHistory(commits, contents)
}

// rollbackWalk returns up to maxRollbackDetectionWalk first-parent commits from tip, newest first, and
// the content ID of each (see contentIDs). With an activePath only the commits that changed it are
// returned, so commits for other paths on a shared branch do not use up the window. The result is
// kept on this instance (rollbackWalks), so a second call for the same tip in the same reconcile runs
// no git commands.
func (g *EnvironmentOperations) rollbackWalk(ctx context.Context, tip, activePath string) ([]string, []string, error) {
	key := rollbackCacheKey{tip: strings.ToLower(tip), activePath: activePath}
	if cached, ok := g.rollbackWalks[key]; ok {
		return cached.commits, cached.contents, nil
	}
	commits, err := g.rollbackWalkCommits(ctx, tip, activePath)
	if err != nil {
		return nil, nil, err
	}
	contents, err := g.contentIDs(ctx, commits, activePath)
	if err != nil {
		return nil, nil, err
	}
	if g.rollbackWalks == nil {
		g.rollbackWalks = map[rollbackCacheKey]rollbackWalkResult{}
	}
	g.rollbackWalks[key] = rollbackWalkResult{commits: commits, contents: contents}
	return commits, contents, nil
}

// rollbackWalkCommits lists the commits rollbackWalk compares. Limiting rev-list to a path compares
// trees only, which a blob-less partial clone already has. The path is passed as a literal pathspec,
// so a directory whose name reads as pathspec magic is still matched by name.
func (g *EnvironmentOperations) rollbackWalkCommits(ctx context.Context, tip, activePath string) ([]string, error) {
	cleaned := treePath(activePath)
	if cleaned == "" {
		return g.GetRevListFirstParent(ctx, tip, maxRollbackDetectionWalk)
	}
	gitPath := g.ClonePath()
	if gitPath == "" {
		return nil, fmt.Errorf("no repo path found for repo %q", g.gitRepo.Name)
	}
	stdout, stderr, err := g.runCmd(ctx, gitPath, "rev-list", "--first-parent", "--max-count="+strconv.Itoa(maxRollbackDetectionWalk), tip, "--", ":(literal)"+cleaned)
	if err != nil {
		return nil, fmt.Errorf("failed to list the commits that changed %q from %q: %w (stderr: %s)", cleaned, tip, err, stderr)
	}
	return strings.Fields(stdout), nil
}

// rollbackFromHistory is detectRollback's decision over a first-parent walk, newest first. contents[i]
// is the content ID of commits[i]; an empty ID ends the walk.
func rollbackFromHistory(commits, contents []string) (rollback, bool, error) {
	if len(commits) != len(contents) {
		return rollback{}, false, fmt.Errorf("got %d content IDs for %d commits; this should not happen, please report a bug", len(contents), len(commits))
	}
	type state struct {
		content string
		newest  string
		oldest  string
	}
	var states []state
	for i, content := range contents {
		if content == "" {
			break
		}
		if len(states) > 0 && states[len(states)-1].content == content {
			states[len(states)-1].oldest = commits[i]
			continue
		}
		states = append(states, state{content: content, newest: commits[i], oldest: commits[i]})
	}
	if len(states) == 0 {
		return rollback{}, false, nil
	}
	oldest := make(map[string]int, len(states))
	for i, s := range states {
		oldest[s.content] = i
	}
	if len(states) < 2 || oldest[states[0].content] == 0 {
		return rollback{}, false, nil
	}
	// A larger index is older. tipAge is when the tip's content first reached the branch.
	tipAge := oldest[states[0].content]
	// Walk back from the tip to the newest ordinary promotion: the newest state whose content was on
	// the branch for the first time. Every state on the way whose content is newer than the tip's is
	// rolled back while the tip is on the branch, however the restores in between moved (A, B, C, A,
	// B, A lists B and C). States at or before the tip's content are not: the tip did not move back
	// over them. The promotion ends the walk, so what an earlier rollback moved off of is no longer
	// listed once a promotion has followed it (A, B, A, C, A lists only C).
	var result rollback
	listed := map[string]bool{}
	for i := 1; i < len(states); i++ {
		content := states[i].content
		if oldest[content] < tipAge && !listed[content] {
			listed[content] = true
			result.RolledBackFrom = append(result.RolledBackFrom, states[i].newest)
		}
		if oldest[content] == i {
			break
		}
	}
	for _, s := range states[2:] {
		if s.content == states[0].content {
			result.RestoredFrom = s.newest
			break
		}
	}
	if len(result.RolledBackFrom) == 0 {
		return rollback{RestoredFrom: result.RestoredFrom}, false, nil
	}
	return result, true, nil
}

// restoreInWindow is a commit below the walk's tip that put back content the branch had before.
type restoreInWindow struct {
	commit       string
	restoredFrom string
}

// restoresInWindow applies rollbackFromHistory to every commit in a first-parent walk below the tip's
// content, each against only the commits before it, and returns the ones that put back earlier
// content: a rollback, or a move forward to content the branch had before (A, B, A, B). Newest first.
// Commits that left activePath alone are skipped: the commit under them that changed it is the restore.
// The tip, and the commits under it that share its content (the restore under later commits that
// left activePath alone), are left to RestoreBlockState and the ChangeTransferPolicy.
func restoresInWindow(commits, contents []string) ([]restoreInWindow, error) {
	if len(commits) != len(contents) {
		return nil, fmt.Errorf("got %d content IDs for %d commits; this should not happen, please report a bug", len(contents), len(commits))
	}
	start := 1
	for start < len(commits) && contents[start] != "" && contents[start] == contents[0] {
		start++
	}
	var found []restoreInWindow
	for i := start; i < len(commits); i++ {
		if contents[i] == "" {
			break
		}
		// A commit with the same content as the one before it left activePath alone (another app on a
		// shared branch, a file outside activePath). Only the oldest commit of such a run put the
		// content back, so only it is marked.
		if i+1 < len(contents) && contents[i+1] == contents[i] {
			continue
		}
		result, _, err := rollbackFromHistory(commits[i:], contents[i:])
		if err != nil {
			return nil, err
		}
		if result.RestoredFrom != "" {
			found = append(found, restoreInWindow{commit: commits[i], restoredFrom: result.RestoredFrom})
		}
	}
	return found, nil
}

// backfillKey identifies one finished BackfillRestoreNotes call: the repository the notes were pushed
// to, the tip, and the path. Unlike a rollbackCacheKey result, backfill writes to a remote, so the same
// tip in another repository (a fork or a mirror, with its own notes ref) is not finished.
type backfillKey struct {
	repoURL    string
	tip        string
	activePath string
}

// backfilledTips records the tips BackfillRestoreNotes has finished per repository, with how many
// commits it marked, so each active-branch move is walked for backfill once. Reset with the rollback
// cache's size limit.
var (
	backfilledTipsMu sync.Mutex
	backfilledTips   = map[backfillKey]int{}
)

// BackfillRestoreNotes marks the commits below tip that put earlier content back on the active branch
// (see restoresInWindow) with Promoter-restored-from, so each of them shows up as a restore in history
// whoever wrote it: rollbacks, and on purpose also a move forward to content the branch had before
// (the second B in A, B, A, B). Each note is the restore note a Promoter restore would have written
// (see restoreNotePayload). The tip itself, and the commits under it that share its content, are left
// to the ChangeTransferPolicy, which marks the rollback in force when RestoreBlockState detects one.
//
// A marked commit holds nothing while it stays below the tip. Accepted risk: notes are shared by
// everything that reads the repository and RestoreBlockState trusts the marker, so a marked commit
// that becomes the commit in force again (the branch is force-pushed back to it, or another policy's
// active branch has it as its tip) holds that policy. For a rollback that changes nothing, since its
// content is detected anyway; a marked forward move is held where it would not have been.
//
// A commit is only marked when it has no promotion-history note, is not marked with Promoter-restored-from
// in its commit message, and is not a promotion Promoter merged (isPromoterPromotion, the same check the
// gate uses), so a commit Promoter promoted is never relabeled. Accepted risk: a Promoter promotion back to
// an earlier dry SHA whose note was never written and whose message trailers the SCM dropped (for example
// a squash that rewrites the message) is indistinguishable from a hand-written rollback and is marked.
// It shows as a restore in history and is refused as a restore target, but never holds promotion.
// promotions are merge commits the caller knows Promoter merged but has not written a note for yet
// (see RestoreBlockState); they are never marked, so Promoter's own note can still be written. Empty
// values are ignored.
//
// A note another writer pushes for a commit between the no-note check here and the write is kept, and
// that commit still counts as marked below: its history changed too.
//
// All new notes are pushed at once. Returns how many commits were marked for tip. A tip whose backfill
// finished in this repository is not walked or written again; later calls, for example from another
// policy sharing the tip, return the count from the call that marked them, so each policy can wake its
// own history.
func (g *EnvironmentOperations) BackfillRestoreNotes(ctx context.Context, tip, activeBranch, activePath string, promotions ...string) (int, error) {
	if tip == "" {
		return 0, nil
	}
	key := backfillKey{repoURL: g.gap.GetGitHttpsRepoUrl(*g.gitRepo), tip: strings.ToLower(tip), activePath: activePath}
	backfilledTipsMu.Lock()
	marked, done := backfilledTips[key]
	backfilledTipsMu.Unlock()
	if done {
		return marked, nil
	}

	commits, contents, err := g.rollbackWalk(ctx, tip, activePath)
	if err != nil {
		return 0, err
	}
	candidates, err := restoresInWindow(commits, contents)
	if err != nil {
		return 0, err
	}
	candidates = slices.DeleteFunc(candidates, func(c restoreInWindow) bool {
		return slices.Contains(promotions, c.commit)
	})
	payloads, err := g.restoreNotesToBackfill(ctx, commits, contents, candidates, activeBranch, activePath)
	if err != nil {
		return 0, err
	}
	if err := g.writeHistoryNotes(ctx, payloads, keepExistingNote); err != nil {
		return 0, fmt.Errorf("failed to write restore notes for earlier rollbacks: %w", err)
	}

	backfilledTipsMu.Lock()
	if len(backfilledTips) >= rollbackCacheMaxEntries {
		clear(backfilledTips)
	}
	backfilledTips[key] = len(payloads)
	backfilledTipsMu.Unlock()
	return len(payloads), nil
}

// restoreNotesToBackfill returns the restore note to write for each candidate that has no
// promotion-history note, no Promoter-restored-from in its commit message, and is not a promotion
// Promoter merged, keyed by commit. commits and contents are the walk the candidates came from.
func (g *EnvironmentOperations) restoreNotesToBackfill(ctx context.Context, commits, contents []string, candidates []restoreInWindow, activeBranch, activePath string) (map[string]map[string][]string, error) {
	if len(candidates) == 0 {
		return nil, nil
	}
	if err := g.FetchNotes(ctx); err != nil {
		return nil, fmt.Errorf("failed to fetch git notes: %w", err)
	}
	shas := make([]string, 0, 2*len(candidates))
	for _, c := range candidates {
		shas = append(shas, c.commit, c.restoredFrom)
	}
	if err := g.LoadHistoryNotes(ctx, shas...); err != nil {
		return nil, fmt.Errorf("failed to prefetch history notes: %w", err)
	}
	payloads := map[string]map[string][]string{}
	for _, c := range candidates {
		note, err := g.GetHistoryNote(ctx, c.commit)
		if err != nil {
			return nil, fmt.Errorf("read promotion-history note for %q: %w", c.commit, err)
		}
		if len(note) > 0 {
			continue
		}
		trailers, err := g.GetTrailers(ctx, c.commit)
		if err != nil {
			return nil, fmt.Errorf("read commit trailers for %q: %w", c.commit, err)
		}
		if len(trailers[constants.TrailerRestoredFrom]) > 0 {
			continue
		}
		promoted, err := g.isPromoterPromotion(ctx, commits, contents, slices.Index(commits, c.commit), activeBranch, activePath)
		if err != nil {
			return nil, err
		}
		if promoted {
			continue
		}
		payload, err := g.restoreNotePayload(ctx, c.restoredFrom)
		if err != nil {
			return nil, err
		}
		payloads[c.commit] = payload
	}
	return payloads, nil
}

// isPromoterPromotion reports whether the commit at index i of a first-parent walk (commits and
// contents, newest first, as rollbackWalk returns them) is a promotion Promoter merged into
// activeBranch, read from its promotion-history note or, without one, its commit-message trailers
// (promotionTrailers). The gate (RestoreBlockState) and backfill both use it, so a commit is never
// held as a rollback by one and left unannotated as a promotion by the other.
//
// A pull request ID alone says how a commit landed, not what it was: a rollback can land through a
// pull request too, and a commit message (with its trailers) is copied by git cherry-pick or
// git commit -C. So the trailers must show a new promotion of this content into this branch:
//   - no Promoter-restored-from (that marks a restore, however it landed);
//   - Sha-dry-proposed equals the dry SHA in this commit's hydrator.metadata, so the trailers describe
//     this commit's content;
//   - Pull-request-target-branch, when present, is activeBranch, so they were not copied from another
//     environment's promotion;
//   - a Pull-request-id or Sha-hydrated-active, and neither matches the same trailer on an earlier
//     commit in the walk with the same content. A rewound DRY branch promoted again goes through a new
//     pull request from a newer active commit; a copied message repeats the original's values.
//
// A commit message copied from outside the walk (more than maxRollbackDetectionWalk commits back) is
// not caught by the last check.
func (g *EnvironmentOperations) isPromoterPromotion(ctx context.Context, commits, contents []string, i int, activeBranch, activePath string) (bool, error) {
	if i < 0 || i >= len(commits) || len(contents) != len(commits) {
		return false, fmt.Errorf("commit index %d is outside a walk of %d commits with %d content IDs; this should not happen, please report a bug", i, len(commits), len(contents))
	}
	trailers, err := g.promotionTrailers(ctx, commits[i])
	if err != nil {
		return false, err
	}
	if len(trailers[constants.TrailerRestoredFrom]) > 0 {
		return false, nil
	}
	drySha := firstTrailer(trailers, constants.TrailerShaDryProposed)
	id := firstTrailer(trailers, constants.TrailerPullRequestID)
	activeHydrated := firstTrailer(trailers, constants.TrailerShaHydratedActive)
	if drySha == "" || (id == "" && activeHydrated == "") {
		return false, nil
	}
	if target := firstTrailer(trailers, constants.TrailerPullRequestTargetBranch); target != "" && target != activeBranch {
		return false, nil
	}
	meta, err := g.GetShaMetadataFromFile(ctx, commits[i], activePath)
	if _, malformed := errors.AsType[*MalformedHydratorMetadataError](err); malformed {
		// Without readable metadata the trailers can't be tied to this commit's content. Not trusting
		// them keeps a possible rollback held, which a release clears.
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("failed to read hydrator metadata for %q: %w", commits[i], err)
	}
	if !strings.EqualFold(meta.Sha, drySha) {
		return false, nil
	}
	for j := i + 1; j < len(commits) && contents[j] != ""; j++ {
		if contents[j] != contents[i] {
			continue
		}
		earlier, err := g.promotionTrailers(ctx, commits[j])
		if err != nil {
			return false, err
		}
		if id != "" && firstTrailer(earlier, constants.TrailerPullRequestID) == id {
			return false, nil
		}
		if activeHydrated != "" && strings.EqualFold(firstTrailer(earlier, constants.TrailerShaHydratedActive), activeHydrated) {
			return false, nil
		}
	}
	return true, nil
}

// firstTrailer returns the first value of key in trailers, or "".
func firstTrailer(trailers map[string][]string, key string) string {
	if values := trailers[key]; len(values) > 0 {
		return strings.TrimSpace(values[0])
	}
	return ""
}

// SameContent reports whether commits a and b have the same activePath subtree (the same whole tree
// when activePath is empty), the content detectRollback compares. A commit without that path never
// matches.
func (g *EnvironmentOperations) SameContent(ctx context.Context, a, b, activePath string) (bool, error) {
	ids, err := g.contentIDs(ctx, []string{a, b}, activePath)
	if err != nil {
		return false, err
	}
	if len(ids) != 2 {
		return false, fmt.Errorf("got %d content IDs for 2 commits; this should not happen, please report a bug", len(ids))
	}
	return ids[0] != "" && ids[0] == ids[1], nil
}

// treePath cleans activePath the way buildHydratorMetadataPath does: git resolves "<commit>:apps/demo"
// and the pathspec "apps/demo", but not "apps//demo" or "./apps/demo" literally. Rooting it first turns
// "", "." and "/" into "", the whole tree.
func treePath(activePath string) string {
	return strings.TrimPrefix(path.Clean("/"+activePath), "/")
}

// contentIDs returns, for each commit, the object ID of its activePath subtree, or of its whole tree
// when activePath is empty. A commit without that path gets an empty ID. One cat-file --batch-check
// call resolves them all; it reads only commit and tree objects.
func (g *EnvironmentOperations) contentIDs(ctx context.Context, commits []string, activePath string) ([]string, error) {
	if len(commits) == 0 {
		return nil, nil
	}
	gitPath := g.ClonePath()
	if gitPath == "" {
		return nil, fmt.Errorf("no repo path found for repo %q", g.gitRepo.Name)
	}
	cleaned := treePath(activePath)
	requests := make([]string, len(commits))
	for i, commit := range commits {
		if cleaned == "" {
			requests[i] = commit + "^{tree}"
		} else {
			requests[i] = commit + ":" + cleaned
		}
	}
	stdin := strings.NewReader(strings.Join(requests, "\n") + "\n")
	stdout, stderr, err := runCmdWithEnvAndStdin(ctx, g.gap, gitPath, nil, stdin, "cat-file", "--batch-check=%(objectname) %(objecttype)")
	if err != nil {
		return nil, fmt.Errorf("failed to read content IDs for rollback detection: %w (stderr: %s)", err, stderr)
	}
	lines := strings.Split(strings.TrimSuffix(stdout, "\n"), "\n")
	if len(lines) != len(commits) {
		return nil, fmt.Errorf("cat-file --batch-check returned %d lines for %d requests; this should not happen, please report a bug", len(lines), len(commits))
	}
	ids := make([]string, len(commits))
	for i, line := range lines {
		// A missing path prints "<request> missing"; anything that is not a tree is not content we compare.
		fields := strings.Fields(line)
		if len(fields) == 2 && fields[1] == "tree" {
			ids[i] = fields[0]
		}
	}
	return ids, nil
}

// UnblockRestore stamps Promoter-restore-unblocked-at on restoreSha's promotion-history note so the
// ChangeTransferPolicy can resume auto-merge. at is written as RFC 3339 UTC. Returns true when the
// note was written (or already had the trailer). Idempotent: a note that already carries the trailer
// is left alone.
//
// For a commit marked with Promoter-restored-from, the note is preferred; when it is absent, empty, or
// not valid JSON the note is built from the commit-message trailers (the same fallback WriteRestoreNote
// uses), then the unblock key is added. A commit that is not marked is a rollback found by detection:
// restoredFrom names the earlier commit it put back, and the note written is the restore note a Promoter
// restore would carry (see restoreNotePayload) plus the unblock key, so history shows it as a released
// restore. Returns false with no error when restoreSha is not marked and restoredFrom is empty.
func (g *EnvironmentOperations) UnblockRestore(ctx context.Context, restoreSha, restoredFrom string, at time.Time) (bool, error) {
	note, err := g.GetHistoryNote(ctx, restoreSha)
	if err != nil {
		return false, fmt.Errorf("read promotion-history note for %q: %w", restoreSha, err)
	}
	if len(note[constants.TrailerRestoreUnblockedAt]) > 0 {
		return true, nil
	}

	marked, err := g.CommitIsRestore(ctx, restoreSha)
	if err != nil {
		return false, err
	}
	var payload map[string][]string
	switch {
	case marked:
		trailers := note
		if len(trailers) == 0 {
			trailers, err = g.GetTrailers(ctx, restoreSha)
			if err != nil {
				return false, fmt.Errorf("read commit trailers for %q: %w", restoreSha, err)
			}
		}
		payload = make(map[string][]string, len(trailers)+1)
		maps.Copy(payload, trailers)
	case restoredFrom != "":
		payload, err = g.restoreNotePayload(ctx, restoredFrom)
		if err != nil {
			return false, err
		}
	default:
		return false, nil
	}
	payload[constants.TrailerRestoreUnblockedAt] = []string{at.UTC().Format(time.RFC3339)}
	if err := g.SetHistoryNote(ctx, restoreSha, payload); err != nil {
		return false, fmt.Errorf("write Promoter-restore-unblocked-at for %q: %w", restoreSha, err)
	}
	return true, nil
}

// refuseReleasedRestore rejects a restore when the restore commit already in place for targetSha
// (restoreSha) has a promotion-history note that carries Promoter-restore-unblocked-at. That trailer
// is stamped when the RestoreActiveCommit that wrote the commit is released. Nothing has changed
// what that commit restored, so there is no new commit to gate on, and the note is left in place so
// the unblock stays in history. A repeat call before that trailer exists is not an error: it is the
// same restore retrying after the commit was already pushed.
func (g *EnvironmentOperations) refuseReleasedRestore(ctx context.Context, restoreSha, targetSha string) error {
	note, err := g.GetHistoryNote(ctx, restoreSha)
	if err != nil {
		return fmt.Errorf("read promotion-history note for %q: %w", restoreSha, err)
	}
	if len(note[constants.TrailerRestoreUnblockedAt]) == 0 {
		return nil
	}
	return &RestoreAlreadyReleasedError{RestoreSha: restoreSha, TargetSha: targetSha}
}

// RestoreAlreadyReleasedError reports that the restore commit already in place (RestoreSha: the
// rollback in force, see restoreCommit; with an activePath usually the latest commit that changed it,
// but a marked restore above that commit which left activePath alone is the one in force) restores
// TargetSha and its promotion-history note already carries Promoter-restore-unblocked-at. The note is left unchanged
// and nothing is written. The RestoreActiveCommit controller deletes the object on this error:
// retrying cannot restore, and a pending object blocks promotion.
type RestoreAlreadyReleasedError struct {
	RestoreSha string
	TargetSha  string
}

// Error implements the error interface for RestoreAlreadyReleasedError.
func (e *RestoreAlreadyReleasedError) Error() string {
	return fmt.Sprintf("restore commit %q already restores %q and carries %s; it cannot be restored again until a newer commit changes what it restored", e.RestoreSha, e.TargetSha, constants.TrailerRestoreUnblockedAt)
}

// restoreCommit returns the commit whose markers decide whether tip is a restore at activePath, with
// that commit's promotion trailers (note, then commit trailers; see promotionTrailers) and whether it
// restores activePath (see restoresPath). When it does not, a Promoter-restored-from in the trailers is
// for another path the same commit rolled back. The commit is:
//   - tip itself when it restores activePath (see restoresPath), even if it leaves activePath alone
//     (for example a restore written by hand as an empty commit);
//   - otherwise the newest commit above RestoreStateCommit(tip, activePath) that restores activePath
//     and has tip's content there. Such a restore put back the content activePath already had, so
//     RestoreStateCommit passes over it, but it is the restore in force, and its release, not the
//     older one's, decides the hold. A restore with other content reached tip through a merge that
//     did not keep it;
//   - otherwise RestoreStateCommit(tip, activePath): the commit that moved activePath to tip's
//     content, under commits that left activePath alone.
//
// It returns tip with no trailers when no commit in tip's history changed activePath.
func (g *EnvironmentOperations) restoreCommit(ctx context.Context, tip, activePath string) (string, map[string][]string, bool, error) {
	trailers, restores, err := g.restoresPath(ctx, tip, activePath)
	if err != nil || restores {
		return tip, trailers, restores, err
	}
	pathCommit, err := g.RestoreStateCommit(ctx, tip, activePath)
	if err != nil {
		return "", nil, false, err
	}
	if pathCommit == "" {
		// activePath was never on the branch, so any markers on tip are another path's restore.
		return tip, nil, false, nil
	}
	if pathCommit == tip {
		return tip, trailers, false, nil
	}
	stdout, stderr, err := g.runCmd(ctx, g.ClonePath(), "rev-list", "--grep=^"+constants.TrailerRestoredFrom+":", pathCommit+".."+tip)
	if err != nil {
		return "", nil, false, fmt.Errorf("failed to find restores between %q and %q: %w (stderr: %s)", pathCommit, tip, err, stderr)
	}
	candidates := strings.Fields(stdout)
	// The range also holds commits a merge brought in. One whose activePath differs from tip's is not
	// in force: a merge that kept the other side's content left what it restored out of the branch.
	content, err := g.contentIDs(ctx, append([]string{tip}, candidates...), activePath)
	if err != nil {
		return "", nil, false, err
	}
	if len(content) != len(candidates)+1 {
		return "", nil, false, fmt.Errorf("got %d content IDs for %d commits; this should not happen, please report a bug", len(content), len(candidates)+1)
	}
	// Newest first. A note can carry the marker without the message, but a restore that left
	// activePath unchanged is written by hand or by Promoter with both, so the message is searched.
	for i, candidate := range candidates {
		if content[i+1] != content[0] {
			continue
		}
		candidateTrailers, restores, err := g.restoresPath(ctx, candidate, activePath)
		if err != nil {
			return "", nil, false, err
		}
		if restores {
			return candidate, candidateTrailers, true, nil
		}
	}
	trailers, restores, err = g.restoresPath(ctx, pathCommit, activePath)
	if err != nil {
		return "", nil, false, err
	}
	return pathCommit, trailers, restores, nil
}

// restoresPath returns sha's promotion trailers and whether sha is a restore of activePath: it carries
// Promoter-restored-from and, with an activePath, has the content the commit it names has there and
// either changed activePath from its first parent or changed nothing at all. Having no content there
// counts when the commit removed activePath, which is what restoring a commit from before the
// application existed does.
//
// The marker is on the whole commit, so on a shared active branch every policy reads it. A restore of
// another path leaves activePath alone, and when activePath has not changed since the named commit
// its content matches that commit's too; what tells the two apart is that the restore changed other
// files but not activePath. A commit that changes nothing (a restore written by hand as an empty
// commit) names no path, so it restores every path whose content matches. A commit with no parent
// counts as having changed activePath.
func (g *EnvironmentOperations) restoresPath(ctx context.Context, sha, activePath string) (map[string][]string, bool, error) {
	trailers, err := g.promotionTrailers(ctx, sha)
	if err != nil {
		return nil, false, err
	}
	restoredFrom := trailers[constants.TrailerRestoredFrom]
	if len(restoredFrom) == 0 {
		return trailers, false, nil
	}
	if treePath(activePath) == "" {
		return trailers, true, nil
	}
	parent := sha + "^"
	content, err := g.contentIDs(ctx, []string{sha, restoredFrom[0], parent}, activePath)
	if err != nil {
		return nil, false, err
	}
	if len(content) != 3 {
		return nil, false, fmt.Errorf("got %d content IDs for 3 commits; this should not happen, please report a bug", len(content))
	}
	// No content on either side is a restore only when sha removed activePath.
	if content[0] != content[1] || (content[0] == "" && content[2] == "") {
		return trailers, false, nil
	}
	if content[0] != content[2] {
		return trailers, true, nil
	}
	// activePath is as the parent left it. Only a commit that changes nothing is still a restore of it.
	trees, err := g.contentIDs(ctx, []string{sha, parent}, "")
	if err != nil {
		return nil, false, err
	}
	if len(trees) != 2 {
		return nil, false, fmt.Errorf("got %d tree IDs for 2 commits; this should not happen, please report a bug", len(trees))
	}
	return trailers, trees[0] != "" && trees[0] == trees[1], nil
}

// WriteRestoreNote writes the restore commit's promotion-history note: targetSha's note with
// Promoter-restored-from added and Promoter-restore-unblocked-at removed (see restoreNotePayload).
// RestoreActiveBranch calls it for the restore commit it creates; the ChangeTransferPolicy calls it to
// mark a rollback that something other than Promoter wrote.
//
// A Promoter-restore-unblocked-at already on restoreSha's own note is kept (see keepRelease): a rollback
// written outside Promoter can be released while the reconcile that marks it is running.
func (g *EnvironmentOperations) WriteRestoreNote(ctx context.Context, restoreSha, targetSha string) error {
	payload, err := g.restoreNotePayload(ctx, targetSha)
	if err != nil {
		return err
	}
	if err := g.writeHistoryNotes(ctx, map[string]map[string][]string{restoreSha: payload}, keepRelease); err != nil {
		return fmt.Errorf("write restore note for %q: %w", restoreSha, err)
	}
	return nil
}

// restoreNotePayload is the promotion-history note for a commit that restores targetSha: targetSha's
// note (or its commit-message trailers when the note is absent, empty, or not valid JSON) with
// Promoter-restored-from set to targetSha. Promoter-restore-unblocked-at is dropped: when targetSha is
// itself a restore that was released, that release does not carry over to the new restore.
func (g *EnvironmentOperations) restoreNotePayload(ctx context.Context, targetSha string) (map[string][]string, error) {
	trailers, err := g.GetHistoryNote(ctx, targetSha)
	if err != nil {
		return nil, fmt.Errorf("read promotion-history note for %q: %w", targetSha, err)
	}
	if len(trailers) == 0 {
		trailers, err = g.GetTrailers(ctx, targetSha)
		if err != nil {
			return nil, fmt.Errorf("read commit trailers for %q: %w", targetSha, err)
		}
	}
	copied := make(map[string][]string, len(trailers)+1)
	maps.Copy(copied, trailers)
	delete(copied, constants.TrailerRestoreUnblockedAt)
	copied[constants.TrailerRestoredFrom] = []string{targetSha}
	return copied, nil
}

// restoreTree is targetSha's tree, or the active tip's tree with activePath replaced by targetSha's.
func (g *EnvironmentOperations) restoreTree(ctx context.Context, activeRef, targetSha, activePath string) (string, error) {
	if activePath == "" {
		return g.revParse(ctx, targetSha+"^{tree}")
	}
	return g.overlayPathTree(ctx, activeRef, targetSha, activePath)
}

// overlayPathTree returns baseRef's tree with path replaced by sourceRef's content at path, or with
// path removed when sourceRef has nothing there. The tree is built in a temporary index
// (GIT_INDEX_FILE) outside the clone. The clone is bare, so it has no index of its own.
func (g *EnvironmentOperations) overlayPathTree(ctx context.Context, baseRef, sourceRef, path string) (string, error) {
	logger := log.FromContext(ctx)
	gitPath := g.ClonePath()

	tmpIndex, err := os.CreateTemp("", "promoter-index-*")
	if err != nil {
		return "", fmt.Errorf("failed to create temp index: %w", err)
	}
	tmpIndexPath := tmpIndex.Name()
	_ = tmpIndex.Close()
	defer func() {
		if rmErr := os.Remove(tmpIndexPath); rmErr != nil && !os.IsNotExist(rmErr) {
			logger.Error(rmErr, "failed to remove temp index", "path", tmpIndexPath)
		}
	}()
	indexEnv := []string{"GIT_INDEX_FILE=" + tmpIndexPath}

	if _, stderr, err := g.runCmdWithEnv(ctx, gitPath, indexEnv, "read-tree", baseRef); err != nil {
		return "", fmt.Errorf("failed to read tree %q: %w (stderr: %s)", baseRef, err, stderr)
	}

	// Drop the whole subtree first so sourceRef's version, including its deletions, replaces it.
	if _, stderr, err := g.runCmdWithEnv(ctx, gitPath, indexEnv, "rm", "-r", "-f", "--cached", "--ignore-unmatch", "--", ":(literal)"+path); err != nil {
		return "", fmt.Errorf("failed to remove %q from index: %w (stderr: %s)", path, err, stderr)
	}

	// Skip the overlay when sourceRef has no content at path; the subtree then stays removed.
	lsTreeStdout, stderr, err := g.runCmd(ctx, gitPath, "ls-tree", sourceRef, "--", ":(literal)"+path)
	if err != nil {
		return "", fmt.Errorf("failed to inspect %q on %q: %w (stderr: %s)", path, sourceRef, err, stderr)
	}
	if strings.TrimSpace(lsTreeStdout) != "" {
		// -i skips the work-tree check. read-tree --prefix otherwise refuses to run in a bare repository.
		if _, stderr, err := g.runCmdWithEnv(ctx, gitPath, indexEnv, "read-tree", "-i", "--prefix="+path+"/", sourceRef+":"+path); err != nil {
			return "", fmt.Errorf("failed to overlay %q from %q: %w (stderr: %s)", path, sourceRef, err, stderr)
		}
	}

	treeSha, stderr, err := g.runCmdWithEnv(ctx, gitPath, indexEnv, "write-tree")
	if err != nil {
		return "", fmt.Errorf("failed to write tree: %w (stderr: %s)", err, stderr)
	}
	return strings.TrimSpace(treeSha), nil
}

// refuseRestoreTarget rejects a target whose promotion-history note or commit message carries
// Promoter-restored-from. That trailer is written only on the restore commit this function creates.
// The commit the restore moved off of keeps the note it already had, so it does not match here.
func (g *EnvironmentOperations) refuseRestoreTarget(ctx context.Context, targetSha string) error {
	restore, err := g.CommitIsRestore(ctx, targetSha)
	if err != nil {
		return fmt.Errorf("failed to check whether %q is a restore commit: %w", targetSha, err)
	}
	if restore {
		return fmt.Errorf("commit %q carries %s and cannot be restored to", targetSha, constants.TrailerRestoredFrom)
	}
	return nil
}

// ensureInHistory makes sure sha is a commit that the active branch already contains: its tip
// or one of the tip's ancestors. A restore only puts back something that was on the branch before,
// so a RestoreActiveCommit cannot push a commit that never went through promotion (another environment's
// branch, an unmerged pull request head) straight to the active branch.
//
// The active branch was just fetched, so every commit in its history is already in the clone and
// nothing is fetched here.
func (g *EnvironmentOperations) ensureInHistory(ctx context.Context, sha, activeBranch, activeTip string) error {
	if _, stderr, err := g.runCmd(ctx, g.ClonePath(), "cat-file", "-e", sha+"^{commit}"); err != nil {
		return fmt.Errorf("%q is not a commit in the history of active branch %q: %w (stderr: %s)", sha, activeBranch, err, stderr)
	}
	if sha == activeTip {
		return nil
	}
	contained, err := g.CommitIsAncestor(ctx, sha, activeTip)
	if err != nil {
		return err
	}
	if !contained {
		return fmt.Errorf("commit %q is not in the history of active branch %q; only a version that was on the active branch can be restored", sha, activeBranch)
	}
	return nil
}

func (g *EnvironmentOperations) revParse(ctx context.Context, rev string) (string, error) {
	stdout, stderr, err := g.runCmd(ctx, g.ClonePath(), "rev-parse", "--verify", rev)
	if err != nil {
		return "", fmt.Errorf("failed to resolve %q: %w (stderr: %s)", rev, err, stderr)
	}
	return strings.TrimSpace(stdout), nil
}

func (g *EnvironmentOperations) commitTree(ctx context.Context, tree string, parents []string, message string) (string, error) {
	args := make([]string, 0, 2+2*len(parents)+2)
	args = append(args, "commit-tree", tree)
	for _, parent := range parents {
		args = append(args, "-p", parent)
	}
	args = append(args, "-m", message)
	stdout, stderr, err := g.runCmd(ctx, g.ClonePath(), args...)
	if err != nil {
		return "", fmt.Errorf("commit-tree: %w (stderr: %s)", err, stderr)
	}
	return strings.TrimSpace(stdout), nil
}

// pushCommitWithLease pushes commitSha to branch only if the remote branch is still expectedTip.
// commitSha is parented on expectedTip, so a plain push would already reject a branch that moved
// forward; the lease also rejects one that was rewound to an ancestor, where a plain push would
// fast-forward and put back the commits that were removed.
//
// The branch is dropped from the remote snapshot and the local ref cache either way, so a later
// GetBranchSha re-probes instead of returning the pre-push tip. origin/<branch> stays at that
// pre-push tip until the next fetch: this clone has no fetch refspec, and git push only advances
// a remote-tracking ref when one maps the destination.
func (g *EnvironmentOperations) pushCommitWithLease(ctx context.Context, commitSha, branch, expectedTip string) error {
	lease := "refs/heads/" + branch + ":" + expectedTip
	refspec := commitSha + ":refs/heads/" + branch
	_, stderr, err := g.runCmd(ctx, g.ClonePath(), "push", "--force-with-lease="+lease, "origin", refspec)
	g.forgetRemoteRef(branchRef(branch))
	g.forgetLocalRef(TrackingRef(branch))
	if err != nil {
		return fmt.Errorf("failed to push %s to %q: %w (stderr: %s)", commitSha, branch, err, stderr)
	}
	return nil
}
