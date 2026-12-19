import { useActivitySinceViewed } from '../../stores/activitySinceViewed';
import { ArrowLeft, Menu } from 'lucide-react';
import { t, tf } from '../../l10n';
import { useSessionStore, selectConnection, selectSessionRow, type ConnectionState } from '../../stores/useSessionStore';
import { effectiveRoute } from '../../stores/selectors';
import { isTopLevelRoute, useUiStore } from '../../stores/useUiStore';
import { AttentionBadge } from './NavContent';
import { parentRoute, routeTitle } from './routeMeta';
import { useStartupAttention } from './useSessionSelectors';

/** Target element for per-view header actions; see `HeaderActions`. */
export const HEADER_ACTIONS_ID = 'mj-header-actions';

const DOT: Record<string, string> = {
  live: 'bg-ok',
  connecting: 'bg-warn',
  reconnecting: 'bg-warn',
  upgrading: 'bg-warn',
  paused: 'bg-muted',
  offline: 'bg-danger',
  idle: 'bg-muted',
};

/** What the connection dot says to a screen reader. */
function connectionLabel(connection: ConnectionState): string {
  switch (connection) {
    case 'live':
      return t('Connection live');
    case 'connecting':
      return t('Connection connecting');
    case 'reconnecting':
      return t('Connection reconnecting');
    case 'upgrading':
      return t('Connection upgrading');
    case 'paused':
      return t('Connection paused');
    case 'offline':
      return t('Connection offline');
    case 'idle':
      return t('Connection idle');
  }
}

/** 52px bar plus the top safe-area inset. Shown below 768px. */
export function MobileHeader() {
  const route = useUiStore(state => state.route);
  const implicit = useUiStore(state => state.implicitRoute);
  const remembered = useUiStore(state => state.selectedWorkspaceId);
  const workspaces = useSessionStore(state => state.meta?.workspaces);
  const validRemembered = workspaces?.some(workspace => workspace.id === remembered) ? remembered : null;
  const navigate = useUiStore(state => state.navigate);
  const setDrawerOpen = useUiStore(state => state.setDrawerOpen);
  const activeId = route.name === 'conversation' ? route.sessionId : ('subagentParentId' in route ? route.subagentParentId : undefined);
  const active = useSessionStore(state => activeId ? selectSessionRow(state, activeId) : undefined);
  const parent = useSessionStore(state => active?.subagent_parent_id ? selectSessionRow(state, active.subagent_parent_id) : undefined);
  const connection = useSessionStore(selectConnection);
  const startupAttention = useStartupAttention();
  const activityCount = useActivitySinceViewed();
  const shown = effectiveRoute(route, implicit, startupAttention, validRemembered);
  const rowById = (id: string) => id === active?.id ? active : id === parent?.id ? parent : undefined;
  const top = isTopLevelRoute(shown);

  return (
    <header className="shrink-0 border-b border-line bg-surface pt-safe pl-safe pr-safe">
      <div className="flex h-[52px] items-center gap-1 px-1.5">
        {top ? (
          <button
            type="button"
            aria-label={t('Open menu')}
            onClick={() => setDrawerOpen(true)}
            className="grid size-11 place-items-center rounded-lg text-fg active:bg-raised"
          >
            <Menu className="size-5" aria-hidden />
          </button>
        ) : (
          <button
            type="button"
            aria-label={t('Back')}
            onClick={() => navigate(parentRoute(shown, rowById))}
            className="grid size-11 place-items-center rounded-lg text-fg active:bg-raised"
          >
            <ArrowLeft className="size-5" aria-hidden />
          </button>
        )}
        <h1 className="min-w-0 flex-1 truncate text-[15px] font-semibold tracking-tight">
          {routeTitle(shown, rowById)}
        </h1>
        <div id={HEADER_ACTIONS_ID} className="flex items-center gap-1" />
        {activityCount > 0 && (
          <button
            type="button"
            aria-label={tf('Activity (%d)', activityCount)}
            onClick={() => { useUiStore.getState().setPriorityTab('activity'); navigate({ name: 'priority' }); }}
            className="flex h-11 items-center px-2"
          >
            <AttentionBadge count={activityCount} />
          </button>
        )}
        <span
          role="img"
          aria-label={connectionLabel(connection)}
          className={`mr-2 size-2 rounded-full ${DOT[connection] ?? 'bg-muted'}`}
        />
      </div>
    </header>
  );
}
