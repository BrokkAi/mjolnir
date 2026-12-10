// A live vanilla elicitation inside Priority: the same ElicitationHost the
// conversation mounts above its composer, so drafts, validation and
// submission stay single-owner. The daemon may publish the form on an
// unmuted ancestor while a muted subagent holds the request
// (`notification_card.holder` / `form_holder`); answer against the holder.
// A summary holder cannot answer yet — it shows the published card message
// while its detail loads, then goes live.

import { useEffect, useState } from 'react';
import { isSummaryRow, type SessionRow } from '../../api/types';
import { useSessionStore } from '../../stores/useSessionStore';
import { useUiStore } from '../../stores/useUiStore';
import { ElicitationHost } from '../elicitation/ElicitationHost';
import { elicitationTimestamp, openRouteFor, relativeTime } from './notificationsLogic';

function messageOf(error: unknown): string {
  return error instanceof Error ? error.message : String(error);
}

export interface InlineElicitationCardProps {
  row: SessionRow;
  workspaceName?: string;
  now?: number;
  active?: boolean;
  /** Standalone Decisions card, or a section nested in an Activity card. */
  variant?: 'standalone' | 'embedded';
  /** Activity cards already carry their Open button; Decisions show their own. */
  showOpenButton?: boolean;
}

export function InlineElicitationCard({
  row,
  workspaceName,
  now,
  active = false,
  variant = 'standalone',
  showOpenButton = true,
}: InlineElicitationCardProps) {
  const navigate = useUiStore(state => state.navigate);
  // The published row may be an ancestor; the holder owns the request.
  // A cached detail row can also be stale (e.g. a later summary or
  // `detail_changed` event advertised a new question without updating
  // `pending_elicitations`), so refresh whenever detail is missing or stale.
  const holderId = row.notification_card?.holder ?? row.form_holder ?? row.id;
  const holderRow =
    useSessionStore(state => state.sessionsById[holderId]) ??
    (holderId === row.id ? row : undefined);
  const holderStale = useSessionStore(state => state.staleDetailIds[holderId] === true);
  const detail = holderRow && !isSummaryRow(holderRow) ? holderRow : undefined;
  const needsDetail = detail === undefined || holderStale;
  const [attempt, setAttempt] = useState(0);
  const [error, setError] = useState<string | null>(null);
  const [loading, setLoading] = useState(needsDetail);

  useEffect(() => {
    if (!needsDetail) {
      setLoading(false);
      return;
    }
    let cancelled = false;
    setLoading(true);
    setError(null);
    useSessionStore
      .getState()
      .ensureSessionDetail(holderId)
      .then(() => {
        if (!cancelled) setLoading(false);
      })
      .catch((failure: unknown) => {
        if (!cancelled) {
          setLoading(false);
          setError(messageOf(failure));
        }
      });
    return () => {
      cancelled = true;
    };
  }, [attempt, holderId, needsDetail]);

  const targetRow = holderRow ?? row;
  const resume = openRouteFor(targetRow) === 'resume';
  const publishedRequestId = row.notification_card?.form?.request_id;
  const pending = detail?.pending_elicitations ?? [];
  const matchingPending = publishedRequestId
    ? pending.filter(request => request.id === publishedRequestId)
    : pending;
  // Keep ElicitationHost mounted for the same published request even while a
  // background detail refresh runs, so typing focus and open mobile sheets are
  // preserved. Only show the loading/retry state when the published request is
  // not yet present in detail.
  const canAnswer = Boolean(detail?.capabilities.open && matchingPending.length > 0);
  const publishedMessage =
    row.notification_card?.form?.message ||
    matchingPending[0]?.message ||
    row.question_message ||
    row.activity ||
    '';

  const open = () => {
    const workspaceId = targetRow.workspace_id ?? row.workspace_id;
    if (resume && workspaceId) {
      navigate({ name: 'resume', workspaceId, sessionId: holderId, from: 'priority' });
    } else {
      navigate({ name: 'conversation', sessionId: holderId, from: 'priority' });
    }
  };

  const standalone = variant === 'standalone';
  const button =
    'min-h-10 rounded-lg border border-line px-3 text-sm font-medium disabled:opacity-50';

  const body = detail && canAnswer ? (
    <ElicitationHost
      session={detail}
      autoOpenPhone={false}
      autoFocusInline={false}
      requestId={publishedRequestId}
    />
  ) : needsDetail ? (
    <div className="min-w-0">
      {publishedMessage && (
        <p className="line-clamp-2 min-w-0 break-words text-[13px] text-fg">{publishedMessage}</p>
      )}
      {error ? (
        <div className="mt-2 rounded-lg border border-danger/40 bg-danger/10 p-2">
          <p role="alert" className="break-words text-[13px] text-danger">
            Could not load the question: {error}
          </p>
          <button
            type="button"
            onClick={() => setAttempt(value => value + 1)}
            className="mt-1 min-h-9 rounded border border-line bg-surface px-2 text-xs font-semibold text-fg"
          >
            Retry
          </button>
        </div>
      ) : (
        loading && (
          <p role="status" className="mt-1 text-[13px] text-muted">
            Loading question…
          </p>
        )
      )}
    </div>
  ) : (
    <div className="min-w-0">
      {publishedMessage && (
        <p className="line-clamp-3 min-w-0 break-words whitespace-pre-wrap text-[13px] leading-relaxed text-fg">
          {publishedMessage}
        </p>
      )}
      <p className="mt-1 text-[13px] text-muted">
        {matchingPending.length > 0
          ? resume
            ? 'Resume the session to answer.'
            : 'This session cannot be answered here.'
          : 'This question is no longer waiting.'}
      </p>
    </div>
  );

  const content = (
    <>
      {standalone ? (
        <div className="flex flex-wrap items-center gap-2 text-xs text-muted">
          <span className="rounded-full border border-accent/50 px-2 py-1 font-semibold text-accent">
            Elicitation
          </span>
          {workspaceName && <span>{workspaceName}</span>}
          <span>{row.title || row.id}</span>
          {now !== undefined && <span>{relativeTime(elicitationTimestamp(row), now)}</span>}
          <span>
            {resume
              ? 'Suspended — resume to answer'
              : targetRow.attention === 'working'
                ? '● working'
                : 'Idle'}
          </span>
        </div>
      ) : (
        <p className="text-[13px] font-medium text-fg">Question waiting</p>
      )}
      <div className={standalone ? 'mt-3 min-w-0' : 'mt-2 min-w-0'}>{body}</div>
      {standalone && showOpenButton && (
        <div className="mt-3 flex gap-2">
          <button type="button" className={button} onClick={open}>
            {resume ? 'Resume' : 'Open Session ↗'}
          </button>
        </div>
      )}
    </>
  );

  if (standalone) {
    return (
      <article
        tabIndex={0}
        data-testid={`elicitation-card-${row.id}`}
        className={`min-w-0 rounded-2xl border bg-surface p-4 ${active ? 'border-accent/60 ring-1 ring-accent/40' : 'border-line'}`}
      >
        {content}
      </article>
    );
  }
  return (
    <section
      data-testid={`elicitation-card-${row.id}`}
      className="min-w-0 rounded-lg border border-line bg-raised p-2.5"
    >
      {content}
    </section>
  );
}
