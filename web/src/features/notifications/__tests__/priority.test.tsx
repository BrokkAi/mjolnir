import { act, cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { DecisionCard, NotificationCard, SessionRow } from '../../../api/types';
import { RouteOutlet } from '../../../components/shell/RouteOutlet';
import { AppShell } from '../../../components/shell/AppShell';
import { NAV_ITEMS } from '../../../components/shell/NavContent';
import { routeTitle } from '../../../components/shell/routeMeta';
import { attentionCount } from '../../../stores/selectors';
import { inboxItems, priorityEntries } from '../notificationsLogic';
import { useSessionStore } from '../../../stores/useSessionStore';
import { useUiStore, type Route } from '../../../stores/useUiStore';
import { liveRow, metadata, mockFetch } from '../../../test-utils';
import NotificationsView from '../NotificationsView';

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

beforeEach(() => {
  useUiStore.setState({ route: { name: 'priority' }, layers: [], priorityFilter: 'all', priorityScrollTop: 0, priorityAnchor: null, decisionDrafts: {} });
});
afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

describe('Priority feed', () => {
  it('interleaves cards and notifications newest first, decisions before notifications on a tie', () => {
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
    expect(order()).toEqual([expect.stringContaining('Newest failure'), 'Decide a', 'Decide b', expect.stringContaining('Tied failure'), 'Decide c', expect.stringContaining('Old failure')]);
    expect(screen.getByRole('heading', { level: 1 })).toHaveTextContent('Priority');
  });

  it('times a fallback notification by last activity, not last message, to match the Go TUI', () => {
    hydrate(
      [liveRow('s1', { title: 'Ran tools then failed', attention: 'failed', last_message_at_ms: NOW - 9_000, last_activity_at_ms: NOW - 1_000 }), liveRow('s2', { title: 'Quiet' })],
      [decision('d1', 's2', NOW - 5_000)],
    );
    render(<NotificationsView />);
    expect(order()).toEqual([expect.stringContaining('Ran tools then failed'), 'Decide d1']);
  });

  it('orders equal-timestamp notifications by id, not by badge, to match the Go TUI', () => {
    const rows = [
      liveRow('b', { title: 'B', attention: 'needs_input', notification_card: notification({ since_ms: NOW }) }),
      liveRow('a', { title: 'A', attention: 'failed', last_message_at_ms: NOW }),
    ];
    // `inboxItems` ranks needs-input first; the Priority feed breaks the tie by id.
    expect(inboxItems(rows).map(item => item.row.id)).toEqual(['b', 'a']);
    expect(priorityEntries(inboxItems(rows), []).map(entry => entry.id)).toEqual(['a', 'b']);
  });

  it('filters to decisions, persists the choice in the store, and offers a way back when none are open', () => {
    hydrate([liveRow('s1', { title: 'Failure', attention: 'failed', last_message_at_ms: NOW })], []);
    render(<NotificationsView />);
    fireEvent.click(screen.getByRole('button', { name: 'Decisions only (0)' }));
    expect(useUiStore.getState().priorityFilter).toBe('decisions');
    expect(screen.getByText('No decisions waiting')).toBeInTheDocument();
    expect(screen.queryByText('Failure')).not.toBeInTheDocument();
    fireEvent.click(screen.getByRole('button', { name: 'Show all (1)' }));
    expect(useUiStore.getState().priorityFilter).toBe('all');
    expect(screen.getByText('Failure')).toBeInTheDocument();

    cleanup();
    act(() => useUiStore.getState().setPriorityFilter('decisions'));
    hydrate([liveRow('s1', { title: 'Failure', attention: 'failed', last_message_at_ms: NOW })], [decision('d', 's1', NOW)]);
    render(<NotificationsView />);
    expect(screen.getByRole('button', { name: 'Decisions only (1)' })).toHaveAttribute('aria-pressed', 'true');
    expect(screen.getByRole('button', { name: 'All (2)' })).toBeInTheDocument();
    expect(order()).toEqual(['Decide d']);
  });

  it('keeps a session’s prose question beside its open Decision Card and hides it under Decisions only', () => {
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
    expect(screen.getByRole('button', { name: 'All (4)' })).toBeInTheDocument();
    expect(screen.getAllByTestId(/^notification-/).map(el => el.getAttribute('data-testid'))).toEqual(['notification-s1', 'notification-s2']);
    expect(screen.getByText('Decide plain')).toBeInTheDocument();
    expect(screen.getByText('Decide ck')).toBeInTheDocument();

    fireEvent.click(screen.getByRole('button', { name: 'Decisions only (2)' }));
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
    const cards = [decision('plain', 's1', NOW - 1_000), decision('ck', 's1', NOW - 2_000, { kind: 'review_checkin' })];
    expect(attentionCount([muted], undefined, [cards[0]])).toBe(0);
    expect(attentionCount([muted], undefined, cards)).toBe(1);
    hydrate([muted], cards);
    render(<NotificationsView />);
    expect(screen.getByRole('button', { name: 'All (1)' })).toBeInTheDocument();
    expect(screen.getByText('Decide ck')).toBeInTheDocument();
    expect(screen.queryByText('Decide plain')).not.toBeInTheDocument();
    expect(screen.queryAllByTestId(/^notification-/)).toHaveLength(0);
    fireEvent.click(screen.getByRole('button', { name: 'Decisions only (1)' }));
    expect(screen.getByText('Decide ck')).toBeInTheDocument();
  });

  it('shows a review check-in badge, round and root, and no Dismiss', () => {
    hydrate([liveRow('s1', { title: 'Reviewed' })], [
      decision('ck', 's1', NOW, { kind: 'review_checkin', review_round: 3, review_root: '/work/trees/feature-x' }),
      decision('plain', 's1', NOW - 1),
    ]);
    render(<NotificationsView />);
    const [checkin, plain] = screen.getAllByRole('article');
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
    expect(NAV_ITEMS[0]).toMatchObject({ name: 'priority', label: 'Priority' });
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

  it('returns to the entry the person opened, not the old pixel offset, when entries arrive above it', async () => {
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
    try {
      const failure = (id: string, age: number) => liveRow(id, { title: `Fail ${id}`, attention: 'failed', last_message_at_ms: NOW - age });
      hydrate([failure('s1', 3_000), failure('s2', 2_000), failure('s3', 1_000)], []);
      mockFetch({});
      const { container } = render(<AppShell><RouteOutlet /></AppShell>);
      await screen.findByRole('group', { name: 'Priority filter' });
      const main = container.querySelector('main') as HTMLElement;

      // Order is s3, s2, s1. Scroll 150px, then open s1 (index 2, 50px below the top).
      main.scrollTop = 150;
      fireEvent.scroll(main);
      fireEvent.click(screen.getByRole('button', { name: 'Fail s1' }));
      expect(useUiStore.getState().priorityAnchor).toEqual({ key: 'notification:s1', offset: 50 });
      await waitFor(() => expect(screen.queryByRole('group', { name: 'Priority filter' })).not.toBeInTheDocument());

      // A newer entry arrives while the person is away: s1 is now index 3.
      act(() => useSessionStore.setState(state => ({ sessionsById: { ...state.sessionsById, s4: failure('s4', 0) } })));
      act(() => useUiStore.getState().navigate({ name: 'priority' }));
      await screen.findByRole('group', { name: 'Priority filter' });
      // Raw pixels (150) would leave s1 at 150px; the anchor puts it back at 50px.
      expect(main.scrollTop).toBe(250);
    } finally {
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
      const index = Array.from(document.querySelectorAll('[data-priority-entry]')).indexOf(this);
      if (index < 0) return make(0, 0);
      return make(index * 120 - (document.querySelector('main')?.scrollTop ?? 0), 120);
    };
    try {
      const failure = (id: string, age: number) => liveRow(id, { title: `Fail ${id}`, attention: 'failed', last_message_at_ms: NOW - age });
      hydrate([failure('s1', 3_000), failure('s2', 2_000), failure('s3', 1_000)], []);
      mockFetch({});
      // Left while scrolled 500px into an expanded s1; it is collapsed now.
      useUiStore.setState({ priorityScrollTop: 900, priorityAnchor: { key: 'notification:s1', offset: -500 } });
      const { container } = render(<AppShell><RouteOutlet /></AppShell>);
      await screen.findByRole('group', { name: 'Priority filter' });
      const main = container.querySelector('main') as HTMLElement;
      // s1 is the third entry (index 2, 240px down). Its top lands at 0, not 500px past.
      expect(main.scrollTop).toBe(240);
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
    await screen.findByRole('group', { name: 'Priority filter' });
    const main = container.querySelector('main') as HTMLElement;
    let top = 0;
    Object.defineProperty(main, 'scrollTop', { configurable: true, get: () => top, set: value => { top = value; } });

    top = 240;
    fireEvent.scroll(main);
    expect(useUiStore.getState().priorityScrollTop).toBe(240);

    act(() => useUiStore.getState().navigate({ name: 'conversation', sessionId: 's1', from: 'priority' }));
    await screen.findByTestId('conversation-view').catch(() => undefined);
    top = 0; // The conversation scrollport starts at the top.
    fireEvent.scroll(main);
    expect(useUiStore.getState().priorityScrollTop).toBe(240);

    act(() => useUiStore.getState().navigate({ name: 'priority' }));
    await screen.findByRole('group', { name: 'Priority filter' });
    expect(top).toBe(240);
  });
});
