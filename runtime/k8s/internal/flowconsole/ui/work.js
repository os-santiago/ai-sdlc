// Work classes of the flow console: pure helpers shared by app.js and the
// node unit test (scripts/flow-console-work.test.js). The split itself is
// computed by the server (/api/work, ai-sdlc.flow-work/v1) on time
// intervals; the page only classifies events and formats the totals.
(function (root) {
  'use strict';
  // An event is generative only when the server says so; anything else,
  // including an event without the field, is automated.
  function workOf(e) { return e && e.work === 'generative' ? 'generative' : 'automated'; }
  function workMatches(filter, e) { return filter === 'all' || workOf(e) === filter; }
  // Share of working time that was generative, in whole percent.
  function share(w) {
    const total = (w && w.generativeMs || 0) + (w && w.automatedMs || 0);
    return total > 0 ? Math.round(w.generativeMs / total * 100) : 0;
  }
  // "12 model calls, 3 min · 31 automated steps, 9 min incl. 2 Tekton builds"
  function sentence(w, t, fmt) {
    const gen = t(w.modelCalls === 1 ? 'work.calls.one' : 'work.calls', { n: w.modelCalls, d: fmt(w.generativeMs) });
    const auto = t(w.automatedSteps === 1 ? 'work.steps.one' : 'work.steps', { n: w.automatedSteps, d: fmt(w.automatedMs) }) +
      (w.toolRuns ? t(w.toolRuns === 1 ? 'work.tools.one' : 'work.tools', { n: w.toolRuns }) : '');
    return gen + ' · ' + auto;
  }
  // revises reports whether e, received under the id of the already held
  // event old, is a revision: the server sends an id again only to revise it
  // (a verification refusal read before its stop record was readable), and
  // then its time, duration or attributes differ. Attribute keys arrive
  // sorted (the server encodes a map), so the JSON forms compare.
  function revises(old, e) {
    return !!old && !!e && (old.time !== e.time || old.durationMs !== e.durationMs ||
      JSON.stringify(old.attributes || {}) !== JSON.stringify(e.attributes || {}));
  }
  const api = { workOf, workMatches, share, sentence, revises, EMPTY: { modelCalls: 0, generativeMs: 0, automatedSteps: 0, automatedMs: 0, toolRuns: 0, activeMs: 0 } };
  if (typeof module === 'object' && module.exports) module.exports = api;
  else root.FLOW_WORK = api;
})(this);
