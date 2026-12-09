import type { FactoryDocument, SnapshotDocument } from '../types';

async function getJSON<T>(path: string): Promise<T> {
  const response = await fetch(path, { cache: 'no-store' });
  if (!response.ok) throw new Error(`${path}: HTTP ${response.status}`);
  return response.json() as Promise<T>;
}

export async function fetchFactory(signal?: AbortSignal): Promise<FactoryDocument> {
  const response = await fetch('/api/factory', { cache: 'no-store', signal });
  if (!response.ok) throw new Error(`api/factory: HTTP ${response.status}`);
  const doc = await response.json() as FactoryDocument;
  if (!doc || doc.version !== 'ai-sdlc.flow-factory/v1') throw new Error('unexpected factory document');
  return doc;
}

export async function fetchSnapshotStatus(signal?: AbortSignal) {
  const doc = await getJSON<SnapshotDocument>('/api/snapshot?limit=1');
  return doc.status;
}
