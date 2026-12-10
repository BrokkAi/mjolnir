// A live vanilla elicitation inside Priority: the same ElicitationHost the
// conversation mounts above its composer, so drafts, validation and
// submission stay single-owner. The daemon may publish the form on an
// unmuted ancestor while a muted subagent holds the request
// (`notification_card.holder` / `form_holder`); answer against the holder.
// A summary holder cannot answer yet — it shows the published card message
// while its detail loads, then goes live.

import { useEffect, useState } from 'react';
import { isSummaryRow, type ElicitationRequest, type SessionRow, type ViewerSession } from '../../api/types';
import { t, tf } from '../../l10n';
import { useSessionStore } from '../../stores/useSessionStore';
import { parseReviewerQuestionId, useUiStore } from '../../stores/useUiStore';
import { ElicitationHost } from '../elicitation/ElicitationHost';
import { elicitationTimestamp, openRouteFor, relativeTime } from './notificationsLogic';

function messageOf(error: unknown): string {
  return error instanceof Error ? error.message : String(error);
}

function findMatchingRequest(
  detail: ViewerSession | undefined,
  publishedRequestId: string | undefined,
  reviewerInnerId: string | undefined,
): ElicitationRequest | undefined {
  const pending = detail?.pending_elicitations ?? [];
  if (!publishedRequestId) return pending[0];
  const exact = pending.find(request => request.id === publishedRequestId);
  if (exact) return exact;
  if (reviewerInnerId) {
    return pending.find(request => request.id === reviewerInnerId);
  }
  return undefined;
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
  // For a reviewer permission (`review.<role>.<inner>`), the reviewer child's
  // own detail holds the raw `<inner>` id while the reviewed parent's detail
  // carries the prefixed `review.<role>.<inner>` projection. Refresh whenever
  // the needed detail is missing or marked stale in `staleDetailIds`.
  const publishedRequestId = row.notification_card?.form?.request_id;
  const parsedReviewer = parseReviewerQuestionId(publishedRequestId);
  const holderId = row.notification_card?.holder ?? row.form_holder ?? row.id;
  const holderRow =
    useSessionStore(state => state.sessionsById[holderId]) ??
    (holderId === row.id ? row : undefined);
  // A nested reviewer under a muted orchestrator bubbles onto an unmuted
  // ancestor (`row`), while the prefixed `review.<child>.<inner>` request
  // lives on the reviewer's direct parent (`holderRow.subagent_parent_id`).
  const reviewedParentId =
    parsedReviewer !== null && holderRow?.subagent_parent_id
      ? holderRow.subagent_parent_id
      : row.id;
  const reviewedParentRow =
    useSessionStore(state => state.sessionsById[reviewedParentId]) ??
    (reviewedParentId === row.id ? row : undefined);
  const holderStale = useSessionStore(state => state.staleDetailIds[holderId] === true);
  const parentStale = useSessionStore(state => state.staleDetailIds[reviewedParentId] === true);
  const holderDetail = holderRow && !isSummaryRow(holderRow) ? holderRow : undefined;
  const reviewedParentDetail =
    reviewedParentRow && !isSummaryRow(reviewedParentRow) ? reviewedParentRow : undefined;

  const holderMatch = findMatchingRequest(holderDetail, publishedRequestId, parsedReviewer?.inner);
  const holderAnswerable = Boolean(holderDetail?.capabilities.open && holderMatch);
  const parentMatch =
    !holderAnswerable && parsedReviewer !== null && reviewedParentId !== holderId
      ? findMatchingRequest(reviewedParentDetail, publishedRequestId, undefined)
      : undefined;
  const activeDetail = holderAnswerable
    ? holderDetail
    : parentMatch
      ? reviewedParentDetail
      : holderMatch
        ? holderDetail
        : holderDetail ?? reviewedParentDetail;
  const activeRequest = holderAnswerable ? holderMatch : parentMatch ?? holderMatch;

  const holderNeedsDetail =
    holderRow !== undefined ? isSummaryRow(holderRow) || holderStale : holderId === row.id;
  const parentNeedsDetail =
    parsedReviewer !== null &&
    reviewedParentId !== holderId &&
    !holderAnswerable &&
    reviewedParentRow !== undefined &&
    (isSummaryRow(reviewedParentRow) || parentStale);
  const fetchSessionId = holderNeedsDetail ? holderId : parentNeedsDetail ? reviewedParentId : null;
  const needsDetail = fetchSessionId !== null;
  const [attempt, setAttempt] = useState(0);
  const [error, setError] = useState<string | null>(null);
  const [loading, setLoading] = useState(needsDetail);

  useEffect(() => {
    if (!fetchSessionId) {
      setLoading(false);
      return;
    }
    let cancelled = false;
    setLoading(true);
    setError(null);
    useSessionStore
      .getState()
      .ensureSessionDetail(fetchSessionId)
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
  }, [attempt, fetchSessionId]);

  const targetRow = parentMatch ? (reviewedParentRow ?? row) : (holderRow ?? row);
  const targetSessionId = parentMatch ? reviewedParentId : (holderRow ? holderId : row.id);
  const resume = openRouteFor(targetRow) === 'resume';
  // Keep ElicitationHost mounted for the same published request even while a
  // background detail refresh runs, so typing focus and open mobile sheets are
  // preserved. Only show the loading/retry state when the published request is
  // not yet present in detail.
  const canAnswer = Boolean(activeDetail?.capabilities.open && activeRequest);
  const publishedMessage =
    row.notification_card?.form?.message ||
    activeRequest?.message ||
    row.question_message ||
    row.activity ||
    '';

  const open = () => {
    const workspaceId = targetRow.workspace_id ?? row.workspace_id;
    if (resume && workspaceId) {
      navigate({ name: 'resume', workspaceId, sessionId: targetSessionId, from: 'priority' });
    } else {
      navigate({ name: 'conversation', sessionId: targetSessionId, from: 'priority' });
    }
  };

  const standalone = variant === 'standalone';
  const button =
    'min-h-10 rounded-lg border border-line px-3 text-sm font-medium disabled:opacity-50';

  const body = activeDetail && activeRequest && canAnswer ? (
    <ElicitationHost
      session={activeDetail}
      autoOpenPhone={false}
      autoFocusInline={false}
      requestId={activeRequest.id}
    />
  ) : needsDetail ? (
    <div className="min-w-0">
      {publishedMessage && (
        <p className="line-clamp-2 min-w-0 break-words text-[13px] text-fg">{publishedMessage}</p>
      )}
      {error ? (
        <div className="mt-2 rounded-lg border border-danger/40 bg-danger/10 p-2">
          <p role="alert" className="break-words text-[13px] text-danger">
            {tf('Could not load the question: %s', error)}
          </p>
          <button
            type="button"
            onClick={() => setAttempt(value => value + 1)}
            className="mt-1 min-h-9 rounded border border-line bg-surface px-2 text-xs font-semibold text-fg"
          >
            {t('Retry')}
          </button>
        </div>
      ) : (
        loading && (
          <p role="status" className="mt-1 text-[13px] text-muted">
            {t('Loading question…')}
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
        {activeRequest
          ? resume
            ? t('Resume the session to answer.')
            : t('This session cannot be answered here.')
          : t('This question is no longer waiting.')}
      </p>
    </div>
  );

  const content = (
    <>
      {standalone ? (
        <div className="flex flex-wrap items-center gap-2 text-xs text-muted">
          <span className="rounded-full border border-accent/50 px-2 py-1 font-semibold text-accent">
            {t('Elicitation')}
          </span>
          {workspaceName && <span>{workspaceName}</span>}
          <span>{row.title || row.id}</span>
          {now !== undefined && <span>{relativeTime(elicitationTimestamp(row), now)}</span>}
          <span>
            {resume
              ? t('Suspended — resume to answer')
              : targetRow.attention === 'working'
                ? t('● working')
                : t('Idle')}
          </span>
        </div>
      ) : (
        <p className="text-[13px] font-medium text-fg">{t('Question waiting')}</p>
      )}
      <div className={standalone ? 'mt-3 min-w-0' : 'mt-2 min-w-0'}>{body}</div>
      {((standalone && showOpenButton) || (!standalone && !canAnswer && resume && targetSessionId !== row.id)) && (
        <div className="mt-3 flex gap-2">
          <button type="button" className={button} onClick={open}>
            {resume ? t('Resume') : t('Open Session ↗')}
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
