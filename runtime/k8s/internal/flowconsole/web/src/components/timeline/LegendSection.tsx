import type { JSX, ReactNode } from 'react';
import type { Translate } from '../../i18n';
import { STAGE_COLORS, STAGE_ORDER } from '../../utils/timeline';

const WORK_GLYPH: Record<string, string> = { generative: '✦', automated: '⚙' };

// ---------- SVG helpers (ports of the legacy legend's badge/marker/check) ----------

function octagon(cx: number, cy: number, r: number): string {
  const a = r * 0.414;
  return `M${cx - a},${cy - r} h${2 * a} l${r - a},${r - a} v${2 * a} l${a - r},${r - a} h${-2 * a} l${a - r},${a - r} v${-2 * a} z`;
}

const INK = { stroke: 'var(--tlc-ink)', strokeWidth: 1.8, strokeLinecap: 'round' as const, fill: 'none' };

// Outcome badge at a bar's end: a light disc with the outcome's own glyph.
function OutcomeBadge({ outcome, cx, cy }: { outcome: string; cx: number; cy: number }): JSX.Element | null {
  switch (outcome) {
    case 'failed':
      return (
        <>
          <circle cx={cx} cy={cy} r={7} fill="var(--tlc-badge)" stroke="#d03b3b" strokeWidth={2} />
          <path d={`M${cx - 3},${cy - 3} l6,6 M${cx + 3},${cy - 3} l-6,6`} {...INK} />
        </>
      );
    case 'stopped-safely':
      return (
        <>
          <circle cx={cx} cy={cy} r={7} fill="var(--tlc-badge)" stroke="#1a1a19" strokeWidth={1.5} />
          <rect x={cx - 3} y={cy - 3} width={6} height={6} fill="var(--tlc-ink)" rx={1} />
        </>
      );
    case 'blocked':
      return (
        <>
          <circle cx={cx} cy={cy} r={7} fill="var(--tlc-badge)" stroke="#1a1a19" strokeWidth={1.5} />
          <path d={`M${cx - 1.8},${cy - 3} v6 M${cx + 1.8},${cy - 3} v6`} {...INK} />
        </>
      );
    case 'quarantined':
      return (
        <>
          <path d={octagon(cx, cy, 7.5)} fill="var(--tlc-badge)" stroke="#1a1a19" strokeWidth={1.5} />
          <path d={`M${cx - 3.2},${cy} h6.4`} {...INK} strokeWidth={2.2} />
        </>
      );
    default:
      return null;
  }
}

function Check({ cx, cy }: { cx: number; cy: number }): JSX.Element {
  return (
    <path
      d={`M${cx - 3.5},${cy} l2.5,2.8 l4.5,-5.5`}
      stroke="var(--tlc-ink)"
      strokeWidth={2}
      strokeLinecap="round"
      strokeLinejoin="round"
      fill="none"
    />
  );
}

// The work-class badge of the legend: a small disc in the class's identity
// color (generative purple, automated teal) with its glyph, pinned to the
// swatch's corner like the outcome badges. It teaches the color coding the
// bar ticks themselves cannot carry — the ticks stay ink-neutral because one
// mark must read on all thirteen stage fills of both themes.
function WorkBadge({ work, cx, cy }: { work: 'generative' | 'automated'; cx: number; cy: number }): JSX.Element {
  return (
    <g className={`tlc-work-badge tlc-work-badge-${work}`}>
      <circle cx={cx} cy={cy} r={4.5} />
      <text x={cx} y={cy} dy="0.35em" textAnchor="middle">{WORK_GLYPH[work]}</text>
    </g>
  );
}

// The issue closed after its merge: a neutral flag on the bar row.
function ClosedTick({ px, cy }: { px: number; cy: number }): JSX.Element {
  return (
    <>
      <line x1={px} x2={px} y1={cy - 8} y2={cy + 8} stroke="var(--tlc-muted)" strokeWidth={1.5} />
      <path d={`M${px},${cy - 8} l7,2.5 l-7,2.5 z`} fill="var(--tlc-muted)" />
    </>
  );
}

function Marker({ type, px, cy }: { type: string; px: number; cy: number }): JSX.Element | null {
  switch (type) {
    case 'degraded':
      return (
        <>
          <path d={`M${px},${cy - 6} l6.5,11 h-13 z`} fill="var(--tlc-degraded)" stroke="var(--tlc-surface)" strokeWidth={1.2} />
          <path d={`M${px},${cy - 2.5} v3.2 M${px},${cy + 2.3} v0.6`} stroke="var(--tlc-ink)" strokeWidth={1.5} strokeLinecap="round" />
        </>
      );
    case 'retried':
      return (
        <>
          <circle cx={px} cy={cy} r={6.5} fill="var(--tlc-badge)" stroke="var(--tlc-muted)" strokeWidth={1.2} />
          <path d={`M${px + 3.3},${cy + 1.1} A3.5,3.5 0 1 1 ${px + 2.4},${cy - 2.6}`} stroke="var(--tlc-ink)" strokeWidth={1.5} fill="none" strokeLinecap="round" />
          <path d={`M${px + 3.6},${cy - 4.6} L${px + 3.1},${cy - 1.9} L${px + 0.5},${cy - 2.5}`} stroke="var(--tlc-ink)" strokeWidth={1.3} fill="none" strokeLinejoin="round" strokeLinecap="round" />
        </>
      );
    case 'stale':
      return (
        <>
          <circle cx={px} cy={cy} r={6.2} fill="var(--tlc-surface)" stroke="var(--tlc-degraded)" strokeWidth={1.6} />
          <path d={`M${px},${cy - 3.5} v3.5 l2.5,1.5`} stroke="var(--tlc-degraded)" strokeWidth={1.4} fill="none" strokeLinecap="round" />
        </>
      );
    case 'quarantined':
      return (
        <>
          <path d={octagon(px, cy, 6.8)} fill="var(--tlc-quarantined)" stroke="var(--tlc-surface)" strokeWidth={1.2} />
          <path d={`M${px - 3},${cy} h6`} stroke="var(--tlc-ink)" strokeWidth={2} />
        </>
      );
    case 'blocked':
      return (
        <>
          <rect x={px - 6} y={cy - 6} width={12} height={12} rx={2.5} fill="var(--tlc-blocked)" stroke="var(--tlc-surface)" strokeWidth={1.2} />
          <path d={`M${px - 2},${cy - 3} v6 M${px + 2},${cy - 3} v6`} stroke="var(--tlc-ink)" strokeWidth={1.8} />
        </>
      );
    default:
      return null;
  }
}

// Hatch per stage plus the running stripes, defined once document-wide; the
// legend items reference them by id like the legacy defs().
function LegendDefs({ colors }: { colors: Record<string, string> }): JSX.Element {
  return (
    <svg width={0} height={0} aria-hidden="true" style={{ position: 'absolute' }}>
      <defs>
        {STAGE_ORDER.map((stage) => (
          <pattern key={stage} id={`tlc-hatch-${stage}`} width={6} height={6} patternUnits="userSpaceOnUse" patternTransform="rotate(45)">
            <rect width={6} height={6} fill={colors[stage]} opacity={0.28} />
            <line x1={0} y1={0} x2={0} y2={6} stroke={colors[stage]} strokeWidth={3} />
          </pattern>
        ))}
        <pattern id="tlc-stripes" width={10} height={10} patternUnits="userSpaceOnUse" patternTransform="rotate(45)">
          <rect width={4} height={10} fill="rgba(255,255,255,.28)" />
        </pattern>
      </defs>
    </svg>
  );
}

/** The legend of the timeline: every stage's swatch in flow order, then the
 * outcome encodings, markers, the closed-issue flag and the work glyphs —
 * the same entries the legacy renderLegend drew. */
export function LegendSection(props: { t: Translate; theme: 'light' | 'dark' }): JSX.Element {
  const { t, theme } = props;
  const colors: Record<string, string> = STAGE_COLORS[theme];
  const color = colors.execution;
  const hatch = 'url(#tlc-hatch-execution)';
  const items: { key: string; draw: ReactNode; label: ReactNode }[] = [
    {
      key: 'completed',
      draw: (<><rect x={1} y={2} width={32} height={16} rx={4} fill={color} /><Check cx={26} cy={10} /></>),
      label: t('lg.completed')
    },
    {
      key: 'running',
      draw: (
        <>
          <rect x={1} y={2} width={30} height={16} rx={4} fill={color} />
          <rect x={1} y={2} width={30} height={16} rx={4} fill="url(#tlc-stripes)" />
          <path d="M30,2 l6,8 l-6,8 z" fill={color} />
        </>
      ),
      label: t('lg.running')
    },
    {
      key: 'waiting',
      draw: <rect x={1.75} y={2.75} width={30.5} height={14.5} rx={4} fill="none" stroke={color} strokeWidth={1.5} strokeDasharray="4 2" />,
      label: t('lg.waiting')
    },
    {
      key: 'failed',
      draw: (<><rect x={1} y={2} width={28} height={16} rx={4} fill={color} /><OutcomeBadge outcome="failed" cx={29} cy={10} /></>),
      label: t('lg.failed')
    },
    {
      key: 'stopped-safely',
      draw: (<><rect x={1} y={2} width={28} height={16} rx={4} fill={color} /><OutcomeBadge outcome="stopped-safely" cx={29} cy={10} /></>),
      label: t('lg.stopped')
    },
    {
      key: 'blocked',
      draw: (<><rect x={1} y={2} width={28} height={16} rx={4} fill={hatch} /><OutcomeBadge outcome="blocked" cx={29} cy={10} /></>),
      label: t('lg.blocked')
    },
    {
      key: 'quarantined',
      draw: (<><rect x={1} y={2} width={28} height={16} rx={4} fill={hatch} /><OutcomeBadge outcome="quarantined" cx={29} cy={10} /></>),
      label: t('lg.quarantined')
    },
    { key: 'degraded', draw: <Marker type="degraded" px={20} cy={11} />, label: t('lg.degraded') },
    { key: 'retried', draw: <Marker type="retried" px={20} cy={10} />, label: t('lg.retried') },
    { key: 'stale', draw: <Marker type="stale" px={20} cy={10} />, label: t('lg.stale') },
    {
      key: 'cluster',
      draw: (
        <>
          <Marker type="quarantined" px={16} cy={10} />
          <rect x={21} y={2} width={13} height={11} rx={5.5} fill="var(--tlc-badge)" />
          <text className="tlc-count" x={27.5} y={10.6} textAnchor="middle">3</text>
        </>
      ),
      label: t('lg.cluster')
    },
    { key: 'closed', draw: <ClosedTick px={18} cy={10} />, label: t('lg.closed') },
    {
      key: 'generative',
      draw: (
        <>
          <rect x={1} y={2} width={32} height={16} rx={4} fill={color} />
          {[8, 14, 18, 26].map((px) => <line key={px} className="tlc-gen-tick" x1={px} x2={px} y1={13} y2={17} />)}
          <WorkBadge work="generative" cx={33.5} cy={4.5} />
        </>
      ),
      label: (<><span className="tlc-work-glyph-generative" aria-hidden="true">{WORK_GLYPH.generative}</span> {t('lg.generative')}</>)
    },
    {
      key: 'automated',
      draw: (
        <>
          <rect x={1} y={2} width={32} height={16} rx={4} fill={color} />
          <line className="tlc-tool-run" x1={6} x2={16} y1={4.5} y2={4.5} />
          <line className="tlc-tool-run" x1={20} x2={28} y1={4.5} y2={4.5} />
          <WorkBadge work="automated" cx={33.5} cy={4.5} />
        </>
      ),
      label: (<><span className="tlc-work-glyph-automated" aria-hidden="true">{WORK_GLYPH.automated}</span> {t('lg.automated')}</>)
    }
  ];
  const groups: { key: string; items: typeof items }[] = [
    { key: 'outcomes', items: items.filter((i) => ['completed', 'running', 'waiting', 'failed', 'stopped-safely', 'blocked', 'quarantined'].includes(i.key)) },
    { key: 'markers', items: items.filter((i) => ['degraded', 'retried', 'stale', 'cluster', 'closed'].includes(i.key)) },
    { key: 'work', items: items.filter((i) => ['generative', 'automated'].includes(i.key)) }
  ];
  return (
    <section className="tlc-legend" aria-label={t('legend')}>
      <h2>{t('legend')}</h2>
      <LegendDefs colors={colors} />
      <div className="tlc-legend-grid">
        <div className="tlc-legend-group tlc-legend-group-stages">
          <h3>{t('lg.group.stages')}</h3>
          <ul className="tlc-legend-stages">
            {STAGE_ORDER.map((stage) => (
              <li key={stage}>
                <span className="tlc-swatch" style={{ background: colors[stage] }} aria-hidden="true" />
                <span>{t(`stage.${stage}`)}</span>
              </li>
            ))}
          </ul>
        </div>
        {groups.map((group) => (
          <div className="tlc-legend-group" key={group.key}>
            <h3>{t(`lg.group.${group.key}`)}</h3>
            <ul className="tlc-legend-items">
              {group.items.map((item) => (
                <li key={item.key}>
                  <svg width={40} height={20} viewBox="0 0 40 20" aria-hidden="true">{item.draw}</svg>
                  <span>{item.label}</span>
                </li>
              ))}
            </ul>
          </div>
        ))}
      </div>
    </section>
  );
}
