import { t, tf } from '../l10n';
import { useUiStore } from '../stores/useUiStore';

/** Copies a session id to the clipboard and reports the outcome in a toast. */
export async function copySessionId(sessionId: string): Promise<void> {
  const { pushToast } = useUiStore.getState();
  try {
    if (!navigator.clipboard) throw new Error(t('the clipboard is not available in this browser context'));
    await navigator.clipboard.writeText(sessionId);
    pushToast('success', t('Session ID copied'));
  } catch (error) {
    pushToast('error', tf('Could not copy session ID %s: %s', sessionId, error instanceof Error ? error.message : String(error)));
  }
}
