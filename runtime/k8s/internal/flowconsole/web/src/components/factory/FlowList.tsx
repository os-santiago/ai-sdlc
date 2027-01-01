import {
  Card,
  CardBody,
  CardTitle,
  Label
} from '@patternfly/react-core';
import { CollapseColumn, ExpandableRowContent, Table, Tbody, Td, Th, Thead, Tr } from '@patternfly/react-table';
import { useState, type ReactNode } from 'react';
import { dur, stamp } from '../../format';
import type { Translate } from '../../i18n';
import type { FactoryFlow } from '../../types';
import {
  categoryLabel,
  causeLabel,
  describeMilestone,
  flowOutcome,
  laneName,
  laneRoute,
  progressBadge,
  progressSummary,
  stateLabel,
  stationLabel,
  stateOf
} from '../../utils/factory';

interface FlowListProps {
  flows: FactoryFlow[];
  totalFlows: number;
  t: Translate;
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
      <span className="aisf-progress-text" title={summary}>{summary}</span>
      {progressBadge(flow, t) && <Label color="purple" isCompact>{progressBadge(flow, t)}</Label>}
    </span>
  );
}

function detailText(flow: FactoryFlow, t: Translate): string {
  let what = categoryLabel(flow.category, t);
  if (flow.outcome === 'in-progress') what = t('fx.at', { station: stationLabel(flow.station, t), state: stateLabel(flow.state, t) });
  else if (flow.outcome === 'failed') what += ` · ${causeLabel(flow.cause, t)}`;
  return what;
}

function metaText(flow: FactoryFlow, t: Translate): string {
  return flow.repaired ? t('fx.repaired') : '';
}

// The closed sets of reviewresult (FindingCategories, FindingSeverities);
// any other value is never rendered, so no free text reaches the page.
const FINDING_CATEGORIES = ['criterion-unmet', 'missing-test', 'test-not-executed', 'regression', 'scope', 'security', 'defect', 'other'];
const FINDING_SEVERITIES = ['blocking', 'major', 'minor'];
const FINDING_SEVERITY_COLORS: Record<string, 'red' | 'orange' | 'grey'> = { blocking: 'red', major: 'orange', minor: 'grey' };

function ReviewFindings({ flow, t }: { flow: FactoryFlow; t: Translate }) {
  const found = flow.reviewFindings;
  if (!found) return null;
  const criteria = (found.criteria || []).filter((n) => Number.isInteger(n) && n > 0);
  const findings = (found.findings || []).filter((f) => FINDING_CATEGORIES.includes(f.category) && FINDING_SEVERITIES.includes(f.severity));
  return (
    <DetailField term={t('fx.d.findings')}>
      <span className="aisf-review-findings">
        <span>{criteria.length ? t('fx.rf.criteria', { list: criteria.join(', ') }) : t('fx.rf.nocriteria')}</span>
        {findings.length ? (
          <span className="aisf-review-finding-chips">
            {findings.map((f) => (
              <Label key={`${f.category}.${f.severity}`} color={FINDING_SEVERITY_COLORS[f.severity]} isCompact>
                {t(`fx.rf.cat.${f.category}`)} · {t(`fx.rf.sev.${f.severity}`)}
              </Label>
            ))}
          </span>
        ) : null}
        {found.more ? <span className="aisf-muted">{t('fx.rf.more')}</span> : null}
      </span>
    </DetailField>
  );
}

// One field of the expanded row: a small term over a single-line value. The
// value ellipsizes instead of wrapping and keeps its full text in the title.
function DetailField({ term, title, children }: { term: string; title?: string; children: ReactNode }) {
  return (
    <div className="aisf-detail-item">
      <dt className="aisf-detail-term">{term}</dt>
      <dd className="aisf-detail-value" title={title}>{children}</dd>
    </div>
  );
}

export function FlowDetail({ flow, t }: { flow: FactoryFlow; t: Translate }) {
  const event = flow.decided;
  const route = laneRoute(flow.lane);
  const pathText = (flow.path || []).map((station) => stationLabel(station, t)).join(' → ') || '–';
  const decidedText = `${stamp(event.time)} · ${[event.stage, event.step, event.kind, event.diagnostic].filter(Boolean).join(' / ')}`
    + (event.attempt ? ` · ${t('fx.attempt', { n: event.attempt })}` : '');
  const spanText = `${stamp(flow.first)} – ${stamp(flow.last)}`;
  const milestones = (flow.milestones || []).filter((milestone) => milestone.state !== 'not-configured');
  return (
    <dl className="aisf-flow-detail">
      <DetailField term={t('fx.d.lane')} title={flow.lane}>{flow.lane}</DetailField>
      <DetailField term={t('fx.d.path')} title={pathText}>{pathText}</DetailField>
      {route && (
        <DetailField term={t('fx.d.drilldown')}>
          <a href={route}>{t('flow.open')}</a>
        </DetailField>
      )}
      {flow.leadTimeMs !== undefined && flow.leadTimeMs !== null && (
        <DetailField term={t('fx.col.lead')} title={t('fx.leadof', { d: dur(flow.leadTimeMs) })}>
          {t('fx.leadof', { d: dur(flow.leadTimeMs) })}
        </DetailField>
      )}
      {flow.outcome === 'failed' && (
        <DetailField term={t('fx.d.origin')} title={`${stationLabel(flow.station, t)} · ${causeLabel(flow.cause, t)}`}>
          {stationLabel(flow.station, t)} · {causeLabel(flow.cause, t)}
        </DetailField>
      )}
      <ReviewFindings flow={flow} t={t} />
      {flow.trigger && (
        <DetailField term={t('fx.d.trigger')} title={`${stationLabel(flow.trigger.station, t)} · ${causeLabel(flow.trigger.cause, t)}`}>
          {stationLabel(flow.trigger.station, t)} · {causeLabel(flow.trigger.cause, t)}
        </DetailField>
      )}
      {flow.repairOrigins?.length ? (
        <DetailField term={t('fx.d.repairs')} title={flow.repairOrigins.join(', ')}>{flow.repairOrigins.join(', ')}</DetailField>
      ) : null}
      {flow.interruptions ? <DetailField term={t('fx.d.interruptions')}>{flow.interruptions}</DetailField> : null}
      <DetailField term={flow.outcome === 'in-progress' ? t('fx.d.last') : t('fx.d.decided')} title={decidedText}>
        {decidedText}
      </DetailField>
      <DetailField term={t('fx.d.span')} title={spanText}>{spanText}</DetailField>
      {milestones.length > 0 && (
        <div className="aisf-detail-item aisf-detail-wide">
          <dt className="aisf-detail-term">{t('fx.col.progress')}</dt>
          <dd>
            <ul className="aisf-milestone-list">
              {milestones.map((milestone) => {
                const text = describeMilestone(milestone, t, stamp);
                return <li key={`${milestone.module || ''}:${milestone.name}`} title={text}>{text}</li>;
              })}
            </ul>
          </dd>
        </div>
      )}
    </dl>
  );
}

export function FlowList({ flows, totalFlows, t }: FlowListProps) {
  const shown = flows.slice(0, 200);
  const [expanded, setExpanded] = useState<ReadonlySet<string>>(new Set());

  const toggle = (lane: string) => {
    setExpanded((current) => {
      const next = new Set(current);
      if (next.has(lane)) next.delete(lane);
      else next.add(lane);
      return next;
    });
  };

  return (
    <Card isFullHeight>
      <CardTitle component="h2">
        {t('fx.flows')} <span className="aisf-muted">{t('fx.flows.count', { n: shown.length, m: totalFlows })}</span>
      </CardTitle>
      <CardBody>
        <p className="aisf-muted">{t('fx.flows.sub')}</p>
        <div className="aisf-table-scroll">
          <Table aria-label={t('fx.flows')} variant="compact" gridBreakPoint="grid-lg" isExpandable>
            <Thead>
              <Tr>
                <Th screenReaderText={t('fx.flows.expand')} />
                <Th>{t('fx.col.flow')}</Th>
                <Th>{t('fx.col.state')}</Th>
                <Th width={30}>{t('fx.col.detail')}</Th>
                <Th modifier="wrap">{t('fx.col.attempts')}</Th>
                <Th modifier="wrap">{t('fx.col.lead')}</Th>
                <Th width={30}>{t('fx.col.progress')}</Th>
              </Tr>
            </Thead>
            {shown.map((flow) => {
              const state = flowOutcome(flow, t);
              const isOpen = expanded.has(flow.lane);
              return (
                <Tbody key={flow.lane} isExpanded={isOpen}>
                  <Tr isContentExpanded={isOpen}>
                    <Td className="pf-v6-c-table__toggle">
                      <CollapseColumn
                        isOpen={isOpen}
                        onToggle={() => toggle(flow.lane)}
                        variant="compact"
                        aria-label={t('fx.flows.expand.flow', { flow: flow.lane })}
                      />
                    </Td>
                    <Td dataLabel={t('fx.col.flow')} modifier="nowrap">
                      <span className="aisf-flow-name" title={flow.lane}>{laneName(flow.lane, flow.issue)}</span>
                    </Td>
                    <Td dataLabel={t('fx.col.state')} modifier="nowrap">
                      <Label color={state.color} isCompact>{state.text}</Label>
                    </Td>
                    <Td dataLabel={t('fx.col.detail')}>
                      {detailText(flow, t)}
                      {metaText(flow, t) && <span className="aisf-muted">{' · '}{metaText(flow, t)}</span>}
                    </Td>
                    <Td dataLabel={t('fx.col.attempts')} modifier="nowrap">{flow.attempts || 1}</Td>
                    <Td dataLabel={t('fx.col.lead')} modifier="nowrap">
                      {flow.leadTimeMs !== undefined && flow.leadTimeMs !== null ? dur(flow.leadTimeMs) : '–'}
                    </Td>
                    <Td dataLabel={t('fx.col.progress')}>{progressBar(flow, t)}</Td>
                  </Tr>
                  <Tr isExpanded={isOpen}>
                    <Td colSpan={7}>
                      <ExpandableRowContent>
                        <FlowDetail flow={flow} t={t} />
                      </ExpandableRowContent>
                    </Td>
                  </Tr>
                </Tbody>
              );
            })}
          </Table>
        </div>
      </CardBody>
    </Card>
  );
}
