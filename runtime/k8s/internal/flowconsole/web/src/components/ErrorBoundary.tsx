import { Component, type ErrorInfo, type ReactNode } from 'react';
import {
  Button,
  EmptyState,
  EmptyStateActions,
  EmptyStateBody,
  EmptyStateFooter,
  PageSection
} from '@patternfly/react-core';
import { ExclamationCircleIcon } from '@patternfly/react-icons';
import type { Translate } from '../i18n';

type Props = { t: Translate; resetKey?: unknown; children: ReactNode };
type State = { failed: boolean };

/**
 * Contains a rendering failure to the current page so an unexpected factory
 * payload never blanks the whole preview. The shell, navigation and the link
 * to the legacy console stay usable. App keys this boundary on the view so
 * navigating elsewhere retries rendering, and passes the factory document as
 * resetKey so the next poll retries too (a wall screen recovers by itself).
 */
export class ErrorBoundary extends Component<Props, State> {
  state: State = { failed: false };

  static getDerivedStateFromError(): State {
    return { failed: true };
  }

  componentDidUpdate(previous: Props) {
    if (this.state.failed && previous.resetKey !== this.props.resetKey) this.setState({ failed: false });
  }

  componentDidCatch(error: Error, info: ErrorInfo) {
    console.error('flow console page failed to render', error, info.componentStack);
  }

  render() {
    if (!this.state.failed) return this.props.children;
    const { t } = this.props;
    return (
      <PageSection>
        <EmptyState titleText={t('pf.error.title')} headingLevel="h1" icon={ExclamationCircleIcon} status="danger">
          <EmptyStateBody>{t('pf.error.body')}</EmptyStateBody>
          <EmptyStateFooter>
            <EmptyStateActions>
              <Button component="a" href="/" variant="primary">
                {t('pf.error.action')}
              </Button>
            </EmptyStateActions>
          </EmptyStateFooter>
        </EmptyState>
      </PageSection>
    );
  }
}
