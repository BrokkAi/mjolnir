import { memo, useEffect, useState } from 'react';
import { AlertTriangle, ChevronDown, ChevronRight, LoaderCircle, Terminal } from 'lucide-react';
import { getToolDetail } from '../../api/client';
import type {
  BrowserToolPreview,
  BrowserTranscriptEntry,
  ChatEntry,
  JsonValue,
  TerminalOutputRecord,
  ToolCallDetailResponse,
  ToolPreviewLine,
  TranscriptBody,
} from '../../api/types';
import { UnifiedDiffView } from './UnifiedDiffView';
import { describeError, formatDuration } from './format';
import { onLanguageChange, t, tf, tn } from '../../l10n';
import { visiblePath, visibleText } from '../../visibleText';
import { entryKey } from '../../stores/useTranscriptStore';
import { useSessionStore } from '../../stores/useSessionStore';

/**
 * One tool call, one line until tapped.
 *
 * The expanded body is never rendered before the tap and never while
 * collapsed, which keeps long-output rows cheap. A row fetches its
 * full detail only while expanded and keeps a full response in the module
 * cache, keyed by the entry version, so collapsing and reopening an unchanged
 * card costs nothing while a later update to the same call fetches fresh
 * output. An unavailable response is never cached, so reopening retries.
 *
 * Each language has its own cache: a change of language replaces the map, and
 * a request writes to the map it started with, so an answer asked for in the
 * previous language is dropped with it.
 */

let detailCache = new Map<string, ToolCallDetailResponse>();
onLanguageChange(resetToolDetailCache);

function cacheKey(sessionId: string, stableId: string, version: string): string {
  return `${sessionId}\u0000${stableId}\u0000${version}`;
}

/** The part of the cache key that changes when the transcript updates the call. */
export function toolDetailVersion(entry: Pick<BrowserTranscriptEntry, 'updated_seq' | 'tool_status'>): string {
  return `${entry.updated_seq}\u0000${entry.tool_status ?? ''}`;
}

type DetailResult =
  | { key: string; response: ToolCallDetailResponse }
  | { key: string; error: string };

export interface ToolDetailState {
  detail: ToolCallDetailResponse | undefined;
  loading: boolean;
  error: string | null;
  retry: () => void;
}

/**
 * Fetches the full detail of one tool call while `enabled`. Each enable, entry
 * version change, or retry runs one request; results for another key are never
 * shown.
 */
export function useToolDetail(
  sessionId: string,
  stableId: string | undefined,
  version: string,
  enabled: boolean,
): ToolDetailState {
  const key = stableId ? cacheKey(sessionId, stableId, version) : undefined;
  const [result, setResult] = useState<DetailResult | undefined>();
  const [attempt, setAttempt] = useState(0);

  useEffect(() => {
    if (!enabled || !key || !stableId) return;
    const cache = detailCache;
    const cached = cache.get(key);
    if (cached) {
      setResult({ key, response: cached });
      return;
    }
    let cancelled = false;
    getToolDetail(sessionId, stableId).then(
      response => {
        if (response.status === 'full') cache.set(key, response);
        if (!cancelled) setResult({ key, response });
      },
      error => {
        if (!cancelled) setResult({ key, error: describeError(error) });
      },
    );
    return () => {
      cancelled = true;
    };
  }, [enabled, key, sessionId, stableId, attempt]);

  const current = result && result.key === key ? result : undefined;
  return {
    detail: current && 'response' in current ? current.response : undefined,
    loading: enabled && Boolean(key) && !current,
    error: current && 'error' in current ? current.error : null,
    retry: () => {
      setResult(undefined);
      setAttempt(count => count + 1);
    },
  };
}

/** Forget every fetched detail, including those still on their way. */
export function resetToolDetailCache(): void {
  detailCache = new Map();
}

export interface ToolCardProps {
  entry: BrowserTranscriptEntry;
  sessionId: string;
  /** Runs just before the card expands, so follow is released first. */
  onBeforeExpand: () => void;
  expanded: boolean;
  onToggleExpanded: (key: string) => void;
  compact?: boolean;
}

/** Whether a tool entry is waiting for approval and must stay outside collapsed lists. */
export function isApprovalTool(entry: Pick<BrowserTranscriptEntry, 'tone' | 'tool_status'>): boolean {
  return entry.tone === 'approval' || entry.tool_status === 'waiting for approval';
}

function toolStyle(entry: BrowserTranscriptEntry) {
  if (isApprovalTool(entry)) {
    return { dot: 'bg-warn', text: 'text-warn', badge: t('waiting for approval') };
  }
  switch (entry.tool_status) {
    case 'ended after interrupt':
      return { dot: 'bg-muted/70', text: 'text-muted', badge: t('ended after interrupt') };
    case 'done':
      return { dot: 'bg-muted/70', text: 'text-muted' };
    case 'failed':
      return { dot: 'bg-danger', text: 'text-danger' };
    default:
      return { dot: 'bg-warn animate-pulse', text: 'text-warn' };
  }
}

const STATUS_LABEL: Record<string, () => string> = {
  running: () => t('Tool running'),
  done: () => t('Tool done'),
  failed: () => t('Tool failed'),
};

/** The status dot's name for a screen reader; a status this viewer does not know is named as the server sends it. */
function statusLabel(status: string | undefined): string {
  if (!status) return t('Tool pending');
  return STATUS_LABEL[status]?.() ?? tf('Tool %s', status);
}

function formatJson(value: unknown): string {
  try {
    return JSON.stringify(value, null, 2);
  } catch {
    return '';
  }
}

function bodyText(body: TranscriptBody): string {
  switch (body.kind) {
    case 'system':
      return body.text;
    case 'terminal_output':
      return body.record.output;
    default:
      return '';
  }
}

function DisclosureBlock({ summary, body }: { summary: string[]; body: string[] }) {
  return (
    <section className="space-y-1">
      {summary.length > 0 && (
        <p className="break-words font-mono text-[11.5px] leading-relaxed text-muted">{summary.join('\n')}</p>
      )}
      {body.length > 0 && (
        <pre className="overflow-x-auto whitespace-pre rounded-md border border-line bg-bg/60 p-2 font-mono text-[12px] leading-[1.55] text-fg [overflow-anchor:none]">
          {body.join('\n')}
        </pre>
      )}
    </section>
  );
}

function ToolOutput({ record }: { record: TerminalOutputRecord }) {
  return (
    <div className="space-y-1">
      <div className="flex flex-wrap items-center gap-2 text-[11px] text-muted [overflow-wrap:anywhere]">
        <Terminal className="size-3" aria-hidden />
        <span className="font-mono">{record.terminal_id}</span>
        {typeof record.exit_code === 'number' && (
          <span className={record.exit_code === 0 ? 'text-ok' : 'text-danger'}>
            {tf('exit %d', record.exit_code)}
          </span>
        )}
        {record.signal && <span className="text-warn">{record.signal}</span>}
        {record.truncated && <span className="text-warn">{t('truncated')}</span>}
      </div>
      <pre className="max-h-96 overflow-auto whitespace-pre rounded-md border border-line bg-bg/60 p-2 font-mono text-[12px] leading-[1.55] text-fg [overflow-anchor:none]">
        {record.output}
      </pre>
    </div>
  );
}

function ChatEntryOutput({ entry }: { entry: ChatEntry }) {
  if (entry.tool_content.length === 0) return null;
  return (
    <pre className="max-h-96 overflow-auto whitespace-pre rounded-md border border-line bg-bg/60 p-2 font-mono text-[12px] leading-[1.55] text-fg [overflow-anchor:none]">
      {entry.tool_content.join('\n')}
    </pre>
  );
}

function hasContent(value: JsonValue | undefined): value is JsonValue {
  if (value === undefined || value === null) return false;
  if (typeof value === 'string') return value.length > 0;
  if (Array.isArray(value)) return value.length > 0;
  if (typeof value === 'object') return Object.keys(value).length > 0;
  return true;
}

function ToolInput({ value }: { value: JsonValue }) {
  return (
    <section className="space-y-1">
      <h4 className="text-[11px] font-medium uppercase tracking-wide text-muted">{t('Input')}</h4>
      <pre className="overflow-x-auto overflow-y-hidden whitespace-pre rounded-md border border-line bg-bg/60 p-2 font-mono text-[12px] leading-[1.55] text-fg [overflow-anchor:none]">
        {typeof value === 'string' ? value : formatJson(value)}
      </pre>
    </section>
  );
}

/**
 * The full detail of one tool call. Shared by the transcript card, history
 * rows, and the native-agent detail viewer, which fetch the same shape.
 */
export function ToolDetailBody({ detail }: { detail: ToolCallDetailResponse }) {
  if (detail.status === 'unavailable') {
    const summary = detail.summary;
    const summaryText = summary ? bodyText(summary) || formatJson(summary) : '';
    return (
      <div className="space-y-1.5 rounded-md border border-warn/40 bg-warn/10 p-2">
        <p className="flex items-center gap-1.5 text-[12px] text-warn">
          <AlertTriangle className="size-3.5" aria-hidden />
          {t('Full output is unavailable')}
        </p>
        <p className="break-words text-[12px] text-muted">{detail.unavailable_reason}</p>
        {summaryText && (
          <pre className="overflow-x-auto whitespace-pre rounded border border-line bg-bg/60 p-2 font-mono text-[12px] text-fg">
            {summaryText}
          </pre>
        )}
      </div>
    );
  }

  const extraBody = bodyText(detail.body);
  const terminalOutputs = detail.terminal_outputs;
  const duplicateBody = terminalOutputs.some(record => record.output && record.output === extraBody);
  const input = hasContent(detail.entry.tool_input)
    ? detail.entry.tool_input
    : hasContent(detail.call)
      ? detail.call
      : undefined;

  return (
    <div className="space-y-2">
      {input !== undefined && <ToolInput value={input} />}
      {detail.entry.tool_error && (
        <pre className="overflow-x-auto whitespace-pre rounded-md border border-danger/40 bg-danger/10 p-2 font-mono text-[12px] text-danger [overflow-anchor:none]">
          {detail.entry.tool_error}
        </pre>
      )}
      <ChatEntryOutput entry={detail.entry} />
      {terminalOutputs.map((record, index) => (
        <ToolOutput key={`${record.terminal_id}:${index}`} record={record} />
      ))}
      {extraBody && !duplicateBody && (
        <pre className="max-h-96 overflow-auto whitespace-pre rounded-md border border-line bg-bg/60 p-2 font-mono text-[12px] leading-[1.55] text-fg [overflow-anchor:none]">
          {extraBody}
        </pre>
      )}
      {detail.diffs.length > 0 && <UnifiedDiffView patches={detail.diffs} />}
    </div>
  );
}

function ToolPreview({ preview }: { preview: BrowserToolPreview }) {
  const renderLine = (line: ToolPreviewLine, key: string) => (
    line.error !== undefined ? (
      <div key={key} className="whitespace-pre-wrap break-words text-danger">
        {tf('Error: %s', line.error)}
      </div>
    ) : (
      // One row per output line, cut at the card's edge as the terminal does; opening the card shows it whole.
      <div key={key} className="overflow-hidden text-ellipsis whitespace-pre">{line.text ?? ''}</div>
    )
  );
  return (
    <div
      className="border-t border-line/60 px-2.5 py-1.5 font-mono text-[12px] leading-[1.55] text-fg [overflow-anchor:none]"
      data-testid="tool-preview"
    >
      <div className="ml-2 space-y-0.5 border-l border-line/60 pl-2">
        {preview.head.map((line, index) => renderLine(line, `head:${index}`))}
        {preview.omitted ? (
          <div className="text-muted">{tn(preview.omitted, '… +%d line', '… +%d lines', preview.omitted)}</div>
        ) : null}
        {preview.tail.map((line, index) => renderLine(line, `tail:${index}`))}
      </div>
    </div>
  );
}

function ToolCardImpl({ entry, sessionId, onBeforeExpand, compact, expanded, onToggleExpanded }: ToolCardProps) {
  const inlineTools = useSessionStore(state => state.meta?.tool_output === 'inline');
  const displayLabel = inlineTools
    ? (entry.tool_title || entry.lines[0] || entry.label)
    : entry.lines[0] || entry.label;
  // A message summary ends in the recipients' names, whose generated ID suffix must not be cut off.
  const wrapsRecipients = displayLabel.startsWith('mj_send_message ');
  const style = toolStyle(entry);
  const stableId = entry.stable_id;
  const trimmed = Boolean(entry.tool_detail_trimmed);
  const { detail, loading, error: detailError, retry } = useToolDetail(
    sessionId,
    stableId,
    toolDetailVersion(entry),
    expanded,
  );

  const onToggle = () => {
    if (!expanded) onBeforeExpand();
    onToggleExpanded(entryKey(entry));
  };

  const duration =
    entry.tool_ended_at_ms != null && entry.recorded_at_ms != null
      ? formatDuration(entry.tool_ended_at_ms - entry.recorded_at_ms)
      : null;
  const disclosures = entry.disclosures ?? [];

  return (
    <article
      className={compact ? undefined : `rounded-lg border [overflow-anchor:none] ${
        isApprovalTool(entry) ? 'border-warn/50 bg-warn/10' : 'border-line bg-surface'
      }`}
      data-tool-card
      data-testid="tool-card"
      data-layout={inlineTools ? 'inline' : 'grouped'}
    >
      <button
        type="button"
        onClick={onToggle}
        aria-expanded={expanded}
        aria-label={expanded ? tf('%s, collapse', displayLabel || t('Tool call')) : tf('%s, expand', displayLabel || t('Tool call'))}
        className={`flex w-full items-center gap-2 px-2.5 py-1.5 text-left hover:bg-raised/60 ${
          compact ? 'min-h-9 sm:min-h-8' : 'min-h-11'
        }`}
      >
        <span
          role="img"
          aria-label={style.badge ?? statusLabel(entry.tool_status)}
          className={`size-2 shrink-0 rounded-full ${style.dot}`}
        />
        <span className={`shrink-0 font-mono text-[10.5px] uppercase tracking-wide ${style.text}`}>
          {entry.glyph || t('tool')}
        </span>
        <span className={`min-w-0 flex-1 font-mono text-[13px] ${wrapsRecipients ? 'whitespace-pre-wrap break-words' : 'overflow-hidden text-ellipsis whitespace-pre'} ${style.text}`}>{visibleText(displayLabel)}</span>
        {style.badge && (
          <span className={`max-w-[40%] rounded bg-raised px-1.5 py-0.5 text-[10px] ${style.text}`}>{style.badge}</span>
        )}
        {entry.diffstats && entry.diffstats.length > 0 && (
          <span className="hidden max-w-[35%] items-center gap-1 overflow-hidden sm:flex">
            {entry.diffstats.slice(0, 3).map(stat => (
              <span
                key={stat.path}
                title={visiblePath(stat.path)}
                className="inline-flex min-w-0 items-center gap-1 rounded border border-line bg-bg px-1.5 py-0.5 font-mono text-[10.5px]"
              >
                <span className="max-w-32 overflow-hidden text-ellipsis whitespace-pre text-muted">{visiblePath(stat.path.split('/').pop() || stat.path)}</span>
                <span className="text-ok">+{stat.insertions}</span>
                <span className="text-danger">-{stat.deletions}</span>
              </span>
            ))}
          </span>
        )}
        {duration && <span className="shrink-0 text-[11px] tabular-nums text-muted">{duration}</span>}
        {trimmed && !expanded && (
          <span className="shrink-0 rounded bg-raised px-1.5 py-0.5 text-[10px] text-muted">{t('trimmed')}</span>
        )}
        <ChevronDown
          aria-hidden
          className={`size-4 shrink-0 text-muted transition-transform ${expanded ? 'rotate-180' : ''}`}
        />
      </button>
      {inlineTools && !expanded && entry.tool_preview && (
        <ToolPreview preview={entry.tool_preview} />
      )}
      {expanded && (
        <div className="space-y-2 border-t border-line px-2.5 py-2 text-[13px] [overflow-anchor:none]" data-testid="tool-card-body">
          {disclosures.length > 0 && (
            <div className="space-y-2">
              {disclosures.map((disclosure, index) => (
                <DisclosureBlock key={index} summary={disclosure.summary} body={disclosure.body} />
              ))}
            </div>
          )}
          {entry.lines.length > 0 && (
            <pre className="overflow-x-auto whitespace-pre rounded-md border border-line bg-bg/60 p-2 font-mono text-[12px] leading-[1.55] text-fg [overflow-anchor:none]">
              {entry.lines.join('\n')}
            </pre>
          )}
          {stableId && loading && (
            <p className="flex items-center gap-2 text-xs text-muted" role="status">
              <LoaderCircle className="size-3.5 animate-spin" aria-hidden />
              {t('Loading full tool output…')}
            </p>
          )}
          {stableId && detailError && (
            <div className="rounded-md border border-danger/40 bg-danger/10 p-2">
              <p role="alert" className="break-words text-[12px] text-danger">
                {tf('Could not load the full tool output: %s', detailError)}
              </p>
              <button
                type="button"
                onClick={retry}
                className="mt-1 rounded border border-line bg-surface px-2 py-1 text-[12px] text-fg"
              >
                {t('Try again')}
              </button>
            </div>
          )}
          {detail && <ToolDetailBody detail={detail} />}
        </div>
      )}
    </article>
  );
}

export const ToolCard = memo(
  ToolCardImpl,
  (prev, next) =>
    prev.entry === next.entry &&
    prev.sessionId === next.sessionId &&
    prev.onBeforeExpand === next.onBeforeExpand &&
    prev.expanded === next.expanded &&
    prev.onToggleExpanded === next.onToggleExpanded &&
    prev.compact === next.compact,
);
ToolCard.displayName = 'ToolCard';

export const DEFAULT_VISIBLE_TOOL_GROUP_SIZE = 4;

export interface ToolCallListProps {
  items: BrowserTranscriptEntry[];
  sessionId: string;
  onBeforeExpand: () => void;
  expandedTools: ReadonlySet<string>;
  onToggleTool: (key: string) => void;
  showAll: boolean;
  onToggleGroup: (items: BrowserTranscriptEntry[], showAll: boolean) => void;
  onCloseTools: (keys: ReadonlySet<string>) => void;
}

export const ToolCallList = memo(function ToolCallList({
  items,
  sessionId,
  onBeforeExpand,
  expandedTools,
  onToggleTool,
  showAll,
  onToggleGroup,
  onCloseTools,
}: ToolCallListProps) {
  const cutoff = Math.max(0, items.length - DEFAULT_VISIBLE_TOOL_GROUP_SIZE);
  let visibleStart = showAll ? 0 : cutoff;
  if (!showAll) {
    for (let i = 0; i < cutoff; i++) {
      if (expandedTools.has(entryKey(items[i]))) {
        visibleStart = i;
        break;
      }
    }
  }
  const hiddenCount = visibleStart;
  const showToggle = items.length > DEFAULT_VISIBLE_TOOL_GROUP_SIZE && (showAll || hiddenCount > 0);
  const visible = items.slice(visibleStart);
  const Chevron = showAll ? ChevronDown : ChevronRight;

  const toggleGroup = () => {
    if (!showAll) onBeforeExpand();
    onToggleGroup(items, !showAll);
    if (showAll && cutoff > 0) {
      onCloseTools(new Set(items.slice(0, cutoff).map(entryKey)));
    }
  };

  return (
    <div
      className="overflow-hidden rounded-lg border border-line/80 bg-surface divide-y divide-line/50 [overflow-anchor:none]"
      data-testid="tool-call-list"
    >
      {showToggle && (
        <button
          type="button"
          data-testid="tool-group-toggle"
          aria-expanded={showAll}
          onClick={toggleGroup}
          className="flex min-h-9 w-full items-center gap-1 px-2 text-xs text-muted hover:bg-raised/60 hover:text-fg sm:min-h-8"
        >
          <Chevron aria-hidden className="size-4" />
          {showAll ? t('Hide earlier') : tn(hiddenCount, '%d earlier tool call', '%d earlier tool calls', hiddenCount)}
        </button>
      )}
      {visible.map(entry => {
        const key = entryKey(entry);
        return (
          <ToolCard
            key={key}
            compact
            entry={entry}
            sessionId={sessionId}
            onBeforeExpand={onBeforeExpand}
            expanded={expandedTools.has(key)}
            onToggleExpanded={onToggleTool}
          />
        );
      })}
    </div>
  );
}, (prev, next) => {
  if (
    prev.sessionId !== next.sessionId ||
    prev.onBeforeExpand !== next.onBeforeExpand ||
    prev.onToggleTool !== next.onToggleTool ||
    prev.showAll !== next.showAll ||
    prev.onToggleGroup !== next.onToggleGroup ||
    prev.onCloseTools !== next.onCloseTools ||
    prev.items.length !== next.items.length
  ) {
    return false;
  }
  for (let i = 0; i < prev.items.length; i++) {
    if (prev.items[i] !== next.items[i]) return false;
    const key = entryKey(prev.items[i]);
    if (prev.expandedTools.has(key) !== next.expandedTools.has(key)) return false;
  }
  return true;
});
