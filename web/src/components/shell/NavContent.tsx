import { useActivitySinceViewed } from '../../stores/activitySinceViewed';
import { BarChart3, Bell, LayoutGrid, LogOut, Gauge, Monitor, Moon, Server, Settings, Sun } from 'lucide-react';
import type { ComponentType } from 'react';
import { t, tc, tf } from '../../l10n';
import { useSessionStore } from '../../stores/useSessionStore';
import { effectiveRoute } from '../../stores/selectors';
import { useUiStore, type Route, type Theme } from '../../stores/useUiStore';
import { useStartupAttention } from './useSessionSelectors';

export interface NavItem {
  name: Route['name'];
  /** Translated where it is drawn: the table outlives a change of language. */
  label: () => string;
  route: Route;
  icon: ComponentType<{ className?: string; 'aria-hidden'?: boolean; strokeWidth?: number }>;
}

export const NAV_ITEMS: NavItem[] = [
  { name: 'priority', label: () => t('Priority'), route: { name: 'priority' }, icon: Bell },
  { name: 'workspace', label: () => t('Sessions'), route: { name: 'workspace' }, icon: LayoutGrid },
  { name: 'targets', label: () => t('Targets'), route: { name: 'targets' }, icon: Server },
  { name: 'usage', label: () => t('Usage Dashboard'), route: { name: 'usage' }, icon: BarChart3 },
  { name: 'quota', label: () => t('Quota'), route: { name: 'quota' }, icon: Gauge },
  { name: 'settings', label: () => t('Settings'), route: { name: 'settings', path: [] }, icon: Settings },
];

export function navigateNavItem(item: NavItem, remembered: string | null | undefined, activityCount: number): void {
  const ui = useUiStore.getState();
  if (item.name === 'priority' && activityCount > 0) ui.setPriorityTab('activity');
  ui.navigate(item.name === 'workspace' && remembered ? { name: 'workspace', workspaceId: remembered } : item.route);
}

export function AttentionBadge({ count }: { count: number }) {
  if (count <= 0) return null;
  return (
    <span
      className="ml-auto min-w-5 rounded-full bg-danger px-1.5 text-center text-[11px] font-semibold leading-5 text-white"
      aria-label={tf('Activity (%d)', count)}
    >
      {count > 99 ? '99+' : count}
    </span>
  );
}

const THEMES: { value: Theme; label: () => string; icon: NavItem['icon'] }[] = [
  { value: 'system', label: () => tc('theme', 'System'), icon: Monitor },
  { value: 'dark', label: () => tc('theme', 'Dark'), icon: Moon },
  { value: 'light', label: () => tc('theme', 'Light'), icon: Sun },
];

function ThemePicker() {
  const theme = useUiStore(state => state.theme);
  const setTheme = useUiStore(state => state.setTheme);
  return (
    <div role="radiogroup" aria-label={t('Theme')} className="grid grid-cols-3 gap-1 rounded-lg bg-raised p-1">
      {THEMES.map(({ value, label, icon: Icon }) => (
        <button
          key={value}
          type="button"
          role="radio"
          aria-checked={theme === value}
          onClick={() => setTheme(value)}
          className={`flex h-9 items-center justify-center gap-1.5 rounded-md text-xs font-medium ${
            theme === value ? 'bg-surface text-fg shadow-sm' : 'text-muted hover:text-fg'
          }`}
        >
          <Icon className="size-3.5" aria-hidden />
          {label()}
        </button>
      ))}
    </div>
  );
}

/** The navigation list shared by the desktop sidebar and the mobile drawer. */
export function NavContent() {
  const route = useUiStore(state => state.route);
  const implicit = useUiStore(state => state.implicitRoute);
  const remembered = useUiStore(state => state.selectedWorkspaceId);
  const workspaces = useSessionStore(state => state.meta?.workspaces);
  const validRemembered = workspaces?.some(workspace => workspace.id === remembered) ? remembered : null;
  const signOut = useSessionStore(state => state.signOut);
  const version = useSessionStore(state => state.meta?.server_version);
  const startupAttention = useStartupAttention();
  const activityCount = useActivitySinceViewed();
  // An implicit route is the default screen; highlight whichever the shell shows.
  const active = effectiveRoute(route, implicit, startupAttention, validRemembered).name;

  return (
    <div className="flex h-full flex-col gap-4 p-3">
      <div className="flex items-center gap-2 px-2 pt-1">
        <img src="/icon.svg" alt="" className="size-7" />
        <span className="text-base font-semibold tracking-tight">Mjolnir</span> {/* l10n-ignore: the product name */}
      </div>
      <nav aria-label="Mjolnir" className="flex flex-col gap-0.5"> {/* l10n-ignore: the product name */}
        {NAV_ITEMS.map(item => {
          const Icon = item.icon;
          const current = active === item.name;
          return (
            <button
              key={item.name}
              type="button"
              aria-current={current ? 'page' : undefined}
              onClick={() => navigateNavItem(item, validRemembered, activityCount)}
              className={`flex h-11 items-center gap-3 rounded-lg px-3 text-sm font-medium ${
                current ? 'bg-raised text-fg' : 'text-muted hover:bg-raised/60 hover:text-fg'
              }`}
            >
              <Icon className="size-[18px]" aria-hidden />
              {item.label()}
              {item.name === 'priority' && <AttentionBadge count={activityCount} />}
            </button>
          );
        })}
      </nav>
      <div className="mt-auto flex flex-col gap-3">
        <ThemePicker />
        <button
          type="button"
          onClick={() => void signOut()}
          className="flex h-11 items-center gap-3 rounded-lg px-3 text-sm font-medium text-muted hover:bg-raised/60 hover:text-fg"
        >
          <LogOut className="size-[18px]" aria-hidden />
          {t('Sign out')}
        </button>
        <p className="px-3 text-xs text-muted">{version ? `Mjolnir v${version}` : 'Mjolnir'}</p> {/* l10n-ignore: the product name */}
      </div>
    </div>
  );
}
