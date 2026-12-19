// Activity shows events in arrival order. Decisions groups the open cards
// and elicitations by session. The header holds AFK and push controls.
// The shell reports activity for auto-AFK; `operatorPresence` owns the AFK
// request so this button and the desktop app's controls agree.

import { InlineMarkdown, MarkdownContent } from '../../components/MarkdownContent';
import { CheckCircle2 } from 'lucide-react';
import { LaunchFailureAlert } from '../../components/LaunchFailureAlerts';
import { useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState, type RefObject } from 'react';
import type { DecisionCard, SessionRow } from '../../api/types';
import { useVisibleLaunchFailures } from '../../components/shell/useSessionSelectors';
import { PushBanner } from '../push/PushBanner';
import { acknowledgeWorkComplete, useSessionStore } from '../../stores/useSessionStore';
import { getPriorityActivityEntries, setActivityViewing, useActivitySinceViewed, useTrackedActivity } from '../../stores/activitySinceViewed';
import { usePendingDecisionInputGuard, useUiStore, type PriorityAnchor, type PriorityTab } from '../../stores/useUiStore';
import { DecisionCardItem } from './DecisionCardItem';
import { InlineElicitationCard } from './InlineElicitationCard';
import { NotificationItem } from './NotificationItem';
import { FollowUpCard } from './FollowUpCard';
import { afkExplanation, setOperatorAway, useOperatorAway } from './operatorPresence';
import { t, tf, tn } from '../../l10n';
import {
  decisionSessionGroups,
  decisionSessionStatusLabel,
  notificationsIgnored,
  priorityDestination,
  relativeTime,
  flattenDecisionGroups,
  hasLiveElicitation,
  openRouteFor,
  visibleDecisionCards,
} from './notificationsLogic';

function ActivityDecision({ card, row, workspaceName, showHeader, now }: {
  card: DecisionCard;
  row: SessionRow;
  workspaceName?: string;
  showHeader: boolean;
  now: number;
}) {
  const draft = useUiStore(state => state.decisionDrafts[card.decision_id]);
  const [open, setOpen] = useState(() => Boolean(draft?.draft || draft?.selected || draft?.pending || draft?.error));
  useEffect(() => { if (draft?.error) setOpen(true); }, [draft?.error]);
  return (
    <details open={open} onToggle={event => setOpen(event.currentTarget.open)} className={`group min-w-0 ${showHeader ? 'border-t border-line pt-3' : 'pt-0'}`}>
      <summary className="cursor-pointer break-words text-sm font-semibold text-fg">
        {showHeader && <span className="mr-2 text-xs text-muted">
          <span data-priority-session-name>{row.title || row.id}</span>{workspaceName ? ` · ${workspaceName}` : ''} · {t('Decision')} · {relativeTime(card.created_at_ms, now)}
        </span>}
        <h2 className="inline"><InlineMarkdown text={card.headline} /></h2>
        {card.summary && <p className="line-clamp-2 break-words text-sm font-normal text-muted group-open:hidden"><InlineMarkdown text={card.summary} /></p>}
      </summary>
      <DecisionCardItem card={card} row={row} workspaceName={workspaceName} now={now} showSession={false} showHeadline={false} />
    </details>
  );
}

/** Props the shell passes. Keep this shape when replacing the placeholder. */
export interface NotificationsViewProps {
  emptyAction?: { label: string; onClick: () => void };
}

const ENTRY = '[data-priority-entry]';
const ACTIVITY_ENTRY_LIST = 'ul[data-priority-entry-list]';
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

/** The first Activity event below the given scrollport inset, in feed order. */
function firstVisibleActivityEntry(main: HTMLElement, inset = 0): HTMLElement | null {
  const list = main.querySelector<HTMLUListElement>(ACTIVITY_ENTRY_LIST);
  if (!list) return null;
  const entries = list.children;
  const viewport = main.getBoundingClientRect();
  let low = 0;
  let high = entries.length;
  while (low < high) {
    const middle = (low + high) >>> 1;
    if (entries[middle].getBoundingClientRect().bottom <= viewport.top + inset) low = middle + 1;
    else high = middle;
  }
  const entry = entries.item(low) as HTMLElement | null;
  return entry && entry.getBoundingClientRect().top < viewport.bottom ? entry : null;
}

function continuationName(main: HTMLElement, inset: number): string | null {
  const entry = firstVisibleActivityEntry(main, inset);
  const name = entry?.dataset.prioritySessionTitle;
  if (!entry || !name) return null;
  const viewport = main.getBoundingClientRect();
  const heading = entry.querySelector<HTMLElement>('[data-priority-session-name]');
  if (heading) {
    const box = heading.getBoundingClientRect();
    if (box.top >= viewport.top + inset && box.top < viewport.bottom) return null;
  }
  return name;
}

/**
 * Keep the person's place across leaving Priority and coming Back. The view
 * owns this, not the route, so it covers `#priority`, the `#notifications`
 * alias and the implicit default route alike. Following Activity returns to
 * the latest arrival. When reading older events, save the touched or topmost
 * entry and its offset so other arrivals and removals don't shift it.
 * Each tab keeps its own place, so switching tabs restores the other one.
 * Listeners go on unmount, before the next screen resets the scrollport.
 */
function useRememberedScroll(
  ref: RefObject<HTMLElement | null>,
  tab: PriorityTab,
  barRef: RefObject<HTMLElement | null>,
  entries: readonly unknown[],
): string | null {
  const [continuedSession, setContinuedSession] = useState<string | null>(null);
  const updateEntries = useRef<(() => void) | null>(null);
  useLayoutEffect(() => {
    const main = ref.current?.closest('main');
    if (!main) return;
    const ui = useUiStore.getState();
    let following = tab === 'activity' && !ui.priorityAnchor.activity && !ui.priorityScrollTop.activity;
    let bottomScrollTop: number | null = null;
    const scrollToBottom = () => {
      main.scrollTop = main.scrollHeight;
      bottomScrollTop = main.scrollTop;
    };
    if (following) scrollToBottom();
    else main.scrollTop = ui.priorityScrollTop[tab];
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
      const offset = target.offset + height < barHeight + sliver
        ? barHeight
        : Math.min(target.offset, main.getBoundingClientRect().height - sliver);
      main.scrollTop = Math.max(0, main.scrollTop + offsetIn(entry, main) - offset);
      ui.setPriorityAnchor(tab, anchorOf(entry, main));
    }
    const refreshContinuation = () => {
      setContinuedSession(tab === 'activity' ? continuationName(main, barRef.current?.getBoundingClientRect().height ?? 0) : null);
    };
    refreshContinuation();

    let disclosureFrame: number | null = null;
    let pendingRead: Element | null = null;
    const atBottom = () => tab === 'activity' && main.scrollHeight > 0 &&
      main.scrollHeight - main.clientHeight - main.scrollTop <= 32;
    const rememberBottom = () => {
      const state = useUiStore.getState();
      state.setPriorityScrollTop(tab, 0);
      state.setPriorityAnchor(tab, null);
    };
    const onScroll = () => {
      const state = useUiStore.getState();
      // A late browser scroll can arrive after the content grows. Only a move
      // upward from the last bottom position means the person scrolled away.
      const stillFollowing = following && main.scrollHeight > 0 && bottomScrollTop !== null && main.scrollTop >= bottomScrollTop;
      following = !pendingRead && (stillFollowing || atBottom());
      if (following && atBottom()) bottomScrollTop = main.scrollTop;
      else if (!following) bottomScrollTop = null;
      const firstActivityEntry = tab === 'activity' ? firstVisibleActivityEntry(main, barRef.current?.getBoundingClientRect().height ?? 0) : null;
      refreshContinuation();
      if (following) {
        rememberBottom();
        return;
      }
      state.setPriorityScrollTop(tab, main.scrollTop);
      const top = tab === 'activity'
        ? firstActivityEntry
        : Array.from(main.querySelectorAll(ENTRY)).find(el => el.getBoundingClientRect().bottom > main.getBoundingClientRect().top);
      state.setPriorityAnchor(tab, top ? anchorOf(top, main) : null);
    };
    const reconsiderDisclosure = (entry: Element | null) => {
      if (disclosureFrame !== null) cancelAnimationFrame(disclosureFrame);
      disclosureFrame = requestAnimationFrame(() => {
        disclosureFrame = null;
        if (entry && main.contains(entry) && entry.querySelector('button[aria-expanded="true"]') && entry.querySelector('[data-message-loading]')) {
          pendingRead = entry;
          return;
        }
        pendingRead = null;
        following = atBottom();
        if (following) rememberBottom();
      });
    };
    const onClick = (event: Event) => {
      const source = event.target as Element | null;
      // A click in a session group's header anchors on that group's first card.
      const touched = source?.closest(ENTRY) ?? source?.closest('[data-decision-session-group]')?.querySelector(ENTRY);
      const anchor = touched && anchorOf(touched, main);
      if (!anchor) return;
      const disclosure = source?.closest('summary, button[aria-expanded]');
      if (tab === 'activity' && following && !disclosure) return;
      const state = useUiStore.getState();
      state.setPriorityScrollTop(tab, main.scrollTop);
      state.setPriorityAnchor(tab, anchor);
      if (tab !== 'activity' || !disclosure) return;
      pendingRead = null;
      following = false;
      reconsiderDisclosure(touched);
    };
    const onMessageSettled = (event: Event) => {
      if (!pendingRead?.contains(event.target as Node)) return;
      pendingRead = null;
      reconsiderDisclosure(null);
    };
    updateEntries.current = () => {
      if (tab !== 'activity') return;
      if (pendingRead && !main.contains(pendingRead)) {
        pendingRead = null;
        following = atBottom();
      }
      if (following) {
        scrollToBottom();
      } else {
        const anchor = useUiStore.getState().priorityAnchor.activity;
        const element = anchor && Array.from(main.querySelectorAll(ENTRY)).find(el => el.getAttribute('data-priority-entry') === anchor.key);
        if (anchor && element) main.scrollTop += offsetIn(element, main) - anchor.offset;
      }
      refreshContinuation();
    };
    const observer = tab === 'activity' && typeof ResizeObserver !== 'undefined'
      ? new ResizeObserver(() => updateEntries.current?.())
      : null;
    if (ref.current) observer?.observe(ref.current);
    observer?.observe(main);
    if (barRef.current) observer?.observe(barRef.current);
    main.addEventListener('scroll', onScroll, { passive: true });
    main.addEventListener('click', onClick, true);
    main.addEventListener('activity-message-settled', onMessageSettled);
    return () => {
      if (disclosureFrame !== null) cancelAnimationFrame(disclosureFrame);
      updateEntries.current = null;
      observer?.disconnect();
      main.removeEventListener('scroll', onScroll);
      main.removeEventListener('click', onClick, true);
      main.removeEventListener('activity-message-settled', onMessageSettled);
    };
  }, [ref, tab, barRef]);
  const previous = useRef<{ tab: PriorityTab; entries: readonly unknown[] } | null>(null);
  useLayoutEffect(() => {
    const last = previous.current;
    previous.current = { tab, entries };
    if (last?.tab === tab && last.entries !== entries) updateEntries.current?.();
  }, [tab, entries]);
  return continuedSession;
}

export default function NotificationsView({ emptyAction }: NotificationsViewProps) {
  const workspaces = useSessionStore(state => state.meta?.workspaces);
  const launchFailures = useVisibleLaunchFailures();
  const serverTime = useSessionStore(state => state.meta?.server_time_ms);
  const sessionsById = useSessionStore(state => state.sessionsById);
  const decisionCards = useSessionStore(state => state.decisionCards);
  const acceptedDismissals = useSessionStore(state => state.acceptedDismissals);
  const acceptedWork = useSessionStore(state => state.acceptedWorkCompleteDismissals);
  const skipped = useUiStore(state => state.skippedDecisionKeys);
  const dismissNotification = useSessionStore(state => state.dismissNotification);
  const dispatchAction = useSessionStore(state => state.dispatchAction);
  const navigate = useUiStore(state => state.navigate);
  const tab = useUiStore(state => state.priorityTab);
  const setTab = useUiStore(state => state.setPriorityTab);
  const feed = useSessionStore(state => state.meta?.activity_feed);
  const cardsCursor = useSessionStore(state => state.decisionCardsCursor);
  useEffect(() => {
    setActivityViewing(tab === 'activity', feed, cardsCursor);
    return () => setActivityViewing(false);
  }, [tab, feed, cardsCursor]);

  useEffect(() => {
    const initial = useSessionStore.getState();
    let hasMeta = initial.meta !== null;
    let incarnation = initial.snapshotIncarnation;
    let lastNotices = initial.meta?.notices;
    let seen = new Set((lastNotices ?? []).map(notice => notice.id));
    return useSessionStore.subscribe(state => {
      if (state.meta === null) {
        hasMeta = false;
        incarnation = null;
        lastNotices = undefined;
        seen = new Set();
        return;
      }
      const notices = state.meta.notices;
      if (!hasMeta || (incarnation !== null && state.snapshotIncarnation !== incarnation)) {
        hasMeta = true;
        incarnation = state.snapshotIncarnation;
        lastNotices = notices;
        seen = new Set((notices ?? []).map(notice => notice.id));
        return;
      }
      if (state.snapshotIncarnation !== null) incarnation = state.snapshotIncarnation;
      if (notices === lastNotices) return;
      lastNotices = notices;
      for (const notice of notices ?? []) {
        if (seen.has(notice.id)) continue;
        seen.add(notice.id);
        useUiStore.getState().pushToast('info', notice.text);
      }
    });
  }, []);

  const rootRef = useRef<HTMLDivElement>(null);
  const navRef = useRef<HTMLDivElement>(null);
  const activeDecisionId = useUiStore(state => state.activeDecisionId);
  const setActiveDecisionId = useUiStore(state => state.setActiveDecisionId);
  const pendingDecisionId = useUiStore(state => state.pendingDecisionId);
  const setPendingDecisionId = useUiStore(state => state.setPendingDecisionId);

  const rows = useMemo(() => Object.values(sessionsById), [sessionsById]);
  const rowMap = useMemo(() => new Map(rows.map(row => [row.id, row])), [rows]);
  const visibleCards = useMemo(() => visibleDecisionCards(decisionCards, rowMap), [decisionCards, rowMap]);
  const elicitationRows = useMemo(() => rows.filter(hasLiveElicitation), [rows]);
  const trackedActivity = useTrackedActivity();
  const entries = useMemo(() => trackedActivity ?? getPriorityActivityEntries(),
    [trackedActivity, rows, decisionCards, launchFailures, acceptedDismissals]);
  const continuedSession = useRememberedScroll(rootRef, tab, navRef, entries);
  const groups = useMemo(
    () => decisionSessionGroups(visibleCards, rowMap, elicitationRows, acceptedWork, skipped, feed?.answers),
    [elicitationRows, rowMap, visibleCards, acceptedWork, skipped, feed?.answers],
  );
  const orderedDecisions = useMemo(() => flattenDecisionGroups(groups), [groups]);
  const orderedDecisionKey = orderedDecisions.map(entry => entry.id).join("\n");
  const decisionCount = orderedDecisions.length;
  const decisionKeys = orderedDecisions.map(entry => entry.key).join("\n");
  useEffect(() => { useUiStore.getState().pruneSkippedDecisions(orderedDecisions.map(entry => entry.key)); }, [decisionKeys]); // eslint-disable-line react-hooks/exhaustive-deps
  const skip = (key: string) => {
    useUiStore.getState().skipDecision(key);
    const next = orderedDecisions.find(entry => entry.key !== key && !skipped.includes(entry.key)) ?? orderedDecisions.find(entry => entry.key !== key);
    if (next) { setActiveDecisionId(next.id); requestAnimationFrame(() => { const el = Array.from(rootRef.current?.querySelectorAll<HTMLElement>('[data-decision-id]') ?? []).find(el => el.dataset.decisionId === next.id); el?.scrollIntoView?.({ block: 'nearest' }); el?.querySelector<HTMLElement>('article')?.focus(); }); }
  };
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

  // Explicit user input anywhere in the window cancels a pending jump so a
  // late card never hijacks scroll or focus; programmatic scroll restoration
  // is ignored.
  usePendingDecisionInputGuard(tab === 'decisions');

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

  const onDismiss = dismissNotification;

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

  const activitySinceViewed = useActivitySinceViewed();
  const activityLabel = tf('Activity (%d)', activitySinceViewed);
  const decisionsLabel = tf('Decisions (%d)', decisionCount);

  return (
    <div ref={rootRef} className="mx-auto flex w-full max-w-3xl min-w-0 flex-col gap-4 p-4 pb-8">
      <header className="flex min-w-0 flex-col gap-3">
        <div className="flex min-w-0 flex-wrap items-start justify-between gap-2">
          <div className="min-w-0">
            <h1 className="text-xl font-semibold text-fg">{t('Priority')}</h1>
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
      </header>

      <div ref={navRef} data-priority-controls className="sticky top-0 z-20 flex min-w-0 flex-col gap-2 border-b border-line bg-surface py-2">
        <div role="tablist" aria-label={t('Priority views')} className="flex min-w-0 flex-wrap items-center gap-2">
          {(
            [
              ['activity', activityLabel],
              ['decisions', decisionsLabel],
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
          {tab === 'activity' && (
            <span data-priority-continuation aria-hidden="true" className="min-w-24 flex-1 truncate text-right text-xs font-semibold text-muted">{continuedSession}</span>
          )}
        </div>
        {tab === 'decisions' && decisionCount > 0 && (
          <div
            role="navigation"
            aria-label={t('Decision navigation')}
            className="flex flex-wrap items-center justify-between gap-2"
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
        )}
      </div>

      {entries.length === 0 && decisionCount === 0 ? (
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
              <button
                type="button"
                onClick={() => setTab('activity')}
                className="min-h-11 rounded-lg bg-accent px-5 text-sm font-semibold text-accent-fg"
              >
                {activityLabel}
              </button>
            </section>
          ) : (
            <>
              {groups.map(group => {
                const { row } = group;
                const workspaceName = row.workspace_id ? workspaceNames[row.workspace_id] : undefined;
                const suspended = group.elicitation !== null && openRouteFor(row) === 'resume';
                return (
                  <section key={group.groupKey} data-decision-session-group={group.sessionId} className="flex min-w-0 flex-col gap-3">
                    <header className="flex min-w-0 flex-wrap items-center gap-2 text-sm">
                      <h2 className="min-w-0 truncate font-semibold text-fg">{row.title || row.id}</h2>
                      {workspaceName && <span className="text-muted">{workspaceName}</span>}
                      <span className="rounded-full border border-line px-2 py-0.5 text-xs text-muted">
                        {tn(group.entries.length, '%d decision', '%d decisions', group.entries.length)}
                      </span>
                      <span className="text-xs text-muted">
                        {decisionSessionStatusLabel(row, suspended, t('Suspended'))}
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
                          onClick={() => {
                            if (group.entries.some(entry => entry.kind === 'work_complete')) acknowledgeWorkComplete(row);
                            navigate({ name: 'conversation', sessionId: row.id, from: 'priority' });
                          }}
                          className="ml-auto min-h-10 rounded-lg border border-line px-3 text-sm font-medium"
                        >
                          {t('Open Session ↗')}
                        </button>
                      )}
                    </header>
                    <ul role="list" className="flex min-w-0 flex-col gap-3">
                      {group.entries.map(entry =>
                        entry.kind === 'decision' ? (
                          <li
                            key={entry.id}
                            role="listitem"
                            data-priority-entry={`decision:${entry.id}`}
                            data-decision-id={entry.id}
                            onClickCapture={() => claimActive(entry.id)}
                            onFocusCapture={() => claimActive(entry.id)}
                          >
                            <DecisionCardItem card={entry.card} row={row} workspaceName={workspaceName} now={now} active={entry.id === activeId} onSkip={() => skip(entry.key)} />
                          </li>
                        ) : entry.kind === 'elicitation' ? (
                          <li
                            key={entry.id}
                            role="listitem"
                            data-priority-entry={`decision:${entry.id}`}
                            data-decision-id={entry.id}
                            onClickCapture={() => claimActive(entry.id)}
                            onFocusCapture={() => claimActive(entry.id)}
                          >
                            <InlineElicitationCard row={entry.row} workspaceName={workspaceName} now={now} active={entry.id === activeId} onSkip={() => skip(entry.key)} />
                          </li>
                        ) : (
                          <li key={entry.id} role="listitem" data-priority-entry={entry.key} data-decision-id={entry.id} onClickCapture={() => claimActive(entry.id)} onFocusCapture={() => claimActive(entry.id)}><FollowUpCard row={entry.row} entryKey={entry.key} kind={entry.kind} answer={entry.kind === 'answer' ? entry.completion : undefined} workspaceName={workspaceName} now={now} active={entry.id === activeId} onSkip={() => skip(entry.key)} /></li>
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
          {entries.length === 0 ? (
            <section className="flex flex-col items-center gap-3 rounded-2xl border border-line bg-surface px-6 py-10 text-center">
              <CheckCircle2 className="size-9 text-ok" aria-hidden />
              <h2 className="text-lg font-semibold text-fg">{t('All caught up')}</h2>
              <button
                type="button"
                onClick={() => setTab('decisions')}
                className="min-h-11 rounded-lg bg-accent px-5 text-sm font-semibold text-accent-fg"
              >
                {decisionsLabel}
              </button>
            </section>
          ) : (
              <ul role="list" data-priority-entry-list className="flex min-w-0 flex-col gap-1">
                {entries.map((entry, index) => {
                  const previous = entries[index - 1];
                  const showHeader = !entry.sessionId || previous?.sessionId !== entry.sessionId;
                  const session = entry.sessionId ? sessionsById[entry.sessionId] : undefined;
                  const sessionName = session ? session.title || session.id : undefined;
                  if (entry.kind === 'launch') return (
                    <li key={entry.id} role="listitem" data-priority-entry={entry.id} data-priority-session-title={sessionName}>
                      <LaunchFailureAlert historical={entry.historical} failure={entry.failure} rows={sessionsById} from="priority" showHeader={showHeader} />
                    </li>
                  );
                  if (entry.kind === 'work_complete') return (
                    <li key={entry.id} role="listitem" data-priority-entry={entry.id} data-priority-session-title={sessionName}>
                      <FollowUpCard row={entry.row} entryKey={entry.key} kind="work_complete" workspaceName={entry.row.workspace_id ? workspaceNames[entry.row.workspace_id] : undefined} now={now} />
                    </li>
                  );
                  if (entry.kind === 'history') {
                    const { row, response } = entry;
                    const workspace = row.workspace_id && workspaceNames[row.workspace_id];
                    return (
                      <li key={entry.id} role="listitem" data-priority-entry={entry.id} data-priority-session-title={sessionName}
                        className={`min-w-0 break-words text-sm text-fg ${showHeader ? 'border-t border-line pt-3' : ''}`}>
                        <div className="text-xs text-muted">
                          {showHeader && <><span data-priority-session-name>{sessionName}</span>{workspace ? ` · ${workspace}` : ''} · </>}
                          {entry.label} · {relativeTime(entry.timestampMs, now)}
                        </div>
                        {entry.headline && <MarkdownContent compact className="font-semibold" text={entry.headline} />}
                        {response?.dismissed && <p>{t('Dismissed')}</p>}
                        {response?.choice && <MarkdownContent compact text={response.choice} />}
                        {response?.note && <MarkdownContent compact text={response.note} />}
                        <button type="button" className="text-xs text-muted hover:underline" onClick={() => navigate(priorityDestination(row))}>{t('Open Session ↗')}</button>
                      </li>
                    );
                  }
                  if (entry.kind === 'decision') {
                    const row = rowMap.get(entry.sessionId)!;
                    return (
                      <li key={entry.id} role="listitem" data-priority-entry={entry.id} data-priority-session-title={sessionName}>
                        <ActivityDecision
                          card={entry.card}
                          row={row}
                          workspaceName={row.workspace_id ? workspaceNames[row.workspace_id] : undefined}
                          showHeader={showHeader}
                          now={now}
                        />
                      </li>
                    );
                  }
                  const { item } = entry;
                  return (
                    <li key={entry.id} role="listitem" className="min-w-0" data-priority-entry={entry.id} data-priority-session-title={sessionName}>
                      <NotificationItem
                        item={item}
                        part={entry.part}
                        completion={entry.completion}
                        showHeader={showHeader}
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
      )}
    </div>
  );
}
