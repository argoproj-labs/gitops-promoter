import { useSyncExternalStore } from 'react';
import type { CommitStatusManager, CommitStatusManagerKind } from '../../types/promotion';
import type { CommitStatusPlugin, PluginTarget } from './types';
import TimedCommitStatus from './TimedCommitStatus/TimedCommitStatus';

export const UI_PLUGIN_ANNOTATION = 'promoter.argoproj.io/ui-plugin';

const PROMOTER_API_VERSION = 'promoter.argoproj.io/v1alpha1';

export const commitStatusPlugins: Partial<Record<CommitStatusManagerKind, CommitStatusPlugin>> = {
  TimedCommitStatus,
};

const registered = new Map<string, CommitStatusPlugin>();
const listeners = new Set<() => void>();

const targetKey = ({ group, version, kind, annotation }: PluginTarget) =>
  JSON.stringify([group, version, kind, annotation ?? null]);

let registryVersion = 0;

const notifyAll = () => {
  registryVersion++;
  listeners.forEach((notify) => notify());
};

const subscribe = (listener: () => void) => {
  listeners.add(listener);
  return () => {
    listeners.delete(listener);
  };
};

const getRegistryVersion = () => registryVersion;

export function registerCommitStatusPlugin(
  plugin: CommitStatusPlugin,
  target: PluginTarget,
): () => void {
  const key = targetKey(target);
  registered.set(key, plugin);
  notifyAll();
  return () => {
    if (registered.get(key) === plugin) {
      registered.delete(key);
      notifyAll();
    }
  };
}

export function resolveCommitStatusPlugin(
  kind: CommitStatusManagerKind | undefined,
  manager: CommitStatusManager | undefined,
): CommitStatusPlugin | undefined {
  if (!kind || !manager) return undefined;
  const [group, version] = (manager.apiVersion ?? PROMOTER_API_VERSION).split('/');
  const gvk = { group, version, kind: manager.kind ?? kind };
  const annotation = manager.metadata?.annotations?.[UI_PLUGIN_ANNOTATION];
  return (
    (annotation ? registered.get(targetKey({ ...gvk, annotation })) : undefined) ??
    registered.get(targetKey(gvk)) ??
    commitStatusPlugins[kind]
  );
}

export function useCommitStatusPluginResolver(): typeof resolveCommitStatusPlugin {
  useSyncExternalStore(subscribe, getRegistryVersion);
  return resolveCommitStatusPlugin;
}

export { PluginErrorBoundary } from './PluginErrorBoundary';
export type {
  CommitStatusContext,
  CommitStatusPlugin,
  PluginSurface,
  PluginTarget,
  PromoterPluginsAPI,
} from './types';
