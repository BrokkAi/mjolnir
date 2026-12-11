import { useCallback } from 'react';
import { act, cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import type { BrowserTranscriptEntry } from '../../../api/types';
import { activeLocale } from '../../../l10n';
import { entryKey } from '../../../stores/useTranscriptStore';

/**
 * The memo boundary is the reason a streaming packet does not re-render every
 * earlier row. MarkdownContent is replaced with a call counter so a render of
 * an unchanged row is observable instead of inferred.
 */
const markdownCalls = vi.hoisted(() => ({ byText: new Map<string, number>() }));

vi.mock('../../../components/MarkdownContent', () => ({
  MarkdownContent: ({ text }: { text: string }) => {
    markdownCalls.byText.set(text, (markdownCalls.byText.get(text) ?? 0) + 1);
    return <div data-testid="markdown">{text}</div>;
  },
}));

import { entry } from '../../../test-utils';
import { sameTranscriptRowProps, streamingMarkdownIntervalMs, TranscriptRow } from '../TranscriptRow';
import { TranscriptDayProvider } from '../TranscriptTimestamp';

const datedOptions = {
  year: 'numeric', month: 'short', day: 'numeric', hour: '2-digit', minute: '2-digit',
} as const;

function Harness({ rows, streamingKey }: { rows: BrowserTranscriptEntry[]; streamingKey?: string }) {
  const release = useCallback(() => {}, []);
  return (
    <div>
      {rows.map(row => {
        const key = entryKey(row);
        return (
          <TranscriptRow
            key={key}
            entry={row}
            sessionId="s1"
            isStreaming={key === streamingKey}
            onBeforeExpand={release}
          />
        );
      })}
    </div>
  );
}

afterEach(cleanup);

describe('TranscriptRow', () => {
  it('adds the local date when an open transcript passes midnight', () => {
    vi.useFakeTimers();
    try {
      const recordedAt = new Date(2026, 10, 14, 23, 30);
      vi.setSystemTime(new Date(2026, 10, 14, 23, 59, 59));
      const row = entry(1, { role: 'agent', recorded_at_ms: recordedAt.getTime() });
      const { container } = render(<TranscriptDayProvider><Harness rows={[row]} /></TranscriptDayProvider>);
      const timestamp = container.querySelector('time');
      expect(timestamp?.textContent).toBe(recordedAt.toLocaleTimeString(activeLocale(), { hour: '2-digit', minute: '2-digit' }));
      act(() => vi.advanceTimersByTime(1000));
      expect(timestamp).toHaveTextContent(recordedAt.toLocaleString(activeLocale(), datedOptions));
    } finally {
      cleanup();
      vi.useRealTimers();
    }
  });

  it('opens and closes a message receipt, releasing follow only before opening', () => {
    const onBeforeExpand = vi.fn();
    const recordedAt = 1700000000000;
    const message = entry(1, { role: 'message', tone: 'error', label: 'From a child', glyph: '', recorded_at_ms: recordedAt, lines: ['**mail body**'] });
    render(<TranscriptRow entry={message} sessionId="s1" isStreaming={false} onBeforeExpand={onBeforeExpand} />);
    const receipt = screen.getByTestId('message-receipt');
    const button = within(receipt).getByRole('button');
    expect(button).toHaveAttribute('aria-expanded', 'false');
    expect(button).toHaveTextContent('From a child');
    expect(button).toHaveTextContent(new Date(recordedAt).toLocaleString(activeLocale(), datedOptions));
    expect(receipt).toHaveTextContent('←');
    expect(screen.queryByText('**mail body**')).not.toBeInTheDocument();
    fireEvent.click(button);
    expect(onBeforeExpand).toHaveBeenCalledTimes(1);
    expect(button).toHaveAttribute('aria-expanded', 'true');
    expect(screen.getByText('**mail body**')).toBeInTheDocument();
    fireEvent.click(button);
    expect(button).toHaveAttribute('aria-expanded', 'false');
    expect(screen.queryByText('**mail body**')).not.toBeInTheDocument();
    expect(onBeforeExpand).toHaveBeenCalledTimes(1);
  });

  it('shows mailbox event disclosures instead of raw lines and expands each independently', () => {
    const onBeforeExpand = vi.fn();
    const recordedAt = 1700000000000;
    const system = entry(1, {
      role: 'system', tone: 'system', recorded_at_ms: recordedAt, lines: ['Mailbox events:', '  - Mailbox event', '    private body'],
      disclosures: [
        { summary: ['Mailbox event'], body: ['private body'] },
        { summary: ['Another event'], body: ['another body'] },
      ],
    });
    render(<TranscriptRow entry={system} sessionId="s1" isStreaming={false} onBeforeExpand={onBeforeExpand} />);
    const button = screen.getByRole('button', { name: /Mailbox event/ });
    expect(button).toHaveAttribute('aria-expanded', 'false');
    expect(button).toHaveTextContent(new Date(recordedAt).toLocaleString(activeLocale(), datedOptions));
    expect(screen.queryByText('Mailbox events:')).not.toBeInTheDocument();
    expect(screen.queryByText('private body')).not.toBeInTheDocument();
    fireEvent.click(button);
    expect(onBeforeExpand).toHaveBeenCalledTimes(1);
    expect(screen.getByText('private body')).toBeInTheDocument();
    expect(screen.queryByText('another body')).not.toBeInTheDocument();
    fireEvent.click(button);
    expect(onBeforeExpand).toHaveBeenCalledTimes(1);
    expect(screen.queryByText('private body')).not.toBeInTheDocument();
  });

  it('keeps review override warning and all summary lines visible when collapsed', () => {
    const onBeforeExpand = vi.fn();
    const system = entry(1, {
      role: 'system',
      tone: 'system',
      lines: [
        'Before-push review override requested by the agent. The agent declined to fix these findings:',
        '- Finding: [P2] First finding',
        '- Finding: [P3] Second finding',
      ],
      disclosures: [
        {
          summary: ['- [P2] First finding', '- [P3] Second finding'],
          body: ['Before-push review override requested by the agent.', 'Reason: outside scope.'],
        },
      ],
    });
    render(<TranscriptRow entry={system} sessionId="s1" isStreaming={false} onBeforeExpand={onBeforeExpand} />);
    expect(screen.getByText(/Before-push review override requested/)).toBeInTheDocument();
    const button = screen.getByRole('button', { name: /First finding/ });
    expect(button).toHaveAttribute('aria-expanded', 'false');
    expect(button).toHaveTextContent('- [P2] First finding');
    expect(button).toHaveTextContent('- [P3] Second finding');
    expect(screen.queryByText(/Reason: outside scope/)).not.toBeInTheDocument();
    fireEvent.click(button);
    expect(onBeforeExpand).toHaveBeenCalledTimes(1);
    expect(screen.getByText(/Reason: outside scope/)).toBeInTheDocument();
  });

  it('keeps plain system entries inline', () => {
    const system = entry(1, { role: 'system', tone: 'system', lines: ['plain notice'] });
    render(<TranscriptRow entry={system} sessionId="s1" isStreaming={false} onBeforeExpand={() => {}} />);
    expect(screen.getByText('plain notice')).toBeInTheDocument();
    expect(screen.queryByRole('button')).not.toBeInTheDocument();
  });

  it('gives every plan step its own row and keeps its status', () => {
    const plan = entry(1, {
      role: 'plan',
      tone: 'plan',
      lines: ['✓ added the package', '● running the tests', '○ updating the docs'],
    });
    render(<TranscriptRow entry={plan} sessionId="s1" isStreaming={false} onBeforeExpand={() => {}} />);

    const steps = screen.getAllByRole('listitem');
    expect(steps).toHaveLength(3);
    expect(steps[0]).toHaveTextContent('Completed: added the package');
    expect(steps[1]).toHaveTextContent('In progress: running the tests');
    expect(steps[2]).toHaveTextContent('Pending: updating the docs');
    expect(steps[0].querySelector('.text-ok')).toHaveTextContent('✓');
    expect(steps[1].querySelector('.text-warn')).toHaveTextContent('●');
    expect(steps[2].querySelector('.text-muted')).toHaveTextContent('○');
  });

  it('does not re-render an unchanged row when another row streams', () => {
    const first = entry(1, { lines: ['first message'] });
    const second = entry(2, { lines: ['second message'] });
    const { rerender } = render(<Harness rows={[first, second]} />);
    expect(screen.getByText('first message')).toBeInTheDocument();
    markdownCalls.byText.clear();

    // The second entry grows; its object identity changes, the first's does not.
    const grown = { ...second, updated_seq: 3, lines: ['second message grows'] };
    rerender(<Harness rows={[first, grown]} />);

    expect(markdownCalls.byText.get('first message') ?? 0).toBe(0);
    expect(screen.getByText('second message grows')).toBeInTheDocument();
  });

  it('throttles a streaming reply without dropping its final text', async () => {
    const first = entry(1, { lines: ['stable row'] });
    const streaming = entry(2, { lines: ['partial'] });
    const { rerender } = render(<Harness rows={[first, streaming]} streamingKey={entryKey(streaming)} />);
    markdownCalls.byText.clear();

    const grown = { ...streaming, updated_seq: 9, lines: ['partial reply complete'] };
    rerender(<Harness rows={[first, grown]} streamingKey={entryKey(grown)} />);

    await waitFor(() => expect(screen.getByText('partial reply complete')).toBeInTheDocument());
    expect(markdownCalls.byText.get('stable row') ?? 0).toBe(0);
  });

  it('re-renders a replaced entry that keeps its id and sequence, but not the same object', () => {
    const original = entry(1, { stable_id: 'msg-1', lines: ['before reset'] });
    const { rerender } = render(<Harness rows={[original]} />);
    expect(screen.getByText('before reset')).toBeInTheDocument();
    markdownCalls.byText.clear();

    rerender(<Harness rows={[original]} />);
    expect(markdownCalls.byText.size).toBe(0);

    const replaced = { ...original, lines: ['after reset'] };
    expect(replaced.updated_seq).toBe(original.updated_seq);
    rerender(<Harness rows={[replaced]} />);
    expect(screen.getByText('after reset')).toBeInTheDocument();
  });

  it('compares the entry by identity and the other props by value', () => {
    const base = {
      entry: entry(1, { stable_id: 'msg-1' }),
      sessionId: 's1',
      isStreaming: false,
      onBeforeExpand: () => {},
    };
    expect(sameTranscriptRowProps(base, { ...base })).toBe(true);
    expect(sameTranscriptRowProps(base, { ...base, entry: { ...base.entry } })).toBe(false);
    expect(sameTranscriptRowProps(base, { ...base, isStreaming: true })).toBe(false);
    expect(sameTranscriptRowProps(base, { ...base, sessionId: 's2' })).toBe(false);
  });
});

it('scales Markdown throttling with message length', () => {
  expect(streamingMarkdownIntervalMs(0)).toBe(100);
  expect(streamingMarkdownIntervalMs(2000)).toBe(100);
  expect(streamingMarkdownIntervalMs(10000)).toBe(500);
  expect(streamingMarkdownIntervalMs(20000)).toBe(1000);
  expect(streamingMarkdownIntervalMs(40000)).toBe(1000);
});
