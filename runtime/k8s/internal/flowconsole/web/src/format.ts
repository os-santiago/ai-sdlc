export const pad = (n: number) => String(n).padStart(2, '0');

function parseDate(iso: string): Date | null {
  const d = new Date(iso);
  return Number.isNaN(d.getTime()) ? null : d;
}

export function clock(iso: string): string {
  const d = parseDate(iso);
  return d ? `${pad(d.getHours())}:${pad(d.getMinutes())}` : '–';
}

export function day(iso: string): string {
  const d = parseDate(iso);
  return d ? `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())}` : '–';
}

export function stamp(iso: string): string {
  const d = parseDate(iso);
  return d ? `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())} ${pad(d.getHours())}:${pad(d.getMinutes())}` : '–';
}

export function pct(rate: number | null | undefined): string {
  return rate === null || rate === undefined || !isFinite(rate) ? '–' : `${Math.round(rate * 100)}%`;
}

export function dur(ms: number | null | undefined): string {
  if (ms === undefined || ms === null || !isFinite(ms)) return '–';
  if (ms < 1000) return `${Math.round(ms)} ms`;
  const s = ms / 1000;
  if (s < 60) return `${s < 10 ? s.toFixed(1) : Math.round(s)} s`;
  const m = Math.floor(s / 60);
  const rs = Math.round(s % 60);
  if (m < 60) return `${m} min${rs ? ` ${rs} s` : ''}`;
  const h = Math.floor(m / 60);
  return `${h} h ${m % 60} min`;
}

export const secs = (s: number | null | undefined) => (s === undefined || s === null ? null : s * 1000);

// shortStamp renders a compact, locale-aware "13 dic 20:10" / "Dec 13, 20:10"
// for the masthead window chip — much lighter than the full ISO-ish stamp.
export function shortStamp(iso: string, lang: string): string {
  const d = parseDate(iso);
  if (!d) return '–';
  return new Intl.DateTimeFormat(lang === 'es' ? 'es' : 'en', {
    day: 'numeric', month: 'short', hour: '2-digit', minute: '2-digit', hour12: false
  }).format(d);
}
