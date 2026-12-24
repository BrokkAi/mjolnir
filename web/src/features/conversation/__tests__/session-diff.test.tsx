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

it('keeps matching results through a refresh but waits for the new index before requesting paths', async () => {
  let files = ['one', 'two'];
  let head = 'old';
  let patch = Promise.resolve(jsonResponse({ diff: 'first', head }));
  const { urls } = mockFetch({
    '/api/v1/sessions/a/diff': url => url.includes('path=')
      ? patch
      : jsonResponse({ tracked_files: files.map(path => ({ path })), head }),
  });
  const { result } = renderHook(() => useSessionDiff('a'));
  await waitFor(() => expect(result.current.index).toBeDefined());
  act(() => result.current.setSelectedPath('one'));
  await waitFor(() => expect(result.current.text).toBe('first'));

  const index = result.current.index;
  let finish!: (response: Response) => void;
  patch = new Promise(resolve => { finish = resolve; });
  head = 'rebased';
  act(() => result.current.refresh());
  expect(result.current.index).toBe(index);
  expect(result.current.text).toBe('first');
  expect(result.current.loading).toBe(true);
  await waitFor(() => expect(result.current.index?.head).toBe('rebased'));
  expect(result.current.text).toBe('first');
  expect(result.current.metadata?.head).toBe('old');
  expect(result.current.loading).toBe(true);
  finish(jsonResponse({ error: 'read failed' }, { status: 400 }));
  await waitFor(() => expect(result.current.error).toBeTruthy());
  expect(result.current.loading).toBe(false);
  expect(result.current.metadata?.head).toBe('old');

  patch = Promise.resolve(jsonResponse({ diff: 'second', head }));
  act(() => result.current.refresh());
  await waitFor(() => expect(result.current.text).toBe('second'));
  expect(result.current.error).toBeUndefined();

  const priorRequests = urls().length;
  files = ['one'];
  act(() => result.current.refresh());
  act(() => result.current.setSelectedPath('two'));
  expect(result.current.text).toBeUndefined();
  await waitFor(() => expect(result.current.loading).toBe(false));
  expect(result.current.selectedPath).toBeNull();
  expect(urls().slice(priorRequests).some(url => url.includes('path='))).toBe(false);
});
