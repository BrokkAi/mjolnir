import { ClippedSessionTitle } from '../../components/ClippedSessionTitle';
// Activity renders the daemon's retained sequence. Decisions renders its open
// items in server order, with locally deferred items in FIFO order afterward.

import { MarkdownContent } from '../../components/MarkdownContent';
import { CheckCircle2 } from 'lucide-react';
import { LaunchFailureAlert } from '../../components/LaunchFailureAlerts';
import { useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState, type RefObject } from 'react';
import { useShallow } from 'zustand/react/shallow';
import { sessionTitle } from '../../api/types';
import type { DecisionCard, NotificationCard, PriorityItem, SessionRow, ViewerLaunchFailure } from '../../api/types';
import { PushBanner } from '../push/PushBanner';
import { acknowledgeWorkOnOpen, sameCursor, useServerNow, useSessionStore, visiblePriorityNotificationItems } from '../../stores/useSessionStore';
import { priorityLaunchFailures } from '../../stores/selectors';
import { setActivityViewing, useActivitySinceViewed, useTrackedActivity } from '../../stores/activitySinceViewed';
import { usePendingDecisionInputGuard, useUiStore, type PriorityAnchor, type PriorityTab } from '../../stores/useUiStore';
import { DecisionCardItem } from './DecisionCardItem';
import { InlineElicitationCard } from './InlineElicitationCard';
import { FollowUpCard } from './FollowUpCard';
import { afkExplanation, setOperatorAway, useOperatorAway } from './operatorPresence';
import { t, tc, tf, tn } from '../../l10n';
import { ActionCardBadge, ActionCardShell } from '../../components/ActionCard';
import {
  badgeLabel,
  badgeTone,
  decisionSessionStatusLabel,
  openRouteFor,
  resumeRouteLabel,
  priorityDestination,
  priorityTargetSessionId,
  relativeTime,
} from './notificationsLogic';

export interface NotificationsViewProps {
  emptyAction?: { label: string; onClick: () => void };
}

const ENTRY = '[data-priority-entry]';
const ACTIVITY_ENTRY_LIST = 'ul[data-priority-entry-list]';
const VISIBLE_SLIVER_PX = 64;

function offsetIn(entry: Element, main: Element): number {
  return entry.getBoundingClientRect().top - main.getBoundingClientRect().top;
}

function anchorOf(entry: Element, main: Element): PriorityAnchor | null {
  const key = entry.getAttribute('data-priority-entry');
  return key ? { key, offset: offsetIn(entry, main) } : null;
}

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

function continuationSessionId(main: HTMLElement, inset: number): string | null {
  const entry = firstVisibleActivityEntry(main, inset);
  const id = entry?.dataset.prioritySessionId;
  if (!entry || !id) return null;
  const viewport = main.getBoundingClientRect();
  const heading = entry.querySelector<HTMLElement>('[data-priority-session-name]');
  if (heading) {
    const box = heading.getBoundingClientRect();
    if (box.top >= viewport.top + inset && box.top < viewport.bottom) return null;
  }
  return id;
}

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
      const height = entry.getBoundingClientRect().height;
      const sliver = Math.min(height, VISIBLE_SLIVER_PX);
      const barHeight = barRef.current?.getBoundingClientRect().height ?? 0;
      const offset = target.offset + height < barHeight + sliver
        ? barHeight
        : Math.min(target.offset, main.getBoundingClientRect().height - sliver);
      main.scrollTop = Math.max(0, main.scrollTop + offsetIn(entry, main) - offset);
      ui.setPriorityAnchor(tab, anchorOf(entry, main));
    }
    const refreshContinuation = () => {
      setContinuedSession(tab === 'activity' ? continuationSessionId(main, barRef.current?.getBoundingClientRect().height ?? 0) : null);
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
      if (following) scrollToBottom();
      else {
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

interface DecisionGroup {
  key: string;
  row: SessionRow;
  items: PriorityItem[];
}

const navigationId = (item: PriorityItem) => item.kind === 'decision' ? item.decision_id ?? item.id : item.id;

function ActivityItem({ item, row, previous, workspaceName, now, onOpenDecision, liveLaunch, openCard }: {
  item: PriorityItem;
  row?: SessionRow;
  previous?: PriorityItem;
  workspaceName?: string;
  now: number;
  onOpenDecision: (decisionId: string) => void;
  liveLaunch?: ViewerLaunchFailure;
  openCard?: DecisionCard;
}) {
  const navigate = useUiStore(state => state.navigate);
  const [expanded, setExpanded] = useState(false);
  const showHeader = !item.session_id || previous?.session_id !== item.session_id;
  const sessionName = row ? sessionTitle(row) : undefined;
  const go = row && item.actions.open_session ? (
    <button type="button" className="mt-1 text-xs text-muted hover:underline" onClick={() => navigate(priorityDestination(row))}>{t('Go to Session')}</button>
  ) : null;
  const header = (label: string, tone?: 'failed' | 'unreachable') => (
    <div className="flex flex-wrap items-center gap-2 text-xs text-muted">
      {showHeader && <><span data-priority-session-name>{sessionName}</span>{workspaceName ? ` · ${workspaceName}` : ''} · </>}
      <span className={tone ? `rounded-full border px-2 py-0.5 font-semibold ${badgeTone(tone)}` : undefined}>{label}</span>
      <span>· {relativeTime(item.created_at_ms, now)}</span>
    </div>
  );

  if (item.kind === 'launch' && item.launch) {
    return <li role="listitem" data-priority-entry={item.id} data-priority-session-id={item.session_id}>
      <LaunchFailureAlert historical={!liveLaunch} failure={liveLaunch ?? {
        id: item.launch.launch_id,
        workspace_id: item.launch.workspace_id ?? '',
        session_id: item.session_id || undefined,
        error: item.launch.error,
        created_at_ms: item.created_at_ms,
      }} rows={row ? { [row.id]: row } : {}} from="priority" showHeader={showHeader} />
    </li>;
  }
  if (!row) return null;
  if (item.kind === 'follow_up' || item.kind === 'update') {
    return <li role="listitem" data-priority-entry={item.id} data-priority-session-id={item.session_id}>
      <FollowUpCard item={item} row={row} workspaceName={workspaceName} now={now} activity />
    </li>;
  }
  if (item.kind === 'decision') {
    return <li role="listitem" data-priority-entry={item.id} data-priority-session-id={item.session_id} className={`min-w-0 break-words text-sm ${showHeader ? 'border-t border-line pt-3' : ''}`}>
      {header(t('Decision'))}
      {item.headline && <MarkdownContent className="font-semibold" text={item.headline} />}
      {!item.historical && openCard?.summary && <MarkdownContent compact className="mt-1 line-clamp-2 text-muted" text={openCard.summary} />}
      <div className="mt-1 flex flex-wrap gap-3">
        {item.actions.open_in_notifications && item.decision_id && <button type="button" className="text-xs text-accent hover:underline" onClick={() => onOpenDecision(item.decision_id!)}>{t('Open in Notifications')}</button>}
        {go}
      </div>
    </li>;
  }
  if (item.kind === 'response') {
    return <li role="listitem" data-priority-entry={item.id} data-priority-session-id={item.session_id} className={`min-w-0 break-words text-sm ${showHeader ? 'border-t border-line pt-3' : ''}`}>
      {header(t('Your decision'))}
      {item.headline && <MarkdownContent compact className="font-semibold" text={item.headline} />}
      {item.response?.dismissed && <p>{t('Dismissed')}</p>}
      {item.response?.choice && <MarkdownContent compact text={item.response.choice} />}
      {item.response?.note && <MarkdownContent compact text={item.response.note} />}
      {go}
    </li>;
  }
  if (item.kind === 'failure') {
    const badge = item.failure_attention === 'unreachable' ? 'unreachable' : 'failed';
    const detail = item.headline || (!item.historical ? row.launch_error || row.activity || '' : '');
    return <li role="listitem" data-priority-entry={item.id} data-priority-session-id={item.session_id} data-priority-live-failure={!item.historical ? 'true' : undefined} className={`min-w-0 break-words text-sm ${showHeader ? 'border-t border-line pt-3' : ''}`}>
      {header(badgeLabel(badge), item.historical ? undefined : badge)}
      {detail && <MarkdownContent compact className={item.headline ? 'font-semibold' : 'line-clamp-3'} text={detail} />}
      {!detail && !item.historical && <p className="text-[13px] text-muted">
        {badge === 'failed' || row.has_error || row.launch_error
          ? t('This session failed and may need a retry.')
          : t('This session needs a person.')}
      </p>}
      {go}
    </li>;
  }
  if (item.kind === 'form' && item.form) {
    const prompt = item.form.message || item.headline || '';
    return <li role="listitem" data-priority-entry={item.id} data-priority-session-id={item.session_id} className={`min-w-0 break-words text-sm ${showHeader ? 'border-t border-line pt-3' : ''}`}>
      {header(t('Input request'))}
      {prompt && (item.historical ? <MarkdownContent compact className="font-semibold" text={prompt} /> : <>
        <div className="flex min-w-0 items-start gap-2">
          {!expanded && <MarkdownContent compact className="flex-1 line-clamp-2" text={prompt} />}
          <button
            type="button"
            onClick={() => setExpanded(value => !value)}
            aria-expanded={expanded}
            aria-label={expanded ? t('Hide form message') : t('Show form message')}
            className="inline-flex min-h-8 shrink-0 items-center rounded px-1 text-xs font-semibold text-accent"
          >
            {expanded ? t('Hide') : tc('show message', 'Read')}
          </button>
        </div>
        {expanded && <div className="mt-2 rounded-lg border border-line bg-bg p-3"><MarkdownContent compact text={prompt} /></div>}
      </>)}
      {go}
    </li>;
  }
  return <li role="listitem" data-priority-entry={item.id} data-priority-session-id={item.session_id} className={`min-w-0 break-words text-sm ${showHeader ? 'border-t border-line pt-3' : ''}`}>
    {header(t('Update'))}
    {item.headline && <MarkdownContent compact className="font-semibold" text={item.headline} />}
    {go}
  </li>;
}

export default function NotificationsView({ emptyAction }: NotificationsViewProps) {
  const workspaces = useSessionStore(state => state.meta?.workspaces);
  const sessionsById = useSessionStore(state => state.sessionsById);
  const decisionCards = useSessionStore(state => state.decisionCards);
  const image = useUiStore(state => state.route.name === 'priority' ? state.route.image : undefined);
  // A snapshot or delta can precede its separate decision card batch.
  const cardsCurrent = useSessionStore(state => state.auth === 'signed_in' && sameCursor(state.cursor, state.decisionCardsCursor));
  useEffect(() => {
    if (!image || !cardsCurrent) return;
    const ui = useUiStore.getState();
    if (ui.route.name !== 'priority' || ui.route.image !== image) return;
    const card = decisionCards.find(item => item.decision_id === image.decisionId);
    if (card?.status === 'open' && sessionsById[card.session_id]) {
      const artifact = card.artifacts?.find(item => item.artifact_id === image.artifactId);
      if (artifact && artifact.status !== 'failed') return;
    }
    ui.pushToast('info', t('This image is no longer available'));
    ui.setPendingDecisionId(null);
    ui.navigate({ name: 'priority' }, { replace: true });
  }, [image, cardsCurrent, decisionCards, sessionsById]);

  const priorityNotifications = useSessionStore(state => state.meta?.priority_notifications);
  const priorityActivity = useSessionStore(state => state.meta?.priority_activity);
  const liveLaunchFailures = useSessionStore(useShallow(priorityLaunchFailures));
  const pendingPriorityActions = useSessionStore(state => state.pendingPriorityActions);
  const skipped = useUiStore(state => state.skippedPriorityIds);
  const navigate = useUiStore(state => state.navigate);
  const tab = useUiStore(state => state.priorityTab);
  const setTab = useUiStore(state => state.setPriorityTab);
  const trackedActivity = useTrackedActivity();
  const entries = trackedActivity ?? priorityActivity?.items ?? [];
  const liveLaunchesById = useMemo(() => new Map(liveLaunchFailures.map(failure => [failure.id, failure])), [liveLaunchFailures]);
  const unlistedLaunchFailures = useMemo(() => liveLaunchFailures.filter(failure =>
    !entries.some(item => item.kind === 'launch' && item.launch?.launch_id === failure.id),
  ), [entries, liveLaunchFailures]);

  useEffect(() => {
    setActivityViewing(tab === 'activity', priorityActivity);
    return () => setActivityViewing(false);
  }, [tab, priorityActivity]);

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
  const continuedId = useRememberedScroll(rootRef, tab, navRef, tab === 'activity' ? entries : priorityNotifications?.items ?? []);

  const visibleItems = useMemo(() => visiblePriorityNotificationItems(priorityNotifications, pendingPriorityActions), [priorityNotifications, pendingPriorityActions]);
  const groups = useMemo(() => {
    const skippedRank = new Map(skipped.map((id, index) => [id, index]));
    const ready = visibleItems.filter(item => !skippedRank.has(item.id));
    const deferred = visibleItems.filter(item => skippedRank.has(item.id)).sort((a, b) => skippedRank.get(a.id)! - skippedRank.get(b.id)!);
    const result: DecisionGroup[] = [];
    const readyGroups = new Map<string, DecisionGroup>();
    for (const item of ready) {
      const row = sessionsById[item.session_id];
      if (!row) continue;
      let group = readyGroups.get(item.session_id);
      if (!group) {
        group = { key: item.session_id, row, items: [] };
        readyGroups.set(item.session_id, group);
        result.push(group);
      }
      group.items.push(item);
    }
    for (const item of deferred) {
      const row = sessionsById[item.session_id];
      if (row) result.push({ key: `${item.session_id}:deferred:${item.id}`, row, items: [item] });
    }
    return result;
  }, [visibleItems, skipped, sessionsById]);
  const orderedDecisions = useMemo(() => groups.flatMap(group => group.items), [groups]);
  const orderedDecisionKey = orderedDecisions.map(navigationId).join('\n');
  const loadedDecisionKey = useMemo(() => decisionCards.map(card => card.decision_id).join('\n'), [decisionCards]);
  const decisionCount = orderedDecisions.length;

  // Skip splits a session into separate sections. Choose one editor across
  // them, keeping the card the user picked even when a newer Answer arrives.
  const [replySelection, setReplySelection] = useState<Record<string, string | undefined>>({});
  const replyOwners = new Map<string, string>();
  for (const item of orderedDecisions) {
    if (item.kind !== 'follow_up' || !item.actions.quick_reply) continue;
    const target = priorityTargetSessionId(item);
    if (!replyOwners.has(target) || replySelection[target] === item.id) replyOwners.set(target, item.id);
  }

  const skip = (item: PriorityItem) => {
    const target = priorityTargetSessionId(item);
    setReplySelection(current => current[target] === item.id ? { ...current, [target]: undefined } : current);
    useUiStore.getState().skipPriority(item.id);
    const next = orderedDecisions.find(other => other.id !== item.id && !skipped.includes(other.id)) ??
      orderedDecisions.find(other => other.id !== item.id);
    if (next) {
      const id = navigationId(next);
      setActiveDecisionId(id);
      requestAnimationFrame(() => {
        const el = Array.from(rootRef.current?.querySelectorAll<HTMLElement>('[data-decision-id]') ?? []).find(el => el.dataset.decisionId === id);
        el?.scrollIntoView?.({ block: 'nearest' });
        el?.querySelector<HTMLElement>('article')?.focus();
      });
    }
  };

  const activeId = orderedDecisions.some(item => navigationId(item) === activeDecisionId)
    ? activeDecisionId
    : orderedDecisions[0] ? navigationId(orderedDecisions[0]) : null;
  const activeIndex = orderedDecisions.findIndex(item => navigationId(item) === activeId);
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
    const group = targetEl.closest('[data-decision-session-group]');
    const first = group?.querySelector('[data-decision-id]') === targetEl;
    const anchor = first && group ? group : targetEl;
    main.scrollTop += anchor.getBoundingClientRect().top - main.getBoundingClientRect().top - barHeight;
    targetEl.querySelector<HTMLElement>('article')?.focus({ preventScroll: true });
  }, []);
  const now = useServerNow();
  const workspaceNames = useMemo(() => {
    const names: Record<string, string> = {};
    for (const workspace of workspaces ?? []) names[workspace.id] = workspace.name;
    return names;
  }, [workspaces]);

  const stepDecision = useCallback((delta: -1 | 1) => {
    const main = rootRef.current?.closest('main');
    if (!main || orderedDecisions.length === 0) return;
    const target = orderedDecisions[Math.min(orderedDecisions.length - 1, Math.max(0, activeIndex + delta))];
    const targetEl = Array.from(main.querySelectorAll<HTMLElement>('[data-decision-id]')).find(el => el.dataset.decisionId === navigationId(target));
    if (!targetEl) return;
    claimActive(navigationId(target));
    scrollToDecision(main, targetEl);
  }, [activeIndex, claimActive, orderedDecisions, scrollToDecision]);

  useLayoutEffect(() => {
    if (tab !== 'notifications') return;
    const main = rootRef.current?.closest('main');
    if (!main) return;
    const cards = Array.from(main.querySelectorAll<HTMLElement>('[data-decision-id]'));
    if (pendingDecisionId) {
      const targetEl = cards.find(el => el.dataset.decisionId === pendingDecisionId);
      if (targetEl) {
        if (targetEl.querySelector('[data-priority-loading]')) return;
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
    const next = cards.find(inView)?.dataset.decisionId ?? (orderedDecisions[0] ? navigationId(orderedDecisions[0]) : null);
    if (next && next !== activeIdRef.current) setActive(next);
  }, [tab, orderedDecisionKey, loadedDecisionKey, pendingDecisionId, setActive, scrollToDecision, setPendingDecisionId]);

  usePendingDecisionInputGuard(tab === 'notifications');

  useEffect(() => {
    if (tab !== 'notifications') return;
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
    if (tab !== 'notifications') return;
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
  const activitySinceViewed = useActivitySinceViewed();
  const activityLabel = tf('Activity (%d)', activitySinceViewed);
  const decisionsLabel = tf('Notifications (%d)', decisionCount);
  const openDecision = (decisionId: string) => {
    setPendingDecisionId(decisionId);
    setTab('notifications');
  };

  return (
    <div ref={rootRef} className="mx-auto flex w-full max-w-3xl min-w-0 flex-col gap-4 p-4 pb-8">
      <header className="flex min-w-0 flex-col gap-3">
        <div className="flex min-w-0 flex-wrap items-start justify-between gap-2">
          <h1 className="text-xl font-semibold text-fg">{t('Priority')}</h1>
          <button type="button" onClick={() => void setOperatorAway(!away)} disabled={afkPending !== null} aria-pressed={away}
            title={away ? t('End AFK: questions go to you again.') : tf('Go AFK: %s', afkExplanation())}
            className={`min-h-11 rounded-lg border px-4 text-sm font-semibold disabled:opacity-60 ${away ? 'border-warn/60 bg-warn/15 text-warn' : 'border-line bg-raised text-fg'}`}>
            {afkPending === true ? t('Going AFK…') : afkPending === false ? t('Ending AFK…') : away ? t('End AFK') : t('Go AFK')}
          </button>
        </div>
        {away && <p role="status" className="rounded-lg border border-warn/40 bg-warn/10 px-3 py-2 text-[13px] text-fg">{t('Operator away is on. New questions are skipped once so the agent can keep moving; they still wait here for you.')}</p>}
        {afkError && <p role="alert" className="rounded-lg border border-danger/40 bg-danger/10 px-3 py-2 text-[13px] text-danger">{afkError.message}</p>}
        <PushBanner />
      </header>

      <div ref={navRef} data-priority-controls className="sticky top-0 z-20 flex min-w-0 flex-col gap-2 border-b border-line bg-surface py-2">
        <div role="tablist" aria-label={t('Priority views')} className="flex min-w-0 flex-wrap items-center gap-2">
          {([['activity', activityLabel], ['notifications', decisionsLabel]] as [PriorityTab, string][]).map(([value, label]) => (
            <button key={value} type="button" role="tab" aria-selected={tab === value} onClick={() => setTab(value)}
              className={`min-h-10 rounded-full border px-4 text-sm font-medium ${tab === value ? 'border-accent bg-accent/15 text-accent' : 'border-line bg-raised text-fg'}`}>{label}</button>
          ))}
          {tab === 'activity' && <span data-priority-continuation aria-hidden="true" className="min-w-24 flex-1 truncate text-right text-xs font-semibold text-muted">{continuedId && <ClippedSessionTitle row={sessionsById[continuedId]} />}</span>}
        </div>
        {tab === 'notifications' && decisionCount > 0 && <div role="navigation" aria-label={t('Notification navigation')} className="flex flex-wrap items-center justify-between gap-2">
          <button type="button" onClick={() => stepDecision(-1)} disabled={orderedDecisions.length <= 1 || activeIndex <= 0} className="min-h-10 rounded-lg border border-line px-3 text-sm font-medium disabled:opacity-50">{t('‹ Previous')}</button>
          <span className="text-sm text-muted" aria-live="polite">{activeIndex + 1} / {orderedDecisions.length}</span>
          <button type="button" onClick={() => stepDecision(1)} disabled={orderedDecisions.length <= 1 || activeIndex >= orderedDecisions.length - 1} className="min-h-10 rounded-lg border border-line px-3 text-sm font-medium disabled:opacity-50">{t('Next ›')}</button>
        </div>}
      </div>

      {entries.length === 0 && decisionCount === 0 && unlistedLaunchFailures.length === 0 ? (
        <section className="flex flex-col items-center gap-3 rounded-2xl border border-line bg-surface px-6 py-10 text-center">
          <CheckCircle2 className="size-9 text-ok" aria-hidden />
          <h2 className="text-lg font-semibold text-fg">{t('All caught up')}</h2>
          <p className="max-w-sm text-sm text-muted">{t('Nothing is waiting for you. Start a new session or check on a workspace.')}</p>
          <button type="button" onClick={() => emptyAction ? emptyAction.onClick() : navigate({ name: 'workspace' })} className="min-h-11 rounded-lg bg-accent px-5 text-sm font-semibold text-accent-fg">{emptyAction?.label ?? t('Open Workspaces')}</button>
        </section>
      ) : tab === 'notifications' ? (
        <div role="tabpanel" aria-label={t('Notifications')} className="flex min-w-0 flex-col gap-4">
          {decisionCount === 0 ? <section className="flex flex-col items-center gap-3 rounded-2xl border border-line bg-surface px-6 py-10 text-center">
            <h2 className="text-lg font-semibold text-fg">{t('No notifications waiting')}</h2>
            <button type="button" onClick={() => setTab('activity')} className="min-h-11 rounded-lg bg-accent px-5 text-sm font-semibold text-accent-fg">{activityLabel}</button>
          </section> : groups.map(group => {
            const { row } = group;
            const workspaceName = row.workspace_id ? workspaceNames[row.workspace_id] : undefined;
            const suspended = group.items.some(item => item.kind === 'elicitation' || item.kind === 'native') && openRouteFor(row) === 'resume';
            return <section key={group.key} data-decision-session-group={row.id} className="flex min-w-0 flex-col gap-3">
              <header className="flex min-w-0 flex-wrap items-center gap-2 text-sm">
                <h2 className="min-w-0 truncate font-semibold text-fg"><ClippedSessionTitle row={row} /></h2>
                {workspaceName && <span className="text-muted">{workspaceName}</span>}
                <span className="rounded-full border border-line px-2 py-0.5 text-xs text-muted">{tn(group.items.length, '%d notification', '%d notifications', group.items.length)}</span>
                <span className="text-xs text-muted">{decisionSessionStatusLabel(row, suspended, t('Suspended'))}</span>
                <button type="button" onClick={() => {
                  for (const item of group.items) acknowledgeWorkOnOpen(item);
                  navigate(suspended && row.workspace_id ? { name: 'resume', workspaceId: row.workspace_id, sessionId: row.id, from: 'priority' } : { name: 'conversation', sessionId: row.id, from: 'priority' });
                }} className="ml-auto min-h-10 rounded-lg border border-line px-3 text-sm font-medium">{suspended ? resumeRouteLabel(row) : t('Open Session ↗')}</button>
              </header>
              <ul role="list" className="flex min-w-0 flex-col gap-3">
                {group.items.map(item => {
                  const id = navigationId(item);
                  const shared = {
                    role: 'listitem' as const,
                    'data-priority-entry': item.id,
                    'data-decision-id': id,
                    onClickCapture: () => claimActive(id),
                    onFocusCapture: () => claimActive(id),
                  };
                  if (item.kind === 'decision') {
                    const card = decisionCards.find(card => card.decision_id === item.decision_id);
                    return <li key={item.id} {...shared}>{card ? <DecisionCardItem card={card} row={row} workspaceName={workspaceName} now={now} active={id === activeId} onSkip={item.actions.skip ? () => skip(item) : undefined} /> : <ActionCardShell active={id === activeId} data-priority-loading="decision">
                      <div className="flex gap-2 text-xs text-muted"><ActionCardBadge tone="accent">{t('Decision')}</ActionCardBadge><span>{sessionTitle(row)}</span></div>
                      <p role="status" className="mt-3 text-sm text-muted">{t('Loading decision…')}</p>
                    </ActionCardShell>}</li>;
                  }
                  if (item.kind === 'elicitation' && item.form) {
                    const holder = priorityTargetSessionId(item);
                    const notificationCard: NotificationCard = {
                      badge: 'needs_input', entries: [], dismissal: null, holder, has_decision_form: true,
                      form: { source: 'elicitation', request_id: item.form.request_id, raised_at_ms: item.form.raised_at_ms, message: item.form.message },
                    };
                    const formRow = { ...row, form_holder: holder, notification_card: notificationCard };
                    return <li key={item.id} {...shared}><InlineElicitationCard row={formRow} workspaceName={workspaceName} now={now} active={id === activeId} onSkip={item.actions.skip ? () => skip(item) : undefined} /></li>;
                  }
                  const target = priorityTargetSessionId(item);
                  const reply = item.kind === 'follow_up' ? {
                    selected: replyOwners.get(target) === item.id,
                    select: () => {
                      setReplySelection(current => current[target] === item.id ? current : { ...current, [target]: item.id });
                    },
                  } : undefined;
                  return <li key={item.id} {...shared}><FollowUpCard item={item} row={row} workspaceName={workspaceName} now={now} active={id === activeId} onSkip={() => skip(item)} reply={reply} /></li>;
                })}
              </ul>
            </section>;
          })}
        </div>
      ) : (
        <div role="tabpanel" aria-label={t('Activity')} className="flex min-w-0 flex-col gap-3">
          {entries.length === 0 && unlistedLaunchFailures.length === 0 ? <section className="flex flex-col items-center gap-3 rounded-2xl border border-line bg-surface px-6 py-10 text-center">
            <CheckCircle2 className="size-9 text-ok" aria-hidden />
            <h2 className="text-lg font-semibold text-fg">{t('All caught up')}</h2>
            <button type="button" onClick={() => setTab('notifications')} className="min-h-11 rounded-lg bg-accent px-5 text-sm font-semibold text-accent-fg">{decisionsLabel}</button>
          </section> : <>
            {unlistedLaunchFailures.map(failure => <LaunchFailureAlert key={failure.id} failure={failure} rows={sessionsById} from="priority" />)}
            {entries.length > 0 && <ul role="list" data-priority-entry-list className="flex min-w-0 flex-col gap-1">
              {entries.map((item, index) => {
                const row = sessionsById[item.session_id];
                const openCard = item.kind === 'decision' && !item.historical
                  ? decisionCards.find(card => card.decision_id === item.decision_id)
                  : undefined;
                return <ActivityItem key={item.id} item={item} row={row} previous={entries[index - 1]} workspaceName={row?.workspace_id ? workspaceNames[row.workspace_id] : undefined} now={now} onOpenDecision={openDecision} liveLaunch={item.launch ? liveLaunchesById.get(item.launch.launch_id) : undefined} openCard={openCard} />;
              })}
            </ul>}
          </>}
        </div>
      )}
    </div>
  );
}
