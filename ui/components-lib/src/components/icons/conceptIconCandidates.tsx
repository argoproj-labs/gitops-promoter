/**
 * Candidate icons for the DRY, active and proposed concepts. Exploration only: nothing in the
 * app imports this yet. See the "Design/Concept icons" story.
 *
 * Custom glyphs use a 16x16 viewBox, 1em sizing and currentColor so they drop in wherever a
 * react-icons glyph goes (the cell pill sizes its svg to 9px, the commit column to 11px).
 */
import React from 'react';
import type { IconType } from 'react-icons';
import { FaRocket } from 'react-icons/fa';
import { FaCircleDot, FaDropletSlash } from 'react-icons/fa6';
import { BsBraces } from 'react-icons/bs';
import {
  GoDotFill,
  GoGitPullRequest,
  GoGitPullRequestDraft,
  GoGitBranch,
  GoGitMerge,
} from 'react-icons/go';
import { PiGitMergeBold, PiGitPullRequestBold } from 'react-icons/pi';
import {
  TbCircleDot,
  TbCircleDashed,
  TbDropletOff,
  TbCircle,
  TbGitMerge,
  TbGitPullRequest,
} from 'react-icons/tb';

type SvgProps = React.SVGProps<SVGSVGElement>;

const Svg: React.FC<SvgProps> = ({ children, ...rest }) => (
  <svg
    viewBox="0 0 16 16"
    width="1em"
    height="1em"
    fill="none"
    stroke="currentColor"
    strokeLinecap="round"
    strokeLinejoin="round"
    aria-hidden="true"
    focusable="false"
    {...rest}
  >
    {children}
  </svg>
);

const DROP = 'M8 1.6C8 1.6 3.1 7.1 3.1 10.1a4.9 4.9 0 0 0 9.8 0C12.9 7.1 8 1.6 8 1.6Z';

/** DRY: an empty droplet, i.e. not hydrated yet. */
export const DryDropOutline: React.FC<SvgProps> = (p) => (
  <Svg {...p}>
    <path d={DROP} strokeWidth={2} />
  </Svg>
);

/** DRY: droplet struck through, drawn heavier than Tabler's so it survives 9-11px. */
export const DryDropSlash: React.FC<SvgProps> = (p) => (
  <Svg {...p}>
    <path d={DROP} strokeWidth={1.8} />
    <path d="M2 2l12 12" strokeWidth={2.2} />
  </Svg>
);

/** Active: solid dot in a ring. Pairs with ProposedRing. */
export const ActiveRingDot: React.FC<SvgProps> = (p) => (
  <Svg {...p}>
    <circle cx="8" cy="8" r="6.25" strokeWidth={2.5} />
    <circle cx="8" cy="8" r="2.75" fill="currentColor" stroke="none" />
  </Svg>
);

/** Proposed: the same ring, empty. */
export const ProposedRing: React.FC<SvgProps> = (p) => (
  <Svg {...p}>
    <circle cx="8" cy="8" r="6.25" strokeWidth={2.5} />
  </Svg>
);

/** Proposed: the same ring, half filled ("on its way"). */
export const ProposedRingHalf: React.FC<SvgProps> = (p) => (
  <Svg {...p}>
    <circle cx="8" cy="8" r="6.25" strokeWidth={2.5} />
    <path d="M8 5.25a2.75 2.75 0 0 0 0 5.5Z" fill="currentColor" stroke="none" />
    <circle cx="8" cy="8" r="2.75" strokeWidth={1.2} />
  </Svg>
);

/** Active: a branch tip with a filled head. Pairs with ProposedPin. */
export const ActivePin: React.FC<SvgProps> = (p) => (
  <Svg {...p}>
    <path d="M8 9.5V15" strokeWidth={2.5} />
    <circle cx="8" cy="5.5" r="4.25" fill="currentColor" stroke="none" />
  </Svg>
);

/** Proposed: the same branch tip with a hollow head. */
export const ProposedPin: React.FC<SvgProps> = (p) => (
  <Svg {...p}>
    <path d="M8 10V15" strokeWidth={2.5} />
    <circle cx="8" cy="5.5" r="3.5" strokeWidth={2.2} />
  </Svg>
);

/** Active: a full droplet (hydrated and live). Pairs with DryDropOutline. */
export const ActiveDrop: React.FC<SvgProps> = (p) => (
  <Svg {...p}>
    <path d={DROP} fill="currentColor" strokeWidth={2} />
  </Svg>
);

/** Proposed: a half-full droplet (hydrated, waiting to merge). */
export const ProposedDropHalf: React.FC<SvgProps> = (p) => (
  <Svg {...p}>
    <path d="M3.1 10.1a4.9 4.9 0 0 0 9.8 0Z" fill="currentColor" stroke="none" />
    <path d={DROP} strokeWidth={2} />
  </Svg>
);

/** Active: a merge, heavy enough for 9px. Pairs with ProposedUnmerged. */
export const ActiveMerged: React.FC<SvgProps> = (p) => (
  <Svg {...p}>
    <path d="M4.5 5.5v5M4.5 5.5c0 3 2 4.5 5.5 4.5" strokeWidth={2} />
    <circle cx="4.5" cy="3.25" r="2.25" fill="currentColor" stroke="none" />
    <circle cx="4.5" cy="12.75" r="2.25" fill="currentColor" stroke="none" />
    <circle cx="12" cy="10" r="2.25" fill="currentColor" stroke="none" />
  </Svg>
);

/** Proposed: the same merge with the join left open and the side branch hollow. */
export const ProposedUnmerged: React.FC<SvgProps> = (p) => (
  <Svg {...p}>
    <path d="M4.5 5.5v5" strokeWidth={2} />
    <path d="M12 7.75V4.5" strokeWidth={2} />
    <circle cx="4.5" cy="3.25" r="2.25" fill="currentColor" stroke="none" />
    <circle cx="4.5" cy="12.75" r="2.25" fill="currentColor" stroke="none" />
    <circle cx="12" cy="10" r="1.75" strokeWidth={1.8} />
  </Svg>
);

export type Concept = 'dry' | 'active' | 'proposed';

export interface Candidate {
  id: string;
  label: string;
  source: string;
  Icon: IconType | React.FC<SvgProps>;
  note?: string;
}

export const CANDIDATES: Record<Concept, Candidate[]> = {
  dry: [
    {
      id: 'current',
      label: 'FaRocket',
      source: 'current',
      Icon: FaRocket,
      note: 'Today. Reads as "deploy".',
    },
    { id: 'drop-outline', label: 'Empty droplet', source: 'custom', Icon: DryDropOutline },
    { id: 'drop-slash', label: 'Droplet slash (heavy)', source: 'custom', Icon: DryDropSlash },
    { id: 'tb-drop-off', label: 'TbDropletOff', source: 'react-icons/tb', Icon: TbDropletOff },
    {
      id: 'fa6-drop-slash',
      label: 'FaDropletSlash',
      source: 'react-icons/fa6',
      Icon: FaDropletSlash,
    },
    {
      id: 'braces',
      label: 'BsBraces',
      source: 'react-icons/bs',
      Icon: BsBraces,
      note: 'Used by the fork',
    },
  ],
  active: [
    { id: 'ring-dot', label: 'Ring + dot', source: 'custom', Icon: ActiveRingDot },
    { id: 'pin', label: 'Filled branch tip', source: 'custom', Icon: ActivePin },
    { id: 'drop', label: 'Full droplet', source: 'custom', Icon: ActiveDrop },
    { id: 'go-dot', label: 'GoDotFill', source: 'react-icons/go', Icon: GoDotFill },
    { id: 'tb-circle-dot', label: 'TbCircleDot', source: 'react-icons/tb', Icon: TbCircleDot },
    { id: 'fa6-circle-dot', label: 'FaCircleDot', source: 'react-icons/fa6', Icon: FaCircleDot },
    { id: 'merged', label: 'Merged (heavy)', source: 'custom', Icon: ActiveMerged },
    {
      id: 'go-merge',
      label: 'GoGitMerge',
      source: 'react-icons/go',
      Icon: GoGitMerge,
      note: 'Also the cell PR link icon',
    },
    { id: 'pi-merge', label: 'PiGitMergeBold', source: 'react-icons/pi', Icon: PiGitMergeBold },
    { id: 'tb-merge', label: 'TbGitMerge', source: 'react-icons/tb', Icon: TbGitMerge },
    { id: 'go-branch', label: 'GoGitBranch', source: 'react-icons/go', Icon: GoGitBranch },
  ],
  proposed: [
    { id: 'ring', label: 'Empty ring', source: 'custom', Icon: ProposedRing },
    { id: 'ring-half', label: 'Ring + half dot', source: 'custom', Icon: ProposedRingHalf },
    { id: 'pin', label: 'Hollow branch tip', source: 'custom', Icon: ProposedPin },
    { id: 'drop-half', label: 'Half droplet', source: 'custom', Icon: ProposedDropHalf },
    {
      id: 'go-pr',
      label: 'GoGitPullRequest',
      source: 'react-icons/go',
      Icon: GoGitPullRequest,
      note: 'Also the PR link icon',
    },
    { id: 'unmerged', label: 'Unmerged (heavy)', source: 'custom', Icon: ProposedUnmerged },
    {
      id: 'go-pr-draft',
      label: 'GoGitPullRequestDraft',
      source: 'react-icons/go',
      Icon: GoGitPullRequestDraft,
    },
    {
      id: 'pi-pr',
      label: 'PiGitPullRequestBold',
      source: 'react-icons/pi',
      Icon: PiGitPullRequestBold,
    },
    { id: 'tb-pr', label: 'TbGitPullRequest', source: 'react-icons/tb', Icon: TbGitPullRequest },
    { id: 'tb-circle', label: 'TbCircle', source: 'react-icons/tb', Icon: TbCircle },
    {
      id: 'tb-dashed',
      label: 'TbCircleDashed',
      source: 'react-icons/tb',
      Icon: TbCircleDashed,
      note: 'Looks like "unknown" status',
    },
  ],
};

export interface Family {
  id: string;
  label: string;
  dry: Candidate['Icon'];
  active: Candidate['Icon'];
  proposed: Candidate['Icon'];
}

/** Merged/unmerged pairs for active/proposed. DRY stays the empty droplet. */
export const MERGE_FAMILIES: Family[] = [
  {
    id: 'go',
    label: 'Octicons: GoGitMerge / GoGitPullRequest',
    dry: DryDropOutline,
    active: GoGitMerge,
    proposed: GoGitPullRequest,
  },
  {
    id: 'go-draft',
    label: 'Octicons: GoGitMerge / GoGitPullRequestDraft',
    dry: DryDropOutline,
    active: GoGitMerge,
    proposed: GoGitPullRequestDraft,
  },
  {
    id: 'pi',
    label: 'Phosphor bold: PiGitMergeBold / PiGitPullRequestBold',
    dry: DryDropOutline,
    active: PiGitMergeBold,
    proposed: PiGitPullRequestBold,
  },
  {
    id: 'tb',
    label: 'Tabler: TbGitMerge / TbGitPullRequest',
    dry: DryDropOutline,
    active: TbGitMerge,
    proposed: TbGitPullRequest,
  },
  {
    id: 'custom',
    label: 'Custom heavy: merged / unmerged',
    dry: DryDropOutline,
    active: ActiveMerged,
    proposed: ProposedUnmerged,
  },
];

export const FAMILIES: Family[] = [
  {
    id: 'ring',
    label: 'Ring: empty droplet / ring + dot / empty ring',
    dry: DryDropOutline,
    active: ActiveRingDot,
    proposed: ProposedRing,
  },
  {
    id: 'droplet',
    label: 'Droplet: empty / full / half',
    dry: DryDropOutline,
    active: ActiveDrop,
    proposed: ProposedDropHalf,
  },
  {
    id: 'pin',
    label: 'Branch tip: droplet slash / filled tip / hollow tip',
    dry: DryDropSlash,
    active: ActivePin,
    proposed: ProposedPin,
  },
  {
    id: 'octicons',
    label: 'Octicons: braces / GoDotFill / GoGitPullRequest',
    dry: BsBraces,
    active: GoDotFill,
    proposed: GoGitPullRequest,
  },
  {
    id: 'tabler',
    label: 'Tabler: TbDropletOff / TbCircleDot / TbCircle',
    dry: TbDropletOff,
    active: TbCircleDot,
    proposed: TbCircle,
  },
];

/** The icon the cell's PR chip uses today, re-exported for the story's mock cell. */
export const PrLinkIcon = GoGitMerge;
