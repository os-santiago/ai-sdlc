/*
 * flow-console-factory.test.js — node --test coverage for the flow console's
 * factory view helpers (runtime/k8s/internal/flowconsole/ui/factory.js): rate
 * formatting, the labels of categories, causes and stations, and the delivery
 * (DORA) tiles with their not-enough-data states. The figures
 * themselves are computed and tested on the server
 * (internal/flowconsole/factory.go).
 */
'use strict';

const test = require('node:test');
const assert = require('node:assert');
const path = require('path');

const factory = require(path.join(__dirname, '..', 'runtime', 'k8s', 'internal', 'flowconsole', 'ui', 'factory.js'));
global.window = {};
require(path.join(__dirname, '..', 'runtime', 'k8s', 'internal', 'flowconsole', 'ui', 'i18n.js'));
const strings = global.window.FLOW_I18N;

function translator(lang) {
  return (key, vars) => {
    let value = strings[lang][key];
    assert.notStrictEqual(value, undefined, 'missing ' + lang + ' string ' + key);
    if (vars) value = value.replace(/\{(\w+)\}/g, (m, k) => (vars[k] !== undefined ? String(vars[k]) : m));
    return value;
  };
}

test('rates are whole percents and undefined rates a dash', () => {
  assert.strictEqual(factory.pct(1 / 3), '33%');
  assert.strictEqual(factory.pct(0), '0%');
  assert.strictEqual(factory.pct(1), '100%');
  assert.strictEqual(factory.pct(null), '–');
  assert.strictEqual(factory.pct(undefined), '–');
});

test('every category of every station has a label in both languages', () => {
  for (const lang of ['en', 'es']) {
    const t = translator(lang);
    for (const station of factory.STATIONS) {
      for (const kind of ['refused', 'stopped']) {
        const label = factory.categoryLabel(station + '-' + kind, t);
        assert.ok(label.includes(t('fx.st.' + station)) || station === 'review', label);
      }
    }
    assert.strictEqual(factory.categoryLabel('review-refused', t), t('fx.cat.review-refused'));
    for (const c of ['delivered', 'in-progress', 'quarantined', 'unclassified']) assert.strictEqual(factory.categoryLabel(c, t), t('fx.cat.' + c));
    // An unexpected value never renders as itself.
    assert.strictEqual(factory.categoryLabel('<b>x</b>-refused', t), t('fx.cat.unclassified'));
  }
});

test('causes stay contract values except the two that say none was recorded', () => {
  const t = translator('es');
  assert.strictEqual(factory.causeLabel('candidate-failed', t), 'candidate-failed');
  assert.strictEqual(factory.causeLabel('reason-not-recorded', t), t('fx.cause.not-recorded'));
  assert.strictEqual(factory.causeLabel('unknown', t), t('fx.cause.unknown'));
  assert.strictEqual(factory.causeLabel('', t), t('fx.cause.unknown'));
  assert.strictEqual(factory.stationLabel('repair', t), 'Reparación');
  assert.strictEqual(factory.stationLabel('nope', t), 'nope');
});

test('the modules a quarantine holds are named in both languages, and nothing when none is held', () => {
  for (const lang of ['en', 'es']) {
    const t = translator(lang);
    assert.strictEqual(factory.blockedSummary(undefined, t), '');
    assert.strictEqual(factory.blockedSummary([], t), '');
    const line = factory.blockedSummary([{ module: 'rest-heroes' }, { module: 'rest-villains' }], t);
    assert.ok(line.includes('rest-heroes, rest-villains') && line.includes('(2)'), line);
    assert.ok(t('fx.blocking', { m: 'rest-heroes' }).includes('rest-heroes'));
  }
});

test('the runs awaiting a production approval are named in both languages, and nothing when none waits', () => {
  for (const lang of ['en', 'es']) {
    const t = translator(lang);
    assert.strictEqual(factory.awaitingSummary(undefined, t), '');
    assert.strictEqual(factory.awaitingSummary([], t), '');
    const line = factory.awaitingSummary([{ module: 'rest-villains' }], t);
    assert.ok(line.includes('rest-villains') && line.includes('(1)') && line !== 'fx.awaiting', line);
  }
});

test('deployment frequency reads per day, per week below one a day, and a dash without data', () => {
  const t = translator('en');
  assert.strictEqual(factory.frequency(1.5, t), '1.5 / day');
  assert.strictEqual(factory.frequency(0, t), '0 / day');
  assert.strictEqual(factory.frequency(1 / 7, t), '1 / week');
  assert.strictEqual(factory.frequency(null, t), '–');
  assert.strictEqual(translator('es')('fx.dora.perday', { n: 2 }), '2 / día');
});

// The dora block of TestDORAFiguresFromTheDeliveryJournal
// (internal/flowconsole/dora_test.go).
const fixtureDora = {
  windowDays: 2, deployments: 3, deploymentFrequency: 1.5, productionChanges: 6, changeFailures: 3, pendingChanges: 1, changeFailureRate: 0.5,
  restored: 1, openFailures: 2, mttrP50Seconds: 7190, mttrP90Seconds: 7190, leadChanges: 2, leadUnmeasured: 1,
  leadTimeForChangesP50Seconds: 110, leadTimeForChangesP90Seconds: 650,
};

test('the DORA tiles show the server figures with their counts', () => {
  const t = translator('en');
  const tiles = factory.doraTiles(fixtureDora, t);
  assert.deepStrictEqual(tiles.map((x) => x.label), ['Deployment frequency', 'Change failure rate', 'Time to restore p50', 'Lead time to production p50']);
  assert.deepStrictEqual(tiles.map((x) => x.value), ['1.5 / day', '50%', '1 h 59 min', '1 min 50 s']);
  assert.deepStrictEqual(tiles.map((x) => x.note), ['3 production-verified in 2 days', '3 failed of 6 production changes · 1 in progress',
    'p90 1 h 59 min · 1 restored · 2 open', 'p90 10 min 50 s · 2 changes · 1 merged before the window']);
  for (const x of tiles) assert.ok(x.help.length > 20, x.label);
});

test('the DORA tiles say when there is not enough data, in both languages', () => {
  for (const lang of ['en', 'es']) {
    const t = translator(lang);
    // No outer-loop event at all (the server's nulls), or no dora block.
    for (const d of [{ windowDays: 0, deployments: 0, deploymentFrequency: null, productionChanges: 0, changeFailures: 0, pendingChanges: 0, changeFailureRate: null,
      restored: 0, openFailures: 0, mttrP50Seconds: null, mttrP90Seconds: null, leadChanges: 0, leadUnmeasured: 0, leadTimeForChangesP50Seconds: null, leadTimeForChangesP90Seconds: null }, undefined]) {
      const tiles = factory.doraTiles(d, t);
      assert.deepStrictEqual(tiles.map((x) => x.value), ['–', '–', '–', '–']);
      assert.deepStrictEqual(tiles.map((x) => x.note), [t('fx.dora.freq.none'), t('fx.dora.cfr.none'), t('fx.dora.mttr.none'), t('fx.dora.lead.none')]);
    }
    // Failures, none restored: no time to restore, and the open failures said.
    const open = factory.doraTiles({ deploymentFrequency: 1, deployments: 1, windowDays: 1, productionChanges: 2, changeFailures: 1, changeFailureRate: 0.5, restored: 0, openFailures: 1, mttrP50Seconds: null, leadChanges: 0 }, t);
    assert.strictEqual(open[2].value, '–');
    assert.strictEqual(open[2].note, t('fx.dora.mttr.unrestored') + t('fx.dora.mttr.open.one'));
    assert.strictEqual(open[0].note, t('fx.dora.freq.note.one', { d: t('fx.dora.freq.days.one') }));
    assert.strictEqual(open[2].note.endsWith(t('fx.dora.mttr.open.one')), true);
    // No failure at all: a zero rate and no open failure.
    const clean = factory.doraTiles({ deploymentFrequency: 2, deployments: 2, windowDays: 1, productionChanges: 2, changeFailures: 0, changeFailureRate: 0, restored: 0, openFailures: 0, leadChanges: 0, leadUnmeasured: 2 }, t);
    assert.strictEqual(clean[1].value, '0%');
    assert.strictEqual(clean[2].note, t('fx.dora.mttr.none'));
    assert.strictEqual(clean[3].note, t('fx.dora.lead.none') + t('fx.dora.lead.unmeasured', { n: 2 }));
  }
});

test('changes failed by a failure drill are said to be left out of the change failure rate, in both languages', () => {
  for (const lang of ['en', 'es']) {
    const t = translator(lang);
    const base = { deploymentFrequency: 1, deployments: 1, windowDays: 1, productionChanges: 1, changeFailures: 0, changeFailureRate: 0, restored: 0, openFailures: 0, leadChanges: 0 };
    assert.strictEqual(factory.doraTiles(base, t)[1].note, t('fx.dora.cfr.note.one', { n: 0, m: 1 }));
    assert.strictEqual(factory.doraTiles({ ...base, drills: 1, drillsRolledBack: 1 }, t)[1].note, t('fx.dora.cfr.note.one', { n: 0, m: 1 }) + t('fx.dora.drills.one'));
    const two = factory.doraTiles({ ...base, drills: 2 }, t)[1].note;
    assert.ok(two.endsWith(t('fx.dora.drills', { n: 2 })) && two.includes('2') && !two.includes('fx.dora'), two);
    assert.ok(t('fx.drill') !== 'fx.drill' && t('fx.dora.cfr.help').length > 20);
    assert.ok(t('fx.drill.failed') !== 'fx.drill.failed' && t('fx.drill.failed') !== t('fx.drill'));
  }
});

test('a count of one reads in the singular in both languages', () => {
  const one = { windowDays: 1, deployments: 1, deploymentFrequency: 1, productionChanges: 1, changeFailures: 1, changeFailureRate: 1, restored: 1, openFailures: 1,
    mttrP50Seconds: 60, mttrP90Seconds: 60, leadChanges: 1, leadTimeForChangesP50Seconds: 30, leadTimeForChangesP90Seconds: 30 };
  assert.deepStrictEqual(factory.doraTiles(one, translator('en')).map((x) => x.note), ['1 production-verified in 1 day', '1 failed of 1 production change',
    'p90 1 min · 1 restored · 1 open', 'p90 30 s · 1 change']);
  assert.deepStrictEqual(factory.doraTiles(one, translator('es')).map((x) => x.note), ['1 verificado en producción en 1 día', '1 fallidos de 1 cambio en producción',
    'p90 1 min · 1 restaurado · 1 abierto', 'p90 30 s · 1 cambio']);
});

test('the deployment-frequency singular follows the deployment count, not the day count', () => {
  const dora = { windowDays: 7, deployments: 1, deploymentFrequency: 1 / 7, productionChanges: 1, changeFailures: 0, changeFailureRate: 0,
    restored: 0, openFailures: 0, leadChanges: 0 };
  assert.strictEqual(factory.doraTiles(dora, translator('en'))[0].note, '1 production-verified in 7 days');
  assert.strictEqual(factory.doraTiles(dora, translator('es'))[0].note, '1 verificado en producción en 7 días');
  // Several deployments in a single day keep the day's singular.
  const same = { ...dora, windowDays: 1, deployments: 3, deploymentFrequency: 3, productionChanges: 3 };
  assert.strictEqual(factory.doraTiles(same, translator('en'))[0].note, '3 production-verified in 1 day');
  assert.strictEqual(factory.doraTiles(same, translator('es'))[0].note, '3 verificados en producción en 1 día');
});

test('the delivery funnel names every class and stage in both languages', () => {
  for (const lang of ['en', 'es']) {
    const t = translator(lang);
    for (const c of factory.FUNNEL_CLASSES) assert.ok(factory.funnelClassLabel(c, t));
    for (const s of factory.FUNNEL_STAGES) assert.ok(t('fx.dfn.s.' + s));
    for (const p of ['early', 'late', 'either']) assert.ok(t('fx.dfn.p.' + p));
    // A class the page does not know reads as other, never blank.
    assert.strictEqual(factory.funnelClassLabel('future-class', t), t('fx.dfn.c.other'));
  }
});

test('the delivery funnel headline, rows and repository choice', () => {
  const t = translator('en');
  const total = { repository: undefined, dispatched: 4, delivered: 1, alreadySatisfied: 1, decided: 3, rate: 0.5, decidedRate: 2 / 3,
    earlyStops: 1, lateStops: 0, earlyShare: 1, lateCostMs: 0,
    stops: [{ class: 'already-satisfied', count: 1 }, { class: 'admission-refused', count: 1 }, { class: 'other', count: 0 }] };
  const repo = Object.assign({}, total, { repository: 'example/app', dispatched: 1 });
  assert.strictEqual(factory.funnelHeadline(total, t),
    'Delivered (merged) or already satisfied: 50% (2 of 4 dispatched; 67% of the 3 decided). Stops before generation: 100% (1 of 1); late stops cost 0 ms.');
  // Flows admitted and waiting for their repository's lane (issue #1355).
  assert.strictEqual(factory.funnelHeadline(Object.assign({}, total, { waitingForLane: 2 }), t),
    'Delivered (merged) or already satisfied: 50% (2 of 4 dispatched; 67% of the 3 decided). Stops before generation: 100% (1 of 1); late stops cost 0 ms. Admitted, waiting for the repository lane: 2.');
  assert.strictEqual(factory.funnelHeadline({ dispatched: 0 }, t), t('fx.dfn.none'));
  assert.strictEqual(factory.funnelHeadline(undefined, t), t('fx.dfn.none'));
  assert.deepStrictEqual(factory.funnelStops(total).map((s) => s.class), ['already-satisfied', 'admission-refused']);
  const funnels = { total, repositories: [repo] };
  assert.strictEqual(factory.funnelFor(funnels, 'example/app'), repo);
  assert.strictEqual(factory.funnelFor(funnels, 'example/none'), total);
  assert.strictEqual(factory.funnelFor(undefined, ''), null);
});

test('the production tile counts delivering and stopped-after-merge flows (#1580)', () => {
  const t = translator('en');
  assert.strictEqual(factory.productionNote({ delivered: 3, inProduction: 1, deliveryInProgress: 1, deliveryStopped: 1 }, t),
    'of 3 delivered · 1 delivering · 1 stopped after merge');
  assert.strictEqual(factory.productionNote({}, t), 'of 0 delivered · 0 delivering · 0 stopped after merge');
  const es = translator('es');
  for (const key of ['fx.production', 'fx.production.help', 'fx.deliverystop', 'fx.deliverystop.resolved']) es(key);
  // A resolved delivery stop is past tense: never "not in production" once
  // a retry, a carrying run or a later merge ended it.
  assert.match(factory.deliveryStopNote({ deliveryStop: true, resolved: false }, t), /not in production/);
  assert.doesNotMatch(factory.deliveryStopNote({ deliveryStop: true, resolved: true }, t), /not in production/);
  assert.match(factory.deliveryStopNote({ deliveryStop: true, resolved: true }, t), /since restarted or carried/);
  assert.doesNotMatch(factory.deliveryStopNote({ deliveryStop: true, resolved: true }, es), /no está en producción/);
  assert.match(factory.productionNote({ delivered: 2, deliveryInProgress: 0, deliveryStopped: 2 }, es), /2 detenidos tras la fusión/);
});

// Engine efficiency panel (issue #1672): the tiles over the console's own
// documents (tools/evaluation/fixtures/eval-report, generated by the Go
// factory builder), the empty state and an unknown panel version.
const evalFixtures = path.join(__dirname, '..', 'tools', 'evaluation', 'fixtures', 'eval-report');
function factoryFixture(name) { return JSON.parse(require('fs').readFileSync(path.join(evalFixtures, name), 'utf8')); }

test('the engine panel rates the self-reports of the window and per revision', () => {
  for (const lang of ['en', 'es']) {
    const t = translator(lang);
    const e = factory.engineEfficiency(factoryFixture('quarkus-live-engine-factory.json'));
    assert.ok(e, 'panel not read');
    assert.deepStrictEqual(factory.engineTiles(e.metrics, t).map((x) => x.value), ['93%', '17%', '0%', '1393000', '75%']);
    for (const x of factory.engineTiles(e.metrics, t)) {
      assert.ok(x.label && x.note && x.help, 'tile without text');
      assert.doesNotMatch(x.note, /\{\w+\}/, 'unfilled placeholder in ' + x.note);
    }
    const tiles = factory.engineTiles(e.metrics, translator('en'));
    assert.strictEqual(tiles[0].note, '89 of 96 tool calls succeeded · 2 not counted');
    assert.strictEqual(tiles[1].note, 'steps 1 · seconds 0 of 6 attempts');
    assert.strictEqual(tiles[3].note, 'over 1 delivered flows · lower bound: 2 flows without complete usage');
    assert.deepStrictEqual(e.byRevision.map((g) => factory.engineRevisionLabel(g.revision, translator('en'))), ['86badd578a73', 'several revisions']);
    for (const g of factory.ENGINE_GROUPS) assert.notStrictEqual(factory.engineRevisionLabel(g, t), g);
  }
});

test('the engine panel is empty-safe without self-reports and refuses an unknown version', () => {
  const t = translator('en');
  const doc = factoryFixture('battery-35-factory.json');
  const e = factory.engineEfficiency(doc);
  assert.ok(e, 'panel not read');
  assert.strictEqual(e.metrics.attempts, 0);
  assert.deepStrictEqual(factory.engineTiles(e.metrics, t).map((x) => x.value), ['–', '–', '–', '–', '–']);
  assert.deepStrictEqual(factory.engineTiles(undefined, t).map((x) => x.value), ['–', '–', '–', '–', '–']);
  assert.deepStrictEqual(e.byRevision.map((g) => g.revision), ['none']);
  doc.engine.efficiency.version = 'ai-sdlc.flow-factory.engine-efficiency/v2';
  assert.strictEqual(factory.engineEfficiency(doc), null);
  assert.strictEqual(factory.engineEfficiency({ version: 'ai-sdlc.flow-factory/v1' }), null);
  assert.strictEqual(factory.engineUsage({ value: null }), '–');
  assert.strictEqual(factory.engineUsage({ value: 1234.6 }), '1235');
});

test('the engine panel note counts the attempts without telemetry (#1702)', () => {
  const t = translator('en');
  const panel = (metrics) => ({ version: factory.ENGINE_EFFICIENCY, metrics, byRevision: [] });
  assert.strictEqual(factory.engineNote(null, t), t('fx.eng.unknown'));
  assert.strictEqual(factory.engineNote(panel({ attempts: 0 }), t), t('fx.eng.none'));
  assert.strictEqual(factory.engineNote(panel({ attempts: 4, flows: 2 }), t), t('fx.eng.note', { n: 4, f: 2 }));
  const note = factory.engineNote(panel({ attempts: 4, flows: 2, withoutTelemetry: 3 }), t);
  assert.ok(note.startsWith(t('fx.eng.note', { n: 4, f: 2 })) && note.includes('3 of them without telemetry'), note);
  assert.ok(factory.engineNote(panel({ attempts: 4, flows: 2, withoutTelemetry: 3 }), translator('es')).includes('3 de ellos sin telemetría'));
});
