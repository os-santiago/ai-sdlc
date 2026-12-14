import { renderToStaticMarkup } from 'react-dom/server';
import { beforeAll, describe, expect, it, vi } from 'vitest';
import { FlowList } from '../components/factory/FlowList';
import type { Translate } from '../i18n';
import type { FactoryFlow } from '../types';

vi.mock('@patternfly/react-core', async () => {
  const { createElement } = await import('react');
  const passthrough = (tag: string) => ({ children }: any) => createElement(tag, null, children);
  return {
    Card: passthrough('section'),
    CardBody: passthrough('div'),
    CardTitle: ({ children, component: Component = 'div' }: any) => createElement(Component, null, children),
    DescriptionList: passthrough('dl'),
    DescriptionListDescription: passthrough('dd'),
    DescriptionListGroup: passthrough('div'),
    DescriptionListTerm: passthrough('dt'),
    Label: passthrough('span')
  };
});

vi.mock('@patternfly/react-table', async () => {
  const { createElement } = await import('react');
  const passthrough = (tag: string) => ({ children }: any) => createElement(tag, null, children);
  return {
    CollapseColumn: ({ children, isOpen, onToggle, variant, ...props }: any) => createElement('button', { ...props, 'aria-expanded': isOpen }, children),
    ExpandableRowContent: passthrough('div'),
    Table: passthrough('table'),
    Tbody: passthrough('tbody'),
    Td: passthrough('td'),
    Th: passthrough('th'),
    Thead: passthrough('thead'),
    Tr: passthrough('tr')
  };
});

let en: Translate;
let es: Translate;

beforeAll(async () => {
  (globalThis as any).window = {};
  // @ts-expect-error the shared legacy tables are a non-module browser script.
  await import('../../../ui/i18n.js');
  const tables = ((globalThis as typeof globalThis & { window?: { FLOW_I18N?: Record<string, Record<string, string>> } }).window?.FLOW_I18N || {}) as Record<string, Record<string, string>>;
  const translate = (lang: 'en' | 'es'): Translate => (key, vars) => {
    let value = tables[lang][key] || key;
    if (vars) value = value.replace(/\{(\w+)\}/g, (match, name) => vars[name] !== undefined ? String(vars[name]) : match);
    return value;
  };
  en = translate('en');
  es = translate('es');
});

function flow(): FactoryFlow {
  return {
    lane: 'example-org/app#42',
    issue: 42,
    outcome: 'delivered',
    category: 'delivered',
    station: 'merge',
    attempts: 1,
    path: ['intake', 'generation', 'merge'],
    decided: {
      id: 'event-1',
      time: '2026-12-01T10:00:00Z',
      stage: 'merge',
      kind: 'completed'
    },
    first: '2026-12-01T09:00:00Z',
    last: '2026-12-01T10:00:00Z',
    milestones: [],
    progress: { reached: 7, total: 7 }
  };
}

describe('FlowList accessibility', () => {
  it('labels each expansion toggle with the flow identity in the active language', () => {
    const english = renderToStaticMarkup(<FlowList flows={[flow()]} totalFlows={1} t={en} />);
    expect(english).toContain('aria-label="Expand flow example-org/app#42"');
    expect(english).not.toContain('aria-label="Details"');
    const spanish = renderToStaticMarkup(<FlowList flows={[flow()]} totalFlows={1} t={es} />);
    expect(spanish).toContain('aria-label="Expandir flujo example-org/app#42"');
  });
});
