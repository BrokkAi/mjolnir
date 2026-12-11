import { ActionCardBadge, ActionCardShell } from '../../components/ActionCard';
// The spacious elicitation surface.
//
// One scrollport owns the whole question body (`flex-1 min-h-0 overflow-y-auto
// overscroll-contain [overflow-anchor:none]`) and a flex-pinned footer owns the
// actions. Nothing here resizes the page, hides the transcript or mutates
// `body`: "Peek transcript" only unmounts this sheet and drafts are already
// saved for the next mount.

import { Check, ChevronLeft, ChevronRight, ChevronUp, Eye } from 'lucide-react';
import { useEffect, useId, useMemo, useRef, useState, type ReactNode } from 'react';
import { createPortal } from 'react-dom';
import type { ElicitationRequest, ElicitationResponse, ViewerSession } from '../../api/types';
import { t, tf, tn } from '../../l10n';
import { MarkdownContent } from '../../components/MarkdownContent';
import { useSessionStore } from '../../stores/useSessionStore';
import { elicitationSubmissionKey, useUiStore } from '../../stores/useUiStore';
import { CompanionField, ElicitationFieldControl } from './ElicitationField';
import {
  FREE_TEXT_CHOICE,
  buildQuestions,
  firstInvalidStep,
  isAnswered,
  isCompanionVisible,
  mergeDraftValues,
  acceptResponse,
  validateQuestion,
  validateRequest,
  type FieldErrors,
} from './elicitationLogic';
import {
  clearElicitationDraft,
  loadElicitationDraft,
  saveElicitationDraft,
} from './elicitationDrafts';

export interface ElicitationCardProps {
  session: ViewerSession;
  request: ElicitationRequest;
  /** Zero-based position in the pending queue. */
  pendingIndex: number;
  pendingTotal: number;
  variant: 'modal' | 'inline' | 'conversation';
  active?: boolean;
  headerMeta?: ReactNode;
  footerExtra?: ReactNode;
  onSelectPending?: (index: number) => void;
  'data-testid'?: string;
  /** Whether a mounted alternative free-text companion autofocuses. Defaults to true. */
  autoFocus?: boolean;
  /** Collapse back to the dock (phone) or inline card (desktop). */
  onPeek?: () => void;
  /** Desktop inline card to the expanded modal. */
  onExpand?: () => void;
  /** The response was accepted by the daemon; hide this request optimistically. */
  onSubmitted: () => void;
}

function initialDraft(sessionId: string, request: ElicitationRequest) {
  const stored = loadElicitationDraft(sessionId, request.id);
  const questions = buildQuestions(request);
  const maxStep = Math.max(0, questions.length - 1);
  const step = Math.min(Math.max(0, stored?.step ?? 0), maxStep);
  return { values: mergeDraftValues(request, stored?.values, { explicit: stored?.explicit === true }), step };
}

function actionErrorText(error: unknown): string {
  return error instanceof Error ? error.message : String(error);
}

export function ElicitationCard({
  session,
  request,
  pendingIndex,
  pendingTotal,
  variant,
  autoFocus = true,
  onPeek,
  onExpand,
  onSubmitted, active, headerMeta, footerExtra, onSelectPending, 'data-testid': testId,
}: ElicitationCardProps) {
  const dispatchAction = useSessionStore(state => state.dispatchAction);
  const submissionKey = elicitationSubmissionKey(session.id, request.id);
  const submission = useUiStore(state => state.elicitationSubmissions[submissionKey]);
  const titleId = useId();
  const dialogRef = useRef<HTMLElement>(null);
  const [draft, setDraft] = useState(() => initialDraft(session.id, request));
  const [errors, setErrors] = useState<FieldErrors>({});
  const [actionError, setActionError] = useState<string | null>(null);
  const [statusMessage, setStatusMessage] = useState<string | null>(null);
  const busy = submission?.status === 'submitting';
  const sent = submission?.status === 'answered';
  const displayedError = actionError ?? (submission?.status === 'error' ? (submission.error ?? null) : null);
  const displayedStatus = statusMessage ?? (busy ? t('Sending answer…') : sent ? t('Answer sent.') : null);

  const questions = useMemo(() => buildQuestions(request), [request]);
  const currentStep = Math.min(draft.step, Math.max(0, questions.length - 1));
  const current = questions[currentStep];
  const isLast = questions.length === 0 || currentStep >= questions.length - 1;
  const unanswered = questions.filter(question => !isAnswered(question, draft.values)).length;
  const offersSkip = request.tool_permission == null || request.tool_permission.skip;

  // Persist every keystroke: a peek, a route change or a reconnect remounts
  // this component and must find the same answer.
  useEffect(() => {
    if (sent) return;
    const secretFieldIds = new Set(request.fields.filter(field => field.secret).map(field => field.id));
    saveElicitationDraft(session.id, request.id, { ...draft, explicit: true }, secretFieldIds);
  }, [draft, request.fields, request.id, session.id, sent]);

  useEffect(() => {
    const dialog = dialogRef.current;
    if (variant === 'modal' && dialog && !dialog.contains(document.activeElement)) dialog.focus();
  }, [variant]);

  const setValue = (fieldId: string, value: string | boolean | string[] | undefined) => {
    setDraft(state => ({
      ...state,
      values: { ...state.values, [fieldId]: value === undefined ? '' : value },
    }));
    setErrors(state => {
      if (!(fieldId in state)) return state;
      const next = { ...state };
      delete next[fieldId];
      return next;
    });
    setStatusMessage(null);
  };

  const showQuestion = (index: number) => {
    setDraft(state => ({ ...state, step: Math.max(0, Math.min(index, questions.length - 1)) }));
    setErrors({});
    setStatusMessage(null);
  };

  const validateStep = (index: number): boolean => {
    const question = questions[index];
    if (!question) return true;
    const stepErrors = validateQuestion(question, draft.values);
    if (Object.keys(stepErrors).length) {
      setErrors(stepErrors);
      setStatusMessage(t('Answer the highlighted field before continuing.'));
      return false;
    }
    setErrors({});
    setStatusMessage(null);
    return true;
  };

  const send = async (response: ElicitationResponse) => {
    // Check live store state so a remounted sheet on another tab cannot submit
    // a second response while the first is in flight or already answered.
    const live = useUiStore.getState().elicitationSubmissions[submissionKey];
    if (live?.status === 'submitting' || live?.status === 'answered') return;
    useUiStore.getState().setElicitationSubmission(session.id, request.id, { status: 'submitting' });
    setActionError(null);
    setStatusMessage(t('Sending answer…'));
    try {
      await dispatchAction({
        action: 'respond-elicitation',
        session_id: session.id,
        elicitation_id: request.id,
        response,
      });
      clearElicitationDraft(session.id, request.id);
      useUiStore.getState().setElicitationSubmission(session.id, request.id, { status: 'answered' });
      setStatusMessage(t('Answer sent.'));
      onSubmitted();
    } catch (error) {
      const text = actionErrorText(error);
      useUiStore.getState().setElicitationSubmission(session.id, request.id, { status: 'error', error: text });
      setActionError(text);
      setStatusMessage(null);
    }
  };

  const submitAccept = async () => {
    const allErrors = validateRequest(request, draft.values);
    if (Object.keys(allErrors).length) {
      setErrors(allErrors);
      const step = firstInvalidStep(request, draft.values);
      if (step != null) setDraft(state => ({ ...state, step }));
      setStatusMessage(t('Answer the highlighted fields before submitting.'));
      return;
    }
    await send(acceptResponse(request, draft.values));
  };

  const advance = () => {
    if (busy || sent) return;
    if (!validateStep(currentStep)) return;
    if (isLast) {
      void submitAccept();
      return;
    }
    showQuestion(currentStep + 1);
  };

  const goBack = () => {
    if (busy || sent || currentStep === 0) return;
    showQuestion(currentStep - 1);
  };

  const disabled = busy || sent;

  const handleKeyDown = (event: React.KeyboardEvent) => {
    if (event.defaultPrevented || !(event.ctrlKey || event.metaKey) || event.altKey || disabled) return;
    if (event.key === 'Enter') { event.preventDefault(); advance(); return; }
    if (!current || event.key < '1' || event.key > '9') return;
    const field = current.field;
    if (field.kind !== 'single_select' && field.kind !== 'multi_select') return;
    const index = Number(event.key) - 1;
    const option = field.options[index];
    if (option) {
      event.preventDefault();
      if (field.kind === 'single_select') setValue(field.id, option.value);
      else { const values = Array.isArray(draft.values[field.id]) ? draft.values[field.id] as string[] : []; setValue(field.id, values.includes(option.value) ? values.filter(v => v !== option.value) : [...values, option.value]); }
    } else if (field.kind === 'single_select' && current.role === 'alternative' && index === field.options.length) {
      event.preventDefault(); setValue(field.id, FREE_TEXT_CHOICE);
    }
  };

  const header = (
    <header className={`flex shrink-0 items-start gap-3 ${variant === 'inline' ? '' : 'border-b border-line bg-surface px-4 pt-3 pb-3 pt-safe'}`}>
      <div className="min-w-0 flex-1">
        <div className="flex flex-wrap items-center gap-2 text-xs text-muted">
          <ActionCardBadge tone={request.tool_permission ? 'warn' : 'accent'}>{request.tool_permission ? t('Permission') : t('Question')}</ActionCardBadge>
          {headerMeta}
          {pendingTotal > 1 && onSelectPending && <><ActionCardBadge tone="muted">{tf('%d of %d', pendingIndex + 1, pendingTotal)}</ActionCardBadge><button type="button" aria-label={t('Previous request')} className="min-h-8 rounded-md border border-line px-2 text-xs font-medium" onClick={() => onSelectPending((pendingIndex + pendingTotal - 1) % pendingTotal)}>‹</button><button type="button" aria-label={t('Next request')} className="min-h-8 rounded-md border border-line px-2 text-xs font-medium" onClick={() => onSelectPending((pendingIndex + 1) % pendingTotal)}>›</button></>}

        </div>
        <h2 id={titleId} className={`${variant === 'inline' ? 'mt-3' : 'mt-1'} break-words text-lg font-semibold leading-snug text-fg`}>
          {request.title || (request.tool_permission ? t('Tool permission') : t('Input needed'))}
        </h2>
      </div>
      {variant === 'modal' ? (
        <button
          type="button"
          onClick={onPeek}
          className="inline-flex min-h-11 shrink-0 items-center gap-1.5 rounded-lg border border-line bg-raised px-3 text-sm font-semibold text-fg hover:bg-surface"
        >
          <Eye className="size-4" aria-hidden />
          {t('Peek transcript')}
        </button>
      ) : variant === 'conversation' ? (
        <button
          type="button"
          onClick={onExpand}
          className="inline-flex min-h-11 shrink-0 items-center gap-1.5 rounded-lg border border-line bg-raised px-3 text-sm font-semibold text-fg hover:bg-surface"
        >
          <ChevronUp className="size-4" aria-hidden />
          {t('Expand')}
        </button>
      ) : null}
    </header>
  );

  const questionBody = current ? (
    <div className="min-w-0 space-y-3" data-testid="elicitation-question">
      <ElicitationFieldControl
        field={current.field}
        autoFocus={variant === 'modal'}
        value={draft.values[current.field.id]}
        onChange={value => setValue(current.field.id, value)}
        error={errors[current.field.id]}
        disabled={disabled}
        customChoiceTitle={
          current.role === 'alternative'
            ? current.companion?.title || t('Other / Custom answer')
            : undefined
        }
        onShortcut={advance}
      />
      {current.companion &&
        isCompanionVisible(current, draft.values) && (
          <CompanionField
            field={current.companion}
            value={draft.values[current.companion.id]}
            onChange={value => setValue(current.companion!.id, value)}
            error={errors[current.companion.id]}
            disabled={disabled}
            autoFocus={autoFocus && current.role !== 'alongside'}
            onShortcut={advance}
          />
        )}
    </div>
  ) : (
    <p className="text-sm text-muted">{t('This request has no fields. Confirm to continue.')}</p>
  );

  const body = (
    <div
      data-testid="elicitation-sheet-body"
      className={variant === 'inline' ? 'mt-2' : 'flex-1 min-h-0 overflow-y-auto overscroll-contain [overflow-anchor:none] px-4 py-4'}
    >
      <div className={`flex w-full min-w-0 flex-col gap-4 ${variant === 'inline' ? '' : 'mx-auto max-w-2xl'}`}>
        <MarkdownContent text={request.message} />
        {request.tool_permission && <p className="text-sm text-muted">{offersSkip ? t('Choose an option and confirm. Decline refuses this call once; Cancel stops the turn.') : t('Choose an option and confirm. Cancel stops the turn.')}</p>}
        {request.description && (
          <MarkdownContent text={request.description} className="text-[14px] text-muted [&_p]:text-muted" />
        )}
        {questions.length > 1 && (
          <div className="flex flex-wrap items-center gap-x-3 gap-y-1 border-t border-line pt-3 text-[13px]">
            <span className="font-semibold text-fg">
              {tf('Step %d of %d', Math.min(currentStep + 1, questions.length), questions.length)}
            </span>
            {unanswered > 0 && (
              <span className="text-muted">
                {tn(unanswered, '%d unanswered', '%d unanswered', unanswered)}
              </span>
            )}
          </div>
        )}
        {questionBody}
      </div>
    </div>
  );

  const message = displayedError ? (
    <p role="alert" className="mb-2 break-words rounded-lg border border-danger/50 bg-danger/10 px-3 py-2 text-sm text-danger">
      {displayedError}
    </p>
  ) : displayedStatus ? (
    <p role="status" className="mb-2 text-sm text-muted">
      {displayedStatus}
    </p>
  ) : null;

  const footer = (
    <footer className={variant === 'inline' ? 'mt-3' : 'shrink-0 border-t border-line bg-surface px-4 pt-3 pb-3 pb-safe pb-keyboard'}>
      <div className={variant === 'inline' ? 'w-full' : 'mx-auto w-full max-w-2xl'}>
        {message}
        <div className="flex flex-wrap items-center gap-2">
          {questions.length > 1 && <button
            type="button"
            onClick={goBack}
            disabled={disabled || currentStep === 0 || questions.length === 0}
            className="inline-flex min-h-11 items-center gap-1 rounded-lg border border-line bg-raised px-3 text-sm font-semibold text-fg disabled:opacity-40"
          >
            <ChevronLeft className="size-4" aria-hidden />
            {t('Back')}
          </button>}
          {!isLast && (
            <button
              type="button"
              onClick={advance}
              disabled={disabled}
              className="inline-flex min-h-11 items-center gap-1 rounded-lg bg-accent px-4 text-sm font-semibold text-accent-fg disabled:opacity-50"
            >
              {t('Next')}
              <ChevronRight className="size-4" aria-hidden />
            </button>
          )}
          {isLast && (
            <button
              type="button"
              onClick={() => void submitAccept()}
              disabled={disabled || (questions.length === 1 && current?.field.kind === 'single_select' && current.field.required && !draft.values[current.field.id] && !(current.role === 'alongside' && current.companion && String(draft.values[current.companion.id] ?? '').trim()))}
              className="inline-flex min-h-11 items-center gap-1 rounded-lg bg-accent px-4 text-sm font-semibold text-accent-fg disabled:opacity-50"
            >
              <Check className="size-4" aria-hidden />
              {questions.length ? t('Confirm selection') : t('Confirm')}
            </button>
          )}
          <div className="ms-auto flex flex-wrap items-center gap-2">
            <button
              type="button"
              onClick={() => void send({ action: 'decline' })}
              disabled={disabled || !offersSkip}
              title={offersSkip ? t('Refuse this request once') : t('This request offers no one-time rejection.')}
              className="min-h-11 rounded-lg border border-line bg-raised px-3 text-sm font-semibold text-fg disabled:opacity-40"
            >
              {t('Decline')}
            </button>
            <button
              type="button"
              onClick={() => void send({ action: 'cancel' })}
              title={request.tool_permission ? t('Stops the current turn') : undefined}
              disabled={disabled}
              className="min-h-11 rounded-lg border border-line bg-raised px-3 text-sm font-semibold text-fg disabled:opacity-40"
            >
              {t('Cancel')}
            </button>
          </div>
          {footerExtra}
        </div>
      </div>
    </footer>
  );

  if (variant !== 'modal') {
    return (
      <ActionCardShell active={active} bounded={variant === 'conversation'} className={variant === 'conversation' ? '!p-0' : ''} aria-labelledby={titleId} data-testid={testId ?? 'elicitation-inline-card'} onKeyDown={handleKeyDown}>
        {header}{body}{footer}
      </ActionCardShell>
    );
  }

  return createPortal(
    <div className="fixed inset-0 z-50 flex items-end justify-center sm:items-center">
      <button
        type="button"
        aria-label={t('Close elicitation')}
        onClick={onPeek}
        className="absolute inset-0 bg-black/60"
      />
      <section
        ref={dialogRef}
        tabIndex={-1}
        onKeyDown={handleKeyDown}
        role="dialog"
        aria-modal="true"
        aria-labelledby={titleId}
        className="relative flex h-[92dvh] max-h-[92dvh] w-full flex-col overflow-hidden rounded-t-2xl border border-line bg-surface shadow-2xl sm:h-auto sm:max-h-[90dvh] sm:w-[min(720px,94vw)] sm:rounded-2xl"
      >
        <div className="flex min-h-0 flex-1 flex-col">{header}{body}{footer}</div>
      </section>
    </div>,
    document.body,
  );
}
