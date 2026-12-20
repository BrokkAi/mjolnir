import { useMemo } from 'react';
import { decisionInbox } from './decisionInbox';
import { useSessionStore } from '@/stores/useSessionStore';

export function useDecisionInbox() {
  const rows = useSessionStore(state => state.sessionsById);
  const decisions = useSessionStore(state => state.meta?.priority_notifications);
  const pending = useSessionStore(state => state.pendingPriorityActions);
  return useMemo(() => decisionInbox(decisions, rows, pending), [decisions, rows, pending]);
}
