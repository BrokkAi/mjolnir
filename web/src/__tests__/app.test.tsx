import { act, cleanup, fireEvent, render, renderHook, screen, waitFor } from '@testing-library/react';
import { afterEach, beforeAll, beforeEach, describe, expect, it, vi } from 'vitest';
import { App } from '../App';
import { configureLanguage } from '../l10n';
import { getPriorityActivityEntries, useActivitySinceViewed } from '../stores/activitySinceViewed';
import { useSessionStore } from '../stores/useSessionStore';
import { useTranscriptStore } from '../stores/useTranscriptStore';
import { useUiStore } from '../stores/useUiStore';
import { FakeEventSource, jsonResponse, liveRow, loadScreens, mockFetch, priorityActivity, priorityItem, snapshot, transcript } from '../test-utils';

beforeAll(loadScreens, 60_000);

beforeEach(() => {
  FakeEventSource.reset();
  vi.stubGlobal('EventSource', FakeEventSource);
  location.hash = '';
});

afterEach(() => {
  cleanup();
  useSessionStore.getState().handleSignedOut();
  useTranscriptStore.getState().clearAll();
  useUiStore.setState({ layers: [], toasts: [], drawerOpen: false });
  vi.unstubAllGlobals();
});

describe('App shell', () => {
  it('shows the login view when the snapshot answers 401', async () => {
    mockFetch({ '/api/v1/snapshot': () => new Response('', { status: 401 }) });
    render(<App />);
    expect(await screen.findByRole('heading', { name: 'Unlock Mjolnir' })).toBeInTheDocument();
    expect(screen.getByRole('button', { name: 'Enter' })).toBeDisabled();
  });

  it('shows the bottom tab bar on a top-level screen and hides it inside a conversation', async () => {
    mockFetch({
      '/api/v1/snapshot': () => jsonResponse(snapshot([liveRow('s1', { title: 'Fix the build' })])),
      '/api/v1/conversations/s1': () => jsonResponse(transcript()),
    });
    render(<App />);

    expect(await screen.findByRole('navigation', { name: 'Primary' })).toBeInTheDocument();
    const open = await screen.findByRole('button', { name: 'Fix the build' });

    fireEvent.click(open);
    await waitFor(() => expect(screen.queryByRole('navigation', { name: 'Primary' })).not.toBeInTheDocument());
    expect(location.hash).toBe('#conversation/s1');
    expect(screen.getAllByRole('heading', { level: 1 })[0]).toHaveTextContent('Fix the build');
    await waitFor(() => expect(useTranscriptStore.getState().entries.s1?.hasLoaded).toBe(true));
  });

  it('keeps viewed Activity and arrival order across language changes, then resets on sign-out', async () => {
    const first = liveRow('s1', { title: 'First', attention: 'failed', last_activity_at_ms: 100 });
    const firstItem = priorityItem({ id: 'failure:1', kind: 'failure', unread_seq: 1, failure_attention: 'failed', actions: { open_session: true } });
    mockFetch({
      '/api/v1/snapshot': () => jsonResponse(snapshot([first], { meta: { priority_activity: priorityActivity([firstItem]) } })),
      '/api/v1/activity/read': (_url, init) => jsonResponse({ read_through_seq: JSON.parse(String(init?.body)).through_seq, high_water_seq: 2 }),
    });
    location.hash = '#priority';
    useUiStore.setState({ route: { name: 'priority' }, implicitRoute: false, priorityTab: 'activity' });
    render(<App />);
    await screen.findByRole('tablist', { name: 'Priority views' });
    const { result } = renderHook(() => useActivitySinceViewed());
    await waitFor(() => expect(result.current).toBe(0));
    act(() => useUiStore.getState().navigate({ name: 'workspace' }));
    const second = liveRow('s2', { title: 'Second', attention: 'failed', last_activity_at_ms: 1 });
    const secondItem = priorityItem({ id: 'failure:2', session_id: 's2', kind: 'failure', unread_seq: 2, failure_attention: 'failed', actions: { open_session: true } });
    act(() => useSessionStore.setState(state => ({
      sessionsById: { ...state.sessionsById, s2: second },
      meta: state.meta ? { ...state.meta, priority_activity: priorityActivity([firstItem, secondItem], { read_through_seq: 1, high_water_seq: 2, unread_count: 1 }) } : state.meta,
    })));
    expect(result.current).toBe(1);
    const ids = getPriorityActivityEntries().map(entry => entry.id);
    await act(async () => { await configureLanguage('fr'); });
    expect(result.current).toBe(1);
    expect(getPriorityActivityEntries().map(entry => entry.id)).toEqual(ids);
    act(() => useSessionStore.getState().handleSignedOut());
    expect(result.current).toBe(0);
    act(() => useSessionStore.setState({ auth: 'signed_in', sessionsById: { s1: first }, meta: snapshot([], { meta: { priority_activity: priorityActivity([firstItem]) } }) }));
    expect(result.current).toBe(1);
    await act(async () => { await configureLanguage('en'); });
  });

  it('tells the person an upgrade is in progress', async () => {
    mockFetch({ '/api/v1/snapshot': () => jsonResponse(snapshot([])) });
    render(<App />);
    await screen.findByRole('navigation', { name: 'Primary' });
    act(() => useSessionStore.setState({ upgrading: true }));
    expect(await screen.findByText(/Mjolnir is upgrading/)).toBeInTheDocument();
  });
});
