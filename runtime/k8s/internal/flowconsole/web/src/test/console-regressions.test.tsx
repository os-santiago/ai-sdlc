import { renderToStaticMarkup } from 'react-dom/server';
import { beforeAll, describe, expect, it, vi } from 'vitest';
import { StationTable } from '../components/factory/StationTable';
import { AttentionCard } from '../components/overview/OverviewCards';
import type { Translate } from '../i18n';
import type { FactoryIncidents, FactoryStation } from '../types';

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
    EmptyState: ({ children, titleText, headingLevel = 'h1' }: any) => createElement('section', null, createElement(headingLevel, null, titleText), children),
    EmptyStateBody: passthrough('div'),
    Label: passthrough('span')
  };
});

vi.mock('@patternfly/react-icons', async () => {
  const { createElement } = await import('react');
  const icon = () => createElement('span', { 'aria-hidden': 'true' });
  return {
    CheckCircleIcon: icon,
    ExclamationCircleIcon: icon,
    ExclamationTriangleIcon: icon,
    RunningIcon: icon
  };
});

vi.mock('@patternfly/react-table', async () => {
  const { createElement } = await import('react');
  const passthrough = (tag: string) => ({ children }: any) => createElement(tag, null, children);
  return {
    Table: passthrough('table'),
    Tbody: passthrough('tbody'),
    Td: passthrough('td'),
    Th: passthrough('th'),
    Thead: passthrough('thead'),
    Tr: passthrough('tr')
  };
});

let en: Translate;

beforeAll(async () => {
  (globalThis as any).window = {};
  // @ts-expect-error the shared legacy tables are a non-module browser script.
  await import('../../../ui/i18n.js');
  const tables = ((globalThis as typeof globalThis & { window?: { FLOW_I18N?: Record<string, Record<string, string>> } }).window?.FLOW_I18N || {}) as Record<string, Record<string, string>>;
  en = (key, vars) => {
    let value = tables.en[key] || key;
    if (vars) value = value.replace(/\{(\w+)\}/g, (match, name) => vars[name] !== undefined ? String(vars[name]) : match);
    return value;
  };
});

function station(name: string, queueTotalMs: number, processingTotalMs: number): FactoryStation {
  return {
    station: name,
    work: name === 'generation' ? 'generative' : 'automated',
    measured: true,
    completed: 0,
    refused: 0,
    stopped: 0,
    wip: 0,
    waits: 0,
    waiting: 0,
    staleWaiting: 0,
    queueP50Ms: null,
    queueP90Ms: null,
    queueTotalMs,
    runs: 0,
    processingP50Ms: null,
    processingP90Ms: null,
    processingTotalMs
  };
}

describe('console regression rendering', () => {
  it('keeps a zero load share visible when total load exists', () => {
    const html = renderToStaticMarkup(
      <StationTable stations={[station('generation', 100, 0), station('merge', 0, 0)]} t={en} />
    );
    expect(html).toContain('100%');
    const mergeRow = html.match(/<tr>.*?<\/tr>/gs)?.find((row) => row.includes('Merge')) || '';
    const mergeCells = mergeRow.match(/<td>.*?<\/td>/gs) || [];
    expect(mergeCells.at(-1)).toContain('0%');
  });

  it('explains a real rollback failure during a drill in the overview', () => {
    const incidents: FactoryIncidents = {
      total: 1,
      open: 1,
      items: [{
        id: 'incident-1',
        time: '2026-12-01T09:00:00Z',
        lane: 'example/app#1',
        station: 'production-verify',
        kind: 'quarantined',
        diagnostic: 'recovery-failed',
        resolved: false,
        drillRollbackFailed: true
      }]
    };
    const html = renderToStaticMarkup(<AttentionCard incidents={incidents} t={en} />);
    expect(html).toContain('real failed rollback during a failure drill');
    expect(html).toContain('<h2>Needs attention');
  });

  it('uses a nested heading for an empty state inside a card', () => {
    const incidents: FactoryIncidents = { total: 0, open: 0, items: [] };
    const html = renderToStaticMarkup(<AttentionCard incidents={incidents} t={en} />);
    expect(html).toContain('<h3>No open incidents and no blocked work.</h3>');
  });
});
