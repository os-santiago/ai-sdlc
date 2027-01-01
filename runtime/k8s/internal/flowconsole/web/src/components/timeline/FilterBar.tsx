import './chrome.css';
import {
  Button,
  FormSelect,
  FormSelectOption,
  TextInput,
  ToggleGroup,
  ToggleGroupItem
} from '@patternfly/react-core';
import type { JSX } from 'react';
import type { Translate } from '../../i18n';

/** The whole filter/sort/range state of the timeline chrome: a controlled
 * snapshot the container page owns and edits through onChange. */
export interface TimelineFilter {
  status: 'all' | 'inflight' | 'delivered' | 'failed' | 'blocked';
  work: 'all' | 'generative' | 'automated';
  component: string;
  issueText: string;
  sort: 'recent' | 'problems';
  range: 1 | 6 | 24 | 'fit';
  follow: boolean;
  /** Funnel band key filtering lanes by their current station; '' = all. */
  current: string;
}

const STATUS_OPTIONS: TimelineFilter['status'][] = ['all', 'inflight', 'delivered', 'failed', 'blocked'];
const WORK_OPTIONS: TimelineFilter['work'][] = ['all', 'automated', 'generative'];
const RANGE_OPTIONS: TimelineFilter['range'][] = [1, 6, 24, 'fit'];
// The components the legacy component select offered, in its order.
const COMPONENTS = ['intake', 'admission-controller', 'orchestrator', 'worker', 'verifier', 'release-manager'];
const WORK_GLYPH: Record<string, string> = { generative: '✦', automated: '⚙' };

/** The filter strip of the legacy console (index.html .filters): status and
 * work segment groups, component and sort selects, the issue search, the
 * range presets and the follow-now toggle. */
export function FilterBar(props: {
  value: TimelineFilter;
  onChange: (next: TimelineFilter) => void;
  t: Translate;
}): JSX.Element {
  const { value, onChange, t } = props;
  const update = (patch: Partial<TimelineFilter>) => onChange({ ...value, ...patch });
  return (
    <div className="tlc-filterbar" role="group" aria-label={t('filters')}>
      <div className="tlc-filterbar-cluster">
      <ToggleGroup aria-label={t('status.filter')} isCompact>
        {STATUS_OPTIONS.map((status) => (
          <ToggleGroupItem
            key={status}
            text={t(`f.${status}`)}
            isSelected={value.status === status}
            onChange={() => update({ status })}
            data-control="status"
            data-option={status}
          />
        ))}
      </ToggleGroup>
      <ToggleGroup aria-label={t('work.filter')} isCompact>
        {WORK_OPTIONS.map((work) => (
          <ToggleGroupItem
            key={work}
            text={WORK_GLYPH[work]
              ? (
                <>
                  <span className={`tlc-work-glyph-${work}`} aria-hidden="true">{WORK_GLYPH[work]}</span>
                  {' '}
                  {t(`w.${work}`)}
                </>
              )
              : t('w.all')}
            isSelected={value.work === work}
            onChange={() => update({ work })}
            data-control="work"
            data-option={work}
          />
        ))}
      </ToggleGroup>
      <label className="tlc-field">
        <span>{t('component')}</span>
        <FormSelect
          aria-label={t('component')}
          value={value.component}
          onChange={(_event, component) => update({ component })}
          data-control="component"
        >
          <FormSelectOption value="" label={t('component.all')} />
          {COMPONENTS.map((component) => (
            <FormSelectOption key={component} value={component} label={component} />
          ))}
        </FormSelect>
      </label>
      <label className="tlc-field">
        <span>{t('issue')}</span>
        <TextInput
          type="search"
          aria-label={t('issue')}
          placeholder={t('issue.placeholder')}
          autoComplete="off"
          spellCheck={false}
          value={value.issueText}
          onChange={(_event, issueText) => update({ issueText })}
          data-control="issueText"
        />
      </label>
      <label className="tlc-field">
        <span>{t('sort')}</span>
        <FormSelect
          aria-label={t('sort')}
          value={value.sort}
          onChange={(_event, sort) => update({ sort: sort === 'problems' ? 'problems' : 'recent' })}
          data-control="sort"
        >
          <FormSelectOption value="recent" label={t('sort.recent')} />
          <FormSelectOption value="problems" label={t('sort.problems')} />
        </FormSelect>
      </label>
      </div>
    </div>
  );
}

/** The view controls of the timeline: range presets and the follow-now
 * toggle. Rendered apart from the filtering cluster — the page places them
 * at the right end of the work-now strip. */
export function RangeFollowControls(props: {
  value: TimelineFilter;
  onChange: (next: TimelineFilter) => void;
  t: Translate;
}): JSX.Element {
  const { value, onChange, t } = props;
  const update = (patch: Partial<TimelineFilter>) => onChange({ ...value, ...patch });
  return (
    <div className="tlc-filterbar-cluster tlc-filterbar-view">
      <ToggleGroup aria-label={t('range')} isCompact>
        {RANGE_OPTIONS.map((range) => (
          <ToggleGroupItem
            key={String(range)}
            text={range === 'fit' ? t('fit') : t('range.hours', { n: range })}
            isSelected={value.range === range}
            onChange={() => update({ range })}
            data-control="range"
            data-option={String(range)}
          />
        ))}
      </ToggleGroup>
      <Button
        variant="secondary"
        className="tlc-follow"
        aria-pressed={value.follow}
        title={t('follow.title')}
        onClick={() => update({ follow: !value.follow })}
        data-control="follow"
      >
        {t('follow')}
      </Button>
    </div>
  );
}
