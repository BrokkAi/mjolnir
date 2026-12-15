import { create } from 'zustand';
import {
  activityDecisionId,
  fallbackActivityId,
  filterAcceptedActivity,
  isAcceptedActivity,
  hasFallbackActivity,
  notificationsIgnored,
  projectActivity,
  retainActivity,
  visibleDecisionCards,
  workCompleteEntryId,
  type ActivityEntry,
  type ActivityQueue,
  type ActivityFallbackEpisode,
} from '../features/notifications/notificationsLogic';
import { visibleLaunchFailures } from './selectors';
import { useSessionStore } from './useSessionStore';

const useActivityState = create<{ count: number; entries: ActivityEntry[] | null }>(() => ({ count: 0, entries: null }));
let viewing = false;
let refresh: (() => void) | null = null;

/** Number of retained Activity events this client has not viewed. */
export function useActivitySinceViewed(): number {
  return useActivityState(state => state.count);
}

/** Shared feed, or null when no dashboard tracker is installed. */
export function useTrackedActivity(): ActivityEntry[] | null {
  return useActivityState(state => state.entries);
}

/** Current retained Activity in observed FIFO order. */
export function getPriorityActivityEntries(): readonly ActivityEntry[] {
  const tracked = useActivityState.getState().entries;
  if (tracked) return tracked;
  const state = useSessionStore.getState();
  const failures = visibleLaunchFailures(state.meta?.launch_failures, state.dismissedLaunchFailureIds);
  const published = projectActivity(Object.values(state.sessionsById), state.decisionCards, failures);
  return retainActivity(filterAcceptedActivity(published, state.acceptedDismissals, state.acceptedWorkCompleteDismissals)).entries;
}

/** Called by the displayed Activity view, including when it unmounts. */
export function setActivityViewing(value: boolean): void {
  viewing = value;
  refresh?.();
}

/** Own the feed, its discarded IDs, and the identities last viewed here. */
export function installActivitySinceViewed(): () => void {
  let seen = new Set<string>();
  let queue: ActivityQueue | undefined;
  let episodes = new Map<string, ActivityFallbackEpisode>();
  let nextOccurrence = 0;
  let mutedSessions = new Set<string>();
  const update = () => {
    const session = useSessionStore.getState();
    if (session.auth === 'signed_out') {
      seen = new Set();
      queue = undefined;
      episodes = new Map();
      nextOccurrence = 0;
      mutedSessions = new Set();
      useActivityState.setState({ count: 0, entries: null });
      return;
    }
    if (!session.meta) {
      useActivityState.setState({ count: 0, entries: null });
      return;
    }
    const rows = Object.values(session.sessionsById);
    const rowById = new Map(rows.map(row => [row.id, row]));
    const decisionSessions = new Set(visibleDecisionCards(session.decisionCards, rowById).map(card => card.session_id));
    const next = new Map<string, ActivityFallbackEpisode>();
    const hiddenFallbackIds = new Set<string>();
    for (const row of rows) {
      const hasDecision = decisionSessions.has(row.id);
      const dismissal = row.notification_dismissal;
      const generation = dismissal && 'failure' in dismissal ? dismissal.failure.generation : undefined;
      const previous = episodes.get(row.id);
      if (!hasFallbackActivity(row, hasDecision)) {
        // Keep an already-tracked cardless needs_input identity while an open
        // decision temporarily hides it so clearing the decision does not mint
        // a brand-new unread occurrence for the same question.
        if (hasDecision && hasFallbackActivity(row, false) &&
            previous && previous.attention === row.attention && previous.generation === generation) {
          next.set(row.id, previous);
          hiddenFallbackIds.add(previous.id);
        }
        continue;
      }
      if (previous && previous.attention === row.attention && previous.generation === generation) {
        next.set(row.id, previous);
      } else {
        const occurrence = queue ? ++nextOccurrence : 0;
        next.set(row.id, {
          id: fallbackActivityId(row, occurrence), attention: row.attention, generation,
        });
      }
    }
    episodes = next;
    const failures = visibleLaunchFailures(session.meta.launch_failures, session.dismissedLaunchFailureIds);
    const published = projectActivity(rows, session.decisionCards, failures, episodes);
    const unmuted = new Set(rows.filter(row => !notificationsIgnored(row) && mutedSessions.has(row.id)).map(row => row.id));
    mutedSessions = new Set(rows.filter(notificationsIgnored).map(row => row.id));
    const hiddenIds = new Set(session.decisionCards.filter(card =>
      card.status === 'open' && card.kind !== 'review_checkin' && card.hidden_in_priority === true,
    ).map(card => activityDecisionId(card.decision_id)));
    const suppress = new Set<string>();
    if (unmuted.size > 0) {
      for (const entry of published) {
        if (entry.sessionId && unmuted.has(entry.sessionId) &&
            !(entry.kind === 'decision' && entry.card.kind === 'review_checkin')) suppress.add(entry.id);
      }
      // Decision cards can be unhidden in a later frame than their session.
      for (const card of session.decisionCards) {
        if (unmuted.has(card.session_id) && card.status === 'open' && card.kind !== 'review_checkin') {
          suppress.add(activityDecisionId(card.decision_id));
        }
      }
    }
    for (const row of rows) {
      const hidden = episodes.get(row.id);
      if (hidden && hiddenFallbackIds.has(hidden.id)) {
        hiddenIds.add(hidden.id);
        if (unmuted.has(row.id)) suppress.add(hidden.id);
      }
      const work = row.verdict?.work_complete;
      if (!work) continue;
      const id = workCompleteEntryId(row.id, work.episode_id);
      hiddenIds.add(id);
      if (unmuted.has(row.id)) suppress.add(id);
    }
    const eligible: ActivityEntry[] = [];
    for (const entry of published) {
      if (isAcceptedActivity(entry, session.acceptedDismissals, session.acceptedWorkCompleteDismissals)) hiddenIds.add(entry.id);
      else eligible.push(entry);
    }
    queue = retainActivity(eligible, queue, hiddenIds, suppress);
    const entries = queue.entries;
    const ids = new Set(entries.map(entry => entry.id));
    if (viewing && document.visibilityState === 'visible') {
      const nextSeen = new Set(ids);
      for (const id of seen) if (hiddenIds.has(id)) nextSeen.add(id);
      seen = nextSeen;
    }
    let count = 0;
    for (const id of ids) if (!seen.has(id)) count++;
    useActivityState.setState({ count, entries });
  };
  refresh = update;
  const offSessions = useSessionStore.subscribe((state, previous) => {
    if (state.meta !== previous.meta || state.auth !== previous.auth ||
        state.sessionsById !== previous.sessionsById || state.decisionCards !== previous.decisionCards ||
        state.dismissedLaunchFailureIds !== previous.dismissedLaunchFailureIds ||
        state.acceptedDismissals !== previous.acceptedDismissals ||
        state.acceptedWorkCompleteDismissals !== previous.acceptedWorkCompleteDismissals) update();
  });
  document.addEventListener('visibilitychange', update);
  update();
  return () => {
    offSessions();
    document.removeEventListener('visibilitychange', update);
    refresh = null;
    useActivityState.setState({ count: 0, entries: null });
  };
}
