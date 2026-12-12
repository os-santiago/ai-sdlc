import { fetchFactory } from './client';
import { usePolledResource } from './usePolledResource';

export function useFactory() {
  const { data: doc, failed } = usePolledResource(fetchFactory);
  return { doc, failed };
}
