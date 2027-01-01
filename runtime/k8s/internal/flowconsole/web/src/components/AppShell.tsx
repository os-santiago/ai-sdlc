import {
  Button,
  Label,
  Masthead,
  MastheadBrand,
  MastheadContent,
  MastheadMain,
  Page,
  PageSection,
  SkipToContent,
  Tab,
  Tabs,
  TabTitleText,
  Toolbar,
  ToolbarContent,
  ToolbarItem,
  Tooltip
} from '@patternfly/react-core';
import { MoonIcon, SunIcon } from '@patternfly/react-icons';
import type { ReactNode } from 'react';
import { fetchSnapshotStatus } from '../api/client';
import { usePolledResource } from '../api/usePolledResource';
import type { Language, Translate } from '../i18n';
import type { ConsoleStatus } from '../types';
import { CONSOLE_VIEWS, type ConsoleView } from '../utils/navigation';
import { focusMainContent } from '../utils/skipToContent';

export { CONSOLE_VIEWS } from '../utils/navigation';
export type { ConsoleView } from '../utils/navigation';
export type Theme = 'light' | 'dark';

interface AppShellProps {
  t: Translate;
  lang: Language;
  theme: Theme;
  view: ConsoleView;
  onLanguageChange(lang: Language): void;
  onThemeChange(theme: Theme): void;
  onViewChange(view: ConsoleView): void;
  children: ReactNode;
}

function useConsoleStatus() {
  const { data: status, failed } = usePolledResource(fetchSnapshotStatus);
  return { status, failed };
}

// sourceLabel mirrors the legacy console's source indicator (ui/app.js
// describeStatus): a known problem is translated, never shown as its key, and
// a healthy but partial or truncated read keeps its notice.
export function sourceLabel(t: Translate, status: ConsoleStatus | null, failed: boolean) {
  if (failed) return { color: 'red' as const, text: t('src.unavailable', { source: t('src.journal') }) };
  if (!status) return { color: 'grey' as const, text: '…' };
  const source = status.source === 'fixture' ? t('src.fixture') : t('src.journal');
  if (status.healthy === false) {
    const key = status.problem === 'journal-connecting' ? 'src.connecting' : 'src.unavailable';
    return { color: 'red' as const, text: t(key, { source }) };
  }
  const notice = status.problem === 'window-truncated' ? t('src.truncated') : status.problem === 'journal-partial' ? t('src.partial') : '';
  return { color: 'green' as const, text: t('src.live', { source }) + notice };
}

export function AppShell({ t, lang, theme, view, onLanguageChange, onThemeChange, onViewChange, children }: AppShellProps) {
  const { status, failed } = useConsoleStatus();
  const source = sourceLabel(t, status, failed);

  const masthead = (
    <Masthead>
      <MastheadMain>
        <MastheadBrand>AI-SDLC flow console</MastheadBrand>
      </MastheadMain>
      <MastheadContent>
        <Toolbar id="console-toolbar" isFullHeight>
          <ToolbarContent>
            <ToolbarItem align={{ default: 'alignEnd' }}>
              <Label color={source.color} isCompact>{source.text}</Label>
            </ToolbarItem>
            <ToolbarItem>
              <Button
                variant="plain"
                aria-label={lang === 'en' ? t('lang.toggle') : 'English'}
                onClick={() => onLanguageChange(lang === 'en' ? 'es' : 'en')}
              >
                {lang === 'en' ? 'ES' : 'EN'}
              </Button>
            </ToolbarItem>
            <ToolbarItem>
              <Tooltip content={theme === 'dark' ? t('theme.light') : t('theme.dark')}>
                <Button
                  variant="plain"
                  aria-label={theme === 'dark' ? t('theme.light') : t('theme.dark')}
                  icon={theme === 'dark' ? <SunIcon /> : <MoonIcon />}
                  onClick={() => onThemeChange(theme === 'dark' ? 'light' : 'dark')}
                />
              </Tooltip>
            </ToolbarItem>
          </ToolbarContent>
        </Toolbar>
      </MastheadContent>
    </Masthead>
  );

  return (
    <Page
      masthead={masthead}
      skipToContent={<SkipToContent href="#main-content" onClick={focusMainContent}>{t('skip.content')}</SkipToContent>}
      mainContainerId="main-content"
      mainTabIndex={-1}
      isContentFilled
    >
      <PageSection type="tabs" padding={{ default: 'noPadding' }}>
        <Tabs
          activeKey={view}
          onSelect={(_event, key) => onViewChange(key as ConsoleView)}
          aria-label={t('view.aria')}
          inset={{ default: 'insetMd', xl: 'insetLg' }}
        >
          {CONSOLE_VIEWS.map((name) => (
            <Tab key={name} eventKey={name} tabContentId="main-content" title={<TabTitleText>{t(`view.${name}`)}</TabTitleText>} />
          ))}
        </Tabs>
      </PageSection>
      {children}
    </Page>
  );
}
