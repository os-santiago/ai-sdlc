import { describe, expect, it } from 'vitest';
import type { FlowEvent, SnapshotElement } from '../types';
import {
  AFTER_STOP,
  MARKER_PRIORITY,
  STAGE_COLOR,
  STAGE_ORDER,
  buildLanes,
  clusterMarkers,
  extentOf,
  filterLanes,
  funnelOf,
  laneKeyOf,
  laneLabelOf,
  quietEvent,
  rangeWindow,
  sortLanes,
  workOf
} from '../utils/timeline';

// Synthetic fixtures follow the shapes of components/flow-console/fixtures/
// factory-live-2026-12-01.jsonl (ai-sdlc.flow-event/v2).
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

function snapshot(events: FlowEvent[]): SnapshotElement[] {
  return events.map((event, i) => ({ cursor: i + 1, event }));
}

function deliveredEvents(issue: number, repository: string, mergeEndSec: number): FlowEvent[] {
  const at0 = (s: number) => new Date(Date.parse(at(mergeEndSec)) + s * 1000).toISOString();
  return [
    ev({ stage: 'intake', step: 'observed', kind: 'completed', time: at(0), component: 'intake', repository, issue }),
    ev({ stage: 'admission', step: 'admitted', kind: 'completed', time: at(5), component: 'admission-controller', repository, issue }),
    ev({ stage: 'merge', step: 'claim', kind: 'started', time: at0(-10), attempt: 1, component: 'release-manager', repository, issue }),
    ev({ stage: 'merge', step: 'verdict', kind: 'completed', time: at(mergeEndSec), attempt: 1, component: 'release-manager', repository, issue, durationMs: 4350 })
  ];
}

describe('lane identity', () => {
  it('keys issue lanes by repository#issue and work lanes by work-item', () => {
    expect(laneKeyOf(ev({ stage: 'intake', kind: 'completed', time: at(0) }))).toBe('org/one#1');
    const workOnly = ev({ stage: 'execution', kind: 'started', time: at(0), issue: undefined, repository: undefined, workItem: '52f160ec-6f5b' });
    expect(laneKeyOf(workOnly)).toBe('work-item/52f160ec-6f5b');
  });

  it('labels lanes like the legacy label column', () => {
    expect(laneLabelOf('org/one#14')).toBe('#14');
    expect(laneLabelOf('work-item/52f160ec-6f5b-4ec9')).toBe('52f160ec');
  });

  it('exposes the legacy stage palette in flow order', () => {
    expect(STAGE_ORDER[0]).toBe('intake');
    expect(STAGE_ORDER[STAGE_ORDER.length - 1]).toBe('production-verify');
    expect(STAGE_COLOR.execution).toBe('#3987e5');
    expect(STAGE_COLOR.merge).toBe('#d55181');
  });
});

describe('buildLanes', () => {
  it('folds a delivered lane into ordered spans with one bar per (attempt, stage)', () => {
    const events = [
      ev({ stage: 'intake', step: 'observed', kind: 'completed', time: at(0), component: 'intake' }),
      ev({ stage: 'admission', step: 'admitted', kind: 'completed', time: at(5), component: 'admission-controller' }),
      ev({ stage: 'planning', kind: 'completed', time: at(10), component: 'planner' }),
      ev({ stage: 'execution', step: 'queued', kind: 'waiting', time: at(20), attempt: 1 }),
      ev({ stage: 'execution', step: 'claim', kind: 'started', time: at(30), attempt: 1 }),
      ev({ stage: 'execution', step: 'model-call', kind: 'progressed', time: at(60), attempt: 1, latencyMs: 5000, work: 'generative' }),
      ev({ stage: 'execution', step: 'apply', kind: 'progressed', time: at(70), attempt: 1 }),
      ev({ stage: 'execution', step: 'done', kind: 'completed', time: at(90), attempt: 1, durationMs: 60000 }),
      ev({ stage: 'merge', step: 'claim', kind: 'started', time: at(100), attempt: 1, component: 'release-manager' }),
      ev({ stage: 'merge', step: 'verdict', kind: 'completed', time: at(110), attempt: 1, component: 'release-manager', durationMs: 4350 })
    ];
    const [lane] = buildLanes(snapshot(events), NOW);
    expect(lane.key).toBe('org/one#1');
    expect(lane.label).toBe('#1');
    expect(lane.classification).toBe('delivered');
    expect(lane.spans.map((s) => s.stage)).toEqual(['intake', 'admission', 'planning', 'execution', 'merge']);
    expect(lane.spans.every((s) => s.outcome === 'completed')).toBe(true);

    const exec = lane.spans.find((s) => s.stage === 'execution')!;
    expect(exec.queuedMs).toBe(base + 20_000);
    expect(exec.startMs).toBe(base + 30_000);
    expect(exec.endMs).toBe(base + 90_000);
    expect(exec.calls).toHaveLength(1);
    expect(exec.effects).toBe(1);
    expect(exec.tools).toHaveLength(0);
    expect(exec.open).toBe(false);

    expect(lane.firstMs).toBe(base);
    expect(lane.lastMs).toBe(base + 110_000);
    expect(lane.lastActivityMs).toBe(base + 110_000);
    expect(lane.deliveryMs).toBe(110_000);
    expect(lane.attempts).toBe(1);
    expect(lane.markers).toHaveLength(0);
    expect(lane.stopped).toBe(0);
    expect(lane.components.has('release-manager')).toBe(true);
  });

  it('keeps one span per attempt and tracks the retried marker', () => {
    const events = [
      ev({ stage: 'execution', step: 'claim', kind: 'started', time: at(10), attempt: 1 }),
      ev({ stage: 'execution', kind: 'failed', time: at(20), attempt: 1, diagnostic: 'tests-failed' }),
      ev({ stage: 'execution', step: 'queued', kind: 'waiting', time: at(30), attempt: 2 }),
      ev({ stage: 'execution', step: 'attempt', kind: 'retried', time: at(30), attempt: 2 }),
      ev({ stage: 'execution', step: 'claim', kind: 'started', time: at(40), attempt: 2 })
    ];
    const [lane] = buildLanes(snapshot(events), NOW);
    expect(lane.attempts).toBe(2);
    const execs = lane.spans.filter((s) => s.stage === 'execution');
    expect(execs).toHaveLength(2);
    expect(execs[0].attempt).toBe(1);
    expect(execs[0].outcome).toBe('failed');
    expect(execs[0].diagnostic).toBe('tests-failed');
    expect(execs[1].attempt).toBe(2);
    expect(execs[1].outcome).toBe('running');
    expect(execs[1].open).toBe(true);
    expect(execs[1].retried?.kind).toBe('retried');
    expect(lane.markers.map((m) => m.type)).toEqual(['retried']);
    expect(lane.classification).toBe('inflight');
    expect(lane.current).toBe('execution');
    expect(lane.currentSpan).toBe(execs[1]);
    // The open span draws through now.
    expect(execs[1].drawEndMs).toBe(NOW);
  });

  it('keys intake and admission spans per event, planning per work item, external-review per round', () => {
    const events = [
      ev({ stage: 'intake', step: 'observed', kind: 'completed', time: at(0), component: 'intake' }),
      ev({ stage: 'intake', step: 'observed', kind: 'completed', time: at(1), component: 'intake' }),
      ev({ stage: 'planning', kind: 'completed', time: at(2), component: 'planner' }),
      ev({ stage: 'planning', kind: 'progressed', time: at(3), component: 'planner' }),
      ev({ stage: 'external-review', step: 'round', kind: 'progressed', time: at(4), attempt: 1, attributes: { round: '1' } }),
      ev({ stage: 'external-review', step: 'round', kind: 'progressed', time: at(5), attempt: 1, attributes: { round: '2' } }),
      // A reply outside any round forms a short finished span of its own.
      ev({ stage: 'external-review', step: 'comment', kind: 'progressed', time: at(6), attempt: 1 })
    ];
    const [lane] = buildLanes(snapshot(events), NOW);
    expect(lane.spans.filter((s) => s.stage === 'intake')).toHaveLength(2);
    expect(lane.spans.filter((s) => s.stage === 'admission')).toHaveLength(0);
    expect(lane.spans.filter((s) => s.stage === 'planning')).toHaveLength(1);
    const xr = lane.spans.filter((s) => s.stage === 'external-review');
    expect(xr).toHaveLength(3);
    // Round 0 (no round start/end) closes at its last event.
    const outside = xr.find((s) => s.events.every((e) => e.attributes?.round !== '1' && e.attributes?.round !== '2'))!;
    expect(outside.outcome).toBe('completed');
    expect(outside.endMs).toBe(base + 6000);
  });

  it('replaces an event only when the resend revises it', () => {
    const original = ev({ stage: 'verification', kind: 'completed', time: at(10), attempt: 1 });
    const duplicate = { ...original };
    const revised = { ...original, time: at(20) };
    const [lane] = buildLanes(snapshot([original, duplicate, revised]), NOW);
    expect(lane.events).toHaveLength(1);
    expect(lane.events[0].t).toBe(base + 20_000);
  });
});

describe('post-delivery folding', () => {
  it('folds issue-closed intake and admission work after a merge into a closed group', () => {
    const events = [
      ...deliveredEvents(1, 'org/one', 110),
      ev({ stage: 'intake', step: 'observed', kind: 'completed', time: at(200), component: 'intake' }),
      ev({ stage: 'admission', step: 'issue-closed', kind: 'completed', time: at(210), component: 'admission-controller' })
    ];
    const [lane] = buildLanes(snapshot(events), NOW);
    expect(lane.classification).toBe('delivered');
    expect(lane.closed).toHaveLength(1);
    expect(lane.closed[0].atMs).toBe(base + 200_000);
    expect(lane.closed[0].spans.map((s) => s.stage)).toEqual(['intake', 'admission']);
    const folded = lane.spans.filter((s) => s.postDelivery);
    expect(folded).toHaveLength(2);
    expect(folded.every((s) => s.events.every((e) => e.postDelivery))).toBe(true);
    expect(folded.every((s) => s.events.every((e) => quietEvent(e)))).toBe(true);
    // Post-delivery work is quiet: the lane stays delivered with no stop count.
    expect(lane.stopped).toBe(0);
    expect(lane.final).toBeNull();
    expect(lane.lastActivityMs).toBe(base + 210_000);
  });

  it('keeps a real accepted admission after the merge visible', () => {
    const events = [
      ...deliveredEvents(1, 'org/one', 110),
      ev({ stage: 'admission', step: 'admitted', kind: 'completed', time: at(200), component: 'admission-controller' }),
      ev({ stage: 'execution', step: 'queued', kind: 'waiting', time: at(210), attempt: 2 })
    ];
    const [lane] = buildLanes(snapshot(events), NOW);
    expect(lane.closed).toHaveLength(0);
    expect(lane.spans.every((s) => !s.postDelivery)).toBe(true);
    expect(lane.classification).toBe('inflight');
    expect(lane.current).toBe('queued');
  });
});

describe('outcome classification', () => {
  it('marks failed terminal work and keeps the stopping span as final', () => {
    const events = [
      ev({ stage: 'execution', step: 'claim', kind: 'started', time: at(10), attempt: 1 }),
      ev({ stage: 'execution', kind: 'stopped-safely', time: at(20), attempt: 1, diagnostic: 'owner-requested' }),
      ev({ stage: 'admission', step: AFTER_STOP, kind: 'failed', time: at(30), component: 'admission-controller' })
    ];
    const [lane] = buildLanes(snapshot(events), NOW);
    expect(lane.classification).toBe('failed');
    expect(lane.final?.stage).toBe('execution');
    expect(lane.final?.outcome).toBe('stopped-safely');
    expect(lane.final?.diagnostic).toBe('owner-requested');
    // after-work-stopped stays visible but is never the final stage or a stop.
    const afterStop = lane.spans.find((s) => s.stage === 'admission')!;
    expect(afterStop.afterStop).toBe(true);
    expect(afterStop.events.every(quietEvent)).toBe(true);
    expect(lane.stopped).toBe(1);
    expect(lane.deliveryMs).toBeNull();
  });

  it('classifies a blocked stage as blocked with the span as final', () => {
    const events = [
      ev({ stage: 'verification', step: 'queued', kind: 'waiting', time: at(10), attempt: 1 }),
      ev({ stage: 'verification', kind: 'blocked', time: at(20), attempt: 1, diagnostic: 'needs-clarification' })
    ];
    const [lane] = buildLanes(snapshot(events), NOW);
    expect(lane.classification).toBe('blocked');
    expect(lane.current).toBe('blocked');
    const s = lane.spans.find((x) => x.stage === 'verification')!;
    expect(s.outcome).toBe('blocked');
    expect(s.diagnostic).toBe('needs-clarification');
    expect(s.open).toBe(true);
    expect(lane.final).toBe(s);
    expect(lane.markers.map((m) => m.type)).toEqual(['blocked']);
  });

  it('classifies quarantined work as blocked and overrides the span outcome', () => {
    const events = [
      ev({ stage: 'publication', step: 'claim', kind: 'started', time: at(10), attempt: 1 }),
      ev({ stage: 'publication', kind: 'quarantined', time: at(20), attempt: 1, diagnostic: 'policy-violation' })
    ];
    const [lane] = buildLanes(snapshot(events), NOW);
    const s = lane.spans.find((x) => x.stage === 'publication')!;
    expect(s.outcome).toBe('quarantined');
    expect(s.diagnostic).toBe('policy-violation');
    expect(lane.classification).toBe('blocked');
    expect(lane.problemScore).toBe(0);
    expect(lane.markers.map((m) => m.type)).toEqual(['quarantined']);
  });

  it('reports a waiting lane as inflight queued', () => {
    const [lane] = buildLanes(snapshot([ev({ stage: 'review', step: 'queued', kind: 'waiting', time: at(10), attempt: 1 })]), NOW);
    const s = lane.spans[0];
    expect(s.outcome).toBe('waiting');
    expect(s.queuedMs).toBe(base + 10_000);
    expect(s.startMs).toBeNull();
    expect(s.open).toBe(true);
    expect(lane.classification).toBe('inflight');
    expect(lane.current).toBe('queued');
    expect(lane.currentSpan).toBe(s);
    expect(lane.hasOpen).toBe(true);
  });
});

describe('markers and clustering', () => {
  const events = [
    ev({ stage: 'review', step: 'queued', kind: 'waiting', time: at(10), attempt: 1, diagnostic: 'stale-wait' }),
    ev({ stage: 'review', kind: 'degraded', time: at(15), attempt: 1 }),
    ev({ stage: 'review', kind: 'retried', time: at(400), attempt: 1 }),
    ev({ stage: 'review', kind: 'blocked', time: at(405), attempt: 1 }),
    ev({ stage: 'review', kind: 'quarantined', time: at(407), attempt: 1 })
  ];

  it('collects markers in time order with stale-wait kept out of the queue time', () => {
    const [lane] = buildLanes(snapshot(events), NOW);
    expect(lane.markers.map((m) => m.type)).toEqual(['stale', 'degraded', 'retried', 'blocked', 'quarantined']);
    const s = lane.spans[0];
    expect(s.stale?.diagnostic).toBe('stale-wait');
    // A stale-wait is not the claim wait: queued falls back to the first event.
    expect(s.queuedMs).toBe(base + 10_000);
    expect(s.degraded).toHaveLength(1);
    expect(lane.classification).toBe('blocked');
  });

  it('clusters markers inside a time gap and surfaces the highest priority', () => {
    const [lane] = buildLanes(snapshot(events), NOW);
    const clusters = clusterMarkers(lane.markers, 10_000);
    expect(clusters).toHaveLength(2);
    expect(clusters[0].items.map((m) => m.type)).toEqual(['stale', 'degraded']);
    expect(clusters[0].top.type).toBe('degraded');
    expect(clusters[0].t0Ms).toBe(base + 10_000);
    expect(clusters[0].t1Ms).toBe(base + 15_000);
    expect(clusters[1].items.map((m) => m.type)).toEqual(['retried', 'blocked', 'quarantined']);
    expect(clusters[1].top.type).toBe('quarantined');
    // A narrower gap splits the cluster.
    expect(clusterMarkers(lane.markers, 1_000)).toHaveLength(5);
    expect(MARKER_PRIORITY.quarantined).toBeGreaterThan(MARKER_PRIORITY.retried);
  });
});

describe('filters and sorting', () => {
  const lanes = () => buildLanes(snapshot([
    // Lane A: failed, issue 1 in org/one, has a generative call.
    ev({ stage: 'execution', step: 'model-call', kind: 'progressed', time: at(10), attempt: 1, work: 'generative' }),
    ev({ stage: 'execution', kind: 'failed', time: at(20), attempt: 1 }),
    // Lane B: delivered, issue 2 in org/two.
    ...deliveredEvents(2, 'org/two', 110),
    // Lane C: work-item lane still running, no repository or issue.
    ev({ stage: 'execution', step: 'claim', kind: 'started', time: at(40), attempt: 1, issue: undefined, repository: undefined, workItem: 'wi-9' }),
    // Lane D: blocked, issue 3 in org/one.
    ev({ stage: 'verification', kind: 'blocked', time: at(50), attempt: 1, issue: 3, workItem: 'wi-3' })
  ]), NOW);

  it('filters by status, component, issue text and work class', () => {
    const all = lanes();
    expect(filterLanes(all, { status: 'failed' }).map((l) => l.key)).toEqual(['org/one#1']);
    expect(filterLanes(all, { status: 'all' })).toHaveLength(4);
    expect(filterLanes(all, { component: 'release-manager' }).map((l) => l.key)).toEqual(['org/two#2']);
    expect(filterLanes(all, { issueText: '#3' }).map((l) => l.key)).toEqual(['org/one#3']);
    expect(filterLanes(all, { issueText: 'two' }).map((l) => l.key)).toEqual(['org/two#2']);
    expect(filterLanes(all, { issueText: 'wi-9' }).map((l) => l.key)).toEqual(['work-item/wi-9']);
    expect(filterLanes(all, { work: 'generative' }).map((l) => l.key)).toEqual(['org/one#1']);
    expect(filterLanes(all, { work: 'automated' })).toHaveLength(4);
    expect(workOf(all[0].events[0])).toBe('generative');
    expect(workOf(all[1].events[0])).toBe('automated');
  });

  it('sorts recent by newest activity and problems by severity', () => {
    const all = lanes();
    expect(sortLanes(all, 'recent').map((l) => l.key)).toEqual(['org/two#2', 'org/one#3', 'work-item/wi-9', 'org/one#1']);
    expect(sortLanes(all, 'problems').map((l) => l.key)).toEqual(['org/one#3', 'org/one#1', 'work-item/wi-9', 'org/two#2']);
    expect(all.find((l) => l.key === 'org/one#3')?.problemScore).toBeLessThan(all.find((l) => l.key === 'org/two#2')?.problemScore ?? -1);
  });
});

describe('funnel and time windows', () => {
  const lanes = () => buildLanes(snapshot([
    // queued lane
    ev({ stage: 'review', step: 'queued', kind: 'waiting', time: at(10), attempt: 1, issue: 1 }),
    // running execution lane
    ev({ stage: 'execution', step: 'claim', kind: 'started', time: at(10), attempt: 1, issue: 2 }),
    // blocked lane
    ev({ stage: 'verification', kind: 'blocked', time: at(10), attempt: 1, issue: 3 }),
    // delivered lane (counts in no band)
    ...deliveredEvents(4, 'org/one', 110)
  ]), NOW);

  it('counts lanes per funnel band by their current station', () => {
    const bands = funnelOf(lanes());
    expect(bands.map((b) => b.key)).toEqual(['queued', 'execution', 'verification', 'review', 'publication', 'external-review', 'merge', 'blocked']);
    const count = (key: string) => bands.find((b) => b.key === key)?.count;
    expect(count('queued')).toBe(1);
    expect(count('execution')).toBe(1);
    expect(count('blocked')).toBe(1);
    expect(count('merge')).toBe(0);
    expect(bands.find((b) => b.key === 'execution')?.stage).toBe('execution');
    expect(bands.find((b) => b.key === 'queued')?.swatch).toBe('outline');
    expect(bands.find((b) => b.key === 'blocked')?.swatch).toBe('hatch');
  });

  it('computes the padded data extent and the range windows', () => {
    const all = lanes();
    const extent = extentOf(all, NOW);
    expect(extent.minMs).toBeLessThanOrEqual(base - 60e3);
    expect(extent.maxMs).toBeGreaterThanOrEqual(NOW + 60e3);
    // Empty extent falls back to one hour behind now.
    const empty = extentOf([], NOW);
    expect(empty.minMs).toBe(NOW - 3600e3 - 108e3);
    expect(empty.maxMs).toBe(NOW + 108e3);
    // One-hour range: 95% behind now, 5% ahead.
    const hour = rangeWindow(NOW, 1, extent);
    expect(hour.minMs).toBe(NOW - 3420e3);
    expect(hour.maxMs).toBe(NOW + 180e3);
    // 'fit' returns the extent, clamped to the 5-minute minimum like setView.
    const tiny = rangeWindow(NOW, 'fit', { minMs: base, maxMs: base + 1000 });
    expect(tiny.maxMs - tiny.minMs).toBe(300e3);
    const fit = rangeWindow(NOW, 'fit', extent);
    expect(fit.minMs).toBe(extent.minMs);
    expect(fit.maxMs).toBe(extent.maxMs);
  });
});
