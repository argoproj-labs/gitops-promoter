import type React from 'react';
import type { Check, CommitStatusManager } from '../../types/promotion';

export interface CommitStatusContext {
  check: Check;
  manager: CommitStatusManager;
}

export interface PluginSurface {
  header: React.FC<CommitStatusContext>;
  content?: React.FC<CommitStatusContext>;
}

export interface CommitStatusPlugin {
  cell?: PluginSurface;
  drawer?: PluginSurface;
}
