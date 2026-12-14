import { Card, CardBody, CardTitle, ExpandableSection } from '@patternfly/react-core';
import { Table, Tbody, Td, Th, Thead, Tr } from '@patternfly/react-table';
import { clock, day, dur, stamp } from '../../format';
import type { Translate } from '../../i18n';
import type { FactoryLots } from '../../types';
import { laneName } from '../../utils/factory';

export function LotsChart({ lots, t }: { lots: FactoryLots; t: Translate }) {
  const width = 640;
  const height = 120;
  const left = 34;
  const bottom = 20;
  const max = Math.max(1, ...lots.buckets.map((bucket) => bucket.count));
  const step = lots.buckets.length ? (width - left) / lots.buckets.length : 0;
  const barWidth = Math.max(2, Math.min(28, step - 2));
  const y = (n: number) => (height - bottom) - (n / max) * (height - bottom - 8);
  const every = Math.max(1, Math.ceil(lots.buckets.length / 5));

  return (
    <Card isFullHeight>
      <CardTitle component="h2">{t(lots.bucket === 'day' ? 'fx.lots.day' : 'fx.lots.hour')}</CardTitle>
      <CardBody>
        <svg
          className="aisf-lots-chart"
          viewBox={`0 0 ${width} ${height}`}
          role="img"
          aria-label={t('fx.lots.aria', { n: lots.count, b: lots.buckets.length })}
        >
          <line x1={left} x2={width} y1={height - bottom} y2={height - bottom} className="aisf-chart-axis" />
          <text x={left - 6} y={y(max) + 4} textAnchor="end" className="aisf-chart-tick">{max}</text>
          <text x={left - 6} y={height - bottom + 4} textAnchor="end" className="aisf-chart-tick">0</text>
          {lots.buckets.map((bucket, index) => {
            const label = lots.bucket === 'day' ? day(bucket.start) : clock(bucket.start);
            const x = left + index * step + (step - barWidth) / 2;
            const center = left + index * step + step / 2;
            return (
              <g key={bucket.start}>
                <rect x={left + index * step} y={0} width={step} height={height - bottom} className="aisf-chart-hit">
                  <title>{t('fx.lots.tip', { t: label, n: bucket.count })}</title>
                </rect>
                {bucket.count > 0 && (
                  <rect
                    x={x}
                    y={y(bucket.count)}
                    width={barWidth}
                    height={height - bottom - y(bucket.count)}
                    rx={Math.min(4, barWidth / 2)}
                    className="aisf-lot-bar"
                  >
                    <title>{t('fx.lots.tip', { t: label, n: bucket.count })}</title>
                  </rect>
                )}
                {index % every === 0 && (
                  <text
                    x={Math.min(center, width - 2)}
                    y={height - 5}
                    textAnchor={center > width - 24 ? 'end' : 'middle'}
                    className="aisf-chart-tick"
                  >
                    {label}
                  </text>
                )}
              </g>
            );
          })}
        </svg>
        <p className="aisf-muted">
          {lots.count ? t('fx.lots.note', { n: lots.count, p50: dur(lots.leadP50Ms), p90: dur(lots.leadP90Ms) }) : t('fx.lead.none')}
        </p>
        <ExpandableSection toggleText={t('fx.lots.table')}>
          <div className="aisf-table-scroll">
            <Table aria-label={t('fx.lots.table')} variant="compact">
              <Thead>
                <Tr>
                  <Th>{t('fx.col.merged')}</Th>
                  <Th>{t('fx.col.flow')}</Th>
                  <Th>{t('fx.col.attempt')}</Th>
                  <Th>{t('fx.col.lead')}</Th>
                </Tr>
              </Thead>
              <Tbody>
                {lots.deliveries.map((delivery, index) => (
                  <Tr key={delivery.id || `${delivery.lane}:${delivery.time}:${delivery.attempt || 1}:${delivery.leadTimeMs}:${index}`}>
                    <Td dataLabel={t('fx.col.merged')}>{stamp(delivery.time)}</Td>
                    <Td dataLabel={t('fx.col.flow')} title={delivery.lane}>{laneName(delivery.lane, delivery.issue)}</Td>
                    <Td dataLabel={t('fx.col.attempt')}>{delivery.attempt || 1}</Td>
                    <Td dataLabel={t('fx.col.lead')}>{dur(delivery.leadTimeMs)}</Td>
                  </Tr>
                ))}
              </Tbody>
            </Table>
          </div>
        </ExpandableSection>
      </CardBody>
    </Card>
  );
}
