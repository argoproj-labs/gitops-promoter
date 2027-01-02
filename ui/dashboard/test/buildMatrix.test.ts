import { describe, it, expect } from 'vitest';
import { buildMatrix } from '@lib/components/PromotionExplorer/buildMatrix';
import { canShowRestoreCommand } from '@lib/components/PromotionExplorer/restoreCommand';
import type { Environment, PromotionStrategy } from '@shared/types/promotion';

const BRANCH = 'environments/development';

// Dry (config) SHAs. A restore re-deploys OLD_DRY, so the restore entry and the original
// promotion entry both report it — which is exactly the collision the row keying handles.
const OLD_DRY = '7523c5bdfeef00000000000000000000000000aa';
const NEW_DRY = 'dcf3fcf38d9900000000000000000000000000bb';

// Hydrated (environment-branch) SHAs.
const OLD_HYDRATED = '15cbb66df82600000000000000000000000000cc';
const NEW_HYDRATED = '230af2a6112000000000000000000000000000dd';
const RESTORE_HYDRATED = '8f3ac7256179000000000000000000000000000e';

const dryCommit = (sha: string, subject: string, commitTime: string) => ({
  sha,
  subject,
  commitTime,
  author: 'Zach Aller <zach@example.com>',
  repoURL: 'https://github.com/org/repo',
});

/**
 * @param restored when set, the newest history entry is a restore back to OLD_DRY and the
 *   active branch sits on that restore commit.
 */
function strategyWithHistory(restored: boolean): PromotionStrategy {
  const oldEntry = {
    active: {
      dry: dryCommit(OLD_DRY, 'chore: bump version to v1.0.1993', '2026-09-17T17:24:26Z'),
      hydrated: { sha: OLD_HYDRATED },
      commitStatuses: [],
    },
    pullRequest: { id: '2957', url: 'https://github.com/org/repo/pull/2957', state: 'merged' },
  };
  const newEntry = {
    active: {
      dry: dryCommit(NEW_DRY, 'chore: bump version to v1.0.1997', '2026-09-22T14:22:40Z'),
      hydrated: { sha: NEW_HYDRATED },
      commitStatuses: [],
    },
    pullRequest: {
      id: '2972',
      url: 'https://github.com/org/repo/pull/2972',
      state: 'merged',
      prMergeTime: '2026-09-24T21:33:41Z',
    },
  };
  const restoreEntry = {
    active: {
      dry: dryCommit(OLD_DRY, 'chore: bump version to v1.0.1993', '2026-09-17T17:24:26Z'),
      // The restore commit itself; its commit time is when the restore was written.
      hydrated: {
        sha: RESTORE_HYDRATED,
        subject: `Restore ${BRANCH} to ${OLD_HYDRATED.slice(0, 7)}`,
        author: 'Zach Aller <zach@example.com>',
        commitTime: '2026-09-25T12:53:44Z',
      },
      commitStatuses: [],
    },
    // Copied verbatim from the restored version, including its original merge time.
    pullRequest: {
      id: '2957',
      url: 'https://github.com/org/repo/pull/2957',
      state: 'merged',
      prMergeTime: '2026-09-17T18:00:00Z',
    },
    restoredFrom: OLD_HYDRATED,
  };

  const liveDry = restored ? OLD_DRY : NEW_DRY;
  const env = {
    branch: BRANCH,
    active: {
      dry: dryCommit(
        liveDry,
        restored ? 'chore: bump version to v1.0.1993' : 'chore: bump version to v1.0.1997',
        restored ? '2026-09-17T17:24:26Z' : '2026-09-22T14:22:40Z',
      ),
      hydrated: restored
        ? {
            sha: RESTORE_HYDRATED,
            subject: `Restore ${BRANCH} to ${OLD_HYDRATED.slice(0, 7)}`,
            author: 'Zach Aller <zach@example.com>',
            commitTime: '2026-09-25T12:53:44Z',
          }
        : { sha: NEW_HYDRATED },
      commitStatuses: [],
    },
    // match_trees: after a restore the proposed tree equals the active tree.
    proposed: { dry: dryCommit(liveDry, 'same tree', '2026-09-17T17:24:26Z'), hydrated: {} },
    lastHealthyDryShas: [],
    history: restored ? [restoreEntry, newEntry, oldEntry] : [newEntry, oldEntry],
  } as unknown as Environment;

  return {
    spec: { environments: [{ branch: BRANCH }] },
    status: { environments: [env] },
  } as unknown as PromotionStrategy;
}

describe('buildMatrix restore rows', () => {
  it('collapses a restore into the original row when the entry is unmarked', () => {
    // Without restoredFrom the restore's dry sha keys it onto the v1.0.1993 row, which is
    // the behavior that made reverts invisible in the grid.
    const { rows } = buildMatrix(strategyWithHistory(false));
    expect(rows.filter((r) => r.dryShaFull === OLD_DRY)).toHaveLength(1);
    expect(rows.every((r) => !r.restoredFrom)).toBe(true);
  });

  it('gives a marked restore its own row alongside the original promotion', () => {
    const { rows } = buildMatrix(strategyWithHistory(true));
    const forOldDry = rows.filter((r) => r.dryShaFull === OLD_DRY);

    expect(forOldDry).toHaveLength(2);
    const restoreRow = forOldDry.find((r) => r.restoredFrom);
    const originalRow = forOldDry.find((r) => !r.restoredFrom);
    expect(restoreRow).toBeDefined();
    expect(originalRow).toBeDefined();
    expect(restoreRow!.restoredFrom).toBe(OLD_HYDRATED);
    expect(restoreRow!.id).not.toBe(originalRow!.id);
  });

  it('keeps the restored version dry identity and keys the restore row by that sha', () => {
    // Two rows carrying the same dry sha and subject is the signal that the branch went
    // back in time. The -revert suffix is what keeps the restore off the original row.
    const { rows } = buildMatrix(strategyWithHistory(true));
    const forOldDry = rows.filter((r) => r.dryShaFull === OLD_DRY);
    const restoreRow = forOldDry.find((r) => r.restoredFrom)!;
    const originalRow = forOldDry.find((r) => !r.restoredFrom)!;

    expect(restoreRow.subject).toBe(originalRow.subject);
    expect(restoreRow.dryShaShort).toBe(originalRow.dryShaShort);
    expect(restoreRow.id).toBe(`${OLD_DRY.slice(0, 7)}-restore`);
    expect(originalRow.id).toBe(OLD_DRY.slice(0, 7));
  });

  it('collapses restores of the same dry commit across environments onto one row', () => {
    const strategy = strategyWithHistory(true);
    const dev = strategy.status!.environments![0] as Environment;
    const staging = structuredClone(dev);
    staging.branch = 'environments/staging';
    const stagingHydrated = '1111111111111111111111111111111111111111';
    staging.active!.hydrated!.sha = stagingHydrated;
    staging.history![0]!.active!.hydrated!.sha = stagingHydrated;
    strategy.status!.environments!.push(staging);

    const { rows } = buildMatrix(strategy);
    const restores = rows.filter((r) => r.restoredFrom);
    expect(restores).toHaveLength(1);
    expect(restores[0]!.id).toBe(`${OLD_DRY.slice(0, 7)}-restore`);
    expect(restores[0]!.cells[BRANCH]!.kind).toBe('live');
    expect(restores[0]!.cells[staging.branch]!.kind).toBe('live');
    expect(restores[0]!.cells[BRANCH]!.hydrated?.sha).toBe(RESTORE_HYDRATED);
    expect(restores[0]!.cells[staging.branch]!.hydrated?.sha).toBe(stagingHydrated);
  });

  it('keeps the newer restore when one environment restores the same dry commit twice', () => {
    const strategy = strategyWithHistory(true);
    const env = strategy.status!.environments![0] as Environment;
    const older = env.history![0]!;
    const newerHydrated = '2222222222222222222222222222222222222222';
    const newer = structuredClone(older);
    newer.active!.hydrated = {
      ...newer.active!.hydrated,
      sha: newerHydrated,
      commitTime: '2026-09-25T18:00:00Z',
    };
    env.active = {
      dry: dryCommit(NEW_DRY, 'chore: bump version to v1.0.1997', '2026-09-26T00:00:00Z'),
      hydrated: { sha: NEW_HYDRATED, commitTime: '2026-09-26T00:00:00Z' },
      commitStatuses: [],
    };
    env.history = [newer, older, ...env.history!.slice(1)];

    const { rows } = buildMatrix(strategy);
    const cell = rows.find((r) => r.id.endsWith('-restore'))!.cells[BRANCH]!;
    expect(cell.kind).toBe('restored');
    expect(cell.hydrated?.sha).toBe(newerHydrated);
    expect(cell.at).toBe('2026-09-25T18:00:00Z');
  });

  it('sorts the restore row to the top using the restore commit time, not the copied merge time', () => {
    const { rows } = buildMatrix(strategyWithHistory(true));
    expect(rows[0]!.restoredFrom).toBe(OLD_HYDRATED);
    expect(rows[0]!.freshestAt).toBe(new Date('2026-09-25T12:53:44Z').getTime());
    expect(rows[0]!.cells[BRANCH]!.at).toBe('2026-09-25T12:53:44Z');
  });

  it('measures how long the replaced version was live up to the restore time', () => {
    const { rows } = buildMatrix(strategyWithHistory(true));
    const replaced = rows.find((r) => r.dryShaFull === NEW_DRY)!.cells[BRANCH]!;
    expect(replaced.replacedAt).toBe('2026-09-25T12:53:44Z');
    expect(replaced.liveDurationMs).toBe(
      new Date('2026-09-25T12:53:44Z').getTime() - new Date('2026-09-24T21:33:41Z').getTime(),
    );
  });

  it('falls back to the merge time for a restore entry without a commit time', () => {
    const strategy = strategyWithHistory(true);
    const env = strategy.status!.environments![0] as Environment;
    const restore = env.history![0]!;
    delete restore.active!.hydrated!.commitTime;
    restore.pullRequest = { ...restore.pullRequest, prMergeTime: '2026-09-25T10:00:00Z' };

    const { rows } = buildMatrix(strategy);
    expect(rows[0]!.restoredFrom).toBe(OLD_HYDRATED);
    expect(rows[0]!.cells[BRANCH]!.at).toBe('2026-09-25T10:00:00Z');
  });

  it('puts the live cell on the restore row and leaves the original superseded', () => {
    const { rows } = buildMatrix(strategyWithHistory(true));
    const forOldDry = rows.filter((r) => r.dryShaFull === OLD_DRY);
    const restoreRow = forOldDry.find((r) => r.restoredFrom)!;
    const originalRow = forOldDry.find((r) => !r.restoredFrom)!;

    expect(restoreRow.cells[BRANCH]!.kind).toBe('live');
    expect(restoreRow.cells[BRANCH]!.restoredFrom).toBe(OLD_HYDRATED);
    expect(originalRow.cells[BRANCH]!.kind).toBe('was-here');
  });

  it('marks a superseded restore as restored rather than was-here', () => {
    const strategy = strategyWithHistory(true);
    // Promote past the restore: active moves back to v1.0.1997, as auto-merge would do.
    const env = strategy.status!.environments![0] as Environment;
    env.active = {
      dry: dryCommit(NEW_DRY, 'chore: bump version to v1.0.1997', '2026-09-22T14:22:40Z'),
      hydrated: { sha: NEW_HYDRATED },
      commitStatuses: [],
    };

    const { rows } = buildMatrix(strategy);
    const restoreRow = rows.find((r) => r.restoredFrom)!;
    const cell = restoreRow.cells[BRANCH]!;
    expect(cell.kind).toBe('restored');
    expect(cell.restoredFrom).toBe(OLD_HYDRATED);
    expect(canShowRestoreCommand(cell)).toBe(false);
  });

  const heldStrategy = (
    proposedDry: string,
    pullRequest: Environment['pullRequest'],
    blockedDrySha: string,
  ) => {
    const strategy = strategyWithHistory(true);
    const env = strategy.status!.environments![0] as Environment;
    env.proposed = {
      dry: dryCommit(proposedDry, 'chore: bump version to v1.0.2006', '2026-09-25T16:00:00Z'),
      hydrated: { sha: 'bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb' },
      commitStatuses: [],
    };
    env.pullRequest = pullRequest;
    env.restoreActiveCommit = { name: 'restore-staging' };
    env.restore = { blockedDryShas: [blockedDrySha], state: 'restored' };
    return strategy;
  };

  it('marks a restore as pending from the RestoreActiveCommit, before status.restore says so', () => {
    const blocked = 'aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa';
    const strategy = heldStrategy(blocked, undefined, blocked);
    expect(buildMatrix(strategy).envs[0]!.restorePending).toBe(true);

    const env = strategy.status!.environments![0] as unknown as Environment;
    env.restoreActiveCommit = undefined;
    expect(buildMatrix(strategy).envs[0]!.restorePending).toBeUndefined();
  });

  it('puts the merged pull request on the blocked commit, not the live restore', () => {
    const blocked = 'aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa';
    const merged = { id: '3018', url: 'https://github.com/org/repo/pull/3018', state: 'merged' };
    const strategy = heldStrategy(blocked, merged, blocked);

    const { rows, envs } = buildMatrix(strategy);
    const cell = rows.find((r) => r.dryShaFull === blocked)!.cells[BRANCH]!;
    expect(cell.kind).toBe('in-flight');
    expect(cell.isProposed).toBe(true);
    expect(cell.restoreActiveCommit).toBe('RestoreActiveCommit restore-staging');
    expect(cell.blockedByRestoreActiveCommit).toBe(true);
    expect(cell.pullRequest?.id).toBe('3018');
    expect(envs[0]!.proposedPR?.id).toBe('3018');

    const restore = rows.find((r) => r.restoredFrom)!.cells[BRANCH]!;
    expect(restore.kind).toBe('live');
    expect(restore.pullRequest).toBeUndefined();
    expect(rows.find((r) => r.restoredFrom)!.prId).toBeUndefined();
  });

  it('keeps the open pull request on a newer commit blocked by the RestoreActiveCommit', () => {
    const newer = 'cccccccccccccccccccccccccccccccccccccccc';
    const open = { id: '3020', url: 'https://github.com/org/repo/pull/3020', state: 'open' };
    const strategy = heldStrategy(newer, open, 'aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa');

    const { rows, envs } = buildMatrix(strategy);
    const cell = rows.find((r) => r.dryShaFull === newer)!.cells[BRANCH]!;
    expect(cell.restoreActiveCommit).toBe('RestoreActiveCommit restore-staging');
    expect(cell.blockedByRestoreActiveCommit).toBeFalsy();
    expect(cell.pullRequest?.id).toBe('3020');
    expect(envs[0]!.proposedPR?.id).toBe('3020');
    expect(rows.find((r) => r.restoredFrom)!.cells[BRANCH]!.pullRequest).toBeUndefined();
  });

  it('drops a merged pull request that is not the blocked commit and keeps it off the restore', () => {
    const newer = 'cccccccccccccccccccccccccccccccccccccccc';
    const strategy = heldStrategy(
      newer,
      { id: '3018', url: 'https://github.com/org/repo/pull/3018', state: 'merged' },
      'aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa',
    );

    const { rows, envs } = buildMatrix(strategy);
    const cell = rows.find((r) => r.dryShaFull === newer)!.cells[BRANCH]!;
    expect(cell.blockedByRestoreActiveCommit).toBeFalsy();
    expect(cell.pullRequest).toBeUndefined();
    expect(envs[0]!.proposedPR).toBeUndefined();
    const restoreRow = rows.find((r) => r.restoredFrom)!;
    expect(restoreRow.cells[BRANCH]!.pullRequest).toBeUndefined();
    expect(restoreRow.prId).toBeUndefined();
  });

  it('still marks the blocked proposed dry SHA after the RestoreActiveCommit is deleted', () => {
    const strategy = strategyWithHistory(true);
    const env = strategy.status!.environments![0] as Environment;
    // After restore, proposed still points at the dry SHA that was moved off (NEW_DRY).
    env.proposed = {
      dry: dryCommit(NEW_DRY, 'chore: bump version to v1.0.1997', '2026-09-22T14:22:40Z'),
      hydrated: { sha: NEW_HYDRATED },
      commitStatuses: [],
    };
    env.pullRequest = {
      id: '2972',
      url: 'https://github.com/org/repo/pull/2972',
      state: 'merged',
    };
    // No live RestoreActiveCommit; the ChangeTransferPolicy still reports the blocked dry SHA.
    env.restore = { blockedDryShas: [NEW_DRY], state: 'released' };
    expect(env.restoreActiveCommit).toBeUndefined();

    const { rows } = buildMatrix(strategy);
    const cell = rows.find((r) => r.dryShaFull === NEW_DRY)!.cells[BRANCH]!;
    expect(cell.isProposed).toBe(true);
    expect(cell.restoreActiveCommit).toBeUndefined();
    expect(cell.blockedByRestoreActiveCommit).toBe(true);
    expect(cell.kind).toBe('in-flight');
  });
});

describe('buildMatrix rollback hold without a RestoreActiveCommit', () => {
  it('holds the proposed commit on an unreleased rollback after the RestoreActiveCommit is gone', () => {
    const strategy = strategyWithHistory(true);
    const env = strategy.status!.environments![0] as Environment;
    const newer = 'cccccccccccccccccccccccccccccccccccccccc';
    env.proposed = {
      dry: dryCommit(newer, 'chore: bump version to v1.0.2006', '2026-09-25T16:00:00Z'),
      hydrated: { sha: 'bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb' },
      commitStatuses: [],
    };
    env.pullRequest = { id: '3020', url: 'https://github.com/org/repo/pull/3020', state: 'open' };
    env.restore = { restoreSha: 'dddddddddddddddddddddddddddddddddddddddd', state: 'restored' };
    expect(env.restoreActiveCommit).toBeUndefined();

    const { rows, envs } = buildMatrix(strategy);
    const cell = rows.find((r) => r.dryShaFull === newer)!.cells[BRANCH]!;
    expect(cell.restoreActiveCommit).toBe('Rollback ddddddd');
    expect(cell.blockedByRestoreActiveCommit).toBeFalsy();
    expect(cell.pullRequest?.id).toBe('3020');
    expect(envs[0]!.restore?.state).toBe('restored');
  });
});

describe('buildMatrix restore command eligibility', () => {
  const failing = [{ key: 'ci', phase: 'failure' }];

  it('offers the restore command on a past active version', () => {
    const { rows } = buildMatrix(strategyWithHistory(false));
    const cell = rows.find((r) => r.dryShaFull === OLD_DRY)!.cells[BRANCH]!;
    expect(cell.kind).toBe('was-here');
    expect(canShowRestoreCommand(cell)).toBe(true);
  });

  it('does not offer it on a failing live commit', () => {
    const strategy = strategyWithHistory(false);
    const env = strategy.status!.environments![0] as Environment;
    env.active.commitStatuses = failing as Environment['active']['commitStatuses'];

    const { rows } = buildMatrix(strategy);
    const cell = rows.find((r) => r.dryShaFull === NEW_DRY)!.cells[BRANCH]!;
    expect(cell.kind).toBe('failed');
    expect(canShowRestoreCommand(cell)).toBe(false);
  });

  it('does not offer it on a failing proposed commit, which was never promoted', () => {
    const proposedDry = 'eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee';
    const strategy = strategyWithHistory(false);
    const env = strategy.status!.environments![0] as Environment;
    env.proposed = {
      dry: dryCommit(proposedDry, 'chore: bump version to v1.0.2006', '2026-09-25T16:00:00Z'),
      hydrated: { sha: 'ffffffffffffffffffffffffffffffffffffffff' },
      commitStatuses: failing,
    } as unknown as Environment['proposed'];

    const { rows } = buildMatrix(strategy);
    const cell = rows.find((r) => r.dryShaFull === proposedDry)!.cells[BRANCH]!;
    expect(cell.kind).toBe('failed');
    expect(canShowRestoreCommand(cell)).toBe(false);
  });
});

describe('buildMatrix live and proposed pull requests', () => {
  it('keeps an open proposed pull request off the commit that is still live', () => {
    const proposedDry = 'eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee';
    const strategy = strategyWithHistory(false);
    const env = strategy.status!.environments![0] as Environment;
    env.proposed = {
      dry: dryCommit(proposedDry, 'chore: bump version to v1.0.2006', '2026-09-25T16:00:00Z'),
      hydrated: { sha: 'ffffffffffffffffffffffffffffffffffffffff' },
      commitStatuses: [],
    };
    env.pullRequest = {
      id: '3101',
      url: 'https://github.com/org/repo/pull/3101',
      state: 'open',
    };

    const { rows } = buildMatrix(strategy);
    const live = rows.find((r) => r.dryShaFull === NEW_DRY)!;
    const proposed = rows.find((r) => r.dryShaFull === proposedDry)!;
    const previous = rows.find((r) => r.dryShaFull === OLD_DRY)!;

    expect(live.cells[BRANCH]!.kind).toBe('live');
    expect(live.cells[BRANCH]!.pullRequest?.id).toBe('2972');
    expect(live.prId).toBe('2972');
    expect(proposed.cells[BRANCH]!.isProposed).toBe(true);
    expect(proposed.cells[BRANCH]!.pullRequest?.id).toBe('3101');
    expect(proposed.prId).toBe('3101');
    expect(previous.cells[BRANCH]!.pullRequest?.id).toBe('2957');
  });

  it('uses a merged pull request for the live commit when history has not caught up', () => {
    const landed = 'abababababababababababababababababababab';
    const strategy = strategyWithHistory(false);
    const env = strategy.status!.environments![0] as Environment;
    env.active = {
      dry: dryCommit(landed, 'chore: bump version to v1.0.2006', '2026-09-25T16:00:00Z'),
      hydrated: { sha: 'cdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcd' },
      commitStatuses: [],
    };
    env.pullRequest = {
      id: '3101',
      url: 'https://github.com/org/repo/pull/3101',
      state: 'merged',
    };

    const { rows } = buildMatrix(strategy);
    const live = rows.find((r) => r.dryShaFull === landed)!.cells[BRANCH]!;
    expect(live.kind).toBe('live');
    expect(live.pullRequest?.id).toBe('3101');
  });
});

describe('buildMatrix cell commit statuses', () => {
  const proposedDry = 'eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee';

  function withStatuses() {
    const strategy = strategyWithHistory(false);
    const env = strategy.status!.environments![0] as Environment;
    env.active!.commitStatuses = [
      { key: 'active-check', phase: 'success' },
    ] as Environment['active']['commitStatuses'];
    env.history![0]!.active!.commitStatuses = [
      { key: 'live-then', phase: 'success' },
    ] as Environment['active']['commitStatuses'];
    env.history![1]!.active!.commitStatuses = [
      { key: 'older-check', phase: 'success' },
      { key: 'older-slow', phase: 'failure', description: 'timed out' },
    ] as Environment['active']['commitStatuses'];
    env.proposed = {
      dry: dryCommit(proposedDry, 'chore: bump version to v1.0.2006', '2026-09-25T16:00:00Z'),
      hydrated: { sha: 'ffffffffffffffffffffffffffffffffffffffff' },
      commitStatuses: [
        { key: 'proposed-check', phase: 'pending' },
      ] as Environment['active']['commitStatuses'],
    };
    return buildMatrix(strategy);
  }

  const keys = (cell: { commitStatuses: { key: string }[] }) =>
    cell.commitStatuses.map((s) => s.key);

  it('gives the live cell the active commit statuses', () => {
    const { rows } = withStatuses();
    const live = rows.find((r) => r.dryShaFull === NEW_DRY)!.cells[BRANCH]!;
    expect(live.kind).toBe('live');
    expect(keys(live)).toEqual(['active-check']);
  });

  it('gives the proposed cell the proposed commit statuses', () => {
    const { rows } = withStatuses();
    const proposed = rows.find((r) => r.dryShaFull === proposedDry)!.cells[BRANCH]!;
    expect(proposed.isProposed).toBe(true);
    expect(keys(proposed)).toEqual(['proposed-check']);
    expect(proposed.commitStatuses[0]!.phase).toBe('pending');
  });

  it('gives a historical cell the statuses its history entry carries', () => {
    const { rows } = withStatuses();
    const previous = rows.find((r) => r.dryShaFull === OLD_DRY)!.cells[BRANCH]!;
    expect(previous.kind).toBe('failed');
    expect(keys(previous)).toEqual(['older-check', 'older-slow']);
  });

  it('leaves empty cells without statuses', () => {
    const strategy = strategyWithHistory(false);
    strategy.spec.environments!.push({ branch: 'environments/staging' } as never);
    (strategy.status!.environments as Environment[]).push({
      branch: 'environments/staging',
      active: {
        dry: dryCommit('9999999999999999999999999999999999999999', 'other', '2026-09-26T10:00:00Z'),
        hydrated: {},
        commitStatuses: [],
      },
      proposed: {},
      history: [],
    } as unknown as Environment);
    const { rows } = buildMatrix(strategy);
    const row = rows.find((r) => r.dryShaFull === NEW_DRY)!;
    expect(row.cells['environments/staging']!.kind).toBe('no-changes');
    expect(row.cells['environments/staging']!.commitStatuses).toEqual([]);
  });
});

describe('buildMatrix cell header data', () => {
  it('carries hydrated sha and merge time on the live and replaced cells', () => {
    const { rows } = buildMatrix(strategyWithHistory(false));
    const live = rows.find((r) => r.dryShaFull === NEW_DRY)!.cells[BRANCH]!;
    expect(live.kind).toBe('live');
    expect(live.hydrated?.sha).toBe(NEW_HYDRATED);
    expect(live.pullRequest?.id).toBe('2972');
    expect(live.pullRequest?.prMergeTime).toBe('2026-09-24T21:33:41Z');

    const replaced = rows.find((r) => r.dryShaFull === OLD_DRY)!.cells[BRANCH]!;
    expect(replaced.kind).toBe('was-here');
    expect(replaced.hydrated?.sha).toBe(OLD_HYDRATED);
    expect(replaced.pullRequest?.id).toBe('2957');
  });

  it('carries proposed hydrated sha and PR creation time on a proposed cell', () => {
    const strategy = strategyWithHistory(false);
    const env = strategy.status!.environments![0] as Environment;
    const proposedDry = 'cccccccccccccccccccccccccccccccccccccccc';
    const proposedHydrated = 'dddddddddddddddddddddddddddddddddddddddd';
    env.proposed = {
      dry: dryCommit(proposedDry, 'feat: next', '2026-09-26T08:00:00Z'),
      hydrated: { sha: proposedHydrated },
      commitStatuses: [],
    };
    env.pullRequest = {
      id: '3100',
      url: 'https://github.com/org/repo/pull/3100',
      state: 'open',
      prCreationTime: '2026-09-26T08:05:00Z',
    };

    const { rows } = buildMatrix(strategy);
    const cell = rows.find((r) => r.dryShaFull === proposedDry)!.cells[BRANCH]!;
    expect(cell.kind).toBe('in-flight');
    expect(cell.hydrated?.sha).toBe(proposedHydrated);
    expect(cell.pullRequest?.id).toBe('3100');
    expect(cell.pullRequest?.prCreationTime).toBe('2026-09-26T08:05:00Z');
  });

  it('carries the restore commit as hydrated sha and no pull request on a restore cell', () => {
    const { rows } = buildMatrix(strategyWithHistory(true));
    const cell = rows.find((r) => r.restoredFrom)!.cells[BRANCH]!;
    expect(cell.hydrated?.sha).toBe(RESTORE_HYDRATED);
    expect(cell.pullRequest).toBeUndefined();
    expect(cell.at).toBe('2026-09-25T12:53:44Z');
  });
});

describe('buildMatrix check urls', () => {
  const checks = [
    { key: 'ci', phase: 'success', url: 'https://ci.example.com/1' },
    { key: 'e2e', phase: 'pending', url: 'https://ci.example.com/2' },
  ] as Environment['active']['commitStatuses'];

  it('carries status urls onto live, proposed and history cells', () => {
    const proposedDry = 'eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee';
    const strategy = strategyWithHistory(false);
    const env = strategy.status!.environments![0] as Environment;
    env.active.commitStatuses = checks;
    env.history![1]!.active!.commitStatuses = checks;
    env.proposed = {
      dry: dryCommit(proposedDry, 'chore: bump version to v1.0.2006', '2026-09-25T16:00:00Z'),
      hydrated: { sha: 'ffffffffffffffffffffffffffffffffffffffff' },
      commitStatuses: checks,
    } as unknown as Environment['proposed'];

    const { rows } = buildMatrix(strategy);
    const urls = (dry: string) =>
      rows.find((r) => r.dryShaFull === dry)!.cells[BRANCH]!.commitStatuses.map((s) => s.url);
    const expected = ['https://ci.example.com/1', 'https://ci.example.com/2'];
    expect(urls(NEW_DRY)).toEqual(expected);
    expect(urls(proposedDry)).toEqual(expected);
    expect(urls(OLD_DRY)).toEqual(expected);
  });
});

describe('buildMatrix app commit references', () => {
  const refCommit = (sha: string, extra: Record<string, unknown> = {}) => ({
    commit: {
      sha,
      repoURL: 'https://github.com/example/ledger-service/',
      subject: '  fix(ledger): prevent double-posting (#1234)  ',
      author: 'Priya Raman <priya.raman@example.com>',
      body: 'Checkpoint after commit.\n\nSigned-off-by: Priya Raman',
      date: '2026-09-22T13:00:00Z',
      ...extra,
    },
  });
  const withRefs = (refs: unknown[]) => {
    const strategy = strategyWithHistory(false);
    const env = strategy.status!.environments![0] as Environment;
    env.active.dry!.references = refs as never;
    env.history![0]!.active!.dry!.references = refs as never;
    return buildMatrix(strategy).rows.find((r) => r.dryShaFull === NEW_DRY)!;
  };

  it('maps every reference with short sha, commit url, repo name, author, body and date', () => {
    const full = 'abcdef0123456789abcdef0123456789abcdef01';
    const row = withRefs([refCommit(full), refCommit('1234567890abcdef1234567890abcdef12345678')]);
    expect(row.references).toHaveLength(2);
    expect(row.references[0]).toEqual({
      shaShort: full.slice(0, 7),
      url: `https://github.com/example/ledger-service/commit/${full}`,
      repoName: 'ledger-service',
      subject: 'fix(ledger): prevent double-posting (#1234)',
      author: 'Priya Raman',
      body: 'Checkpoint after commit.',
      date: '2026-09-22T13:00:00Z',
    });
  });

  it('derives the repo name without a trailing .git or slash', () => {
    const row = withRefs([
      refCommit('abcdef0123456789abcdef0123456789abcdef01', {
        repoURL: 'https://github.com/example/ledger-service.git',
      }),
      refCommit('1234567890abcdef1234567890abcdef12345678', {
        repoURL: 'https://github.com/example/billing-worker.git/',
      }),
    ]);
    expect(row.references.map((r) => r.repoName)).toEqual(['ledger-service', 'billing-worker']);
  });

  it('leaves author, body and date undefined when the reference omits them', () => {
    const row = withRefs([
      refCommit('abcdef0123456789abcdef0123456789abcdef01', {
        author: undefined,
        body: undefined,
        date: undefined,
      }),
    ]);
    expect(row.references[0]).toMatchObject({
      author: undefined,
      body: undefined,
      date: undefined,
    });
  });

  it('yields no references for a dry commit without any', () => {
    expect(withRefs([]).references).toEqual([]);
  });
});
