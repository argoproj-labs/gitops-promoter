package constants

// Keep sorted alphabetically
const (
	// TrailerCommitStatusActivePrefix is the prefix for trailers indicating active commit statuses.
	TrailerCommitStatusActivePrefix = "Commit-status-active-"
	// TrailerCommitStatusProposedPrefix is the prefix for trailers indicating proposed commit statuses.
	TrailerCommitStatusProposedPrefix = "Commit-status-proposed-"
	// TrailerMergeCommitSnapshotMismatch marks a promotion-history note whose snapshot trailers disagreed with
	// hydrator metadata on the SCM-reported merge commit (e.g. external merge after the proposed branch advanced).
	// Proposed dry/hydrated SHAs in the note are corrected from the merge commit; other snapshot-derived trailers
	// (especially commit statuses) may still reflect the earlier proposed revision.
	TrailerMergeCommitSnapshotMismatch = "Promoter-merge-commit-snapshot-mismatch"
	// TrailerPullRequestCreationTime is the trailer key used to store the creation time of the pull request.
	TrailerPullRequestCreationTime = "Pull-request-creation-time"
	// TrailerPullRequestMergeTime is the trailer key used to store the merge time of the pull request.
	TrailerPullRequestMergeTime = "Pull-request-merge-time"
	// TrailerPullRequestID is the trailer key used to store the pull request ID.
	TrailerPullRequestID = "Pull-request-id"
	// TrailerPullRequestSourceBranch is the trailer key used to store the source branch of the pull request.
	TrailerPullRequestSourceBranch = "Pull-request-source-branch"
	// TrailerPullRequestTargetBranch is the trailer key used to store the target branch of the pull request.
	TrailerPullRequestTargetBranch = "Pull-request-target-branch"
	// TrailerPullRequestUrl is the trailer key used to store the URL of the pull request.
	TrailerPullRequestUrl = "Pull-request-url"
	// TrailerRestoredFrom marks a promotion-history note written by a manual restore rather than by a merged
	// pull request. Its value is the hydrated SHA the active branch was restored to. The restore copies the
	// note from that SHA, so without this marker the entry is indistinguishable from the original promotion.
	TrailerRestoredFrom = "Promoter-restored-from"
	// TrailerRestoreUnblockedAt marks a rollback commit as released, so auto-merge may resume. Its value
	// is an RFC 3339 timestamp. A ReleaseRestoredCommit writes it, or a person pushes it by hand. Written
	// only to the promotion-history note (commit messages are immutable). Its absence on the rollback in
	// force blocks auto-merge. The dry SHAs the rollback moved off of stay blocked while it is in force,
	// with or without this trailer.
	TrailerRestoreUnblockedAt = "Promoter-restore-unblocked-at"
	// TrailerShaDryActive is the trailer key used to store the SHA of the active dry commit.
	TrailerShaDryActive = "Sha-dry-active"
	// TrailerShaDryProposed is the trailer key used to store the SHA of the proposed dry commit.
	TrailerShaDryProposed = "Sha-dry-proposed"
	// TrailerShaHydratedActive is the trailer key used to store the SHA of the active hydrated commit.
	TrailerShaHydratedActive = "Sha-hydrated-active"
	// TrailerShaHydratedProposed is the trailer key used to store the SHA of the proposed hydrated commit.
	TrailerShaHydratedProposed = "Sha-hydrated-proposed"
)
