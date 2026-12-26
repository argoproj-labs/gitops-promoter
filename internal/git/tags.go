package git

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/argoproj-labs/gitops-promoter/internal/metrics"
)

// commitsOnlyFilter keeps trees and blobs out of a fetch. Ordering environments needs the shape of the
// dry history (which commit contains which), never its contents, and trees are most of a repository.
const commitsOnlyFilter = "--filter=tree:0"

// noLazyFetchEnv keeps a local probe local. The clone is a promisor, so git would otherwise try to
// download a missing object from the remote, with no negotiation, and then report it as present.
var noLazyFetchEnv = []string{"GIT_NO_LAZY_FETCH=1"}

// EnvironmentRefPrefix is the namespace of the branches the controller creates by default for environments
// to hydrate from: promoter/dry/<active branch>[/<activePath>]. One branch rule on promoter/dry/** covers
// every ref the controller moves, and the webhook receiver knows a push under it is never a hydrated branch.
const EnvironmentRefPrefix = "promoter/dry/"

// tagRef is the ref on the remote that an environment's hydrator reads. It is a branch: the name "tag" is
// kept from the first version of the gate, which used tags. A branch is what hydrators follow natively, its
// pushes are announced by every SCM, and the remote can tell a fast-forward from a rewind, so a branch rule
// can allow the one and restrict the other.
func tagRef(tag string) string {
	return branchRef(tag)
}

// localTagRef is where the clone keeps its copy of an environment ref.
func localTagRef(tag string) string {
	return trackingRef(tag)
}

// TagState is a tag as it was last read from the remote.
type TagState struct {
	// Raw is what the tag ref holds: a commit for a lightweight tag, a tag object for an annotated one.
	// Empty when the tag does not exist. A leased push compares against this value.
	Raw string
	// Commit is the commit the tag points at. Empty when the tag does not exist.
	Commit string
}

// DryRefs is the state of the refs that order a PromotionStrategy's environments.
type DryRefs struct {
	// Tags maps every requested tag name to its state. A tag that does not exist maps to a zero TagState.
	Tags map[string]TagState
	// Head is the commit at the head of the dry branch.
	Head string
	// NotesTip is the tip of PromoterValidationsNotesRef, empty when the ref does not exist.
	NotesTip string
}

// DryBranchNotFoundError is returned by SyncDryRefs when the dry branch does not exist on the remote.
type DryBranchNotFoundError struct {
	Branch string
}

func (e *DryBranchNotFoundError) Error() string {
	return fmt.Sprintf("dry branch %q does not exist on the remote", e.Branch)
}

// TagRewindError is returned by MoveTag when the move is not a fast-forward and the caller did not say that
// it means to rewind. Nothing was pushed.
type TagRewindError struct {
	// Tag is the environment ref, From the commit it is on, and To the commit it was to be moved to.
	Tag  string
	From string
	To   string
}

func (e *TagRewindError) Error() string {
	return fmt.Sprintf("refusing to move %q from %s to %s: not a fast-forward, and the move was not planned as a rewind", e.Tag, e.From, e.To)
}

// TagPushError is returned by MoveTag when the remote did not take the push.
type TagPushError struct {
	// Tag is the tag that was pushed.
	Tag string
	// Reason is what git reported for the tag, for example "[rejected] (stale info)".
	Reason string
}

func (e *TagPushError) Error() string {
	return fmt.Sprintf("push of tag %q was not accepted: %s", e.Tag, e.Reason)
}

// SyncDryRefs brings the dry branch, the given tags and the validation notes up to date in the clone and
// returns where each one is. It asks the remote once which refs moved and fetches only those. A tag
// that was moved, including backward, is read at its new position; a tag that was deleted is deleted
// locally too.
//
// The dry branch and the tags are fetched without trees or blobs: callers only ask which commit contains
// which. The notes are fetched whole, because their contents are read.
//
// Read-only with respect to the clone's index/worktree/HEAD.
func (g *EnvironmentOperations) SyncDryRefs(ctx context.Context, dryBranch string, tags []string) (DryRefs, error) {
	gitPath := g.ClonePath()
	if gitPath == "" {
		return DryRefs{}, fmt.Errorf("no repo path found for repo %q", g.gitRepo.Name)
	}

	refs := make([]string, 0, len(tags)+2)
	refs = append(refs, branchRef(dryBranch), PromoterValidationsNotesRef)
	for _, tag := range tags {
		refs = append(refs, tagRef(tag))
	}
	remote, err := lsRemoteRefs(ctx, g.gap, g.gitRepo, refs...)
	if err != nil {
		return DryRefs{}, fmt.Errorf("failed to list the dry branch, tags and validation notes: %w", err)
	}
	if remote[branchRef(dryBranch)] == "" {
		return DryRefs{}, &DryBranchNotFoundError{Branch: dryBranch}
	}

	localRefs := make([]string, 0, len(refs))
	localRefs = append(localRefs, trackingRef(dryBranch), PromoterValidationsNotesRef)
	for _, tag := range tags {
		localRefs = append(localRefs, localTagRef(tag))
	}
	local, err := g.localRefShas(ctx, localRefs...)
	if err != nil {
		return DryRefs{}, err
	}

	// The tags are fetched on their own, so that a failure can be put down to a tag, and before the
	// branch. The two fetches are not one snapshot of the remote. With the branch read last, and read
	// again whenever a tag was fetched, the head is never older than a tag. The other way round, a push
	// that moves the branch and a tag between the two would pair the new tag with the old head. The tag
	// would then look as if it were not on the dry branch, which is what a force-push leaves behind, and
	// callers put such a tag back.
	tagSpecs, err := g.staleTagRefspecs(ctx, tags, remote, local)
	if err != nil {
		return DryRefs{}, err
	}
	if err := g.fetchCommitsOnly(ctx, tagSpecs...); err != nil {
		return DryRefs{}, fmt.Errorf("failed to fetch the environment tags (each must point at a commit): %w", err)
	}
	if len(tagSpecs) > 0 || local[trackingRef(dryBranch)] != remote[branchRef(dryBranch)] {
		if err := g.fetchCommitsOnly(ctx, "+"+branchRef(dryBranch)+":"+trackingRef(dryBranch)); err != nil {
			return DryRefs{}, fmt.Errorf("failed to fetch dry branch %q: %w", dryBranch, err)
		}
		g.forgetLocalRef(trackingRef(dryBranch))
	}

	notesTip, err := g.syncValidationNotes(ctx, remote[PromoterValidationsNotesRef], local[PromoterValidationsNotesRef])
	if err != nil {
		return DryRefs{}, err
	}

	// Report what the clone now holds rather than what ls-remote said: a ref that moved between the
	// two reads is then described by the objects that were actually fetched.
	head, err := g.revParse(ctx, trackingRef(dryBranch)+"^{commit}")
	if err != nil {
		return DryRefs{}, fmt.Errorf("failed to resolve dry branch %q: %w", dryBranch, err)
	}
	states, err := g.localTagStates(ctx, tags)
	if err != nil {
		return DryRefs{}, err
	}
	return DryRefs{Head: head, Tags: states, NotesTip: notesTip}, nil
}

// ReadTag reads one tag from the remote, as SyncDryRefs does for many.
//
// Read-only with respect to the clone's index/worktree/HEAD.
func (g *EnvironmentOperations) ReadTag(ctx context.Context, tag string) (TagState, error) {
	if g.ClonePath() == "" {
		return TagState{}, fmt.Errorf("no repo path found for repo %q", g.gitRepo.Name)
	}
	remote, err := lsRemoteRefs(ctx, g.gap, g.gitRepo, tagRef(tag))
	if err != nil {
		return TagState{}, fmt.Errorf("failed to list tag %q: %w", tag, err)
	}
	g.forgetLocalRef(localTagRef(tag))
	local, err := g.localRefShas(ctx, localTagRef(tag))
	if err != nil {
		return TagState{}, err
	}
	refspecs, err := g.staleTagRefspecs(ctx, []string{tag}, remote, local)
	if err != nil {
		return TagState{}, err
	}
	if err := g.fetchCommitsOnly(ctx, refspecs...); err != nil {
		return TagState{}, fmt.Errorf("failed to fetch tag %q: %w", tag, err)
	}
	states, err := g.localTagStates(ctx, []string{tag})
	if err != nil {
		return TagState{}, err
	}
	return states[tag], nil
}

// staleTagRefspecs returns the refspecs to fetch for the tags whose local copy differs from the remote,
// and deletes the local copy of tags the remote no longer has.
func (g *EnvironmentOperations) staleTagRefspecs(ctx context.Context, tags []string, remote, local map[string]string) ([]string, error) {
	var refspecs []string
	for _, tag := range tags {
		ref, localRef := tagRef(tag), localTagRef(tag)
		switch {
		case remote[ref] == "" && local[localRef] != "":
			_, stderr, err := g.runCmd(ctx, g.ClonePath(), "update-ref", "-d", localRef)
			g.forgetLocalRef(localRef)
			if err != nil {
				return nil, fmt.Errorf("failed to delete local tag %q: %w (stderr: %s)", tag, err, stderr)
			}
		case remote[ref] != "" && remote[ref] != local[localRef]:
			refspecs = append(refspecs, "+"+ref+":"+localRef)
			g.forgetLocalRef(localRef)
		default:
			// The local copy already matches the remote.
		}
	}
	return refspecs, nil
}

// fetchCommitsOnly fetches the given refspecs from origin without trees or blobs. It is a no-op without
// refspecs. --no-tags keeps the fetch from also pulling every tag that points into the fetched history.
func (g *EnvironmentOperations) fetchCommitsOnly(ctx context.Context, refspecs ...string) error {
	if len(refspecs) == 0 {
		return nil
	}
	args := make([]string, 0, 4+len(refspecs))
	args = append(args, "fetch", "--no-tags", commitsOnlyFilter, "origin")
	args = append(args, refspecs...)

	start := time.Now()
	_, stderr, err := g.runCmd(ctx, g.ClonePath(), args...)
	metrics.RecordGitOperation(g.gitRepo, metrics.GitOperationFetch, metrics.GitOperationResultFromError(err), time.Since(start))
	if err != nil {
		return fmt.Errorf("git fetch failed: %w (stderr: %s)", err, strings.TrimSpace(stderr))
	}
	return nil
}

// localTagStates reads the given tags from the clone. A tag that is absent maps to a zero TagState. A
// tag that points at something other than a commit is an error: nothing can be hydrated from it.
func (g *EnvironmentOperations) localTagStates(ctx context.Context, tags []string) (map[string]TagState, error) {
	states := make(map[string]TagState, len(tags))
	for _, tag := range tags {
		states[tag] = TagState{}
	}
	if len(tags) == 0 {
		return states, nil
	}

	const fieldSep = "\x00"
	args := make([]string, 0, 2+len(tags))
	args = append(args, "for-each-ref", "--format=%(refname)%00%(objectname)%00%(objecttype)")
	for _, tag := range tags {
		args = append(args, localTagRef(tag))
	}
	stdout, stderr, err := g.runCmd(ctx, g.ClonePath(), args...)
	if err != nil {
		return nil, fmt.Errorf("failed to read local tags: %w (stderr: %s)", err, stderr)
	}
	for line := range strings.SplitSeq(strings.TrimSpace(stdout), "\n") {
		fields := strings.Split(line, fieldSep)
		if len(fields) != 3 {
			continue
		}
		// for-each-ref patterns also match refs nested below them, so keep exact matches only.
		tag, isTag := strings.CutPrefix(fields[0], trackingRef(""))
		if _, requested := states[tag]; !isTag || !requested {
			continue
		}
		raw, objectType := fields[1], fields[2]
		commit := raw
		if objectType != "commit" {
			// An annotated tag, possibly of another tag. Peel all the way down.
			commit, err = g.revParse(ctx, fields[0]+"^{commit}")
			if err != nil {
				return nil, fmt.Errorf("tag %q does not point at a commit: %w", tag, err)
			}
		}
		states[tag] = TagState{Raw: raw, Commit: commit}
	}
	return states, nil
}

// MoveTag points the environment ref tag at sha on the remote, creating it when it does not exist. The push
// is a compare-and-swap: it only goes through while the ref still holds expectedRaw on the remote (the
// TagState.Raw that was last read), and an empty expectedRaw means the ref must not exist. A ref that
// someone moved, created or deleted since it was read is therefore never overwritten.
//
// A move is a fast-forward unless rewind says otherwise. The lease alone would let any move through, since
// it replaces git's own fast-forward check, so the check is made here against the leased value: with the
// lease, "sha contains expectedRaw" in the clone is "the push is a fast-forward" on the remote. A move that
// is not one is refused with a *TagRewindError before anything is pushed. A caller that means to rewind (a
// person validated an older commit, or the ref is put back on a rewritten dry branch) passes rewind. The
// remote may still refuse it: a branch rule that blocks force pushes lets the fast-forwards through and
// stops the rewinds.
//
// One ref is pushed per call, so one rejected ref does not hold back the others.
//
// A push the remote did not take is returned as a *TagPushError. The caller should read the ref again
// to learn whether it lost to another writer or was refused.
func (g *EnvironmentOperations) MoveTag(ctx context.Context, tag, sha, expectedRaw string, rewind bool) error {
	gitPath := g.ClonePath()
	if gitPath == "" {
		return fmt.Errorf("no repo path found for repo %q", g.gitRepo.Name)
	}
	// Both values end up in a refspec. Only object IDs are let through, whatever a caller was handed.
	if !fullObjectID.MatchString(sha) {
		return fmt.Errorf("refusing to point tag %q at %q: not a full git object ID", tag, sha)
	}
	if expectedRaw != "" && !fullObjectID.MatchString(expectedRaw) {
		return fmt.Errorf("refusing to move tag %q from %q: not a full git object ID", tag, expectedRaw)
	}
	if !rewind && expectedRaw != "" {
		forward := false
		if g.HasCommit(ctx, sha) && g.HasCommit(ctx, expectedRaw) {
			var err error
			forward, err = g.ContainsCommit(ctx, sha, expectedRaw)
			if err != nil {
				return fmt.Errorf("failed to check that moving %q is a fast-forward: %w", tag, err)
			}
		}
		if !forward {
			return &TagRewindError{Tag: tag, From: expectedRaw, To: sha}
		}
	}
	ref, localRef := tagRef(tag), localTagRef(tag)

	start := time.Now()
	stdout, stderr, err := g.runCmd(ctx, gitPath, "push", "--porcelain", "--force-with-lease="+ref+":"+expectedRaw, "origin", sha+":"+ref)
	metrics.RecordGitOperation(g.gitRepo, metrics.GitOperationPush, metrics.GitOperationResultFromError(err), time.Since(start))
	g.forgetLocalRef(localRef)
	g.forgetRemoteRef(ref)
	if err != nil {
		if reason := porcelainRejection(stdout, ref); reason != "" {
			return &TagPushError{Tag: tag, Reason: reason}
		}
		return fmt.Errorf("failed to push tag %q: %w (stderr: %s)", tag, err, strings.TrimSpace(stderr))
	}

	if _, stderr, err := g.runCmd(ctx, gitPath, "update-ref", localRef, sha); err != nil {
		return fmt.Errorf("pushed tag %q but failed to update it locally: %w (stderr: %s)", tag, err, stderr)
	}
	return nil
}

// porcelainRejection returns why git push --porcelain reports ref as rejected, or "" when its output has
// no rejection for ref. A status line is "<flag>\t<from>:<to>\t<summary>", and the flag is "!" for a
// ref the remote did not take. This reads git's own verdict for the ref instead of guessing from stderr,
// where server hooks may print anything.
func porcelainRejection(stdout, ref string) string {
	for line := range strings.SplitSeq(stdout, "\n") {
		fields := strings.SplitN(line, "\t", 3)
		if len(fields) != 3 || fields[0] != "!" {
			continue
		}
		if _, to, found := strings.Cut(fields[1], ":"); found && to == ref {
			return strings.TrimSpace(fields[2])
		}
	}
	return ""
}

// HasCommit reports whether the commit is in the clone. It never contacts the remote.
//
// Read-only.
func (g *EnvironmentOperations) HasCommit(ctx context.Context, sha string) bool {
	gitPath := g.ClonePath()
	if gitPath == "" || !fullObjectID.MatchString(sha) {
		return false
	}
	_, _, err := g.runCmdWithEnv(ctx, gitPath, noLazyFetchEnv, "cat-file", "-e", sha+"^{commit}")
	return err == nil
}

// EnsureCommit makes sure the commit and its history are in the clone, fetching them by SHA when they
// are not. It returns false, with no error, when the remote does not have the commit or will not serve
// it by SHA. Any other failure is an error, so that an outage is never read as "no such commit".
//
// Read-only with respect to the clone's index/worktree/HEAD.
func (g *EnvironmentOperations) EnsureCommit(ctx context.Context, sha string) (bool, error) {
	gitPath := g.ClonePath()
	if gitPath == "" {
		return false, fmt.Errorf("no repo path found for repo %q", g.gitRepo.Name)
	}
	if !fullObjectID.MatchString(sha) {
		return false, nil
	}
	if g.HasCommit(ctx, sha) {
		return true, nil
	}

	start := time.Now()
	_, stderr, err := g.runCmd(ctx, gitPath, "fetch", "--no-tags", commitsOnlyFilter, "origin", sha)
	metrics.RecordGitOperation(g.gitRepo, metrics.GitOperationFetch, metrics.GitOperationResultFromError(err), time.Since(start))
	if err != nil {
		if isMissingObjectFetchError(stderr) {
			log.FromContext(ctx).V(4).Info("Commit is not available from the remote", "sha", sha, "stderr", strings.TrimSpace(stderr))
			return false, nil
		}
		return false, fmt.Errorf("failed to fetch commit %q: %w (stderr: %s)", sha, err, strings.TrimSpace(stderr))
	}
	// The object exists on the remote, but only a commit will do.
	return g.HasCommit(ctx, sha), nil
}

// ContainsCommit reports whether descendant is ancestor or has ancestor in its history. Both commits
// must already be in the clone (see EnsureCommit); a commit that is not there is an error rather than a
// silent download.
//
// Read-only.
func (g *EnvironmentOperations) ContainsCommit(ctx context.Context, descendant, ancestor string) (bool, error) {
	gitPath := g.ClonePath()
	if gitPath == "" {
		return false, fmt.Errorf("no repo path found for repo %q", g.gitRepo.Name)
	}
	if descendant == "" || ancestor == "" {
		return false, nil
	}
	if descendant == ancestor {
		return true, nil
	}
	_, stderr, err := g.runCmdWithEnv(ctx, gitPath, noLazyFetchEnv, "merge-base", "--is-ancestor", ancestor, descendant)
	if err == nil {
		return true, nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
		return false, nil
	}
	return false, fmt.Errorf("failed to check whether %q contains %q: %w (stderr: %s)", descendant, ancestor, err, strings.TrimSpace(stderr))
}

// isMissingObjectFetchError reports whether a fetch by SHA failed because the remote does not have the
// object, or does not serve objects that no ref points at.
func isMissingObjectFetchError(stderr string) bool {
	return strings.Contains(stderr, "not our ref") ||
		strings.Contains(stderr, "couldn't find remote ref") ||
		strings.Contains(stderr, "no such remote ref") ||
		strings.Contains(stderr, "unadvertised object")
}
