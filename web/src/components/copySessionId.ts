import { useUiStore } from '../stores/useUiStore';

/** Copies a session id to the clipboard and reports the outcome in a toast. */
export async function copySessionId(sessionId: string): Promise<void> {
  const { pushToast } = useUiStore.getState();
  try {
    if (!navigator.clipboard) throw new Error('the clipboard is not available in this browser context');
    await navigator.clipboard.writeText(sessionId);
    pushToast('success', 'Session ID copied');
  } catch (error) {
    pushToast('error', `Could not copy session ID ${sessionId}: ${error instanceof Error ? error.message : String(error)}`);
  }
}
