// Priority: Decision Cards and every session that needs the person in one
// newest-first feed, with AFK and this device's push controls in the header.

import { CheckCircle2 } from 'lucide-react';
import { useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState, type RefObject } from 'react';
import type { SessionRow } from '../../api/types';
import { PushBanner } from '../push/PushBanner';
import { useSessionStore } from '../../stores/useSessionStore';
import { useUiStore, type PriorityAnchor, type PriorityFilter } from '../../stores/useUiStore';
import { DecisionCardItem } from './DecisionCardItem';
import { NotificationItem } from './NotificationItem';
import {
  dismissalTarget,
  inboxItems,
  notificationsIgnored,
  priorityEntries,
  publishedDismissal,
  visibleDecisionCards,
  type AcceptedDismissal,
} from './notificationsLogic';

/** Props the shell passes. Keep this shape when replacing the placeholder. */
export type NotificationsViewProps = Record<string, never>;

function messageOf(error: unknown): string {
  return error instanceof Error ? error.message : String(error);
}

/** Report trusted presence, throttled, only while auto-AFK is active. */
function useOperatorActivity(enabled: boolean): void {
  useEffect(() => {
    if (!enabled) return;
    let lastSent = 0;
    let inFlight = false;
    let dirty = false;
    let failed = false;
    let timer: number | undefined;

    function schedule() {
      if (!dirty || inFlight || failed || timer !== undefined) return;
      const wait = Math.max(0, 1000 - (Date.now() - lastSent));
      timer = window.setTimeout(() => {
        timer = undefined;
        send();
      }, wait);
    }

    function send() {
      if (!dirty || inFlight || failed) return;
      if (navigator.onLine === false) return;
      dirty = false;
      inFlight = true;
      lastSent = Date.now();
      useSessionStore
        .getState()
        .dispatchAction({ action: 'record-operator-activity' })
        .catch(() => {
          // A failed background signal must not surface once per keystroke.
          failed = true;
        })
        .finally(() => {
          inFlight = false;
          schedule();
        });
    }

    const observe = (event: Event) => {
      if (!event.isTrusted || failed) return;
      dirty = true;
      schedule();
    };

    const types = ['pointerdown', 'keydown', 'paste', 'input'] as const;
    for (const type of types) {
      document.addEventListener(type, observe, { capture: true, passive: true });
    }
    return () => {
      for (const type of types) {
        document.removeEventListener(type, observe, { capture: true });
      }
      if (timer !== undefined) window.clearTimeout(timer);
    };
  }, [enabled]);
}

const ENTRY = '[data-priority-entry]';
/** The least of a restored entry that must stay inside the scrollport. */
const VISIBLE_SLIVER_PX = 64;

/** Where `entry` sits below the top of `main`'s visible area. */
function offsetIn(entry: Element, main: Element): number {
  return entry.getBoundingClientRect().top - main.getBoundingClientRect().top;
}

function anchorOf(entry: Element, main: Element): PriorityAnchor | null {
  const key = entry.getAttribute('data-priority-entry');
  return key ? { key, offset: offsetIn(entry, main) } : null;
}

/**
 * Keep the person's place across leaving Priority and coming Back. The view
 * owns this, not the route, so it covers `#priority`, the `#notifications`
 * alias and the implicit default route alike. The place is the entry they last
 * touched (or else the topmost one in view) and its offset, not a pixel count:
 * entries that arrived or resolved meanwhile would otherwise move it away.
 * Listeners go on unmount, before the next screen resets the scrollport.
 */
function useRememberedScroll(ref: RefObject<HTMLElement | null>): void {
  useLayoutEffect(() => {
    const main = ref.current?.closest('main');
    if (!main) return;
    const ui = useUiStore.getState();
    main.scrollTop = ui.priorityScrollTop;
    const target = ui.priorityAnchor;
    const entry = target
      ? Array.from(main.querySelectorAll(ENTRY)).find(el => el.getAttribute('data-priority-entry') === target.key)
      : undefined;
    if (target && entry) {
      // The entry may be shorter than when it was left (a message or Q&A was
      // expanded), so a saved offset can point past it. Keep a sliver in view,
      // and when only its tail would show, land on its top instead.
      const height = entry.getBoundingClientRect().height;
      const sliver = Math.min(height, VISIBLE_SLIVER_PX);
      const offset = target.offset < sliver - height
        ? 0
        : Math.min(target.offset, main.getBoundingClientRect().height - sliver);
      main.scrollTop = Math.max(0, main.scrollTop + offsetIn(entry, main) - offset);
    }

    const onScroll = () => {
      const state = useUiStore.getState();
      state.setPriorityScrollTop(main.scrollTop);
      const mainTop = main.getBoundingClientRect().top;
      const top = Array.from(main.querySelectorAll(ENTRY)).find(el => el.getBoundingClientRect().bottom > mainTop);
      state.setPriorityAnchor(top ? anchorOf(top, main) : null);
    };
    const onClick = (event: Event) => {
      const touched = (event.target as Element | null)?.closest(ENTRY);
      if (touched) useUiStore.getState().setPriorityAnchor(anchorOf(touched, main));
    };
    main.addEventListener('scroll', onScroll, { passive: true });
    main.addEventListener('click', onClick, true);
    return () => {
      main.removeEventListener('scroll', onScroll);
      main.removeEventListener('click', onClick, true);
    };
  }, [ref]);
}

export default function NotificationsView(_props: NotificationsViewProps) {
  const meta = useSessionStore(state => state.meta);
  const sessionsById = useSessionStore(state => state.sessionsById);
  const decisionCards = useSessionStore(state => state.decisionCards);
  const dispatchAction = useSessionStore(state => state.dispatchAction);
  const navigate = useUiStore(state => state.navigate);
  const filter = useUiStore(state => state.priorityFilter);
  const setFilter = useUiStore(state => state.setPriorityFilter);

  const [accepted, setAccepted] = useState<Record<string, AcceptedDismissal>>({});
  const [muted, setMuted] = useState<Record<string, boolean>>({});
  const [afkPending, setAfkPending] = useState<boolean | null>(null);
  const [afkError, setAfkError] = useState<string | null>(null);
  const mounted = useRef(true);
  const rootRef = useRef<HTMLDivElement>(null);
  useRememberedScroll(rootRef);

  useEffect(() => {
    mounted.current = true;
    return () => {
      mounted.current = false;
    };
  }, []);

  useOperatorActivity(
    Boolean(meta && meta.auto_afk_minutes > 0 && meta.operator_away !== true),
  );

  const rows = useMemo<SessionRow[]>(
    () =>
      Object.values(sessionsById).map(row => {
        const override = muted[row.id];
        if (override === undefined || notificationsIgnored(row) === override) return row;
        return { ...row, notifications_ignored: override } as SessionRow;
      }),
    [muted, sessionsById],
  );

  const items = useMemo(() => inboxItems(rows, accepted), [accepted, rows]);
  const rowMap = useMemo(() => new Map(rows.map(row => [row.id, row])), [rows]);
  const entries = useMemo(
    () => priorityEntries(items, visibleDecisionCards(decisionCards, rowMap)),
    [decisionCards, items, rowMap],
  );
  const decisionCount = entries.filter(entry => entry.kind === 'decision').length;
  const shownEntries = filter === 'decisions' ? entries.filter(entry => entry.kind === 'decision') : entries;
  const now = meta?.server_time_ms ?? Date.now();
  const workspaceNames = useMemo(() => {
    const names: Record<string, string> = {};
    for (const workspace of meta?.workspaces ?? []) names[workspace.id] = workspace.name;
    return names;
  }, [meta?.workspaces]);

  const away = afkPending ?? meta?.operator_away === true;

  const toggleAway = async () => {
    if (afkPending !== null) return;
    const next = !away;
    setAfkPending(next);
    setAfkError(null);
    try {
      await dispatchAction({ action: 'set-operator-away', away: next });
    } catch (error) {
      if (mounted.current) setAfkError(messageOf(error));
    } finally {
      if (mounted.current) setAfkPending(null);
    }
  };

  const onDismiss = useCallback(
    async (row: SessionRow) => {
      const target = dismissalTarget(row);
      if (!target) throw new Error('This notification cannot be dismissed.');
      await dispatchAction({
        action: 'dismiss-notification',
        session_id: row.id,
        target,
      });
      setAccepted(current => ({
        ...current,
        [row.id]: {
          target: JSON.stringify(publishedDismissal(row)),
          card: Boolean(row.notification_card),
        },
      }));
    },
    [dispatchAction],
  );

  const onMute = useCallback(
    async (row: SessionRow) => {
      const ignored = !notificationsIgnored(row);
      await dispatchAction({
        action: 'set-session-notifications-ignored',
        session_id: row.id,
        ignored,
      });
      setMuted(current => ({ ...current, [row.id]: ignored }));
    },
    [dispatchAction],
  );

  return (
    <div ref={rootRef} className="mx-auto flex w-full max-w-3xl min-w-0 flex-col gap-4 p-4 pb-8">
      <header className="flex min-w-0 flex-col gap-3">
        <div className="flex min-w-0 flex-wrap items-start justify-between gap-2">
          <div className="min-w-0">
            <h1 className="text-xl font-semibold text-fg">Priority</h1>
            <p className="mt-0.5 text-sm text-muted">
              {entries.length === 0
                ? 'Nothing needs you right now.'
                : `${entries.length} awaiting you`}
            </p>
          </div>
          <button
            type="button"
            onClick={() => void toggleAway()}
            disabled={afkPending !== null}
            aria-pressed={away}
            className={`min-h-11 rounded-lg border px-4 text-sm font-semibold disabled:opacity-60 ${
              away
                ? 'border-warn/60 bg-warn/15 text-warn'
                : 'border-line bg-raised text-fg'
            }`}
          >
            {afkPending === true
              ? 'Going AFK…'
              : afkPending === false
                ? 'Ending AFK…'
                : away
                  ? 'End AFK'
                  : 'Go AFK'}
          </button>
        </div>
        {away && (
          <p role="status" className="rounded-lg border border-warn/40 bg-warn/10 px-3 py-2 text-[13px] text-fg">
            Operator away is on. New questions are skipped once so the agent can keep moving; they
            still wait here for you.
          </p>
        )}
        {afkError && (
          <p role="alert" className="rounded-lg border border-danger/40 bg-danger/10 px-3 py-2 text-[13px] text-danger">
            {afkError}
          </p>
        )}
        <PushBanner />
        <div role="group" aria-label="Priority filter" className="flex flex-wrap gap-2">
          {(
            [
              ['all', `All (${entries.length})`],
              ['decisions', `Decisions only (${decisionCount})`],
            ] as [PriorityFilter, string][]
          ).map(([value, label]) => (
            <button
              key={value}
              type="button"
              aria-pressed={filter === value}
              onClick={() => setFilter(value)}
              className={`min-h-10 rounded-full border px-4 text-sm font-medium ${
                filter === value ? 'border-accent bg-accent/15 text-accent' : 'border-line bg-raised text-fg'
              }`}
            >
              {label}
            </button>
          ))}
        </div>
      </header>

      {entries.length === 0 ? (
        <section className="flex flex-col items-center gap-3 rounded-2xl border border-line bg-surface px-6 py-10 text-center">
          <CheckCircle2 className="size-9 text-ok" aria-hidden />
          <h2 className="text-lg font-semibold text-fg">All caught up</h2>
          <p className="max-w-sm text-sm text-muted">
            Nothing is waiting for you. Start a new session or check on a workspace.
          </p>
          <button
            type="button"
            onClick={() => navigate({ name: 'workspace' })}
            className="min-h-11 rounded-lg bg-accent px-5 text-sm font-semibold text-accent-fg"
          >
            Open Workspaces
          </button>
        </section>
      ) : shownEntries.length === 0 ? (
        <section className="flex flex-col items-center gap-3 rounded-2xl border border-line bg-surface px-6 py-10 text-center">
          <h2 className="text-lg font-semibold text-fg">No decisions waiting</h2>
          <p className="max-w-sm text-sm text-muted">
            {entries.length} other {entries.length === 1 ? 'item needs' : 'items need'} you.
          </p>
          <button
            type="button"
            onClick={() => setFilter('all')}
            className="min-h-11 rounded-lg bg-accent px-5 text-sm font-semibold text-accent-fg"
          >
            Show all ({entries.length})
          </button>
        </section>
      ) : (
        <ul role="list" className="flex min-w-0 flex-col gap-3">
          {shownEntries.map(entry => {
            if (entry.kind === 'decision') {
              const row = rowMap.get(entry.card.session_id)!;
              return (
                <li key={`decision:${entry.id}`} role="listitem" data-priority-entry={`decision:${entry.id}`}>
                  <DecisionCardItem card={entry.card} row={row} workspaceName={row.workspace_id ? workspaceNames[row.workspace_id] : undefined} now={now} />
                </li>
              );
            }
            const { item } = entry;
            return (
              <li key={`notification:${entry.id}`} role="listitem" className="min-w-0" data-priority-entry={`notification:${entry.id}`}>
                <NotificationItem
                  item={item}
                  workspaceName={item.row.workspace_id ? workspaceNames[item.row.workspace_id] : undefined}
                  now={now}
                  onDismiss={onDismiss}
                  onMute={onMute}
                />
              </li>
            );
          })}
        </ul>
      )}
    </div>
  );
}
