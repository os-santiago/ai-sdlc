export type ConsoleView = 'overview' | 'flows' | 'factory' | 'timeline';

export const CONSOLE_VIEWS: ConsoleView[] = ['overview', 'flows', 'factory', 'timeline'];

export function consoleViewFromLocation(hash: string, search: string): ConsoleView {
  const fromHash = hash.replace(/^#/, '') as ConsoleView;
  if (CONSOLE_VIEWS.includes(fromHash)) return fromHash;
  const fromQuery = new URLSearchParams(search).get('view') as ConsoleView;
  if (fromQuery && CONSOLE_VIEWS.includes(fromQuery)) return fromQuery;
  return 'overview';
}
