// Priority: Decision Cards, live vanilla elicitations, and every session
// that needs the person in one newest-first feed, with AFK and this
// device's push controls in the header. Decisions
// groups the cards and elicitations by session.
// The shell reports activity for auto-AFK; `operatorPresence` owns the AFK
// request so this button and the desktop app's controls agree.

import { CheckCircle2 } from 'lucide-react';
import { useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState, type RefObject } from 'react';
import type { SessionRow } from '../../api/types';
import { LaunchFailureAlerts } from '../../components/LaunchFailureAlerts';
import { useVisibleLaunchFailures } from '../../components/shell/useSessionSelectors';
import { PushBanner } from '../push/PushBanner';
import { useSessionStore } from '../../stores/useSessionStore';
import { useUiStore, type PriorityAnchor, type PriorityTab } from '../../stores/useUiStore';
import { DecisionCardItem } from './DecisionCardItem';
import { InlineElicitationCard } from './InlineElicitationCard';
import { NotificationItem } from './NotificationItem';
import { afkExplanation, setOperatorAway, useOperatorAway } from './operatorPresence';
import { t, tf, tn } from '../../l10n';
import {
  acceptedMatches,
  decisionSessionGroups,
  dismissalTarget,
  notificationsIgnored,
  publishedDismissal,
  type AcceptedDismissal,
  flattenDecisionGroups,
  hasLiveElicitation,
  inboxItems,
  openRouteFor,
  priorityEntries,
  visibleDecisionCards,
} from './notificationsLogic';

/** Props the shell passes. Keep this shape when replacing the placeholder. */
export interface NotificationsViewProps {
  emptyAction?: { label: string; onClick: () => void };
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

export default function NotificationsView({ emptyAction }: NotificationsViewProps) {
  const workspaces = useSessionStore(state => state.meta?.workspaces);
  const launchFailures = useVisibleLaunchFailures();
  const serverTime = useSessionStore(state => state.meta?.server_time_ms);
  const sessionsById = useSessionStore(state => state.sessionsById);
  const decisionCards = useSessionStore(state => state.decisionCards);
  const dispatchAction = useSessionStore(state => state.dispatchAction);
  const navigate = useUiStore(state => state.navigate);
  const tab = useUiStore(state => state.priorityTab);
  const setTab = useUiStore(state => state.setPriorityTab);

  const [accepted, setAccepted] = useState<Record<string, AcceptedDismissal>>({});
  // Retire optimistic dismissals once the server stream moves past the dismissed target.
  useEffect(() => {
    setAccepted(current => {
      let changed = false;
      const next: Record<string, AcceptedDismissal> = {};
      for (const [id, seen] of Object.entries(current)) {
        const row = sessionsById[id];
        if (!row || !acceptedMatches(row, { [id]: seen })) changed = true;
        else next[id] = seen;
      }
      return changed ? next : current;
    });
  }, [sessionsById]);
  const rootRef = useRef<HTMLDivElement>(null);
  const navRef = useRef<HTMLDivElement>(null);
  const activeDecisionId = useUiStore(state => state.activeDecisionId);
  const setActiveDecisionId = useUiStore(state => state.setActiveDecisionId);
  const pendingDecisionId = useUiStore(state => state.pendingDecisionId);
  const setPendingDecisionId = useUiStore(state => state.setPendingDecisionId);
  useRememberedScroll(rootRef, tab, navRef);

  const rows = useMemo<SessionRow[]>(() => Object.values(sessionsById), [sessionsById]);

  const items = useMemo(() => inboxItems(rows, accepted), [accepted, rows]);
  const rowMap = useMemo(() => new Map(rows.map(row => [row.id, row])), [rows]);
  const visibleCards = useMemo(() => visibleDecisionCards(decisionCards, rowMap), [decisionCards, rowMap]);
  const elicitationRows = useMemo(() => rows.filter(hasLiveElicitation), [rows]);
  const entries = useMemo(() => priorityEntries(items, visibleCards), [items, visibleCards]);
  const groups = useMemo(
    () => decisionSessionGroups(visibleCards, rowMap, elicitationRows),
    [elicitationRows, rowMap, visibleCards],
  );
  const orderedDecisions = useMemo(() => flattenDecisionGroups(groups), [groups]);
  const orderedDecisionKey = orderedDecisions.map(entry => entry.id).join("\n");
  const decisionCount = orderedDecisions.length;
  // Tracked by id, so a resolved entry moves the highlight instead of shifting it.
  const activeId = orderedDecisions.some(entry => entry.id === activeDecisionId)
    ? activeDecisionId
    : orderedDecisions[0]?.id ?? null;
  const activeIndex = orderedDecisions.findIndex(entry => entry.id === activeId);
  // `activeId` is the one owner of "which decision". The ref lets a programmatic
  // step claim it before its own scroll event arrives, so the two never fight.
  const activeIdRef = useRef<string | null>(null);
  activeIdRef.current = activeId;
  const setActive = useCallback((id: string) => {
    activeIdRef.current = id;
    setActiveDecisionId(id);
  }, [setActiveDecisionId]);
  const claimActive = useCallback((id: string) => {
    if (useUiStore.getState().pendingDecisionId) setPendingDecisionId(null);
    setActive(id);
  }, [setActive, setPendingDecisionId]);
  const scrollToDecision = useCallback((main: HTMLElement, targetEl: HTMLElement) => {
    const barHeight = navRef.current?.getBoundingClientRect().height ?? 0;
    // Land on the session's header when this is the first card of its group.
    const group = targetEl.closest('[data-decision-session-group]');
    const first = group?.querySelector('[data-decision-id]') === targetEl;
    const anchor = first && group ? group : targetEl;
    main.scrollTop += anchor.getBoundingClientRect().top - main.getBoundingClientRect().top - barHeight;
    targetEl.querySelector<HTMLElement>('article')?.focus({ preventScroll: true });
  }, []);
  const now = serverTime ?? Date.now();
  const workspaceNames = useMemo(() => {
    const names: Record<string, string> = {};
    for (const workspace of workspaces ?? []) names[workspace.id] = workspace.name;
    return names;
  }, [workspaces]);

  /** Move to the previous or next decision, always from the active one. */
  const stepDecision = useCallback(
    (delta: -1 | 1) => {
      const main = rootRef.current?.closest('main');
      if (!main || orderedDecisions.length === 0) return;
      const target = orderedDecisions[Math.min(orderedDecisions.length - 1, Math.max(0, activeIndex + delta))];
      const targetEl = Array.from(main.querySelectorAll<HTMLElement>('[data-decision-id]'))
        .find(el => el.dataset.decisionId === target.id);
      if (!targetEl) return;
      claimActive(target.id);
      scrollToDecision(main, targetEl);
    },
    [activeIndex, claimActive, orderedDecisions, scrollToDecision],
  );

  // When a deep link or notification targets a decision, apply it as soon as
  // its card renders. Otherwise, when the active card resolves or is out of
  // view as the tab opens, take the topmost visible card instead of the first
  // in the list: no scroll event follows, and the person is looking somewhere
  // else.
  useLayoutEffect(() => {
    if (tab !== 'decisions') return;
    const main = rootRef.current?.closest('main');
    if (!main) return;
    const cards = Array.from(main.querySelectorAll<HTMLElement>('[data-decision-id]'));
    if (pendingDecisionId) {
      const targetEl = cards.find(el => el.dataset.decisionId === pendingDecisionId);
      if (targetEl) {
        setActive(pendingDecisionId);
        scrollToDecision(main, targetEl);
        setPendingDecisionId(null);
        return;
      }
    }
    const mainRect = main.getBoundingClientRect();
    const top = mainRect.top + (navRef.current?.getBoundingClientRect().height ?? 0);
    const inView = (el: HTMLElement) => {
      const rect = el.getBoundingClientRect();
      return rect.bottom > top && rect.top < mainRect.bottom;
    };
    const current = cards.find(el => el.dataset.decisionId === activeIdRef.current);
    if (current && inView(current)) return;
    const next = cards.find(inView)?.dataset.decisionId ?? orderedDecisions[0]?.id ?? null;
    if (next && next !== activeIdRef.current) setActive(next);
  }, [tab, orderedDecisionKey, pendingDecisionId, setActive, scrollToDecision, setPendingDecisionId]);

  // Manual scroll or pointer input cancels a pending jump so a late card never
  // hijacks the person's place; programmatic scroll restoration is ignored.
  useEffect(() => {
    if (tab !== 'decisions' || !pendingDecisionId) return;
    const main = rootRef.current?.closest('main');
    if (!main) return;
    const cancel = () => setPendingDecisionId(null);
    const onKeyDown = (event: KeyboardEvent) => {
      if (event.altKey || event.ctrlKey || event.metaKey) return;
      const target = event.target as HTMLElement | null;
      if (target?.closest('input, textarea, select, [contenteditable="true"]')) return;
      if (
        event.key === 'PageDown' ||
        event.key === 'PageUp' ||
        event.key === 'Home' ||
        event.key === 'End' ||
        event.key === 'ArrowDown' ||
        event.key === 'ArrowUp' ||
        event.key === ' '
      ) {
        cancel();
      }
    };
    main.addEventListener('wheel', cancel, { passive: true });
    main.addEventListener('pointerdown', cancel, { passive: true });
    main.addEventListener('touchstart', cancel, { passive: true });
    document.addEventListener('keydown', onKeyDown);
    return () => {
      main.removeEventListener('wheel', cancel);
      main.removeEventListener('pointerdown', cancel);
      main.removeEventListener('touchstart', cancel);
      document.removeEventListener('keydown', onKeyDown);
    };
  }, [tab, pendingDecisionId, setPendingDecisionId]);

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

  const { away, pending: afkPending, error: afkError } = useOperatorAway();
  const toggleAway = () => setOperatorAway(!away);

  const onDismiss = useCallback(
    async (row: SessionRow) => {
      const target = dismissalTarget(row);
      if (!target) throw new Error(t('This notification cannot be dismissed.'));
      await dispatchAction({
        action: 'dismiss-notification',
        session_id: row.id,
        target,
      });
      const entry: AcceptedDismissal = {
        target: JSON.stringify(publishedDismissal(row)),
        card: Boolean(row.notification_card),
      };
      const latest = useSessionStore.getState().sessionsById[row.id];
      if (!latest || !acceptedMatches(latest, { [row.id]: entry })) return;
      setAccepted(current => ({ ...current, [row.id]: entry }));
    },
    [dispatchAction],
  );

  const onMute = useCallback(
    async (row: SessionRow) => {
      await dispatchAction({
        action: 'set-session-notifications-ignored',
        session_id: row.id,
        ignored: !notificationsIgnored(row),
      });
    },
    [dispatchAction],
  );

  const activityCount = entries.length + launchFailures.length;
  const awaitingCount = useMemo(() => {
    const shownIds = new Set(items.map(item => item.row.id));
    let unshownElicitations = 0;
    for (const row of elicitationRows) {
      if (!shownIds.has(row.id)) unshownElicitations += 1;
    }
    return activityCount + unshownElicitations;
  }, [activityCount, elicitationRows, items]);

  return (
    <div ref={rootRef} className="mx-auto flex w-full max-w-3xl min-w-0 flex-col gap-4 p-4 pb-8">
      <header className="flex min-w-0 flex-col gap-3">
        <div className="flex min-w-0 flex-wrap items-start justify-between gap-2">
          <div className="min-w-0">
            <h1 className="text-xl font-semibold text-fg">{t('Priority')}</h1>
            <p className="mt-0.5 text-sm text-muted">
              {awaitingCount === 0
                ? t('Nothing needs you right now.')
                : tn(awaitingCount, '%d awaiting you', '%d awaiting you', awaitingCount)}
            </p>
          </div>
          <button
            type="button"
            onClick={() => void toggleAway()}
            disabled={afkPending !== null}
            aria-pressed={away}
            title={away ? t('End AFK: questions go to you again.') : tf('Go AFK: %s', afkExplanation())}
            className={`min-h-11 rounded-lg border px-4 text-sm font-semibold disabled:opacity-60 ${
              away
                ? 'border-warn/60 bg-warn/15 text-warn'
                : 'border-line bg-raised text-fg'
            }`}
          >
            {afkPending === true
              ? t('Going AFK…')
              : afkPending === false
                ? t('Ending AFK…')
                : away
                  ? t('End AFK')
                  : t('Go AFK')}
          </button>
        </div>
        {away && (
          <p role="status" className="rounded-lg border border-warn/40 bg-warn/10 px-3 py-2 text-[13px] text-fg">
            {t('Operator away is on. New questions are skipped once so the agent can keep moving; they still wait here for you.')}
          </p>
        )}
        {afkError && (
          <p role="alert" className="rounded-lg border border-danger/40 bg-danger/10 px-3 py-2 text-[13px] text-danger">
            {afkError.message}
          </p>
        )}
        <PushBanner />
        <div role="tablist" aria-label={t('Priority views')} className="flex flex-wrap gap-2">
          {(
            [
              ['activity', tf('Activity (%d)', activityCount)],
              ['decisions', tf('Decisions (%d)', decisionCount)],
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

      {activityCount === 0 && decisionCount === 0 ? (
        <section className="flex flex-col items-center gap-3 rounded-2xl border border-line bg-surface px-6 py-10 text-center">
          <CheckCircle2 className="size-9 text-ok" aria-hidden />
          <h2 className="text-lg font-semibold text-fg">{t('All caught up')}</h2>
          <p className="max-w-sm text-sm text-muted">
            {t('Nothing is waiting for you. Start a new session or check on a workspace.')}
          </p>
          <button
            type="button"
            onClick={() => emptyAction ? emptyAction.onClick() : navigate({ name: 'workspace' })}
            className="min-h-11 rounded-lg bg-accent px-5 text-sm font-semibold text-accent-fg"
          >
            {emptyAction?.label ?? t('Open Workspaces')}
          </button>
        </section>
      ) : tab === 'decisions' ? (
        <div role="tabpanel" aria-label={t('Decisions')} className="flex min-w-0 flex-col gap-4">
          {decisionCount === 0 ? (
            <section className="flex flex-col items-center gap-3 rounded-2xl border border-line bg-surface px-6 py-10 text-center">
              <h2 className="text-lg font-semibold text-fg">{t('No decisions waiting')}</h2>
              <p className="max-w-sm text-sm text-muted">
                {tn(activityCount, '%d other item needs you.', '%d other items need you.', activityCount)}
              </p>
              <button
                type="button"
                onClick={() => setTab('activity')}
                className="min-h-11 rounded-lg bg-accent px-5 text-sm font-semibold text-accent-fg"
              >
                {tf('View Activity (%d)', activityCount)}
              </button>
            </section>
          ) : (
            <>
              <div
                ref={navRef}
                role="navigation"
                aria-label={t('Decision navigation')}
                className="sticky top-0 z-10 flex items-center justify-between gap-2 rounded-xl border border-line bg-surface px-3 py-2"
              >
                <button
                  type="button"
                  onClick={() => stepDecision(-1)}
                  disabled={orderedDecisions.length <= 1 || activeIndex <= 0}
                  className="min-h-10 rounded-lg border border-line px-3 text-sm font-medium disabled:opacity-50"
                >
                  {t('‹ Previous')}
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
                  {t('Next ›')}
                </button>
              </div>
              {groups.map(group => {
                const { row } = group;
                const workspaceName = row.workspace_id ? workspaceNames[row.workspace_id] : undefined;
                const suspended =
                  group.cards.some(card => card.suspended) ||
                  (group.elicitation !== null && openRouteFor(row) === 'resume');
                return (
                  <section key={group.sessionId} data-decision-session-group={group.sessionId} className="flex min-w-0 flex-col gap-3">
                    <header className="flex min-w-0 flex-wrap items-center gap-2 text-sm">
                      <h2 className="min-w-0 truncate font-semibold text-fg">{row.title || row.id}</h2>
                      {workspaceName && <span className="text-muted">{workspaceName}</span>}
                      <span className="rounded-full border border-line px-2 py-0.5 text-xs text-muted">
                        {tn(group.entries.length, '%d decision', '%d decisions', group.entries.length)}
                      </span>
                      <span className="text-xs text-muted">
                        {suspended ? t('Suspended') : row.attention === 'working' ? t('● working') : t('Idle')}
                      </span>
                      {suspended && row.workspace_id ? (
                        <button
                          type="button"
                          onClick={() => navigate({ name: 'resume', workspaceId: row.workspace_id!, sessionId: row.id, from: 'priority' })}
                          className="ml-auto min-h-10 rounded-lg border border-line px-3 text-sm font-medium"
                        >
                          {t('Resume')}
                        </button>
                      ) : (
                        <button
                          type="button"
                          onClick={() => navigate({ name: 'conversation', sessionId: row.id, from: 'priority' })}
                          className="ml-auto min-h-10 rounded-lg border border-line px-3 text-sm font-medium"
                        >
                          {t('Open Session ↗')}
                        </button>
                      )}
                    </header>
                    <ul role="list" className="flex min-w-0 flex-col gap-3">
                      {group.entries.map(entry =>
                        entry.kind === 'card' ? (
                          <li
                            key={entry.id}
                            role="listitem"
                            data-priority-entry={`decision:${entry.id}`}
                            data-decision-id={entry.id}
                            onClickCapture={() => claimActive(entry.id)}
                            onFocusCapture={() => claimActive(entry.id)}
                          >
                            <DecisionCardItem card={entry.card} row={row} workspaceName={workspaceName} now={now} active={entry.id === activeId} />
                          </li>
                        ) : (
                          <li
                            key={entry.id}
                            role="listitem"
                            data-priority-entry={`decision:${entry.id}`}
                            data-decision-id={entry.id}
                            onClickCapture={() => claimActive(entry.id)}
                            onFocusCapture={() => claimActive(entry.id)}
                          >
                            <InlineElicitationCard row={entry.row} workspaceName={workspaceName} now={now} active={entry.id === activeId} />
                          </li>
                        ),
                      )}
                    </ul>
                  </section>
                );
              })}
            </>
          )}
        </div>
      ) : (
        <div role="tabpanel" aria-label={t('Activity')} className="flex min-w-0 flex-col gap-3">
          {activityCount === 0 ? (
            <section className="flex flex-col items-center gap-3 rounded-2xl border border-line bg-surface px-6 py-10 text-center">
              <CheckCircle2 className="size-9 text-ok" aria-hidden />
              <h2 className="text-lg font-semibold text-fg">{t('All caught up')}</h2>
              <button
                type="button"
                onClick={() => setTab('decisions')}
                className="min-h-11 rounded-lg bg-accent px-5 text-sm font-semibold text-accent-fg"
              >
                {tf('Decisions (%d)', decisionCount)}
              </button>
            </section>
          ) : (
            <>
              <LaunchFailureAlerts rows={sessionsById} from="priority" />
              {entries.length > 0 && (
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
              )}
            </>
          )}
        </div>
      )}
    </div>
  );
}
