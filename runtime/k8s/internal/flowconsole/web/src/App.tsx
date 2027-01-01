import { useEffect, useState } from 'react';
import { useFactory } from './api/useFactory';
import { AppShell, type ConsoleView, type Theme } from './components/AppShell';
import { ErrorBoundary } from './components/ErrorBoundary';
import { FactoryGate } from './components/FactoryGate';
import { initialLanguage, saveLanguage, translateFor, type Language } from './i18n';
import { FactoryPage } from './pages/FactoryPage';
import { FlowDrillDownPage } from './pages/FlowDrillDownPage';
import { FlowsPage } from './pages/FlowsPage';
import { OverviewPage } from './pages/OverviewPage';
import { TimelinePage } from './pages/TimelinePage';
import { consoleViewFromLocation, flowLaneFromLocation } from './utils/navigation';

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

function readView(): ConsoleView {
  return consoleViewFromLocation(window.location.hash, window.location.search);
}

function readFlowLane(): string | null {
  return flowLaneFromLocation(window.location.hash);
}

export default function App() {
  const [lang, setLang] = useState<Language>(initialLanguage);
  const [theme, setTheme] = useState<Theme>(initialTheme);
  const [view, setView] = useState<ConsoleView>(readView);
  // A #/flow/... hash opens the per-flow drill-down as a page state on top of
  // the view tabs, not as a tab: `view` keeps the tab it came from.
  const [flowLane, setFlowLane] = useState<string | null>(readFlowLane);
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
      if (window.location.hash === '#main-content') return;
      const lane = readFlowLane();
      setFlowLane(lane);
      if (!lane) setView(readView());
    };
    window.addEventListener('hashchange', onHashChange);
    return () => window.removeEventListener('hashchange', onHashChange);
  }, []);

  const selectView = (next: ConsoleView) => {
    setFlowLane(null);
    setView(next);
    const hash = `#${next}`;
    if (window.location.hash !== hash) window.history.pushState(null, '', hash);
  };

  const content = () => {
    if (flowLane) return <FlowDrillDownPage key={flowLane} lane={flowLane} t={t} />;
    if (view === 'timeline') return <TimelinePage t={t} theme={theme} />;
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
      windowInfo={doc?.window}
      theme={theme}
      view={view}
      onLanguageChange={setLang}
      onThemeChange={setTheme}
      onViewChange={selectView}
    >
      <ErrorBoundary key={flowLane ?? view} resetKey={doc} t={t}>{content()}</ErrorBoundary>
    </AppShell>
  );
}
