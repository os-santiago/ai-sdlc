import { beforeAll, describe, expect, it } from 'vitest';
import type { Translate } from '../i18n';
import { categoryLabel, deliveryStopNote, doraTiles, ENGINE_EFFICIENCY, ENGINE_GROUPS, engineEfficiency, engineNote, engineRevisionLabel, engineTiles, engineUsage, flowOutcome, frequency, laneRoute, productionNote, progressBadge, progressSummary } from '../utils/factory';

let en: Translate;
let es: Translate;

beforeAll(async () => {
  (globalThis as any).window = {};
  // @ts-expect-error the shared legacy tables are a non-module browser script.
  await import('../../../ui/i18n.js');
  const tables = ((globalThis as typeof globalThis & { window?: { FLOW_I18N?: Record<string, Record<string, string>> } }).window?.FLOW_I18N || {}) as Record<string, Record<string, string>>;
  const make = (lang: string): Translate => (key, vars) => {
    let value = tables[lang]?.[key] || tables.en[key] || key;
    if (vars) value = value.replace(/\{(\w+)\}/g, (match, name) => vars[name] !== undefined ? String(vars[name]) : match);
    return value;
  };
  en = make('en');
  es = make('es');
});

describe('factory formatting helpers', () => {
  it('labels categories without rendering unexpected contract values as labels', () => {
    expect(categoryLabel('verification-refused', en)).toContain('Verification');
    expect(categoryLabel('delivered', es)).toBe(es('fx.cat.delivered'));
    expect(categoryLabel('<b>x</b>-refused', en)).toBe(en('fx.cat.unclassified'));
  });

  it('formats deployment frequency by day or week', () => {
    expect(frequency(1.5, en)).toBe('1.5 / day');
    expect(frequency(1 / 7, en)).toBe('1 / week');
    expect(frequency(null, en)).toBe('–');
  });

  it('renders the server DORA figures with their counts', () => {
    const tiles = doraTiles({
      windowDays: 2,
      deployments: 3,
      deploymentFrequency: 1.5,
      productionChanges: 6,
      changeFailures: 3,
      pendingChanges: 1,
      changeFailureRate: 0.5,
      restored: 1,
      openFailures: 2,
      mttrP50Seconds: 7190,
      mttrP90Seconds: 7190,
      leadChanges: 2,
      leadUnmeasured: 1,
      leadTimeForChangesP50Seconds: 110,
      leadTimeForChangesP90Seconds: 650
    }, en);
    expect(tiles.map((tile) => tile.value)).toEqual(['1.5 / day', '50%', '1 h 59 min', '1 min 50 s']);
    expect(tiles[0].note).toBe('3 production-verified in 2 days');
    const single = doraTiles({ windowDays: 1, deployments: 1, deploymentFrequency: 1 } as any, en);
    expect(single[0].note).toBe('1 production-verified in 1 day');
    const oneInTwo = doraTiles({ windowDays: 2, deployments: 1, deploymentFrequency: 0.5 } as any, en);
    expect(oneInTwo[0].note).toBe('1 production-verified in 2 days');
    expect(tiles[1].note).toBe('3 failed of 6 production changes · 1 in progress');
  });
});

describe('flow progress helpers', () => {
  it('reads progress as milestones, never a percentage', () => {
    const flow = {
      milestones: [
        { name: 'issue-received', state: 'reached' },
        { name: 'admitted', state: 'reached' },
        { name: 'generating', state: 'reached' },
        { name: 'verified', state: 'current' }
      ],
      progress: { reached: 3, total: 7, current: 'verified' }
    } as never;
    expect(progressSummary(flow, en)).toBe('3 of 7 · Verified');
    expect(progressSummary(flow, en)).not.toContain('%');
    expect(progressSummary(flow, es)).toBe('3 de 7 · Verificado');
  });

  it('names repair attempts and validates lane routes', () => {
    expect(progressBadge({ progress: { attempt: 2, repair: 'verification' } } as never, en)).toBe('verification repair, attempt 2');
    expect(progressBadge({ progress: { attempt: 3, repair: 'external-review' } } as never, es)).toBe('reparación de revisión externa, intento 3');
    expect(laneRoute('os-santiago/quarkus-super-heroes#14')).toBe('#/flow/os-santiago/quarkus-super-heroes/14');
    expect(laneRoute('work-item/00000000-0000-4000-8000-000000000001')).toBeNull();
  });
});

describe('production state helpers (#1580)', () => {
  it('labels delivered flows by production state and keeps unknown states as delivered', () => {
    expect(flowOutcome({ outcome: 'delivered', production: 'delivery-stopped' }, en)).toEqual({ color: 'red', text: 'merged · delivery stopped' });
    expect(flowOutcome({ outcome: 'delivered', production: 'delivered-to-production' }, en)).toEqual({ color: 'green', text: 'in production' });
    expect(flowOutcome({ outcome: 'delivered', production: 'delivery-in-progress' }, es)).toEqual({ color: 'blue', text: 'fusionado · entregándose' });
    expect(flowOutcome({ outcome: 'delivered', production: 'future-state' }, en)).toEqual({ color: 'green', text: 'delivered' });
    expect(flowOutcome({ outcome: 'delivered' }, en)).toEqual({ color: 'green', text: 'delivered' });
    expect(flowOutcome({ outcome: 'in-progress', state: 'blocked' }, en).color).toBe('orange');
  });

  it('writes the production tile note', () => {
    const y = { flows: 3, delivered: 3, failed: 0, inProgress: 0, blocked: 0, terminal: 3, firstPass: 3, repairedTerminal: 0, repairedDelivered: 0,
      successRate: 1, firstPassYield: 1, repairRecovery: null, inProduction: 1, deliveryInProgress: 1, deliveryStopped: 1 };
    expect(productionNote(y, en)).toBe('of 3 delivered · 1 delivering · 1 stopped after merge');
  });

  it('words a resolved delivery stop in the past tense (#1580)', () => {
    expect(deliveryStopNote({ resolved: false }, en)).toBe('delivery stopped after the merge: the merged change is not in production');
    expect(deliveryStopNote({ resolved: true }, en)).toBe('delivery stopped after the merge, since restarted or carried by a later delivery');
    expect(deliveryStopNote({ resolved: true }, en)).not.toMatch(/not in production/);
    expect(deliveryStopNote({ resolved: true }, es)).not.toMatch(/no está en producción/);
  });
});

describe('engine efficiency panel', () => {
  it('reads only the known version and labels every server group', () => {
    expect(engineEfficiency({ engine: { efficiency: { version: 'ai-sdlc.flow-factory.engine-efficiency/v2', metrics: {} } } } as any)).toBeNull();
    expect(engineEfficiency({} as any)).toBeNull();
    expect(engineEfficiency({ engine: { efficiency: { version: ENGINE_EFFICIENCY, metrics: {}, byRevision: [] } } } as any)).not.toBeNull();
    for (const g of ENGINE_GROUPS) expect(engineRevisionLabel(g, en)).not.toBe(g);
    expect(engineRevisionLabel('0123456789ab', en)).toBe('0123456789ab');
  });

  it('names the steps and seconds budgets in their places', () => {
    const rate = (numerator: number, denominator: number) => ({ unit: 'attempt', numerator, denominator, value: numerator / denominator, unavailable: 0 });
    const budget = { ...rate(7, 9), byKind: { steps: rate(2, 9), seconds: rate(5, 9) } };
    const tiles = engineTiles({ budgetExhaustionRate: budget } as any, en);
    expect(tiles[1].value).toBe('78%');
    expect(tiles[1].note).toBe('steps 2 · seconds 5 of 9 attempts');
  });

  it('shows dashes, not zeros, without data', () => {
    expect(engineTiles(null, en).map((x) => x.value)).toEqual(['–', '–', '–', '–', '–']);
    expect(engineUsage({ value: null })).toBe('–');
    expect(engineUsage({ value: 2.5 })).toBe('3');
  });

  it('counts the attempts without telemetry in the note, never as zeros (#1702)', () => {
    const panel = (metrics: object) => ({ version: ENGINE_EFFICIENCY, selfReported: true, metrics, byRevision: [] }) as any;
    expect(engineNote(null, en)).toBe(en('fx.eng.unknown'));
    expect(engineNote(panel({ attempts: 0 }), en)).toBe(en('fx.eng.none'));
    expect(engineNote(panel({ attempts: 4, flows: 2 }), en)).toBe(en('fx.eng.note', { n: 4, f: 2 }));
    expect(engineNote(panel({ attempts: 4, flows: 2, withoutTelemetry: 3 }), en)).toBe(en('fx.eng.note', { n: 4, f: 2 }) + en('fx.eng.notelemetry', { n: 3 }));
    expect(engineNote(panel({ attempts: 4, flows: 2, withoutTelemetry: 3 }), es)).toContain('3 de ellos sin telemetría');
  });
});
