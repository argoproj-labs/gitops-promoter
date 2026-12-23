import { describe, expect, it } from 'vitest';
import {
  environmentsFromBundle,
  proposedIsBlocked,
  restoreBlockTooltip,
  restoreHoldLabel,
} from '@shared/utils/environments';
import type { PromotionStrategy } from '@shared/types/promotion';
import type {
  ChangeTransferPolicy,
  ChangeTransferPolicyHistory,
  RestoreActiveCommit,
} from '@shared/types/view';

const spec = {
  environments: [{ branch: 'environment/dev' }, { branch: 'environment/prod' }],
} as unknown as PromotionStrategy['spec'];

const ctps = [
  {
    metadata: {
      name: 'strategy-environment-prod-abcd',
      labels: { 'promoter.argoproj.io/instance-id': 'team-a' },
    },
    spec: { activeBranch: 'environment/prod' },
    status: {
      active: { dry: { sha: 'prod-active' }, hydrated: { sha: 'prod-hydrated' } },
      proposed: { dry: { sha: 'prod-proposed' }, hydrated: {} },
      pullRequest: { id: '42' },
      restore: { blockedDryShas: ['prod-proposed'], state: 'restored' },
    },
  },
  {
    spec: { activeBranch: 'environment/dev' },
    status: {
      active: { dry: { sha: 'dev-active' }, hydrated: {} },
      proposed: { dry: { sha: 'dev-proposed' }, hydrated: {} },
    },
  },
] as unknown as ChangeTransferPolicy[];

const histories = [
  {
    spec: { activeBranch: 'environment/dev' },
    status: {
      history: [{ pullRequest: { id: '41' } }],
    },
  },
] as unknown as ChangeTransferPolicyHistory[];

const restoreActiveCommits = [
  {
    metadata: { name: 'revert-prod' },
    spec: { promotionStrategyRef: { name: 'my-strategy' }, branch: 'environment/prod' },
    status: { activeSha: 'prod-hydrated' },
  },
  {
    metadata: { name: 'revert-going-away', deletionTimestamp: '2026-09-25T00:00:00Z' },
    spec: { promotionStrategyRef: { name: 'my-strategy' }, branch: 'environment/prod' },
  },
] as unknown as RestoreActiveCommit[];

describe('environmentsFromBundle', () => {
  it('orders environments by the strategy spec and keys CTP status by activeBranch', () => {
    const envs = environmentsFromBundle(spec, ctps, histories, restoreActiveCommits);

    expect(envs.map((e) => e.branch)).toEqual(['environment/dev', 'environment/prod']);
    expect(envs[0].active.dry?.sha).toBe('dev-active');
    expect(envs[1].active.dry?.sha).toBe('prod-active');
    expect(envs[1].pullRequest?.id).toBe('42');
    expect(envs[1].restoreActiveCommit).toEqual({ name: 'revert-prod' });
    expect(envs[1].restore).toEqual({ blockedDryShas: ['prod-proposed'], state: 'restored' });
    expect(envs[0].restore).toBeUndefined();
    expect(envs[0].restoreActiveCommit).toBeUndefined();
    expect(proposedIsBlocked(envs[1])).toBe(true);
    expect(envs[1].changeTransferPolicyName).toBe('strategy-environment-prod-abcd');
    expect(envs[0].changeTransferPolicyName).toBeUndefined();
    expect(envs[1].instanceId).toBe('team-a');
    expect(envs[0].instanceId).toBeUndefined();
  });

  it('projects history from the ChangeTransferPolicyHistory resources', () => {
    const envs = environmentsFromBundle(spec, ctps, histories);

    expect(envs[0].history).toHaveLength(1);
    expect(envs[0].history?.[0].pullRequest?.id).toBe('41');
    expect(envs[1].history).toBeUndefined();
  });

  it('names the RestoreActiveCommit whose restore is still the active tip', () => {
    const envs = environmentsFromBundle(spec, ctps, histories, [
      {
        metadata: { name: 'revert-a' },
        spec: { branch: 'environment/prod' },
        status: { activeSha: 'r1' },
      },
      {
        metadata: { name: 'revert-b' },
        spec: { branch: 'environment/prod' },
        status: { activeSha: 'prod-hydrated' },
      },
    ] as unknown as RestoreActiveCommit[]);

    expect(envs[1].restoreActiveCommit).toEqual({ name: 'revert-b' });
  });

  it('keeps naming a RestoreActiveCommit while its restore is still pending', () => {
    const envs = environmentsFromBundle(spec, ctps, histories, [
      {
        metadata: { name: 'revert-pending' },
        spec: { branch: 'environment/prod' },
        status: {},
      },
    ] as unknown as RestoreActiveCommit[]);

    expect(envs[1].restoreActiveCommit).toEqual({ name: 'revert-pending' });
  });

  it('keeps a RestoreActiveCommit that is being deleted, since it holds until released', () => {
    const envs = environmentsFromBundle(spec, ctps, histories, [
      {
        metadata: { name: 'revert-going-away', deletionTimestamp: '2026-09-25T00:00:00Z' },
        spec: { branch: 'environment/prod' },
        status: { activeSha: 'prod-hydrated' },
      },
    ] as unknown as RestoreActiveCommit[]);

    expect(envs[1].restoreActiveCommit).toEqual({ name: 'revert-going-away' });
  });

  it('renders empty branch states when an environment has no CTP yet', () => {
    const envs = environmentsFromBundle(spec, [], []);

    expect(envs).toHaveLength(2);
    expect(envs[0].active).toEqual({ dry: {}, hydrated: {} });
    expect(envs[0].history).toBeUndefined();
  });
});

describe('proposedIsBlocked', () => {
  const env = (proposed: string, restore?: object) =>
    ({
      active: { dry: { sha: 'abc' }, hydrated: { sha: 'restore-h' } },
      proposed: { dry: { sha: proposed }, hydrated: {} },
      restore,
    }) as never;

  it('is true for a dry SHA in status.restore.blockedDryShas while the rollback is held', () => {
    expect(proposedIsBlocked(env('def', { blockedDryShas: ['def'], state: 'restored' }))).toBe(
      true,
    );
  });

  it('stays true after the rollback is released and its RestoreActiveCommit is gone', () => {
    expect(proposedIsBlocked(env('def', { blockedDryShas: ['def'], state: 'released' }))).toBe(
      true,
    );
  });

  it('covers every version rolled back over when the environment was rolled back twice', () => {
    const restore = { blockedDryShas: ['b', 'c'], state: 'restored' };
    expect(proposedIsBlocked(env('b', restore))).toBe(true);
    expect(proposedIsBlocked(env('c', restore))).toBe(true);
  });

  it('is false for a newer proposed dry SHA', () => {
    expect(proposedIsBlocked(env('ghi', { blockedDryShas: ['def'], state: 'restored' }))).toBe(
      false,
    );
  });

  it('is false when the active tip is not a rollback', () => {
    expect(proposedIsBlocked(env('def'))).toBe(false);
  });

  it('is false while a restore is pending and nothing has been moved off yet', () => {
    expect(proposedIsBlocked(env('def', { state: 'restoring' }))).toBe(false);
  });
});

describe('restoreHoldLabel', () => {
  it('names a RestoreActiveCommit that is still restoring', () => {
    expect(
      restoreHoldLabel({
        restoreActiveCommit: { name: 'restore-prod' },
        restore: { state: 'restoring' },
      }),
    ).toBe('RestoreActiveCommit restore-prod');
  });

  it('names the unreleased rollback in force once the RestoreActiveCommit is gone', () => {
    expect(
      restoreHoldLabel({ restore: { state: 'restored', restoreSha: 'abcdef0123456789' } }),
    ).toBe('Rollback abcdef0');
  });

  it('is undefined when the rollback is released or nothing holds', () => {
    expect(
      restoreHoldLabel({ restore: { state: 'released', restoreSha: 'abcdef0' } }),
    ).toBeUndefined();
    expect(restoreHoldLabel({})).toBeUndefined();
  });
});

describe('restoreBlockTooltip', () => {
  it('says the release comes after the restore, since a pending RestoreActiveCommit has no Release command yet', () => {
    const pending = restoreBlockTooltip('RestoreActiveCommit restore-prod', false);
    expect(pending).toContain('RestoreActiveCommit restore-prod is holding this environment');
    expect(pending).toContain('Once the restore has finished, release the rollback');

    // The same copy reads correctly for a recorded rollback.
    expect(restoreBlockTooltip('Rollback abcdef0', false)).toContain(
      'Once the restore has finished, release the rollback with a ReleaseRestoredCommit',
    );
  });

  it('does not offer a release for a commit the rollback moved off the active branch', () => {
    const blocked = restoreBlockTooltip('Rollback abcdef0', true);
    expect(blocked).toContain('moved this commit off the active branch');
    expect(blocked).not.toContain('Once the restore has finished');
  });
});
