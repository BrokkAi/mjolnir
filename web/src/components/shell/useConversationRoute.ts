import { useEffect } from 'react';
import { useRetainedSessionDetail } from '../../stores/useSessionStore';
import { useTranscriptStore } from '../../stores/useTranscriptStore';
import { useUiStore } from '../../stores/useUiStore';

/**
 * The one owner of "which conversation is open". While the route names a
 * conversation, the transcript cache follows it (cached rows show at once and
 * a request goes out only if the cache is behind), and a summary, absent, or
 * stale detail row gets fetched and pinned in place. Views read; they do not
 * open or close conversations.
 */
export function useConversationRoute(): void {
  const route = useUiStore(state => state.route);
  const sessionId = route.name === 'conversation' ? route.sessionId : null;

  useRetainedSessionDetail(sessionId, error => console.warn('Could not load session detail', error));

  useEffect(() => {
    if (!sessionId) return;
    void useTranscriptStore.getState().openConversation(sessionId);
    return () => useTranscriptStore.getState().closeConversation();
  }, [sessionId]);
}
