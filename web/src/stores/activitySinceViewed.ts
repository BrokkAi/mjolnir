import { create } from 'zustand';
import { activityEntries } from '../features/notifications/notificationsLogic';
import { visibleLaunchFailures } from './selectors';
import { useSessionStore } from './useSessionStore';

const useActivityCount = create<{ count: number }>(() => ({ count: 0 }));
let viewing = false;
let refresh: (() => void) | null = null;

/** Number of retained Activity events this client has not viewed. */
export function useActivitySinceViewed(): number {
  return useActivityCount(state => state.count);
}

/** Called by the displayed Activity view, including when it unmounts. */
export function setActivityViewing(value: boolean): void {
  viewing = value;
  refresh?.();
}

/** Track identities, not timestamps: events can arrive late or share a timestamp. */
export function installActivitySinceViewed(): () => void {
  let seen = new Set<string>();
  const update = () => {
    const session = useSessionStore.getState();
    if (!session.meta) {
      if (session.auth === 'signed_out') seen = new Set();
      if (useActivityCount.getState().count !== 0) useActivityCount.setState({ count: 0 });
      return;
    }
    const failures = visibleLaunchFailures(session.meta.launch_failures, session.dismissedLaunchFailureIds);
    const entries = activityEntries(Object.values(session.sessionsById), session.decisionCards, failures);
    const ids = new Set(entries.map(entry => entry.id));
    if (viewing && document.visibilityState === 'visible') seen = ids;
    let count = 0;
    for (const id of ids) if (!seen.has(id)) count++;
    if (useActivityCount.getState().count !== count) useActivityCount.setState({ count });
  };
  refresh = update;
  const offSessions = useSessionStore.subscribe((state, previous) => {
    if (state.meta !== previous.meta || state.auth !== previous.auth ||
        state.sessionsById !== previous.sessionsById || state.decisionCards !== previous.decisionCards ||
        state.dismissedLaunchFailureIds !== previous.dismissedLaunchFailureIds) update();
  });
  document.addEventListener('visibilitychange', update);
  update();
  return () => {
    offSessions();
    document.removeEventListener('visibilitychange', update);
    refresh = null;
    useActivityCount.setState({ count: 0 });
  };
}
