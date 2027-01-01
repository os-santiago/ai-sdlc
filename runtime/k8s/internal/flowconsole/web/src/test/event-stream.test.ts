import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { FlowSnapshot, SnapshotElement } from '../types';

// No DOM renderer is available in this suite: the hook runs against a
// synchronous stand-in for React's state/effect slots, and effects are run
// once by hand at "mount".
const hooks = vi.hoisted(() => ({
  slots: [] as unknown[],
  index: 0,
  effects: [] as Array<() => unknown>
}));

vi.mock('react', async (importOriginal) => {
  const actual = await importOriginal<typeof import('react')>();
  return {
    ...actual,
    useState: (init: unknown) => {
      const i = hooks.index++;
      if (i >= hooks.slots.length) {
        hooks.slots[i] = typeof init === 'function' ? (init as () => unknown)() : init;
      }
      const set = (value: unknown) => {
        hooks.slots[i] = typeof value === 'function'
          ? (value as (prev: unknown) => unknown)(hooks.slots[i])
          : value;
      };
      return [hooks.slots[i], set];
    },
    useRef: (init: unknown) => {
      const i = hooks.index++;
      if (i >= hooks.slots.length) hooks.slots[i] = { current: init };
      return hooks.slots[i];
    },
    useEffect: (fn: () => unknown) => {
      hooks.effects.push(fn);
    }
  };
});

import { useEventStream } from '../api/useEventStream';

type FakeMessage = { data: string; lastEventId: string };

class FakeEventSource {
  static readonly CONNECTING = 0;
  static readonly OPEN = 1;
  static readonly CLOSED = 2;
  static instances: FakeEventSource[] = [];

  readonly url: string;
  readyState = FakeEventSource.CONNECTING;
  closed = false;
  private listeners = new Map<string, Array<(event: FakeMessage) => void>>();

  constructor(url: string) {
    this.url = url;
    FakeEventSource.instances.push(this);
  }

  addEventListener(type: string, listener: (event: FakeMessage) => void) {
    const list = this.listeners.get(type) || [];
    list.push(listener);
    this.listeners.set(type, list);
  }

  close() {
    this.closed = true;
    this.readyState = FakeEventSource.CLOSED;
  }

  emit(type: string, payload?: unknown, lastEventId = '') {
    const data = typeof payload === 'string' ? payload : payload === undefined ? '' : JSON.stringify(payload);
    for (const listener of this.listeners.get(type) || []) listener({ data, lastEventId });
  }
}

function element(cursor: number): SnapshotElement {
  return {
    cursor,
    event: {
      version: 'ai-sdlc.flow-event/v3',
      id: `ev-${cursor}`,
      time: '2026-03-02T10:00:00Z',
      component: 'intake',
      stage: 'intake',
      kind: 'received'
    }
  };
}

function snapshot(events: SnapshotElement[], next: number, more: boolean): FlowSnapshot {
  return {
    version: 'ai-sdlc.flow-snapshot/v2',
    cursor: next,
    next,
    more,
    status: { source: 'journal', healthy: true },
    events
  };
}

const frameQueue: FrameRequestCallback[] = [];
const runFrames = () => {
  for (const cb of frameQueue.splice(0)) cb(0);
};

let fetchMock: ReturnType<typeof vi.fn>;

const render = (): ReturnType<typeof useEventStream> => {
  hooks.index = 0;
  return useEventStream();
};

function mount() {
  const result = render();
  // Effects are mount-only ([] deps): run them once and keep their cleanups.
  const cleanups = hooks.effects.splice(0).map((fn) => fn())
    .filter((c): c is () => void => typeof c === 'function');
  return { result, unmount: () => cleanups.forEach((c) => c()) };
}

describe('useEventStream', () => {
  beforeEach(() => {
    hooks.slots = [];
    hooks.index = 0;
    hooks.effects = [];
    frameQueue.length = 0;
    FakeEventSource.instances = [];
    vi.stubGlobal('EventSource', FakeEventSource);
    vi.stubGlobal('requestAnimationFrame', (cb: FrameRequestCallback) => frameQueue.push(cb));
    vi.stubGlobal('cancelAnimationFrame', (id: number) => {
      frameQueue[id - 1] = () => {};
    });
    fetchMock = vi.fn();
    vi.stubGlobal('fetch', fetchMock);
  });

  afterEach(() => {
    vi.unstubAllGlobals();
    vi.useRealTimers();
  });

  it('connects to /events and renders the replay once ready', () => {
    mount();
    const stream = FakeEventSource.instances[0];
    expect(stream.url).toBe('/events');

    stream.emit('open');
    expect(render().live).toBe(true);

    stream.emit('flows', [element(1), element(2)], '2');
    // The replay buffers: nothing renders before "ready".
    expect(render().elements).toEqual([]);
    expect(render().ready).toBe(false);

    stream.emit('ready', { cursor: 2 });
    const state = render();
    expect(state.ready).toBe(true);
    expect(state.live).toBe(true);
    expect(state.elements.map((e) => e.cursor)).toEqual([1, 2]);
  });

  it('deduplicates overlapping replay batches by cursor', () => {
    mount();
    const stream = FakeEventSource.instances[0];
    stream.emit('flows', [element(1), element(2), element(3)], '3');
    stream.emit('flows', [element(3), element(4)], '4'); // overlap on resume
    stream.emit('ready', { cursor: 4 });
    expect(render().elements.map((e) => e.cursor)).toEqual([1, 2, 3, 4]);
  });

  it('flushes live batches in cursor order, once per frame', () => {
    mount();
    const stream = FakeEventSource.instances[0];
    stream.emit('ready', { cursor: 0 });

    stream.emit('flows', [element(2), element(1)], '2');
    stream.emit('flows', [element(4), element(3)], '4');
    // Two messages, one scheduled commit.
    expect(frameQueue).toHaveLength(1);
    expect(render().elements).toEqual([]);

    runFrames();
    expect(render().elements.map((e) => e.cursor)).toEqual([1, 2, 3, 4]);
  });

  it('exposes status events', () => {
    mount();
    const stream = FakeEventSource.instances[0];
    stream.emit('status', { source: 'journal', healthy: true, observedAt: '2026-03-02T10:00:00Z' });
    expect(render().status).toEqual({
      source: 'journal',
      healthy: true,
      observedAt: '2026-03-02T10:00:00Z'
    });
  });

  it('clears the view and re-reads the retained history after a gap', async () => {
    mount();
    const stream = FakeEventSource.instances[0];
    stream.emit('flows', [element(1), element(2), element(3)], '3');
    stream.emit('ready', { cursor: 3 });
    runFrames();

    fetchMock.mockImplementation((input: RequestInfo | URL) => {
      const since = Number(new URL(String(input), 'http://test').searchParams.get('since') || '0');
      const doc = since === 0
        ? snapshot([element(1), element(4)], 4, true)
        : snapshot([element(5), element(6)], 6, false);
      return Promise.resolve({ ok: true, json: () => Promise.resolve(doc) } as unknown as Response);
    });

    stream.emit('gap', { after: 3 });
    // The incomplete view drops immediately and the resync is counted.
    expect(render().gapCount).toBe(1);
    expect(render().elements).toEqual([]);

    await vi.waitFor(() => {
      expect(render().elements.map((e) => e.cursor)).toEqual([1, 4, 5, 6]);
    });
    expect(fetchMock).toHaveBeenCalledTimes(2);
    expect(String(fetchMock.mock.calls[0][0])).toBe('/api/snapshot?since=0&limit=5000');
    expect(String(fetchMock.mock.calls[1][0])).toBe('/api/snapshot?since=4&limit=5000');
    expect(render().status).toMatchObject({ source: 'journal', healthy: true });
    expect(render().ready).toBe(true);
  });

  it('reconnects a refused stream by hand after the last cursor', () => {
    vi.useFakeTimers();
    mount();
    const stream = FakeEventSource.instances[0];
    stream.emit('flows', [element(1), element(2)], '2');
    stream.emit('ready', { cursor: 5 });

    stream.readyState = FakeEventSource.CLOSED;
    stream.emit('error');
    expect(render().live).toBe(false);
    expect(stream.closed).toBe(true);

    vi.advanceTimersByTime(1000);
    expect(FakeEventSource.instances).toHaveLength(2);
    expect(FakeEventSource.instances[1].url).toBe('/events?since=5');
  });

  it('closes the stream and drops pending commits on unmount', () => {
    const { unmount } = mount();
    const stream = FakeEventSource.instances[0];
    stream.emit('ready', { cursor: 0 });
    stream.emit('flows', [element(1)], '1');

    unmount();
    expect(stream.closed).toBe(true);

    runFrames();
    expect(render().elements).toEqual([]);
  });

  it('no-ops cleanly when EventSource is unavailable', () => {
    vi.stubGlobal('EventSource', undefined);
    const { result, unmount } = mount();
    expect(result).toEqual({ elements: [], status: null, ready: false, gapCount: 0, live: false });
    expect(FakeEventSource.instances).toHaveLength(0);
    unmount();
  });
});
