import type { Meta, StoryObj } from '@storybook/react-vite';
import React from 'react';
import { CommitBlock } from '@lib/components/PromotionExplorer/CommitBlock';
import {
  CANDIDATES,
  FAMILIES,
  MERGE_FAMILIES,
  PrLinkIcon as GoGitMerge,
  type Candidate,
  type Concept,
  type Family,
} from '@lib/components/icons/conceptIconCandidates';
import '@lib/components/PromotionExplorer/index.scss';

const SIZES = [9, 11, 14, 16, 24];
const INK = '#1f2d35';
const MUTED = '#586773';

const page: React.CSSProperties = {
  padding: 24,
  fontFamily: 'Inter, system-ui, sans-serif',
  color: INK,
  background: '#fff',
};
const h2: React.CSSProperties = { fontSize: 15, margin: '28px 0 8px' };
const th: React.CSSProperties = {
  textAlign: 'left',
  fontSize: 10,
  fontWeight: 700,
  textTransform: 'uppercase',
  letterSpacing: '0.05em',
  color: MUTED,
  padding: '4px 12px 4px 0',
};
const td: React.CSSProperties = {
  padding: '6px 12px 6px 0',
  borderTop: '1px solid #e3e8ec',
  verticalAlign: 'middle',
  fontSize: 12,
};

const PILL: Record<Concept, { cls: string; text: string }> = {
  dry: { cls: 'cell__pill cell__pill--was-here', text: 'DRY' },
  active: { cls: 'cell__pill cell__pill--live', text: 'LIVE' },
  proposed: { cls: 'cell__pill cell__pill--in-flight', text: 'PROPOSED' },
};

const CandidateRow: React.FC<{ concept: Concept; c: Candidate }> = ({ concept, c }) => (
  <tr>
    <td style={td}>
      <div style={{ fontWeight: 600 }}>{c.label}</div>
      <div style={{ fontSize: 10, color: MUTED }}>
        {c.source}
        {c.note ? ` · ${c.note}` : ''}
      </div>
    </td>
    {SIZES.map((s) => (
      <td key={s} style={td}>
        <c.Icon style={{ fontSize: s, display: 'block' }} />
      </td>
    ))}
    <td style={td}>
      <span className={PILL[concept].cls}>
        <c.Icon /> {PILL[concept].text}
      </span>
    </td>
  </tr>
);

const ConceptTable: React.FC<{ concept: Concept; title: string }> = ({ concept, title }) => (
  <>
    <h2 style={h2}>{title}</h2>
    <table style={{ borderCollapse: 'collapse' }}>
      <thead>
        <tr>
          <th style={th}>Candidate</th>
          {SIZES.map((s) => (
            <th key={s} style={th}>
              {s}px
            </th>
          ))}
          <th style={th}>In a 9px pill</th>
        </tr>
      </thead>
      <tbody>
        {CANDIDATES[concept].map((c) => (
          <CandidateRow key={c.id} concept={concept} c={c} />
        ))}
      </tbody>
    </table>
  </>
);

const inline: React.CSSProperties = { display: 'inline-flex', alignItems: 'center', gap: 4 };

/** The family's icons dropped into copies of the real explorer markup (same classes). */
const FamilyInContext: React.FC<{ f: Family }> = ({ f }) => (
  <div style={{ marginBottom: 20 }}>
    <div style={{ fontSize: 12, fontWeight: 700, marginBottom: 6 }}>{f.label}</div>
    <div style={{ display: 'flex', gap: 16, alignItems: 'flex-start', flexWrap: 'wrap' }}>
      <div style={{ width: 280 }}>
        <CommitBlock
          icon={
            <span className="hp-commit__icon-wrap" title="Dry commit">
              <f.dry className="hp-commit__icon" />
            </span>
          }
          chip={<span className="hp-commit__sha">a1b2c3d</span>}
          title="Bump image to v1.4.2"
          author={<span className="hp-commit__author">Jane Doe</span>}
          time={<span className="hp-commit__time">5m ago</span>}
        />
      </div>
      {(
        [
          ['active', 'cell cell--live', 'cell__pill cell__pill--live', 'LIVE', f.active],
          [
            'proposed',
            'cell cell--in-flight',
            'cell__pill cell__pill--in-flight',
            'PROPOSED',
            f.proposed,
          ],
        ] as const
      ).map(([key, cellCls, pillCls, text, Icon]) => (
        <div key={key} className={cellCls} style={{ width: 200, cursor: 'default' }}>
          <div className="cell__head">
            <span className={pillCls}>
              <Icon /> {text}
            </span>
            <div className="cell__hydrated">
              <span className="cell__sha" style={inline}>
                <Icon style={{ fontSize: 9 }} />
                9f8e7d6
              </span>
              {key === 'proposed' && (
                <span className="cell__pr">
                  <GoGitMerge aria-hidden="true" />
                  #42
                </span>
              )}
            </div>
          </div>
        </div>
      ))}
      <div style={{ display: 'flex', flexDirection: 'column', gap: 8 }}>
        <div className="hp-drawer__meta">
          <span className="hp-drawer__kind hp-drawer__kind--in-flight" style={inline}>
            <f.proposed /> PROPOSED
          </span>
          <span className="hp-drawer__author">Jane Doe</span>
          <span className="hp-drawer__sep">·</span>
          <span className="hp-drawer__sha" style={inline}>
            <f.dry /> a1b2c3d
          </span>
        </div>
        <div style={{ display: 'flex', gap: 16 }}>
          <p className="hp-drawer__checks-group-label" style={inline}>
            <f.active /> Active
          </p>
          <p className="hp-drawer__checks-group-label" style={inline}>
            <f.proposed /> Proposed
          </p>
        </div>
      </div>
    </div>
  </div>
);

const meta: Meta = {
  title: 'Design/Concept icons',
  parameters: { layout: 'fullscreen' },
};
export default meta;

export const Candidates: StoryObj = {
  render: () => (
    <div style={page}>
      <ConceptTable concept="dry" title="DRY" />
      <ConceptTable concept="active" title="Active" />
      <ConceptTable concept="proposed" title="Proposed" />
    </div>
  ),
};

export const Families: StoryObj = {
  render: () => (
    <div style={page}>
      <p style={{ fontSize: 12, color: MUTED, margin: '0 0 16px' }}>
        Commit column (11px) · live and proposed cells (9px pill and SHA) · drawer header and checks
        labels (~11-14px). Markup copied from the explorer; not wired into the real components yet.
      </p>
      {FAMILIES.map((f) => (
        <FamilyInContext key={f.id} f={f} />
      ))}
    </div>
  ),
};

export const MergedUnmerged: StoryObj = {
  name: 'Merged / unmerged',
  render: () => (
    <div style={page}>
      <p style={{ fontSize: 12, color: MUTED, margin: '0 0 16px' }}>
        Active = merged, proposed = unmerged. DRY stays the empty droplet. The proposed cell keeps
        today&apos;s PR chip (GoGitMerge #42) to show the overlap.
      </p>
      {MERGE_FAMILIES.map((f) => (
        <FamilyInContext key={f.id} f={f} />
      ))}
    </div>
  ),
};
