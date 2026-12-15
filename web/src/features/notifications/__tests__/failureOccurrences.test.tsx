import { act, fireEvent, render, renderHook, screen, waitFor, within } from '@testing-library/react';
import { afterEach, expect, it, vi } from 'vitest';
import { liveRow, metadata } from '../../../test-utils';
import { getPriorityActivityEntries, installActivitySinceViewed, setActivityViewing, useActivitySinceViewed, useTrackedActivity } from '../../../stores/activitySinceViewed';
import { useSessionStore } from '../../../stores/useSessionStore';
import { useUiStore } from '../../../stores/useUiStore';
import NotificationsView from '../NotificationsView';
import { NotificationItem } from '../NotificationItem';
import { actionablePriorityEntries, activityEntries } from '../notificationsLogic';

afterEach(() => useSessionStore.getState().handleSignedOut());

it('counts a cardless request again after it leaves and returns, but not on refresh', () => {
  const waiting = liveRow('s', { title: 'Waiting ancestor', attention: 'needs_input' });
  useUiStore.setState({ route: { name: 'priority' }, priorityTab: 'activity' });
  useSessionStore.setState({ auth: 'signed_in', meta: metadata(), sessionsById: { s: waiting }, decisionCards: [] });
  const stop = installActivitySinceViewed();
  const { result } = renderHook(() => ({ entries: useTrackedActivity(), count: useActivitySinceViewed() }));
  const firstId = result.current.entries![0].id;
  act(() => setActivityViewing(true));
  act(() => setActivityViewing(false));
  act(() => useSessionStore.setState({ sessionsById: { s: { ...waiting, last_activity_at_ms: 500 } } }));
  expect(result.current.entries?.[0].id).toBe(firstId);
  expect(result.current.count).toBe(0);
  act(() => useSessionStore.setState({ sessionsById: { s: liveRow('s', { attention: 'idle' }) } }));
  expect(result.current.entries).toHaveLength(0);
  act(() => useSessionStore.setState({ sessionsById: { s: waiting } }));
  expect(result.current.entries).toHaveLength(1);
  expect(result.current.entries?.[0].id).not.toBe(firstId);
  expect(result.current.count).toBe(1);
  const view = render(<NotificationsView />);
  expect(screen.getByText('Waiting ancestor')).toBeInTheDocument();
  view.unmount();
  act(() => { setActivityViewing(false); stop(); });
});

it('keeps evicted and unmuted sessions reachable by Send & Next', () => {
  const launches = Array.from({ length: 1000 }, (_, index) => ({
    id: String(index), workspace_id: 'w', created_at_ms: 2,
  }));
  const current = liveRow('current');
  const other = liveRow('other', { attention: 'failed', last_activity_at_ms: 1 });
  useSessionStore.setState({ auth: 'signed_in', meta: metadata({ launch_failures: launches }),
    sessionsById: { current, other }, decisionCards: [], acceptedDismissals: {} });
  const stop = installActivitySinceViewed();
  const next = () => {
    const state = useSessionStore.getState();
    return actionablePriorityEntries(Object.values(state.sessionsById), state.decisionCards, state.acceptedDismissals)
      .find(entry => entry.sessionId !== 'current');
  };
  expect(getPriorityActivityEntries().some(entry => entry.sessionId === 'other')).toBe(false);
  expect(next()?.sessionId).toBe('other');
  act(() => useSessionStore.setState({ sessionsById: { current, other: { ...other, notifications_ignored: true } } }));
  expect(next()).toBeUndefined();
  act(() => useSessionStore.setState({ sessionsById: { current, other } }));
  expect(getPriorityActivityEntries().some(entry => entry.sessionId === 'other')).toBe(false);
  expect(next()?.sessionId).toBe('other');
  stop();
});

it('filters accepted card dismissals without hiding a separate failure or decision', () => {
  const row = liveRow('s', {
    attention: 'failed', last_activity_at_ms: 200,
    notification_card: { badge: 'important', since_ms: 100, holder: null,
      dismissal: { read_through: 1 }, form: null,
      entries: [{ completed_ordinal: 1, completed_at_ms: 100, kind: 'important', message: 'none' }] },
  });
  const card = { decision_id: 'd', session_id: 's', status: 'open' as const,
    created_at_ms: 300, updated_at_ms: 300, headline: 'Decision', options: [] };
  const entries = actionablePriorityEntries([row], [card], {
    s: { card: true, target: JSON.stringify({ read_through: 1 }) },
  });
  expect(entries.map(entry => entry.kind)).toEqual(['decision', 'notification']);
  expect(entries[1].id).toMatch(/^failure:s:/);
});

it('counts a recurring failure once per occurrence, without counting republication', () => {
  const recorded = (generation: number) => liveRow('s', {
    attention: 'failed',
    notification_dismissal: { failure: { generation, state: 'error' } },
  });
  useSessionStore.setState({ auth: 'signed_in', meta: metadata(), sessionsById: { s: recorded(1) }, decisionCards: [] });
  const stop = installActivitySinceViewed();
  const { result } = renderHook(() => useActivitySinceViewed());
  act(() => setActivityViewing(true));
  act(() => setActivityViewing(false));
  act(() => useSessionStore.setState({ sessionsById: { s: recorded(1) } }));
  expect(result.current).toBe(0);
  act(() => useSessionStore.setState({ sessionsById: { s: recorded(2) } }));
  expect(result.current).toBe(1);
  act(() => setActivityViewing(true));
  act(() => setActivityViewing(false));
  act(() => useSessionStore.setState({ sessionsById: { s: liveRow('s', { attention: 'unreachable', notification_dismissal: null }) } }));
  expect(result.current).toBe(1);
  act(() => setActivityViewing(true));
  act(() => setActivityViewing(false));
  act(() => useSessionStore.setState({ sessionsById: { s: liveRow('s', { attention: 'unreachable', notification_dismissal: null, last_activity_at_ms: 123 }) } }));
  expect(result.current).toBe(0);
  act(() => useSessionStore.setState({ sessionsById: { s: liveRow('s', { attention: 'failed', notification_dismissal: null }) } }));
  expect(result.current).toBe(1);
  act(() => setActivityViewing(true));
  act(() => setActivityViewing(false));
  act(() => useSessionStore.setState({ sessionsById: { s: liveRow('s', { attention: 'idle' }) } }));
  act(() => useSessionStore.setState({ sessionsById: { s: liveRow('s', { attention: 'unreachable', notification_dismissal: null }) } }));
  expect(result.current).toBe(1);
  act(() => { setActivityViewing(false); stop(); });
});

it('does not restore evicted equal-time events after a newer one disappears', () => {
  const failures = Array.from({ length: 1000 }, (_, index) => ({
    id: String(index).padStart(4, '0'), workspace_id: 'w', created_at_ms: 2,
  }));
  const card = { decision_id: 'd', session_id: 's', status: 'open' as const,
    created_at_ms: 2, updated_at_ms: 2, headline: 'Still available', options: [] };
  useUiStore.setState({ route: { name: 'priority' }, priorityTab: 'activity' });
  useSessionStore.setState({ auth: 'signed_in', meta: metadata({ launch_failures: failures }),
    sessionsById: { s: liveRow('s') }, decisionCards: [card] });
  const stop = installActivitySinceViewed();
  const { result } = renderHook(() => ({ entries: useTrackedActivity(), count: useActivitySinceViewed() }));
  expect(result.current.entries).toHaveLength(1000);
  expect(result.current.entries?.some(entry => entry.id === 'launch-failure:0000')).toBe(false);
  act(() => setActivityViewing(true));
  act(() => setActivityViewing(false));
  act(() => useSessionStore.setState(state => ({ meta: { ...state.meta!, launch_failures: failures.slice(0, -1) } })));
  expect(result.current.entries).toHaveLength(999);
  expect(getPriorityActivityEntries().map(entry => entry.id)).toEqual(result.current.entries?.map(entry => entry.id));
  expect(result.current.count).toBe(0);
  expect(result.current.entries?.some(entry => entry.id === 'launch-failure:0000')).toBe(false);
  const late = { id: 'late', workspace_id: 'w', created_at_ms: 1 };
  act(() => useSessionStore.setState(state => ({ meta: { ...state.meta!, launch_failures: [...failures.slice(0, -1), late] } })));
  expect(result.current.entries).toHaveLength(1000);
  expect(result.current.entries?.some(entry => entry.id === 'launch-failure:late')).toBe(true);
  expect(result.current.entries?.some(entry => entry.id === 'launch-failure:0000')).toBe(false);
  expect(result.current.count).toBe(1);
  act(() => useSessionStore.setState(state => ({ meta: { ...state.meta!, launch_failures: failures.slice(1, -1) } })));
  expect(result.current.entries).toHaveLength(999);
  act(() => useSessionStore.setState(state => ({ meta: { ...state.meta!, launch_failures: failures.slice(0, -1) } })));
  expect(result.current.entries?.some(entry => entry.id === 'launch-failure:0000')).toBe(true);
  expect(result.current.count).toBe(1);
  act(() => useSessionStore.setState(state => ({ meta: { ...state.meta!, launch_failures: failures.slice(1, -1) } })));
  const view = render(<NotificationsView />);
  expect(screen.getAllByRole('listitem')).toHaveLength(999);
  fireEvent.click(screen.getByRole('tab', { name: 'Decisions (1)' }));
  expect(screen.getByText('Still available')).toBeInTheDocument();
  view.unmount();
  act(() => useSessionStore.getState().handleSignedOut());
  act(() => useSessionStore.setState({ auth: 'signed_in', meta: metadata({ launch_failures: failures.slice(0, -1) }),
    sessionsById: { s: liveRow('s') }, decisionCards: [card] }));
  expect(result.current.entries).toHaveLength(1000);
  expect(result.current.entries?.some(entry => entry.id === 'launch-failure:0000')).toBe(true);
  act(() => { setActivityViewing(false); stop(); });
});

it('does not move a discarded failure when the same occurrence is republished', () => {
  const failures = Array.from({ length: 1000 }, (_, index) => ({
    id: String(index).padStart(4, '0'), workspace_id: 'w', created_at_ms: 2,
  }));
  const row = (lastActivity: number) => liveRow('s', {
    attention: 'failed', last_activity_at_ms: lastActivity,
    notification_dismissal: { failure: { generation: 1, state: 'error' } },
  });
  useSessionStore.setState({ auth: 'signed_in', meta: metadata({ launch_failures: failures }),
    sessionsById: { s: row(1) }, decisionCards: [] });
  const stop = installActivitySinceViewed();
  const { result } = renderHook(() => useTrackedActivity());
  expect(result.current?.some(entry => entry.id === 'failure:s:1:failed:observed:0')).toBe(false);
  act(() => useSessionStore.setState({ sessionsById: { s: row(3) } }));
  expect(result.current?.some(entry => entry.id === 'failure:s:1:failed:observed:0')).toBe(false);
  act(() => { setActivityViewing(false); stop(); });
});


it.each(['failed', 'unreachable'] as const)('shows %s on its own fallback even alongside a card', attention => {
  const row = liveRow('s', {
    attention, activity: 'Waiting for the worker', last_activity_at_ms: 200,
    notification_card: { badge: 'needs_input', since_ms: 100, holder: null, dismissal: null, form: null,
      entries: [{ completed_ordinal: 1, completed_at_ms: 100, kind: 'needs_input', message: 'none' }] },
  });
  const events = activityEntries([row], [], []);
  const completion = events.find(entry => entry.kind === 'notification' && entry.part === 'entry');
  const failure = events.find(entry => entry.kind === 'notification' && entry.part === 'fallback');
  expect(completion?.kind === 'notification' && completion.item.badge).toBe('needs_input');
  expect(failure?.kind === 'notification' && failure.item.badge).toBe(attention);
  if (failure?.kind !== 'notification') throw new Error('missing failure');
  const label = attention === 'failed' ? 'Failed' : 'Unreachable';
  const props = { item: failure.item, part: 'fallback' as const, now: 300, onDismiss: vi.fn(), onMute: vi.fn() };
  const view = render(<NotificationItem {...props} showHeader />);
  expect(screen.getAllByText(label)).toHaveLength(1);
  expect(screen.getByText('Waiting for the worker')).toBeInTheDocument();
  view.rerender(<NotificationItem {...props} showHeader={false} />);
  expect(screen.getAllByText(label)).toHaveLength(1);
  expect(screen.getByText('Waiting for the worker')).toBeInTheDocument();
  view.unmount();
});

it('labels adjacent completions and forms without repeating the session heading', () => {
  const row = liveRow('s', {
    title: 'Session title', attention: 'needs_input',
    notification_card: { badge: 'needs_input', since_ms: 1, holder: null, dismissal: null,
      form: { request_id: 'request', message: 'Answer this' },
      entries: [
        { completed_ordinal: 1, completed_at_ms: 1, kind: 'important', message: 'none' },
        { completed_ordinal: 2, completed_at_ms: 2, kind: 'needs_input', message: 'none' },
      ] },
  });
  const events = activityEntries([row], [], []);
  const important = events.find(entry => entry.id === 'completion:s:1');
  const question = events.find(entry => entry.id === 'completion:s:2');
  const form = events.find(entry => entry.kind === 'notification' && entry.part === 'form');
  if (important?.kind !== 'notification' || question?.kind !== 'notification' || form?.kind !== 'notification') throw new Error('missing events');
  const props = { now: 10, onDismiss: vi.fn(), onMute: vi.fn(), showHeader: false, showDismiss: false };
  const view = render(<NotificationItem {...props} item={important.item} part="entry" completion={important.completion} />);
  expect(screen.getByText('Important')).toBeInTheDocument();
  expect(screen.queryByText('Session title')).not.toBeInTheDocument();
  expect(screen.queryByText('Actions')).not.toBeInTheDocument();
  view.rerender(<NotificationItem {...props} item={question.item} part="entry" completion={question.completion} />);
  expect(screen.getByText('Needs input')).toBeInTheDocument();
  view.rerender(<NotificationItem {...props} item={form.item} part="form" />);
  expect(screen.getByText('Needs input')).toBeInTheDocument();
  expect(screen.getByText('Answer this')).toBeInTheDocument();
  expect(screen.queryByText('Session title')).not.toBeInTheDocument();
  view.unmount();
});

it.each([null, { read_through: 1 }])('offers open and mute on a separate failure with card dismissal %s', async dismissal => {
  const row = liveRow('s', {
    attention: 'failed', activity: 'Worker failed',
    notification_card: { badge: 'important', since_ms: 1, holder: null, form: null,
      dismissal,
      entries: [{ completed_ordinal: 1, completed_at_ms: 1, kind: 'important', message: 'none' }] },
  });
  const failure = activityEntries([row], [], []).find(entry => entry.kind === 'notification' && entry.part === 'fallback');
  if (failure?.kind !== 'notification') throw new Error('missing failure');
  const mute = vi.fn().mockResolvedValue(undefined);
  const view = render(<NotificationItem item={failure.item} part="fallback" now={10} showHeader={false} showDismiss={false} onDismiss={vi.fn()} onMute={mute} />);
  expect(screen.getByText('Failed')).toBeInTheDocument();
  fireEvent.click(screen.getByText('Actions'));
  expect(screen.getByRole('button', { name: 'Open conversation' })).toBeInTheDocument();
  expect(screen.queryByRole('button', { name: 'Dismiss' })).not.toBeInTheDocument();
  fireEvent.click(screen.getByRole('button', { name: 'Mute' }));
  await waitFor(() => expect(mute).toHaveBeenCalledWith(row));
  view.unmount();
});

it.each([0, undefined, -1])('sorts by recency without showing an invented age for missing event time (%s)', raisedAt => {
  const row = liveRow('s', {
    attention: 'needs_input', last_activity_at_ms: 150_000,
    notification_card: { badge: 'needs_input', since_ms: 0, holder: null, dismissal: null,
      form: { request_id: 'request', message: 'Which?', raised_at_ms: raisedAt },
      entries: [
        { completed_ordinal: 1, completed_at_ms: raisedAt, kind: 'important', message: 'none' },
        { completed_ordinal: 2, completed_at_ms: 80_000, kind: 'important', message: 'none' },
      ] },
  });
  const failures = Array.from({ length: 1000 }, (_, index) => ({ id: String(index), workspace_id: 'w', created_at_ms: 1000 }));
  const events = activityEntries([row], [], failures);
  expect(events).toHaveLength(1000);
  const completion = events.find(entry => entry.id === 'completion:s:1');
  const form = events.find(entry => entry.kind === 'notification' && entry.part === 'form');
  expect(completion?.timestampMs).toBe(80_000);
  expect(form?.timestampMs).toBe(150_000);
  const withSince = { ...row, notification_card: { ...row.notification_card!, since_ms: 60_000 } };
  expect(activityEntries([withSince], [], []).find(entry => entry.kind === 'notification' && entry.part === 'form')?.timestampMs).toBe(60_000);
  if (completion?.kind !== 'notification' || form?.kind !== 'notification') throw new Error('missing events');
  const props = { now: 300_000, onDismiss: vi.fn(), onMute: vi.fn() };
  const view = render(<NotificationItem {...props} item={completion.item} part="entry" completion={completion.completion} />);
  expect(completion.item.timestamp).toBe(0);
  expect(screen.queryByText(/\d+m ago/)).not.toBeInTheDocument();
  view.rerender(<NotificationItem {...props} item={form.item} part="form" />);
  expect(form.item.timestamp).toBe(0);
  expect(screen.queryByText(/\d+m ago/)).not.toBeInTheDocument();
  const positive = activityEntries([{ ...row, notification_card: { ...row.notification_card!,
    form: { ...row.notification_card!.form!, raised_at_ms: 150_000 },
  } }], [], []);
  const datedCompletion = positive.find(entry => entry.id === 'completion:s:2');
  const datedForm = positive.find(entry => entry.kind === 'notification' && entry.part === 'form');
  if (datedCompletion?.kind !== 'notification' || datedForm?.kind !== 'notification') throw new Error('missing dated events');
  view.rerender(<NotificationItem {...props} item={datedCompletion.item} part="entry" completion={datedCompletion.completion} />);
  expect(screen.getByText('3m ago')).toBeInTheDocument();
  view.rerender(<NotificationItem {...props} item={datedForm.item} part="form" />);
  expect(screen.getByText('2m ago')).toBeInTheDocument();
  view.unmount();
});

it('dismisses a card on its completion while leaving a concurrent failure visible', async () => {
  const row = liveRow('s', {
    attention: 'failed', activity: 'Worker failed', last_activity_at_ms: 200,
    notification_dismissal: { failure: { generation: 1, state: 'error' } },
    notification_card: { badge: 'important', since_ms: 100, holder: null, form: null,
      dismissal: { read_through: 1 },
      entries: [{ completed_ordinal: 1, completed_at_ms: 100, kind: 'important', message: 'none' }] },
  });
  const previousDispatch = useSessionStore.getState().dispatchAction;
  const dispatch = vi.fn().mockResolvedValue({ accepted: true });
  useUiStore.setState({ route: { name: 'priority' }, priorityTab: 'activity' });
  useSessionStore.setState({ auth: 'signed_in', meta: metadata(), sessionsById: { s: row }, decisionCards: [], dispatchAction: dispatch });
  const stop = installActivitySinceViewed();
  const view = render(<NotificationsView />);
  try {
    const completion = view.container.querySelector('[data-priority-entry="completion:s:1"]')!;
    const failure = view.container.querySelector('[data-priority-entry^="failure:s:"]')!;
    fireEvent.click(within(failure as HTMLElement).getByText('Actions'));
    expect(within(failure as HTMLElement).getByRole('button', { name: 'Mute' })).toBeInTheDocument();
    expect(within(failure as HTMLElement).queryByRole('button', { name: 'Dismiss' })).not.toBeInTheDocument();
    fireEvent.click(within(completion as HTMLElement).getByRole('button', { name: 'Dismiss' }));
    await waitFor(() => expect(dispatch).toHaveBeenCalledWith({ action: 'dismiss-notification', session_id: 's', target: { read_through: 1 } }));
    await waitFor(() => expect(view.container.querySelector('[data-priority-entry="completion:s:1"]')).toBeNull());
    expect(screen.getByText('Worker failed')).toBeInTheDocument();
    expect(screen.getByText('Failed')).toBeInTheDocument();
    const remaining = view.container.querySelector('[data-priority-entry^="failure:s:"]')!;
    expect(within(remaining as HTMLElement).getByRole('button', { name: 'Mute' })).toBeInTheDocument();
    expect(within(remaining as HTMLElement).queryByRole('button', { name: 'Dismiss' })).not.toBeInTheDocument();
    expect(getPriorityActivityEntries().map(entry => entry.id)).toEqual(['failure:s:1:failed:observed:0']);
  } finally {
    view.unmount();
    stop();
    useSessionStore.setState({ dispatchAction: previousDispatch });
  }
});


it('keeps discarded events out of the shared queue when a newer card is dismissed', async () => {
  const launches = Array.from({ length: 1000 }, (_, index) => ({
    id: String(index).padStart(4, '0'), workspace_id: 'w', created_at_ms: 2,
  }));
  const row = liveRow('s', {
    attention: 'important', notification_card: { badge: 'important', since_ms: 3, holder: null, form: null,
      dismissal: { read_through: 1 },
      entries: [{ completed_ordinal: 1, completed_at_ms: 3, kind: 'important', message: 'none' }] },
  });
  const previousDispatch = useSessionStore.getState().dispatchAction;
  useSessionStore.setState({ auth: 'signed_in', meta: metadata({ launch_failures: launches }),
    sessionsById: { s: row }, decisionCards: [], dispatchAction: vi.fn().mockResolvedValue({ accepted: true }) });
  const stop = installActivitySinceViewed();
  try {
    expect(getPriorityActivityEntries()).toHaveLength(1000);
    expect(getPriorityActivityEntries().some(entry => entry.id === 'launch-failure:0000')).toBe(false);
    await act(async () => useSessionStore.getState().dismissNotification(row));
    expect(getPriorityActivityEntries()).toHaveLength(999);
    expect(getPriorityActivityEntries().some(entry => entry.id === 'launch-failure:0000')).toBe(false);
    expect(getPriorityActivityEntries().some(entry => entry.id === 'completion:s:1')).toBe(false);
  } finally {
    stop();
    useSessionStore.setState({ dispatchAction: previousDispatch });
  }
});

it('frees an accepted card slot before a new arrival and keeps the oldest event', async () => {
  const launches = Array.from({ length: 999 }, (_, index) => ({
    id: String(index).padStart(4, '0'), workspace_id: 'w', created_at_ms: 2,
  }));
  const row = liveRow('s', {
    attention: 'important', notification_card: { badge: 'important', since_ms: 3, holder: null, form: null,
      dismissal: { read_through: 1 },
      entries: [{ completed_ordinal: 1, completed_at_ms: 3, kind: 'important', message: 'none' }] },
  });
  const previousDispatch = useSessionStore.getState().dispatchAction;
  useSessionStore.setState({ auth: 'signed_in', meta: metadata({ launch_failures: launches }),
    sessionsById: { s: row }, decisionCards: [], dispatchAction: vi.fn().mockResolvedValue({ accepted: true }) });
  const stop = installActivitySinceViewed();
  const { result } = renderHook(() => ({ entries: useTrackedActivity(), count: useActivitySinceViewed() }));
  try {
    expect(result.current.entries).toHaveLength(1000);
    act(() => setActivityViewing(true));
    act(() => setActivityViewing(false));
    await act(async () => useSessionStore.getState().dismissNotification(row));
    expect(result.current.entries).toHaveLength(999);
    const arrival = { id: 'new', workspace_id: 'w', created_at_ms: 1 };
    act(() => useSessionStore.setState(state => ({ meta: { ...state.meta!, launch_failures: [...launches, arrival] } })));
    expect(result.current.entries).toHaveLength(1000);
    expect(result.current.count).toBe(1);
    expect(result.current.entries?.[0].id).toBe('launch-failure:0000');
    expect(result.current.entries?.at(-1)?.id).toBe('launch-failure:new');
    act(() => useSessionStore.setState({ sessionsById: { s: liveRow('s', { attention: 'idle' }) }, acceptedDismissals: {} }));
    expect(result.current.entries).toHaveLength(1000);
    expect(result.current.entries?.[0].id).toBe('launch-failure:0000');
    expect(result.current.count).toBe(1);
    expect(getPriorityActivityEntries()).toEqual(result.current.entries);
  } finally {
    act(() => { setActivityViewing(false); stop(); });
    useSessionStore.setState({ dispatchAction: previousDispatch });
  }
});

it('does not resurrect an evicted card when its accepted dismissal changes', async () => {
  const launches = Array.from({ length: 1000 }, (_, index) => ({
    id: String(index).padStart(4, '0'), workspace_id: 'w', created_at_ms: 2,
  }));
  const row = liveRow('s', {
    attention: 'important', notification_card: { badge: 'important', since_ms: 1, holder: null, form: null,
      dismissal: { read_through: 1 },
      entries: [{ completed_ordinal: 1, completed_at_ms: 1, kind: 'important', message: 'none' }] },
  });
  const previousDispatch = useSessionStore.getState().dispatchAction;
  useSessionStore.setState({ auth: 'signed_in', meta: metadata({ launch_failures: launches }),
    sessionsById: { s: row }, decisionCards: [], dispatchAction: vi.fn().mockResolvedValue({ accepted: true }) });
  const stop = installActivitySinceViewed();
  try {
    expect(getPriorityActivityEntries().some(entry => entry.id === 'completion:s:1')).toBe(false);
    await act(async () => useSessionStore.getState().dismissNotification(row));
    act(() => useSessionStore.setState({ acceptedDismissals: {} }));
    expect(getPriorityActivityEntries()).toHaveLength(1000);
    expect(getPriorityActivityEntries().some(entry => entry.id === 'completion:s:1')).toBe(false);
  } finally {
    act(() => stop());
    useSessionStore.setState({ dispatchAction: previousDispatch });
  }
});

it('removes accepted cards before the cap even without a mounted tracker', () => {
  const launches = Array.from({ length: 1000 }, (_, index) => ({
    id: String(index).padStart(4, '0'), workspace_id: 'w', created_at_ms: 2,
  }));
  const row = liveRow('s', {
    attention: 'important', notification_card: { badge: 'important', since_ms: 3, holder: null, form: null,
      dismissal: { read_through: 1 },
      entries: [{ completed_ordinal: 1, completed_at_ms: 3, kind: 'important', message: 'none' }] },
  });
  useSessionStore.setState({ auth: 'signed_in', meta: metadata({ launch_failures: launches }),
    sessionsById: { s: row }, decisionCards: [],
    acceptedDismissals: { s: { card: true, target: JSON.stringify({ read_through: 1 }) } } });
  const entries = getPriorityActivityEntries();
  expect(entries).toHaveLength(1000);
  expect(entries[0].id).toBe('launch-failure:0000');
  expect(entries.some(entry => entry.id === 'completion:s:1')).toBe(false);
});
