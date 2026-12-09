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
import { useEffect, useState } from 'react';
import { fetchSnapshotStatus } from '../api/client';
import type { Language, Translate } from '../i18n';
import type { ConsoleStatus } from '../types';

export type ConsoleView = 'overview' | 'flows' | 'factory' | 'timeline';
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
  const [status, setStatus] = useState<ConsoleStatus | null>(null);
  const [failed, setFailed] = useState(false);

  useEffect(() => {
    let stopped = false;
    let timer = 0;
    const load = async () => {
      try {
        const next = await fetchSnapshotStatus();
        if (stopped) return;
        setStatus(next);
        setFailed(false);
      } catch {
        if (!stopped) setFailed(true);
      } finally {
        if (!stopped) timer = window.setTimeout(load, 10000);
      }
    };
    load();
    return () => {
      stopped = true;
      window.clearTimeout(timer);
    };
  }, []);

  return { status, failed };
}

function sourceLabel(t: Translate, status: ConsoleStatus | null, failed: boolean) {
  if (failed) return { color: 'red' as const, text: t('src.unavailable', { source: t('src.journal') }) };
  if (!status) return { color: 'grey' as const, text: '…' };
  if (status.healthy === false) return { color: 'red' as const, text: status.problem || t('src.connecting', { source: t('src.journal') }) };
  const source = status.source === 'fixture' ? t('src.fixture') : t('src.journal');
  return { color: 'green' as const, text: t('src.live', { source }) };
}

const VIEWS: ConsoleView[] = ['overview', 'flows', 'factory', 'timeline'];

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
      skipToContent={<SkipToContent href="#main-content">{t('skip.content')}</SkipToContent>}
      mainContainerId="main-content"
      isContentFilled
    >
      <PageSection type="tabs" padding={{ default: 'noPadding' }}>
        <Tabs
          activeKey={view}
          onSelect={(_event, key) => onViewChange(key as ConsoleView)}
          aria-label={t('view.aria')}
          inset={{ default: 'insetMd', xl: 'insetLg' }}
        >
          {VIEWS.map((name) => (
            <Tab key={name} eventKey={name} title={<TabTitleText>{t(`view.${name}`)}</TabTitleText>} />
          ))}
        </Tabs>
      </PageSection>
      {children}
    </Page>
  );
}
