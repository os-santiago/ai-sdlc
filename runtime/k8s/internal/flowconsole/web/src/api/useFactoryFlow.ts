import { fetchFactoryFlow } from './client';
import { usePolledResource } from './usePolledResource';

// The lane document is wrapped so usePolledResource's initial null (no read
// yet) stays distinct from a null doc (the lane's 404: no such flow).
export function useFactoryFlow(lane: string) {
  const { data, failed } = usePolledResource(async (signal) => ({ doc: await fetchFactoryFlow(lane, signal) }));
  // doc is undefined until the first read lands; null means no such flow.
  return { doc: data === null ? undefined : data.doc, failed };
}
