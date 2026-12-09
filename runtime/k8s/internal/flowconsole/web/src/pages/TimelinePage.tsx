import {
  Button,
  EmptyState,
  EmptyStateActions,
  EmptyStateBody,
  EmptyStateFooter,
  PageSection
} from '@patternfly/react-core';
import { CubesIcon } from '@patternfly/react-icons';
import type { Translate } from '../i18n';

export function TimelinePage({ t }: { t: Translate }) {
  return (
    <PageSection>
      <EmptyState titleText={t('pf.migration.title')} headingLevel="h2" icon={CubesIcon} variant="lg">
        <EmptyStateBody>{t('pf.migration.body')}</EmptyStateBody>
        <EmptyStateFooter>
          <EmptyStateActions>
            <Button component="a" href="/?view=timeline" variant="primary">
              {t('pf.migration.action')}
            </Button>
          </EmptyStateActions>
        </EmptyStateFooter>
      </EmptyState>
    </PageSection>
  );
}
