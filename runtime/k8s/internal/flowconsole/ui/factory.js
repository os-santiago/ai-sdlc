// Factory view of the flow console: the autonomous flow seen as a factory
// (yield, failures by origin and cause, workstations, bottleneck, delivery
// funnel, delivered lots and andon incidents). Every figure comes from /api/factory
// (ai-sdlc.flow-factory/v1), computed by the server from the retained
// events; the page only formats it. All values are inserted with
// textContent or SVG text nodes, never as HTML.
//
// The pure helpers at the top are shared with the node unit test
// (scripts/flow-console-factory.test.js).
(function (root) {
  'use strict';

  const STATIONS = ['intake', 'admission', 'generation', 'verification', 'review', 'publication', 'external-review', 'repair', 'merge'];

  // A fraction in [0, 1] as a whole percent, or a dash when undefined.
  function pct(rate) {
    return rate === null || rate === undefined || !isFinite(rate) ? '–' : Math.round(rate * 100) + '%';
  }
  // "verification-refused" -> "Verification refused"; the review's refusal
  // is a request for changes.
  function categoryLabel(category, t) {
    if (category === 'delivered' || category === 'in-progress' || category === 'quarantined' || category === 'unclassified' || category === 'review-refused') {
      return t('fx.cat.' + category);
    }
    const m = /^(.*)-(refused|stopped)$/.exec(category || '');
    if (m && STATIONS.indexOf(m[1]) >= 0) return t('fx.cat.' + m[2], { station: t('fx.st.' + m[1]) });
    return t('fx.cat.unclassified');
  }
  // Causes are contract values and stay untranslated, except the two that
  // say the events named none.
  function causeLabel(cause, t) {
    if (cause === 'reason-not-recorded') return t('fx.cause.not-recorded');
    if (cause === 'unknown' || !cause) return t('fx.cause.unknown');
    return cause;
  }
  function stationLabel(station, t) { return STATIONS.indexOf(station) >= 0 ? t('fx.st.' + station) : station; }
  // The delivery modules a quarantine holds (incidents.blocked, absent when
  // none): one line naming them, or '' when none is held.
  function blockedSummary(blocked, t) {
    const names = (blocked || []).map((b) => b.module);
    return names.length ? t('fx.blocked', { n: names.length, m: names.join(', ') }) : '';
  }
  // The delivery runs held for a production approval
  // (incidents.awaitingApproval, absent when none): one line naming their
  // modules, or '' when none waits.
  function awaitingSummary(awaiting, t) {
    const names = (awaiting || []).map((b) => b.module);
    return names.length ? t('fx.awaiting', { n: names.length, m: names.join(', ') }) : '';
  }
  // The production tile's note: the delivered (merged) flows still being
  // delivered and those whose delivery stopped after the merge.
  // A delivery stop's note: open, the merged change is not in production;
  // resolved, past tense (a retry, a carrying run or a later merge ended it).
  function deliveryStopNote(i, t) {
    return t(i.resolved ? 'fx.deliverystop.resolved' : 'fx.deliverystop');
  }

  function productionNote(y, t) {
    return t('fx.production.note', { n: y.delivered || 0, p: y.deliveryInProgress || 0, s: y.deliveryStopped || 0 });
  }
  // A duration in milliseconds, or a dash when undefined.
  function dur(ms) {
    if (ms === undefined || ms === null || !isFinite(ms)) return '–';
    if (ms < 1000) return Math.round(ms) + ' ms';
    const s = ms / 1000;
    if (s < 60) return (s < 10 ? s.toFixed(1) : Math.round(s)) + ' s';
    const m = Math.floor(s / 60), rs = Math.round(s % 60);
    if (m < 60) return m + ' min' + (rs ? ' ' + rs + ' s' : '');
    const h = Math.floor(m / 60);
    return h + ' h ' + (m % 60) + ' min';
  }
  const secs = (s) => (s === undefined || s === null ? null : s * 1000);
  // Deployments per day: one decimal, per week below one a day, a dash
  // when undefined.
  function frequency(perDay, t) {
    if (perDay === undefined || perDay === null || !isFinite(perDay)) return '–';
    const one = (n) => String(Math.round(n * 10) / 10);
    if (perDay > 0 && perDay < 1) return t('fx.dora.perweek', { n: one(perDay * 7) });
    return t('fx.dora.perday', { n: one(perDay) });
  }
  // The delivery (DORA) tiles of /api/factory's dora block: label, value,
  // note and help of each, with the "not enough data" state spelled out.
  // Some notes have a singular form (key + '.one') for a count of 1.
  function plural(t, key, n, vars) { return t(n === 1 ? key + '.one' : key, vars); }
  function doraTiles(d, t) {
    d = d || {};
    const tiles = [];
    // windowDays is the server's denominator (at least one day).
    const days = Math.round((d.windowDays || 0) * 10) / 10;
    let note = d.deploymentFrequency === null || d.deploymentFrequency === undefined ? t('fx.dora.freq.none')
      : plural(t, 'fx.dora.freq.note', d.deployments || 0,
               { n: d.deployments || 0, d: plural(t, 'fx.dora.freq.days', days, { d: String(days) }) });
    tiles.push({ label: t('fx.dora.freq'), value: frequency(d.deploymentFrequency, t), note, help: t('fx.dora.freq.help') });
    note = d.changeFailureRate === null || d.changeFailureRate === undefined ? t('fx.dora.cfr.none')
      : plural(t, 'fx.dora.cfr.note', d.productionChanges, { n: d.changeFailures || 0, m: d.productionChanges || 0 });
    if (d.pendingChanges) note += t('fx.dora.pending', { n: d.pendingChanges });
    // Changes failed by an operator's failure drill are left out (dora.drills).
    if (d.drills) note += plural(t, 'fx.dora.drills', d.drills, { n: d.drills });
    tiles.push({ label: t('fx.dora.cfr'), value: pct(d.changeFailureRate), note, help: t('fx.dora.cfr.help') });
    if (d.restored) note = plural(t, 'fx.dora.mttr.note', d.restored, { p90: dur(secs(d.mttrP90Seconds)), n: d.restored });
    else note = d.openFailures ? t('fx.dora.mttr.unrestored') : t('fx.dora.mttr.none');
    if (d.openFailures) note += plural(t, 'fx.dora.mttr.open', d.openFailures, { n: d.openFailures });
    tiles.push({ label: t('fx.dora.mttr'), value: d.restored ? dur(secs(d.mttrP50Seconds)) : '–', note, help: t('fx.dora.mttr.help') });
    note = d.leadChanges ? plural(t, 'fx.dora.lead.note', d.leadChanges, { p90: dur(secs(d.leadTimeForChangesP90Seconds)), n: d.leadChanges }) : t('fx.dora.lead.none');
    if (d.leadUnmeasured) note += t('fx.dora.lead.unmeasured', { n: d.leadUnmeasured });
    tiles.push({ label: t('fx.dora.lead'), value: d.leadChanges ? dur(secs(d.leadTimeForChangesP50Seconds)) : '–', note, help: t('fx.dora.lead.help') });
    return tiles;
  }

  // Engine efficiency panel (/api/factory engine.efficiency, issue #1672):
  // the coding engine's self-reports, rated by the server. The page reads the
  // panel only in the version it knows, else shows it as unavailable.
  const ENGINE_EFFICIENCY = 'ai-sdlc.flow-factory.engine-efficiency/v1';
  const ENGINE_GROUPS = ['mixed', 'unknown', 'none', 'other'];
  function engineEfficiency(d) {
    const e = d && d.engine && d.engine.efficiency;
    return e && e.version === ENGINE_EFFICIENCY && e.metrics ? e : null;
  }
  // A revision group: the 12-hex engine revision as is, the server's other
  // groups by name.
  function engineRevisionLabel(revision, t) {
    return ENGINE_GROUPS.indexOf(revision) >= 0 ? t('fx.eng.rev.' + revision) : String(revision || '');
  }
  // The panel's note: the attempts with a self-report and, of those, the
  // attempts without telemetry (issue #1702), or why there is nothing.
  function engineNote(e, t) {
    const m = e ? e.metrics || {} : null;
    if (!e) return t('fx.eng.unknown');
    if (!m.attempts) return t('fx.eng.none');
    return t('fx.eng.note', { n: m.attempts, f: m.flows }) + (m.withoutTelemetry ? t('fx.eng.notelemetry', { n: m.withoutTelemetry }) : '');
  }
  // Input + output units per delivered flow, whole, or a dash when unknown.
  function engineUsage(rate) {
    return !rate || rate.value === null || rate.value === undefined || !isFinite(rate.value) ? '–' : String(Math.round(rate.value));
  }
  // The panel's tiles for one metrics block: label, value, note and help.
  function engineTiles(m, t) {
    m = m || {};
    const tool = m.toolCallEfficiency || {}, budget = m.budgetExhaustionRate || {}, kinds = budget.byKind || {};
    const noChange = m.noChangeRate || {}, usage = m.usagePerDeliveredChange || {}, wait = m.modelWaitShare || {};
    const skipped = (n) => (n ? t('fx.eng.unavailable', { n }) : '');
    return [
      { label: t('fx.eng.tools'), value: pct(tool.value), note: t('fx.eng.tools.note', { n: tool.numerator || 0, m: tool.denominator || 0 }) + skipped(tool.unavailable), help: t('fx.eng.tools.help') },
      { label: t('fx.eng.budget'), value: pct(budget.value),
        note: t('fx.eng.budget.note', { s: (kinds.steps || {}).numerator || 0, c: (kinds.seconds || {}).numerator || 0, m: budget.denominator || 0 }) + skipped(budget.unavailable), help: t('fx.eng.budget.help') },
      { label: t('fx.eng.nochange'), value: pct(noChange.value), note: t('fx.eng.nochange.note', { n: noChange.numerator || 0, m: noChange.denominator || 0 }) + skipped(noChange.unavailable), help: t('fx.eng.nochange.help') },
      { label: t('fx.eng.usage'), value: engineUsage(usage),
        note: t('fx.eng.usage.note', { n: usage.denominator || 0 }) + (usage.unavailable ? t('fx.eng.usage.lower', { n: usage.unavailable }) : ''), help: t('fx.eng.usage.help') },
      { label: t('fx.eng.wait'), value: pct(wait.median), note: t('fx.eng.wait.note', { n: wait.samples || 0 }) + skipped(wait.unavailable), help: t('fx.eng.wait.help') }
    ];
  }

  // Delivery funnel (/api/factory funnel, issue #1341). The stop classes
  // are the server's closed set (funnel.go); the page only labels them.
  const FUNNEL_CLASSES = ['already-satisfied', 'admission-refused', 'probe-refused', 'not-started', 'generation-no-change',
    'baseline-passes-unconfirmed', 'generation-stopped', 'verification-refused', 'repair-stopped', 'review-rejected', 'review-provider-stopped',
    'criterion-conflict', 'publication-refused', 'merge-refused', 'quarantined', 'repository-not-ready', 'other'];
  const FUNNEL_STAGES = ['admitted', 'probed', 'generated', 'verified', 'reviewed', 'merged', 'delivered'];
  function funnelClassLabel(c, t) { return t('fx.dfn.c.' + (FUNNEL_CLASSES.indexOf(c) >= 0 ? c : 'other')); }
  // The funnel's headline: resolved over dispatched, the rate over decided
  // flows, and the share of refusals before generation; then the flows
  // admitted and waiting for their repository's lane (issue #1355), if any.
  function funnelHeadline(f, t) {
    if (!f || !f.dispatched) return t('fx.dfn.none');
    return t('fx.dfn.headline', { r: pct(f.rate), n: f.delivered + f.alreadySatisfied, m: f.dispatched, d: pct(f.decidedRate), k: f.decided,
      e: pct(f.earlyShare), a: f.earlyStops, b: f.earlyStops + f.lateStops, c: dur(f.lateCostMs) }) +
      (f.waitingForLane ? ' ' + t('fx.dfn.waiting', { n: f.waitingForLane }) : '');
  }
  // The funnel's stop rows worth a line: classes with at least one stop.
  function funnelStops(f) { return ((f && f.stops) || []).filter((s) => s.count > 0 || s.held > 0); }
  // The funnel to show: the chosen repository's, else the total.
  function funnelFor(funnels, repository) {
    if (!funnels) return null;
    return (funnels.repositories || []).find((r) => r.repository === repository) || funnels.total;
  }

  const api = { STATIONS, pct, deliveryStopNote, productionNote, categoryLabel, causeLabel, stationLabel, dur, frequency, doraTiles, blockedSummary, awaitingSummary,
    FUNNEL_CLASSES, FUNNEL_STAGES, funnelClassLabel, funnelHeadline, funnelStops, funnelFor,
    ENGINE_EFFICIENCY, ENGINE_GROUPS, engineEfficiency, engineRevisionLabel, engineNote, engineUsage, engineTiles };
  if (typeof module === 'object' && module.exports) { module.exports = api; return; }
  root.FLOW_FACTORY = api;
  if (typeof document === 'undefined') return;

  // ---------- page ----------
  const STRINGS = root.FLOW_I18N || { en: {} };
  const NS = 'http://www.w3.org/2000/svg';
  const $ = (id) => document.getElementById(id);
  function t(key, vars) {
    const table = STRINGS[document.documentElement.lang] || STRINGS.en;
    let value = table[key] !== undefined ? table[key] : (STRINGS.en[key] !== undefined ? STRINGS.en[key] : key);
    if (vars) value = value.replace(/\{(\w+)\}/g, (m, k) => (vars[k] !== undefined ? String(vars[k]) : m));
    return value;
  }
  function el(tag, cls, value, parent) {
    const node = document.createElement(tag);
    if (cls) node.className = cls;
    if (value !== undefined && value !== null) node.textContent = value;
    if (parent) parent.appendChild(node);
    return node;
  }
  function svg(tag, attrs, parent) {
    const node = document.createElementNS(NS, tag);
    for (const k in attrs) node.setAttribute(k, attrs[k]);
    if (parent) parent.appendChild(node);
    return node;
  }
  const pad = (n) => String(n).padStart(2, '0');
  function clock(iso) { const d = new Date(iso); return pad(d.getHours()) + ':' + pad(d.getMinutes()); }
  function day(iso) { const d = new Date(iso); return d.getFullYear() + '-' + pad(d.getMonth() + 1) + '-' + pad(d.getDate()); }
  function stamp(iso) { return day(iso) + ' ' + clock(iso); }
  function laneName(lane, issue) { return issue ? '#' + issue : lane; }
  function outcomeChip(f) { return root.FLOW_PROGRESS.outcome(f, t); }

  let doc = null, timer = null, pending = false, applied = 0;
  // A read applies only when it started after the one shown.
  function apply(d, seq) {
    if (!d || d.version !== 'ai-sdlc.flow-factory/v1' || seq < applied) return false;
    applied = seq;
    doc = d;
    $('fx-error').hidden = true;
    render();
    return true;
  }
  const FLOW_ROWS = 200;

  function tile(parent, label, value, note, help) {
    const box = el('div', 'tile', null, parent);
    const head = el('div', 'tile-label', label, box);
    head.title = help;
    el('div', 'tile-value', value, box);
    el('div', 'tile-note', note, box).title = note;
    box.title = help;
    return box;
  }

  function renderSummary(d) {
    const y = d.yield, box = $('fx-tiles');
    box.textContent = '';
    tile(box, t('fx.success'), pct(y.successRate), t('fx.success.note', { n: y.delivered, m: y.terminal }), t('fx.success.help'));
    tile(box, t('fx.fpy'), pct(y.firstPassYield), t('fx.fpy.note', { n: y.firstPass, m: y.terminal }), t('fx.fpy.help'));
    tile(box, t('fx.recovery'), pct(y.repairRecovery), t('fx.recovery.note', { n: y.repairedDelivered, m: y.repairedTerminal }), t('fx.recovery.help'));
    tile(box, t('fx.inprogress'), String(y.inProgress), t('fx.inprogress.note', { b: y.blocked, n: y.flows }), t('fx.inprogress.help'));
    // With the outer loop, how many delivered (merged) flows reached
    // production, and how many are still delivering or stopped after merge.
    if (d.outerLoop) tile(box, t('fx.production'), String(y.inProduction || 0), productionNote(y, t), t('fx.production.help'));
    tile(box, t('fx.lead'), dur(d.lots.leadP50Ms), d.lots.count ? t('fx.lead.note', { p90: dur(d.lots.leadP90Ms), n: d.lots.count }) : t('fx.lead.none'), t('fx.lead.help'));
    tile(box, t('fx.andon'), String(d.incidents.open), t('fx.andon.note', { n: d.incidents.total }), t('fx.andon.help'));
    const dora = $('fx-dora');
    dora.textContent = '';
    for (const x of doraTiles(d.dora, t)) tile(dora, x.label, x.value, x.note, x.help);
    // Outcome bar: delivered, failed, in progress, with the counts as text.
    const bar = $('fx-outcomes');
    bar.textContent = '';
    const parts = [['delivered', y.delivered], ['failed', y.failed], ['inflight', y.inProgress]];
    const total = y.flows || 1;
    for (const [cls, n] of parts) {
      if (!n) continue;
      const seg = el('span', 'fx-seg ' + cls, null, bar);
      seg.style.flexGrow = String(n / total);
      seg.title = t('fx.seg.' + cls, { n });
    }
    bar.setAttribute('aria-label', t('fx.outcomes.aria', { d: y.delivered, f: y.failed, p: y.inProgress, n: y.flows }));
    $('fx-outcomes-text').textContent = t('fx.outcomes.aria', { d: y.delivered, f: y.failed, p: y.inProgress, n: y.flows });
  }

  function renderWindow(d) {
    const w = d.window;
    let text = w.from ? t('fx.window', { from: stamp(w.from), to: stamp(w.to), n: w.events }) : t('fx.window.empty');
    if (w.span) text += t('fx.window.span', { span: w.span });
    text += t('fx.window.read', { t: stamp(w.now) });
    if (w.truncated) text += t('fx.window.truncated');
    $('fx-window').textContent = text;
  }

  // The repository the funnel shows ('' for every repository).
  let funnelRepository = '';
  // The repository list the <select> was built from: it is rebuilt only
  // when the list changes, so a refresh keeps its focus and selection.
  let funnelRepos = null;
  function renderFunnel(d) {
    const funnels = d.funnel;
    const select = $('fx-dfn-repo');
    const repos = ((funnels && funnels.repositories) || []).map((r) => r.repository);
    $('fx-dfn-repo-label').hidden = repos.length < 2;
    if (repos.indexOf(funnelRepository) < 0) funnelRepository = '';
    const key = repos.join('\n');
    if (key !== funnelRepos) {
      const focused = document.activeElement === select;
      funnelRepos = key;
      select.textContent = '';
      el('option', null, t('fx.dfn.all'), select).value = '';
      for (const r of repos) el('option', null, r, select).value = r;
      if (focused) select.focus({ preventScroll: true });
    }
    // The "all" option follows the page's language without a rebuild.
    if (select.options.length) select.options[0].textContent = t('fx.dfn.all');
    if (select.value !== funnelRepository) select.value = funnelRepository;
    const f = funnelRepository ? funnelFor(funnels, funnelRepository) : (funnels && funnels.total);
    $('fx-dfn-headline').textContent = funnelHeadline(f, t);
    $('fx-dfn-headline').title = t('fx.dfn.headline.help');
    const stages = $('fx-dfn-stages');
    stages.textContent = '';
    const total = (f && f.dispatched) || 0;
    for (const s of (f && f.stages) || []) {
      const tr = el('tr', null, null, stages);
      const th = el('th', null, t('fx.dfn.s.' + s.stage), tr);
      th.scope = 'row';
      el('td', 'num', String(s.reached), tr);
      const cell = el('td', 'fx-share', null, tr);
      const track = el('span', 'fx-share-track', null, cell);
      el('span', 'fx-share-bar', null, track).style.width = (total ? s.reached / total * 100 : 0) + '%';
      el('span', 'fx-share-text', pct(total ? s.reached / total : null), cell);
    }
    const body = $('fx-dfn-stops');
    body.textContent = '';
    const rows = funnelStops(f);
    $('fx-dfn-empty').hidden = rows.length > 0;
    for (const s of rows) {
      const tr = el('tr', s.resolved ? 'fx-dfn-resolved' : '', null, body);
      const th = el('th', null, funnelClassLabel(s.class, t) + (s.resolved ? ' · ' + t('fx.dfn.resolved') : ''), tr);
      th.scope = 'row';
      el('td', s.phase === 'early' ? 'fx-dfn-early' : '', t('fx.dfn.p.' + s.phase), tr);
      el('td', 'num', String(s.count) + (s.held ? ' · ' + t('fx.dfn.held', { n: s.held }) : ''), tr);
      el('td', 'num fx-dfn-early', String(s.early), tr);
      el('td', 'num', String(s.late), tr);
      el('td', 'num', dur(s.costTotalMs) + ' · p50 ' + dur(s.costP50Ms), tr);
      el('td', 'fx-dfn-causes', (s.causes || []).map((c) => causeLabel(c.cause, t) + (c.detail ? ' (' + c.detail + ')' : '') + ' ×' + c.count).join(', '), tr);
    }
  }

  // The engine efficiency panel: the window's tiles, a note saying the
  // figures are self-reported (or that none was reported), and the rates
  // per revision group.
  function renderEngine(d) {
    const e = engineEfficiency(d), box = $('fx-eng'), body = $('fx-eng-revisions');
    box.textContent = '';
    body.textContent = '';
    const m = e ? e.metrics : null;
    for (const x of engineTiles(m, t)) tile(box, x.label, x.value, x.note, x.help);
    $('fx-eng-note').textContent = engineNote(e, t);
    const groups = e ? e.byRevision || [] : [];
    $('fx-eng-more').hidden = groups.length === 0;
    for (const g of groups) {
      const tr = el('tr', null, null, body);
      const th = el('th', null, engineRevisionLabel(g.revision, t), tr);
      th.scope = 'row';
      const x = engineTiles(g.metrics, t);
      el('td', 'num', String(g.metrics.flows), tr);
      el('td', 'num', String(g.metrics.attempts), tr);
      for (const v of x) el('td', 'num', v.value, tr).title = v.note;
    }
  }

  function renderFailures(d) {
    const list = $('fx-failures');
    list.textContent = '';
    $('fx-failures-empty').hidden = d.failures.length > 0;
    const max = Math.max(1, ...d.failures.map((f) => f.count));
    for (const f of d.failures) {
      const li = el('li', null, null, list);
      const name = el('span', 'fx-fail-name', categoryLabel(f.category, t), li);
      name.title = t('fx.origin', { station: stationLabel(f.station, t) });
      el('span', 'fx-fail-cause', causeLabel(f.cause, t), li);
      const track = el('span', 'fx-fail-track', null, li);
      el('span', 'fx-fail-bar', null, track).style.width = (f.count / max * 100) + '%';
      el('span', 'fx-fail-count', String(f.count), li);
    }
  }

  function renderStations(d) {
    const body = $('fx-stations');
    body.textContent = '';
    const b = d.bottleneck;
    let totalLoad = 0;
    for (const s of d.stations) totalLoad += s.queueTotalMs + s.processingTotalMs;
    for (const s of d.stations) {
      const tr = el('tr', b && b.station === s.station ? 'fx-bottleneck' : '', null, body);
      const th = el('th', null, null, tr);
      th.scope = 'row';
      el('span', null, stationLabel(s.station, t), th);
      if (b && b.station === s.station) el('span', 'chip blocked fx-bn-chip', t('fx.bn.chip'), th);
      const work = el('td', 'fx-work', null, tr);
      const glyph = el('span', 'work-glyph ' + s.work, s.work === 'generative' ? '✦' : '⚙', work);
      glyph.setAttribute('aria-hidden', 'true');
      el('span', null, ' ' + t('w.' + s.work), work);
      el('td', 'num', String(s.completed), tr);
      el('td', 'num', String(s.wip), tr);
      el('td', 'num', s.waits || s.waiting ? dur(s.queueP50Ms) + ' / ' + dur(s.queueP90Ms) + (s.waiting ? ' · ' + t('fx.waiting', { n: s.waiting }) : '') + (s.staleWaiting ? ' · ' + t('fx.stale', { n: s.staleWaiting }) : '') : '–', tr);
      const proc = el('td', 'num', s.measured ? (s.runs ? dur(s.processingP50Ms) + ' / ' + dur(s.processingP90Ms) : '–') : t('fx.notmeasured'), tr);
      if (!s.measured) proc.title = t('fx.notmeasured.help');
      el('td', 'num', s.refused + s.stopped ? t('fx.stops', { r: s.refused, s: s.stopped }) : '0', tr);
      const share = totalLoad > 0 ? (s.queueTotalMs + s.processingTotalMs) / totalLoad : 0;
      const cell = el('td', 'fx-share', null, tr);
      const track = el('span', 'fx-share-track', null, cell);
      el('span', 'fx-share-bar', null, track).style.width = (share * 100) + '%';
      el('span', 'fx-share-text', pct(totalLoad > 0 ? share : null), cell);
      cell.title = t('fx.share.help', { q: dur(s.queueTotalMs), p: dur(s.processingTotalMs) });
    }
    const line = $('fx-bottleneck');
    if (!b) line.textContent = t('fx.bn.none');
    else if (b.metric === 'load-share') line.textContent = t('fx.bn.load', { station: stationLabel(b.station, t), p: pct(b.share), d: dur(b.loadMs), wip: b.wip });
    else line.textContent = t('fx.bn.wip', { station: stationLabel(b.station, t), wip: b.wip });
    if (b && b.staleWaiting) line.textContent += t('fx.bn.stale', { n: b.staleWaiting });
  }

  function renderLots(d) {
    const chart = $('fx-lots');
    chart.textContent = '';
    const l = d.lots, buckets = l.buckets;
    $('fx-lots-title').textContent = t(l.bucket === 'day' ? 'fx.lots.day' : 'fx.lots.hour');
    const width = Math.max(chart.clientWidth || 640, 320), height = 120, left = 28, bottom = 20;
    chart.setAttribute('viewBox', '0 0 ' + width + ' ' + height);
    const max = Math.max(1, ...buckets.map((b) => b.count));
    const step = buckets.length ? (width - left) / buckets.length : 0;
    const barW = Math.max(2, Math.min(28, step - 2));
    const y = (n) => (height - bottom) - (n / max) * (height - bottom - 8);
    svg('line', { x1: left, x2: width, y1: height - bottom, y2: height - bottom, class: 'fx-axis' }, chart);
    const top = svg('text', { x: left - 6, y: y(max) + 4, 'text-anchor': 'end', class: 'fx-tick' }, chart);
    top.textContent = String(max);
    const zero = svg('text', { x: left - 6, y: height - bottom + 4, 'text-anchor': 'end', class: 'fx-tick' }, chart);
    zero.textContent = '0';
    const every = Math.max(1, Math.ceil(buckets.length / 8));
    buckets.forEach((b, i) => {
      const x = left + i * step + (step - barW) / 2;
      const label = (l.bucket === 'day' ? day(b.start) : clock(b.start));
      // A hit target the full height of the bucket, so empty buckets have a tooltip too.
      const hit = svg('rect', { x: left + i * step, y: 0, width: step, height: height - bottom, class: 'fx-hit' }, chart);
      svg('title', {}, hit).textContent = t('fx.lots.tip', { t: label, n: b.count });
      if (b.count) {
        const bar = svg('rect', { x, y: y(b.count), width: barW, height: (height - bottom) - y(b.count), rx: Math.min(4, barW / 2), class: 'fx-lot' }, chart);
        svg('title', {}, bar).textContent = t('fx.lots.tip', { t: label, n: b.count });
      }
      if (i % every === 0) {
        const cx = left + i * step + step / 2;
        const tick = svg('text', { x: Math.min(cx, width - 2), y: height - 5, 'text-anchor': cx > width - 24 ? 'end' : 'middle', class: 'fx-tick' }, chart);
        tick.textContent = label;
      }
    });
    chart.setAttribute('aria-label', t('fx.lots.aria', { n: l.count, b: buckets.length }));
    $('fx-lots-note').textContent = l.count ? t('fx.lots.note', { n: l.count, p50: dur(l.leadP50Ms), p90: dur(l.leadP90Ms) }) : t('fx.lead.none');
    const body = $('fx-deliveries');
    body.textContent = '';
    for (const x of l.deliveries) {
      const tr = el('tr', null, null, body);
      el('td', null, stamp(x.time), tr);
      el('td', null, laneName(x.lane, x.issue), tr).title = x.lane;
      el('td', 'num', String(x.attempt || 1), tr);
      el('td', 'num', dur(x.leadTimeMs), tr);
    }
  }

  function renderIncidents(d) {
    const list = $('fx-incidents');
    list.textContent = '';
    $('fx-incidents-empty').hidden = d.incidents.items.length > 0;
    $('fx-incidents-count').textContent = t('fx.andon.count', { o: d.incidents.open, n: d.incidents.total });
    const held = blockedSummary(d.incidents.blocked, t);
    $('fx-blocked').textContent = held;
    $('fx-blocked').hidden = !held;
    const awaiting = awaitingSummary(d.incidents.awaitingApproval, t);
    $('fx-awaiting').textContent = awaiting;
    $('fx-awaiting').hidden = !awaiting;
    for (const i of d.incidents.items) {
      const li = el('li', i.resolved ? 'resolved' : 'open', null, list);
      el('span', 'time', stamp(i.time), li);
      el('span', 'chip ' + (i.resolved ? 'delivered' : 'failed'), i.resolved ? t('fx.resolved') : t('fx.open'), li);
      el('span', 'fx-inc-what', laneName(i.lane, i.issue) + (i.attempt ? ' · ' + t('fx.attempt', { n: i.attempt }) : '') + ' · ' + stationLabel(i.station, t), li).title = i.lane;
      el('span', 'fx-inc-diag', i.kind + ' · ' + i.diagnostic + (i.module ? ' · ' + i.module : ''), li);
      if (i.blocking) el('span', 'fx-inc-note fx-inc-blocking', t('fx.blocking', { m: i.module }), li);
      if (i.deliveryStop) el('span', 'fx-inc-note fx-inc-blocking', deliveryStopNote(i, t), li);
      if (i.drill) el('span', 'fx-inc-note fx-inc-drill', t('fx.drill'), li);
      if (i.drillRollbackFailed) el('span', 'fx-inc-note fx-inc-blocking', t('fx.drill.failed'), li);
      if (i.resolved && i.resolvedAt) el('span', 'fx-inc-note', t('fx.resolved.at', { t: stamp(i.resolvedAt) }), li);
    }
  }

  function renderFlows(d) {
    const list = $('fx-flows');
    // Keep the flows a reader opened, and the keyboard focus inside the
    // list, across refreshes.
    const opened = new Set(Array.from(list.querySelectorAll('details[open]'), (d) => d.dataset.lane));
    const active = document.activeElement;
    const focusedLane = active && list.contains(active) && active.closest('details') ? active.closest('details').dataset.lane : null;
    // The flow view link keeps its focus too, not only the summary.
    const focusedLink = focusedLane !== null && active.classList.contains('flow-open');
    let refocus = null;
    list.textContent = '';
    const flows = d.flows.slice(0, FLOW_ROWS);
    $('fx-flows-count').textContent = t('fx.flows.count', { n: flows.length, m: d.yield.flows });
    for (const f of flows) {
      const item = el('details', 'fx-flow', null, list);
      item.dataset.lane = f.lane;
      item.open = opened.has(f.lane);
      const sum = el('summary', null, null, item);
      if (f.lane === focusedLane) refocus = sum;
      el('span', 'fx-flow-lane', laneName(f.lane, f.issue), sum).title = f.lane;
      const [cls, text] = outcomeChip(f);
      el('span', 'chip ' + cls, text, sum);
      let what = categoryLabel(f.category, t);
      if (f.outcome === 'in-progress') what = t('fx.at', { station: stationLabel(f.station, t), state: t('fx.state.' + (f.state || 'queued')) });
      else if (f.outcome === 'failed') what += ' · ' + causeLabel(f.cause, t);
      el('span', 'fx-flow-what', what, sum);
      el('span', 'fx-flow-meta', (f.repaired ? t('fx.repaired') + ' · ' : '') + ((f.attempts || 1) === 1 ? t('fx.attempts.one') : t('fx.attempts', { n: f.attempts })) + (f.leadTimeMs !== undefined && f.leadTimeMs !== null ? ' · ' + t('fx.leadof', { d: dur(f.leadTimeMs) }) : ''), sum);
      // The flow's progress bar from issue to production (progress.js).
      const P = root.FLOW_PROGRESS;
      if (P && f.milestones) {
        const bar = el('span', 'fx-flow-progress', null, sum);
        P.bar(bar, f, t, stamp);
        el('span', 'pg-text', P.summary(f, t), bar);
        const badge = P.badge(f, t);
        if (badge) el('span', 'pg-badge', badge, bar);
      }
      const dl = el('dl', 'fx-flow-detail', null, item);
      const row = (k, v) => { el('dt', null, k, dl); el('dd', null, v, dl); };
      row(t('fx.d.path'), (f.path || []).map((s) => stationLabel(s, t)).join(' → ') || '–');
      const route = root.FLOW_PROGRESS && root.FLOW_PROGRESS.laneRoute(f.lane);
      if (route) {
        el('dt', null, t('fx.d.progress'), dl);
        const a = el('a', 'flow-open', t('flow.open'), el('dd', null, null, dl));
        a.href = route;
        if (focusedLink && f.lane === focusedLane) refocus = a;
      }
      if (f.outcome === 'failed') row(t('fx.d.origin'), stationLabel(f.station, t) + ' · ' + causeLabel(f.cause, t));
      if (f.trigger) row(t('fx.d.trigger'), stationLabel(f.trigger.station, t) + ' · ' + causeLabel(f.trigger.cause, t));
      if (f.repairOrigins && f.repairOrigins.length) row(t('fx.d.repairs'), f.repairOrigins.join(', '));
      if (f.interruptions) row(t('fx.d.interruptions'), String(f.interruptions));
      const e = f.decided;
      row(f.outcome === 'in-progress' ? t('fx.d.last') : t('fx.d.decided'),
        stamp(e.time) + ' · ' + [e.stage, e.step, e.kind, e.diagnostic].filter(Boolean).join(' / ') + (e.attempt ? ' · ' + t('fx.attempt', { n: e.attempt }) : ''));
      row(t('fx.d.span'), stamp(f.first) + ' – ' + stamp(f.last));
    }
    if (refocus) refocus.focus({ preventScroll: true });
  }

  function render() {
    if (!doc || $('factory').hidden) return;
    renderWindow(doc);
    renderSummary(doc);
    renderFailures(doc);
    renderStations(doc);
    renderFunnel(doc);
    renderEngine(doc);
    renderLots(doc);
    renderIncidents(doc);
    renderFlows(doc);
  }

  function load() {
    if (pending) return;
    pending = true;
    const seq = root.FLOW_PROGRESS ? root.FLOW_PROGRESS.nextRead() : 0;
    // A failed or unexpected response keeps the last document and says so;
    // the next valid one clears the notice.
    fetch('api/factory', { cache: 'no-store' }).then((r) => {
      if (!r.ok) throw new Error('status ' + r.status);
      return r.json();
    }).then((d) => {
      if (!d || d.version !== 'ai-sdlc.flow-factory/v1') throw new Error('unexpected document');
      pending = false;
      apply(d, seq);
    }).catch(() => { pending = false; $('fx-error').hidden = false; });
  }

  function setView(view, save) {
    const factory = view === 'factory';
    document.body.dataset.view = factory ? 'factory' : 'timeline';
    $('factory').hidden = !factory;
    document.querySelectorAll('#view-switch button').forEach((b) => b.setAttribute('aria-pressed', String(b.dataset.view === (factory ? 'factory' : 'timeline'))));
    if (save) { try { localStorage.setItem('flow-console-view', factory ? 'factory' : 'timeline'); } catch (_) { /* storage unavailable */ } }
    clearInterval(timer);
    if (factory) { load(); timer = setInterval(load, 10000); render(); }
    // The timeline sizes itself on resize.
    else window.dispatchEvent(new Event('resize'));
  }

  document.querySelectorAll('#view-switch button').forEach((b) => b.addEventListener('click', () => setView(b.dataset.view, true)));
  $('fx-dfn-repo').addEventListener('change', (ev) => { funnelRepository = ev.target.value; render(); });
  // The timeline refetches /api/factory after live messages (app.js): the
  // same read refreshes this view.
  window.addEventListener('flow-factory', (ev) => {
    if (ev.detail) apply(ev.detail.doc, ev.detail.seq);
  });
  // Re-render in the page's language when the language toggle changes it.
  new MutationObserver(render).observe(document.documentElement, { attributes: true, attributeFilter: ['lang'] });
  let wanted = new URLSearchParams(location.search).get('view');
  if (!wanted) { try { wanted = localStorage.getItem('flow-console-view'); } catch (_) { wanted = null; } }
  setView(wanted === 'factory' ? 'factory' : 'timeline', false);
})(this);
