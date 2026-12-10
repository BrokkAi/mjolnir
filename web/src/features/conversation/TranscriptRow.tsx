import { memo, useState, type Ref } from 'react';
import {
  AlertTriangle,
  Brain,
  ChevronDown,
  ListChecks,
  LoaderCircle,
} from 'lucide-react';
import { splitStreamingMarkdownBlocks } from './streamingMarkdown';
import { MarkdownContent } from '../../components/MarkdownContent';
import type { BrowserTranscriptEntry, TranscriptDisclosure } from '../../api/types';
import { ToolCard } from './ToolCard';
import { useThrottledValue } from './useThrottledValue';
import { STREAM_MARKDOWN_INTERVAL_MS } from './useConversationScroll';
import { TranscriptTimestamp } from './TranscriptTimestamp';
import { t, tc, tf, tn } from '../../l10n';

/**
 * One transcript row. The parent keys rows by the entry's durable identity and
 * this component's custom comparator stops every other row from re-rendering
 * while the newest reply streams.
 */

export interface TranscriptRowProps {
  entry: BrowserTranscriptEntry;
  sessionId: string;
  /** Only true for the assistant reply currently being written. */
  isStreaming: boolean;
  /** Runs before expanding a disclosure, so end-follow is released first. */
  onBeforeExpand: () => void;
  /** Attached to the streaming reply (never to any other row). */
  streamingRef?: Ref<HTMLDivElement>;
}

const ROLE_LABEL: Record<string, () => string> = {
  user: () => t('You'),
  agent: () => t('Assistant'),
  message: () => t('Message'),
  thought: () => t('Thinking'),
  plan: () => t('Plan'),
  'plan-proposal': () => t('Plan proposal'),
  system: () => t('System'),
  tool: () => t('Tool'),
};

function entryText(entry: BrowserTranscriptEntry): string {
  return entry.lines.join('\n');
}

function roleLabel(entry: BrowserTranscriptEntry): string {
  return entry.label || ROLE_LABEL[entry.role]?.() || entry.role;
}

function isErrorTone(tone: string): boolean {
  return tone === 'failed' || tone === 'error' || tone === 'danger';
}

const MemoMarkdownBlock = memo(function MemoMarkdownBlock({ text }: { text: string }) { return <MarkdownContent text={text} />; });

/** The newest reply re-parses Markdown at most ten times a second. */
function StreamingMarkdown({ text }: { text: string }) {
  const throttled = useThrottledValue(text, STREAM_MARKDOWN_INTERVAL_MS);
  const { stableBlocks, tail } = splitStreamingMarkdownBlocks(throttled);
  return <>{stableBlocks.map((block, index) => <MemoMarkdownBlock key={index} text={block} />)}{tail && <MarkdownContent text={tail} />}</>;
}

function Disclosure({ disclosure, onBeforeExpand }: { disclosure: TranscriptDisclosure; onBeforeExpand: () => void }) {
  const [open, setOpen] = useState(false);
  const heading = disclosure.summary[0] ?? t('Details');
  return (
    <div className="overflow-hidden rounded-md border border-line/70 bg-bg/40">
      <button
        type="button"
        aria-expanded={open}
        onClick={() => {
          if (!open) onBeforeExpand();
          setOpen(!open);
        }}
        className="flex min-h-8 w-full items-center gap-2 px-2 py-1 text-left text-[12px] text-muted hover:text-fg"
      >
        <ChevronDown
          aria-hidden
          className={`size-3.5 shrink-0 transition-transform ${open ? 'rotate-180' : ''}`}
        />
        <span className="min-w-0 flex-1 truncate font-mono">{heading}</span>
        {disclosure.summary.length > 1 && (
          <span className="shrink-0 text-[10px] text-muted">
            {tn(disclosure.summary.length, '%d line', '%d lines', disclosure.summary.length)}
          </span>
        )}
      </button>
      {open && disclosure.body.length > 0 && (
        <pre className="overflow-x-auto whitespace-pre border-t border-line/70 p-2 font-mono text-[12px] leading-[1.55] text-fg [overflow-anchor:none]">
          {disclosure.body.join('\n')}
        </pre>
      )}
    </div>
  );
}

function Disclosures({
  disclosures,
  onBeforeExpand,
}: {
  disclosures: TranscriptDisclosure[];
  onBeforeExpand: () => void;
}) {
  if (disclosures.length === 0) return null;
  return (
    <div className="mt-1.5 space-y-1">
      {disclosures.map((disclosure, index) => (
        <Disclosure key={index} disclosure={disclosure} onBeforeExpand={onBeforeExpand} />
      ))}
    </div>
  );
}

function AssistantRow({
  entry,
  isStreaming,
  onBeforeExpand,
  rowRef,
}: {
  entry: BrowserTranscriptEntry;
  isStreaming: boolean;
  onBeforeExpand: () => void;
  rowRef?: Ref<HTMLDivElement>;
}) {
  const text = entryText(entry);
  return (
    <article ref={rowRef} className="py-1" data-streaming={isStreaming ? 'true' : undefined}>
      <header className="mb-1 flex items-center gap-2 text-[11px] text-muted">
        <span aria-hidden className="text-accent">
          {entry.glyph || '•'}
        </span>
        <span className="font-medium">{roleLabel(entry)}</span>
        {isStreaming && (
          <LoaderCircle className="size-3 animate-spin text-accent" aria-label={t('Streaming')} />
        )}
        <span className="ml-auto" />
        <TranscriptTimestamp ms={entry.recorded_at_ms} />
      </header>
      {isStreaming ? <StreamingMarkdown text={text} /> : <MarkdownContent text={text} />}
      <Disclosures disclosures={entry.disclosures ?? []} onBeforeExpand={onBeforeExpand} />
    </article>
  );
}

function MessageRow({ entry, onBeforeExpand, rowRef }: {
  entry: BrowserTranscriptEntry;
  onBeforeExpand: () => void;
  rowRef?: Ref<HTMLDivElement>;
}) {
  const [open, setOpen] = useState(false);
  const text = entryText(entry);
  return (
    <article ref={rowRef} className="overflow-hidden rounded-lg border border-line/60 bg-surface/60 [overflow-anchor:none]" data-testid="message-receipt">
      <button
        type="button"
        aria-expanded={open}
        onClick={() => {
          if (!open) onBeforeExpand();
          setOpen(!open);
        }}
        className="flex min-h-9 w-full items-center gap-2 px-2.5 py-1.5 text-left text-[12px] text-muted hover:text-fg"
      >
        <span aria-hidden className="shrink-0 text-accent">{entry.glyph || '←'}</span>
        <span className={`min-w-0 flex-1 font-medium text-fg ${open ? 'whitespace-normal break-words' : 'truncate'}`}>
          {roleLabel(entry)}
        </span>
        <TranscriptTimestamp ms={entry.recorded_at_ms} />
        <ChevronDown aria-hidden className={`size-3.5 shrink-0 transition-transform ${open ? 'rotate-180' : ''}`} />
      </button>
      {open && (
        <div className="border-t border-line/60 px-3 py-2 [overflow-anchor:none]">
          {text && <MarkdownContent text={text} compact />}
          <Disclosures disclosures={entry.disclosures ?? []} onBeforeExpand={onBeforeExpand} />
        </div>
      )}
    </article>
  );
}

function UserRow({ entry, rowRef }: { entry: BrowserTranscriptEntry; rowRef?: Ref<HTMLDivElement> }) {
  return (
    <div ref={rowRef} className="flex justify-end py-1">
      <article className="max-w-[85%] min-w-0 rounded-2xl rounded-br-sm border border-line border-r-2 border-r-accent/70 bg-raised px-3 py-2">
        <header className="mb-0.5 flex items-center justify-end gap-2 text-[10.5px] text-muted">
          <span className="font-medium">{entry.generated ? 'Mjolnir' : roleLabel(entry)}</span> {/* l10n-ignore: the product name */}
          <TranscriptTimestamp ms={entry.recorded_at_ms} />
        </header>
        <MarkdownContent text={entryText(entry)} compact />
      </article>
    </div>
  );
}

function ThinkingRow({
  entry,
  onBeforeExpand,
  rowRef,
}: {
  entry: BrowserTranscriptEntry;
  onBeforeExpand: () => void;
  rowRef?: Ref<HTMLDivElement>;
}) {
  const [open, setOpen] = useState(false);
  const preview = entry.lines[0] ?? '';
  return (
    <article ref={rowRef} className="overflow-hidden rounded-lg border border-line/60 bg-surface/60">
      <button
        type="button"
        aria-expanded={open}
        onClick={() => {
          if (!open) onBeforeExpand();
          setOpen(!open);
        }}
        className="flex min-h-9 w-full items-center gap-2 px-2.5 py-1 text-left text-[12px] text-muted hover:text-fg"
      >
        <Brain className="size-3.5 shrink-0" aria-hidden />
        <span className="shrink-0 font-medium">{roleLabel(entry)}</span>
        {!open && <span className="min-w-0 flex-1 truncate opacity-80">{preview}</span>}
        {open && <span className="flex-1" />}
        <ChevronDown
          aria-hidden
          className={`size-3.5 shrink-0 transition-transform ${open ? 'rotate-180' : ''}`}
        />
      </button>
      {open && (
        <div className="border-t border-line/60 px-3 py-2">
          <MarkdownContent text={entryText(entry)} compact className="text-muted" />
        </div>
      )}
    </article>
  );
}

function SystemDisclosure({ disclosure, recordedAtMs, onBeforeExpand }: {
  disclosure: TranscriptDisclosure;
  recordedAtMs: number | null;
  onBeforeExpand: () => void;
}) {
  const [open, setOpen] = useState(false);
  const summaryLines = disclosure.summary.length > 0 ? disclosure.summary : [t('Details')];
  return (
    <div className="overflow-hidden rounded-lg border border-line/60 bg-surface/60 [overflow-anchor:none]">
      <button
        type="button"
        aria-expanded={open}
        onClick={() => {
          if (!open) onBeforeExpand();
          setOpen(!open);
        }}
        className="flex min-h-9 w-full items-start gap-2 px-2.5 py-1.5 text-left text-[12px] text-muted hover:text-fg"
      >
        <span className="min-w-0 flex-1 font-medium text-fg">
          {summaryLines.map((line, index) => (
            <span
              key={index}
              className={`block ${open ? 'whitespace-pre-wrap break-words' : 'truncate'}`}
            >
              {line}
            </span>
          ))}
        </span>
        <TranscriptTimestamp ms={recordedAtMs} />
        <ChevronDown aria-hidden className={`mt-0.5 size-3.5 shrink-0 transition-transform ${open ? 'rotate-180' : ''}`} />
      </button>
      {open && disclosure.body.length > 0 && (
        <pre className="overflow-x-auto whitespace-pre border-t border-line/60 px-3 py-2 font-mono text-[12px] text-fg [overflow-anchor:none]">
          {disclosure.body.join('\n')}
        </pre>
      )}
    </div>
  );
}

function SystemRow({ entry, onBeforeExpand, rowRef }: {
  entry: BrowserTranscriptEntry;
  onBeforeExpand: () => void;
  rowRef?: Ref<HTMLDivElement>;
}) {
  if (entry.disclosures && entry.disclosures.length > 0) {
    const heading = entry.lines[0] && entry.lines[0] !== 'Mailbox events:' ? entry.lines[0] : null;
    return (
      <article ref={rowRef} className="space-y-1">
        {heading && (
          <p className="px-1 text-[11px] font-medium text-muted">{heading}</p>
        )}
        {entry.disclosures.map((disclosure, index) => (
          <SystemDisclosure key={index} disclosure={disclosure} recordedAtMs={entry.recorded_at_ms} onBeforeExpand={onBeforeExpand} />
        ))}
      </article>
    );
  }
  return (
    <article ref={rowRef} className="px-1 py-0.5 text-center text-[12px] text-muted">
      <span aria-hidden className="mr-1">
        {entry.glyph || '—'}
      </span>
      <span className="whitespace-pre-wrap break-words">{entryText(entry)}</span>
      <TranscriptTimestamp ms={entry.recorded_at_ms} />
    </article>
  );
}

function ErrorRow({
  entry,
  onBeforeExpand,
  rowRef,
}: {
  entry: BrowserTranscriptEntry;
  onBeforeExpand: () => void;
  rowRef?: Ref<HTMLDivElement>;
}) {
  return (
    <article ref={rowRef} className="rounded-lg border border-danger/40 bg-danger/10 px-3 py-2">
      <header className="mb-1 flex items-center gap-2 text-[11px] text-danger">
        <AlertTriangle className="size-3.5" aria-hidden />
        <span className="font-medium">{roleLabel(entry)}</span>
        <TranscriptTimestamp ms={entry.recorded_at_ms} />
      </header>
      <div className="whitespace-pre-wrap break-words text-[13px] text-fg">{entryText(entry)}</div>
      <Disclosures disclosures={entry.disclosures ?? []} onBeforeExpand={onBeforeExpand} />
    </article>
  );
}

/**
 * A plan step's glyph is its status, so the viewer splits it off before showing
 * the text. Each step is its own row: a single Markdown paragraph would let
 * CommonMark fold every step into one run-on sentence on a phone.
 */
const PLAN_STEP = /^([✓●○]) /;

const PLAN_STEP_STATE: Record<string, { tone: string; label: () => string }> = {
  '✓': { tone: 'text-ok', label: () => tc('plan step', 'Completed') },
  '●': { tone: 'text-warn', label: () => tc('plan step', 'In progress') },
  '○': { tone: 'text-muted', label: () => tc('plan step', 'Pending') },
};

function PlanSteps({ lines }: { lines: string[] }) {
  return (
    <ul role="list" className="list-none space-y-1.5 text-[13px] leading-snug">
      {lines.map((line, index) => {
        const match = PLAN_STEP.exec(line);
        const state = match ? PLAN_STEP_STATE[match[1]] : undefined;
        return (
          <li key={index} className="flex gap-1.5">
            {state && (
              <>
                <span aria-hidden className={`w-3.5 shrink-0 text-center ${state.tone}`}>
                  {match?.[1]}
                </span>
                <span className="sr-only">{tf('%s: %s', state.label(), '')}</span>
              </>
            )}
            {match ? (
              <MarkdownContent
                text={line.slice(match[0].length)}
                compact
                className="min-w-0 flex-1 [&_p]:my-0"
              />
            ) : (
              <span className="min-w-0 break-words text-fg">{line}</span>
            )}
          </li>
        );
      })}
    </ul>
  );
}

function PlanRow({
  entry,
  onBeforeExpand,
  rowRef,
}: {
  entry: BrowserTranscriptEntry;
  onBeforeExpand: () => void;
  rowRef?: Ref<HTMLDivElement>;
}) {
  return (
    <article ref={rowRef} className="rounded-lg border border-accent/30 bg-accent/5 px-3 py-2">
      <header className="mb-1 flex items-center gap-2 text-[11px] text-accent">
        <ListChecks className="size-3.5" aria-hidden />
        <span className="font-medium">{roleLabel(entry)}</span>
        <TranscriptTimestamp ms={entry.recorded_at_ms} />
      </header>
      {entry.role === 'plan' ? (
        <PlanSteps lines={entry.lines} />
      ) : (
        <MarkdownContent text={entryText(entry)} compact />
      )}
      <Disclosures disclosures={entry.disclosures ?? []} onBeforeExpand={onBeforeExpand} />
    </article>
  );
}

function TranscriptRowImpl({
  entry,
  sessionId,
  isStreaming,
  onBeforeExpand,
  streamingRef,
}: TranscriptRowProps) {
  if (entry.role === 'tool') {
    return <ToolCard entry={entry} sessionId={sessionId} onBeforeExpand={onBeforeExpand} />;
  }
  if (entry.role === 'user') {
    return <UserRow entry={entry} rowRef={isStreaming ? streamingRef : undefined} />;
  }
  if (entry.role === 'message') {
    return <MessageRow entry={entry} onBeforeExpand={onBeforeExpand} rowRef={isStreaming ? streamingRef : undefined} />;
  }
  if (entry.role === 'thought') {
    return (
      <ThinkingRow entry={entry} onBeforeExpand={onBeforeExpand} rowRef={isStreaming ? streamingRef : undefined} />
    );
  }
  if (entry.role === 'system') {
    return isErrorTone(entry.tone) && !entry.disclosures?.length ? (
      <ErrorRow entry={entry} onBeforeExpand={onBeforeExpand} rowRef={isStreaming ? streamingRef : undefined} />
    ) : (
      <SystemRow entry={entry} onBeforeExpand={onBeforeExpand} rowRef={isStreaming ? streamingRef : undefined} />
    );
  }
  if (entry.role === 'plan' || entry.role === 'plan-proposal') {
    return (
      <PlanRow entry={entry} onBeforeExpand={onBeforeExpand} rowRef={isStreaming ? streamingRef : undefined} />
    );
  }
  if (isErrorTone(entry.tone)) {
    return (
      <ErrorRow entry={entry} onBeforeExpand={onBeforeExpand} rowRef={isStreaming ? streamingRef : undefined} />
    );
  }
  return (
    <AssistantRow
      entry={entry}
      isStreaming={isStreaming}
      onBeforeExpand={onBeforeExpand}
      rowRef={isStreaming ? streamingRef : undefined}
    />
  );
}

/**
 * Incremental transcript updates preserve the object identity of every
 * unchanged entry, so identity is the whole test: a replaced entry may keep its
 * id and sequence yet change content (a same-sequence presentation reset).
 */
export function sameTranscriptRowProps(prev: TranscriptRowProps, next: TranscriptRowProps): boolean {
  if (prev.sessionId !== next.sessionId) return false;
  if (prev.isStreaming !== next.isStreaming) return false;
  if (prev.onBeforeExpand !== next.onBeforeExpand) return false;
  if (prev.streamingRef !== next.streamingRef) return false;
  return prev.entry === next.entry;
}

export const TranscriptRow = memo(TranscriptRowImpl, sameTranscriptRowProps);
TranscriptRow.displayName = 'TranscriptRow';
