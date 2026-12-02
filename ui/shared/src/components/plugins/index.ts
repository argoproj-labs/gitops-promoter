import { useEffect, useState } from 'react';
import type { CommitStatusManagerKind } from '../../types/promotion';
import type { CommitStatusPlugin } from './types';
import TimedCommitStatus from './TimedCommitStatus/TimedCommitStatus';

export const commitStatusPlugins: Partial<Record<CommitStatusManagerKind, CommitStatusPlugin>> = {
  TimedCommitStatus,
};

const listeners = new Set<() => void>();

export function registerCommitStatusPlugin(
  plugin: CommitStatusPlugin,
  kind: CommitStatusManagerKind,
): void {
  commitStatusPlugins[kind] = plugin;
  listeners.forEach((notify) => notify());
}

export function useCommitStatusPlugins(): typeof commitStatusPlugins {
  const [, setVersion] = useState(0);
  useEffect(() => {
    const notify = () => setVersion((v) => v + 1);
    listeners.add(notify);
    return () => {
      listeners.delete(notify);
    };
  }, []);
  return commitStatusPlugins;
}

export { PluginErrorBoundary } from './PluginErrorBoundary';
export type {
  CommitStatusContext,
  CommitStatusPlugin,
  PluginSurface,
  PromoterPluginsAPI,
} from './types';
