import {
  Alert,
  Grid,
  GridItem,
  PageSection,
  Title
} from '@patternfly/react-core';
import { LotsChart } from '../components/factory/LotsChart';
import {
  AttentionCard,
  InventoryCard,
  PerformanceCard,
  StatusCard
} from '../components/overview/OverviewCards';
import { stamp } from '../format';
import type { Translate } from '../i18n';
import type { FactoryDocument } from '../types';

interface OverviewPageProps {
  doc: FactoryDocument;
  failed: boolean;
  t: Translate;
}

export function windowText(doc: FactoryDocument, t: Translate): string {
  const w = doc.window;
  let text = w.from ? t('fx.window', { from: stamp(w.from), to: stamp(w.to || w.now), n: w.events }) : t('fx.window.empty');
  if (w.span) text += t('fx.window.span', { span: w.span });
  text += t('fx.window.read', { t: stamp(w.now) });
  if (w.truncated) text += t('fx.window.truncated');
  return text;
}

export function OverviewPage({ doc, failed, t }: OverviewPageProps) {
  return (
    <PageSection>
      <div className="aisf-page-head">
        <Title headingLevel="h1">{t('view.overview')}</Title>
        <p className="aisf-muted">{windowText(doc, t)}</p>
      </div>
      {failed && <Alert variant="warning" title={t('fx.error')} isInline className="aisf-alert" />}

      <Grid hasGutter>
        <GridItem xl={4} md={6} sm={12}>
          <StatusCard doc={doc} t={t} />
        </GridItem>
        <GridItem xl={4} md={6} sm={12}>
          <InventoryCard doc={doc} t={t} />
        </GridItem>
        <GridItem xl={4} md={12}>
          <PerformanceCard doc={doc} t={t} />
        </GridItem>
        <GridItem xl={7} md={12}>
          <AttentionCard incidents={doc.incidents} t={t} />
        </GridItem>
        <GridItem xl={5} md={12}>
          <LotsChart lots={doc.lots} t={t} />
        </GridItem>
      </Grid>
    </PageSection>
  );
}
