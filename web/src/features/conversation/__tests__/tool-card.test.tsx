import { useState } from 'react';
import { act, cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { BrowserTranscriptEntry, ToolCallDetailResponse } from '../../../api/types';
import { entry, jsonResponse, liveRow, snapshot, metadata, mockFetch } from '../../../test-utils';
import { configureLanguage } from '../../../l10n';
import { useSessionStore } from '../../../stores/useSessionStore';
import { emptyTranscript, entryKey, startTranscriptSync, useTranscriptStore } from '../../../stores/useTranscriptStore';
import { TranscriptFeed } from '../TranscriptFeed';
import type { ConversationScroll } from '../useConversationScroll';
import { DEFAULT_VISIBLE_TOOL_GROUP_SIZE, resetToolDetailCache, ToolCard } from '../ToolCard';

const DETAIL_PATH = '/api/v1/sessions/s1/items/tool-1/detail';

function detailPayload(toolInput?: unknown): ToolCallDetailResponse {
  return {
    status: 'full',
    stable_id: 'tool-1',
    entry: {
      start_seq: 1,
      seq: 2,
      role: 'Tool',
      text: '',
      recorded_at_ms: 1000,
      revision: 1,
      message_id: null,
      tool_call_id: 'call-1',
      tool_status: 'Completed',
      tool_content: ['tool output line'],
      ...(toolInput === undefined ? {} : { tool_input: toolInput }),
      tool_diffstats: [],
      tool_locations: [],
      plan: [],
    },
    body: { kind: 'system', text: '' },
    call: {},
    diffs: [
      {
        text: '@@ -1 +1 @@\n-old line\n+new line',
        insertions: 1,
        deletions: 1,
      },
    ],
    terminal_outputs: [{ terminal_id: 't1', output: 'hello from terminal', exit_code: 0 }],
  } as unknown as ToolCallDetailResponse;
}

function toolEntry(overrides: Parameters<typeof entry>[1] = {}) {
  return entry(1, {
    role: 'tool',
    label: 'Run tests',
    stable_id: 'tool-1',
    tool_detail_trimmed: true,
    tool_status: 'running',
    recorded_at_ms: 1000,
    tool_ended_at_ms: 2500,
    lines: ['summary line'],
    ...overrides,
  });
}

beforeEach(() => {
  resetToolDetailCache();
});

afterEach(() => {
  cleanup();
  act(() => useSessionStore.setState({ meta: null }));
  vi.unstubAllGlobals();
});

function ControlledToolCard({
  entry: item,
  sessionId,
  onBeforeExpand,
}: {
  entry: BrowserTranscriptEntry;
  sessionId: string;
  onBeforeExpand: () => void;
}) {
  const [expanded, setExpanded] = useState(false);
  return (
    <ToolCard
      entry={item}
      sessionId={sessionId}
      onBeforeExpand={onBeforeExpand}
      expanded={expanded}
      onToggleExpanded={() => setExpanded(open => !open)}
    />
  );
}

describe('ToolCard', () => {
  it('loads trimmed detail only after expanding, then serves it from the cache', async () => {
    const fetchMock = mockFetch({ [DETAIL_PATH]: () => jsonResponse(detailPayload()) });
    const onBeforeExpand = vi.fn();
    render(<ControlledToolCard entry={toolEntry()} sessionId="s1" onBeforeExpand={onBeforeExpand} />);

    expect(fetchMock.calls).toHaveLength(0);
    expect(screen.queryByTestId('tool-card-body')).not.toBeInTheDocument();
    expect(screen.getByText('2s')).toBeInTheDocument();

    fireEvent.click(screen.getByRole('button', { name: /summary line, expand/ }));

    expect(onBeforeExpand).toHaveBeenCalledTimes(1);
    await waitFor(() => expect(screen.getByText('hello from terminal')).toBeInTheDocument());
    expect(fetchMock.calls).toHaveLength(1);
    expect(screen.getByText('+new line')).toBeInTheDocument();
    expect(screen.getByText('-old line')).toBeInTheDocument();

    // Collapsing and reopening must not refetch the detail.
    fireEvent.click(screen.getByRole('button', { name: /summary line, collapse/ }));
    expect(screen.queryByTestId('tool-card-body')).not.toBeInTheDocument();
    fireEvent.click(screen.getByRole('button', { name: /summary line, expand/ }));
    await waitFor(() => expect(screen.getByText('hello from terminal')).toBeInTheDocument());
    expect(fetchMock.calls).toHaveLength(1);
    expect(onBeforeExpand).toHaveBeenCalledTimes(2);
  });

  it('asks again after a change of language, and never keeps an answer asked for in the previous one', async () => {
    const held: { language: string | null; answer: () => void }[] = [];
    mockFetch({
      [DETAIL_PATH]: (_url, init) => new Promise<Response>(resolve => {
        const language = new Headers(init?.headers).get('accept-language');
        held.push({ language, answer: () => resolve(jsonResponse(detailPayload(`asked in ${language}`))) });
      }),
    });
    // The app draws its whole tree again when the language changes.
    const open = () => {
      const view = render(<ControlledToolCard entry={toolEntry()} sessionId="s1" onBeforeExpand={() => {}} />);
      fireEvent.click(view.container.querySelector('button')!);
      return view;
    };
    try {
      const english = open();
      english.unmount();
      await configureLanguage('fr');
      await act(async () => held[0].answer());
      const french = open();
      expect(held.map(request => request.language)).toEqual(['en', 'fr']);
      await act(async () => held[1].answer());
      expect(await screen.findByText('asked in fr')).toBeInTheDocument();
      french.unmount();
      await configureLanguage('en');
      open();
      expect(held.map(request => request.language)).toEqual(['en', 'fr', 'en']);
    } finally {
      await configureLanguage('en');
    }
  });

  it.each([
    ['notes  draft.txt', 'notes  draft.txt', 'src/notes  draft.txt'],
    [' lead ', '" lead "', '"src/ lead "'],
    ['tab\there', '"tab\\there"', '"src/tab\\there"'],
    ['line\nbreak', '"line\\nbreak"', '"src/line\\nbreak"'],
    ['esc\x1b[2J', '"esc\\x1b[2J"', '"src/esc\\x1b[2J"'],
    ['abc\u202Efdp.exe', '"abc\\u202efdp.exe"', '"src/abc\\u202efdp.exe"'],
  ])('keeps the spaces of a changed file name and shows every character in %j', (name, shown, title) => {
    const exact = (text: string) => text;
    mockFetch({});
    render(
      <ControlledToolCard
        entry={toolEntry({
          tool_detail_trimmed: false,
          stable_id: undefined,
          diffstats: [{ path: `src/${name}`, insertions: 3, deletions: 1 }],
        })}
        sessionId="s1"
        onBeforeExpand={() => {}}
      />,
    );
    const label = screen.getByText(shown, { normalizer: exact });
    expect(label).toHaveClass('whitespace-pre', 'text-ellipsis');
    expect(label).not.toHaveClass('truncate');
    expect(label.parentElement).toHaveAttribute('title', title);
  });

  it('shows structured disclosures and diffstat pills without fetching for an untrimmed row', () => {
    const fetchMock = mockFetch({});
    render(
      <ControlledToolCard
        entry={toolEntry({
          tool_detail_trimmed: false,
          stable_id: undefined,
          tool_status: 'done',
          disclosures: [{ summary: ['12 files changed'], body: ['+ src/a.ts', '- src/b.ts'] }],
          diffstats: [{ path: 'src/a.ts', insertions: 3, deletions: 1 }],
        })}
        sessionId="s1"
        onBeforeExpand={() => {}}
      />,
    );

    fireEvent.click(screen.getByRole('button', { name: /summary line, expand/ }));

    expect(screen.getByText('12 files changed')).toBeInTheDocument();
    expect(screen.getByText(/\+ src\/a\.ts/)).toBeInTheDocument();
    expect(screen.getByText('+3')).toBeInTheDocument();
    expect(screen.getByText('-1')).toBeInTheDocument();
    expect(fetchMock.calls).toHaveLength(0);
  });

  it('reports a failed detail fetch and retries on demand', async () => {
    let attempt = 0;
    const fetchMock = mockFetch({
      [DETAIL_PATH]: () => {
        attempt += 1;
        if (attempt === 1) return new Response('boom', { status: 500 });
        return jsonResponse(detailPayload());
      },
    });
    render(<ControlledToolCard entry={toolEntry()} sessionId="s1" onBeforeExpand={() => {}} />);

    fireEvent.click(screen.getByRole('button', { name: /summary line, expand/ }));
    expect(await screen.findByRole('alert')).toHaveTextContent('boom');

    fireEvent.click(screen.getByRole('button', { name: 'Try again' }));
    await waitFor(() => expect(screen.getByText('hello from terminal')).toBeInTheDocument());
    expect(fetchMock.calls).toHaveLength(2);
  });
  it('renders the tool input in the expanded full-detail panel', async () => {
    mockFetch({
      [DETAIL_PATH]: () => jsonResponse(detailPayload({ command: 'cargo test --workspace' })),
    });
    render(<ControlledToolCard entry={toolEntry({ tool_detail_trimmed: false })} sessionId="s1" onBeforeExpand={() => {}} />);

    fireEvent.click(screen.getByRole('button', { name: /summary line, expand/ }));

    await waitFor(() => expect(screen.getByText('Input')).toBeInTheDocument());
    expect(screen.getByText(/"command": "cargo test --workspace"/)).toBeInTheDocument();
  });

  it('fetches fresh detail after the entry updates instead of serving the stale cached output', async () => {
    let output = 'first run';
    const fetchMock = mockFetch({
      [DETAIL_PATH]: () => {
        const payload = detailPayload();
        if (payload.status === 'full') payload.terminal_outputs = [{ terminal_id: 't1', output }];
        return jsonResponse(payload);
      },
    });
    const { rerender } = render(
      <ControlledToolCard entry={toolEntry()} sessionId="s1" onBeforeExpand={() => {}} />,
    );
    fireEvent.click(screen.getByRole('button', { name: /summary line, expand/ }));
    await waitFor(() => expect(screen.getByText('first run')).toBeInTheDocument());

    output = 'second run';
    rerender(
      <ControlledToolCard
        entry={toolEntry({ updated_seq: 9, tool_status: 'done' })}
        sessionId="s1"
        onBeforeExpand={() => {}}
      />,
    );

    await waitFor(() => expect(screen.getByText('second run')).toBeInTheDocument());
    expect(screen.queryByText('first run')).not.toBeInTheDocument();
    expect(fetchMock.calls).toHaveLength(2);
  });

  it('does not cache an unavailable response, so reopening retries', async () => {
    let unavailable = true;
    const fetchMock = mockFetch({
      [DETAIL_PATH]: () =>
        jsonResponse(
          unavailable
            ? { status: 'unavailable', stable_id: 'tool-1', summary: null, unavailable_reason: 'store offline' }
            : detailPayload(),
        ),
    });
    render(<ControlledToolCard entry={toolEntry()} sessionId="s1" onBeforeExpand={() => {}} />);

    fireEvent.click(screen.getByRole('button', { name: /summary line, expand/ }));
    expect(await screen.findByText('store offline')).toBeInTheDocument();

    unavailable = false;
    fireEvent.click(screen.getByRole('button', { name: /summary line, collapse/ }));
    fireEvent.click(screen.getByRole('button', { name: /summary line, expand/ }));

    await waitFor(() => expect(screen.getByText('hello from terminal')).toBeInTheDocument());
    expect(fetchMock.calls).toHaveLength(2);
  });
  it('shows the inline command and output preview under the inline layout', () => {
    act(() => useSessionStore.setState({ meta: metadata({ tool_output: 'inline', tool_output_lines: 5 }) }));
    const fetchMock = mockFetch({});
    render(
      <ControlledToolCard
        entry={toolEntry({
          stable_id: undefined,
          tool_status: 'done',
          tool_title: 'cargo test --workspace',
          tool_preview: {
            head: [{ text: 'compiling one' }, { text: 'compiling two' }],
            omitted: 3,
            tail: [{ error: 'boom' }],
          },
          tool_detail_trimmed: false,
        })}
        sessionId="s1"
        onBeforeExpand={() => {}}
      />,
    );

    expect(screen.getByTestId('tool-card')).toHaveAttribute('data-layout', 'inline');
    expect(screen.getByText('cargo test --workspace')).toBeInTheDocument();
    expect(screen.getByTestId('tool-preview')).toHaveTextContent('compiling one');
    expect(screen.getByText('… +3 lines')).toBeInTheDocument();
    expect(screen.getByText('Error: boom')).toBeInTheDocument();
    expect(fetchMock.calls).toHaveLength(0);

    fireEvent.click(screen.getByRole('button', { name: /cargo test --workspace, expand/ }));
    expect(screen.queryByTestId('tool-preview')).not.toBeInTheDocument();
  });

});

describe('grouped tools', () => {
  it.each([
    ['running', 'bg-warn', 'text-warn'],
    [undefined, 'bg-warn', 'text-warn'],
    ['done', 'bg-muted/70', 'text-muted'],
    ['failed', 'bg-danger', 'text-danger'],
    ['ended after interrupt', 'bg-muted/70', 'text-muted'],
  ])('shows the summary and status for %s', (status, dot, text) => {
    render(<ControlledToolCard entry={toolEntry({ tool_status: status })} sessionId="s1" onBeforeExpand={vi.fn()} />);
    expect(screen.getByRole('img')).toHaveClass(dot);
    expect(screen.getByText('summary line')).toHaveClass(text);
    if (dot === 'bg-warn') expect(screen.getByRole('img')).toHaveClass('animate-pulse');
    if (status === 'ended after interrupt') expect(screen.getByText(status)).toBeInTheDocument();
  });

  const tools = Array.from({ length: 10 }, (_, i) => toolEntry({
    id: i + 1,
    stable_id: 'tool-' + (i + 1),
    lines: ['Read file' + (i + 1)],
  }));

  function feed(items: typeof tools, releaseFollow = vi.fn()) {
    const cached = {
      ...emptyTranscript('s1'),
      orderedIds: items.map(entryKey),
      entriesById: Object.fromEntries(items.map(item => [entryKey(item), item])),
    };
    const scroll = { releaseFollow } as unknown as ConversationScroll;
    return <TranscriptFeed cached={cached} sessionId="s1" scroll={scroll} streamingKey={null} onLoadEarlier={vi.fn()} />;
  }

  it('refreshes stored previews in place without losing open groups or sibling details', async ({ onTestFinished }) => {
    const row = liveRow('s1');
    row.capabilities = { ...row.capabilities, read_history: true, open: false };
    useSessionStore.getState().applySnapshot(snapshot([row], { sequence: 1 }));
    const stop = startTranscriptSync();
    onTestFinished(() => {
      stop();
      useTranscriptStore.getState().clearAll();
    });
    mockFetch({
      [DETAIL_PATH]: () => jsonResponse(detailPayload()),
      '/api/v1/sessions/s1/history': () => {
        const meta = useSessionStore.getState().meta!;
        const lines = meta.tool_output === 'inline' ? meta.tool_output_lines : 0;
        const items = tools.map((item, i) => ({
          stable_id: item.stable_id, position: item.id, role: 'tool', text: '',
          tool: {
            ...item, tool_detail_trimmed: false,
            tool_title: i === 1 && meta.tool_output === 'inline' ? 'cargo test' : undefined,
            tool_preview: i === 1 && lines ? { head: [{ text: 'lines ' + lines }], tail: [], omitted: 0 } : undefined,
          },
        }));
        return jsonResponse({ items, before: null, frontier: tools.length });
      },
    });
    await useTranscriptStore.getState().openConversation('s1');
    function StoredFeed() {
      const cached = useTranscriptStore(state => state.entries.s1);
      const scroll = { releaseFollow: vi.fn() } as unknown as ConversationScroll;
      return <TranscriptFeed cached={cached} sessionId="s1" scroll={scroll} streamingKey={null} onLoadEarlier={vi.fn()} />;
    }
    render(<StoredFeed />);
    fireEvent.click(screen.getByTestId('tool-group-toggle'));
    fireEvent.click(screen.getByRole('button', { name: 'Read file1, expand' }));
    for (const lines of [5, 0, 1, 5]) {
      act(() => useSessionStore.setState({ meta: metadata({ tool_output: 'inline', tool_output_lines: lines }) }));
      await waitFor(() => expect(screen.queryByTestId('tool-preview')?.textContent).toBe(lines ? 'lines ' + lines : undefined));
      expect(screen.getByText('cargo test')).toBeInTheDocument();
      expect(screen.getByRole('button', { name: 'Read file1, collapse' })).toBeInTheDocument();
    }
    act(() => useSessionStore.setState({ meta: metadata() }));
    await waitFor(() => expect(useTranscriptStore.getState().entries.s1.displayStale).toBe(false));
    expect(screen.getByTestId('tool-group-toggle')).toHaveAttribute('aria-expanded', 'true');
  });

  it('rolls stored pages and live calls together and opens each stored detail on demand', async () => {
    const fetchMock = mockFetch({
      [DETAIL_PATH]: () => jsonResponse(detailPayload()),
      '/api/v1/sessions/s1/items/tool-2/detail': () =>
        jsonResponse({ ...detailPayload(), stable_id: 'tool-2', terminal_outputs: [{ terminal_id: 't2', output: 'second output' }] }),
    });
    const stored = tools.slice(0, DEFAULT_VISIBLE_TOOL_GROUP_SIZE + 1).map((item, i) => ({
      stable_id: item.stable_id!,
      position: item.id,
      role: 'tool',
      text: 'stored text',
      tool_detail_trimmed: i === 0,
      tool: { ...item, tool_detail_trimmed: i === 0, tool_status: i === 0 ? 'failed' : 'done' },
    }));
    const scroll = { releaseFollow: vi.fn() } as unknown as ConversationScroll;
    const view = (olderItems: typeof stored, live: BrowserTranscriptEntry[] = []) => {
      const cached = {
        ...emptyTranscript('s1'),
        olderItems,
        orderedIds: live.map(entryKey),
        entriesById: Object.fromEntries(live.map(item => [entryKey(item), item])),
      };
      return <TranscriptFeed cached={cached} sessionId="s1" scroll={scroll} streamingKey={null} onLoadEarlier={vi.fn()} />;
    };
    const { rerender } = render(view(stored.slice(1)));
    expect(screen.getAllByTestId('tool-card')).toHaveLength(DEFAULT_VISIBLE_TOOL_GROUP_SIZE);
    expect(screen.getByText('Read file2')).toHaveClass('text-muted');
    rerender(view(stored));
    expect(screen.getByTestId('tool-group-toggle')).toHaveTextContent('1 earlier tool call');
    fireEvent.click(screen.getByTestId('tool-group-toggle'));
    rerender(view(stored, [tools[stored.length]]));
    expect(screen.getAllByTestId('tool-call-list')).toHaveLength(1);
    expect(screen.getByTestId('tool-group-toggle')).toHaveAttribute('aria-expanded', 'true');
    expect(screen.getAllByTestId('tool-card')).toHaveLength(stored.length + 1);
    expect(screen.getByText('Read file1')).toBeInTheDocument();
    fireEvent.click(screen.getByRole('button', { name: 'Hide earlier' }));
    expect(screen.getByTestId('tool-group-toggle')).toHaveAttribute('aria-expanded', 'false');
    expect(screen.getAllByTestId('tool-card')).toHaveLength(DEFAULT_VISIBLE_TOOL_GROUP_SIZE);
    expect(screen.queryByText('Read file1')).toBeNull();
    expect(screen.queryByText('Read file2')).toBeNull();
    fireEvent.click(screen.getByRole('button', { name: '2 earlier tool calls' }));
    expect(screen.getByText('Read file1')).toHaveClass('text-danger');
    expect(screen.getByRole('img', { name: 'Tool failed' })).toHaveClass('bg-danger');
    expect(fetchMock.calls).toHaveLength(0);
    fireEvent.click(screen.getByRole('button', { name: 'Read file1, expand' }));
    expect(await screen.findByText('hello from terminal')).toBeInTheDocument();
    fireEvent.click(screen.getByRole('button', { name: 'Read file2, expand' }));
    expect(await screen.findByText('second output')).toBeInTheDocument();
    fireEvent.click(screen.getByRole('button', { name: 'Read file1, collapse' }));
    expect(screen.queryByText('hello from terminal')).toBeNull();
    expect(screen.getByText('second output')).toBeInTheDocument();
    expect(fetchMock.calls).toHaveLength(2);
  });

  it('keeps stored lists open on prepend, separates approvals and respects inline layout', () => {
    const stored = tools.slice(0, DEFAULT_VISIBLE_TOOL_GROUP_SIZE + 2).map(tool => ({
      stable_id: tool.stable_id!, position: tool.id, role: 'tool', text: '', tool,
    }));
    const approval = toolEntry({ stable_id: 'approval', id: 20, tone: 'approval', lines: ['Approve change'] });
    const scroll = { releaseFollow: vi.fn() } as unknown as ConversationScroll;
    const view = (start: number) => {
      const cached = {
        ...emptyTranscript('s1'),
        olderItems: [
          ...stored.slice(start),
          { stable_id: 'approval', position: approval.id, role: 'tool', text: '', tool: approval },
        ],
      };
      return <TranscriptFeed cached={cached} sessionId="s1" scroll={scroll} streamingKey={null} onLoadEarlier={vi.fn()} />;
    };
    const { rerender } = render(view(1));
    fireEvent.click(screen.getByTestId('tool-group-toggle'));
    rerender(view(0));
    expect(screen.getByTestId('tool-group-toggle')).toHaveAttribute('aria-expanded', 'true');
    expect(screen.getByRole('region', { name: 'Earlier messages' })).toHaveTextContent('Read file1');
    expect(screen.getByText('Approve change').closest('article')).toHaveClass('border-warn/50');
    act(() => useSessionStore.setState({ meta: metadata({ tool_output: 'inline' }) }));
    expect(screen.queryByTestId('tool-call-list')).toBeNull();
    expect(screen.getAllByTestId('tool-card')).toHaveLength(stored.length + 1);
  });

  it('separates approval cards and leaves inline tools ungrouped', () => {
    const approval = toolEntry({ stable_id: 'approval', tone: 'approval', lines: [''] });
    render(feed([tools[0], tools[1], approval, tools[2]]));
    expect(screen.getAllByTestId('tool-call-list')).toHaveLength(2);
    const card = screen.getByText('Run tests').closest('article')!;
    expect(card).toHaveClass('border-warn/50', 'bg-warn/10');
    expect(card.querySelector('[role="img"]')).toHaveClass('bg-warn');
    expect(screen.getByText('Run tests')).toHaveClass('text-warn');
    expect(card).toHaveTextContent('waiting for approval');
    act(() => useSessionStore.setState({ meta: metadata({ tool_output: 'inline' }) }));
    expect(screen.queryByTestId('tool-call-list')).toBeNull();
    expect(screen.getAllByTestId('tool-card')).toHaveLength(4);
  });

  it('rolls the last four forward and keeps earlier detail open across appends', async () => {
    const fetchMock = mockFetch({ [DETAIL_PATH]: () => jsonResponse(detailPayload()) });
    const release = vi.fn();
    const view = (count: number) => feed(tools.slice(0, count), release);
    const labels = () => screen.getAllByText(/^Read file/).map(node => node.textContent);
    const { rerender } = render(view(6));
    const toggle = screen.getByTestId('tool-group-toggle');
    expect(toggle).toHaveTextContent('2 earlier tool calls');
    expect(labels()).toEqual(tools.slice(2, 6).map(item => item.lines[0]));
    rerender(view(7));
    expect(toggle).toHaveTextContent('3 earlier tool calls');
    expect(labels()).toEqual(tools.slice(3, 7).map(item => item.lines[0]));
    fireEvent.click(toggle);
    expect(release).toHaveBeenCalledTimes(1);
    expect(toggle).toHaveTextContent('Hide earlier');
    expect(labels()).toHaveLength(7);
    fireEvent.click(toggle);
    expect(labels()).toEqual(tools.slice(3, 7).map(item => item.lines[0]));
    fireEvent.click(toggle);
    expect(fetchMock.calls).toHaveLength(0);
    fireEvent.click(screen.getByText('Read file1'));
    expect(release).toHaveBeenCalledTimes(3);
    await screen.findByText('hello from terminal');
    rerender(view(8));
    expect(screen.getAllByTestId('tool-card')).toHaveLength(8);
    expect(screen.getAllByTestId('tool-card')[0]).toContainElement(screen.getByTestId('tool-card-body'));
    expect(fetchMock.calls).toHaveLength(1);
    // Hiding earlier collapses an opened earlier call cleanly back to the newest four.
    fireEvent.click(screen.getByTestId('tool-group-toggle'));
    expect(labels()).toEqual(tools.slice(4, 8).map(item => item.lines[0]));
    expect(screen.queryByTestId('tool-card-body')).toBeNull();
  });

  it('keeps an explicitly opened call mounted and focused when newer calls roll the list forward', async () => {
    const fetchMock = mockFetch({ [DETAIL_PATH]: () => jsonResponse(detailPayload()) });
    const view = (count: number) => feed(tools.slice(0, count));
    const labels = () => screen.getAllByText(/^Read file/).map(node => node.textContent);
    const { rerender } = render(view(4));
    const firstButton = screen.getByRole('button', { name: /Read file1, expand/ });
    firstButton.focus();
    fireEvent.click(firstButton);
    await screen.findByText('hello from terminal');

    // Tool 5 and 6 arrive while tool 1 is open: tool 1 stays mounted, open, and focused.
    rerender(view(6));
    expect(screen.getByRole('button', { name: /Read file1, collapse/ })).toBe(firstButton);
    expect(document.activeElement).toBe(firstButton);
    expect(screen.getByTestId('tool-card-body')).toHaveTextContent('hello from terminal');
    expect(screen.getAllByTestId('tool-card')).toHaveLength(6);
    expect(screen.queryByTestId('tool-group-toggle')).toBeNull();
    expect(fetchMock.calls).toHaveLength(1);

    // Closing tool 1 restores the newest-4 fold cleanly.
    fireEvent.click(firstButton);
    expect(screen.queryByTestId('tool-card-body')).toBeNull();
    expect(screen.getByTestId('tool-group-toggle')).toHaveTextContent('2 earlier tool calls');
    expect(labels()).toEqual(tools.slice(2, 6).map(item => item.lines[0]));
  });

  it('preserves repeated spaces in compact tool titles', () => {
    const exact = (text: string) => text;
    render(feed([toolEntry({ id: 1, stable_id: 'space-1', lines: ['Read a  b.txt'] })]));
    const label = screen.getByText('Read a  b.txt', { normalizer: exact });
    expect(label).toHaveClass('whitespace-pre', 'text-ellipsis');
    expect(label).not.toHaveClass('truncate');
  });

  it('wraps the recipients of a message summary and still clips other tool titles', () => {
    const name = `${'a'.repeat(64)} · 12345678`;
    render(feed([
      toolEntry({ id: 1, stable_id: 'msg-1', lines: [`mj_send_message ${name}, Other +2`] }),
      toolEntry({ id: 2, stable_id: 'run-1', lines: ['Run tests'] }),
    ]));
    const message = screen.getByText(`mj_send_message ${name}, Other +2`);
    expect(message).toHaveClass('whitespace-pre-wrap', 'break-words');
    expect(message).not.toHaveClass('text-ellipsis');
    expect(screen.getByText('Run tests')).toHaveClass('whitespace-pre', 'text-ellipsis');
  });

  it('preserves open tool details across approval resolution, list merges, splits, and inline switches', async () => {
    mockFetch({
      '/api/v1/sessions/s1/items/tool-2/detail': () => jsonResponse(detailPayload({ cmd: 'approval-cmd' })),
      '/api/v1/sessions/s1/items/tool-3/detail': () => jsonResponse(detailPayload({ cmd: 'right-cmd' })),
    });
    const approval = toolEntry({
      id: 2,
      stable_id: 'tool-2',
      tone: 'approval',
      tool_status: 'waiting for approval',
      lines: ['Read file2'],
    });
    const release = vi.fn();
    const initial = [tools[0], approval, ...tools.slice(2, 6)];
    const { rerender } = render(feed(initial, release));
    expect(screen.getAllByTestId('tool-call-list')).toHaveLength(2);

    // Open both the standalone approval card and the first call of the right-hand list.
    fireEvent.click(screen.getByRole('button', { name: /Read file2, expand/ }));
    fireEvent.click(screen.getByRole('button', { name: /Read file3, expand/ }));
    await waitFor(() => expect(screen.getAllByTestId('tool-card-body')).toHaveLength(2));

    // Resolving approval merges both lists into one (with 4 newer calls after tool-2) using fresh objects.
    const resolved = [
      { ...tools[0] },
      { ...approval, tone: 'running', tool_status: 'running', updated_seq: 9 },
      ...tools.slice(2, 6).map(item => ({ ...item })),
    ];
    rerender(feed(resolved, release));
    expect(screen.getAllByTestId('tool-call-list')).toHaveLength(1);
    expect(screen.getByRole('button', { name: /Read file2, collapse/ })).toHaveAttribute('aria-expanded', 'true');
    expect(screen.getByRole('button', { name: /Read file3, collapse/ })).toHaveAttribute('aria-expanded', 'true');
    expect(screen.getByTestId('tool-group-toggle')).toHaveTextContent('1 earlier tool call');
    expect(screen.getAllByTestId('tool-card-body')).toHaveLength(2);

    // Switching grouped -> inline -> grouped keeps both calls open.
    act(() => useSessionStore.setState({ meta: metadata({ tool_output: 'inline' }) }));
    expect(screen.queryByTestId('tool-call-list')).toBeNull();
    expect(screen.getAllByTestId('tool-card-body')).toHaveLength(2);
    act(() => useSessionStore.setState({ meta: metadata({ tool_output: 'grouped' }) }));
    expect(screen.getAllByTestId('tool-call-list')).toHaveLength(1);
    expect(screen.getAllByTestId('tool-card-body')).toHaveLength(2);

    // Splitting back around approval keeps both calls open across the split.
    rerender(feed(initial.map(item => ({ ...item })), release));
    expect(screen.getAllByTestId('tool-call-list')).toHaveLength(2);
    expect(screen.getAllByTestId('tool-card-body')).toHaveLength(2);

    // Closing tool-2 after re-merge restores the newest-4 fold while keeping tool-3 open.
    rerender(feed(resolved, release));
    fireEvent.click(screen.getByRole('button', { name: /Read file2, collapse/ }));
    expect(screen.getByTestId('tool-group-toggle')).toHaveTextContent('2 earlier tool calls');
    expect(screen.queryByRole('button', { name: /Read file2/ })).toBeNull();
    expect(screen.getByRole('button', { name: /Read file3, collapse/ })).toHaveAttribute('aria-expanded', 'true');
    expect(screen.getAllByTestId('tool-card-body')).toHaveLength(1);
  });
});
