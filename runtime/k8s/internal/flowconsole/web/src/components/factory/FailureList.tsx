import { Card, CardBody, CardTitle, EmptyState, EmptyStateBody } from '@patternfly/react-core';
import type { Translate } from '../../i18n';
import type { FactoryFailure } from '../../types';
import { categoryLabel, causeLabel, stationLabel } from '../../utils/factory';

export function FailureList({ failures, t }: { failures: FactoryFailure[]; t: Translate }) {
  const max = Math.max(1, ...failures.map((f) => f.count));
  return (
    <Card isFullHeight>
      <CardTitle component="h2">{t('fx.failures')}</CardTitle>
      <CardBody>
        <p className="aisf-muted">{t('fx.failures.sub')}</p>
        {failures.length === 0 ? (
          <EmptyState variant="xs" titleText={t('fx.failures.none')} headingLevel="h3">
            <EmptyStateBody />
          </EmptyState>
        ) : (
          <ul className="aisf-failure-list">
            {failures.map((failure) => (
              <li key={JSON.stringify([failure.category, failure.station, failure.cause])}>
                <span className="aisf-failure-name" title={t('fx.origin', { station: stationLabel(failure.station, t) })}>
                  {categoryLabel(failure.category, t)}
                </span>
                <span className="aisf-failure-cause">{causeLabel(failure.cause, t)}</span>
                <span className="aisf-failure-track" aria-hidden="true">
                  <span className="aisf-failure-bar" style={{ width: `${failure.count / max * 100}%` }} />
                </span>
                <span className="aisf-failure-count">{failure.count}</span>
              </li>
            ))}
          </ul>
        )}
      </CardBody>
    </Card>
  );
}
