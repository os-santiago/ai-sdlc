import { useEffect, useState } from 'react';
import type { FactoryDocument } from '../types';
import { fetchFactory } from './client';

export function useFactory() {
  const [doc, setDoc] = useState<FactoryDocument | null>(null);
  const [failed, setFailed] = useState(false);

  useEffect(() => {
    let stopped = false;
    let timer = 0;
    let inFlight: AbortController | null = null;
    const load = async () => {
      inFlight?.abort();
      const controller = new AbortController();
      inFlight = controller;
      try {
        const next = await fetchFactory(controller.signal);
        if (stopped) return;
        setDoc(next);
        setFailed(false);
      } catch (error) {
        if (!stopped && !(error instanceof DOMException && error.name === 'AbortError')) setFailed(true);
      } finally {
        if (!stopped) timer = window.setTimeout(load, 10000);
      }
    };
    load();
    return () => {
      stopped = true;
      window.clearTimeout(timer);
      inFlight?.abort();
    };
  }, []);

  return { doc, failed };
}
