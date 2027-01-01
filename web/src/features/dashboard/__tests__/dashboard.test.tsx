import { act, cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { SessionRow } from '../../../api/types';
import { useLifecycleModal } from '../../lifecycle/useLifecycleModal';
import { useSessionStore } from '../../../stores/useSessionStore';
import { readSelectedWorkspaceId, useUiStore } from '../../../stores/useUiStore';
import { BottomNav } from '../../../components/shell/BottomNav';
import { NavContent } from '../../../components/shell/NavContent';
import { cursor, jsonResponse, liveRow, metadata, mockFetch, priorityItem, priorityNotifications } from '../../../test-utils';
import DashboardView from '../DashboardView';

function hydrate(rows: SessionRow[], overrides: Parameters<typeof metadata>[0] = {}) {
  useSessionStore.getState().handleSignedOut();
  useSessionStore.setState({
    auth: 'signed_in',
    meta: metadata({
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
  localStorage.removeItem('mj.web.selected_workspace');
  useUiStore.setState({ selectedWorkspaceId: null });
  useLifecycleModal.setState({ modal: null });
  useUiStore.setState({
    layers: [],
    route: { name: 'workspace' },
    implicitRoute: false,
  });
});

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

describe('Workspaces dashboard', () => {
  it('shows the server display title until the peer is removed', () => {
    const first = liveRow('s1', { title: 'Task' });
    hydrate([{ ...first, display_title: 'Task · abcdef01' }, liveRow('s2', { title: 'Task', display_title: 'Task · abcdef02' })]);
    render(<DashboardView />);
    expect(screen.getByText('Task · abcdef01')).toBeInTheDocument();
    expect(screen.getByText('Task · abcdef02')).toBeInTheDocument();
    act(() => useSessionStore.setState({ sessionsById: { s1: first } }));
    expect(screen.getByText('Task')).toBeInTheDocument();
    expect(screen.queryByText('Task · abcdef01')).toBeNull();
  });

  it('refreshes both loaded child pages when a live child parks', async () => {
    const parent = liveRow('parent', { subagent_session_ids: ['c1', 'c2'] });
    hydrate([parent, liveRow('c1', { title: 'Live child', subagent_parent_id: 'parent' })]);
    let calls = 0;
    mockFetch({ '/api/v1/viewer/sessions': url => {
      calls++;
      const second = new URL(url, 'http://localhost').searchParams.has('cursor');
      const row = second ? liveRow('c2', { title: calls <= 2 ? 'Old page two' : 'Refreshed page two' }) : liveRow('c1', { title: calls <= 2 ? 'Stale child' : 'Parked child' });
      return jsonResponse({ sessions: !second && calls > 2 ? [row, liveRow('c3', { title: 'New parked child' })] : [row], total: 3, has_more: !second, ...(second ? {} : { next_cursor: 'page-2' }) });
    } });
    render(<DashboardView subagentParentId="parent" />);
    fireEvent.click(await screen.findByRole('button', { name: 'Load more' }));
    expect(await screen.findByText('Old page two')).toBeInTheDocument();
    act(() => useSessionStore.setState(state => ({ sessionsById: { parent: { ...parent, subagent_session_ids: ['c1', 'c2', 'c3'] } }, childCatalogEpochs: { ...state.childCatalogEpochs, parent: (state.childCatalogEpochs.parent ?? 0) + 1 } })));
    expect(await screen.findByText('Parked child')).toBeInTheDocument();
    expect(screen.getByText('Refreshed page two')).toBeInTheDocument();
    expect(screen.getByText('New parked child')).toBeInTheDocument();
    expect(calls).toBe(4);
  });

  it.each(['pending', 'loaded', 'error'])('clears child state on leaving a %s child dashboard', async mode => {
    hydrate([liveRow('parent', { workspace_id: 'w2', subagent_session_ids: ['c1'] })]);
    mockFetch({ '/api/v1/viewer/sessions': () => {
      if (mode === 'pending') return new Promise<Response>(() => {});
      if (mode === 'error') return jsonResponse({ error: 'Child load failed' }, { status: 500 });
      return jsonResponse({ sessions: [liveRow('c1')], total: 2, has_more: true, next_cursor: 'page-2' });
    } });
    const view = render(<DashboardView subagentParentId="parent" />);
    if (mode === 'loaded') expect(await screen.findByRole('button', { name: 'Load more' })).toBeInTheDocument();
    if (mode === 'error') expect(await screen.findByRole('alert')).toHaveTextContent('Child load failed');
    view.rerender(<DashboardView workspaceId="w1" />);
    expect(await screen.findByText('No sessions here yet')).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: 'Load more' })).not.toBeInTheDocument();
    expect(screen.queryByRole('alert')).not.toBeInTheDocument();
  });

  it('loads child pages on request, retries failures, and removes deleted children', async () => {
    const parent = liveRow('parent', { subagent_session_ids: ['c1', 'c2'], reviewer_session_ids: [] });
    hydrate([parent]);
    let firstAttempts = 0;
    let secondAttempts = 0;
    const { urls } = mockFetch({ '/api/v1/viewer/sessions': url => {
      const cursor = new URL(url, 'http://localhost').searchParams.get('cursor');
      if (!cursor) {
        if (++firstAttempts === 1) return new Response(JSON.stringify({ error: 'First page failed' }), { status: 500 });
        return jsonResponse({ sessions: [liveRow('c1', { title: 'First child' })], total: 2, has_more: true, next_cursor: 'page-2' });
      }
      if (++secondAttempts === 1) return new Response(JSON.stringify({ error: 'Second page failed' }), { status: 500 });
      return jsonResponse({ sessions: [liveRow('c2', { title: 'Second child' })], total: 2, has_more: false });
    } });
    render(<DashboardView subagentParentId="parent" />);
    expect(await screen.findByRole('alert')).toHaveTextContent('First page failed');
    fireEvent.click(within(screen.getByRole('alert')).getByRole('button', { name: 'Retry' }));
    expect(await screen.findByText('First child')).toBeInTheDocument();
    expect(urls().filter(url => url.includes('cursor=page-2'))).toHaveLength(0);
    fireEvent.click(screen.getByRole('button', { name: 'Load more' }));
    expect(await screen.findByRole('alert')).toHaveTextContent('Second page failed');
    fireEvent.click(within(screen.getByRole('alert')).getByRole('button', { name: 'Retry' }));
    expect(await screen.findByText('Second child')).toBeInTheDocument();
    act(() => useSessionStore.setState(state => ({ sessionsById: { ...state.sessionsById, parent: { ...parent, subagent_session_ids: ['c2'] } } })));
    expect(screen.queryByText('First child')).not.toBeInTheDocument();
    expect(screen.getByText('Second child')).toBeInTheDocument();
  });

  it('remembers a workspace across navigation and reload, and falls back when deleted', () => {
    hydrate([]);
    mockFetch({});
    const view = render(<><DashboardView /><BottomNav /><NavContent /></>);
    fireEvent.click(screen.getByRole('button', { name: 'Beta' }));
    expect(readSelectedWorkspaceId()).toBe('w2');
    fireEvent.click(screen.getAllByRole('button', { name: 'Targets' })[0]);
    fireEvent.click(screen.getAllByRole('button', { name: 'Sessions' })[0]);
    expect(useUiStore.getState().route).toEqual({ name: 'workspace', workspaceId: 'w2' });
    fireEvent.click(screen.getAllByRole('button', { name: 'Targets' })[0]);
    fireEvent.click(screen.getAllByRole('button', { name: 'Sessions' })[1]);
    expect(useUiStore.getState().route).toEqual({ name: 'workspace', workspaceId: 'w2' });
    act(() => hydrate([], { workspaces: [{ id: 'w1', name: 'Alpha', last_opened_at: '2026-11-25T10:00:00Z' }] }));
    fireEvent.click(screen.getAllByRole('button', { name: 'Sessions' })[0]);
    expect(useUiStore.getState().route).toEqual({ name: 'workspace' });
    view.unmount();
    render(<DashboardView />);
    fireEvent.click(screen.getByRole('button', { name: 'All workspaces' }));
    expect(readSelectedWorkspaceId()).toBeNull();
  });

  it('filters to one workspace and links New and Resume at that workspace', () => {
    hydrate([
      liveRow('a', { title: 'Alpha session', workspace_id: 'w1' }),
      liveRow('b', { title: 'Beta session', workspace_id: 'w2' }),
      liveRow('stopped', { title: 'Stopped session', workspace_id: 'w1', verdict: { ...liveRow('stopped').verdict, live_dashboard: false } }),
    ]);
    mockFetch({});
    render(<DashboardView workspaceId="w1" />);

    expect(screen.getByTestId('session-card-a')).toBeInTheDocument();
    expect(screen.queryByTestId('session-card-b')).not.toBeInTheDocument();
    expect(screen.queryByTestId('session-card-stopped')).not.toBeInTheDocument();
    expect(screen.getByRole('heading', { name: 'Alpha' })).toBeInTheDocument();
    expect(screen.getByRole('link', { name: /New session/ })).toHaveAttribute(
      'href',
      '#workspace/w1/new',
    );
    expect(screen.getByRole('link', { name: /Resume/ })).toHaveAttribute(
      'href',
      '#workspace/w1/resume',
    );

    fireEvent.click(screen.getByRole('button', { name: 'All workspaces' }));
    expect(useUiStore.getState().route).toEqual({ name: 'workspace' });

    cleanup();
    render(<DashboardView />);
    expect(screen.getByTestId('session-card-a')).toBeInTheDocument();
    expect(screen.getByTestId('session-card-b')).toBeInTheDocument();
  });

  it('orders Notification-card sessions first, then by last message time, ignoring bare attention', () => {
    const card = (sessionId: string, overrides = {}) => priorityItem({ id: `reply:${sessionId}:r1`, session_id: sessionId, ...overrides });
    hydrate([
      liveRow('working', { attention: 'working', created_at: '2026-01-05T00:00:00Z' }),
      liveRow('older-flag', { attention: 'needs_input', last_message_at_ms: Date.parse('2026-01-01T00:00:00Z') }),
      liveRow('newer-flag', { attention: 'unread', created_at: '2026-01-03T00:00:00Z' }),
      liveRow('idle', { attention: 'idle', last_message_at_ms: Date.parse('2026-01-06T00:00:00Z') }),
      liveRow('tie-b', { attention: 'idle', title: 'Same', last_message_at_ms: Date.parse('2026-01-02T00:00:00Z') }),
      liveRow('tie-a', { attention: 'needs_input', title: 'Same', last_message_at_ms: Date.parse('2026-01-02T00:00:00Z') }),
      liveRow('carded-old', { attention: 'idle', last_message_at_ms: Date.parse('2025-12-01T00:00:00Z') }),
      liveRow('carded-new', { attention: 'idle', last_message_at_ms: Date.parse('2025-12-02T00:00:00Z') }),
      liveRow('target', { attention: 'idle', last_message_at_ms: Date.parse('2025-11-01T00:00:00Z') }),
      liveRow('dismissed', { attention: 'idle', last_message_at_ms: Date.parse('2025-10-01T00:00:00Z') }),
    ], {
      priority_notifications: priorityNotifications([
        card('carded-old'),
        card('carded-new'),
        card('elsewhere', { id: 'reply:elsewhere:r1', target_session_id: 'target' }),
        card('dismissed'),
      ]),
    });
    // A dismiss already in flight stops elevating the session at once.
    useSessionStore.setState({ pendingPriorityActions: { 'reply:dismissed:r1|dismiss': { incarnation: 'inc', status: 'in_flight' } } });
    mockFetch({});
    render(<DashboardView />);
    expect(screen.getAllByTestId(/^session-card-/).map(card => card.dataset.testid)).toEqual([
      'session-card-carded-new', 'session-card-carded-old', 'session-card-target',
      'session-card-idle', 'session-card-working', 'session-card-newer-flag', 'session-card-tie-a', 'session-card-tie-b', 'session-card-older-flag', 'session-card-dismissed',
    ]);
  });

  it('shows active counts and keeps historical children reachable in actions', () => {
    const base = liveRow('idle');
    hydrate([
      liveRow('idle', { title: 'Idle parent', subagent_session_ids: ['child', 'review'], reviewer_session_ids: ['review'], verdict: { ...base.verdict, waiting_for: 'CI results', working_descendants: 0, working_children: 0 } }),
      liveRow('child', { subagent_parent_id: 'idle', active: false }),
      liveRow('review', { subagent_parent_id: 'idle', active: true, verdict: { ...base.verdict, working: false } }),
      liveRow('busy', { title: 'Busy parent', subagent_session_ids: ['managed'], verdict: { ...base.verdict, working_descendants: 3, working_children: 2 } }),
    ]);
    mockFetch({});
    render(<DashboardView />);
    const idle = within(screen.getByTestId('session-card-idle'));
    expect(idle.getByText('Waiting for: CI results')).toBeInTheDocument();
    expect(idle.queryByRole('button', { name: /sub-agent|reviewer/i })).not.toBeInTheDocument();
    fireEvent.click(idle.getByRole('button', { name: 'Actions for Idle parent' }));
    fireEvent.click(idle.getByRole('menuitem', { name: 'Sub-agents' }));
    expect(useUiStore.getState().route).toEqual({ name: 'workspace', subagentParentId: 'idle' });
    fireEvent.click(idle.getByRole('button', { name: 'Actions for Idle parent' }));
    fireEvent.click(idle.getByRole('menuitem', { name: 'Reviewers' }));
    expect(useUiStore.getState().route).toEqual({ name: 'workspace', subagentParentId: 'idle', childKind: 'reviewer' });
    fireEvent.click(within(screen.getByTestId('session-card-busy')).getByRole('button', { name: /2 sub-agents/ }));
    expect(useUiStore.getState().route).toEqual({ name: 'workspace', subagentParentId: 'busy' });
  });

  it('opens the conversation for a native-only sub-agent count', () => {
    const base = liveRow('native');
    hydrate([liveRow('native', { title: 'Native parent', verdict: { ...base.verdict, working_children: 2 } })]);
    mockFetch({});
    render(<DashboardView />);
    fireEvent.click(within(screen.getByTestId('session-card-native')).getByRole('button', { name: '2 sub-agents' }));
    expect(useUiStore.getState().route).toEqual({ name: 'conversation', sessionId: 'native' });
  });

  it('counts working reviewers without inflating the worker pill or counting parked reviewers', () => {
    const base = liveRow('parent');
    hydrate([
      liveRow('parent', { title: 'Parent', subagent_session_ids: ['r1', 'r2'], reviewer_session_ids: ['r1', 'r2'], verdict: { ...base.verdict, working_descendants: 1, working_children: 0 } }),
      liveRow('r1', { subagent_parent_id: 'parent', active: true, verdict: { ...base.verdict, working: true } }),
      liveRow('r2', { subagent_parent_id: 'parent', active: true, verdict: { ...base.verdict, working: false } }),
      liveRow('missing', { title: 'Missing reviewers', reviewer_session_ids: ['r3', 'r4'], verdict: { ...base.verdict, review_working: true } }),
      liveRow('historical', { title: 'Historical reviewers', reviewer_session_ids: ['r5'], verdict: { ...base.verdict, review_working: true } }),
      liveRow('r5', { subagent_parent_id: 'historical', active: true, verdict: { ...base.verdict, working: false } }),
    ]);
    mockFetch({});
    render(<DashboardView />);
    const parent = within(screen.getByTestId('session-card-parent'));
    expect(parent.queryByRole('button', { name: /sub-agent/ })).not.toBeInTheDocument();
    fireEvent.click(parent.getByRole('button', { name: '1 reviewer' }));
    expect(useUiStore.getState().route).toEqual({ name: 'workspace', subagentParentId: 'parent', childKind: 'reviewer' });
    for (const id of ['missing', 'historical']) {
      const card = within(screen.getByTestId(`session-card-${id}`));
      expect(card.getByRole('button', { name: 'Reviewing' })).toBeInTheDocument();
      expect(card.queryByRole('button', { name: /[0-9]+ reviewers?/ })).not.toBeInTheDocument();
      fireEvent.click(card.getByRole('button', { name: /Actions for/ }));
      expect(card.queryByRole('menuitem', { name: 'Reviewers' })).not.toBeInTheDocument();
      fireEvent.click(card.getByRole('button', { name: /Actions for/ }));
    }
  });

  it('opens a stopped sub-agent from its card as a conversation, not a resume', () => {
    const live = liveRow('c1');
    hydrate([
      liveRow('p', { title: 'Parent session', workspace_id: 'w1', subagent_session_ids: ['c1'] }),
      liveRow('c1', {
        title: 'Stopped child',
        workspace_id: 'w1',
        subagent_parent_id: 'p',
        lifecycle: 'suspended',
        capabilities: { ...live.capabilities, open: false, read_history: true, resume: false },
      }),
    ]);
    mockFetch({});
    render(<DashboardView subagentParentId="p" />);

    fireEvent.click(screen.getByRole('button', { name: 'Stopped child' }));
    expect(useUiStore.getState().route).toEqual({ name: 'conversation', sessionId: 'c1' });
  });

  it('shows a parent virtual sub-agent workspace and breadcrumbs back to the parent', () => {
    hydrate([
      liveRow('p', {
        title: 'Parent session',
        workspace_id: 'w1',
        subagent_session_ids: ['c1', 'c2'],
        reviewer_session_ids: ['c2'],
      }),
      liveRow('c1', {
        title: 'Worker child',
        workspace_id: 'w1',
        subagent_parent_id: 'p',
      }),
      liveRow('c2', {
        title: 'Review child',
        workspace_id: 'w1',
        subagent_parent_id: 'p',
      }),
    ]);
    mockFetch({});
    const view = render(<DashboardView subagentParentId="p" />);

    expect(screen.getByTestId('session-card-c1')).toBeInTheDocument();
    expect(screen.queryByTestId('session-card-c2')).not.toBeInTheDocument();
    expect(screen.queryByTestId('session-card-p')).not.toBeInTheDocument();
    expect(screen.getByText('Sub-agents')).toBeInTheDocument();

    fireEvent.click(screen.getByRole('button', { name: /Parent session/ }));
    expect(useUiStore.getState().route).toEqual({ name: 'conversation', sessionId: 'p' });

    view.unmount();
    render(<DashboardView subagentParentId="p" childKind="reviewer" />);
    expect(screen.getByTestId('session-card-c2')).toBeInTheDocument();
    expect(screen.queryByTestId('session-card-c1')).not.toBeInTheDocument();
    expect(screen.getByText('Reviewers')).toBeInTheDocument();
  });

  it.each([true, false])('gates Retry move on the Move capability (%s)', offered => {
    const row = liveRow('s1');
    row.capabilities.move_session = offered;
    row.verdict.move_session = 'move_queue_held';
    row.verdict.move_queue_held = true;
    row.verdict.move_retry = true;
    hydrate([row]);
    render(<DashboardView workspaceId="w1" />);

    fireEvent.click(screen.getByRole('button', { name: 'Actions for Session s1' }));
    if (!offered) {
      expect(screen.queryByRole('menuitem', { name: /move/i })).not.toBeInTheDocument();
      return;
    }
    fireEvent.click(screen.getByRole('menuitem', { name: 'Retry move' }));
    expect(useUiStore.getState().route).toEqual({ name: 'move', workspaceId: 'w1', sessionId: 's1' });
  });

  it('renders only capability-gated quick actions and routes modal and direct actions', async () => {
    const base = liveRow('s1', { title: 'Capability session', workspace_id: 'w1' });
    hydrate([
      liveRow('s1', {
        title: 'Capability session',
        workspace_id: 'w1',
        capabilities: {
          ...base.capabilities,
          open: true,
          move_session: true,
          rename: true,
          restart: true,
          change_workspace: false,
          container_settings: false,
          suspend: false,
          destroy: false,
        },
      }),
    ]);
    const fetchMock = mockFetch({
      '/api/v1/actions': () => new Response(null, { status: 202 }),
    });
    render(<DashboardView workspaceId="w1" />);

    fireEvent.click(screen.getByRole('button', { name: /Actions for Capability session/ }));
    expect(screen.getByRole('menuitem', { name: 'Rename…' })).toBeInTheDocument();
    expect(screen.getByRole('menuitem', { name: 'Move…' })).toBeInTheDocument();
    expect(screen.getByRole('menuitem', { name: 'Restart agent' })).toBeInTheDocument();
    expect(screen.queryByRole('menuitem', { name: 'Suspend…' })).not.toBeInTheDocument();
    expect(screen.queryByRole('menuitem', { name: 'Destroy…' })).not.toBeInTheDocument();
    expect(screen.queryByRole('menuitem', { name: 'Change workspace…' })).not.toBeInTheDocument();
    expect(screen.queryByRole('menuitem', { name: 'Container settings…' })).not.toBeInTheDocument();

    fireEvent.click(screen.getByRole('menuitem', { name: 'Rename…' }));
    expect(useLifecycleModal.getState().modal).toEqual({ kind: 'rename', sessionId: 's1' });

    fireEvent.click(screen.getByRole('button', { name: /Actions for Capability session/ }));
    fireEvent.click(screen.getByRole('menuitem', { name: 'Restart agent' }));
    await waitFor(() => expect(actionCalls(fetchMock.calls)).toHaveLength(1));
    expect(actionCalls(fetchMock.calls)[0]).toEqual({ action: 'restart', session_id: 's1' });
  });

  it.each([
    ['held', /Only Destroy can go on/, false, undefined],
    ['committed', /Retry the upgrade or destroy the session/, true, null],
    ['committed', /A container upgrade is in progress/, false, 'moving'],
  ] as const)('explains a %s container upgrade on the card and offers the retry only when published', (disposition, text, retry, transition) => {
    const base = liveRow('s1', { title: 'Upgrading', workspace_id: 'w1', lifecycle: 'failed' });
    hydrate([
      liveRow('s1', {
        title: 'Upgrading',
        workspace_id: 'w1',
        lifecycle: 'failed',
        verdict: { ...base.verdict, container_upgrade: disposition, transition },
        capabilities: {
          ...base.capabilities,
          open: false,
          resume: false,
          destroy: true,
          read_history: false,
          retry_container_upgrade: retry || undefined,
        },
      }),
    ]);
    mockFetch({});
    render(<DashboardView workspaceId="w1" />);

    expect(screen.getByTestId('container-upgrade-hold')).toHaveTextContent(text);
    fireEvent.click(screen.getByText('Upgrading'));
    expect(useUiStore.getState().route).toEqual({ name: 'resume', workspaceId: 'w1', sessionId: 's1' });
    fireEvent.click(screen.getByRole('button', { name: /Actions for Upgrading/ }));
    expect(screen.queryByRole('menuitem', { name: 'Resume session' })).toBeNull();
    expect(screen.getByRole('menuitem', { name: 'Destroy…' })).toBeInTheDocument();
    expect(screen.getByRole('menuitem', { name: transition ? 'Details' : 'Recovery options' })).toBeInTheDocument();
    const retryItem = screen.queryByRole('menuitem', { name: 'Retry container upgrade…' });
    expect(Boolean(retryItem)).toBe(retry);
    if (retryItem) {
      fireEvent.click(retryItem);
      expect(useLifecycleModal.getState().modal).toEqual({ kind: 'retry-container-upgrade', sessionId: 's1' });
    }
  });

  it('shows and dismisses runtime notices and launch failures', () => {
    hydrate([liveRow('s1', { title: 'A session', workspace_id: 'w1' })], {
      notices: [{ id: 1, session_id: 's1', text: 'Disk is almost full.' }],
      launch_failures: [
        { id: 'failure-1', workspace_id: 'w1', error: 'Could not clone the repository.' },
      ],
    });
    mockFetch({});
    render(<DashboardView workspaceId="w1" />);

    expect(screen.getByText('Disk is almost full.')).toBeInTheDocument();
    expect(screen.getByText('A session could not be started')).toBeInTheDocument();
    expect(screen.getByText('Could not clone the repository.')).toBeInTheDocument();

    fireEvent.click(screen.getByRole('button', { name: 'Dismiss notice' }));
    expect(screen.queryByText('Disk is almost full.')).not.toBeInTheDocument();
    fireEvent.click(screen.getByRole('button', { name: 'Dismiss launch failure' }));
    expect(screen.queryByText('A session could not be started')).not.toBeInTheDocument();
  });

  it('shows a replacement daemon\'s notice whose id matches a dismissed one', () => {
    hydrate([liveRow('s1', { title: 'A session', workspace_id: 'w1' })], {
      notices: [{ id: 1, session_id: 's1', text: 'Disk is almost full.' }],
    });
    useSessionStore.setState({ snapshotIncarnation: 'first' });
    mockFetch({});
    render(<DashboardView workspaceId="w1" />);

    fireEvent.click(screen.getByRole('button', { name: 'Dismiss notice' }));
    expect(screen.queryByText('Disk is almost full.')).not.toBeInTheDocument();

    // The replacement daemon numbers its notices from one again.
    act(() => {
      useSessionStore.setState(state => ({
        meta: { ...state.meta!, notices: [{ id: 1, session_id: 's1', text: 'Checkpoint failed.' }] },
        snapshotIncarnation: 'second',
      }));
    });
    expect(screen.getByText('Checkpoint failed.')).toBeInTheDocument();

    fireEvent.click(screen.getByRole('button', { name: 'Dismiss notice' }));
    expect(screen.queryByText('Checkpoint failed.')).not.toBeInTheDocument();
  });

  it('refreshes a stale on-demand parent row so newly linked children appear', async () => {
    hydrate([]);
    useSessionStore.setState({ cursor: cursor(1) });
    let parentChildren = ['c1'];
    mockFetch({
      '/api/v1/sessions/p/row': () =>
        jsonResponse({
          row: liveRow('p', {
            title: 'Stopped parent',
            workspace_id: 'w1',
            lifecycle: 'suspended',
            subagent_session_ids: parentChildren,
          }),
        }),
      '/api/v1/viewer/sessions': () =>
        jsonResponse({
          sessions: parentChildren.map(id =>
            liveRow(id, {
              title: id === 'c1' ? 'First child' : 'Second child',
              workspace_id: 'w1',
              subagent_parent_id: 'p',
            }),
          ),
          total: parentChildren.length,
          has_more: false,
        }),
    });
    render(<DashboardView subagentParentId="p" />);
    expect(await screen.findByText('First child')).toBeInTheDocument();
    expect(screen.queryByText('Second child')).not.toBeInTheDocument();

    parentChildren = ['c1', 'c2'];
    act(() => {
      useSessionStore.getState().applyFrame({
        kind: 'delta',
        from: cursor(1),
        cursor: cursor(2),
        metadata: { revision: 2, server_time_ms: 2, generated_at: 't2' },
        sessions: [],
        detail_changed: ['p'],
        interned: {},
        children_changed_parents: ['p'],
      });
    });
    expect(await screen.findByText('Second child')).toBeInTheDocument();
  });

  it('shows loading instead of absent/empty copy while an excluded parent loads, and surfaces fetch errors', async () => {
    hydrate([]);
    let resolveParent!: (response: Response) => void;
    mockFetch({
      '/api/v1/sessions/p-excluded/row': () =>
        new Promise<Response>(resolve => {
          resolveParent = resolve;
        }),
      '/api/v1/viewer/sessions': () =>
        jsonResponse({
          sessions: [
            liveRow('c1', { title: 'Parked child', workspace_id: 'w1', subagent_parent_id: 'p-excluded' }),
          ],
          total: 1,
          has_more: false,
        }),
    });

    const view = render(<DashboardView subagentParentId="p-excluded" />);
    expect(screen.getByText('Loading sessions…')).toBeInTheDocument();
    expect(screen.queryByText(/no longer available/i)).not.toBeInTheDocument();
    expect(screen.queryByText('No sub-agents yet')).not.toBeInTheDocument();

    await act(async () =>
      resolveParent(
        jsonResponse({
          row: liveRow('p-excluded', {
            title: 'Excluded parent',
            workspace_id: 'w1',
            lifecycle: 'suspended',
            subagent_session_ids: ['c1'],
          }),
        }),
      ),
    );
    expect(await screen.findByText('Parked child')).toBeInTheDocument();
    expect(screen.queryByText('Loading sessions…')).not.toBeInTheDocument();
    view.unmount();

    let attempts = 0;
    mockFetch({
      '/api/v1/sessions/p-missing/row': () => {
        attempts += 1;
        if (attempts === 1) return jsonResponse({ error: 'session not found' }, { status: 500 });
        return jsonResponse({
          row: liveRow('p-missing', {
            title: 'Recovered parent',
            workspace_id: 'w1',
            lifecycle: 'suspended',
            subagent_session_ids: ['c2'],
          }),
        });
      },
      '/api/v1/viewer/sessions': () =>
        jsonResponse({
          sessions: [liveRow('c2', { title: 'Recovered child', workspace_id: 'w1', subagent_parent_id: 'p-missing' })],
          total: 1,
          has_more: false,
        }),
    });
    render(<DashboardView subagentParentId="p-missing" />);
    expect(await screen.findByRole('alert')).toHaveTextContent(/Could not load the parent session:.*session not found/);
    expect(screen.queryByText('No sub-agents yet')).not.toBeInTheDocument();
    fireEvent.click(screen.getByRole('button', { name: 'Retry' }));
    expect(await screen.findByRole('button', { name: /Recovered parent/ })).toBeInTheDocument();
    expect(screen.getByText('Recovered child')).toBeInTheDocument();
    expect(attempts).toBe(2);
  });

  it('mutes and unmutes sessions from the workspace session menu and shows the Muted badge', async () => {
    const row = liveRow('s1', { title: 'Chatty', workspace_id: 'w1', notifications_ignored: true });
    hydrate([row]);
    const fetchMock = mockFetch({
      '/api/v1/actions': () => new Response(null, { status: 202 }),
    });
    render(<DashboardView workspaceId="w1" />);

    expect(screen.getByText('Muted')).toBeInTheDocument();
    fireEvent.click(screen.getByRole('button', { name: /Actions for Chatty/ }));
    fireEvent.click(screen.getByRole('menuitem', { name: 'Unmute' }));

    await waitFor(() => expect(actionCalls(fetchMock.calls)).toHaveLength(1));
    expect(actionCalls(fetchMock.calls)[0]).toEqual({
      action: 'set-session-notifications-ignored',
      session_id: 's1',
      ignored: false,
    });
    act(() => {
      hydrate([{ ...row, notifications_ignored: false, work_complete_ignored: true }]);
    });
    expect(screen.queryByText('Muted')).not.toBeInTheDocument();

    fireEvent.click(screen.getByRole('button', { name: /Actions for Chatty/ }));
    expect(screen.getByRole('menuitem', { name: 'Mute' })).toBeInTheDocument();
    fireEvent.click(screen.getByRole('menuitem', { name: 'Show answers and work completions in Notifications' }));
    await waitFor(() => expect(actionCalls(fetchMock.calls)[1]).toEqual({
      action: 'set-session-notifications-ignored', session_id: 's1', work_complete_only: true, ignored: false,
    }));
  });

  it('dismisses a failure from the session card menu', async () => {
    const failure = { generation: 3, state: 'error' };
    const row = liveRow('failed', { title: 'Failed worker', attention: 'failed', notification_dismissal: { failure } });
    hydrate([row]);
    const fetchMock = mockFetch({ '/api/v1/actions': () => new Response(null, { status: 202 }) });
    render(<DashboardView />);
    fireEvent.click(screen.getByRole('button', { name: 'Actions for Failed worker' }));
    fireEvent.click(screen.getByRole('menuitem', { name: 'Dismiss failure' }));
    await waitFor(() => expect(actionCalls(fetchMock.calls)).toEqual([
      { action: 'dismiss-notification', session_id: 'failed', target: { failure } },
    ]));
  });
});

it('keeps the needs-input tone while a decision session is working', async () => {
  const { sessionActivityLabel, statusTone } = await import('../SessionCard');
  const base = liveRow('decision', { attention: 'needs_input', notification_card: null });
  const row = { ...base, verdict: { ...base.verdict, working: true } };
  expect(statusTone(row)).toBe('waiting');
  expect(sessionActivityLabel(row, 0)).toBe('Working');
});


it('says a sub-agent is disconnected instead of Idle, but only when nothing under the session is working', async () => {
  const { sessionActivityLabel } = await import('../SessionCard');
  const base = liveRow('parent', { activity: 'Idle', activity_details: { kind: 'idle' }, is_idle: true, attention: 'idle' });
  const disconnected = { ...base, verdict: { ...base.verdict, idle: true, working: false, descendants_disconnected: true } };
  expect(sessionActivityLabel(disconnected, 0)).toBe('Sub-agent disconnected');
  // A sibling that is really working is what the row reports.
  const working = { ...disconnected, verdict: { ...disconnected.verdict, working: true } };
  expect(sessionActivityLabel(working, 0)).toBe('Working');
  // A session that needs a person keeps its own label.
  const asking = { ...disconnected, attention: 'needs_input' as const };
  expect(sessionActivityLabel(asking, 0)).not.toBe('Sub-agent disconnected');
});

it('uses the daemon working verdict over a stale raw idle activity', async () => {
  const { sessionActivityLabel } = await import('../SessionCard');
  const base = liveRow('connected', { activity: 'Idle', activity_details: { kind: 'idle' }, is_idle: false });
  const row = { ...base, verdict: { ...base.verdict, working: true } };
  expect(sessionActivityLabel(row, 0)).toBe('Working');
  expect(sessionActivityLabel({ ...row, activity: 'Checking quota', activity_details: { kind: 'turn' } }, 0)).toBe('Checking quota');
  const legacy = { ...row, activity_details: { state: 'idle' } } as unknown as SessionRow;
  expect(sessionActivityLabel(legacy, 0)).toBe('Working');
});

it('keeps Suspended status text when a suspended session has a pending decision', async () => {
  const { sessionActivityLabel, statusTone } = await import('../SessionCard');
  const row = liveRow('suspended-decision', { lifecycle: 'suspended', state: 'stopped', attention: 'needs_input', is_idle: false, activity: '' });
  expect(statusTone(row)).toBe('waiting');
  expect(sessionActivityLabel(row, 0)).toBe('Suspended');
});

it('keeps the spaces of a session card location and shows every character', async () => {
  const { SessionCard } = await import('../SessionCard');
  const exact = (text: string) => text;
  const name = ' t1/my  app\tx\ny\x1b[2J\u202E ';
  const shown = '" t1/my  app\\tx\\ny\\x1b[2J\\u202e "';
  render(<SessionCard session={liveRow('s1', { display_location: name })} />);
  expect(screen.getByText(shown, { normalizer: exact })).toHaveClass('whitespace-pre-wrap');
});
