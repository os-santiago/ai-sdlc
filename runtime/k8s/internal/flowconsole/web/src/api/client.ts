import type { FactoryDocument, SnapshotDocument } from '../types';

export const REQUEST_TIMEOUT_MS = 8000;

async function getJSON<T>(path: string, signal?: AbortSignal): Promise<T> {
  const controller = new AbortController();
  let timedOut = false;
  const timer = setTimeout(() => {
    timedOut = true;
    controller.abort();
  }, REQUEST_TIMEOUT_MS);
  const abort = () => controller.abort();
  if (signal) {
    if (signal.aborted) abort();
    else signal.addEventListener('abort', abort, { once: true });
  }
  try {
    const response = await fetch(path, { cache: 'no-store', signal: controller.signal });
    if (!response.ok) throw new Error(`${path}: HTTP ${response.status}`);
    return await response.json() as T;
  } catch (error) {
    if (signal?.aborted) throw error;
    if (timedOut) throw new DOMException(`${path}: request timed out`, 'TimeoutError');
    throw error;
  } finally {
    clearTimeout(timer);
    signal?.removeEventListener('abort', abort);
  }
}

export async function fetchFactory(signal?: AbortSignal): Promise<FactoryDocument> {
  const doc = await getJSON<FactoryDocument>('/api/factory', signal);
  if (!doc || doc.version !== 'ai-sdlc.flow-factory/v1') throw new Error('unexpected factory document');
  return doc;
}

export async function fetchSnapshotStatus(signal?: AbortSignal) {
  const doc = await getJSON<SnapshotDocument>('/api/snapshot?limit=1', signal);
  if (!doc || doc.version !== 'ai-sdlc.flow-snapshot/v2') throw new Error('unexpected snapshot document');
  return doc.status;
}
