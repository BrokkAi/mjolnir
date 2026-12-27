// One session card on the Workspaces dashboard. Every mutating control here
// appears because a capability the daemon published says it may; nothing is
// inferred from a status string.

import {
  BellOff,
  Bot,
  ChevronRight,
  Ellipsis,
  MessageSquare,
  Users,
} from 'lucide-react';
import { memo, useEffect, useMemo, useRef, useState } from 'react';
import { isParkedRoot, type SessionRow } from '../../api/types';
import { copySessionId } from '../../components/copySessionId';
import { ContainerUpgradeHoldNotice } from '../lifecycle/ContainerUpgradeHold';
import { useLifecycleModal } from '../lifecycle/useLifecycleModal';
import { serverNow, useSessionStore } from '../../stores/useSessionStore';
import { useUiStore } from '../../stores/useUiStore';
import { failureDismissalTarget, notificationsIgnored, openRouteFor } from '../notifications/notificationsLogic';
import { activeLocale, t, tc, tf, tn } from '../../l10n';
import { visiblePath } from '../../visibleText';

const OPERATION_LABELS: Record<string, () => string> = {
  create: () => t('Starting'),
  resume: () => t('Resuming'),
  move: () => t('Moving'),
  suspend: () => t('Suspending'),
  destroy: () => t('Destroying'),
  stop: () => t('Stopping'),
  cleanup: () => t('Cleaning up'),
  checkpoint: () => t('Checkpointing'),
};

const TRANSITION_LABELS: Record<string, () => string> = {
  starting: () => t('Starting'),
  resuming: () => t('Resuming'),
  moving: () => t('Moving'),
  suspending: () => t('Suspending'),
  destroying: () => t('Destroying'),
  stopping: () => t('Stopping'),
};

export function transitionLabel(transition: string): string {
  return TRANSITION_LABELS[transition]?.() ?? transition;
}

export function formatElapsed(milliseconds: number): string {
  const seconds = Math.max(0, Math.floor(milliseconds / 1000));
  if (seconds < 60) return tf('%ds', seconds);
  const minutes = Math.floor(seconds / 60);
  if (minutes < 60) return tf('%dm%ss', minutes, String(seconds % 60).padStart(2, '0'));
  const hours = Math.floor(minutes / 60);
  if (hours < 24) return tf('%dh%sm', hours, String(minutes % 60).padStart(2, '0'));
  const days = Math.floor(hours / 24);
  return tf('%dd%sh', days, String(hours % 24).padStart(2, '0'));
}

/** The one activity line: lifecycle progress, recovery states, then chat phase. `now` is on the daemon's clock. */
export function sessionActivityLabel(row: SessionRow, now: number): string {
  if (row.waking) return t('Waking…');
  const operation = row.operation;
  if (operation) {
    const stages = [...(operation.stages ?? [])]
      .filter(stage => stage.label)
      .sort(
        (left, right) =>
          (left.started_at_epoch_seconds ?? 0) - (right.started_at_epoch_seconds ?? 0),
      );
    const started =
      stages[0]?.started_at_epoch_seconds ?? operation.started_at_epoch_seconds;
    const label =
      stages.map(stage => stage.label).join(' · ') ||
      OPERATION_LABELS[operation.kind]?.() ||
      operation.kind;
    const elapsed =
      started == null ? '' : ` ${formatElapsed(now - started * 1000)}`;
    return `${label}${elapsed}`;
  }
  if (row.launch_error) return row.launch_error;
  if (row.configuration_issue) return t('Needs configuration repair');
  if (row.storage_problem) return row.storage_problem;
  if (row.move_recovery?.failure_notice) return row.move_recovery.failure_notice;
  if (row.has_error && row.lifecycle === 'failed') return t('Launch failed');
  const transition = row.verdict?.transition;
  if (transition) return transitionLabel(transition);
  if (row.lifecycle === 'starting') return t('Starting');
  if (row.lifecycle === 'suspending') return t('Suspending');
  if (row.lifecycle === 'failed') return tc('session state', 'Failed');
  if (row.quota_recovery) {
    return row.quota_recovery.retry_at_ms == null
      ? t('Quota limit · reset time unknown')
      : tf('Quota limit · resumes %s', new Date(row.quota_recovery.retry_at_ms).toLocaleString(activeLocale()));
  }
  if (row.capacity_retry) {
    const seconds = Math.max(0, Math.ceil((row.capacity_retry.retry_at_ms - now) / 1000));
    return tf('Provider unavailable · retrying in %s', formatElapsed(seconds * 1000));
  }
  if (row.retry_assessment_pending) return t('Checking response');
  if (row.chat_phase === 'running') return t('Working');
  if (row.chat_phase === 'closing') return t('Closing');
  if (row.chat_phase === 'closed') return tc('session state', 'Closed');
  if (isParkedRoot(row)) return t('Parked');
  if (row.verdict?.waiting_for) return tf('Waiting for: %s', row.verdict.waiting_for);
  const rawIdle = row.activity_details?.kind === 'idle' ||
    (row.activity_details && 'state' in row.activity_details && row.activity_details.state === 'idle') ||
    row.activity === 'Idle' || row.activity === t('Idle');
  // Nothing is running, but a sub-agent under this session is disconnected:
  // say so in place of Idle. Anything that needs a person keeps its own label.
  if (
    rawIdle && row.verdict?.idle && !row.verdict.working && row.verdict.descendants_disconnected &&
    (row.attention === 'idle' || row.attention === 'unread')
  ) {
    return t('Sub-agent disconnected');
  }
  if (row.activity && !(rawIdle && (row.verdict?.working || row.is_idle === false))) return row.activity;
  if (row.verdict?.working) return t('Working');
  if (row.lifecycle === 'suspended') return t('Suspended');
  if (row.attention === 'needs_input') return t('Waiting for your input');
  if (row.attention === 'important') return t('Important update');
  if (row.attention === 'failed' || row.attention === 'unreachable') return t('Needs recovery');
  if (row.state === 'parked') return t('Parked');
  if (row.is_idle) return t('Idle');
  return row.lifecycle === 'live' ? tc('session state', 'Live') : row.lifecycle;
}

export function statusTone(row: SessionRow): 'working' | 'waiting' | 'important' | 'failed' | 'unread' | 'idle' {
  if (row.lifecycle === 'failed' || row.has_error || row.launch_error || row.attention === 'failed' || row.attention === 'unreachable') {
    return 'failed';
  }
  if (row.attention === 'needs_input' || pendingCount(row) > 0) {
    return 'waiting';
  }
  if (row.attention === 'important') return 'important';
  if (row.verdict?.working || row.verdict?.transition || row.chat_phase === 'running' || row.lifecycle === 'starting') {
    return 'working';
  }
  if (row.attention === 'unread') return 'unread';
  return 'idle';
}

const DOT_TONE: Record<ReturnType<typeof statusTone>, string> = {
  working: 'bg-ok',
  waiting: 'bg-warn',
  important: 'bg-accent',
  failed: 'bg-danger',
  unread: 'bg-accent',
  idle: 'bg-muted',
};

function attentionBadge(row: SessionRow): { label: string; className: string } | null {
  if (notificationsIgnored(row)) return null;
  if (row.attention === 'needs_input' || row.notification_card?.badge === 'needs_input') {
    return { label: t('Needs input'), className: 'border-warn/50 bg-warn/10 text-warn' };
  }
  if (row.attention === 'important' || row.notification_card?.badge === 'important') {
    return { label: t('Important'), className: 'border-accent/50 bg-accent/10 text-accent' };
  }
  if (row.attention === 'failed' || row.attention === 'unreachable') {
    return { label: tc('session state', 'Failed'), className: 'border-danger/50 bg-danger/10 text-danger' };
  }
  return null;
}

function pendingCount(row: SessionRow): number {
  return row.detail === false
    ? row.pending_elicitation_count
    : (row.pending_elicitations ?? []).length;
}

function queuedCount(row: SessionRow): number {
  return row.detail === false ? row.queued_prompt_count : (row.queued_prompts ?? []).length;
}

export interface SessionCardProps {
  session: SessionRow;
  workspaceName?: string;
}

export const SessionCard = memo(function SessionCard({ session, workspaceName }: SessionCardProps) {
  const navigate = useUiStore(state => state.navigate);
  const dispatchAction = useSessionStore(state => state.dispatchAction);
  const dismissNotification = useSessionStore(state => state.dismissNotification);
  const [menuOpen, setMenuOpen] = useState(false);
  const [pending, setPending] = useState<string | null>(null);
  const wrapper = useRef<HTMLDivElement>(null);

  useEffect(() => {
    if (!menuOpen) return;
    const onPointerDown = (event: PointerEvent) => {
      if (!wrapper.current?.contains(event.target as Node)) setMenuOpen(false);
    };
    const onKeyDown = (event: KeyboardEvent) => {
      if (event.key === 'Escape') setMenuOpen(false);
    };
    document.addEventListener('pointerdown', onPointerDown, true);
    document.addEventListener('keydown', onKeyDown);
    return () => {
      document.removeEventListener('pointerdown', onPointerDown, true);
      document.removeEventListener('keydown', onKeyDown);
    };
  }, [menuOpen]);

  const tone = statusTone(session);
  const badge = attentionBadge(session);
  const reviewerIds = session.reviewer_session_ids ?? [];
  const reviewerSet = new Set(reviewerIds);
  const hasWorkers = (session.subagent_session_ids ?? []).some(id => !reviewerSet.has(id));
  const workers = session.verdict?.working_children ?? 0;
  const activeReviewers = useSessionStore(state => {
    let count = 0;
    for (const id of reviewerIds) {
      if (state.sessionsById[id]?.verdict?.working === true) count += 1;
    }
    return count;
  });
  const reviewWorking = session.verdict?.review_working === true;
  const questions = pendingCount(session);
  const queued = queuedCount(session);
  const activity = sessionActivityLabel(session, serverNow());

  const can = session.capabilities ?? {};
  const openDestination = openRouteFor(session);
  const canOpen =
    can.open === true ||
    can.read_history === true ||
    (openDestination === 'resume' && can.resume === true);
  const actions = useMemo(() => {
    const list: { id: string; label: string; danger?: boolean; run: () => Promise<void> | void }[] = [];
    if (canOpen) {
      list.push({
        id: 'open',
        label: openDestination === 'resume' ? t('Resume session') : t('Open conversation'),
        run: () => navigateSession(),
      });
    }
    if (hasWorkers && workers === 0) {
      list.push({ id: 'subagents', label: t('Sub-agents'), run: () => navigate({ name: 'workspace', subagentParentId: session.id }) });
    }
    if (reviewerIds.length > 0 && activeReviewers === 0 && !reviewWorking) {
      list.push({ id: 'reviewers', label: t('Reviewers'), run: () => navigate({ name: 'workspace', subagentParentId: session.id, childKind: 'reviewer' }) });
    }
    if (can.move_session === true) {
      list.push({
        id: 'move',
        label: session.verdict.move_retry ? t('Retry move') : t('Move…'),
        run: () =>
          navigate({
            name: 'move',
            workspaceId: session.workspace_id ?? '',
            sessionId: session.id,
          }),
      });
    }
    if (session.state !== 'launching') {
      const ignored = notificationsIgnored(session);
      const setIgnored = async (workCompleteOnly: boolean) => {
        setPending('notifications_ignored');
        try {
          await dispatchAction({
            action: 'set-session-notifications-ignored',
            session_id: session.id,
            ...(workCompleteOnly ? { work_complete_only: true, ignored: false } : { ignored: !ignored }),
          });
        } catch (error) {
          useUiStore
            .getState()
            .pushToast('error', tf('Could not update notifications: %s', error instanceof Error ? error.message : String(error)));
        } finally {
          setPending(null);
        }
      };
      list.push({
        id: 'notifications_ignored',
        label: ignored ? t('Unmute') : t('Mute'),
        run: () => setIgnored(false),
      });
      if (session.work_complete_ignored) list.push({
        id: 'show-work-complete',
        label: t('Show answers and work completions in Notifications'),
        run: () => setIgnored(true),
      });
    }
    if (failureDismissalTarget(session)) {
      list.push({
        id: 'dismiss-failure',
        label: t('Dismiss failure'),
        run: async () => {
          setPending('dismiss-failure');
          try {
            await dismissNotification(session);
          } catch (error) {
            useUiStore.getState().pushToast('error', tf('Could not update notifications: %s', error instanceof Error ? error.message : String(error)));
          } finally {
            setPending(null);
          }
        },
      });
    }
    if (can.rename === true) {
      list.push({
        id: 'rename',
        label: t('Rename…'),
        run: () => useLifecycleModal.getState().openModal({ kind: 'rename', sessionId: session.id }),
      });
    }
    if (can.change_workspace === true) {
      list.push({
        id: 'change_workspace',
        label: t('Change workspace…'),
        run: () =>
          useLifecycleModal.getState().openModal({
            kind: 'change-workspace',
            sessionId: session.id,
          }),
      });
    }
    if (can.container_settings === true) {
      list.push({
        id: 'container_settings',
        label: t('Container settings…'),
        run: () =>
          useLifecycleModal.getState().openModal({
            kind: 'container-settings',
            sessionId: session.id,
          }),
      });
    }
    if (can.retry_container_upgrade === true) {
      list.push({
        id: 'retry_container_upgrade',
        label: t('Retry container upgrade…'),
        run: () =>
          useLifecycleModal.getState().openModal({
            kind: 'retry-container-upgrade',
            sessionId: session.id,
          }),
      });
    }
    if (can.suspend === true) {
      list.push({
        id: 'suspend',
        label: t('Suspend…'),
        run: () => useLifecycleModal.getState().openModal({ kind: 'suspend', sessionId: session.id }),
      });
    }
    if (can.restart === true) {
      list.push({
        id: 'restart',
        label: t('Restart agent'),
        run: async () => {
          setPending('restart');
          try {
            await dispatchAction({ action: 'restart', session_id: session.id });
          } catch (error) {
            useUiStore
              .getState()
              .pushToast('error', tf('Could not restart %s: %s', session.title || session.id, error instanceof Error ? error.message : String(error)));
          } finally {
            setPending(null);
          }
        },
      });
    }
    if (can.destroy === true) {
      list.push({
        id: 'destroy',
        label: t('Destroy…'),
        danger: true,
        run: () => useLifecycleModal.getState().openModal({ kind: 'destroy', sessionId: session.id }),
      });
    }
    list.push({ id: 'copy_session_id', label: t('Copy session ID'), run: () => copySessionId(session.id) });
    return list;

    function navigateSession() {
      if (openDestination === 'resume') {
        navigate({
          name: 'resume',
          workspaceId: session.workspace_id ?? '',
          sessionId: session.id,
        });
      } else {
        navigate({ name: 'conversation', sessionId: session.id });
      }
    }
  }, [can.change_workspace, can.container_settings, can.retry_container_upgrade, can.destroy, can.move_session, can.rename, can.restart, can.suspend, canOpen, dismissNotification, dispatchAction, hasWorkers, navigate, openDestination, reviewerIds.length, activeReviewers, reviewWorking, session.id, session.notification_dismissal, session.notifications_ignored, session.work_complete_ignored, session.state, session.title, session.verdict.move_retry, session.workspace_id, workers]);

  const open = () => {
    if (openDestination === 'resume') {
      navigate({ name: 'resume', workspaceId: session.workspace_id ?? '', sessionId: session.id });
    } else {
      navigate({ name: 'conversation', sessionId: session.id });
    }
  };

  const runAction = (run: () => Promise<void> | void) => {
    setMenuOpen(false);
    void run();
  };

  return (
    <article
      data-testid={`session-card-${session.id}`}
      className="relative flex min-w-0 flex-col gap-2 rounded-xl border border-line bg-surface p-3 shadow-sm sm:p-4"
    >
      <div className="flex min-w-0 items-start gap-1">
        <button
          type="button"
          onClick={open}
          disabled={!canOpen}
          className="min-h-11 min-w-0 flex-1 rounded text-left disabled:cursor-default"
        >
          <h3 className="break-words text-[15px] font-semibold leading-snug text-fg">
            {session.title || session.id}
          </h3>
        </button>
        {actions.length > 0 && (
          <div ref={wrapper} className="relative shrink-0">
            <button
              type="button"
              aria-label={tf('Actions for %s', session.title || session.id)}
              aria-haspopup="menu"
              aria-expanded={menuOpen}
              onClick={() => setMenuOpen(value => !value)}
              className="inline-flex size-11 items-center justify-center rounded-lg text-muted hover:bg-raised hover:text-fg"
            >
              <Ellipsis className="size-5" aria-hidden />
            </button>
            {menuOpen && (
              <div
                role="menu"
                className="absolute right-0 top-full z-30 mt-1 w-60 max-w-[80vw] rounded-xl border border-line bg-surface p-1 shadow-xl"
              >
                {actions.map(action => (
                  <button
                    key={action.id}
                    type="button"
                    role="menuitem"
                    onClick={() => runAction(action.run)}
                    disabled={pending !== null}
                    className={`flex min-h-11 w-full items-center rounded-lg px-3 text-left text-sm font-medium hover:bg-raised disabled:opacity-50 ${
                      action.danger ? 'text-danger' : 'text-fg'
                    }`}
                  >
                    {action.label}
                  </button>
                ))}
              </div>
            )}
          </div>
        )}
      </div>

      <div className="flex min-w-0 flex-wrap items-center gap-2">
        <span
          aria-label={tf('Status: %s', activity)}
          className={`size-2.5 shrink-0 rounded-full ${DOT_TONE[tone]} ${tone === 'working' ? 'animate-pulse' : ''}`}
        />
        <span className={`min-w-0 flex-1 basis-[12rem] text-[13px] text-fg ${session.verdict.waiting_for ? 'truncate' : 'break-words'}`}>
          {activity}
        </span>
        {badge && (
          <span
            className={`shrink-0 rounded-full border px-2 py-0.5 text-[11px] font-semibold uppercase tracking-wide ${badge.className}`}
          >
            {badge.label}
          </span>
        )}
      </div>

      <ContainerUpgradeHoldNotice session={session} />

      {(questions > 0 || queued > 0 || workers > 0 || activeReviewers > 0 || reviewWorking || notificationsIgnored(session)) && (
        <div className="flex min-w-0 flex-wrap items-center gap-1.5">
          {notificationsIgnored(session) && (
            <span className="inline-flex min-h-8 items-center gap-1 rounded-full border border-line bg-raised px-2 text-[12px] font-medium text-muted">
              <BellOff className="size-3.5" aria-hidden />
              {t('Muted')}
            </span>
          )}
          {questions > 0 && (
            <span
              data-testid="elicitation-pill"
              className="inline-flex min-h-8 items-center gap-1 rounded-full border border-warn/50 bg-warn/10 px-2 text-[12px] font-semibold text-warn"
            >
              <MessageSquare className="size-3.5" aria-hidden />
              {t('Question waiting')}
            </span>
          )}
          {queued > 0 && (
            <span className="rounded-full border border-line bg-raised px-2 py-1 text-[12px] font-medium text-fg">
              {tn(queued, '%d queued', '%d queued', queued)}
            </span>
          )}
          {workers > 0 && (
            <button
              type="button"
              onClick={() => hasWorkers ? navigate({ name: 'workspace', subagentParentId: session.id }) : open()}
              className="inline-flex min-h-11 items-center gap-1 rounded-full border border-line bg-raised px-2.5 text-[12px] font-medium text-fg hover:border-accent"
            >
              <Bot className="size-3.5" aria-hidden />
              {tn(workers, '%d sub-agent', '%d sub-agents', workers)}
              <ChevronRight className="size-3" aria-hidden />
            </button>
          )}
          {(activeReviewers > 0 || reviewWorking) && (
            <button
              type="button"
              onClick={() =>
                navigate({ name: 'workspace', subagentParentId: session.id, childKind: 'reviewer' })
              }
              className="inline-flex min-h-11 items-center gap-1 rounded-full border border-line bg-raised px-2.5 text-[12px] font-medium text-fg hover:border-accent"
            >
              <Users className="size-3.5" aria-hidden />
              {activeReviewers > 0 ? tn(activeReviewers, '%d reviewer', '%d reviewers', activeReviewers) : t('Reviewing')}
              <ChevronRight className="size-3" aria-hidden />
            </button>
          )}
        </div>
      )}

      <div className="flex min-w-0 flex-wrap items-center gap-x-2 gap-y-1 text-[12px] text-muted">
        {workspaceName && (
          <span className="min-w-0 break-words rounded border border-line bg-raised px-1.5 py-0.5">
            {workspaceName}
          </span>
        )}
        {session.project_label && (
          <span className="min-w-0 break-words rounded border border-line bg-raised px-1.5 py-0.5">
            {session.project_label}
          </span>
        )}
        {session.target_id && (
          <span className="min-w-0 break-words rounded border border-line bg-raised px-1.5 py-0.5">
            {session.target_id}
          </span>
        )}
        {session.profile_id && (
          <span className="min-w-0 break-words rounded border border-line bg-raised px-1.5 py-0.5">
            {session.profile_id}
          </span>
        )}
        {session.display_location && (
          <span className="min-w-0 whitespace-pre-wrap break-words">{visiblePath(session.display_location)}</span>
        )}
      </div>
    </article>
  );
});
