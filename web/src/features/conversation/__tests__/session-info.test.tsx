import { cleanup, render, screen } from '@testing-library/react';
import { afterEach, expect, it } from 'vitest';
import { useSessionStore } from '../../../stores/useSessionStore';
import { liveRow, snapshot } from '../../../test-utils';
import { SessionInfoBody } from '../SessionInfoSheet';

afterEach(() => {
  cleanup();
  useSessionStore.getState().handleSignedOut();
});

it.each([
  ['notes  draft.txt', 'notes  draft.txt'],
  [' lead ', '" lead "'],
  ['tab\there', '"tab\\there"'],
  ['line\nbreak', '"line\\nbreak"'],
  ['esc\x1b[2J', '"esc\\x1b[2J"'],
  ['abc\u202Efdp.exe', '"abc\\u202efdp.exe"'],
])('keeps the spaces of location, refs, bundle and mounts and shows every character in %j', (name, shown) => {
  const exact = (text: string) => text;
  useSessionStore.getState().applySnapshot(snapshot([], {
    meta: { bundles: [{ id: 'b1', primary_repository: name, repositories: [] }] },
  }));
  render(<SessionInfoBody session={liveRow('s1', {
    display_location: name,
    branch: name,
    at: name,
    base: name,
    additional_mounts: [{ source: name, destination: name, access: 'ro' }],
  })} />);
  const drawn = screen.getAllByText(shown, { normalizer: exact });
  // Bundle, location, branch, at, base, mount source and mount destination.
  expect(drawn).toHaveLength(7);
  for (const element of drawn) {
    expect(element).not.toHaveClass('truncate');
    if (element.closest('li')) {
      expect(element).toHaveClass('whitespace-pre', 'text-ellipsis');
    } else {
      expect(element).toHaveClass('whitespace-pre-wrap');
    }
  }
  expect(drawn.filter(element => element.closest('li'))).toHaveLength(2);
});
