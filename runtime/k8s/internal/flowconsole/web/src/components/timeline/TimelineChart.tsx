// Interactive swimlane timeline of the flow console: a pure, presentational
// React port of the legacy draw()/drawSegment()/renderAxis() renderer of
// ui/app.js. The stage is the bar's hue, the outcome its texture: a solid bar
// is completed, stripes are running, an outline is waiting, a hatch is blocked
// or quarantined, and failed, stopped, blocked and quarantined bars carry an
// end badge with their own glyph. Markers sit on their own row above the bars
// and cluster into a counted badge when they would overlap. Model calls tick
// along a bar's bottom edge, Tekton tool runs mark its top edge, and the
// instant stages (intake, planning) draw as dots.
import { Fragment, memo, useCallback, useEffect, useLayoutEffect, useRef, useState } from 'react';
import type {
  JSX,
  KeyboardEvent as ReactKeyboardEvent,
  MouseEvent as ReactMouseEvent,
  ReactNode
} from 'react';
import { dur, pad } from '../../format';
import type { Translate } from '../../i18n';
import {
  INSTANT_STAGES,
  MARKER_CLUSTER_PX,
  STAGE_COLORS,
  STAGE_INITIAL,
  STAGE_ORDER,
  clusterMarkers,
  workMatches
} from '../../utils/timeline';
import type { Lane, LaneMarker, LaneSpan, MarkerType, SpanOutcome } from '../../utils/timeline';
import './timeline-chart.css';

export interface TimelineChartProps {
  lanes: Lane[];                 // already filtered+sorted by the container
  window: { t0Ms: number; t1Ms: number };  // visible time window
  nowMs: number;
  theme: 'light' | 'dark';       // picks STAGE_COLORS light/dark
  t: Translate;                  // from i18n.ts
  workFilter?: 'all' | 'generative' | 'automated';  // dim non-matching spans, never drop
  selectedLaneKey?: string | null;
  focusedLaneIndex?: number;     // keyboard navigation support
  onSelectLane?: (key: string) => void;
  onFocusLane?: (index: number) => void;
  reducedMotion?: boolean;
}

const LANE_H = 44;
const BAR_H = 16;
const AXIS_H = 34;
const DEFAULT_CHART_W = 960;
// The legacy axis picks the first step at least as wide as ~110 px.
const AXIS_STEPS = [60e3, 120e3, 300e3, 600e3, 900e3, 1800e3, 3600e3, 7200e3, 10800e3, 21600e3, 43200e3, 86400e3];
// Issue links are built only from the validated repository pattern and the
// integer issue number, never from other event data.
const REPOSITORY = /^[a-z0-9][a-z0-9._-]{0,99}\/[a-z0-9][a-z0-9._-]{0,99}$/;
const FALLBACK_HUE = '#8f8e86';
const stageIndex = (stage: string) => STAGE_ORDER.indexOf(stage);
const stageInitial = (stage: string) => STAGE_INITIAL[stage] || stage.charAt(0).toUpperCase();

// ---------- label ink on stage fills (WCAG 2.2 SC 1.4.3) ----------
// The small bar and chip labels sit directly on the stage hue, so the ink is
// picked per fill from its sRGB relative luminance (IEC 61966-2-1 transfer
// curve, D65 weights). ''. keeps the CSS default #0e0e0d; mid-dark fills it
// misses fall through to pure black, and fills too dark for black get white.
// Worst shipped fill is dark-theme deploy #b0603a (L=0.179): #0e0e0d reaches
// only 4.21:1, pure black 4.58:1 — and ~6.4:1 over the white running stripes,
// where a light ink would drop to ~3.3:1. No shipped fill is dark enough to
// take the light ink; it stays for future or unknown hues.
const LUM_INK = 0.0044; // relative luminance of the .tlc-bar-label ink #0e0e0d
const relLuminance = (hex: string): number => {
  const n = parseInt(hex.slice(1), 16);
  const lin = (v: number) => {
    const c = v / 255;
    return c <= 0.03928 ? c / 12.92 : Math.pow((c + 0.055) / 1.055, 2.4);
  };
  return 0.2126 * lin((n >> 16) & 255) + 0.7152 * lin((n >> 8) & 255) + 0.0722 * lin(n & 255);
};
const contrastRatio = (l1: number, l2: number) =>
  (Math.max(l1, l2) + 0.05) / (Math.min(l1, l2) + 0.05);
const fillInkClass = (hex: string): string => {
  const L = relLuminance(hex);
  if (contrastRatio(L, LUM_INK) >= 4.5) return '';
  if (contrastRatio(L, 0) >= 4.5) return ' tlc-ink-black';
  return ' tlc-ink-light';
};

// ---------- formatting (ports of the legacy fmt* helpers, keyed on ms) ----------
function fmtClock(ms: number, seconds = false): string {
  const d = new Date(ms);
  return `${pad(d.getHours())}:${pad(d.getMinutes())}${seconds ? ':' + pad(d.getSeconds()) : ''}`;
}
function fmtDate(ms: number): string {
  const d = new Date(ms);
  return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())}`;
}
function fmtUTC(ms: number): string {
  return new Date(ms).toISOString().replace('T', ' ').replace(/\.\d+Z$/, ' UTC');
}
function median(values: number[]): number | null {
  if (!values.length) return null;
  const v = values.slice().sort((a, b) => a - b);
  const m = v.length >> 1;
  return v.length % 2 ? v[m] : (v[m - 1] + v[m]) / 2;
}
const tzOffset = (() => {
  const m = -new Date().getTimezoneOffset();
  const sign = m >= 0 ? '+' : '−';
  const a = Math.abs(m);
  return `UTC${sign}${pad(Math.floor(a / 60))}:${pad(a % 60)}`;
})();
const tzName = (() => {
  try { return Intl.DateTimeFormat().resolvedOptions().timeZone || ''; } catch { return ''; }
})();

function stageNameOf(t: Translate, stage: string): string {
  return t(`stage.${stage}`);
}
function stageVerbOf(t: Translate, stage: string): string {
  const verb = t(`verb.${stage}`);
  return verb === `verb.${stage}` ? stageNameOf(t, stage) : verb;
}

// One short line under the issue number: where the work is or why it ended.
function laneSummary(lane: Lane, nowMs: number, t: Translate): { text: string; problem: boolean } {
  if (lane.classification === 'delivered') {
    return { text: t('sum.merged', { d: dur(lane.deliveryMs) }), problem: false };
  }
  if (lane.final) {
    return {
      text: `${stageNameOf(t, lane.final.stage)} · ${lane.final.diagnostic || t(`outcome.${lane.final.outcome}`)}`,
      problem: true
    };
  }
  const s = lane.currentSpan;
  if (s && s.outcome === 'waiting') {
    return { text: `${t('queued.for', { stage: stageNameOf(t, s.stage) })} · ${dur(nowMs - s.queuedMs)}`, problem: false };
  }
  if (s) {
    return { text: `${stageVerbOf(t, s.stage)} · ${dur(nowMs - (s.startMs ?? s.queuedMs))}`, problem: false };
  }
  return { text: t('sum.planned'), problem: false };
}

// ---------- tooltips ----------
export interface TipContent {
  title: string;
  rows: [string, string][];
}

// Port of legacy segmentTooltip.
export function spanTooltip(lane: Lane, s: LaneSpan, t: Translate, nowMs: number): TipContent {
  const rows: [string, string][] = [];
  rows.push([t('tt.stage'), `${stageNameOf(t, s.stage)} (${s.events[0]?.component ?? ''})`]);
  rows.push([t('tt.outcome'), t(`outcome.${s.outcome}`)]);
  if (s.diagnostic) rows.push([t('tt.diagnostic'), s.diagnostic]);
  if (s.attempt) rows.push([t('tt.attempt'), String(s.attempt)]);
  if (s.startMs !== null && s.queuedMs < s.startMs) rows.push([t('tt.waited'), dur(s.startMs - s.queuedMs)]);
  if (s.startMs !== null) rows.push([t('tt.started'), `${fmtClock(s.startMs, true)} · ${fmtUTC(s.startMs)}`]);
  if (s.endMs !== null) rows.push([t('tt.ended'), `${fmtClock(s.endMs, true)} · ${fmtUTC(s.endMs)}`]);
  if (s.startMs !== null && !INSTANT_STAGES.has(s.stage)) {
    rows.push([t('tt.duration'), dur((s.endMs !== null ? s.endMs : nowMs) - s.startMs) + (s.endMs === null ? t('tt.sofar') : '')]);
  }
  if (s.calls.length) {
    const lat = s.calls.map((c) => c.latencyMs).filter((v): v is number => !!v);
    const p50 = median(lat);
    rows.push([t('tt.calls'), String(s.calls.length) +
      (lat.length && p50 !== null ? ` · p50 ${dur(p50)} · ${t('tt.max')} ${dur(Math.max(...lat))}` : '')]);
  }
  if (s.tools.length) rows.push([t('tt.tools'), `${s.tools.length} · ${dur(s.tools.reduce((n, r) => n + (r.durationMs || 0), 0))}`]);
  if (s.effects) rows.push([t('tt.effects'), String(s.effects)]);
  if (s.degraded.length) rows.push([t('tt.degraded'), s.degraded.map((d) => d.diagnostic).join(', ')]);
  if (s.stale) rows.push([t('tt.stale'), t('tt.queuedover', { d: dur(Number(s.stale.attributes?.waitedMs) || 0) })]);
  // A repair child's kind is on its retried event; terminal attributes win.
  const attrs = { ...(s.retried?.attributes), ...(s.terminal?.attributes) };
  for (const k of ['phase', 'exitCode', 'changes', 'reason', 'round', 'childAttempt', 'repair']) {
    if (attrs[k]) rows.push([k, attrs[k]]);
  }
  return { title: (lane.issue ? `#${lane.issue} · ` : '') + stageNameOf(t, s.stage), rows };
}

// Port of legacy markerTooltip.
export function markerTooltip(lane: Lane, items: LaneMarker[], t: Translate): TipContent {
  const rows: [string, string][] = items.map((m) => {
    const e = m.event;
    return [
      fmtClock(e.t, true),
      t(`marker.${m.type}`) + ` · ${stageNameOf(t, e.stage)}` +
      (e.diagnostic ? ` · ${e.diagnostic}` : '') +
      (e.attempt ? ` · ${t('attempt', { n: e.attempt })}` : '')
    ];
  });
  rows.push(['UTC', fmtUTC(items[0].event.t)]);
  return {
    title: (lane.issue ? `#${lane.issue} · ` : '') +
      (items.length > 1 ? t('tt.markers', { n: items.length }) : t(`marker.${items[0].type}`)),
    rows
  };
}

// Port of legacy closedTooltip (the folded post-merge issue-closed groups).
export function closedTooltip(lane: Lane, group: Lane['closed'][number], t: Translate): TipContent {
  const rows: [string, string][] = [];
  for (const s of group.spans) {
    for (const e of s.events) {
      rows.push([
        fmtClock(e.t, true),
        stageNameOf(t, e.stage) + (e.step ? ` · ${e.step}` : '') + ` — ${t(`kind.${e.kind}`)}` +
        (e.diagnostic ? ` (${e.diagnostic})` : '')
      ]);
    }
  }
  rows.push(['', t('closed.note')]);
  return { title: (lane.issue ? `#${lane.issue} · ` : '') + t('closed.title'), rows };
}

// Accessible name of a focusable hit rect: the tooltip's own title and rows,
// flattened into one concise string.
const tipLabel = (content: TipContent): string =>
  [content.title, ...content.rows.map(([k, v]) => (k ? `${k} ${v}` : v))].join('; ');

/** Keyboard lane navigation, a pure port of the legacy moves table: arrows
 * step one lane, PageUp/PageDown a viewport page, Home/End the edges. */
export function nextLaneIndex(key: string, index: number, count: number, page = 9): number | null {
  if (count <= 0) return null;
  const moves: Record<string, number> = {
    ArrowDown: index + 1,
    ArrowUp: index - 1,
    PageDown: index + page,
    PageUp: index - page,
    Home: 0,
    End: count - 1
  };
  const to = moves[key];
  return to === undefined ? null : Math.max(0, Math.min(count - 1, to));
}

// Outcome badge at a bar's end: a light disc with the outcome's own glyph.
function octagon(cx: number, cy: number, r: number): string {
  const a = r * 0.414;
  return `M${cx - a},${cy - r} h${2 * a} l${r - a},${r - a} v${2 * a} l${a - r},${r - a} h${-2 * a} l${a - r},${a - r} v${-2 * a} z`;
}
function OutcomeBadge({ outcome, cx, cy }: { outcome: SpanOutcome; cx: number; cy: number }) {
  const ink = { stroke: '#0e0e0d', strokeWidth: 1.8, strokeLinecap: 'round' as const, fill: 'none' };
  switch (outcome) {
    case 'failed':
      return (
        <>
          <circle cx={cx} cy={cy} r={7} fill="#f0efec" stroke="#d03b3b" strokeWidth={2} />
          <path d={`M${cx - 3},${cy - 3} l6,6 M${cx + 3},${cy - 3} l-6,6`} {...ink} />
        </>
      );
    case 'stopped-safely':
      return (
        <>
          <circle cx={cx} cy={cy} r={7} fill="#f0efec" stroke="#1a1a19" strokeWidth={1.5} />
          <rect x={cx - 3} y={cy - 3} width={6} height={6} fill="#0e0e0d" rx={1} />
        </>
      );
    case 'blocked':
      return (
        <>
          <circle cx={cx} cy={cy} r={7} fill="#f0efec" stroke="#1a1a19" strokeWidth={1.5} />
          <path d={`M${cx - 1.8},${cy - 3} v6 M${cx + 1.8},${cy - 3} v6`} {...ink} />
        </>
      );
    case 'quarantined':
      return (
        <>
          <path d={octagon(cx, cy, 7.5)} fill="#f0efec" stroke="#1a1a19" strokeWidth={1.5} />
          <path d={`M${cx - 3.2},${cy} h6.4`} stroke="#0e0e0d" strokeWidth={2.2} strokeLinecap="round" fill="none" />
        </>
      );
    default:
      return null;
  }
}
function Check({ cx, cy }: { cx: number; cy: number }) {
  return (
    <path
      d={`M${cx - 3.5},${cy} l2.5,2.8 l4.5,-5.5`}
      stroke="#0e0e0d"
      strokeWidth={2}
      strokeLinecap="round"
      strokeLinejoin="round"
      fill="none"
    />
  );
}

// The marker glyphs of the marker row, one per marker type.
function MarkerGlyph({ type, px, cy }: { type: MarkerType; px: number; cy: number }) {
  switch (type) {
    case 'degraded':
      return (
        <>
          <path className="tlc-marker-degraded" d={`M${px},${cy - 6} l6.5,11 h-13 z`} />
          <path className="tlc-marker-ink" strokeWidth={1.5} d={`M${px},${cy - 2.5} v3.2 M${px},${cy + 2.3} v0.6`} />
        </>
      );
    case 'retried':
      return (
        <>
          <circle className="tlc-marker-retried" cx={px} cy={cy} r={6.5} />
          <path className="tlc-marker-ink" strokeWidth={1.5} d={`M${px + 3.3},${cy + 1.1} A3.5,3.5 0 1 1 ${px + 2.4},${cy - 2.6}`} />
          <path className="tlc-marker-ink" strokeWidth={1.3} strokeLinejoin="round" d={`M${px + 3.6},${cy - 4.6} L${px + 3.1},${cy - 1.9} L${px + 0.5},${cy - 2.5}`} />
        </>
      );
    case 'stale':
      return (
        <>
          <circle className="tlc-marker-stale" cx={px} cy={cy} r={6.2} />
          <path className="tlc-marker-stale-hands" d={`M${px},${cy - 3.5} v3.5 l2.5,1.5`} />
        </>
      );
    case 'quarantined':
      return (
        <>
          <path className="tlc-marker-quarantined" d={octagon(px, cy, 6.8)} />
          <path className="tlc-marker-ink" strokeWidth={2} d={`M${px - 3},${cy} h6`} />
        </>
      );
    case 'blocked':
      return (
        <>
          <rect className="tlc-marker-blocked" x={px - 6} y={cy - 6} width={12} height={12} rx={2.5} />
          <path className="tlc-marker-ink" strokeWidth={1.8} d={`M${px - 2},${cy - 3} v6 M${px + 2},${cy - 3} v6`} />
        </>
      );
    default:
      return null;
  }
}

// The useLayoutEffect warning under SSR is avoided by falling back to
// useEffect in environments without a DOM (tests use renderToStaticMarkup).
const useIsoLayoutEffect = typeof window === 'undefined' ? useEffect : useLayoutEffect;

interface LaneLabelProps {
  lane: Lane;
  index: number;
  count: number;
  nowMs: number;
  t: Translate;
  selected: boolean;
  tabbable: boolean;
  singleRepo: boolean;
  onSelectLane?: (key: string) => void;
  onFocusLane?: (index: number) => void;
  onLaneKeyDown: (ev: ReactKeyboardEvent<HTMLElement>, index: number, key: string) => void;
}

// The left label column row: issue link, repository, attempt count, status
// chip and the summary line. Roving tabIndex: exactly one lane is tabbable.
const LaneLabel = memo(function LaneLabel({
  lane, index, count, nowMs, t, selected, tabbable, singleRepo, onSelectLane, onFocusLane, onLaneKeyDown
}: LaneLabelProps) {
  const summary = laneSummary(lane, nowMs, t);
  const who = lane.issue ? t('lane.issue', { n: lane.issue }) : t('lane.workitem');
  const chipText = t(`chip.${lane.classification}`);
  const linkable = REPOSITORY.test(lane.repository || '') && Number.isInteger(lane.issue) && lane.issue > 0;
  return (
    <div
      className={`tlc-label${selected ? ' tlc-label--active' : ''}`}
      role="listitem"
      aria-posinset={index + 1}
      aria-setsize={count}
      aria-label={t('lane.aria', { who, chip: chipText, summary: summary.text })}
      tabIndex={tabbable ? 0 : -1}
      data-key={lane.key}
      data-index={index}
      onClick={(ev) => {
        if ((ev.target as HTMLElement).closest('a')) return;
        onSelectLane?.(lane.key);
      }}
      onKeyDown={(ev) => onLaneKeyDown(ev, index, lane.key)}
      onFocus={() => onFocusLane?.(index)}
    >
      <div className="tlc-label-top">
        {lane.issue && linkable ? (
          <a
            className="tlc-issue"
            href={`https://github.com/${lane.repository}/issues/${lane.issue}`}
            target="_blank"
            rel="noopener noreferrer"
            title={t('issue.link', { n: lane.issue })}
            tabIndex={-1}
          >
            #{lane.issue}
          </a>
        ) : (
          <span className="tlc-issue">{lane.issue ? `#${lane.issue}` : lane.workItem.slice(0, 8)}</span>
        )}
        <span className="tlc-repo" title={lane.repository}>
          {singleRepo ? '' : (lane.repository || '').split('/').pop()}
        </span>
        {lane.attempts > 1 && (
          <span className="tlc-attempts" title={t('attempts.title', { n: lane.attempts })}>×{lane.attempts}</span>
        )}
        <span className={`tlc-chip tlc-chip--${lane.classification}`}>{chipText}</span>
      </div>
      <div className={`tlc-label-sub${summary.problem ? ' tlc-label-sub--problem' : ''}`} title={summary.text}>
        {summary.text}
      </div>
    </div>
  );
});

export function TimelineChart({
  lanes,
  window: view,
  nowMs,
  theme,
  t,
  workFilter = 'all',
  selectedLaneKey = null,
  focusedLaneIndex,
  onSelectLane,
  onFocusLane,
  reducedMotion = false
}: TimelineChartProps): JSX.Element | null {
  const boxRef = useRef<HTMLDivElement>(null);
  const labelsRef = useRef<HTMLDivElement>(null);
  const tipRef = useRef<HTMLDivElement>(null);
  const [chartW, setChartW] = useState(DEFAULT_CHART_W);
  const [tip, setTip] = useState<{ left: number; top: number; content: TipContent } | null>(null);

  // The chart measures its own width like the legacy renderer; in tests and
  // first paint the default width applies.
  useIsoLayoutEffect(() => {
    const el = boxRef.current;
    if (!el) return;
    const update = () => setChartW(Math.max(200, el.clientWidth || DEFAULT_CHART_W));
    update();
    if (typeof ResizeObserver === 'undefined') return;
    const ro = new ResizeObserver(update);
    ro.observe(el);
    return () => ro.disconnect();
  }, []);

  // Tooltip: fixed-positioned at the pointer, flipped back inside the
  // viewport when it would overflow, like the legacy showTooltip.
  useIsoLayoutEffect(() => {
    const el = tipRef.current;
    if (!el || !tip) return;
    const gap = 14;
    const r = el.getBoundingClientRect();
    const iw = typeof window === 'undefined' ? Infinity : window.innerWidth;
    const ih = typeof window === 'undefined' ? Infinity : window.innerHeight;
    let { left, top } = tip;
    if (left + r.width > iw - 8) left = tip.left - r.width - 2 * gap;
    if (top + r.height > ih - 8) top = tip.top - r.height - 2 * gap;
    if (left !== tip.left || top !== tip.top) {
      setTip((cur) => (cur && cur.content === tip.content ? { ...cur, left, top } : cur));
    }
  }, [tip]);

  const showTip = useCallback(
    (ev: ReactMouseEvent, content: TipContent) => setTip({ left: ev.clientX + 14, top: ev.clientY + 14, content }),
    []
  );
  // The same tooltip, anchored on a focused hit rect instead of the pointer.
  const showTipAt = useCallback((target: SVGRectElement, content: TipContent) => {
    const r = target.getBoundingClientRect();
    setTip({ left: r.left + 14, top: r.bottom + 6, content });
  }, []);
  const hideTip = useCallback(() => setTip(null), []);

  const focusLaneLabel = useCallback((group: Element | null) => {
    const idx = group?.getAttribute('data-index');
    const row = idx !== null && idx !== undefined ? labelsRef.current?.querySelector(`[data-index="${idx}"]`) : null;
    if (row instanceof HTMLElement) row.focus();
  }, []);

  // Keyboard reachability of the tooltip hit rects: the lane label column
  // keeps the chart's single tab stop (roving tabIndex), and ArrowRight on a
  // focused lane row moves DOM focus into that lane's hit rects inside the
  // SVG. Arrow keys then walk the lane's spans/markers, Enter/Space selects
  // the lane and Escape returns to the label row. Hit rects stay
  // tabIndex={-1}: they are reachable only through their lane row, so the
  // page tab order never grows with the number of bars.
  const onHitKeyDown = useCallback(
    (ev: ReactKeyboardEvent<SVGRectElement>) => {
      const group = ev.currentTarget.closest('g[data-lane]');
      if (!group) return;
      if (ev.key === 'Escape') {
        ev.preventDefault();
        focusLaneLabel(group);
        return;
      }
      if (ev.key === 'Enter' || ev.key === ' ') {
        ev.preventDefault();
        const key = group.getAttribute('data-lane');
        if (key) onSelectLane?.(key);
        return;
      }
      const dir = ev.key === 'ArrowRight' || ev.key === 'ArrowDown' ? 1
        : ev.key === 'ArrowLeft' || ev.key === 'ArrowUp' ? -1 : 0;
      if (!dir) return;
      const hits = Array.from(group.querySelectorAll<SVGRectElement>('.tlc-hit[data-tip]'));
      const i = hits.indexOf(ev.currentTarget);
      if (i < 0) return;
      ev.preventDefault();
      const to = hits[i + dir];
      if (to) to.focus();
      else if (dir < 0) focusLaneLabel(group);
    },
    [onSelectLane, focusLaneLabel]
  );

  const onLaneKeyDown = useCallback(
    (ev: ReactKeyboardEvent<HTMLElement>, index: number, key: string) => {
      if (ev.key === 'Enter' || ev.key === ' ') {
        ev.preventDefault();
        onSelectLane?.(key);
        return;
      }
      // ArrowRight leaves the label column for the lane's tooltip hit rects.
      if (ev.key === 'ArrowRight') {
        const first = boxRef.current?.querySelector<SVGRectElement>(`g[data-lane][data-index="${index}"] .tlc-hit[data-tip]`);
        if (first) {
          ev.preventDefault();
          first.focus();
        }
        return;
      }
      const page = Math.max(1, Math.floor((labelsRef.current?.clientHeight || 480) / LANE_H) - 1);
      const next = nextLaneIndex(ev.key, index, lanes.length, page);
      if (next === null || next === index) return;
      ev.preventDefault();
      onFocusLane?.(next);
      const row = labelsRef.current?.querySelector(`[data-index="${next}"]`);
      if (row instanceof HTMLElement) row.focus();
    },
    [lanes.length, onSelectLane, onFocusLane]
  );

  if (!lanes.length) return null;

  const colors = STAGE_COLORS[theme] as Record<string, string>;
  const stageColor = (stage: string) => colors[stage] ?? FALLBACK_HUE;
  const W = chartW;
  const spanMs = Math.max(1, view.t1Ms - view.t0Ms);
  const x = (ms: number) => ((ms - view.t0Ms) / spanMs) * W;
  const msPerPx = spanMs / W;
  const height = lanes.length * LANE_H;
  const singleRepo = lanes.every((l) => l.repository === lanes[0].repository);
  const focusTarget = Math.max(0, Math.min(lanes.length - 1, focusedLaneIndex ?? 0));

  // ---------- axis (port of renderAxis) ----------
  const ticks: { t: number; px: number; major: boolean }[] = [];
  {
    const target = spanMs / Math.max(2, W / 110);
    const step = AXIS_STEPS.find((s) => s >= target) ?? 86400e3;
    const offset = new Date(view.t0Ms).getTimezoneOffset() * 60e3;
    let lastDay = '';
    for (let tt = Math.ceil((view.t0Ms - offset) / step) * step + offset; tt <= view.t1Ms; tt += step) {
      const day = fmtDate(tt);
      const major = day !== lastDay && lastDay !== '';
      lastDay = day;
      ticks.push({ t: tt, px: x(tt), major });
    }
  }
  const nx = x(nowMs);
  const nowVisible = nx >= 0 && nx <= W;
  const nowPillLabel = t('now.pill');
  const nowPillW = nowPillLabel.length * 6.6 + 8;

  const defs = (
    <defs>
      {STAGE_ORDER.map((stage) => (
        <pattern
          key={stage}
          id={`tlc-hatch-${theme}-${stage}`}
          width={6}
          height={6}
          patternUnits="userSpaceOnUse"
          patternTransform="rotate(45)"
        >
          <rect width={6} height={6} fill={stageColor(stage)} opacity={0.28} />
          <line x1={0} y1={0} x2={0} y2={6} stroke={stageColor(stage)} strokeWidth={3} />
        </pattern>
      ))}
      <pattern id={`tlc-stripes-${theme}`} width={10} height={10} patternUnits="userSpaceOnUse" patternTransform="rotate(45)">
        <rect className={reducedMotion ? undefined : 'tlc-stripes-anim'} width={4} height={10} fill="rgba(255,255,255,.28)" />
      </pattern>
    </defs>
  );

  // ---------- grid ----------
  const grid: ReactNode[] = [];
  lanes.forEach((_, i) => {
    if (i % 2) grid.push(<rect key={`alt-${i}`} className="tlc-lane-bg-alt" x={0} y={i * LANE_H} width={W} height={LANE_H} />);
  });
  ticks.forEach((tk) => {
    grid.push(
      <line
        key={`grid-${tk.t}`}
        className={tk.major ? 'tlc-grid-line-major' : 'tlc-grid-line'}
        x1={tk.px}
        x2={tk.px}
        y1={0}
        y2={height}
      />
    );
  });
  lanes.forEach((_, i) => {
    grid.push(<line key={`sep-${i}`} className="tlc-lane-sep" x1={0} x2={W} y1={(i + 1) * LANE_H - 0.5} y2={(i + 1) * LANE_H - 0.5} />);
  });

  // ---------- lanes (port of the per-lane draw loop) ----------
  const laneNodes: ReactNode[] = [];
  const overlayNodes: ReactNode[] = [];
  lanes.forEach((lane, i) => {
    const y0 = i * LANE_H;
    const cy = y0 + LANE_H - 13;
    const children: ReactNode[] = [];
    // The whole row selects the lane; span/marker hit areas sit above it.
    children.push(
      <rect key="row" className="tlc-hit" x={0} y={y0} width={W} height={LANE_H} onClick={() => onSelectLane?.(lane.key)} />
    );

    // Attempt dividers: a dashed rule where attempt 2, 3, ... begins.
    for (let a = 2; a <= lane.attempts; a++) {
      const starts = lane.spans.filter((s) => s.attempt === a).map((s) => s.queuedMs);
      if (!starts.length) continue;
      const px = x(Math.min(...starts)) - 4;
      if (px < 0 || px > W) continue;
      children.push(<line key={`att-${a}`} className="tlc-attempt-divider" x1={px} x2={px} y1={y0 + 17} y2={y0 + LANE_H - 2} />);
      children.push(<text key={`attl-${a}`} className="tlc-attempt-label" x={px - 3} y={y0 + 24} textAnchor="end">#{a}</text>);
    }

    // Post-delivery spans fold into one neutral "issue closed" flag per merge.
    lane.closed.forEach((group, gi) => {
      const px = x(group.atMs);
      if (px <= -10 || px >= W + 10) return;
      const tipContent = closedTooltip(lane, group, t);
      children.push(
        <g key={`closed-${gi}`} className="tlc-closed">
          <line className="tlc-closed-line" x1={px} x2={px} y1={cy - 8} y2={cy + 8} />
          <path className="tlc-closed-flag" d={`M${px},${cy - 8} l7,2.5 l-7,2.5 z`} />
          <rect
            className="tlc-hit"
            data-tip=""
            tabIndex={-1}
            aria-label={tipLabel(tipContent)}
            x={px - 8}
            y={y0 + 16}
            width={16}
            height={LANE_H - 18}
            onMouseMove={(ev) => showTip(ev, tipContent)}
            onMouseLeave={hideTip}
            onFocus={(ev) => {
              onFocusLane?.(i);
              showTipAt(ev.currentTarget, tipContent);
            }}
            onBlur={hideTip}
            onKeyDown={onHitKeyDown}
            onClick={() => onSelectLane?.(lane.key)}
          />
        </g>
      );
    });

    const acc = {
      chipEnd: -Infinity,
      lastEnd: -Infinity,
      finalBox: null as { x0: number; x1: number } | null
    };
    lane.spans.forEach((s, si) => {
      if (s.postDelivery) return;
      // The work filter dims the spans it excludes; nothing is ever dropped.
      const dim = workFilter !== 'all' && !s.events.some((e) => workMatches(workFilter, e));
      const xq = x(s.queuedMs);
      const xs = s.startMs !== null ? x(s.startMs) : x(s.drawEndMs);
      const xe = x(s.drawEndMs);
      if (xe < -20 || xq > W + 20) return;
      const color = stageColor(s.stage);
      const instant = INSTANT_STAGES.has(s.stage);
      const inner: ReactNode[] = [];
      // Queue wait before the claim: a dashed lead-in in the stage's hue.
      if (xs - xq > 1 && s.outcome !== 'waiting') {
        inner.push(<line key="q" x1={xq} x2={xs} y1={cy} y2={cy} stroke={color} strokeWidth={2} strokeDasharray="3 3" opacity={0.75} />);
      }

      let box: { x0: number; x1: number };
      if (instant) {
        inner.push(<circle key="dot" className="tlc-instant" cx={xs} cy={cy} r={3.6} fill={color} />);
        box = { x0: xs - 4, x1: xs + 4 };
      } else {
        // Very short runs keep their true width (at least 2 px) and get a
        // chip with the stage initial above them.
        const short = s.outcome !== 'waiting' && xe - xs < 7;
        const chip = short && stageIndex(s.stage) >= 3;
        let x0 = xs;
        let width = short ? Math.max(xe - xs, 2) : Math.max(xe - xs, 4);
        if (s.outcome === 'waiting') {
          // Waiting: an outline only, from the queue time.
          x0 = xq;
          width = Math.max(xe - xq, 6);
          inner.push(
            <rect
              key="bar"
              x={x0 + 0.75}
              y={cy - BAR_H / 2 + 0.75}
              width={width - 1.5}
              height={BAR_H - 1.5}
              rx={4}
              fill="none"
              stroke={color}
              strokeWidth={1.5}
              strokeDasharray="4 2"
            />
          );
        } else {
          const fill = s.outcome === 'blocked' || s.outcome === 'quarantined' ? `url(#tlc-hatch-${theme}-${s.stage})` : color;
          inner.push(<rect key="bar" className="tlc-bar" x={x0} y={cy - BAR_H / 2} width={width} height={BAR_H} rx={4} fill={fill} />);
          if (s.outcome === 'running') {
            inner.push(<rect key="run" x={x0} y={cy - BAR_H / 2} width={width} height={BAR_H} rx={4} fill={`url(#tlc-stripes-${theme})`} />);
            inner.push(<path key="arrow" d={`M${x0 + width - 1},${cy - BAR_H / 2} l6,${BAR_H / 2} l-6,${BAR_H / 2} z`} fill={color} />);
          }
          if (s.outcome === 'failed' || s.outcome === 'stopped-safely') {
            inner.push(
              <rect key="in" x={x0 + 0.5} y={cy - BAR_H / 2 + 0.5} width={width - 1} height={BAR_H - 1} rx={4} fill="none" stroke="#f0efec" strokeWidth={1} opacity={0.7} />
            );
          }
          // Model calls (generative): ticks along the bottom edge. Tekton
          // tool runs (automated): a span along the top edge. The work
          // filter hides the class it excludes.
          if (width > 30 && workFilter !== 'automated') {
            s.calls.forEach((c, ci) => {
              const px = x(c.t);
              if (px > x0 + 2 && px < x0 + width - 2) {
                inner.push(<line key={`g${ci}`} className="tlc-gen-tick" x1={px} x2={px} y1={cy + BAR_H / 2 - 5} y2={cy + BAR_H / 2 - 1} />);
              }
            });
          }
          if (width > 30 && workFilter !== 'generative') {
            s.tools.forEach((r, ri) => {
              const a = Math.max(x(r.t - (r.durationMs || 0)), x0 + 2);
              const b = Math.min(x(r.t), x0 + width - 2);
              if (b > a) inner.push(<line key={`tr${ri}`} className="tlc-tool-run" x1={a} x2={Math.max(b, a + 2)} y1={cy - BAR_H / 2 + 2.5} y2={cy - BAR_H / 2 + 2.5} />);
            });
          }
        }
        if (chip) {
          // Neighbouring chips line up to the right; a hairline ties each to its run.
          const tx = x0 + width / 2;
          const cx = Math.max(tx, acc.chipEnd + 11);
          inner.push(<rect key="chip" x={cx - 5} y={cy - BAR_H / 2 - 12} width={10} height={10} rx={2.5} fill={color} />);
          inner.push(<text key="chipt" className={`tlc-chip-label${fillInkClass(color)}`} x={cx} y={cy - BAR_H / 2 - 4} textAnchor="middle">{stageInitial(s.stage)}</text>);
          if (cx !== tx) inner.push(<line key="chipl" x1={cx - 5} x2={tx} y1={cy - BAR_H / 2 - 2} y2={cy - BAR_H / 2} stroke={color} strokeWidth={1} />);
          acc.chipEnd = cx;
        }
        const badged = s.outcome === 'failed' || s.outcome === 'stopped-safely' || s.outcome === 'blocked' || s.outcome === 'quarantined';
        const room = width - (badged ? 10 : s.outcome === 'completed' ? 14 : 4) - 6;
        const name = stageNameOf(t, s.stage) + (s.attempt > 1 && s.stage === 'execution' ? ` #${s.attempt}` : '');
        const label = room >= name.length * 6.3 ? name : room >= 9 ? stageInitial(s.stage) : '';
        if (label) {
          // Outline and hatched bars show the surface through, so their label
          // keeps the theme text ink; solid fills pick an ink per fill
          // luminance (see fillInkClass).
          const onSurface = s.outcome === 'waiting' || s.outcome === 'blocked' || s.outcome === 'quarantined';
          inner.push(
            <text
              key="lbl"
              className={`tlc-bar-label${onSurface ? ' tlc-bar-label--light' : fillInkClass(color)}`}
              x={x0 + 5}
              y={cy + 4}
            >
              {label}
            </text>
          );
        }
        if (s.outcome === 'completed' && width > 22) inner.push(<Check key="chk" cx={x0 + width - 8} cy={cy} />);
        // Badges go on a layer above every bar, so a retry that starts right
        // after a stop cannot cover the stop's glyph.
        if (badged) {
          overlayNodes.push(
            <g key={`badge-${lane.key}-${si}`} opacity={dim ? 0.28 : 1}>
              <OutcomeBadge outcome={s.outcome} cx={x0 + width} cy={cy} />
            </g>
          );
        }
        box = { x0: Math.min(xq, x0), x1: x0 + width + (badged ? 8 : 6) };
      }
      acc.lastEnd = Math.max(acc.lastEnd, box.x1);
      if (s === lane.final) acc.finalBox = box;
      const tipContent = spanTooltip(lane, s, t, nowMs);
      children.push(
        <g key={`span-${si}`} opacity={dim ? 0.28 : 1}>
          {inner}
          <rect
            className="tlc-hit"
            data-tip=""
            tabIndex={-1}
            aria-label={tipLabel(tipContent)}
            x={box.x0 - 3}
            y={y0 + 16}
            width={Math.max(box.x1 - box.x0, 6) + 6}
            height={LANE_H - 18}
            onMouseMove={(ev) => showTip(ev, tipContent)}
            onMouseLeave={hideTip}
            onFocus={(ev) => {
              onFocusLane?.(i);
              showTipAt(ev.currentTarget, tipContent);
            }}
            onBlur={hideTip}
            onKeyDown={onHitKeyDown}
            onClick={() => onSelectLane?.(lane.key)}
          />
        </g>
      );
    });

    // The diagnostic of a failed or blocked lane's final stop is always
    // shown, after its last bar (the label's summary line repeats it).
    if (acc.finalBox && lane.final && lane.final.diagnostic) {
      const cls = `tlc-diag${lane.classification === 'blocked' ? ' tlc-diag--blocked' : ''}`;
      const tx = Math.max(acc.finalBox.x1, acc.lastEnd) + 6;
      const width = lane.final.diagnostic.length * 6.9;
      // Near the right edge the text goes before the lane's first bar instead.
      if (tx + width < W - 4) {
        children.push(<text key="diag" className={cls} x={tx} y={y0 + LANE_H - 9}>{lane.final.diagnostic}</text>);
      } else {
        const first = Math.min(...lane.spans.map((o) => x(o.queuedMs)));
        if (first - width - 8 > 0) {
          children.push(<text key="diag" className={cls} x={first - 8} y={y0 + LANE_H - 9} textAnchor="end">{lane.final.diagnostic}</text>);
        }
      }
    }

    // Marker row above the bars; overlapping markers cluster.
    const my = y0 + 9;
    clusterMarkers(lane.markers, MARKER_CLUSTER_PX * msPerPx).forEach((c, ci) => {
      const px0 = x(c.t0Ms);
      const px1 = x(c.t1Ms);
      const px = (px0 + px1) / 2;
      if (px < -10 || px > W + 10) return;
      const tipContent = markerTooltip(lane, c.items, t);
      children.push(
        <g key={`mk-${ci}`} className="tlc-marker">
          <MarkerGlyph type={c.top.type} px={px} cy={my} />
          {c.items.length > 1 && (
            <>
              <rect className="tlc-count-badge" x={px + 5} y={my - 8} width={13} height={11} rx={5.5} />
              <text className="tlc-count" x={px + 11.5} y={my + 0.6} textAnchor="middle">
                {c.items.length > 9 ? '9+' : c.items.length}
              </text>
            </>
          )}
          <rect
            className="tlc-hit"
            data-tip=""
            tabIndex={-1}
            aria-label={tipLabel(tipContent)}
            x={px0 - 9}
            y={my - 9}
            width={px1 - px0 + 18 + (c.items.length > 1 ? 12 : 0)}
            height={18}
            onMouseMove={(ev) => showTip(ev, tipContent)}
            onMouseLeave={hideTip}
            onFocus={(ev) => {
              onFocusLane?.(i);
              showTipAt(ev.currentTarget, tipContent);
            }}
            onBlur={hideTip}
            onKeyDown={onHitKeyDown}
            onClick={() => onSelectLane?.(lane.key)}
          />
        </g>
      );
    });

    laneNodes.push(
      <g key={lane.key} data-lane={lane.key} data-index={i}>
        {children}
      </g>
    );
  });

  return (
    <div className={`tlc tlc--${theme}${reducedMotion ? ' tlc--reduced' : ''}`}>
      <div className="tlc-axis-row">
        <div className="tlc-lane-head">
          <span>{t('lanes.head')}</span>
          <span className="tlc-tz" title={tzName}>{tzOffset}</span>
        </div>
        <svg className="tlc-axis" viewBox={`0 0 ${W} ${AXIS_H}`} width={W} height={AXIS_H} aria-hidden="true">
          {ticks.map((tk, i) => (
            <g key={tk.t} className={`tlc-tick${tk.major ? ' tlc-tick--major' : ''}`}>
              <title>{fmtUTC(tk.t)}</title>
              <line x1={tk.px} x2={tk.px} y1={24} y2={34} />
              <text x={tk.px + 4} y={20}>{tk.major || i === 0 ? `${fmtDate(tk.t).slice(5)} ${fmtClock(tk.t)}` : fmtClock(tk.t)}</text>
            </g>
          ))}
          {nowVisible && (
            <g className="tlc-tick">
              <title>{`${t('now')} · ${fmtUTC(nowMs)}`}</title>
              <rect className="tlc-now-pill" x={nx - nowPillW / 2} y={22} width={nowPillW} height={12} rx={3} />
              <text className="tlc-now-label" x={nx} y={31} textAnchor="middle">{nowPillLabel}</text>
            </g>
          )}
        </svg>
      </div>
      <div className="tlc-body">
        <div className="tlc-labels" ref={labelsRef} role="list" aria-label={t('lanes.aria')}>
          {lanes.map((lane, index) => (
            <LaneLabel
              key={lane.key}
              lane={lane}
              index={index}
              count={lanes.length}
              nowMs={nowMs}
              t={t}
              selected={selectedLaneKey === lane.key}
              tabbable={index === focusTarget}
              singleRepo={singleRepo}
              onSelectLane={onSelectLane}
              onFocusLane={onFocusLane}
              onLaneKeyDown={onLaneKeyDown}
            />
          ))}
        </div>
        <div className="tlc-chart-box" ref={boxRef}>
          <svg
            className="tlc-chart"
            viewBox={`0 0 ${W} ${height}`}
            width={W}
            height={height}
            role="img"
            aria-label={t('chart.aria')}
          >
            {defs}
            <g>{grid}</g>
            {laneNodes}
            <g>{overlayNodes}</g>
            {nowVisible && <line className="tlc-now-line" x1={nx} x2={nx} y1={0} y2={height} />}
          </svg>
        </div>
      </div>
      {tip && (
        <div ref={tipRef} className="tlc-tooltip" role="tooltip" style={{ left: tip.left, top: tip.top }}>
          <div className="tlc-tooltip-title">{tip.content.title}</div>
          <dl>
            {tip.content.rows.map(([k, v], i) => (
              <Fragment key={i}>
                <dt>{k}</dt>
                <dd>{v}</dd>
              </Fragment>
            ))}
          </dl>
        </div>
      )}
    </div>
  );
}
