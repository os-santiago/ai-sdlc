import '../../ui/i18n.js';

export type Language = 'en' | 'es';
export type TranslationVars = Record<string, string | number>;
export type Translate = (key: string, vars?: TranslationVars) => string;

type Tables = Record<Language, Record<string, string>>;

declare global {
  interface Window {
    FLOW_I18N?: Tables;
  }
}

function tables(): Tables {
  if (typeof window !== 'undefined' && window.FLOW_I18N) return window.FLOW_I18N;
  return { en: {}, es: {} };
}

export function translateFor(lang: Language): Translate {
  return (key, vars) => {
    const all = tables();
    const table = all[lang] || all.en;
    let value = table[key] ?? all.en[key] ?? key;
    if (vars) value = value.replace(/\{(\w+)\}/g, (match, name) => (
      vars[name] !== undefined ? String(vars[name]) : match
    ));
    return value;
  };
}

export function initialLanguage(): Language {
  const query = new URLSearchParams(window.location.search).get('lang');
  if (query === 'es' || query === 'en') return query;
  try {
    const saved = window.localStorage.getItem('flow-console-lang');
    if (saved === 'es' || saved === 'en') return saved;
  } catch {
    // Storage is optional.
  }
  return window.navigator.language.toLowerCase().startsWith('es') ? 'es' : 'en';
}

export function saveLanguage(lang: Language) {
  try { window.localStorage.setItem('flow-console-lang', lang); } catch {
    // Storage is optional.
  }
}
