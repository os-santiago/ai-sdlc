import { afterEach, describe, expect, it, vi } from 'vitest';
import { focusMainContent } from '../utils/skipToContent';

class FakeElement {
  constructor(private readonly anchor: object | null) {}

  closest(selector: string) {
    return selector === 'a[href="#main-content"]' ? this.anchor : null;
  }
}

function clickEvent(target: unknown) {
  const preventDefault = vi.fn();
  return {
    event: { target, preventDefault } as unknown as Parameters<typeof focusMainContent>[0],
    preventDefault
  };
}

afterEach(() => {
  vi.unstubAllGlobals();
});

describe('skip-to-content navigation', () => {
  it('focuses the main content without writing its hash', () => {
    vi.stubGlobal('Element', FakeElement);
    const main = { focus: vi.fn(), scrollIntoView: vi.fn() };
    const getElementById = vi.fn(() => main);
    vi.stubGlobal('document', { getElementById });
    const { event, preventDefault } = clickEvent(new FakeElement({}));

    focusMainContent(event);

    expect(preventDefault).toHaveBeenCalledOnce();
    expect(getElementById).toHaveBeenCalledWith('main-content');
    expect(main.focus).toHaveBeenCalledWith({ preventScroll: true });
    expect(main.scrollIntoView).toHaveBeenCalledOnce();
  });

  it('leaves clicks outside the skip link untouched', () => {
    vi.stubGlobal('Element', FakeElement);
    const getElementById = vi.fn();
    vi.stubGlobal('document', { getElementById });
    const { event, preventDefault } = clickEvent(new FakeElement(null));

    focusMainContent(event);

    expect(preventDefault).not.toHaveBeenCalled();
    expect(getElementById).not.toHaveBeenCalled();
  });
});
