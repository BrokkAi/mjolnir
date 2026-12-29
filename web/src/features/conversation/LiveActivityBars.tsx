import { useEffect, useReducer, useState, type ReactNode } from 'react';
import { Ban, CalendarClock, ChevronRight, ListOrdered, SquareTerminal, X } from 'lucide-react';
import { apiFetch } from '../../api/client';
import type { ViewerSession } from '../../api/types';
import { useServerNow, useSessionStore } from '../../stores/useSessionStore';
import { useUiStore } from '../../stores/useUiStore';
import { describeError, formatDuration, formatSince } from './format';
import { t, tc, tf } from '../../l10n';

/**
 * Non-intrusive strips between the transcript and the composer for work that is
 * already in flight: queued prompts, user shells, background tasks, and the
 * review the daemon is running. Each control acts on its own row and reports
 * its own failure there. Background tasks are the agent's own, often long-lived
 * (dev servers, watchers), so they stay folded to their heading until opened.
 * Scheduled wakes are future events the agent set up, not running work: they
 * are listed apart, read-only, and never count as busy.
 */

export interface LiveActivityBarsProps {
  session: ViewerSession;
}

/** Stands for the verdict text in its translated `label: text`, which is drawn in its own colour. */
const VERDICT_MARK = '\u0000';

/** The fixed words the daemon sends for a reviewer's state and a verdict's kind, as the reader sees them. */
const reviewStateLabels = new Map<string, () => string>([
  ['pending', () => tc('review state', 'pending')],
  ['running', () => tc('review state', 'running')],
  ['done', () => tc('review state', 'done')],
  ['clean', () => tc('review state', 'clean')],
  ['findings', () => tc('review state', 'findings')],
  ['failed', () => tc('review state', 'failed')],
]);

/** A word this viewer does not know is shown as it was sent. */
const reviewStateLabel = (state: string) => reviewStateLabels.get(state)?.() ?? state;

function SectionHeading({ icon, children }: { icon: ReactNode; children: ReactNode }) {
  return (
    <h3 className="flex items-center gap-1.5 text-[10.5px] font-medium uppercase tracking-wide text-muted">
      {icon}
      {children}
    </h3>
  );
}

export function TurnReview({ review, openReviewer }: {
  review: NonNullable<ViewerSession['turn_review']>;
  openReviewer: (id: string) => void;
}) {
  const [beforeVerdict, afterVerdict = ''] = review.verdict
    ? tf('%s: %s', reviewStateLabel(review.verdict.kind) || t('verdict'), VERDICT_MARK).split(VERDICT_MARK)
    : [];

  return (
    <section className="flex flex-wrap items-center gap-x-2 gap-y-1 py-1.5 text-[11.5px]">
      <SectionHeading icon={<ListOrdered className="size-3.5" aria-hidden />}>{tc('turn review', 'Review')}</SectionHeading>
      <span className="rounded-full border border-line bg-raised px-1.5 py-0.5 text-[10.5px] text-fg">
        {review.status}
      </span>
      {review.verdict && (
        <span className={review.verdict.kind === 'failed' ? 'text-danger' : 'text-fg'} title={review.verdict.text}>
          {beforeVerdict}
          <span className="whitespace-pre-wrap break-words text-muted">{review.verdict.text}</span>
          {afterVerdict}
        </span>
      )}
      {review.roles?.map((role, index) => {
        const label = tf('%s: %s', role.label, reviewStateLabel(role.state));
        return role.child_session_id ? (
          <button
            key={`${role.label}:${index}`}
            type="button"
            onClick={() => openReviewer(role.child_session_id as string)}
            className="rounded-full border border-line px-1.5 py-0.5 text-[10.5px] text-accent hover:bg-raised"
          >
            {label}
          </button>
        ) : (
          <span key={`${role.label}:${index}`} className="text-[10.5px] text-muted">
            {label}
          </span>
        );
      })}
      {review.child_session_id && (
        <button
          type="button"
          onClick={() => openReviewer(review.child_session_id as string)}
          className="rounded-full border border-accent/40 bg-accent/10 px-2 py-0.5 text-[10.5px] text-accent hover:bg-accent/20"
        >
          {t('Open review conversation')}
        </button>
      )}
    </section>
  );
}

export function LiveActivityBars({ session }: LiveActivityBarsProps) {
  const [pending, setPending] = useState<Record<string, true>>({});
  const [errors, setErrors] = useState<Record<string, string>>({});
  const [tasksOpen, setTasksOpen] = useState(false);

  const run = async (key: string, work: () => Promise<unknown>) => {
    setPending(current => ({ ...current, [key]: true }));
    setErrors(current => {
      if (!(key in current)) return current;
      const { [key]: _gone, ...rest } = current;
      return rest;
    });
    try {
      await work();
    } catch (error) {
      setErrors(current => ({ ...current, [key]: describeError(error) }));
    } finally {
      setPending(current => {
        const { [key]: _done, ...rest } = current;
        return rest;
      });
    }
  };

  const shells = session.active_user_shells ?? [];
  const tasks = session.background_tasks ?? [];
  const queued = session.queued_prompts ?? [];
  const wakes = session.scheduled_wakes ?? [];
  const review = session.turn_review;
  const now = useServerNow();
  const hasWakes = wakes.length > 0;
  const [, tick] = useReducer(value => value + 1, 0);
  useEffect(() => {
    if (!hasWakes) return;
    const timer = window.setInterval(tick, 1_000);
    return () => window.clearInterval(timer);
  }, [hasWakes]);

  const openReviewer = (childId: string) => {
    useUiStore.getState().navigate({
      name: 'conversation',
      sessionId: childId,
      subagentParentId: session.id,
      childKind: 'reviewer',
    });
  };

  if (shells.length === 0 && tasks.length === 0 && queued.length === 0 && !hasWakes && !review) return null;

  return (
    <div className="max-h-live-activity shrink-0 overflow-y-auto overscroll-contain border-b border-line bg-surface" data-testid="live-activity-bars">
      <div className="mx-auto w-full max-w-3xl divide-y divide-line/60 px-3">
        {review && <TurnReview review={review} openReviewer={openReviewer} />}

        {queued.length > 0 && (
          <section className="py-1.5">
            <SectionHeading icon={<ListOrdered className="size-3.5" aria-hidden />}>
              {tf('Queued prompts (%d)', queued.length)}
            </SectionHeading>
            <ul className="mt-1 space-y-1">
              {queued.map((prompt, index) => {
                const key = `queue:${prompt.id}`;
                return (
                  <li key={prompt.id} className="rounded-md border border-line bg-bg/50 px-2 py-1">
                    <div className="flex items-start gap-2">
                      <span className="min-w-0 flex-1 whitespace-pre-wrap break-words text-[12px] leading-snug text-fg">
                        <span className="mr-1 text-muted">{index + 1}.</span>
                        {prompt.text}
                      </span>
                      <button
                        type="button"
                        aria-label={tf('Remove queued prompt %d', index + 1)}
                        disabled={Boolean(pending[key])}
                        onClick={() =>
                          void run(key, () =>
                            useSessionStore.getState().dispatchAction({
                              action: 'remove-queued-prompt',
                              session_id: session.id,
                              queue_id: prompt.id,
                            }),
                          )
                        }
                        className="grid size-7 shrink-0 place-items-center rounded border border-line text-muted hover:text-danger disabled:opacity-50"
                      >
                        <X className="size-3.5" aria-hidden />
                      </button>
                    </div>
                    {errors[key] && (
                      <p role="alert" className="mt-1 text-[11px] text-danger">
                        {errors[key]}
                      </p>
                    )}
                  </li>
                );
              })}
            </ul>
          </section>
        )}

        {shells.length > 0 && (
          <section className="py-1.5">
            <SectionHeading icon={<SquareTerminal className="size-3.5" aria-hidden />}>
              {tf('Shells (%d)', shells.length)}
            </SectionHeading>
            <ul className="mt-1 space-y-1">
              {shells.map(shell => {
                const key = `shell:${shell.id}`;
                const elapsed = formatSince(shell.started_at_ms, now);
                return (
                  <li key={shell.id} className="rounded-md border border-line bg-bg/50 px-2 py-1">
                    <div className="flex items-center gap-2">
                      <span className="min-w-0 flex-1 truncate font-mono text-[12px] text-fg">
                        <span className="mr-1 text-muted">$</span>
                        {shell.command}
                      </span>
                      {elapsed && <span className="shrink-0 text-[10.5px] tabular-nums text-muted">{elapsed}</span>}
                      <button
                        type="button"
                        aria-label={tf('Cancel shell: %s', shell.command)}
                        disabled={Boolean(pending[key])}
                        onClick={() =>
                          void run(key, () =>
                            useSessionStore.getState().dispatchAction({
                              action: 'cancel-shell',
                              session_id: session.id,
                              shell_command_id: shell.id,
                            }),
                          )
                        }
                        className="shrink-0 rounded border border-line px-2 py-0.5 text-[11px] text-danger hover:bg-raised disabled:opacity-50"
                      >
                        {t('Cancel')}
                      </button>
                    </div>
                    {errors[key] && (
                      <p role="alert" className="mt-1 text-[11px] text-danger">
                        {errors[key]}
                      </p>
                    )}
                  </li>
                );
              })}
            </ul>
          </section>
        )}

        {tasks.length > 0 && (
          <section className="py-1.5">
            <button
              type="button"
              aria-expanded={tasksOpen}
              onClick={() => setTasksOpen(open => !open)}
              className="flex w-full items-center gap-1.5 text-left text-[10.5px] font-medium uppercase tracking-wide text-muted hover:text-fg"
            >
              <ChevronRight
                aria-hidden
                className={`size-3.5 shrink-0 transition-transform ${tasksOpen ? 'rotate-90' : ''}`}
              />
              <Ban className="size-3.5" aria-hidden />
              {tf('Background tasks (%d)', tasks.length)}
            </button>
            {tasksOpen && (
              <ul className="mt-1 space-y-1">
                {tasks.map(task => {
                  const key = `task:${task.id}`;
                  const elapsed = formatSince(task.started_at_ms, now);
                  return (
                    <li key={task.id} className="rounded-md border border-line bg-bg/50 px-2 py-1">
                      <div className="flex items-center gap-2">
                        <span className="min-w-0 flex-1 truncate font-mono text-[12px] text-fg">
                          <span className="mr-1 text-muted">$</span>
                          {task.command}
                        </span>
                        {elapsed && <span className="shrink-0 text-[10.5px] tabular-nums text-muted">{elapsed}</span>}
                        {task.can_stop ? (
                          <button
                            type="button"
                            aria-label={tf('Stop background task: %s', task.command)}
                            disabled={Boolean(pending[key])}
                            onClick={() =>
                              void run(key, () =>
                                apiFetch(
                                  `/api/v1/sessions/${encodeURIComponent(session.id)}/background-tasks/stop`,
                                  { method: 'POST', json: { background_task_id: task.id } },
                                ),
                              )
                            }
                            className="shrink-0 rounded border border-line px-2 py-0.5 text-[11px] text-danger hover:bg-raised disabled:opacity-50"
                          >
                            {pending[key] ? t('Stopping…') : t('Stop')}
                          </button>
                        ) : (
                          <span className="shrink-0 text-[10.5px] text-muted">{t('Stop unavailable')}</span>
                        )}
                      </div>
                      {errors[key] && (
                        <p role="alert" className="mt-1 text-[11px] text-danger">
                          {errors[key]}
                        </p>
                      )}
                    </li>
                  );
                })}
              </ul>
            )}
          </section>
        )}

        {hasWakes && (
          <section className="py-1.5">
            <SectionHeading icon={<CalendarClock className="size-3.5" aria-hidden />}>
              {tf('Scheduled wakes (%d)', wakes.length)}
            </SectionHeading>
            <ul className="mt-1 space-y-1">
              {wakes.map(wake => {
                const remaining = wake.next_fire_at_ms - now;
                return (
                  <li key={wake.id} className="flex items-center gap-2 rounded-md border border-line bg-bg/50 px-2 py-1">
                    <span className="min-w-0 flex-1 whitespace-pre-wrap break-words text-[12px] leading-snug text-fg">
                      {wake.description}
                    </span>
                    <span className="shrink-0 text-[10.5px] tabular-nums text-muted">
                      {remaining > 0 ? tf('Next in %s', formatDuration(remaining)) : t('Due now')}
                    </span>
                  </li>
                );
              })}
            </ul>
          </section>
        )}
      </div>
    </div>
  );
}
