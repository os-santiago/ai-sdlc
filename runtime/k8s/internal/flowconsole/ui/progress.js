// Progress bars of the flow console: each flow's milestones from issue to
// production, as /api/factory computes them (FactoryFlow.milestones and
// .progress, every milestone from a journal-backed flow event). The page
// only draws them: a compact segmented bar (Timeline lanes, Factory flows)
// and the large stepper of the per-flow view (#/flow/<owner>/<repo>/<n>).
// The bar says "k of N" and the milestone's name, never a time-based
// percentage. All values are inserted with textContent, never as HTML.
//
// The pure helpers are shared with the node unit test
// (scripts/flow-console-progress.test.js).
(function (root) {
  'use strict';

  const MILESTONES = ['issue-received', 'admitted', 'generating', 'verified', 'reviewed', 'pr-published', 'merged', 'built', 'released', 'deployed', 'production-verified'];
  const STATES = ['reached', 'current', 'blocked', 'failed', 'stopped', 'pending', 'not-configured'];
  const REPOSITORY = /^[a-z0-9][a-z0-9._-]{0,99}\/[a-z0-9][a-z0-9._-]{0,99}$/;
  const ROUTE = /^#\/flow\/([a-z0-9][a-z0-9._-]{0,99})\/([a-z0-9][a-z0-9._-]{0,99})\/([1-9][0-9]{0,9})$/;
  const REPAIRS = ['verification', 'review', 'external-review'];

  function milestoneLabel(name, t) { return MILESTONES.indexOf(name) >= 0 ? t('pg.m.' + name) : name; }
  function stateOf(m) { return m && STATES.indexOf(m.state) >= 0 ? m.state : 'pending'; }
  // Causes and diagnostics are contract values and stay untranslated,
  // except the two that say the events named none.
  function causeLabel(cause, t) {
    if (cause === 'reason-not-recorded') return t('fx.cause.not-recorded');
    if (cause === 'module-plan-unknown') return t('pg.planunknown.cause');
    if (cause === 'unknown' || !cause) return t('fx.cause.unknown');
    return cause;
  }
  function find(flow, name) { return (flow.milestones || []).find((m) => m.name === name); }

  // The bar's one-line reading: where a terminal flow stopped and why, else
  // k of N and the current (or last reached) milestone. A flow in progress
  // is never read as failed.
  function summary(flow, t) {
    const p = flow && flow.progress;
    if (!p || !p.total) return '';
    const module = p.module ? ' (' + p.module + ')' : '';
    if (p.stoppedAt) return t('pg.stopped', { m: milestoneLabel(p.stoppedAt, t), cause: causeLabel(p.cause, t) }) + module;
    const k = p.reached || 0;
    if (p.planUnknown && p.current) return t('pg.planunknown', { k, n: p.total });
    if (p.current) {
      const m = find(flow, p.current) || {};
      if (m.state === 'blocked') return t('pg.blocked', { k, n: p.total, m: milestoneLabel(p.current, t), why: m.diagnostic || t('pg.blocked.why') }) + module;
      const sub = m.sub === 'external-review' ? t('pg.sub.external-review') : '';
      return t('pg.current', { k, n: p.total, m: milestoneLabel(p.current, t) }) + (sub ? ' · ' + sub : '');
    }
    if (p.superseded) return t('pg.superseded', { k, n: p.total });
    const reached = (flow.milestones || []).filter((m) => m.state === 'reached');
    const last = reached.length ? reached[reached.length - 1].name : '';
    return t('pg.done', { k, n: p.total, m: last ? milestoneLabel(last, t) : '' });
  }

  // The repair or attempt badge of a bar that follows a newer attempt.
  function badge(flow, t) {
    const p = flow && flow.progress;
    if (!p || !(p.attempt > 1)) return '';
    if (REPAIRS.indexOf(p.repair) >= 0) return t('pg.repair', { r: t('pg.repair.' + p.repair), n: p.attempt });
    return t('pg.attempt', { n: p.attempt });
  }

  // One milestone's description (tooltip and stepper detail).
  function describe(m, t, stamp) {
    const state = stateOf(m);
    let text = milestoneLabel(m.name, t) + ' · ' + t('pg.state.' + state);
    if (state === 'reached') text += m.at ? ' ' + stamp(m.at) : ' · ' + t('pg.inferred');
    if (m.diagnostic && (state === 'failed' || state === 'stopped' || state === 'blocked')) text += ': ' + causeLabel(m.diagnostic, t);
    if (m.module) text += ' (' + m.module + ')';
    if (m.attempt > 1) text += ' · ' + t('fx.attempt', { n: m.attempt });
    // The generating milestone's step trace summary: enumerated counts only.
    if (typeof m.trace === 'string' && m.trace) text += ' · ' + m.trace;
    return text;
  }

  // One module's line in the per-flow view: where it is in the newest
  // delivery run and why.
  function moduleLine(m, t) {
    const state = STATES.indexOf(m.state) >= 0 ? m.state : 'pending';
    let text = t('flow.module', { module: m.module || '–', state: t('pg.state.' + state), m: milestoneLabel(m.milestone, t) });
    if (m.diagnostic && (state === 'failed' || state === 'stopped' || state === 'blocked')) text += ': ' + causeLabel(m.diagnostic, t);
    else if (m.diagnostic === 'superseded') text += ' · ' + t('pg.superseded.module');
    return text;
  }

  // Milliseconds from the previous reached milestone with a time to each
  // milestone with a time; null where either end is unknown.
  function gaps(milestones) {
    let prev = null;
    return (milestones || []).map((m) => {
      if (!m.at || !(m.state === 'reached' || m.state === 'failed' || m.state === 'stopped')) return null;
      const at = Date.parse(m.at);
      const gap = prev === null || !isFinite(at) ? null : Math.max(0, at - prev);
      if (m.state === 'reached' && isFinite(at)) prev = at;
      return gap;
    });
  }

  // #/flow/<owner>/<repo>/<n> <-> the lane "owner/repo#n".
  function routeLane(hash) {
    const m = ROUTE.exec(hash || '');
    return m ? m[1] + '/' + m[2] + '#' + m[3] : null;
  }
  function laneRoute(lane) {
    const m = /^([^#]+)#([1-9][0-9]{0,9})$/.exec(lane || '');
    return m && REPOSITORY.test(m[1]) ? '#/flow/' + m[1] + '/' + m[2] : null;
  }
  // Forge links, built only from the validated repository and the issue
  // number. The flow events carry no pull request number: the PR link is a
  // search for the factory's branches of the issue (ai-sdlc/issue-<n>-...).
  function issueURL(repository, issue) {
    return REPOSITORY.test(repository || '') && Number.isInteger(issue) && issue > 0 ? 'https://github.com/' + repository + '/issues/' + issue : null;
  }
  function pullsURL(repository, issue) {
    return issueURL(repository, issue) ? 'https://github.com/' + repository + '/pulls?q=' + encodeURIComponent('is:pr head:ai-sdlc/issue-' + issue + '-') : null;
  }
  // The configured production URL, only in the grammar the console and the
  // chart enforce (flowconsole.ProductionURLPattern).
  const PRODUCTION = /^https?:\/\/[A-Za-z0-9.-]+(:([1-9][0-9]{0,3}|[1-5][0-9]{4}|6[0-4][0-9]{3}|65[0-4][0-9]{2}|655[0-2][0-9]|6553[0-5]))?(\/([-A-Za-z0-9._~!$&()*+,;=:@\/?]|%[0-9A-Fa-f]{2})*)?$/;
  function productionURL(raw) {
    return typeof raw === 'string' && raw.length <= 512 && PRODUCTION.test(raw) ? raw : null;
  }

  // Reads of /api/factory are numbered across the timeline and the factory
  // view, so a read started earlier never replaces a later one.
  let reads = 0;
  function nextRead() { return ++reads; }

  // The outcome chip of a factory flow: its class and label. A delivered
  // flow is merged; with the outer loop its production state (issue #1580)
  // says whether the change reached production, is still being delivered,
  // or stopped after the merge.
  const PRODUCTION_STATES = { 'delivered-to-production': ['delivered', 'fx.out.production'], 'delivery-in-progress': ['inflight', 'fx.out.delivering'],
    'delivery-stopped': ['failed', 'fx.out.deliverystopped'] };
  function outcome(flow, t) {
    if (flow.outcome === 'delivered') {
      const p = PRODUCTION_STATES[flow.production];
      return p ? [p[0], t(p[1])] : ['delivered', t('fx.out.delivered')];
    }
    if (flow.outcome === 'failed') return ['failed', t('fx.out.failed')];
    return [flow.state === 'blocked' ? 'blocked' : 'inflight', t('fx.out.inprogress')];
  }

  const api = { nextRead, outcome, MILESTONES, STATES, milestoneLabel, causeLabel, summary, badge, describe, moduleLine, gaps, routeLane, laneRoute, issueURL, pullsURL, productionURL };
  if (typeof module === 'object' && module.exports) { module.exports = api; return; }
  root.FLOW_PROGRESS = api;
  if (typeof document === 'undefined') return;

  function el(tag, cls, value, parent) {
    const node = document.createElement(tag);
    if (cls) node.className = cls;
    if (value !== undefined && value !== null) node.textContent = value;
    if (parent) parent.appendChild(node);
    return node;
  }

  // A compact segmented bar: one segment per configured milestone, its
  // state as a class (colour plus a texture for blocked and stopped), the
  // reading as the accessible label and every segment's own tooltip.
  api.bar = function (parent, flow, t, stamp) {
    const box = el('span', 'pg-bar', null, parent);
    box.setAttribute('role', 'img');
    const text = summary(flow, t);
    box.setAttribute('aria-label', t('pg.aria', { s: text }));
    box.title = text + (badge(flow, t) ? ' · ' + badge(flow, t) : '');
    for (const m of flow.milestones || []) {
      if (m.state === 'not-configured') continue;
      el('span', 'pg-seg ' + stateOf(m), null, box).title = describe(m, t, stamp);
    }
    return box;
  };

  // The per-flow view's stepper: every milestone with its state, time, the
  // time since the previous milestone, and its diagnostic.
  api.stepper = function (parent, flow, t, stamp, duration) {
    const list = el('ol', 'pg-stepper', null, parent);
    const between = gaps(flow.milestones);
    (flow.milestones || []).forEach((m, i) => {
      const state = stateOf(m);
      const li = el('li', 'pg-step ' + state, null, list);
      if (m.name === (flow.progress || {}).current) li.setAttribute('aria-current', 'step');
      el('span', 'pg-dot', null, li).setAttribute('aria-hidden', 'true');
      el('span', 'pg-name', milestoneLabel(m.name, t), li);
      el('span', 'pg-state', t('pg.state.' + state) + (m.sub === 'external-review' ? ' · ' + t('pg.sub.external-review') : ''), li);
      let when = '';
      if (m.at) when = stamp(m.at);
      else if (state === 'reached') when = t('pg.inferred');
      el('span', 'pg-time', when, li);
      el('span', 'pg-gap', between[i] !== null ? t('pg.gap', { d: duration(between[i]) }) : '', li);
      if (m.diagnostic && (state === 'failed' || state === 'stopped' || state === 'blocked')) el('span', 'pg-diag', causeLabel(m.diagnostic, t), li);
      if (m.attempt > 1) el('span', 'pg-attempt', t('fx.attempt', { n: m.attempt }), li);
      if (typeof m.trace === 'string' && m.trace) el('span', 'pg-trace', m.trace, li);
    });
    return list;
  };
})(this);
