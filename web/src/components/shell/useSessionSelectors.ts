import { useSessionStore } from '../../stores/useSessionStore';

export function useAttentionCount(): number {
  return useSessionStore(state => state.attentionCount);
}
