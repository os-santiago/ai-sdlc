import { useEffect, useRef, useState } from 'react';

export const CONSOLE_POLL_MS = 10000;

export function usePolledResource<T>(loadResource: (signal?: AbortSignal) => Promise<T>, intervalMs: number = CONSOLE_POLL_MS) {
  const [data, setData] = useState<T | null>(null);
  const [failed, setFailed] = useState(false);
  const loadResourceRef = useRef(loadResource);

  useEffect(() => {
    loadResourceRef.current = loadResource;
  }, [loadResource]);

  useEffect(() => {
    let stopped = false;
    let timer: number | undefined;
    let inFlight: AbortController | null = null;
    let waitingForVisible = false;
    let generation = 0;

    const clearTimer = () => {
      if (timer !== undefined) window.clearTimeout(timer);
      timer = undefined;
    };

    const schedule = () => {
      if (stopped) return;
      clearTimer();
      timer = window.setTimeout(() => {
        timer = undefined;
        load();
      }, intervalMs);
    };

    const load = async () => {
      if (stopped) return;
      if (document.visibilityState === 'hidden') {
        waitingForVisible = true;
        return;
      }
      waitingForVisible = false;
      clearTimer();
      generation += 1;
      const requestGeneration = generation;
      inFlight?.abort();
      const controller = new AbortController();
      inFlight = controller;
      try {
        const next = await loadResourceRef.current(controller.signal);
        if (stopped || requestGeneration !== generation) return;
        setData(next);
        setFailed(false);
      } catch (error) {
        const aborted = error instanceof DOMException && error.name === 'AbortError';
        if (!stopped && requestGeneration === generation && !aborted) setFailed(true);
      } finally {
        if (inFlight === controller) {
          inFlight = null;
          schedule();
        }
      }
    };

    const resume = () => {
      if (document.visibilityState !== 'hidden' && waitingForVisible) {
        waitingForVisible = false;
        load();
      }
    };

    document.addEventListener('visibilitychange', resume);
    load();
    return () => {
      stopped = true;
      clearTimer();
      document.removeEventListener('visibilitychange', resume);
      inFlight?.abort();
    };
  }, []);

  return { data, failed };
}
