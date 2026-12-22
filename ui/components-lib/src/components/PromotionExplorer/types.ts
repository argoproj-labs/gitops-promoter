import type {
  Commit,
  CommitStatus,
  EnrichedBranchCommitStatus,
  Environment,
  PullRequest,
  ReferenceCommit,
} from '@shared/types/promotion';

export type HealthKey = 'success' | 'failure' | 'pending' | 'unknown';

export type CellKind =
  | 'live'
  | 'in-flight'
  | 'was-here'
  | 'restored'
  | 'failed'
  | 'no-op'
  | 'no-changes'
  | 'unknown-history';

export interface CellState {
  kind: CellKind;
  /** Dry commit (config source-of-truth) this cell represents. */
  commit?: Commit;
  /** Rendered-manifests commit (deploy repo, distinct sha) produced from `commit`. */
  hydrated?: Commit;
  /** Upstream code commits registered on the dry commit (`dry.references[].commit`). */
  references?: ReferenceCommit[];
  commitStatuses: EnrichedBranchCommitStatus[];
  health: HealthKey;
  pullRequest?: PullRequest;
  isProposed?: boolean;
  /** True for the cell describing the environment's current active commit. */
  isLive?: boolean;
  /**
   * What holds this environment (restoreHoldLabel): a RestoreActiveCommit still restoring it, or the
   * unreleased rollback in force. The proposed pill gets a stop sign and the cell shows only an open pull request.
   */
  restoreActiveCommit?: string;
  /** True when this proposed commit is the dry SHA a restore moved off the active branch. */
  blockedByRestoreActiveCommit?: boolean;
  /** Hydrated sha this cell's commit was restored to, when it came from a manual restore. */
  restoredFrom?: string;
  /** When promotion resumed after this restore (Promoter-restore-unblocked-at), as an RFC 3339 string. */
  restoreUnblockedAt?: string;
  noopNote?: string;
  supersededById?: string;
  at?: string;
  liveDurationMs?: number;
  replacedAt?: string;
}

export interface EnvColumn {
  branch: string;
  /** ChangeTransferPolicy that owns this environment, when the bundle includes one. */
  changeTransferPolicyName?: string;
  /** Instance-id label of that ChangeTransferPolicy; unset for the default install. */
  instanceId?: string;
  /** The ChangeTransferPolicy's status.restore, for the release command. */
  restore?: Environment['restore'];
  /**
   * True while a RestoreActiveCommit for this environment exists. It can be ahead of `restore`, which
   * the ChangeTransferPolicy updates on its next successful reconcile.
   */
  restorePending?: boolean;
  autoMerge: boolean;
  color: string;
  liveCommit?: Commit;
  liveStatuses: CommitStatus[];
  liveHealth: HealthKey;
  proposedCommit?: Commit;
  proposedStatuses: CommitStatus[];
  proposedHealth: HealthKey;
  proposedPR?: PullRequest;
}

/**
 * Env identity palette. Order matters: assigned positionally to envs as they
 * appear in the spec.
 */
// Every hue meets WCAG AA (>=4.5:1 on white) because
// these colors are applied to text (branch labels, SHA pills), not just
// accents. #d97706 (3.2:1) was darkened to #9a5a0f (5.5:1 on white).
export const LANE_COLORS = ['#1f4f5e', '#6f42c1', '#9a5a0f', '#0f766e', '#b91c1c', '#4338ca'];

export interface RowReference {
  shaShort: string;
  url?: string;
  repoName?: string;
  subject?: string;
  author?: string;
  body?: string;
  date?: string;
}

export interface CommitRow {
  id: string;
  dryShaFull: string;
  dryShaShort: string;
  subject: string;
  author: string;
  body?: string;
  prId?: string;
  prUrl?: string;
  references: RowReference[];
  /**
   * Set on rows built from a restore entry. Those rows share a dry sha with the
   * original promotion and are keyed `{dry sha}-restore` to keep the two distinct.
   * The value is one environment's restored-from sha; each cell carries its own.
   */
  restoredFrom?: string;
  repoUrl: string;
  freshestAt: number;
  earliestAt: number;
  cells: Record<string, CellState>;
  hasLive: boolean;
  hasInFlight: boolean;
  hasFailed: boolean;
  hasNoop: boolean;
}

export type FilterId = 'all' | 'live' | 'in-flight' | 'failed' | 'no-op';
export type SortId = 'newest' | 'oldest';
