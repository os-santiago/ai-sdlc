import { Card, CardBody, CardTitle, ExpandableSection } from '@patternfly/react-core';
import { Table, Tbody, Td, Th, Thead, Tr } from '@patternfly/react-table';
import type { ReactNode } from 'react';
import type { Translate } from '../../i18n';
import type { FactoryDocument } from '../../types';
import { engineEfficiency, engineRevisionLabel, engineTiles, type MetricTile } from '../../utils/factory';

interface EngineEfficiencyProps {
  doc: FactoryDocument;
  t: Translate;
  /** Renders the window's tiles (the page's metric list). */
  renderTiles: (tiles: MetricTile[]) => ReactNode;
}

/**
 * The engine efficiency panel (issue #1672): the coding engine's
 * self-reports rated by the server, never a decision input. Empty-safe: a
 * document without the panel, or in a version this build does not know,
 * says so instead of showing figures.
 */
export function EngineEfficiency({ doc, t, renderTiles }: EngineEfficiencyProps) {
  const e = engineEfficiency(doc);
  const m = e ? e.metrics : null;
  const note = !e ? t('fx.eng.unknown') : m && m.attempts ? t('fx.eng.note', { n: m.attempts, f: m.flows }) : t('fx.eng.none');
  const groups = e ? e.byRevision || [] : [];
  return (
    <Card>
      <CardTitle component="h2">{t('fx.eng.title')}</CardTitle>
      <CardBody>
        {renderTiles(engineTiles(m, t))}
        <p className="aisf-muted">{note}</p>
        {groups.length > 0 && (
          <ExpandableSection toggleText={t('fx.eng.table')}>
            <div className="aisf-table-scroll">
              <Table aria-label={t('fx.eng.table')} variant="compact" gridBreakPoint="grid-lg">
                <Thead>
                  <Tr>
                    {['fx.eng.col.revision', 'fx.eng.col.flows', 'fx.eng.col.attempts', 'fx.eng.tools', 'fx.eng.budget', 'fx.eng.nochange', 'fx.eng.usage', 'fx.eng.wait'].map((key) => (
                      <Th key={key} modifier="wrap">{t(key)}</Th>
                    ))}
                  </Tr>
                </Thead>
                <Tbody>
                  {groups.map((g) => (
                    <Tr key={g.revision}>
                      <Td dataLabel={t('fx.eng.col.revision')}>{engineRevisionLabel(g.revision, t)}</Td>
                      <Td dataLabel={t('fx.eng.col.flows')}>{g.metrics.flows}</Td>
                      <Td dataLabel={t('fx.eng.col.attempts')}>{g.metrics.attempts}</Td>
                      {engineTiles(g.metrics, t).map((tile) => (
                        <Td key={tile.label} dataLabel={tile.label}>{tile.value}</Td>
                      ))}
                    </Tr>
                  ))}
                </Tbody>
              </Table>
            </div>
          </ExpandableSection>
        )}
      </CardBody>
    </Card>
  );
}
