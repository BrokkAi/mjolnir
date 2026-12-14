// Recent session launch failures reported by the daemon. Shared between
// Workspaces and Priority so desktop (which does not mount Workspaces) and the
// web viewer surface the same alerts that `attentionCount` counts.

import { TriangleAlert, X } from 'lucide-react';
import type { SessionRow, ViewerLaunchFailure } from '../api/types';
import { t } from '../l10n';
import { useUiStore } from '../stores/useUiStore';

export function LaunchFailureAlerts({
  failures,
  rows,
  from,
}: {
  failures: readonly ViewerLaunchFailure[];
  rows: Record<string, SessionRow>;
  from?: 'priority';
}) {
  const dismissed = useUiStore(state => state.dismissedLaunchFailures);
  const dismiss = useUiStore(state => state.dismissLaunchFailure);
  const navigate = useUiStore(state => state.navigate);
  const visible = failures.filter(failure => !dismissed[failure.id]);
  if (visible.length === 0) return null;
  return (
    <section aria-label={t('Launch failures')} className="flex min-w-0 flex-col gap-2">
      {visible.map(failure => (
        <div
          key={failure.id}
          role="alert"
          className="flex min-w-0 items-start gap-2 rounded-xl border border-danger/50 bg-danger/10 p-3"
        >
          <TriangleAlert className="mt-0.5 size-4 shrink-0 text-danger" aria-hidden />
          <div className="min-w-0 flex-1">
            <p className="break-words text-[13px] font-semibold text-fg">
              {t('A session could not be started')}
            </p>
            <p className="mt-0.5 break-words text-[13px] text-fg">
              {failure.error ||
                t('Check the project and target, then retry. Details are in the daemon logs.')}
            </p>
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
          <button
            type="button"
            aria-label={t('Dismiss launch failure')}
            onClick={() => dismiss(failure.id)}
            className="inline-flex size-11 shrink-0 items-center justify-center rounded text-muted hover:text-fg"
          >
            <X className="size-4" aria-hidden />
          </button>
        </div>
      ))}
    </section>
  );
}
