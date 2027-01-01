import {
  Alert,
  Grid,
  GridItem,
  PageSection,
  Title
} from '@patternfly/react-core';
import { DeliveriesTable } from '../components/factory/DeliveriesTable';
import { LotsChart } from '../components/factory/LotsChart';
import {
  AttentionCard,
  InventoryCard,
  PerformanceCard,
  StatusCard
} from '../components/overview/OverviewCards';
import type { Translate } from '../i18n';
import type { FactoryDocument } from '../types';

interface OverviewPageProps {
  doc: FactoryDocument;
  failed: boolean;
  t: Translate;
}

export function OverviewPage({ doc, failed, t }: OverviewPageProps) {
  return (
    <PageSection>
      <div className="aisf-page-head">
        <Title headingLevel="h1">{t('view.overview')}</Title>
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
        <GridItem span={12}>
          <DeliveriesTable lots={doc.lots} t={t} />
        </GridItem>
      </Grid>
    </PageSection>
  );
}
