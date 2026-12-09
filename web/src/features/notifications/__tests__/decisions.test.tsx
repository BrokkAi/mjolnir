import { act, cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { afterEach, beforeEach, expect, it, vi } from 'vitest';
import type { DecisionCard } from '../../../api/types';
import { attentionCount } from '../../../stores/selectors';
import { useSessionStore } from '../../../stores/useSessionStore';
import { useUiStore } from '../../../stores/useUiStore';
import { cursor, liveRow, snapshot } from '../../../test-utils';
import NotificationsView from '../NotificationsView';

const card: DecisionCard = { decision_id: 'd1', session_id: 's1', status: 'open', created_at_ms: 1, updated_at_ms: 1, headline: 'Choose direction', options: [{ id: 'a', label: 'Alpha', recommended: true, consequence: 'Fast' }], evidence: [{ type: 'table', headers: ['Cost'], rows: [['Low']] }, { type: 'markdown', text: '**Evidence**' }], context_qa: [{ id: 'q', question: 'Why?', answer: 'Because', citation: 'Source' }] };
const row = liveRow('s1', { title: 'Session one', attention: 'needs_input' });
const originalDispatch = useSessionStore.getState().dispatchAction;
beforeEach(() => { useSessionStore.getState().handleSignedOut(); useUiStore.setState({ route: { name: 'notifications' }, layers: [] }); });
afterEach(() => { cleanup(); useSessionStore.setState({ dispatchAction: originalDispatch }); });

it('accepts older snapshots and renders live delta cards before existing inbox entries', () => {
  useSessionStore.getState().applySnapshot(snapshot([row], { sequence: 1 }));
  render(<NotificationsView />);
  expect(screen.queryByText('Choose direction')).not.toBeInTheDocument();
  act(() => { useSessionStore.getState().applyFrame({ kind: 'delta', from: cursor(1), cursor: cursor(2), metadata: { revision: 2, server_time_ms: 2, generated_at: 't', decision_cards: [card] }, sessions: [], detail_changed: [], interned: {} }); });
  const items = screen.getAllByRole('listitem');
  expect(within(items[0]).getByText('Choose direction')).toBeInTheDocument();
  expect(within(items[1]).getByText('Session one')).toBeInTheDocument();
  expect(attentionCount([row], undefined, [card, { ...card, decision_id: 'd2' }])).toBe(1);
  expect(attentionCount([{ ...row, notifications_ignored: true }], undefined, [card])).toBe(0);
});

it('confirms choices, expands evidence and sends note or dismissal through decision actions', async () => {
  const dispatch = vi.fn().mockResolvedValue({ accepted: true });
  useSessionStore.getState().applySnapshot({ ...snapshot([row], { sequence: 1 }), decision_cards: [card] });
  useSessionStore.setState({ dispatchAction: dispatch });
  render(<NotificationsView />);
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

it('retains a draft after conflict and disables answers while suspended', async () => {
  const dispatch = vi.fn().mockRejectedValue(new Error('409 conflict'));
  useSessionStore.getState().applySnapshot({ ...snapshot([row], { sequence: 1 }), decision_cards: [card] });
  useSessionStore.setState({ dispatchAction: dispatch });
  const view = render(<NotificationsView />);
  fireEvent.change(screen.getByLabelText('Quick Reply'), { target: { value: 'Keep this' } });
  fireEvent.click(screen.getByText('Send'));
  expect(await screen.findByRole('alert')).toHaveTextContent('409 conflict');
  expect(screen.getByLabelText('Quick Reply')).toHaveValue('Keep this');
  act(() => useSessionStore.setState(state => ({ meta: { ...state.meta!, decision_cards: [{ ...card, suspended: true }] } })));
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
