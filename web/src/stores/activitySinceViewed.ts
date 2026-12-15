import { create } from 'zustand';
import {
  failureActivityId,
  filterAcceptedActivity,
  isFailedSession,
  notificationsIgnored,
  projectActivity,
  retainActivity,
  sessionTimestamp,
  type ActivityEntry,
  type ActivityFailureEpisode,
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

/** Current retained Activity in chronological order. */
export function getPriorityActivityEntries(): readonly ActivityEntry[] {
  const tracked = useActivityState.getState().entries;
  if (tracked) return tracked;
  const state = useSessionStore.getState();
  const failures = visibleLaunchFailures(state.meta?.launch_failures, state.dismissedLaunchFailureIds);
  const published = projectActivity(Object.values(state.sessionsById), state.decisionCards, failures);
  return filterAcceptedActivity(retainActivity(published, new Set()).entries, state.acceptedDismissals);
}

/** Called by the displayed Activity view, including when it unmounts. */
export function setActivityViewing(value: boolean): void {
  viewing = value;
  refresh?.();
}

/** Own the feed, its discarded IDs, and the identities last viewed here. */
export function installActivitySinceViewed(): () => void {
  let seen = new Set<string>();
  let discarded = new Set<string>();
  let episodes = new Map<string, ActivityFailureEpisode>();
  let nextOccurrence = 0;
  let initialized = false;
  const update = () => {
    const session = useSessionStore.getState();
    if (session.auth === 'signed_out') {
      seen = new Set();
      discarded = new Set();
      episodes = new Map();
      nextOccurrence = 0;
      initialized = false;
      useActivityState.setState({ count: 0, entries: null });
      return;
    }
    if (!session.meta) {
      useActivityState.setState({ count: 0, entries: null });
      return;
    }
    const rows = Object.values(session.sessionsById);
    const next = new Map<string, ActivityFailureEpisode>();
    for (const row of rows) {
      if (!isFailedSession(row) || notificationsIgnored(row)) continue;
      const dismissal = row.notification_dismissal;
      const generation = dismissal && 'failure' in dismissal ? dismissal.failure.generation : undefined;
      const previous = episodes.get(row.id);
      if (previous && previous.attention === row.attention && previous.generation === generation) {
        next.set(row.id, previous);
      } else {
        const occurrence = initialized ? ++nextOccurrence : 0;
        next.set(row.id, {
          id: failureActivityId(row, occurrence), attention: row.attention, generation,
          timestampMs: sessionTimestamp(row),
        });
      }
    }
    initialized = true;
    episodes = next;
    const failures = visibleLaunchFailures(session.meta.launch_failures, session.dismissedLaunchFailureIds);
    const published = projectActivity(rows, session.decisionCards, failures, episodes);
    const retained = retainActivity(published, discarded);
    discarded = retained.discarded;
    const entries = filterAcceptedActivity(retained.entries, session.acceptedDismissals);
    const ids = new Set(entries.map(entry => entry.id));
    if (viewing && document.visibilityState === 'visible') seen = ids;
    let count = 0;
    for (const id of ids) if (!seen.has(id)) count++;
    useActivityState.setState({ count, entries });
  };
  refresh = update;
  const offSessions = useSessionStore.subscribe((state, previous) => {
    if (state.meta !== previous.meta || state.auth !== previous.auth ||
        state.sessionsById !== previous.sessionsById || state.decisionCards !== previous.decisionCards ||
        state.dismissedLaunchFailureIds !== previous.dismissedLaunchFailureIds ||
        state.acceptedDismissals !== previous.acceptedDismissals) update();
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
