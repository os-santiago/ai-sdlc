import {
  Button,
  DescriptionList,
  DescriptionListDescription,
  DescriptionListGroup,
  DescriptionListTerm,
  Panel,
  PanelHeader,
  PanelMain,
  PanelMainBody
} from '@patternfly/react-core';
import { Fragment, useRef, useState, type JSX, type ReactNode } from 'react';
import { useFactoryFlow } from '../../api/useFactoryFlow';
import { dur, pad, stamp } from '../../format';
import type { Translate } from '../../i18n';
import type { FlowEvent, WorkDocument, WorkSplit } from '../../types';
import {
  describeMilestone,
  laneRoute,
  progressBadge,
  progressSummary,
  stateOf
} from '../../utils/factory';
import {
  INSTANT_STAGES,
  stageColors,
  STAGE_INITIAL,
  workMatches,
  workOf,
  type Lane,
  type LaneSpan,
  type TimedFlowEvent,
  type WorkClass
} from '../../utils/timeline';
import { workSentence } from './WorkStrip';

const WORK_GLYPH: Record<string, string> = { generative: '✦', automated: '⚙' };
const WORK_CLASSES = ['generative', 'automated'] as const;
// Issue links are built only from the validated repository pattern and the
// integer issue number, never from other event data (legacy issueLink).
const REPOSITORY = /^[a-z0-9][a-z0-9._-]{0,99}\/[a-z0-9][a-z0-9._-]{0,99}$/;

const stageName = (t: Translate, stage: string) => t(`stage.${stage}`);
const stageVerb = (t: Translate, stage: string) => {
  const verb = t(`verb.${stage}`);
  return verb === `verb.${stage}` ? stageName(t, stage) : verb;
};
const kindLabel = (t: Translate, kind: string) => t(`kind.${kind}`);

function clockMs(ms: number, seconds: boolean): string {
  const d = new Date(ms);
  const base = `${pad(d.getHours())}:${pad(d.getMinutes())}`;
  return seconds ? `${base}:${pad(d.getSeconds())}` : base;
}

const utc = (ms: number) => new Date(ms).toISOString().replace('T', ' ').replace(/\.\d+Z$/, ' UTC');

/** Port of the legacy fmtAttribute: keys ending in Ms are durations, keys
 * ending in Bytes are sizes, anything else prints verbatim. */
export function formatAttribute(key: string, value: string): string {
  if (/Ms$/.test(key) && /^\d+$/.test(value)) return `${key.slice(0, -2)} ${dur(Number(value))}`;
  if (/Bytes$/.test(key) && /^\d+$/.test(value)) {
    const n = Number(value);
    return `${key.slice(0, -5)} ${n >= 1024 ? `${(n / 1024).toFixed(1)} KiB` : `${value} B`}`;
  }
  return `${key} ${value}`;
}

// The class glyph of a list row, with its name for assistive technology
// (legacy workGlyph): the class is never told by colour alone.
function WorkGlyph({ event, t }: { event: FlowEvent; t: Translate }): JSX.Element {
  const work = workOf(event);
  return (
    <span className={`tlc-work-glyph-${work}`} title={t(`work.${work}`)} role="img" aria-label={t(`work.${work}`)}>
      {WORK_GLYPH[work]}
    </span>
  );
}

function IssueLink({ lane, t }: { lane: Lane; t: Translate }): JSX.Element {
  const text = lane.issue ? t('panel.title', { n: lane.issue }) : t('panel.workitem');
  if (!REPOSITORY.test(lane.repository || '') || !Number.isInteger(lane.issue) || lane.issue <= 0) {
    return <span>{text}</span>;
  }
  return (
    <a href={`https://github.com/${lane.repository}/issues/${lane.issue}`} target="_blank" rel="noopener noreferrer" title={t('issue.link', { n: lane.issue })}>
      {text}
    </a>
  );
}

// One short line under the issue number: where the work is or why it ended
// (legacy laneSummary). The duration carries the console's time semantics:
// amber while the lane sits in queue (waste), green while a stage is
// processing (value).
function LaneSummary({ lane, nowMs, t }: { lane: Lane; nowMs: number; t: Translate }): JSX.Element {
  if (lane.classification === 'delivered') return <>{t('sum.merged', { d: dur(lane.deliveryMs) })}</>;
  if (lane.final) return <>{stageName(t, lane.final.stage) + ` · ${lane.final.diagnostic || t(`outcome.${lane.final.outcome}`)}`}</>;
  const s = lane.currentSpan;
  if (s && s.outcome === 'waiting') {
    return <>{t('queued.for', { stage: stageName(t, s.stage) }) + ' · '}<span className="tlc-dur-wait">{dur(nowMs - s.queuedMs)}</span></>;
  }
  if (s) {
    return <>{stageVerb(t, s.stage) + ' · '}<span className="tlc-dur-run">{dur(nowMs - (s.startMs || s.queuedMs))}</span></>;
  }
  return <>{t('sum.planned')}</>;
}

interface BreakdownPart {
  stage: string;
  wait: boolean;
  ms: number;
  open: boolean;
}

/** The latest attempt as one bar: each stage's queue wait (hatched) and run
 * (solid), in order, proportional to time (legacy renderBreakdown). */
function StageBreakdown({ lane, t, theme }: { lane: Lane; t: Translate; theme: 'light' | 'dark' }): JSX.Element | null {
  const colors = stageColors(theme);
  const attempt = lane.attempts || 0;
  const spans = lane.spans
    .filter((s: LaneSpan) => !INSTANT_STAGES.has(s.stage) && s.stage !== 'admission' && (s.attempt || 0) === attempt && s.startMs !== null)
    .sort((a, b) => a.queuedMs - b.queuedMs);
  if (!spans.length) return null;
  const parts: BreakdownPart[] = [];
  let prevEnd: number | null = null;
  for (const s of spans) {
    const queued = prevEnd !== null && prevEnd < s.queuedMs ? prevEnd : s.queuedMs;
    const wait = Math.max(0, (s.startMs || 0) - queued);
    const run = Math.max(0, s.drawEndMs - (s.startMs || 0));
    if (wait > 0) parts.push({ stage: s.stage, wait: true, ms: wait, open: false });
    parts.push({ stage: s.stage, wait: false, ms: run, open: s.open });
    prevEnd = Math.max(prevEnd || 0, s.drawEndMs);
  }
  const total = parts.reduce((n, p) => n + p.ms, 0);
  if (total <= 0) return null;
  const label = (p: BreakdownPart) =>
    `${p.wait ? t('bd.waitfor', { stage: stageName(t, p.stage) }) : stageName(t, p.stage)} ${dur(p.ms)}`;
  const top = parts.reduce((a, b) => (b.ms > a.ms ? b : a), parts[0]);
  return (
    <div className="tlc-bd">
      <div className="tlc-bd-head">
        <span className="tlc-bd-title">{t('bd.title')}</span>
        <span className="tlc-bd-sub">
          {(attempt ? `${t('bd.attempt', { n: attempt })} · ` : '') + dur(total)}
        </span>
      </div>
      <div className="tlc-bd-bar" role="img" aria-label={t('bd.aria', { list: parts.map(label).join(', ') })}>
        {parts.map((p, i) => (
          <span
            key={i}
            className={`tlc-bd-seg${p.wait ? ' tlc-bd-wait' : ''}${p.open ? ' tlc-bd-open' : ''}`}
            style={{ flexGrow: p.ms, '--tlc-seg': colors[p.stage] } as React.CSSProperties}
            title={label(p)}
          >
            {!p.wait && p.ms / total > 0.08 ? STAGE_INITIAL[p.stage] : ''}
          </span>
        ))}
      </div>
      <div className={`tlc-bd-note ${top.wait ? 'tlc-dur-wait' : 'tlc-dur-run'}`}>
        {t('bd.bottleneck', {
          what: top.wait ? t('bd.waitfor', { stage: stageName(t, top.stage) }) : stageName(t, top.stage),
          d: dur(top.ms),
          p: Math.round((top.ms / total) * 100),
          total: dur(total)
        })}
      </div>
    </div>
  );
}

/** The lane's milestone progress as a compact segmented bar (legacy
 * PROGRESS.bar): one segment per configured milestone coloured by state, the
 * flow's one-line reading as the bar's accessible label and each milestone's
 * own description as its tooltip. Nothing renders while the lane read is in
 * flight or when the console retains no flow of this lane. */
function LaneProgress({ laneKey, t }: { laneKey: string; t: Translate }): JSX.Element | null {
  const { doc } = useFactoryFlow(laneKey);
  const flow = doc?.flow;
  if (!flow?.progress) return null;
  const summary = progressSummary(flow, t);
  const badge = progressBadge(flow, t);
  const milestones = (flow.milestones || []).filter((m) => stateOf(m) !== 'not-configured');
  return (
    <span className="tlc-panelpg">
      <span
        className="tlc-pg-bar"
        role="img"
        aria-label={t('pg.aria', { s: summary })}
        title={summary + (badge ? ` · ${badge}` : '')}
      >
        {milestones.map((m, i) => (
          <span
            key={`${m.module || ''}:${m.name}:${i}`}
            className={`tlc-pg-seg tlc-pg-${stateOf(m)}`}
            title={describeMilestone(m, t, stamp)}
          />
        ))}
      </span>
      <span>{summary}</span>
    </span>
  );
}

/** The lane's generative vs automated split (legacy splitBar + workSentence):
 * a small two-part bar proportional to working time, the same glyph legend as
 * the work strip and the one-line sentence. */
function LaneWorkSplit({ split, t }: { split: WorkSplit; t: Translate }): JSX.Element {
  const total = split.generativeMs + split.automatedMs;
  const share = total > 0 ? Math.round((split.generativeMs / total) * 100) : 0;
  const sentence = workSentence(split, t);
  return (
    <span className="tlc-panelwork">
      <span
        className="tlc-work-bar tlc-panelwork-bar"
        role="img"
        aria-label={t('work.aria', { g: share, a: total > 0 ? 100 - share : 0, sentence })}
      >
        {WORK_CLASSES.map((workClass) => {
          const ms = workClass === 'generative' ? split.generativeMs : split.automatedMs;
          if (ms <= 0) return null;
          return (
            <span
              key={workClass}
              className={`tlc-work-seg tlc-work-${workClass}`}
              style={{ flexGrow: ms }}
              title={`${t(`work.${workClass}`)} · ${dur(ms)}`}
            />
          );
        })}
      </span>
      <span className="tlc-panelwork-key">
        {WORK_CLASSES.map((workClass) => (
          <span key={workClass}>
            <span className={`tlc-work-glyph-${workClass}`} aria-hidden="true">{WORK_GLYPH[workClass]}</span>
            {' '}{t(`work.key.${workClass}`)}
          </span>
        ))}
      </span>
      <span className="tlc-ev-detail">{sentence}</span>
    </span>
  );
}

// Duration text takes the time-semantic color: a queue wait is waste (amber),
// processing is value (green). Only the duration span is colored — the row's
// outcome styling stays as is.
function EventRow({ event, t }: { event: TimedFlowEvent; t: Translate }): JSX.Element {
  const details: ReactNode[] = [];
  if (event.durationMs) {
    const waiting = event.kind === 'waiting';
    details.push(<span key="dur" className={waiting ? 'tlc-dur-wait' : 'tlc-dur-run'}>{t('panel.duration', { d: dur(event.durationMs) })}</span>);
  }
  if (event.latencyMs) details.push(<span key="lat" className="tlc-dur-run">{t('panel.lat', { d: dur(event.latencyMs) })}</span>);
  for (const k in event.attributes || {}) details.push(formatAttribute(k, event.attributes![k]));
  details.push(event.component);
  return (
    <>
      <span className="tlc-ev-time" title={utc(event.t)}>{clockMs(event.t, true)}</span>
      <span className="tlc-ev-dot" data-kind={event.kind} aria-hidden="true" />
      <span>
        <WorkGlyph event={event} t={t} />{' '}
        {stageName(t, event.stage) + (event.step ? ` · ${event.step}` : '') + ` — ${kindLabel(t, event.kind)}` + (event.diagnostic ? ` (${event.diagnostic})` : '')}
        {' '}<span className="tlc-ev-detail">{details.map((d, i) => <Fragment key={i}>{i ? ' · ' : ''}{d}</Fragment>)}</span>
      </span>
    </>
  );
}

function median(values: number[]): number | null {
  if (!values.length) return null;
  const v = values.slice().sort((a, b) => a - b);
  const m = v.length >> 1;
  return v.length % 2 ? v[m] : (v[m - 1] + v[m]) / 2;
}

// One row of the event list: an attempt-group header, a single event or a
// collapsed run of consecutive model calls (kept as the calls' events).
interface EventRowData {
  key: string;
  header?: string;
  event?: TimedFlowEvent;
  calls?: TimedFlowEvent[];
}

/** The ordered event list of a lane (legacy renderPanel): grouped by attempt,
 * consecutive successful model calls of one stage collapse into one row. The
 * console's work filter constrains the rows; event rows are focusable for
 * keyboard reading (roving tabindex, arrows/Home/End move between rows). */
function EventList({ lane, workFilter, t }: { lane: Lane; workFilter: WorkClass | 'all'; t: Translate }): JSX.Element {
  const [focusedKey, setFocusedKey] = useState<string | null>(null);
  const listRef = useRef<HTMLOListElement>(null);
  const events = lane.events.filter((e) => workMatches(workFilter, e));
  const rows: EventRowData[] = [];
  let group = '';
  if (!events.length && lane.events.length) {
    rows.push({ key: 'nowork', header: t('panel.nowork', { work: t(`work.${workFilter}`) }) });
  }
  for (let i = 0; i < events.length; i++) {
    const e = events[i];
    const g = e.attempt ? t('panel.attempt', { n: e.attempt }) : t('panel.pre');
    if (g !== group) {
      group = g;
      rows.push({ key: `group-${g}`, header: g });
    }
    // Consecutive successful model calls of one stage collapse into one row.
    let j = i;
    const isCall = (o: TimedFlowEvent | undefined) =>
      !!o && o.kind === 'progressed' && o.step === 'model-call' && o.stage === e.stage && o.attempt === e.attempt;
    while (isCall(e) && isCall(events[j + 1])) j++;
    if (j > i) {
      rows.push({ key: e.id, event: e, calls: events.slice(i, j + 1) });
      i = j;
    } else {
      rows.push({ key: e.id, event: e });
    }
  }

  // Roving tabindex: one event row is in the tab order; a focused key that
  // left the list (lane switch, filter change) falls back to the first row.
  const keys = rows.filter((r) => r.event).map((r) => r.key);
  const effective = focusedKey && keys.includes(focusedKey) ? focusedKey : keys[0];

  // Arrows, Home and End move between event rows, skipping the attempt-group
  // headers (legacy #panel-events keydown).
  const onKeyDown = (ev: React.KeyboardEvent<HTMLOListElement>) => {
    const target = ev.target as HTMLElement;
    const li = target.closest ? target.closest('li[data-ev]') : null;
    if (!li) return;
    const items = Array.from(listRef.current?.querySelectorAll('li[data-ev]') ?? []);
    const at = items.indexOf(li);
    const moves: Record<string, number> = { ArrowDown: at + 1, ArrowUp: at - 1, Home: 0, End: items.length - 1 };
    const to = moves[ev.key];
    if (to === undefined) return;
    ev.preventDefault();
    (items[Math.max(0, Math.min(items.length - 1, to))] as HTMLElement | undefined)?.focus();
  };

  return (
    <ol className="tlc-events" ref={listRef} onKeyDown={onKeyDown}>
      {rows.map((row) => {
        if (row.header !== undefined) {
          return <li key={row.key} className="tlc-group">{row.header}</li>;
        }
        const e = row.event!;
        const focus = {
          'data-ev': row.key,
          tabIndex: row.key === effective ? 0 : -1,
          onFocus: () => setFocusedKey(row.key)
        };
        if (row.calls) {
          const calls = row.calls;
          const lat = calls.map((c) => c.latencyMs).filter((v): v is number => !!v);
          const details: ReactNode[] = [t('panel.until', { t: clockMs(calls[calls.length - 1].t, true) })];
          // Model-call latency is processing time: the value color.
          if (lat.length) {
            details.push(<span key="lat" className="tlc-dur-run">{t('panel.latency', { p50: dur(median(lat)), max: dur(Math.max(...lat)) })}</span>);
          }
          details.push(e.component);
          return (
            <li key={row.key} {...focus}>
              <span className="tlc-ev-time" title={utc(e.t)}>{clockMs(e.t, true)}</span>
              <span className="tlc-ev-dot" data-kind={e.kind} aria-hidden="true" />
              <span>
                <WorkGlyph event={e} t={t} />{' '}
                {t('panel.calls', { stage: stageName(t, e.stage), n: calls.length, kind: kindLabel(t, 'progressed') })}
                {' '}<span className="tlc-ev-detail">{details.map((d, i) => <Fragment key={i}>{i ? ' · ' : ''}{d}</Fragment>)}</span>
              </span>
            </li>
          );
        }
        return (
          <li key={row.key} {...focus}>
            <EventRow event={e} t={t} />
          </li>
        );
      })}
    </ol>
  );
}

function MetaItem({ term, children }: { term: string; children: ReactNode }): JSX.Element {
  return (
    <DescriptionListGroup>
      <DescriptionListTerm>{term}</DescriptionListTerm>
      <DescriptionListDescription>{children}</DescriptionListDescription>
    </DescriptionListGroup>
  );
}

/** The drill-down for one lane: issue link, the "open flow" link to the
 * per-flow view, meta facts (incl. the lane's milestone progress and its
 * generative/automated split), the per-stage time breakdown of the latest
 * attempt and the ordered event list. */
export function LaneDetailPanel(props: {
  lane: Lane;
  nowMs: number;
  work?: WorkDocument | null;
  workFilter?: WorkClass | 'all';
  onClose: () => void;
  t: Translate;
  theme: 'light' | 'dark';
}): JSX.Element {
  const { lane, nowMs, work, workFilter = 'all', onClose, t, theme } = props;
  const route = laneRoute(lane.key);
  const laneWork = work?.lanes?.[lane.key];
  return (
    <Panel variant="bordered" className="tlc-detail">
      <PanelHeader>
        <div className="tlc-detail-head">
          <div className="tlc-detail-title">
            <h2><IssueLink lane={lane} t={t} /></h2>
            {route ? <a className="tlc-flow-open" href={route}>{t('flow.open')}</a> : null}
          </div>
          <Button variant="plain" aria-label={t('panel.close')} onClick={onClose} data-control="detail-close">×</Button>
        </div>
      </PanelHeader>
      <PanelMain>
        <PanelMainBody>
          <DescriptionList isHorizontal isCompact>
            {lane.repository ? <MetaItem term={t('panel.repo')}>{lane.repository}</MetaItem> : null}
            <MetaItem term={t('panel.status')}>{t(`status.${lane.classification}`)}</MetaItem>
            {/* Keyed so a lane switch remounts the read instead of showing the
                previous lane's flow while the next poll lands. */}
            {route ? <LaneProgress key={lane.key} laneKey={lane.key} t={t} /> : null}
            <MetaItem term={t('panel.now')}><LaneSummary lane={lane} nowMs={nowMs} t={t} /></MetaItem>
            <MetaItem term={t('panel.attempts')}>{String(Math.max(lane.attempts, 1))}</MetaItem>
            {lane.deliveryMs !== null ? <MetaItem term={t('panel.ttd')}>{dur(lane.deliveryMs)}</MetaItem> : null}
            <MetaItem term={t('panel.events')}>{String(lane.events.length)}</MetaItem>
            {laneWork ? (
              <MetaItem term={t('panel.work')}>
                <LaneWorkSplit split={laneWork} t={t} />
              </MetaItem>
            ) : null}
          </DescriptionList>
          <StageBreakdown lane={lane} t={t} theme={theme} />
          <EventList lane={lane} workFilter={workFilter} t={t} />
        </PanelMainBody>
      </PanelMain>
    </Panel>
  );
}
