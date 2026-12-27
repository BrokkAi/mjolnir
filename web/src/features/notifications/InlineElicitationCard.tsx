// A live elicitation or permission card inside Priority → Decisions: the same
// unified ElicitationCard the conversation mounts above its composer, so
// drafts, validation and submission stay single-owner. The daemon may publish
// the form on an unmuted ancestor while a muted subagent holds the request
// (`notification_card.holder` / `form_holder`); answer against the holder.
// A summary holder cannot answer yet — it shows the published card message
// while its detail loads, then goes live.

import { useEffect } from 'react';
import { isSummaryRow, type ElicitationRequest, type SessionRow, type ViewerSession } from '../../api/types';
import { t, tf } from '../../l10n';
import { pruneElicitationSubmissionsForSessions, selectDetailError, selectDetailStale, selectSessionRow, useRetainedSessionDetail, useSessionStore } from '../../stores/useSessionStore';
import { elicitationSubmissionKey, parseReviewerQuestionId, useUiStore } from '../../stores/useUiStore';
import { ElicitationCard } from '../elicitation/ElicitationCard';
import { MarkdownContent } from '../../components/MarkdownContent';
import { ActionCardBadge, ActionCardShell, CARD_BUTTON_CLASS } from '../../components/ActionCard';
import { blockedByContainerUpgrade, containerUpgradeInProgress, containerUpgradeHoldText } from '../lifecycle/ContainerUpgradeHold';
import { decisionSessionStatusLabel, elicitationTimestamp, openRouteFor, relativeTime, resumeRouteLabel } from './notificationsLogic';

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
  onSkip?: () => void;
}

export function InlineElicitationCard({
  row,
  workspaceName,
  now,
  active = false,
  onSkip,
}: InlineElicitationCardProps) {
  const navigate = useUiStore(state => state.navigate);
  // The published row may be an ancestor; the holder owns the request.
  // For a reviewer permission (`review.<role>.<inner>`), the reviewer child's
  // own detail holds the raw `<inner>` id while the reviewed parent's detail
  // carries the prefixed `review.<role>.<inner>` projection. Refresh whenever
  // the needed detail is missing or marked stale.
  const publishedRequestId = row.notification_card?.form?.request_id;
  const parsedReviewer = parseReviewerQuestionId(publishedRequestId);
  const holderId = row.notification_card?.holder ?? row.form_holder ?? row.id;
  const holderRow =
    useSessionStore(state => selectSessionRow(state, holderId)) ??
    (holderId === row.id ? row : undefined);
  // A nested reviewer under a muted orchestrator bubbles onto an unmuted
  // ancestor (`row`), while the prefixed `review.<child>.<inner>` request
  // lives on the reviewer's direct parent (`holderRow.subagent_parent_id`).
  const reviewedParentId =
    parsedReviewer !== null && holderRow?.subagent_parent_id
      ? holderRow.subagent_parent_id
      : row.id;
  const reviewedParentRow =
    useSessionStore(state => selectSessionRow(state, reviewedParentId)) ??
    (reviewedParentId === row.id ? row : undefined);
  const holderStale = useSessionStore(state => selectDetailStale(state, holderId));
  const parentStale = useSessionStore(state => selectDetailStale(state, reviewedParentId));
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
    holderRow !== undefined ? isSummaryRow(holderRow) || holderStale : true;
  const parentNeedsDetail =
    parsedReviewer !== null &&
    reviewedParentId !== holderId &&
    !holderAnswerable &&
    (!reviewedParentRow || isSummaryRow(reviewedParentRow) || parentStale);
  const fetchSessionId = holderNeedsDetail ? holderId : parentNeedsDetail ? reviewedParentId : null;
  const needsDetail = fetchSessionId !== null;
  // The store owns this lookup: it loads the session the card needs, and retaining it keeps an
  // error (including a confirmed-missing one) for as long as the card is mounted, across remounts.
  useRetainedSessionDetail(fetchSessionId);
  const error = useSessionStore(state => (fetchSessionId ? selectDetailError(state, fetchSessionId) : undefined));
  const retry = () => {
    if (fetchSessionId) void useSessionStore.getState().ensureSessionDetail(fetchSessionId, { force: true }).catch(() => {});
  };

  const pendingSignature = (activeDetail?.pending_elicitations ?? []).map(request => request.id).join('\u001f');
  useEffect(() => {
    if (activeDetail) pruneElicitationSubmissionsForSessions(useSessionStore.getState().sessionsById, activeDetail);
  }, [activeDetail?.id, pendingSignature]); // eslint-disable-line react-hooks/exhaustive-deps

  const targetRow = parentMatch ? (reviewedParentRow ?? row) : (holderRow ?? row);
  const targetSessionId = parentMatch ? reviewedParentId : (holderRow ? holderId : row.id);
  const resume = openRouteFor(targetRow) === 'resume';
  // Keep ElicitationHost mounted for the same published request even while a
  // background detail refresh runs, so typing focus and drafts are
  // preserved. Only show the loading/retry state when the published request is
  // not yet present in detail.
  // An accepted answer leaves the form at once, as Conversation does, while the
  // session update that drops the request is still on its way.
  const answered = useUiStore(state =>
    activeDetail && activeRequest
      ? state.elicitationSubmissions[elicitationSubmissionKey(activeDetail.id, activeRequest.id)]?.status === 'answered'
      : false,
  );
  const canAnswer = Boolean(activeDetail?.capabilities.open && activeRequest) && !answered;
  const publishedMessage =
    row.notification_card?.form?.message ||
    activeRequest?.message ||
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

  const button = CARD_BUTTON_CLASS;
  const status = containerUpgradeInProgress(targetRow)
    ? containerUpgradeHoldText(targetRow)
    : decisionSessionStatusLabel(targetRow, resume, blockedByContainerUpgrade(targetRow) ? t('Failed') : t('Suspended — resume to answer'));
  const meta = <>{workspaceName && <span>{workspaceName}</span>} <span>{row.title || row.id}</span> {now !== undefined && <span>{relativeTime(elicitationTimestamp(row), now)}</span>} <span>{status}</span></>;
  const extra = <><button type="button" className={button} onClick={open}>{resume ? resumeRouteLabel(targetRow) : t('Open Session ↗')}</button>{onSkip && <button type="button" className={button} onClick={onSkip}>{t('Skip')}</button>}</>;
  if (activeDetail && activeRequest && canAnswer) return <ElicitationCard key={elicitationSubmissionKey(activeDetail.id, activeRequest.id)} data-testid={`elicitation-card-${row.id}`} session={activeDetail} request={activeRequest} pendingIndex={0} pendingTotal={1} variant="inline" active={active} autoFocus={false} headerMeta={meta} footerExtra={extra} onSubmitted={() => {}} />;

  const body = needsDetail ? (
    <div className="min-w-0">
      {publishedMessage && (
        <MarkdownContent compact className="line-clamp-2" text={publishedMessage} />
      )}
      {error ? (
        <div className="mt-2 rounded-lg border border-danger/40 bg-danger/10 p-2">
          <p role="alert" className="break-words text-[13px] text-danger">
            {tf('Could not load the question: %s', error)}
          </p>
          <button
            type="button"
            onClick={retry}
            className="mt-1 min-h-9 rounded border border-line bg-surface px-2 text-xs font-semibold text-fg"
          >
            {t('Retry')}
          </button>
        </div>
      ) : (
        <p role="status" className="mt-1 text-[13px] text-muted">
          {t('Loading question…')}
        </p>
      )}
    </div>
  ) : (
    <div className="min-w-0">
      {publishedMessage && (
        <MarkdownContent compact className="line-clamp-3" text={publishedMessage} />
      )}
      <p className="mt-1 text-[13px] text-muted">
        {answered
          ? t('Answer sent.')
          : activeRequest
          ? resume
            ? t('Resume the session to answer.')
            : t('This session cannot be answered here.')
          : t('This question is no longer waiting.')}
      </p>
    </div>
  );

  return <ActionCardShell active={active} data-testid={`elicitation-card-${row.id}`}>
    <div className="flex flex-wrap items-center gap-2 text-xs text-muted"><ActionCardBadge tone={activeRequest?.tool_permission ? 'warn' : 'accent'}>{activeRequest?.tool_permission ? t('Permission') : t('Question')}</ActionCardBadge>{meta}</div>
    <div className="mt-3 min-w-0">{body}</div><div className="mt-3">{extra}</div>
  </ActionCardShell>;
}
