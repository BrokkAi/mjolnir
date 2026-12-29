import { act, cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { afterEach, beforeEach, expect, it, vi } from 'vitest';
import type { ControllerAction, PriorityItem } from '../../../api/types';
import { hasStartupAttention } from '../../../stores/selectors';
import { useSessionStore } from '../../../stores/useSessionStore';
import { useUiStore } from '../../../stores/useUiStore';
import { cursor, liveRow, priorityActivity, priorityNotifications, priorityItem, snapshot } from '../../../test-utils';
import { InlineElicitationCard } from '../InlineElicitationCard';
import NotificationsView from '../NotificationsView';
import { ToastContainer } from '../../../components/shell/ToastContainer';

const row = liveRow('s1', { title: 'Session one' });
const other = liveRow('s2', { title: 'Session two' });
const originalDispatch = useSessionStore.getState().dispatchAction;

function followUp(overrides: Partial<PriorityItem> = {}): PriorityItem {
  return priorityItem({
    id: 'reply:s1:r1', session_id: 's1', kind: 'follow_up', created_at_ms: 10,
    reasons: ['work_complete'], episode_id: 'ep1',
    message: { message_id: 'r1', revision: 1 },
    actions: { quick_reply: true, suspend: true, dismiss: true, ignore_follow_ups: true, ack_work_on_open: true, skip: true, open_session: true },
    ...overrides,
  });
}

function install(items: PriorityItem[], activity = items) {
  useSessionStore.getState().applySnapshot(snapshot([row, other], {
    sequence: 1,
    meta: {
      priority_notifications: priorityNotifications(items),
      priority_activity: priorityActivity(activity),
    },
  }));
}

beforeEach(() => {
  useSessionStore.getState().handleSignedOut();
  useSessionStore.setState({ auth: 'signed_in', dispatchAction: vi.fn(async action => action.action === 'priority-action'
    ? { accepted: true as const, priority_action: { incarnation: 'inc', notifications_revision: 2, activity_revision: 2 } }
    : { accepted: true as const }) });
  useUiStore.setState({
    route: { name: 'priority' }, priorityTab: 'notifications', layers: [], toasts: [],
    skippedPriorityIds: [], replyDrafts: {}, decisionDrafts: {}, elicitationSubmissions: {},
    activeDecisionId: null, pendingDecisionId: null,
  });
});

afterEach(() => {
  cleanup();
  useSessionStore.setState({ dispatchAction: originalDispatch });
  useSessionStore.getState().handleSignedOut();
  vi.unstubAllGlobals();
});

it('renders Decisions directly in server group order and Activity without mutation controls', async () => {
  const decision = priorityItem({ id: 'decision:d1', session_id: 's2', kind: 'decision', decision_id: 'd1', created_at_ms: 30, actions: { dismiss: true, skip: true, open_session: true } });
  const card = { decision_id: 'd1', session_id: 's2', status: 'open' as const, created_at_ms: 30, updated_at_ms: 30, headline: 'Choose for two', options: [] };
  install([followUp(), decision], [followUp({ actions: { quick_reply: true, suspend: true, open_session: true } }), priorityItem({ ...decision, headline: 'Historical choice', actions: { open_in_notifications: true, open_session: true } })]);
  useSessionStore.setState({ decisionCards: [card], decisionCardsCursor: cursor(1) });
  render(<NotificationsView />);
  expect(screen.getAllByText('Session one').length).toBeGreaterThan(0);
  expect(screen.getByText('Choose for two')).toBeInTheDocument();
  expect(screen.getAllByRole('button', { name: 'Dismiss' })).toHaveLength(2);
  expect(screen.getByRole('button', { name: 'Ignore' })).toBeInTheDocument();

  fireEvent.click(screen.getByRole('tab', { name: 'Notifications (2)' }));
  fireEvent.click(screen.getByRole('tab', { name: /Activity/ }));
  const activity = screen.getByRole('tabpanel', { name: 'Activity' });
  expect(within(activity).getByRole('textbox', { name: 'Quick Reply' })).toBeInTheDocument();
  expect(within(activity).getByRole('button', { name: 'Suspend' })).toBeInTheDocument();
  expect(within(activity).getByRole('button', { name: 'Open in Notifications' })).toBeInTheDocument();
  expect(within(activity).queryByRole('button', { name: /Dismiss|Ignore|Skip|Mute/ })).toBeNull();
  fireEvent.click(within(activity).getByRole('button', { name: 'Open in Notifications' }));
  await waitFor(() => expect(useUiStore.getState().priorityTab).toBe('notifications'));
  expect(useUiStore.getState().pendingDecisionId).toBe('d1');
});

it('does not mirror Quick Reply drafts between two answers in the same group', () => {
  const first = followUp({ id: 'answer:s1:1', reasons: ['answer'], message: undefined });
  const second = followUp({ id: 'answer:s1:2', reasons: ['answer'], message: undefined, created_at_ms: 11 });
  install([first, second], []);
  render(<NotificationsView />);
  const inputs = screen.getAllByRole<HTMLInputElement>('textbox', { name: 'Quick Reply' });
  fireEvent.change(inputs[0], { target: { value: 'first reply' } });
  expect(screen.getAllByRole<HTMLInputElement>('textbox', { name: 'Quick Reply' }).map(input => input.value)).toEqual(['first reply']);
  expect(screen.getByRole('button', { name: 'Send' })).toBeEnabled();
  expect(screen.getAllByRole('button', { name: 'Dismiss' })).toHaveLength(2);

  fireEvent.click(screen.getAllByRole('button', { name: 'Skip' })[0]);
  expect(screen.getByRole('textbox', { name: 'Quick Reply' })).toHaveValue('first reply');
});

it('keeps the focused Quick Reply on its Answer when a newer Answer arrives', async () => {
  const first = followUp({ id: 'answer:s1:1', reasons: ['answer'], message: undefined });
  const newer = followUp({ ...first, id: 'answer:s1:2', created_at_ms: 11 });
  install([first], []);
  render(<NotificationsView />);
  const input = screen.getByRole<HTMLInputElement>('textbox', { name: 'Quick Reply' });
  act(() => input.focus());
  fireEvent.change(input, { target: { value: 'first reply' } });
  input.setSelectionRange(1, 4);
  act(() => useSessionStore.getState().applyFrame({
    kind: 'delta', from: cursor(1), cursor: cursor(2),
    metadata: { revision: 2, server_time_ms: 2, generated_at: 't', priority_notifications: priorityNotifications([newer, first], { revision: 2 }) },
    sessions: [], detail_changed: [], interned: {},
  }));
  expect(screen.getAllByText('Answer')).toHaveLength(2);
  expect(screen.getByRole('textbox', { name: 'Quick Reply' })).toBe(input);
  expect(input).toHaveFocus();
  expect([input.selectionStart, input.selectionEnd]).toEqual([1, 4]);

  fireEvent.click(screen.getByRole('button', { name: 'Quick Reply' }));
  const moved = screen.getByRole('textbox', { name: 'Quick Reply' });
  expect(moved).toHaveFocus();
  expect(moved).toHaveValue('first reply');
  fireEvent.submit(moved.closest('form')!);
  expect(useSessionStore.getState().dispatchAction).toHaveBeenCalledWith(expect.objectContaining({
    action: 'prompt', session_id: 's1', text: 'first reply', dismiss_priority_item: newer.id,
  }));
  await waitFor(() => expect(moved).toHaveValue(''));
});

it('shares a pending reply and one error across follow-ups while a native prompt stays independent', async () => {
  const first = followUp({ id: 'answer:s1:1', reasons: ['answer'], message: undefined });
  const second = followUp({ ...first, id: 'answer:s1:2', created_at_ms: 11 });
  const native = priorityItem({
    id: 'native:s1:request', kind: 'native', actions: { quick_reply: true },
    form: { holder: 's1', request_id: 'request', raised_at_ms: 1, native: true, message: 'Native prompt' },
  });
  install([first, second, native], []);
  let reject!: (error: Error) => void;
  const flight = new Promise<never>((_resolve, fail) => { reject = fail; });
  useSessionStore.setState({ dispatchAction: vi.fn(() => flight) });
  render(<NotificationsView />);
  const [reply, nativeInput] = screen.getAllByRole('textbox', { name: 'Quick Reply' });
  const [send, nativeSend] = screen.getAllByRole('button', { name: 'Send' });
  fireEvent.change(reply, { target: { value: 'follow-up reply' } });
  expect(nativeInput).toHaveValue('');
  fireEvent.click(send);
  for (const name of ['Dismiss', 'Ignore']) {
    const buttons = screen.getAllByRole('button', { name });
    expect(buttons).toHaveLength(2);
    for (const button of buttons) expect(button).toBeDisabled();
  }
  fireEvent.change(nativeInput, { target: { value: 'native draft' } });
  expect(nativeSend).toBeEnabled();
  reject(new Error('send failed'));
  expect(await screen.findByRole('alert')).toHaveTextContent('send failed');
  expect(nativeInput).toHaveValue('native draft');
});

it('does not clear an edited same-text draft when an earlier send resolves', async () => {
  const item = followUp({ message: undefined });
  install([item], []);
  let resolve!: () => void;
  const flight = new Promise<void>(promise => { resolve = promise; });
  useSessionStore.setState({ dispatchAction: vi.fn(async action => {
    if (action.action === 'prompt') {
      await flight;
      return { accepted: true as const };
    }
    return { accepted: true as const };
  }) });
  render(<NotificationsView />);
  const input = screen.getByRole<HTMLInputElement>('textbox', { name: 'Quick Reply' });
  fireEvent.change(input, { target: { value: 'same text' } });
  fireEvent.click(screen.getByRole('button', { name: 'Send' }));
  const commandId = useUiStore.getState().replyDrafts['follow_up:s1']?.pendingCommandId;
  expect(commandId).toBeTruthy();
  act(() => {
    useUiStore.getState().setReplyDraft('follow_up:s1', { draft: 'edited elsewhere' });
    useUiStore.getState().setReplyDraft('follow_up:s1', { draft: 'same text' });
  });
  resolve();
  await waitFor(() => expect(useUiStore.getState().replyDrafts['follow_up:s1']?.pending).toBe(false));
  expect(input).toHaveValue('same text');
  expect(useUiStore.getState().replyDrafts['follow_up:s1']?.editGen).toBe(3);
  expect(useUiStore.getState().replyDrafts['follow_up:s1']?.pendingCommandId).toBeNull();
});

it.each(['card', 'group'] as const)('reports a failed acknowledgement after leaving Priority via %s Open Session', async source => {
  const item = followUp({ message: undefined });
  install([item], []);
  let reject!: (error: unknown) => void;
  const flight = new Promise<void>((_resolve, fail) => { reject = fail; });
  const dispatch = vi.fn(async action => {
    if (action.action === 'priority-action') {
      await flight;
      return { accepted: true as const };
    }
    return { accepted: true as const };
  });
  useSessionStore.setState({ dispatchAction: dispatch });
  const view = render(<NotificationsView />);
  fireEvent.change(screen.getByRole('textbox', { name: 'Quick Reply' }), { target: { value: 'unsent draft' } });
  const button = source === 'card'
    ? within(screen.getByRole('article')).getByRole('button', { name: 'Open Session ↗' })
    : within(document.querySelector('[data-decision-session-group] header')!).getByRole('button', { name: 'Open Session ↗' });
  fireEvent.click(button);
  expect(useUiStore.getState().route).toEqual({ name: 'conversation', sessionId: 's1', from: 'priority' });
  expect(dispatch).toHaveBeenCalledWith({ action: 'priority-action', priority_action: {
    session_id: 's1', item_id: item.id, action: 'acknowledge_work', episode_id: 'ep1',
  } });
  view.unmount();
  reject(new Error('ack failed'));
  await waitFor(() => expect(useUiStore.getState().toasts).toHaveLength(1));
  expect(useUiStore.getState().toasts[0].text).toBe('Could not update notifications: ack failed');
  expect(useUiStore.getState().replyDrafts['follow_up:s1']?.draft).toBe('unsent draft');
});

it('does not acknowledge work from Activity Open Session', () => {
  const item = followUp({ message: undefined, actions: { quick_reply: true, open_session: true } });
  install([], [item]);
  useUiStore.setState({ priorityTab: 'activity' });
  const dispatch = vi.fn(async (_action: ControllerAction) => ({ accepted: true as const }));
  useSessionStore.setState({ dispatchAction: dispatch });
  render(<NotificationsView />);
  fireEvent.click(screen.getByRole('button', { name: 'Open Session ↗' }));
  expect(useUiStore.getState().route).toEqual({ name: 'conversation', sessionId: 's1', from: 'priority' });
  expect(dispatch.mock.calls.filter(([action]) => action.action === 'priority-action')).toHaveLength(0);
});

it('keeps Activity Quick Reply independent of a failing Dismiss and reports by toast', async () => {
  const item = followUp({ message: undefined, actions: { quick_reply: true, dismiss: true, open_session: true } });
  install([item], [item]);
  useUiStore.setState({ priorityTab: 'activity' });
  let reject!: (error: unknown) => void;
  const flight = new Promise<void>((_resolve, fail) => { reject = fail; });
  useSessionStore.setState({ dispatchAction: vi.fn(async action => {
    if (action.action === 'priority-action') {
      await flight;
      return { accepted: true as const };
    }
    return { accepted: true as const };
  }) });
  render(<NotificationsView />);
  fireEvent.change(screen.getByRole('textbox', { name: 'Quick Reply' }), { target: { value: 'keep typing' } });
  fireEvent.click(screen.getByRole('button', { name: 'Dismiss' }));
  expect(useSessionStore.getState().pendingPriorityActions['reply:s1:r1|dismiss']?.status).toBe('in_flight');
  expect(screen.getByRole('button', { name: 'Send' })).toBeEnabled();
  reject(new Error('dismiss failed'));
  await waitFor(() => expect(useUiStore.getState().toasts).toHaveLength(1));
  expect(useUiStore.getState().toasts[0].text).toBe('Could not update notifications: dismiss failed');
  expect(screen.getByRole('textbox', { name: 'Quick Reply' })).toHaveValue('keep typing');
});

it.each([false, true])('reports a Quick Reply that fails after Open Session unless the viewer signed out (%s)', async signedOut => {
  const item = followUp({ message: undefined });
  install([item], [item]);
  let reject!: (error: Error) => void;
  const flight = new Promise<never>((_resolve, fail) => { reject = fail; });
  useSessionStore.setState({ dispatchAction: vi.fn(action => action.action === 'prompt' ? flight : Promise.resolve({
    accepted: true as const, priority_action: { incarnation: 'inc', notifications_revision: 2, activity_revision: 2 },
  })) });
  const view = render(<NotificationsView />);
  const card = within(screen.getByRole('article'));
  fireEvent.change(card.getByRole('textbox', { name: 'Quick Reply' }), { target: { value: 'keep me' } });
  fireEvent.click(card.getByRole('button', { name: 'Send' }));
  expect(card.getByRole('button', { name: 'Dismiss' })).toBeDisabled();
  expect(card.getByRole('button', { name: 'Ignore' })).toBeDisabled();
  await act(async () => fireEvent.click(card.getByRole('button', { name: 'Open Session ↗' })));
  view.unmount();
  if (signedOut) useSessionStore.getState().handleSignedOut();
  await act(async () => reject(new Error('send failed')));
  const { toasts, replyDrafts } = useUiStore.getState();
  if (signedOut) {
    expect(toasts).toEqual([]);
    expect(replyDrafts).toEqual({});
  } else {
    expect(toasts.map(toast => toast.text)).toEqual(['Could not send your Quick Reply in Session one: send failed']);
    expect(replyDrafts['follow_up:s1']).toMatchObject({ draft: 'keep me', pending: false, error: 'send failed' });
  }
});

it('enables Dismiss immediately on a reappearing card after daemon restart', async () => {
  const item = followUp({ message: undefined });
  install([item], [item]);
  useUiStore.setState({ priorityTab: 'activity' });
  let reject!: (error: unknown) => void;
  const flight = new Promise<void>((_resolve, fail) => { reject = fail; });
  useSessionStore.setState({ dispatchAction: vi.fn(async action => {
    if (action.action === 'priority-action') {
      await flight;
      return { accepted: true as const };
    }
    return { accepted: true as const };
  }) });
  render(<NotificationsView />);
  fireEvent.click(screen.getByRole('button', { name: 'Dismiss' }));
  expect(screen.getByRole('button', { name: 'Dismiss' })).toBeDisabled();
  act(() => useSessionStore.getState().applySnapshot(snapshot([row, other], {
    sequence: 2,
    meta: {
      priority_notifications: priorityNotifications([item], { incarnation: 'two', revision: 1 }),
      priority_activity: priorityActivity([item], { incarnation: 'two', revision: 1 }),
    },
  })));
  expect(screen.getByRole('button', { name: 'Dismiss' })).toBeEnabled();
  reject(new Error('old daemon failed'));
  await new Promise(resolve => setTimeout(resolve, 0));
  expect(useUiStore.getState().toasts).toHaveLength(0);
});

it('routes native prompts to the holder with a separate persistent draft', async () => {
  const parent = liveRow('parent', { title: 'Parent session' });
  const child = liveRow('child', { title: 'Child session' });
  const native = priorityItem({
    id: 'native:child:request', session_id: 'parent', target_session_id: 'child', kind: 'native',
    form: { holder: 'child', request_id: 'request', raised_at_ms: 1, native: true, message: 'Native **prompt** body' },
    actions: { quick_reply: true, skip: true, open_session: true },
  });
  install([native], []);
  useSessionStore.setState({ sessionsById: { parent, child } });
  render(<NotificationsView />);
  expect(screen.getByText('Waiting for your input')).toBeInTheDocument();
  expect(screen.getByText('prompt')).toBeInTheDocument();
  expect(screen.queryByText('This question is no longer waiting.')).toBeNull();
  fireEvent.change(screen.getByRole('textbox', { name: 'Quick Reply' }), { target: { value: 'native answer' } });
  expect(useUiStore.getState().replyDrafts[native.id]?.draft).toBe('native answer');
  fireEvent.click(screen.getByRole('button', { name: 'Send' }));
  await waitFor(() => expect(useSessionStore.getState().dispatchAction).toHaveBeenCalledWith(expect.objectContaining({ action: 'prompt', session_id: 'child', text: 'native answer' })));
});

function nativePrompt(id: string, requestId = 'request') {
  return priorityItem({
    id, session_id: 'parent', target_session_id: 'child', kind: 'native',
    form: { holder: 'child', request_id: requestId, raised_at_ms: 1, native: true, message: `Prompt ${id}` },
    actions: { quick_reply: true, skip: true, open_session: true },
  });
}

it('keeps simultaneous native drafts, pending state, and errors independent per item', async () => {
  const first = nativePrompt('native:first');
  const second = nativePrompt('native:second');
  install([first, second], []);
  useSessionStore.setState({ sessionsById: { parent: liveRow('parent', { title: 'Parent session' }), child: liveRow('child', { title: 'Child session' }) } });
  let resolveFirst!: () => void;
  const firstFlight = new Promise<void>(resolve => { resolveFirst = resolve; });
  useSessionStore.setState({ dispatchAction: vi.fn(async action => {
    if (action.action !== 'prompt') return { accepted: true as const };
    if (action.text === 'first draft') {
      await firstFlight;
      return { accepted: true as const };
    }
    throw new Error('second failed');
  }) });
  render(<NotificationsView />);
  const inputs = screen.getAllByRole('textbox', { name: 'Quick Reply' });
  fireEvent.change(inputs[0], { target: { value: 'first draft' } });
  fireEvent.change(inputs[1], { target: { value: 'second draft' } });
  fireEvent.click(screen.getAllByRole('button', { name: 'Send' })[0]);
  fireEvent.click(screen.getAllByRole('button', { name: 'Send' })[1]);
  await waitFor(() => expect(useUiStore.getState().replyDrafts[second.id]?.error).toBe('second failed'));
  expect(useUiStore.getState().replyDrafts[first.id]).toMatchObject({ draft: 'first draft', pending: true, error: null });
  expect(useUiStore.getState().replyDrafts[second.id]).toMatchObject({ draft: 'second draft', pending: false, error: 'second failed' });
  // The toast names the session the card shows, not the child the prompt goes to.
  expect(useUiStore.getState().toasts.map(toast => toast.text)).toEqual(['Could not send your Quick Reply in Parent session: second failed']);
  resolveFirst();
  await waitFor(() => expect(useUiStore.getState().replyDrafts[first.id]?.draft).toBe(''));
  expect(useUiStore.getState().replyDrafts[second.id]).toMatchObject({ draft: 'second draft', pending: false, error: 'second failed' });
});

it('opens a replacement native prompt empty and restores only the original item ID draft', async () => {
  const original = nativePrompt('native:original');
  const replacement = nativePrompt('native:replacement');
  install([original], []);
  useSessionStore.setState({ sessionsById: { parent: liveRow('parent'), child: liveRow('child') } });
  let reject!: (error: unknown) => void;
  const flight = new Promise<void>((_resolve, fail) => { reject = fail; });
  useSessionStore.setState({ dispatchAction: vi.fn(async () => { await flight; return { accepted: true as const }; }) });
  const view = render(<NotificationsView />);
  fireEvent.change(screen.getByRole('textbox', { name: 'Quick Reply' }), { target: { value: 'old draft' } });
  fireEvent.click(screen.getByRole('button', { name: 'Send' }));
  act(() => useSessionStore.getState().applySnapshot(snapshot([liveRow('parent'), liveRow('child')], {
    sequence: 2, meta: { priority_notifications: priorityNotifications([replacement], { revision: 2 }) },
  })));
  expect(screen.getByRole('textbox', { name: 'Quick Reply' })).toHaveValue('');
  expect(screen.queryByRole('alert')).toBeNull();
  reject(new Error('original failed'));
  await waitFor(() => expect(useUiStore.getState().replyDrafts[original.id]?.error).toBe('original failed'));
  expect(screen.getByRole('textbox', { name: 'Quick Reply' })).toHaveValue('');
  expect(screen.queryByRole('alert')).toBeNull();
  view.unmount();
  act(() => useSessionStore.getState().applySnapshot(snapshot([liveRow('parent'), liveRow('child')], {
    sequence: 3, meta: { priority_notifications: priorityNotifications([original], { revision: 3 }) },
  })));
  render(<NotificationsView />);
  expect(screen.getByRole('textbox', { name: 'Quick Reply' })).toHaveValue('old draft');
  expect(screen.getByRole('alert')).toHaveTextContent('original failed');
});

it('dismisses a live launch alert and retains it as historical Activity', () => {
  const failure = { id: 'launch-1', workspace_id: 'w1', error: 'Launch failed', created_at_ms: 1 };
  const launch = priorityItem({ id: 'launch:launch-1', kind: 'launch', launch: { launch_id: failure.id, workspace_id: 'w1', error: failure.error }, actions: {} });
  install([], [launch]);
  useSessionStore.setState(state => ({ meta: state.meta ? { ...state.meta, launch_failures: [failure] } : state.meta }));
  useUiStore.setState({ priorityTab: 'activity' });
  expect(hasStartupAttention(useSessionStore.getState())).toBe(true);
  render(<NotificationsView />);
  fireEvent.click(screen.getByRole('button', { name: 'Dismiss launch failure' }));
  expect(hasStartupAttention(useSessionStore.getState())).toBe(false);
  expect(screen.queryByRole('button', { name: 'Dismiss launch failure' })).toBeNull();
  expect(screen.getByText('Launch failed')).toBeInTheDocument();
});

it('asks the daemon to dismiss a launch failure once, returns the alert with an error when it refuses, and prunes the local id once a frame omits it', async () => {
  const failure = { id: 'launch-1', workspace_id: 'w1', error: 'Launch failed', created_at_ms: 1 };
  let refuse: (error: Error) => void = () => undefined;
  let accept: () => void = () => undefined;
  const dispatch = vi.fn((action: ControllerAction): Promise<{ accepted: true }> => action.action !== 'dismiss-launch-failure'
    ? Promise.resolve({ accepted: true })
    : new Promise((resolve, reject) => {
      refuse = reject;
      accept = () => resolve({ accepted: true });
    }));
  useSessionStore.setState({ dispatchAction: dispatch as typeof originalDispatch });
  install([], []);
  useSessionStore.setState(state => ({ meta: state.meta ? { ...state.meta, launch_failures: [failure] } : state.meta }));
  const dismissCalls = () => dispatch.mock.calls.filter(([action]) => action.action === 'dismiss-launch-failure');

  act(() => useSessionStore.getState().dismissLaunchFailure(failure.id));
  act(() => useSessionStore.getState().dismissLaunchFailure(failure.id));
  expect(dismissCalls()).toEqual([[{ action: 'dismiss-launch-failure', id: failure.id }]]);
  expect(hasStartupAttention(useSessionStore.getState())).toBe(false);

  await act(async () => refuse(new Error('daemon unreachable')));
  await waitFor(() => expect(useSessionStore.getState().dismissedLaunchFailureIds).toEqual({}));
  expect(hasStartupAttention(useSessionStore.getState())).toBe(true);
  expect(useUiStore.getState().toasts.map(toast => [toast.kind, toast.text])).toEqual([
    ['error', 'Could not dismiss launch failure: daemon unreachable'],
  ]);

  act(() => useSessionStore.getState().dismissLaunchFailure(failure.id));
  expect(dismissCalls()).toHaveLength(2);
  await act(async () => accept());
  expect(useSessionStore.getState().dismissedLaunchFailureIds).toEqual({ [failure.id]: true });
  expect(useUiStore.getState().toasts).toHaveLength(1);
  act(() => useSessionStore.getState().applySnapshot(snapshot([row, other], {
    sequence: 2, meta: { priority_notifications: priorityNotifications([]), priority_activity: priorityActivity([]) },
  })));
  expect(useSessionStore.getState().dismissedLaunchFailureIds).toEqual({});
});

it('shows an inert skeleton while a decision body streams without clearing its draft', () => {
  const item = priorityItem({ id: 'decision:d1', kind: 'decision', decision_id: 'd1', actions: { skip: true } });
  useUiStore.getState().setDecisionDraft('d1', { draft: 'keep me', selected: null, pending: null, error: null });
  install([item], []);
  render(<NotificationsView />);
  expect(screen.getByText('Loading decision…')).toBeInTheDocument();
  expect(screen.queryByRole('button', { name: 'Confirm selection' })).toBeNull();
  expect(screen.queryByRole('textbox')).toBeNull();
  expect(useUiStore.getState().decisionDrafts.d1?.draft).toBe('keep me');
});

it('filters muted unlisted launches but still renders sessionless alerts', () => {
  const mutedFailure = { id: 'muted-launch', workspace_id: 'w1', session_id: 's1', error: 'Muted launch' };
  install([], []);
  useSessionStore.setState(state => ({
    sessionsById: { s1: liveRow('s1', { notifications_ignored: true }) },
    meta: state.meta ? { ...state.meta, launch_failures: [mutedFailure] } : state.meta,
  }));
  useUiStore.setState({ priorityTab: 'activity' });
  render(<NotificationsView />);
  expect(screen.getByText('All caught up')).toBeInTheDocument();
  expect(screen.queryByText('Muted launch')).toBeNull();
  const sessionlessFailure = { id: 'sessionless-launch', workspace_id: 'w1', error: 'Sessionless launch' };
  act(() => useSessionStore.setState(state => ({
    meta: state.meta ? { ...state.meta, launch_failures: [mutedFailure, sessionlessFailure] } : state.meta,
  })));
  expect(screen.getByText('Sessionless launch')).toBeInTheDocument();
  expect(screen.getByRole('button', { name: 'Dismiss launch failure' })).toBeInTheDocument();
  expect(screen.queryByText('Muted launch')).toBeNull();
});

it('shows a skeleton only for a missing body and keeps a loaded card focused across deltas', () => {
  const item = priorityItem({ id: 'decision:d1', kind: 'decision', decision_id: 'd1', actions: { skip: true } });
  const missing = priorityItem({ id: 'decision:d2', kind: 'decision', decision_id: 'd2', actions: { skip: true } });
  const card = { decision_id: 'd1', session_id: 's1', status: 'open' as const, created_at_ms: 1, updated_at_ms: 1, headline: 'Original decision', options: [{ id: 'a', label: 'Alpha' }] };
  useSessionStore.getState().applySnapshot({
    ...snapshot([row], { sequence: 1, meta: { priority_notifications: priorityNotifications([item, missing]) } }),
    decision_cards: [card],
  });
  useUiStore.getState().setDecisionDraft('d1', { draft: 'preserve me', selected: null, pending: null, error: null });
  render(<NotificationsView />);
  expect(screen.getByText('Loading decision…')).toBeInTheDocument();
  expect(screen.getByText('Original decision')).toBeInTheDocument();
  const input = screen.getByRole<HTMLInputElement>('textbox', { name: 'Quick Reply' });
  input.focus();
  act(() => useSessionStore.getState().applyFrame({
    kind: 'delta', from: cursor(1), cursor: cursor(2), decision_cards_changed: true,
    metadata: { revision: 2, server_time_ms: 2, generated_at: 't' },
    sessions: [], detail_changed: [], interned: {},
  }));
  expect(screen.getByText('Original decision')).toBeInTheDocument();
  expect(screen.getByRole('textbox', { name: 'Quick Reply' })).toBe(input);
  expect(input).toHaveFocus();
  expect(useUiStore.getState().decisionDrafts.d1?.draft).toBe('preserve me');
  act(() => {
    useSessionStore.getState().applyFrame({ kind: 'decision_cards_batch' });
    useSessionStore.getState().applyFrame({ kind: 'decision_card', card: { ...card, headline: 'Updated decision', updated_at_ms: 2 } });
    useSessionStore.getState().applyFrame({ kind: 'decision_card', card: { ...card, decision_id: 'd2', headline: 'New decision', updated_at_ms: 2 } });
    useSessionStore.getState().applyFrame({ kind: 'decision_cards_synced' });
  });
  expect(screen.getByText('Updated decision')).toBeInTheDocument();
  expect(screen.getByText('New decision')).toBeInTheDocument();
  expect(screen.queryByText('Loading decision…')).toBeNull();
  expect(useUiStore.getState().decisionDrafts.d1?.draft).toBe('preserve me');
});

it('keeps a pending decision jump armed until the real card body receives focus', async () => {
  const item = priorityItem({ id: 'decision:d1', kind: 'decision', decision_id: 'd1', actions: { skip: true } });
  install([item], []);
  useUiStore.setState({ pendingDecisionId: 'd1' });
  render(<main><NotificationsView /></main>);
  const loading = document.querySelector<HTMLElement>('[data-priority-loading="decision"]')!;
  expect(useUiStore.getState().pendingDecisionId).toBe('d1');
  expect(loading).not.toHaveFocus();
  const card = { decision_id: 'd1', session_id: 's1', status: 'open' as const, created_at_ms: 1, updated_at_ms: 1, headline: 'Loaded decision', options: [] };
  act(() => useSessionStore.getState().applyFrame({ kind: 'decision_card', card }));
  await waitFor(() => expect(useUiStore.getState().pendingDecisionId).toBeNull());
  expect(screen.getByText('Loaded decision').closest('article')).toHaveFocus();
});

it('shows a synced open decision summary in Activity', () => {
  const item = priorityItem({
    id: 'decision:d1', kind: 'decision', decision_id: 'd1', headline: 'Open decision headline',
    actions: { open_in_notifications: true, open_session: true },
  });
  const card = {
    decision_id: 'd1', session_id: 's1', status: 'open' as const, created_at_ms: 1, updated_at_ms: 1,
    headline: 'Open decision headline', summary: 'Synced **summary** body', options: [],
  };
  useSessionStore.getState().applySnapshot({
    ...snapshot([row], { sequence: 1, meta: { priority_activity: priorityActivity([item]) } }),
    decision_cards: [card],
  });
  useUiStore.setState({ priorityTab: 'activity' });
  render(<NotificationsView />);
  expect(screen.getByText('Open decision headline')).toBeInTheDocument();
  expect(screen.getByText('summary')).toBeInTheDocument();
  expect(screen.getByRole('button', { name: 'Open in Notifications' })).toBeInTheDocument();
});

it('shows a shared Quick Reply error only beside the live editor', async () => {
  const live = followUp({ id: 'live', message: undefined, actions: { quick_reply: true, open_session: true } });
  const historical = followUp({ id: 'historical', message: undefined, historical: true, actions: { open_session: true } });
  const update = priorityItem({ id: 'update', kind: 'update', historical: true, headline: 'Historical update', actions: { open_session: true } });
  install([], [live, historical, update]);
  useUiStore.setState({ priorityTab: 'activity' });
  useSessionStore.setState({ dispatchAction: vi.fn(async () => { throw new Error('send failed'); }) });
  render(<NotificationsView />);
  fireEvent.change(screen.getByRole('textbox', { name: 'Quick Reply' }), { target: { value: 'reply' } });
  fireEvent.click(screen.getByRole('button', { name: 'Send' }));
  expect(await screen.findByRole('alert')).toHaveTextContent('send failed');
  expect(screen.getAllByRole('alert')).toHaveLength(1);
  expect(document.querySelector('[data-priority-entry="historical"] [role="alert"]')).toBeNull();
  expect(document.querySelector('[data-priority-entry="update"] [role="alert"]')).toBeNull();
});

it('keeps Quick Reply DOM state through message revision changes and keeps a focused editor historical', async () => {
  const initial = followUp({ seq: 40, unread_seq: 40 });
  install([], [initial]);
  useUiStore.setState({ priorityTab: 'activity' });
  const { calls } = await import('../../../test-utils').then(({ mockFetch }) => mockFetch({
    '/api/v1/sessions/s1/notification-message': () => new Response(JSON.stringify({ session_id: 's1', text: 'First answer' }), { status: 200 }),
  }));
  render(<NotificationsView />);
  const input = screen.getByRole<HTMLInputElement>('textbox', { name: 'Quick Reply' });
  input.focus();
  fireEvent.change(input, { target: { value: 'abcd', selectionStart: 1, selectionEnd: 3 } });
  input.setSelectionRange(1, 3);
  const revised = followUp({ seq: 40, unread_seq: 42, message: { message_id: 'r1', revision: 2 } });
  const intervening = priorityItem({ id: 'update:s2:41', session_id: 's2', kind: 'update', seq: 41, unread_seq: 41, created_at_ms: 11, headline: 'Other event', historical: true, actions: { open_session: true } });
  act(() => useSessionStore.getState().applyFrame({
    kind: 'delta', from: cursor(1), cursor: cursor(2),
    metadata: { revision: 2, server_time_ms: 20, generated_at: 't', priority_activity: priorityActivity([revised, intervening], { revision: 2, high_water_seq: 42, unread_count: 2 }) },
    sessions: [], detail_changed: [], interned: {},
  }));
  expect(screen.getByRole('textbox', { name: 'Quick Reply' })).toBe(input);
  expect(input).toHaveFocus();
  expect(input.selectionStart).toBe(1);
  expect(input.selectionEnd).toBe(3);
  expect(calls.length).toBeGreaterThan(0);

  act(() => useSessionStore.getState().applyFrame({
    kind: 'delta', from: cursor(2), cursor: cursor(3),
    metadata: { revision: 3, server_time_ms: 30, generated_at: 't', priority_activity: priorityActivity([{ ...revised, historical: true, actions: { open_session: true } }, intervening], { revision: 3 }) },
    sessions: [], detail_changed: [], interned: {},
  }));
  expect(screen.getByRole('textbox', { name: 'Quick Reply' })).toBe(input);
  expect(screen.queryByRole('button', { name: 'Suspend' })).toBeNull();
  fireEvent.blur(input);
  expect(screen.queryByRole('textbox', { name: 'Quick Reply' })).toBeNull();
});

it('loads visible Quick Reply messages only on intersection, including after an offscreen revision', async () => {
  const observers: { root: Element; fire: (visible: boolean) => void }[] = [];
  vi.stubGlobal('IntersectionObserver', class {
    root?: Element;
    constructor(private callback: (entries: { isIntersecting: boolean }[]) => void) {}
    observe(root: Element) {
      this.root = root;
      observers.push({ root, fire: visible => this.callback([{ isIntersecting: visible }]) });
    }
    disconnect() {}
  });
  const first = followUp({ id: 'reply:s1:r1', message: { message_id: 'r1', revision: 1 } });
  const second = followUp({ id: 'reply:s1:r2', message: { message_id: 'r2', revision: 1 } });
  install([first, second], []);
  const { mockFetch } = await import('../../../test-utils');
  const { calls } = mockFetch({
    '/api/v1/sessions/s1/notification-message': url => new Response(JSON.stringify({
      session_id: 's1', text: url.includes('r1') ? 'First full text' : 'Second full text',
    }), { status: 200 }),
  });
  render(<NotificationsView />);
  expect(calls).toHaveLength(0);
  expect(observers).toHaveLength(2);
  act(() => observers[0].fire(true));
  expect(await screen.findByText('First full text')).toBeInTheDocument();
  expect(calls).toHaveLength(1);
  expect(calls[0].url).toContain('message_id=r1');
  act(() => useSessionStore.getState().applyFrame({
    kind: 'delta', from: cursor(1), cursor: cursor(2),
    metadata: {
      revision: 2, server_time_ms: 2, generated_at: 't',
      priority_notifications: priorityNotifications([first, { ...second, message: { message_id: 'r2', revision: 2 } }], { revision: 2 }),
    },
    sessions: [], detail_changed: [], interned: {},
  }));
  expect(calls).toHaveLength(1);
  act(() => observers.at(-1)!.fire(true));
  expect(await screen.findByText('Second full text')).toBeInTheDocument();
  expect(calls).toHaveLength(2);
  expect(calls[1].url).toContain('message_id=r2');
});

it('shares one target-session draft between Decisions and Activity and sends to the target', async () => {
  const item = followUp({ target_session_id: 'target' });
  install([item], [item]);
  render(<NotificationsView />);
  fireEvent.change(screen.getByRole('textbox', { name: 'Quick Reply' }), { target: { value: 'continue' } });
  fireEvent.click(screen.getByRole('tab', { name: /Activity/ }));
  expect(screen.getByRole('textbox', { name: 'Quick Reply' })).toHaveValue('continue');
  fireEvent.click(screen.getByRole('button', { name: 'Send' }));
  await waitFor(() => expect(useSessionStore.getState().dispatchAction).toHaveBeenCalledWith(expect.objectContaining({ action: 'prompt', session_id: 'target', text: 'continue' })));
  expect(useUiStore.getState().replyDrafts['follow_up:target']?.draft).toBe('');
});

it('defers skipped items FIFO across Answer arrival and cycles when all are skipped', () => {
  const one = priorityItem({ id: 'decision:one', kind: 'decision', decision_id: 'one', actions: { skip: true } });
  const two = priorityItem({ id: 'decision:two', kind: 'decision', decision_id: 'two', actions: { skip: true } });
  const cards = [one, two].map((item, index) => ({ decision_id: item.decision_id!, session_id: 's1', status: 'open' as const, created_at_ms: index + 1, updated_at_ms: 1, headline: item.decision_id!, options: [] }));
  install([one, two, followUp()], []);
  useSessionStore.setState({ decisionCards: cards, decisionCardsCursor: cursor(1) });
  render(<NotificationsView />);
  const order = () => screen.getAllByRole('listitem').map(item => item.getAttribute('data-priority-entry'));
  fireEvent.click(screen.getAllByRole('button', { name: 'Skip' })[0]);
  expect(order().at(-1)).toBe('decision:one');
  act(() => useSessionStore.getState().applyFrame({
    kind: 'delta', from: cursor(1), cursor: cursor(2),
    metadata: { revision: 2, server_time_ms: 2, generated_at: 't', priority_notifications: priorityNotifications([one, two, followUp({ reasons: ['answer', 'work_complete'] })], { revision: 2 }) },
    sessions: [], detail_changed: [], interned: {},
  }));
  expect(order().at(-1)).toBe('decision:one');
  fireEvent.click(screen.getAllByRole('button', { name: 'Skip' })[0]);
  fireEvent.click(screen.getAllByRole('button', { name: 'Skip' })[0]);
  expect(order()).toEqual(['decision:one', 'decision:two', 'reply:s1:r1']);
  fireEvent.click(screen.getAllByRole('button', { name: 'Skip' })[0]);
  expect(order()).toEqual(['decision:two', 'reply:s1:r1', 'decision:one']);
  expect(useSessionStore.getState().sessionsById.s1).toBeDefined();
});

it('expands historical Activity messages in place and labels the session continuation', async () => {
  const historical = followUp({ historical: true, actions: { open_session: true } });
  install([], [historical]);
  useUiStore.setState({ priorityTab: 'activity' });
  const { mockFetch } = await import('../../../test-utils');
  mockFetch({ '/api/v1/sessions/s1/notification-message': () => new Response(JSON.stringify({ session_id: 's1', text: 'Long answer' }), { status: 200 }) });
  render(<NotificationsView />);
  expect(document.querySelector('[data-priority-session-name]')).toHaveTextContent('Session one');
  fireEvent.click(screen.getByRole('button', { name: 'Read' }));
  expect(await screen.findByText('Long answer')).toBeInTheDocument();
  expect(screen.getByRole('button', { name: 'Hide' })).toHaveAttribute('aria-expanded', 'true');
});

it('shows and expands a live form prompt inline without fetching or duplicating its label', () => {
  const form = priorityItem({ id: 'form:live', kind: 'form', historical: false, headline: '', form: { holder: 's1', request_id: 'q', raised_at_ms: 1, message: 'Live **prompt** body' }, actions: { open_session: true } });
  install([], [form]);
  useUiStore.setState({ priorityTab: 'activity' });
  const fetch = vi.fn();
  vi.stubGlobal('fetch', fetch);
  render(<NotificationsView />);
  expect(screen.getByText('prompt')).toBeInTheDocument();
  expect(screen.getAllByText('Input request')).toHaveLength(1);
  const read = screen.getByRole('button', { name: 'Show form message' });
  fireEvent.click(read);
  expect(screen.getByRole('button', { name: 'Hide form message' })).toHaveAttribute('aria-expanded', 'true');
  expect(document.querySelector('[data-priority-entry="form:live"] details')).toBeNull();
  expect(fetch).not.toHaveBeenCalled();
  fireEvent.click(screen.getByRole('button', { name: 'Hide form message' }));
  expect(screen.getByRole('button', { name: 'Show form message' })).toHaveAttribute('aria-expanded', 'false');
});

it('renders historical forms directly and never borrows current failure diagnostics', () => {
  const form = priorityItem({ id: 'form:historical', kind: 'form', historical: true, headline: '', form: { holder: 's1', request_id: 'q', raised_at_ms: 1, message: 'Historical **prompt** body' }, actions: { open_session: true } });
  const failure = priorityItem({ id: 'failure:historical', kind: 'failure', historical: true, failure_attention: 'unreachable', headline: '', actions: { open_session: true } });
  install([], [form, failure]);
  useSessionStore.setState({ sessionsById: { s1: liveRow('s1', { activity: 'Current live diagnostic' }) } });
  useUiStore.setState({ priorityTab: 'activity' });
  render(<NotificationsView />);
  expect(screen.getByText('prompt')).toBeInTheDocument();
  expect(document.querySelector('[data-priority-entry="form:historical"] details')).toBeNull();
  expect(screen.getAllByText('Input request')).toHaveLength(1);
  expect(screen.queryByText('Current live diagnostic')).toBeNull();
  expect(screen.queryByText('This session needs a person.')).toBeNull();
});

it('uses live failure diagnostics and fallback prose only for live rows', () => {
  const failed = priorityItem({ id: 'failure:failed', kind: 'failure', historical: false, failure_attention: 'failed', headline: '', actions: { open_session: true } });
  const unreachable = priorityItem({ id: 'failure:unreachable', session_id: 's2', kind: 'failure', historical: false, failure_attention: 'unreachable', headline: '', actions: { open_session: true } });
  const failedEmpty = priorityItem({ id: 'failure:failed-empty', session_id: 's2', kind: 'failure', historical: false, failure_attention: 'failed', headline: '', actions: { open_session: true } });
  install([], [failed, unreachable, failedEmpty]);
  useSessionStore.setState({ sessionsById: {
    s1: liveRow('s1', { launch_error: 'Launch diagnostic' }),
    s2: liveRow('s2'),
  } });
  useUiStore.setState({ priorityTab: 'activity' });
  render(<NotificationsView />);
  expect(screen.getByText('Launch diagnostic')).toBeInTheDocument();
  expect(screen.getByText('This session needs a person.')).toBeInTheDocument();
  expect(screen.getByText('This session failed and may need a retry.')).toBeInTheDocument();
});
it('toasts newly arriving daemon public notices in Priority once without replaying backlog or restarts', () => {
  install([]);
  useSessionStore.setState(state => ({
    snapshotIncarnation: 'inc-1',
    meta: { ...state.meta!, notices: [{ id: 1, session_id: 's1', text: 'Pre-existing notice' }] },
  }));
  render(<><NotificationsView /><ToastContainer /></>);
  expect(screen.queryByText('Pre-existing notice')).not.toBeInTheDocument();

  const failureText = 'Your quick reply was sent, but the card could not be dismissed. If it is still in Notifications, use Dismiss.';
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

it.each([
  ['reply:s1:r1', 'follow_up', undefined, true],
  ['answer:s1:4', 'follow_up', undefined, true],
  ['turn:s1:ep1', 'follow_up', undefined, true],
  ['reply:s1:r1', 'native', undefined, false],
  ['reply:s1:r1', 'follow_up', 's2', false],
] as const)('sends the correct dismissal for %s (%s, target %s)', async (id, kind, target, dismiss) => {
  const item = followUp({ id, kind, target_session_id: target, message: undefined });
  install([item], []);
  render(<NotificationsView />);
  fireEvent.change(screen.getByRole('textbox', { name: 'Quick Reply' }), { target: { value: 'hello' } });
  fireEvent.click(screen.getByRole('button', { name: 'Send' }));
  const dispatch = vi.mocked(useSessionStore.getState().dispatchAction);
  await waitFor(() => expect(dispatch).toHaveBeenCalled());
  const action = dispatch.mock.calls.find(([call]) => call.action === 'prompt')?.[0];
  expect(action).toBeDefined();
  if (action?.action !== 'prompt') throw new Error('missing prompt');
  expect(action.dismiss_priority_item).toBe(dismiss ? id : undefined);
});

it.each([
  [{ container_upgrade: 'held' }, 'Failed', /Only Destroy can go on/],
  [{ failed_destroy: true, transition_failure: 'destroying' }, 'Failed', /Destroy failed/],
  [{ failed_destroy: true, transition: 'destroying' }, 'Destroying', /Destroying/],
  [{ failed_destroy: true, transition: 'stopping' }, 'Stopping', /Stopping/],
  [{ container_upgrade: 'held', transition: 'destroying' }, 'Destroying', /Destroying/],
  [{ container_upgrade: 'committed', transition: 'moving' }, 'A container upgrade is in progress.', /upgrade is in progress/],
] as const)('explains the recovery hold %j instead of asking for Resume to answer', (verdict, status, message) => {
  const held = liveRow('s1', {
    lifecycle: 'failed',
    state: 'error',
    capabilities: { ...row.capabilities, open: false, resume: false, read_history: false },
    verdict: { ...row.verdict, ...verdict },
    pending_elicitations: [{ id: 'q1', message: 'Choose one', fields: [] }],
  });
  useSessionStore.getState().applySnapshot(snapshot([held]));
  render(<InlineElicitationCard row={held} />);
  expect(screen.getByText(status, { selector: 'span', exact: false })).toBeInTheDocument();
  expect(screen.getByText(message, { selector: 'p' })).toBeInTheDocument();
  const active = 'transition' in verdict;
  expect(screen.getByRole('button', { name: active ? 'Details' : 'Recovery options' })).toBeInTheDocument();
  if (active) expect(screen.queryByText(/failed|Choose Destroy|Only Destroy|Retry the upgrade/i)).toBeNull();
  expect(screen.queryByText('Resume the session to answer.')).toBeNull();
});
