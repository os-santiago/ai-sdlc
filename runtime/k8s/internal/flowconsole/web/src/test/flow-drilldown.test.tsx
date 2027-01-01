import { renderToStaticMarkup } from 'react-dom/server';
import { beforeAll, describe, expect, it, vi } from 'vitest';
import type { Translate } from '../i18n';
import type { FactoryFlow } from '../types';
import { flowPublished, issueURL, milestoneGaps, laneRoute, productionURL, pullsURL } from '../utils/factory';
import { flowLaneFromLocation } from '../utils/navigation';

vi.mock('@patternfly/react-core', async () => {
  const { createElement } = await import('react');
  const passthrough = (tag: string) => ({ children }: any) => createElement(tag, null, children);
  return {
    Alert: passthrough('div'),
    Button: ({ children, component: Component = 'button', ...props }: any) => createElement(Component, props, children),
    Card: passthrough('section'),
    CardBody: passthrough('div'),
    Label: passthrough('span'),
    PageSection: passthrough('section'),
    Title: ({ children, headingLevel = 'h1', ...props }: any) => createElement(headingLevel, props, children)
  };
});

import { FlowStepper } from '../pages/FlowDrillDownPage';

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

function flow(overrides: Partial<FactoryFlow>): FactoryFlow {
  return {
    lane: 'example-org/app#42',
    issue: 42,
    outcome: 'in-progress',
    category: 'in-progress',
    station: 'generation',
    attempts: 1,
    path: ['intake', 'generation'],
    decided: { id: 'event-1', time: '2026-12-01T10:00:00Z', stage: 'generation', kind: 'started' },
    first: '2026-12-01T09:00:00Z',
    last: '2026-12-01T10:00:00Z',
    milestones: [],
    progress: { reached: 2, total: 7, current: 'generating' },
    ...overrides
  };
}

describe('flow lane hash routing', () => {
  it('parses a per-flow hash into the lane the endpoint reads', () => {
    expect(flowLaneFromLocation('#/flow/example-org/app/42')).toBe('example-org/app#42');
    // laneRoute's output always parses back to its lane.
    expect(flowLaneFromLocation(laneRoute('os-santiago/quarkus-super-heroes#14')!)).toBe('os-santiago/quarkus-super-heroes#14');
  });

  it('rejects hashes that are not a valid per-flow route', () => {
    expect(flowLaneFromLocation('#flows')).toBeNull();
    expect(flowLaneFromLocation('#/flow/example-org/app/0')).toBeNull();
    expect(flowLaneFromLocation('#/flow/Example-Org/app/42')).toBeNull();
    expect(flowLaneFromLocation('#/flow/app/42')).toBeNull();
    expect(flowLaneFromLocation('')).toBeNull();
  });
});

describe('milestoneGaps', () => {
  it('measures from the previous timed reached milestone', () => {
    const gaps = milestoneGaps([
      { name: 'issue-received', state: 'reached', at: '2026-12-01T09:00:00Z' },
      { name: 'admitted', state: 'reached', at: '2026-12-01T09:05:00Z' },
      { name: 'generating', state: 'current' },
      { name: 'verified', state: 'failed', at: '2026-12-01T09:20:00Z' },
      { name: 'reviewed', state: 'pending' }
    ]);
    expect(gaps).toEqual([null, 5 * 60e3, null, 15 * 60e3, null]);
  });
});

describe('forge links', () => {
  it('builds issue and pulls links only from a valid repository and issue', () => {
    expect(issueURL('example-org/app', 42)).toBe('https://github.com/example-org/app/issues/42');
    expect(issueURL('example-org', 42)).toBeNull();
    expect(pullsURL('example-org/app', 42)).toContain('head%3Aai-sdlc%2Fissue-42-');
    expect(pullsURL('example-org/app', 0)).toBeNull();
  });

  it('accepts only the configured production URL grammar', () => {
    expect(productionURL('https://app.example.org:8443/sdlc')).toBe('https://app.example.org:8443/sdlc');
    expect(productionURL('javascript:alert(1)')).toBeNull();
    expect(productionURL(undefined)).toBeNull();
  });
});

describe('flowPublished', () => {
  it('sees publication in a reached milestone or a visited station', () => {
    expect(flowPublished(flow({ milestones: [{ name: 'pr-published', state: 'reached' }] }))).toBe(true);
    expect(flowPublished(flow({ path: ['publication'] }))).toBe(true);
    expect(flowPublished(flow({ milestones: [{ name: 'pr-published', state: 'failed' }] }))).toBe(false);
  });
});

describe('FlowStepper', () => {
  it('renders each milestone with its state, time, gap and diagnostic', () => {
    const html = renderToStaticMarkup(<FlowStepper t={en} flow={flow({
      milestones: [
        { name: 'issue-received', state: 'reached', at: '2026-12-01T09:00:00Z' },
        { name: 'admitted', state: 'reached', at: '2026-12-01T09:05:00Z' },
        { name: 'generating', state: 'current', attempt: 2 },
        { name: 'verified', state: 'failed', at: '2026-12-01T09:20:00Z', diagnostic: 'flake-fetch' },
        { name: 'reviewed', state: 'blocked', diagnostic: 'quarantined' },
        { name: 'pr-published', state: 'pending' }
      ]
    })} />);
    expect(html).toContain('aisf-step-reached');
    expect(html).toContain('aisf-step-blocked');
    expect(html).toContain('aria-current="step"');
    expect(html).toContain('Generating');
    expect(html).toContain('+5 min');
    expect(html).toContain('+15 min');
    expect(html).toContain('flake-fetch');
    expect(html).toContain('attempt 2');
    expect(html).not.toContain('external review round');
  });

  it('marks a reached milestone without a time as inferred', () => {
    const html = renderToStaticMarkup(<FlowStepper t={en} flow={flow({
      milestones: [{ name: 'issue-received', state: 'reached' }]
    })} />);
    expect(html).toContain('reached (its event is outside the window)');
  });
});
