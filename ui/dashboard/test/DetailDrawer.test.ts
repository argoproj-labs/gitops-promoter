import { execFileSync } from 'node:child_process';
import { mkdtempSync, readdirSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import path from 'node:path';
import { describe, it, beforeEach, afterEach, expect } from 'vitest';
import React, { act } from 'react';
import { createRoot } from 'react-dom/client';
import DetailDrawer from '@lib/components/PromotionExplorer/DetailDrawer/DetailDrawer';
import type { CellState, CommitRow, EnvColumn } from '@lib/components/PromotionExplorer/types';
import {
  buildReleaseRestoredCommitApplyCommand,
  buildRestoreActiveCommitApplyCommand,
  canShowReleaseCommand,
  canShowRestoreCommand,
  releaseRestoredCommitResourceName,
  restoreActiveCommitResourceName,
} from '@lib/components/PromotionExplorer/restoreCommand';
import { cellKindLabel } from '@lib/components/PromotionExplorer/presentation';
import type { CommitStatusManager, EnrichedBranchCommitStatus } from '@shared/types/promotion';
import { commitStatusPlugins } from '@shared/components/plugins';
import type { CommitStatusContext } from '@shared/components/plugins';

const HYDRATED_SHA = 'abcdef0123456789abcdef0123456789abcdef01';

const timedManager: CommitStatusManager = {
  spec: {
    promotionStrategyRef: { name: 'my-strategy' },
    environments: [{ branch: 'production', duration: '5m' }],
  },
  status: {
    environments: [
      {
        branch: 'production',
        sha: 'a'.repeat(40),
        commitTime: new Date(Date.now() - 60_000).toISOString(),
        requiredDuration: '5m',
        phase: 'pending',
        atMostDurationRemaining: '4m',
      },
    ],
  },
};

const makeCell = (
  commitStatuses: EnrichedBranchCommitStatus[],
  overrides: Partial<CellState> = {},
): CellState => ({
  kind: 'live',
  commitStatuses,
  health: 'pending',
  ...overrides,
});

const row: CommitRow = {
  id: 'row-1',
  dryShaFull: 'b'.repeat(40),
  dryShaShort: 'bbbbbbb',
  subject: 'a commit',
  author: 'Someone',
  references: [],
  repoUrl: 'https://github.com/org/repo',
  freshestAt: 0,
  earliestAt: 0,
  cells: {},
  hasLive: true,
  hasInFlight: false,
  hasFailed: false,
  hasNoop: false,
};

const envs: EnvColumn[] = [
  {
    branch: 'production',
    changeTransferPolicyName: 'my-strategy-production-a1b2c3d4',
    autoMerge: false,
    color: '#1f4f5e',
    liveStatuses: [],
    liveHealth: 'unknown',
    proposedStatuses: [],
    proposedHealth: 'unknown',
  },
];

const noop = () => {};

describe('restoreCommand helpers', () => {
  it('builds a kubectl apply of a RestoreActiveCommit for the environment and hydrated sha', () => {
    const cmd = buildRestoreActiveCommitApplyCommand({
      namespace: 'promoter-system',
      promotionStrategyName: 'argocon-demo',
      branch: 'environment/staging',
      sha: HYDRATED_SHA,
    });

    expect(cmd).toBe(
      `sh -c 'kubectl apply -f - <<\\EOF\n${[
        'apiVersion: promoter.argoproj.io/v1alpha1',
        'kind: RestoreActiveCommit',
        'metadata:',
        '  name: restore-environment-staging-abcdef0',
        '  namespace: "promoter-system"',
        'spec:',
        '  promotionStrategyRef:',
        '    name: "argocon-demo"',
        '  branch: "environment/staging"',
        `  sha: "${HYDRATED_SHA}"`,
      ].join('\n')}\nEOF'`,
    );
    expect(cmd).not.toContain('git ');
  });

  it("labels the RestoreActiveCommit with the policy's instance id so a non-default install sees it", () => {
    const cmd = buildRestoreActiveCommitApplyCommand({
      namespace: 'promoter-system',
      promotionStrategyName: 'argocon-demo',
      instanceId: '123',
      branch: 'environment/staging',
      sha: HYDRATED_SHA,
    });

    // Quoted so a numeric-looking id stays a string label value.
    expect(cmd).toContain(
      [
        '  namespace: "promoter-system"',
        '  labels:',
        '    promoter.argoproj.io/instance-id: "123"',
        'spec:',
      ].join('\n'),
    );
    expect(cmd.split('\n').slice(1, -1).join('\n')).not.toContain("'");
  });

  it('wraps the apply in one POSIX sh command accepted by bash, zsh, and fish', () => {
    const cmd = buildRestoreActiveCommitApplyCommand({
      namespace: 'promoter-system',
      promotionStrategyName: 'argocon-demo',
      branch: 'staging',
      sha: HYDRATED_SHA,
    });
    const lines = cmd.split('\n');

    // The quoted delimiter stops the shell expanding anything in the manifest. No single quote
    // before the body, so fish keeps the indentation of the pasted lines.
    expect(lines[0]).toBe(`sh -c 'kubectl apply -f - <<\\EOF`);
    expect(lines.at(-1)).toBe("EOF'");
    expect(lines.slice(1, -1).join('\n')).not.toContain("'");
  });

  describe('with values the shell or YAML would otherwise interpret', () => {
    const hostileBranch = "env/$(touch pwned)`touch pwned2`$HOME'; touch pwned3; ' #x: y\\n";
    const hostile = {
      namespace: 'promoter-system',
      promotionStrategyName: "it's: $(touch pwned4)",
      instanceId: '$(touch pwned5)',
      branch: hostileBranch,
    };

    // Runs the command the way a paste would, with a kubectl that prints the manifest it is given.
    const run = (cmd: string) => {
      const dir = mkdtempSync(path.join(tmpdir(), 'restore-command-'));
      try {
        writeFileSync(path.join(dir, 'kubectl'), '#!/bin/sh\ncat\n', { mode: 0o755 });
        const manifest = execFileSync('sh', ['-c', cmd], {
          cwd: dir,
          env: { PATH: `${dir}:${process.env.PATH}`, HOME: '/expanded-home' },
          encoding: 'utf8',
        });
        return { manifest, files: readdirSync(dir) };
      } finally {
        rmSync(dir, { recursive: true, force: true });
      }
    };

    it.each([
      [
        'RestoreActiveCommit',
        () => buildRestoreActiveCommitApplyCommand({ ...hostile, sha: HYDRATED_SHA }),
      ],
      [
        'ReleaseRestoredCommit',
        () => buildReleaseRestoredCommitApplyCommand({ ...hostile, restoreSha: HYDRATED_SHA }),
      ],
    ])('hands kubectl the %s manifest unchanged and runs nothing else', (_kind, build) => {
      const cmd = build();
      const { manifest, files } = run(cmd);
      // The double-quoted YAML scalars here are also JSON strings.
      const value = (line: string) =>
        JSON.parse(manifest.match(new RegExp(`^${line}: (.*)$`, 'm'))![1]!);

      expect(files).toEqual(['kubectl']);
      expect(manifest).toBe(`${cmd.split('\n').slice(1, -1).join('\n')}\n`);
      expect(value('  branch')).toBe(hostileBranch);
      expect(value('    name')).toBe(hostile.promotionStrategyName);
      expect(value('    promoter.argoproj.io/instance-id')).toBe(hostile.instanceId);
      expect(manifest).not.toContain('/expanded-home');
      expect(cmd.split('\n').slice(1).join('\n').slice(0, -1)).not.toMatch(/'|\\\\/);
    });

    it('quotes values YAML would read as another type or as a comment', () => {
      const cmd = buildRestoreActiveCommitApplyCommand({
        namespace: 'promoter-system',
        promotionStrategyName: 'true',
        branch: 'release #1',
        sha: '1234567890123456789012345678901234567890',
      });

      expect(cmd).toContain('    name: "true"\n');
      expect(cmd).toContain('  branch: "release #1"\n');
      expect(cmd).toContain('  sha: "1234567890123456789012345678901234567890"\n');
    });

    it('escapes the characters YAML reads as line breaks or cannot print', () => {
      // All valid in a git branch name. U+0085 is a YAML 1.1 line break, folded to a space
      // inside a double-quoted scalar, so a literal one would not round-trip.
      const branch = 'env/a\u0085b\u2028c\u2029d\ufeffe\u0090f\ufffeg\uffffh';
      const cmd = buildReleaseRestoredCommitApplyCommand({
        namespace: 'promoter-system',
        promotionStrategyName: 'ps',
        branch,
        restoreSha: HYDRATED_SHA,
      });

      expect(cmd).toContain(
        '  branch: "env/a\\u0085b\\u2028c\\u2029d\\ufeffe\\u0090f\\ufffeg\\uffffh"\n',
      );
      expect(cmd).not.toMatch(/[\u0080-\u009f\u2028\u2029\ufeff\ufffe\uffff]/);
    });
  });

  it('keeps the resource name inside the DNS-1123 subdomain limit', () => {
    const name = restoreActiveCommitResourceName(
      'environment/'.repeat(40) + 'staging',
      HYDRATED_SHA,
    );
    expect(name.length).toBeLessThanOrEqual(253);
    expect(name).toMatch(/^[a-z0-9]([-a-z0-9]*[a-z0-9])?$/);
    expect(name.endsWith('-abcdef0')).toBe(true);
  });

  it('shows the command for was-here and failed cells with a hydrated sha', () => {
    const hydrated = { sha: HYDRATED_SHA };
    expect(canShowRestoreCommand({ kind: 'was-here', hydrated })).toBe(true);
    expect(canShowRestoreCommand({ kind: 'failed', hydrated })).toBe(true);
    expect(canShowRestoreCommand({ kind: 'live', hydrated })).toBe(false);
    expect(canShowRestoreCommand({ kind: 'in-flight', hydrated })).toBe(false);
    expect(canShowRestoreCommand({ kind: 'was-here' })).toBe(false);
  });

  it('hides the command when the cell carries Promoter-restored-from', () => {
    const hydrated = { sha: HYDRATED_SHA };
    expect(canShowRestoreCommand({ kind: 'restored', hydrated, restoredFrom: 'abc1234' })).toBe(
      false,
    );
    expect(canShowRestoreCommand({ kind: 'was-here', hydrated, restoredFrom: 'abc1234' })).toBe(
      false,
    );
  });

  it('hides the command on failed live and proposed cells', () => {
    const hydrated = { sha: HYDRATED_SHA };
    expect(canShowRestoreCommand({ kind: 'failed', hydrated, isLive: true })).toBe(false);
    expect(canShowRestoreCommand({ kind: 'failed', hydrated, isProposed: true })).toBe(false);
  });

  it('builds a kubectl apply of a ReleaseRestoredCommit naming the strategy and branch', () => {
    const cmd = buildReleaseRestoredCommitApplyCommand({
      namespace: 'promoter-system',
      promotionStrategyName: 'argocon-demo',
      instanceId: 'team-a',
      branch: 'environment/staging',
      restoreSha: HYDRATED_SHA,
    });
    expect(cmd).toBe(
      [
        `sh -c 'kubectl apply -f - <<\\EOF`,
        'apiVersion: promoter.argoproj.io/v1alpha1',
        'kind: ReleaseRestoredCommit',
        'metadata:',
        '  name: release-environment-staging-abcdef0',
        '  namespace: "promoter-system"',
        '  labels:',
        '    promoter.argoproj.io/instance-id: "team-a"',
        'spec:',
        '  promotionStrategyRef:',
        '    name: "argocon-demo"',
        '  branch: "environment/staging"',
        "EOF'",
      ].join('\n'),
    );
  });

  it('keeps the release resource name inside the DNS-1123 subdomain limit', () => {
    const name = releaseRestoredCommitResourceName(
      'environment/'.repeat(40) + 'staging',
      HYDRATED_SHA,
    );
    expect(name.length).toBeLessThanOrEqual(253);
    expect(name).toMatch(/^release-[a-z0-9]([-a-z0-9]*[a-z0-9])?$/);
    expect(name.endsWith('-abcdef0')).toBe(true);
  });

  it('offers the release command only on the live cell of a restored rollback', () => {
    const restored = { state: 'restored', restoreSha: HYDRATED_SHA };
    expect(canShowReleaseCommand({ isLive: true }, { restore: restored })).toBe(true);
    expect(canShowReleaseCommand({ isLive: false }, { restore: restored })).toBe(false);
    expect(
      canShowReleaseCommand({ isLive: true }, { restore: { ...restored, state: 'released' } }),
    ).toBe(false);
    // A RestoreActiveCommit still restoring: nothing recorded to release yet.
    expect(canShowReleaseCommand({ isLive: true }, { restore: { state: 'restoring' } })).toBe(
      false,
    );
    // A new RestoreActiveCommit the ChangeTransferPolicy has not reported in status.restore yet.
    expect(
      canShowReleaseCommand({ isLive: true }, { restore: restored, restorePending: true }),
    ).toBe(false);
    expect(canShowReleaseCommand({ isLive: true }, undefined)).toBe(false);
  });
});

describe('DetailDrawer commit-status plugins', () => {
  let container: HTMLDivElement;
  let root: ReturnType<typeof createRoot>;

  beforeEach(() => {
    container = document.createElement('div');
    document.body.appendChild(container);
  });

  afterEach(() => {
    act(() => root?.unmount());
    container.remove();
  });

  const render = (cell: CellState) => {
    row.cells = { production: cell };
    root = createRoot(container);
    act(() => {
      root.render(
        React.createElement(DetailDrawer, {
          row,
          cell,
          branch: 'production',
          envs,
          rowsById: new Map([[row.id, row]]),
          width: 420,
          isResizing: false,
          onResizeStart: noop,
          onResizeReset: noop,
          onResizeTo: noop,
          onClose: noop,
          onJumpToRow: noop,
          onSelectCell: noop,
        }),
      );
    });
  };

  it('dispatches to the plugin drawer header when kind and manager are present', () => {
    render(
      makeCell([
        {
          key: 'timer',
          phase: 'pending',
          kind: 'TimedCommitStatus',
          manager: timedManager,
        },
      ]),
    );

    expect(container.querySelector('.timed-commit-status')).not.toBeNull();
    expect(container.textContent).toContain('remaining');
  });

  it('uses the default rendering for a check with no kind or manager', () => {
    render(
      makeCell([
        {
          key: 'plain-check',
          phase: 'failure',
          description: 'it broke',
          url: 'https://example.com/plain',
        },
      ]),
    );

    expect(container.querySelector('.timed-commit-status')).toBeNull();
    expect(container.querySelector('.hp-drawer__check-key')?.textContent).toBe('plain-check');
    expect(container.querySelector('.hp-drawer__check-desc')?.textContent).toBe('it broke');
    expect(container.querySelector('.hp-drawer__check-link')?.getAttribute('href')).toBe(
      'https://example.com/plain',
    );
  });

  it('uses the default rendering for a plugin with no drawer surface', () => {
    const stub = {
      cell: {
        header: ({ check }: CommitStatusContext) =>
          React.createElement('span', { className: 'cell-only' }, check.name),
      },
    };
    const previous = commitStatusPlugins.GitCommitStatus;
    commitStatusPlugins.GitCommitStatus = stub;

    try {
      render(
        makeCell([
          {
            key: 'gate',
            phase: 'pending',
            kind: 'GitCommitStatus',
            manager: timedManager,
          },
        ]),
      );

      expect(container.querySelector('.cell-only')).toBeNull();
      expect(container.querySelector('.hp-drawer__check-key')?.textContent).toBe('gate');
      expect(container.querySelector('.hp-drawer__check-toggle')).toBeNull();
    } finally {
      commitStatusPlugins.GitCommitStatus = previous;
    }
  });

  it('renders no toggle for a check that resolves to no plugin drawer content', () => {
    render(makeCell([{ key: 'plain-check', phase: 'success' }]));

    expect(container.querySelector('.hp-drawer__check-toggle')).toBeNull();
    expect(container.querySelector('.hp-drawer__check-panel')).toBeNull();
  });

  it('renders a toggle that expands a plugin drawer content panel', () => {
    const stub = {
      drawer: {
        header: ({ check }: CommitStatusContext) => React.createElement('span', null, check.name),
        content: ({ check }: CommitStatusContext) =>
          React.createElement('span', null, `details for ${check.name}`),
      },
    };
    const previous = commitStatusPlugins.GitCommitStatus;
    commitStatusPlugins.GitCommitStatus = stub;

    try {
      render(
        makeCell([
          {
            key: 'gate',
            phase: 'pending',
            kind: 'GitCommitStatus',
            manager: timedManager,
          },
        ]),
      );

      const toggle = container.querySelector('.hp-drawer__check-toggle') as HTMLButtonElement;
      const panel = container.querySelector('.hp-drawer__check-panel') as HTMLDivElement;

      expect(toggle).not.toBeNull();
      expect(toggle.getAttribute('aria-expanded')).toBe('false');
      expect(toggle.getAttribute('aria-controls')).toBe(panel.id);
      expect(panel.hidden).toBe(true);

      act(() => toggle.click());

      expect(toggle.getAttribute('aria-expanded')).toBe('true');
      const expandedPanel = container.querySelector('.hp-drawer__check-panel') as HTMLDivElement;
      expect(expandedPanel.hidden).toBe(false);
      expect(expandedPanel.textContent).toContain('details for gate');
    } finally {
      commitStatusPlugins.GitCommitStatus = previous;
    }
  });
});

describe('DetailDrawer restore command', () => {
  let container: HTMLDivElement;
  let root: ReturnType<typeof createRoot>;

  beforeEach(() => {
    container = document.createElement('div');
    document.body.appendChild(container);
  });

  afterEach(() => {
    act(() => root?.unmount());
    container.remove();
  });

  const render = (cell: CellState, renderEnvs: EnvColumn[] = envs) => {
    row.cells = { production: cell };
    root = createRoot(container);
    act(() => {
      root.render(
        React.createElement(DetailDrawer, {
          row,
          cell,
          branch: 'production',
          namespace: 'promoter-system',
          promotionStrategyName: 'my-strategy',
          envs: renderEnvs,
          rowsById: new Map([[row.id, row]]),
          width: 420,
          isResizing: false,
          onResizeStart: noop,
          onResizeReset: noop,
          onResizeTo: noop,
          onClose: noop,
          onJumpToRow: noop,
          onSelectCell: noop,
        }),
      );
    });
  };

  it('shows a kubectl apply of a RestoreActiveCommit for was-here cells with a hydrated sha', () => {
    render(
      makeCell([], {
        kind: 'was-here',
        health: 'success',
        hydrated: { sha: HYDRATED_SHA },
      }),
    );

    const command = container.querySelector('.hp-drawer__command');
    expect(command).not.toBeNull();
    expect(command?.textContent).toContain('kubectl apply -f -');
    expect(command?.textContent).toContain('kind: RestoreActiveCommit');
    expect(command?.textContent).toContain('name: "my-strategy"');
    expect(command?.textContent).toContain('branch: "production"');
    expect(command?.textContent).toContain(`sha: "${HYDRATED_SHA}"`);
    expect(command?.textContent).not.toContain('git ');
    expect(container.textContent).toContain('Restore this version on production');
    expect(container.querySelector('.hp-drawer__restore-note')).toBeNull();
  });

  it('hides the restore section for live cells', () => {
    render(
      makeCell([], {
        kind: 'live',
        health: 'success',
        hydrated: { sha: HYDRATED_SHA },
      }),
    );

    expect(container.querySelector('.hp-drawer__command')).toBeNull();
    expect(container.textContent).not.toContain('Restore this version');
  });

  it('shows a kubectl apply of a ReleaseRestoredCommit on the live cell while a rollback holds', () => {
    render(
      makeCell([], {
        kind: 'live',
        health: 'success',
        isLive: true,
        hydrated: { sha: HYDRATED_SHA },
      }),
      [
        {
          ...envs[0]!,
          restore: { state: 'restored', restoreSha: HYDRATED_SHA, blockedDryShas: [] },
        },
      ],
    );
    expect(container.textContent).toContain('Release the rollback on production');
    const command = container.querySelector('.hp-drawer__command')?.textContent ?? '';
    expect(command).toContain('kind: ReleaseRestoredCommit');
    expect(command).toContain('  name: release-production-abcdef0');
    expect(command).toContain('  branch: "production"');
  });

  it('hides the release command while a new RestoreActiveCommit is pending', () => {
    render(
      makeCell([], {
        kind: 'live',
        health: 'success',
        isLive: true,
        hydrated: { sha: HYDRATED_SHA },
      }),
      [
        {
          ...envs[0]!,
          restore: { state: 'restored', restoreSha: HYDRATED_SHA, blockedDryShas: [] },
          restorePending: true,
        },
      ],
    );
    expect(container.textContent).not.toContain('Release the rollback');
  });

  it('hides the release command once the rollback is released', () => {
    render(
      makeCell([], {
        kind: 'live',
        health: 'success',
        isLive: true,
        hydrated: { sha: HYDRATED_SHA },
      }),
      [{ ...envs[0]!, restore: { state: 'released', restoreSha: HYDRATED_SHA } }],
    );
    expect(container.textContent).not.toContain('Release the rollback');
  });

  it('says the proposed commit is held by the RestoreActiveCommit', () => {
    render(
      makeCell([], {
        kind: 'in-flight',
        health: 'pending',
        isProposed: true,
        restoreActiveCommit: 'restore-staging',
        pullRequest: { id: '3020', url: 'https://github.com/org/repo/pull/3020', state: 'open' },
      }),
    );
    const badge = container.querySelector('.hp-drawer__kind--blocked-env');
    expect(badge?.textContent).toContain('PROPOSED');
    expect(container.querySelector('.hp-drawer__pr')?.textContent).toContain('3020');
  });

  it('labels the proposed commit BLOCKED when it is the one the RestoreActiveCommit blocked', () => {
    render(
      makeCell([], {
        kind: 'in-flight',
        health: 'pending',
        isProposed: true,
        restoreActiveCommit: 'restore-staging',
        blockedByRestoreActiveCommit: true,
      }),
    );
    const badge = container.querySelector('.hp-drawer__kind--blocked');
    expect(badge?.textContent).toContain('BLOCKED');
    expect(badge?.textContent).not.toContain('PROPOSED');
    expect(container.querySelector('.hp-drawer__kind--blocked-env')).toBeNull();
  });

  it('labels a superseded restore cell REPLACED in the badge and the environment list', () => {
    render(
      makeCell([], {
        kind: 'restored',
        health: 'success',
        hydrated: { sha: HYDRATED_SHA },
        restoredFrom: HYDRATED_SHA,
      }),
    );

    const badge = container.querySelector('.hp-drawer__kind');
    expect(badge?.textContent).toBe('REPLACED');
    expect(badge?.classList.contains('hp-drawer__kind--was-here')).toBe(true);
    const pill = container.querySelector('.hp-drawer__presence .cell__pill');
    expect(pill?.textContent).toBe('REPLACED');
    expect(pill?.classList.contains('cell__pill--was-here')).toBe(true);
    expect(container.querySelector('.hp-drawer__command')).toBeNull();
    expect(container.textContent).not.toContain('Restore this version');
    expect(container.textContent).not.toContain('Restored, not promoted');
  });

  it('hides the restore section for in-flight / proposed cells', () => {
    render(
      makeCell([], {
        kind: 'in-flight',
        health: 'pending',
        isProposed: true,
        hydrated: { sha: HYDRATED_SHA },
      }),
    );

    expect(container.querySelector('.hp-drawer__command')).toBeNull();
    expect(container.textContent).not.toContain('Restore this version');
  });
});

describe('cellKindLabel', () => {
  it('gives every kind a label, with compact forms for the empty kinds', () => {
    expect(cellKindLabel({ kind: 'live' })).toBe('LIVE');
    expect(cellKindLabel({ kind: 'in-flight', isProposed: true })).toBe('PROPOSED');
    expect(
      cellKindLabel({ kind: 'in-flight', isProposed: true, blockedByRestoreActiveCommit: true }),
    ).toBe('BLOCKED');
    expect(
      cellKindLabel({ kind: 'in-flight', isProposed: true, blockedByRestoreActiveCommit: false }),
    ).toBe('PROPOSED');
    expect(cellKindLabel({ kind: 'in-flight' })).toBe('PR OPEN');
    expect(cellKindLabel({ kind: 'was-here' })).toBe('REPLACED');
    expect(cellKindLabel({ kind: 'restored' })).toBe('REPLACED');
    expect(cellKindLabel({ kind: 'failed' })).toBe('FAILED');
    expect(cellKindLabel({ kind: 'no-op' })).toBe('NO-OP');
    expect(cellKindLabel({ kind: 'no-changes' })).toBe('NO CHANGES');
    expect(cellKindLabel({ kind: 'no-changes' }, true)).toBe('—');
    expect(cellKindLabel({ kind: 'unknown-history' })).toBe('HISTORY UNAVAILABLE');
    expect(cellKindLabel({ kind: 'unknown-history' }, true)).toBe('?');
  });
});
