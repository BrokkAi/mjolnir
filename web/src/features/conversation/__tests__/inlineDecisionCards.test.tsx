import { act, cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { DecisionCard } from '../../../api/types';
import { emptyTranscript, useTranscriptStore } from '../../../stores/useTranscriptStore';
import { useSessionStore } from '../../../stores/useSessionStore';
import { useUiStore } from '../../../stores/useUiStore';
import { entry, jsonResponse, liveRow, mockFetch, snapshot } from '../../../test-utils';
import ConversationView from '../ConversationView';

/** Open Decision Cards live inside their own session's transcript. */

const card: DecisionCard = {
  decision_id: 'd1', session_id: 's1', status: 'open', created_at_ms: 10, updated_at_ms: 10,
  headline: 'Choose direction', options: [{ id: 'a', label: 'Alpha', recommended: true }],
  context_qa: [{ id: 'q', question: 'Why?', answer: 'Because' }],
};

let observed: Element[] = [];
let reportVisibility: (visible: Record<string, boolean>) => void = () => {};

class FakeIntersectionObserver {
  private readonly callback: IntersectionObserverCallback;
  private readonly elements = new Set<Element>();
  constructor(callback: IntersectionObserverCallback) {
    this.callback = callback;
    reportVisibility = visible => {
      const records = [...this.elements].map(target => ({
        target,
        isIntersecting: visible[(target as HTMLElement).dataset.decisionId ?? ''] ?? false,
      }));
      act(() => this.callback(records as IntersectionObserverEntry[], this as unknown as IntersectionObserver));
    };
  }
  observe(element: Element) { this.elements.add(element); observed.push(element); }
  unobserve(element: Element) { this.elements.delete(element); }
  disconnect() { this.elements.clear(); }
}

function seed(entries: ReturnType<typeof entry>[], cards: DecisionCard[], rowOverrides = {}) {
  useSessionStore.getState().applySnapshot({ ...snapshot([liveRow('s1', { title: 'Build the thing', ...rowOverrides })]), decision_cards: cards });
  useTranscriptStore.setState({
    entries: {
      s1: {
        ...emptyTranscript('s1'),
        hasLoaded: true,
        latestSeq: entries.length,
        orderedIds: entries.map(e => `ordinal:${e.id}`),
        entriesById: Object.fromEntries(entries.map(e => [`ordinal:${e.id}`, e])),
      },
    },
    order: ['s1'],
    activeId: 's1',
  });
}

const proposeRow = (id: number, decisionId: string) =>
  entry(id, { role: 'tool', label: 'propose_decision', lines: [`propose ${decisionId}`], decision_id: decisionId });

beforeEach(() => {
  observed = [];
  vi.stubGlobal('IntersectionObserver', FakeIntersectionObserver);
  useSessionStore.getState().handleSignedOut();
  useTranscriptStore.getState().clearAll();
  useUiStore.setState({ route: { name: 'conversation', sessionId: 's1' }, layers: [], decisionDrafts: {}, elicitationSubmissions: {} });
  mockFetch({ '/api/v1/sessions/s1/client-state': () => jsonResponse({ draft: '', through_event_ordinal: 0 }) });
});

afterEach(() => {
  cleanup();
  useSessionStore.getState().handleSignedOut();
  useTranscriptStore.getState().clearAll();
  vi.unstubAllGlobals();
});

describe('inline Decision Cards', () => {
  it('anchors a card directly after the propose_decision row that created it', () => {
    seed([entry(1), proposeRow(2, 'd1'), entry(3)], [card]);
    render(<ConversationView sessionId="s1" />);
    const rows = screen.getByTestId('transcript-rows');
    const children = [...rows.children];
    const index = children.findIndex(child => child.getAttribute('data-testid') === 'inline-decision-card');
    expect(children[index - 1]).toHaveTextContent('propose_decision');
    expect(children[index + 1]).toHaveTextContent('line 3');
    expect(within(children[index] as HTMLElement).getByText('Choose direction')).toBeInTheDocument();
    // Embedded: no workspace or session identity, no Open Session.
    expect(screen.queryByText('Open Session ↗')).not.toBeInTheDocument();
    expect(screen.queryByText('Build the thing', { selector: 'span' })).not.toBeInTheDocument();
  });

  it('falls back to the bottom for unanchored cards and renders each card exactly once', () => {
    const checkin: DecisionCard = { ...card, decision_id: 'c1', kind: 'review_checkin', headline: 'Round 3', created_at_ms: 20 };
    seed([proposeRow(1, 'd1'), proposeRow(2, 'd1'), entry(3)], [checkin, card]);
    render(<ConversationView sessionId="s1" />);
    const wrappers = screen.getAllByTestId('inline-decision-card');
    expect(wrappers.map(w => w.getAttribute('data-decision-id'))).toEqual(['d1', 'c1']);
    expect(screen.getAllByText('Choose direction')).toHaveLength(1);
    const rows = [...screen.getByTestId('transcript-rows').children];
    // d1 follows its first row; the check-in has no row and closes the list.
    expect(rows[1]).toBe(wrappers[0]);
    expect(rows[rows.length - 1]).toBe(wrappers[1]);
  });

  it('shares draft state with Priority, dispatches respond-decision and disappears when the stream drops it', async () => {
    const dispatch = vi.fn().mockResolvedValue({ accepted: true });
    seed([proposeRow(1, 'd1')], [card]);
    useSessionStore.setState({ dispatchAction: dispatch });
    render(<ConversationView sessionId="s1" />);
    fireEvent.click(screen.getByText(/1\. Alpha/));
    expect(useUiStore.getState().decisionDrafts.d1?.selected).toBe('a');
    fireEvent.click(screen.getByText('Confirm selection'));
    await waitFor(() => expect(dispatch).toHaveBeenCalledWith({ action: 'respond-decision', session_id: 's1', decision_id: 'd1', kind: 'option', option_id: 'a' }));
    act(() => { useSessionStore.getState().applyFrame({ kind: 'decision_card_removed', decision_id: 'd1' }); });
    expect(screen.queryByTestId('inline-decision-card')).not.toBeInTheDocument();
  });

  it('shows the card of a muted session and suppresses the empty-feed notice', () => {
    seed([], [card], { notifications_ignored: true });
    render(<ConversationView sessionId="s1" />);
    expect(screen.getByText('Choose direction')).toBeInTheDocument();
    expect(screen.queryByText(/No messages yet/)).not.toBeInTheDocument();
  });

  it('ignores cards of other sessions and resolved cards', () => {
    seed([entry(1)], [{ ...card, session_id: 's2' }, { ...card, decision_id: 'd9', status: 'answered' as DecisionCard['status'] }]);
    render(<ConversationView sessionId="s1" />);
    expect(screen.queryByTestId('inline-decision-card')).not.toBeInTheDocument();
  });

  it('offers a jump pill only once the observer reports every card off screen, and jumps without scrollIntoView', () => {
    const scrollIntoView = vi.fn();
    Element.prototype.scrollIntoView = scrollIntoView;
    seed([entry(1), proposeRow(2, 'd1')], [card]);
    render(<ConversationView sessionId="s1" />);
    // Nothing reported yet: no flash on mount.
    expect(screen.queryByTestId('jump-to-decision')).not.toBeInTheDocument();
    expect(observed.length).toBeGreaterThan(0);

    reportVisibility({ d1: true });
    expect(screen.queryByTestId('jump-to-decision')).not.toBeInTheDocument();

    reportVisibility({ d1: false });
    const pill = screen.getByTestId('jump-to-decision');
    expect(pill).toHaveTextContent('1 decision waiting · Jump');

    const scroller = screen.getByTestId('conversation-scroll');
    const wrapper = screen.getByTestId('inline-decision-card');
    scroller.getBoundingClientRect = () => ({ top: 0 }) as DOMRect;
    wrapper.getBoundingClientRect = () => ({ top: 416 }) as DOMRect;
    scroller.scrollTop = 100;
    fireEvent.click(pill);
    expect(scroller.scrollTop).toBe(500);
    expect(scrollIntoView).not.toHaveBeenCalled();
    expect(document.activeElement).toBe(wrapper.querySelector('article'));
    delete (Element.prototype as { scrollIntoView?: unknown }).scrollIntoView;
  });

  it('pluralises the jump pill for several cards', () => {
    seed([entry(1)], [card, { ...card, decision_id: 'd2', created_at_ms: 11 }]);
    render(<ConversationView sessionId="s1" />);
    reportVisibility({});
    expect(screen.getByTestId('jump-to-decision')).toHaveTextContent('2 decisions waiting · Jump');
  });

  it('shows open Decision Cards even when the initial transcript fetch failed or is blocked', () => {
    useSessionStore.getState().applySnapshot({
      ...snapshot([liveRow('s1', { title: 'Suspended session', lifecycle: 'suspended' })]),
      decision_cards: [{ ...card, suspended: true }],
    });
    useTranscriptStore.setState({
      entries: {
        s1: {
          ...emptyTranscript('s1'),
          hasLoaded: false,
          blocked: 'unavailable',
          error: 'Transcript temporarily unavailable',
        },
      },
      order: ['s1'],
      activeId: 's1',
    });
    render(<ConversationView sessionId="s1" />);
    expect(screen.getByText('Transcript temporarily unavailable')).toBeInTheDocument();
    expect(screen.getByText('Choose direction')).toBeInTheDocument();
    expect(screen.getByRole('button', { name: 'Resume' })).toBeInTheDocument();
  });

  it('sends a suspended card to Resume without the Priority back-route', () => {
    seed([entry(1)], [{ ...card, suspended: true }]);
    render(<ConversationView sessionId="s1" />);
    fireEvent.click(screen.getByRole('button', { name: 'Resume' }));
    const route = useUiStore.getState().route;
    expect(route).toMatchObject({ name: 'resume', sessionId: 's1' });
    expect(route).not.toHaveProperty('from');
  });

  it('preserves open Q&A disclosures and Quick Reply focus when the propose_decision anchor arrives late', () => {
    seed([entry(1), entry(3)], [card]);
    render(<ConversationView sessionId="s1" />);
    fireEvent.click(screen.getByText(/\? 1 Why/));
    expect(screen.getByText('Because')).toBeInTheDocument();
    const input = screen.getByLabelText('Quick Reply');
    input.focus();
    expect(document.activeElement).toBe(input);

    // The completed propose_decision tool row arrives between entry 1 and entry 3.
    act(() => {
      const nextEntries = [entry(1), proposeRow(2, 'd1'), entry(3)];
      useTranscriptStore.setState(state => ({
        ...state,
        entries: {
          ...state.entries,
          s1: {
            ...state.entries.s1,
            latestSeq: 3,
            orderedIds: nextEntries.map(e => `ordinal:${e.id}`),
            entriesById: Object.fromEntries(nextEntries.map(e => [`ordinal:${e.id}`, e])),
          },
        },
      }));
    });

    const rows = [...screen.getByTestId('transcript-rows').children];
    const index = rows.findIndex(child => child.getAttribute('data-testid') === 'inline-decision-card');
    expect(rows[index - 1]).toHaveTextContent('propose_decision');
    expect(rows[index + 1]).toHaveTextContent('line 3');
    expect(screen.getByText('Because')).toBeInTheDocument();
    expect(screen.getByLabelText('Quick Reply')).toBe(input);
    expect(document.activeElement).toBe(input);
  });

  it('scrolls the focused Quick Reply back into view when late anchoring moves the card off screen', () => {
    seed([entry(1), entry(3)], [card]);
    render(<ConversationView sessionId="s1" />);
    const scroller = screen.getByTestId('conversation-scroll');
    const input = screen.getByLabelText('Quick Reply');
    input.focus();
    scroller.scrollTop = 900;
    scroller.getBoundingClientRect = () => ({ top: 0, bottom: 500, height: 500 }) as DOMRect;
    // Simulate late anchoring pushing the focused input above the viewport.
    input.getBoundingClientRect = () => ({ top: -384, bottom: -344, height: 40 }) as DOMRect;

    act(() => {
      const nextEntries = [entry(1), proposeRow(2, 'd1'), entry(3)];
      useTranscriptStore.setState(state => ({
        ...state,
        entries: {
          ...state.entries,
          s1: {
            ...state.entries.s1,
            latestSeq: 3,
            orderedIds: nextEntries.map(e => `ordinal:${e.id}`),
            entriesById: Object.fromEntries(nextEntries.map(e => [`ordinal:${e.id}`, e])),
          },
        },
      }));
    });

    expect(scroller.scrollTop).toBe(500);
    expect(document.activeElement).toBe(input);
  });

  it('releases follow before a Context Q&A answer opens', () => {
    seed([entry(1)], [card]);
    render(<ConversationView sessionId="s1" />);
    const scroller = screen.getByTestId('conversation-scroll');
    Object.defineProperty(scroller, 'scrollHeight', { configurable: true, get: () => 1000 });
    Object.defineProperty(scroller, 'clientHeight', { configurable: true, get: () => 500 });
    expect(screen.queryByTestId('jump-to-bottom')).not.toBeInTheDocument();
    fireEvent.click(screen.getByText(/\? 1 Why/));
    expect(screen.getByText('Because')).toBeInTheDocument();
    expect(screen.getByTestId('jump-to-bottom')).toBeInTheDocument();
  });
});
