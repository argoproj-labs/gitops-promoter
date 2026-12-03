import React from 'react';
import { FaTimesCircle, FaTimes, FaBan, FaArrowRight } from 'react-icons/fa';
import { GoBlocked, GoGitCommit, GoGitPullRequest } from 'react-icons/go';
import { FiChevronDown, FiChevronUp } from 'react-icons/fi';
import {
  timeAgo,
  formatDate,
  getCommitUrl,
  formatDuration,
  extractNameOnly,
  extractBodyPreTrailer,
} from '@shared/utils/util';
import { getChecks } from '@shared/utils/PSData';
import { PluginErrorBoundary, useCommitStatusPluginResolver } from '@shared/components/plugins';
import type { Check } from '@shared/types/promotion';
import type { ScmProviderSpec } from '@shared/types/view';
import type { CellState, CommitRow, EnvColumn, HealthKey } from '../types';
import {
  DRAWER_MIN_WIDTH,
  DRAWER_MAX_WIDTH,
  HEALTH_LABELS,
  cellKindLabel,
  displayKind,
} from '../presentation';
import { isEmptyCellKind, safeHttpUrl } from '../helpers';
import { buildRestoreActiveCommitApplyCommand, canShowRestoreCommand } from '../restoreCommand';
import { restoreBlockTooltip } from '@shared/utils/environments';
import Tooltip from '../Tooltip/Tooltip';
import { StatusIcon } from '../../StatusIcon';
import PluginModal from './PluginModal';

const CopyCommandButton: React.FC<{ command: string }> = ({ command }) => {
  const [copied, setCopied] = React.useState(false);

  const onCopy = React.useCallback(async () => {
    try {
      await navigator.clipboard.writeText(command);
      setCopied(true);
      window.setTimeout(() => setCopied(false), 1500);
    } catch {
      // Clipboard may be unavailable (insecure context / denied permission).
    }
  }, [command]);

  return (
    <button
      type="button"
      className="hp-drawer__copy"
      onClick={() => {
        void onCopy();
      }}
      aria-label={copied ? 'Copied' : 'Copy kubectl command'}
    >
      {copied ? 'Copied' : 'Copy'}
    </button>
  );
};

const DrawerChecks: React.FC<{ checks: Check[] }> = ({ checks }) => {
  const [expanded, setExpanded] = React.useState<Record<string, boolean>>({});
  const [modalCheck, setModalCheck] = React.useState<string | null>(null);
  const resolvePlugin = useCommitStatusPluginResolver();

  return (
    <ul className="hp-drawer__checks">
      {checks.map((check) => {
        const plugin = resolvePlugin(check.kind, check.manager);
        const surface = plugin?.drawer;
        const ModalBody = check.manager ? plugin?.modal : undefined;
        const manager = surface ? check.manager : undefined;
        const Header = manager ? surface?.header : undefined;
        const Content = manager ? surface?.content : undefined;
        const isExpanded = !!expanded[check.name];
        const panelId = `hp-drawer-check-panel-${check.name}`;
        const health: HealthKey = HEALTH_LABELS[check.status as HealthKey]
          ? (check.status as HealthKey)
          : 'unknown';
        const genericHeader = (
          <>
            <span className="hp-sr-only">{HEALTH_LABELS[health]}: </span>
            <span className="hp-drawer__check-key">{check.name}</span>
            {check.description && (
              <span className="hp-drawer__check-desc">{check.description}</span>
            )}
            {safeHttpUrl(check.url) && (
              <a
                href={safeHttpUrl(check.url)}
                target="_blank"
                rel="noopener noreferrer"
                className="hp-drawer__check-link"
                aria-label={`View details for ${check.name}, opens in new tab`}
              >
                View details
              </a>
            )}
          </>
        );

        return (
          <li key={check.name} className="hp-drawer__check-item">
            <div className={`hp-drawer__check hp-drawer__check--${check.status}`}>
              <span className="hp-drawer__check-icon" aria-hidden="true">
                <StatusIcon phase={health} type="status" />
              </span>
              {Content && (
                <button
                  type="button"
                  className="hp-drawer__check-toggle"
                  aria-expanded={isExpanded}
                  aria-controls={panelId}
                  onClick={() =>
                    setExpanded((prev) => ({ ...prev, [check.name]: !prev[check.name] }))
                  }
                >
                  <span className="hp-sr-only">
                    {isExpanded ? 'Hide details for ' : 'Show details for '}
                    {check.name}
                  </span>
                  {isExpanded ? (
                    <FiChevronUp aria-hidden="true" />
                  ) : (
                    <FiChevronDown aria-hidden="true" />
                  )}
                </button>
              )}
              {Header && manager ? (
                <PluginErrorBoundary fallback={genericHeader}>
                  <Header check={check} manager={manager} />
                </PluginErrorBoundary>
              ) : (
                genericHeader
              )}
              {ModalBody && (
                <button
                  type="button"
                  className="hp-drawer__check-modal"
                  aria-haspopup="dialog"
                  onClick={() => setModalCheck(check.name)}
                >
                  More
                  <span className="hp-sr-only"> about {check.name}</span>
                </button>
              )}
            </div>
            {Content && manager && (
              <div id={panelId} className="hp-drawer__check-panel" hidden={!isExpanded}>
                <PluginErrorBoundary fallback={null}>
                  <Content check={check} manager={manager} />
                </PluginErrorBoundary>
              </div>
            )}
            {ModalBody && check.manager && modalCheck === check.name && (
              <PluginModal title={check.name} onClose={() => setModalCheck(null)}>
                <PluginErrorBoundary fallback={null}>
                  <ModalBody check={check} manager={check.manager} />
                </PluginErrorBoundary>
              </PluginModal>
            )}
          </li>
        );
      })}
    </ul>
  );
};

const DetailDrawer: React.FC<{
  row: CommitRow | null;
  cell: CellState | null;
  branch: string | null;
  namespace?: string;
  promotionStrategyName?: string;
  envs: EnvColumn[];
  rowsById: Map<string, CommitRow>;
  scmProvider?: ScmProviderSpec;
  width: number;
  isResizing: boolean;
  onResizeStart: (e: React.PointerEvent) => void;
  onResizeReset: () => void;
  onResizeTo: (width: number) => void;
  onClose: () => void;
  onJumpToRow: (id: string) => void;
  onSelectCell: (branch: string) => void;
}> = ({
  row,
  cell,
  branch,
  namespace,
  promotionStrategyName,
  envs,
  rowsById,
  scmProvider,
  width,
  isResizing,
  onResizeStart,
  onResizeReset,
  onResizeTo,
  onClose,
  onJumpToRow,
  onSelectCell,
}) => {
  if (!row || !cell || !branch) {
    return (
      <aside className="hp-drawer">
        <div className="hp-drawer__prompt">
          <p>Select a cell to see what happened to a commit in that environment.</p>
        </div>
      </aside>
    );
  }

  const exact = cell.at ? formatDate(cell.at) : '';
  const ago = cell.at ? timeAgo(cell.at) : '';
  const failingChecks = cell.commitStatuses.filter((s) => s.phase === 'failure');
  const passingChecks = cell.commitStatuses.filter((s) => s.phase === 'success');
  const pendingChecks = cell.commitStatuses.filter((s) => s.phase === 'pending');
  const checks = getChecks([...failingChecks, ...pendingChecks, ...passingChecks], branch);

  const checksLabel = cell.isProposed ? 'Proposed' : 'Active';

  const hydrated = cell.hydrated;
  const hydratedRepoURL = hydrated?.repoURL || cell.commit?.repoURL || row.repoUrl || '';
  const hydratedRepoName = hydratedRepoURL
    ? hydratedRepoURL
        .replace(/\.git$/, '')
        .split('/')
        .pop()
    : undefined;
  const refs = cell.references ?? [];

  const [prId, prUrl] = cell.restoreActiveCommit
    ? [cell.pullRequest?.id, cell.pullRequest?.url]
    : cell.pullRequest?.id && cell.pullRequest.url
      ? [cell.pullRequest.id, cell.pullRequest.url]
      : [row.prId, row.prUrl];

  const safePrUrl = safeHttpUrl(prUrl);
  const dryCommitUrl = safeHttpUrl(getCommitUrl(row.repoUrl, row.dryShaFull, scmProvider));
  const hydratedCommitUrl = hydrated?.sha
    ? safeHttpUrl(getCommitUrl(hydratedRepoURL, hydrated.sha, scmProvider))
    : undefined;

  const env = envs.find((e) => e.branch === branch);
  const showRestore = canShowRestoreCommand(cell);
  const restoreCommand =
    showRestore && hydrated?.sha && namespace && promotionStrategyName
      ? buildRestoreActiveCommitApplyCommand({
          namespace,
          promotionStrategyName,
          instanceId: env?.instanceId,
          branch,
          sha: hydrated.sha,
        })
      : null;

  const kindBadge = (
    <span
      className={`hp-drawer__kind hp-drawer__kind--${displayKind(cell.kind)}${
        cell.blockedByRestoreActiveCommit
          ? ' hp-drawer__kind--blocked'
          : cell.restoreActiveCommit
            ? ' hp-drawer__kind--blocked-env'
            : ''
      }${cell.restoredFrom ? ' hp-drawer__kind--restore' : ''}`}
    >
      {cell.restoreActiveCommit && !cell.blockedByRestoreActiveCommit && (
        <GoBlocked className="hp-drawer__kind__stop" aria-hidden="true" />
      )}
      {cellKindLabel(cell)}
    </span>
  );

  return (
    <aside
      className={`hp-drawer hp-drawer--open ${isResizing ? 'hp-drawer--resizing' : ''}`}
      style={{ width, minWidth: width }}
    >
      <div
        className="hp-drawer__resizer"
        role="separator"
        aria-orientation="vertical"
        aria-label="Resize details panel"
        aria-valuenow={Math.round(width)}
        aria-valuemin={DRAWER_MIN_WIDTH}
        aria-valuemax={DRAWER_MAX_WIDTH}
        tabIndex={0}
        onPointerDown={onResizeStart}
        onDoubleClick={onResizeReset}
        onKeyDown={(e) => {
          if (e.key === 'ArrowLeft' || e.key === 'ArrowRight') {
            e.preventDefault();
            const step = e.shiftKey ? 48 : 16;
            const dir = e.key === 'ArrowLeft' ? 1 : -1;
            onResizeTo(Math.min(DRAWER_MAX_WIDTH, Math.max(DRAWER_MIN_WIDTH, width + dir * step)));
          } else if (e.key === 'Home') {
            e.preventDefault();
            onResizeReset();
          }
        }}
      >
        <span className="hp-drawer__resizer-grip" aria-hidden="true" />
      </div>
      <button
        type="button"
        className="hp-drawer__close"
        onClick={onClose}
        aria-label="Close details"
      >
        <FaTimes aria-hidden="true" />
      </button>

      <div className="hp-drawer__scroll">
        <div className="hp-drawer__header">
          <div className="hp-drawer__badges">
            {cell.restoreActiveCommit ? (
              <Tooltip
                label={restoreBlockTooltip(
                  cell.restoreActiveCommit,
                  !!cell.blockedByRestoreActiveCommit,
                )}
              >
                {kindBadge}
              </Tooltip>
            ) : (
              kindBadge
            )}
            <span className="hp-drawer__branch">{branch}</span>
          </div>
          <h2 className="hp-drawer__subject">{row.subject}</h2>
          <div className="hp-drawer__meta">
            <span className="hp-drawer__author">{row.author}</span>
            <span className="hp-drawer__sep">·</span>
            {dryCommitUrl ? (
              <Tooltip label="Dry commit">
                <a
                  href={dryCommitUrl}
                  target="_blank"
                  rel="noreferrer"
                  className="hp-drawer__sha"
                  aria-label={`Dry commit ${row.dryShaShort}, opens in new tab`}
                >
                  {row.dryShaShort}
                </a>
              </Tooltip>
            ) : (
              <Tooltip label="Dry commit">
                <span className="hp-drawer__sha">{row.dryShaShort}</span>
              </Tooltip>
            )}
            {prId && prUrl && (
              <>
                <span className="hp-drawer__sep" aria-hidden="true">
                  ·
                </span>
                {safePrUrl ? (
                  <a
                    href={safePrUrl}
                    target="_blank"
                    rel="noreferrer"
                    className="hp-drawer__pr"
                    aria-label={`Pull request #${prId}, opens in new tab`}
                  >
                    <GoGitPullRequest aria-hidden="true" /> #{prId}
                  </a>
                ) : (
                  <span className="hp-drawer__pr">
                    <GoGitPullRequest aria-hidden="true" /> #{prId}
                  </span>
                )}
              </>
            )}
            {ago && (
              <>
                <span className="hp-drawer__sep">·</span>
                <Tooltip label={exact}>
                  <span>{ago}</span>
                </Tooltip>
              </>
            )}
            {cell.kind === 'was-here' && cell.liveDurationMs != null && (
              <>
                <span className="hp-drawer__sep">·</span>
                <span>live for {formatDuration(cell.liveDurationMs)}</span>
              </>
            )}
          </div>
          {cell.restoredFrom && cell.restoreUnblockedAt && (
            <div className="hp-drawer__meta">
              <Tooltip label={formatDate(cell.restoreUnblockedAt)}>
                <span>Promotion resumed {timeAgo(cell.restoreUnblockedAt)}</span>
              </Tooltip>
            </div>
          )}
          {hydrated?.sha && (
            <div className="hp-drawer__deployed">
              Deployed as{' '}
              {hydratedCommitUrl ? (
                <Tooltip label="Hydrated commit">
                  <a
                    href={hydratedCommitUrl}
                    target="_blank"
                    rel="noreferrer"
                    className="hp-drawer__deployed-sha"
                    aria-label={`Hydrated commit ${hydrated.sha.slice(0, 7)}, opens in new tab`}
                  >
                    {hydrated.sha.slice(0, 7)}
                  </a>
                </Tooltip>
              ) : (
                <Tooltip label="Hydrated commit">
                  <span className="hp-drawer__deployed-sha">{hydrated.sha.slice(0, 7)}</span>
                </Tooltip>
              )}
              {hydratedRepoName && (
                <span className="hp-drawer__deployed-repo"> ({hydratedRepoName})</span>
              )}
            </div>
          )}
        </div>

        {refs.length > 0 && (
          <div className="hp-drawer__section">
            <h3>{refs.length === 1 ? 'App commit' : `App commits (${refs.length})`}</h3>
            <ul className="hp-drawer__refs">
              {refs.map((ref, i) => {
                const body = ref.body ? extractBodyPreTrailer(ref.body) : '';
                const refUrl = safeHttpUrl(ref.url);
                return (
                  <li key={ref.sha ?? i} className="hp-drawer__ref">
                    <div className="hp-drawer__ref-subject">
                      {(ref.subject ?? '').trim() || '(no subject)'}
                    </div>
                    <div className="hp-drawer__ref-meta">
                      <span className="hp-drawer__ref-author">
                        {ref.author ? extractNameOnly(ref.author) : '—'}
                      </span>
                      {ref.sha && (
                        <>
                          <span className="hp-drawer__sep" aria-hidden="true">
                            ·
                          </span>
                          {refUrl ? (
                            <a
                              href={refUrl}
                              target="_blank"
                              rel="noreferrer"
                              className="hp-drawer__ref-sha"
                              aria-label={`App commit ${ref.sha.slice(0, 7)}, opens in new tab`}
                            >
                              <GoGitCommit aria-hidden="true" /> {ref.sha.slice(0, 7)}
                            </a>
                          ) : (
                            <span className="hp-drawer__ref-sha">
                              <GoGitCommit aria-hidden="true" /> {ref.sha.slice(0, 7)}
                            </span>
                          )}
                        </>
                      )}
                    </div>
                    {body && <pre className="hp-drawer__ref-body">{body}</pre>}
                  </li>
                );
              })}
            </ul>
          </div>
        )}

        {cell.kind === 'no-op' && cell.noopNote && (
          <div className="hp-drawer__section hp-drawer__section--muted">
            <h3>Why it's a no-op</h3>
            <p>{cell.noopNote}</p>
          </div>
        )}

        {cell.commitStatuses.length > 0 && (
          <div className="hp-drawer__section">
            <h3>Checks</h3>
            <p className="hp-drawer__checks-group-label">{checksLabel}</p>
            <DrawerChecks checks={checks} />
          </div>
        )}

        {row.body && (
          <div className="hp-drawer__section">
            <h3>Commit message</h3>
            <pre className="hp-drawer__body">{row.body}</pre>
          </div>
        )}

        <div className="hp-drawer__section">
          <h3>This commit across environments</h3>
          <ul className="hp-drawer__presence">
            {envs.map((e) => {
              const c = row.cells[e.branch];
              const isHere = e.branch === branch;
              const selectable = !isHere && !isEmptyCellKind(c.kind);
              const pillKind = displayKind(c.kind);
              const pill = (
                <span
                  className={`cell__pill cell__pill--${pillKind}${
                    c.blockedByRestoreActiveCommit
                      ? ' cell__pill--blocked'
                      : c.restoreActiveCommit
                        ? ' cell__pill--blocked-env'
                        : ''
                  }`}
                >
                  {pillKind === 'failed' && <FaTimesCircle aria-hidden="true" />}
                  {pillKind === 'no-op' && <FaBan aria-hidden="true" />}
                  {(pillKind === 'failed' || pillKind === 'no-op') && ' '}
                  {c.restoreActiveCommit && !c.blockedByRestoreActiveCommit && (
                    <GoBlocked className="cell__pill__stop" aria-hidden="true" />
                  )}
                  {cellKindLabel(c, true)}
                </span>
              );
              const inner = (
                <>
                  <span className="hp-drawer__presence-branch">{e.branch}</span>
                  {c.restoreActiveCommit ? (
                    <Tooltip
                      label={restoreBlockTooltip(
                        c.restoreActiveCommit,
                        !!c.blockedByRestoreActiveCommit,
                      )}
                    >
                      {pill}
                    </Tooltip>
                  ) : (
                    pill
                  )}
                  {c.at && (
                    <Tooltip label={formatDate(c.at)}>
                      <span className="hp-drawer__presence-time">{timeAgo(c.at)}</span>
                    </Tooltip>
                  )}
                </>
              );
              const className = [
                'hp-drawer__presence-item',
                `hp-drawer__presence-item--${c.kind}`,
                isHere ? 'hp-drawer__presence-item--current' : '',
                selectable ? 'hp-drawer__presence-item--selectable' : '',
              ].join(' ');
              return (
                <li key={e.branch}>
                  {selectable ? (
                    <button
                      type="button"
                      className={className}
                      onClick={() => onSelectCell(e.branch)}
                      aria-label={`View ${e.branch} details for this commit`}
                    >
                      {inner}
                    </button>
                  ) : (
                    <div className={className} aria-current={isHere ? 'true' : undefined}>
                      {inner}
                    </div>
                  )}
                </li>
              );
            })}
          </ul>
        </div>

        {cell.kind === 'was-here' && cell.supersededById && rowsById.get(cell.supersededById) && (
          <div className="hp-drawer__section">
            <h3>Replaced by</h3>
            <button
              type="button"
              className="hp-drawer__replaced"
              onClick={() => onJumpToRow(cell.supersededById!)}
            >
              <FaArrowRight aria-hidden="true" />
              <span>{rowsById.get(cell.supersededById)!.subject}</span>
            </button>
          </div>
        )}

        {restoreCommand && (
          <div className="hp-drawer__section">
            <div className="hp-drawer__restore-header">
              <h3>Restore this version on {branch}</h3>
              <CopyCommandButton command={restoreCommand} />
            </div>
            <pre className="hp-drawer__command">{restoreCommand}</pre>
          </div>
        )}
      </div>
    </aside>
  );
};

export default DetailDrawer;
