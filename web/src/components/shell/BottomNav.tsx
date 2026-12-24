import { useActivitySinceViewed } from '../../stores/activitySinceViewed';
import { tc } from '../../l10n';
import { useSessionStore } from '../../stores/useSessionStore';
import { rememberedWorkspaceId } from '../../stores/selectors';
import { isTopLevelRoute, useUiStore } from '../../stores/useUiStore';
import { AttentionBadge, NAV_ITEMS, navigateNavItem } from './NavContent';

/**
 * Tab bar for top-level screens on phones. It is absent inside a
 * conversation and other pushed screens, which own the full height.
 */
export function BottomNav() {
  const route = useUiStore(state => state.route);
  const selected = useUiStore(state => state.selectedWorkspaceId);
  const remembered = useSessionStore(state => rememberedWorkspaceId(state.meta?.workspaces, selected));
  const activityCount = useActivitySinceViewed();
  const signedIn = useSessionStore(state => state.auth === 'signed_in');
  if (!signedIn || !isTopLevelRoute(route)) return null;

  return (
    <nav
      aria-label={tc('navigation', 'Primary')}
      className="shrink-0 border-t border-line bg-surface pb-safe pl-safe pr-safe md:hidden"
    >
      <ul className="grid grid-cols-5">
        {NAV_ITEMS.filter(item => item.name !== 'usage').map(item => {
          const Icon = item.icon;
          const current = route.name === item.name;
          return (
            <li key={item.name}>
              <button
                type="button"
                aria-current={current ? 'page' : undefined}
                onClick={() => navigateNavItem(item, remembered, activityCount)}
                className={`relative flex h-14 w-full flex-col items-center justify-center gap-0.5 text-[11px] font-medium ${
                  current ? 'font-semibold text-accent' : 'text-muted hover:text-fg'
                }`}
              >
                {current && <span className="absolute top-0 h-[3px] w-10 rounded-b-full bg-accent" />}
                <span className={`rounded-full px-3 ${current ? 'bg-accent/15' : ''}`}>
                  <Icon className="size-5" strokeWidth={current ? 2.4 : 1.75} aria-hidden />
                </span>
                {item.label()}
                {item.name === 'priority' && activityCount > 0 && (
                  <span className="absolute right-[calc(50%-22px)] top-1.5">
                    <AttentionBadge count={activityCount} />
                  </span>
                )}
              </button>
            </li>
          );
        })}
      </ul>
    </nav>
  );
}
