import { renderToStaticMarkup } from 'react-dom/server';
import { beforeAll, beforeEach, describe, expect, it, vi } from 'vitest';
import { FilterBar, RangeFollowControls, type TimelineFilter } from '../components/timeline/FilterBar';
import { FunnelNav } from '../components/timeline/FunnelNav';
import { ProblemsList, ProblemsPanel } from '../components/timeline/ProblemsPanel';
import { LaneDetailPanel, formatAttribute } from '../components/timeline/LaneDetailPanel';
import { LiveFeedPanel, feedRows } from '../components/timeline/LiveFeedPanel';
import { WorkStrip } from '../components/timeline/WorkStrip';
import { LegendSection } from '../components/timeline/LegendSection';
import type { Translate } from '../i18n';
import type { FlowEvent, SnapshotElement, WorkDocument } from '../types';
import { buildLanes, funnelOf } from '../utils/timeline';
import type { FunnelBand } from '../utils/timeline';

// The static-markup pattern of console-regressions.test.tsx, plus a props
// registry: mocked PatternFly controls record the props they receive so tests
// can invoke their onChange/onClick wiring without a DOM.
vi.mock('@patternfly/react-core', async () => {
  const React = await import('react');
  const g = globalThis as { __tlcCore?: { name: string; props: Record<string, any> }[] };
  g.__tlcCore = g.__tlcCore || [];
  const registry = g.__tlcCore;
  const passthrough = (tag: string) => ({ children }: any) => React.createElement(tag, null, children);
  const track = (name: string, tag: string) => (props: any) => {
    registry.push({ name, props });
    const dom: Record<string, any> = {};
    for (const k of [
      'className', 'aria-label', 'aria-pressed', 'title', 'id', 'type', 'role', 'href', 'target', 'rel',
      'placeholder', 'data-control', 'data-option'
    ]) {
      if (props && props[k] !== undefined) dom[k] = props[k];
    }
    return React.createElement(tag, dom, props?.children ?? props?.text ?? props?.label);
  };
  return {
    Button: track('Button', 'button'),
    Card: passthrough('section'),
    CardBody: passthrough('div'),
    CardTitle: ({ children, component: Component = 'div' }: any) => React.createElement(Component, null, children),
    Checkbox: track('Checkbox', 'label'),
    DescriptionList: passthrough('dl'),
    DescriptionListDescription: passthrough('dd'),
    DescriptionListGroup: passthrough('div'),
    DescriptionListTerm: passthrough('dt'),
    FormSelect: track('FormSelect', 'select'),
    FormSelectOption: ({ value, label }: any) => React.createElement('option', { value }, label),
    Panel: passthrough('section'),
    PanelHeader: passthrough('div'),
    PanelMain: passthrough('div'),
    PanelMainBody: passthrough('div'),
    TextInput: track('TextInput', 'input'),
    ToggleGroup: passthrough('div'),
    ToggleGroupItem: track('ToggleGroupItem', 'button')
  };
});

let en: Translate;
const registry = () => (globalThis as { __tlcCore?: { name: string; props: Record<string, any> }[] }).__tlcCore || [];
const findProps = (name: string, match: Record<string, unknown>) =>
  registry().find((r) => r.name === name && Object.entries(match).every(([k, v]) => r.props[k] === v))?.props;

beforeAll(async () => {
  (globalThis as any).window = {};
  // @ts-expect-error the shared legacy tables are a non-module browser script.
  await import('../../../ui/i18n.js');
  const tables = ((globalThis as typeof globalThis & { window?: { FLOW_I18N?: Record<string, Record<string, string>> } }).window?.FLOW_I18N || {}) as Record<string, Record<string, string>>;
  en = (key, vars) => {
    let value = tables.en[key] || key;
    if (vars) value = value.replace(/\{(\w+)\}/g, (match, name) => (vars[name] !== undefined ? String(vars[name]) : match));
    return value;
  };
});

beforeEach(() => {
  registry().length = 0;
});

// ---------- fixtures (same shapes as timeline-model.test.ts) ----------

const base = Date.parse('2026-12-01T08:00:00Z');
const at = (sec: number) => new Date(base + sec * 1000).toISOString();
const NOW = base + 7200e3;

let seq = 0;
function ev(partial: Partial<FlowEvent> & Pick<FlowEvent, 'stage' | 'kind' | 'time'>): FlowEvent {
  return {
    version: 'ai-sdlc.flow-event/v2',
    id: `ev-${++seq}`,
    component: 'worker',
    repository: 'org/one',
    issue: 1,
    workItem: 'wi-0001',
    ...partial
  };
}

const snapshot = (events: FlowEvent[]): SnapshotElement[] => events.map((event, i) => ({ cursor: i + 1, event }));

const blockedLane = (issue: number) =>
  buildLanes(snapshot([
    ev({ stage: 'verification', step: 'queued', kind: 'waiting', time: at(10), attempt: 1, issue, workItem: `wi-${issue}` }),
    ev({ stage: 'verification', kind: 'blocked', time: at(20), attempt: 1, issue, workItem: `wi-${issue}`, diagnostic: 'needs-clarification' })
  ]), NOW)[0];

const deliveredLane = () =>
  buildLanes(snapshot([
    ev({ stage: 'intake', step: 'observed', kind: 'completed', time: at(0), component: 'intake' }),
    ev({ stage: 'admission', step: 'admitted', kind: 'completed', time: at(5), component: 'admission-controller' }),
    ev({ stage: 'planning', kind: 'completed', time: at(10), component: 'planner' }),
    ev({ stage: 'execution', step: 'queued', kind: 'waiting', time: at(20), attempt: 1 }),
    ev({ stage: 'execution', step: 'claim', kind: 'started', time: at(30), attempt: 1 }),
    ev({ stage: 'execution', step: 'model-call', kind: 'progressed', time: at(60), attempt: 1, latencyMs: 5000, work: 'generative' }),
    ev({ stage: 'execution', step: 'model-call', kind: 'progressed', time: at(65), attempt: 1, latencyMs: 3000, work: 'generative' }),
    ev({ stage: 'execution', step: 'done', kind: 'completed', time: at(90), attempt: 1, durationMs: 60000, attributes: { sizeBytes: '2048', waitedMs: '1500', phase: 'apply' } }),
    ev({ stage: 'merge', step: 'claim', kind: 'started', time: at(100), attempt: 1, component: 'release-manager' }),
    ev({ stage: 'merge', step: 'verdict', kind: 'completed', time: at(110), attempt: 1, component: 'release-manager', durationMs: 4350 })
  ]), NOW)[0];

// ---------- FilterBar ----------

describe('FilterBar', () => {
  const value: TimelineFilter = { status: 'all', work: 'all', component: '', issueText: '', sort: 'recent', range: 24, follow: true, current: '' };

  it('renders every segment label and the work glyphs', () => {
    const html = renderToStaticMarkup(<FilterBar value={value} onChange={() => {}} t={en} />);
    for (const text of ['All', 'In flight', 'Delivered', 'Failed', 'Blocked', '⚙', '✦']) {
      expect(html).toContain(text);
    }
    // The work glyphs carry the shared identity classes (purple/teal).
    expect(html).toContain('tlc-work-glyph-generative');
    expect(html).toContain('tlc-work-glyph-automated');
    expect(html).toContain('#196 or repository');
    const controls = renderToStaticMarkup(<RangeFollowControls value={value} onChange={() => {}} t={en} />);
    for (const text of ['1 h', '6 h', '24 h', 'Fit', 'Follow now']) {
      expect(controls).toContain(text);
    }
  });

  it('emits a patched filter from each control', () => {
    const emitted: TimelineFilter[] = [];
    renderToStaticMarkup(<FilterBar value={value} onChange={(next) => emitted.push(next)} t={en} />);

    findProps('ToggleGroupItem', { 'data-control': 'status', 'data-option': 'failed' })!.onChange({} as any, true);
    expect(emitted.at(-1)).toEqual({ ...value, status: 'failed' });

    findProps('ToggleGroupItem', { 'data-control': 'work', 'data-option': 'generative' })!.onChange({} as any, true);
    expect(emitted.at(-1)).toEqual({ ...value, work: 'generative' });

    findProps('FormSelect', { 'aria-label': 'Component' })!.onChange({} as any, 'verifier');
    expect(emitted.at(-1)?.component).toBe('verifier');

    findProps('FormSelect', { 'aria-label': 'Sort' })!.onChange({} as any, 'problems');
    expect(emitted.at(-1)?.sort).toBe('problems');

    findProps('TextInput', { 'aria-label': 'Issue' })!.onChange({} as any, '#42');
    expect(emitted.at(-1)?.issueText).toBe('#42');

  });

  it('emits range and follow patches from the view controls', () => {
    const emitted: TimelineFilter[] = [];
    renderToStaticMarkup(<RangeFollowControls value={value} onChange={(next) => emitted.push(next)} t={en} />);

    findProps('ToggleGroupItem', { 'data-control': 'range', 'data-option': '6' })!.onChange({} as any, true);
    expect(emitted.at(-1)?.range).toBe(6);
    findProps('ToggleGroupItem', { 'data-control': 'range', 'data-option': 'fit' })!.onChange({} as any, true);
    expect(emitted.at(-1)?.range).toBe('fit');

    findProps('Button', { 'data-control': 'follow' })!.onClick({} as any);
    expect(emitted.at(-1)?.follow).toBe(false);
  });
});

// ---------- FunnelNav ----------

describe('FunnelNav', () => {
  const bands: FunnelBand[] = [
    { key: 'queued', swatch: 'outline', count: 2 },
    { key: 'execution', stage: 'execution', count: 3 },
    { key: 'merge', stage: 'merge', count: 0 },
    { key: 'blocked', swatch: 'hatch', count: 1 }
  ];

  it('renders band names, notes and counts', () => {
    const html = renderToStaticMarkup(<FunnelNav bands={bands} t={en} />);
    for (const text of ['Work now', 'Queued', 'waiting for a claim', 'Generating', 'Merging', 'Blocked', 'or quarantined']) {
      expect(html).toContain(text);
    }
    expect(html).toContain('tlc-funnel-count">2');
    expect(html).toContain('tlc-funnel-count">3');
    expect(html).toContain('tlc-funnel-count">1');
    expect(html).toContain('tlc-funnel-band tlc-zero');
  });

  it('renders native band buttons wired with their band key', () => {
    // Native <button> elements bypass the PatternFly props registry; without a
    // DOM the wiring is asserted structurally: one button per band carrying its
    // key, whose onClick (verified in the component) emits the band.
    const html = renderToStaticMarkup(<FunnelNav bands={bands} onBandClick={() => undefined} t={en} />);
    expect(html).toContain('data-control="funnel-band" data-option="execution"');
    expect(html.match(/data-control="funnel-band"/g)).toHaveLength(bands.length);
  });

  it('renders counts from funnelOf', () => {
    const lanes = [
      buildLanes(snapshot([ev({ stage: 'review', step: 'queued', kind: 'waiting', time: at(10), attempt: 1, issue: 1 })]), NOW)[0],
      buildLanes(snapshot([ev({ stage: 'verification', kind: 'blocked', time: at(10), attempt: 1, issue: 2, workItem: 'wi-2' })]), NOW)[0]
    ];
    const html = renderToStaticMarkup(<FunnelNav bands={funnelOf(lanes)} t={en} />);
    expect(html).toContain('tlc-funnel-count">1');
  });
});

// ---------- ProblemsPanel ----------

describe('ProblemsPanel', () => {
  const lanes = (n: number) => Array.from({ length: n }, (_x, i) => blockedLane(i + 1));

  it('caps the list at 10 rows with a more button', () => {
    const html = renderToStaticMarkup(<ProblemsPanel lanes={lanes(25)} t={en} />);
    expect(html).toContain('What is wrong now');
    expect(html.match(/<li>/g)).toHaveLength(10);
    expect(html).toContain('show all 20');
  });

  it('steps the cap by 10 in ProblemsList', () => {
    const all = lanes(25);
    expect(renderToStaticMarkup(<ProblemsList lanes={all} shown={10} nowMs={NOW} t={en} />).match(/<li>/g)).toHaveLength(10);
    expect(renderToStaticMarkup(<ProblemsList lanes={all} shown={20} nowMs={NOW} t={en} />).match(/<li>/g)).toHaveLength(20);
    expect(renderToStaticMarkup(<ProblemsList lanes={all} shown={30} nowMs={NOW} t={en} />).match(/<li>/g)).toHaveLength(25);
  });

  it('shows the lane label and its block reason, and opens the lane', () => {
    const html = renderToStaticMarkup(<ProblemsPanel lanes={lanes(3)} onOpenLane={() => undefined} t={en} />);
    expect(html).toContain('#3 needs clarification');
    expect(html).toContain('data-control="problem-open" data-option="org/one#3"');
  });

  it('names a quarantine instead of a plain block', () => {
    const [lane] = buildLanes(snapshot([
      ev({ stage: 'publication', step: 'claim', kind: 'started', time: at(10), attempt: 1 }),
      ev({ stage: 'publication', kind: 'quarantined', time: at(20), attempt: 1, diagnostic: 'policy-violation' })
    ]), NOW);
    const html = renderToStaticMarkup(<ProblemsList lanes={[lane]} shown={10} nowMs={NOW} t={en} />);
    expect(html).toContain('#1 publication quarantined · policy-violation');
  });
});

// ---------- LaneDetailPanel ----------

describe('LaneDetailPanel', () => {
  const lane = deliveredLane();

  it('renders the issue link, meta facts and the stage breakdown', () => {
    const html = renderToStaticMarkup(<LaneDetailPanel lane={lane} nowMs={NOW} onClose={() => {}} t={en} theme="dark" />);
    expect(html).toContain('https://github.com/org/one/issues/1');
    expect(html).toContain('Issue #1');
    expect(html).toContain('Repository');
    expect(html).toContain('delivered');
    expect(html).toContain('Time to delivery');
    expect(html).toContain('Time per stage');
    expect(html).toContain('attempt 1 · 1 min 30 s');
    expect(html).toContain('Longest: generate 1 min (67% of 1 min 30 s)');
  });

  it('collapses consecutive model calls and formats attributes', () => {
    const html = renderToStaticMarkup(<LaneDetailPanel lane={lane} nowMs={NOW} onClose={() => {}} t={en} theme="dark" />);
    expect(html).toContain('generate · 2 model calls — progressed');
    expect(html).toContain('size 2.0 KiB');
    expect(html).toContain('waited 1.5 s');
    expect(html).toContain('phase apply');
    expect(html).toContain('duration 1 min');
  });

  it('formats Ms and Bytes attribute keys like the legacy panel', () => {
    expect(formatAttribute('waitedMs', '1500')).toBe('waited 1.5 s');
    expect(formatAttribute('sizeBytes', '2048')).toBe('size 2.0 KiB');
    expect(formatAttribute('sizeBytes', '512')).toBe('size 512 B');
    expect(formatAttribute('phase', 'apply')).toBe('phase apply');
    expect(formatAttribute('latencyMs', 'soon')).toBe('latencyMs soon');
  });

  it('emits onClose from the close button', () => {
    let closed = 0;
    renderToStaticMarkup(<LaneDetailPanel lane={lane} nowMs={NOW} onClose={() => closed++} t={en} theme="dark" />);
    findProps('Button', { 'data-control': 'detail-close' })!.onClick({} as any);
    expect(closed).toBe(1);
  });

  it('keeps the plain title for a lane without a valid repository', () => {
    const [lane] = buildLanes(snapshot([
      ev({ stage: 'execution', step: 'claim', kind: 'started', time: at(10), attempt: 1, repository: undefined, issue: undefined, workItem: 'wi-9' })
    ]), NOW);
    const html = renderToStaticMarkup(<LaneDetailPanel lane={lane} nowMs={NOW} onClose={() => {}} t={en} theme="dark" />);
    expect(html).toContain('Work item');
    expect(html).not.toContain('github.com');
    expect(html).not.toContain('#/flow/');
  });

  it('links the per-flow drill-down from the header', () => {
    const html = renderToStaticMarkup(<LaneDetailPanel lane={lane} nowMs={NOW} onClose={() => {}} t={en} theme="dark" />);
    expect(html).toContain('href="#/flow/org/one/1"');
    expect(html).toContain('Open the flow view');
  });

  it('renders the lane work split when the work document covers the lane', () => {
    const work: WorkDocument = {
      version: 'ai-sdlc.flow-work/v1',
      overall: { modelCalls: 12, generativeMs: 600, automatedSteps: 31, automatedMs: 400, toolRuns: 2, activeMs: 1000 },
      lanes: {
        'org/one#1': { modelCalls: 2, generativeMs: 8000, automatedSteps: 4, automatedMs: 2000, toolRuns: 1, activeMs: 10000 }
      }
    };
    const html = renderToStaticMarkup(<LaneDetailPanel lane={lane} nowMs={NOW} work={work} onClose={() => {}} t={en} theme="dark" />);
    expect(html).toContain('tlc-panelwork-bar');
    expect(html).toContain('flex-grow:8000');
    expect(html).toContain('flex-grow:2000');
    expect(html).toContain('2 model calls, 8.0 s · 4 automated steps, 2.0 s incl. 1 Tekton build');
    expect(html).toContain('generative: model calls');
  });

  it('omits the work split when the work document has no entry for the lane', () => {
    const work: WorkDocument = {
      version: 'ai-sdlc.flow-work/v1',
      overall: { modelCalls: 12, generativeMs: 600, automatedSteps: 31, automatedMs: 400, toolRuns: 2, activeMs: 1000 },
      lanes: {}
    };
    const html = renderToStaticMarkup(<LaneDetailPanel lane={lane} nowMs={NOW} work={work} onClose={() => {}} t={en} theme="dark" />);
    expect(html).not.toContain('tlc-panelwork');
  });

  it('colors waiting durations as waste and working durations as value', () => {
    // A lane still in queue: the summary's age and the event's wait duration
    // take the amber waste color.
    const [queued] = buildLanes(snapshot([
      ev({ stage: 'review', step: 'queued', kind: 'waiting', time: at(10), attempt: 1, durationMs: 5000 })
    ]), NOW);
    const waiting = renderToStaticMarkup(<LaneDetailPanel lane={queued} nowMs={NOW} onClose={() => {}} t={en} theme="dark" />);
    expect(waiting.match(/tlc-dur-wait/g)!.length).toBeGreaterThanOrEqual(2);

    // A lane whose longest part is queue wait flags the bottleneck as waste.
    const [waitHeavy] = buildLanes(snapshot([
      ev({ stage: 'execution', step: 'queued', kind: 'waiting', time: at(10), attempt: 1 }),
      ev({ stage: 'execution', step: 'claim', kind: 'started', time: at(200), attempt: 1 }),
      ev({ stage: 'execution', step: 'done', kind: 'completed', time: at(250), attempt: 1 })
    ]), NOW);
    const breakdown = renderToStaticMarkup(<LaneDetailPanel lane={waitHeavy} nowMs={NOW} onClose={() => {}} t={en} theme="dark" />);
    expect(breakdown).toContain('tlc-bd-note tlc-dur-wait');
    expect(breakdown).toContain('Longest: waiting for generate');

    // The delivered lane's run durations and call latencies read as value.
    const delivered = renderToStaticMarkup(<LaneDetailPanel lane={lane} nowMs={NOW} onClose={() => {}} t={en} theme="dark" />);
    expect(delivered).toContain('tlc-dur-run');
    expect(delivered).toContain('tlc-bd-note tlc-dur-run');
  });

  it('filters the event list by the work filter', () => {
    const generative = renderToStaticMarkup(<LaneDetailPanel lane={lane} nowMs={NOW} workFilter="generative" onClose={() => {}} t={en} theme="dark" />);
    expect(generative).toContain('generate · 2 model calls — progressed');
    expect(generative).not.toContain('merge · verdict');
    const automated = renderToStaticMarkup(<LaneDetailPanel lane={lane} nowMs={NOW} workFilter="automated" onClose={() => {}} t={en} theme="dark" />);
    expect(automated).toContain('merge · verdict — completed');
    expect(automated).not.toContain('model calls');
  });

  it('shows the no-events notice when the work filter hides the whole lane', () => {
    const html = renderToStaticMarkup(<LaneDetailPanel lane={blockedLane(7)} nowMs={NOW} workFilter="generative" onClose={() => {}} t={en} theme="dark" />);
    expect(html).toContain('No generative (AI agent) events');
  });

  it('makes event rows focusable with a single tabbable row', () => {
    const html = renderToStaticMarkup(<LaneDetailPanel lane={lane} nowMs={NOW} onClose={() => {}} t={en} theme="dark" />);
    // Nine event rows (the two model calls collapse into one) take data-ev;
    // the attempt-group headers do not. Exactly one row is in the tab order.
    expect(html.match(/data-ev=/g)).toHaveLength(9);
    expect(html.match(/tabindex="0"/g)).toHaveLength(1);
    expect(html.match(/tabindex="-1"/g)).toHaveLength(8);
    expect(html.match(/<li class="tlc-group"/g)).toHaveLength(2);
  });
});

// ---------- LiveFeedPanel ----------

describe('LiveFeedPanel', () => {
  const elements = snapshot([
    ev({ stage: 'execution', step: 'model-call', kind: 'progressed', time: at(60), attempt: 1, latencyMs: 4000, work: 'generative' }),
    ev({ stage: 'execution', step: 'model-call', kind: 'progressed', time: at(61), attempt: 1, latencyMs: 2000, work: 'generative' }),
    ev({ stage: 'execution', step: 'apply', kind: 'progressed', time: at(62), attempt: 1 }),
    ev({ stage: 'verification', step: 'verdict', kind: 'failed', time: at(70), attempt: 1, diagnostic: 'comparison-failed' }),
    ev({ stage: 'merge', step: 'verdict', kind: 'completed', time: at(80), attempt: 1, component: 'release-manager' })
  ]);

  it('renders the feed chrome and rows newest first', () => {
    const html = renderToStaticMarkup(<LiveFeedPanel elements={elements} t={en} theme="dark" onClose={() => {}} />);
    for (const text of ['Live events', 'issue, stage, diagnostic', 'every model call', 'All kinds', 'Problems only', 'Stage starts and ends']) {
      expect(html).toContain(text);
    }
    expect(html).toContain('comparison-failed');
    expect(html.indexOf('merge')).toBeLessThan(html.indexOf('comparison-failed'));
  });

  it('filters rows by text', () => {
    const rows = feedRows(elements, { q: 'comparison', every: true }, en);
    expect(rows).toHaveLength(1);
    expect(rows[0].event.diagnostic).toBe('comparison-failed');
    expect(feedRows(elements, { q: '#1', every: true }, en).length).toBe(5);
    expect(feedRows(elements, { q: 'nomatch' }, en).length).toBe(0);
  });

  it('filters rows by kind', () => {
    const problems = feedRows(elements, { kind: 'problems', every: true }, en);
    expect(problems).toHaveLength(1);
    expect(problems[0].event.kind).toBe('failed');
    expect(problems[0].problem).toBe(true);
    // Lifecycle drops progress events but keeps transitions.
    const lifecycle = feedRows(elements, { kind: 'lifecycle', every: true }, en);
    expect(lifecycle).toHaveLength(2);
    expect(lifecycle.every((r) => r.event.kind !== 'progressed')).toBe(true);
  });

  it('folds progress of one stage into a group unless every event is asked', () => {
    const grouped = feedRows(elements, {}, en);
    // Generative calls and automated steps of the same stage group apart.
    expect(grouped).toHaveLength(4);
    const groups = grouped.filter((r) => r.group);
    expect(groups).toHaveLength(2);
    const calls = groups.find((g) => g.group?.calls.length);
    const steps = groups.find((g) => g.group?.steps);
    expect(calls?.group?.calls).toHaveLength(2);
    expect(steps?.group?.steps).toBe(1);
    expect(groups[0].key).toBe('org/one#1');
    expect(feedRows(elements, { every: true }, en)).toHaveLength(5);
  });

  it('emits the lane key a row belongs to', () => {
    const rows = feedRows(elements, { every: true }, en);
    expect(rows.every((r) => r.key === 'org/one#1')).toBe(true);
  });
});

// ---------- WorkStrip ----------

describe('WorkStrip', () => {
  const work: WorkDocument = {
    version: 'ai-sdlc.flow-work/v1',
    overall: { modelCalls: 12, generativeMs: 600, automatedSteps: 31, automatedMs: 400, toolRuns: 2, activeMs: 1000 },
    lanes: {}
  };

  it('renders the split proportions, share and sentence', () => {
    const html = renderToStaticMarkup(<WorkStrip work={work} t={en} />);
    expect(html).toContain('60% of working time generative');
    expect(html).toContain('flex-grow:600');
    expect(html).toContain('flex-grow:400');
    expect(html).toContain('12 model calls, 600 ms · 31 automated steps, 400 ms incl. 2 Tekton builds');
    expect(html).toContain('✦');
    expect(html).toContain('⚙');
    // The split segments and key glyphs carry the work-class identity classes.
    expect(html).toContain('tlc-work-seg tlc-work-generative');
    expect(html).toContain('tlc-work-seg tlc-work-automated');
    expect(html).toContain('tlc-work-glyph-generative');
    expect(html).toContain('tlc-work-glyph-automated');
  });

  it('shows the empty state', () => {
    const empty: WorkDocument = {
      version: 'ai-sdlc.flow-work/v1',
      overall: { modelCalls: 0, generativeMs: 0, automatedSteps: 0, automatedMs: 0, toolRuns: 0, activeMs: 0 },
      lanes: {}
    };
    const html = renderToStaticMarkup(<WorkStrip work={empty} t={en} />);
    expect(html).toContain('–');
    expect(html).toContain('no work yet');
  });
});

// ---------- LegendSection ----------

describe('LegendSection', () => {
  it('renders every stage swatch and the outcome encodings', () => {
    const html = renderToStaticMarkup(<LegendSection t={en} theme="dark" />);
    for (const stage of ['intake', 'admission', 'planning', 'generate', 'verify', 'review', 'publish', 'external review', 'merge', 'build', 'release', 'deploy', 'verify production']) {
      expect(html).toContain(`>${stage}<`);
    }
    for (const label of ['Completed (solid, ✓)', 'Running (striped, open end)', 'Blocked (hatched, ⏸)', 'Quarantined (hatched, ⛔)', 'Degraded', 'Retried attempt', 'Stale wait', 'Nearby markers (count)', 'Issue closed after merge (later revisions)', 'Generative: model calls', 'Automated: Tekton tool runs']) {
      expect(html).toContain(label);
    }
    // The work entries teach the identity colors: a badge on each swatch and
    // the glyph in the label carrying the shared work-glyph class.
    expect(html).toContain('tlc-work-badge tlc-work-badge-generative');
    expect(html).toContain('tlc-work-badge tlc-work-badge-automated');
    expect(html).toContain('tlc-work-glyph-generative');
    expect(html).toContain('tlc-work-glyph-automated');
  });
});
