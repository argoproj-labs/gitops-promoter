import { describe, it, expect } from 'vitest';
import { commitStatusPlugins, registerCommitStatusPlugin } from './index';

describe('commitStatusPlugins', () => {
  it('has a plugin registered for TimedCommitStatus', () => {
    expect(commitStatusPlugins['TimedCommitStatus']).toBeDefined();
    expect(typeof commitStatusPlugins['TimedCommitStatus']?.drawer?.header).toBe('function');
    expect(typeof commitStatusPlugins['TimedCommitStatus']?.cell?.header).toBe('function');
  });

  it('has no plugin registered for ArgoCDCommitStatus', () => {
    expect(commitStatusPlugins['ArgoCDCommitStatus']).toBeUndefined();
  });

  it('lets a registration add or override a plugin for a kind', () => {
    const previous = commitStatusPlugins.TimedCommitStatus;
    const plugin = { cell: { header: () => null } };
    registerCommitStatusPlugin(plugin, 'TimedCommitStatus');
    expect(commitStatusPlugins.TimedCommitStatus).toBe(plugin);
    registerCommitStatusPlugin(previous!, 'TimedCommitStatus');
  });
});
