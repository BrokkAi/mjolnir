import { act, cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { afterEach, beforeEach, expect, it, vi } from 'vitest';
import type { DecisionCard } from '../../../api/types';
import { useSessionStore } from '../../../stores/useSessionStore';
import { syncRouteFromLocation, useUiStore } from '../../../stores/useUiStore';
import NotificationsView from '../NotificationsView';
import { liveRow, snapshot } from '../../../test-utils';
import { DecisionCardItem } from '../DecisionCardItem';
import { submitDecision } from '../submitDecision';

const card: DecisionCard = {
  decision_id: 'd1', session_id: 's1', status: 'open', created_at_ms: 1, updated_at_ms: 1,
  headline: 'Choose direction', summary: 'The problem', recommendation: '**Choose Alpha**',
  options: [{ id: 'a', label: 'Alpha', recommended: true, consequence: 'Fast' }],
  evidence: [{ type: 'table', headers: ['Cost'], rows: [['Low']] }, { type: 'markdown', text: '**Evidence**' }, { type: 'image', path: 'chart.png', label: 'Chart' }],
  context_qa: [{ id: 'q', question: 'Why?', answer: 'Because', citation: 'Source' }],
};
const row = liveRow('s1', { title: 'Session one' });
const originalDispatch = useSessionStore.getState().dispatchAction;

beforeEach(() => {
  useSessionStore.getState().handleSignedOut();
  useUiStore.setState({ toasts: [] });
});
afterEach(() => {
  cleanup();
  useSessionStore.setState({ dispatchAction: originalDispatch });
  vi.unstubAllGlobals();
});

it('renders recommendation before choices, evidence and Q&A and submits each response kind', async () => {
  const dispatch = vi.fn().mockResolvedValue({ accepted: true });
  useSessionStore.setState({ dispatchAction: dispatch });
  render(<DecisionCardItem card={card} row={row} now={10} />);
  expect(screen.getByText('Choose direction')).toBeInTheDocument();
  expect(screen.getByRole('heading', { name: 'Recommendation' })).toBeInTheDocument();
  expect(screen.getByRole('table')).toHaveTextContent('Low');
  fireEvent.click(screen.getByText(/\? 1 Why/));
  expect(screen.getByText('Because')).toBeInTheDocument();
  fireEvent.click(screen.getByText(/1\. Alpha/));
  fireEvent.click(screen.getByText('Confirm selection'));
  await waitFor(() => expect(dispatch).toHaveBeenCalledWith({ action: 'respond-decision', session_id: 's1', decision_id: 'd1', kind: 'option', option_id: 'a' }));
  fireEvent.change(screen.getByLabelText('Quick Reply'), { target: { value: 'My note' } });
  fireEvent.click(screen.getByText('Send'));
  await waitFor(() => expect(dispatch).toHaveBeenCalledWith({ action: 'respond-decision', session_id: 's1', decision_id: 'd1', kind: 'note', note: 'My note' }));
  fireEvent.click(screen.getByText('Dismiss'));
  await waitFor(() => expect(dispatch).toHaveBeenCalledWith({ action: 'respond-decision', session_id: 's1', decision_id: 'd1', kind: 'dismiss' }));
});

it('shares pending and draft state across Priority and conversation rendering', () => {
  const dispatch = vi.fn().mockReturnValue(new Promise(() => {}));
  useSessionStore.setState({ dispatchAction: dispatch });
  const priority = <DecisionCardItem card={card} row={row} now={10} onSkip={vi.fn()} />;
  const { rerender } = render(priority);
  fireEvent.change(screen.getByLabelText('Quick Reply'), { target: { value: 'Still drafting' } });
  fireEvent.click(screen.getByText(/1\. Alpha/));
  rerender(<DecisionCardItem card={card} row={row} now={10} conversation />);
  expect(screen.queryByLabelText('Quick Reply')).toBeNull();
  expect(screen.queryByText(/Skip|Open Session/)).toBeNull();
  fireEvent.click(screen.getByText('Confirm selection'));
  rerender(priority);
  expect(screen.getByLabelText('Quick Reply')).toHaveValue('Still drafting');
  expect(screen.getByText('Confirm selection')).toBeDisabled();
});

it('keeps a draft after a conflict', async () => {
  useSessionStore.setState({ dispatchAction: vi.fn().mockRejectedValue(new Error('409 conflict')) });
  render(<DecisionCardItem card={card} row={row} now={10} />);
  fireEvent.change(screen.getByLabelText('Quick Reply'), { target: { value: 'Keep this' } });
  fireEvent.click(screen.getByText('Send'));
  expect(await screen.findByRole('alert')).toHaveTextContent('409 conflict');
  expect(screen.getByLabelText('Quick Reply')).toHaveValue('Keep this');
});

it.each(['Steer & resume', 'Ask (keep paused)'])('reports a failed %s by toast after the card is gone', async button => {
  let reject!: (error: Error) => void;
  useSessionStore.setState({ dispatchAction: vi.fn(() => new Promise<never>((_resolve, fail) => { reject = fail; })) });
  const view = render(<DecisionCardItem card={{ ...card, kind: 'review_checkin' }} row={row} now={10} />);
  fireEvent.change(screen.getByLabelText('Quick Reply'), { target: { value: 'Keep this' } });
  fireEvent.click(screen.getByText(button));
  view.unmount();
  await act(async () => reject(new Error('409 conflict')));
  expect(useUiStore.getState().toasts.map(toast => toast.text)).toEqual(['Could not update the decision in Session one: 409 conflict']);
  expect(useUiStore.getState().decisionDrafts.d1).toMatchObject({ draft: 'Keep this', pending: null, error: '409 conflict' });
});

it('coalesces duplicate submissions through the decision draft owner', async () => {
  let release!: () => void;
  const pending = new Promise<void>(resolve => { release = resolve; });
  const native = vi.fn(async () => { await pending; return { accepted: true as const }; });
  const dispatch = vi.fn();
  useSessionStore.setState({ dispatchAction: dispatch });
  const response = submitDecision(card, { kind: 'option', option_id: 'a' }, native);
  await submitDecision(card, { kind: 'dismiss' });
  expect(dispatch).not.toHaveBeenCalled();
  expect(useUiStore.getState().decisionDrafts.d1?.pending).toBeTruthy();
  release();
  await response;
  expect(useUiStore.getState().decisionDrafts.d1).toBeUndefined();
});

it.each(['Send', 'Ask (keep paused)'])('leaves the next sign-in alone when %s fails after sign-out', async button => {
  const flights: ((error: Error) => void)[] = [];
  useSessionStore.setState({ dispatchAction: vi.fn(() => new Promise<never>((_resolve, reject) => { flights.push(reject); })) });
  render(<DecisionCardItem card={{ ...card, kind: 'review_checkin' }} row={row} now={10} />);
  const submit = (text: string) => {
    fireEvent.change(screen.getByLabelText('Quick Reply'), { target: { value: text } });
    fireEvent.click(screen.getByText(button === 'Send' ? 'Steer & resume' : button));
  };
  submit('first viewer');
  act(() => useSessionStore.getState().handleSignedOut());
  expect(useUiStore.getState().decisionDrafts).toEqual({});
  submit('second viewer');
  const next = useUiStore.getState().decisionDrafts.d1;
  expect(flights).toHaveLength(2);
  await act(async () => flights[0](new Error('unauthorized')));
  expect(useUiStore.getState().decisionDrafts.d1).toBe(next);
  act(() => useSessionStore.getState().handleSignedOut());
  await act(async () => flights[1](new Error('unauthorized')));
  expect(useUiStore.getState().decisionDrafts).toEqual({});
  expect(useUiStore.getState().toasts).toEqual([]);
});

it.each(['Steer & resume', 'Ask (keep paused)'])('leaves no toast when sign-out directly follows a failed %s', async button => {
  let reject!: (error: Error) => void;
  const flight = new Promise<never>((_resolve, fail) => { reject = fail; });
  useSessionStore.setState({ auth: 'signed_in', dispatchAction: vi.fn(() => flight) });
  render(<DecisionCardItem card={{ ...card, kind: 'review_checkin' }} row={row} now={10} />);
  fireEvent.change(screen.getByLabelText('Quick Reply'), { target: { value: 'reply' } });
  fireEvent.click(screen.getByText(button));
  // Sign out in the first moment after the draft records the failure.
  const unsubscribe = useUiStore.subscribe(state => {
    if (!state.decisionDrafts.d1?.error) return;
    unsubscribe();
    queueMicrotask(() => useSessionStore.getState().handleSignedOut());
  });
  await act(async () => reject(new Error('409 conflict')));
  expect(useUiStore.getState().decisionDrafts).toEqual({});
  expect(useUiStore.getState().toasts).toEqual([]);
});

// The list still names a decision for a moment after the daemon accepts its answer.
it('keeps an answered decision closed until its card leaves the list', async () => {
  const dispatch = vi.fn().mockResolvedValue({ accepted: true });
  useSessionStore.setState({ dispatchAction: dispatch, decisionCards: [card] });
  render(<DecisionCardItem card={card} row={row} now={10} />);
  fireEvent.click(screen.getByText(/1\. Alpha/));
  await act(async () => fireEvent.click(screen.getByText('Confirm selection')));
  expect(screen.getByText('Confirm selection')).toBeDisabled();
  expect(screen.getByText('Dismiss')).toBeDisabled();
  await submitDecision(card, { kind: 'dismiss' });
  // An update that was already on its way, and another card's removal, do not reopen it.
  const { applyFrame } = useSessionStore.getState();
  act(() => { applyFrame({ kind: 'decision_card', card: { ...card, headline: 'Updated' } }); });
  act(() => { applyFrame({ kind: 'decision_card_removed', decision_id: 'other' }); });
  expect(screen.getByText('Confirm selection')).toBeDisabled();
  expect(dispatch).toHaveBeenCalledTimes(1);
  act(() => { applyFrame({ kind: 'decision_cards_reset' }); applyFrame({ kind: 'decision_cards_synced' }); });
  expect(useUiStore.getState().decisionDrafts).toEqual({});
});

it.each(['its card leaves', 'the viewer signs out'])('keeps nothing when %s before the answer is accepted', async event => {
  let accept!: (result: { accepted: true }) => void;
  useSessionStore.setState({ decisionCards: [card] });
  const response = submitDecision(card, { kind: 'dismiss' }, vi.fn(() => new Promise<{ accepted: true }>(resolve => { accept = resolve; })));
  if (event === 'its card leaves') {
    useSessionStore.getState().applyFrame({ kind: 'decision_card_removed', decision_id: 'd1' });
    // The request still owns the decision, so a failure could still be reported.
    expect(useUiStore.getState().decisionDrafts.d1?.pending).toBeTypeOf('symbol');
  } else useSessionStore.getState().handleSignedOut();
  accept({ accepted: true });
  await response;
  expect(useUiStore.getState().decisionDrafts).toEqual({});
});

it('leaves a decision answerable after Ask and after a failed answer', async () => {
  const dispatch = vi.fn().mockResolvedValueOnce({ accepted: true }).mockRejectedValueOnce(new Error('offline')).mockResolvedValue({ accepted: true });
  const checkin = { ...card, kind: 'review_checkin' as const };
  useSessionStore.setState({ dispatchAction: dispatch, decisionCards: [checkin] });
  render(<DecisionCardItem card={checkin} row={row} now={10} />);
  const send = async (button: string) => {
    fireEvent.change(screen.getByLabelText('Quick Reply'), { target: { value: 'Which one?' } });
    await act(async () => fireEvent.click(screen.getByText(button)));
  };
  await send('Ask (keep paused)');
  await send('Steer & resume');
  expect(screen.getByRole('alert')).toHaveTextContent('offline');
  await send('Steer & resume');
  expect(dispatch).toHaveBeenCalledTimes(3);
  expect(screen.getByLabelText('Quick Reply')).toBeDisabled();
});

// The daemon sends text with its escape sequences and bidirectional controls
// removed, but Markdown decodes numeric character references into new ones.
// The viewer also draws the review root as the daemon's escaped name.
it('draws no bidirectional or carriage-return control, written as a character reference, from Markdown', () => {
  const hostile: DecisionCard = {
    ...card, kind: 'review_checkin', review_round: 2,
    review_root: '/work/rev\u202eiew', review_root_name: '"rev\\u202eiew"',
    headline: 'Pick&#x202e;ed &#8238;one', recommendation: '`a`&#x202d;b',
    summary: 'Why&#x202E;now&#13;&#x0c;done [link](https://example.com "Ti&#x202e;tle") ![Al&#x202e;t](https://example.com/i.png)',
    options: [{ id: 'a', label: 'Left&#x2066;', consequence: 'Slow&#x200f;' }],
    evidence: [{ type: 'table', headers: ['H&#x61c;'], rows: [['C&#x202e;']], note: 'N&#x200e;' }],
    context_qa: [{ id: 'q', question: 'Why&#x202e;?', answer: 'A', citation: 'S' }],
  };
  render(<DecisionCardItem card={hostile} row={row} now={10} />);
  const text = document.body.textContent ?? '';
  expect(text).not.toMatch(/[\p{Bidi_Control}\r\f]/u);
  expect(text).toContain('Picked one');
  expect(text).toContain('Why' + 'now');
  expect(text).toContain('"rev\\u202eiew"');
  expect(document.querySelector('a[title]')?.getAttribute('title')).toBe('Title');
  expect(document.querySelector('img')?.getAttribute('alt')).toBe('Alt');
});

// A code block's language is decoded too, so it loses its controls; its code
// is never decoded, so it is drawn and copied exactly as written.
it('draws a code block language without decoded controls and keeps its code as written', async () => {
  const writeText = vi.fn().mockResolvedValue(undefined);
  vi.stubGlobal('navigator', { ...navigator, clipboard: { writeText } });
  const code = 'x\u202ey';
  render(<DecisionCardItem card={{ ...card, summary: '```go&#x202e;\n' + code + '\n```\n\n```&#x202e;\nz\n```' }} row={row} now={10} />);
  const languages = [...document.querySelectorAll('pre')].map(pre => pre.previousElementSibling?.querySelector('span')?.textContent);
  expect(languages).toEqual(['go', 'code']);
  expect(document.querySelector('pre code')?.textContent).toBe(code);
  fireEvent.click(screen.getAllByRole('button', { name: 'Copy code' })[0]);
  await waitFor(() => expect(writeText).toHaveBeenCalledWith(code));
});

it('shows image titles, captions and the copy status for each referenced artifact', () => {
  const images: DecisionCard = {
    ...card,
    evidence: [
      { type: 'image', title: 'Results', label: 'Chart', path: 'chart.png', artifact_id: 'chart' },
      { type: 'image', path: 'C:\\plots\\detail.png', artifact_id: 'detail' },
      { type: 'image_pair', title: 'Comparison',
        left: { label: 'Before', path: 'a.png', artifact_id: 'a' },
        right: { label: 'After', path: 'b.png', artifact_id: 'b' } },
    ],
    artifacts: [
      { artifact_id: 'b', status: 'failed', error: 'File missing' },
      { artifact_id: 'a', status: 'ready' },
      { artifact_id: 'chart', status: 'pending' },
      { artifact_id: 'detail', status: 'failed' },
    ],
  };
  const view = render(<DecisionCardItem card={images} row={row} now={10} />);
  expect(screen.getByRole('heading', { name: 'Results' })).toBeInTheDocument();
  expect(screen.getByRole('heading', { name: 'Comparison' })).toBeInTheDocument();
  for (const [name, status] of [
    ['Chart', 'Copying image…'], ['detail.png', 'Image could not be copied'],
    ['Before', 'Image ready'], ['After', 'Image could not be copied: File missing'],
  ]) {
    expect(screen.getByText(name).nextElementSibling).toHaveTextContent(status);
  }
  expect(screen.getAllByRole('img')).toEqual([screen.getByAltText('Before')]);
  expect(screen.getByAltText('Before')).toHaveAttribute('src', '/api/v1/sessions/s1/decisions/d1/artifacts/a');

  // jsdom lacks native dialog methods. Escape fires cancel in the browser.
  Object.defineProperties(HTMLDialogElement.prototype, {
    showModal: { configurable: true, value(this: HTMLDialogElement) { this.open = true; } },
    close: { configurable: true, value(this: HTMLDialogElement) { this.open = false; } },
  });
  try {
    const ready: DecisionCard = { ...images, artifacts: ['a', 'b', 'detail'].map(artifact_id => ({ artifact_id, status: 'ready' })) };
    view.rerender(<DecisionCardItem card={ready} row={row} now={10} />);
    expect(screen.getByAltText('detail.png')).toBeInTheDocument();
    expect(screen.getByAltText('Before').closest('section')?.querySelector('.sm\\:grid-cols-2 img[alt="After"]')).toBeTruthy();

    // An image opened from a card changes neither the route nor history, on
    // Priority or inside a conversation.
    for (const conversation of [false, true]) {
      view.rerender(<DecisionCardItem card={ready} row={row} now={10} conversation={conversation} />);
      act(() => useUiStore.getState().navigate(conversation ? { name: 'conversation', sessionId: 's1' } : { name: 'priority' }));
      const [hash, length] = [location.hash, history.length];
      fireEvent.click(screen.getByAltText('Before'));
      expect(screen.getByRole('dialog')).toHaveAccessibleName('Before');
      fireEvent.click(screen.getByRole('button', { name: 'Actual size' }));
      fireEvent.click(screen.getByRole('dialog').querySelector('button')!);
      expect(screen.getByRole('dialog')).toHaveAccessibleName('After');
      expect(screen.getByRole('button', { name: 'Fit to window' })).toBeInTheDocument();
      fireEvent(screen.getByRole('dialog'), new Event('cancel'));
      expect(screen.queryByRole('dialog')).toBeNull();
      expect([location.hash, history.length]).toEqual([hash, length]);
    }

    // A link to an image opens it on Priority at its zoom, keeps it across
    // sign-in, and closes to Priority without adding history.
    view.rerender(<DecisionCardItem card={ready} row={row} now={10} />);
    act(() => {
      location.hash = '#priority/decision:d1/b/100';
      syncRouteFromLocation();
      useSessionStore.getState().handleSignedOut();
    });
    expect(useUiStore.getState()).toMatchObject({ priorityTab: 'notifications', pendingDecisionId: 'd1' });
    expect(screen.getByRole('dialog')).toHaveAccessibleName('After');
    const length = history.length;
    fireEvent.click(screen.getByRole('button', { name: 'Fit to window' }));
    expect(location.hash).toBe('#priority/decision:d1/b/fit');
    fireEvent.click(screen.getByRole('dialog').querySelector('button')!);
    expect(location.hash).toBe('#priority/decision:d1/a/fit');
    fireEvent.click(screen.getByRole('button', { name: 'Close' }));
    expect(screen.queryByRole('dialog')).toBeNull();
    expect([location.hash, history.length]).toEqual(['#priority', length]);

    // A card inside a conversation ignores a Priority link.
    act(() => {
      location.hash = '#priority/decision:d1/b/100';
      syncRouteFromLocation();
    });
    view.rerender(<DecisionCardItem card={ready} row={row} now={10} conversation />);
    expect(screen.queryByRole('dialog')).toBeNull();
  } finally {
    view.unmount();
    Reflect.deleteProperty(HTMLDialogElement.prototype, 'showModal');
    Reflect.deleteProperty(HTMLDialogElement.prototype, 'close');
  }
});

it('reports a failed image load and loads the image again on Retry', () => {
  const pair: DecisionCard = {
    ...card,
    evidence: [{ type: 'image_pair',
      left: { label: 'Old chart', path: 'a.png', artifact_id: 'a' },
      right: { label: 'New chart', path: 'b.png', artifact_id: 'b' } }],
    artifacts: [{ artifact_id: 'a', status: 'ready' }, { artifact_id: 'b', status: 'ready' }],
  };
  Object.defineProperties(HTMLDialogElement.prototype, {
    showModal: { configurable: true, value(this: HTMLDialogElement) { this.open = true; } },
    close: { configurable: true, value(this: HTMLDialogElement) { this.open = false; } },
  });
  try {
    useUiStore.getState().navigate({ name: 'priority' }, { replace: true });
    render(<DecisionCardItem card={pair} row={row} now={10} />);
    fireEvent.error(screen.getByAltText('Old chart'));
    expect(screen.queryByAltText('Old chart')).toBeNull();
    expect(screen.getByText('Old chart').nextElementSibling).toHaveTextContent('Image could not be loaded');
    expect(screen.getByText('New chart').nextElementSibling).toHaveTextContent('Image ready');
    expect(screen.getAllByText('Image ready')).toHaveLength(1);
    fireEvent.click(screen.getByRole('button', { name: 'Retry' }));
    expect(screen.getByAltText('Old chart')).toBeInTheDocument();
    expect(screen.getAllByText('Image ready')).toHaveLength(2);

    // In the lightbox the failure belongs to the image shown: Retry loads it
    // again, and the other image of the pair starts without it.
    // Thumbnails load as they near the viewport; an opened image at once.
    expect(screen.getByAltText('Old chart')).toHaveAttribute('loading', 'lazy');
    fireEvent.click(screen.getByAltText('Old chart'));
    const dialog = screen.getByRole('dialog');
    expect(within(dialog).getByAltText('Old chart')).not.toHaveAttribute('loading');
    // Arrow keys pan an actual-size image only once its scroll area can take focus.
    expect(within(dialog).getByAltText('Old chart').parentElement!.tabIndex).toBe(0);
    fireEvent.error(within(dialog).getByAltText('Old chart'));
    expect(within(dialog).queryByAltText('Old chart')).toBeNull();
    expect(within(dialog).getByText('Image could not be loaded')).toBeInTheDocument();
    fireEvent.click(within(dialog).getByRole('button', { name: 'Retry' }));
    expect(within(dialog).getByAltText('Old chart')).toBeInTheDocument();
    fireEvent.error(within(dialog).getByAltText('Old chart'));
    fireEvent.click(within(dialog).getByRole('button', { name: 'New chart' }));
    expect(within(dialog).getByAltText('New chart')).toBeInTheDocument();
    expect(within(dialog).queryByText('Image could not be loaded')).toBeNull();
    expect(screen.getAllByText('Image ready')).toHaveLength(2);
  } finally {
    cleanup();
    Reflect.deleteProperty(HTMLDialogElement.prototype, 'showModal');
    Reflect.deleteProperty(HTMLDialogElement.prototype, 'close');
  }
});

function openImageLink() {
  useUiStore.getState().navigate({ name: 'priority', image: { decisionId: 'd1', artifactId: 'chart', natural: false } });
  useSessionStore.getState().applySnapshot(snapshot([row]));
  useSessionStore.setState({ auth: 'signed_in' });
  useSessionStore.getState().applyFrame({ kind: 'decision_cards_reset' });
  render(<NotificationsView />);
  expect(location.hash).toBe('#priority/decision:d1/chart/fit');
  expect(useUiStore.getState().toasts).toEqual([]);
}

it('waits for the card feed before replacing an expired image link without adding history', () => {
  openImageLink();
  const length = history.length;
  act(() => { useSessionStore.getState().applyFrame({ kind: 'decision_cards_synced' }); });
  expect(useUiStore.getState().toasts.map(toast => toast.text)).toEqual(['This image is no longer available']);
  expect(useUiStore.getState().pendingDecisionId).toBeNull();
  expect(location.hash).toBe('#priority');
  expect(history.length).toBe(length);
});

it('keeps the image link while the copy is pending and when it becomes ready', () => {
  openImageLink();
  const { applyFrame } = useSessionStore.getState();
  for (const status of ['pending', 'ready'] as const) {
    act(() => {
      applyFrame({ kind: 'decision_card', card: { ...card, artifacts: [{ artifact_id: 'chart', status }] } });
      if (status === 'pending') applyFrame({ kind: 'decision_cards_synced' });
    });
    expect(location.hash).toBe('#priority/decision:d1/chart/fit');
    expect(useUiStore.getState().toasts).toEqual([]);
  }
});
