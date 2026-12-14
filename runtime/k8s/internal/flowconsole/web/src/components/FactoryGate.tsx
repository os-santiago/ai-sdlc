import { Alert, Bullseye, PageSection, Spinner } from '@patternfly/react-core';
import type { ReactNode } from 'react';
import type { Translate } from '../i18n';
import type { FactoryDocument } from '../types';

interface FactoryGateProps {
  doc: FactoryDocument | null;
  failed: boolean;
  t: Translate;
  children(doc: FactoryDocument): ReactNode;
}

export function FactoryGate({ doc, failed, t, children }: FactoryGateProps) {
  if (!doc) {
    return (
      <PageSection isFilled>
        {failed ? <Alert variant="danger" title={t('fx.error.initial')} isInline /> : (
          <Bullseye className="aisf-loading"><Spinner aria-label={t('fx.loading')} /></Bullseye>
        )}
      </PageSection>
    );
  }
  return <>{children(doc)}</>;
}
