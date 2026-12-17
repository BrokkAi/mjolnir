import { act, cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { afterEach, beforeEach, expect, it, vi } from 'vitest';
import type { DecisionCard } from '../../../api/types';
import { attentionCount } from '../../../stores/selectors';
import { useSessionStore } from '../../../stores/useSessionStore';
import { useUiStore } from '../../../stores/useUiStore';
import { cursor, liveRow, snapshot } from '../../../test-utils';
import { DecisionCardItem } from '../DecisionCardItem';
import NotificationsView from '../NotificationsView';
import { submitDecision } from '../submitDecision';

const card: DecisionCard = { decision_id: 'd1', session_id: 's1', status: 'open', created_at_ms: 1, updated_at_ms: 1, headline: 'Choose direction', options: [{ id: 'a', label: 'Alpha', recommended: true, consequence: 'Fast' }], evidence: [{ type: 'table', headers: ['Cost'], rows: [['Low']] }, { type: 'markdown', text: '**Evidence**' }], context_qa: [{ id: 'q', question: 'Why?', answer: 'Because', citation: 'Source' }] };
const row = liveRow('s1', { title: 'Session one' });
const originalDispatch = useSessionStore.getState().dispatchAction;
beforeEach(() => { useSessionStore.getState().handleSignedOut(); useUiStore.setState({ route: { name: 'priority' }, layers: [], decisionDrafts: {}, elicitationSubmissions: {} }); });
afterEach(() => { cleanup(); useSessionStore.setState({ dispatchAction: originalDispatch }); });

// Hard-won: f97c626ec0: decisions placed evidence ahead of choices and omitted the recommendation label.
it('shows the problem and labeled recommendation before choices, then evidence and questions', () => {
  const detailed = { ...card, summary: 'The problem', recommendation: '**Choose Alpha**' };
  useSessionStore.getState().applySnapshot({ ...snapshot([row], { sequence: 1 }), decision_cards: [detailed] });
  render(<NotificationsView />);
  const headline = screen.getByText('Choose direction');
  fireEvent.click(headline);
  fireEvent.click(screen.getByRole('button', { name: /Alpha/ }));
  const ordered = [headline, within(screen.getByRole('article')).getByText('The problem'),
    screen.getByRole('heading', { name: 'Recommendation' }), screen.getByText('Choose Alpha'),
    screen.getByRole('button', { name: /Alpha/ }), screen.getByText('Fast'),
    screen.getByRole('button', { name: 'Confirm selection' }), screen.getByRole('table'),
    screen.getByText('Evidence'), screen.getByRole('button', { name: /Why\?/ })];
  for (let i = 1; i < ordered.length; i++) {
    expect(ordered[i - 1]).toAppearBefore(ordered[i]);
  }
});

it('accepts older snapshots and renders live delta cards interleaved with inbox entries by time', () => {
  const row = liveRow('s1', { title: 'Session one', attention: 'important', last_message_at_ms: 1,
    notification_card: { badge: 'important', entries: [], since_ms: 1, dismissal: null, holder: null, form: null } });
  const newer = { ...card, created_at_ms: 5 };
  useSessionStore.getState().applySnapshot(snapshot([row], { sequence: 1 }));
  render(<NotificationsView />);
  expect(screen.queryByText('Choose direction')).not.toBeInTheDocument();
  act(() => { useSessionStore.getState().applyFrame({ kind: 'delta', from: cursor(1), cursor: cursor(2), metadata: { revision: 2, server_time_ms: 2, generated_at: 't', decision_cards: [newer] }, sessions: [], detail_changed: [], interned: {} }); });
  const items = screen.getAllByRole('listitem');
  expect(within(items[0]).getByText('Session one')).toBeInTheDocument();
  expect(within(items[1]).getByText('Choose direction')).toBeInTheDocument();
  expect(attentionCount([row], undefined, [card, { ...card, decision_id: 'd2' }])).toBe(1);
  expect(attentionCount([{ ...row, notifications_ignored: true }], undefined, [{ ...card, hidden_in_priority: true }])).toBe(0);
});

it('keeps a single pending answer when a notification and the card are used together', async () => {
  let release!: () => void;
  const pending = new Promise<void>(resolve => { release = resolve; });
  const native = vi.fn(async () => { await pending; return { accepted: true as const }; });
  const dispatch = vi.fn();
  useSessionStore.setState({ dispatchAction: dispatch });
  const response = submitDecision(card, { kind: 'option', option_id: 'a' }, native);
  await submitDecision(card, { kind: 'dismiss' });
  expect(dispatch).not.toHaveBeenCalled();
  expect(useUiStore.getState().decisionDrafts.d1?.pending).toBe(true);
  release();
  await response;
  expect(useUiStore.getState().decisionDrafts.d1).toBeUndefined();
});

it('confirms choices, expands evidence and sends note or dismissal through decision actions', async () => {
  const dispatch = vi.fn().mockResolvedValue({ accepted: true });
  useSessionStore.getState().applySnapshot({ ...snapshot([row], { sequence: 1 }), decision_cards: [card] });
  useSessionStore.setState({ dispatchAction: dispatch });
  render(<NotificationsView />);
  expect(screen.getByRole('button', { name: /Alpha/ })).toHaveAccessibleDescription('Fast');
  expect(screen.getByRole('table')).toHaveTextContent('Low');
  expect(screen.getByText('Evidence')).toBeInTheDocument();
  fireEvent.click(screen.getByText(/\? 1 Why/));
  expect(screen.getByText('Because')).toBeInTheDocument();
  expect(screen.getByText('Source')).toBeInTheDocument();
  fireEvent.click(screen.getByText(/1\. Alpha/));
  expect(dispatch).not.toHaveBeenCalled();
  fireEvent.click(screen.getByText('Confirm selection'));
  await waitFor(() => expect(dispatch).toHaveBeenCalledWith({ action: 'respond-decision', session_id: 's1', decision_id: 'd1', kind: 'option', option_id: 'a' }));
  fireEvent.change(screen.getByLabelText('Quick Reply'), { target: { value: 'My note' } });
  fireEvent.click(screen.getByText('Send'));
  await waitFor(() => expect(dispatch).toHaveBeenCalledWith({ action: 'respond-decision', session_id: 's1', decision_id: 'd1', kind: 'note', note: 'My note' }));
  fireEvent.click(screen.getAllByText('Dismiss')[0]);
  await waitFor(() => expect(dispatch).toHaveBeenCalledWith({ action: 'respond-decision', session_id: 's1', decision_id: 'd1', kind: 'dismiss' }));
});

// Hard-won: a stray click on Dismiss threw away a long typed reply and closed the decision.
it('asks before Dismiss discards a typed Quick Reply', async () => {
  const dispatch = vi.fn().mockResolvedValue({ accepted: true });
  useSessionStore.setState({ dispatchAction: dispatch });
  render(<DecisionCardItem card={card} row={row} now={10} onSkip={vi.fn()} />);
  fireEvent.change(screen.getByLabelText('Quick Reply'), { target: { value: 'A long reply' } });
  fireEvent.click(screen.getByRole('button', { name: 'Dismiss' }));
  expect(screen.getByRole('alert')).toHaveTextContent('Your typed answer will be lost.');
  expect(dispatch).not.toHaveBeenCalled();
  fireEvent.click(screen.getByRole('button', { name: 'Keep editing' }));
  expect(screen.getByLabelText('Quick Reply')).toHaveValue('A long reply');
  fireEvent.click(screen.getByRole('button', { name: 'Dismiss' }));
  fireEvent.click(screen.getByRole('button', { name: 'Discard and dismiss' }));
  await waitFor(() => expect(dispatch).toHaveBeenCalledWith({ action: 'respond-decision', session_id: 's1', decision_id: 'd1', kind: 'dismiss' }));
});

it('shares a pending answer across the conversation and Priority without sending the hidden draft', async () => {
  const dispatch = vi.fn().mockReturnValue(new Promise(() => {}));
  useSessionStore.setState({ dispatchAction: dispatch });
  const item = <DecisionCardItem card={card} row={row} now={10} />;
  const { rerender } = render(item);
  fireEvent.change(screen.getByLabelText('Quick Reply'), { target: { value: 'Still drafting' } });
  fireEvent.click(screen.getByText(/1\. Alpha/));
  rerender(<DecisionCardItem card={card} row={row} now={10} conversation={{ resume: vi.fn() }} />);
  expect(screen.queryByLabelText('Quick Reply')).toBeNull();
  expect(screen.queryByText(/Skip|Open Session/)).toBeNull();
  fireEvent.click(screen.getByText('Confirm selection'));
  expect(dispatch).toHaveBeenCalledWith({ action: 'respond-decision', session_id: 's1', decision_id: 'd1', kind: 'option', option_id: 'a' });
  rerender(item);
  expect(screen.getByLabelText('Quick Reply')).toHaveValue('Still drafting');
  expect(screen.getByText('Confirm selection')).toBeDisabled();
});

it('retains a draft after conflict and disables answers while suspended', async () => {
  const dispatch = vi.fn().mockRejectedValue(new Error('409 conflict'));
  useSessionStore.getState().applySnapshot({ ...snapshot([row], { sequence: 1 }), decision_cards: [card] });
  useSessionStore.setState({ dispatchAction: dispatch });
  const view = render(<NotificationsView />);
  fireEvent.change(screen.getByLabelText('Quick Reply'), { target: { value: 'Keep this' } });
  fireEvent.click(screen.getByText('Send'));
  expect(await screen.findByRole('alert')).toHaveTextContent('409 conflict');
  expect(screen.getByLabelText('Quick Reply')).toHaveValue('Keep this');
  act(() => { useSessionStore.getState().applyFrame({ kind: 'decision_card', card: { ...card, suspended: true } }); });
  expect(screen.getByText('Suspended — resume to answer')).toBeInTheDocument();
  expect(screen.getByText('Resume')).toBeInTheDocument();
  expect(screen.getByLabelText('Quick Reply')).toBeDisabled();
  view.unmount();
});

it('expands Q&A entries without IDs independently', () => {
  const withQuestions = { ...card, context_qa: [
    { id: '', question: 'First?', answer: 'First answer' },
    { id: '', question: 'Second?', answer: 'Second answer' },
  ] };
  useSessionStore.getState().applySnapshot({ ...snapshot([row], { sequence: 1 }), decision_cards: [withQuestions] });
  render(<NotificationsView />);
  fireEvent.click(screen.getByText(/\? 1 First/));
  expect(screen.getByText('First answer')).toBeInTheDocument();
  expect(screen.queryByText('Second answer')).not.toBeInTheDocument();
  fireEvent.click(screen.getByText(/\? 2 Second/));
  fireEvent.click(screen.getByText(/\? 1 First/));
  expect(screen.queryByText('First answer')).not.toBeInTheDocument();
  expect(screen.getByText('Second answer')).toBeInTheDocument();
});


it('keeps duplicate Q&A IDs independent without React key warnings', () => {
  const consoleError = vi.spyOn(console, 'error').mockImplementation(() => {});
  try {
    const questions = { ...card, context_qa: [
      { id: 'dup', question: 'First?', answer: 'First answer' },
      { id: 'dup', question: 'Second?', answer: 'Second answer' },
    ] };
    useSessionStore.getState().applySnapshot({ ...snapshot([row], { sequence: 1 }), decision_cards: [questions] });
    render(<NotificationsView />);
    fireEvent.click(screen.getByText(/\? 1 First/));
    expect(screen.getByText('First answer')).toBeInTheDocument();
    expect(screen.queryByText('Second answer')).not.toBeInTheDocument();
    fireEvent.click(screen.getByText(/\? 2 Second/));
    fireEvent.click(screen.getByText(/\? 1 First/));
    expect(screen.queryByText('First answer')).not.toBeInTheDocument();
    expect(screen.getByText('Second answer')).toBeInTheDocument();
    expect(consoleError).not.toHaveBeenCalled();
  } finally { consoleError.mockRestore(); }
});

it('preserves expanded unique Q&A across appends', () => {
  const first = { ...card, context_qa: [{ id: 'stable', question: 'First?', answer: 'First answer' }] };
  useSessionStore.getState().applySnapshot({ ...snapshot([row], { sequence: 1 }), decision_cards: [first] });
  render(<NotificationsView />);
  fireEvent.click(screen.getByText(/\? 1 First/));
  act(() => { useSessionStore.getState().applyFrame({ kind: 'decision_card', card: { ...first, context_qa: [...first.context_qa, { id: 'new', question: 'Next?', answer: 'Next answer' }] } }); });
  expect(screen.getByText('First answer')).toBeInTheDocument();
  expect(screen.queryByText('Next answer')).not.toBeInTheDocument();
});


it('keeps explicit IDs separate from fallback keys', () => {
  const questions = { ...card, context_qa: [
    { id: 'qa#1', question: 'First?', answer: 'First answer' },
    { id: '', question: 'Second?', answer: 'Second answer' },
  ] };
  useSessionStore.getState().applySnapshot({ ...snapshot([row], { sequence: 1 }), decision_cards: [questions] });
  render(<NotificationsView />);
  fireEvent.click(screen.getByText(/\? 1 First/));
  expect(screen.getByText('First answer')).toBeInTheDocument();
  expect(screen.queryByText('Second answer')).not.toBeInTheDocument();
});

it('streams sorted cards, updates context and suspension, and removes cards', () => {
  useSessionStore.getState().applySnapshot(snapshot([row], { sequence: 1 }));
  render(<NotificationsView />);
  const second = { ...card, decision_id: 'b', headline: 'Second', created_at_ms: 2 };
  const first = { ...card, decision_id: 'a', headline: 'First', created_at_ms: 2 };
  act(() => { const store = useSessionStore.getState();
    store.applyFrame({ kind: 'decision_cards_reset' });
    store.applyFrame({ kind: 'decision_card', card });
    store.applyFrame({ kind: 'decision_card', card: second });
    store.applyFrame({ kind: 'decision_card', card: first });
    store.applyFrame({ kind: 'decision_cards_synced' });
  });
  expect(useSessionStore.getState().decisionCards.map(c => c.decision_id)).toEqual(['a', 'b', 'd1']);
  expect(screen.getAllByRole('listitem').slice(0, 3).map(item => within(item).getByRole('heading').textContent)).toEqual(['Choose direction', 'Second', 'First']);
  act(() => { useSessionStore.getState().applyFrame({ kind: 'decision_card', card: { ...first, suspended: true, context_qa: [{ id: 'new', question: 'Added?', answer: 'Yes' }] } }); });
  expect(screen.getByText('Suspended — resume to answer')).toBeInTheDocument();
  expect(screen.getByText(/Added\?/)).toBeInTheDocument();
  act(() => { useSessionStore.getState().applyFrame({ kind: 'decision_card_removed', decision_id: 'a' }); });
  expect(screen.queryByText('First')).not.toBeInTheDocument();
});

it('retains cards throughout reconnect and prunes only after a completed catch-up', () => {
  const stale = { ...card, decision_id: 'stale', headline: 'Stale' };
  useSessionStore.getState().applySnapshot({ ...snapshot([row], { sequence: 1 }), decision_cards: [card, stale] });
  render(<NotificationsView />);
  act(() => { useSessionStore.getState().applySnapshot(snapshot([row], { sequence: 2 })); });
  expect(screen.getByText('Stale')).toBeInTheDocument();
  act(() => { useSessionStore.getState().applyFrame({ kind: 'decision_cards_reset' }); });
  expect(screen.getByText('Stale')).toBeInTheDocument();
  act(() => { useSessionStore.getState().applyFrame({ kind: 'decision_card', card }); });
  expect(screen.getByText('Stale')).toBeInTheDocument();
  act(() => { useSessionStore.getState().applyFrame({ kind: 'decision_cards_synced' }); });
  expect(screen.queryByText('Stale')).not.toBeInTheDocument();
  expect(screen.getByText('Choose direction')).toBeInTheDocument();
});

it('does not prune cards after an interrupted catch-up', () => {
  const stale = { ...card, decision_id: 'stale', headline: 'Stale' };
  useSessionStore.getState().applySnapshot({ ...snapshot([row], { sequence: 1 }), decision_cards: [card, stale] });
  render(<NotificationsView />);
  act(() => { const store = useSessionStore.getState();
    store.applyFrame({ kind: 'decision_cards_reset' });
    store.applyFrame({ kind: 'decision_card', card });
    store.applyFrame({ kind: 'reset_required' });
    store.applyFrame({ kind: 'decision_cards_synced' });
  });
  expect(screen.getByText('Stale')).toBeInTheDocument();
  act(() => { const store = useSessionStore.getState();
    store.applyFrame({ kind: 'decision_cards_reset' });
    store.applyFrame({ kind: 'decision_card', card });
    store.applyFrame({ kind: 'decision_cards_synced' });
  });
  expect(screen.queryByText('Stale')).not.toBeInTheDocument();
});

it('publishes a complete catch-up once, discards interrupted buffers, and updates live cards immediately', () => {
  const old = { ...card, decision_id: 'old' };
  useSessionStore.getState().applySnapshot({ ...snapshot([row], { sequence: 1 }), decision_cards: [old] });
  const store = useSessionStore.getState();
  const notify = vi.fn();
  const unsubscribe = useSessionStore.subscribe(notify);
  try {
    store.applyFrame({ kind: 'decision_cards_reset' });
    const cards = Array.from({ length: 20 }, (_, i) => ({ ...card, decision_id: `d${String(19 - i).padStart(2, '0')}`, created_at_ms: i % 2 }));
    for (const next of cards) store.applyFrame({ kind: 'decision_card', card: next });
    expect(notify).not.toHaveBeenCalled();
    expect(useSessionStore.getState().decisionCards).toEqual([old]);
    store.applyFrame({ kind: 'decision_cards_synced' });
    expect(notify).toHaveBeenCalledTimes(1);
    const expected = [...cards].sort((a, b) => b.created_at_ms - a.created_at_ms || (a.decision_id < b.decision_id ? -1 : a.decision_id > b.decision_id ? 1 : 0));
    expect(useSessionStore.getState().decisionCards).toEqual(expected);

    notify.mockClear();
    store.applyFrame({ kind: 'decision_cards_reset' });
    store.applyFrame({ kind: 'decision_card', card: old });
    store.applyFrame({ kind: 'decision_card_removed', decision_id: 'old' });
    expect(notify).not.toHaveBeenCalled();
    store.applyFrame({ kind: 'reset_required' });
    notify.mockClear();
    store.applyFrame({ kind: 'decision_cards_synced' });
    expect(notify).not.toHaveBeenCalled();
    expect(useSessionStore.getState().decisionCards).toEqual(expected);

    const changed = { ...old, decision_id: 'Z', created_at_ms: 1 };
    store.applyFrame({ kind: 'decision_card', card: changed });
    expect(notify).toHaveBeenCalledTimes(1);
    expect(useSessionStore.getState().decisionCards[0]).toEqual(changed);
    store.applyFrame({ kind: 'decision_card_removed', decision_id: 'Z' });
    expect(notify).toHaveBeenCalledTimes(2);
    expect(useSessionStore.getState().decisionCards).toEqual(expected);
  } finally { unsubscribe(); }
});

it('applies a streamed patch in one publication and discards interrupted patches', () => {
  const existing = Array.from({ length: 8 }, (_, i) => ({ ...card, decision_id: `old${i}`, headline: `Old ${i}`, created_at_ms: 1 }));
  useSessionStore.getState().applySnapshot({ ...snapshot([row], { sequence: 1 }), decision_cards: existing });
  const store = useSessionStore.getState();
  const notify = vi.fn();
  const unsubscribe = useSessionStore.subscribe(notify);
  try {
    store.applyFrame({ kind: 'decision_cards_batch' });
    const additions = Array.from({ length: 20 }, (_, i) => ({ ...card, decision_id: `new${String(i).padStart(2, '0')}`, created_at_ms: i % 3 }));
    for (const item of additions) store.applyFrame({ kind: 'decision_card', card: item });
    const edited = { ...existing[0], headline: 'Edited', created_at_ms: 4 };
    store.applyFrame({ kind: 'decision_card', card: edited });
    store.applyFrame({ kind: 'decision_card_removed', decision_id: existing[1].decision_id });
    expect(notify).not.toHaveBeenCalled();
    expect(useSessionStore.getState().decisionCards).toEqual(existing);
    store.applyFrame({ kind: 'decision_cards_synced' });
    expect(notify).toHaveBeenCalledTimes(1);
    const expected = [edited, ...existing.slice(2), ...additions].sort((a, b) => b.created_at_ms - a.created_at_ms || (a.decision_id < b.decision_id ? -1 : a.decision_id > b.decision_id ? 1 : 0));
    expect(useSessionStore.getState().decisionCards).toEqual(expected);

    store.applyFrame({ kind: 'decision_cards_batch' });
    store.applyFrame({ kind: 'decision_card_removed', decision_id: edited.decision_id });
    store.applyFrame({ kind: 'decision_card', card: { ...card, decision_id: 'partial' } });
    store.applySnapshot(snapshot([row], { sequence: 2 }));
    store.applyFrame({ kind: 'decision_cards_synced' });
    expect(useSessionStore.getState().decisionCards).toEqual(expected);

    store.applyFrame({ kind: 'decision_card', card: { ...card, decision_id: 'Z', created_at_ms: 4 } });
    expect(useSessionStore.getState().decisionCards[0].decision_id).toBe('Z');
    store.applyFrame({ kind: 'decision_card_removed', decision_id: 'Z' });
    expect(useSessionStore.getState().decisionCards).toEqual(expected);
    notify.mockClear();
    store.applyFrame({ kind: 'decision_card_removed', decision_id: 'missing' });
    expect(notify).not.toHaveBeenCalled();
  } finally { unsubscribe(); }
});

it('tracks only fully synchronized decision-card cursors across deltas and resets', () => {
  const store = useSessionStore.getState();
  const delta = (from: number, to: number, changed = false) => ({
    kind: 'delta' as const, from: cursor(from), cursor: cursor(to), decision_cards_changed: changed,
    metadata: { revision: to, server_time_ms: to, generated_at: 't' }, sessions: [], detail_changed: [], interned: {},
  });
  store.applySnapshot(snapshot([row], { sequence: 1 }));
  expect(useSessionStore.getState().decisionCardsCursor).toBeNull();
  store.applyFrame({ kind: 'decision_cards_reset' });
  store.applyFrame({ kind: 'decision_card', card });
  store.applyFrame({ kind: 'decision_cards_synced' });
  expect(useSessionStore.getState().decisionCardsCursor).toEqual(cursor(1));
  store.applyFrame(delta(1, 2));
  expect(useSessionStore.getState().decisionCardsCursor).toEqual(cursor(2));
  store.applyFrame(delta(2, 3, true));
  store.applyFrame({ kind: 'decision_cards_batch' });
  store.applyFrame({ kind: 'decision_card', card });
  expect(useSessionStore.getState().decisionCardsCursor).toEqual(cursor(2));
  store.applyFrame({ kind: 'decision_cards_synced' });
  expect(useSessionStore.getState().decisionCardsCursor).toEqual(cursor(3));
  store.applyFrame(delta(3, 4, true));
  store.applyFrame({ kind: 'reset_required' });
  expect(useSessionStore.getState().decisionCardsCursor).toBeNull();
  store.applySnapshot({ ...snapshot([row], { sequence: 5 }), decision_cards: [card] });
  expect(useSessionStore.getState().decisionCardsCursor).toEqual(cursor(5));
  store.applySnapshot(snapshot([row], { sequence: 6 }));
  expect(useSessionStore.getState().decisionCardsCursor).toBeNull();
  store.handleSignedOut();
  expect(useSessionStore.getState().decisionCardsCursor).toBeNull();
});

it('reopens an Activity decision with a draft after returning', () => {
  useSessionStore.getState().applySnapshot({ ...snapshot([row], { sequence: 1 }), decision_cards: [card] });
  useUiStore.setState({ priorityTab: 'activity' });
  useUiStore.getState().setDecisionDraft(card.decision_id, { draft: 'Keep this answer' });
  render(<NotificationsView />);
  expect(screen.getByText('Choose direction').closest('details')).toHaveAttribute('open');
  expect(screen.getByLabelText('Quick Reply')).toHaveValue('Keep this answer');
});

it('retries a question across remounts and leaves the check-in available for steering', async () => {
  const checkin: DecisionCard = { ...card, kind: 'review_checkin', review_round: 3,
    user_questions: [{ question: 'What changed?', asked_at_ms: 2 }] };
  const dispatch = vi.fn().mockRejectedValueOnce(new Error('lost reply'))
    .mockRejectedValueOnce(new Error('still offline')).mockResolvedValue(undefined);
  useSessionStore.getState().applySnapshot({ ...snapshot([row], { sequence: 1 }), decision_cards: [checkin] });
  useSessionStore.setState({ dispatchAction: dispatch });
  useUiStore.setState({ priorityTab: 'decisions' });
  const first = render(<NotificationsView />);
  expect(screen.getByText('What changed?')).toBeVisible();
  const ask = () => screen.getByRole('button', { name: 'Ask (keep paused)' });
  const input = () => screen.getByRole('textbox', { name: 'Quick Reply' });
  fireEvent.change(input(), { target: { value: 'Why now?' } });
  fireEvent.click(ask());
  expect(input()).toBeDisabled();
  expect(ask()).toBeDisabled();
  await screen.findByText('lost reply');
  expect(input()).toBeEnabled();
  first.unmount();
  render(<NotificationsView />);
  expect(input()).toHaveValue('Why now?');
  fireEvent.click(ask());
  await screen.findByText('still offline');
  expect(dispatch.mock.calls[0][0]).toEqual({ action: 'ask-decision-question', decision_id: 'd1',
    session_id: 's1', question: 'Why now?', request_id: expect.any(String) });
  expect(dispatch.mock.calls[1][0]).toEqual(dispatch.mock.calls[0][0]);
  fireEvent.change(input(), { target: { value: 'Why now? More detail please.' } });
  fireEvent.click(ask());
  await waitFor(() => expect(input()).toHaveValue(''));
  expect(dispatch.mock.calls[2][0].request_id).not.toBe(dispatch.mock.calls[0][0].request_id);
  fireEvent.change(input(), { target: { value: 'Simplify' } });
  fireEvent.click(screen.getByRole('button', { name: 'Steer & resume' }));
  await waitFor(() => expect(dispatch).toHaveBeenLastCalledWith({ action: 'respond-decision',
    decision_id: 'd1', session_id: 's1', kind: 'note', note: 'Simplify' }));
});
