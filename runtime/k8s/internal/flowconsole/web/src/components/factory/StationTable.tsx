import { Card, CardBody, CardTitle, Label } from '@patternfly/react-core';
import { Table, Tbody, Td, Th, Thead, Tr } from '@patternfly/react-table';
import { dur, pct } from '../../format';
import type { Translate } from '../../i18n';
import type { FactoryBottleneck, FactoryStation } from '../../types';
import { stationLabel } from '../../utils/factory';

interface StationTableProps {
  stations: FactoryStation[];
  bottleneck?: FactoryBottleneck;
  t: Translate;
}

function header(t: Translate, labelKey: string, helpKey?: string) {
  return <Th modifier="wrap" info={helpKey ? { tooltip: t(helpKey) } : undefined}>{t(labelKey)}</Th>;
}

export function StationTable({ stations, bottleneck, t }: StationTableProps) {
  const totalLoad = stations.reduce((total, station) => total + station.queueTotalMs + station.processingTotalMs, 0);
  let bottleneckLine = t('fx.bn.none');
  if (bottleneck) {
    bottleneckLine = bottleneck.metric === 'load-share'
      ? t('fx.bn.load', {
          station: stationLabel(bottleneck.station, t),
          p: pct(bottleneck.share),
          d: dur(bottleneck.loadMs),
          wip: bottleneck.wip
        })
      : t('fx.bn.wip', { station: stationLabel(bottleneck.station, t), wip: bottleneck.wip });
    if (bottleneck.staleWaiting) bottleneckLine += t('fx.bn.stale', { n: bottleneck.staleWaiting });
  }

  return (
    <Card isFullHeight>
      <CardTitle component="h2">{t('fx.stations')}</CardTitle>
      <CardBody>
        <p className="aisf-bottleneck">{bottleneckLine}</p>
        <div className="aisf-table-scroll">
          <Table aria-label={t('fx.stations')} variant="compact" gridBreakPoint="grid-lg">
            <Thead>
              <Tr>
                {header(t, 'fx.col.station')}
                {header(t, 'fx.col.work', 'fx.col.work.help')}
                {header(t, 'fx.col.completed', 'fx.col.completed.help')}
                {header(t, 'fx.col.wip', 'fx.col.wip.help')}
                {header(t, 'fx.col.queue', 'fx.col.queue.help')}
                {header(t, 'fx.col.processing', 'fx.col.processing.help')}
                {header(t, 'fx.col.stops', 'fx.col.stops.help')}
                {header(t, 'fx.col.share', 'fx.col.share.help')}
              </Tr>
            </Thead>
            <Tbody>
              {stations.map((station) => {
                const isBottleneck = bottleneck?.station === station.station;
                const share = totalLoad > 0 ? (station.queueTotalMs + station.processingTotalMs) / totalLoad : 0;
                const workClass = station.work === 'generative' ? 'gen' : 'auto';
                return (
                  <Tr key={station.station} className={isBottleneck ? 'aisf-bottleneck-row' : undefined}>
                    <Td dataLabel={t('fx.col.station')}>
                      {stationLabel(station.station, t)}{' '}
                      {isBottleneck && <Label color="orange" isCompact>{t('fx.bn.chip')}</Label>}
                    </Td>
                    <Td dataLabel={t('fx.col.work')} modifier="nowrap">
                      <span className={`aisf-work-chip aisf-work-chip-${workClass}`}>
                        <span aria-hidden="true">{station.work === 'generative' ? '✦' : '⚙'}</span> {t(`w.${station.work}`)}
                      </span>
                    </Td>
                    <Td dataLabel={t('fx.col.completed')} modifier="nowrap">{station.completed}</Td>
                    <Td dataLabel={t('fx.col.wip')} modifier="nowrap">{station.wip}</Td>
                    <Td dataLabel={t('fx.col.queue')} modifier="nowrap">
                      {station.waits || station.waiting ? (
                        <span className="aisf-time-queue">
                          {dur(station.queueP50Ms)} / {dur(station.queueP90Ms)}
                          {station.waiting ? ` · ${t('fx.waiting', { n: station.waiting })}` : ''}
                          {station.staleWaiting ? ` · ${t('fx.stale', { n: station.staleWaiting })}` : ''}
                        </span>
                      ) : '–'}
                    </Td>
                    <Td dataLabel={t('fx.col.processing')} modifier="nowrap">
                      {station.measured ? (station.runs ? (
                        <span className="aisf-time-processing">{dur(station.processingP50Ms)} / {dur(station.processingP90Ms)}</span>
                      ) : '–') : (
                        <span className="aisf-muted" title={t('fx.notmeasured.help')}>{t('fx.notmeasured')}</span>
                      )}
                    </Td>
                    <Td dataLabel={t('fx.col.stops')} modifier="nowrap">
                      {station.refused + station.stopped ? (
                        <span className="aisf-count-danger">{t('fx.stops', { r: station.refused, s: station.stopped })}</span>
                      ) : '0'}
                    </Td>
                    <Td dataLabel={t('fx.col.share')} modifier="nowrap">
                      {totalLoad > 0 ? (
                        <div
                          className="aisf-share"
                          title={t('fx.share.help', { q: dur(station.queueTotalMs), p: dur(station.processingTotalMs) })}
                          role="meter"
                          aria-valuemin={0}
                          aria-valuemax={100}
                          aria-valuenow={Math.round(share * 100)}
                          aria-label={`${pct(share)} · ${t('fx.share.help', { q: dur(station.queueTotalMs), p: dur(station.processingTotalMs) })}`}
                        >
                          <span className="aisf-share-track" aria-hidden="true">
                            <span className={`aisf-share-bar aisf-share-bar-${workClass}`} style={{ width: `${share * 100}%` }} />
                          </span>
                          <span>{pct(share)}</span>
                        </div>
                      ) : '–'}
                    </Td>
                  </Tr>
                );
              })}
            </Tbody>
          </Table>
        </div>
      </CardBody>
    </Card>
  );
}
