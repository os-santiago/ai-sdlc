// Timeline model of the flow console: a pure, typed port of the lane fold of
// ui/app.js (laneKey/addEvent/buildLane/markPostDelivery, the lane filters and
// sorts, and the funnel) plus the work-class helpers of ui/work.js. No DOM and
// no fetch: callers own the clock and the pixel scale.
import type { FlowEvent, SnapshotElement } from '../types';

// The outer loop (flow-event v3, delivery-controller) follows the merge, in
// flow order.
export const STAGE_ORDER = ['intake', 'admission', 'planning', 'execution', 'verification', 'review', 'publication', 'external-review', 'merge', 'build', 'release', 'deploy', 'production-verify'];
export const STAGE_INITIAL: Record<string, string> = { intake: 'I', admission: 'A', planning: 'P', execution: 'G', verification: 'V', review: 'R', publication: 'P', 'external-review': 'E', merge: 'M', build: 'B', release: 'L', deploy: 'D', 'production-verify': 'O' };
// Categorical hues validated for the dark and light surfaces, assigned in flow
// order; STAGE_COLOR is the dark set the legacy timeline draws with.
export const STAGE_COLORS = {
  dark: { intake: '#8f8e86', admission: '#8f8e86', planning: '#8f8e86', execution: '#3987e5', verification: '#d95926', review: '#199e70', publication: '#c98500', 'external-review': '#2fa5b5', merge: '#d55181', build: '#7a6fd0', release: '#5b8f3a', deploy: '#b0603a', 'production-verify': '#3a9a8f' },
  light: { intake: '#8f8e86', admission: '#8f8e86', planning: '#8f8e86', execution: '#3987e5', verification: '#eb6834', review: '#1baf7a', publication: '#eda100', 'external-review': '#33b5c6', merge: '#e87ba4', build: '#9188e0', release: '#6fa84a', deploy: '#c9744a', 'production-verify': '#4ab3a7' }
} as const;
export const STAGE_COLOR: Record<string, string> = { ...STAGE_COLORS.dark };

/** The stage palette of one theme, for chrome swatches that must match the
 * chart's bars in the same theme. */
export function stageColors(theme: 'light' | 'dark'): Record<string, string> {
  return { ...STAGE_COLORS[theme] };
}

// Instant stages draw as a dot and can never be "running": intake and planning.
export const INSTANT_STAGES: ReadonlySet<string> = new Set(['intake', 'planning']);

// The server-labelled steps that close an issue after its merge fold into the
// lane's neutral "closed" flag instead of staying visible problem segments.
const CLOSURE_STEPS: ReadonlySet<string> = new Set(['issue-closed', 'after-issue-closed']);
// A rejection labelled after-work-stopped refused a later revision after the
// work had already ended: visible, but never the lane's final stage.
export const AFTER_STOP = 'after-work-stopped';

export type MarkerType = 'stale' | 'blocked' | 'quarantined' | 'degraded' | 'retried';
export const MARKER_PRIORITY: Record<MarkerType, number> = { quarantined: 5, blocked: 4, degraded: 3, stale: 2, retried: 1 };
// Markers closer than this many pixels merge into one counted badge; callers
// convert it to a time gap with their view's ms-per-pixel ratio.
export const MARKER_CLUSTER_PX = 15;

export type SpanOutcome = 'waiting' | 'running' | 'completed' | 'failed' | 'stopped-safely' | 'blocked' | 'quarantined';
export type LaneClassification = 'inflight' | 'delivered' | 'failed' | 'blocked';
export type LaneSortOrder = 'recent' | 'problems';
export type WorkClass = 'generative' | 'automated';
export type RangePreset = 1 | 6 | 24 | 'fit';
export interface TimeWindow { minMs: number; maxMs: number }

// 'problems' sorts by severity first: blocked, then failed, inflight, delivered.
const STATUS_RANK: Record<LaneClassification, number> = { blocked: 0, failed: 1, inflight: 2, delivered: 3 };

/** A contract event plus the two fields the fold computes: parsed time and the
 * post-delivery flag markPostDelivery stamps on events of folded spans. */
export interface TimedFlowEvent extends FlowEvent {
  t: number;
  postDelivery: boolean;
}

/** One stage bar of a lane: the events of one (attempt, stage) — intake and
 * admission get one span per event, external-review one per round. */
export interface LaneSpan {
  stage: string;
  attempt: number;
  workItem?: string;
  /** Time of the span's first event. */
  firstMs: number;
  /** First non-stale 'waiting' event, or the span's start/first time. */
  queuedMs: number;
  /** First 'started'/'progressed' time (minus declared duration), null while only queued. */
  startMs: number | null;
  /** Terminal event time, null while the stage is in flight. */
  endMs: number | null;
  /** What the bar draws through: endMs, or nowMs while the span is open. */
  drawEndMs: number;
  lastAtMs: number;
  outcome: SpanOutcome;
  diagnostic: string;
  /** End not reached and not an instant stage: the bar is still growing. */
  open: boolean;
  /** Folded into a post-merge closed group: neutral, never a problem. */
  postDelivery: boolean;
  /** Admission 'after-work-stopped' refusal: visible, but never the final stage. */
  afterStop: boolean;
  terminal: TimedFlowEvent | null;
  stale: TimedFlowEvent | null;
  blocked: TimedFlowEvent | null;
  quarantined: TimedFlowEvent | null;
  retried: TimedFlowEvent | null;
  degraded: TimedFlowEvent[];
  events: TimedFlowEvent[];
  /** 'progressed' model-call events (generative ticks). */
  calls: TimedFlowEvent[];
  /** 'progressed' tool-call events of execution (automated tool runs). */
  tools: TimedFlowEvent[];
  /** Other 'progressed' events (automated effect steps). */
  effects: number;
}

export interface LaneMarker {
  type: MarkerType;
  event: TimedFlowEvent;
}

/** Markers that would overlap merge into one counted badge; `top` is the
 * highest-priority item (MARKER_PRIORITY, first wins ties). */
export interface MarkerCluster {
  t0Ms: number;
  t1Ms: number;
  items: LaneMarker[];
  top: LaneMarker;
}

/** A neutral post-merge flag: intake revisions and the server-labelled
 * issue-closed admissions that fold into one group per merge. */
export interface ClosedGroup {
  atMs: number;
  spans: LaneSpan[];
}

export interface Lane {
  key: string;
  label: string;
  repository: string;
  issue: number;
  workItem: string;
  /** All events of the lane, sorted by time then stage order. */
  events: TimedFlowEvent[];
  spans: LaneSpan[];
  markers: LaneMarker[];
  closed: ClosedGroup[];
  classification: LaneClassification;
  /** STATUS_RANK value: lower is worse, drives sort 'problems'. */
  problemScore: number;
  attempts: number;
  components: Set<string>;
  /** 'blocked' | 'queued' | the open span's stage | null — what the funnel counts. */
  current: string | null;
  currentSpan: LaneSpan | null;
  /** The span that ended the work: the block/quarantine or the last non-completed stop. */
  final: LaneSpan | null;
  /** Earliest queuedMs across spans (nowMs for an empty lane). */
  firstMs: number;
  /** Latest drawEndMs across spans. */
  lastMs: number;
  /** Newest event time — sorting uses this, not the open bars' drawEnd. */
  lastActivityMs: number;
  /** firstMs -> first completed merge, null while undelivered. */
  deliveryMs: number | null;
  /** Non-quiet failed/stopped-safely spans (the summary's stop count). */
  stopped: number;
  hasOpen: boolean;
}

export interface LaneFilter {
  status?: LaneClassification | 'all';
  work?: WorkClass | 'all';
  component?: string;
  issueText?: string;
  /** Funnel band key: only lanes whose current station it is. */
  current?: string;
}

export interface FunnelBand {
  key: string;
  stage?: string;
  swatch?: 'outline' | 'hatch';
  count: number;
}

// The funnel bands of the legacy header strip, in order.
const FUNNEL_BANDS: { key: string; stage?: string; swatch?: 'outline' | 'hatch' }[] = [
  { key: 'queued', swatch: 'outline' },
  { key: 'execution', stage: 'execution' },
  { key: 'verification', stage: 'verification' },
  { key: 'review', stage: 'review' },
  { key: 'publication', stage: 'publication' },
  { key: 'external-review', stage: 'external-review' },
  { key: 'merge', stage: 'merge' },
  { key: 'blocked', swatch: 'hatch' }
];

const stageIndex = (stage: string) => STAGE_ORDER.indexOf(stage);

/** Stable lane key: repository#issue for issue work, work-item/<id> otherwise. */
export function laneKeyOf(e: FlowEvent): string {
  if (e.issue) return `${e.repository || ''}#${e.issue}`;
  return `work-item/${e.workItem}`;
}

/** Human label: the issue number for issue lanes, the work item's short id. */
export function laneLabelOf(key: string): string {
  const hash = key.lastIndexOf('#');
  if (hash >= 0) return key.slice(hash);
  if (key.startsWith('work-item/')) return key.slice(10, 18);
  return key;
}

// ---------- work classes (port of ui/work.js) ----------
// An event is generative only when the server says so; anything else,
// including an event without the field, is automated.
export function workOf(e: FlowEvent): WorkClass {
  return e && e.work === 'generative' ? 'generative' : 'automated';
}

export function workMatches(filter: string | undefined, e: FlowEvent): boolean {
  return !filter || filter === 'all' || workOf(e) === filter;
}

// revises reports whether e, received under the id of the already held event
// old, is a revision: the server sends an id again only to revise it (a
// verification refusal read before its stop record was readable), and then
// its time, duration or attributes differ.
export function revises(old: FlowEvent | undefined, e: FlowEvent): boolean {
  return !!old && !!e && (old.time !== e.time || old.durationMs !== e.durationMs ||
    JSON.stringify(old.attributes || {}) !== JSON.stringify(e.attributes || {}));
}

/** Events that count for neither problems nor trends: post-delivery folds and
 * the after-work-stopped admission refusals. */
export function quietEvent(e: FlowEvent & { postDelivery?: boolean }): boolean {
  return !!e.postDelivery || e.step === AFTER_STOP;
}

const isToolRun = (e: FlowEvent) => e.stage === 'execution' && e.step === 'tool-call' && e.kind === 'progressed';

// While events fold in, outcome and queuedMs are undecided; the finalize pass
// assigns both before any span is exposed.
type SpanDraft = Omit<LaneSpan, 'outcome' | 'queuedMs'> & {
  outcome: SpanOutcome | null;
  queuedMs: number | null;
};

interface LaneDraft {
  key: string;
  repository: string;
  issue: number;
  workItem: string;
  events: TimedFlowEvent[];
}

// After a merge, intake sees the closed issue and admission records the
// server-labelled issue-closed step (and sometimes refuses the closed issue's
// next revisions). From each merge up to the first accepted admission or new
// work item, those segments and the intake revisions leading to them fold
// into one neutral "closed" flag per merge.
function markPostDelivery(list: SpanDraft[], merges: SpanDraft[]): ClosedGroup[] {
  const closed: ClosedGroup[] = [];
  for (const s of list) s.postDelivery = false;
  const ordered = list.slice().sort((a, b) => a.firstMs - b.firstMs);
  const step = (s: SpanDraft) => (s.terminal || s.events[0]).step;
  const closure = (s: SpanDraft) => s.stage === 'admission' && s.outcome !== 'blocked' && CLOSURE_STEPS.has(step(s) || '');
  merges.forEach((m, i) => {
    const mEnd = m.endMs || 0;
    const next = merges[i + 1] ? (merges[i + 1].endMs || 0) : Infinity;
    let stop = next;
    for (const s of ordered) {
      if (s.firstMs < mEnd || s.firstMs >= stop) continue;
      if (s.stage === 'planning' || (s.stage === 'admission' && s.outcome === 'completed' && !closure(s))) stop = s.firstMs;
    }
    let group: ClosedGroup | null = null;
    ordered.forEach((s, k) => {
      if (s.firstMs < mEnd || s.firstMs >= stop || stageIndex(s.stage) >= 2) return;
      let fold = closure(s);
      if (s.stage === 'intake') {
        const adm = ordered.slice(k + 1).find((x) => x.stage === 'admission');
        fold = adm ? adm.firstMs < stop && closure(adm) : true;
      }
      if (!fold) return;
      s.postDelivery = true;
      if (!group) closed.push(group = { atMs: s.firstMs, spans: [] });
      // Spans reach here already finalized, so the draft is a full LaneSpan.
      group.spans.push(s as LaneSpan);
    });
  });
  for (const s of list) for (const e of s.events) e.postDelivery = s.postDelivery;
  return closed;
}

// Build the stage segments of one lane: one per (attempt, stage), in order.
function buildLane(draft: LaneDraft, nowMs: number): Lane {
  const events = draft.events.slice().sort((a, b) => a.t - b.t || stageIndex(a.stage) - stageIndex(b.stage));
  const segments = new Map<string, SpanDraft>();
  const markers: LaneMarker[] = [];
  let attempts = 0;
  for (const e of events) {
    const attempt = e.attempt || 0;
    attempts = Math.max(attempts, attempt);
    // External review: one segment per round; replies outside a round
    // (round 0) form a short segment of their own.
    const key = (stageIndex(e.stage) < 3 ? 'pre' : `${e.workItem}/${attempt}`) + '/' + e.stage +
      (e.stage === 'admission' || e.stage === 'intake' ? '/' + e.id
        : e.stage === 'planning' ? '/' + (e.workItem || '')
          : e.stage === 'external-review' ? '/' + ((e.attributes && e.attributes.round) || '0')
            : '');
    let s = segments.get(key);
    if (!s) {
      s = {
        stage: e.stage, attempt, workItem: e.workItem, firstMs: e.t, queuedMs: null, startMs: null,
        endMs: null, outcome: null, diagnostic: '', events: [], calls: [], tools: [], effects: 0,
        stale: null, blocked: null, quarantined: null, degraded: [], retried: null, terminal: null,
        lastAtMs: e.t, drawEndMs: e.t, open: false, postDelivery: false, afterStop: false
      };
      segments.set(key, s);
    }
    s.events.push(e);
    s.lastAtMs = Math.max(s.lastAtMs, e.t);
    switch (e.kind) {
      case 'waiting':
        if (e.diagnostic === 'stale-wait') { s.stale = e; markers.push({ type: 'stale', event: e }); }
        else if (s.queuedMs === null) s.queuedMs = e.t;
        break;
      case 'started': if (s.startMs === null) s.startMs = e.t; break;
      case 'progressed':
        if (e.step === 'model-call') s.calls.push(e); else if (isToolRun(e)) s.tools.push(e); else s.effects++;
        if (s.startMs === null) s.startMs = e.t - (e.durationMs || e.latencyMs || 0);
        break;
      case 'completed': case 'failed': case 'stopped-safely':
        s.endMs = e.t; s.outcome = e.kind as SpanOutcome; s.diagnostic = e.diagnostic || ''; s.terminal = e;
        if (s.startMs === null) s.startMs = e.t - (e.durationMs || 0);
        break;
      case 'blocked': s.blocked = e; markers.push({ type: 'blocked', event: e }); break;
      case 'quarantined': s.quarantined = e; markers.push({ type: 'quarantined', event: e }); break;
      case 'degraded': s.degraded.push(e); markers.push({ type: 'degraded', event: e }); break;
      case 'retried': s.retried = e; markers.push({ type: 'retried', event: e }); break;
    }
  }
  const list: SpanDraft[] = [];
  for (const s of segments.values()) {
    if (s.queuedMs === null) s.queuedMs = s.startMs !== null ? Math.min(s.startMs, s.firstMs) : s.firstMs;
    if (s.startMs === null) s.startMs = s.endMs !== null ? s.endMs : (s.blocked ? s.queuedMs : null);
    if (s.endMs !== null && s.startMs !== null && s.startMs > s.endMs) s.startMs = s.endMs;
    s.open = s.endMs === null && !INSTANT_STAGES.has(s.stage);
    // Replies outside any round have no round start or end: a finished step.
    if (s.stage === 'external-review' && s.endMs === null && !s.blocked && !s.events.some((e) => e.step === 'round')) {
      s.endMs = s.lastAtMs; s.outcome = 'completed'; s.open = false;
    }
    if (s.quarantined) { s.outcome = 'quarantined'; s.diagnostic = s.diagnostic || s.quarantined.diagnostic || ''; }
    else if (s.endMs === null) {
      if (s.blocked) { s.outcome = 'blocked'; s.diagnostic = s.blocked.diagnostic || ''; }
      else if (s.startMs !== null) s.outcome = 'running';
      else s.outcome = 'waiting';
      if (INSTANT_STAGES.has(s.stage)) { s.outcome = 'completed'; s.endMs = s.firstMs; s.startMs = s.firstMs; s.open = false; }
    }
    if (s.stage === 'admission' && s.blocked) { s.endMs = s.blocked.t; s.open = false; s.outcome = 'blocked'; }
    s.drawEndMs = s.endMs !== null ? s.endMs : nowMs;
    s.afterStop = s.stage === 'admission' && !!s.terminal && s.terminal.step === AFTER_STOP;
    list.push(s);
  }
  list.sort((a, b) => (a.queuedMs || 0) - (b.queuedMs || 0) || stageIndex(a.stage) - stageIndex(b.stage));
  const spans = list as LaneSpan[];
  markers.sort((a, b) => a.event.t - b.event.t);
  const components = new Set(events.map((e) => e.component));
  // Lane status and where its work is now, from the newest work.
  const merges = spans.filter((s) => s.stage === 'merge' && s.outcome === 'completed').sort((a, b) => (a.endMs || 0) - (b.endMs || 0));
  const merged = merges[0] || null;
  const lastMerge = merges[merges.length - 1] || null;
  const closed = markPostDelivery(list, merges);
  // Status comes from the work after the most recent merge: a reopened
  // issue's refusal, block or new work shows; before that merge, delivered.
  const after = lastMerge ? spans.filter((s) => !s.postDelivery && s.firstMs >= (lastMerge.endMs || 0)) : spans;
  const open = after.filter((s) => s.open && s.outcome !== 'quarantined');
  const problem = after.filter((s) => s.outcome === 'quarantined' || (s.outcome === 'blocked' && (s.open || s.stage === 'admission'))).pop();
  const lastTerminal = after.filter((s) => s.endMs !== null && !INSTANT_STAGES.has(s.stage) && !s.afterStop)
    .sort((a, b) => (a.endMs || 0) - (b.endMs || 0)).pop();
  let classification: LaneClassification;
  let final: LaneSpan | null = null;
  if (problem) { classification = 'blocked'; final = problem; }
  else if (open.length) classification = 'inflight';
  else if (lastTerminal && lastTerminal.outcome !== 'completed') { classification = 'failed'; final = lastTerminal; }
  else if (merged) classification = 'delivered';
  else classification = 'inflight';
  const currentSpan = open.length ? open[open.length - 1] : null;
  const current = classification === 'blocked' ? 'blocked' : currentSpan ? (currentSpan.outcome === 'waiting' ? 'queued' : currentSpan.stage) : null;
  const firstMs = list.length ? Math.min(...list.map((s) => s.queuedMs || 0)) : nowMs;
  const lastMs = list.length ? Math.max(...list.map((s) => s.drawEndMs)) : nowMs;
  return {
    key: draft.key,
    label: laneLabelOf(draft.key),
    repository: draft.repository,
    issue: draft.issue,
    workItem: draft.workItem,
    events,
    spans,
    markers,
    closed,
    classification,
    problemScore: STATUS_RANK[classification],
    attempts,
    components,
    current,
    currentSpan,
    final,
    firstMs,
    lastMs,
    lastActivityMs: events.length ? events[events.length - 1].t : firstMs,
    deliveryMs: merged ? (merged.endMs || 0) - firstMs : null,
    stopped: spans.filter((s) => !s.postDelivery && !s.afterStop && (s.outcome === 'failed' || s.outcome === 'stopped-safely')).length,
    hasOpen: spans.some((s) => s.open)
  };
}

/** Fold a snapshot or stream batch into lanes. Duplicate ids keep the first
 * copy unless the later one revises it (time, duration or attributes), like
 * the legacy addEvent. Lanes come back in first-seen order; sortLanes orders
 * them for display. nowMs bounds open spans (their drawEnd). */
export function buildLanes(elements: SnapshotElement[], nowMs: number = Date.now()): Lane[] {
  const seen = new Map<string, TimedFlowEvent>();
  const drafts = new Map<string, LaneDraft>();
  for (const el of elements) {
    if (!el || !el.event || typeof el.event.time !== 'string') continue;
    const e: TimedFlowEvent = { ...el.event, t: Date.parse(el.event.time), postDelivery: false };
    const old = seen.get(e.id);
    if (old) {
      if (!revises(old, e)) continue;
      const lane = drafts.get(laneKeyOf(old));
      if (lane) lane.events = lane.events.filter((x) => x.id !== e.id);
      seen.delete(e.id);
    }
    seen.set(e.id, e);
    const key = laneKeyOf(e);
    let lane = drafts.get(key);
    if (!lane) {
      lane = { key, repository: e.repository || '', issue: e.issue || 0, workItem: e.workItem || '', events: [] };
      drafts.set(key, lane);
    }
    if (!lane.repository && e.repository) lane.repository = e.repository;
    lane.events.push(e);
  }
  return Array.from(drafts.values()).map((d) => buildLane(d, nowMs));
}

/** Cluster markers that are closer than gapMs (MARKER_CLUSTER_PX converted to
 * milliseconds by the caller's scale). Markers must be sorted by time, as
 * buildLanes returns them. */
export function clusterMarkers(markers: LaneMarker[], gapMs: number): MarkerCluster[] {
  const out: MarkerCluster[] = [];
  for (const m of markers) {
    const t = m.event.t;
    const last = out[out.length - 1];
    if (last && t - last.t1Ms < gapMs) { last.items.push(m); last.t1Ms = t; }
    else out.push({ t0Ms: t, t1Ms: t, items: [m], top: m });
  }
  for (const c of out) c.top = c.items.reduce((a, m) => (MARKER_PRIORITY[m.type] > MARKER_PRIORITY[a.type] ? m : a), c.items[0]);
  return out;
}

/** The lane filters of the legacy header strip. issueText is the substring
 * query: an exact issue number or a substring of "repository#issue workItem".
 * The work filter keeps lanes that carry at least one event of the class —
 * legacy only dimmed bars on it, never removed lanes; this is the list-level
 * equivalent. */
export function filterLanes(lanes: Lane[], opts: LaneFilter = {}): Lane[] {
  const q = (opts.issueText || '').trim().toLowerCase().replace(/^#/, '');
  return lanes.filter((l) => {
    if (opts.status && opts.status !== 'all' && l.classification !== opts.status) return false;
    if (opts.current && l.current !== opts.current) return false;
    if (opts.component && !l.components.has(opts.component)) return false;
    if (opts.work && opts.work !== 'all' && !l.events.some((e) => workMatches(opts.work, e))) return false;
    if (q) {
      const value = `${l.repository}#${l.issue} ${l.workItem}`.toLowerCase();
      if (String(l.issue) !== q && !value.includes(q)) return false;
    }
    return true;
  });
}

/** 'recent': newest activity first, then newest first time. 'problems':
 * severity first (blocked, failed, inflight, delivered), then newest activity. */
export function sortLanes(lanes: Lane[], order: LaneSortOrder): Lane[] {
  const out = lanes.slice();
  if (order === 'problems') out.sort((a, b) => a.problemScore - b.problemScore || b.lastActivityMs - a.lastActivityMs);
  else out.sort((a, b) => b.lastActivityMs - a.lastActivityMs || b.firstMs - a.firstMs);
  return out;
}

/** The funnel bands: lanes counted by where their work is now (lane.current). */
export function funnelOf(lanes: Lane[]): FunnelBand[] {
  return FUNNEL_BANDS.map((b) => ({
    key: b.key,
    stage: b.stage,
    swatch: b.swatch,
    count: lanes.filter((l) => l.current === b.key).length
  }));
}

/** Time bounds of the lanes, padded like the legacy dataExtent: at least one
 * hour back for an empty set, always through nowMs, plus 3% or one minute. */
export function extentOf(lanes: Lane[], nowMs: number = Date.now()): TimeWindow {
  let lo = Infinity, hi = -Infinity;
  for (const l of lanes) { lo = Math.min(lo, l.firstMs); hi = Math.max(hi, l.lastMs); }
  if (!isFinite(lo)) { lo = nowMs - 3600e3; hi = nowMs; }
  hi = Math.max(hi, nowMs);
  const padding = Math.max(60e3, (hi - lo) * 0.03);
  return { minMs: lo - padding, maxMs: hi + padding };
}

/** The view window of a range button: 95% of the range behind nowMs, 5%
 * ahead; 'fit' uses the extent. The span clamps to [5 min, 8 days] centered,
 * like the legacy setView. */
export function rangeWindow(nowMs: number, range: RangePreset, extent: TimeWindow): TimeWindow {
  let t0: number, t1: number;
  if (range === 'fit') { t0 = extent.minMs; t1 = extent.maxMs; }
  else {
    const span = range * 3600e3;
    t0 = nowMs - span * 0.95;
    t1 = nowMs + span * 0.05;
  }
  const span = Math.min(Math.max(t1 - t0, 5 * 60e3), 8 * 86400e3);
  const mid = (t0 + t1) / 2;
  return { minMs: mid - span / 2, maxMs: mid + span / 2 };
}
