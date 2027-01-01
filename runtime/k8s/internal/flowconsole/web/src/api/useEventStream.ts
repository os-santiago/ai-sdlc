import { useEffect, useState } from 'react';
import { fetchSnapshotPage } from './client';
import type { ConsoleStatus, SnapshotElement, StreamReady } from '../types';

// Page size of the history re-read after a stream gap (the server's
// MaxSnapshotPage).
const RESYNC_PAGE = 5000;

// A refused stream (EventSource CLOSED, e.g. every stream slot taken) does not
// retry by itself: the legacy console reconnects it by hand with a delay that
// doubles up to one minute. A dropped stream (CONNECTING) retries on its own
// with the server's `retry: 3000`.
const RETRY_MIN_MS = 1000;
const RETRY_MAX_MS = 60000;
// Client-side retention cap: the server evicts old entries but never told the
// client to drop them, so a console open for days would grow without bound.
// At 110% of the cap the oldest tenth is pruned in one pass.
const RETENTION_CAP = 20000;

export interface EventStreamState {
  // Every element the stream or a resync delivered, deduplicated by cursor and
  // sorted ascending (a resume may replay the newest entries again).
  elements: SnapshotElement[];
  // Last source status the stream reported; snapshot pages refresh it too.
  status: ConsoleStatus | null;
  // The initial replay finished ("ready"); live entries follow.
  ready: boolean;
  // Times the hub evicted entries before they reached this page. Each gap
  // clears the view and re-reads the retained history.
  gapCount: number;
  // The stream is connected (open and not errored). Transports retry
  // underneath, so this toggles between reconnects.
  live: boolean;
}

export function useEventStream(): EventStreamState {
  const [elements, setElements] = useState<SnapshotElement[]>([]);
  const [status, setStatus] = useState<ConsoleStatus | null>(null);
  const [ready, setReady] = useState(false);
  const [gapCount, setGapCount] = useState(0);
  const [live, setLive] = useState(false);

  useEffect(() => {
    // SSR and tests without an EventSource implementation no-op cleanly.
    if (typeof EventSource === 'undefined') return;

    let stopped = false;
    let stream: EventSource | null = null;
    let lastCursor = 0;
    let replayDone = false;
    let resyncing = false;
    let retryDelay = RETRY_MIN_MS;
    let retryTimer: ReturnType<typeof setTimeout> | undefined;
    let cancelFlush: (() => void) | null = null;
    const abort = new AbortController();
    const byCursor = new Map<number, SnapshotElement>();

    // Elements commit to state in one sorted array per flush. During the
    // replay nothing flushes — the page renders once at "ready" — and live
    // "flows" batches coalesce into one commit per frame (rAF also pauses in a
    // hidden tab, so no extra visibility handling is needed). Per-message
    // setState would render thousands of times during a hot replay.
    const flush = () => {
      cancelFlush = null;
      if (!stopped) setElements(Array.from(byCursor.values()).sort((a, b) => a.cursor - b.cursor));
    };
    const scheduleFlush = () => {
      if (cancelFlush || stopped) return;
      if (typeof requestAnimationFrame === 'function') {
        const id = requestAnimationFrame(flush);
        cancelFlush = () => cancelAnimationFrame(id);
      } else {
        const timer = setTimeout(flush, 0);
        cancelFlush = () => clearTimeout(timer);
      }
    };

    const addBatch = (batch: unknown, lastEventId: string) => {
      // The batch id is its last cursor: it is also the resume point a manual
      // reconnect passes as `?since=` (auto-resume uses Last-Event-ID).
      if (lastEventId) {
        const id = Number(lastEventId);
        if (Number.isFinite(id)) lastCursor = Math.max(lastCursor, id);
      }
      if (!Array.isArray(batch)) return;
      for (const item of batch) {
        const el = item as SnapshotElement | null;
        if (el && typeof el.cursor === 'number' && el.event && typeof el.event.time === 'string') {
          byCursor.set(el.cursor, el);
          lastCursor = Math.max(lastCursor, el.cursor);
        }
      }
      if (byCursor.size > RETENTION_CAP * 1.1) {
        const ordered = Array.from(byCursor.keys()).sort((a, b) => a - b);
        const drop = ordered.slice(0, Math.floor(RETENTION_CAP * 0.1));
        for (const key of drop) byCursor.delete(key);
      }
    };

    // A gap means entries after the client's cursor were evicted before they
    // were delivered: the view is incomplete. Drop it and re-read the
    // retained history page by page until caught up.
    const resync = async () => {
      if (resyncing) return;
      resyncing = true;
      try {
        byCursor.clear();
        setElements([]);
        let cursor = 0;
        for (;;) {
          const page = await fetchSnapshotPage(cursor, RESYNC_PAGE, abort.signal);
          if (stopped) return;
          for (const el of page.events) {
            if (el && typeof el.cursor === 'number' && el.event) byCursor.set(el.cursor, el);
          }
          lastCursor = Math.max(lastCursor, page.cursor);
          setStatus(page.status || null);
          if (!page.more || page.next <= cursor) break;
          cursor = page.next;
        }
      } catch {
        // The stream stays open and live entries keep arriving; the next gap
        // or reconnect retries the full read. The cleared view stays until
        // then — showing it as complete would be a lie.
      } finally {
        resyncing = false;
        if (!stopped) flush();
      }
    };

    const connect = () => {
      if (stopped) return;
      // Resume after the last received cursor, so a reconnect never duplicates.
      stream = new EventSource('/events' + (lastCursor ? `?since=${lastCursor}` : ''));
      stream.addEventListener('open', () => {
        retryDelay = RETRY_MIN_MS;
        setLive(true);
      });
      stream.addEventListener('flows', (m) => {
        let batch: unknown;
        try {
          batch = JSON.parse(m.data);
        } catch {
          return; // ignore a malformed batch
        }
        addBatch(batch, m.lastEventId);
        if (replayDone) scheduleFlush();
      });
      stream.addEventListener('status', (m) => {
        try {
          setStatus(JSON.parse(m.data) as ConsoleStatus);
        } catch { /* ignore a malformed status */ }
      });
      stream.addEventListener('ready', (m) => {
        try {
          const c = (JSON.parse(m.data) as StreamReady).cursor;
          if (c) lastCursor = Math.max(lastCursor, c);
        } catch { /* ignore a malformed ready */ }
        replayDone = true;
        setReady(true);
        setLive(true);
        flush();
      });
      stream.addEventListener('gap', () => {
        setGapCount((n) => n + 1);
        void resync();
      });
      stream.addEventListener('error', () => {
        setLive(false);
        if (stream && stream.readyState === EventSource.CLOSED) {
          stream.close();
          stream = null;
          if (!stopped) {
            retryTimer = setTimeout(connect, retryDelay);
            retryDelay = Math.min(retryDelay * 2, RETRY_MAX_MS);
          }
        }
      });
    };

    setElements([]);
    setStatus(null);
    setReady(false);
    setGapCount(0);
    setLive(false);
    connect();

    return () => {
      stopped = true;
      abort.abort();
      if (retryTimer !== undefined) clearTimeout(retryTimer);
      cancelFlush?.();
      stream?.close();
    };
  }, []);

  return { elements, status, ready, gapCount, live };
}
