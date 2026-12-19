import { act, cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { afterEach, beforeAll, beforeEach, describe, expect, it, vi } from 'vitest';
import type { DecisionCard, EntryMessage, NotificationCard, SessionRow, ViewerSession } from '../../../api/types';
import { RouteOutlet } from '../../../components/shell/RouteOutlet';
import { AppShell } from '../../../components/shell/AppShell';
import { ToastContainer } from '../../../components/shell/ToastContainer';
import { NAV_ITEMS } from '../../../components/shell/NavContent';
import { routeTitle } from '../../../components/shell/routeMeta';
import { attentionCount } from '../../../stores/selectors';
import { decisionSessionGroups, flattenDecisionGroups, hasLiveElicitation, projectActivity, activityEntries } from '../notificationsLogic';
import { pruneElicitationSubmissionsForSessions, useSessionStore } from '../../../stores/useSessionStore';
import { useUiStore, type Route } from '../../../stores/useUiStore';
import { installActivitySinceViewed } from '../../../stores/activitySinceViewed';
import { jsonResponse, liveRow, loadScreens, metadata, mockFetch, summaryRow } from '../../../test-utils';
import { ElicitationHost } from '../../elicitation/ElicitationHost';
import NotificationsView from '../NotificationsView';
import { useLifecycleModal } from '../../lifecycle/useLifecycleModal';

const NOW = Date.parse('2026-11-25T12:00:00Z');

const notification = (overrides: Partial<NotificationCard> = {}): NotificationCard => ({
  badge: 'needs_input',
  entries: [],
  dismissal: { question: { turn_id: 't', completed_ordinal: 1 } },
  holder: null,
  form: null,
  since_ms: NOW - 10_000,
  ...overrides,
});

const elicitationRow = (id: string, overrides: Partial<ViewerSession> = {}): ViewerSession =>
  liveRow(id, {
    notification_card: {
      badge: 'needs_input',
      entries: [],
      dismissal: null,
      holder: null,
      has_decision_form: true,
      form: { source: 'elicitation', request_id: 'e1', message: 'Which colour?' },
    },
    pending_elicitations: [
      {
        id: 'e1',
        message: 'Which colour?',
        fields: [{ id: 'colour', title: 'Colour', kind: 'text', required: false }],
      },
    ],
    ...overrides,
  });

const decision = (id: string, sessionId: string, created: number, extra: Partial<DecisionCard> = {}): DecisionCard => ({
  decision_id: id,
  session_id: sessionId,
  status: 'open',
  created_at_ms: created,
  updated_at_ms: created,
  headline: `Decide ${id}`,
  options: [{ id: 'a', label: 'Alpha' }],
  ...extra,
});

function hydrate(rows: SessionRow[], cards: DecisionCard[]) {
  useSessionStore.getState().handleSignedOut();
  useSessionStore.setState({
    auth: 'signed_in',
    meta: metadata({ server_time_ms: NOW, auto_afk_minutes: 0, workspaces: [] }),
    sessionsById: Object.fromEntries(rows.map(row => [row.id, row])),
    decisionCards: cards,
  });
}

const order = () =>
  screen.getAllByRole('listitem').map(item => within(item).queryByRole('heading')?.textContent ?? item.textContent);

/** jsdom has no layout: back `scrollTop` with a map, and optionally stack entries 100px apart. */
function fakeLayout(options: { stack?: boolean; bar?: number } = {}): () => void {
  const original = Object.getOwnPropertyDescriptor(Element.prototype, 'scrollTop')!;
  const originalRect = Element.prototype.getBoundingClientRect;
  const tops = new WeakMap<Element, number>();
  Object.defineProperty(Element.prototype, 'scrollTop', {
    configurable: true,
    get() { return tops.get(this) ?? 0; },
    set(value: number) { tops.set(this, value); },
  });
  if (options.stack) {
    Element.prototype.getBoundingClientRect = function (this: Element) {
      const make = (top: number, height: number) => ({ top, bottom: top + height, height, left: 0, right: 0, width: 0, x: 0, y: top, toJSON: () => ({}) }) as DOMRect;
      const scrolled = document.querySelector('main')?.scrollTop ?? 0;
      if (this.tagName === 'MAIN') return make(0, 400);
      if (this.hasAttribute('data-priority-controls')) return make(0, options.bar ?? 0);
      if (this.matches('[data-priority-session-name]')) {
        const entry = this.closest('[data-priority-entry]');
        const index = Array.from(document.querySelectorAll('[data-priority-entry]')).indexOf(entry!);
        return index < 0 ? make(0, 0) : make(index * 100 - scrolled + 6, 20);
      }
      if (this.matches('button, a, input, select, textarea, summary')) {
        const entry = this.closest('[data-priority-entry]');
        const index = Array.from(document.querySelectorAll('[data-priority-entry]')).indexOf(entry!);
        return index < 0 ? make(0, 0) : make(index * 100 - scrolled + 8, 32);
      }
      const cards = Array.from(document.querySelectorAll('[data-decision-id]'));
      if (this.hasAttribute('data-decision-session-group')) {
        const first = cards.indexOf(this.querySelector('[data-decision-id]')!);
        return make(first * 100 - 30 - scrolled, 30 + this.querySelectorAll('[data-decision-id]').length * 100);
      }
      const index = Array.from(document.querySelectorAll('[data-priority-entry]')).indexOf(this);
      return index < 0 ? make(0, 0) : make(index * 100 - scrolled, 100);
    };
  }
  return () => {
    Object.defineProperty(Element.prototype, 'scrollTop', original);
    Element.prototype.getBoundingClientRect = originalRect;
  };
}

/** Simulate the scrollport, a frame, and ResizeObserver without jsdom layout. */
function fakeActivityLayout(bar = 0) {
  const restoreLayout = fakeLayout({ stack: true, bar });
  const height = Object.getOwnPropertyDescriptor(Element.prototype, 'scrollHeight');
  const client = Object.getOwnPropertyDescriptor(Element.prototype, 'clientHeight');
  let contentHeight = 800;
  let onResize: ResizeObserverCallback | undefined;
  let frame: FrameRequestCallback | undefined;
  vi.stubGlobal('requestAnimationFrame', (callback: FrameRequestCallback) => { frame = callback; return 1; });
  vi.stubGlobal('cancelAnimationFrame', () => { frame = undefined; });
  class Observer {
    constructor(callback: ResizeObserverCallback) { onResize = callback; }
    observe() {}
    disconnect() {}
  }
  vi.stubGlobal('ResizeObserver', Observer);
  Object.defineProperty(Element.prototype, 'scrollHeight', { configurable: true, get: () => contentHeight });
  Object.defineProperty(Element.prototype, 'clientHeight', { configurable: true, get: () => 400 });
  return {
    setHeight: (value: number) => { contentHeight = value; },
    resize: () => onResize?.([], {} as ResizeObserver),
    frame: () => { const callback = frame; frame = undefined; callback?.(0); },
    restore: () => {
      vi.unstubAllGlobals();
      if (height) Object.defineProperty(Element.prototype, 'scrollHeight', height);
      else delete (Element.prototype as unknown as { scrollHeight?: number }).scrollHeight;
      if (client) Object.defineProperty(Element.prototype, 'clientHeight', client);
      else delete (Element.prototype as unknown as { clientHeight?: number }).clientHeight;
      restoreLayout();
    },
  };
}

// Muted summary rows must not inflate the Priority badge.
it('counts review check-ins but not ordinary decisions on muted summary rows', () => {
  const row = { ...summaryRow('s1'), notifications_ignored: true } as SessionRow;
  const ordinary = decision('ordinary', 's1', NOW, { hidden_in_priority: true });
  hydrate([row], [ordinary]);
  expect(useSessionStore.getState().attentionCount).toBe(0);
  const checkin = decision('checkin', 's1', NOW, { kind: 'review_checkin' });
  useSessionStore.setState({ decisionCards: [ordinary, checkin] });
  expect(useSessionStore.getState().attentionCount).toBe(1);
});

const originalDispatch = useSessionStore.getState().dispatchAction;

beforeAll(loadScreens, 60_000);

beforeEach(() => {
  useUiStore.setState({ route: { name: 'priority' }, layers: [], toasts: [], priorityTab: 'activity', activeDecisionId: null, pendingDecisionId: null, priorityScrollTop: { activity: 0, decisions: 0 }, priorityAnchor: { activity: null, decisions: null }, decisionDrafts: {}, elicitationSubmissions: {} });
});
afterEach(() => {
  cleanup();
  // Tests that mock dispatch (draft/pending retention) must not leak it into
  // later tests that answer through the real fetch transport.
  useSessionStore.setState({ dispatchAction: originalDispatch });
  vi.unstubAllGlobals();
});

describe('Priority feed', () => {
  it('overrides the empty-state action for desktop and keeps workspace navigation by default', () => {
    hydrate([], []);
    const emptyAction = { label: 'Create desktop session', onClick: vi.fn() };
    render(<NotificationsView emptyAction={emptyAction} />);
    fireEvent.click(screen.getByRole('button', { name: 'Create desktop session' }));
    expect(emptyAction.onClick).toHaveBeenCalledTimes(1);
    expect(useUiStore.getState().route).toEqual({ name: 'priority' });

    cleanup();
    render(<NotificationsView />);
    fireEvent.click(screen.getByRole('button', { name: 'Open Workspaces' }));
    expect(useUiStore.getState().route).toEqual({ name: 'workspace' });
  });

  it('interleaves cards and notifications oldest first, notifications before decisions on a tie', () => {
    const rows = [
      liveRow('s1', { title: 'Old failure', attention: 'failed', last_message_at_ms: NOW - 5_000 }),
      liveRow('s2', { title: 'Tied failure', attention: 'failed', last_message_at_ms: NOW - 3_000 }),
      liveRow('s3', { title: 'Newest failure', attention: 'failed', last_message_at_ms: NOW - 1_000 }),
      liveRow('s4', { title: 'Quiet' }),
    ];
    const cards = [
      decision('b', 's4', NOW - 3_000),
      decision('a', 's4', NOW - 3_000),
      decision('c', 's4', NOW - 4_000),
    ];
    hydrate(rows, cards);
    render(<NotificationsView />);
    expect(order()).toEqual([expect.stringContaining('Old failure'), 'Decide c', expect.stringContaining('Tied failure'), 'Decide b', 'Decide a', expect.stringContaining('Newest failure')]);
    expect(screen.getByRole('heading', { level: 1 })).toHaveTextContent('Priority');
  });

  it('times a fallback notification by last activity, not last message, to match the Go TUI', () => {
    hydrate(
      [liveRow('s1', { title: 'Ran tools then failed', attention: 'failed', last_message_at_ms: NOW - 9_000, last_activity_at_ms: NOW - 1_000 }), liveRow('s2', { title: 'Quiet' })],
      [decision('d1', 's2', NOW - 5_000)],
    );
    render(<NotificationsView />);
    expect(order()).toEqual(['Decide d1', expect.stringContaining('Ran tools then failed')]);
  });

  it('orders equal-timestamp notifications by id, not by badge, to match the Go TUI', () => {
    const rows = [
      liveRow('b', { title: 'B', attention: 'needs_input', notification_card: notification({ since_ms: NOW }) }),
      liveRow('a', { title: 'A', attention: 'failed', last_message_at_ms: NOW }),
    ];
    for (const input of [rows, [...rows].reverse()]) {
      expect(activityEntries(input, [], []).map(entry => entry.id)).toEqual(['notification:b', 'failure:a:observed:0']);
    }
  });

  it('switches between Activity and Decisions, persists the tab, and offers a way back when no decisions are open', () => {
    hydrate([liveRow('s1', { title: 'Failure', attention: 'failed', last_message_at_ms: NOW })], []);
    render(<NotificationsView />);
    expect(screen.getByRole('tab', { name: 'Activity (0)' })).toHaveAttribute('aria-selected', 'true');
    fireEvent.click(screen.getByRole('tab', { name: 'Decisions (0)' }));
    expect(useUiStore.getState().priorityTab).toBe('decisions');
    expect(screen.getByText('No decisions waiting')).toBeInTheDocument();
    expect(screen.queryByText('Failure')).not.toBeInTheDocument();
    fireEvent.click(screen.getByRole('button', { name: 'Activity (0)' }));
    expect(useUiStore.getState().priorityTab).toBe('activity');
    expect(screen.getByText('Failure')).toBeInTheDocument();

    cleanup();
    act(() => useUiStore.getState().setPriorityTab('decisions'));
    hydrate([liveRow('s1', { title: 'Failure', attention: 'failed', last_message_at_ms: NOW }), liveRow('s2', { title: 'Asker' })], [decision('d', 's2', NOW)]);
    render(<NotificationsView />);
    expect(screen.getByRole('tab', { name: 'Decisions (1)' })).toHaveAttribute('aria-selected', 'true');
    expect(screen.getByRole('tab', { name: 'Activity (0)' })).toBeInTheDocument();
    expect(screen.getByText('Decide d')).toBeInTheDocument();
    expect(screen.queryByText('Failure')).not.toBeInTheDocument();
  });

  it('uses unseen Activity for the empty Decisions button and clears it on return', () => {
    hydrate([liveRow('s1', { title: 'Viewed', attention: 'failed' })], []);
    const stop = installActivitySinceViewed();
    try {
      const view = render(<NotificationsView />);
      fireEvent.click(screen.getByRole('tab', { name: 'Decisions (0)' }));
      expect(screen.getByRole('button', { name: 'Activity (0)' })).toBeInTheDocument();
      act(() => useSessionStore.setState(state => ({ sessionsById: {
        ...state.sessionsById, s2: liveRow('s2', { title: 'Unseen', attention: 'failed' }),
      } })));
      expect(screen.getByRole('tab', { name: 'Activity (1)' })).toBeInTheDocument();
      fireEvent.click(screen.getByRole('button', { name: 'Activity (1)' }));
      expect(screen.getByText('Unseen')).toBeInTheDocument();
      fireEvent.click(screen.getByRole('tab', { name: 'Decisions (0)' }));
      expect(screen.getByRole('button', { name: 'Activity (0)' })).toBeInTheDocument();
      expect(screen.queryByText(/other items? needs? you/)).not.toBeInTheDocument();
      view.unmount();
    } finally { stop(); }
  });

  it('keeps prose questions in Activity when the session also has a Decision Card', () => {
    hydrate(
      [
        liveRow('s1', { title: 'Proposed', attention: 'needs_input', notification_card: notification({ since_ms: NOW - 5_000 }) }),
        liveRow('s2', { title: 'Reviewing', attention: 'needs_input', notification_card: notification({ since_ms: NOW - 6_000 }) }),
      ],
      [
        decision('plain', 's1', NOW - 1_000),
        decision('ck', 's2', NOW - 2_000, { kind: 'review_checkin', review_round: 1 }),
      ],
    );
    render(<NotificationsView />);
    expect(screen.getByRole('tab', { name: 'Activity (0)' })).toBeInTheDocument();
    expect(screen.getAllByTestId(/^notification-/).map(el => el.getAttribute('data-testid'))).toEqual(['notification-s2', 'notification-s1']);
    expect(screen.getByText('Decide plain')).toBeInTheDocument();
    expect(screen.getByText('Decide ck')).toBeInTheDocument();

    fireEvent.click(screen.getByRole('tab', { name: 'Decisions (2)' }));
    expect(screen.queryAllByTestId(/^notification-/)).toHaveLength(0);
    expect(screen.getByText('Decide plain')).toBeInTheDocument();
    expect(screen.getByText('Decide ck')).toBeInTheDocument();
  });

  it('hides a muted session’s cards and notifications except an open review check-in', () => {
    const muted = liveRow('s1', {
      title: 'Muted',
      attention: 'needs_input',
      notifications_ignored: true,
      notification_card: notification(),
    });
    const cards = [decision('plain', 's1', NOW - 1_000, { hidden_in_priority: true }), decision('ck', 's1', NOW - 2_000, { kind: 'review_checkin' })];
    expect(attentionCount([muted], undefined, [cards[0]])).toBe(0);
    expect(attentionCount([muted], undefined, cards)).toBe(1);
    hydrate([muted], cards);
    render(<NotificationsView />);
    expect(screen.getByRole('tab', { name: 'Activity (0)' })).toBeInTheDocument();
    expect(screen.getByText('Decide ck')).toBeInTheDocument();
    expect(screen.queryByText('Decide plain')).not.toBeInTheDocument();
    expect(screen.queryAllByTestId(/^notification-/)).toHaveLength(0);
    fireEvent.click(screen.getByRole('tab', { name: 'Decisions (1)' }));
    expect(screen.getByText('Decide ck')).toBeInTheDocument();
  });

  it('shows a review check-in badge, round and root, and no Dismiss', () => {
    hydrate([liveRow('s1', { title: 'Reviewed' })], [
      decision('ck', 's1', NOW, { kind: 'review_checkin', review_round: 3, review_root: '/work/trees/feature-x' }),
      decision('plain', 's1', NOW - 1),
    ]);
    render(<NotificationsView />);
    const [plain, checkin] = screen.getAllByRole('article');
    expect(within(checkin).getByText('Review check-in · Round 3 · feature-x')).toBeInTheDocument();
    expect(within(checkin).queryByRole('button', { name: 'Dismiss' })).not.toBeInTheDocument();
    expect(within(checkin).getByRole('button', { name: 'Open Session ↗' })).toBeInTheDocument();
    expect(within(plain).getByRole('button', { name: 'Dismiss' })).toBeInTheDocument();
    expect(within(plain).queryByText(/Review check-in/)).not.toBeInTheDocument();
  });
});

describe('Priority navigation', () => {
  it('keeps the selected option and Quick Reply text across Open Session and Back, and clears them on submit', async () => {
    const dispatch = vi.fn().mockResolvedValue({ accepted: true });
    hydrate([liveRow('s1', { title: 'Decider' })], [decision('d1', 's1', NOW)]);
    useSessionStore.setState({ dispatchAction: dispatch });
    mockFetch({});
    render(<AppShell><RouteOutlet /></AppShell>);
    fireEvent.click(await screen.findByRole('button', { name: /1\. Alpha/ }));
    fireEvent.change(screen.getByLabelText('Quick Reply'), { target: { value: 'half typed' } });

    fireEvent.click(screen.getByRole('button', { name: 'Open Session ↗' }));
    await waitFor(() => expect(screen.queryByLabelText('Quick Reply')).not.toBeInTheDocument());
    act(() => useUiStore.getState().navigate({ name: 'priority' }));

    expect(await screen.findByRole('button', { name: /1\. Alpha/ })).toHaveAttribute('aria-pressed', 'true');
    expect(screen.getByLabelText('Quick Reply')).toHaveValue('half typed');

    fireEvent.click(screen.getByText('Confirm selection'));
    await waitFor(() => expect(useUiStore.getState().decisionDrafts.d1).toBeUndefined());
    expect(screen.getByLabelText('Quick Reply')).toHaveValue('');
    expect(screen.getByRole('button', { name: /1\. Alpha/ })).toHaveAttribute('aria-pressed', 'false');
  });

  it('labels the route and navigation item Priority', () => {
    expect(routeTitle({ name: 'priority' }, () => undefined)).toBe('Priority');
    expect(NAV_ITEMS[0].name).toBe('priority');
    expect(NAV_ITEMS[0].label()).toBe('Priority');
  });

  it('keeps a submission pending across Open Session and Back, then clears it when the response lands', async () => {
    let resolve!: (value: unknown) => void;
    const dispatch = vi.fn().mockReturnValue(new Promise(done => { resolve = done; }));
    hydrate([liveRow('s1', { title: 'Decider' })], [decision('d1', 's1', NOW)]);
    useSessionStore.setState({ dispatchAction: dispatch });
    mockFetch({});
    render(<AppShell><RouteOutlet /></AppShell>);
    fireEvent.click(await screen.findByRole('button', { name: /1\. Alpha/ }));
    fireEvent.click(screen.getByText('Confirm selection'));
    await waitFor(() => expect(useUiStore.getState().decisionDrafts.d1?.pending).toBe(true));
    expect(dispatch).toHaveBeenCalledTimes(1);

    fireEvent.click(screen.getByRole('button', { name: 'Open Session ↗' }));
    await waitFor(() => expect(screen.queryByLabelText('Quick Reply')).not.toBeInTheDocument());
    act(() => useUiStore.getState().navigate({ name: 'priority' }));

    // The remounted card is still locked; nothing can edit or resubmit it.
    expect(await screen.findByLabelText('Quick Reply')).toBeDisabled();
    expect(screen.getByRole('button', { name: /1\. Alpha/ })).toBeDisabled();
    expect(screen.getByRole('button', { name: 'Dismiss' })).toBeDisabled();
    fireEvent.click(screen.getByText('Confirm selection'));
    expect(dispatch).toHaveBeenCalledTimes(1);

    await act(async () => { resolve({ accepted: true }); });
    await waitFor(() => expect(useUiStore.getState().decisionDrafts.d1).toBeUndefined());
    expect(screen.getByLabelText('Quick Reply')).toBeEnabled();
  });

  it('follows new Activity at the bottom and preserves the anchor when scrolled away', () => {
    const layout = fakeActivityLayout();
    try {
      const failure = (id: string, time: number) => liveRow(id, { title: id, attention: 'failed', last_message_at_ms: time });
      hydrate([failure('a', 1), failure('b', 2), failure('c', 3)], []);
      const { container } = render(<main><NotificationsView /></main>);
      const main = container.querySelector('main')!;
      main.scrollTop = 400;
      fireEvent.scroll(main);
      layout.setHeight(900);
      act(() => useSessionStore.setState(state => ({ sessionsById: { ...state.sessionsById, d: failure('d', 4) } })));
      expect(main.scrollTop).toBe(900);
      main.scrollTop = 50;
      fireEvent.scroll(main);
      layout.setHeight(1000);
      act(() => useSessionStore.setState(state => ({ sessionsById: { ...state.sessionsById, e: failure('e', 5) } })));
      expect(main.scrollTop).toBe(50);
    } finally {
      layout.restore();
    }
  });

  it('keeps following after its own late scroll event but stops on a real scroll away', () => {
    const layout = fakeActivityLayout();
    try {
      hydrate([liveRow('s1', { attention: 'failed' })], []);
      const { container } = render(<main><NotificationsView /></main>);
      const main = container.querySelector('main')!;
      // A resize moves to the bottom; more content arrives before its scroll event.
      main.scrollTop = 400;
      fireEvent.scroll(main);
      layout.setHeight(900);
      act(() => layout.resize());
      expect(main.scrollTop).toBe(900);
      layout.setHeight(1200);
      fireEvent.scroll(main); // unchanged position after content growth
      main.scrollTop = 910; // a late browser scroll can also move down from our recorded bottom
      fireEvent.scroll(main);
      act(() => layout.resize());
      expect(main.scrollTop).toBe(1200);
      // A different scroll position is the person moving away from the bottom.
      main.scrollTop = 100;
      fireEvent.scroll(main);
      layout.setHeight(1400);
      act(() => layout.resize());
      expect(main.scrollTop).toBe(100);
    } finally { layout.restore(); }
  });

  it('restores the scrolled-away anchor as lazy content changes height', () => {
    const layout = fakeActivityLayout();
    try {
      const failure = (id: string, time: number) => liveRow(id, { title: id, attention: 'failed', last_message_at_ms: time });
      hydrate([failure('a', 1), failure('b', 2), failure('c', 3)], []);
      const { container } = render(<main><NotificationsView /></main>);
      const main = container.querySelector('main')!;
      main.scrollTop = 150;
      fireEvent.scroll(main);
      const anchor = useUiStore.getState().priorityAnchor.activity!;
      const entry = container.querySelector(`[data-priority-entry="${anchor.key}"]`)!;
      const rect = entry.getBoundingClientRect();
      vi.spyOn(entry, 'getBoundingClientRect').mockReturnValue({ ...rect, top: rect.top + 20, bottom: rect.bottom + 20 });
      act(() => layout.resize());
      expect(main.scrollTop).toBe(170);
    } finally { layout.restore(); }
  });

  it('stops following when a decision is opened at the bottom, including after it grows', () => {
    const layout = fakeActivityLayout();
    try {
      hydrate([liveRow('s1')], [decision('d', 's1', NOW)]);
      const { container } = render(<main><NotificationsView /></main>);
      const main = container.querySelector('main')!;
      main.scrollTop = 400;
      fireEvent.scroll(main);
      expect(useUiStore.getState().priorityScrollTop.activity).toBe(0);
      expect(useUiStore.getState().priorityAnchor.activity).toBeNull();
      const entry = container.querySelector('[data-priority-entry="decision:d"]')!;
      fireEvent.click(screen.getByText('Decide d'));
      expect(useUiStore.getState().priorityAnchor.activity?.key).toBe('decision:d');
      const rect = entry.getBoundingClientRect();
      vi.spyOn(entry, 'getBoundingClientRect').mockReturnValue({ ...rect, height: 900, bottom: rect.top + 900 });
      layout.setHeight(1600);
      act(() => { layout.resize(); layout.frame(); });
      expect(main.scrollTop).toBe(400);
    } finally {
      layout.restore();
    }
  });

  it('keeps following after a bottom click and resumes after collapsing back to the bottom', async () => {
    const layout = fakeActivityLayout();
    try {
      hydrate([liveRow('s1')], [decision('d', 's1', NOW)]);
      const { container } = render(<main><NotificationsView /></main>);
      const main = container.querySelector('main')!;
      main.scrollTop = 400;
      fireEvent.scroll(main);
      const entry = container.querySelector('[data-priority-entry="decision:d"]')!;
      const rect = entry.getBoundingClientRect();
      const entryRect = vi.spyOn(entry, 'getBoundingClientRect');
      await act(async () => { fireEvent.click(entry); });
      expect(useUiStore.getState().priorityAnchor.activity).toBeNull();
      // A newly appended session row can move actions off the clicked row.
      entryRect.mockReturnValue({ ...rect, height: 70, bottom: rect.top + 70 });
      layout.setHeight(900);
      act(() => useSessionStore.setState(state => ({ decisionCards: [...state.decisionCards, decision('new', 's1', NOW + 1)] })));
      expect(main.scrollTop).toBe(900);
      expect(screen.getByRole('tab', { name: 'Activity (0)' })).toBeInTheDocument();

      main.scrollTop = 500;
      fireEvent.scroll(main);
      await act(async () => { fireEvent.click(screen.getByText('Decide d')); });
      entryRect.mockReturnValue({ ...rect, height: 900, bottom: rect.top + 900 });
      layout.setHeight(1600);
      act(() => { layout.resize(); layout.frame(); });
      expect(main.scrollTop).toBe(500);
      await act(async () => { fireEvent.click(screen.getByText('Decide d')); });
      entryRect.mockReturnValue({ ...rect, height: 70, bottom: rect.top + 70 });
      layout.setHeight(900);
      main.scrollTop = 500; // the browser clamps scrollTop when the expanded content closes
      act(() => { layout.resize(); layout.frame(); });
      layout.setHeight(1000);
      act(() => useSessionStore.setState(state => ({ decisionCards: [...state.decisionCards, decision('later', 's1', NOW + 2)] })));
      expect(main.scrollTop).toBe(1000);
      expect(screen.getByRole('tab', { name: 'Activity (0)' })).toBeInTheDocument();
    } finally {
      layout.restore();
    }
  });

  it('keeps an expanded pending message in view when its text arrives after the frame', async () => {
    const layout = fakeActivityLayout();
    try {
      hydrate([liveRow('s1', { notification_card: notification({ entries: [
        { completed_ordinal: 1, completed_at_ms: NOW, kind: 'important', message: { found: 'm1' } },
      ] }) })], []);
      let resolveMessage!: (response: Response) => void;
      mockFetch({ '/api/v1/sessions/s1/notification-message': () => new Promise(resolve => { resolveMessage = resolve; }) });
      const { container } = render(<main><NotificationsView /></main>);
      const main = container.querySelector('main')!;
      main.scrollTop = 400;
      fireEvent.scroll(main);
      fireEvent.click(screen.getByRole('button', { name: 'Show full message' }));
      act(() => layout.frame());
      layout.setHeight(1600);
      await act(async () => resolveMessage(jsonResponse({ text: 'A long response' })));
      act(() => { layout.resize(); layout.frame(); });
      expect(main.scrollTop).toBe(400);
    } finally {
      layout.restore();
    }
  });

  it('resumes following after a pending message finishes while still at the bottom', async () => {
    const layout = fakeActivityLayout();
    try {
      hydrate([liveRow('s1', { notification_card: notification({ entries: [
        { completed_ordinal: 1, completed_at_ms: NOW, kind: 'important', message: { found: 'm1' } },
      ] }) })], []);
      let resolveMessage!: (response: Response) => void;
      mockFetch({ '/api/v1/sessions/s1/notification-message': () => new Promise(resolve => { resolveMessage = resolve; }) });
      const { container } = render(<main><NotificationsView /></main>);
      const main = container.querySelector('main')!;
      main.scrollTop = 400;
      fireEvent.scroll(main);
      fireEvent.click(screen.getByRole('button', { name: 'Show full message' }));
      act(() => layout.frame());
      await act(async () => resolveMessage(jsonResponse({ text: 'Short response' })));
      act(() => layout.frame());
      layout.setHeight(900);
      act(() => useSessionStore.setState(state => ({ decisionCards: [...state.decisionCards, decision('later', 's1', NOW + 1)] })));
      expect(main.scrollTop).toBe(900);
    } finally {
      layout.restore();
    }
  });

  it('keeps tabs in one sticky area and preserves Activity position across tab switches', () => {
    const layout = fakeActivityLayout(80); // a wrapped control area
    try {
      const failure = (id: string, time: number) => liveRow(id, { title: id, attention: 'failed', last_message_at_ms: time });
      hydrate([failure('s1', 1), failure('s2', 2), failure('s3', 3), failure('s4', 4)], [decision('d', 's1', NOW)]);
      const { container } = render(<main><NotificationsView /></main>);
      const main = container.querySelector('main')!;
      const controls = container.querySelector('[data-priority-controls]')!;
      expect(controls).toHaveClass('sticky', 'top-0');
      expect(controls).toContainElement(screen.getByRole('tablist', { name: 'Priority views' }));
      main.scrollTop = 400;
      fireEvent.scroll(main);
      fireEvent.click(screen.getByRole('tab', { name: /Decisions/ }));
      expect(controls).toContainElement(screen.getByRole('navigation', { name: 'Decision navigation' }));
      fireEvent.click(screen.getByRole('tab', { name: /Activity/ }));
      expect(main.scrollTop).toBe(800);
      main.scrollTop = 150;
      fireEvent.scroll(main);
      const saved = useUiStore.getState().priorityAnchor.activity;
      expect(saved).not.toBeNull();
      fireEvent.click(screen.getByRole('tab', { name: /Decisions/ }));
      fireEvent.click(screen.getByRole('tab', { name: /Activity/ }));
      expect(useUiStore.getState().priorityAnchor.activity).toEqual(saved);
      expect(main.scrollTop).toBe(150);
    } finally { layout.restore(); }
  });

  it('returns to the new bottom after opening a session while following', async () => {
    const layout = fakeActivityLayout();
    try {
      const failure = (id: string, time: number) => liveRow(id, { title: `Fail ${id}`, attention: 'failed', last_message_at_ms: time });
      hydrate([failure('s1', NOW)], []);
      mockFetch({});
      const view = render(<AppShell><RouteOutlet /></AppShell>);
      await screen.findByRole('tablist', { name: 'Priority views' });
      const main = view.container.querySelector('main')!;
      main.scrollTop = 400;
      fireEvent.scroll(main);
      fireEvent.click(screen.getByRole('button', { name: 'Fail s1' }));
      expect(useUiStore.getState().priorityScrollTop.activity).toBe(0);
      expect(useUiStore.getState().priorityAnchor.activity).toBeNull();
      await waitFor(() => expect(screen.queryByRole('tablist', { name: 'Priority views' })).not.toBeInTheDocument());
      layout.setHeight(1200);
      act(() => useSessionStore.setState(state => ({ sessionsById: { ...state.sessionsById, s2: failure('s2', NOW + 1) } })));
      act(() => useUiStore.getState().navigate({ name: 'priority' }));
      await screen.findByRole('tablist', { name: 'Priority views' });
      expect(main.scrollTop).toBe(1200);
      layout.setHeight(1400);
      act(() => useSessionStore.setState(state => ({ sessionsById: { ...state.sessionsById, s3: failure('s3', NOW + 2) } })));
      expect(main.scrollTop).toBe(1400);
    } finally {
      layout.restore();
    }
  });

  it('returns to the entry the person opened when earlier entries leave and new ones arrive', async () => {
    const original = Object.getOwnPropertyDescriptor(Element.prototype, 'scrollTop')!;
    const originalRect = Element.prototype.getBoundingClientRect;
    const tops = new WeakMap<Element, number>();
    Object.defineProperty(Element.prototype, 'scrollTop', {
      configurable: true,
      get() { return tops.get(this) ?? 0; },
      set(value: number) { tops.set(this, value); },
    });
    // Layout: <main> at 0; entries 100px tall, stacked in document order.
    Element.prototype.getBoundingClientRect = function (this: Element) {
      const make = (top: number, height: number) => ({ top, bottom: top + height, height, left: 0, right: 0, width: 0, x: 0, y: top, toJSON: () => ({}) }) as DOMRect;
      if (this.tagName === 'MAIN') return make(0, 400);
      const index = Array.from(document.querySelectorAll('[data-priority-entry]')).indexOf(this);
      if (index < 0) return make(0, 0);
      return make(index * 100 - (document.querySelector('main')?.scrollTop ?? 0), 100);
    };
    let stopTracking: (() => void) | undefined;
    try {
      const failure = (id: string, age: number) => liveRow(id, { title: `Fail ${id}`, attention: 'failed', last_message_at_ms: NOW - age });
      hydrate([failure('s1', 3_000), failure('s2', 2_000), failure('s3', 1_000)], []);
      mockFetch({});
      stopTracking = installActivitySinceViewed();
      const { container } = render(<AppShell><RouteOutlet /></AppShell>);
      await screen.findByRole('tablist', { name: 'Priority views' });
      const main = container.querySelector('main') as HTMLElement;

      // Order is s1, s2, s3. Scroll 150px, then open s3 (index 2, 50px below the top).
      main.scrollTop = 150;
      fireEvent.scroll(main);
      fireEvent.click(screen.getByRole('button', { name: 'Fail s3' }));
      expect(useUiStore.getState().priorityAnchor.activity).toEqual({ key: 'failure:s3:observed:0', offset: 50 });
      await waitFor(() => expect(screen.queryByRole('tablist', { name: 'Priority views' })).not.toBeInTheDocument());

      // s1 leaves and an older-timestamped entry arrives at the FIFO tail.
      act(() => useSessionStore.setState(state => {
        const { s1: _removed, ...remaining } = state.sessionsById;
        return { sessionsById: { ...remaining, s4: failure('s4', 4_000) } };
      }));
      act(() => useUiStore.getState().navigate({ name: 'priority' }));
      await screen.findByRole('tablist', { name: 'Priority views' });
      // s3 moved to index 1; restore its 50px offset, not the old scrollTop.
      expect(main.scrollTop).toBe(50);
      expect(Array.from(main.querySelectorAll('[data-priority-entry]')).map(entry => entry.getAttribute('data-priority-entry')))
        .toEqual(['failure:s2:observed:0', 'failure:s3:observed:0', 'failure:s4:observed:1']);
    } finally {
      stopTracking?.();
      Object.defineProperty(Element.prototype, 'scrollTop', original);
      Element.prototype.getBoundingClientRect = originalRect;
    }
  });

  it('lands on the top of an entry that is shorter than when it was left', async () => {
    const original = Object.getOwnPropertyDescriptor(Element.prototype, 'scrollTop')!;
    const originalRect = Element.prototype.getBoundingClientRect;
    const tops = new WeakMap<Element, number>();
    Object.defineProperty(Element.prototype, 'scrollTop', {
      configurable: true,
      get() { return tops.get(this) ?? 0; },
      set(value: number) { tops.set(this, value); },
    });
    // <main> at 0, 400px tall; entries 120px tall (collapsed), stacked in order.
    Element.prototype.getBoundingClientRect = function (this: Element) {
      const make = (top: number, height: number) => ({ top, bottom: top + height, height, left: 0, right: 0, width: 0, x: 0, y: top, toJSON: () => ({}) }) as DOMRect;
      if (this.tagName === 'MAIN') return make(0, 400);
      if (this.hasAttribute('data-priority-controls')) return make(0, 24);
      const index = Array.from(document.querySelectorAll('[data-priority-entry]')).indexOf(this);
      if (index < 0) return make(0, 0);
      return make(index * 120 - (document.querySelector('main')?.scrollTop ?? 0), 120);
    };
    try {
      const failure = (id: string, age: number) => liveRow(id, { title: `Fail ${id}`, attention: 'failed', last_message_at_ms: NOW - age });
      hydrate([failure('s1', 3_000), failure('s2', 2_000), failure('s3', 1_000)], []);
      mockFetch({});
      // Left while scrolled 500px into an expanded s3; it is collapsed now.
      useUiStore.setState({ priorityScrollTop: { activity: 900, decisions: 0 }, priorityAnchor: { activity: { key: 'failure:s3:observed:0', offset: -500 }, decisions: null } });
      const { container } = render(<AppShell><RouteOutlet /></AppShell>);
      await screen.findByRole('tablist', { name: 'Priority views' });
      const main = container.querySelector('main') as HTMLElement;
      // s3 is 240px down; its top lands below the 24px Activity strip.
      expect(main.scrollTop).toBe(216);
    } finally {
      Object.defineProperty(Element.prototype, 'scrollTop', original);
      Element.prototype.getBoundingClientRect = originalRect;
    }
  });

  it.each([
    ['#priority', { name: 'priority' } as Route, false],
    ['the implicit default route', { name: 'workspace' } as Route, true],
  ])('restores the scroll position from %s after opening a session and coming Back', async (_label, start, implicit) => {
    hydrate(
      [liveRow('s1', { title: 'Asks', attention: 'needs_input', notification_card: notification() })],
      [],
    );
    mockFetch({});
    useUiStore.setState({ route: start, implicitRoute: implicit });
    const { container } = render(<AppShell><RouteOutlet /></AppShell>);
    // The view is a lazy chunk; it mounts after the shell.
    await screen.findByRole('tablist', { name: 'Priority views' });
    const main = container.querySelector('main') as HTMLElement;
    let top = 0;
    Object.defineProperty(main, 'scrollTop', { configurable: true, get: () => top, set: value => { top = value; } });

    top = 240;
    fireEvent.scroll(main);
    expect(useUiStore.getState().priorityScrollTop.activity).toBe(240);

    act(() => useUiStore.getState().navigate({ name: 'conversation', sessionId: 's1', from: 'priority' }));
    await screen.findByTestId('conversation-view').catch(() => undefined);
    top = 0; // The conversation scrollport starts at the top.
    fireEvent.scroll(main);
    expect(useUiStore.getState().priorityScrollTop.activity).toBe(240);

    act(() => useUiStore.getState().navigate({ name: 'priority' }));
    await screen.findByRole('tablist', { name: 'Priority views' });
    expect(top).toBe(240);
  });
});

describe('Decisions tab', () => {
  const rowsFor = (...ids: string[]) => new Map(ids.map(id => [id, liveRow(id, { title: `Session ${id}` })]));

  it('groups cards by session: groups newest first, cards newest first, ties by id', () => {
    const cards = [
      decision('a2', 'sB', 100), decision('b1', 'sA', 100), decision('a1', 'sB', 100),
      decision('old', 'sA', 50), decision('new', 'sC', 300), decision('orphan', 'gone', 999),
    ];
    const groups = decisionSessionGroups(cards, rowsFor('sA', 'sB', 'sC'));
    expect(groups.map(group => [group.sessionId, group.newestTimestampMs, group.cards.map(card => card.decision_id)])).toEqual([
      ['sC', 300, ['new']],
      ['sA', 100, ['b1', 'old']],
      ['sB', 100, ['a1', 'a2']],
    ]);
    expect(flattenDecisionGroups(groups).map(entry => entry.id)).toEqual(['new', 'b1', 'old', 'a1', 'a2']);
  });

  it('recognises live elicitations and groups one per session beside its cards, newest first', () => {
    const muted = elicitationRow('m', { notifications_ignored: true });
    const summary = {
      ...elicitationRow('sum'),
      detail: false,
      queued_prompt_count: 0,
      pending_elicitation_count: 1,
      pending_elicitation_ids: ['e1'],
    } as unknown as SessionRow;
    const formOnly = liveRow('f', {
      notification_card: notification({
        has_decision_form: true,
        form: { source: 'elicitation', request_id: 'e1', message: 'Q?', raised_at_ms: NOW },
      }),
    });
    // Pending counts alone are not the daemon's fact: a parent-routed
    // subagent elicitation carries them with no form published.
    const pendingOnly = liveRow('p', {
      subagent_parent_id: 's1',
      notification_card: null,
      pending_elicitations: [{ id: 'e1', message: 'Q?', fields: [] }],
    });
    const summaryPendingOnly = {
      ...liveRow('sp', { subagent_parent_id: 's1', notification_card: null }),
      detail: false,
      queued_prompt_count: 0,
      pending_elicitation_count: 2,
      pending_elicitation_ids: ['e1', 'e2'],
    } as unknown as SessionRow;
    expect(hasLiveElicitation(elicitationRow('d'))).toBe(true);
    expect(hasLiveElicitation(summary)).toBe(true);
    expect(hasLiveElicitation(formOnly)).toBe(true);
    expect(hasLiveElicitation(muted)).toBe(false);
    expect(hasLiveElicitation(liveRow('idle'))).toBe(false);
    expect(hasLiveElicitation(pendingOnly)).toBe(false);
    expect(hasLiveElicitation(summaryPendingOnly)).toBe(false);
    expect(attentionCount([pendingOnly], undefined, [])).toBe(0);
    expect(attentionCount([summaryPendingOnly], undefined, [])).toBe(0);
    expect(attentionCount([elicitationRow('d')], undefined, [])).toBe(1);
    expect(attentionCount([muted], undefined, [])).toBe(0);

    const rowMap = new Map<string, SessionRow>([
      ['sA', elicitationRow('sA', { last_message_at_ms: 200 })],
      ['sB', liveRow('sB')],
    ]);
    const groups = decisionSessionGroups(
      [decision('old', 'sA', 100), decision('new', 'sB', 150)],
      rowMap,
      [rowMap.get('sA')!],
    );
    expect(groups.map(group => [group.sessionId, group.newestTimestampMs, group.entries.map(entry => entry.id)])).toEqual([
      ['sA', 200, ['elicitation:sA', 'old']],
      ['sB', 150, ['new']],
    ]);
    expect(flattenDecisionGroups(groups).map(entry => entry.id)).toEqual(['elicitation:sA', 'old', 'new']);
    expect(groups[0].cards.map(card => card.decision_id)).toEqual(['old']);
    expect(groups[0].elicitation?.id).toBe('sA');
  });

  it('shows full cards under session headers, and a muted session’s check-in in both tabs', () => {
    const muted = liveRow('s2', { title: 'Muted', notifications_ignored: true });
    hydrate(
      [liveRow('s1', { title: 'Alpha session' }), muted],
      [decision('one', 's1', NOW - 1_000), decision('two', 's1', NOW - 2_000), decision('hidden', 's2', NOW, { hidden_in_priority: true }), decision('ck', 's2', NOW - 3_000, { kind: 'review_checkin' })],
    );
    render(<NotificationsView />);
    expect(screen.getAllByRole('article')).toHaveLength(3); // Activity: full cards, no grouping
    expect(screen.queryByText('2 decisions')).not.toBeInTheDocument();

    fireEvent.click(screen.getByRole('tab', { name: 'Decisions (3)' }));
    const groups = document.querySelectorAll('[data-decision-session-group]');
    expect([...groups].map(group => group.getAttribute('data-decision-session-group'))).toEqual(['s1', 's2']);
    expect(within(groups[0] as HTMLElement).getByRole('heading', { name: 'Alpha session' })).toBeInTheDocument();
    expect(within(groups[0] as HTMLElement).getByText('2 decisions')).toBeInTheDocument();
    expect(within(groups[1] as HTMLElement).getByText('1 decision')).toBeInTheDocument();
    expect(within(groups[1] as HTMLElement).getByText('Decide ck')).toBeInTheDocument();
    expect(screen.queryByText('Decide hidden')).not.toBeInTheDocument();
    expect(screen.getAllByRole('article')).toHaveLength(3);
    expect(within(groups[0].querySelector('header') as HTMLElement).getByRole('button', { name: 'Open Session ↗' })).toBeInTheDocument();
  });

  const summaryElicitation = (id: string): SessionRow =>
    ({
      ...liveRow(id, {
        title: 'Asker',
        notification_card: notification({
          has_decision_form: true,
          form: { source: 'elicitation', request_id: 'e1', message: 'Summary question?', raised_at_ms: NOW - 1_000 },
        }),
        last_message_at_ms: NOW - 1_000,
      }),
      detail: false,
      queued_prompt_count: 0,
      pending_elicitation_count: 1,
      pending_elicitation_ids: ['e1'],
    }) as unknown as SessionRow;

  const detailElicitation = (id: string): ViewerSession =>
    elicitationRow(id, {
      title: 'Asker',
      last_message_at_ms: NOW - 1_000,
      notification_card: notification({
        has_decision_form: true,
        form: { source: 'elicitation', request_id: 'e1', message: 'Summary question?', raised_at_ms: NOW - 1_000 },
      }),
    });

  it('shows a vanilla elicitation in Decisions, counted and stepped like a card, without auto-opening', () => {
    hydrate(
      [elicitationRow('s1', { title: 'Asker', last_message_at_ms: NOW - 1_000 }), liveRow('s2', { title: 'Decider' })],
      [decision('d1', 's2', NOW - 2_000)],
    );
    render(<AppShell><NotificationsView /></AppShell>);
    expect(screen.getByRole('tab', { name: 'Decisions (2)' })).toBeInTheDocument();

    fireEvent.click(screen.getByRole('tab', { name: 'Decisions (2)' }));
    const groups = document.querySelectorAll('[data-decision-session-group]');
    expect([...groups].map(group => group.getAttribute('data-decision-session-group'))).toEqual(['s1', 's2']);
    expect(within(groups[0] as HTMLElement).getByText('1 decision')).toBeInTheDocument();
    expect(within(groups[0].querySelector('header') as HTMLElement).getByRole('button', { name: 'Open Session ↗' })).toBeInTheDocument();
    const elicitation = screen.getByTestId('elicitation-card-s1');
    expect(within(elicitation).getByRole('button', { name: 'Confirm selection' })).toBeInTheDocument();
    expect(screen.queryByRole('dialog')).not.toBeInTheDocument();
    expect(within(elicitation).queryByRole('button', { name: 'Dismiss' })).not.toBeInTheDocument();
    // The Decision Card keeps its explicit Dismiss answer.
    expect(within(screen.getByText('Decide d1').closest('article') as HTMLElement).getByRole('button', { name: 'Dismiss' })).toBeInTheDocument();

    expect(screen.getByText('1 / 2')).toBeInTheDocument();
    fireEvent.click(screen.getByRole('button', { name: 'Next ›' }));
    expect(screen.getByText('2 / 2')).toBeInTheDocument();
    fireEvent.click(screen.getByRole('button', { name: '‹ Previous' }));
    expect(screen.getByText('1 / 2')).toBeInTheDocument();
  });

  it('groups a session’s elicitation beside its Decision Card under one header pill', () => {
    hydrate(
      [elicitationRow('s1', { title: 'Both', last_message_at_ms: NOW - 1_000 })],
      [decision('d1', 's1', NOW - 3_000)],
    );
    render(<NotificationsView />);
    fireEvent.click(screen.getByRole('tab', { name: 'Decisions (2)' }));

    const groups = document.querySelectorAll('[data-decision-session-group]');
    expect(groups).toHaveLength(1);
    expect(within(groups[0] as HTMLElement).getByText('2 decisions')).toBeInTheDocument();
    const items = within(groups[0] as HTMLElement).getAllByRole('listitem');
    expect(items.map(item => item.getAttribute('data-decision-id'))).toEqual(['elicitation:s1', 'd1']);
    expect(within(items[0]).getByTestId('elicitation-card-s1')).toBeInTheDocument();
    expect(within(items[1]).getByText('Decide d1')).toBeInTheDocument();
  });

  it('does not show a parent-routed subagent elicitation (pending but no published form) in either tab', () => {
    const summarySubagent = {
      ...liveRow('sub2', { title: 'Summary subagent', subagent_parent_id: 's1', notification_card: null }),
      detail: false,
      queued_prompt_count: 0,
      pending_elicitation_count: 1,
      pending_elicitation_ids: ['e9'],
    } as unknown as SessionRow;
    hydrate(
      [
        elicitationRow('s1', { title: 'Real asker', last_message_at_ms: NOW - 1_000 }),
        liveRow('sub', {
          title: 'Detail subagent',
          subagent_parent_id: 's1',
          notification_card: null,
          pending_elicitations: [{ id: 'e9', message: 'Parent routed?', fields: [] }],
          last_message_at_ms: NOW - 500,
        }),
        summarySubagent,
      ],
      [],
    );
    render(<AppShell><NotificationsView /></AppShell>);

    // Only the person-owned elicitation counts, in both tabs.
    expect(screen.getByRole('tab', { name: 'Decisions (1)' })).toBeInTheDocument();
    expect(screen.getByRole('tab', { name: 'Activity (0)' })).toBeInTheDocument();
    expect(screen.queryByTestId('notification-sub')).not.toBeInTheDocument();
    expect(screen.queryByTestId('notification-sub2')).not.toBeInTheDocument();
    expect(screen.getByTestId('notification-s1')).toBeInTheDocument();

    fireEvent.click(screen.getByRole('tab', { name: 'Decisions (1)' }));
    const groups = document.querySelectorAll('[data-decision-session-group]');
    expect([...groups].map(group => group.getAttribute('data-decision-session-group'))).toEqual(['s1']);
    expect(screen.queryByText('Detail subagent')).not.toBeInTheDocument();
    expect(screen.queryByText('Summary subagent')).not.toBeInTheDocument();
    expect(screen.queryByTestId('elicitation-card-sub')).not.toBeInTheDocument();
    expect(screen.getByTestId('elicitation-card-s1')).toBeInTheDocument();
  });

  it('answers against the form holder when a muted subagent’s elicitation is published on its parent', async () => {
    useUiStore.setState({ priorityTab: 'decisions' });
    const parent: ViewerSession = liveRow('parent-1', {
      title: 'Parent',
      notification_card: {
        badge: 'needs_input',
        entries: [],
        dismissal: null,
        holder: 'child-1',
        has_decision_form: true,
        form: { source: 'elicitation', request_id: 'e1', message: 'Child question?', raised_at_ms: NOW - 1_000 },
      },
      last_message_at_ms: NOW - 1_000,
    });
    const childSummary = {
      ...liveRow('child-1', { title: 'Child', subagent_parent_id: 'parent-1', notification_card: null }),
      detail: false,
      queued_prompt_count: 0,
      pending_elicitation_count: 1,
      pending_elicitation_ids: ['e1'],
    } as unknown as SessionRow;
    const childDetail: ViewerSession = liveRow('child-1', {
      title: 'Child',
      subagent_parent_id: 'parent-1',
      notification_card: null,
      pending_elicitations: [
        {
          id: 'e1',
          message: 'Child question?',
          fields: [{ id: 'colour', title: 'Colour', kind: 'text', required: false }],
        },
      ],
    });
    hydrate([parent, childSummary], []);
    const fetchMock = mockFetch({
      '/api/v1/sessions/child-1/row': () => jsonResponse({ revision: 1, row: childDetail }),
      '/api/v1/actions': () => new Response(null, { status: 202 }),
    });
    render(<NotificationsView />);

    expect(screen.getByRole('tab', { name: 'Decisions (1)' })).toBeInTheDocument();
    const card = screen.getByTestId('elicitation-card-parent-1');
    expect(within(card).getByText('Child question?')).toBeInTheDocument();
    await waitFor(() => expect(fetchMock.calls.some(call => call.url.includes('/api/v1/sessions/child-1/row'))).toBe(true));
    expect(fetchMock.calls.some(call => call.url.includes('/api/v1/sessions/parent-1/row'))).toBe(false);
    expect(await screen.findByRole('button', { name: 'Confirm selection' })).toBeInTheDocument();
    // The child is the holder, not a second Decisions entry.
    expect(document.querySelectorAll('[data-decision-session-group]')).toHaveLength(1);

    fireEvent.change(await screen.findByLabelText(/Colour/), { target: { value: 'green' } });
    fireEvent.click(screen.getByRole('button', { name: /Confirm selection/ }));
    await waitFor(() => expect(fetchMock.calls.filter(call => call.url === '/api/v1/actions')).toHaveLength(1));
    const body = JSON.parse(String(fetchMock.calls.find(call => call.url === '/api/v1/actions')?.init?.body));
    expect(body).toMatchObject({
      action: 'respond-elicitation',
      session_id: 'child-1',
      elicitation_id: 'e1',
      response: { action: 'accept', content: { colour: 'green' } },
    });
  });

  it('lazily loads detail for a summary elicitation, shows the published message, then answers live', async () => {
    useUiStore.setState({ priorityTab: 'decisions' });
    hydrate([summaryElicitation('s1')], []);
    const fetchMock = mockFetch({
      '/api/v1/sessions/s1/row': () => jsonResponse({ revision: 1, row: detailElicitation('s1') }),
      '/api/v1/actions': () => new Response(null, { status: 202 }),
    });
    render(<NotificationsView />);

    expect(screen.getByTestId('elicitation-card-s1')).toBeInTheDocument();
    expect(screen.getByText('Summary question?')).toBeInTheDocument();
    await waitFor(() => expect(fetchMock.calls.some(call => call.url.includes('/api/v1/sessions/s1/row'))).toBe(true));
    expect(await screen.findByRole('button', { name: 'Confirm selection' })).toBeInTheDocument();

    fireEvent.change(await screen.findByLabelText(/Colour/), { target: { value: 'blue' } });
    fireEvent.click(screen.getByRole('button', { name: /Confirm selection/ }));
    await waitFor(() => expect(fetchMock.calls.filter(call => call.url === '/api/v1/actions')).toHaveLength(1));
    const body = JSON.parse(String(fetchMock.calls.find(call => call.url === '/api/v1/actions')?.init?.body));
    expect(body).toMatchObject({
      action: 'respond-elicitation',
      session_id: 's1',
      elicitation_id: 'e1',
      response: { action: 'accept', content: { colour: 'blue' } },
    });
  });

  // A 404 marks the session missing; Retry must still ask the server again.
  it.each([500, 404])('offers a retry when loading a summary elicitation detail fails (%s)', async status => {
    useUiStore.setState({ priorityTab: 'decisions' });
    hydrate([summaryElicitation('s1')], []);
    let requests = 0;
    mockFetch({
      '/api/v1/sessions/s1/row': () => {
        requests += 1;
        return requests === 1
          ? new Response(JSON.stringify({ error: 'boom' }), { status })
          : jsonResponse({ revision: 1, row: detailElicitation('s1') });
      },
    });
    render(<NotificationsView />);

    expect(await screen.findByRole('alert')).toHaveTextContent(/Could not load the question/);
    expect(screen.getByText('Summary question?')).toBeInTheDocument();
    fireEvent.click(screen.getByRole('button', { name: 'Retry' }));
    expect(await screen.findByRole('button', { name: 'Confirm selection' })).toBeInTheDocument();
    expect(requests).toBe(2);
  });

  it('keeps a missing question holder retryable after the card remounts', async () => {
    useUiStore.setState({ priorityTab: 'decisions' });
    hydrate([summaryElicitation('s1')], []);
    let requests = 0;
    let answer!: (response: Response) => void;
    mockFetch({
      '/api/v1/sessions/s1/row': () => {
        requests += 1;
        return requests === 1
          ? new Response(JSON.stringify({ error: 'gone' }), { status: 404 })
          : new Promise<Response>(resolve => { answer = resolve; });
      },
    });
    const view = render(<NotificationsView />);
    expect(await screen.findByRole('alert')).toHaveTextContent(/Could not load the question/);
    // Coming back to Priority shows the stored error and Retry, without asking again on its own.
    view.unmount();
    render(<NotificationsView />);
    expect(await screen.findByRole('alert')).toHaveTextContent(/Could not load the question/);
    expect(requests).toBe(1);
    fireEvent.click(screen.getByRole('button', { name: 'Retry' }));
    // While Retry asks, the card shows the lookup, not the old failure and its button.
    expect(await screen.findByText('Loading question…')).toBeInTheDocument();
    expect(screen.queryByRole('alert')).not.toBeInTheDocument();
    expect(screen.queryByRole('button', { name: 'Retry' })).not.toBeInTheDocument();
    await act(async () => answer(jsonResponse({ revision: 1, row: detailElicitation('s1') })));
    expect(await screen.findByRole('button', { name: 'Confirm selection' })).toBeInTheDocument();
    expect(requests).toBe(2);
  });

  it('keeps an ordinary error for a question holder outside the stream until Retry', async () => {
    useUiStore.setState({ priorityTab: 'decisions' });
    const parent: ViewerSession = liveRow('parent-1', {
      title: 'Parent',
      notification_card: {
        badge: 'needs_input',
        entries: [],
        dismissal: null,
        holder: 'child-1',
        has_decision_form: true,
        form: { source: 'elicitation', request_id: 'e1', message: 'Child question?', raised_at_ms: NOW - 1_000 },
      },
      last_message_at_ms: NOW - 1_000,
    });
    const childDetail: ViewerSession = liveRow('child-1', {
      title: 'Child',
      subagent_parent_id: 'parent-1',
      notification_card: null,
      pending_elicitations: [{ id: 'e1', message: 'Child question?', fields: [{ id: 'colour', title: 'Colour', kind: 'text', required: false }] }],
    });
    // The holder is neither in the stream nor cached: only the card's retention keeps its error.
    hydrate([parent], []);
    let requests = 0;
    mockFetch({
      '/api/v1/sessions/child-1/row': () =>
        ++requests === 1 ? new Response(JSON.stringify({ error: 'boom' }), { status: 500 }) : jsonResponse({ revision: 1, row: childDetail }),
    });
    render(<NotificationsView />);
    expect(await screen.findByRole('alert')).toHaveTextContent(/Could not load the question: boom/);
    fireEvent.click(screen.getByRole('button', { name: 'Retry' }));
    expect(await screen.findByRole('button', { name: 'Confirm selection' })).toBeInTheDocument();
    expect(requests).toBe(2);
  });

  it('keeps the lookup failure of a stale live holder visible when its detail answers 404', async () => {
    useUiStore.setState({ priorityTab: 'decisions' });
    // The stream's detail row advertises a question its cached detail does not contain yet.
    const staleRow = liveRow('s1', {
      title: 'Stale holder',
      pending_elicitations: [],
      notification_card: {
        since_ms: NOW - 500,
        badge: 'needs_input',
        entries: [],
        dismissal: null,
        holder: 's1',
        has_decision_form: true,
        form: { source: 'elicitation', request_id: 'e2', message: 'Fresh question?', raised_at_ms: NOW - 500 },
      },
      last_message_at_ms: NOW - 500,
    });
    hydrate([staleRow], []);
    useSessionStore.setState(state => ({ details: { ...state.details, s1: { ...state.details.s1, epoch: state.details.s1?.epoch ?? 1, stale: true } } }));
    mockFetch({ '/api/v1/sessions/s1/row': () => jsonResponse({ error: 'gone' }, { status: 404 }) });
    render(<NotificationsView />);

    const card = screen.getByTestId('elicitation-card-s1');
    expect(await within(card).findByRole('alert')).toHaveTextContent(/Could not load the question/);
    expect(within(card).getByRole('button', { name: 'Retry' })).toBeInTheDocument();
    expect(within(card).queryByText('This question is no longer waiting.')).not.toBeInTheDocument();
  });

  it('refreshes a cached detail holder marked stale when a new elicitation arrives', async () => {
    useUiStore.setState({ priorityTab: 'decisions' });
    // Cached detail row has an empty pending_elicitations list, while a newer
    // notification_card advertises a live elicitation and marks the row stale.
    const staleRow = liveRow('s1', {
      title: 'Stale holder',
      pending_elicitations: [],
      notification_card: {
        since_ms: NOW - 500,
        badge: 'needs_input',
        entries: [],
        dismissal: null,
        holder: 's1',
        has_decision_form: true,
        form: { source: 'elicitation', request_id: 'e2', message: 'Fresh question?', raised_at_ms: NOW - 500 },
      },
      last_message_at_ms: NOW - 500,
    });
    const freshRow = liveRow('s1', {
      title: 'Stale holder',
      notification_card: staleRow.notification_card,
      pending_elicitations: [
        {
          id: 'e2',
          message: 'Fresh question?',
          fields: [{ id: 'target', title: 'Target', kind: 'text', required: false }],
        },
      ],
      last_message_at_ms: NOW - 500,
    });
    hydrate([staleRow], []);
    useSessionStore.setState(state => ({ details: { ...state.details, s1: { ...state.details.s1, epoch: state.details.s1?.epoch ?? 1, stale: true } } }));
    const fetchMock = mockFetch({
      '/api/v1/sessions/s1/row': () => jsonResponse({ revision: 2, row: freshRow }),
    });
    render(<NotificationsView />);

    const card = screen.getByTestId('elicitation-card-s1');
    expect(within(card).queryByText('This question is no longer waiting.')).not.toBeInTheDocument();
    await waitFor(() => expect(fetchMock.calls.some(call => call.url.includes('/api/v1/sessions/s1/row'))).toBe(true));
    expect(await screen.findByRole('button', { name: 'Confirm selection' })).toBeInTheDocument();
    expect(within(screen.getByTestId('elicitation-card-s1')).getByText('Fresh question?')).toBeInTheDocument();
  });

  it('keeps the elicitation editor mounted during a background stale refresh for the same request', async () => {
    useUiStore.setState({ priorityTab: 'decisions' });
    const row = detailElicitation('s1');
    hydrate([row], []);
    let resolveRefresh: ((res: Response) => void) | undefined;
    mockFetch({
      '/api/v1/sessions/s1/row': () =>
        new Promise<Response>(resolve => {
          resolveRefresh = resolve;
        }),
    });
    render(<NotificationsView />);

    // Open the answer form and focus the input (simulates mid-answer typing / open sheet).
    const input = await screen.findByLabelText(/Colour/);
    input.focus();
    expect(input).toHaveFocus();

    // A summary/detail_changed update marks the holder stale while e1 is still pending.
    act(() => {
      useSessionStore.setState(state => ({ details: { ...state.details, s1: { ...state.details.s1, epoch: state.details.s1?.epoch ?? 1, stale: true } } }));
    });
    // The editor stays mounted and keeps focus while the refresh is in flight.
    expect(screen.getByLabelText(/Colour/)).toBe(input);
    expect(input).toHaveFocus();
    resolveRefresh?.(jsonResponse({ revision: 2, row }));
    await waitFor(() => expect(useSessionStore.getState().details['s1']?.stale).toBeUndefined());
    expect(screen.getByLabelText(/Colour/)).toBe(input);
  });

  it('restricts inline answers to the daemon-published person-owned request id when a subagent also has a parent-routed request', async () => {
    useUiStore.setState({ priorityTab: 'decisions' });
    const child = liveRow('child-1', {
      title: 'Subagent',
      subagent_parent_id: 'parent-1',
      notification_card: {
        since_ms: NOW - 1_000,
        badge: 'needs_input',
        entries: [],
        dismissal: null,
        holder: 'child-1',
        has_decision_form: true,
        form: { source: 'elicitation', request_id: 'person-req', message: 'Approve deploy?', raised_at_ms: NOW - 1_000 },
      },
      // Parent-routed request appears FIRST in pending_elicitations; the human
      // card must only render and submit `person-req`.
      pending_elicitations: [
        {
          id: 'parent-req',
          message: 'Parent-agent internal question',
          fields: [{ id: 'internal', title: 'Internal', kind: 'text', required: false }],
        },
        {
          id: 'person-req',
          message: 'Approve deploy?',
          fields: [{ id: 'env', title: 'Environment', kind: 'text', required: false }],
        },
      ],
      last_message_at_ms: NOW - 1_000,
    });
    hydrate([child], []);
    const fetchMock = mockFetch({
      '/api/v1/actions': () => new Response(null, { status: 202 }),
    });
    render(<NotificationsView />);

    const card = screen.getByTestId('elicitation-card-child-1');
    expect(within(card).queryByText('Parent-agent internal question')).not.toBeInTheDocument();
    expect(within(card).getByText('Approve deploy?')).toBeInTheDocument();

    fireEvent.change(await screen.findByLabelText(/Environment/), { target: { value: 'prod' } });
    fireEvent.click(screen.getByRole('button', { name: /Confirm selection/ }));
    await waitFor(() => expect(fetchMock.calls.filter(call => call.url === '/api/v1/actions')).toHaveLength(1));
    const body = JSON.parse(String(fetchMock.calls.find(call => call.url === '/api/v1/actions')?.init?.body));
    expect(body).toMatchObject({
      action: 'respond-elicitation',
      session_id: 'child-1',
      elicitation_id: 'person-req',
      response: { action: 'accept', content: { env: 'prod' } },
    });
  });

  it('does not steal focus on desktop when a Priority elicitation mounts an alternative free-text field', async () => {
    // Simulate a desktop viewport (>= 640px) so ElicitationHost mounts the inline sheet.
    const origMatchMedia = window.matchMedia;
    window.matchMedia = vi.fn().mockImplementation((query: string) => ({
      matches: query.includes('min-width: 640px'),
      media: query,
      onchange: null,
      addEventListener: vi.fn(),
      removeEventListener: vi.fn(),
      addListener: vi.fn(),
      removeListener: vi.fn(),
      dispatchEvent: vi.fn(),
    }));
    try {
      useUiStore.setState({ priorityTab: 'decisions' });
      const cardRow = liveRow('s1', {
        title: 'Decider',
        notification_card: null,
        last_message_at_ms: NOW - 2_000,
      });
      const elicitRow = liveRow('s2', {
        title: 'Asker',
        notification_card: {
          since_ms: NOW - 500,
          badge: 'needs_input',
          entries: [],
          dismissal: null,
          holder: 's2',
          has_decision_form: true,
          form: { source: 'elicitation', request_id: 'e-alt', message: 'Pick or write custom', raised_at_ms: NOW - 500 },
        },
        pending_elicitations: [
          {
            id: 'e-alt',
            message: 'Pick or write custom',
            fields: [
              {
                id: 'choice',
                title: 'Approach',
                kind: 'single_select',
                required: false,
                default: 'custom',
                options: [
                  { value: 'a', title: 'Option A' },
                  { value: 'custom', title: 'Other' },
                ],
              },
              {
                id: 'choice_other',
                title: 'Custom approach',
                kind: 'text',
                required: false,
                custom_answer_for: 'choice',
                custom_answer_option: 'custom',
              },
            ],
          },
        ],
        last_message_at_ms: NOW - 500,
      });
      hydrate([cardRow], [decision('d1', 's1', NOW - 2_000)]);
      render(<NotificationsView />);

      const replyInput = screen.getByLabelText('Quick Reply');
      replyInput.focus();
      expect(replyInput).toHaveFocus();

      // A new elicitation with an already-visible alternative companion arrives.
      act(() => {
        useSessionStore.setState(state => ({
          sessionsById: { ...state.sessionsById, s2: elicitRow },
        }));
      });
      // Passive inline mount must NOT steal focus from the user's Quick Reply draft.
      expect(replyInput).toHaveFocus();
      fireEvent.click(screen.getByRole('radio', { name: /Other/ }));
      expect(screen.getByLabelText(/Custom approach/)).not.toHaveFocus();
    } finally {
      window.matchMedia = origMatchMedia;
    }
  });

  it('routes fallback Open/Resume using the elicitation holder instead of the ancestor', () => {
    useUiStore.setState({ priorityTab: 'decisions', route: { name: 'priority' } });
    const parent = liveRow('parent-1', {
      title: 'Live Parent',
      workspace_id: 'ws-parent',
      notification_card: {
        since_ms: NOW - 1_000,
        badge: 'needs_input',
        entries: [],
        dismissal: null,
        holder: 'child-1',
        has_decision_form: true,
        form: { source: 'elicitation', request_id: 'e1', message: 'Child question?', raised_at_ms: NOW - 1_000 },
      },
      last_message_at_ms: NOW - 1_000,
    });
    const suspendedChild = liveRow('child-1', {
      title: 'Suspended Child',
      workspace_id: 'ws-child',
      subagent_parent_id: 'parent-1',
      lifecycle: 'suspended',
      capabilities: {
        open: false,
        resume: true,
        suspend: false,
        destroy: false,
        move: false,
        rename: false,
        read_history: false,
      } as unknown as ViewerSession['capabilities'],
      notification_card: null,
      pending_elicitations: [
        {
          id: 'e1',
          message: 'Child question?',
          fields: [{ id: 'colour', title: 'Colour', kind: 'text', required: false }],
        },
      ],
    });
    hydrate([parent, suspendedChild], []);
    render(<NotificationsView />);

    const card = screen.getByTestId('elicitation-card-parent-1');
    expect(within(card).getByText('Resume the session to answer.')).toBeInTheDocument();
    fireEvent.click(within(card).getByRole('button', { name: 'Resume' }));
    expect(useUiStore.getState().route).toMatchObject({
      name: 'resume',
      workspaceId: 'ws-child',
      sessionId: 'child-1',
      from: 'priority',
    });
  });

  it('treats raised_at_ms: 0 as missing and falls back to since_ms in Decisions ordering', () => {
    useUiStore.setState({ priorityTab: 'decisions' });
    const olderDecision = decision('d-old', 's1', NOW - 5_000);
    const s1 = liveRow('s1', { title: 'Older Decision', notification_card: null, last_message_at_ms: NOW - 5_000 });
    const s2 = liveRow('s2', {
      title: 'Zero Raise Time',
      notification_card: {
        since_ms: NOW - 1_000,
        badge: 'needs_input',
        entries: [],
        dismissal: null,
        holder: 's2',
        has_decision_form: true,
        form: { source: 'elicitation', request_id: 'e-zero', message: 'Zero ts?', raised_at_ms: 0 },
      },
      pending_elicitations: [
        {
          id: 'e-zero',
          message: 'Zero ts?',
          fields: [{ id: 'x', title: 'X', kind: 'text', required: false }],
        },
      ],
      last_message_at_ms: NOW - 1_000,
    });
    hydrate([s1, s2], [olderDecision]);
    render(<NotificationsView />);

    const items = Array.from(document.querySelectorAll('[data-decision-id]')).map(el => el.getAttribute('data-decision-id'));
    expect(items).toEqual(['elicitation:s2', 'd-old']);
  });

  it('matches a daemon-prefixed reviewer permission id against the reviewer child raw id and submits cleanly', async () => {
    useUiStore.setState({ priorityTab: 'decisions' });
    const parent = liveRow('parent-1', {
      title: 'Reviewed Parent',
      notification_card: {
        since_ms: NOW - 1_000,
        badge: 'needs_input',
        entries: [],
        dismissal: null,
        holder: 'reviewer-child',
        has_decision_form: true,
        form: {
          source: 'elicitation',
          request_id: 'review.reviewer-child.perm-1',
          message: 'Allow git diff?',
          raised_at_ms: NOW - 1_000,
        },
      },
      last_message_at_ms: NOW - 1_000,
    });
    const reviewerChild = liveRow('reviewer-child', {
      title: 'Reviewer 1',
      subagent_parent_id: 'parent-1',
      notification_card: null,
      pending_elicitations: [
        {
          id: 'perm-1',
          message: 'Allow git diff?',
          fields: [{ id: 'allow', title: 'Allow', kind: 'boolean', required: false, default: true }],
        },
      ],
    });
    hydrate([parent, reviewerChild], []);
    const fetchMock = mockFetch({
      '/api/v1/actions': () => new Response(null, { status: 202 }),
    });
    render(<NotificationsView />);

    const card = screen.getByTestId('elicitation-card-parent-1');
    expect(within(card).queryByText('This question is no longer waiting.')).not.toBeInTheDocument();
    expect(within(card).getByRole('button', { name: 'Confirm selection' })).toBeInTheDocument();

    fireEvent.click(screen.getByRole('button', { name: /Confirm selection/ }));
    await waitFor(() => expect(fetchMock.calls.filter(call => call.url === '/api/v1/actions')).toHaveLength(1));
    const body = JSON.parse(String(fetchMock.calls.find(call => call.url === '/api/v1/actions')?.init?.body));
    expect(body).toMatchObject({
      action: 'respond-elicitation',
      session_id: 'reviewer-child',
      elicitation_id: 'perm-1',
    });
  });

  it('falls back to the reviewed parent prefixed request when a reviewer permission is only projected on the parent', async () => {
    useUiStore.setState({ priorityTab: 'decisions' });
    const parent = liveRow('parent-1', {
      title: 'Reviewed Parent',
      notification_card: {
        since_ms: NOW - 1_000,
        badge: 'needs_input',
        entries: [],
        dismissal: null,
        holder: 'reviewer-child',
        has_decision_form: true,
        form: {
          source: 'elicitation',
          request_id: 'review.reviewer-child.perm-2',
          message: 'Allow read file?',
          raised_at_ms: NOW - 1_000,
        },
      },
      pending_elicitations: [
        {
          id: 'review.reviewer-child.perm-2',
          message: 'Allow read file?',
          fields: [{ id: 'allow', title: 'Allow', kind: 'boolean', required: false, default: true }],
        },
      ],
      last_message_at_ms: NOW - 1_000,
    });
    const reviewerChild = liveRow('reviewer-child', {
      title: 'Reviewer 1',
      subagent_parent_id: 'parent-1',
      notification_card: null,
      pending_elicitations: [],
    });
    hydrate([parent, reviewerChild], []);
    const fetchMock = mockFetch({
      '/api/v1/actions': () => new Response(null, { status: 202 }),
    });
    render(<NotificationsView />);

    const card = screen.getByTestId('elicitation-card-parent-1');
    expect(within(card).getByRole('button', { name: 'Confirm selection' })).toBeInTheDocument();
    fireEvent.click(screen.getByRole('button', { name: /Confirm selection/ }));
    await waitFor(() => expect(fetchMock.calls.filter(call => call.url === '/api/v1/actions')).toHaveLength(1));
    const body = JSON.parse(String(fetchMock.calls.find(call => call.url === '/api/v1/actions')?.init?.body));
    expect(body).toMatchObject({
      action: 'respond-elicitation',
      session_id: 'parent-1',
      elicitation_id: 'review.reviewer-child.perm-2',
    });
  });

  it('steps Previous and Next across session groups, lands on headers, focuses cards, and recovers when the active card resolves', () => {
    const restore = fakeLayout({ stack: true });
    try {
      hydrate(
        [liveRow('sA', { title: 'Alpha' }), liveRow('sB', { title: 'Beta' })],
        [decision('d1', 'sA', NOW - 1_000), decision('d2', 'sA', NOW - 3_000), decision('d3', 'sB', NOW - 2_000)],
      );
      useUiStore.setState({ priorityTab: 'decisions' });
      const { container } = render(<AppShell><NotificationsView /></AppShell>);
      const main = container.querySelector('main') as HTMLElement;
      const previous = screen.getByRole('button', { name: '‹ Previous' });
      const next = screen.getByRole('button', { name: 'Next ›' });
      const li = (id: string) => document.querySelector(`[data-decision-id="${id}"]`) as HTMLElement;

      // Order is d1, d2 (group Alpha), d3 (group Beta).
      expect(screen.getByText('1 / 3')).toBeInTheDocument();
      expect(previous).toBeDisabled();

      fireEvent.click(next);
      expect(screen.getByText('2 / 3')).toBeInTheDocument();
      expect(main.scrollTop).toBe(100); // d2 is mid-group: its own top
      expect(li('d2').querySelector('article')).toHaveFocus();
      expect(li('d2').querySelector('article')).toHaveClass('ring-1');

      fireEvent.click(next);
      expect(screen.getByText('3 / 3')).toBeInTheDocument();
      expect(main.scrollTop).toBe(170); // d3 starts group Beta: its header (30px above the card)
      expect(next).toBeDisabled();

      fireEvent.click(previous);
      expect(screen.getByText('2 / 3')).toBeInTheDocument();

      // The Alt+] shortcut steps too, but not while typing in a field.
      fireEvent.keyDown(screen.getAllByLabelText('Quick Reply')[0], { code: 'BracketRight', altKey: true });
      expect(screen.getByText('2 / 3')).toBeInTheDocument();
      fireEvent.keyDown(document.body, { code: 'BracketRight', altKey: true });
      expect(screen.getByText('3 / 3')).toBeInTheDocument();
      fireEvent.keyDown(document.body, { code: 'BracketLeft', altKey: true });
      expect(screen.getByText('2 / 3')).toBeInTheDocument();

      // Resolving the active card moves the highlight to the topmost visible one
      // (scrolled to 170, d1 is above the top and d3 is still in view).
      act(() => { useSessionStore.getState().applyFrame({ kind: 'decision_card_removed', decision_id: 'd2' }); });
      expect(screen.getByText('2 / 2')).toBeInTheDocument();
      expect(li('d3').querySelector('article')).toHaveClass('ring-1');
    } finally { restore(); }
  });

  it('keeps drafts and in-flight state across Activity and Decisions', async () => {
    let resolve!: (value: unknown) => void;
    const dispatch = vi.fn().mockReturnValue(new Promise(done => { resolve = done; }));
    hydrate([liveRow('s1', { title: 'Decider' })], [decision('d1', 's1', NOW)]);
    useSessionStore.setState({ dispatchAction: dispatch });
    render(<NotificationsView />);
    fireEvent.click(screen.getByRole('button', { name: /1\. Alpha/ }));
    fireEvent.change(screen.getByLabelText('Quick Reply'), { target: { value: 'half typed' } });

    fireEvent.click(screen.getByRole('tab', { name: 'Decisions (1)' }));
    expect(screen.getByRole('button', { name: /1\. Alpha/ })).toHaveAttribute('aria-pressed', 'true');
    expect(screen.getByLabelText('Quick Reply')).toHaveValue('half typed');
    fireEvent.click(screen.getByText('Confirm selection'));
    await waitFor(() => expect(useUiStore.getState().decisionDrafts.d1?.pending).toBe(true));

    fireEvent.click(screen.getByRole('tab', { name: 'Activity (0)' }));
    expect(screen.getByLabelText('Quick Reply')).toBeDisabled();
    fireEvent.click(screen.getByText('Confirm selection'));
    expect(dispatch).toHaveBeenCalledTimes(1);
    await act(async () => { resolve({ accepted: true }); });
    await waitFor(() => expect(useUiStore.getState().decisionDrafts.d1).toBeUndefined());
  });

  it('remembers a separate scroll position for each tab', () => {
    const restore = fakeLayout();
    try {
      hydrate([liveRow('s1', { title: 'Decider' })], [decision('d1', 's1', NOW)]);
      const { container } = render(<AppShell><NotificationsView /></AppShell>);
      const main = container.querySelector('main') as HTMLElement;
      main.scrollTop = 150;
      fireEvent.scroll(main);

      fireEvent.click(screen.getByRole('tab', { name: 'Decisions (1)' }));
      expect(main.scrollTop).toBe(0); // Decisions has not been scrolled
      main.scrollTop = 80;
      fireEvent.scroll(main);
      expect(useUiStore.getState().priorityScrollTop).toEqual({ activity: 150, decisions: 80 });

      fireEvent.click(screen.getByRole('tab', { name: 'Activity (0)' }));
      expect(main.scrollTop).toBe(150);
      fireEvent.click(screen.getByRole('tab', { name: 'Decisions (1)' }));
      expect(main.scrollTop).toBe(80);
    } finally { restore(); }
  });

  it('restores the Decisions tab from its own anchor, clamped to the card’s current height', () => {
    const restore = fakeLayout({ stack: true });
    try {
      hydrate([liveRow('s1', { title: 'Decider' })], [decision('d1', 's1', NOW - 1_000), decision('d2', 's1', NOW - 2_000)]);
      // Left deep inside an expanded d2; it is 100px tall now. Activity has its own, different place.
      useUiStore.setState({
        priorityTab: 'decisions',
        priorityScrollTop: { activity: 40, decisions: 900 },
        priorityAnchor: { activity: { key: 'decision:d1', offset: 7 }, decisions: { key: 'decision:d2', offset: -500 } },
      });
      const { container } = render(<AppShell><NotificationsView /></AppShell>);
      // d2 is the second card (100px down): its top lands at 0, not 500px past it.
      expect((container.querySelector('main') as HTMLElement).scrollTop).toBe(100);
      expect(useUiStore.getState().priorityAnchor.activity).toEqual({ key: 'decision:d1', offset: 7 });
    } finally { restore(); }
  });

  it('follows manual scrolling: the topmost visible decision becomes active, enabling Previous', () => {
    const restore = fakeLayout({ stack: true });
    try {
      hydrate(
        [liveRow('s1', { title: 'Decider' })],
        [1, 2, 3, 4].map(n => decision(`d${n}`, 's1', NOW - n * 1_000)),
      );
      useUiStore.setState({ priorityTab: 'decisions' });
      const { container } = render(<AppShell><NotificationsView /></AppShell>);
      const main = container.querySelector('main') as HTMLElement;
      expect(screen.getByText('1 / 4')).toBeInTheDocument();
      expect(screen.getByRole('button', { name: '‹ Previous' })).toBeDisabled();

      main.scrollTop = 250; // d1 and d2 are above the top; d3 is the topmost in view
      fireEvent.scroll(main);
      expect(screen.getByText('3 / 4')).toBeInTheDocument();
      expect(screen.getByRole('button', { name: '‹ Previous' })).toBeEnabled();

      // Next steps from the card now in view, not from the one that scrolled away.
      fireEvent.click(screen.getByRole('button', { name: 'Next ›' }));
      expect(screen.getByText('4 / 4')).toBeInTheDocument();
    } finally { restore(); }
  });

  it('keeps a pending decision target across prior cursors and restored scroll until the card arrives', () => {
    const restore = fakeLayout({ stack: true });
    try {
      hydrate([liveRow('s1', { title: 'Decider' })], [decision('d1', 's1', NOW - 1_000)]);
      useSessionStore.setState({ decisionCardsCursor: { incarnation: 'inc', sequence: 1 } });
      useUiStore.setState({
        priorityTab: 'decisions',
        priorityScrollTop: { activity: 0, decisions: 50 },
        pendingDecisionId: 'd3',
      });
      const { container } = render(<AppShell><NotificationsView /></AppShell>);
      const main = container.querySelector('main') as HTMLElement;
      fireEvent.scroll(main);
      expect(useUiStore.getState().pendingDecisionId).toBe('d3');

      // An unrelated sync while d3 is still in flight keeps d3 armed.
      act(() => {
        useSessionStore.setState({
          decisionCards: [decision('d1', 's1', NOW - 1_000), decision('d2', 's1', NOW - 2_000)],
          decisionCardsCursor: { incarnation: 'inc', sequence: 2 },
        });
      });
      expect(useUiStore.getState().pendingDecisionId).toBe('d3');

      act(() => {
        useSessionStore.setState({
          decisionCards: [1, 2, 3].map(n => decision(`d${n}`, 's1', NOW - n * 1_000)),
          decisionCardsCursor: { incarnation: 'inc', sequence: 3 },
        });
      });

      expect(screen.getByText('3 / 3')).toBeInTheDocument();
      expect(main.scrollTop).toBe(200);
      expect(useUiStore.getState().activeDecisionId).toBe('d3');
      expect(useUiStore.getState().pendingDecisionId).toBeNull();
    } finally { restore(); }
  });

  it('cancels a pending decision target on manual scroll input so a late card does not hijack focus', () => {
    const restore = fakeLayout({ stack: true });
    try {
      hydrate([liveRow('s1', { title: 'Decider' })], [decision('d1', 's1', NOW - 1_000), decision('d2', 's1', NOW - 2_000)]);
      useSessionStore.setState({ decisionCardsCursor: { incarnation: 'inc', sequence: 1 } });
      useUiStore.setState({ priorityTab: 'decisions', pendingDecisionId: 'd3' });
      const { container } = render(<AppShell><NotificationsView /></AppShell>);
      const main = container.querySelector('main') as HTMLElement;

      fireEvent.wheel(main);
      expect(useUiStore.getState().pendingDecisionId).toBeNull();

      act(() => {
        useSessionStore.setState({
          decisionCards: [1, 2, 3].map(n => decision(`d${n}`, 's1', NOW - n * 1_000)),
          decisionCardsCursor: { incarnation: 'inc', sequence: 2 },
        });
      });

      expect(screen.getByText('1 / 3')).toBeInTheDocument();
      expect(main.scrollTop).toBe(0);
    } finally { restore(); }
  });

  it('cancels a pending decision target when the user interacts with controls outside main', () => {
    const restore = fakeLayout({ stack: true });
    try {
      hydrate([liveRow('s1', { title: 'Decider' })], [decision('d1', 's1', NOW - 1_000)]);
      useSessionStore.setState({ decisionCardsCursor: { incarnation: 'inc', sequence: 1 } });
      useUiStore.setState({ priorityTab: 'decisions', pendingDecisionId: 'd3' });
      render(
        <div>
          <aside>
            <input aria-label="Sidebar filter" />
          </aside>
          <main>
            <NotificationsView />
          </main>
        </div>,
      );
      const filter = screen.getByLabelText('Sidebar filter');
      filter.focus();
      fireEvent.keyDown(filter, { key: 'a' });
      expect(useUiStore.getState().pendingDecisionId).toBeNull();

      // Re-arm and verify clicking outside main also cancels without stealing focus on late arrival.
      act(() => {
        useUiStore.setState({ pendingDecisionId: 'd3' });
      });
      fireEvent.pointerDown(filter);
      expect(useUiStore.getState().pendingDecisionId).toBeNull();

      act(() => {
        useSessionStore.setState({
          decisionCards: [decision('d1', 's1', NOW - 1_000), decision('d3', 's1', NOW - 3_000)],
          decisionCardsCursor: { incarnation: 'inc', sequence: 2 },
        });
      });
      expect(document.activeElement).toBe(filter);
    } finally { restore(); }
  });

  it('keeps the decision target through held Enter but cancels on a fresh press while Priority loads', () => {
    const restore = fakeLayout({ stack: true });
    try {
      hydrate([liveRow('s1', { title: 'Decider' })], [decision('d1', 's1', NOW - 1_000), decision('d3', 's1', NOW - 3_000)]);
      useUiStore.setState({ route: { name: 'priority' }, priorityTab: 'decisions', pendingDecisionId: 'd3' });
      const { rerender } = render(
        <div>
          <aside>
            <input aria-label="Sidebar filter" />
          </aside>
          <AppShell>
            <div role="status">Loading…</div>
          </AppShell>
        </div>,
      );
      const filter = screen.getByLabelText('Sidebar filter');
      filter.focus();
      fireEvent.keyDown(filter, { key: 'Enter', ctrlKey: true, shiftKey: true, repeat: true });
      expect(useUiStore.getState().pendingDecisionId).toBe('d3');
      fireEvent.keyDown(filter, { key: 'Enter', repeat: true });
      expect(useUiStore.getState().pendingDecisionId).toBe('d3');
      fireEvent.keyDown(filter, { key: 'Enter' });
      expect(useUiStore.getState().pendingDecisionId).toBeNull();

      rerender(
        <div>
          <aside>
            <input aria-label="Sidebar filter" />
          </aside>
          <AppShell>
            <NotificationsView />
          </AppShell>
        </div>,
      );
      expect(document.activeElement).toBe(filter);
    } finally { restore(); }
  });

  it('preserves topmost-visible recovery when the active card resolves while a pending target is absent', () => {
    const restore = fakeLayout({ stack: true });
    try {
      hydrate(
        [liveRow('s1', { title: 'Decider' })],
        [1, 2, 3, 4].map(n => decision(`d${n}`, 's1', NOW - n * 1_000)),
      );
      useUiStore.setState({ priorityTab: 'decisions', activeDecisionId: 'd3', pendingDecisionId: 'gone' });
      const { container } = render(<AppShell><NotificationsView /></AppShell>);
      const main = container.querySelector('main') as HTMLElement;
      main.scrollTop = 200; // d3 is at top of view, d4 below it
      fireEvent.scroll(main);
      expect(screen.getByText('3 / 4')).toBeInTheDocument();

      // Active card d3 resolves while `gone` is still pending: falls through to topmost visible d4.
      act(() => {
        useSessionStore.setState({
          decisionCards: [1, 2, 4].map(n => decision(`d${n}`, 's1', NOW - n * 1_000)),
        });
      });

      expect(screen.getByText('3 / 3')).toBeInTheDocument();
      expect(screen.getByRole('button', { name: '‹ Previous' })).toBeEnabled();
      expect(useUiStore.getState().activeDecisionId).toBe('d4');
      expect(useUiStore.getState().pendingDecisionId).toBe('gone');
    } finally { restore(); }
  });

  it('surfaces launch failures counted by attentionCount and lets them be dismissed', () => {
    hydrate([], []);
    useSessionStore.setState(state => ({
      meta: {
        ...state.meta!,
        launch_failures: [{ id: 'lf-1', workspace_id: 'w1', error: 'Clone failed.' }],
      },
    }));
    render(<NotificationsView />);
    expect(useSessionStore.getState().attentionCount).toBe(1);
    expect(screen.getByRole('tab', { name: 'Activity (0)' })).toBeInTheDocument();
    expect(screen.getByRole('tab', { name: 'Decisions (0)' })).toBeInTheDocument();
    expect(screen.getByText('A session could not be started')).toBeInTheDocument();
    expect(screen.getByText('Clone failed.')).toBeInTheDocument();
    expect(screen.queryByText('All caught up')).not.toBeInTheDocument();

    fireEvent.click(screen.getByRole('button', { name: 'Dismiss launch failure' }));
    expect(useSessionStore.getState().attentionCount).toBe(0);
    expect(screen.queryByText('A session could not be started')).not.toBeInTheDocument();
    expect(screen.getByText('All caught up')).toBeInTheDocument();
  });

  it('keeps a formatted launch event after dismissing its live alert', () => {
    hydrate([], []);
    const error = 'Failed to clone `project`.';
    useSessionStore.setState(state => ({ meta: { ...state.meta!,
      launch_failures: [{ id: 'attempt', workspace_id: 'w1', error }],
      activity_feed: { incarnation: 'fifo', revision: 1, high_water_seq: 1, read_through_seq: 0,
        entries: [{ kind: 'launch', seq: 1, session_id: '', created_at_ms: 1, launch_id: 'attempt', headline: error }] },
    } }));
    render(<NotificationsView />);
    fireEvent.click(screen.getByRole('button', { name: 'Dismiss launch failure' }));
    expect(screen.getByText('project').tagName).toBe('CODE');
    expect(screen.queryByRole('button', { name: 'Dismiss launch failure' })).not.toBeInTheDocument();
  });

  it('shows All caught up when the only launch failure belongs to a muted session', () => {
    hydrate([liveRow('muted', { notifications_ignored: true })], []);
    useSessionStore.setState(state => ({ meta: { ...state.meta!, launch_failures: [
      { id: 'muted-launch', session_id: 'muted', workspace_id: 'w1', error: 'Clone failed.' },
    ] } }));
    render(<NotificationsView />);
    expect(screen.getByRole('heading', { name: 'All caught up' })).toBeInTheDocument();
    expect(screen.getByRole('tab', { name: 'Activity (0)' })).toBeInTheDocument();
    expect(screen.getByRole('tab', { name: 'Decisions (0)' })).toBeInTheDocument();
    expect(screen.queryByText('Clone failed.')).not.toBeInTheDocument();
    expect(screen.queryByText(/awaiting you/)).not.toBeInTheDocument();
  });

  it('groups adjacent launch and notification rows by session and keeps unattributed failures separate', () => {
    const launches = [
      { id: 'one', session_id: 's1', workspace_id: 'w', created_at_ms: 10, error: 'First failure' },
      { id: 'two', session_id: 's1', workspace_id: 'w', created_at_ms: 15, error: 'Second failure' },
      { id: 'three', session_id: 's1', workspace_id: 'w', created_at_ms: 30, error: 'Third failure' },
      { id: 'four', session_id: 's1', workspace_id: 'w', created_at_ms: 50, error: 'Fourth failure' },
      { id: 'unknown1', workspace_id: 'w', created_at_ms: 60, error: 'Unknown one' },
      { id: 'unknown2', workspace_id: 'w', created_at_ms: 70, error: 'Unknown two' },
      { id: 'five', session_id: 's1', workspace_id: 'w', created_at_ms: 80, error: 'Fifth failure' },
    ];
    hydrate([liveRow('s1', { title: 'Grouped session', notification_card: notification({
      entries: [20, 40].map(completed_at_ms => ({ completed_ordinal: completed_at_ms, completed_at_ms, kind: 'important', message: 'none' })),
    }) })], []);
    useSessionStore.setState(state => ({ meta: { ...state.meta!, launch_failures: launches } }));
    const { container } = render(<NotificationsView />);
    const rows = screen.getAllByRole('listitem');
    expect(rows.map(row => row.querySelector('[data-priority-entry]')?.getAttribute('data-priority-entry') ?? row.getAttribute('data-priority-entry')))
      .toEqual(['launch-failure:one', 'launch-failure:two', 'completion:s1:20', 'launch-failure:three', 'completion:s1:40', 'launch-failure:four', 'launch-failure:unknown1', 'launch-failure:unknown2', 'launch-failure:five']);
    expect(screen.getAllByText('Grouped session')).toHaveLength(2);
    for (const error of launches.map(launch => launch.error)) expect(screen.getByText(error)).toBeInTheDocument();
    const headings = screen.getAllByText('A session could not be started');
    expect(headings.map(heading => heading.classList.contains('sr-only'))).toEqual([false, true, true, true, false, false, false]);
    expect(container.querySelector('[data-priority-entry="launch-failure:unknown1"]')).not.toHaveAttribute('data-priority-session-title');
    expect(screen.getAllByRole('button', { name: 'Dismiss launch failure' })).toHaveLength(7);
  });

  it('shows the first visible session name through long runs and transitions, then hides it at the heading', () => {
    const layout = fakeActivityLayout();
    try {
      hydrate([
        liveRow('s1', { title: 'Long session', notification_card: notification({ entries: [1, 2, 3].map(ordinal => ({
          completed_ordinal: ordinal,
          completed_at_ms: ordinal,
          kind: 'important',
          message: 'none',
        })) }) }),
        liveRow('s2', { title: 'Next session', notification_card: notification({ entries: [4, 5].map(ordinal => ({
          completed_ordinal: ordinal,
          completed_at_ms: ordinal,
          kind: 'important',
          message: 'none',
        })) }) }),
      ], []);
      const { container } = render(<main><NotificationsView /></main>);
      const main = container.querySelector('main')!;
      const continuation = () => container.querySelector('[data-priority-continuation]')?.textContent ?? '';

      main.scrollTop = 0;
      fireEvent.scroll(main);
      expect(continuation()).toBe('');
      main.scrollTop = 150;
      fireEvent.scroll(main);
      expect(continuation()).toBe('Long session');
      main.scrollTop = 250;
      fireEvent.scroll(main);
      expect(continuation()).toBe('Long session');
      const controls = container.querySelector<HTMLElement>('[data-priority-controls]')!;
      expect(controls).toHaveClass('sticky');
      expect(controls).toContainElement(container.querySelector('[data-priority-continuation]'));
      main.scrollTop = 280;
      fireEvent.scroll(main);
      expect(continuation()).toBe('Long session');
      main.scrollTop = 299.34;
      fireEvent.scroll(main);
      expect(continuation()).toBe('Long session');
      main.scrollTop = 300;
      fireEvent.scroll(main);
      expect(continuation()).toBe('');
      main.scrollTop = 307;
      fireEvent.scroll(main);
      expect(continuation()).toBe('Next session');
      main.scrollTop = 450;
      fireEvent.scroll(main);
      expect(continuation()).toBe('Next session');
      main.scrollTop = 300;
      fireEvent.scroll(main);
      expect(continuation()).toBe('');
      main.scrollTop = 0;
      fireEvent.scroll(main);
      expect(continuation()).toBe('');
    } finally {
      layout.restore();
    }
  });

  it('keeps an expanded event mounted when an intervening session event is removed', async () => {
    hydrate([
      liveRow('s1', { title: 'Long session', notification_card: notification({ entries: [1, 3].map(ordinal => ({
        completed_ordinal: ordinal,
        completed_at_ms: ordinal,
        kind: 'important',
        message: { found: `m${ordinal}` },
      })) }) }),
      liveRow('s2', { title: 'Intervening session', attention: 'failed', last_activity_at_ms: 2 }),
    ], []);
    mockFetch({ '/api/v1/sessions/s1/notification-message': () => jsonResponse({ text: 'Expanded summary' }) });
    const { container } = render(<main><NotificationsView /></main>);
    const expanded = container.querySelector<HTMLElement>('[data-priority-entry="completion:s1:3"]')!;
    fireEvent.click(within(expanded).getByRole('button', { name: 'Show full message' }));
    expect(await within(expanded).findByText('Expanded summary')).toBeInTheDocument();

    act(() => useSessionStore.setState(state => {
      const { s2: _removed, ...sessionsById } = state.sessionsById;
      return { sessionsById };
    }));

    expect(container.querySelector('[data-priority-entry="completion:s1:3"]')).toBe(expanded);
    expect(within(expanded).getByText('Expanded summary')).toBeInTheDocument();
  });

  it('anchors Activity scroll restoration on launch failures when opening one and returning', () => {
    const restore = fakeLayout({ stack: true });
    try {
      const failures = [1, 2, 3, 4, 5, 6].map(index => ({
        id: `lf-${index}`,
        workspace_id: 'w1',
        created_at_ms: index,
        error: `Failure ${index}.`,
        ...(index === 3 ? { session_id: 's-fail-3' } : {}),
      }));
      hydrate(
        [
          liveRow('s-fail-3', { title: 'Failed launch' }),
          liveRow('s-other', { title: 'Later activity', notification_card: notification({ since_ms: NOW - 60_000 }) }),
        ],
        [],
      );
      useSessionStore.setState(state => ({ meta: { ...state.meta!, launch_failures: failures } }));

      const { unmount } = render(<main><NotificationsView /></main>);
      const main = document.querySelector('main')!;
      main.scrollTop = 150;
      fireEvent.scroll(main);

      fireEvent.click(screen.getByRole('button', { name: 'Open' }));
      expect(useUiStore.getState().priorityAnchor.activity).toEqual({
        key: 'launch-failure:lf-3',
        offset: 50,
      });
      expect(useUiStore.getState().route).toEqual({
        name: 'conversation',
        sessionId: 's-fail-3',
        from: 'priority',
      });

      unmount();
      // Remove the oldest failure while away; returning should keep lf-3 at offset 50 (scrollTop 50).
      useSessionStore.setState(state => ({
        meta: { ...state.meta!, launch_failures: failures.slice(1) },
      }));
      useUiStore.setState({ route: { name: 'priority' }, priorityTab: 'activity' });
      render(<main><NotificationsView /></main>);
      expect(document.querySelector('main')!.scrollTop).toBe(50);
    } finally {
      restore();
    }
  });

  it('preserves a pending decision target across an initial 401 sign-in challenge', () => {
    useUiStore.setState({ route: { name: 'priority' }, priorityTab: 'decisions', pendingDecisionId: 'd3' });
    useSessionStore.getState().handleSignedOut();
    expect(useUiStore.getState().pendingDecisionId).toBe('d3');
  });

  it('keeps in-memory launch-failure dismissals across same-daemon resets and clears on incarnation change or sign-out', () => {
    const failure = { id: 'lf-1', workspace_id: 'w1', error: 'Clone failed.' };
    const snapshot = (incarnation: string, sequence: number, launchFailures?: typeof failure[]) => ({
      ...metadata(launchFailures ? { launch_failures: launchFailures } : {}),
      sessions: [],
      interned: {},
      cursor: { incarnation, sequence },
    });

    useSessionStore.getState().handleSignedOut();
    useSessionStore.getState().applySnapshot(snapshot('daemon-a', 1, [failure]));
    expect(useSessionStore.getState().attentionCount).toBe(1);

    // Dismissing for the first time during reset_required (when cursor is null)
    // survives the replacement snapshot for the same daemon incarnation.
    useSessionStore.getState().applyFrame({ kind: 'reset_required' });
    expect(useSessionStore.getState().cursor).toBeNull();
    useSessionStore.getState().dismissLaunchFailure('lf-1');
    expect(useSessionStore.getState().attentionCount).toBe(0);
    useSessionStore.getState().applySnapshot(snapshot('daemon-a', 2, [failure]));
    expect(useSessionStore.getState().attentionCount).toBe(0);

    // A replacement snapshot from a different daemon incarnation clears dismissals
    // even if the new daemon reuses the same failure ID.
    useSessionStore.getState().applyFrame({ kind: 'reset_required' });
    useSessionStore.getState().applySnapshot(snapshot('daemon-b', 1, [failure]));
    expect(useSessionStore.getState().attentionCount).toBe(1);

    // Returning to daemon-a starts fresh (dismissals are in-memory per connection).
    useSessionStore.getState().applySnapshot(snapshot('daemon-a', 3, [failure]));
    expect(useSessionStore.getState().attentionCount).toBe(1);

    // Sign-out clears in-memory dismissals for the same incarnation too.
    useSessionStore.getState().dismissLaunchFailure('lf-1');
    expect(useSessionStore.getState().attentionCount).toBe(0);
    useSessionStore.getState().handleSignedOut();
    useSessionStore.getState().applySnapshot(snapshot('daemon-a', 4, [failure]));
    expect(useSessionStore.getState().attentionCount).toBe(1);
  });

  it('preserves launch-failure dismissals on unrelated deltas and prunes them when cleared by the daemon', () => {
    const failure = { id: 'lf-1', workspace_id: 'w1', error: 'Clone failed.' };
    useSessionStore.getState().handleSignedOut();
    useSessionStore.getState().applySnapshot({
      ...metadata({ launch_failures: [failure] }),
      sessions: [],
      interned: {},
      cursor: { incarnation: 'daemon-a', sequence: 1 },
    });
    useSessionStore.getState().dismissLaunchFailure('lf-1');
    expect(useSessionStore.getState().attentionCount).toBe(0);

    // Delta omitting launch_failures leaves the dismissal intact.
    useSessionStore.getState().applyFrame({
      kind: 'delta',
      from: { incarnation: 'daemon-a', sequence: 1 },
      cursor: { incarnation: 'daemon-a', sequence: 2 },
      metadata: { revision: 2, server_time_ms: NOW, generated_at: '2026-04-17T12:00:01Z' },
      sessions: [],
      detail_changed: [],
      interned: {},
    });
    expect(useSessionStore.getState().dismissedLaunchFailureIds).toEqual({ 'lf-1': true });
    expect(useSessionStore.getState().attentionCount).toBe(0);

    // Delta explicitly reporting an empty failure list prunes the dismissed ID.
    useSessionStore.getState().applyFrame({
      kind: 'delta',
      from: { incarnation: 'daemon-a', sequence: 2 },
      cursor: { incarnation: 'daemon-a', sequence: 3 },
      metadata: { revision: 3, server_time_ms: NOW, generated_at: '2026-04-17T12:00:02Z', launch_failures: [] },
      sessions: [],
      detail_changed: [],
      interned: {},
    });
    expect(useSessionStore.getState().dismissedLaunchFailureIds).toEqual({});
    expect(useSessionStore.getState().attentionCount).toBe(0);

    // A full snapshot omitting launch_failures also prunes dismissed IDs.
    useSessionStore.getState().applySnapshot({
      ...metadata({ launch_failures: [failure] }),
      sessions: [],
      interned: {},
      cursor: { incarnation: 'daemon-a', sequence: 4 },
    });
    useSessionStore.getState().dismissLaunchFailure('lf-1');
    expect(useSessionStore.getState().dismissedLaunchFailureIds).toEqual({ 'lf-1': true });
    useSessionStore.getState().applySnapshot({
      ...metadata({}),
      sessions: [],
      interned: {},
      cursor: { incarnation: 'daemon-a', sequence: 5 },
    });
    expect(useSessionStore.getState().dismissedLaunchFailureIds).toEqual({});
  });

  it('does not swallow Alt+brackets when there is only one decision', () => {
    hydrate([liveRow('s1', { title: 'Decider' })], [decision('d1', 's1', NOW)]);
    useUiStore.setState({ priorityTab: 'decisions' });
    render(<NotificationsView />);
    const alone = new KeyboardEvent('keydown', { code: 'BracketRight', altKey: true, cancelable: true, bubbles: true });
    document.body.dispatchEvent(alone);
    expect(alone.defaultPrevented).toBe(false);
  });

  it('restores below the sticky Previous/Next bar when an entry came back shorter', () => {
    const restore = fakeLayout({ stack: true, bar: 50 });
    try {
      hydrate([liveRow('s1', { title: 'Decider' })], [decision('d1', 's1', NOW - 1_000), decision('d2', 's1', NOW - 2_000)]);
      useUiStore.setState({
        priorityTab: 'decisions',
        priorityScrollTop: { activity: 0, decisions: 900 },
        priorityAnchor: { activity: null, decisions: { key: 'decision:d2', offset: -500 } },
      });
      const { container } = render(<AppShell><NotificationsView /></AppShell>);
      // d2 sits 100px down; its top lands at 50, just under the 50px bar, not at 0.
      expect((container.querySelector('main') as HTMLElement).scrollTop).toBe(50);
    } finally { restore(); }
  });

  it('moves the active decision to the topmost visible card when the active one resolves in place', () => {
    const restore = fakeLayout({ stack: true });
    try {
      hydrate(
        [liveRow('s1', { title: 'Decider' })],
        [1, 2, 3, 4, 5].map(n => decision(`d${n}`, 's1', NOW - n * 1_000)),
      );
      useUiStore.setState({ priorityTab: 'decisions' });
      const { container } = render(<AppShell><NotificationsView /></AppShell>);
      const main = container.querySelector('main') as HTMLElement;
      main.scrollTop = 200; // d3 is topmost in view
      fireEvent.scroll(main);
      expect(screen.getByText('3 / 5')).toBeInTheDocument();

      // d3 resolves; the scroll position does not change, so no scroll event fires.
      act(() => { useSessionStore.getState().applyFrame({ kind: 'decision_card_removed', decision_id: 'd3' }); });
      expect(screen.getByText('3 / 4')).toBeInTheDocument(); // d4 is the topmost visible, not d1
      expect(screen.getByRole('button', { name: '‹ Previous' })).toBeEnabled();
      fireEvent.click(screen.getByRole('button', { name: 'Next ›' }));
      expect(screen.getByText('4 / 4')).toBeInTheDocument();
    } finally { restore(); }
  });

  it('keeps the selected decision active after Open Session and Back', () => {
    const restore = fakeLayout({ stack: true });
    try {
      hydrate(
        [liveRow('s1', { title: 'Decider' })],
        [1, 2, 3].map(n => decision(`d${n}`, 's1', NOW - n * 1_000)),
      );
      useUiStore.setState({ priorityTab: 'decisions' });
      const first = render(<AppShell><NotificationsView /></AppShell>);
      // All three cards are in view; select the second by touching it.
      fireEvent.click(document.querySelector('[data-decision-id="d2"] article')!);
      expect(screen.getByText('2 / 3')).toBeInTheDocument();

      first.unmount(); // Open Session replaces the view; Back mounts it again.
      render(<AppShell><NotificationsView /></AppShell>);
      expect(screen.getByText('2 / 3')).toBeInTheDocument();
      fireEvent.click(screen.getByRole('button', { name: 'Next ›' }));
      expect(screen.getByText('3 / 3')).toBeInTheDocument();
    } finally { restore(); }
  });

  it('exposes the holder Resume button in Decisions when a suspended child permission bubbles to a live ancestor', () => {
    useUiStore.setState({ priorityTab: 'decisions' });
    useUiStore.setState({ priorityTab: 'activity' });
    const parent = liveRow('parent-1', {
      title: 'Live parent',
      workspace_id: 'ws-1',
      notification_card: {
        since_ms: NOW - 1_000,
        badge: 'needs_input',
        entries: [],
        dismissal: null,
        holder: 'child-1',
        has_decision_form: true,
        form: { source: 'elicitation', request_id: 'perm-1', message: 'Allow tool call?', raised_at_ms: NOW - 1_000 },
      },
      last_message_at_ms: NOW - 1_000,
    });
    const suspendedChild = liveRow('child-1', {
      title: 'Suspended child',
      workspace_id: 'ws-1',
      subagent_parent_id: 'parent-1',
      lifecycle: 'suspended',
      notification_card: null,
      capabilities: {
        ...liveRow('child-1').capabilities,
        open: false,
        resume: true,
      },
      pending_elicitations: [
        {
          id: 'perm-1',
          message: 'Allow tool call?',
          fields: [{ id: 'decision', title: 'Decision', kind: 'text', required: false }],
        },
      ],
    });
    hydrate([parent, suspendedChild], []);
    useUiStore.setState({ priorityTab: 'decisions' });
    render(<NotificationsView />);

    const embedded = screen.getByTestId('elicitation-card-parent-1');
    expect(within(embedded).getByText('Resume the session to answer.')).toBeInTheDocument();
    const resumeButton = within(embedded).getByRole('button', { name: 'Resume' });
    fireEvent.click(resumeButton);
    expect(useUiStore.getState().route).toEqual({
      name: 'resume',
      workspaceId: 'ws-1',
      sessionId: 'child-1',
      from: 'priority',
    });
  });

  it('requires an explicit permission choice before confirming and disables unavailable decline', async () => {
    useUiStore.setState({ priorityTab: 'decisions' });
    const row = elicitationRow('s1', { pending_elicitations: [{ id: 'p1', message: 'Run command?', tool_permission: { skip: false }, fields: [{ id: 'choice', title: 'Permission', kind: 'single_select', required: true, default: 'allow', options: [{ value: 'allow', title: 'Allow' }] }] }], notification_card: notification({ has_decision_form: true, form: { source: 'elicitation', request_id: 'p1', message: 'Run command?', raised_at_ms: NOW - 1000 } }) });
    hydrate([row], []);
    const fetchMock = mockFetch({ '/api/v1/actions': () => new Response(null, { status: 202 }) });
    render(<NotificationsView />);
    const card = screen.getByTestId('elicitation-card-s1');
    const confirm = within(card).getByRole('button', { name: 'Confirm selection' });
    expect(confirm).toBeDisabled();
    expect(within(card).getByRole('button', { name: 'Decline' })).toBeDisabled();
    fireEvent.keyDown(card, { key: '1', ctrlKey: true });
    expect(within(card).getByRole('radio', { name: /Allow/ })).toBeChecked();
    expect(fetchMock.calls.filter(call => call.url === '/api/v1/actions')).toHaveLength(0);
    fireEvent.click(confirm);
    await waitFor(() => expect(fetchMock.calls.filter(call => call.url === '/api/v1/actions')).toHaveLength(1));
    expect(JSON.parse(String(fetchMock.calls.find(call => call.url === '/api/v1/actions')?.init?.body))).toMatchObject({ response: { action: 'accept', content: { choice: 'allow' } } });
  });

  it('shares permission submission and answered state across Activity and Decisions tabs', async () => {
    useUiStore.setState({ priorityTab: 'decisions' });
    const permRow = elicitationRow('s1', {
      title: 'Worker',
      pending_elicitations: [
        {
          id: 'perm-1',
          message: 'Run git push?',
          fields: [
            {
              id: 'decision',
              title: 'Decision',
              kind: 'single_select',
              required: true,
              options: [
                { value: 'allow', title: 'Allow' },
                { value: 'deny', title: 'Deny' },
              ],
            },
          ],
        },
      ],
      notification_card: notification({
        has_decision_form: true,
        form: { source: 'elicitation', request_id: 'perm-1', message: 'Run git push?', raised_at_ms: NOW - 1_000 },
      }),
    });
    hydrate([permRow], []);
    let resolveSubmit: ((response: Response) => void) | undefined;
    const fetchMock = mockFetch({
      '/api/v1/actions': () =>
        new Promise<Response>(resolve => {
          resolveSubmit = resolve;
        }),
    });
    render(<NotificationsView />);

    // Submit on Decisions while the HTTP action remains in flight.
    fireEvent.click(await screen.findByRole('radio', { name: /Allow/ }));
    fireEvent.click(screen.getByRole('button', { name: /Confirm selection/ }));
    expect(await screen.findByText('Sending answer…')).toBeInTheDocument();
    expect(fetchMock.calls.filter(call => call.url === '/api/v1/actions')).toHaveLength(1);

    // Activity shows the compact form while the answer remains in flight.
    fireEvent.click(screen.getByRole('tab', { name: 'Activity (0)' }));
    expect(screen.getByRole('button', { name: 'Show form message' })).toBeInTheDocument();
    expect(fetchMock.calls.filter(call => call.url === '/api/v1/actions')).toHaveLength(1);

    // Once the action succeeds (before the stream removes perm-1), switching back
    // to Decisions keeps the answered permission hidden rather than re-offering it.
    await act(async () => {
      resolveSubmit?.(new Response(null, { status: 202 }));
    });
    fireEvent.click(screen.getByRole('tab', { name: 'Decisions (1)' }));
    expect(await screen.findByText('Answer sent.')).toBeInTheDocument();
    expect(screen.queryByRole('radio', { name: /Allow/ })).not.toBeInTheDocument();
    expect(screen.queryByRole('button', { name: 'Confirm selection' })).not.toBeInTheDocument();
    expect(fetchMock.calls.filter(call => call.url === '/api/v1/actions')).toHaveLength(1);
  });

  it('shares reviewer permission submission state when switching from reviewed parent projection to reviewer child detail', async () => {
    useUiStore.setState({ priorityTab: 'decisions' });
    const permFields = [
      {
        id: 'decision',
        title: 'Decision',
        kind: 'single_select' as const,
        required: true,
        options: [
          { value: 'allow', title: 'Allow' },
          { value: 'deny', title: 'Deny' },
        ],
      },
    ];
    const parentRow = liveRow('parent-1', {
      title: 'Reviewed parent',
      notification_card: {
        since_ms: NOW - 1_000,
        badge: 'needs_input',
        entries: [],
        dismissal: null,
        holder: 'reviewer-1',
        has_decision_form: true,
        form: {
          source: 'elicitation',
          request_id: 'review.reviewer-1.perm-9',
          message: 'Allow reviewer read?',
          raised_at_ms: NOW - 1_000,
        },
      },
      pending_elicitations: [
        { id: 'review.reviewer-1.perm-9', message: 'Allow reviewer read?', fields: permFields },
      ],
      last_message_at_ms: NOW - 1_000,
    });
    const reviewerSummary = {
      ...liveRow('reviewer-1', { title: 'Reviewer', subagent_parent_id: 'parent-1', notification_card: null }),
      detail: false,
      queued_prompt_count: 0,
      pending_elicitation_count: 1,
      pending_elicitation_ids: ['perm-9'],
    } as unknown as SessionRow;
    const reviewerDetail = liveRow('reviewer-1', {
      title: 'Reviewer',
      subagent_parent_id: 'parent-1',
      notification_card: null,
      pending_elicitations: [
        { id: 'perm-9', message: 'Allow reviewer read?', fields: permFields },
      ],
    });
    hydrate([parentRow, reviewerSummary], []);

    let resolveChildDetail: ((response: Response) => void) | undefined;
    let resolveSubmit: ((response: Response) => void) | undefined;
    const fetchMock = mockFetch({
      '/api/v1/sessions/reviewer-1/row': () =>
        new Promise<Response>(resolve => {
          resolveChildDetail = resolve;
        }),
      '/api/v1/actions': () =>
        new Promise<Response>(resolve => {
          resolveSubmit = resolve;
        }),
    });
    render(<NotificationsView />);

    // While reviewer child detail is still loading, Decisions renders from the
    // reviewed parent's prefixed `review.reviewer-1.perm-9` projection, and
    // Open Session navigates to that parent where Conversation exposes the form.
    const card = screen.getByTestId('elicitation-card-parent-1');
    fireEvent.click(within(card).getByRole('button', { name: 'Open Session ↗' }));
    expect(useUiStore.getState().route).toEqual({
      name: 'conversation',
      sessionId: 'parent-1',
      from: 'priority',
    });
    useUiStore.setState({ route: { name: 'priority' } });

    fireEvent.click(await screen.findByRole('radio', { name: /Allow/ }));
    fireEvent.click(screen.getByRole('button', { name: /Confirm selection/ }));
    expect(await screen.findByText('Sending answer…')).toBeInTheDocument();
    expect(fetchMock.calls.filter(call => call.url === '/api/v1/actions')).toHaveLength(1);

    // Reviewer child detail now arrives with raw `perm-9` while submission is in flight:
    // the card switches to the child but shares the canonical submission key.
    await act(async () => {
      resolveChildDetail?.(jsonResponse({ revision: 2, row: reviewerDetail }));
    });
    expect(await screen.findByText('Sending answer…')).toBeInTheDocument();
    expect(screen.getByRole('button', { name: /Confirm selection/ })).toBeDisabled();

    // Once the submission resolves, the child projection also stays hidden.
    await act(async () => {
      resolveSubmit?.(new Response(null, { status: 202 }));
    });
    expect(await screen.findByText('Answer sent.')).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: /Confirm selection/ })).not.toBeInTheDocument();
    expect(fetchMock.calls.filter(call => call.url === '/api/v1/actions')).toHaveLength(1);
  });

  it('routes a nested metadata-only reviewer permission published on an unmuted grandparent through the muted reviewed parent', async () => {
    useUiStore.setState({ priorityTab: 'decisions' });
    const permFields = [
      {
        id: 'decision',
        title: 'Decision',
        kind: 'single_select' as const,
        required: true,
        options: [{ value: 'allow', title: 'Allow' }],
      },
    ];
    const grandparent = liveRow('grandparent-1', {
      title: 'Lead',
      notification_card: {
        since_ms: NOW - 1_000,
        badge: 'needs_input',
        entries: [],
        dismissal: null,
        holder: 'reviewer-nested',
        has_decision_form: true,
        form: {
          source: 'elicitation',
          request_id: 'review.reviewer-nested.perm-nested',
          message: 'Allow nested reviewer check?',
          raised_at_ms: NOW - 1_000,
        },
      },
      pending_elicitations: [],
      last_message_at_ms: NOW - 1_000,
    });
    const orchestratorSummary = {
      ...liveRow('orch-1', {
        title: 'Orchestrator',
        subagent_parent_id: 'grandparent-1',
        notifications_ignored: true,
        notification_card: null,
      }),
      detail: false,
      queued_prompt_count: 0,
      pending_elicitation_count: 1,
      pending_elicitation_ids: ['review.reviewer-nested.perm-nested'],
    } as unknown as SessionRow;
    const orchestratorDetail = liveRow('orch-1', {
      title: 'Orchestrator',
      subagent_parent_id: 'grandparent-1',
      notifications_ignored: true,
      notification_card: null,
      pending_elicitations: [
        { id: 'review.reviewer-nested.perm-nested', message: 'Allow nested reviewer check?', fields: permFields },
      ],
    });
    const reviewerDetail = liveRow('reviewer-nested', {
      title: 'Nested Reviewer',
      subagent_parent_id: 'orch-1',
      notifications_ignored: true,
      notification_card: null,
      // Reviewer transcript lacks the raw request; only orchestrator has the review projection.
      pending_elicitations: [],
    });
    hydrate([grandparent, orchestratorSummary, reviewerDetail], []);
    const fetchMock = mockFetch({
      '/api/v1/sessions/orch-1/row': () => jsonResponse({ revision: 2, row: orchestratorDetail }),
      '/api/v1/actions': () => new Response(null, { status: 202 }),
    });
    render(<NotificationsView />);

    await waitFor(() =>
      expect(fetchMock.calls.some(call => call.url.includes('/api/v1/sessions/orch-1/row'))).toBe(true),
    );
    const card = screen.getByTestId('elicitation-card-grandparent-1');
    expect(await screen.findByRole('button', { name: 'Confirm selection' })).toBeInTheDocument();

    fireEvent.click(within(card).getByRole('button', { name: 'Open Session ↗' }));
    expect(useUiStore.getState().route).toEqual({
      name: 'conversation',
      sessionId: 'orch-1',
      from: 'priority',
    });
    useUiStore.setState({ route: { name: 'priority' } });

    fireEvent.click(await screen.findByRole('radio', { name: /Allow/ }));
    fireEvent.click(screen.getByRole('button', { name: /Confirm selection/ }));
    await waitFor(() => expect(fetchMock.calls.filter(call => call.url === '/api/v1/actions')).toHaveLength(1));
    const body = JSON.parse(String(fetchMock.calls.find(call => call.url === '/api/v1/actions')?.init?.body));
    expect(body).toMatchObject({
      action: 'respond-elicitation',
      session_id: 'orch-1',
      elicitation_id: 'review.reviewer-nested.perm-nested',
    });
  });

  it('preserves the answered marker until both parent and reviewer child projections clear', async () => {
    const permFields = [
      {
        id: 'decision',
        title: 'Decision',
        kind: 'single_select' as const,
        required: true,
        options: [{ value: 'allow', title: 'Allow' }],
      },
    ];
    const parentWithPerm = liveRow('parent-1', {
      title: 'Parent',
      reviewer_session_ids: ['reviewer-1'],
      notification_card: null,
      pending_elicitations: [
        { id: 'review.reviewer-1.perm-1', message: 'Allow git status?', fields: permFields },
      ],
    });
    const parentCleared = liveRow('parent-1', {
      title: 'Parent',
      reviewer_session_ids: ['reviewer-1'],
      notification_card: null,
      pending_elicitations: [],
    });
    const reviewerWithPerm = liveRow('reviewer-1', {
      title: 'Reviewer',
      subagent_parent_id: 'parent-1',
      notification_card: null,
      pending_elicitations: [
        { id: 'perm-1', message: 'Allow git status?', fields: permFields },
      ],
    });
    const reviewerCleared = liveRow('reviewer-1', {
      title: 'Reviewer',
      subagent_parent_id: 'parent-1',
      notification_card: null,
      pending_elicitations: [],
    });

    // Direction 1: answered via parent; parent detail clears before reviewer child updates.
    hydrate([parentWithPerm, reviewerWithPerm], []);
    mockFetch({ '/api/v1/actions': () => new Response(null, { status: 202 }) });
    const { rerender, unmount } = render(<ElicitationHost session={parentWithPerm} />);
    fireEvent.click(await screen.findByRole('radio', { name: /Allow/ }));
    fireEvent.click(screen.getByRole('button', { name: /Confirm selection/ }));
    await waitFor(() =>
      expect(useUiStore.getState().elicitationSubmissions['reviewer-1:perm-1']?.status).toBe('answered'),
    );

    // Parent clears first while reviewer child still holds raw `perm-1`.
    act(() => {
      useSessionStore.setState(state => ({ sessionsById: { ...state.sessionsById, 'parent-1': parentCleared } }));
      pruneElicitationSubmissionsForSessions(useSessionStore.getState().sessionsById);
    });
    rerender(<ElicitationHost session={parentCleared} />);
    expect(useUiStore.getState().elicitationSubmissions['reviewer-1:perm-1']?.status).toBe('answered');

    // Opening the reviewer child before its detail updates must NOT re-offer `perm-1`.
    rerender(<ElicitationHost session={reviewerWithPerm} />);
    expect(screen.queryByTestId('elicitation-inline-card')).not.toBeInTheDocument();

    // Once the reviewer child clears too, the shared marker is retired cleanly.
    act(() => {
      useSessionStore.setState(state => ({ sessionsById: { ...state.sessionsById, 'reviewer-1': reviewerCleared } }));
      pruneElicitationSubmissionsForSessions(useSessionStore.getState().sessionsById);
    });
    rerender(<ElicitationHost session={reviewerCleared} />);
    expect(useUiStore.getState().elicitationSubmissions['reviewer-1:perm-1']).toBeUndefined();
    unmount();

    // Direction 2: answered via reviewer child; child clears while parent still lists prefixed `review.reviewer-1.perm-2`.
    const parentWithPerm2 = liveRow('parent-1', {
      title: 'Parent',
      reviewer_session_ids: ['reviewer-1'],
      notification_card: null,
      pending_elicitations: [
        { id: 'review.reviewer-1.perm-2', message: 'Allow diff?', fields: permFields },
      ],
    });
    const reviewerWithPerm2 = liveRow('reviewer-1', {
      title: 'Reviewer',
      subagent_parent_id: 'parent-1',
      notification_card: null,
      pending_elicitations: [
        { id: 'perm-2', message: 'Allow diff?', fields: permFields },
      ],
    });
    hydrate([parentWithPerm2, reviewerWithPerm2], []);
    const second = render(<ElicitationHost session={reviewerWithPerm2} />);
    fireEvent.click(await screen.findByRole('radio', { name: /Allow/ }));
    fireEvent.click(screen.getByRole('button', { name: /Confirm selection/ }));
    await waitFor(() =>
      expect(useUiStore.getState().elicitationSubmissions['reviewer-1:perm-2']?.status).toBe('answered'),
    );

    act(() => {
      useSessionStore.setState(state => ({ sessionsById: { ...state.sessionsById, 'reviewer-1': reviewerCleared } }));
      pruneElicitationSubmissionsForSessions(useSessionStore.getState().sessionsById);
    });
    second.rerender(<ElicitationHost session={reviewerCleared} />);
    expect(useUiStore.getState().elicitationSubmissions['reviewer-1:perm-2']?.status).toBe('answered');

    // Viewing parent before its detail updates must NOT re-offer `review.reviewer-1.perm-2`.
    second.rerender(<ElicitationHost session={parentWithPerm2} />);
    expect(screen.queryByTestId('elicitation-inline-card')).not.toBeInTheDocument();

    act(() => {
      useSessionStore.setState(state => ({ sessionsById: { ...state.sessionsById, 'parent-1': parentCleared } }));
      pruneElicitationSubmissionsForSessions(useSessionStore.getState().sessionsById);
    });
    second.rerender(<ElicitationHost session={parentCleared} />);
    expect(useUiStore.getState().elicitationSubmissions['reviewer-1:perm-2']).toBeUndefined();
    second.unmount();

    // Summary-row lag: parent clears while reviewer child is an unfetched summary listing `perm-3`.
    const reviewerSummaryWithPerm3 = {
      ...reviewerCleared,
      detail: false,
      queued_prompt_count: 0,
      pending_elicitation_count: 1,
      pending_elicitation_ids: ['perm-3'],
    } as unknown as SessionRow;
    hydrate([parentCleared, reviewerSummaryWithPerm3], []);
    useUiStore.getState().setElicitationSubmission('parent-1', 'review.reviewer-1.perm-3', { status: 'answered' });
    pruneElicitationSubmissionsForSessions(useSessionStore.getState().sessionsById);
    expect(useUiStore.getState().elicitationSubmissions['reviewer-1:perm-3']?.status).toBe('answered');

    act(() => {
      useSessionStore.setState(state => ({ sessionsById: { ...state.sessionsById, 'reviewer-1': reviewerCleared } }));
      pruneElicitationSubmissionsForSessions(useSessionStore.getState().sessionsById);
    });
    expect(useUiStore.getState().elicitationSubmissions['reviewer-1:perm-3']).toBeUndefined();
  });

  it('preserves an open mobile reviewer sheet and typed draft when holder detail arrives', async () => {
    useUiStore.setState({ priorityTab: 'decisions' });
    const fields = [{ id: 'reason', title: 'Reason', kind: 'text' as const, required: false }];
    const parent = liveRow('parent-1', {
      title: 'Parent',
      notification_card: {
        since_ms: NOW - 1_000,
        badge: 'needs_input',
        entries: [],
        dismissal: null,
        holder: 'reviewer-1',
        has_decision_form: true,
        form: {
          source: 'elicitation',
          request_id: 'review.reviewer-1.perm-draft',
          message: 'Allow reviewer command?',
          raised_at_ms: NOW - 1_000,
        },
      },
      pending_elicitations: [
        { id: 'review.reviewer-1.perm-draft', message: 'Allow reviewer command?', fields },
      ],
      last_message_at_ms: NOW - 1_000,
    });
    const reviewerSummary = {
      ...liveRow('reviewer-1', { title: 'Reviewer', subagent_parent_id: 'parent-1', notification_card: null }),
      detail: false,
      queued_prompt_count: 0,
      pending_elicitation_count: 1,
      pending_elicitation_ids: ['perm-draft'],
    } as unknown as SessionRow;
    const reviewerDetail = liveRow('reviewer-1', {
      title: 'Reviewer',
      subagent_parent_id: 'parent-1',
      notification_card: null,
      pending_elicitations: [{ id: 'perm-draft', message: 'Allow reviewer command?', fields }],
    });

    hydrate([parent, reviewerSummary], []);
    let resolveChildDetail: ((res: Response) => void) | undefined;
    mockFetch({
      '/api/v1/sessions/reviewer-1/row': () =>
        new Promise<Response>(resolve => {
          resolveChildDetail = resolve;
        }),
      '/api/v1/actions': () => new Response(null, { status: 202 }),
    });
    render(<NotificationsView />);

    // Open the mobile modal sheet while rendered via the reviewed parent and type a draft.
    const input = screen.getByLabelText(/Reason/) as HTMLInputElement;
    fireEvent.change(input, { target: { value: 'keep this draft' } });
    expect(input.value).toBe('keep this draft');

    // Reviewer child detail arrives and InlineElicitationCard switches from parent to child:
    // the open modal sheet and typed draft must stay mounted and intact.
    await act(async () => {
      resolveChildDetail?.(jsonResponse({ revision: 2, row: reviewerDetail }));
    });
    const stillInput = screen.getByLabelText(/Reason/) as HTMLInputElement;
    expect(stillInput).toBe(input);
    expect(stillInput.value).toBe('keep this draft');
  });
});


it('projects questions and work complete, suppresses phantom activity, and defers skipped entries', () => {
  const cardRow = liveRow('card', { attention: 'needs_input', notification_card: null });
  const question = liveRow('question', { attention: 'needs_input', notification_card: notification() });
  const workBase = liveRow('work');
  const work = { ...workBase, verdict: { ...workBase.verdict, work_complete: { episode_id: 'ep', completed_ordinal: 1, completed_at_ms: NOW, idle_since_ms: NOW } } };
  const elicitation = elicitationRow('elicitation');
  const rows = [cardRow, question, work, elicitation];
  const map = new Map(rows.map(row => [row.id, row]));
  const cards = [decision('d', 'card', NOW)];
  expect(projectActivity([cardRow], cards, []).map(entry => entry.id)).toEqual(['decision:d']);
  expect(projectActivity([cardRow], [], []).map(entry => entry.id)).toEqual([]);
  const entries = flattenDecisionGroups(decisionSessionGroups(cards, map, [elicitation]));
  expect(new Set(entries.map(entry => entry.kind))).toEqual(new Set(['decision', 'work_complete', 'elicitation']));
  const skipped = entries[0].key;
  const deferred = flattenDecisionGroups(decisionSessionGroups(cards, map, [elicitation], {}, [skipped]));
  expect(deferred.at(-1)?.key).toBe(skipped);
  expect(flattenDecisionGroups(decisionSessionGroups(cards, map, [elicitation], { work: 'ep' })).some(entry => entry.kind === 'work_complete')).toBe(false);
});

it('keeps only the explicit native request in Decisions when a stack also has inferred questions', async () => {
  const row = liveRow('q', { attention: 'needs_input', notification_card: notification({
    form: { source: 'native', request_id: 'native-id', message: 'Confirm native request?' },
    entries: [{ kind: 'needs_input', completed_ordinal: 1, message: 'none' }],
    holder: 'child',
  }) });
  hydrate([row], []);
  const dispatch = vi.fn().mockResolvedValue(undefined);
  useSessionStore.setState({ dispatchAction: dispatch });
  useUiStore.setState({ priorityTab: 'decisions', skippedDecisionKeys: [], replyDrafts: {} });
  render(<NotificationsView />);
  expect(screen.getByRole('tab', { name: 'Decisions (1)' })).toBeInTheDocument();
  expect(screen.getByText('Confirm native request?')).toBeInTheDocument();
  expect(screen.queryByRole('button', { name: 'Dismiss' })).not.toBeInTheDocument();
  fireEvent.change(screen.getByLabelText('Quick Reply'), { target: { value: 'hello' } });
  fireEvent.click(screen.getByRole('button', { name: 'Send' }));
  await waitFor(() => expect(dispatch).toHaveBeenCalledWith(expect.objectContaining({ action: 'prompt', session_id: 'child', text: 'hello' })));
  await waitFor(() => expect(screen.getByLabelText('Quick Reply')).toHaveValue(''));
  expect(dispatch).toHaveBeenCalledTimes(1);
  expect(dispatch.mock.calls[0][0].dismiss_priority_item).toBeUndefined();
  expect(dispatch).not.toHaveBeenCalledWith(expect.objectContaining({ action: 'dismiss-notification' }));
});

it('ignores current and future work completions in Decisions while keeping Activity and explicit decisions', async () => {
  const base = liveRow('done');
  const work = { can_ignore: true, episode_id: 'ep', completed_ordinal: 1, completed_at_ms: NOW, idle_since_ms: NOW };
  const row = { ...base, verdict: { ...base.verdict, work_complete: work } };
  hydrate([row], []);
  const dispatch = vi.fn().mockResolvedValue(undefined);
  useSessionStore.setState({ dispatchAction: dispatch });
  useUiStore.setState({ priorityTab: 'decisions', skippedDecisionKeys: [], replyDrafts: {} });
  render(<NotificationsView />);
  fireEvent.click(screen.getByRole('button', { name: 'Ignore' }));
  await waitFor(() => expect(dispatch).toHaveBeenCalledWith({
    action: 'set-session-notifications-ignored', session_id: 'done', ignored: true, work_complete_only: true,
  }));
  for (const episode_id of ['ep', 'next']) {
    const ignored = { ...row, work_complete_ignored: true, verdict: { ...row.verdict, work_complete: { ...work, episode_id } } };
    act(() => hydrate([ignored], []));
    expect(screen.queryByText('Agent has finished its work')).not.toBeInTheDocument();
    expect(attentionCount([ignored], undefined, [])).toBe(0);
    expect(attentionCount([ignored], undefined, [decision('d', 'done', NOW)])).toBe(1);
    expect(projectActivity([ignored], [], []).map(entry => entry.id)).toContain('work_complete:done:' + episode_id);
  }
  expect(attentionCount([{ ...row, notifications_ignored: true }], undefined, [])).toBe(0);
});

it.each(['header', 'card'])('opens the session and dismisses the displayed work episode from the %s', source => {
  const base = liveRow('done');
  const work = (episode_id: string) => ({ ...base, verdict: { ...base.verdict, work_complete: { episode_id, completed_ordinal: 1, completed_at_ms: NOW, idle_since_ms: NOW } } });
  hydrate([work('later')], []);
  const dispatch = vi.fn().mockResolvedValue(undefined);
  useSessionStore.setState({ dispatchAction: dispatch });
  useUiStore.setState({ priorityTab: 'decisions', layers: [], skippedDecisionKeys: [], replyDrafts: {} });
  render(<NotificationsView />);
  const article = screen.getByText('Agent has finished its work').closest('article')!;
  const surface = source === 'card' ? article : article.closest('section')!.querySelector('header')!;
  fireEvent.click(within(surface).getByRole('button', { name: /Open Session/ }));
  expect(dispatch).toHaveBeenLastCalledWith({ action: 'dismiss-notification', session_id: 'done', target: { work_complete: { episode_id: 'later' } } });
  expect(useUiStore.getState().route).toMatchObject({ name: 'conversation', sessionId: 'done' });
});

it('dismisses work complete manually and after a quick reply on a daemon without Ignore', async () => {
  const base = liveRow('done', { notification_card: notification({ badge: 'important' }) });
  const row = { ...base, verdict: { ...base.verdict, work_complete: { episode_id: 'ep', completed_ordinal: 1, completed_at_ms: NOW, idle_since_ms: NOW } } };
  hydrate([row], []);
  const dispatch = vi.fn().mockResolvedValue(undefined);
  useSessionStore.setState({ dispatchAction: dispatch });
  useUiStore.setState({ priorityTab: 'decisions', skippedDecisionKeys: [], replyDrafts: {} });
  render(<NotificationsView />);
  expect(screen.queryByRole('button', { name: 'Ignore' })).not.toBeInTheDocument();
  fireEvent.click(screen.getByRole('button', { name: 'Suspend' }));
  expect(useLifecycleModal.getState().modal).toEqual(expect.objectContaining({ kind: 'suspend', sessionId: 'done' }));
  fireEvent.click(screen.getByRole('button', { name: 'Skip' }));
  expect(useUiStore.getState().skippedDecisionKeys).toContain('work_complete:done:ep');
  fireEvent.click(screen.getByRole('button', { name: 'Dismiss' }));
  await waitFor(() => expect(dispatch).toHaveBeenCalledWith({ action: 'dismiss-notification', session_id: 'done', target: { work_complete: { episode_id: 'ep' } } }));
  expect(useSessionStore.getState().acceptedDismissals.done).toBeUndefined();
  expect(useSessionStore.getState().acceptedWorkCompleteDismissals.done).toBe('ep');

  act(() => {
    hydrate([row], []);
    useSessionStore.setState({ acceptedWorkCompleteDismissals: {} });
    useUiStore.setState({ skippedDecisionKeys: [], replyDrafts: {} });
    dispatch.mockClear();
  });
  fireEvent.change(screen.getByLabelText('Quick Reply'), { target: { value: 'follow up' } });
  fireEvent.click(screen.getByRole('button', { name: 'Send' }));
  await waitFor(() => expect(screen.getByLabelText('Quick Reply')).toHaveValue(''));
  expect(dispatch).toHaveBeenCalledTimes(1);
  expect(dispatch).toHaveBeenCalledWith({
    action: 'prompt', session_id: 'done', text: 'follow up', command_id: expect.any(String), dismiss_priority_item: 'turn:done:ep',
  });
  expect(dispatch).not.toHaveBeenCalledWith(expect.objectContaining({ action: 'dismiss-notification' }));
  expect(useSessionStore.getState().acceptedWorkCompleteDismissals.done).toBeUndefined();
  expect(screen.getByText('Agent has finished its work')).toBeInTheDocument();
});

it('orders skipped cards by skip time across sessions and within a group', () => {
  const rows = [liveRow('a'), liveRow('b')];
  const map = new Map(rows.map(row => [row.id, row]));
  const cards = [decision('a1', 'a', NOW + 3), decision('a2', 'a', NOW + 2), decision('b1', 'b', NOW + 1)];
  const order = (skipped: string[]) => flattenDecisionGroups(decisionSessionGroups(cards, map, [], {}, skipped)).map(entry => entry.key);
  expect(order(['decision:a1', 'decision:b1'])).toEqual(['decision:a2', 'decision:a1', 'decision:b1']);
  expect(order(['decision:b1', 'decision:a1', 'decision:a2'])).toEqual(['decision:b1', 'decision:a1', 'decision:a2']);
  expect(order(['decision:a1', 'decision:a2', 'decision:b1'])).toEqual(['decision:a1', 'decision:a2', 'decision:b1']);
});

it('does not offer Skip on Activity work-complete cards', () => {
  const base = liveRow('done');
  const row = { ...base, verdict: { ...base.verdict, work_complete: { episode_id: 'ep', completed_ordinal: 1, completed_at_ms: NOW, idle_since_ms: NOW } } };
  hydrate([row], []);
  useUiStore.setState({ priorityTab: 'activity', skippedDecisionKeys: [] });
  render(<NotificationsView />);
  expect(screen.getByText('Agent has finished its work')).toBeInTheDocument();
  expect(screen.queryByRole('button', { name: 'Skip' })).not.toBeInTheDocument();
});

it('prunes accepted work-complete episodes on snapshot and delta and ignores old in-flight dismissals', async () => {
  const base = liveRow('done');
  const row = { ...base, verdict: { ...base.verdict, work_complete: { episode_id: 'ep', completed_ordinal: 1, completed_at_ms: NOW, idle_since_ms: NOW } } };
  const snapshot = (incarnation: string, sequence: number, session: typeof row) => ({ ...metadata(), sessions: [session], interned: {}, cursor: { incarnation, sequence } });
  useSessionStore.getState().handleSignedOut();
  useSessionStore.getState().applySnapshot(snapshot('a', 1, row));
  let resolve!: () => void;
  useSessionStore.setState({ dispatchAction: vi.fn(() => new Promise<void>(r => { resolve = r; })) as unknown as typeof originalDispatch });
  const pending = useSessionStore.getState().dismissWorkComplete(row);
  useSessionStore.getState().applySnapshot(snapshot('b', 1, row));
  resolve();
  await pending;
  expect(useSessionStore.getState().acceptedWorkCompleteDismissals).toEqual({});
  useSessionStore.setState({ acceptedWorkCompleteDismissals: { done: 'ep' } });
  const changed = { ...row, verdict: { ...row.verdict, work_complete: { ...row.verdict.work_complete, episode_id: 'new' } } };
  useSessionStore.getState().applySnapshot(snapshot('b', 2, changed));
  expect(useSessionStore.getState().acceptedWorkCompleteDismissals).toEqual({});
  useSessionStore.setState({ acceptedWorkCompleteDismissals: { done: 'new' } });
  const cleared = { ...changed, verdict: { ...changed.verdict, work_complete: null } };
  useSessionStore.getState().applyFrame({ kind: 'delta', from: { incarnation: 'b', sequence: 2 }, cursor: { incarnation: 'b', sequence: 3 }, metadata: { revision: 3, server_time_ms: NOW, generated_at: '2026-04-17T12:00:02Z' }, sessions: [['done', cleared]], detail_changed: [], interned: {} });
  expect(useSessionStore.getState().acceptedWorkCompleteDismissals).toEqual({});
  expect(useSessionStore.getState().attentionCount).toBe(0);
});

it('counts only visible, unaccepted work-complete notices', () => {
  const base = liveRow('done');
  const row = { ...base, verdict: { ...base.verdict, work_complete: { episode_id: 'ep', completed_ordinal: 1, completed_at_ms: NOW, idle_since_ms: NOW } } };
  expect(attentionCount([row], [], [], {})).toBe(1);
  expect(attentionCount([row], [], [], { done: 'ep' })).toBe(0);
  expect(attentionCount([{ ...row, attention: 'needs_input' }], [], [], {})).toBe(0);
  expect(attentionCount([{ ...row, notifications_ignored: true }], [], [], {})).toBe(0);
  expect(attentionCount([row], [], [decision('d', 'done', NOW)], {})).toBe(1);
});

it('guards an in-flight work-complete dismissal against repeated clicks', async () => {
  const base = liveRow('done');
  const row = { ...base, verdict: { ...base.verdict, work_complete: { episode_id: 'ep', completed_ordinal: 1, completed_at_ms: NOW, idle_since_ms: NOW } } };
  hydrate([row], []);
  let resolve!: () => void;
  const dispatch = vi.fn(() => new Promise<void>(r => { resolve = r; }));
  useSessionStore.setState({ dispatchAction: dispatch as unknown as typeof originalDispatch });
  useUiStore.setState({ priorityTab: 'decisions', skippedDecisionKeys: [], replyDrafts: {} });
  render(<NotificationsView />);
  const button = screen.getByRole('button', { name: 'Dismiss' });
  fireEvent.click(button);
  fireEvent.click(button);
  expect(dispatch).toHaveBeenCalledTimes(1);
  expect(button).toBeDisabled();
  await act(async () => resolve());
});

it('cycles to the next card even after every card has been skipped', () => {
  hydrate([liveRow('one'), liveRow('two')], [decision('one', 'one', NOW + 1), decision('two', 'two', NOW)]);
  useUiStore.setState({ priorityTab: 'decisions', skippedDecisionKeys: [], activeDecisionId: null });
  render(<NotificationsView />);
  const skipCard = (headline: string) => fireEvent.click(within(screen.getByText(headline).closest('article')!).getByRole('button', { name: 'Skip' }));
  skipCard('Decide one');
  expect(useUiStore.getState().activeDecisionId).toBe('two');
  skipCard('Decide two');
  expect(useUiStore.getState().activeDecisionId).toBe('one');
  skipCard('Decide one');
  expect(useUiStore.getState().activeDecisionId).toBe('two');
  expect(useUiStore.getState().skippedDecisionKeys).toEqual(['decision:two', 'decision:one']);
});


it('keeps a mixed completion stack in Activity without creating a decision', () => {
  const row = liveRow('q', { attention: 'needs_input', notification_card: notification({ dismissal: null, entries: [
    { kind: 'needs_input', completed_ordinal: 1, message: { found: 'question' } },
    { kind: 'important', completed_ordinal: 2, message: { found: 'update' } },
  ] }) });
  expect(projectActivity([row], [], []).map(entry => entry.kind === 'notification' && entry.completion?.kind)).toEqual(['needs_input', 'important']);
  expect(decisionSessionGroups([], new Map([[row.id, row]]))).toEqual([]);
});

it('keeps an open elicitation mounted and preserves focus and secret input when another decision arrives or is skipped', () => {
  const secretFields = [{ id: 'token', title: 'API Token', kind: 'text' as const, required: true, secret: true }];
  const row = liveRow('s1', {
    title: 'Session One',
    attention: 'needs_input',
    notification_card: {
      since_ms: NOW - 5_000,
      badge: 'needs_input',
      entries: [],
      dismissal: null,
      holder: null,
      has_decision_form: true,
      form: { source: 'elicitation', request_id: 'req-secret', message: 'Provide token', raised_at_ms: NOW - 5_000 },
    },
    pending_elicitations: [{ id: 'req-secret', message: 'Provide token', fields: secretFields }],
    last_message_at_ms: NOW - 5_000,
  });
  hydrate([row], []);
  useUiStore.setState({ priorityTab: 'decisions', skippedDecisionKeys: [], replyDrafts: {} });
  const { container } = render(<NotificationsView />);

  const sectionBefore = container.querySelector('section[data-decision-session-group="s1"]');
  const inputBefore = screen.getByLabelText(/API Token/) as HTMLInputElement;
  inputBefore.focus();
  fireEvent.change(inputBefore, { target: { value: 'top-secret-42' } });
  expect(document.activeElement).toBe(inputBefore);
  expect(inputBefore.value).toBe('top-secret-42');

  // A newer Decision Card arrives ahead of the elicitation in the same session group.
  const newerCard = decision('d-new', 's1', NOW);
  act(() => {
    useSessionStore.setState({ decisionCards: [newerCard] });
  });
  const sectionAfterArrival = container.querySelector('section[data-decision-session-group="s1"]');
  const inputAfterArrival = screen.getByLabelText(/API Token/) as HTMLInputElement;
  expect(sectionAfterArrival).toBe(sectionBefore);
  expect(inputAfterArrival).toBe(inputBefore);
  expect(inputAfterArrival.value).toBe('top-secret-42');
  expect(document.activeElement).toBe(inputBefore);

  // Skipping the newer card moves it to a deferred section without remounting the ready group.
  const cardArticle = screen.getByText('Decide d-new').closest('article')!;
  fireEvent.click(within(cardArticle).getByRole('button', { name: 'Skip' }));
  const inputAfterSkip = screen.getByLabelText(/API Token/) as HTMLInputElement;
  expect(inputAfterSkip).toBe(inputBefore);
  expect(inputAfterSkip.value).toBe('top-secret-42');
});

it('shows Live instead of Idle in Decisions headers when idle is unconfirmed', () => {
  const base = liveRow('unconfirmed', { attention: 'needs_input', is_idle: false });
  const row = { ...base, verdict: { ...base.verdict, working: false, idle: false, subtree_idle: false } };
  hydrate([row], [decision('d-unconfirmed', 'unconfirmed', NOW)]);
  useUiStore.setState({ priorityTab: 'decisions', skippedDecisionKeys: [] });
  const { container } = render(<NotificationsView />);
  const section = container.querySelector<HTMLElement>('section[data-decision-session-group="unconfirmed"]')!;
  expect(within(section).queryByText('Idle')).not.toBeInTheDocument();
  expect(within(section).getAllByText('Live')).toHaveLength(2);
});

it('orders open decisions ahead of newer work-complete follow-ups in Decisions', () => {
  const decisionRow = liveRow('dec-row', { attention: 'needs_input', notification_card: null });
  const workBase = liveRow('work-row');
  const workRow = {
    ...workBase,
    verdict: { ...workBase.verdict, work_complete: { episode_id: 'ep-new', completed_ordinal: 2, completed_at_ms: NOW, idle_since_ms: NOW } },
  };
  const map = new Map([decisionRow, workRow].map(row => [row.id, row]));
  const cards = [decision('d-older', 'dec-row', NOW - 60_000)];
  const ordered = flattenDecisionGroups(decisionSessionGroups(cards, map, []));
  expect(ordered.map(entry => entry.kind)).toEqual(['decision', 'work_complete']);
});

it('preserves work-complete quick-reply drafts across episode turnover and edits while sending', async () => {
  const base = liveRow('done');
  const ep1 = {
    ...base,
    verdict: { ...base.verdict, work_complete: { episode_id: 'ep-1', completed_ordinal: 1, completed_at_ms: NOW - 2_000, idle_since_ms: NOW - 2_000 } },
  };
  const working = {
    ...base,
    verdict: { ...base.verdict, working: true, idle: false, subtree_idle: false, work_complete: null },
  };
  const ep2 = {
    ...base,
    verdict: { ...base.verdict, work_complete: { episode_id: 'ep-2', completed_ordinal: 2, completed_at_ms: NOW, idle_since_ms: NOW } },
  };
  hydrate([ep1], []);
  useUiStore.setState({ priorityTab: 'decisions', skippedDecisionKeys: [], replyDrafts: {} });
  render(<NotificationsView />);

  fireEvent.change(screen.getByLabelText('Quick Reply'), { target: { value: 'still typing this' } });
  // Agent briefly resumes work (card vanishes) and finishes again with a new episode ID.
  act(() => {
    hydrate([working], []);
  });
  expect(screen.queryByLabelText('Quick Reply')).not.toBeInTheDocument();
  act(() => {
    hydrate([ep2], []);
  });
  expect(screen.getByLabelText('Quick Reply')).toHaveValue('still typing this');

  // Editing while a send is in flight also survives episode turnover.
  let resolveSend!: () => void;
  const dispatch = vi.fn(() => new Promise<void>(resolve => { resolveSend = resolve; })) as unknown as ReturnType<typeof useSessionStore.getState>['dispatchAction'];
  act(() => {
    useSessionStore.setState({ dispatchAction: dispatch });
  });
  fireEvent.click(screen.getByRole('button', { name: 'Send' }));
  await waitFor(() => expect(dispatch).toHaveBeenCalledTimes(1));
  fireEvent.change(screen.getByLabelText('Quick Reply'), { target: { value: 'second follow-up' } });
  const ep3 = {
    ...base,
    verdict: { ...base.verdict, work_complete: { episode_id: 'ep-3', completed_ordinal: 3, completed_at_ms: NOW + 1_000, idle_since_ms: NOW + 1_000 } },
  };
  act(() => {
    hydrate([ep3], []);
  });
  resolveSend();
  await waitFor(() => expect(screen.getByRole('button', { name: 'Send' })).toBeEnabled());
  expect(screen.getByLabelText('Quick Reply')).toHaveValue('second follow-up');
  expect(dispatch).toHaveBeenCalledTimes(1);
  expect(dispatch).toHaveBeenCalledWith(expect.objectContaining({
    action: 'prompt', session_id: 'done', dismiss_priority_item: 'turn:done:ep-2',
  }));
  expect(dispatch).not.toHaveBeenCalledWith(expect.objectContaining({ dismiss_priority_item: 'turn:done:ep-3' }));
  expect(useSessionStore.getState().acceptedWorkCompleteDismissals.done).toBeUndefined();
});

function renderQuickReplyCard(
  kind: 'answer' | 'work_complete',
  dispatch: ReturnType<typeof vi.fn>,
  options: { answerMessage?: EntryMessage; completedOrdinal?: number; workReplyId?: string; priorityTab?: 'decisions' | 'activity' } = {},
) {
  const base = liveRow('s1');
  const selectedOrdinal = options.completedOrdinal ?? 1;
  const row = kind === 'work_complete'
    ? { ...base, verdict: { ...base.verdict, work_complete: {
      episode_id: 'ep', ...(options.workReplyId ? { reply_id: options.workReplyId } : {}),
      completed_ordinal: 1, completed_at_ms: NOW, idle_since_ms: NOW,
    } } }
    : base;
  hydrate([row], []);
  if (kind === 'answer') {
    vi.stubGlobal('IntersectionObserver', class { observe() {} disconnect() {} });
    const entries = [1, 2].map(seq => ({ kind: 'completion' as const, seq, session_id: 's1', created_at_ms: seq,
      completion: { kind: 'important' as const, completed_ordinal: seq === 1 ? selectedOrdinal : seq,
        message: seq === 1 ? options.answerMessage ?? { found: 'agent:1' } : { found: 'agent:' + seq },
        relevance: { answer: true, importance: 4 } } }));
    useSessionStore.setState(state => ({ meta: { ...state.meta!, activity_feed: {
      incarnation: 'feed', revision: 1, high_water_seq: 2, read_through_seq: 0, entries, answers: entries,
    } } }));
  }
  useSessionStore.setState({ dispatchAction: dispatch });
  useUiStore.setState({ priorityTab: options.priorityTab ?? 'decisions', skippedDecisionKeys: [], replyDrafts: {} });
  const { container } = render(<NotificationsView />);
  const id = kind === 'answer' ? `completion:s1:${selectedOrdinal}` : 'work_complete:s1:ep';
  const selector = options.priorityTab === 'activity' ? `[data-priority-entry="${id}"]` : `[data-decision-id="${id}"]`;
  const card = container.querySelector<HTMLElement>(selector)!;
  return { card, container };
}

it('quick-replies to only the selected Answer with its reply ID and clears its draft', async () => {
  const dispatch = vi.fn().mockResolvedValue(undefined);
  const { card, container } = renderQuickReplyCard('answer', dispatch);
  fireEvent.change(within(card).getByLabelText('Quick Reply'), { target: { value: 'thanks' } });
  fireEvent.click(within(card).getByRole('button', { name: 'Send' }));
  await waitFor(() => expect(within(card).getByLabelText('Quick Reply')).toHaveValue(''));
  expect(dispatch).toHaveBeenCalledTimes(1);
  expect(dispatch).toHaveBeenCalledWith({
    action: 'prompt', session_id: 's1', text: 'thanks', command_id: expect.any(String), dismiss_priority_item: 'reply:s1:agent:1',
  });
  expect(container.querySelector('[data-decision-id="completion:s1:2"]')).not.toBeNull();
  expect(dispatch).not.toHaveBeenCalledWith(expect.objectContaining({ action: 'dismiss-notification' }));
});

it('quick-replies to an unresolved Answer with its completed ordinal', async () => {
  const dispatch = vi.fn().mockResolvedValue(undefined);
  const { card } = renderQuickReplyCard('answer', dispatch, { answerMessage: 'none', completedOrdinal: 4 });
  fireEvent.change(within(card).getByLabelText('Quick Reply'), { target: { value: 'thanks' } });
  fireEvent.click(within(card).getByRole('button', { name: 'Send' }));
  await waitFor(() => expect(within(card).getByLabelText('Quick Reply')).toHaveValue(''));
  expect(dispatch).toHaveBeenCalledTimes(1);
  expect(dispatch).toHaveBeenCalledWith(expect.objectContaining({
    action: 'prompt', session_id: 's1', text: 'thanks', dismiss_priority_item: 'answer:s1:4',
  }));
});

it('quick-replies to Work Complete with its episode and leaves dismissal to the daemon', async () => {
  const dispatch = vi.fn().mockResolvedValue(undefined);
  const { card } = renderQuickReplyCard('work_complete', dispatch);
  fireEvent.change(within(card).getByLabelText('Quick Reply'), { target: { value: 'keep going' } });
  fireEvent.click(within(card).getByRole('button', { name: 'Send' }));
  await waitFor(() => expect(within(card).getByLabelText('Quick Reply')).toHaveValue(''));
  expect(dispatch).toHaveBeenCalledTimes(1);
  expect(dispatch).toHaveBeenCalledWith({
    action: 'prompt', session_id: 's1', text: 'keep going', command_id: expect.any(String), dismiss_priority_item: 'turn:s1:ep',
  });
  expect(useSessionStore.getState().acceptedWorkCompleteDismissals.s1).toBeUndefined();
  expect(useUiStore.getState().replyDrafts['work_complete:s1']?.draft).toBe('');
  expect(screen.getByText('Agent has finished its work')).toBeInTheDocument();
});

it('prefers a Work Complete reply ID over its episode', async () => {
  const dispatch = vi.fn().mockResolvedValue(undefined);
  const { card } = renderQuickReplyCard('work_complete', dispatch, { workReplyId: 'agent:9' });
  fireEvent.change(within(card).getByLabelText('Quick Reply'), { target: { value: 'keep going' } });
  fireEvent.click(within(card).getByRole('button', { name: 'Send' }));
  await waitFor(() => expect(within(card).getByLabelText('Quick Reply')).toHaveValue(''));
  expect(dispatch).toHaveBeenCalledTimes(1);
  expect(dispatch).toHaveBeenCalledWith(expect.objectContaining({
    action: 'prompt', session_id: 's1', text: 'keep going', dismiss_priority_item: 'reply:s1:agent:9',
  }));
});

it('includes the Work Complete dismissal when quick-replying from Activity', async () => {
  const dispatch = vi.fn().mockResolvedValue(undefined);
  const { card } = renderQuickReplyCard('work_complete', dispatch, { priorityTab: 'activity' });
  fireEvent.change(within(card).getByLabelText('Quick Reply'), { target: { value: 'keep going' } });
  fireEvent.click(within(card).getByRole('button', { name: 'Send' }));
  await waitFor(() => expect(within(card).getByLabelText('Quick Reply')).toHaveValue(''));
  expect(dispatch).toHaveBeenCalledTimes(1);
  expect(dispatch).toHaveBeenCalledWith(expect.objectContaining({
    action: 'prompt', session_id: 's1', text: 'keep going', dismiss_priority_item: 'turn:s1:ep',
  }));
});

it.each(['answer', 'work_complete'] as const)('keeps the %s quick-reply draft and error when prompting fails', async kind => {
  const dispatch = vi.fn().mockRejectedValue(new Error('send failed'));
  const { card } = renderQuickReplyCard(kind, dispatch);
  fireEvent.change(within(card).getByLabelText('Quick Reply'), { target: { value: 'unsent reply' } });
  fireEvent.click(within(card).getByRole('button', { name: 'Send' }));
  await waitFor(() => expect(within(card).getByRole('alert')).toHaveTextContent('send failed'));
  expect(within(card).getByLabelText('Quick Reply')).toHaveValue('unsent reply');
  expect(dispatch).toHaveBeenCalledTimes(1);
  expect(dispatch).not.toHaveBeenCalledWith(expect.objectContaining({ action: 'dismiss-notification' }));
});

it('toasts newly arriving daemon public notices in Priority once without replaying backlog or restarts', () => {
  hydrate([liveRow('s1')], []);
  useSessionStore.setState(state => ({
    snapshotIncarnation: 'inc-1',
    meta: { ...state.meta!, notices: [{ id: 1, session_id: 's1', text: 'Pre-existing notice' }] },
  }));
  render(<><NotificationsView /><ToastContainer /></>);
  expect(screen.queryByText('Pre-existing notice')).not.toBeInTheDocument();

  const failureText = 'Your quick reply was sent, but the card could not be dismissed. If it is still in Decisions, use Dismiss.';
  act(() => {
    useSessionStore.setState(state => ({
      meta: {
        ...state.meta!,
        notices: [
          { id: 1, session_id: 's1', text: 'Pre-existing notice' },
          { id: 2, session_id: 's1', text: failureText },
        ],
      },
    }));
  });
  expect(screen.getAllByText(failureText)).toHaveLength(1);

  // Replaying the same notice list in another frame must not duplicate the toast.
  act(() => {
    useSessionStore.setState(state => ({
      meta: {
        ...state.meta!,
        notices: [
          { id: 1, session_id: 's1', text: 'Pre-existing notice' },
          { id: 2, session_id: 's1', text: failureText },
        ],
      },
    }));
  });
  expect(screen.getAllByText(failureText)).toHaveLength(1);

  // A new daemon incarnation resets the baseline without toasting its backlog,
  // while still toasting notices that arrive afterward in that incarnation.
  act(() => {
    useSessionStore.setState(state => ({
      snapshotIncarnation: 'inc-2',
      meta: { ...state.meta!, notices: [{ id: 1, session_id: 's1', text: 'Restart backlog' }] },
    }));
  });
  expect(screen.queryByText('Restart backlog')).not.toBeInTheDocument();

  act(() => {
    useSessionStore.setState(state => ({
      meta: {
        ...state.meta!,
        notices: [
          { id: 1, session_id: 's1', text: 'Restart backlog' },
          { id: 2, session_id: 's1', text: 'Fresh after restart' },
        ],
      },
    }));
  });
  expect(screen.getAllByText('Fresh after restart')).toHaveLength(1);
});

it('shows each answer in Decisions with its own retained message and keeps other updates in Activity', async () => {
  hydrate([liveRow('s1')], []);
  const callbacks: IntersectionObserverCallback[] = [];
  vi.stubGlobal('IntersectionObserver', class {
    constructor(callback: IntersectionObserverCallback) { callbacks.push(callback); }
    observe() {}
    disconnect() {}
  });
  let answerText = 'The queue is empty.';
  const fetchMock = mockFetch({ '/api/v1/sessions/s1/notification-message': () => jsonResponse({ text: answerText }) });
  const dispatch = vi.fn().mockResolvedValue(undefined);
  const entries = [1, 2, 3].map(seq => ({ kind: 'completion' as const, seq, session_id: 's1', created_at_ms: seq,
    completion: { kind: 'important' as const, completed_ordinal: seq, message: { found: 'agent:' + seq },
      relevance: { answer: seq !== 2, importance: seq === 2 ? 4 : 1 } } }));
  const feed = { incarnation: 'feed', revision: 1, high_water_seq: 3, read_through_seq: 0,
    entries, answers: entries.filter(e => e.completion.relevance.answer) };
  useSessionStore.setState(state => ({ dispatchAction: dispatch, meta: { ...state.meta!, activity_feed: feed } }));
  useUiStore.getState().setPriorityTab('decisions');
  const { container } = render(<NotificationsView />);
  expect(fetchMock.calls).toHaveLength(0);
  const show = (i: number) => act(() => callbacks[i]([{ isIntersecting: true } as IntersectionObserverEntry], {} as IntersectionObserver));
  show(0);
  expect(await screen.findByText('The queue is empty.')).toBeInTheDocument();
  expect(fetchMock.calls).toHaveLength(1);
  show(1);
  await waitFor(() => expect(screen.getAllByText('The queue is empty.')).toHaveLength(2));
  answerText = 'The queue is empty. All jobs passed.';
  const resumed = { ...entries[2], completion: { ...entries[2].completion, message_revision: 19 } };
  act(() => useSessionStore.setState(state => ({ meta: { ...state.meta!, activity_feed: { ...feed, revision: 2, answers: [entries[0], resumed] } } })));
  show(2);
  expect(await screen.findByText(answerText)).toBeInTheDocument();
  expect(fetchMock.calls).toHaveLength(3);
  expect(screen.getByRole('tab', { name: 'Decisions (2)' })).toBeInTheDocument();
  expect(Array.from(container.querySelectorAll('[data-decision-id]'), node => node.getAttribute('data-decision-id')))
    .toEqual(['completion:s1:3', 'completion:s1:1']);
  fireEvent.click(screen.getAllByRole('button', { name: 'Dismiss' })[0]);
  await waitFor(() => expect(dispatch).toHaveBeenCalledWith({ action: 'dismiss-notification', session_id: 's1', target: { answer: { completed_ordinal: 3 } } }));
  act(() => useSessionStore.setState(state => ({ meta: { ...state.meta!, activity_feed: { ...feed, revision: 3, answers: [entries[0]] } } })));
  expect(screen.getByRole('tab', { name: 'Decisions (1)' })).toBeInTheDocument();
  fireEvent.click(screen.getByRole('button', { name: 'Ignore' }));
  await waitFor(() => expect(dispatch).toHaveBeenLastCalledWith({
    action: 'set-session-notifications-ignored', session_id: 's1', ignored: true, work_complete_only: true,
  }));
  const setIgnored = (ignored: boolean) => act(() => useSessionStore.setState(state => ({
    sessionsById: { s1: { ...state.sessionsById.s1, work_complete_ignored: ignored } },
  })));
  setIgnored(true);
  expect(container.querySelectorAll('[data-decision-id]')).toHaveLength(0);
  expect(useSessionStore.getState().attentionCount).toBe(0);
  setIgnored(false);
  expect(screen.getByRole('tab', { name: 'Decisions (1)' })).toBeInTheDocument();
  expect(useSessionStore.getState().attentionCount).toBe(1);
  setIgnored(true);
  fireEvent.click(screen.getByRole('tab', { name: /Activity/ }));
  expect(container.querySelectorAll('[data-priority-entry]')).toHaveLength(3);
  expect(screen.queryByRole('button', { name: 'Ignore' })).not.toBeInTheDocument();
});
