import { lazy, Suspense } from 'react';
import { ArrowLeft, LoaderCircle } from 'lucide-react';
import { RouteErrorBoundary } from '@/components/shell/RouteOutlet';
import { routeTitle } from '@/components/shell/routeMeta';
import { routeHash, type Route } from '@/stores/useUiStore';
import { useSessionStore } from '@/stores/useSessionStore';
import { t, tf } from '@/l10n';
import { bridge, connectionName } from './bridge';
import { openNewSession } from './newSession';
import { useActiveConnection } from './connectionsStore';
import { isPriorityProjectionMissing } from './decisionInbox';
import { DesktopSettingsCard } from './DesktopSettings';
import { Button } from './ui';

// The web viewer's screens for everything that is not a conversation. They
// are the same components the browser shows, hosted in the desktop window.
const NotificationsView = lazy(() => import('@/features/notifications/NotificationsView'));
const NewSessionView = lazy(() => import('@/features/new-session/NewSessionView'));
const ResumeView = lazy(() => import('@/features/resume/ResumeView'));
const MoveView = lazy(() => import('@/features/move/MoveView'));
const TargetsView = lazy(() => import('@/features/targets/TargetsView'));
const UsageView = lazy(() => import('@/features/usage/UsageView'));
const QuotaView = lazy(() => import('@/features/quota/QuotaView'));
const SettingsView = lazy(() => import('@/features/settings/SettingsView'));

export type PageRoute = Exclude<Route, { name: 'conversation' } | { name: 'workspace' }>;

export function isPageRoute(route: Route): route is PageRoute {
  return route.name !== 'conversation' && route.name !== 'workspace';
}

function view(route: PageRoute, hasConversation: boolean, onBack: () => void) {
  switch (route.name) {
    case 'priority':
      return (
        <NotificationsView
          emptyAction={
            hasConversation
              ? { label: t('Back'), onClick: onBack }
              : { label: t('New session'), onClick: () => openNewSession('new') }
          }
        />
      );
    case 'new':
      return <NewSessionView workspaceId={route.workspaceId} />;
    case 'resume':
      return <ResumeView workspaceId={route.workspaceId} sessionId={route.sessionId} wikiId={route.wikiId} from={route.from} />;
    case 'move':
      return <MoveView workspaceId={route.workspaceId} sessionId={route.sessionId} />;
    case 'targets':
      return <TargetsView />;
    case 'usage':
      return <UsageView />;
    case 'quota':
      return <QuotaView />;
    case 'settings':
      return <>{route.path.length === 0 && bridge && <DesktopSettingsCard />}<SettingsView path={route.path} /></>;
  }
}

export function Page({ route, onBack, hasConversation }: { route: PageRoute; onBack: () => void; hasConversation: boolean }) {
  const title = routeTitle(route, () => undefined);
  const auth = useSessionStore(state => state.auth);
  const meta = useSessionStore(state => state.meta);
  const active = useActiveConnection();
  const oldDaemon = route.name === 'priority' && isPriorityProjectionMissing(auth, meta);
  const daemonName = active ? connectionName(active) : t('Daemon');
  // UsageView renders its own <main>; other shared views expect the shell's <main> scrollport.
  const Body = route.name === 'usage' ? 'div' : 'main';
  return (
    <section className="flex min-w-0 flex-1 flex-col bg-bg" aria-label={title}>
      <header className="flex h-11 shrink-0 items-center gap-2 border-b border-line bg-surface px-3">
        <Button onClick={onBack} title={t('Back to the conversation (Esc)')}><ArrowLeft size={13} aria-hidden /> {t('Back')}</Button>
        <h1 className="truncate text-[14px] font-semibold">{title}</h1>
      </header>
      <Body className="relative min-h-0 flex-1 overflow-y-auto overscroll-contain">
        {oldDaemon ? <p role="status" className="m-3 rounded-lg border border-warn/40 bg-warn/10 px-3 py-2 text-sm text-fg">
          {tf('Update the connected daemon %s to use Priority.', daemonName)}
        </p> : <RouteErrorBoundary resetKey={routeHash(route)}>
          <Suspense fallback={<div className="grid h-full place-items-center text-muted"><LoaderCircle className="size-6 animate-spin" aria-hidden /></div>}>
            {view(route, hasConversation, onBack)}
          </Suspense>
        </RouteErrorBoundary>}
      </Body>
    </section>
  );
}
