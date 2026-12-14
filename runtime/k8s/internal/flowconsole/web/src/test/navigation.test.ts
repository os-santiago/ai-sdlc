import { describe, expect, it } from 'vitest';
import { consoleViewFromLocation } from '../utils/navigation';

describe('console view navigation', () => {
  it('reads a known hash view', () => {
    expect(consoleViewFromLocation('#factory', '')).toBe('factory');
  });

  it('falls back to a known legacy query view', () => {
    expect(consoleViewFromLocation('', '?view=timeline')).toBe('timeline');
  });

  it('does not treat the skip-link target as a view', () => {
    expect(consoleViewFromLocation('#main-content', '')).toBe('overview');
  });

  it('uses the overview for unknown locations', () => {
    expect(consoleViewFromLocation('#unknown', '?view=unknown')).toBe('overview');
  });
});
