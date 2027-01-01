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
import { windowText } from './OverviewPage';

interface FactoryPageProps {
  doc: FactoryDocument;
  failed: boolean;
  t: Translate;
}

function MetricList({ tiles }: { tiles: MetricTile[] }) {
  return (
    <DescriptionList isCompact columnModifier={{ default: '1Col', lg: '2Col' }}>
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
        <p className="aisf-muted">{windowText(doc, t)}</p>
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
            </CardBody>
          </Card>
        </GridItem>
        {hasDoraData(doc.dora) && (
          <GridItem span={12}>
            <Card>
              <CardTitle component="h2">{t('fx.dora.title')}</CardTitle>
              <CardBody>
                <MetricList tiles={doraTiles(doc.dora, t)} />
              </CardBody>
            </Card>
          </GridItem>
        )}
        <GridItem span={12}>
          <EngineEfficiency doc={doc} t={t} renderTiles={(tiles) => <MetricList tiles={tiles} />} />
        </GridItem>
        <GridItem span={12}>
          <Card>
            <CardBody>
              <ExpandableSection toggleText={t('fx.defs')}>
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
