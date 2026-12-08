/*
 * flow-console-factory.test.js — node --test coverage for the flow console's
 * factory view helpers (runtime/k8s/internal/flowconsole/ui/factory.js): rate
 * formatting and the labels of categories, causes and stations. The figures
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
