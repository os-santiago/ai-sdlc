import { renderToStaticMarkup } from 'react-dom/server';
import { beforeAll, describe, expect, it } from 'vitest';
import {
  TimelineChart,
  closedTooltip,
  markerTooltip,
  nextLaneIndex,
  spanTooltip
} from '../components/timeline/TimelineChart';
import type { Translate } from '../i18n';
import type { FlowEvent, SnapshotElement } from '../types';
import { buildLanes } from '../utils/timeline';

let en: Translate;

beforeAll(async () => {
  (globalThis as any).window = {};
  // @ts-expect-error the shared legacy tables are a non-module browser script.
  await import('../../../ui/i18n.js');
  const tables = ((globalThis as typeof globalThis & { window?: { FLOW_I18N?: Record<string, Record<string, string>> } }).window?.FLOW_I18N || {}) as Record<string, Record<string, string>>;
  en = (key, vars) => {
    let value = tables.en[key] || key;
    if (vars) value = value.replace(/\{(\w+)\}/g, (match, name) => vars[name] !== undefined ? String(vars[name]) : match);
    return value;
  };
});

// Synthetic fixtures follow the shapes of components/flow-console/fixtures/
// factory-live-2026-12-01.jsonl (ai-sdlc.flow-event/v2), like
// timeline-model.test.ts.
const base = Date.parse('2026-12-01T08:00:00Z');
const at = (sec: number) => new Date(base + sec * 1000).toISOString();
const NOW = base + 7200e3;
const WINDOW = { t0Ms: base - 60e3, t1Ms: NOW + 60e3 };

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
function snapshot(events: FlowEvent[]): SnapshotElement[] {
  return events.map((event, i) => ({ cursor: i + 1, event }));
}

// A delivered lane: instant stages, one execution run with a model call and a
// tool run, a completed merge.
function deliveredEvents(issue = 1): FlowEvent[] {
  return [
    ev({ stage: 'intake', step: 'observed', kind: 'completed', time: at(0), component: 'intake', issue }),
    ev({ stage: 'admission', step: 'admitted', kind: 'completed', time: at(5), component: 'admission-controller', issue }),
    ev({ stage: 'planning', kind: 'completed', time: at(10), component: 'planner', issue }),
    ev({ stage: 'execution', step: 'queued', kind: 'waiting', time: at(20), attempt: 1, issue }),
    ev({ stage: 'execution', step: 'claim', kind: 'started', time: at(30), attempt: 1, issue }),
    ev({ stage: 'execution', step: 'model-call', kind: 'progressed', time: at(60), attempt: 1, latencyMs: 5000, work: 'generative', issue }),
    ev({ stage: 'execution', step: 'tool-call', kind: 'progressed', time: at(70), attempt: 1, durationMs: 9000, issue }),
    ev({ stage: 'execution', step: 'apply', kind: 'progressed', time: at(80), attempt: 1, issue }),
    ev({ stage: 'execution', step: 'done', kind: 'completed', time: at(1500), attempt: 1, durationMs: 1400000, issue }),
    ev({ stage: 'merge', step: 'claim', kind: 'started', time: at(1600), attempt: 1, component: 'release-manager', issue }),
    ev({ stage: 'merge', step: 'verdict', kind: 'completed', time: at(1610), attempt: 1, component: 'release-manager', durationMs: 4350, issue })
  ];
}

const render = (events: FlowEvent[], extra: Partial<Parameters<typeof TimelineChart>[0]> = {}) =>
  renderToStaticMarkup(
    <TimelineChart
      lanes={buildLanes(snapshot(events), NOW)}
      window={WINDOW}
      nowMs={NOW}
      theme="dark"
      t={en}
      {...extra}
    />
  );

describe('TimelineChart structure', () => {
  it('renders nothing at all for an empty lane list', () => {
    const html = renderToStaticMarkup(
      <TimelineChart lanes={[]} window={WINDOW} nowMs={NOW} theme="dark" t={en} />
    );
    expect(html).toBe('');
  });

  it('renders the chart svg with the translated aria label and a list of lane rows', () => {
    const html = render(deliveredEvents());
    expect(html).toContain('role="img"');
    expect(html).toContain('aria-label="Stage bars per work item over time"');
    expect(html).toContain('role="list"');
    expect(html).toContain('Work items: arrow keys move between lanes');
    expect(html).toContain('role="listitem"');
    expect(html).toContain('data-key="org/one#1"');
    // The issue label links to the forge issue.
    expect(html).toContain('href="https://github.com/org/one/issues/1"');
    expect(html).toContain('rel="noopener noreferrer"');
  });

  it('draws bars in the stage hue of the active theme', () => {
    const dark = render(deliveredEvents(), { theme: 'dark' });
    const light = render(deliveredEvents(), { theme: 'light' });
    // merge is #d55181 on the dark set and #e87ba4 on the light set.
    expect(dark).toContain('fill="#d55181"');
    expect(light).toContain('fill="#e87ba4"');
    expect(light).not.toContain('fill="#d55181"');
    // The hatch patterns are namespaced per theme.
    expect(dark).toContain('id="tlc-hatch-dark-verification"');
    expect(light).toContain('id="tlc-hatch-light-verification"');
  });

  it('renders instant stages as thin dot marks, not bars', () => {
    const html = render(deliveredEvents());
    expect(html).toContain('class="tlc-instant"');
    expect(html).toContain('r="3.6"');
  });

  it('draws model calls as bottom-edge ticks and tool runs as top-edge marks', () => {
    const html = render(deliveredEvents());
    expect(html).toContain('class="tlc-gen-tick"');
    expect(html).toContain('class="tlc-tool-run"');
    // The generative filter hides automated tool runs; the automated filter
    // hides generative ticks.
    expect(render(deliveredEvents(), { workFilter: 'generative' })).not.toContain('class="tlc-tool-run"');
    expect(render(deliveredEvents(), { workFilter: 'automated' })).not.toContain('class="tlc-gen-tick"');
  });

  it('dims spans the work filter excludes without dropping them', () => {
    const events = [
      // An automated-only merge lane (no generative events).
      ev({ stage: 'merge', step: 'claim', kind: 'started', time: at(10), attempt: 1 }),
      ev({ stage: 'merge', step: 'verdict', kind: 'completed', time: at(20), attempt: 1 })
    ];
    const html = render(events, { workFilter: 'generative' });
    expect(html).toContain('opacity="0.28"');
    // The bar itself is still drawn.
    expect(html).toContain('class="tlc-bar"');
  });
});

describe('outcome encoding', () => {
  it('draws waiting as a dashed outline from the queue time', () => {
    const html = render([ev({ stage: 'review', step: 'queued', kind: 'waiting', time: at(10), attempt: 1 })]);
    expect(html).toContain('fill="none"');
    expect(html).toContain('stroke-dasharray="4 2"');
  });

  it('draws running as stripes with the leading arrowhead', () => {
    const html = render([ev({ stage: 'execution', step: 'claim', kind: 'started', time: at(10), attempt: 1 })]);
    expect(html).toContain('fill="url(#tlc-stripes-dark)"');
    expect(html).toContain('class="tlc-stripes-anim"');
  });

  it('stops the stripe animation when reduced motion is on', () => {
    const html = render(
      [ev({ stage: 'execution', step: 'claim', kind: 'started', time: at(10), attempt: 1 })],
      { reducedMotion: true }
    );
    expect(html).not.toContain('class="tlc-stripes-anim"');
    expect(html).toContain('tlc--reduced');
  });

  it('hatches blocked and quarantined bars and badges them', () => {
    const blocked = render([ev({ stage: 'verification', kind: 'blocked', time: at(10), attempt: 1, diagnostic: 'needs-clarification' })]);
    expect(blocked).toContain('fill="url(#tlc-hatch-dark-verification)"');
    // The blocked badge: pause bars inside a light disc.
    expect(blocked).toMatch(/<circle[^>]*r="7"[^>]*stroke="#1a1a19"/);
    expect(blocked).toContain('needs-clarification');
    const quarantined = render([ev({ stage: 'publication', kind: 'quarantined', time: at(10), attempt: 1, diagnostic: 'policy-violation' })]);
    expect(quarantined).toContain('fill="url(#tlc-hatch-dark-publication)"');
  });

  it('carries an end badge glyph for failed and stopped bars', () => {
    const failed = render([
      ev({ stage: 'execution', step: 'claim', kind: 'started', time: at(10), attempt: 1 }),
      ev({ stage: 'execution', kind: 'failed', time: at(120), attempt: 1, diagnostic: 'tests-failed' })
    ]);
    // Failed badge: a light disc with a red ring and an X.
    expect(failed).toMatch(/<circle[^>]*r="7"[^>]*stroke="#d03b3b"/);
    expect(failed).toContain('tests-failed');
    const stopped = render([
      ev({ stage: 'execution', step: 'claim', kind: 'started', time: at(10), attempt: 1 }),
      ev({ stage: 'execution', kind: 'stopped-safely', time: at(120), attempt: 1, diagnostic: 'owner-requested' })
    ]);
    // Stopped badge: the light disc carries a filled square.
    expect(stopped).toMatch(/<rect[^>]*width="6" height="6" fill="#0e0e0d"/);
    expect(stopped).toContain('owner-requested');
  });
});

describe('marker row', () => {
  const markerEvents = [
    ev({ stage: 'review', step: 'queued', kind: 'waiting', time: at(10), attempt: 1, diagnostic: 'stale-wait' }),
    ev({ stage: 'review', kind: 'degraded', time: at(15), attempt: 1 }),
    ev({ stage: 'review', kind: 'retried', time: at(400), attempt: 1 }),
    ev({ stage: 'review', kind: 'blocked', time: at(405), attempt: 1 }),
    ev({ stage: 'review', kind: 'quarantined', time: at(407), attempt: 1 })
  ];

  it('clusters overlapping markers into counted badges', () => {
    const html = render(markerEvents);
    // At this scale the 5s and 2s gaps are inside MARKER_CLUSTER_PX: two
    // clusters of 2 and 3 markers.
    expect(html).toContain('class="tlc-count"');
    expect(html.match(/class="tlc-count"/g)).toHaveLength(2);
    expect(html).toMatch(/class="tlc-count"[^>]*>2</);
    expect(html).toMatch(/class="tlc-count"[^>]*>3</);
  });

  it('draws the highest-priority glyph of each cluster', () => {
    const html = render(markerEvents);
    // Cluster one tops at degraded, cluster two at quarantined.
    expect(html).toContain('class="tlc-marker-degraded"');
    expect(html).toContain('class="tlc-marker-quarantined"');
    // Retried and blocked are folded into their cluster's count.
    expect(html).not.toContain('class="tlc-marker-retried"');
    expect(html).not.toContain('class="tlc-marker-blocked"');
  });
});

describe('selection and keyboard navigation', () => {
  const twoLaneEvents = [
    ev({ stage: 'execution', step: 'claim', kind: 'started', time: at(10), attempt: 1, issue: 1 }),
    ev({ stage: 'review', step: 'queued', kind: 'waiting', time: at(10), attempt: 1, issue: 2, workItem: 'wi-2' })
  ];

  it('marks the selected lane row and keeps a roving tab stop', () => {
    const html = render(twoLaneEvents, { selectedLaneKey: 'org/one#2', focusedLaneIndex: 1 });
    expect(html).toContain('tlc-label tlc-label--active');
    // Exactly one row is tabbable.
    expect(html.match(/tabindex="0"/g)).toHaveLength(1);
    expect(html).toMatch(/data-index="1"[^>]*tabindex="0"|tabindex="0"[^>]*data-index="1"/);
  });

  it('computes arrow, page and edge moves like the legacy focusLane', () => {
    expect(nextLaneIndex('ArrowDown', 0, 4)).toBe(1);
    expect(nextLaneIndex('ArrowUp', 0, 4)).toBe(0);
    expect(nextLaneIndex('ArrowDown', 3, 4)).toBe(3);
    expect(nextLaneIndex('PageDown', 0, 20, 9)).toBe(9);
    expect(nextLaneIndex('PageUp', 4, 20, 9)).toBe(0);
    expect(nextLaneIndex('Home', 3, 4)).toBe(0);
    expect(nextLaneIndex('End', 0, 4)).toBe(3);
    expect(nextLaneIndex('x', 0, 4)).toBeNull();
    expect(nextLaneIndex('ArrowDown', 0, 0)).toBeNull();
  });
});

describe('tooltip content', () => {
  it('describes a span like the legacy segment tooltip', () => {
    const [lane] = buildLanes(snapshot(deliveredEvents()), NOW);
    const exec = lane.spans.find((s) => s.stage === 'execution')!;
    const tip = spanTooltip(lane, exec, en, NOW);
    expect(tip.title).toBe('#1 · generate');
    const rows = new Map(tip.rows);
    expect(rows.get('Stage')).toBe('generate (worker)');
    expect(rows.get('Outcome')).toBe('completed');
    expect(rows.get('Model calls')).toContain('1');
    expect(rows.get('Tekton tool runs')).toContain('1');
    expect(rows.get('Waited')).toBe('10 s');
    expect(rows.get('Duration')).toBe('24 min 30 s');
    expect(rows.get('Effects')).toBe('1');
  });

  it('describes marker clusters like the legacy marker tooltip', () => {
    const [lane] = buildLanes(snapshot([
      ev({ stage: 'review', kind: 'blocked', time: at(10), attempt: 1, diagnostic: 'needs-clarification' }),
      ev({ stage: 'review', kind: 'quarantined', time: at(12), attempt: 1, diagnostic: 'policy' })
    ]), NOW);
    const tip = markerTooltip(lane, lane.markers, en);
    expect(tip.title).toBe('#1 · 2 markers');
    expect(tip.rows[0][1]).toContain('Blocked · review · needs-clarification');
    expect(tip.rows[1][1]).toContain('Quarantined · review · policy');
    expect(tip.rows[2][0]).toBe('UTC');
  });

  it('lists the folded post-merge events of a closed group', () => {
    const [lane] = buildLanes(snapshot([
      ...deliveredEvents(),
      ev({ stage: 'intake', step: 'observed', kind: 'completed', time: at(2000), component: 'intake' }),
      ev({ stage: 'admission', step: 'issue-closed', kind: 'completed', time: at(2010), component: 'admission-controller' })
    ]), NOW);
    expect(lane.closed).toHaveLength(1);
    const tip = closedTooltip(lane, lane.closed[0], en);
    expect(tip.title).toBe('#1 · Issue closed after merge');
    expect(tip.rows.at(-1)).toEqual(['', 'After the merge: not a failure or a stop.']);
  });
});
