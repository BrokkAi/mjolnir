import { ClippedSessionTitle } from '../../components/ClippedSessionTitle';
import { useCallback, useEffect, useState, type ReactNode } from 'react';
import {
  Bell,
  BellOff,
  CheckCheck,
  ChevronLeft,
  Copy,
  Eye,
  FileDiff,
  FolderInput,
  Info,
  MoreHorizontal,
  MoveRight,
  PauseCircle,
  Pencil,
  RefreshCw,
  RotateCcw,
  SlidersHorizontal,
  Trash2,
  Users,
} from 'lucide-react';
import { sessionTitle, isParkedRoot, type ControllerAction, type SessionRow } from '../../api/types';
import { copySessionId } from '../../components/copySessionId';
import { HeaderActions } from '../../components/shell/HeaderActions';
import { refreshSessionDetail, selectSessionRow, useSessionStore } from '../../stores/useSessionStore';
import { useTranscriptStore } from '../../stores/useTranscriptStore';
import { useUiStore, type Route } from '../../stores/useUiStore';
import { useLifecycleModal } from '../lifecycle/useLifecycleModal';
import { describeError } from './format';
import { failureDismissalTarget } from '../notifications/notificationsLogic';
import { t, tc, tf, tn } from '../../l10n';

/**
 * The conversation title bar. On phones the action buttons portal into the
 * shell's header, so a conversation never grows a second title bar; on desktop
 * this compact strip is the only header and renders the same buttons inline.
 */

export interface ConversationHeaderProps {
  session: SessionRow;
  sessionId: string;
  subagentParentId?: string;
  childKind?: 'reviewer';
  onOpenSubagents: () => void;
  onOpenDiff: () => void;
  onOpenInfo: () => void;
}

const TRANSITION_LABEL: Record<string, () => string> = {
  starting: () => t('Starting'),
  resuming: () => t('Resuming'),
  moving: () => t('Moving'),
  suspending: () => t('Suspending'),
  destroying: () => t('Destroying'),
  stopping: () => t('Stopping'),
};

function statusOf(session: SessionRow): { label: string; dot: string } {
  const transition = session.verdict.transition;
  if (transition) return { label: TRANSITION_LABEL[transition]?.() ?? transition, dot: 'bg-warn' };
  if (session.transitioning) return { label: t('Transitioning'), dot: 'bg-warn' };
  if (session.waking) return { label: t('Waking…'), dot: 'bg-muted animate-pulse' };
  if (session.verdict.working) return { label: t('Working'), dot: 'bg-ok animate-pulse' };
  if (session.attention === 'failed' || session.attention === 'unreachable') {
    return { label: tc('session state', 'Failed'), dot: 'bg-danger' };
  }
  if (isParkedRoot(session)) return { label: t('Parked'), dot: 'bg-muted' };
  if (session.lifecycle === 'suspended') return { label: t('Suspended'), dot: 'bg-muted' };
  if (session.verdict.waiting_for) return { label: tf('Waiting for: %s', session.verdict.waiting_for), dot: 'bg-ok' };
  if (session.lifecycle === 'live') return { label: tc('session state', 'Live'), dot: 'bg-ok' };
  return { label: session.lifecycle, dot: 'bg-muted' };
}

function IconButton({
  label,
  onClick,
  expanded,
  children,
}: {
  label: string;
  onClick: () => void;
  expanded?: boolean;
  children: ReactNode;
}) {
  return (
    <button
      type="button"
      aria-label={label}
      title={label}
      aria-haspopup={expanded === undefined ? undefined : 'menu'}
      aria-expanded={expanded}
      onClick={onClick}
      className="relative grid size-10 place-items-center rounded-lg text-fg hover:bg-raised active:bg-raised"
    >
      {children}
    </button>
  );
}

interface MenuAction {
  id: string;
  label: string;
  icon: ReactNode;
  onSelect: () => void;
  danger?: boolean;
  separatorBefore?: boolean;
}

function OverflowMenu({ items }: { items: MenuAction[] }) {
  const [open, setOpen] = useState(false);

  useEffect(() => {
    if (!open) return;
    const onKeyDown = (event: KeyboardEvent) => {
      if (event.key !== 'Escape' || event.defaultPrevented) return;
      event.preventDefault();
      setOpen(false);
    };
    window.addEventListener('keydown', onKeyDown);
    return () => window.removeEventListener('keydown', onKeyDown);
  }, [open]);

  return (
    <>
      <IconButton label={t('More actions')} expanded={open} onClick={() => setOpen(value => !value)}>
        <MoreHorizontal className="size-5" aria-hidden />
      </IconButton>
      {open && (
        <>
          <div
            className="fixed inset-0 z-40"
            aria-hidden="true"
            onClick={() => setOpen(false)}
          />
          <div
            role="menu"
            aria-label={t('Session actions')}
            className="fixed right-2 top-14 z-50 max-h-[calc(100dvh-4rem)] w-max min-w-60 max-w-[calc(100vw-1rem)] overflow-y-auto rounded-xl border border-line bg-surface p-1 shadow-2xl"
          >
            {items.map(item => (
              <div key={item.id}>
                {item.separatorBefore && <div className="my-1 border-t border-line" />}
                <button
                  type="button"
                  role="menuitem"
                  onClick={() => {
                    setOpen(false);
                    item.onSelect();
                  }}
                  className={`flex min-h-9 w-full items-center gap-2 rounded-lg px-2.5 py-1.5 text-left text-sm hover:bg-raised ${
                    item.danger ? 'text-danger' : 'text-fg'
                  }`}
                >
                  <span className="grid size-4 place-items-center" aria-hidden>
                    {item.icon}
                  </span>
                  <span className="min-w-0 flex-1 truncate">{item.label}</span>
                </button>
              </div>
            ))}
          </div>
        </>
      )}
    </>
  );
}

export function ConversationHeader({
  session,
  sessionId,
  subagentParentId,
  childKind,
  onOpenSubagents,
  onOpenDiff,
  onOpenInfo,
}: ConversationHeaderProps) {
  const parent = useSessionStore(state => (subagentParentId ? selectSessionRow(state, subagentParentId) : undefined));
  const parentTitle = sessionTitle(parent, '');
  const status = statusOf(session);
  const capabilities = session.capabilities;
  const nativeSubagentCount = session.detail === false ? 0 : (session.native_subagents?.length ?? 0);
  const activeSubagentCount = session.verdict?.working_children ?? 0;
  const hasAnySubagents =
    activeSubagentCount > 0 ||
    (session.subagent_session_ids?.length ?? 0) +
    (session.reviewer_session_ids?.length ?? 0) +
    nativeSubagentCount > 0;
  const detail =
    session.activity_details?.label || session.activity || '';

  const navigate = useCallback((route: Route) => useUiStore.getState().navigate(route), []);

  const runAction = useCallback(
    (action: ControllerAction, failure: (detail: string) => string) => {
      void useSessionStore
        .getState()
        .dispatchAction(action)
        .catch(error => useUiStore.getState().pushToast('error', failure(describeError(error))));
    },
    [],
  );

  const refresh = useCallback(() => {
    refreshSessionDetail(sessionId);
    void useTranscriptStore.getState().syncConversation(sessionId, { force: true });
  }, [sessionId]);

  const openModal = useCallback(
    (kind: 'rename' | 'change-workspace' | 'container-settings' | 'retry-container-upgrade' | 'suspend' | 'destroy') =>
      useLifecycleModal.getState().openModal({ kind, sessionId }),
    [sessionId],
  );

  const actions: MenuAction[] = [
    {
      id: 'review',
      label: t('Start review'),
      icon: <Eye className="size-4" />,
      onSelect: () =>
        runAction({ action: 'start-review', session_id: sessionId }, detail => tf('Could not start a review: %s', detail)),
    },
    {
      id: 'refresh',
      label: t('Refresh'),
      icon: <RefreshCw className="size-4" />,
      onSelect: refresh,
    },
    {
      id: 'info',
      label: t('Session info'),
      icon: <Info className="size-4" />,
      onSelect: onOpenInfo,
    },
    {
      id: 'move',
      label: session.verdict.move_retry ? t('Retry move') : t('Move session'),
      icon: <MoveRight className="size-4" />,
      separatorBefore: true,
      onSelect: () => navigate({ name: 'move', workspaceId: session.workspace_id ?? '', sessionId }),
    },
    {
      id: 'notifications-ignored',
      label: session.notifications_ignored === true ? t('Unmute') : t('Mute'),
      icon: <BellOff className="size-4" />,
      onSelect: () =>
        runAction(
          {
            action: 'set-session-notifications-ignored',
            session_id: sessionId,
            ignored: session.notifications_ignored !== true,
          },
          detail => tf('Could not update notifications: %s', detail),
        ),
    },
    {
      id: 'dismiss-failure',
      label: t('Dismiss failure'),
      icon: <CheckCheck className="size-4" />,
      onSelect: () => {
        const target = failureDismissalTarget(session);
        if (target) runAction(
          { action: 'dismiss-notification', session_id: sessionId, target },
          detail => tf('Could not update notifications: %s', detail),
        );
      },
    },
    {
      id: 'show-work-complete',
      label: t('Show answers and work completions in Notifications'),
      icon: <Bell className="size-4" />,
      onSelect: () => runAction(
        { action: 'set-session-notifications-ignored', session_id: sessionId, work_complete_only: true, ignored: false },
        detail => tf('Could not update notifications: %s', detail),
      ),
    },
    {
      id: 'rename',
      label: t('Rename'),
      icon: <Pencil className="size-4" />,
      onSelect: () => openModal('rename'),
    },
    {
      id: 'workspace',
      label: t('Change workspace'),
      icon: <FolderInput className="size-4" />,
      onSelect: () => openModal('change-workspace'),
    },
    {
      id: 'container',
      label: t('Container settings'),
      icon: <SlidersHorizontal className="size-4" />,
      onSelect: () => openModal('container-settings'),
    },
    {
      id: 'retry-upgrade',
      label: t('Retry container upgrade'),
      icon: <SlidersHorizontal className="size-4" />,
      onSelect: () => openModal('retry-container-upgrade'),
    },
    {
      id: 'restart',
      label: t('Restart'),
      icon: <RotateCcw className="size-4" />,
      separatorBefore: true,
      onSelect: () => runAction({ action: 'restart', session_id: sessionId }, detail => tf('Could not restart: %s', detail)),
    },
    {
      id: 'suspend',
      label: t('Suspend'),
      icon: <PauseCircle className="size-4" />,
      onSelect: () => openModal('suspend'),
    },
    {
      id: 'destroy',
      label: t('Destroy'),
      icon: <Trash2 className="size-4" />,
      danger: true,
      onSelect: () => openModal('destroy'),
    },
    {
      id: 'copy-session-id',
      label: t('Copy session ID'),
      icon: <Copy className="size-4" />,
      separatorBefore: true,
      onSelect: () => void copySessionId(sessionId),
    },
  ];

  // Capability gates come from the server; the browser never re-derives them.
  const visible = actions.filter(item => {
    switch (item.id) {
      case 'refresh':
      case 'info':
      case 'copy-session-id':
        return true;
      case 'review':
        return capabilities.start_review === true;
      case 'move':
        return Boolean(capabilities.move_session && session.workspace_id);
      case 'rename':
        return Boolean(capabilities.rename);
      case 'show-work-complete':
        return session.state !== 'launching' && session.work_complete_ignored === true;
      case 'notifications-ignored':
        return session.state !== 'launching';
      case 'dismiss-failure':
        return failureDismissalTarget(session) !== null;
      case 'workspace':
        return (
          Boolean(capabilities.change_workspace) &&
          session.verdict.change_workspace === 'ready'
        );
      case 'container':
        return Boolean(capabilities.container_settings) && session.lifecycle === 'live';
      case 'retry-upgrade':
        return Boolean(capabilities.retry_container_upgrade);
      case 'restart':
        return Boolean(capabilities.restart) && session.verdict.restart === 'ready';
      case 'suspend':
        return Boolean(capabilities.suspend) && session.lifecycle === 'live';
      case 'destroy':
        return Boolean(capabilities.destroy);
      default:
        return false;
    }
  });

  const buttons = (
    <>
      {hasAnySubagents && (
        <IconButton
          label={
            activeSubagentCount > 0
              ? tn(activeSubagentCount, 'Sub-agents and reviewers, %d active', 'Sub-agents and reviewers, %d active', activeSubagentCount)
              : t('Sub-agents and reviewers')
          }
          onClick={onOpenSubagents}
        >
          <Users className="size-5" aria-hidden />
          {activeSubagentCount > 0 && <span className="absolute -right-0.5 -top-0.5 rounded-full bg-accent px-1 text-[10px] font-semibold leading-4 text-accent-fg">
            {activeSubagentCount}
          </span>}
        </IconButton>
      )}
      <IconButton label={t('Session diff')} onClick={onOpenDiff}>
        <FileDiff className="size-5" aria-hidden />
      </IconButton>
      <OverflowMenu items={visible} />
    </>
  );

  return (
    <>
      {subagentParentId && (
        <nav
          aria-label={t('Parent conversation')}
          className="flex shrink-0 items-center border-b border-line bg-surface px-2 py-1 md:hidden"
        >
          <button
            type="button"
            onClick={() => navigate({ name: 'conversation', sessionId: subagentParentId })}
            className="inline-flex min-h-7 min-w-0 items-center gap-1 rounded-lg px-1.5 text-[11.5px] text-muted hover:bg-raised hover:text-fg"
          >
            <ChevronLeft className="size-3.5 shrink-0" aria-hidden />
            <Users className="size-3.5 shrink-0" aria-hidden />
            <span className="max-w-60 truncate">
              <ClippedSessionTitle row={parent} fallback={childKind === 'reviewer' ? t('Reviewers') : t('Sub-agents')} />
            </span>
          </button>
        </nav>
      )}
      <header className="relative hidden shrink-0 items-center gap-2 border-b border-line bg-surface px-2 py-1.5 md:flex">
        {subagentParentId && (
          <>
            <button
              type="button"
              onClick={() => navigate({ name: 'conversation', sessionId: subagentParentId })}
              className="inline-flex min-h-8 min-w-0 items-center gap-1 rounded-lg px-1.5 text-xs text-muted hover:bg-raised hover:text-fg"
              aria-label={parentTitle ? tf('Back to parent conversation: %s', parentTitle) : t('Back to parent conversation')}
            >
              <ChevronLeft className="size-3.5 shrink-0" aria-hidden />
              <Users className="size-3.5 shrink-0" aria-hidden />
              <span className="max-w-48 truncate"><ClippedSessionTitle row={parent} fallback={childKind === 'reviewer' ? t('Reviewers') : t('Sub-agents')} /></span>
            </button>
            <ChevronLeft className="size-3.5 shrink-0 rotate-180 text-muted" aria-hidden />
          </>
        )}
        <div className="min-w-0 flex-1">
          <div className="flex min-w-0 items-center gap-2">
            <h2 className="min-w-0 truncate text-[13.5px] font-semibold tracking-tight text-fg">
              <ClippedSessionTitle row={session} fallback={sessionId} />
            </h2>
            <span className={`inline-flex items-center gap-1.5 rounded-full border border-line px-2 py-0.5 text-[10.5px] text-muted ${session.verdict.waiting_for ? 'min-w-0' : 'shrink-0'}`}>
              <span className={`size-1.5 shrink-0 rounded-full ${status.dot}`} aria-hidden />
              <span className="truncate">{status.label}</span>
            </span>
            {childKind === 'reviewer' && (
              <span className="shrink-0 rounded-full bg-raised px-2 py-0.5 text-[10.5px] text-muted">{t('Reviewer')}</span>
            )}
          </div>
          {detail && (
            <p className="mt-0.5 truncate text-[11px] text-muted" title={detail}>
              {detail}
            </p>
          )}
        </div>
        <div className="flex shrink-0 items-center gap-1">
          <HeaderActions>{buttons}</HeaderActions>
        </div>
      </header>
    </>
  );
}
