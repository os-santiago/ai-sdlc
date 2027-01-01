import { beforeAll, describe, expect, it, vi } from 'vitest';
import type { Translate } from '../i18n';

vi.mock('@patternfly/react-core', () => ({}));
vi.mock('@patternfly/react-icons', () => ({}));

let en: Translate;
let sourceLabel: typeof import('../components/AppShell').sourceLabel;

beforeAll(async () => {
  (globalThis as any).window = (globalThis as any).window || {};
  // @ts-expect-error the shared legacy tables are a non-module browser script.
  await import('../../../ui/i18n.js');
  const tables = (globalThis as any).window.FLOW_I18N as Record<string, Record<string, string>>;
  en = (key, vars) => {
    let value = tables.en[key] || key;
    if (vars) value = value.replace(/\{(\w+)\}/g, (match, name) => vars[name] !== undefined ? String(vars[name]) : match);
    return value;
  };
  ({ sourceLabel } = await import('../components/AppShell'));
});

describe('source indicator', () => {
  it('keeps the partial and truncated notices of a healthy read', () => {
    expect(sourceLabel(en, { healthy: true, problem: 'journal-partial' }, false).text).toBe(en('src.live', { source: en('src.journal') }) + en('src.partial'));
    expect(sourceLabel(en, { healthy: true, problem: 'window-truncated' }, false).text).toBe(en('src.live', { source: en('src.journal') }) + en('src.truncated'));
    expect(sourceLabel(en, { healthy: true }, false).text).toBe(en('src.live', { source: en('src.journal') }));
  });

  it('drops to the offline state when connectivity is lost', () => {
    expect(sourceLabel(en, { healthy: true }, true)).toEqual({ color: 'red', text: en('src.offline') });
    expect(sourceLabel(en, { healthy: true }, false, false)).toEqual({ color: 'red', text: en('src.offline') });
  });

  it('translates an unhealthy source instead of showing the problem key', () => {
    expect(sourceLabel(en, { healthy: false, problem: 'journal-connecting' }, false)).toEqual({ color: 'red', text: en('src.connecting', { source: en('src.journal') }) });
    const other = sourceLabel(en, { healthy: false, problem: 'journal-unreadable' }, false);
    expect(other.text).toBe(en('src.unavailable', { source: en('src.journal') }));
    expect(other.text).not.toContain('journal-unreadable');
  });
});
