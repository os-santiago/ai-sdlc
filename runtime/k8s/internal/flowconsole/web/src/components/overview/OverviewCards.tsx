import {
  Card,
  CardBody,
  CardTitle,
  DescriptionList,
  DescriptionListDescription,
  DescriptionListGroup,
  DescriptionListTerm,
  EmptyState,
  EmptyStateBody,
  Label
} from '@patternfly/react-core';
import {
  CheckCircleIcon,
  ExclamationCircleIcon,
  ExclamationTriangleIcon,
  RunningIcon
} from '@patternfly/react-icons';
import type { ReactNode } from 'react';
import { dur, pct, stamp } from '../../format';
import type { Translate } from '../../i18n';
import type { FactoryDocument, FactoryIncidents } from '../../types';
import {
  awaitingSummary,
  blockedSummary,
  laneName,
  stationLabel
} from '../../utils/factory';
import { OutcomeBar } from '../factory/OutcomeBar';

type Doc = FactoryDocument;

function bottleneckText(doc: Doc, t: Translate): string {
  const bottleneck = doc.bottleneck;
  if (!bottleneck) return t('fx.bn.none');
  let line = bottleneck.metric === 'load-share'
    ? t('fx.bn.load', {
        station: stationLabel(bottleneck.station, t),
        p: pct(bottleneck.share),
        d: dur(bottleneck.loadMs),
        wip: bottleneck.wip
      })
    : t('fx.bn.wip', { station: stationLabel(bottleneck.station, t), wip: bottleneck.wip });
  if (bottleneck.staleWaiting) line += t('fx.bn.stale', { n: bottleneck.staleWaiting });
  return line;
}

export function StatusCard({ doc, t }: { doc: Doc; t: Translate }) {
  const open = doc.incidents.open;
  return (
    <Card isFullHeight>
      <CardTitle component="h2">{t('ov.status')}</CardTitle>
      <CardBody>
        <div className="aisf-health">
          {open === 0 ? (
            <><CheckCircleIcon className="aisf-health-ok" /> {t('ov.no-incidents')}</>
          ) : (
            <><ExclamationCircleIcon className="aisf-health-bad" /> {t('fx.andon.count', { o: open, n: doc.incidents.total })}</>
          )}
        </div>
        <p className="aisf-muted aisf-status-line">{bottleneckText(doc, t)}</p>
        <OutcomeBar yieldFigures={doc.yield} t={t} />
      </CardBody>
    </Card>
  );
}

function InventoryRow({ icon, className, text }: { icon: ReactNode; className?: string; text: string }) {
  return (
    <li className="aisf-inventory-row">
      <span className={className} aria-hidden="true">{icon}</span>
      <span>{text}</span>
    </li>
  );
}

function seg(t: Translate, key: string, n: number): string {
  return n === 1 ? t(`fx.seg.${key}.one`, { n }) : t(`fx.seg.${key}`, { n });
}

export function InventoryCard({ doc, t }: { doc: Doc; t: Translate }) {
  const y = doc.yield;
  return (
    <Card isFullHeight>
      <CardTitle component="h2">{t('view.flows')}</CardTitle>
      <CardBody>
        <ul className="aisf-inventory">
          <InventoryRow icon={<CheckCircleIcon />} className="aisf-health-ok" text={seg(t, 'delivered', y.delivered)} />
          <InventoryRow icon={<RunningIcon />} className="aisf-inv-progress" text={seg(t, 'inflight', y.inProgress)} />
          {y.blocked > 0 && (
            <InventoryRow icon={<ExclamationTriangleIcon />} className="aisf-inv-blocked" text={seg(t, 'blocked', y.blocked)} />
          )}
          <InventoryRow icon={<ExclamationCircleIcon />} className="aisf-health-bad" text={seg(t, 'failed', y.failed)} />
        </ul>
        <p className="aisf-muted">
          {t('fx.success.note', { n: y.delivered, m: y.terminal })}
        </p>
      </CardBody>
    </Card>
  );
}

export function PerformanceCard({ doc, t }: { doc: Doc; t: Translate }) {
  const y = doc.yield;
  const rows: Array<[string, string, string?]> = [
    [t('fx.success'), pct(y.successRate), t('fx.success.note', { n: y.delivered, m: y.terminal })],
    [t('fx.fpy'), pct(y.firstPassYield), t('fx.fpy.note', { n: y.firstPass, m: y.terminal })],
    [t('fx.recovery'), pct(y.repairRecovery), t('fx.recovery.note', { n: y.repairedDelivered, m: y.repairedTerminal })],
    [t('fx.lead'), dur(doc.lots.leadP50Ms), doc.lots.count ? t('fx.lead.note', { p90: dur(doc.lots.leadP90Ms), n: doc.lots.count }) : t('fx.lead.none')]
  ];
  return (
    <Card isFullHeight>
      <CardTitle component="h2">{t('ov.performance')}</CardTitle>
      <CardBody>
        <DescriptionList isCompact isHorizontal>
          {rows.map(([term, value, note]) => (
            <DescriptionListGroup key={term}>
              <DescriptionListTerm>{term}</DescriptionListTerm>
              <DescriptionListDescription>
                <span className="aisf-stat-value">{value}</span>{' '}
                {note && <span className="aisf-muted">{note}</span>}
              </DescriptionListDescription>
            </DescriptionListGroup>
          ))}
        </DescriptionList>
      </CardBody>
    </Card>
  );
}

export function AttentionCard({ incidents, t }: { incidents: FactoryIncidents; t: Translate }) {
  const held = blockedSummary(incidents.blocked, t);
  const awaiting = awaitingSummary(incidents.awaitingApproval, t);
  const openItems = incidents.items.filter((incident) => !incident.resolved);
  const empty = openItems.length === 0 && !held && !awaiting;

  return (
    <Card isFullHeight>
      <CardTitle component="h2">
        {t('ov.attention')}{' '}
        {incidents.open > 0 && <Label color="red" isCompact>{t('fx.andon.count', { o: incidents.open, n: incidents.total })}</Label>}
      </CardTitle>
      <CardBody>
        {held && <p className="aisf-hold" role="status">{held}</p>}
        {awaiting && <p className="aisf-hold aisf-awaiting" role="status">{awaiting}</p>}
        {empty ? (
          <EmptyState variant="xs" titleText={t('ov.attention.none')} headingLevel="h3">
            <EmptyStateBody />
          </EmptyState>
        ) : (
          <ol className="aisf-incident-list">
            {openItems.map((incident) => (
              <li key={incident.id} className="aisf-incident-open">
                <div className="aisf-muted">{stamp(incident.time)}</div>
                <div title={incident.lane}>
                  <strong>{laneName(incident.lane, incident.issue)}</strong>
                  {incident.attempt ? ` · ${t('fx.attempt', { n: incident.attempt })}` : ''} · {stationLabel(incident.station, t)}
                </div>
                <div className="aisf-incident-diagnostic">
                  {incident.kind} · {incident.diagnostic}{incident.module ? ` · ${incident.module}` : ''}
                </div>
                {incident.blocking && <div className="aisf-incident-note">{t('fx.blocking', { m: incident.module || '' })}</div>}
                {incident.drill && <div className="aisf-incident-note">{t('fx.drill')}</div>}
                {incident.drillRollbackFailed && <div className="aisf-incident-note">{t('fx.drill.failed')}</div>}
              </li>
            ))}
          </ol>
        )}
      </CardBody>
    </Card>
  );
}
