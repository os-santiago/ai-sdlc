import { renderToStaticMarkup } from 'react-dom/server';
import { beforeAll, describe, expect, it, vi } from 'vitest';
import { FlowDetail } from '../components/factory/FlowList';
import { StationTable } from '../components/factory/StationTable';
import { FactoryPage } from '../pages/FactoryPage';
import type { Translate } from '../i18n';
import type { FactoryDocument, FactoryFlow, FactoryStation } from '../types';

vi.mock('@patternfly/react-core', async () => {
  const { createElement } = await import('react');
  const passthrough = (tag: string) => ({ children }: any) => createElement(tag, null, children);
  return {
    Alert: passthrough('div'),
    Card: passthrough('section'),
    CardBody: passthrough('div'),
    CardTitle: ({ children, component: Component = 'div' }: any) => createElement(Component, null, children),
    DescriptionList: passthrough('dl'),
    DescriptionListDescription: passthrough('dd'),
    DescriptionListGroup: passthrough('div'),
    DescriptionListTerm: passthrough('dt'),
    DescriptionListTermHelpText: passthrough('dt'),
    DescriptionListTermHelpTextButton: ({ children, ...props }: any) => createElement('button', props, children),
    EmptyState: ({ children, titleText, headingLevel = 'h1' }: any) => createElement('section', null, createElement(headingLevel, null, titleText), children),
    EmptyStateBody: passthrough('div'),
    ExpandableSection: ({ children, toggleText, ...props }: any) => createElement('div', props, createElement('span', null, toggleText), children),
    Grid: passthrough('div'),
    GridItem: passthrough('div'),
    Label: passthrough('span'),
    PageSection: passthrough('section'),
    Title: ({ children, headingLevel = 'h1', ...props }: any) => createElement(headingLevel, props, children),
    Tooltip: passthrough('span')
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
let es: Translate;

beforeAll(async () => {
  (globalThis as any).window = (globalThis as any).window || {};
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

function station(overrides: Partial<FactoryStation>): FactoryStation {
  return {
    station: 'generation',
    work: 'generative',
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
    queueTotalMs: 0,
    runs: 0,
    processingP50Ms: null,
    processingP90Ms: null,
    processingTotalMs: 0,
    ...overrides
  };
}

function doc(overrides: Partial<FactoryDocument>): FactoryDocument {
  return {
    version: 'ai-sdlc.flow-factory/v1',
    window: { now: '2026-12-01T10:00:00Z', events: 0 },
    yield: {
      flows: 0, delivered: 0, failed: 0, inProgress: 0, blocked: 0, terminal: 0,
      firstPass: 0, repairedTerminal: 0, repairedDelivered: 0,
      successRate: null, firstPassYield: null, repairRecovery: null
    },
    failures: [],
    flows: [],
    stations: [],
    lots: { bucket: 'hour', buckets: [], deliveries: [], count: 0, leadP50Ms: null, leadP90Ms: null },
    incidents: { total: 0, open: 0, items: [] },
    dora: {
      windowDays: 0, deployments: 0, deploymentFrequency: null, productionChanges: 0,
      changeFailures: 0, pendingChanges: 0, changeFailureRate: null, restored: 0,
      openFailures: 0, mttrP50Seconds: null, mttrP90Seconds: null, leadChanges: 0,
      leadUnmeasured: 0, leadTimeForChangesP50Seconds: null, leadTimeForChangesP90Seconds: null
    },
    outerLoop: true,
    ...overrides
  };
}

describe('StationTable semantic colors', () => {
  it('marks the work class with the generative and automated chips', () => {
    const html = renderToStaticMarkup(
      <StationTable stations={[station({}), station({ station: 'merge', work: 'automated' })]} t={en} />
    );
    expect(html).toContain('aisf-work-chip aisf-work-chip-gen');
    expect(html).toContain('aisf-work-chip aisf-work-chip-auto');
    expect(html).toContain('Generative');
    expect(html).toContain('Automated');
  });

  it('colors queue time as waste and processing time as value', () => {
    const html = renderToStaticMarkup(
      <StationTable stations={[station({ waits: 2, queueP50Ms: 60e3, queueP90Ms: 120e3, runs: 3, processingP50Ms: 300e3, processingP90Ms: 600e3 })]} t={en} />
    );
    expect(html).toContain('aisf-time-queue');
    expect(html).toContain('aisf-time-processing');
  });

  it('keeps empty time cells neutral and marks non-zero stops as danger', () => {
    const html = renderToStaticMarkup(
      <StationTable stations={[station({ refused: 1, stopped: 2 })]} t={en} />
    );
    expect(html).toContain('aisf-count-danger');
    expect(html).toContain('>1 / 2<');
    const empty = renderToStaticMarkup(<StationTable stations={[station({})]} t={en} />);
    expect(empty).not.toContain('aisf-count-danger');
    expect(empty).not.toContain('aisf-time-queue');
    expect(empty).not.toContain('aisf-time-processing');
  });

  it('colors the share-of-time bar with the station work type', () => {
    const html = renderToStaticMarkup(
      <StationTable stations={[
        station({ queueTotalMs: 100 }),
        station({ station: 'merge', work: 'automated', processingTotalMs: 100 })
      ]} t={en} />
    );
    expect(html).toContain('aisf-share-bar aisf-share-bar-gen');
    expect(html).toContain('aisf-share-bar aisf-share-bar-auto');
  });
});

function flow(overrides: Partial<FactoryFlow> = {}): FactoryFlow {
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
    leadTimeMs: 3600e3,
    milestones: [
      { name: 'issue-received', state: 'reached', at: '2026-12-01T09:00:00Z' },
      { name: 'merged', state: 'reached', at: '2026-12-01T10:00:00Z' },
      { name: 'deployed', state: 'not-configured' }
    ],
    progress: { reached: 7, total: 7 },
    ...overrides
  };
}

describe('factory summary card', () => {
  it('renders the DORA tiles as a group inside the summary card when data exists', () => {
    const html = renderToStaticMarkup(<FactoryPage doc={doc({ dora: { ...doc({}).dora, deployments: 2, windowDays: 7 } })} failed={false} t={en} />);
    expect(html).toContain('Factory summary');
    expect(html).toContain('aisf-tiles-group');
    expect(html).toContain('aisf-tiles-subtitle');
    expect(html).toContain('Delivery to production (DORA)');
  });

  it('hides the DORA group when there is no delivery data', () => {
    const html = renderToStaticMarkup(<FactoryPage doc={doc({})} failed={false} t={en} />);
    expect(html).not.toContain('aisf-tiles-group');
  });
});

describe('FlowDetail expanded layout', () => {
  it('renders single-line term/value fields with the full text in titles', () => {
    const html = renderToStaticMarkup(<FlowDetail flow={flow()} t={en} />);
    expect(html).toContain('aisf-flow-detail');
    expect(html).toContain('aisf-detail-item');
    expect(html).toContain('aisf-detail-term');
    expect(html).toContain('aisf-detail-value');
    expect(html).toContain('Flow identifier');
    expect(html).toContain('title="example-org/app#42"');
    // Lead time renders as a one-line field of the grid.
    expect(html).toContain('Lead time');
    expect(html).toContain('lead time 1 h 0 min');
    // The route link and the deciding event are present.
    expect(html).toContain('href="#/flow/example-org/app/42"');
    expect(html).toContain('merge / completed');
  });

  it('keeps one milestone per line with the full text in the title', () => {
    const html = renderToStaticMarkup(<FlowDetail flow={flow()} t={en} />);
    expect(html).toContain('aisf-milestone-list');
    expect(html).toContain('Issue received');
    expect(html).not.toContain('deployed');
  });

  it('shows origin, trigger and repairs only when they apply', () => {
    const html = renderToStaticMarkup(<FlowDetail flow={flow({
      outcome: 'failed',
      station: 'verification',
      cause: 'unknown',
      trigger: { station: 'review', cause: 'reason-not-recorded' },
      repairOrigins: ['verification'],
      interruptions: 2
    })} t={en} />);
    expect(html).toContain('Origin and cause');
    expect(html).toContain('Repairing');
    expect(html).toContain('Repair children');
    expect(html).toContain('Earlier stops');
  });
});

describe('factory definitions legend', () => {
  it('renders the grouped visual legend with the semantic swatches', () => {
    const html = renderToStaticMarkup(<FactoryPage doc={doc({})} failed={false} t={en} />);
    expect(html).toContain('aisf-defs-grid');
    expect(html).toContain('Work types');
    expect(html).toContain('Time semantics');
    expect(html).toContain('Outcomes');
    expect(html).toContain('aisf-work-chip-gen');
    expect(html).toContain('aisf-work-chip-auto');
    expect(html).toContain('aisf-defs-swatch-processing');
    expect(html).toContain('aisf-defs-swatch-queue');
    // Outcome swatches reuse the outcome bar's own colors.
    expect(html).toContain('aisf-outcome-delivered');
    expect(html).toContain('aisf-outcome-failed');
    expect(html).toContain('aisf-outcome-inflight');
    expect(html).toContain('model calls and captured model output');
    // The detailed definitions stay as the expandable fine print.
    expect(html).toContain('aisf-defs');
    expect(html).toContain('Definitions');
  });

  it('translates the legend in Spanish', () => {
    const html = renderToStaticMarkup(<FactoryPage doc={doc({})} failed={false} t={es} />);
    expect(html).toContain('Tipos de trabajo');
    expect(html).toContain('llamadas al modelo y salida capturada');
    expect(html).not.toContain('fxdef.');
  });
});
