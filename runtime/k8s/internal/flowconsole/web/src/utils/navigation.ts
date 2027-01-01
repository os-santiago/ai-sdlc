export type ConsoleView = 'overview' | 'flows' | 'factory' | 'timeline';

export const CONSOLE_VIEWS: ConsoleView[] = ['overview', 'flows', 'factory', 'timeline'];

export function consoleViewFromLocation(hash: string, search: string): ConsoleView {
  const fromHash = hash.replace(/^#/, '') as ConsoleView;
  if (CONSOLE_VIEWS.includes(fromHash)) return fromHash;
  const fromQuery = new URLSearchParams(search).get('view') as ConsoleView;
  if (fromQuery && CONSOLE_VIEWS.includes(fromQuery)) return fromQuery;
  return 'overview';
}

// #/flow/<owner>/<repo>/<issue> is a per-flow drill-down, not a view tab: it
// names the factory lane "owner/repo#issue" that /api/factory?lane= reads
// (the legacy PROGRESS.routeLane of ui/progress.js).
const FLOW_ROUTE = /^#\/flow\/([a-z0-9][a-z0-9._-]{0,99})\/([a-z0-9][a-z0-9._-]{0,99})\/([1-9][0-9]{0,9})$/;

export function flowLaneFromLocation(hash: string): string | null {
  const match = FLOW_ROUTE.exec(hash || '');
  return match ? `${match[1]}/${match[2]}#${match[3]}` : null;
}
