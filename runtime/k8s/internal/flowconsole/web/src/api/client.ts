import type { FactoryDocument, FactoryFlowDocument, FlowSnapshot, WorkDocument } from '../types';

export const REQUEST_TIMEOUT_MS = 8000;

// 404 reads as null, like the legacy getJSON (ui/app.js): for the per-lane
// endpoint it is "no such flow", for the rest it becomes the usual
// "unexpected document" error on the version check.
async function getJSON<T>(path: string, signal?: AbortSignal): Promise<T | null> {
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
    if (response.status === 404) return null;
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

// One lane of the factory view for the per-flow drill-down; null when the
// console retains no events of that flow.
export async function fetchFactoryFlow(lane: string, signal?: AbortSignal): Promise<FactoryFlowDocument | null> {
  const doc = await getJSON<FactoryFlowDocument>(`/api/factory?lane=${encodeURIComponent(lane)}`, signal);
  if (doc === null) return null;
  if (doc.version !== 'ai-sdlc.flow-factory/v1' || !doc.flow || doc.flow.lane !== lane) {
    throw new Error('unexpected factory flow document');
  }
  return doc;
}

// One page of the retained history, oldest first after `cursor`. The server's
// resume parameter is `since` (the same name /events accepts).
export async function fetchSnapshotPage(cursor: number, limit: number, signal?: AbortSignal): Promise<FlowSnapshot> {
  const doc = await getJSON<FlowSnapshot>(`/api/snapshot?since=${cursor}&limit=${limit}`, signal);
  if (!doc || doc.version !== 'ai-sdlc.flow-snapshot/v2' || !Array.isArray(doc.events)) {
    throw new Error('unexpected snapshot document');
  }
  return doc;
}

export async function fetchSnapshotStatus(signal?: AbortSignal) {
  const doc = await fetchSnapshotPage(0, 1, signal);
  return doc.status;
}

export async function fetchWork(signal?: AbortSignal): Promise<WorkDocument> {
  const doc = await getJSON<WorkDocument>('/api/work', signal);
  if (!doc || doc.version !== 'ai-sdlc.flow-work/v1') throw new Error('unexpected work document');
  return doc;
}
