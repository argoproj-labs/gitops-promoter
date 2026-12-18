import React from 'react';
import { act, render, screen } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import CellChecks from '@lib/components/PromotionExplorer/FlowCell/CellChecks';
import { registerCommitStatusPlugin, UI_PLUGIN_ANNOTATION } from '@shared/components/plugins';
import type { EnrichedBranchCommitStatus } from '@shared/types/promotion';

const target = {
  group: 'promoter.argoproj.io',
  version: 'v1alpha1',
  kind: 'ArgoCDCommitStatus',
  annotation: 'boundary-test',
};

function makeStatus(phase: string): EnrichedBranchCommitStatus {
  return {
    key: 'argocd-health',
    phase,
    kind: 'ArgoCDCommitStatus',
    manager: {
      apiVersion: 'promoter.argoproj.io/v1alpha1',
      kind: 'ArgoCDCommitStatus',
      metadata: { name: 'health', annotations: { [UI_PLUGIN_ANNOTATION]: 'boundary-test' } },
    },
  } as EnrichedBranchCommitStatus;
}

const Broken: React.FC = () => {
  throw new Error('plugin failed');
};

describe('PluginErrorBoundary in cell checks', () => {
  const unregister: Array<() => void> = [];

  beforeEach(() => {
    vi.spyOn(console, 'error').mockImplementation(() => {});
  });

  afterEach(() => {
    unregister.splice(0).forEach((fn) => fn());
    vi.restoreAllMocks();
  });

  it('clears the fallback when a fixed plugin is registered', () => {
    unregister.push(registerCommitStatusPlugin({ cell: { header: Broken } }, target));
    render(<CellChecks statuses={[makeStatus('success')]} branch="environments/dev" />);
    expect(screen.getByText('argocd-health')).toBeInTheDocument();

    act(() => {
      unregister.push(
        registerCommitStatusPlugin({ cell: { header: () => <span>fixed header</span> } }, target),
      );
    });

    expect(screen.getByText('fixed header')).toBeInTheDocument();
    expect(screen.queryByText('argocd-health')).not.toBeInTheDocument();
  });

  it('retries the plugin when the status data changes', () => {
    let fail = true;
    const Flaky: React.FC = () => {
      if (fail) throw new Error('transient');
      return <span>recovered header</span>;
    };
    unregister.push(registerCommitStatusPlugin({ cell: { header: Flaky } }, target));
    const { rerender } = render(
      <CellChecks statuses={[makeStatus('pending')]} branch="environments/dev" />,
    );
    expect(screen.getByText('argocd-health')).toBeInTheDocument();

    fail = false;
    rerender(<CellChecks statuses={[makeStatus('success')]} branch="environments/dev" />);

    expect(screen.getByText('recovered header')).toBeInTheDocument();
  });
});
