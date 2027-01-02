import type { PromotionStrategy as PromotionStrategyResource } from './view';
import type { components } from './generated/view.gen';

/**
 * RFC 3339 timestamp from the API (Kubernetes `metav1.Time` JSON, or git `%aI` on reference commits).
 * @see https://datatracker.ietf.org/doc/html/rfc3339
 *
 * Must stay parseable by `new Date()` through enrichment and into `TimeAgo` / `formatDate`.
 * Do not pass through `formatDate` in `PSData` — format only at render time.
 */
export type Rfc3339DateTime = string;

/** Pre-computed relative time for display (e.g. `"3 hours ago"`). Not a parseable timestamp. */
export type RelativeTimeAgo = string;

/** Full PromotionStrategy CRD object (generated from view OpenAPI). */
export type PromotionStrategy = PromotionStrategyResource;

/**
 * Per-environment status assembled for PSData (from CTP status + spec branch).
 * `history` is not part of the EnvironmentStatus CRD schema; it is re-projected onto the
 * environment from the per-environment ChangeTransferPolicyHistory resource in the bundle.
 */
export type Environment = components['schemas']['EnvironmentStatus'] & {
  history?: History[];
  /** metadata.name of the ChangeTransferPolicy for this environment, when the bundle has one. */
  changeTransferPolicyName?: string;
  /**
   * The ChangeTransferPolicy's promoter.argoproj.io/instance-id label. Resources created for this
   * environment need the same label, or a non-default install's controller never sees them.
   */
  instanceId?: string;
  /**
   * RestoreActiveCommit still restoring this environment, from the bundle. It is short-lived: once the
   * restore is recorded it deletes itself, and `restore` carries the hold.
   */
  restoreActiveCommit?: EnvironmentRestoreActiveCommit;
  /**
   * The ChangeTransferPolicy's `status.restore`: set while the active tip rolls the environment
   * back, or while a RestoreActiveCommit restore is pending. It is what the controller enforces, so
   * the UI reads which dry SHAs are blocked from here rather than working it out from history.
   */
  restore?: components['schemas']['ChangeTransferPolicyRestoreStatus'];
};

/** The parts of a RestoreActiveCommit the UI needs to explain why a promotion is held. */
export interface EnvironmentRestoreActiveCommit {
  name: string;
}

export type History = components['schemas']['History'];

/**
 * Commit metadata on a branch (`active.dry`, `proposed.dry`, etc.).
 * `commitTime` — when the commit was made (dry/hydrated). RFC 3339 from CRD `commitTime` (`metav1.Time`).
 */
export type Commit = components['schemas']['CommitShaState'];

/**
 * Reference commit embedded in `Commit.references`.
 * `date` — reference commit timestamp. RFC 3339 from CRD (`git show -s --format=%aI`).
 */
export type ReferenceCommit = NonNullable<
  NonNullable<NonNullable<Commit['references']>[number]>['commit']
> & {
  /** Set by enrichment (`PSData`); not present on the CRD. */
  url?: string;
};

/** Observed commit status on a branch (not the `CommitStatus` CRD resource). */
export type BranchCommitStatus = components['schemas']['ChangeRequestPolicyCommitStatusPhase'];

/** @deprecated Use {@link BranchCommitStatus}. */
export type CommitStatus = BranchCommitStatus;

/**
 * Pull request state embedded in environment status (not the `PullRequest` CRD).
 * `prMergeTime` — when the promotion PR was merged. RFC 3339 from CRD (`metav1.Time`).
 */
export type EnvironmentPullRequest = components['schemas']['PullRequestCommonStatus'];

/** @deprecated Use {@link EnvironmentPullRequest}. */
export type PullRequest = EnvironmentPullRequest;

export type CommitStatusManagerKind =
  | 'TimedCommitStatus'
  | 'GitCommitStatus'
  | 'ScheduledCommitStatus'
  | 'ArgoCDCommitStatus'
  | 'WebRequestCommitStatus'
  | 'DependentsSuccessfulCommitStatus';

export type CommitStatusManager =
  | components['schemas']['TimedCommitStatus']
  | components['schemas']['GitCommitStatus']
  | components['schemas']['ScheduledCommitStatus']
  | components['schemas']['ArgoCDCommitStatus']
  | components['schemas']['WebRequestCommitStatus']
  | components['schemas']['DependentsSuccessfulCommitStatus'];

/** {@link BranchCommitStatus} stamped with the manager join computed by `mergeCommitStatusManagers`. */
export interface EnrichedBranchCommitStatus extends BranchCommitStatus {
  kind?: CommitStatusManagerKind;
  manager?: CommitStatusManager;
}

export interface Check {
  name: string;
  status: string;
  description?: string;
  url?: string;
  branch: string;
  kind?: CommitStatusManagerKind;
  manager?: CommitStatusManager;
}

export interface HealthSummaryResult {
  successCount: number;
  totalCount: number;
  shouldDisplay: boolean;
}

export interface PrTooltip {
  status: 'merged' | 'opened' | 'closed';
  label: string;
  time: Rfc3339DateTime | null;
}

export interface EnrichedEnvDetails {
  // Environment info
  branch: string;
  promotionStatus: string;

  // Active commits
  activeSha: string;
  activeCommitAuthor: string;
  activeCommitSubject: string;
  activeCommitMessage: string;
  /** RFC 3339 for `TimeAgo`; empty string when absent. */
  activeCommitDate: Rfc3339DateTime | '';
  activeCommitUrl: string;
  activeChecks: Check[];
  activeChecksSummary: HealthSummaryResult;
  activeStatus: 'success' | 'failure' | 'pending' | 'unknown';
  activePrUrl: string | null;
  activePrNumber: number | null;
  activePrCreationTime: Rfc3339DateTime | null;
  activePrMergeTime: Rfc3339DateTime | null;
  activePrState: string | null;
  activePrTooltip: PrTooltip | null;

  activeReferenceCommit: ReferenceCommit | null;
  activeReferenceCommitUrl: string | null;

  // Proposed commits
  proposedSha: string;
  prNumber: number | null;
  prUrl: string | null;
  prTooltip: PrTooltip | null;
  proposedDryCommitAuthor: string;
  proposedDryCommitSubject: string;
  proposedDryCommitBody: string;
  /** RFC 3339 for `TimeAgo`; empty string when absent. */
  proposedDryCommitDate: Rfc3339DateTime | '';
  proposedDryCommitUrl: string;
  proposedChecks: Check[];
  proposedChecksSummary: HealthSummaryResult;
  proposedStatus: 'success' | 'failure' | 'pending' | 'unknown';
  /** What holds the environment (restoreHoldLabel); unset in history views. */
  restoreActiveCommit?: string;
  /** True when the proposed commit is the one that RestoreActiveCommit blocked. */
  proposedIsBlocked?: boolean;

  proposedReferenceCommit: ReferenceCommit | null;
  proposedReferenceCommitUrl: string | null;

  /** Relative display string; do not pass to `TimeAgo`. */
  historyMergeTimeAgo: RelativeTimeAgo | null;
}

export type PromotionPhase = 'promoted' | 'failure' | 'pending' | 'unknown';
