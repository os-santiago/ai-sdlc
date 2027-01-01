import type { MouseEvent as ReactMouseEvent } from 'react';

export function focusMainContent(event: ReactMouseEvent<HTMLDivElement>) {
  const target = event.target;
  if (!(target instanceof Element) || !target.closest('a[href="#main-content"]')) return;
  event.preventDefault();
  const main = document.getElementById('main-content');
  if (!main) return;
  main.focus({ preventScroll: true });
  main.scrollIntoView();
}
