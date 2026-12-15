// One Activity card with expandable messages and notification actions.

import { BellOff, ChevronDown, ChevronUp } from 'lucide-react';
import { useEffect, useLayoutEffect, useRef, useState } from 'react';
import { getNotificationMessage } from '../../api/client';
import type {
  NotificationMessageSelector,
  NotificationStackEntry,
  SessionRow,
} from '../../api/types';
import { MarkdownContent } from '../../components/MarkdownContent';
import { t, tc, tf } from '../../l10n';
import { useUiStore } from '../../stores/useUiStore';
import {
  badgeLabel,
  badgeTone,
  entrySelector,
  formSelector,
  dismissalTarget,
  notificationsIgnored,
  priorityDestination,
  relativeTime,
  type InboxItem,
} from './notificationsLogic';

function messageOf(error: unknown): string {
  return error instanceof Error ? error.message : String(error);
}

export function LazyMessage({
  sessionId,
  selector,
  summary = false,
  expanded = false,
}: {
  sessionId: string;
  selector: NotificationMessageSelector;
  summary?: boolean;
  expanded?: boolean;
}) {
  const ref = useRef<HTMLDivElement>(null);
  const [visible, setVisible] = useState(!summary);
  useEffect(() => { if (expanded) setVisible(true); }, [expanded]);
  useEffect(() => {
    if (!summary || !ref.current) return;
    if (typeof IntersectionObserver === 'undefined') return;
    const observer = new IntersectionObserver(entries => { if (entries.some(entry => entry.isIntersecting)) { setVisible(true); observer.disconnect(); } });
    observer.observe(ref.current);
    return () => observer.disconnect();
  }, [summary]);
  const [text, setText] = useState<string | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [attempt, setAttempt] = useState(0);
  const selectorKey = JSON.stringify(selector);

  useEffect(() => {
    if (!visible) return;
    let cancelled = false;
    setText(null);
    setError(null);
    getNotificationMessage(sessionId, selector).then(
      answer => {
        if (!cancelled) setText(answer.text || '');
      },
      failure => {
        if (!cancelled) setError(messageOf(failure));
      },
    );
    return () => {
      cancelled = true;
    };
  }, [sessionId, selectorKey, attempt, visible]); // eslint-disable-line react-hooks/exhaustive-deps

  useLayoutEffect(() => {
    if (text !== null || error !== null) {
      ref.current?.dispatchEvent(new Event('activity-message-settled', { bubbles: true }));
    }
  }, [text, error]);

  const renderMessage = () => {
    if (!visible) return <div className="h-5" />;
    if (summary && !expanded && text !== null) return <p className="mt-1 line-clamp-2 whitespace-pre-wrap break-words text-[13px] text-fg">{text || t('Message not available.')}</p>;
    if (error) {
      return (
        <div className="mt-2 rounded-lg border border-danger/40 bg-danger/10 p-2">
          <p role="alert" className="break-words text-[13px] text-danger">
            {tf('Could not read the message: %s', error)}
          </p>
          <button
            type="button"
            onClick={() => setAttempt(value => value + 1)}
            className="mt-1 min-h-9 rounded border border-line bg-surface px-2 text-xs font-semibold text-fg"
          >
            {t('Retry')}
          </button>
        </div>
      );
    }
    if (text === null) {
      return (
        <p role="status" data-message-loading className="mt-2 text-[13px] text-muted">
          {t('Loading message…')}
        </p>
      );
    }
    return (
      <div className="mt-2 rounded-lg border border-line bg-bg p-3">
        <MarkdownContent text={text || t('Message not available.')} compact />
      </div>
    );
  };
  return <div ref={ref}>{renderMessage()}</div>;
}

function StackEntryRow({
  row,
  entry,
  expanded,
  onToggle,
}: {
  row: SessionRow;
  entry: NotificationStackEntry;
  expanded: boolean;
  onToggle: () => void;
}) {
  const key = `entry:${entry.completed_ordinal}`;
  return (
    <div className="flex min-w-0 items-start gap-2">
      <div className="min-w-0 flex-1" data-message-key={key}>
        <LazyMessage sessionId={row.id} selector={entrySelector(entry)} summary expanded={expanded} />
      </div>
      <button
        type="button"
        onClick={onToggle}
        aria-expanded={expanded}
        aria-label={expanded ? t('Hide full message') : t('Show full message')}
        className="inline-flex min-h-8 shrink-0 items-center gap-1 rounded px-1 text-xs font-semibold text-accent"
      >
        {expanded ? <ChevronUp className="size-3.5" aria-hidden /> : <ChevronDown className="size-3.5" aria-hidden />}
        {expanded ? t('Hide') : tc('show message', 'Read')}
      </button>
    </div>
  );
}

export interface NotificationItemProps {
  item: InboxItem;
  workspaceName?: string;
  now: number;
  onDismiss: (row: SessionRow) => Promise<void>;
  onMute: (row: SessionRow) => Promise<void>;
  part: 'entry' | 'form' | 'fallback';
  completion?: NotificationStackEntry;
  showHeader?: boolean;
  showDismiss?: boolean;
}

export function NotificationItem({ item, workspaceName, now, onDismiss, onMute, part, completion, showHeader = true, showDismiss = true }: NotificationItemProps) {
  const navigate = useUiStore(state => state.navigate);
  const { row, timestamp } = item;
  const badge = completion?.kind ?? (part === 'form' ? 'needs_input' : item.badge);
  const card = row.notification_card;
  const target = dismissalTarget(row);
  const [busy, setBusy] = useState<'dismiss' | 'mute' | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [expanded, setExpanded] = useState(false);
  const toggle = () => setExpanded(current => !current);

  const destination = priorityDestination(row);
  const open = () => navigate(destination);

  const dismiss = async () => {
    if (!target || busy) return;
    setBusy('dismiss');
    setError(null);
    try {
      await onDismiss(row);
    } catch (failure) {
      setError(messageOf(failure));
    } finally {
      setBusy(null);
    }
  };

  const mute = async () => {
    if (busy) return;
    setBusy('mute');
    setError(null);
    try {
      await onMute(row);
    } catch (failure) {
      setError(messageOf(failure));
    } finally {
      setBusy(null);
    }
  };

  const form = card?.form ?? null;
  const formSelectorValue = formSelector(row);
  const fallbackPreview = row.launch_error || row.question_message || row.activity || '';
  const failure = part === 'fallback' && (badge === 'failed' || badge === 'unreachable');
  const showActions = showDismiss || failure;

  return (
    <article
      data-testid={`notification-${row.id}`}
      className={`min-w-0 ${showHeader ? 'border-t border-line pt-3' : 'pt-0'}`}
    >
      {showHeader && <div className="flex min-w-0 flex-wrap items-center gap-x-2 gap-y-1 text-xs text-muted">
        <button type="button" data-priority-session-name onClick={open} className="min-w-0 break-words text-left text-sm font-semibold text-fg hover:text-accent">{row.title || row.id}</button>
        {workspaceName && <span>{workspaceName}</span>}
        {row.project_label && <span>{row.project_label}</span>}
        <span className={`rounded-full border px-2 py-0.5 text-[11px] font-semibold ${badgeTone(badge)}`}>{badgeLabel(badge)}</span>
        <span>{relativeTime(timestamp, now)}</span>
      </div>}

      <div className="mt-1 flex min-w-0 items-start gap-2">
        {!showHeader && <span className={`shrink-0 rounded px-1 text-[11px] font-semibold ${badgeTone(badge)}`}>{badgeLabel(badge)}</span>}
        <div className="min-w-0 flex-1 space-y-1">
          {part === 'entry' && completion && (
            <StackEntryRow row={row} entry={completion} expanded={expanded} onToggle={toggle} />
          )}
          {form && part === 'form' && (
            <div className="min-w-0">
              <div className="flex min-w-0 items-start gap-2">
                {!expanded && <p className="min-w-0 flex-1 line-clamp-2 break-words text-[13px] text-fg">{form.message}</p>}
                <button
                  type="button"
                  onClick={toggle}
                  aria-expanded={expanded}
                  aria-label={expanded ? t('Hide form message') : t('Show form message')}
                  className="inline-flex min-h-8 shrink-0 items-center gap-1 rounded px-1 text-xs font-semibold text-accent"
                >
                  {expanded ? <ChevronUp className="size-3.5" aria-hidden /> : <ChevronDown className="size-3.5" aria-hidden />}
                  {expanded ? t('Hide') : tc('show message', 'Read')}
                </button>
              </div>
              {expanded &&
                (formSelectorValue ? (
                  <LazyMessage sessionId={row.id} selector={formSelectorValue} />
                ) : (
                  <div className="mt-2 rounded-lg border border-line bg-bg p-3">
                    <MarkdownContent text={form.message || t('Message not available.')} compact />
                  </div>
                ))}
            </div>
          )}
          {part === 'fallback' && fallbackPreview && (
            <p className="line-clamp-3 min-w-0 break-words whitespace-pre-wrap text-[13px] leading-relaxed text-fg">
              {fallbackPreview}
            </p>
          )}
          {part === 'fallback' && !fallbackPreview && (showHeader || !failure) && (
            <p className="text-[13px] text-muted">
              {row.has_error || row.launch_error
                ? t('This session failed and may need a retry.')
                : t('This session needs a person.')}
            </p>
          )}
        </div>
      </div>

      {error && <p role="alert" className="mt-2 break-words text-[13px] font-medium text-danger">{error}</p>}

      {showActions && <details className="mt-1">
        <summary className="cursor-pointer text-xs font-semibold text-muted">{t('Actions')}</summary>
        <div className="mt-1 flex flex-wrap items-center gap-2">
          <button
            type="button"
            onClick={open}
            className="min-h-8 rounded border border-line px-2 text-xs font-semibold text-fg"
          >
            {destination.name === 'resume' ? t('Resume session') : t('Open conversation')}
          </button>
          {showDismiss && <button
            type="button"
            onClick={() => void dismiss()}
            disabled={!target || busy !== null}
            className="min-h-8 rounded border border-line bg-raised px-2 text-xs font-semibold text-fg disabled:opacity-40"
          >
            {busy === 'dismiss' ? t('Dismissing…') : t('Dismiss')}
          </button>}
          <button
            type="button"
            onClick={() => void mute()}
            disabled={busy !== null}
            aria-pressed={notificationsIgnored(row)}
            className="inline-flex min-h-8 items-center gap-1.5 rounded border border-line bg-raised px-2 text-xs font-semibold text-fg disabled:opacity-40"
          >
            <BellOff className="size-4" aria-hidden />
            {busy === 'mute'
              ? t('Saving…')
              : notificationsIgnored(row)
                ? t('Unmute')
                : t('Mute')}
          </button>
        </div>
      </details>}
    </article>
  );
}
