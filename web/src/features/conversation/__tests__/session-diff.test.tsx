import { act, renderHook, waitFor } from '@testing-library/react';
import { afterEach, expect, it, vi } from 'vitest';
import { jsonResponse, mockFetch } from '../../../test-utils';
import { useSessionDiff } from '../SessionDiffSheet';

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
  await waitFor(() => expect(result.current.text).toBe('a patch'));
  act(() => result.current.setSelectedPath('only-a'));
  rerender('b');
  expect(result.current.index).toBeUndefined();
  await waitFor(() => expect(result.current.loading).toBe(false));
  expect(urls().filter(url => url.includes('/b/diff') && url.includes('path='))).toEqual([]);
  act(() => result.current.setSelectedPath('bad'));
  await waitFor(() => expect(result.current.error).toBeTruthy());
  act(() => result.current.setSelectedPath('good'));
  await waitFor(() => expect(result.current.text).toBe('b patch'));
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
  await waitFor(() => expect(result.current.text).toBe('old patch'));

  files = [];
  act(() => result.current.refresh());
  expect(result.current.text).toBe('old patch');
  await waitFor(() => expect(result.current.index?.tracked_files).toEqual([]));
  expect(result.current.text).toBeUndefined();

  files = ['one'];
  failPatch = true;
  act(() => result.current.refresh());
  await waitFor(() => expect(result.current.error).toBeTruthy());
  expect(result.current.text).toBeUndefined();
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
  await waitFor(() => expect(result.current.text).toBe('one'));

  const index = result.current.index;
  failIndex = true;
  act(() => result.current.refresh());
  await waitFor(() => expect(result.current.error).toBeTruthy());
  expect(result.current.index).toBe(index);
  expect(result.current.text).toBe('one');
  act(() => result.current.setSelectedPath('two'));
  expect(result.current.text).toBeUndefined();
  await waitFor(() => expect(result.current.text).toBe('two'));
});
