import type { Meta, StoryObj } from '@storybook/react-vite';
import React, { useMemo } from 'react';
import PromotionExplorer from '@lib/components/PromotionExplorer/PromotionExplorer';
import { commitStatusPlugins } from '@shared/components/plugins';
import type { CommitStatusContext, CommitStatusPlugin } from '@shared/components/plugins';
import type { components } from '@shared/types/generated/view.gen';
import type { PromotionStrategy } from '@shared/types/promotion';
import { mergeCommitStatusManagers } from '@shared/utils/PSData';

const MINUTE = 60_000;
const REPO = 'https://github.com/argoproj-labs/gitops-promoter';
const DEV = 'environments/dev';
const STAGING = 'environments/staging';
const PROD = 'environments/prod';
const TIMER_KEY = 'soak-timer';
const ARGOCD_KEY = 'argocd-health';

type Phase = 'success' | 'failure' | 'pending';

const COMMITS: Record<string, { subject: string; author: string; minutesAgo: number }> = {
  '5': {
    subject: 'feat: add retry budget to checkout client',
    author: 'Dana Whitfield <dana@example.com>',
    minutesAgo: 20,
  },
  '4': {
    subject: 'fix: resolve login redirect issue',
    author: 'Bob Smith <bob@example.com>',
    minutesAgo: 70,
  },
  '3': {
    subject: 'chore: upgrade dependencies to latest',
    author: 'Alice Chen <alice@example.com>',
    minutesAgo: 26 * 60,
  },
  '2': {
    subject: 'feat: add organization audit log',
    author: 'Priya Shah <priya@example.com>',
    minutesAgo: 50 * 60,
  },
  '1': {
    subject: 'fix: raise memory limit for worker pods',
    author: 'Bob Smith <bob@example.com>',
    minutesAgo: 74 * 60,
  },
};

const sha = (key: string) => key.repeat(40);
const hydratedSha = (key: string, branch: string) =>
  `${branch === DEV ? 'a' : branch === STAGING ? 'b' : 'c'}${sha(key).slice(1)}`;
const ago = (now: number, ms: number) => new Date(now - ms).toISOString();
const mergedAt = (now: number, key: string, envIdx: number) =>
  ago(now, (COMMITS[key].minutesAgo - (envIdx + 1) * 10) * MINUTE);

function dry(key: string, now: number) {
  const commit = COMMITS[key];
  return {
    sha: sha(key),
    subject: commit.subject,
    author: commit.author,
    commitTime: ago(now, commit.minutesAgo * MINUTE),
    repoURL: REPO,
  };
}

const status = (key: string, phase: Phase, description: string, url?: string) => ({
  key,
  phase,
  description,
  url,
});

const ciBuild = () =>
  status('ci/build', 'success', 'ci/build success', 'https://ci.example.com/checks/ci/build');

interface PluginEnv {
  branch: string;
  active: string;
  activeStatuses: ReturnType<typeof status>[];
  proposed?: string;
  proposedStatuses?: ReturnType<typeof status>[];
  history: string[];
}

function pluginStrategy(now: number): PromotionStrategy {
  const envs: PluginEnv[] = [
    {
      branch: DEV,
      active: '5',
      activeStatuses: [ciBuild(), status(ARGOCD_KEY, 'success', 'All applications are healthy')],
      history: ['5', '4', '3', '2', '1'],
    },
    {
      branch: STAGING,
      active: '4',
      activeStatuses: [
        ciBuild(),
        status(ARGOCD_KEY, 'pending', 'Waiting for applications to become healthy'),
      ],
      proposed: '5',
      proposedStatuses: [
        status(TIMER_KEY, 'pending', 'Waiting for the soak period to elapse'),
        status(
          'test/browser-suite',
          'pending',
          'Browser suite is running',
          'https://ci.example.com/checks/test/browser-suite',
        ),
      ],
      history: ['4', '3', '2', '1'],
    },
    {
      branch: PROD,
      active: '3',
      activeStatuses: [ciBuild(), status(ARGOCD_KEY, 'success', 'All applications are healthy')],
      proposed: '4',
      proposedStatuses: [
        status('change-window', 'success', 'Inside the approved change window'),
        status(
          'test/canary',
          'pending',
          'Canary analysis is running',
          'https://ci.example.com/checks/test/canary',
        ),
      ],
      history: ['3', '2', '1'],
    },
  ];

  const strategy = {
    metadata: { name: 'plugin-demo', namespace: 'default' },
    spec: { environments: envs.map((env) => ({ branch: env.branch })) },
    status: {
      environments: envs.map((env, envIdx) => ({
        branch: env.branch,
        active: {
          dry: dry(env.active, now),
          hydrated: { sha: hydratedSha(env.active, env.branch) },
          commitStatuses: env.activeStatuses,
        },
        proposed: env.proposed
          ? {
              dry: dry(env.proposed, now),
              hydrated: { sha: hydratedSha(env.proposed, env.branch) },
              commitStatuses: env.proposedStatuses ?? [],
            }
          : {},
        pullRequest: env.proposed
          ? { id: `${3000 + envIdx}`, url: `${REPO}/pull/${3000 + envIdx}`, state: 'open' }
          : undefined,
        history: env.history.map((key) => ({
          active: {
            dry: dry(key, now),
            hydrated: { sha: hydratedSha(key, env.branch) },
            commitStatuses: [ciBuild()],
          },
          pullRequest: {
            id: `${2000 + envIdx * 100 + Number(key)}`,
            url: `${REPO}/pull/${2000 + envIdx * 100 + Number(key)}`,
            state: 'merged',
            prMergeTime: mergedAt(now, key, envIdx),
          },
        })),
        lastHealthyDryShas: [],
      })),
    },
  } as unknown as PromotionStrategy;

  const timer: components['schemas']['TimedCommitStatus'] = {
    metadata: { name: 'soak-timer', namespace: 'default' },
    spec: {
      key: TIMER_KEY,
      promotionStrategyRef: { name: 'plugin-demo' },
      environments: [{ branch: STAGING, duration: '1h' }],
    },
    status: {
      environments: [
        {
          branch: STAGING,
          sha: hydratedSha('4', STAGING),
          commitTime: mergedAt(now, '4', 1),
          requiredDuration: '1h',
          atMostDurationRemaining: '10m',
          phase: 'pending',
        },
      ],
    },
  };

  const app = (environment: string, name: string, clusterName: string, phase: Phase) => ({
    environment,
    name,
    namespace: 'argocd',
    clusterName,
    phase,
    sha: hydratedSha(environment === DEV ? '5' : environment === STAGING ? '4' : '3', environment),
    lastTransitionTime: ago(now, 5 * MINUTE),
  });

  const argocd: components['schemas']['ArgoCDCommitStatus'] = {
    metadata: { name: 'argocd-health', namespace: 'default' },
    spec: { key: ARGOCD_KEY, promotionStrategyRef: { name: 'plugin-demo' } },
    status: {
      applicationsSelected: [
        app(DEV, 'checkout-api-dev', 'dev-us-west-2', 'success'),
        app(DEV, 'search-api-dev', 'dev-us-west-2', 'success'),
        app(DEV, 'payments-worker-dev', 'dev-us-west-2', 'success'),
        app(STAGING, 'checkout-api-staging', 'stg-us-west-2', 'success'),
        app(STAGING, 'search-api-staging', 'stg-us-west-2', 'pending'),
        app(STAGING, 'payments-worker-staging', 'stg-us-east-2', 'success'),
        app(PROD, 'checkout-api-prod', 'prd-us-west-2', 'success'),
        app(PROD, 'search-api-prod', 'prd-us-west-2', 'success'),
        app(PROD, 'payments-worker-prod', 'prd-us-east-2', 'success'),
      ],
    },
  };

  return mergeCommitStatusManagers(strategy, {
    timedCommitStatuses: [timer],
    argoCDCommitStatuses: [argocd],
  });
}

type ArgoCDCommitStatus = components['schemas']['ArgoCDCommitStatus'];

const APP_PHASE_LABEL: Record<string, string> = {
  success: 'Healthy',
  pending: 'Progressing',
  failure: 'Degraded',
};

const appsFor = ({ check, manager }: CommitStatusContext) =>
  ((manager as ArgoCDCommitStatus).status?.applicationsSelected ?? []).filter(
    (app) => app.environment === check.branch,
  );

const healthSummary = (context: CommitStatusContext) => {
  const apps = appsFor(context);
  const healthy = apps.filter((app) => app.phase === 'success').length;
  return `${healthy}/${apps.length} apps healthy`;
};

const AppHealthCellHeader: React.FC<CommitStatusContext> = (context) => (
  <>
    {context.check.name} <span style={{ fontWeight: 400 }}>{healthSummary(context)}</span>
  </>
);

const AppHealthDrawerHeader: React.FC<CommitStatusContext> = (context) => (
  <>
    <span className="hp-drawer__check-key">{context.check.name}</span>
    <span className="hp-drawer__check-desc">{healthSummary(context)}</span>
  </>
);

const AppHealthList: React.FC<CommitStatusContext> = (context) => (
  <ul style={{ listStyle: 'none', margin: 0, padding: 0 }}>
    {appsFor(context).map((app) => (
      <li
        key={`${app.clusterName}/${app.namespace}/${app.name}`}
        style={{ display: 'flex', justifyContent: 'space-between', gap: 8 }}
      >
        <span>{app.name}</span>
        <span style={{ whiteSpace: 'nowrap' }}>
          {app.clusterName || 'in-cluster'} · {APP_PHASE_LABEL[app.phase] ?? app.phase}
        </span>
      </li>
    ))}
  </ul>
);

const argoCDAppHealthPlugin: CommitStatusPlugin = {
  cell: { header: AppHealthCellHeader, content: AppHealthList },
  drawer: { header: AppHealthDrawerHeader, content: AppHealthList },
};

const PluginHistory: React.FC = () => {
  const strategy = useMemo(() => pluginStrategy(Date.now()), []);
  return (
    <div style={{ height: '100vh' }}>
      <PromotionExplorer strategy={strategy} namespace="default" fillViewport />
    </div>
  );
};

const meta: Meta = {
  title: 'Promotion Explorer/Plugins in cells',
  parameters: { layout: 'fullscreen' },
  render: () => <PluginHistory />,
};

export default meta;

type Story = StoryObj;

/** The staging in-flight cell carries a pending TimedCommitStatus gate beside generic checks. */
export const TimedGate: Story = {};

/** A story-local ArgoCDCommitStatus plugin summarizes app health in the cell and lists the apps behind the chevron. */
export const ExpandableCellContent: Story = {
  beforeEach: () => {
    const previous = commitStatusPlugins.ArgoCDCommitStatus;
    commitStatusPlugins.ArgoCDCommitStatus = argoCDAppHealthPlugin;
    return () => {
      commitStatusPlugins.ArgoCDCommitStatus = previous;
    };
  },
};
