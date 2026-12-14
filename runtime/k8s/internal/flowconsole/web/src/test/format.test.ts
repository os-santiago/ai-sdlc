import { describe, expect, it } from 'vitest';
import { clock, day, stamp } from '../format';

describe('time formatting', () => {
  it('renders a dash for malformed input', () => {
    expect(clock('not-a-time')).toBe('–');
    expect(day('not-a-time')).toBe('–');
    expect(stamp('not-a-time')).toBe('–');
  });
});
