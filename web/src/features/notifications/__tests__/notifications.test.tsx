import { act, cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { NotificationCard, SessionRow } from '../../../api/types';
import { useSessionStore } from '../../../stores/useSessionStore';
import { useUiStore } from '../../../stores/useUiStore';
import { cursor, liveRow, metadata, mockFetch, snapshot } from '../../../test-utils';
import NotificationsView from '../NotificationsView';
import { NotificationItem } from '../NotificationItem';
import { inboxItems } from '../notificationsLogic';
import { getPriorityActivityEntries, installActivitySinceViewed } from '../../../stores/activitySinceViewed';

const NOW = Date.parse('2026-11-25T12:00:00Z');

function card(overrides: Partial<NotificationCard> = {}): NotificationCard {
  return {
    badge: 'needs_input',
    entries: [
      {
        completed_ordinal: 4,
        completed_at_ms: NOW - 60_000,
        kind: 'needs_input',
        message: { found: 'message-4' },
      },
    ],
    dismissal: { question: { turn_id: 'turn-1', completed_ordinal: 4 } },
    holder: null,
    form: null,
    since_ms: NOW - 120_000,
    ...overrides,
  };
}

function hydrate(rows: SessionRow[], overrides: Parameters<typeof metadata>[0] = {}) {
  useSessionStore.getState().handleSignedOut();
  useSessionStore.setState({
    auth: 'signed_in',
    meta: metadata({
      server_time_ms: NOW,
      auto_afk_minutes: 0,
      workspaces: [
        { id: 'w1', name: 'Alpha', last_opened_at: '2026-11-25T10:00:00Z' },
        { id: 'w2', name: 'Beta', last_opened_at: '2026-11-24T10:00:00Z' },
      ],
      ...overrides,
    }),
    sessionsById: Object.fromEntries(rows.map(row => [row.id, row])),
  });
}

function actionCalls(calls: { url: string; init?: RequestInit }[]) {
  return calls
    .filter(call => call.url === '/api/v1/actions')
    .map(call => JSON.parse(String(call.init?.body)) as Record<string, unknown>);
}

beforeEach(() => {
  useUiStore.setState({ layers: [], route: { name: 'priority' }, priorityTab: 'activity' });
});

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

describe('Notifications inbox', () => {
  it('lists only sessions needing attention, ordered oldest first with id breaking ties', () => {
    hydrate([
      liveRow('s1', {
        title: 'Needs a decision',
        notification_card: card({ entries: [], since_ms: NOW - 1_000 }),
        attention: 'needs_input',
        last_message_at_ms: NOW - 1_000,
      }),
      liveRow('s2', {
        title: 'Failed launch',
        attention: 'failed',
        last_message_at_ms: NOW - 500,
      }),
      liveRow('s3', {
        title: 'Important note',
        attention: 'important',
        notification_card: card({ badge: 'important', since_ms: NOW - 5_000 }),
      }),
      liveRow('s6', { title: 'Tied question', notification_card: card({ entries: [], since_ms: NOW - 500 }), attention: 'needs_input', last_message_at_ms: NOW - 500 }),
      liveRow('s4', {
        title: 'Muted session',
        attention: 'needs_input',
        notifications_ignored: true,
      }),
      liveRow('s5', { title: 'Just idle', attention: 'idle' }),
    ]);
    mockFetch({});
    render(<NotificationsView />);

    const items = screen.getAllByTestId(/^notification-/);
    expect(items.map(item => item.getAttribute('data-testid'))).toEqual([
      'notification-s3',
      'notification-s1',
      'notification-s6',
      'notification-s2',
    ]);
    expect(screen.getByRole('tab', { name: 'Activity (0)' })).toBeInTheDocument();
    expect(screen.getByRole('tab', { name: 'Decisions (0)' })).toBeInTheDocument();
    expect(screen.queryByText('Just idle')).not.toBeInTheDocument();
    expect(screen.queryByText('Muted session')).not.toBeInTheDocument();
    expect(screen.getAllByText('Alpha').length).toBeGreaterThan(0);
  });

  it('interleaves stack completions with other sessions', () => {
    hydrate([
      liveRow('older', { title: 'Older', attention: 'failed', last_message_at_ms: NOW - 5_000 }),
      liveRow('stack', { title: 'New stack entry', notification_card: card({ since_ms: NOW - 120_000, entries: [
        { completed_ordinal: 1, completed_at_ms: NOW - 120_000, kind: 'important', message: 'none' },
        { completed_ordinal: 2, completed_at_ms: NOW - 1_000, kind: 'important', message: 'none' },
      ] }) }),
    ]);
    mockFetch({});
    render(<NotificationsView />);
    expect(screen.getAllByTestId(/^notification-/).map(item => item.getAttribute('data-testid')))
      .toEqual(['notification-stack', 'notification-older', 'notification-stack']);
  });

  it('renders stack entries oldest first and breaks timestamp ties by ordinal', () => {
    const entries: NotificationCard['entries'] = [
      { completed_ordinal: 1, completed_at_ms: NOW - 120_000, kind: 'needs_input', message: 'none' },
      { completed_ordinal: 2, completed_at_ms: NOW - 60_000, kind: 'important', message: 'none' },
      { completed_ordinal: 3, completed_at_ms: NOW - 1_000, kind: 'needs_input', message: 'none' },
      { completed_ordinal: 4, completed_at_ms: NOW - 1_000, kind: 'important', message: 'none' },
    ];
    hydrate([liveRow('stack', { notification_card: card({ entries }) })]);
    mockFetch({});
    render(<NotificationsView />);
    const rows = screen.getAllByRole('button', { name: 'Show full message' });
    expect(rows.map(button => button.closest('[data-priority-entry]')?.getAttribute('data-priority-entry')))
      .toEqual(['completion:stack:1', 'completion:stack:2', 'completion:stack:3', 'completion:stack:4']);
    expect(entries.map(entry => entry.completed_ordinal)).toEqual([1, 2, 3, 4]);
  });

  it('dismisses the notification identity it showed and removes it optimistically', async () => {
    hydrate([
      liveRow('s1', {
        title: 'Needs a decision',
        attention: 'needs_input',
        notification_card: card({
          dismissal: { question: { turn_id: 'turn-9', completed_ordinal: 7 } },
        }),
      }),
    ]);
    const original = useSessionStore.getState().sessionsById.s1;
    useSessionStore.getState().applySnapshot(snapshot([original], { sequence: 1 }));
    const fetchMock = mockFetch({
      '/api/v1/actions': () => new Response(null, { status: 202 }),
    });
    const stop = installActivitySinceViewed();
    const view = render(<NotificationsView />);

    const item = screen.getByTestId('notification-s1');
    fireEvent.click(within(item).getByRole('button', { name: 'Dismiss' }));
    await waitFor(() => expect(actionCalls(fetchMock.calls)).toHaveLength(1));
    expect(actionCalls(fetchMock.calls)[0]).toEqual({
      action: 'dismiss-notification',
      session_id: 's1',
      target: { question: { turn_id: 'turn-9', completed_ordinal: 7 } },
    });
    await waitFor(() => expect(screen.queryAllByTestId('notification-s1')).toHaveLength(0));
    view.unmount();
    expect(getPriorityActivityEntries()).toHaveLength(0);
    const back = render(<NotificationsView />);
    expect(screen.queryAllByTestId('notification-s1')).toHaveLength(0);
    back.unmount();
    const restarted = { ...snapshot([original], { sequence: 1 }), cursor: cursor(1, 'new-incarnation') };
    act(() => useSessionStore.getState().applySnapshot(restarted));
    expect(getPriorityActivityEntries().map(entry => entry.id)).toEqual(['completion:s1:4']);
    const fresh = liveRow('s1', { attention: 'needs_input', notification_card: card({ dismissal: { question: { turn_id: 'new', completed_ordinal: 8 } } }) });
    act(() => useSessionStore.getState().applySnapshot(snapshot([fresh], { sequence: 2 })));
    expect(getPriorityActivityEntries().map(entry => entry.id)).toEqual(['completion:s1:4']);
    act(() => useSessionStore.getState().applySnapshot(snapshot([original], { sequence: 3 })));
    expect(getPriorityActivityEntries().map(entry => entry.id)).toEqual(['completion:s1:4']);
    stop();
  });

  it('does not accept a dismissal response from a previous identity', async () => {
    const row = liveRow('s1', { attention: 'needs_input', notification_card: card() });
    hydrate([row]);
    let respond!: (value: Response) => void;
    mockFetch({ '/api/v1/actions': () => new Promise<Response>(resolve => { respond = resolve; }) });
    const pending = useSessionStore.getState().dismissNotification(row);
    hydrate([row]);
    respond(new Response(null, { status: 202 }));
    await pending;
    expect(getPriorityActivityEntries().map(entry => entry.id)).toEqual(['completion:s1:4']);
  });

  it('keeps a dismissal only for the identity accepted by the server', () => {
    const row = liveRow('s1', { attention: 'needs_input', notification_card: card() });
    const accepted = { s1: { card: true, target: JSON.stringify(row.notification_card!.dismissal) } };
    expect(inboxItems([row], accepted)).toHaveLength(0);
    const changed = { ...row, notification_card: card({ dismissal: { question: { turn_id: 'new', completed_ordinal: 8 } } }) };
    expect(inboxItems([changed], accepted)).toHaveLength(1);
    expect(inboxItems([{ ...row, notification_card: null, attention: 'failed', notification_dismissal: null }], accepted)).toHaveLength(1);
  });

  it('offers Unmute for an ignored card', async () => {
    const row = liveRow('s1', { notifications_ignored: true, notification_card: card() });
    const onMute = vi.fn().mockResolvedValue(undefined);
    render(<NotificationItem part="fallback" item={{ row, badge: 'needs_input', timestamp: NOW }} now={NOW} onDismiss={vi.fn()} onMute={onMute} />);
    fireEvent.click(screen.getByRole('button', { name: 'Unmute' }));
    await waitFor(() => expect(onMute).toHaveBeenCalledWith(row));
  });

  it('shows a compact question in Activity and a live form in Decisions', () => {
    hydrate([liveRow('s1', { attention: 'needs_input', notification_card: card({ has_decision_form: true, form: { source: 'elicitation', request_id: 'e1', message: 'Which colour?', raised_at_ms: NOW - 1000 } }), pending_elicitations: [{ id: 'e1', message: 'Which colour?', fields: [{ id: 'colour', title: 'Colour', kind: 'text', required: false }] }] })]);
    mockFetch({});
    render(<NotificationsView />);
    const item = screen.getAllByTestId('notification-s1').find(el => within(el).queryByText('Which colour?'))!;
    expect(within(item).getByText('Which colour?')).toBeInTheDocument();
    expect(within(item).getByRole('button', { name: 'Show form message' })).toBeInTheDocument();
    fireEvent.click(screen.getByRole('tab', { name: 'Decisions (1)' }));
    expect(screen.getByTestId('elicitation-card-s1')).toBeInTheDocument();
    expect(screen.getByRole('button', { name: 'Confirm selection' })).toBeInTheDocument();
  });

  it('mutes the session via the server action and removes it from Activity and Decisions when the stream confirms', async () => {
    const row = liveRow('s1', { attention: 'needs_input', notification_card: card({ has_decision_form: true, form: { source: 'elicitation', request_id: 'e1', message: 'Question', raised_at_ms: NOW } }) });
    hydrate([row]);
    const fetchMock = mockFetch({ '/api/v1/actions': () => new Response(null, { status: 202 }) });
    useUiStore.setState({ priorityTab: 'activity' });
    render(<NotificationsView />);
    fireEvent.click(screen.getByRole('button', { name: 'Mute' }));
    await waitFor(() => expect(actionCalls(fetchMock.calls)).toHaveLength(1));
    expect(actionCalls(fetchMock.calls)[0]).toEqual({ action: 'set-session-notifications-ignored', session_id: 's1', ignored: true });
    act(() => {
      hydrate([{ ...row, notifications_ignored: true }]);
    });
    expect(screen.queryAllByTestId('notification-s1')).toHaveLength(0);
    expect(screen.getByRole('tab', { name: 'Decisions (0)' })).toBeInTheDocument();
  });

  it('loads the full notification message lazily when a stack entry is expanded', async () => {
    useUiStore.setState({ priorityTab: 'activity' });
    hydrate([
      liveRow('s1', {
        title: 'Needs a decision',
        attention: 'needs_input',
        notification_card: card(),
      }),
    ]);
    const fetchMock = mockFetch({
      '/api/v1/sessions/s1/notification-message': () =>
        new Response(
          JSON.stringify({ session_id: 's1', text: '## Full message\n\n**bold detail**' }),
          { status: 200, headers: { 'content-type': 'application/json' } },
        ),
    });
    render(<NotificationsView />);

    expect(fetchMock.calls).toHaveLength(0);
    const item = screen.getByTestId('notification-s1');
    fireEvent.click(within(item).getByRole('button', { name: 'Show full message' }));

    await waitFor(() => expect(fetchMock.calls).toHaveLength(1));
    expect(fetchMock.calls[0].url).toContain('/api/v1/sessions/s1/notification-message');
    expect(fetchMock.calls[0].url).toContain('message_id=message-4');
    expect(await screen.findByRole('heading', { name: 'Full message' })).toBeInTheDocument();
    expect(screen.getByText('bold detail')).toBeInTheDocument();
  });

  it('loads only visible previews and reuses the text when expanded', async () => {
    const callbacks: IntersectionObserverCallback[] = [];
    class Observer {
      constructor(callback: IntersectionObserverCallback) { callbacks.push(callback); }
      observe() {}
      disconnect() {}
      unobserve() {}
    }
    vi.stubGlobal('IntersectionObserver', Observer);
    hydrate([liveRow('s1', { notification_card: card({ entries: [
      { completed_ordinal: 1, completed_at_ms: 1, kind: 'important', message: { found: 'first' } },
      { completed_ordinal: 2, completed_at_ms: 2, kind: 'important', message: { found: 'second' } },
    ] }) })]);
    const fetchMock = mockFetch({
      '/api/v1/sessions/s1/notification-message': () => new Response(JSON.stringify({ text: 'Readable message' }), { status: 200, headers: { 'content-type': 'application/json' } }),
    });
    render(<NotificationsView />);
    expect(fetchMock.calls).toHaveLength(0);
    act(() => callbacks[0]([{ isIntersecting: true } as IntersectionObserverEntry], {} as IntersectionObserver));
    expect(await screen.findByText('Readable message')).toBeInTheDocument();
    expect(fetchMock.calls).toHaveLength(1);
    fireEvent.click(screen.getAllByRole('button', { name: 'Show full message' })[0]);
    expect(fetchMock.calls).toHaveLength(1);
  });

  it('toggles Operator Away', async () => {
    hydrate([liveRow('s1', { title: 'Needs a decision', attention: 'needs_input' })], {
      auto_afk_minutes: 0,
      operator_away: false,
    });
    const fetchMock = mockFetch({
      '/api/v1/operator/away': () => new Response(null, { status: 204 }),
    });
    render(<NotificationsView />);

    fireEvent.click(screen.getByRole('button', { name: 'Go AFK' }));
    await waitFor(() => expect(fetchMock.calls).toHaveLength(1));
    expect(fetchMock.calls[0].url).toBe('/api/v1/operator/away');
    expect(fetchMock.calls[0].init?.method).toBe('PUT');
    expect(JSON.parse(String(fetchMock.calls[0].init?.body))).toEqual({ away: true });
  });

  it('shows the all-caught-up state when nothing is waiting', () => {
    hydrate([liveRow('s1', { attention: 'idle' })]);
    mockFetch({});
    render(<NotificationsView />);

    expect(screen.getByRole('heading', { name: 'All caught up' })).toBeInTheDocument();
    expect(screen.getByRole('button', { name: 'Open Workspaces' })).toBeInTheDocument();
  });

  it('suppresses muted history after unmute and shows later events', async () => {
    const baseRow = liveRow('s1', {
      title: 'Noisy',
      attention: 'important',
      notification_card: card(),
    });
    hydrate([baseRow]);
    const fetchMock = mockFetch({ '/api/v1/actions': () => new Response(null, { status: 202 }) });
    const stop = installActivitySinceViewed();
    const view = render(<NotificationsView />);

    fireEvent.click(within(screen.getByTestId('notification-s1')).getByRole('button', { name: 'Mute' }));
    await waitFor(() => expect(actionCalls(fetchMock.calls)).toHaveLength(1));

    // Server confirms mute, then later unmutes from another surface.
    act(() => {
      useSessionStore.setState({ sessionsById: { s1: { ...baseRow, notifications_ignored: true, notification_card: null } } });
    });
    expect(screen.queryAllByTestId('notification-s1')).toHaveLength(0);
    act(() => {
      useSessionStore.setState({ sessionsById: { s1: { ...baseRow, notifications_ignored: false } } });
    });
    expect(screen.queryByTestId('notification-s1')).not.toBeInTheDocument();
    act(() => useSessionStore.setState({ sessionsById: { s1: { ...baseRow, notification_card: card({ entries: [
      ...baseRow.notification_card!.entries,
      { completed_ordinal: 5, completed_at_ms: NOW, kind: 'important', message: 'none' },
    ] }) } } }));
    expect(screen.getByTestId('notification-s1')).toBeInTheDocument();
    view.unmount();
    stop();
  });

  it('keeps the Decisions link when dismissing the only Activity card leaves a live decision', async () => {
    hydrate([
      liveRow('s1', {
        title: 'Asker',
        attention: 'needs_input',
        notification_card: card({
          has_decision_form: true,
          form: { source: 'elicitation', request_id: 'e1', message: 'Pick one?', raised_at_ms: NOW - 1_000 },
        }),
      }),
    ]);
    mockFetch({ '/api/v1/actions': () => new Response(null, { status: 202 }) });
    render(<NotificationsView />);

    fireEvent.click(within(screen.getAllByTestId('notification-s1').at(-1)!).getByRole('button', { name: 'Dismiss' }));
    await waitFor(() => expect(screen.queryAllByTestId('notification-s1')).toHaveLength(0));
    expect(screen.getByRole('tab', { name: 'Decisions (1)' })).toBeInTheDocument();
    expect(within(screen.getByRole('tabpanel', { name: 'Activity' })).getByRole('button', { name: 'Decisions (1)' })).toBeInTheDocument();
  });

  it('preserves a newer server unmute when the stream advances before the Mute response resolves or on a cardless summary row', async () => {
    // 1. Live row where the stream delivers both mute and a later unmute before HTTP 202 resolves.
    const live = liveRow('s1', {
      title: 'Live',
      attention: 'important',
      notification_card: card(),
    });
    // 2. Cardless failed summary row (`detail: false`, `notification_card: null`)
    // that carries server-published `notifications_ignored` state across mute/unmute.
    const summary: SessionRow = {
      ...liveRow('s2', {
        title: 'Failed Parked',
        attention: 'failed',
        notification_card: null,
        notification_dismissal: null,
        has_error: true,
      }),
      detail: false,
      queued_prompt_count: 0,
      pending_elicitation_count: 0,
      pending_elicitation_ids: [],
    };
    useSessionStore.getState().handleSignedOut();
    useSessionStore.getState().applySnapshot(snapshot([live, summary], { sequence: 1, meta: { server_time_ms: NOW } }));
    useSessionStore.setState({ auth: 'signed_in' });
    let resolveLiveMute!: () => void;
    mockFetch({
      '/api/v1/actions': (_url, init) => {
        const body = JSON.parse(String(init?.body ?? '{}'));
        if (body.session_id === 's1') {
          return new Promise<Response>(resolve => {
            resolveLiveMute = () => resolve(new Response(null, { status: 202 }));
          });
        }
        return new Response(null, { status: 202 });
      },
    });
    const stop = installActivitySinceViewed();
    const view = render(<NotificationsView />);

    fireEvent.click(within(screen.getByTestId('notification-s1')).getByRole('button', { name: 'Mute' }));
    act(() => {
      useSessionStore.getState().applyFrame({
        kind: 'delta',
        from: { incarnation: 'inc', sequence: 1 },
        cursor: { incarnation: 'inc', sequence: 2 },
        metadata: metadata({ server_time_ms: NOW, revision: 2 }),
        sessions: [['s1', { ...live, notifications_ignored: true }]],
        detail_changed: [],
        interned: {},
      });
      useSessionStore.getState().applyFrame({
        kind: 'delta',
        from: { incarnation: 'inc', sequence: 2 },
        cursor: { incarnation: 'inc', sequence: 3 },
        metadata: metadata({ server_time_ms: NOW, revision: 3 }),
        sessions: [['s1', { ...live, notifications_ignored: false }]],
        detail_changed: [],
        interned: {},
      });
    });
    await act(async () => {
      resolveLiveMute();
    });
    expect(useSessionStore.getState().sessionsById.s1.notifications_ignored).toBe(false);
    expect(screen.queryByTestId('notification-s1')).not.toBeInTheDocument();

    fireEvent.click(within(screen.getByTestId('notification-s2')).getByRole('button', { name: 'Mute' }));
    act(() => {
      useSessionStore.getState().applyFrame({
        kind: 'delta',
        from: { incarnation: 'inc', sequence: 3 },
        cursor: { incarnation: 'inc', sequence: 4 },
        metadata: metadata({ server_time_ms: NOW, revision: 4 }),
        sessions: [['s2', { ...summary, notifications_ignored: true }]],
        detail_changed: [],
        interned: {},
      });
    });
    expect(screen.queryByTestId('notification-s2')).not.toBeInTheDocument();
    act(() => {
      useSessionStore.getState().applyFrame({
        kind: 'delta',
        from: { incarnation: 'inc', sequence: 4 },
        cursor: { incarnation: 'inc', sequence: 5 },
        metadata: metadata({ server_time_ms: NOW, revision: 5 }),
        sessions: [['s2', summary]],
        detail_changed: [],
        interned: {},
      });
    });
    expect(useSessionStore.getState().sessionsById.s2.notifications_ignored).not.toBe(true);
    expect(screen.queryByTestId('notification-s2')).not.toBeInTheDocument();
    act(() => {
      useSessionStore.getState().applyFrame({
        kind: 'delta',
        from: { incarnation: 'inc', sequence: 5 },
        cursor: { incarnation: 'inc', sequence: 6 },
        metadata: metadata({ server_time_ms: NOW, revision: 6 }),
        sessions: [
          ['s1', { ...live, notification_card: card({ entries: [
            ...live.notification_card!.entries,
            { completed_ordinal: 5, completed_at_ms: NOW, kind: 'important', message: 'none' },
          ] }) }],
          ['s2', { ...summary, attention: 'unreachable' }],
        ],
        detail_changed: [],
        interned: {},
      });
    });
    expect(screen.getByTestId('notification-s1')).toBeInTheDocument();
    expect(screen.getByTestId('notification-s2')).toBeInTheDocument();
    view.unmount();
    stop();
  });

  it('keeps a dismissed elicitation in Decisions alongside other Activity items', async () => {
    hydrate([
      liveRow('s1', {
        title: 'Asker',
        attention: 'needs_input',
        notification_card: card({
          has_decision_form: true,
          form: { source: 'elicitation', request_id: 'e1', message: 'Pick one?', raised_at_ms: NOW - 1_000 },
        }),
      }),
      liveRow('s2', {
        title: 'Other',
        attention: 'important',
        notification_card: card({ badge: 'important' }),
      }),
    ]);
    mockFetch({ '/api/v1/actions': () => new Response(null, { status: 202 }) });
    render(<NotificationsView />);

    expect(screen.getByTestId('notification-s2')).toBeInTheDocument();
    expect(screen.getByRole('tab', { name: 'Decisions (1)' })).toBeInTheDocument();
    fireEvent.click(within(screen.getAllByTestId('notification-s1').at(-1)!).getByRole('button', { name: 'Dismiss' }));
    await waitFor(() => expect(screen.queryAllByTestId('notification-s1')).toHaveLength(0));
    expect(screen.getByTestId('notification-s2')).toBeInTheDocument();
    expect(screen.getByRole('tab', { name: 'Activity (0)' })).toBeInTheDocument();
    expect(screen.getByRole('tab', { name: 'Decisions (1)' })).toBeInTheDocument();
  });

  it('includes visible work-complete cards in selectPriorityEntries and honors accepted dismissals', () => {
    const baseVerdict = liveRow('base').verdict;
    const workRow = liveRow('s2', {
      title: 'Finished worker',
      attention: 'idle',
      verdict: {
        ...baseVerdict,
        working: false,
        idle: true,
        subtree_idle: true,
        needs_person: false,
        work_complete: { episode_id: 'ep-1', idle_since_ms: NOW - 5_000, completed_ordinal: 4, completed_at_ms: NOW - 6_000 },
      },
    });
    const mutedWorkRow = liveRow('s3', {
      title: 'Muted worker',
      attention: 'idle',
      notifications_ignored: true,
      verdict: {
        ...baseVerdict,
        working: false,
        idle: true,
        subtree_idle: true,
        needs_person: false,
        work_complete: { episode_id: 'ep-2', idle_since_ms: NOW - 2_000, completed_ordinal: 5, completed_at_ms: NOW - 3_000 },
      },
    });
    hydrate([workRow, mutedWorkRow]);

    const initial = getPriorityActivityEntries();
    expect(initial).toHaveLength(1);
    expect(initial[0]).toMatchObject({
      kind: 'work_complete',
      id: 'work_complete:s2:ep-1',
      key: 'work_complete:s2:ep-1',
      timestampMs: NOW - 5_000,
    });

    act(() => {
      useSessionStore.setState({ acceptedWorkCompleteDismissals: { s2: 'ep-1' } });
    });
    expect(getPriorityActivityEntries()).toHaveLength(0);
  });
});
