import { afterEach, describe, expect, it, vi } from 'vitest';
import { fetchFactory, fetchSnapshotStatus, REQUEST_TIMEOUT_MS } from '../api/client';

describe('console API client', () => {
  afterEach(() => {
    vi.unstubAllGlobals();
    vi.useRealTimers();
  });

  it('times out while reading the response body', async () => {
    vi.useFakeTimers();
    vi.stubGlobal('fetch', vi.fn((_input: RequestInfo | URL, init?: RequestInit) => {
      const signal = init?.signal;
      return Promise.resolve({
        ok: true,
        json: () => new Promise((_resolve, reject) => {
          signal?.addEventListener('abort', () => reject(new DOMException('aborted', 'AbortError')));
        })
      } as unknown as Response);
    }));

    const pending = fetchFactory();
    const outcome = expect(pending).rejects.toMatchObject({ name: 'TimeoutError' });
    await vi.advanceTimersByTimeAsync(REQUEST_TIMEOUT_MS);
    await outcome;
  });

  it('preserves cancellation requested by the caller', async () => {
    vi.useFakeTimers();
    vi.stubGlobal('fetch', vi.fn((_input: RequestInfo | URL, init?: RequestInit) => new Promise((_resolve, reject) => {
      init?.signal?.addEventListener('abort', () => reject(new DOMException('aborted', 'AbortError')));
    })));

    const caller = new AbortController();
    const pending = fetchFactory(caller.signal);
    const outcome = expect(pending).rejects.toMatchObject({ name: 'AbortError' });
    caller.abort();
    await outcome;
    await vi.advanceTimersByTimeAsync(REQUEST_TIMEOUT_MS);
  });

  it('preserves a caller cancellation that races the timeout', async () => {
    vi.useFakeTimers();
    vi.stubGlobal('fetch', vi.fn((_input: RequestInfo | URL, init?: RequestInit) => new Promise((_resolve, reject) => {
      init?.signal?.addEventListener('abort', () => reject(new DOMException('aborted', 'AbortError')));
    })));

    const caller = new AbortController();
    const pending = fetchFactory(caller.signal);
    const outcome = expect(pending).rejects.toMatchObject({ name: 'AbortError' });
    vi.advanceTimersByTime(REQUEST_TIMEOUT_MS);
    caller.abort();
    await outcome;
  });

  it('rejects an unexpected snapshot document', async () => {
    vi.stubGlobal('fetch', vi.fn(() => Promise.resolve({
      ok: true,
      json: () => Promise.resolve({ version: 'unexpected', status: {} })
    } as unknown as Response)));

    await expect(fetchSnapshotStatus()).rejects.toThrow('unexpected snapshot document');
  });
});
