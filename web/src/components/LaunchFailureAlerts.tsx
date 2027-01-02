// Recent session launch failures reported by the daemon. Workspaces lists all
// of them with `LaunchFailureAlerts`, muted sessions included, as it does for
// sessions. Priority draws `LaunchFailureAlert` for those `priorityLaunchFailures`
// keeps. Dismissing asks the daemon to drop the failure for every client; the
// alert hides at once and stays hidden here if the daemon refuses.

import { TriangleAlert, X } from 'lucide-react';
import { sessionTitle } from '../api/types';
import type { SessionRow, ViewerLaunchFailure } from '../api/types';
import { t } from '../l10n';
import { MarkdownContent } from './MarkdownContent';
import { useSessionStore } from '../stores/useSessionStore';
import { useUiStore } from '../stores/useUiStore';
import { useVisibleLaunchFailures } from './shell/useSessionSelectors';

export function LaunchFailureAlerts({ rows }: { rows: Record<string, SessionRow> }) {
  const visible = useVisibleLaunchFailures();
  if (visible.length === 0) return null;
  return (
    <section aria-label={t('Launch failures')} className="flex min-w-0 flex-col gap-2">
      {visible.map(failure => <LaunchFailureAlert key={failure.id} failure={failure} rows={rows} />)}
    </section>
  );
}

export function LaunchFailureAlert({ failure, rows, from, showHeader = true, historical = false }: {
  failure: ViewerLaunchFailure;
  rows: Record<string, SessionRow>;
  from?: 'priority';
  showHeader?: boolean;
  historical?: boolean;
}) {
  const dismiss = useSessionStore(state => state.dismissLaunchFailure);
  const navigate = useUiStore(state => state.navigate);
  return (
    <div
      role={historical ? undefined : 'alert'}
      className="flex min-w-0 items-start gap-2 rounded-xl border border-danger/50 bg-danger/10 p-3"
    >
      <TriangleAlert className="mt-0.5 size-4 shrink-0 text-danger" aria-hidden />
      <div className="min-w-0 flex-1">
        {from === 'priority' && showHeader && failure.session_id && rows[failure.session_id] && (
          <p className="break-words text-sm font-semibold text-fg">
            <span data-priority-session-name>{sessionTitle(rows[failure.session_id])}</span>
          </p>
        )}
        <p className={from === 'priority' && !showHeader ? 'sr-only' : 'break-words text-[13px] font-semibold text-fg'}>
          {t('A session could not be started')}
        </p>
        {from === 'priority' && failure.error ? (
          <MarkdownContent text={failure.error} compact className="mt-0.5" />
        ) : (
          <p className="mt-0.5 break-words text-[13px] text-fg">
            {failure.error || t('Check the project and target, then retry. Details are in the daemon logs.')}
          </p>
        )}
      </div>
      {failure.session_id && rows[failure.session_id] && (
        <button
          type="button"
          onClick={() =>
            navigate({ name: 'conversation', sessionId: failure.session_id!, ...(from ? { from } : {}) })
          }
          className="min-h-11 shrink-0 rounded-lg border border-line bg-surface px-3 text-xs font-semibold text-fg"
        >
          {t('Open')}
        </button>
      )}
      {!historical && <button
        type="button"
        aria-label={t('Dismiss launch failure')}
        onClick={() => dismiss(failure.id)}
        className="inline-flex size-11 shrink-0 items-center justify-center rounded text-muted hover:text-fg"
      >
        <X className="size-4" aria-hidden />
      </button>}
    </div>
  );
}
