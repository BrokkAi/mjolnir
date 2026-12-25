import { act, fireEvent, render, renderHook, screen, waitFor } from '@testing-library/react';
import { afterEach, expect, it, vi } from 'vitest';
import { jsonResponse, mockFetch } from '../../../test-utils';
import { SessionDiffSheet, useSessionDiff } from '../SessionDiffSheet';

afterEach(() => { vi.unstubAllGlobals(); });

it('never requests the previous session’s files or keeps a failed patch after switching paths', async () => {
  const { urls } = mockFetch({
    '/api/v1/sessions/a/diff': url => jsonResponse(url.includes('path=')
      ? { diff: 'a patch' }
      : { tracked_files: [{ path: 'only-a' }] }),
    '/api/v1/sessions/b/diff': url => {
      if (url.includes('path=bad')) return jsonResponse({ error: 'untracked' }, { status: 400 });
      if (url.includes('path=good')) return jsonResponse({ diff: 'b patch' });
      return jsonResponse({ tracked_files: [{ path: 'bad' }, { path: 'good' }] });
    },
  });
  const { result, rerender } = renderHook(id => useSessionDiff(id, 1), { initialProps: 'a' });
  await waitFor(() => expect(result.current.shown?.diff).toBe('a patch'));
  act(() => result.current.setSelectedPath('only-a'));
  rerender('b');
  expect(result.current.index).toBeUndefined();
  await waitFor(() => expect(result.current.loading).toBe(false));
  expect(urls().filter(url => url.includes('/b/diff') && url.includes('path='))).toEqual([]);
  act(() => result.current.setSelectedPath('bad'));
  await waitFor(() => expect(result.current.error).toBeTruthy());
  act(() => result.current.setSelectedPath('good'));
  await waitFor(() => expect(result.current.shown?.diff).toBe('b patch'));
  expect(result.current.error).toBeUndefined();
});

it('never revives a patch after the file disappears and changes again', async () => {
  let files = ['one'];
  let failPatch = false;
  mockFetch({
    '/api/v1/sessions/a/diff': url => {
      if (!url.includes('path=')) return jsonResponse({ tracked_files: files.map(path => ({ path })) });
      return failPatch ? jsonResponse({ error: 'read failed' }, { status: 400 }) : jsonResponse({ diff: 'old patch' });
    },
  });
  const { result } = renderHook(() => useSessionDiff('a', 1));
  await waitFor(() => expect(result.current.shown?.diff).toBe('old patch'));

  files = [];
  act(() => result.current.refresh());
  expect(result.current.shown?.diff).toBe('old patch');
  await waitFor(() => expect(result.current.index?.tracked_files).toEqual([]));
  expect(result.current.shown?.diff).toBeUndefined();

  files = ['one'];
  failPatch = true;
  act(() => result.current.refresh());
  await waitFor(() => expect(result.current.error).toBeTruthy());
  expect(result.current.shown?.diff).toBeUndefined();
});

it('lets the user select another file in the retained index after a failed refresh', async () => {
  let failIndex = false;
  mockFetch({
    '/api/v1/sessions/a/diff': url => {
      const path = new URL(url, 'http://localhost').searchParams.get('path');
      if (path) return jsonResponse({ diff: path });
      return failIndex
        ? jsonResponse({ error: 'read failed' }, { status: 400 })
        : jsonResponse({ tracked_files: [{ path: 'one' }, { path: 'two' }] });
    },
  });
  const { result } = renderHook(() => useSessionDiff('a'));
  await waitFor(() => expect(result.current.index).toBeDefined());
  act(() => result.current.setSelectedPath('one'));
  await waitFor(() => expect(result.current.shown?.diff).toBe('one'));

  const index = result.current.index;
  failIndex = true;
  act(() => result.current.refresh());
  await waitFor(() => expect(result.current.error).toBeTruthy());
  expect(result.current.index).toBe(index);
  expect(result.current.shown?.diff).toBe('one');
  act(() => result.current.setSelectedPath('two'));
  expect(result.current.shown?.diff).toBeUndefined();
  await waitFor(() => expect(result.current.shown?.diff).toBe('two'));
});

it('describes the patch on screen when the branch was rebased after the list was read', async () => {
  mockFetch({
    '/api/v1/sessions/a/diff': url => jsonResponse(url.includes('path=')
      ? { diff: 'the patch', base: 'base1', head: 'head2', head_descends_from_base: false }
      : { tracked_files: [{ path: 'one' }], base: 'base1', head: 'head1', head_descends_from_base: true }),
  });
  render(<SessionDiffSheet sessionId="a" onClose={() => {}} />);
  const file = await screen.findByRole('button', { name: /one/ });
  expect(screen.getByText('head1')).toBeInTheDocument();
  expect(screen.queryByText(/does not descend/)).toBeNull();

  fireEvent.click(file);
  expect(await screen.findByText('head2')).toBeInTheDocument();
  expect(screen.getByText(/does not descend/)).toBeInTheDocument();

  fireEvent.click(file);
  expect(screen.getByText('head1')).toBeInTheDocument();
  expect(screen.queryByText(/does not descend/)).toBeNull();
});

// Hard-won: #2461: the sheet said "No tracked changes." under a list of changed files
it('asks for a file while changed files are listed and none is picked', async () => {
  let files = [{ path: 'one' }, { path: 'two' }];
  mockFetch({
    '/api/v1/sessions/a/diff': url => jsonResponse(url.includes('path=') ? { diff: '' } : { tracked_files: files }),
  });
  const { unmount } = render(<SessionDiffSheet sessionId="a" onClose={() => {}} />);
  expect(await screen.findByText('2 files changed. Pick one above to read its diff.')).toBeVisible();
  expect(screen.queryByText('No tracked changes.')).toBeNull();
  fireEvent.click(screen.getByText('one'));
  expect(await screen.findByText('No tracked changes for this file.')).toBeVisible();
  unmount();

  files = [];
  render(<SessionDiffSheet sessionId="a" onClose={() => {}} />);
  expect(await screen.findByText('No tracked changes.')).toBeVisible();
});

it('keeps the spaces of file names and shows every character', async () => {
  const exact = (text: string) => text;
  const names = ['notes  draft.txt', ' lead ', 'tab\there', 'line\nbreak', 'esc\x1b[2J', 'abc\u202Efdp.exe', 'two  spaces\u202E.txt'];
  mockFetch({
    '/api/v1/sessions/a/diff': url => jsonResponse(url.includes('path=')
      ? { diff: '' }
      : { tracked_files: names.map(path => ({ path })), untracked_files: names }),
  });
  render(<SessionDiffSheet sessionId="a" onClose={() => {}} />);
  await screen.findAllByText('notes  draft.txt', { normalizer: exact });
  for (const shown of [
    'notes  draft.txt', '" lead "', '"tab\\there"', '"line\\nbreak"', '"esc\\x1b[2J"', '"abc\\u202efdp.exe"', '"two  spaces\\u202e.txt"',
  ]) {
    const [tracked, untracked] = screen.getAllByText(shown, { normalizer: exact });
    expect(tracked.closest('button')).not.toBeNull();
    expect(tracked).toHaveClass('whitespace-pre', 'text-ellipsis');
    expect(tracked).not.toHaveClass('truncate');
    expect(untracked.tagName).toBe('LI');
    expect(untracked).toHaveClass('whitespace-pre-wrap');
    expect(untracked).not.toHaveClass('truncate');
  }

  fireEvent.click(screen.getAllByText('"two  spaces\\u202e.txt"', { normalizer: exact })[0]);
  const subtitle = await screen.findByText('Filtered to "two  spaces\\u202e.txt"', { normalizer: exact });
  expect(subtitle).toHaveClass('whitespace-pre');
  expect(subtitle).not.toHaveClass('truncate');
});
