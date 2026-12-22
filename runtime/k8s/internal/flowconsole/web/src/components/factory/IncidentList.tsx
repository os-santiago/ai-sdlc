import { Card, CardBody, CardTitle, EmptyState, EmptyStateBody, Label } from '@patternfly/react-core';
import { stamp } from '../../format';
import type { Translate } from '../../i18n';
import type { FactoryIncidents } from '../../types';
import { awaitingSummary, blockedSummary, deliveryStopNote, laneName, stationLabel } from '../../utils/factory';

export function IncidentList({ incidents, t }: { incidents: FactoryIncidents; t: Translate }) {
  const held = blockedSummary(incidents.blocked, t);
  const awaiting = awaitingSummary(incidents.awaitingApproval, t);

  return (
    <Card isFullHeight>
      <CardTitle component="h2">
        {t('fx.incidents')} <span className="aisf-muted">{t('fx.andon.count', { o: incidents.open, n: incidents.total })}</span>
      </CardTitle>
      <CardBody>
        <p className="aisf-muted">{t('fx.incidents.sub')}</p>
        {held && <p className="aisf-hold" role="status">{held}</p>}
        {awaiting && <p className="aisf-hold aisf-awaiting" role="status">{awaiting}</p>}
        {incidents.items.length === 0 ? (
          <EmptyState variant="xs" titleText={t('fx.incidents.none')} headingLevel="h3">
            <EmptyStateBody />
          </EmptyState>
        ) : (
          <ol className="aisf-incident-list">
            {incidents.items.map((incident) => (
              <li key={incident.id} className={incident.resolved ? 'aisf-incident-resolved' : 'aisf-incident-open'}>
                <div className="aisf-incident-head">
                  <span className="aisf-muted">{stamp(incident.time)}</span>
                  <Label color={incident.resolved ? 'green' : 'red'} isCompact>
                    {incident.resolved ? t('fx.resolved') : t('fx.open')}
                  </Label>
                </div>
                <div title={incident.lane}>
                  <strong>{laneName(incident.lane, incident.issue)}</strong>
                  {incident.attempt ? ` · ${t('fx.attempt', { n: incident.attempt })}` : ''} · {stationLabel(incident.station, t)}
                </div>
                <div className="aisf-incident-diagnostic">
                  {incident.kind} · {incident.diagnostic}{incident.module ? ` · ${incident.module}` : ''}
                </div>
                {incident.blocking && <div className="aisf-incident-note">{t('fx.blocking', { m: incident.module || '' })}</div>}
                {incident.deliveryStop && <div className="aisf-incident-note">{deliveryStopNote(incident, t)}</div>}
                {incident.drill && <div className="aisf-incident-note">{t('fx.drill')}</div>}
                {incident.drillRollbackFailed && <div className="aisf-incident-note">{t('fx.drill.failed')}</div>}
                {incident.resolved && incident.resolvedAt && (
                  <div className="aisf-incident-note">{t('fx.resolved.at', { t: stamp(incident.resolvedAt) })}</div>
                )}
              </li>
            ))}
          </ol>
        )}
      </CardBody>
    </Card>
  );
}
