import { useEffect, useState } from 'react';
import { useFactory } from './api/useFactory';
import { AppShell, type ConsoleView, type Theme } from './components/AppShell';
import { FactoryGate } from './components/FactoryGate';
import { initialLanguage, saveLanguage, translateFor, type Language } from './i18n';
import { FactoryPage } from './pages/FactoryPage';
import { FlowsPage } from './pages/FlowsPage';
import { OverviewPage } from './pages/OverviewPage';
import { TimelinePage } from './pages/TimelinePage';

function initialTheme(): Theme {
  const query = new URLSearchParams(window.location.search).get('theme');
  if (query === 'light' || query === 'dark') return query;
  try {
    const saved = window.localStorage.getItem('flow-console-theme');
    if (saved === 'light' || saved === 'dark') return saved;
  } catch {
    // Storage is optional.
  }
  return window.matchMedia('(prefers-color-scheme: light)').matches ? 'light' : 'dark';
}

const KNOWN_VIEWS: ConsoleView[] = ['overview', 'flows', 'factory', 'timeline'];

function readView(): ConsoleView {
  const hash = window.location.hash.replace(/^#/, '') as ConsoleView;
  if (KNOWN_VIEWS.includes(hash)) return hash;
  const query = new URLSearchParams(window.location.search).get('view') as ConsoleView;
  if (query && KNOWN_VIEWS.includes(query)) return query;
  return 'overview';
}

export default function App() {
  const [lang, setLang] = useState<Language>(initialLanguage);
  const [theme, setTheme] = useState<Theme>(initialTheme);
  const [view, setView] = useState<ConsoleView>(readView);
  const { doc, failed } = useFactory();
  const t = translateFor(lang);

  useEffect(() => {
    document.documentElement.lang = lang;
    saveLanguage(lang);
  }, [lang]);

  useEffect(() => {
    document.documentElement.classList.toggle('pf-v6-theme-dark', theme === 'dark');
    try { window.localStorage.setItem('flow-console-theme', theme); } catch {
      // Storage is optional.
    }
  }, [theme]);

  useEffect(() => {
    const onHashChange = () => {
      if (window.location.hash !== '#main-content') setView(readView());
    };
    window.addEventListener('hashchange', onHashChange);
    return () => window.removeEventListener('hashchange', onHashChange);
  }, []);

  const selectView = (next: ConsoleView) => {
    setView(next);
    const hash = `#${next}`;
    if (window.location.hash !== hash) window.history.pushState(null, '', hash);
  };

  const page = () => {
    if (view === 'timeline') return <TimelinePage t={t} />;
    return (
      <FactoryGate doc={doc} failed={failed} t={t}>
        {(factory) => {
          if (view === 'flows') return <FlowsPage doc={factory} failed={failed} t={t} />;
          if (view === 'factory') return <FactoryPage doc={factory} failed={failed} t={t} />;
          return <OverviewPage doc={factory} failed={failed} t={t} />;
        }}
      </FactoryGate>
    );
  };

  return (
    <AppShell
      t={t}
      lang={lang}
      theme={theme}
      view={view}
      onLanguageChange={setLang}
      onThemeChange={setTheme}
      onViewChange={selectView}
    >
      {page()}
    </AppShell>
  );
}
