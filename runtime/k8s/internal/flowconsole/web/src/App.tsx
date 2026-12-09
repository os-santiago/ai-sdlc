import { useEffect, useState } from 'react';
import { AppShell, type ConsoleView, type Theme } from './components/AppShell';
import { initialLanguage, saveLanguage, translateFor, type Language } from './i18n';
import { FactoryPage } from './pages/FactoryPage';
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

function readView(): ConsoleView {
  if (window.location.hash === '#timeline') return 'timeline';
  if (window.location.hash === '#factory') return 'factory';
  return new URLSearchParams(window.location.search).get('view') === 'timeline' ? 'timeline' : 'factory';
}

export default function App() {
  const [lang, setLang] = useState<Language>(initialLanguage);
  const [theme, setTheme] = useState<Theme>(initialTheme);
  const [view, setView] = useState<ConsoleView>(readView);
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
      if (window.location.hash === '#factory' || window.location.hash === '#timeline') setView(readView());
    };
    window.addEventListener('hashchange', onHashChange);
    return () => window.removeEventListener('hashchange', onHashChange);
  }, []);

  const selectView = (next: ConsoleView) => {
    setView(next);
    const hash = `#${next}`;
    if (window.location.hash !== hash) window.history.pushState(null, '', hash);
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
      {view === 'factory' ? <FactoryPage t={t} /> : <TimelinePage t={t} />}
    </AppShell>
  );
}
