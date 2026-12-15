import { useEffect, type ReactNode } from 'react';
import { reconcilePendingPush } from '../../features/push/useWebPush';
import { SessionActionModal } from '../../features/lifecycle/SessionActionModal';
import { useOperatorActivity } from '../../features/notifications/operatorPresence';
import { installActivitySinceViewed } from '../../stores/activitySinceViewed';
import { usePendingDecisionInputGuard, useUiStore } from '../../stores/useUiStore';
import { BottomNav } from './BottomNav';
import { DesktopSidebar } from './DesktopSidebar';
import { MobileHeader } from './MobileHeader';
import { NavigationDrawer } from './NavigationDrawer';
import { ToastContainer } from './ToastContainer';
import { UpgradeBanner } from './UpgradeBanner';
import { useConversationRoute } from './useConversationRoute';
import { useVisualViewportInset } from './useVisualViewportInset';

/**
 * The signed-in frame. The root is exactly the dynamic viewport tall and never
 * scrolls itself; the content area below the header scrolls (or, for a
 * conversation, uses overflow-hidden so the conversation owns the single
 * transcript scroller with zero nested scrollports). Phones get a header, a
 * drawer and a bottom tab bar; 768px and wider get a sidebar instead.
 */
export function AppShell({ children }: { children: ReactNode }) {
  useEffect(() => installActivitySinceViewed(), []);
  useVisualViewportInset();
  useConversationRoute();
  // Input on any screen counts as presence for auto-AFK, not only on Priority.
  useOperatorActivity();
  usePendingDecisionInputGuard();
  // Settle leftover Web Push intent when signed in, and whenever the person
  // comes back to the page or the network returns.
  useEffect(() => {
    const reconcile = () => {
      if (document.visibilityState === 'visible') void reconcilePendingPush();
    };
    reconcile();
    window.addEventListener('focus', reconcile);
    window.addEventListener('online', reconcile);
    return () => {
      window.removeEventListener('focus', reconcile);
      window.removeEventListener('online', reconcile);
    };
  }, []);
  const routeName = useUiStore(state => state.route.name);
  const isConversation = routeName === 'conversation';
  return (
    <div className="flex h-dvh w-full overflow-hidden bg-bg text-fg">
      <DesktopSidebar />
      <div className="flex min-w-0 flex-1 flex-col">
        <UpgradeBanner />
        <div className="md:hidden">
          <MobileHeader />
        </div>
        <main
          className={
            isConversation
              ? 'relative flex min-h-0 flex-1 flex-col overflow-hidden pl-safe pr-safe md:pl-0 md:pr-0'
              : 'relative min-h-0 flex-1 overflow-y-auto overscroll-contain pl-safe pr-safe md:pl-0 md:pr-0'
          }
        >
          {children}
        </main>
        <BottomNav />
      </div>
      <NavigationDrawer />
      <SessionActionModal />
      <ToastContainer />
    </div>
  );
}
