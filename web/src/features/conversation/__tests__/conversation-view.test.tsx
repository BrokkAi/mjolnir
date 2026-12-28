import { act, cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { emptyTranscript, useTranscriptStore } from '../../../stores/useTranscriptStore';
import { refreshSessionDetail, selectDetailLoading, selectSessionRow, retainSessionDetail, useSessionStore } from '../../../stores/useSessionStore';
import { useConversationRoute } from '../../../components/shell/useConversationRoute';
import { useUiStore } from '../../../stores/useUiStore';
import { cursor, entry, jsonResponse, liveRow, mockFetch, snapshot } from '../../../test-utils';
import ConversationView from '../ConversationView';

/**
 * The view reads transcript state; the shell's route hook owns opening and
 * closing the conversation. This smoke test pins that division so a future
 * change cannot start a second fetch or close the conversation on unmount.
 */

beforeEach(() => {
  useSessionStore.getState().handleSignedOut();
  useSessionStore.setState({ auth: 'signed_in' });
  useTranscriptStore.getState().clearAll();
  useSessionStore.getState().applySnapshot(snapshot([liveRow('s1', { title: 'Build the thing' })]));
  useTranscriptStore.setState({
    entries: {
      s1: {
        ...emptyTranscript('s1'),
        hasLoaded: true,
        latestSeq: 1,
        orderedIds: ['ordinal:1'],
        entriesById: { 'ordinal:1': entry(1, { lines: ['Hello from the agent'] }) },
      },
    },
    order: ['s1'],
    activeId: 's1',
  });
});

afterEach(() => {
  cleanup();
  useSessionStore.getState().handleSignedOut();
  useTranscriptStore.getState().clearAll();
  vi.unstubAllGlobals();
});

describe('ConversationView', () => {
  it.each([true, false])('mounts the request above the composer on desktop=%s', async desktop => {
    vi.stubGlobal('matchMedia', vi.fn().mockImplementation((query: string) => ({ matches: desktop && query.includes('min-width: 640px'), media: query, addEventListener: vi.fn(), removeEventListener: vi.fn(), addListener: vi.fn(), removeListener: vi.fn() })));
    const row = liveRow('s1', { pending_elicitations: [{ id: 'q1', message: 'Choose now', fields: [{ id: 'answer', title: 'Answer', kind: 'text', required: false }] }] });
    useSessionStore.getState().applySnapshot(snapshot([row]));
    mockFetch({ '/api/v1/sessions/s1/client-state': () => jsonResponse({ draft: '', through_event_ordinal: 0 }) });
    render(<ConversationView sessionId="s1" />);
    const card = screen.getByTestId('elicitation-inline-card');
    expect(card.compareDocumentPosition(screen.getByTestId('composer')) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    expect(card).toHaveTextContent('Choose now');
  });

  it('keeps historical sub-agents accessible and badges only working children', () => {
    mockFetch({ '/api/v1/sessions/s1/client-state': () => jsonResponse({ draft: '', through_event_ordinal: 0 }) });
    const row = liveRow('s1', { subagent_session_ids: ['c1'] });
    useSessionStore.getState().applySnapshot(snapshot([row]));
    render(<ConversationView sessionId="s1" />);
    const idle = screen.getAllByRole('button', { name: 'Sub-agents and reviewers' });
    expect(idle.length).toBeGreaterThan(0);
    expect(idle[0].querySelector('span')).toBeNull();
    act(() => useSessionStore.setState(state => ({ sessionsById: { ...state.sessionsById, s1: { ...row, verdict: { ...row.verdict, working_children: 2 } } } })));
    expect(screen.getAllByRole('button', { name: 'Sub-agents and reviewers, 2 active' })[0]).toHaveTextContent('2');
    act(() => useSessionStore.setState(state => ({ sessionsById: { ...state.sessionsById, s1: { ...row, detail: false, queued_prompt_count: 0, pending_elicitation_count: 0, pending_elicitation_ids: [], subagent_session_ids: [], reviewer_session_ids: [], verdict: { ...row.verdict, working_children: 2 } } } })));
    expect(screen.getAllByRole('button', { name: 'Sub-agents and reviewers, 2 active' })[0]).toHaveTextContent('2');
  });

  it('renders the single-scrollport conversation without opening or closing it', () => {
    const fetchMock = mockFetch({
      '/api/v1/sessions/s1/client-state': () =>
        jsonResponse({ draft: '', through_event_ordinal: 0 }),
    });

    const { unmount } = render(
      <ConversationView sessionId="s1" subagentParentId={undefined} />,
    );

    expect(screen.getByTestId('conversation-view')).toHaveClass('overflow-hidden');
    expect(screen.getByTestId('conversation-scroll')).toBeInTheDocument();
    expect(screen.getByText('Hello from the agent')).toBeInTheDocument();
    expect(screen.getByRole('heading', { level: 2 })).toHaveTextContent('Build the thing');
    expect(screen.getByTestId('composer')).toBeInTheDocument();

    // No conversation fetch: the shell already opened this transcript.
    expect(fetchMock.urls().filter(url => url.includes('/api/v1/conversations/'))).toHaveLength(0);

    unmount();
    expect(useTranscriptStore.getState().activeId).toBe('s1');
  });

  it('keeps the transcript and composer available when an idle session parks', () => {
    mockFetch({ '/api/v1/sessions/s1/client-state': () => jsonResponse({ draft: '', through_event_ordinal: 0 }) });
    render(<ConversationView sessionId="s1" />);
    act(() => useSessionStore.getState().applySnapshot(snapshot([liveRow('s1', { state: 'parked' })])));
    expect(screen.getByText('Hello from the agent')).toBeInTheDocument();
    expect(screen.getByText('Parked')).toBeInTheDocument();
    expect(screen.getByPlaceholderText('Send a message to wake this session…')).toBeEnabled();
    expect(screen.queryByRole('button', { name: 'Resume' })).toBeNull();
    act(() => useSessionStore.getState().applySnapshot(snapshot([liveRow('s1', { waking: true })])));
    expect(screen.getByText('Waking…')).toBeInTheDocument();
    const idle = liveRow('s1');
    idle.verdict.waiting_for = 'CI results';
    act(() => useSessionStore.getState().applySnapshot(snapshot([idle])));
    expect(screen.getByText('Waiting for: CI results')).toBeInTheDocument();
    expect(screen.getByPlaceholderText('Message the agent…')).toBeEnabled();
  });

  it('shows a stopped session\u2019s stored history with a read-only notice instead of a composer', () => {
    const row = liveRow('c1', { title: 'Stopped child', lifecycle: 'suspended' });
    useSessionStore.getState().applySnapshot(
      snapshot([
        { ...row, capabilities: { ...row.capabilities, open: false, read_history: true, resume: false } },
      ]),
    );
    useTranscriptStore.setState({
      entries: {
        c1: {
          ...emptyTranscript('c1'),
          hasLoaded: true,
          hasMoreHistory: false,
          olderItems: [{ stable_id: 'user:1', position: 1, role: 'user', text: 'stored question' }],
        },
      },
      order: ['c1'],
      activeId: 'c1',
    });
    mockFetch({});

    render(<ConversationView sessionId="c1" />);

    expect(screen.getByText('stored question')).toBeInTheDocument();
    expect(screen.queryByText(/No messages yet/)).not.toBeInTheDocument();
    expect(screen.queryByTestId('composer')).not.toBeInTheDocument();
    expect(screen.getByText(/stored history is shown read-only/)).toBeInTheDocument();
  });

  it('opens the full detail of a trimmed history row on demand', async () => {
    const row = liveRow('c1', { title: 'Stopped child', lifecycle: 'suspended' });
    useSessionStore.getState().applySnapshot(
      snapshot([
        { ...row, capabilities: { ...row.capabilities, open: false, read_history: true, resume: false } },
      ]),
    );
    useTranscriptStore.setState({
      entries: {
        c1: {
          ...emptyTranscript('c1'),
          hasLoaded: true,
          hasMoreHistory: false,
          olderItems: [
            {
              stable_id: 'tool:7',
              position: 1,
              role: 'tool',
              label: 'Run tests',
              text: 'summary only',
              tool_detail_trimmed: true,
            },
          ],
        },
      },
      order: ['c1'],
      activeId: 'c1',
    });
    const fetchMock = mockFetch({
      '/api/v1/sessions/c1/items/tool%3A7/detail': () =>
        jsonResponse({
          status: 'full',
          stable_id: 'tool:7',
          entry: { tool_input: { command: 'cargo test' }, tool_content: [] },
          body: { kind: 'system', text: '' },
          call: {},
          diffs: [],
          terminal_outputs: [{ terminal_id: 't1', output: 'full history output' }],
        }),
    });

    render(<ConversationView sessionId="c1" />);
    expect(fetchMock.calls.filter(call => call.url.includes('/detail'))).toHaveLength(0);

    fireEvent.click(screen.getByRole('button', { name: 'Full detail' }));

    await waitFor(() => expect(screen.getByText('full history output')).toBeInTheDocument());
    expect(screen.getByText(/"command": "cargo test"/)).toBeInTheDocument();
    expect(fetchMock.calls.filter(call => call.url.includes('/detail'))).toHaveLength(1);
    fireEvent.click(screen.getByRole('button', { name: 'Hide detail' }));
    expect(screen.queryByText('full history output')).not.toBeInTheDocument();
  });

  it('opens an earlier message receipt to reveal its Markdown body', () => {
    useTranscriptStore.setState(state => ({
      entries: { ...state.entries, s1: {
        ...state.entries.s1,
        olderItems: [{ stable_id: 'message:1', position: 0, role: 'Message', label: 'From child', text: '**history body**', recorded_at_ms: 1700000000000 }],
      } },
    }));
    mockFetch({ '/api/v1/sessions/s1/client-state': () => jsonResponse({ draft: '', through_event_ordinal: 0 }) });
    render(<ConversationView sessionId="s1" />);
    const button = screen.getByRole('button', { name: /From child/ });
    expect(button).toHaveAttribute('aria-expanded', 'false');
    expect(screen.queryByText('history body')).not.toBeInTheDocument();
    fireEvent.click(button);
    expect(button).toHaveAttribute('aria-expanded', 'true');
    expect(screen.getByText('history body').tagName).toBe('STRONG');
    fireEvent.click(button);
    expect(screen.queryByText('history body')).not.toBeInTheDocument();
  });

  it('keeps the cached rows visible and shows an error banner with Retry when a later fetch failed', async () => {
    let failDetail: (() => void) | undefined;
    const fetchMock = mockFetch({
      '/api/v1/sessions/s1/client-state': () => jsonResponse({ draft: '', through_event_ordinal: 0 }),
      '/api/v1/conversations/s1': () => jsonResponse({ latest_seq: 1, entries: [] }),
      '/api/v1/sessions/s1/row': () => new Promise<Response>(resolve => {
        failDetail = () => resolve(jsonResponse({ error: 'detail down' }, { status: 500 }));
      }),
    });
    useTranscriptStore.setState(state => ({
      entries: { ...state.entries, s1: { ...state.entries.s1, error: 'network down' } },
    }));

    render(<ConversationView sessionId="s1" subagentParentId={undefined} />);

    expect(screen.getByText('Hello from the agent')).toBeInTheDocument();
    expect(screen.getByRole('alert')).toHaveTextContent('network down');
    fireEvent.click(screen.getByRole('button', { name: 'Retry' }));
    expect(fetchMock.urls().some(url => url.startsWith('/api/v1/conversations/s1'))).toBe(true);
    // The transcript recovers but the detail read fails: the full row stays on screen, so the
    // failure is reported, once even though a second refresh joined the same read.
    await waitFor(() => expect(screen.queryByRole('alert')).not.toBeInTheDocument());
    await waitFor(() => expect(failDetail).toBeDefined());
    refreshSessionDetail('s1');
    act(() => failDetail?.());
    await waitFor(() => expect(screen.getByRole('alert')).toHaveTextContent('detail down'));
    await waitFor(() => expect(useUiStore.getState().toasts.map(toast => toast.text)).toEqual(['Could not refresh: detail down']));
    await act(async () => { await new Promise(resolve => setTimeout(resolve, 20)); });
    expect(useUiStore.getState().toasts).toHaveLength(1);
    expect(screen.getByText('Hello from the agent')).toBeInTheDocument();
  });

  it('shows a detail re-read failure over a full row, combining it with a transcript error under one Retry', async () => {
    const fetchMock = mockFetch({
      '/api/v1/sessions/s1/client-state': () => jsonResponse({ draft: '', through_event_ordinal: 0 }),
      '/api/v1/sessions/s1/row': () => jsonResponse({ row: liveRow('s1', { title: 'Build the thing' }) }),
      '/api/v1/conversations/s1': () => jsonResponse({ latest_seq: 1, entries: [] }),
    });
    useSessionStore.setState(state => ({
      details: { ...state.details, s1: { epoch: 1, error: 'detail read failed' } },
    }));
    useTranscriptStore.setState(state => ({
      entries: { ...state.entries, s1: { ...state.entries.s1, error: 'transcript down' } },
    }));

    render(<ConversationView sessionId="s1" />);
    const alerts = screen.getAllByRole('alert');
    expect(alerts).toHaveLength(1);
    expect(alerts[0]).toHaveTextContent('detail read failed');
    expect(alerts[0]).toHaveTextContent('transcript down');
    expect(screen.getAllByRole('button', { name: 'Retry' })).toHaveLength(1);
    expect(screen.getByText('Hello from the agent')).toBeInTheDocument();

    fireEvent.click(screen.getByRole('button', { name: 'Retry' }));
    await waitFor(() => expect(fetchMock.urls()).toContain('/api/v1/sessions/s1/row'));
    await waitFor(() => expect(useSessionStore.getState().details['s1']?.error).toBeUndefined());
  });

  it('shows a detail-only re-read failure over a full row with its own Retry', async () => {
    const fetchMock = mockFetch({
      '/api/v1/sessions/s1/client-state': () => jsonResponse({ draft: '', through_event_ordinal: 0 }),
      '/api/v1/sessions/s1/row': () => jsonResponse({ row: liveRow('s1', { title: 'Build the thing' }) }),
      '/api/v1/conversations/s1': () => jsonResponse({ latest_seq: 1, entries: [] }),
    });
    useSessionStore.setState(state => ({
      details: { ...state.details, s1: { epoch: 1, error: 'detail read failed' } },
    }));
    render(<ConversationView sessionId="s1" />);
    expect(screen.getByRole('alert')).toHaveTextContent('detail read failed');
    expect(screen.getAllByRole('button', { name: 'Retry' })).toHaveLength(1);
    expect(screen.getByText('Hello from the agent')).toBeInTheDocument();
    fireEvent.click(screen.getByRole('button', { name: 'Retry' }));
    await waitFor(() => expect(fetchMock.urls()).toContain('/api/v1/sessions/s1/row'));
    await waitFor(() => expect(screen.queryByRole('alert')).not.toBeInTheDocument());
  });

  it('shows a missing-session detail error over a row the stream still holds live and Retry clears it', async () => {
    const fetchMock = mockFetch({
      '/api/v1/sessions/s1/client-state': () => jsonResponse({ draft: '', through_event_ordinal: 0 }),
      '/api/v1/sessions/s1/row': () => jsonResponse({ row: liveRow('s1', { title: 'Build the thing' }) }),
      '/api/v1/conversations/s1': () => jsonResponse({ latest_seq: 1, entries: [] }),
    });
    useSessionStore.setState({ missingSessions: { s1: true } });
    render(<ConversationView sessionId="s1" />);
    expect(screen.getByRole('alert')).toHaveTextContent('This session no longer exists.');
    expect(screen.getByText('Hello from the agent')).toBeInTheDocument();
    fireEvent.click(screen.getByRole('button', { name: 'Retry' }));
    await waitFor(() => expect(fetchMock.urls()).toContain('/api/v1/sessions/s1/row'));
    await waitFor(() => expect(screen.queryByRole('alert')).not.toBeInTheDocument());
    expect(useSessionStore.getState().missingSessions.s1).toBeUndefined();
  });

  // A destroyed pinned session must not be reinstalled by its old request.
  it('ends a destroyed session request and protects its replacement', async () => {
    useSessionStore.getState().applySnapshot(snapshot([], { sequence: 1 }));
    const pending: Array<(response: Response) => void> = [];
    mockFetch({ '/api/v1/sessions/s1/row': () => new Promise<Response>(resolve => pending.push(resolve)) });
    const release = retainSessionDetail('s1');
    void useSessionStore.getState().ensureSessionDetail('s1');
    expect(pending).toHaveLength(1);
    expect(selectDetailLoading(useSessionStore.getState(), 's1')).toBe(true);
    act(() => useSessionStore.getState().noteDestroyRequested('s1'));
    expect(selectDetailLoading(useSessionStore.getState(), 's1')).toBe(false);
    await act(async () => pending[0](jsonResponse({ row: liveRow('s1', { title: 'Before destroy' }) })));
    expect(selectSessionRow(useSessionStore.getState(), 's1')).toBeUndefined();

    // A later live publication revives the id. A second old response must not end its new request.
    act(() => useSessionStore.getState().applyFrame({ kind: 'delta', from: cursor(1), cursor: cursor(2), metadata: { revision: 2, server_time_ms: 2, generated_at: 't2' }, sessions: [['s1', liveRow('s1')]], detail_changed: [], interned: {} }));
    let oldResolve!: (response: Response) => void;
    mockFetch({ '/api/v1/sessions/s1/row': () => new Promise<Response>(resolve => { oldResolve = resolve; }) });
    let oldRequest!: Promise<unknown>;
    act(() => { oldRequest = useSessionStore.getState().ensureSessionDetail('s1', { force: true }); });
    act(() => useSessionStore.getState().noteDestroyRequested('s1'));
    // A subsequent live update authorizes a replacement request.
    act(() => useSessionStore.getState().applyFrame({ kind: 'delta', from: cursor(2), cursor: cursor(3), metadata: { revision: 3, server_time_ms: 3, generated_at: 't3' }, sessions: [['s1', liveRow('s1')]], detail_changed: [], interned: {} }));
    let replacementResolve!: (response: Response) => void;
    mockFetch({ '/api/v1/sessions/s1/row': () => new Promise<Response>(resolve => { replacementResolve = resolve; }) });
    let replacement!: Promise<unknown>;
    act(() => { replacement = useSessionStore.getState().ensureSessionDetail('s1', { force: true }); });
    await act(async () => { oldResolve(jsonResponse({ row: liveRow('s1', { title: 'Obsolete' }) })); await oldRequest; });
    expect(selectDetailLoading(useSessionStore.getState(), 's1')).toBe(true);
    expect(selectSessionRow(useSessionStore.getState(), 's1')?.title).not.toBe('Obsolete');
    await act(async () => { replacementResolve(jsonResponse({ row: liveRow('s1', { title: 'Replacement' }) })); await replacement; });
    expect(selectDetailLoading(useSessionStore.getState(), 's1')).toBe(false);
    expect(selectSessionRow(useSessionStore.getState(), 's1')?.title).toBe('Replacement');
    release();
  });

  it.each(['updated', 'destroyed'])('refreshes an open stopped session when detail changes: %s', async outcome => {
    useSessionStore.getState().applySnapshot(snapshot([], { sequence: 1 }));
    useSessionStore.setState({ details: { s1: { row: liveRow('s1', { title: 'Cached' }), epoch: 1 } }, onDemandOrder: ['s1'] });
    useUiStore.setState({ route: { name: 'conversation', sessionId: 's1' }, implicitRoute: false });
    let rowRequests = 0;
    mockFetch({
      '/api/v1/conversations/s1': () => jsonResponse({ latest_seq: 1, entries: [] }),
      '/api/v1/sessions/s1/row': () => {
        rowRequests++;
        if (rowRequests > 1 && outcome === 'destroyed') return jsonResponse({ error: 'gone' }, { status: 404 });
        return jsonResponse({ row: liveRow('s1', { title: rowRequests === 1 ? 'Cached' : 'Updated' }) });
      },
    });
    const warning = vi.spyOn(console, 'warn').mockImplementation(() => {});
    function Harness() { useConversationRoute(); return null; }
    render(<Harness />);
    await waitFor(() => expect(rowRequests).toBe(1));
    await waitFor(() => expect(useSessionStore.getState().details['s1']?.request).toBeUndefined());
    act(() => useSessionStore.getState().applyFrame({ kind: 'delta', from: cursor(1), cursor: cursor(2), metadata: { revision: 2, server_time_ms: 2, generated_at: 't2' }, sessions: [], detail_changed: ['s1'], interned: {} }));
    await waitFor(() => expect(rowRequests).toBe(2));
    await waitFor(() => expect(useSessionStore.getState().details['s1']?.request).toBeUndefined());
    const state = useSessionStore.getState();
    expect(state.details['s1']?.stale).toBeUndefined();
    if (outcome === 'destroyed') {
      expect(state.details['s1']?.row).toBeUndefined();
      expect(state.missingSessions['s1']).toBe(true);
    } else {
      expect(state.details['s1']?.row?.title).toBe('Updated');
      expect(state.details['s1']?.error).toBeUndefined();
    }
    warning.mockRestore();
  });

  it('keeps the conversation, composer and focus mounted while detail refreshes after detail_changed', async () => {
    useSessionStore.getState().applyFrame({
      kind: 'snapshot',
      cursor: cursor(1),
      snapshot: snapshot([liveRow('s1', { title: 'Build the thing' })], { sequence: 1 }),
    });
    let rowRequests = 0;
    let release!: () => void;
    const fetchMock = mockFetch({
      '/api/v1/sessions/s1/client-state': () => jsonResponse({ draft: '', through_event_ordinal: 0 }),
      '/api/v1/conversations/s1': () => jsonResponse({ latest_seq: 1, entries: [] }),
      '/api/v1/sessions/s1/row': () => {
        rowRequests += 1;
        return new Promise<Response>(resolve => {
          release = () => resolve(jsonResponse({ revision: 2, row: liveRow('s1', { title: 'Refreshed' }) }));
        });
      },
    });
    useUiStore.setState({ route: { name: 'conversation', sessionId: 's1' }, implicitRoute: false });
    function Harness() {
      useConversationRoute();
      return <ConversationView sessionId="s1" />;
    }
    render(<Harness />);

    const textarea = screen.getByLabelText('Message');
    const feed = screen.getByTestId('conversation-scroll');
    textarea.focus();
    expect(rowRequests).toBe(0);

    act(() => {
      useSessionStore.getState().applyFrame({
        kind: 'delta',
        from: cursor(1),
        cursor: cursor(2),
        metadata: { revision: 2, server_time_ms: 2, generated_at: 't2' },
        sessions: [],
        detail_changed: ['s1'],
        interned: {},
      });
    });

    // The background refresh starts, and nothing unmounted meanwhile.
    await waitFor(() => expect(rowRequests).toBe(1));
    expect(fetchMock.urls()).toContain('/api/v1/sessions/s1/row');
    expect(screen.queryByText('Loading session details…')).not.toBeInTheDocument();
    expect(screen.getByLabelText('Message')).toBe(textarea);
    expect(screen.getByTestId('conversation-scroll')).toBe(feed);
    expect(document.activeElement).toBe(textarea);

    await act(async () => {
      release();
    });
    await waitFor(() => expect(screen.getByRole('heading', { level: 2 })).toHaveTextContent('Refreshed'));
    expect(screen.getByLabelText('Message')).toBe(textarea);
    expect(document.activeElement).toBe(textarea);
    expect(useSessionStore.getState().details['s1']?.stale).toBeUndefined();
  });

  it('retires an optimistic prompt once the session queues it, and it does not return when the queue empties', () => {
    mockFetch({ '/api/v1/sessions/s1/client-state': () => jsonResponse({ draft: '', through_event_ordinal: 0 }) });
    useTranscriptStore.getState().addOptimisticPrompt('s1', 'cmd-1', 'run the tests');
    useTranscriptStore.getState().addOptimisticPrompt('s1', 'cmd-2', 'another');
    render(<ConversationView sessionId="s1" />);
    expect(screen.getAllByText('run the tests')).toHaveLength(1);

    const queued = (ids: string[]) =>
      act(() => {
        useSessionStore.getState().applySnapshot(
          snapshot([
            liveRow('s1', {
              title: 'Build the thing',
              queued_prompts: ids.map(id => ({ id, text: 'run the tests', created_at: '1' })),
            }),
          ]),
        );
      });

    queued(['cmd-1']);
    const pending = () => useTranscriptStore.getState().entries.s1.pendingLocalPrompts.map(prompt => prompt.commandId);
    expect(pending()).toEqual(['cmd-2']);
    // The queue strip shows the prompt; the transcript no longer says "Sending…" for it.
    expect(screen.getAllByText('run the tests')).toHaveLength(1);

    queued([]);
    expect(pending()).toEqual(['cmd-2']);
  });

  it('retries stale stopped-session detail on a later invalidation and on manual Refresh', async () => {
    const warning = vi.spyOn(console, 'warn').mockImplementation(() => {});
    useSessionStore.getState().applyFrame({
      kind: 'snapshot',
      cursor: cursor(1),
      snapshot: snapshot([], { sequence: 1 }),
    });
    let rowAttempts = 0;
    mockFetch({
      '/api/v1/sessions/s1/client-state': () => jsonResponse({ draft: '', through_event_ordinal: 0 }),
      '/api/v1/conversations/s1': () => jsonResponse({ error: 'not live' }, { status: 404 }),
      '/api/v1/sessions/s1/history': () => jsonResponse({ entries: [], before: null }),
      '/api/v1/sessions/s1/row': () => {
        rowAttempts += 1;
        if (rowAttempts === 1) {
          return jsonResponse({ revision: 1, row: liveRow('s1', { title: 'Initial stopped', lifecycle: 'suspended' }) });
        }
        if (rowAttempts === 2) {
          return jsonResponse({ error: 'temporary outage' }, { status: 503 });
        }
        if (rowAttempts === 3) {
          return jsonResponse({ revision: 3, row: liveRow('s1', { title: 'Recovered stopped', lifecycle: 'suspended' }) });
        }
        return jsonResponse({ revision: 4, row: liveRow('s1', { title: 'Manually refreshed', lifecycle: 'suspended' }) });
      },
    });
    useUiStore.setState({ route: { name: 'conversation', sessionId: 's1' }, implicitRoute: false });
    function Harness() {
      useConversationRoute();
      return <ConversationView sessionId="s1" />;
    }
    render(<Harness />);
    await waitFor(() => expect(screen.getByRole('heading', { level: 2 })).toHaveTextContent('Initial stopped'));
    expect(rowAttempts).toBe(1);

    // First invalidation fails transiently, leaving the cached row stale.
    act(() => {
      useSessionStore.getState().applyFrame({
        kind: 'delta',
        from: cursor(1),
        cursor: cursor(2),
        metadata: { revision: 2, server_time_ms: 2, generated_at: 't2' },
        sessions: [],
        detail_changed: ['s1'],
        interned: {},
      });
    });
    await waitFor(() => expect(rowAttempts).toBe(2));
    await waitFor(() => expect(useSessionStore.getState().details['s1']?.request).toBeUndefined());
    expect(useSessionStore.getState().details['s1']?.stale).toBe(true);

    // A subsequent invalidation advances the detail epoch and retries even though it stayed stale.
    act(() => {
      useSessionStore.getState().applyFrame({
        kind: 'delta',
        from: cursor(2),
        cursor: cursor(3),
        metadata: { revision: 3, server_time_ms: 3, generated_at: 't3' },
        sessions: [],
        detail_changed: ['s1'],
        interned: {},
      });
    });
    await waitFor(() => expect(screen.getByRole('heading', { level: 2 })).toHaveTextContent('Recovered stopped'));
    expect(rowAttempts).toBe(3);
    expect(useSessionStore.getState().details['s1']?.stale).toBeUndefined();

    // Clicking Refresh re-fetches the stopped session row even when a full row is cached and clean.
    fireEvent.click(screen.getAllByRole('button', { name: 'More actions' })[0]);
    fireEvent.click(screen.getByRole('menuitem', { name: 'Refresh' }));
    await waitFor(() => expect(screen.getByRole('heading', { level: 2 })).toHaveTextContent('Manually refreshed'));
    expect(rowAttempts).toBe(4);
    warning.mockRestore();
  });

  it('lets Refresh read the detail again over a live row a lookup marked missing', async () => {
    const row = liveRow('s1', { title: 'Live' });
    useSessionStore.getState().applySnapshot(snapshot([row]));
    let rowReads = 0;
    mockFetch({
      '/api/v1/sessions/s1/client-state': () => jsonResponse({ draft: '', through_event_ordinal: 0 }),
      '/api/v1/sessions/s1/row': () => (++rowReads === 1 ? jsonResponse({ error: 'gone' }, { status: 404 }) : jsonResponse({ row })),
    });
    await useSessionStore.getState().ensureSessionDetail('s1', { force: true }).catch(() => {});
    expect(useSessionStore.getState().missingSessions.s1).toBe(true);
    render(<ConversationView sessionId="s1" />);
    // The stream still holds a full, clean row; Refresh must ask anyway to clear the mark.
    fireEvent.click(screen.getAllByRole('button', { name: 'More actions' })[0]);
    fireEvent.click(screen.getByRole('menuitem', { name: 'Refresh' }));
    await waitFor(() => expect(useSessionStore.getState().missingSessions.s1).toBeUndefined());
    expect(rowReads).toBe(2);
  });

  it.each([true, false, undefined])('gates Start review on the review capability (%s)', offered => {
    const row = liveRow('s1');
    row.capabilities.start_review = offered;
    useSessionStore.getState().applySnapshot(snapshot([row]));
    mockFetch({
      '/api/v1/sessions/s1/client-state': () => jsonResponse({ draft: '', through_event_ordinal: 0 }),
    });
    render(<ConversationView sessionId="s1" />);

    fireEvent.click(screen.getByRole('button', { name: 'More actions' }));
    expect(Boolean(screen.queryByRole('menuitem', { name: 'Start review' }))).toBe(offered === true);
  });

  it.each([true, false])('gates Retry move on the Move capability (%s)', offered => {
    const row = liveRow('s1');
    row.capabilities.move_session = offered;
    row.verdict.move_session = 'move_queue_held';
    row.verdict.move_queue_held = true;
    row.verdict.move_retry = true;
    useSessionStore.getState().applySnapshot(snapshot([row]));
    mockFetch({
      '/api/v1/sessions/s1/client-state': () => jsonResponse({ draft: '', through_event_ordinal: 0 }),
    });
    render(<ConversationView sessionId="s1" />);

    fireEvent.click(screen.getByRole('button', { name: 'More actions' }));
    if (!offered) {
      expect(screen.queryByRole('menuitem', { name: /move/i })).not.toBeInTheDocument();
      return;
    }
    fireEvent.click(screen.getByRole('menuitem', { name: 'Retry move' }));
    expect(useUiStore.getState().route).toEqual({ name: 'move', workspaceId: 'w1', sessionId: 's1' });
  });

  it('offers Unmute and Mute in the conversation actions menu', async () => {
    const row = liveRow('s1', { title: 'Muted session', notifications_ignored: true });
    useSessionStore.getState().applySnapshot(snapshot([row]));
    const fetchMock = mockFetch({
      '/api/v1/sessions/s1/client-state': () => jsonResponse({ draft: '', through_event_ordinal: 0 }),
      '/api/v1/actions': () => new Response(null, { status: 202 }),
    });
    render(<ConversationView sessionId="s1" />);

    fireEvent.click(screen.getByRole('button', { name: 'More actions' }));
    fireEvent.click(screen.getByRole('menuitem', { name: 'Unmute' }));

    await waitFor(() =>
      expect(
        fetchMock.calls.some(
          call =>
            call.url === '/api/v1/actions' &&
            call.init?.body === JSON.stringify({ action: 'set-session-notifications-ignored', session_id: 's1', ignored: false }),
        ),
      ).toBe(true),
    );
    act(() => {
      useSessionStore.getState().applySnapshot(snapshot([{ ...row, notifications_ignored: false }]));
    });

    fireEvent.click(screen.getByRole('button', { name: 'More actions' }));
    expect(screen.getByRole('menuitem', { name: 'Mute' })).toBeInTheDocument();
  });

  it('dismisses a failure from the conversation actions menu', async () => {
    const failure = { generation: 4, state: 'error' };
    const row = liveRow('s1', { title: 'Failed session', attention: 'failed', notification_dismissal: { failure } });
    useSessionStore.getState().applySnapshot(snapshot([row]));
    const fetchMock = mockFetch({
      '/api/v1/sessions/s1/client-state': () => jsonResponse({ draft: '', through_event_ordinal: 0 }),
      '/api/v1/actions': () => new Response(null, { status: 202 }),
    });
    render(<ConversationView sessionId="s1" />);
    fireEvent.click(screen.getByRole('button', { name: 'More actions' }));
    fireEvent.click(screen.getByRole('menuitem', { name: 'Dismiss failure' }));
    await waitFor(() => expect(fetchMock.calls.some(call => call.url === '/api/v1/actions' &&
      call.init?.body === JSON.stringify({ action: 'dismiss-notification', session_id: 's1', target: { failure } }))).toBe(true));
  });
});
