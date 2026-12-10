package git

import (
	"context"
	"fmt"

	"github.com/argoproj-labs/gitops-promoter/internal/types/constants"
)

// PrepareRestorePullRequest publishes the restore commit on a source branch.
// It leaves the active branch untouched and reuses an existing matching source branch.
func (g *EnvironmentOperations) PrepareRestorePullRequest(ctx context.Context, activeBranch, activePath, targetSha, sourceBranch string) (string, error) {
	if sourceBranch == activeBranch {
		return "", fmt.Errorf("restore pull request source must differ from the active branch")
	}
	active, err := g.GetBranchSha(ctx, activeBranch, "")
	if err != nil {
		return "", err
	}
	if err := g.ensureInHistory(ctx, targetSha, activeBranch, active); err != nil {
		return "", err
	}
	if err := g.FetchNotes(ctx); err != nil {
		return "", err
	}
	if err := g.LoadHistoryNotes(ctx, targetSha); err != nil {
		return "", err
	}
	if err := g.refuseRestoreTarget(ctx, targetSha); err != nil {
		return "", err
	}

	heads, err := lsRemoteRefs(ctx, g.gap, g.gitRepo, branchRef(sourceBranch))
	if err != nil {
		return "", err
	}
	if heads[branchRef(sourceBranch)] != "" {
		head, err := g.GetBranchSha(ctx, sourceBranch, heads[branchRef(sourceBranch)])
		if err != nil {
			return "", err
		}
		parents, err := g.GetCommitParents(ctx, head)
		if err != nil {
			return "", err
		}
		if len(parents) != 1 {
			return "", fmt.Errorf("restore source branch %q must have one parent", sourceBranch)
		}
		if err := g.ensureInHistory(ctx, parents[0], activeBranch, active); err != nil {
			return "", err
		}
		if err := g.verifyRestoreCommit(ctx, head, parents[0], activePath, targetSha); err != nil {
			return "", err
		}
		return head, nil
	}

	tree, err := g.restoreTree(ctx, active, targetSha, activePath)
	if err != nil {
		return "", err
	}
	activeTree, err := g.revParse(ctx, active+"^{tree}")
	if err != nil {
		return "", err
	}
	if tree == activeTree {
		return "", nil
	}
	message, err := g.restoreCommitMessage(ctx, activeBranch, targetSha)
	if err != nil {
		return "", err
	}
	head, err := g.commitTree(ctx, tree, []string{active}, message)
	if err != nil {
		return "", err
	}
	if err := g.pushCommitWithLease(ctx, head, sourceBranch, ""); err != nil {
		return "", err
	}
	return head, nil
}

// ObserveRestorePullRequest verifies the actual merge commit and its position on the active
// branch. Commit messages can be changed when a pull request is merged.
func (g *EnvironmentOperations) ObserveRestorePullRequest(ctx context.Context, activeBranch, activePath, targetSha, mergeSha string) (RestoreResult, error) {
	active, err := g.GetBranchSha(ctx, activeBranch, "")
	if err != nil {
		return RestoreResult{}, err
	}
	if err := g.ensureInHistory(ctx, mergeSha, activeBranch, active); err != nil {
		return RestoreResult{}, err
	}
	parents, err := g.GetCommitParents(ctx, mergeSha)
	if err != nil {
		return RestoreResult{}, err
	}
	if len(parents) == 0 {
		return RestoreResult{}, fmt.Errorf("restore merge commit %q has no parent", mergeSha)
	}
	if err := g.verifyRestoreCommit(ctx, mergeSha, parents[0], activePath, targetSha); err != nil {
		return RestoreResult{}, err
	}
	activeTree, err := g.revParse(ctx, active+"^{tree}")
	if err != nil {
		return RestoreResult{}, err
	}
	restoredTree, err := g.restoreTree(ctx, active, targetSha, activePath)
	if err != nil {
		return RestoreResult{}, err
	}
	if activeTree != restoredTree {
		return RestoreResult{}, fmt.Errorf("active content changed after restore %q merged", mergeSha)
	}
	metadata, err := g.GetShaMetadataFromFile(ctx, parents[0], activePath)
	if err != nil {
		return RestoreResult{}, err
	}
	return RestoreResult{ActiveSha: mergeSha, BlockedDrySha: metadata.Sha}, nil
}

func (g *EnvironmentOperations) verifyRestoreCommit(ctx context.Context, sha, parent, activePath, target string) error {
	trailers, err := g.GetTrailers(ctx, sha)
	if err != nil {
		return err
	}
	markers := trailers[constants.TrailerRestoredFrom]
	if len(markers) != 1 || markers[0] != target {
		return fmt.Errorf("restore commit %q must retain %s: %s", sha, constants.TrailerRestoredFrom, target)
	}
	actual, err := g.revParse(ctx, sha+"^{tree}")
	if err != nil {
		return err
	}
	expected, err := g.restoreTree(ctx, parent, target, activePath)
	if err != nil {
		return err
	}
	if actual != expected {
		return fmt.Errorf("restore commit %q does not match the requested restore tree", sha)
	}
	return nil
}
