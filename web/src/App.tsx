import { LoaderCircle } from 'lucide-react';
import { Fragment, useEffect } from 'react';
import { isChunkLoadError, reloadOnceForStaleChunk } from './chunkReload';
import { AppShell } from './components/shell/AppShell';
import { RouteOutlet } from './components/shell/RouteOutlet';
import { LoginView } from './features/auth/LoginView';
import { AUTO, configureLanguage, t, tf, useLanguage } from './l10n';
import { installActivitySinceViewed } from './stores/activitySinceViewed';
import { useSessionStore } from './stores/useSessionStore';
import { startTranscriptSync } from './stores/useTranscriptStore';
import { installUiListeners, useUiStore } from './stores/useUiStore';

function BootScreen() {
  const error = useSessionStore(state => state.bootError);
  const boot = useSessionStore(state => state.boot);
  return (
    <main className="grid min-h-dvh place-items-center bg-bg p-6 pt-safe pb-safe text-fg">
      {error ? (
        <div role="alert" className="flex max-w-sm flex-col items-center gap-3 text-center">
          <p className="text-sm text-danger">{tf('Could not load Mjolnir: %s', error)}</p>
          <button
            type="button"
            onClick={() => void boot()}
            className="h-11 rounded-lg bg-accent px-5 text-sm font-semibold text-accent-fg"
          >
            {t('Try again')}
          </button>
        </div>
      ) : (
        <div role="status" aria-label={t('Loading')} className="flex items-center gap-3 text-muted">
          <LoaderCircle className="size-5 animate-spin" aria-hidden />
          <span className="text-sm">{t('Loading Mjolnir…')}</span>
        </div>
      )}
    </main>
  );
}

/**
 * Show the language the daemon's configuration chooses, once its snapshot
 * has arrived; until then the language this browser showed last stands.
 */
function useConfiguredLanguage() {
  const configured = useSessionStore(state => (state.meta === null ? null : (state.meta.language ?? AUTO)));
  useEffect(() => {
    if (configured === null) return;
    configureLanguage(configured).catch((error: unknown) => {
      if (isChunkLoadError(error) && reloadOnceForStaleChunk()) return;
      useUiStore.getState().pushToast('error', tf('Could not load the translation: %s', String(error)));
    });
  }, [configured]);
}

export function App() {
  useEffect(() => installActivitySinceViewed(), []);
  const auth = useSessionStore(state => state.auth);
  const language = useLanguage();
  useConfiguredLanguage();

  useEffect(() => {
    const removeListeners = installUiListeners();
    const stopSync = startTranscriptSync();
    void useSessionStore.getState().boot();
    return () => {
      stopSync();
      removeListeners();
    };
  }, []);

  // A change of language draws the whole tree again, so no string translated
  // into the previous language survives in a component that did not re-render.
  let shown;
  if (auth === 'signed_out') shown = <LoginView />;
  else if (auth === 'checking') shown = <BootScreen />;
  else {
    shown = (
      <AppShell>
        <RouteOutlet />
      </AppShell>
    );
  }
  return <Fragment key={language}>{shown}</Fragment>;
}
