import { Card, CardBody, CardTitle } from '@patternfly/react-core';
import { Table, Tbody, Td, Th, Thead, Tr } from '@patternfly/react-table';
import { dur, stamp } from '../../format';
import type { Translate } from '../../i18n';
import type { FactoryLots } from '../../types';
import { laneName } from '../../utils/factory';

/** The deliveries table as a full-width section of its own — it used to be
 * trapped inside the half-width lots-chart card, which squeezed its columns
 * into truncation. The chart keeps the glanceable shape; this table is the
 * per-lot detail underneath. */
export function DeliveriesTable({ lots, t }: { lots: FactoryLots; t: Translate }) {
  if (!lots.deliveries.length) return null;
  return (
    <Card>
      <CardTitle component="h2">{t('fx.lots.table')}</CardTitle>
      <CardBody>
        <Table aria-label={t('fx.lots.table')} variant="compact">
          <Thead>
            <Tr>
              <Th width={25}>{t('fx.col.merged')}</Th>
              <Th width={35}>{t('fx.col.flow')}</Th>
              <Th width={10}>{t('fx.col.attempt')}</Th>
              <Th width={30}>{t('fx.col.lead')}</Th>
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
      </CardBody>
    </Card>
  );
}
