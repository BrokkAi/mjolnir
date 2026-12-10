import { useCallback, useEffect, useMemo, useRef, type ReactNode } from 'react';
import { AlertTriangle, Bot, Eye, FileDiff, GitBranch, LoaderCircle, Play, RefreshCw, X } from 'lucide-react';
import { isSummaryRow } from '@/api/types';
import type { SessionRow, ViewerSession } from '@/api/types';
import { Composer } from '@/features/conversation/Composer';
import { LiveActivityBars } from '@/features/conversation/LiveActivityBars';
import { TranscriptFeed } from '@/features/conversation/TranscriptFeed';
import { selectStreamingEntryKey, sessionCanMarkRead, transcriptContentVersion } from '@/features/conversation/conversationData';
import { describeError } from '@/features/conversation/format';
import { useConversationScroll } from '@/features/conversation/useConversationScroll';
import { ElicitationHost } from '@/features/elicitation/ElicitationHost';
import { retainSessionDetail, selectSessionRow, useSessionStore } from '@/stores/useSessionStore';
import { isHistoryOnly, isHistoryStale, useTranscriptStore, visibleOlderItems } from '@/stores/useTranscriptStore';
import { useUiStore } from '@/stores/useUiStore';
import { t, tf } from '@/l10n';
import { ATTENTION_LABEL, configValue, projectOf, targetKind } from './model';
import { SessionMenuButton } from './SessionMenu';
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
  const { set, closeSplit, focus } = useDesktop.getState();
  const transition = session.verdict.transition;
  const status = transition ? transition : session.lifecycle === 'suspended' ? t('Suspended') : ATTENTION_LABEL[session.attention]();
  const kids = (session.subagent_session_ids?.length ?? 0) + (session.reviewer_session_ids?.length ?? 0) +
    (session.detail === false ? 0 : session.native_subagents?.length ?? 0);
  const branch = session.detail === false ? undefined : session.branch;
  const model = configValue(session, 'model');
  const resumable = session.lifecycle === 'suspended' && session.capabilities.resume && session.workspace_id;
  const showPanel = (panel: 'changes' | 'review' | 'agents' | 'info') => {
    focus(pane);
    set({ panel });
  };
  return (
    <header className="flex shrink-0 flex-col gap-1.5 border-b border-line bg-surface px-3 py-2">
      <div className="flex items-center gap-2">
        <AttentionGlyph attention={session.attention} />
        <h1 title={session.title} className="min-w-0 flex-1 truncate text-[14px] font-semibold">{session.title || session.id}</h1>
        <span className="hidden shrink-0 text-[11px] capitalize text-muted @2xl:inline">{status}</span>
        <div className="flex shrink-0 items-center gap-1">
          {resumable && (
            <Button primary onClick={() => useUiStore.getState().navigate({ name: 'resume', workspaceId: session.workspace_id ?? '', sessionId: session.id })}>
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
  const parent = useSessionStore(state => (session?.subagent_parent_id ? selectSessionRow(state, session.subagent_parent_id) : undefined));
  const cached = useTranscriptStore(state => state.entries[sessionId]);
  const detailError = useSessionStore(state => state.detailErrors[sessionId]);
  const split = useDesktop(state => state.splitId !== null);
  const focused = useDesktop(state => state.focused === pane);
  const { focus, open } = useDesktop.getState();
  const detail = session && !isSummaryRow(session) ? session : undefined;

  useEffect(() => retainSessionDetail(sessionId), [sessionId]);

  const inLive = useSessionStore(state => Boolean(state.sessionsById[sessionId]));
  const wasLive = useRef({ id: sessionId, live: inLive });
  useEffect(() => {
    const transitioned = wasLive.current.id === sessionId && wasLive.current.live && !inLive;
    wasLive.current = { id: sessionId, live: inLive };
    if (!useSessionStore.getState().sessionsById[sessionId]) {
      void useSessionStore.getState().ensureSessionDetail(sessionId, { force: transitioned }).catch(() => {});
    }
  }, [sessionId, inLive]);

  useEffect(() => {
    const parentId = session?.subagent_parent_id;
    if (parentId && !selectSessionRow(useSessionStore.getState(), parentId)) {
      void useSessionStore.getState().ensureSessionDetail(parentId).catch(() => {});
    }
  }, [session?.subagent_parent_id]);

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
    olderCount: cached ? visibleOlderItems(cached).length : 0,
    latestSeq: cached?.latestSeq ?? 0,
    streaming: streamingKey,
    canMarkRead: sessionCanMarkRead(session),
  });

  const retry = useCallback(() => {
    void useTranscriptStore.getState().syncConversation(sessionId, { force: true });
    const store = useSessionStore.getState();
    if (!selectSessionRow(store, sessionId) || selectSessionRow(store, sessionId)?.detail === false) {
      void store.ensureSessionDetail(sessionId).catch(error => console.warn('Could not load session detail', describeError(error)));
    }
  }, [sessionId]);

  let body: ReactNode;
  const loading = (text: string) => (
    <Centered>
      <LoaderCircle className="size-5 animate-spin" aria-hidden />
      <p>{text}</p>
    </Centered>
  );
  if (!session) {
    body = detailError ? <ErrorCard message={detailError} onRetry={retry} /> : loading(t('Loading session details…'));
  } else if (isSummaryRow(session)) {
    body = detailError ? <ErrorCard message={detailError} onRetry={retry} /> : loading(t('Loading session details…'));
  } else if (!cached) {
    body = loading(t('Loading conversation…'));
  } else {
    body = (
      <div className="flex min-h-0 flex-1 flex-col">
        {cached.blocked && (
          <p role="status" className="border-b border-line bg-raised/60 px-3 py-1.5 text-[12px] text-muted">
            {cached.blocked === 'transitioning'
              ? t('This conversation is moving between states. The transcript resumes automatically.')
              : t('The daemon cannot serve this conversation right now. It recovers when the session is live.')}
          </p>
        )}
        {cached.hasLoaded && cached.error && (
          <p role="alert" className="flex items-center gap-2 border-b border-danger/40 bg-danger/10 px-3 py-1.5 text-[12px] text-danger">
            <AlertTriangle className="size-3.5 shrink-0" aria-hidden />
            <span className="min-w-0 flex-1 break-words">{cached.error}</span>
            <Button onClick={retry}>{t('Retry')}</Button>
          </p>
        )}
        {cached.hasLoaded ? (
          <TranscriptFeed
            sessionId={sessionId}
            cached={cached}
            scroll={scroll}
            streamingKey={streamingKey}
            onLoadEarlier={() => void useTranscriptStore.getState().loadEarlierHistory(sessionId)}
          />
        ) : cached.error ? (
          <ErrorCard message={cached.error} onRetry={retry} />
        ) : (
          loading(cached.loading ? t('Loading conversation…') : t('Waiting for the transcript…'))
        )}
      </div>
    );
  }

  return (
    <section
      data-pane={pane}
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
      {body}
      {detail && detail.capabilities.open ? (
        <>
          <LiveActivityBars session={detail} />
          <ElicitationHost session={detail} />
          <Composer session={detail} onFollowBottom={scroll.follow} offerDictation />
        </>
      ) : (
        <p className="shrink-0 border-t border-line bg-surface px-3 py-3 text-center text-[12px] text-muted">
          {session && isHistoryOnly(session)
            ? t('This session has stopped. Its stored history is shown read-only.')
            : detail
              ? notLiveMessage(detail)
              : t('This session is not live.')}
        </p>
      )}
    </section>
  );
}

/**
 * Keeps the second pane's conversation loaded and current. The web transcript
 * store follows one "active" conversation (the route's); this does the same
 * job for the split pane: create its cache entry, fetch detail for a summary
 * row, and fetch again whenever the stream reports a newer transcript.
 */
export function useSplitConversation(id: string | null): void {
  const needsDetail = useSessionStore(state =>
    id ? state.sessionsById[id]?.detail === false || state.staleDetailIds[id] === true : false,
  );
  const row = useSessionStore(state => (id ? selectSessionRow(state, id) : undefined));
  const historyOnly = isHistoryOnly(row);
  const readable = Boolean(row && row.capabilities.open && !row.verdict.transition);
  const version = useSessionStore(state => (id ? state.conversationVersions[id] : undefined));
  const live = useSessionStore(state => state.streamStatus === 'live');
  const hasEntry = useTranscriptStore(state => (id ? Boolean(state.entries[id]) : false));
  const prior = useRef({ id, historyOnly, readable });

  useEffect(() => {
    if (!id || hasEntry) return;
    // openConversation is the only way to create a cache entry, and it also
    // makes the conversation the active one; hand that role straight back.
    const transcripts = useTranscriptStore.getState();
    const active = transcripts.activeId;
    void transcripts.openConversation(id);
    if (active && active !== id) void transcripts.openConversation(active);
  }, [id, hasEntry]);

  useEffect(() => {
    if (!id || !needsDetail) return;
    useSessionStore.getState().ensureSessionDetail(id).catch(error => console.warn('Could not load session detail', error));
  }, [id, needsDetail]);

  const rowOrdinal = row && row.detail !== false ? row.latest_event_ordinal : null;
  useEffect(() => {
    const same = prior.current.id === id;
    const becameHistoryOnly = historyOnly && (!same || !prior.current.historyOnly);
    const becameReadable = readable && (!same || !prior.current.readable);
    prior.current = { id, historyOnly, readable };
    if (!id || !hasEntry) return;
    const cached = useTranscriptStore.getState().entries[id];
    if (!cached) return;
    if (historyOnly && ((becameHistoryOnly && (isHistoryStale(cached, row) || cached.blocked !== null)) || (cached.historyLoaded && isHistoryStale(cached, row)))) {
      void useTranscriptStore.getState().syncConversation(id, { force: true });
    } else if (becameReadable && (cached.blocked !== null || cached.historyLoaded)) {
      void useTranscriptStore.getState().syncConversation(id, { force: true });
    }
  }, [id, hasEntry, historyOnly, readable, rowOrdinal]);

  useEffect(() => {
    if (id && hasEntry && live) void useTranscriptStore.getState().syncConversation(id);
  }, [id, hasEntry, version, live]);
}
