import type { DecisionCard } from '../../api/types';
import { useSessionStore } from '../../stores/useSessionStore';
import { useUiStore } from '../../stores/useUiStore';

type Answer = { kind: 'option'; option_id: string } | { kind: 'note'; note: string } | { kind: 'dismiss' };

/**
 * Run one request for a decision and return why it failed. Native actions and
 * mounted cards compete for the same pending slot: it is taken synchronously,
 * so a remount or a second surface cannot submit twice, and an answered
 * decision keeps it until its card leaves the list. A request that no
 * longer holds the slot (the viewer signed out) settles nothing and returns null.
 * `onFailed` runs in the same step as that check, so a sign-out cannot come between.
 */
export async function runDecisionRequest(
  id: string,
  request: () => Promise<unknown>,
  onAccepted: () => void,
  onFailed?: (message: string) => void,
): Promise<string | null> {
  const ui = useUiStore.getState();
  if (ui.decisionDrafts[id]?.pending) return null;
  const flight = Symbol(id);
  const owned = () => useUiStore.getState().decisionDrafts[id]?.pending === flight;
  ui.setDecisionDraft(id, { pending: flight, error: null });
  try {
    await request();
  } catch (error) {
    if (!owned()) return null;
    const message = error instanceof Error ? error.message : String(error);
    ui.setDecisionDraft(id, { pending: null, error: message });
    onFailed?.(message);
    return message;
  }
  if (owned()) onAccepted();
  return null;
}

export async function submitDecision(
  card: DecisionCard,
  answer: Answer,
  dispatch = useSessionStore.getState().dispatchAction,
  onFailed?: (message: string) => void,
): Promise<string | null> {
  if (answer.kind === 'dismiss' && card.kind === 'review_checkin') return null;
  const id = card.decision_id;
  return runDecisionRequest(id,
    () => dispatch({ action: 'respond-decision', session_id: card.session_id, decision_id: id, ...answer }),
    () => {
      const ui = useUiStore.getState();
      ui.setDecisionDraft(id, { pending: 'answered' });
      // The card may have left the list before this response arrived.
      ui.retireAnsweredDecisions(useSessionStore.getState().decisionCards);
    },
    onFailed);
}
