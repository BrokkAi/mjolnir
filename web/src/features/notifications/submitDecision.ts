import type { DecisionCard } from '../../api/types';
import { useSessionStore } from '../../stores/useSessionStore';
import { useUiStore } from '../../stores/useUiStore';

type Answer = { kind: 'option'; option_id: string } | { kind: 'note'; note: string } | { kind: 'dismiss' };

// Both native actions and mounted cards compete for the same pending slot.
// Capture it synchronously so a remount or a second surface cannot submit twice.
export async function submitDecision(
  card: DecisionCard,
  answer: Answer,
  dispatch = useSessionStore.getState().dispatchAction,
): Promise<string | null> {
  const ui = useUiStore.getState();
  const id = card.decision_id;
  if (ui.decisionDrafts[id]?.pending || card.suspended || (answer.kind === 'dismiss' && card.kind === 'review_checkin')) return null;
  ui.setDecisionDraft(id, { pending: true, error: null });
  try {
    await dispatch({ action: 'respond-decision', session_id: card.session_id, decision_id: id, ...answer });
    ui.clearDecisionDraft(id);
    return null;
  } catch (error) {
    const message = error instanceof Error ? error.message : String(error);
    ui.setDecisionDraft(id, { pending: false, error: message });
    return message;
  }
}
