import { afterEach, describe, it, expect } from 'vitest';
import {
  UI_PLUGIN_ANNOTATION,
  commitStatusPlugins,
  registerCommitStatusPlugin,
  resolveCommitStatusPlugin,
} from './index';
import type { CommitStatusPlugin } from './index';
import type { CommitStatusManager } from '../../types/promotion';

const GROUP = 'promoter.argoproj.io';
const VERSION = 'v1alpha1';

const manager = (kind: string, annotation?: string): CommitStatusManager =>
  ({
    apiVersion: `${GROUP}/${VERSION}`,
    kind,
    metadata: {
      name: 'm',
      annotations: annotation ? { [UI_PLUGIN_ANNOTATION]: annotation } : undefined,
    },
  }) as CommitStatusManager;

const plugin = (): CommitStatusPlugin => ({ cell: { header: () => null } });

describe('commitStatusPlugins', () => {
  it('has a plugin registered for TimedCommitStatus', () => {
    expect(commitStatusPlugins['TimedCommitStatus']).toBeDefined();
    expect(typeof commitStatusPlugins['TimedCommitStatus']?.drawer?.header).toBe('function');
    expect(typeof commitStatusPlugins['TimedCommitStatus']?.cell?.header).toBe('function');
  });

  it('has no plugin registered for ArgoCDCommitStatus', () => {
    expect(commitStatusPlugins['ArgoCDCommitStatus']).toBeUndefined();
  });
});

describe('resolveCommitStatusPlugin', () => {
  const cleanups: (() => void)[] = [];
  const register = (p: CommitStatusPlugin, kind: string, annotation?: string) =>
    cleanups.push(
      registerCommitStatusPlugin(p, { group: GROUP, version: VERSION, kind, annotation }),
    );
  afterEach(() => cleanups.splice(0).forEach((cleanup) => cleanup()));

  it('returns nothing without a kind or manager', () => {
    expect(resolveCommitStatusPlugin(undefined, manager('TimedCommitStatus'))).toBeUndefined();
    expect(resolveCommitStatusPlugin('TimedCommitStatus', undefined)).toBeUndefined();
  });

  it('falls back to the built-in plugin for the kind', () => {
    expect(resolveCommitStatusPlugin('TimedCommitStatus', manager('TimedCommitStatus'))).toBe(
      commitStatusPlugins.TimedCommitStatus,
    );
    expect(
      resolveCommitStatusPlugin('ArgoCDCommitStatus', manager('ArgoCDCommitStatus')),
    ).toBeUndefined();
  });

  it('prefers a GVK registration over the built-in plugin', () => {
    const gvk = plugin();
    register(gvk, 'TimedCommitStatus');
    expect(resolveCommitStatusPlugin('TimedCommitStatus', manager('TimedCommitStatus'))).toBe(gvk);
  });

  it('prefers an annotation registration over a GVK registration', () => {
    const gvk = plugin();
    const annotated = plugin();
    register(gvk, 'WebRequestCommitStatus');
    register(annotated, 'WebRequestCommitStatus', 'change-management');

    expect(
      resolveCommitStatusPlugin(
        'WebRequestCommitStatus',
        manager('WebRequestCommitStatus', 'change-management'),
      ),
    ).toBe(annotated);
    expect(
      resolveCommitStatusPlugin('WebRequestCommitStatus', manager('WebRequestCommitStatus')),
    ).toBe(gvk);
  });

  it('falls through when no registration matches the annotation', () => {
    const gvk = plugin();
    register(gvk, 'WebRequestCommitStatus');
    register(plugin(), 'WebRequestCommitStatus', 'other');

    expect(
      resolveCommitStatusPlugin(
        'WebRequestCommitStatus',
        manager('WebRequestCommitStatus', 'change-management'),
      ),
    ).toBe(gvk);
  });

  it('lets an annotation registration override a built-in plugin', () => {
    const annotated = plugin();
    register(annotated, 'TimedCommitStatus', 'compact');
    expect(
      resolveCommitStatusPlugin('TimedCommitStatus', manager('TimedCommitStatus', 'compact')),
    ).toBe(annotated);
    expect(resolveCommitStatusPlugin('TimedCommitStatus', manager('TimedCommitStatus'))).toBe(
      commitStatusPlugins.TimedCommitStatus,
    );
  });

  it('does not match a registration for a different group or version', () => {
    cleanups.push(
      registerCommitStatusPlugin(plugin(), {
        group: 'example.com',
        version: VERSION,
        kind: 'ArgoCDCommitStatus',
      }),
      registerCommitStatusPlugin(plugin(), {
        group: GROUP,
        version: 'v1',
        kind: 'ArgoCDCommitStatus',
      }),
    );
    expect(
      resolveCommitStatusPlugin('ArgoCDCommitStatus', manager('ArgoCDCommitStatus')),
    ).toBeUndefined();
  });

  it('assumes the promoter group and version when the manager has no apiVersion', () => {
    const gvk = plugin();
    register(gvk, 'GitCommitStatus');
    expect(
      resolveCommitStatusPlugin('GitCommitStatus', { metadata: {} } as CommitStatusManager),
    ).toBe(gvk);
  });

  it('stops matching once unregistered', () => {
    const gvk = plugin();
    registerCommitStatusPlugin(gvk, { group: GROUP, version: VERSION, kind: 'GitCommitStatus' })();
    expect(
      resolveCommitStatusPlugin('GitCommitStatus', manager('GitCommitStatus')),
    ).toBeUndefined();
  });
});
