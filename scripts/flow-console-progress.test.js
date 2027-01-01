/*
 * flow-console-progress.test.js — node --test coverage for the flow console's
 * progress bar helpers (runtime/k8s/internal/flowconsole/ui/progress.js): the
 * bar's reading ("k of N" and the milestone, or where a terminal flow
 * stopped and why), the repair badge, the times between milestones, the
 * per-flow route and the links it builds. The milestones themselves are
 * computed and tested on the server (internal/flowconsole/factory.go).
 */
'use strict';

const test = require('node:test');
const assert = require('node:assert');
const path = require('path');

const progress = require(path.join(__dirname, '..', 'runtime', 'k8s', 'internal', 'flowconsole', 'ui', 'progress.js'));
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

// A flow with the given milestone states (letters as in the Go tests:
// r reached, c current, b blocked, f failed, s stopped, p pending,
// n not-configured).
function flow(states, p, extra) {
  const names = { r: 'reached', c: 'current', b: 'blocked', f: 'failed', s: 'stopped', p: 'pending', n: 'not-configured' };
  const milestones = progress.MILESTONES.map((name, i) => {
    const state = names[states[i]];
    const m = { name, state };
    if (state === 'reached') m.at = new Date(Date.UTC(2026, 11, 1, 8, i * 5)).toISOString();
    return Object.assign(m, (extra || {})[name]);
  });
  return { milestones, progress: p };
}

test('every milestone and state has a label in both languages', () => {
  for (const lang of ['en', 'es']) {
    const t = translator(lang);
    for (const m of progress.MILESTONES) assert.ok(progress.milestoneLabel(m, t).length > 0);
    for (const s of progress.STATES) assert.ok(t('pg.state.' + s).length > 0);
    // An unexpected value never renders as a translated label.
    assert.strictEqual(progress.milestoneLabel('<b>x</b>', t), '<b>x</b>');
  }
});

test('the bar reads k of N and the current milestone, never a percentage', () => {
  const t = translator('en');
  const f = flow('rrrcpppnnnn', { reached: 3, total: 7, current: 'verified' });
  assert.strictEqual(progress.summary(f, t), '3 of 7 · Verified');
  assert.doesNotMatch(progress.summary(f, t), /%/);
  const es = translator('es');
  assert.strictEqual(progress.summary(f, es), '3 de 7 · Verificado');
  const done = flow('rrrrrrrnnnn', { reached: 7, total: 7 });
  assert.strictEqual(progress.summary(done, t), '7 of 7 · Merged');
  const prod = flow('rrrrrrrrrrr', { reached: 11, total: 11 });
  assert.strictEqual(progress.summary(prod, t), '11 of 11 · Production verified');
});

test('a terminal failure reads stopped at the milestone with its cause', () => {
  const t = translator('en');
  const f = flow('rrrfppppppp', { reached: 3, total: 11, stoppedAt: 'verified', cause: 'terminal-rejection' });
  assert.strictEqual(progress.summary(f, t), 'stopped at Verified: terminal-rejection');
  const missing = flow('rrrfppp', { reached: 3, total: 7, stoppedAt: 'verified', cause: 'reason-not-recorded' });
  assert.strictEqual(progress.summary(missing, t), 'stopped at Verified: ' + t('fx.cause.not-recorded'));
  assert.strictEqual(progress.summary(flow('rrrrrrrrrrs', { reached: 10, total: 11, stoppedAt: 'production-verified', cause: 'smoke-failed' }), translator('es')),
    'detenido en Verificado en producción: smoke-failed');
});

test('a blocked or waiting flow in progress is never read as failed', () => {
  const t = translator('en');
  const blocked = flow('rrbpppp', { reached: 2, total: 7, current: 'generating' }, { generating: { diagnostic: 'lease-lapsed' } });
  assert.strictEqual(progress.summary(blocked, t), '2 of 7 · blocked at Generating: lease-lapsed');
  const wait = flow('rrrrrrc', { reached: 6, total: 7, current: 'merged' }, { merged: { sub: 'external-review' } });
  assert.strictEqual(progress.summary(wait, t), '6 of 7 · Merged · external review round');
  for (const f of [blocked, wait]) assert.doesNotMatch(progress.summary(f, t), /stopped|failed/);
});

test('the badge names the repair and the attempt the bar follows', () => {
  const t = translator('en');
  assert.strictEqual(progress.badge({ progress: { attempt: 2, repair: 'verification' } }, t), 'verification repair, attempt 2');
  assert.strictEqual(progress.badge({ progress: { attempt: 3, repair: 'external-review' } }, translator('es')), 'reparación de revisión externa, intento 3');
  assert.strictEqual(progress.badge({ progress: { attempt: 2 } }, t), 'attempt 2');
  assert.strictEqual(progress.badge({ progress: { attempt: 2, repair: '<b>' } }, t), 'attempt 2');
  assert.strictEqual(progress.badge({ progress: { attempt: 1 } }, t), '');
  assert.strictEqual(progress.badge({ progress: {} }, t), '');
});

test('times between milestones skip unknown times', () => {
  const f = flow('rrrrcpp', {}, { admitted: { at: undefined } });
  const g = progress.gaps(f.milestones);
  assert.deepStrictEqual(g.slice(0, 5), [null, null, 10 * 60e3, 5 * 60e3, null]);
  const stopped = flow('rrfpppp', {}, { generating: { at: new Date(Date.UTC(2026, 11, 1, 8, 7)).toISOString() } });
  assert.strictEqual(progress.gaps(stopped.milestones)[2], 2 * 60e3);
});

test('the per-flow route maps to its lane and back, and refuses anything else', () => {
  assert.strictEqual(progress.routeLane('#/flow/os-santiago/quarkus-super-heroes/14'), 'os-santiago/quarkus-super-heroes#14');
  assert.strictEqual(progress.laneRoute('os-santiago/quarkus-super-heroes#14'), '#/flow/os-santiago/quarkus-super-heroes/14');
  for (const bad of ['', '#', '#/flow/a/b', '#/flow/a/b/0', '#/flow/A/b/1', '#/flow/a/b/1/x', '#/flow/a/<b>/1', '#/flow/../b/1', '#/flow/a/b/1?x']) {
    assert.strictEqual(progress.routeLane(bad), null, bad);
  }
  assert.strictEqual(progress.laneRoute('work-item/00000000-0000-4000-8000-000000000001'), null);
  assert.strictEqual(progress.laneRoute('#14'), null);
});

test('links are built only from the validated repository, issue and production URL', () => {
  assert.strictEqual(progress.issueURL('os-santiago/quarkus-super-heroes', 14), 'https://github.com/os-santiago/quarkus-super-heroes/issues/14');
  assert.strictEqual(progress.issueURL('evil"/x', 14), null);
  assert.strictEqual(progress.issueURL('a/b', 0), null);
  assert.strictEqual(progress.pullsURL('a/b', 7), 'https://github.com/a/b/pulls?q=' + encodeURIComponent('is:pr head:ai-sdlc/issue-7-'));
  assert.strictEqual(progress.productionURL('https://heroes.example.test/api'), 'https://heroes.example.test/api');
  assert.strictEqual(progress.productionURL('http://10.0.0.5:30080/'), 'http://10.0.0.5:30080/');
  for (const bad of ['javascript:alert(1)', 'data:text/html,x', 'https://u:p@h.example.test/', '', null, 'x'.repeat(600), 'HTTPS://h.example.test/',
    'https://h.example.test/#', 'https://h.example.test:65536/', 'https://hé.example.test/', 'https://h.example.test/a\\b', 'https://h.example.test/' + 'a'.repeat(520)]) {
    assert.strictEqual(progress.productionURL(bad), null, String(bad));
  }
});

test('a milestone description says its state, time or inference, and cause', () => {
  const t = translator('en');
  const stamp = (iso) => iso.slice(11, 16);
  assert.strictEqual(progress.describe({ name: 'verified', state: 'reached', at: '2026-12-01T08:20:38Z' }, t, stamp), 'Verified · reached 08:20');
  assert.strictEqual(progress.describe({ name: 'admitted', state: 'reached' }, t, stamp), 'Admitted · reached · ' + t('pg.inferred'));
  assert.strictEqual(progress.describe({ name: 'verified', state: 'failed', diagnostic: 'terminal-rejection', attempt: 2 }, t, stamp),
    'Verified · failed: terminal-rejection · attempt 2');
  assert.strictEqual(progress.describe({ name: 'built', state: 'not-configured' }, t, stamp), 'Built · not configured');
  assert.strictEqual(progress.describe({ name: 'built', state: '<x>' }, t, stamp), 'Built · pending');
});

test('an outer stop or block names its module, and each module has a line', () => {
  const t = translator('en');
  const f = flow('rrrrrrrrrfp', { reached: 9, total: 11, stoppedAt: 'deployed', cause: 'rollout-failed', module: 'rest-villains' });
  assert.strictEqual(progress.summary(f, t), 'stopped at Deployed: rollout-failed (rest-villains)');
  const b = flow('rrrrrrrrrbp', { reached: 9, total: 11, current: 'deployed', module: 'rest-villains' }, { deployed: { diagnostic: 'rollback', module: 'rest-villains' } });
  assert.strictEqual(progress.summary(b, t), '9 of 11 · blocked at Deployed: rollback (rest-villains)');
  assert.strictEqual(progress.describe({ name: 'deployed', state: 'failed', diagnostic: 'rolled-back', module: 'rest-heroes' }, t, (x) => x), 'Deployed · failed: rolled-back (rest-heroes)');
  assert.strictEqual(progress.moduleLine({ module: 'rest-villains', state: 'failed', milestone: 'deployed', diagnostic: 'rollout-failed' }, t), 'rest-villains: failed · Deployed: rollout-failed');
  assert.strictEqual(progress.moduleLine({ module: 'rest-heroes', state: 'reached', milestone: 'production-verified' }, translator('es')), 'rest-heroes: alcanzado · Verificado en producción');
});

test('a superseded run reads as waiting for the carrying run, never stopped', () => {
  const t = translator('en');
  const f = flow('rrrrrrrpppp', { reached: 7, total: 11, superseded: true });
  assert.strictEqual(progress.summary(f, t), '7 of 11 · superseded, waiting for the carrying run');
  assert.doesNotMatch(progress.summary(f, t), /stopped/);
  assert.strictEqual(progress.summary(f, translator('es')), '7 de 11 · reemplazada, esperando la ejecución que la incluye');
  assert.strictEqual(progress.moduleLine({ module: 'rest-heroes', state: 'pending', milestone: 'built', diagnostic: 'superseded' }, t),
    'rest-heroes: pending · Built · superseded, waiting for the carrying run');
});

test('a run without a module plan reads module plan unknown', () => {
  const f = flow('rrrrrrrbppp', { reached: 7, total: 11, current: 'built', planUnknown: true }, { built: { diagnostic: 'module-plan-unknown' } });
  assert.strictEqual(progress.summary(f, translator('en')), '7 of 11 · module plan unknown');
  assert.strictEqual(progress.summary(f, translator('es')), '7 de 11 · plan de módulos desconocido');
  assert.strictEqual(progress.describe(f.milestones[7], translator('en'), (x) => x), 'Built · blocked: module plan unknown');
});

test('a delivered flow says whether its merged change reached production (#1580)', () => {
  for (const lang of ['en', 'es']) {
    const t = translator(lang);
    const chip = (flow) => progress.outcome(flow, t);
    assert.deepStrictEqual(chip({ outcome: 'delivered' }), ['delivered', t('fx.out.delivered')]);
    assert.deepStrictEqual(chip({ outcome: 'delivered', production: 'delivered-to-production' }), ['delivered', t('fx.out.production')]);
    assert.deepStrictEqual(chip({ outcome: 'delivered', production: 'delivery-in-progress' }), ['inflight', t('fx.out.delivering')]);
    assert.deepStrictEqual(chip({ outcome: 'delivered', production: 'delivery-stopped' }), ['failed', t('fx.out.deliverystopped')]);
    assert.deepStrictEqual(chip({ outcome: 'delivered', production: 'something-new' }), ['delivered', t('fx.out.delivered')]);
    assert.deepStrictEqual(chip({ outcome: 'failed' }), ['failed', t('fx.out.failed')]);
    assert.deepStrictEqual(chip({ outcome: 'in-progress', state: 'blocked' }), ['blocked', t('fx.out.inprogress')]);
    assert.deepStrictEqual(chip({ outcome: 'in-progress', state: 'working' }), ['inflight', t('fx.out.inprogress')]);
  }
});
