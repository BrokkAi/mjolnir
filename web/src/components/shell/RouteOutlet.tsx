import { Component, lazy, Suspense, useLayoutEffect, type ErrorInfo, type ReactNode } from 'react';
import { AlertTriangle, LoaderCircle } from 'lucide-react';
import { isChunkLoadError, reloadOnceForStaleChunk } from '../../chunkReload';
import { t } from '../../l10n';
import { useSessionStore } from '../../stores/useSessionStore';
import { hasStartupAttention, rememberedWorkspaceId } from '../../stores/selectors';
import { routeHash, syncRouteFromLocation, useUiStore } from '../../stores/useUiStore';

// One chunk per screen. Each feature folder default-exports its view and its
// props type, so a slice replaces a file without touching this map.
const DashboardView = lazy(() => import('../../features/dashboard/DashboardView'));
const NotificationsView = lazy(() => import('../../features/notifications/NotificationsView'));
const ConversationView = lazy(() => import('../../features/conversation/ConversationView'));
const NewSessionView = lazy(() => import('../../features/new-session/NewSessionView'));
const ResumeView = lazy(() => import('../../features/resume/ResumeView'));
const MoveView = lazy(() => import('../../features/move/MoveView'));
const TargetsView = lazy(() => import('../../features/targets/TargetsView'));
const UsageView = lazy(() => import('../../features/usage/UsageView'));
const QuotaView = lazy(() => import('../../features/quota/QuotaView'));
const SettingsView = lazy(() => import('../../features/settings/SettingsView'));

function Loading() {
  return (
    <div className="grid h-full place-items-center text-muted" role="status" aria-label={t('Loading')}>
      <LoaderCircle className="size-6 animate-spin" aria-hidden />
    </div>
  );
}

interface BoundaryState {
  error: Error | null;
  reloading: boolean;
}

/**
 * Keeps a failed screen from blanking the app. A stale chunk after an upgrade
 * reloads once on its own; anything else (or a second failure) shows a card
 * with a manual reload.
 */
export class RouteErrorBoundary extends Component<{ children: ReactNode; resetKey: string }, BoundaryState> {
  state: BoundaryState = { error: null, reloading: false };

  static getDerivedStateFromError(error: unknown): Partial<BoundaryState> {
    return { error: error instanceof Error ? error : new Error(String(error)) };
  }

  componentDidUpdate(previous: { resetKey: string }) {
    // Navigating away from a failed screen starts clean; a healthy screen is never remounted.
    if (this.state.error && previous.resetKey !== this.props.resetKey) {
      this.setState({ error: null, reloading: false });
    }
  }

  componentDidCatch(error: unknown, info: ErrorInfo) {
    console.error('Route failed to render', error, info.componentStack);
    if (isChunkLoadError(error) && reloadOnceForStaleChunk()) this.setState({ reloading: true });
  }

  render() {
    const { error, reloading } = this.state;
    if (!error) return this.props.children;
    if (reloading) return <Loading />;
    return (
      <div className="grid h-full place-items-center p-6">
        <div role="alert" className="w-full max-w-sm rounded-xl border border-danger/40 bg-danger/10 p-4 text-center">
          <AlertTriangle className="mx-auto size-5 text-danger" aria-hidden />
          <p className="mt-2 text-sm text-fg">{t('This screen could not load.')}</p>
          <p className="mt-1 text-xs text-muted">
            {t('Mjolnir may have been upgraded since this page opened. Reloading loads the new version.')}
          </p>
          <button
            type="button"
            onClick={() => location.reload()}
            className="mt-3 inline-flex min-h-9 items-center rounded-lg border border-line bg-surface px-3 py-1.5 text-sm text-fg"
          >
            {t('Reload Mjolnir')}
          </button>
        </div>
      </div>
    );
  }
}

/** Choose the first screen: Priority when something needs the person, otherwise the workspace they last chose. */
function chooseFirstScreen(): void {
  // A link followed a moment ago has changed the hash, but its `hashchange` may
  // still be queued. The screen it names wins.
  syncRouteFromLocation();
  if (!useUiStore.getState().implicitRoute) return;
  const session = useSessionStore.getState();
  const { navigate, selectedWorkspaceId } = useUiStore.getState();
  const workspaceId = rememberedWorkspaceId(session.meta?.workspaces, selectedWorkspaceId);
  navigate(
    hasStartupAttention(session) ? { name: 'priority' } : { name: 'workspace', ...(workspaceId ? { workspaceId } : {}) },
    { replace: true },
  );
}

/** Mounted only once the first snapshot has landed, so the choice below is made from session state. */
export function RouteOutlet() {
  const route = useUiStore(state => state.route);
  const implicit = useUiStore(state => state.implicitRoute);
  // Chosen once, before the first paint. Attention that comes or goes later must
  // not replace a screen the person is using.
  useLayoutEffect(() => {
    if (implicit) chooseFirstScreen();
  }, [implicit]);
  if (implicit) return <Loading />;

  let view;
  switch (route.name) {
    case 'priority':
      view = <NotificationsView />;
      break;
    case 'workspace':
      view = (
        <DashboardView
          workspaceId={route.workspaceId}
          subagentParentId={route.subagentParentId}
          childKind={route.childKind}
        />
      );
      break;
    case 'conversation':
      view = (
        <ConversationView
          key={route.sessionId}
          sessionId={route.sessionId}
          subagentParentId={route.subagentParentId}
          childKind={route.childKind}
          from={route.from}
        />
      );
      break;
    case 'new':
      view = <NewSessionView workspaceId={route.workspaceId} />;
      break;
    case 'resume':
      view = (
        <ResumeView
          workspaceId={route.workspaceId}
          sessionId={route.sessionId}
          wikiId={route.wikiId}
          from={route.from}
        />
      );
      break;
    case 'move':
      view = <MoveView workspaceId={route.workspaceId} sessionId={route.sessionId} />;
      break;
    case 'targets':
      view = <TargetsView />;
      break;
    case 'usage':
      view = <UsageView />;
      break;
    case 'quota':
      view = <QuotaView />;
      break;
    case 'settings':
      view = <SettingsView path={route.path} />;
      break;
  }

  return (
    <RouteErrorBoundary resetKey={routeHash(route)}>
      <Suspense fallback={<Loading />}>{view}</Suspense>
    </RouteErrorBoundary>
  );
}
