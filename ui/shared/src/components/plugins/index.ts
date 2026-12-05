import type { CommitStatusManagerKind } from '../../types/promotion';
import type { CommitStatusPlugin } from './types';
import TimedCommitStatus from './TimedCommitStatus/TimedCommitStatus';

export const commitStatusPlugins: Partial<Record<CommitStatusManagerKind, CommitStatusPlugin>> = {
  TimedCommitStatus,
};

export type { CommitStatusContext, CommitStatusPlugin, PluginSurface } from './types';
