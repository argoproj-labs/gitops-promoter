import type { CellState } from './types';
import { INSTANCE_ID_LABEL } from '@shared/utils/environments';

/**
 * Whether the detail drawer should offer a command that restores this version.
 * Only past active versions (was-here / historical failed) with a hydrated SHA.
 * A cell that carries Promoter-restored-from (`restoredFrom`) is itself a restore,
 * and the controller refuses to restore to it. The live and proposed cells can also
 * be `failed`, but restoring either is not a rollback: the live one is already on
 * the branch, and the proposed one was never promoted, so restoring it would skip
 * its gates.
 */
export function canShowRestoreCommand(
  cell: Pick<CellState, 'kind' | 'hydrated' | 'isLive' | 'isProposed' | 'restoredFrom'>,
): boolean {
  if (!cell.hydrated?.sha || cell.isLive || cell.isProposed || cell.restoredFrom) return false;
  return cell.kind === 'was-here' || cell.kind === 'failed';
}

/**
 * Whether the detail drawer should offer a command that releases the rollback holding this
 * environment. Only on the live cell, and only while the environment's status.restore is restored.
 * While a RestoreActiveCommit is still restoring, there is nothing to release yet. restorePending covers
 * the time before status.restore says so, when a release could land on the new restore instead.
 */
export function canShowReleaseCommand(
  cell: Pick<CellState, 'isLive'>,
  env: { restore?: { state?: string }; restorePending?: boolean } | undefined,
): boolean {
  return !!cell.isLive && env?.restore?.state === 'restored' && !env.restorePending;
}

/** DNS-1123 label: lowercase, hyphens for everything else, no leading or trailing hyphen. */
function dns1123(value: string): string {
  const cleaned = value
    .toLowerCase()
    .replace(/[^a-z0-9]+/g, '-')
    .replace(/^-+|-+$/g, '');
  return cleaned || 'x';
}

/**
 * RestoreActiveCommit metadata.name. Includes the environment branch and a short sha so two
 * environments restoring the same commit, or one environment restored to two commits,
 * do not collide. Stays inside the 253-character DNS-1123 subdomain limit.
 */
export function restoreActiveCommitResourceName(branch: string, sha: string): string {
  return resourceName('restore-', branch, sha);
}

/**
 * ReleaseRestoredCommit metadata.name: `release-<branch>-<short restore sha>`, built like
 * restoreActiveCommitResourceName.
 */
export function releaseRestoredCommitResourceName(branch: string, restoreSha: string): string {
  return resourceName('release-', branch, restoreSha);
}

function resourceName(prefix: string, branch: string, sha: string): string {
  const suffix = `-${sha.slice(0, 7)}`;
  const budget = 253 - prefix.length - suffix.length;
  let stem = dns1123(branch);
  if (stem.length > budget) {
    stem = stem.slice(0, budget).replace(/-+$/g, '') || 'x';
  }
  return `${prefix}${stem}${suffix}`;
}

export interface RestoreActiveCommitApplyInput {
  namespace: string;
  promotionStrategyName: string;
  /**
   * The environment's ChangeTransferPolicy instance-id label. A non-default install only watches
   * resources carrying its instance id, so the RestoreActiveCommit must carry the same one.
   */
  instanceId?: string;
  branch: string;
  sha: string;
}

/**
 * `kubectl apply` of a RestoreActiveCommit for this environment and hydrated commit.
 *
 * Wrapped in `sh -c` so the heredoc is accepted when pasted into bash, zsh, or fish.
 * Creating the resource restores the active branch, after which it deletes itself. The
 * environment stays held (no auto-merge) until a ReleaseRestoredCommit releases it, and the
 * dry SHAs the restore moved off of are not proposed again while it is in force.
 */
export function buildRestoreActiveCommitApplyCommand(input: RestoreActiveCommitApplyInput): string {
  const name = restoreActiveCommitResourceName(input.branch, input.sha);
  return applyCommand([
    'apiVersion: promoter.argoproj.io/v1alpha1',
    'kind: RestoreActiveCommit',
    ...metadata(name, input),
    'spec:',
    '  promotionStrategyRef:',
    `    name: ${yamlString(input.promotionStrategyName)}`,
    `  branch: ${yamlString(input.branch)}`,
    `  sha: ${yamlString(input.sha)}`,
  ]);
}

export interface ReleaseRestoredCommitApplyInput {
  namespace: string;
  promotionStrategyName: string;
  /** The environment's ChangeTransferPolicy instance-id label (see RestoreActiveCommitApplyInput). */
  instanceId?: string;
  branch: string;
  /** The rollback in force (status.restore.restoreSha); only used to name the resource. */
  restoreSha: string;
}

/**
 * `kubectl apply` of a ReleaseRestoredCommit for this environment. The controller releases the
 * rollback in force on the environment (whatever it is when it runs), then deletes the resource.
 * Auto-merge resumes; the dry SHAs the rollback moved off of stay blocked while it is in force.
 */
export function buildReleaseRestoredCommitApplyCommand(
  input: ReleaseRestoredCommitApplyInput,
): string {
  const name = releaseRestoredCommitResourceName(input.branch, input.restoreSha);
  return applyCommand([
    'apiVersion: promoter.argoproj.io/v1alpha1',
    'kind: ReleaseRestoredCommit',
    ...metadata(name, input),
    'spec:',
    '  promotionStrategyRef:',
    `    name: ${yamlString(input.promotionStrategyName)}`,
    `  branch: ${yamlString(input.branch)}`,
  ]);
}

function metadata(name: string, input: { namespace: string; instanceId?: string }): string[] {
  return [
    'metadata:',
    `  name: ${name}`,
    `  namespace: ${yamlString(input.namespace)}`,
    ...(input.instanceId
      ? ['  labels:', `    ${INSTANCE_ID_LABEL}: ${yamlString(input.instanceId)}`]
      : []),
  ];
}

/**
 * A YAML double-quoted scalar, so a value is read as that exact string whatever it contains
 * (`#`, `: `, a leading `*`, or text that looks like a number or a boolean). JSON strings are
 * valid YAML ones. A single quote or backslash is written as a `\u` escape so the command body
 * never holds either (see applyCommand). So are the characters JSON leaves literal that YAML does
 * not: C1 controls (U+0085 NEL is a YAML 1.1 line break, folded to a space inside quotes; the rest
 * are not printable), U+2028 and U+2029 (also line breaks), U+FEFF, and the noncharacters U+FFFE and
 * U+FFFF, which YAML does not allow at all. Git allows all of them in a branch name.
 */
function yamlString(value: string): string {
  return JSON.stringify(value).replace(
    /\\\\|'|[\u0080-\u009f\u2028\u2029\ufeff\ufffe\uffff]/g,
    (m) => (m === '\\\\' ? '\\u005c' : `\\u${m.charCodeAt(0).toString(16).padStart(4, '0')}`),
  );
}

/**
 * Wrapped in `sh -c` so the heredoc is accepted when pasted into bash, zsh, or fish.
 *
 * The manifest holds values read from the cluster (branch, names), so the shell must not
 * interpret any of it: the heredoc delimiter is quoted (`\EOF`), which stops `$`, backtick and
 * backslash expansion in the body. The body must contain no single quote, which would end the
 * `sh -c` argument, and no `\\`, which fish collapses inside single quotes. The delimiter is
 * not written `'\''EOF'\''`: fish's paste handling misreads that as the end of the quoted
 * argument and strips the indentation from every pasted line after it.
 */
function applyCommand(lines: string[]): string {
  return `sh -c 'kubectl apply -f - <<\\EOF\n${lines.join('\n')}\nEOF'`;
}
