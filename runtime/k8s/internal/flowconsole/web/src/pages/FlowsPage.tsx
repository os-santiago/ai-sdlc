import { Alert, PageSection, Title } from '@patternfly/react-core';
import { FlowList } from '../components/factory/FlowList';
import type { Translate } from '../i18n';
import type { FactoryDocument } from '../types';
import { windowText } from './OverviewPage';

interface FlowsPageProps {
  doc: FactoryDocument;
  failed: boolean;
  t: Translate;
}

export function FlowsPage({ doc, failed, t }: FlowsPageProps) {
  return (
    <PageSection>
      <div className="aisf-page-head">
        <Title headingLevel="h1">{t('view.flows')}</Title>
        <p className="aisf-muted">{windowText(doc, t)}</p>
      </div>
      {failed && <Alert variant="warning" title={t('fx.error')} isInline className="aisf-alert" />}
      <FlowList flows={doc.flows} totalFlows={doc.yield.flows} t={t} />
    </PageSection>
  );
}
