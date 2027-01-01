import { createElement } from 'react';
import { renderToStaticMarkup } from 'react-dom/server';
import { beforeAll, describe, expect, it, vi } from 'vitest';
import { ErrorBoundary } from '../components/ErrorBoundary';
import type { Translate } from '../i18n';
import { FactoryPage } from '../pages/FactoryPage';
import { FlowsPage } from '../pages/FlowsPage';
import { OverviewPage } from '../pages/OverviewPage';
import type { FactoryDocument } from '../types';
import battery29 from '../../../../../../../tools/evaluation/fixtures/eval-report/battery-29-partial-factory.json';
import battery35 from '../../../../../../../tools/evaluation/fixtures/eval-report/battery-35-factory.json';
import quarkusLive from '../../../../../../../tools/evaluation/fixtures/eval-report/quarkus-live-factory.json';
import quarkusLiveEngine from '../../../../../../../tools/evaluation/fixtures/eval-report/quarkus-live-engine-factory.json';

// Payloads produced by the Go factory builder; eval_report_fixture_test.go
// keeps them in step with /api/factory, so these tests fail when the server
// shape drifts away from what the PatternFly pages can render. The real
// PatternFly components are rendered, not mocks.
const fixtures: Record<string, unknown> = {
  'quarkus-live-factory.json': quarkusLive,
  'quarkus-live-engine-factory.json': quarkusLiveEngine,
  'battery-35-factory.json': battery35,
  'battery-29-partial-factory.json': battery29
};

function load(name: string): FactoryDocument {
  return structuredClone(fixtures[name]) as FactoryDocument;
}

let en: Translate;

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
});

const pages = [
  ['overview', OverviewPage],
  ['factory', FactoryPage],
  ['flows', FlowsPage]
] as const;

function render(doc: FactoryDocument, Page: (typeof pages)[number][1], failed = false): string {
  return renderToStaticMarkup(createElement(Page, { doc, failed, t: en }));
}

describe('PatternFly pages with Go-produced factory payloads', () => {
  for (const name of Object.keys(fixtures)) {
    for (const [view, Page] of pages) {
      it(`renders ${view} for ${name}`, () => {
        const doc = load(name);
        expect(doc.version).toBe('ai-sdlc.flow-factory/v1');
        const html = render(doc, Page);
        expect(html.length).toBeGreaterThan(200);
        expect(html).not.toMatch(/\bundefined\b|\bNaN\b|\[object Object\]/);
      });
    }
  }

  it('shows the engine efficiency panel from the Go payload, empty-safe without self-reports', () => {
    const html = render(load('quarkus-live-engine-factory.json'), FactoryPage);
    expect(html).toContain(en('fx.eng.title'));
    expect(html).toContain('1393000');
    expect(html).toContain('89 of 96 tool calls succeeded');
    expect(html).toContain(en('fx.eng.table'));
    const empty = render(load('battery-35-factory.json'), FactoryPage);
    expect(empty).toContain(en('fx.eng.none'));
    const unknown = load('battery-35-factory.json') as any;
    delete unknown.engine;
    expect(render(unknown, FactoryPage)).toContain(en('fx.eng.unknown'));
  });

  it('tolerates additive server fields and unknown enum values', () => {
    const doc = load('quarkus-live-factory.json') as any;
    doc.futureField = { nested: true };
    doc.stations = [
      ...doc.stations,
      { ...(doc.stations[0] || {}), station: 'station-from-the-future', state: 'state-from-the-future', extra: 1 }
    ];
    doc.flows = doc.flows.map((flow: any) => ({ ...flow, state: 'state-from-the-future', extra: [1] }));
    for (const [, Page] of pages) {
      expect(() => render(doc, Page, true)).not.toThrow();
    }
  });

  it('shows an unknown in-progress state by name, not as a translation key', () => {
    const doc = load('quarkus-live-factory.json') as any;
    doc.flows = doc.flows.map((flow: any) => ({ ...flow, outcome: 'in-progress', state: 'state-from-the-future' }));
    const html = render(doc, FlowsPage);
    expect(html).toContain('state-from-the-future');
    expect(html).not.toContain('fx.state.');
  });
});

describe('ErrorBoundary', () => {
  it('contains a page failure and offers the legacy console', () => {
    const spy = vi.spyOn(console, 'error').mockImplementation(() => undefined);
    const Broken = () => { throw new Error('boom'); };
    // Server rendering does not run error boundaries, so exercise the state
    // transition the browser renderer performs.
    const boundary = new ErrorBoundary({ t: en, children: createElement(Broken) });
    boundary.state = ErrorBoundary.getDerivedStateFromError();
    const html = renderToStaticMarkup(boundary.render() as any);
    expect(html).toContain(en('pf.error.title'));
    expect(html).toContain('href="/"');
    spy.mockRestore();
  });

  it('retries rendering when a new factory document arrives', () => {
    const first = {};
    const boundary = new ErrorBoundary({ t: en, resetKey: first, children: null });
    boundary.state = { failed: true };
    const setState = vi.fn();
    boundary.setState = setState as any;
    boundary.componentDidUpdate({ t: en, resetKey: first, children: null });
    expect(setState).not.toHaveBeenCalled();
    (boundary as any).props = { t: en, resetKey: {}, children: null };
    boundary.componentDidUpdate({ t: en, resetKey: first, children: null });
    expect(setState).toHaveBeenCalledWith({ failed: false });
  });
});
