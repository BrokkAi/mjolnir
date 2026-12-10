import { act, cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { afterEach, expect, it, vi } from 'vitest';
import { jsonResponse, liveRow, mockFetch } from '../../../test-utils';
import { useSessionStore } from '../../../stores/useSessionStore';
import { SubagentsSheet } from '../SubagentsSheet';

afterEach(() => {
  cleanup();
  useSessionStore.getState().handleSignedOut();
  vi.unstubAllGlobals();
});

it('loads child rows on demand and fetches another page', async () => {
  const { urls } = mockFetch({
    '/api/v1/viewer/sessions': url => {
      const cursor = new URL(url, 'http://localhost').searchParams.get('cursor');
      return jsonResponse(cursor === 'page-2'
        ? { sessions: [liveRow('child2', { title: 'Second child' })], total: 2, has_more: false }
        : { sessions: [liveRow('child1', { title: 'First child' })], total: 2, has_more: true, next_cursor: 'page-2' });
    },
  });
  render(<SubagentsSheet sessionId="parent" subagentSessionIds={['child1', 'child2']} onClose={() => {}} />);
  expect(await screen.findByText('First child')).toBeInTheDocument();
  fireEvent.click(screen.getByRole('button', { name: 'Load more' }));
  expect(await screen.findByText('Second child')).toBeInTheDocument();
  expect(urls().some(url => url.includes('cursor=page-2'))).toBe(true);
});

it('drops removed children even if the page remains cached', async () => {
  mockFetch({ '/api/v1/viewer/sessions': () => jsonResponse({ sessions: [liveRow('child1', { title: 'Old child' })], total: 1, has_more: false }) });
  const view = render(<SubagentsSheet sessionId="parent" subagentSessionIds={['child1']} onClose={() => {}} />);
  expect(await screen.findByText('Old child')).toBeInTheDocument();
  view.rerender(<SubagentsSheet sessionId="parent" subagentSessionIds={[]} onClose={() => {}} />);
  expect(screen.queryByText('Old child')).not.toBeInTheDocument();
});

it('refreshes parked children when a live child leaves the feed', async () => {
  useSessionStore.setState({ sessionsById: { child1: liveRow('child1', { title: 'Live child' }) } });
  let calls = 0;
  mockFetch({ '/api/v1/viewer/sessions': () => {
    calls++;
    return jsonResponse({ sessions: calls === 1
      ? [liveRow('child1', { title: 'Stale child' })]
      : [liveRow('child1', { title: 'Parked child' }), liveRow('child2', { title: 'New parked child' })], total: 2, has_more: false });
  } });
  const view = render(<SubagentsSheet sessionId="parent" subagentSessionIds={['child1']} onClose={() => {}} />);
  expect(screen.getByText('Live child')).toBeInTheDocument();
  await waitFor(() => expect(calls).toBe(1));
  act(() => useSessionStore.setState(state => ({ sessionsById: {}, sessionRemovalEpoch: state.sessionRemovalEpoch + 1 })));
  view.rerender(<SubagentsSheet sessionId="parent" subagentSessionIds={['child1', 'child2']} onClose={() => {}} />);
  expect(await screen.findByText('Parked child')).toBeInTheDocument();
  expect(screen.getByText('New parked child')).toBeInTheDocument();
  expect(screen.queryByText('Stale child')).not.toBeInTheDocument();
});
