import type {
  Environment,
  EnvironmentRestoreActiveCommit,
  PromotionStrategy,
} from '../types/promotion';
import type {
  ChangeTransferPolicy,
  ChangeTransferPolicyHistory,
  RestoreActiveCommit,
} from '../types/view';

/** Label a GitOps Promoter install stamps on the resources it owns (api/v1alpha1 InstanceIDLabel). */
export const INSTANCE_ID_LABEL = 'promoter.argoproj.io/instance-id';

/**
 * Reconstruct the per-environment status the UI renders. The bundle does not carry the
 * PromotionStrategy status (it was a duplicate aggregation); instead the environment list is
 * built from the embedded ChangeTransferPolicies, one per environment keyed by
 * spec.activeBranch, in the order declared by the PromotionStrategy spec. Promotion history is
 * sourced from the per-environment ChangeTransferPolicyHistory resources, keyed the same way.
 * RestoreActiveCommits are matched to an environment by spec.branch. The bundle is already one
 * PromotionStrategy, so the branch is unique within it. Which dry SHAs are blocked comes from the
 * ChangeTransferPolicy's status.restore, not from the RestoreActiveCommits.
 */
export function environmentsFromBundle(
  spec: PromotionStrategy['spec'],
  ctps: ChangeTransferPolicy[],
  histories: ChangeTransferPolicyHistory[],
  restoreActiveCommits: RestoreActiveCommit[] = [],
): Environment[] {
  const byBranch = new Map<string, ChangeTransferPolicy>();
  for (const ctp of ctps) {
    const branch = ctp.spec?.activeBranch;
    if (branch) byBranch.set(branch, ctp);
  }

  const historiesByBranch = new Map<string, ChangeTransferPolicyHistory>();
  for (const ctph of histories) {
    const branch = ctph.spec.activeBranch;
    if (branch) historiesByBranch.set(branch, ctph);
  }

  const restoresByBranch = new Map<string, RestoreActiveCommit[]>();
  for (const rc of restoreActiveCommits) {
    const branch = rc.spec?.branch;
    const name = rc.metadata?.name;
    // A RestoreActiveCommit being deleted still holds the environment until the ChangeTransferPolicy
    // has recorded its restore and released it, so it is kept.
    if (!branch || !name) continue;
    const existing = restoresByBranch.get(branch);
    if (existing) existing.push(rc);
    else restoresByBranch.set(branch, [rc]);
  }

  return spec.environments.map((env) => {
    const ctp = byBranch.get(env.branch);
    const status = ctp?.status ?? {};
    const ctpName = ctp?.metadata?.name;
    const active = status.active ?? { dry: {}, hydrated: {} };
    return {
      branch: env.branch,
      changeTransferPolicyName: ctpName,
      instanceId: ctp?.metadata?.labels?.[INSTANCE_ID_LABEL],
      active,
      proposed: status.proposed ?? { dry: {}, hydrated: {} },
      pullRequest: status.pullRequest,
      restore: status.restore,
      restoreActiveCommit: restoreForEnvironment(
        restoresByBranch.get(env.branch),
        active.hydrated?.sha,
      ),
      history: historiesByBranch.get(env.branch)?.status?.history,
      lastHealthyDryShas: [],
    };
  });
}

/**
 * The RestoreActiveCommit the UI attributes this environment's block to: the one whose restore
 * commit is the live active tip, or else the first live object, so the block stays visible while
 * a restore is still pending.
 */
function restoreForEnvironment(
  rcs: RestoreActiveCommit[] | undefined,
  activeHydratedSha: string | undefined,
): EnvironmentRestoreActiveCommit | undefined {
  if (!rcs?.length) return undefined;

  const current = rcs.find(
    (rc) => rc.status?.activeSha !== undefined && rc.status.activeSha === activeHydratedSha,
  );
  const chosen = current ?? rcs[0];
  const name = chosen.metadata?.name;
  if (!name) return undefined;

  return { name };
}

/**
 * What holds this environment, for the UI to name: a RestoreActiveCommit that is still restoring
 * it, or else the rollback in force (status.restore) until it is released with a
 * ReleaseRestoredCommit. Undefined when nothing holds auto-merge.
 */
export function restoreHoldLabel(
  env: Pick<Environment, 'restoreActiveCommit' | 'restore'>,
): string | undefined {
  if (env.restoreActiveCommit) return `RestoreActiveCommit ${env.restoreActiveCommit.name}`;
  if (env.restore && env.restore.state !== 'released') {
    const sha = env.restore.restoreSha;
    return sha ? `Rollback ${sha.slice(0, 7)}` : 'A rollback';
  }
  return undefined;
}

/**
 * Hover copy for a proposed commit while a restore holds its environment. `hold` is
 * restoreHoldLabel. `blocked` is true when the proposed commit is a dry SHA the rollback moved off
 * the active branch.
 *
 * `hold` can be a RestoreActiveCommit that is still restoring, when there is no Release command to
 * show yet, so the held copy says the release comes after the restore has finished.
 */
export function restoreBlockTooltip(hold: string, blocked: boolean): string {
  return blocked
    ? `${hold} moved this commit off the active branch, so it will not be promoted while that rollback is in force, even after it is released. Push a newer commit, or restore this version to put it back.`
    : `${hold} is holding this environment, so this pull request will not auto-merge. Once the restore has finished, release the rollback with a ReleaseRestoredCommit (see the live commit's details) to resume promotion.`;
}

/**
 * Whether the environment's current proposed commit is one a rollback moved off the active branch.
 * The controller does not open a pull request for it while that rollback is the active tip, whether
 * or not the rollback has been released, and whether or not its RestoreActiveCommit still exists.
 */
export function proposedIsBlocked(env: Environment): boolean {
  const proposed = env.proposed.dry?.sha;
  return !!proposed && !!env.restore?.blockedDryShas?.includes(proposed);
}
