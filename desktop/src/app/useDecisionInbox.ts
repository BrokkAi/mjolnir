import { useMemo } from 'react';
import { decisionInbox } from './decisionInbox';
import { useSessionStore } from '@/stores/useSessionStore';
import { useUiStore } from '@/stores/useUiStore';

export function useDecisionInbox() {
  const rows = useSessionStore(state => state.sessionsById);
  const cards = useSessionStore(state => state.decisionCards);
  const acceptedWork = useSessionStore(state => state.acceptedWorkCompleteDismissals);
  const skipped = useUiStore(state => state.skippedDecisionKeys);
  return useMemo(() => decisionInbox(rows, cards, acceptedWork, skipped), [rows, cards, acceptedWork, skipped]);
}
