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
