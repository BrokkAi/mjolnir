import { useMemo } from 'react';
import type { ViewerLaunchFailure } from '../../api/types';
import { visibleLaunchFailures } from '../../stores/selectors';
import { useSessionStore } from '../../stores/useSessionStore';

export function useAttentionCount(): number {
  return useSessionStore(state => state.attentionCount);
}

export function useStartupAttention(): boolean {
  return useSessionStore(state => state.hasStartupAttention);
}

export function useVisibleLaunchFailures(): ViewerLaunchFailure[] {
  const failures = useSessionStore(state => state.meta?.launch_failures);
  const dismissed = useSessionStore(state => state.dismissedLaunchFailureIds);
  return useMemo(() => visibleLaunchFailures(failures, dismissed), [failures, dismissed]);
}
