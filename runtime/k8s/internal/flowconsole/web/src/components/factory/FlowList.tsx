import {
  Card,
  CardBody,
  CardTitle,
  DescriptionList,
  DescriptionListDescription,
  DescriptionListGroup,
  DescriptionListTerm,
  ExpandableSection,
  Label
} from '@patternfly/react-core';
import type { ReactNode } from 'react';
import { dur, stamp } from '../../format';
import type { Translate } from '../../i18n';
import type { FactoryFlow } from '../../types';
import {
  categoryLabel,
  causeLabel,
  describeMilestone,
  laneName,
  laneRoute,
  progressBadge,
  progressSummary,
  stationLabel,
  stateOf
} from '../../utils/factory';

interface FlowListProps {
  flows: FactoryFlow[];
  totalFlows: number;
  t: Translate;
}

function outcome(flow: FactoryFlow, t: Translate): { color: 'green' | 'red' | 'orange' | 'blue'; text: string } {
  if (flow.outcome === 'delivered') return { color: 'green', text: t('fx.out.delivered') };
  if (flow.outcome === 'failed') return { color: 'red', text: t('fx.out.failed') };
  return { color: flow.state === 'blocked' ? 'orange' : 'blue', text: t('fx.out.inprogress') };
}

function progressBar(flow: FactoryFlow, t: Translate) {
  const summary = progressSummary(flow, t);
  if (!summary || !flow.milestones?.length) return null;
  return (
    <span className="aisf-progress-block">
      <span className="aisf-progress-bar" role="img" aria-label={t('pg.aria', { s: summary })} title={summary}>
        {flow.milestones.filter((m) => m.state !== 'not-configured').map((milestone) => (
          <span
            key={milestone.name}
            className={`aisf-progress-segment aisf-progress-${stateOf(milestone)}`}
            title={describeMilestone(milestone, t, stamp)}
          />
        ))}
      </span>
      <span className="aisf-progress-text">{summary}</span>
      {progressBadge(flow, t) && <Label color="purple" isCompact>{progressBadge(flow, t)}</Label>}
    </span>
  );
}

function flowSummary(flow: FactoryFlow, t: Translate) {
  const state = outcome(flow, t);
  let what = categoryLabel(flow.category, t);
  if (flow.outcome === 'in-progress') what = t('fx.at', { station: stationLabel(flow.station, t), state: t(`fx.state.${flow.state || 'queued'}`) });
  else if (flow.outcome === 'failed') what += ` · ${causeLabel(flow.cause, t)}`;
  return (
    <span className="aisf-flow-summary">
      <span className="aisf-flow-name" title={flow.lane}>{laneName(flow.lane, flow.issue)}</span>
      <Label color={state.color} isCompact>{state.text}</Label>
      <span className="aisf-flow-what">{what}</span>
      <span className="aisf-muted">
        {(flow.repaired ? `${t('fx.repaired')} · ` : '')}
        {(flow.attempts || 1) === 1 ? t('fx.attempts.one') : t('fx.attempts', { n: flow.attempts })}
        {flow.leadTimeMs !== undefined && flow.leadTimeMs !== null ? ` · ${t('fx.leadof', { d: dur(flow.leadTimeMs) })}` : ''}
      </span>
      {progressBar(flow, t)}
    </span>
  );
}

function DetailRow({ term, children }: { term: string; children: ReactNode }) {
  return (
    <DescriptionListGroup>
      <DescriptionListTerm>{term}</DescriptionListTerm>
      <DescriptionListDescription>{children}</DescriptionListDescription>
    </DescriptionListGroup>
  );
}

function FlowDetail({ flow, t }: { flow: FactoryFlow; t: Translate }) {
  const event = flow.decided;
  const route = laneRoute(flow.lane);
  return (
    <DescriptionList isCompact isHorizontal className="aisf-flow-detail">
      <DetailRow term={t('fx.d.path')}>{(flow.path || []).map((station) => stationLabel(station, t)).join(' → ') || '–'}</DetailRow>
      {route && (
        <DetailRow term={t('fx.d.progress')}>
          <a href={`/${route}`}>{t('flow.open')}</a>
        </DetailRow>
      )}
      {flow.outcome === 'failed' && (
        <DetailRow term={t('fx.d.origin')}>{stationLabel(flow.station, t)} · {causeLabel(flow.cause, t)}</DetailRow>
      )}
      {flow.trigger && (
        <DetailRow term={t('fx.d.trigger')}>{stationLabel(flow.trigger.station, t)} · {causeLabel(flow.trigger.cause, t)}</DetailRow>
      )}
      {flow.repairOrigins?.length ? <DetailRow term={t('fx.d.repairs')}>{flow.repairOrigins.join(', ')}</DetailRow> : null}
      {flow.interruptions ? <DetailRow term={t('fx.d.interruptions')}>{flow.interruptions}</DetailRow> : null}
      <DetailRow term={flow.outcome === 'in-progress' ? t('fx.d.last') : t('fx.d.decided')}>
        {stamp(event.time)} · {[event.stage, event.step, event.kind, event.diagnostic].filter(Boolean).join(' / ')}
        {event.attempt ? ` · ${t('fx.attempt', { n: event.attempt })}` : ''}
      </DetailRow>
      <DetailRow term={t('fx.d.span')}>{stamp(flow.first)} – {stamp(flow.last)}</DetailRow>
    </DescriptionList>
  );
}

export function FlowList({ flows, totalFlows, t }: FlowListProps) {
  const shown = flows.slice(0, 200);
  return (
    <Card isFullHeight>
      <CardTitle>
        {t('fx.flows')} <span className="aisf-muted">{t('fx.flows.count', { n: shown.length, m: totalFlows })}</span>
      </CardTitle>
      <CardBody>
        <p className="aisf-muted">{t('fx.flows.sub')}</p>
        <div className="aisf-flow-list">
          {shown.map((flow) => (
            <ExpandableSection key={flow.lane} className="aisf-flow" toggleContent={flowSummary(flow, t)}>
              <FlowDetail flow={flow} t={t} />
            </ExpandableSection>
          ))}
        </div>
      </CardBody>
    </Card>
  );
}
