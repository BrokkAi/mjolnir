import { act, cleanup, fireEvent, render, renderHook, screen, waitFor, within } from '@testing-library/react';
import { afterEach, beforeAll, beforeEach, describe, expect, it, vi } from 'vitest';
import { App } from '../App';
import { configureLanguage } from '../l10n';
import { useActivitySinceViewed, useTrackedActivity } from '../stores/activitySinceViewed';
import { useSessionStore } from '../stores/useSessionStore';
import { useTranscriptStore } from '../stores/useTranscriptStore';
import { useUiStore } from '../stores/useUiStore';
import { cursor, entry, FakeEventSource, flush, jsonResponse, liveRow, loadScreens, mockFetch, priorityActivity, priorityItem, priorityNotifications, snapshot, transcript } from '../test-utils';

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
    const entries = renderHook(useTrackedActivity).result;
    expect(entries.current).toEqual([firstItem, secondItem]);
    await act(async () => { await configureLanguage('fr'); });
    expect(result.current).toBe(1);
    expect(entries.current).toEqual([firstItem, secondItem]);
    act(() => useSessionStore.getState().handleSignedOut());
    expect(result.current).toBe(0);
    act(() => useSessionStore.setState({ auth: 'signed_in', sessionsById: { s1: first }, meta: snapshot([], { meta: { priority_activity: priorityActivity([firstItem]) } }) }));
    expect(result.current).toBe(1);
    await act(async () => { await configureLanguage('en'); });
  });

  it('shows the open conversation in the language the daemon switches to, and keeps the draft', async () => {
    const languageOf = (init?: RequestInit) => new Headers(init?.headers).get('accept-language');
    mockFetch({
      '/api/v1/snapshot': () => jsonResponse(snapshot([liveRow('s1')], { meta: { language: 'en' } })),
      '/api/v1/conversations/s1': (_url, init) => jsonResponse(transcript({
        entries: [entry(3, { role: 'system', label: 'system', lines: [`worded in ${languageOf(init)}`] })],
      })),
      '/api/v1/conversations/s1/read': () => new Response(null, { status: 204 }),
    });
    location.hash = '#conversation/s1';
    useUiStore.setState({ route: { name: 'conversation', sessionId: 's1' }, implicitRoute: false });
    render(<App />);
    try {
      expect(await screen.findByText('worded in en')).toBeInTheDocument();
      fireEvent.change(screen.getByRole('textbox'), { target: { value: 'half a thought' } });

      act(() => FakeEventSource.last.emit('runtime', {
        kind: 'delta', from: cursor(1), cursor: cursor(2), sessions: [], interned: {},
        metadata: { revision: 2, server_time_ms: 2, generated_at: 't2', language: 'fr' },
      }));
      expect(await screen.findByText('worded in fr')).toBeInTheDocument();
      expect(screen.queryByText('worded in en')).not.toBeInTheDocument();
      expect(screen.getByRole('textbox')).toHaveValue('half a thought');
    } finally {
      act(() => useUiStore.getState().navigate({ name: 'workspace' }));
      await act(async () => { await configureLanguage('en'); });
    }
  });

  it('connects the feed again once when the configuration names another language than this browser showed last', async () => {
    const configured = snapshot([liveRow('s1')], { meta: { language: 'fr' } });
    const net = mockFetch({
      '/api/v1/snapshot': () => jsonResponse(configured),
      '/api/v1/conversations/s1': (_url, init) => jsonResponse(transcript({
        entries: [entry(3, { role: 'system', label: 'system', lines: [`worded in ${new Headers(init?.headers).get('accept-language')}`] })],
      })),
      '/api/v1/conversations/s1/read': () => new Response(null, { status: 204 }),
    });
    const languages = () => FakeEventSource.instances.map(source => new URL(source.url, 'http://x').searchParams.get('language'));
    location.hash = '#conversation/s1';
    useUiStore.setState({ route: { name: 'conversation', sessionId: 's1' }, implicitRoute: false });
    render(<App />);
    try {
      expect(await screen.findByText('worded in fr')).toBeInTheDocument();
      expect(languages()).toEqual(['en', 'fr']);
      // The new connection's snapshot names the language already shown.
      const { cursor: at, ...rest } = configured;
      act(() => FakeEventSource.last.emit('runtime', {
        kind: 'snapshot', cursor: at, snapshot: rest, conversation_versions: { s1: { latest_seq: 3, presentation_key: 'k' } },
      }));
      await act(() => flush());
      expect(languages()).toEqual(['en', 'fr']);
      expect(FakeEventSource.instances.map(source => source.closed)).toEqual([true, false]);
      expect(net.urls().filter(url => url.startsWith('/api/v1/conversations/s1') && !url.endsWith('/read'))).toHaveLength(2);
    } finally {
      act(() => useUiStore.getState().navigate({ name: 'workspace' }));
      await act(async () => { await configureLanguage('en'); });
    }
  });

  describe('the first screen of a bare URL', () => {
    const answer = priorityItem({ id: 'reply:s1:r1', kind: 'follow_up', session_id: 's1', reasons: ['answer'], actions: { quick_reply: true, open_session: true } });
    const waiting = { priority_notifications: priorityNotifications([answer]), priority_activity: priorityActivity([answer]) };
    // The screen's own heading; the phone header above it repeats the name.
    const heading = (name: string) => waitFor(() => within(screen.getByRole('main')).getByRole('heading', { level: 1, name }));
    const setMeta = (meta: object) => act(() => useSessionStore.setState(state => ({ meta: state.meta && { ...state.meta, ...meta } })));

    beforeEach(() => {
      localStorage.removeItem('mj.web.selected_workspace');
      useUiStore.setState({ route: { name: 'workspace' }, implicitRoute: true, selectedWorkspaceId: null, priorityTab: 'activity' });
    });

    it('is chosen once: attention that arrives or clears later does not switch it', async () => {
      mockFetch({ '/api/v1/snapshot': () => jsonResponse(snapshot([liveRow('s1')])) });
      const entries = history.length;
      render(<App />);
      // All workspaces has an empty hash too, so nothing in the URL changes to announce the choice.
      await heading('Workspaces');
      expect(useUiStore.getState()).toMatchObject({ route: { name: 'workspace' }, implicitRoute: false });
      expect(location.hash).toBe('');
      setMeta(waiting);
      await flush();
      await heading('Workspaces');

      // Signing out keeps the chosen screen for the next sign-in.
      act(() => useSessionStore.getState().handleSignedOut());
      await act(() => useSessionStore.getState().boot());
      await heading('Workspaces');
      expect(history.length).toBe(entries);
    });

    it('waits for the sign-in, then replaces the bare history entry with Priority and stays there', async () => {
      let signedIn = false;
      mockFetch({
        '/api/v1/snapshot': () => signedIn ? jsonResponse(snapshot([liveRow('s1')], { meta: waiting })) : new Response('', { status: 401 }),
        '/api/v1/activity/read': () => jsonResponse({ read_through_seq: 1, high_water_seq: 1 }),
        '/api/v1/sessions/s1/notification-message': () => jsonResponse({ session_id: 's1', text: 'Answer' }),
      });
      const entries = history.length;
      render(<App />);
      await screen.findByRole('heading', { name: 'Unlock Mjolnir' });
      expect(useUiStore.getState().implicitRoute).toBe(true);
      signedIn = true;
      await act(() => useSessionStore.getState().boot());
      await screen.findByRole('tablist', { name: 'Priority views' });
      expect(location.hash).toBe('#priority');
      expect(history.length).toBe(entries);
      await flush();

      // Back still closes an overlay opened over the replaced entry.
      const close = vi.fn();
      const unregister = useUiStore.getState().registerBackLayer(close);
      window.dispatchEvent(new PopStateEvent('popstate'));
      expect(close).toHaveBeenCalledTimes(1);
      act(unregister);

      setMeta({ priority_notifications: priorityNotifications([]), priority_activity: priorityActivity([]) });
      expect(screen.getByRole('tablist', { name: 'Priority views' })).toBeInTheDocument();
    });

    // Hard-won: #2202: a muted session's launch failure opened Priority, which does not list it.
    it.each([[true, 'Workspaces'], [false, 'Priority']] as const)('opens where the only launch failure is listed (session muted: %s)', async (muted, name) => {
      mockFetch({ '/api/v1/snapshot': () => jsonResponse(snapshot(
        [liveRow('s1', { notifications_ignored: muted })],
        { meta: { launch_failures: [{ id: 'launch-1', workspace_id: 'w1', session_id: 's1', error: 'No such image' }] } },
      )) });
      render(<App />);
      await heading(name);
      expect(screen.getByText('No such image')).toBeInTheDocument();
    });

    it('yields to a screen the hash names before its hashchange event has fired', async () => {
      mockFetch({ '/api/v1/snapshot': () => new Response('', { status: 401 }) });
      render(<App />);
      await screen.findByRole('heading', { name: 'Unlock Mjolnir' });
      act(() => {
        location.hash = '#targets';
        useSessionStore.getState().applySnapshot(snapshot([]));
        useSessionStore.setState({ auth: 'signed_in' });
      });
      await flush();
      expect(location.hash).toBe('#targets');
      expect(useUiStore.getState().route).toEqual({ name: 'targets' });
    });

    it('opens the remembered workspace when nothing needs attention, and All workspaces if it is gone', async () => {
      const workspaces = [{ id: 'w1', name: 'Alpha', last_opened_at: '2026-11-25T10:00:00Z' }];
      mockFetch({ '/api/v1/snapshot': () => jsonResponse(snapshot([], { meta: { workspaces } })) });
      useUiStore.setState({ selectedWorkspaceId: 'w1' });
      const view = render(<App />);
      await waitFor(() => expect(location.hash).toBe('#workspace/w1'));
      expect(useUiStore.getState().route).toEqual({ name: 'workspace', workspaceId: 'w1' });
      view.unmount();
      await flush();
      act(() => useSessionStore.getState().handleSignedOut());
      history.replaceState(null, '', '/');
      useUiStore.setState({ route: { name: 'workspace' }, implicitRoute: true, selectedWorkspaceId: 'gone' });
      render(<App />);
      await heading('Workspaces');
      expect(useUiStore.getState().route).toEqual({ name: 'workspace' });
    });
  });

  it('gives the Usage screen the shell\'s one main landmark', async () => {
    const report = { since_ms: 0, until_ms: 0, hours: [], profiles: [], sessions: [], cost_usd_ticks: { Ok: 0 } };
    mockFetch({
      '/api/v1/snapshot': () => jsonResponse(snapshot([])),
      '/api/v1/usage/report': () => jsonResponse(report),
    });
    location.hash = '#usage';
    render(<App />);
    // The screen's own heading; the phone header above it repeats the name.
    await waitFor(() => within(screen.getByRole('main')).getByRole('heading', { level: 1, name: 'Usage Dashboard' }));
    expect(screen.getAllByRole('main')).toHaveLength(1);
  });

  it('tells the person an upgrade is in progress', async () => {
    mockFetch({ '/api/v1/snapshot': () => jsonResponse(snapshot([])) });
    render(<App />);
    await screen.findByRole('navigation', { name: 'Primary' });
    act(() => useSessionStore.setState({ upgrading: true }));
    expect(await screen.findByText(/Mjolnir is upgrading/)).toBeInTheDocument();
  });
});
