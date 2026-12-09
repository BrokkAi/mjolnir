// Priority: Decision Cards and every session that needs the person in one
// newest-first feed, with AFK and this device's push controls in the header.

import { CheckCircle2 } from 'lucide-react';
import { useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState, type RefObject } from 'react';
import type { SessionRow } from '../../api/types';
import { PushBanner } from '../push/PushBanner';
import { useSessionStore } from '../../stores/useSessionStore';
import { useUiStore, type PriorityAnchor, type PriorityTab } from '../../stores/useUiStore';
import { DecisionCardItem } from './DecisionCardItem';
import { NotificationItem } from './NotificationItem';
import {
  decisionSessionGroups,
  dismissalTarget,
  flattenDecisionGroups,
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
 * Each tab keeps its own place, so switching tabs restores the other one.
 * Listeners go on unmount, before the next screen resets the scrollport.
 */
function useRememberedScroll(ref: RefObject<HTMLElement | null>, tab: PriorityTab, barRef: RefObject<HTMLElement | null>): void {
  useLayoutEffect(() => {
    const main = ref.current?.closest('main');
    if (!main) return;
    const ui = useUiStore.getState();
    main.scrollTop = ui.priorityScrollTop[tab];
    const target = ui.priorityAnchor[tab];
    const entry = target
      ? Array.from(main.querySelectorAll(ENTRY)).find(el => el.getAttribute('data-priority-entry') === target.key)
      : undefined;
    if (target && entry) {
      // The entry may be shorter than when it was left (a message or Q&A was
      // expanded), so a saved offset can point past it. Keep a sliver in view,
      // and when only its tail would show, land on its top instead.
      const height = entry.getBoundingClientRect().height;
      const sliver = Math.min(height, VISIBLE_SLIVER_PX);
      // A sticky bar covers the top of the scrollport; land below it.
      const barHeight = barRef.current?.getBoundingClientRect().height ?? 0;
      const offset = target.offset < sliver - height
        ? barHeight
        : Math.min(target.offset, main.getBoundingClientRect().height - sliver);
      main.scrollTop = Math.max(0, main.scrollTop + offsetIn(entry, main) - offset);
    }

    const onScroll = () => {
      const state = useUiStore.getState();
      state.setPriorityScrollTop(tab, main.scrollTop);
      const mainTop = main.getBoundingClientRect().top;
      const top = Array.from(main.querySelectorAll(ENTRY)).find(el => el.getBoundingClientRect().bottom > mainTop);
      state.setPriorityAnchor(tab, top ? anchorOf(top, main) : null);
    };
    const onClick = (event: Event) => {
      const source = event.target as Element | null;
      // A click in a session group's header anchors on that group's first card.
      const touched = source?.closest(ENTRY) ?? source?.closest('[data-decision-session-group]')?.querySelector(ENTRY);
      if (touched) useUiStore.getState().setPriorityAnchor(tab, anchorOf(touched, main));
    };
    main.addEventListener('scroll', onScroll, { passive: true });
    main.addEventListener('click', onClick, true);
    return () => {
      main.removeEventListener('scroll', onScroll);
      main.removeEventListener('click', onClick, true);
    };
  }, [ref, tab, barRef]);
}

export default function NotificationsView(_props: NotificationsViewProps) {
  const meta = useSessionStore(state => state.meta);
  const sessionsById = useSessionStore(state => state.sessionsById);
  const decisionCards = useSessionStore(state => state.decisionCards);
  const dispatchAction = useSessionStore(state => state.dispatchAction);
  const navigate = useUiStore(state => state.navigate);
  const tab = useUiStore(state => state.priorityTab);
  const setTab = useUiStore(state => state.setPriorityTab);

  const [accepted, setAccepted] = useState<Record<string, AcceptedDismissal>>({});
  const [muted, setMuted] = useState<Record<string, boolean>>({});
  const [afkPending, setAfkPending] = useState<boolean | null>(null);
  const [afkError, setAfkError] = useState<string | null>(null);
  const mounted = useRef(true);
  const rootRef = useRef<HTMLDivElement>(null);
  const navRef = useRef<HTMLDivElement>(null);
  const activeDecisionId = useUiStore(state => state.activeDecisionId);
  const setActiveDecisionId = useUiStore(state => state.setActiveDecisionId);
  useRememberedScroll(rootRef, tab, navRef);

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
  const visibleCards = useMemo(() => visibleDecisionCards(decisionCards, rowMap), [decisionCards, rowMap]);
  const entries = useMemo(() => priorityEntries(items, visibleCards), [items, visibleCards]);
  const groups = useMemo(() => decisionSessionGroups(visibleCards, rowMap), [visibleCards, rowMap]);
  const orderedDecisions = useMemo(() => flattenDecisionGroups(groups), [groups]);
  const decisionCount = orderedDecisions.length;
  // Tracked by id, so a resolved card moves the highlight instead of shifting it.
  const activeId = orderedDecisions.some(card => card.decision_id === activeDecisionId)
    ? activeDecisionId
    : orderedDecisions[0]?.decision_id ?? null;
  const activeIndex = orderedDecisions.findIndex(card => card.decision_id === activeId);
  // `activeId` is the one owner of "which decision". The ref lets a programmatic
  // step claim it before its own scroll event arrives, so the two never fight.
  const activeIdRef = useRef<string | null>(null);
  activeIdRef.current = activeId;
  const setActive = useCallback((id: string) => {
    activeIdRef.current = id;
    setActiveDecisionId(id);
  }, []);
  const now = meta?.server_time_ms ?? Date.now();
  const workspaceNames = useMemo(() => {
    const names: Record<string, string> = {};
    for (const workspace of meta?.workspaces ?? []) names[workspace.id] = workspace.name;
    return names;
  }, [meta?.workspaces]);

  /** Move to the previous or next decision, always from the active one. */
  const stepDecision = useCallback(
    (delta: -1 | 1) => {
      const main = rootRef.current?.closest('main');
      if (!main || orderedDecisions.length === 0) return;
      const target = orderedDecisions[Math.min(orderedDecisions.length - 1, Math.max(0, activeIndex + delta))];
      const targetEl = Array.from(main.querySelectorAll<HTMLElement>('[data-decision-id]'))
        .find(el => el.dataset.decisionId === target.decision_id);
      if (!targetEl) return;
      setActive(target.decision_id);
      const barHeight = navRef.current?.getBoundingClientRect().height ?? 0;
      // Land on the session's header when this is the first card of its group.
      const group = targetEl.closest('[data-decision-session-group]');
      const first = group?.querySelector('[data-decision-id]') === targetEl;
      const anchor = first && group ? group : targetEl;
      main.scrollTop += anchor.getBoundingClientRect().top - main.getBoundingClientRect().top - barHeight;
      targetEl.querySelector<HTMLElement>('article')?.focus({ preventScroll: true });
    },
    [activeIndex, orderedDecisions, setActive],
  );

  // When the active card resolves, or is out of view as the tab opens, take the
  // topmost visible card instead of the first in the list: no scroll event
  // follows, and the person is looking somewhere else.
  useLayoutEffect(() => {
    if (tab !== 'decisions') return;
    const main = rootRef.current?.closest('main');
    if (!main) return;
    const cards = Array.from(main.querySelectorAll<HTMLElement>('[data-decision-id]'));
    const mainRect = main.getBoundingClientRect();
    const top = mainRect.top + (navRef.current?.getBoundingClientRect().height ?? 0);
    const inView = (el: HTMLElement) => {
      const rect = el.getBoundingClientRect();
      return rect.bottom > top && rect.top < mainRect.bottom;
    };
    const current = cards.find(el => el.dataset.decisionId === activeIdRef.current);
    if (current && inView(current)) return;
    const next = cards.find(inView)?.dataset.decisionId ?? orderedDecisions[0]?.decision_id ?? null;
    if (next && next !== activeIdRef.current) setActive(next);
  }, [tab, orderedDecisions, setActive]);

  // Scrolling by hand past the active card makes the topmost visible one active.
  useEffect(() => {
    if (tab !== 'decisions') return;
    const main = rootRef.current?.closest('main');
    if (!main) return;
    const onScroll = () => {
      const cards = Array.from(main.querySelectorAll<HTMLElement>('[data-decision-id]'));
      const mainRect = main.getBoundingClientRect();
      const top = mainRect.top + (navRef.current?.getBoundingClientRect().height ?? 0);
      const inView = (el: HTMLElement) => {
        const rect = el.getBoundingClientRect();
        return rect.bottom > top && rect.top < mainRect.bottom;
      };
      const current = cards.find(el => el.dataset.decisionId === activeIdRef.current);
      if (current && inView(current)) return;
      const first = cards.find(inView);
      if (first?.dataset.decisionId) setActive(first.dataset.decisionId);
    };
    main.addEventListener('scroll', onScroll, { passive: true });
    return () => main.removeEventListener('scroll', onScroll);
  }, [tab, setActive]);

  useEffect(() => {
    if (tab !== 'decisions') return;
    const onKey = (event: KeyboardEvent) => {
      if (!event.altKey || event.ctrlKey || event.metaKey || event.shiftKey) return;
      const target = event.target as HTMLElement | null;
      if (target?.closest('input, textarea, select, [contenteditable="true"]')) return;
      if (orderedDecisions.length <= 1) return;
      if (event.code === 'BracketLeft') stepDecision(-1);
      else if (event.code === 'BracketRight') stepDecision(1);
      else return;
      event.preventDefault();
    };
    document.addEventListener('keydown', onKey);
    return () => document.removeEventListener('keydown', onKey);
  }, [tab, stepDecision, orderedDecisions.length]);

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
        <div role="tablist" aria-label="Priority views" className="flex flex-wrap gap-2">
          {(
            [
              ['activity', `Activity (${entries.length})`],
              ['decisions', `Decisions (${decisionCount})`],
            ] as [PriorityTab, string][]
          ).map(([value, label]) => (
            <button
              key={value}
              type="button"
              role="tab"
              aria-selected={tab === value}
              onClick={() => setTab(value)}
              className={`min-h-10 rounded-full border px-4 text-sm font-medium ${
                tab === value ? 'border-accent bg-accent/15 text-accent' : 'border-line bg-raised text-fg'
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
      ) : tab === 'decisions' ? (
        <div role="tabpanel" aria-label="Decisions" className="flex min-w-0 flex-col gap-4">
          {decisionCount === 0 ? (
            <section className="flex flex-col items-center gap-3 rounded-2xl border border-line bg-surface px-6 py-10 text-center">
              <h2 className="text-lg font-semibold text-fg">No decisions waiting</h2>
              <p className="max-w-sm text-sm text-muted">
                {entries.length} other {entries.length === 1 ? 'item needs' : 'items need'} you.
              </p>
              <button
                type="button"
                onClick={() => setTab('activity')}
                className="min-h-11 rounded-lg bg-accent px-5 text-sm font-semibold text-accent-fg"
              >
                View Activity ({entries.length})
              </button>
            </section>
          ) : (
            <>
              <div
                ref={navRef}
                role="navigation"
                aria-label="Decision navigation"
                className="sticky top-0 z-10 flex items-center justify-between gap-2 rounded-xl border border-line bg-surface px-3 py-2"
              >
                <button
                  type="button"
                  onClick={() => stepDecision(-1)}
                  disabled={orderedDecisions.length <= 1 || activeIndex <= 0}
                  className="min-h-10 rounded-lg border border-line px-3 text-sm font-medium disabled:opacity-50"
                >
                  ‹ Previous
                </button>
                <span className="text-sm text-muted" aria-live="polite">
                  {activeIndex + 1} / {orderedDecisions.length}
                </span>
                <button
                  type="button"
                  onClick={() => stepDecision(1)}
                  disabled={orderedDecisions.length <= 1 || activeIndex >= orderedDecisions.length - 1}
                  className="min-h-10 rounded-lg border border-line px-3 text-sm font-medium disabled:opacity-50"
                >
                  Next ›
                </button>
              </div>
              {groups.map(group => {
                const { row } = group;
                const workspaceName = row.workspace_id ? workspaceNames[row.workspace_id] : undefined;
                const suspended = group.cards.some(card => card.suspended);
                return (
                  <section key={group.sessionId} data-decision-session-group={group.sessionId} className="flex min-w-0 flex-col gap-3">
                    <header className="flex min-w-0 flex-wrap items-center gap-2 text-sm">
                      <h2 className="min-w-0 truncate font-semibold text-fg">{row.title || row.id}</h2>
                      {workspaceName && <span className="text-muted">{workspaceName}</span>}
                      <span className="rounded-full border border-line px-2 py-0.5 text-xs text-muted">
                        {group.cards.length === 1 ? '1 decision' : `${group.cards.length} decisions`}
                      </span>
                      <span className="text-xs text-muted">
                        {suspended ? 'Suspended' : row.attention === 'working' ? '● working' : 'Idle'}
                      </span>
                      {suspended && row.workspace_id ? (
                        <button
                          type="button"
                          onClick={() => navigate({ name: 'resume', workspaceId: row.workspace_id!, sessionId: row.id, from: 'priority' })}
                          className="ml-auto min-h-10 rounded-lg border border-line px-3 text-sm font-medium"
                        >
                          Resume
                        </button>
                      ) : (
                        <button
                          type="button"
                          onClick={() => navigate({ name: 'conversation', sessionId: row.id, from: 'priority' })}
                          className="ml-auto min-h-10 rounded-lg border border-line px-3 text-sm font-medium"
                        >
                          Open Session ↗
                        </button>
                      )}
                    </header>
                    <ul role="list" className="flex min-w-0 flex-col gap-3">
                      {group.cards.map(card => (
                        <li
                          key={card.decision_id}
                          role="listitem"
                          data-priority-entry={`decision:${card.decision_id}`}
                          data-decision-id={card.decision_id}
                          onClickCapture={() => setActive(card.decision_id)}
                          onFocusCapture={() => setActive(card.decision_id)}
                        >
                          <DecisionCardItem card={card} row={row} workspaceName={workspaceName} now={now} active={card.decision_id === activeId} />
                        </li>
                      ))}
                    </ul>
                  </section>
                );
              })}
            </>
          )}
        </div>
      ) : (
        <div role="tabpanel" aria-label="Activity">
          <ul role="list" className="flex min-w-0 flex-col gap-3">
            {entries.map(entry => {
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
        </div>
      )}
    </div>
  );
}
