/*
 * flow-console-work.test.js — node --test coverage for the flow console's
 * work-class helpers (runtime/k8s/internal/flowconsole/ui/work.js): event
 * classification, the work filter, the formatted split and event revisions.
 * The split itself is computed and tested on the server
 * (internal/flowconsole/work.go).
 */
'use strict';

const test = require('node:test');
const assert = require('node:assert');
const path = require('path');

const work = require(path.join(__dirname, '..', 'runtime', 'k8s', 'internal', 'flowconsole', 'ui', 'work.js'));

test('workOf trusts only an explicit generative class', () => {
  assert.strictEqual(work.workOf({ work: 'generative', stage: 'execution', step: 'model-call' }), 'generative');
  assert.strictEqual(work.workOf({ work: 'automated', stage: 'execution', step: 'tool-call' }), 'automated');
  assert.strictEqual(work.workOf({ stage: 'execution', step: 'model-call' }), 'automated');
  assert.strictEqual(work.workOf({ work: 'Generative' }), 'automated');
  assert.strictEqual(work.workOf(null), 'automated');
});

test('the work filter keeps only the selected class', () => {
  const gen = { work: 'generative' }, auto = { work: 'automated' };
  assert.ok(work.workMatches('all', gen) && work.workMatches('all', auto));
  assert.ok(work.workMatches('generative', gen) && !work.workMatches('generative', auto));
  assert.ok(work.workMatches('automated', auto) && !work.workMatches('automated', gen));
});

test('share and sentence format the server split', () => {
  const w = { modelCalls: 12, generativeMs: 180000, automatedSteps: 31, automatedMs: 540000, toolRuns: 2, activeMs: 720000 };
  assert.strictEqual(work.share(w), 25);
  assert.strictEqual(work.share(work.EMPTY), 0);
  const t = (key, vars) => key + JSON.stringify(vars || {});
  const fmt = (ms) => ms / 60000 + 'm';
  assert.strictEqual(work.sentence(w, t, fmt), 'work.calls{"n":12,"d":"3m"} · work.steps{"n":31,"d":"9m"}work.tools{"n":2}');
  assert.strictEqual(work.sentence({ ...w, modelCalls: 1, automatedSteps: 1, toolRuns: 1 }, t, fmt), 'work.calls.one{"n":1,"d":"3m"} · work.steps.one{"n":1,"d":"9m"}work.tools.one{"n":1}');
  assert.strictEqual(work.sentence({ ...w, toolRuns: 0 }, t, fmt), 'work.calls{"n":12,"d":"3m"} · work.steps{"n":31,"d":"9m"}');
});

test('an id received again is a revision only when its content changed', () => {
  const old = { id: 'a', time: '2026-12-01T08:20:38Z', durationMs: 5000, attributes: { effects: '1', reason: 'comparison-failed' } };
  assert.strictEqual(work.revises(old, { ...old }), false);
  assert.strictEqual(work.revises(old, { ...old, attributes: { ...old.attributes } }), false);
  assert.strictEqual(work.revises(old, { ...old, time: '2026-12-01T08:23:32Z' }), true);
  assert.strictEqual(work.revises(old, { ...old, durationMs: 179000 }), true);
  assert.strictEqual(work.revises(old, { ...old, attributes: { decision: 'regression', effects: '1', reason: 'comparison-failed' } }), true);
  assert.strictEqual(work.revises({ id: 'b', time: 't' }, { id: 'b', time: 't', attributes: {} }), false);
  assert.strictEqual(work.revises(null, old), false);
});
