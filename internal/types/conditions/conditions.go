package conditions

// PromotionStrategyConditionType defines conditions of a deployment.
type (
	// CommonType is a type of condition.
	CommonType string

	// CommonReason is a reason for a condition.
	CommonReason string
)

// PromotionStrategyConditionType values
const (
	// Ready is the condition type for a resource that is ready.
	Ready CommonType = "Ready"
	// PromotionHeld is the ChangeTransferPolicy condition type for an environment whose auto-merge a
	// restore holds. It is present, with status True, only while the hold applies.
	PromotionHeld CommonType = "PromotionHeld"
)

// Reasons that apply to all CRDs.
const (
	// ReconciliationError is the condition type for an error during reconciliation.
	ReconciliationError CommonReason = "ReconciliationError"
	// ReconciliationSuccess is the condition type for a successful reconciliation.
	ReconciliationSuccess CommonReason = "ReconciliationSuccess"
)

// Reasons that apply to ArgoCDCommitStatus.
const (
	// CommitStatusesNotReady is the condition type for commit statuses not being ready.
	CommitStatusesNotReady CommonReason = "CommitStatusesNotReady"
)

// Reasons that apply to ChangeTransferPolicy.
const (
	// PullRequestNotReady is the condition type for a pull request not being ready.
	PullRequestNotReady CommonReason = "PullRequestNotReady"
	// RestorePending is the PromotionHeld reason while a RestoreActiveCommit has not restored the
	// active branch yet.
	RestorePending CommonReason = "RestorePending"
	// RestoreNotReleased is the PromotionHeld reason while the active tip is a restore commit whose
	// promotion-history note lacks Promoter-restore-unblocked-at.
	RestoreNotReleased CommonReason = "RestoreNotReleased"
)

// Reasons that apply to PromotionStrategy.
const (
	// ChangeTransferPolicyNotReady is the condition type for a change transfer policy not being ready.
	ChangeTransferPolicyNotReady CommonReason = "ChangeTransferPolicyNotReady"
)

// Reasons that apply to DependentsSuccessfulCommitStatus.
const (
	// DependentsSuccessfulCommitStatusNotReady is the reason when owned CommitStatuses are not Ready.
	DependentsSuccessfulCommitStatusNotReady CommonReason = "DependentsSuccessfulCommitStatusNotReady"
)
