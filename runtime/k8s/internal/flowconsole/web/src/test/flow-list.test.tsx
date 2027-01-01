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
    Label: ({ children, color }: any) => createElement('span', { 'data-color': color }, children)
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

function refused(): FactoryFlow {
  return {
    ...flow(),
    outcome: 'failed',
    category: 'review-refused',
    station: 'review',
    cause: 'request-changes',
    path: ['intake', 'generation', 'verification', 'review'],
    decided: { id: 'event-9', time: '2026-12-01T10:00:00Z', stage: 'review', step: 'verdict', kind: 'failed', diagnostic: 'request-changes' },
    reviewFindings: {
      criteria: [1, 3],
      findings: [
        { category: 'criterion-unmet', severity: 'blocking' },
        { category: 'missing-test', severity: 'major' },
        { category: 'other', severity: 'minor' }
      ],
      more: true
    }
  };
}

describe('FlowList review findings', () => {
  it('lists the failed criteria and a category and severity chip per finding', () => {
    const html = renderToStaticMarkup(<FlowList flows={[refused()]} totalFlows={1} t={en} />);
    expect(html).toContain('<dt class="aisf-detail-term">Review findings</dt>');
    expect(html).toContain('Failed acceptance criteria: 1, 3');
    expect(html).toContain('<span data-color="red">Criterion not met · blocking</span>');
    expect(html).toContain('<span data-color="orange">Missing test · major</span>');
    expect(html).toContain('<span data-color="grey">Other · minor</span>');
    expect(html).toContain('More findings were recorded than shown.');
    const spanish = renderToStaticMarkup(<FlowList flows={[refused()]} totalFlows={1} t={es} />);
    expect(spanish).toContain('<dt class="aisf-detail-term">Hallazgos de la revisión</dt>');
    expect(spanish).toContain('Criterios de aceptación fallidos: 1, 3');
    expect(spanish).toContain('Falta una prueba · mayor');
  });

  it('says when no criterion was named and shows nothing for a flow without findings', () => {
    const none = refused();
    none.reviewFindings = { criteria: [], findings: [{ category: 'regression', severity: 'blocking' }] };
    const html = renderToStaticMarkup(<FlowList flows={[none]} totalFlows={1} t={en} />);
    expect(html).toContain('No acceptance criterion named');
    expect(html).toContain('Regression · blocking');
    expect(html).not.toContain('More findings were recorded');
    const plain = renderToStaticMarkup(<FlowList flows={[flow()]} totalFlows={1} t={en} />);
    expect(plain).not.toContain('Review findings');
  });

  it('never renders a value outside the closed sets', () => {
    const odd = refused();
    odd.reviewFindings = { criteria: [2], findings: [{ category: '<b>free text</b>', severity: 'blocking' }, { category: 'defect', severity: 'urgent' }] };
    const html = renderToStaticMarkup(<FlowList flows={[odd]} totalFlows={1} t={en} />);
    expect(html).toContain('Failed acceptance criteria: 2');
    expect(html).not.toContain('free text');
    expect(html).not.toContain('urgent');
  });
});

describe('FlowList production state (#1580)', () => {
  it('tells a merge stopped after the merge from one in production', () => {
    const stopped = { ...flow(), lane: 'example-org/app#13', issue: 13, production: 'delivery-stopped' };
    const live = { ...flow(), production: 'delivered-to-production' };
    const delivering = { ...flow(), lane: 'example-org/app#7', issue: 7, production: 'delivery-in-progress' };
    const html = renderToStaticMarkup(<FlowList flows={[stopped, live, delivering, flow()]} totalFlows={4} t={en} />);
    expect(html).toContain('<span data-color="red">merged · delivery stopped</span>');
    expect(html).toContain('<span data-color="green">in production</span>');
    expect(html).toContain('<span data-color="blue">merged · delivering</span>');
    expect(html).toContain('<span data-color="green">delivered</span>');
    const spanish = renderToStaticMarkup(<FlowList flows={[stopped]} totalFlows={1} t={es} />);
    expect(spanish).toContain('fusionado · entrega detenida');
  });
});
