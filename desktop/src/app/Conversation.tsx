import { useCallback, useEffect, useMemo, useState, type ReactNode } from 'react';
import {
  AlertTriangle, Bot, Copy, Eye, FileDiff, FolderInput, GitBranch, LoaderCircle, MoreHorizontal, MoveRight,
  PauseCircle, Pencil, Play, RefreshCw, RotateCcw, SlidersHorizontal, Trash2, Upload, X,
} from 'lucide-react';
import { apiFetch } from '@/api/client';
import { isSummaryRow } from '@/api/types';
import type { ControllerAction, SessionRow, ViewerSession } from '@/api/types';
import { copySessionId } from '@/components/copySessionId';
import { Composer } from '@/features/conversation/Composer';
import { LiveActivityBars } from '@/features/conversation/LiveActivityBars';
import { TranscriptFeed } from '@/features/conversation/TranscriptFeed';
import { selectStreamingEntryKey, sessionCanMarkRead, transcriptContentVersion } from '@/features/conversation/conversationData';
import { describeError } from '@/features/conversation/format';
import { useConversationScroll } from '@/features/conversation/useConversationScroll';
import { ElicitationHost } from '@/features/elicitation/ElicitationHost';
import { useLifecycleModal } from '@/features/lifecycle/useLifecycleModal';
import { useSessionStore } from '@/stores/useSessionStore';
import { isHistoryOnly, useTranscriptStore, visibleOlderItems } from '@/stores/useTranscriptStore';
import { useUiStore } from '@/stores/useUiStore';
import { ATTENTION_LABEL, configValue, projectOf, targetKind } from './model';
import { useDesktop } from './store';
import { AttentionGlyph, Button, Chip, IconButton, TargetIcon } from './ui';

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
      <div className="mt-2"><Button onClick={onRetry}><RefreshCw size={13} aria-hidden /> Try again</Button></div>
    </div>
  );
}

function notLiveMessage(session: ViewerSession): string {
  switch (session.lifecycle) {
    case 'suspended':
      return 'This session is suspended.';
    case 'starting':
      return 'This session is starting. The conversation appears once it is live.';
    case 'suspending':
      return 'This session is suspending. Its conversation is paused.';
    case 'failed':
      return session.launch_error || 'This session failed to launch.';
    default:
      return 'This session is not accepting messages right now.';
  }
}

interface MenuItem {
  id: string;
  label: string;
  icon: ReactNode;
  run: () => void;
  danger?: boolean;
  divider?: boolean;
}

/**
 * Push the session's current commit to a branch on the repository's push
 * remote, through the daemon's export route. The daemon refuses when the
 * session is mid-turn or has no remote, and says why; that reason is shown.
 */
function PushBranchDialog({ session, onClose }: { session: SessionRow; onClose: () => void }) {
  const current = session.detail === false ? undefined : session.branch;
  const [branch, setBranch] = useState(current ?? '');
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const push = async () => {
    setBusy(true);
    setError(null);
    try {
      const result = await apiFetch<{ branch: string; remote: string }>(`/api/v1/sessions/${encodeURIComponent(session.id)}/export`, {
        method: 'POST',
        json: { kind: 'branch', branch: branch.trim() },
      });
      useUiStore.getState().pushToast('success', `Pushed ${result.branch} to ${result.remote}.`);
      onClose();
    } catch (failure) {
      setError(describeError(failure));
      setBusy(false);
    }
  };
  return (
    <div className="fixed inset-0 z-[60] flex justify-center bg-black/40 pt-[16vh]" onMouseDown={onClose}>
      <form
        role="dialog"
        aria-label="Push branch"
        className="h-fit w-[440px] rounded-lg border border-line bg-surface p-4 shadow-2xl"
        onMouseDown={event => event.stopPropagation()}
        onSubmit={event => {
          event.preventDefault();
          void push();
        }}
      >
        <h2 className="text-[15px] font-semibold">Push branch</h2>
        <p className="mt-1 text-[12px] text-muted">
          Pushes the session's committed work to this branch on the repository's push remote. Uncommitted changes stay in the session.
        </p>
        <input
          autoFocus
          value={branch}
          onChange={event => setBranch(event.target.value)}
          placeholder="Branch name, for example fix/login"
          aria-label="Branch name"
          className="mt-3 h-8 w-full rounded border border-line bg-bg px-2 font-mono text-[12px] outline-none focus:border-accent"
        />
        {error && <p role="alert" className="mt-2 text-[12px] text-danger">{error}</p>}
        <div className="mt-3 flex justify-end gap-2">
          <Button onClick={onClose}>Cancel</Button>
          <button type="submit" disabled={busy || !branch.trim()} className="inline-flex h-7 items-center gap-1.5 rounded bg-accent px-3 text-[12px] font-medium text-accent-fg disabled:opacity-50">
            {busy && <LoaderCircle size={13} className="animate-spin" aria-hidden />} Push
          </button>
        </div>
      </form>
    </div>
  );
}

function ActionsMenu({ session }: { session: SessionRow }) {
  const [open, setOpen] = useState(false);
  const [pushing, setPushing] = useState(false);
  const id = session.id;
  const capabilities = session.capabilities;
  const transitioning = Boolean(session.transitioning || session.verdict.transition);
  const run = (action: ControllerAction, failure: string) =>
    void useSessionStore
      .getState()
      .dispatchAction(action)
      .catch(error => useUiStore.getState().pushToast('error', `${failure}: ${describeError(error)}`));
  const modal = (kind: 'rename' | 'change-workspace' | 'container-settings' | 'suspend' | 'destroy') =>
    useLifecycleModal.getState().openModal({ kind, sessionId: id });

  // Every gate below is a capability or verdict the daemon sent; the client never derives one.
  const items: (MenuItem | false | undefined)[] = [
    capabilities.open && !transitioning && { id: 'review', label: 'Start review', icon: <Eye size={14} />, run: () => run({ action: 'start-review', session_id: id }, 'Could not start a review') },
    {
      id: 'refresh', label: 'Refresh', icon: <RefreshCw size={14} />,
      run: () => {
        const store = useSessionStore.getState();
        if (store.sessionsById[id]?.detail === false) void store.ensureSessionDetail(id).catch(() => {});
        void useTranscriptStore.getState().syncConversation(id, { force: true });
      },
    },
    session.lifecycle === 'live' && capabilities.open && { id: 'push', label: 'Push branch…', icon: <Upload size={14} />, divider: true, run: () => setPushing(true) },
    capabilities.move_session && session.verdict.move_session === 'ready' && session.workspace_id
      ? { id: 'move', label: 'Move to another target…', icon: <MoveRight size={14} />, run: () => useUiStore.getState().navigate({ name: 'move', workspaceId: session.workspace_id ?? '', sessionId: id }) }
      : undefined,
    capabilities.rename && { id: 'rename', label: 'Rename…', icon: <Pencil size={14} />, run: () => modal('rename') },
    capabilities.change_workspace && session.verdict.change_workspace === 'ready' && { id: 'workspace', label: 'Change workspace…', icon: <FolderInput size={14} />, run: () => modal('change-workspace') },
    capabilities.container_settings && session.lifecycle === 'live' && { id: 'container', label: 'Container settings…', icon: <SlidersHorizontal size={14} />, run: () => modal('container-settings') },
    capabilities.restart && session.verdict.restart === 'ready' && { id: 'restart', label: 'Restart', icon: <RotateCcw size={14} />, divider: true, run: () => run({ action: 'restart', session_id: id }, 'Could not restart') },
    capabilities.suspend && session.lifecycle === 'live' && { id: 'suspend', label: 'Suspend…', icon: <PauseCircle size={14} />, run: () => modal('suspend') },
    capabilities.destroy && { id: 'destroy', label: 'Destroy…', icon: <Trash2 size={14} />, danger: true, run: () => modal('destroy') },
    { id: 'copy', label: 'Copy session ID', icon: <Copy size={14} />, divider: true, run: () => void copySessionId(id) },
  ];

  return (
    <div className="relative">
      <IconButton title="Session actions" active={open} onClick={() => setOpen(!open)}><MoreHorizontal size={15} /></IconButton>
      {open && (
        <>
          <div className="fixed inset-0 z-30" aria-hidden onClick={() => setOpen(false)} />
          <div role="menu" aria-label="Session actions" className="absolute right-0 top-8 z-40 w-56 rounded-md border border-line bg-surface py-1 shadow-xl">
            {items.filter((item): item is MenuItem => Boolean(item)).map(item => (
              <div key={item.id}>
                {item.divider && <div className="my-1 border-t border-line" />}
                <button
                  type="button"
                  role="menuitem"
                  onClick={() => {
                    setOpen(false);
                    item.run();
                  }}
                  className={`flex w-full items-center gap-2 px-3 py-1.5 text-left hover:bg-raised ${item.danger ? 'text-danger' : ''}`}
                >
                  <span className="text-muted" aria-hidden>{item.icon}</span>
                  {item.label}
                </button>
              </div>
            ))}
          </div>
        </>
      )}
      {pushing && <PushBranchDialog session={session} onClose={() => setPushing(false)} />}
    </div>
  );
}

function Header({ session, pane }: { session: SessionRow; pane: 'main' | 'split' }) {
  const meta = useSessionStore(state => state.meta);
  const { set, closeSplit, focus } = useDesktop.getState();
  const transition = session.verdict.transition;
  const status = transition ? transition : session.lifecycle === 'suspended' ? 'suspended' : ATTENTION_LABEL[session.attention];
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
              <Play size={13} aria-hidden /> Resume
            </Button>
          )}
          <IconButton title="Changes" onClick={() => showPanel('changes')}><FileDiff size={15} /></IconButton>
          <IconButton title="Review" onClick={() => showPanel('review')}><Eye size={15} /></IconButton>
          {kids > 0 && <IconButton title={`Sub-agents and reviewers (${kids})`} onClick={() => showPanel('agents')}><Bot size={15} /></IconButton>}
          <ActionsMenu session={session} />
          {pane === 'split' && <IconButton title="Close this pane" onClick={closeSplit}><X size={15} /></IconButton>}
        </div>
      </div>
      <div className="flex items-center gap-1.5 overflow-hidden">
        <Chip title="Project">{projectOf(session)}</Chip>
        <Chip title="Target the session runs on"><TargetIcon kind={targetKind(meta, session.target_id)} />{session.target_id}</Chip>
        {branch && <Chip title="Branch"><GitBranch size={11} aria-hidden />{branch}</Chip>}
        {model && <Chip title="Model">{model}</Chip>}
        <Chip title="Profile (subscription)">{session.profile_id}</Chip>
        {session.verdict.review_working && <Chip tone="accent">review running</Chip>}
        {session.detail !== false && session.plan_mode_active && <Chip tone="warn">plan mode</Chip>}
      </div>
    </header>
  );
}

export function Conversation({ sessionId, pane }: { sessionId: string; pane: 'main' | 'split' }) {
  const session = useSessionStore(state => state.sessionsById[sessionId]);
  const parent = useSessionStore(state => (session?.subagent_parent_id ? state.sessionsById[session.subagent_parent_id] : undefined));
  const cached = useTranscriptStore(state => state.entries[sessionId]);
  const detailError = useSessionStore(state => state.detailErrors[sessionId]);
  const split = useDesktop(state => state.splitId !== null);
  const focused = useDesktop(state => state.focused === pane);
  const { focus, open } = useDesktop.getState();
  const detail = session && !isSummaryRow(session) ? session : undefined;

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
    if (store.sessionsById[sessionId]?.detail === false) {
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
    body = <Centered><p>This session no longer exists.</p></Centered>;
  } else if (isSummaryRow(session)) {
    body = detailError ? <ErrorCard message={detailError} onRetry={retry} /> : loading('Loading session details…');
  } else if (!cached) {
    body = loading('Loading conversation…');
  } else {
    body = (
      <div className="flex min-h-0 flex-1 flex-col">
        {cached.blocked && (
          <p role="status" className="border-b border-line bg-raised/60 px-3 py-1.5 text-[12px] text-muted">
            {cached.blocked === 'transitioning'
              ? 'This conversation is moving between states. The transcript resumes automatically.'
              : 'The daemon cannot serve this conversation right now. It recovers when the session is live.'}
          </p>
        )}
        {cached.hasLoaded && cached.error && (
          <p role="alert" className="flex items-center gap-2 border-b border-danger/40 bg-danger/10 px-3 py-1.5 text-[12px] text-danger">
            <AlertTriangle className="size-3.5 shrink-0" aria-hidden />
            <span className="min-w-0 flex-1 break-words">{cached.error}</span>
            <Button onClick={retry}>Retry</Button>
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
          loading(cached.loading ? 'Loading conversation…' : 'Waiting for the transcript…')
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
          <span className="truncate">Sub-agent of <span className="text-fg">{parent.title}</span></span>
        </button>
      )}
      {body}
      {detail && detail.capabilities.open ? (
        <>
          <LiveActivityBars session={detail} />
          <ElicitationHost session={detail} />
          <Composer session={detail} onFollowBottom={scroll.follow} />
        </>
      ) : (
        <p className="shrink-0 border-t border-line bg-surface px-3 py-3 text-center text-[12px] text-muted">
          {session && isHistoryOnly(session)
            ? 'This session has stopped. Its stored history is shown read-only.'
            : detail
              ? notLiveMessage(detail)
              : 'This session is not live.'}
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
  const version = useSessionStore(state => (id ? state.conversationVersions[id] : undefined));
  const live = useSessionStore(state => state.streamStatus === 'live');
  const hasEntry = useTranscriptStore(state => (id ? Boolean(state.entries[id]) : false));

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

  useEffect(() => {
    if (id && hasEntry && live) void useTranscriptStore.getState().syncConversation(id);
  }, [id, hasEntry, version, live]);
}
