import { useCallback, useEffect, useMemo, useState } from 'react';
import {
  Button,
  EmptyState,
  EmptyStateBody,
  PageSection,
  Spinner
} from '@patternfly/react-core';
import { CubesIcon } from '@patternfly/react-icons';
import { useEventStream } from '../api/useEventStream';
import { fetchWork } from '../api/client';
import { usePolledResource } from '../api/usePolledResource';
import { FilterBar, RangeFollowControls, type TimelineFilter } from '../components/timeline/FilterBar';
import { FunnelNav } from '../components/timeline/FunnelNav';
import { ProblemsPanel } from '../components/timeline/ProblemsPanel';
import { LaneDetailPanel } from '../components/timeline/LaneDetailPanel';
import { LiveFeedPanel } from '../components/timeline/LiveFeedPanel';
import { WorkStrip } from '../components/timeline/WorkStrip';
import { LegendSection } from '../components/timeline/LegendSection';
import { TimelineChart } from '../components/timeline/TimelineChart';
import type { Translate } from '../i18n';
import {
  buildLanes,
  extentOf,
  filterLanes,
  funnelOf,
  rangeWindow,
  sortLanes,
  type Lane,
  type RangePreset
} from '../utils/timeline';

function parseRange(raw: string | null): RangePreset {
  if (raw === 'fit') return 'fit';
  const n = Number(raw);
  return n === 1 || n === 6 || n === 24 ? n : 24;
}

function initialFilter(): TimelineFilter {
  const params = new URLSearchParams(window.location.search);
  const status = params.get('status');
  const sort = params.get('sort');
  const work = params.get('work');
  return {
    status: status === 'inflight' || status === 'delivered' || status === 'failed' || status === 'blocked' ? status : 'all',
    work: work === 'generative' || work === 'automated' ? work : 'all',
    component: params.get('component') ?? '',
    issueText: params.get('issue') ?? '',
    sort: sort === 'problems' ? 'problems' : 'recent',
    range: parseRange(params.get('range')),
    follow: params.get('follow') !== '0',
    current: params.get('now') ?? ''
  };
}

function shareURL(filter: TimelineFilter, openKey: string | null): string {
  const params = new URLSearchParams(window.location.search);
  params.set('view', 'timeline');
  if (filter.range !== 24) params.set('range', String(filter.range)); else params.delete('range');
  if (filter.status !== 'all') params.set('status', filter.status); else params.delete('status');
  if (filter.work !== 'all') params.set('work', filter.work); else params.delete('work');
  if (filter.component) params.set('component', filter.component); else params.delete('component');
  if (filter.issueText) params.set('issue', filter.issueText); else params.delete('issue');
  if (filter.sort !== 'recent') params.set('sort', filter.sort); else params.delete('sort');
  if (!filter.follow) params.set('follow', '0'); else params.delete('follow');
  if (filter.current) params.set('now', filter.current); else params.delete('now');
  if (openKey) params.set('open', openKey); else params.delete('open');
  return `${window.location.pathname}?${params.toString()}#timeline`;
}

export function TimelinePage({ t, theme }: { t: Translate; theme: 'light' | 'dark' }) {
  const { elements, status, ready } = useEventStream();
  const { data: work } = usePolledResource(fetchWork);
  const [filter, setFilter] = useState<TimelineFilter>(initialFilter);
  const [openKey, setOpenKey] = useState<string | null>(() => new URLSearchParams(window.location.search).get('open'));
  const [feedOpen, setFeedOpen] = useState(false);
  const [focusIndex, setFocusIndex] = useState(-1);
  const [nowMs, setNowMs] = useState(() => Date.now());

  // nowMs always ticks so open bars, "ago" texts and the now-line keep
  // advancing; follow only controls whether the window edge tracks now.
  // When follow is off the window stays anchored where it was frozen.
  const [anchorMs, setAnchorMs] = useState<number | null>(() =>
    new URLSearchParams(window.location.search).get('follow') === '0' ? Date.now() : null
  );
  useEffect(() => {
    const timer = window.setInterval(() => setNowMs(Date.now()), 1000);
    return () => window.clearInterval(timer);
  }, []);

  useEffect(() => {
    window.history.replaceState(null, '', shareURL(filter, openKey));
  }, [filter, openKey]);

  const lanes = useMemo(() => buildLanes(elements, nowMs), [elements, nowMs]);
  const visible = useMemo(() => sortLanes(filterLanes(lanes, {
    status: filter.status,
    work: filter.work,
    component: filter.component,
    issueText: filter.issueText,
    current: filter.current
  }), filter.sort), [lanes, filter]);
  const extent = useMemo(() => extentOf(lanes, nowMs), [lanes, nowMs]);
  const win = useMemo(() => rangeWindow(anchorMs ?? nowMs, filter.range, extent), [nowMs, anchorMs, filter.range, extent]);
  const bands = useMemo(() => funnelOf(lanes), [lanes]);
  const problemLanes = useMemo(
    () => lanes.filter((lane) => lane.classification === 'blocked' || lane.classification === 'failed' || lane.markers.length > 0)
      .sort((a, b) => a.problemScore - b.problemScore || b.lastActivityMs - a.lastActivityMs),
    [lanes]
  );
  const openLane: Lane | null = useMemo(
    () => (openKey ? lanes.find((lane) => lane.key === openKey) ?? null : null),
    [lanes, openKey]
  );

  // Escape closes the detail panel first, then the feed (legacy keydown).
  useEffect(() => {
    const onKey = (ev: KeyboardEvent) => {
      if (ev.key !== 'Escape') return;
      if (openKey) setOpenKey(null);
      else if (feedOpen) setFeedOpen(false);
    };
    window.addEventListener('keydown', onKey);
    return () => window.removeEventListener('keydown', onKey);
  }, [openKey, feedOpen]);

  // prefers-reduced-motion drives the chart's reduced mode; there is no
  // manual toggle in this port yet.
  const [reducedMotion, setReducedMotion] = useState(
    () => window.matchMedia('(prefers-reduced-motion: reduce)').matches
  );
  useEffect(() => {
    const query = window.matchMedia('(prefers-reduced-motion: reduce)');
    const onChange = () => setReducedMotion(query.matches);
    query.addEventListener('change', onChange);
    return () => query.removeEventListener('change', onChange);
  }, []);

  // Opening a lane from the feed replaces it: the detail panel renders where
  // the feed was, so keeping both would push the detail below the viewport.
  const openLaneFromFeed = useCallback((key: string) => {
    setFeedOpen(false);
    setOpenKey(key);
  }, []);

  const selectLane = useCallback((key: string) => setOpenKey((current) => (current === key ? null : key)), []);

  const changeFilter = useCallback((next: TimelineFilter) => {
    // Follow on resumes window tracking; turning it off — or changing the
    // range while frozen — re-anchors the window at the current time.
    if (next.follow) setAnchorMs(null);
    else if (!filter.follow || filter.range !== next.range || anchorMs === null) setAnchorMs(Date.now());
    setFilter(next);
  }, [filter.follow, filter.range, anchorMs]);

  if (!ready && elements.length === 0) {
    return (
      <PageSection>
        <Spinner aria-label={t('timeline.loading')} /> {status?.problem ?? ''}
      </PageSection>
    );
  }

  return (
    <PageSection>
      {work ? <WorkStrip work={work} t={t} /> : null}
      <FilterBar value={filter} onChange={changeFilter} t={t} />
      <div className="tlc-worknow-row">
        <FunnelNav
          bands={bands}
          t={t}
          theme={theme}
          activeKey={filter.current || undefined}
          onBandClick={(band) => changeFilter({ ...filter, current: filter.current === band.key ? '' : band.key })}
        />
        <RangeFollowControls value={filter} onChange={changeFilter} t={t} />
      </div>
      {problemLanes.length > 0 ? (
        <ProblemsPanel lanes={problemLanes} onOpenLane={selectLane} t={t} />
      ) : null}
      {visible.length === 0 ? (
        <EmptyState titleText={t('empty.filters')} headingLevel="h2" icon={CubesIcon} variant="lg">
          <EmptyStateBody>{t('empty.window')}</EmptyStateBody>
        </EmptyState>
      ) : (
        <TimelineChart
          lanes={visible}
          window={{ t0Ms: win.minMs, t1Ms: win.maxMs }}
          nowMs={nowMs}
          theme={theme}
          t={t}
          workFilter={filter.work}
          selectedLaneKey={openKey}
          reducedMotion={reducedMotion}
          focusedLaneIndex={focusIndex}
          onSelectLane={selectLane}
          onFocusLane={setFocusIndex}
        />
      )}
      <LegendSection t={t} theme={theme} />
      <Button variant="secondary" onClick={() => setFeedOpen((open) => !open)} aria-expanded={feedOpen}>
        {t('feed.toggle')}
      </Button>
      {feedOpen ? (
        <LiveFeedPanel elements={elements} t={t} theme={theme} workFilter={filter.work} onClose={() => setFeedOpen(false)} onOpenLane={openLaneFromFeed} />
      ) : null}
      {openLane ? (
        <LaneDetailPanel lane={openLane} nowMs={nowMs} work={work} workFilter={filter.work} onClose={() => setOpenKey(null)} t={t} theme={theme} />
      ) : null}
    </PageSection>
  );
}
