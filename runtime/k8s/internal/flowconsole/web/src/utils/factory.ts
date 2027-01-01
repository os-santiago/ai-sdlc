import type { FactoryBlockedModule, FactoryDocument, FactoryDORA, FactoryEngineEfficiency, FactoryEngineMetrics, FactoryEngineRate, FactoryFlow, FactoryIncident, FactoryMilestone, FactoryModule, FactoryWindow, FactoryYield } from '../types';
import { dur, pct, secs, stamp } from '../format';
import type { Translate } from '../i18n';

export const STATIONS = ['intake', 'admission', 'generation', 'verification', 'review', 'publication', 'external-review', 'repair', 'merge'];
export const MILESTONES = ['issue-received', 'admitted', 'generating', 'verified', 'reviewed', 'pr-published', 'merged', 'built', 'released', 'deployed', 'production-verified'];
export const STATES = ['reached', 'current', 'blocked', 'failed', 'stopped', 'pending', 'not-configured'];
const REPAIRS = ['verification', 'review', 'external-review'];
const REPOSITORY = /^[a-z0-9][a-z0-9._-]{0,99}\/[a-z0-9][a-z0-9._-]{0,99}$/;
// Same grammar as flowconsole.ProductionURLPattern: anything else is dropped.
const PRODUCTION = /^https?:\/\/[A-Za-z0-9.-]+(:([1-9][0-9]{0,3}|[1-5][0-9]{4}|6[0-4][0-9]{3}|65[0-4][0-9]{2}|655[0-2][0-9]|6553[0-5]))?(\/([-A-Za-z0-9._~!$&()*+,;=:@/?]|%[0-9A-Fa-f]{2})*)?$/;

export { pct, dur };

export function categoryLabel(category: string, t: Translate): string {
  if (['delivered', 'in-progress', 'quarantined', 'unclassified', 'review-refused'].includes(category)) {
    return t(`fx.cat.${category}`);
  }
  const match = /^(.*)-(refused|stopped)$/.exec(category || '');
  if (match && STATIONS.includes(match[1])) return t(`fx.cat.${match[2]}`, { station: t(`fx.st.${match[1]}`) });
  return t('fx.cat.unclassified');
}

export function causeLabel(cause: string | undefined, t: Translate): string {
  if (cause === 'reason-not-recorded') return t('fx.cause.not-recorded');
  if (cause === 'module-plan-unknown') return t('pg.planunknown.cause');
  if (cause === 'unknown' || !cause) return t('fx.cause.unknown');
  return cause;
}

export function stationLabel(station: string, t: Translate): string {
  return STATIONS.includes(station) ? t(`fx.st.${station}`) : station;
}

/** Translated flow state; a state this build does not know shows as sent. */
export function stateLabel(state: string | undefined, t: Translate): string {
  const name = state || 'queued';
  const key = `fx.state.${name}`;
  const label = t(key);
  return label === key ? name : label;
}

export function blockedSummary(blocked: FactoryBlockedModule[] | undefined, t: Translate): string {
  const names = (blocked || []).map((b) => b.module);
  return names.length ? t('fx.blocked', { n: names.length, m: names.join(', ') }) : '';
}

export function awaitingSummary(awaiting: FactoryBlockedModule[] | undefined, t: Translate): string {
  const names = (awaiting || []).map((b) => b.module);
  return names.length ? t('fx.awaiting', { n: names.length, m: names.join(', ') }) : '';
}

export function frequency(perDay: number | null | undefined, t: Translate): string {
  if (perDay === undefined || perDay === null || !isFinite(perDay)) return '–';
  const one = (n: number) => String(Math.round(n * 10) / 10);
  if (perDay > 0 && perDay < 1) return t('fx.dora.perweek', { n: one(perDay * 7) });
  return t('fx.dora.perday', { n: one(perDay) });
}

function plural(t: Translate, key: string, n: number, vars?: Record<string, string | number>): string {
  return t(n === 1 ? `${key}.one` : key, vars);
}

export interface MetricTile {
  label: string;
  value: string;
  note: string;
  help: string;
}

export function hasDoraData(d: Partial<FactoryDORA>): boolean {
  return Boolean(d.deployments || d.productionChanges || d.pendingChanges || d.restored || d.openFailures || d.leadChanges || d.drills);
}

export function doraTiles(d: Partial<FactoryDORA>, t: Translate): MetricTile[] {
  const tiles: MetricTile[] = [];
  const days = Math.round((d.windowDays || 0) * 10) / 10;
  let note = d.deploymentFrequency === null || d.deploymentFrequency === undefined ? t('fx.dora.freq.none')
    // As the legacy console (#1223): the note's singular follows the
    // deployment count, and the day count is pluralized on its own.
    : plural(t, 'fx.dora.freq.note', d.deployments || 0,
      { n: d.deployments || 0, d: plural(t, 'fx.dora.freq.days', days, { d: String(days) }) });
  tiles.push({ label: t('fx.dora.freq'), value: frequency(d.deploymentFrequency, t), note, help: t('fx.dora.freq.help') });

  note = d.changeFailureRate === null || d.changeFailureRate === undefined ? t('fx.dora.cfr.none')
    : plural(t, 'fx.dora.cfr.note', d.productionChanges || 0, { n: d.changeFailures || 0, m: d.productionChanges || 0 });
  if (d.pendingChanges) note += t('fx.dora.pending', { n: d.pendingChanges });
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

export function milestoneLabel(name: string, t: Translate): string {
  return MILESTONES.includes(name) ? t(`pg.m.${name}`) : name;
}

export function stateOf(m?: FactoryMilestone): string {
  return m && STATES.includes(m.state) ? m.state : 'pending';
}

function findMilestone(flow: FactoryFlow, name?: string): FactoryMilestone | undefined {
  return (flow.milestones || []).find((m) => m.name === name);
}

export function progressSummary(flow: FactoryFlow, t: Translate): string {
  const p = flow?.progress;
  if (!p || !p.total) return '';
  const module = p.module ? ` (${p.module})` : '';
  if (p.stoppedAt) return t('pg.stopped', { m: milestoneLabel(p.stoppedAt, t), cause: causeLabel(p.cause, t) }) + module;
  const k = p.reached || 0;
  if (p.planUnknown && p.current) return t('pg.planunknown', { k, n: p.total });
  if (p.current) {
    const m = findMilestone(flow, p.current) || {} as FactoryMilestone;
    if (m.state === 'blocked') return t('pg.blocked', { k, n: p.total, m: milestoneLabel(p.current, t), why: m.diagnostic || t('pg.blocked.why') }) + module;
    const sub = m.sub === 'external-review' ? t('pg.sub.external-review') : '';
    return t('pg.current', { k, n: p.total, m: milestoneLabel(p.current, t) }) + (sub ? ` · ${sub}` : '');
  }
  if (p.superseded) return t('pg.superseded', { k, n: p.total });
  const reached = (flow.milestones || []).filter((m) => m.state === 'reached');
  const last = reached.length ? reached[reached.length - 1].name : '';
  return t('pg.done', { k, n: p.total, m: last ? milestoneLabel(last, t) : '' });
}

export function progressBadge(flow: FactoryFlow, t: Translate): string {
  const p = flow?.progress;
  if (!p || !(p.attempt && p.attempt > 1)) return '';
  if (p.repair && REPAIRS.includes(p.repair)) return t('pg.repair', { r: t(`pg.repair.${p.repair}`), n: p.attempt });
  return t('pg.attempt', { n: p.attempt });
}

export function describeMilestone(m: FactoryMilestone, t: Translate, stamp: (iso: string) => string): string {
  const state = stateOf(m);
  let text = `${milestoneLabel(m.name, t)} · ${t(`pg.state.${state}`)}`;
  if (state === 'reached') text += m.at ? ` ${stamp(m.at)}` : ` · ${t('pg.inferred')}`;
  if (m.diagnostic && ['failed', 'stopped', 'blocked'].includes(state)) text += `: ${causeLabel(m.diagnostic, t)}`;
  if (m.module) text += ` (${m.module})`;
  if (m.attempt && m.attempt > 1) text += ` · ${t('fx.attempt', { n: m.attempt })}`;
  if (typeof m.trace === 'string' && m.trace) text += ` · ${m.trace}`;
  return text;
}

export function moduleLine(m: FactoryModule, t: Translate): string {
  const state = STATES.includes(m.state) ? m.state : 'pending';
  let text = t('flow.module', { module: m.module || '–', state: t(`pg.state.${state}`), m: milestoneLabel(m.milestone, t) });
  if (m.diagnostic && ['failed', 'stopped', 'blocked'].includes(state)) text += `: ${causeLabel(m.diagnostic, t)}`;
  else if (m.diagnostic === 'superseded') text += ` · ${t('pg.superseded.module')}`;
  return text;
}

export type OutcomeColor = 'green' | 'red' | 'orange' | 'blue';

const PRODUCTION_STATES: Record<string, [OutcomeColor, string]> = {
  'delivered-to-production': ['green', 'fx.out.production'],
  'delivery-in-progress': ['blue', 'fx.out.delivering'],
  'delivery-stopped': ['red', 'fx.out.deliverystopped']
};

/**
 * A flow's outcome label. A delivered flow is merged; with the outer loop
 * its production state (issue #1580) says whether the change reached
 * production, is still being delivered or stopped after the merge. An
 * unknown state reads as delivered.
 */
export function flowOutcome(flow: Pick<FactoryFlow, 'outcome' | 'state' | 'production'>, t: Translate): { color: OutcomeColor; text: string } {
  if (flow.outcome === 'delivered') {
    const state = flow.production ? PRODUCTION_STATES[flow.production] : undefined;
    return state ? { color: state[0], text: t(state[1]) } : { color: 'green', text: t('fx.out.delivered') };
  }
  if (flow.outcome === 'failed') return { color: 'red', text: t('fx.out.failed') };
  return { color: flow.state === 'blocked' ? 'orange' : 'blue', text: t('fx.out.inprogress') };
}

/** A delivery stop's note: open, the merged change is not in production; resolved, past tense. */
export function deliveryStopNote(incident: Pick<FactoryIncident, 'resolved'>, t: Translate): string {
  return t(incident.resolved ? 'fx.deliverystop.resolved' : 'fx.deliverystop');
}

/** The production tile's note: delivered flows still delivering or stopped after the merge. */
export function productionNote(y: FactoryYield, t: Translate): string {
  return t('fx.production.note', { n: y.delivered || 0, p: y.deliveryInProgress || 0, s: y.deliveryStopped || 0 });
}

export function laneName(lane: string, issue?: number): string {
  return issue ? `#${issue}` : lane;
}

export function laneRoute(lane: string): string | null {
  const match = /^([^#]+)#([1-9][0-9]{0,9})$/.exec(lane || '');
  return match && REPOSITORY.test(match[1]) ? `#/flow/${match[1]}/${match[2]}` : null;
}

// Milliseconds from the previous reached milestone with a time to each
// milestone with a time; null where either end is unknown (ui/progress.js
// gaps — the stepper's "+{d}" column).
export function milestoneGaps(milestones: FactoryMilestone[] | undefined): (number | null)[] {
  let prev: number | null = null;
  return (milestones || []).map((m) => {
    if (!m.at || !['reached', 'failed', 'stopped'].includes(m.state)) return null;
    const at = Date.parse(m.at);
    const gap = prev === null || !isFinite(at) ? null : Math.max(0, at - prev);
    if (m.state === 'reached' && isFinite(at)) prev = at;
    return gap;
  });
}

// The flow has a published pull request once the pr-published milestone was
// reached or the publication station ran (ui/app.js renderFlow).
export function flowPublished(flow: FactoryFlow): boolean {
  return (flow.milestones || []).some((m) => m.name === 'pr-published' && m.state === 'reached')
    || (flow.path || []).includes('publication');
}

// Forge links, built only from the validated repository and the issue number
// (ui/progress.js issueURL/pullsURL). The flow events carry no pull request
// number: the PR link is a search for the issue's ai-sdlc/issue-<n>- branches.
export function issueURL(repository: string, issue: number): string | null {
  return REPOSITORY.test(repository || '') && Number.isInteger(issue) && issue > 0
    ? `https://github.com/${repository}/issues/${issue}`
    : null;
}

export function pullsURL(repository: string, issue: number): string | null {
  return issueURL(repository, issue)
    ? `https://github.com/${repository}/pulls?q=${encodeURIComponent(`is:pr head:ai-sdlc/issue-${issue}-`)}`
    : null;
}

export function productionURL(raw: string | undefined): string | null {
  return typeof raw === 'string' && raw.length <= 512 && PRODUCTION.test(raw) ? raw : null;
}

// windowText is the full, human description of the event window — the masthead
// chip shows only the compact range and keeps this as its tooltip.
export function windowText(w: FactoryWindow, t: Translate): string {
  let text = w.from ? t('fx.window', { from: stamp(w.from), to: stamp(w.to || w.now), n: w.events }) : t('fx.window.empty');
  if (w.span) text += t('fx.window.span', { span: w.span });
  text += t('fx.window.read', { t: stamp(w.now) });
  if (w.truncated) text += t('fx.window.truncated');
  return text;
}

// Engine efficiency panel (engine.efficiency, issue #1672), as the legacy
// factory.js shows it: read only in the version this build knows.
export const ENGINE_EFFICIENCY = 'ai-sdlc.flow-factory.engine-efficiency/v1';
export const ENGINE_GROUPS = ['mixed', 'unknown', 'none', 'other'];

export function engineEfficiency(doc: FactoryDocument): FactoryEngineEfficiency | null {
  const e = doc.engine?.efficiency;
  return e && e.version === ENGINE_EFFICIENCY && e.metrics ? e : null;
}

export function engineRevisionLabel(revision: string, t: Translate): string {
  return ENGINE_GROUPS.includes(revision) ? t(`fx.eng.rev.${revision}`) : String(revision || '');
}

/** The panel's note: the attempts with a self-report and, of those, the attempts without telemetry (issue #1702), or why there is nothing. */
export function engineNote(e: FactoryEngineEfficiency | null, t: Translate): string {
  if (!e) return t('fx.eng.unknown');
  const m: Partial<FactoryEngineMetrics> = e.metrics || {};
  if (!m.attempts) return t('fx.eng.none');
  return t('fx.eng.note', { n: m.attempts, f: m.flows ?? 0 }) + (m.withoutTelemetry ? t('fx.eng.notelemetry', { n: m.withoutTelemetry }) : '');
}

export function engineUsage(rate: Partial<FactoryEngineRate> | undefined): string {
  const v = rate?.value;
  return v === null || v === undefined || !isFinite(v) ? '–' : String(Math.round(v));
}

export function engineTiles(m: Partial<FactoryEngineMetrics> | undefined | null, t: Translate): MetricTile[] {
  const tool: Partial<FactoryEngineRate> = m?.toolCallEfficiency || {};
  const budget: Partial<FactoryEngineMetrics['budgetExhaustionRate']> = m?.budgetExhaustionRate || {};
  const noChange: Partial<FactoryEngineRate> = m?.noChangeRate || {};
  const usage: Partial<FactoryEngineRate> = m?.usagePerDeliveredChange || {};
  const wait: Partial<FactoryEngineMetrics['modelWaitShare']> = m?.modelWaitShare || {};
  const skipped = (n: number | undefined) => (n ? t('fx.eng.unavailable', { n }) : '');
  return [
    { label: t('fx.eng.tools'), value: pct(tool.value), note: t('fx.eng.tools.note', { n: tool.numerator || 0, m: tool.denominator || 0 }) + skipped(tool.unavailable), help: t('fx.eng.tools.help') },
    {
      label: t('fx.eng.budget'),
      value: pct(budget.value),
      note: t('fx.eng.budget.note', { s: budget.byKind?.steps?.numerator || 0, c: budget.byKind?.seconds?.numerator || 0, m: budget.denominator || 0 }) + skipped(budget.unavailable),
      help: t('fx.eng.budget.help')
    },
    { label: t('fx.eng.nochange'), value: pct(noChange.value), note: t('fx.eng.nochange.note', { n: noChange.numerator || 0, m: noChange.denominator || 0 }) + skipped(noChange.unavailable), help: t('fx.eng.nochange.help') },
    {
      label: t('fx.eng.usage'),
      value: engineUsage(usage),
      note: t('fx.eng.usage.note', { n: usage.denominator || 0 }) + (usage.unavailable ? t('fx.eng.usage.lower', { n: usage.unavailable }) : ''),
      help: t('fx.eng.usage.help')
    },
    { label: t('fx.eng.wait'), value: pct(wait.median), note: t('fx.eng.wait.note', { n: wait.samples || 0 }) + skipped(wait.unavailable), help: t('fx.eng.wait.help') }
  ];
}
