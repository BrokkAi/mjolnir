import type { PriorityActivity, PriorityItem } from '../api/types';
import { activityReader } from './activityFeed';
import { create } from 'zustand';
import { useSessionStore } from './useSessionStore';

const useActivityState = create<{ count: number; entries: PriorityItem[] | null }>(() => ({ count: 0, entries: null }));
let viewing = false;
let rendered: PriorityActivity | undefined;
let refresh: (() => void) | null = null;

/** Number of retained Activity events this client has not viewed. */
export function useActivitySinceViewed(): number {
  return useActivityState(state => state.count);
}

/** Shared feed, or null when no dashboard tracker is installed. */
export function useTrackedActivity(): PriorityItem[] | null {
  return useActivityState(state => state.entries);
}

/** Current retained Activity in server order. */
export function getPriorityActivityEntries(): readonly PriorityItem[] {
  const tracked = useActivityState.getState().entries;
  return tracked ?? useSessionStore.getState().meta?.priority_activity?.items ?? [];
}

/** Called by the displayed Activity view, including when it unmounts. */
export function setActivityViewing(value: boolean, activity?: PriorityActivity): void {
  rendered = activity;
  viewing = value;
  refresh?.();
}

/** Own the daemon feed and the launch identities last viewed in this browser. */
export function installActivitySinceViewed(): () => void {
  const reader = activityReader(() => update());
  const covered = () => Boolean(document.querySelector('[role="dialog"], dialog[open], [aria-modal="true"]'));
  let obscured = covered();
  const update = () => {
    if (viewing) obscured = covered();
    const session = useSessionStore.getState();
    if (session.auth === 'signed_out') {
      reader.reset();
      useActivityState.setState({ count: 0, entries: null });
      return;
    }
    const activity = session.meta?.priority_activity;
    if (!activity) {
      useActivityState.setState({ count: 0, entries: null });
      return;
    }
    useActivityState.setState(reader.project(session, activity,
      viewing && rendered === activity && document.visibilityState === 'visible' && !obscured));
  };
  const observer = new MutationObserver(() => {
    if (!viewing || obscured === covered()) return;
    update();
  });
  observer.observe(document.body, { childList: true, subtree: true, attributes: true, attributeFilter: ['open', 'aria-modal'] });
  refresh = update;
  const offSessions = useSessionStore.subscribe((state, previous) => {
    if (state.meta !== previous.meta || state.auth !== previous.auth) update();
  });
  document.addEventListener('visibilitychange', update);
  update();
  return () => {
    reader.reset();
    observer.disconnect();
    offSessions();
    document.removeEventListener('visibilitychange', update);
    refresh = null;
    useActivityState.setState({ count: 0, entries: null });
  };
}
