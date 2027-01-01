import {
  Alert,
  Card,
  CardBody,
  CardTitle,
  DescriptionList,
  DescriptionListDescription,
  DescriptionListGroup,
  DescriptionListTermHelpText,
  DescriptionListTermHelpTextButton,
  ExpandableSection,
  Grid,
  GridItem,
  PageSection,
  Title,
  Tooltip
} from '@patternfly/react-core';
import { EngineEfficiency } from '../components/factory/EngineEfficiency';
import { FailureList } from '../components/factory/FailureList';
import { IncidentList } from '../components/factory/IncidentList';
import { StationTable } from '../components/factory/StationTable';
import { dur, pct } from '../format';
import type { Translate } from '../i18n';
import type { FactoryDocument } from '../types';
import { doraTiles, hasDoraData, productionNote, type MetricTile } from '../utils/factory';

interface FactoryPageProps {
  doc: FactoryDocument;
  failed: boolean;
  t: Translate;
}

// The visual quick reference of the definitions card: the same color
// semantics the station table and the drill-down use (generative purple,
// automated teal; processing green, queue amber; outcome colors as in the
// outcome bar). The ExpandableSection below keeps the fine print.
function DefinitionsLegend({ t }: { t: Translate }) {
  return (
    <div className="aisf-defs-grid">
      <div className="aisf-defs-group">
        <h3>{t('fxdef.group.work')}</h3>
        <ul>
          <li>
            <span className="aisf-work-chip aisf-work-chip-gen"><span aria-hidden="true">✦</span> {t('w.generative')}</span>
            <span>{t('fxdef.work.generative')}</span>
          </li>
          <li>
            <span className="aisf-work-chip aisf-work-chip-auto"><span aria-hidden="true">⚙</span> {t('w.automated')}</span>
            <span>{t('fxdef.work.automated')}</span>
          </li>
        </ul>
      </div>
      <div className="aisf-defs-group" title={t('fx.def.times')}>
        <h3>{t('fxdef.group.times')}</h3>
        <ul>
          <li>
            <span className="aisf-defs-swatch aisf-defs-swatch-processing" aria-hidden="true" />
            <span>{t('fxdef.time.processing')}</span>
          </li>
          <li>
            <span className="aisf-defs-swatch aisf-defs-swatch-queue" aria-hidden="true" />
            <span>{t('fxdef.time.queue')}</span>
          </li>
        </ul>
      </div>
      <div className="aisf-defs-group">
        <h3>{t('fxdef.group.outcomes')}</h3>
        <ul>
          <li>
            <span className="aisf-defs-swatch aisf-outcome-delivered" aria-hidden="true" />
            <span>{t('fxdef.out.delivered')}</span>
          </li>
          <li>
            <span className="aisf-defs-swatch aisf-outcome-failed" aria-hidden="true" />
            <span>{t('fxdef.out.failed')}</span>
          </li>
          <li>
            <span className="aisf-defs-swatch aisf-outcome-inflight" aria-hidden="true" />
            <span>{t('fxdef.out.inprogress')}</span>
          </li>
        </ul>
      </div>
    </div>
  );
}

function MetricList({ tiles }: { tiles: MetricTile[] }) {
  return (
    <DescriptionList isCompact columnModifier={{ default: '1Col', md: '2Col', xl: '3Col' }}>
      {tiles.map((tile) => (
        <DescriptionListGroup key={tile.label}>
          <DescriptionListTermHelpText>
            <Tooltip content={tile.help}>
              <DescriptionListTermHelpTextButton className="aisf-help-text-button">{tile.label}</DescriptionListTermHelpTextButton>
            </Tooltip>
          </DescriptionListTermHelpText>
          <DescriptionListDescription>
            <span className="aisf-stat-value">{tile.value}</span>{' '}
            <span className="aisf-muted">{tile.note}</span>
          </DescriptionListDescription>
        </DescriptionListGroup>
      ))}
    </DescriptionList>
  );
}

function yieldTiles(doc: FactoryDocument, t: Translate): MetricTile[] {
  const y = doc.yield;
  return [
    { label: t('fx.success'), value: pct(y.successRate), note: t('fx.success.note', { n: y.delivered, m: y.terminal }), help: t('fx.success.help') },
    { label: t('fx.fpy'), value: pct(y.firstPassYield), note: t('fx.fpy.note', { n: y.firstPass, m: y.terminal }), help: t('fx.fpy.help') },
    { label: t('fx.recovery'), value: pct(y.repairRecovery), note: t('fx.recovery.note', { n: y.repairedDelivered, m: y.repairedTerminal }), help: t('fx.recovery.help') },
    { label: t('fx.inprogress'), value: String(y.inProgress), note: t('fx.inprogress.note', { b: y.blocked, n: y.flows }), help: t('fx.inprogress.help') },
    ...(doc.outerLoop ? [{ label: t('fx.production'), value: String(y.inProduction || 0), note: productionNote(y, t), help: t('fx.production.help') }] : []),
    { label: t('fx.lead'), value: dur(doc.lots.leadP50Ms), note: doc.lots.count ? t('fx.lead.note', { p90: dur(doc.lots.leadP90Ms), n: doc.lots.count }) : t('fx.lead.none'), help: t('fx.lead.help') },
    { label: t('fx.andon'), value: String(doc.incidents.open), note: t('fx.andon.note', { n: doc.incidents.total }), help: t('fx.andon.help') }
  ];
}

export function FactoryPage({ doc, failed, t }: FactoryPageProps) {
  return (
    <PageSection>
      <div className="aisf-page-head">
        <Title headingLevel="h1">{t('fx.title')}</Title>
      </div>
      {failed && <Alert variant="warning" title={t('fx.error')} isInline className="aisf-alert" />}

      <Grid hasGutter>
        <GridItem span={12}>
          <StationTable stations={doc.stations} bottleneck={doc.bottleneck} t={t} />
        </GridItem>
        <GridItem xl={6} lg={12}>
          <FailureList failures={doc.failures} t={t} />
        </GridItem>
        <GridItem xl={6} lg={12}>
          <IncidentList incidents={doc.incidents} t={t} />
        </GridItem>
        <GridItem span={12}>
          <Card>
            <CardTitle component="h2">{t('fx.tiles')}</CardTitle>
            <CardBody>
              <MetricList tiles={yieldTiles(doc, t)} />
              {hasDoraData(doc.dora) && (
                <div className="aisf-tiles-group">
                  <h3 className="aisf-tiles-subtitle">{t('fx.dora.title')}</h3>
                  <MetricList tiles={doraTiles(doc.dora, t)} />
                </div>
              )}
            </CardBody>
          </Card>
        </GridItem>
        <GridItem span={12}>
          <EngineEfficiency doc={doc} t={t} renderTiles={(tiles) => <MetricList tiles={tiles} />} />
        </GridItem>
        <GridItem span={12}>
          <Card>
            <CardTitle component="h2">{t('fx.defs')}</CardTitle>
            <CardBody>
              <DefinitionsLegend t={t} />
              <ExpandableSection toggleText={t('fx.defs')} className="aisf-defs-details">
                <ul className="aisf-defs">
                  {['flow', 'outcome', 'rates', 'cause', 'stations', 'times', 'bottleneck', 'lots', 'dora', 'engine', 'incidents', 'window'].map((key) => (
                    <li key={key}>{t(`fx.def.${key}`)}</li>
                  ))}
                </ul>
              </ExpandableSection>
            </CardBody>
          </Card>
        </GridItem>
      </Grid>
    </PageSection>
  );
}
