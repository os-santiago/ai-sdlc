import {
  Button,
  Checkbox,
  FormSelect,
  FormSelectOption,
  Panel,
  PanelHeader,
  PanelMain,
  PanelMainBody,
  TextInput
} from '@patternfly/react-core';
import { useEffect, useMemo, useRef, useState, type JSX } from 'react';
import { dur, pad } from '../../format';
import type { Translate } from '../../i18n';
import type { FlowEvent, SnapshotElement } from '../../types';
import {
  stageColors,
  laneKeyOf,
  quietEvent,
  workMatches,
  workOf,
  type TimedFlowEvent,
  type WorkClass
} from '../../utils/timeline';

const PROBLEM_KINDS = new Set(['failed', 'stopped-safely', 'degraded', 'quarantined', 'blocked', 'retried']);
const WORK_GLYPH: Record<string, string> = { generative: '✦', automated: '⚙' };
const MAX_ROWS = 300;
const PROBLEM_COLOR = {
  failed: 'var(--pf-t--global--color--status--danger--default)',
  other: 'var(--pf-t--global--color--status--warning--default)'
};

const stageName = (t: Translate, stage: string) => t(`stage.${stage}`);
const kindLabel = (t: Translate, kind: string) => t(`kind.${kind}`);
const isToolRun = (e: FlowEvent) => e.stage === 'execution' && e.step === 'tool-call' && e.kind === 'progressed';

function clockMs(ms: number): string {
  const d = new Date(ms);
  return `${pad(d.getHours())}:${pad(d.getMinutes())}:${pad(d.getSeconds())}`;
}

const utc = (ms: number) => new Date(ms).toISOString().replace('T', ' ').replace(/\.\d+Z$/, ' UTC');

function median(values: number[]): number | null {
  if (!values.length) return null;
  const v = values.slice().sort((a, b) => a - b);
  const m = v.length >> 1;
  return v.length % 2 ? v[m] : (v[m - 1] + v[m]) / 2;
}

// Port of the legacy feedMatches: the global work filter first (legacy
// required workMatches), then the kind filter ('' | 'problems' | 'lifecycle'),
// then the substring query over issue, repository, component, stage and
// diagnostic.
function feedMatches(e: TimedFlowEvent, q: string, kind: string, t: Translate, work: WorkClass | 'all' = 'all'): boolean {
  if (work !== 'all' && !workMatches(work, e)) return false;
  if (kind === 'problems' && (quietEvent(e) || (!PROBLEM_KINDS.has(e.kind) && e.diagnostic !== 'stale-wait'))) return false;
  if (kind === 'lifecycle' && e.kind === 'progressed') return false;
  if (!q) return true;
  const hay = `#${e.issue || ''} ${e.repository || ''} ${e.component} ${stageName(t, e.stage)} ${e.stage} ${e.kind} ${e.step || ''} ${e.diagnostic || ''}`.toLowerCase();
  return hay.includes(q);
}

export interface FeedGroup {
  calls: TimedFlowEvent[];
  tools: number;
  steps: number;
}

export interface FeedRowData {
  key: string;
  event: TimedFlowEvent;
  group?: FeedGroup;
  problem: boolean;
}

export interface FeedRowOptions {
  q?: string;
  kind?: string;
  /** "every event": flat rows; false folds progress into per-stage groups. */
  every?: boolean;
  /** The console-wide work filter also constrains the feed (legacy behavior). */
  work?: WorkClass | 'all';
}

/** The feed rows of the legacy console (renderFeed / renderFeedGrouped):
 * newest first; with `every` unset, model calls, tool runs and other progress
 * of one stage of one attempt and work class fold into one group at their
 * newest event. Exported for tests. */
export function feedRows(elements: SnapshotElement[], opts: FeedRowOptions, t: Translate): FeedRowData[] {
  const q = (opts.q || '').trim().toLowerCase();
  const kind = opts.kind || '';
  const sorted: TimedFlowEvent[] = [];
  for (const el of elements) {
    if (!el || !el.event || typeof el.event.time !== 'string') continue;
    const e: TimedFlowEvent = { ...el.event, t: Date.parse(el.event.time), postDelivery: false };
    if (feedMatches(e, q, kind, t, opts.work ?? 'all')) sorted.push(e);
  }
  sorted.sort((a, b) => b.t - a.t);
  if (opts.every) {
    return sorted.slice(0, MAX_ROWS).map((e) => ({
      key: laneKeyOf(e),
      event: e,
      problem: !quietEvent(e) && (PROBLEM_KINDS.has(e.kind) || !!e.diagnostic)
    }));
  }
  const rows: FeedRowData[] = [];
  const groups = new Map<string, FeedRowData & { group: FeedGroup }>();
  for (const e of sorted) {
    if (e.kind === 'progressed') {
      // Generative and automated progress of one stage group separately.
      const gkey = `${laneKeyOf(e)}|${e.attempt || 0}|${e.stage}|${workOf(e)}`;
      let g = groups.get(gkey);
      if (!g) {
        g = {
          key: laneKeyOf(e),
          event: e,
          problem: !quietEvent(e) && (PROBLEM_KINDS.has(e.kind) || e.diagnostic === 'stale-wait'),
          group: { calls: [], tools: 0, steps: 0 }
        };
        groups.set(gkey, g);
        rows.push(g);
      }
      if (e.step === 'model-call') g.group.calls.push(e);
      else if (isToolRun(e)) g.group.tools++;
      else g.group.steps++;
    } else {
      rows.push({
        key: laneKeyOf(e),
        event: e,
        problem: !quietEvent(e) && (PROBLEM_KINDS.has(e.kind) || e.diagnostic === 'stale-wait')
      });
    }
    if (rows.length >= MAX_ROWS) break;
  }
  return rows;
}

function WorkGlyph({ event, t }: { event: FlowEvent; t: Translate }): JSX.Element {
  const work = workOf(event);
  return (
    <span className={`tlc-work-glyph-${work}`} title={t(`work.${work}`)} role="img" aria-label={t(`work.${work}`)}>
      {WORK_GLYPH[work]}
    </span>
  );
}

function FeedRow({ row, t, theme, tabIndex, onFocusRow, onOpenLane }: {
  row: FeedRowData;
  t: Translate;
  theme: 'light' | 'dark';
  tabIndex: number;
  onFocusRow?: (key: string) => void;
  onOpenLane?: (key: string) => void;
}): JSX.Element {
  const e = row.event;
  const color = row.problem
    ? (e.kind === 'failed' ? PROBLEM_COLOR.failed : PROBLEM_COLOR.other)
    : stageColors(theme)[e.stage];
  const cls = row.group ? 'tlc-progress' : row.problem ? 'tlc-problem' : 'tlc-transition';
  const who = `${e.issue ? `#${e.issue} ` : ''}${stageName(t, e.stage)}`;
  let what: string;
  let detail: string;
  if (row.group) {
    const lat = row.group.calls.map((c) => c.latencyMs).filter((v): v is number => !!v);
    const parts = [who];
    if (row.group.calls.length) {
      parts.push((row.group.calls.length > 1 ? t('feed.calls', { n: row.group.calls.length }) : t('feed.call')) +
        (lat.length ? ` · p50 ${dur(median(lat))}` : ''));
    }
    if (row.group.tools) parts.push(row.group.tools > 1 ? t('feed.tools', { n: row.group.tools }) : t('feed.tool'));
    if (row.group.steps) parts.push(row.group.steps > 1 ? t('feed.steps', { n: row.group.steps }) : t('feed.step'));
    what = parts.join(' · ');
    detail = [t('feed.last', { t: clockMs(e.t) }), e.component, e.attempt ? t('attempt', { n: e.attempt }) : '']
      .filter(Boolean).join(' · ');
  } else {
    what = who + (e.step ? ` · ${e.step}` : '') + ` — ${kindLabel(t, e.kind)}` + (e.diagnostic ? ` (${e.diagnostic})` : '');
    detail = [
      e.component,
      e.attempt ? t('attempt', { n: e.attempt }) : '',
      e.durationMs ? dur(e.durationMs) : '',
      e.latencyMs ? t('panel.lat', { d: dur(e.latencyMs) }) : ''
    ].filter(Boolean).join(' · ');
  }
  const rowKey = row.group ? `${row.key}|${row.event.stage}|${row.event.attempt || 0}|${workOf(row.event)}` : row.event.id;
  const activate = () => onOpenLane?.(row.key);
  const moveFocus = (ev: React.KeyboardEvent, step: number) => {
    const sibling = step < 0
      ? ev.currentTarget.previousElementSibling
      : ev.currentTarget.nextElementSibling;
    if (sibling instanceof HTMLElement) {
      ev.preventDefault();
      sibling.focus();
    }
  };
  return (
    <li
      className={cls}
      style={{ borderInlineStartColor: color }}
      role="button"
      tabIndex={tabIndex}
      data-feed-key={rowKey}
      onClick={activate}
      onFocus={() => onFocusRow?.(rowKey)}
      onKeyDown={(ev) => {
        if (ev.key === 'Enter' || ev.key === ' ') { ev.preventDefault(); activate(); }
        else if (ev.key === 'ArrowDown') moveFocus(ev, 1);
        else if (ev.key === 'ArrowUp') moveFocus(ev, -1);
      }}
    >
      <span className="tlc-ev-time" title={utc(e.t)}>{clockMs(e.t)}</span>
      <span className="tlc-feed-what"><WorkGlyph event={e} t={t} /> {what}</span>
      <span className="tlc-feed-detail">{detail}</span>
    </li>
  );
}

/** The live event feed: newest first, text filter, kind select and the
 * "every event" checkbox switching between the default grouped rendering and
 * the flat per-event list. Shows a "new events" pill when events arrive while
 * the list is scrolled away from the top. */
export function LiveFeedPanel(props: {
  elements: SnapshotElement[];
  t: Translate;
  theme: 'light' | 'dark';
  workFilter?: WorkClass | 'all';
  onClose: () => void;
  onOpenLane?: (key: string) => void;
}): JSX.Element {
  const { elements, t, theme, workFilter = 'all', onClose, onOpenLane } = props;
  const [q, setQ] = useState('');
  const [kind, setKind] = useState('');
  const [every, setEvery] = useState(false);
  const [focusedKey, setFocusedKey] = useState<string | null>(null);
  const [pending, setPending] = useState(0);
  const listRef = useRef<HTMLOListElement>(null);
  const seenRef = useRef(0);
  const atTopRef = useRef(true);

  // New arrivals while scrolled up surface as a pill instead of a reflow
  // (legacy feed-new); following the top reveals them at once.
  useEffect(() => {
    const arrivals = elements.length - seenRef.current;
    if (arrivals > 0 && seenRef.current > 0 && !atTopRef.current) setPending(arrivals);
    else {
      seenRef.current = elements.length;
      if (pending) setPending(0);
    }
  }, [elements.length, pending]);

  const reveal = () => {
    seenRef.current = elements.length;
    setPending(0);
    listRef.current?.scrollTo({ top: 0 });
  };

  const onScroll = () => {
    const atTop = (listRef.current?.scrollTop ?? 0) <= 24;
    atTopRef.current = atTop;
    if (atTop) {
      seenRef.current = elements.length;
      if (pending) setPending(0);
    }
  };

  const rows = useMemo(() => feedRows(elements, { q, kind, every, work: workFilter }, t), [elements, q, kind, every, workFilter, t]);
  return (
    <Panel variant="bordered" className="tlc-feed">
      <PanelHeader>
        <div className="tlc-detail-head">
          <h2>{t('feed.title')}</h2>
          <Button variant="plain" aria-label={t('feed.close')} onClick={onClose} data-control="feed-close">×</Button>
        </div>
      </PanelHeader>
      <PanelMain>
        <PanelMainBody>
          <div className="tlc-feed-filters">
            <TextInput
              type="search"
              aria-label={t('feed.filter.aria')}
              placeholder={t('feed.filter')}
              autoComplete="off"
              spellCheck={false}
              value={q}
              onChange={(_event, value) => setQ(value)}
              data-control="feed-filter"
            />
            <Checkbox
              id="tlc-feed-every"
              label={t('feed.every')}
              isChecked={every}
              onChange={(_event, checked) => setEvery(checked)}
              data-control="feed-every"
            />
            <FormSelect
              aria-label={t('feed.kinds')}
              value={kind}
              onChange={(_event, value) => setKind(value)}
              data-control="feed-kind"
            >
              <FormSelectOption value="" label={t('feed.allkinds')} />
              <FormSelectOption value="problems" label={t('feed.problems')} />
              <FormSelectOption value="lifecycle" label={t('feed.lifecycle')} />
            </FormSelect>
          </div>
          {pending > 0 && (
            <Button variant="secondary" className="tlc-feed-new" onClick={reveal} data-control="feed-new">
              {t(pending === 1 ? 'feed.new.one' : 'feed.new', { n: pending })}
            </Button>
          )}
          <ol className="tlc-feed-list" ref={listRef} onScroll={onScroll}>
            {rows.map((row, index) => {
              const rowKey = row.group ? `${row.key}|${row.event.stage}|${row.event.attempt || 0}|${workOf(row.event)}` : row.event.id;
              // Roving tabindex: only one feed row is in the tab order; arrows
              // move between rows (legacy feed keys), Enter/Space activates.
              const tabbable = focusedKey === null ? index === 0 : focusedKey === rowKey;
              return (
                <FeedRow
                  key={rowKey}
                  row={row}
                  t={t}
                  theme={theme}
                  tabIndex={tabbable ? 0 : -1}
                  onFocusRow={setFocusedKey}
                  onOpenLane={onOpenLane}
                />
              );
            })}
          </ol>
        </PanelMainBody>
      </PanelMain>
    </Panel>
  );
}
