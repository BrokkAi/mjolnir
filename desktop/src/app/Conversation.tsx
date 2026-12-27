import { useCallback, useEffect, useLayoutEffect, useMemo, type ReactNode } from 'react';
import { AlertTriangle, ArrowLeft, Bot, Eye, FileDiff, GitBranch, LoaderCircle, Play, RefreshCw, X } from 'lucide-react';
import { isSummaryRow } from '@/api/types';
import { containerUpgradeHoldText } from '@/features/lifecycle/ContainerUpgradeHold';
import type { SessionRow, ViewerSession } from '@/api/types';
import { transitionLabel } from '@/features/dashboard/SessionCard';
import { Composer, configSelection } from '@/features/conversation/Composer';
import { LiveActivityBars } from '@/features/conversation/LiveActivityBars';
import { TranscriptFeed } from '@/features/conversation/TranscriptFeed';
import { selectStreamingEntryKey, sessionCanMarkRead, transcriptContentVersion } from '@/features/conversation/conversationData';
import { useConversationScroll } from '@/features/conversation/useConversationScroll';
import { ElicitationHost } from '@/features/elicitation/ElicitationHost';
import { DecisionCardItem } from '@/features/notifications/DecisionCardItem';
import { priorityDestination } from '@/features/notifications/notificationsLogic';
import { refreshSessionDetail, selectDetailError, selectSessionRow, useRetainedSessionDetail, useServerNow, useSessionStore } from '@/stores/useSessionStore';
import { resolveSendAndNext } from './decisionInbox';
import { connectionName } from './bridge';
import { useActiveConnection } from './connectionsStore';
import { isHistoryOnly, useTranscriptStore } from '@/stores/useTranscriptStore';
import { useUiStore } from '@/stores/useUiStore';
import { t, tf } from '@/l10n';
import { FIND_SELECTION } from './FindBar';
import { ATTENTION_LABEL, displayAttention, projectOf, targetKind } from './model';
import { SessionMenuButton } from './SessionMenu';
import { activateSession, canLeaveConversations, canNavigate, focusComposer, openPriority, sessionResumeAction } from './sessionNavigation';
import { useDesktop } from './store';
import { AttentionGlyph, Button, Chip, IconButton, TargetIcon, withElements } from './ui';

function Centered({ children }: { children: ReactNode }) {
  return <div className="flex min-h-0 flex-1 flex-col items-center justify-center gap-3 px-6 py-10 text-center text-muted">{children}</div>;
}

function ErrorCard({ message, onRetry }: { message: string; onRetry: () => void }) {
  return (
    <div className="mx-auto my-6 w-full max-w-md rounded-lg border border-danger/40 bg-danger/10 p-3">
      <p role="alert" className="flex items-start gap-2 text-danger">
        <AlertTriangle className="mt-0.5 size-4 shrink-0" aria-hidden />
        <span className="min-w-0 flex-1 break-words">{message}</span>
      </p>
      <div className="mt-2"><Button onClick={onRetry}><RefreshCw size={13} aria-hidden /> {t('Try again')}</Button></div>
    </div>
  );
}

function combineConversationErrors(...messages: Array<string | null | undefined>): string {
  return [...new Set(messages.filter((message): message is string => Boolean(message)))].join(' · ');
}

function ConversationErrorBanner({ message, onRetry }: { message: string; onRetry: () => void }) {
  return (
    <p role="alert" className="flex items-center gap-2 border-b border-danger/40 bg-danger/10 px-3 py-1.5 text-[12px] text-danger">
      <AlertTriangle className="size-3.5 shrink-0" aria-hidden />
      <span className="min-w-0 flex-1 break-words">{message}</span>
      <Button onClick={onRetry}>{t('Retry')}</Button>
    </p>
  );
}

function notLiveMessage(session: ViewerSession): string {
  switch (session.lifecycle) {
    case 'suspended':
      return t('This session is suspended.');
    case 'starting':
      return t('This session is starting. The conversation appears once it is live.');
    case 'suspending':
      return t('This session is suspending. Its conversation is paused.');
    case 'failed':
      return session.launch_error || t('This session failed to launch.');
    default:
      return t('This session is not accepting messages right now.');
  }
}

function Header({ session, pane }: { session: SessionRow; pane: 'main' | 'split' }) {
  const meta = useSessionStore(state => state.meta);
  const mainFromPriority = useUiStore(state => state.route.name === 'conversation' && state.route.from === 'priority');
  const splitFromPriority = useDesktop(state => state.splitRoute?.from === 'priority');
  const fromPriority = pane === 'main' ? mainFromPriority : splitFromPriority;
  const { set, closeSplit, focus } = useDesktop.getState();
  const transition = session.verdict.transition;
  const status = transition ? transitionLabel(transition)
    : session.lifecycle === 'suspended' ? t('Suspended')
    : ATTENTION_LABEL[session.attention]();
  const kids = (session.subagent_session_ids?.length ?? 0) +
    (session.detail === false ? 0 : session.native_subagents?.length ?? 0);
  const branch = session.detail === false ? undefined : session.branch;
  const modelOption = session.detail === false ? undefined : session.config_options?.find(option => option.key === 'model');
  const model = modelOption && configSelection(modelOption).label;
  const resume = sessionResumeAction(session);
  const showPanel = (panel: 'changes' | 'review' | 'agents' | 'info') => {
    focus(pane);
    set({ panel });
  };
  return (
    <header className="flex shrink-0 flex-col gap-1.5 border-b border-line bg-surface px-3 py-2">
      <div className="flex items-center gap-2">
        {fromPriority && <Button onClick={() => openPriority()} title={t('Priority')}><ArrowLeft size={13} aria-hidden /> {t('Priority')}</Button>}
        <AttentionGlyph {...displayAttention(session)} />
        <h1 title={session.title} className="min-w-0 flex-1 truncate text-[14px] font-semibold">{session.title || session.id}</h1>
        <span className="hidden shrink-0 text-[11px] capitalize text-muted @2xl:inline">{status}</span>
        <div className="flex shrink-0 items-center gap-1">
          {resume && (
            <Button primary onClick={resume}>
              <Play size={13} aria-hidden /> {t('Resume')}
            </Button>
          )}
          <IconButton title={t('Changes')} onClick={() => showPanel('changes')}><FileDiff size={15} /></IconButton>
          <IconButton title={t('Review')} onClick={() => showPanel('review')}><Eye size={15} /></IconButton>
          {kids > 0 && <IconButton title={tf('Sub-agents and reviewers (%d)', kids)} onClick={() => showPanel('agents')}><Bot size={15} /></IconButton>}
          <SessionMenuButton sessionId={session.id} from="header" size={15} className="inline-flex size-7 shrink-0 items-center justify-center rounded hover:bg-raised" />
          {pane === 'split' && <IconButton title={t('Close this pane')} onClick={closeSplit}><X size={15} /></IconButton>}
        </div>
      </div>
      <div className="flex items-center gap-1.5 overflow-hidden">
        <Chip title={t('Project')}>{projectOf(session)}</Chip>
        <Chip title={t('Target the session runs on')}><TargetIcon kind={targetKind(meta, session.target_id)} />{session.target_id}</Chip>
        {branch && <Chip title={t('Branch')}><GitBranch size={11} aria-hidden />{branch}</Chip>}
        {model && <Chip title={t('Model')}>{model}</Chip>}
        <Chip title={t('Profile (subscription)')}>{session.profile_id}</Chip>
        {session.verdict.review_working && <Chip tone="accent">{t('review running')}</Chip>}
        {session.detail !== false && session.plan_mode_active && <Chip tone="warn">{t('plan mode')}</Chip>}
      </div>
    </header>
  );
}

export function Conversation({ sessionId, pane }: { sessionId: string; pane: 'main' | 'split' }) {
  const session = useSessionStore(state => selectSessionRow(state, sessionId));
  const cards = useSessionStore(state => state.decisionCards);
  const now = useServerNow();
  const decisions = cards.filter(card => card.session_id === sessionId && card.status === 'open');
  const parent = useSessionStore(state => (session?.subagent_parent_id ? selectSessionRow(state, session.subagent_parent_id) : undefined));
  const cached = useTranscriptStore(state => state.entries[sessionId]);
  const detailError = useSessionStore(state => selectDetailError(state, sessionId));
  const split = useDesktop(state => state.splitRoute !== null);
  const focused = useDesktop(state => state.focused === pane);
  const { focus, open } = useDesktop.getState();
  const detail = session && !isSummaryRow(session) ? session : undefined;
  const active = useActiveConnection();
  const daemonName = active ? connectionName(active) : t('Daemon');
  const sendAndNext = useCallback(() => {
    const desktop = useDesktop.getState();
    const route = useUiStore.getState().route;
    const mainId = route.name === 'conversation' ? route.sessionId : null;
    if (!canNavigate() || !mainId || desktop.focused !== pane) return;
    if ((pane === 'main' ? mainId : desktop.splitRoute?.sessionId) !== sessionId) return;
    const state = useSessionStore.getState();
    const result = resolveSendAndNext(state.auth, state.meta, state.sessionsById, state.pendingPriorityActions, sessionId);
    if (!result.supported) {
      useUiStore.getState().pushToast('info', tf('Update the connected daemon %s to use Priority.', daemonName));
      return false;
    }
    for (const target of result.targets) {
      if (target.kind === 'decision') {
        return openPriority({ tab: 'notifications', decisionId: target.decisionId }, pane);
      }
      const id = target.row.id;
      const destination = priorityDestination(target.row);
      if (destination.name === 'conversation') {
        if (state.missingSessions[id]) continue;
        activateSession(destination);
        return;
      }
      if (!canLeaveConversations(pane)) return false;
      useUiStore.getState().navigate(destination);
      return;
    }
    useUiStore.getState().pushToast('info', t('No other sessions need you.'));
    return false;
  }, [pane, sessionId, daemonName]);

  useRetainedSessionDetail(sessionId);
  useRetainedSessionDetail(session?.subagent_parent_id);

  // The composer can mount disabled during a transition. On detail updates
  // let the enabled input take focus only if the pane itself still has it.
  useEffect(() => {
    const section = document.activeElement;
    if (detail?.capabilities.open && focused && section instanceof HTMLElement &&
        section.dataset.pane === pane && canNavigate()) focusComposer(section);
  }, [detail, focused, pane]);

  // A prompt the session accepted into its queue is shown in the queue; its
  // optimistic transcript row must not linger as "Sending…".
  const queuedKey = detail?.queued_prompts?.map(prompt => prompt.id).join('\n') ?? '';
  useEffect(() => {
    if (queuedKey) useTranscriptStore.getState().retireQueuedPrompts(sessionId, queuedKey.split('\n'));
  }, [sessionId, queuedKey, cached?.pendingLocalPrompts.length]);

  const streamingKey = useMemo(() => selectStreamingEntryKey(session, cached), [session, cached]);
  const scroll = useConversationScroll({
    sessionId,
    enabled: Boolean(detail && cached?.hasLoaded),
    hasLoaded: Boolean(cached?.hasLoaded),
    contentVersion: cached ? transcriptContentVersion(cached) : 'empty',
    prependVersion: cached?.olderPrepends ?? 0,
    historyEpoch: cached?.historyEpoch ?? 0,
    latestSeq: cached?.latestSeq ?? 0,
    streaming: streamingKey,
    canMarkRead: sessionCanMarkRead(session),
  });

  useLayoutEffect(() => {
    const transcript = scroll.scrollerRef.current;
    if (!transcript) return;
    transcript.addEventListener(FIND_SELECTION, scroll.pauseFollow);
    return () => transcript.removeEventListener(FIND_SELECTION, scroll.pauseFollow);
  });

  const retry = useCallback(() => {
    void useTranscriptStore.getState().syncConversation(sessionId, { force: true });
    refreshSessionDetail(sessionId);
  }, [sessionId]);

  let body: ReactNode;
  const loading = (text: string) => (
    <Centered>
      <LoaderCircle className="size-5 animate-spin" aria-hidden />
      <p>{text}</p>
    </Centered>
  );
  if (!detail) {
    body = detailError ? <ErrorCard message={detailError} onRetry={retry} /> : loading(t('Loading session details…'));
  } else if (!cached) {
    body = (
      <>
        {detailError && <ConversationErrorBanner message={detailError} onRetry={retry} />}
        {loading(t('Loading conversation…'))}
      </>
    );
  } else {
    // Include a detail error even while the stream still holds a full row,
    // including a session marked missing by a 404 while the row remains live.
    // One banner carries both errors when the transcript failed too, so there
    // is only one Retry action.
    const combinedError = combineConversationErrors(detailError, cached.error);
    const fullRowError = cached.hasLoaded ? combinedError : '';
    body = (
      <>
        {cached.blocked && (
          <p role="status" className="border-b border-line bg-raised/60 px-3 py-1.5 text-[12px] text-muted">
            {cached.blocked === 'transitioning'
              ? t('This conversation is moving between states. The transcript resumes automatically.')
              : t('The daemon cannot serve this conversation right now. It recovers when the session is live.')}
          </p>
        )}
        {fullRowError && <ConversationErrorBanner message={fullRowError} onRetry={retry} />}
        {cached.hasLoaded ? (
          <TranscriptFeed
            sessionId={sessionId}
            cached={cached}
            scroll={scroll}
            streamingKey={streamingKey}
            onLoadEarlier={() => void useTranscriptStore.getState().loadEarlierHistory(sessionId)}
          />
        ) : cached.error ? (
          <ErrorCard message={combinedError} onRetry={retry} />
        ) : detailError ? (
          <ConversationErrorBanner message={detailError} onRetry={retry} />
        ) : (
          loading(cached.loading ? t('Loading conversation…') : t('Waiting for the transcript…'))
        )}
      </>
    );
  }

  return (
    <section
      data-pane={pane}
      tabIndex={-1}
      data-testid="conversation-pane"
      onPointerDownCapture={() => focus(pane)}
      onFocusCapture={() => focus(pane)}
      className={`@container flex min-w-0 flex-1 flex-col overflow-hidden ${split && focused ? 'shadow-[inset_0_2px_0_var(--mj-accent)]' : ''}`}
    >
      {session && <Header session={session} pane={pane} />}
      {parent && (
        <button type="button" onClick={() => open(parent.id)} className="flex shrink-0 items-center gap-2 border-b border-line bg-bg px-3 py-1 text-left text-[12px] text-muted hover:text-fg">
          <Bot size={12} className="shrink-0" aria-hidden />
          <span className="truncate">{withElements(t('Sub-agent of %s'), <span className="text-fg">{parent.title}</span>)}</span>
        </button>
      )}
      <div className="flex min-h-0 flex-1 flex-col">
        <div className="flex min-h-0 flex-1 flex-col overflow-y-auto">{body}</div>
        {session && decisions.length > 0 && (
          <section key={sessionId} aria-label={t('Decisions')} className="max-h-1/2 min-h-0 overflow-y-auto overscroll-contain">
            <div className="mx-auto max-w-3xl space-y-3 p-3">
              {decisions.map(card => (
                <DecisionCardItem key={card.decision_id} card={card} row={session} now={now} conversation />
              ))}
            </div>
          </section>
        )}
      </div>
      {detail && detail.capabilities.open ? (
        <>
          <LiveActivityBars session={detail} />
          <ElicitationHost session={detail} />
          <Composer session={detail} onFollowBottom={scroll.follow} onSendAndNext={sendAndNext} offerDictation />
        </>
      ) : (
        <p className="shrink-0 border-t border-line bg-surface px-3 py-3 text-center text-[12px] text-muted">
          {(session && containerUpgradeHoldText(session)) ?? (session && isHistoryOnly(session)
            ? t('This session has stopped. Its stored history is shown read-only.')
            : detail
              ? notLiveMessage(detail)
              : t('This session is not live.'))}
        </p>
      )}
    </section>
  );
}

/**
 * Keeps the second pane's detail row retained and registers it with the shared
 * transcript store (`startTranscriptSync`) so live updates, mode changes, and
 * stale-history refreshes follow one code path for both panes.
 */
export function useSplitConversation(id: string | null): void {
  useRetainedSessionDetail(id, error => console.warn('Could not load session detail', error));
  useEffect(() => {
    if (!id) return;
    void useTranscriptStore.getState().watchConversation(id);
    return () => useTranscriptStore.getState().unwatchConversation(id);
  }, [id]);
}
