import type { ReactNode } from 'react';
import { isSummaryRow, type SessionRow } from '../../api/types';
import { ClippedSessionTitle } from '../../components/ClippedSessionTitle';
import { useSessionStore } from '../../stores/useSessionStore';
import { OverlaySheet } from './OverlaySheet';
import { formatBytes, formatNumber } from './format';
import { activeLocale, t, tc, tf } from '../../l10n';
import { visiblePath } from '../../visibleText';

/**
 * Read-only facts about the session: where it runs, what it consumes, and
 * every notice that explains a broken state. Nothing here mutates anything;
 * lifecycle actions live in the header's overflow menu.
 */

export interface SessionInfoSheetProps {
  session: SessionRow;
  onClose: () => void;
}

function Row({ label, children }: { label: string; children: ReactNode }) {
  return (
    <div className="grid grid-cols-[8.5rem_minmax(0,1fr)] gap-3 border-b border-line/60 py-2 last:border-b-0">
      <dt className="text-[11px] uppercase tracking-wide text-muted">{label}</dt>
      <dd className="min-w-0 break-words text-[13px] text-fg">{children}</dd>
    </div>
  );
}

export function SessionInfoSheet({ session, onClose }: SessionInfoSheetProps) {
  return (
    <OverlaySheet title={t('Session info')} subtitle={<ClippedSessionTitle row={session} />} onClose={onClose} testId="session-info-sheet">
      <SessionInfoBody session={session} />
    </OverlaySheet>
  );
}

export function SessionInfoBody({ session }: Pick<SessionInfoSheetProps, 'session'>) {
  const meta = useSessionStore(state => state.meta);
  const full = isSummaryRow(session) ? null : session;
  const profile = meta?.profiles.find(item => item.id === session.profile_id);
  const target = meta?.targets.find(item => item.id === session.target_id);
  const bundle = meta?.bundles.find(item => item.id === session.bundle_id);
  const workspace = meta?.workspaces?.find(item => item.id === session.workspace_id);

  const resource = session.resource_allocation;
  const allocation = resource
    ? resource.kind === 'container'
      ? tf('%s CPU · %s', formatNumber(resource.cpus, 2), formatBytes(resource.memory_bytes))
      : tf('%s · %s vCPU · %s', resource.instance_type, formatNumber(resource.vcpus, 2), formatBytes(resource.memory_bytes))
    : t('Default for the target');

  const notices: { label: string; text: string; danger?: boolean }[] = [];
  if (session.configuration_issue) {
    notices.push({ label: t('Configuration'), text: session.configuration_issue, danger: true });
  }
  if (session.launch_error) notices.push({ label: tc('session notice', 'Launch'), text: session.launch_error, danger: true });
  if (session.storage_problem) notices.push({ label: t('Storage'), text: session.storage_problem, danger: true });
  if (full?.review_unavailable) {
    notices.push({ label: tc('session notice', 'Review'), text: full.review_unavailable, danger: true });
  }
  if (full?.move_recovery?.failure_notice) {
    notices.push({ label: tc('session notice', 'Move'), text: full.move_recovery.failure_notice, danger: true });
  }
  if (full?.quota_recovery) {
    notices.push({ label: t('Quota'), text: full.quota_recovery.notice, danger: true });
  }
  if (session.has_error) {
    notices.push({ label: t('Session'), text: t('The session reported an error.'), danger: true });
  }

  return (
    <>
      <dl className="divide-y divide-line/60">
        <Row label={t('Session')}>{session.id}</Row>
        <Row label={t('Lifecycle')}>
          {session.lifecycle}{session.state !== session.lifecycle && ` · ${session.state}`}
          {session.transitioning && <span className="ml-1 text-warn">{t('(transitioning)')}</span>}
          {session.chat_phase !== 'idle' && <span className="ml-1 text-muted">{tf('· chat %s', session.chat_phase)}</span>}
        </Row>
        <Row label={t('Attention')}>{session.attention}</Row>
        <Row label={t('Target')}>
          {target ? `${target.id} (${target.kind})` : session.target_id}
        </Row>
        <Row label={t('Profile')}>
          {profile ? `${profile.id} (${profile.harness_kind})` : session.profile_id}
        </Row>
        <Row label={t('Bundle')}>
          {bundle ? <span className="whitespace-pre-wrap">{visiblePath(bundle.primary_repository)}</span> : session.bundle_id}
        </Row>
        <Row label={t('Workspace')}>{workspace?.name || session.workspace_id || '—'}</Row>
        <Row label={t('Location')}>
          {/* Names keep their spaces and show every character (#2854). */}
          {session.display_location ? <span className="whitespace-pre-wrap">{visiblePath(session.display_location)}</span> : '—'}
        </Row>
        <Row label={t('Allocation')}>{allocation}</Row>
        {full?.branch && (
          <Row label={t('Branch')}>
            <span className="whitespace-pre-wrap font-mono text-[12px]">{visiblePath(full.branch)}</span>
          </Row>
        )}
        {full?.at && (
          <Row label={t('At')}>
            <span className="whitespace-pre-wrap font-mono text-[12px]">{visiblePath(full.at)}</span>
          </Row>
        )}
        {full?.base && (
          <Row label={t('Base')}>
            <span className="whitespace-pre-wrap font-mono text-[12px]">{visiblePath(full.base)}</span>
            {full.no_later_history && <span className="ml-1 text-muted">{t('(no later history)')}</span>}
          </Row>
        )}
        {full?.publication_state && <Row label={t('Publication')}>{full.publication_state}</Row>}
        {full?.managed_checkout_kind && <Row label={t('Checkout')}>{full.managed_checkout_kind}</Row>}
        <Row label={t('Checkpoint')}>{!full ? '—' : full.has_checkpoint ? tc('checkpoint', 'Present') : tc('checkpoint', 'None')}</Row>
        <Row label={t('Created')}>{new Date(session.created_at).toLocaleString(activeLocale())}</Row>
        <Row label={t('Updated')}>{new Date(session.updated_at).toLocaleString(activeLocale())}</Row>
      </dl>

      {full && full.additional_mounts && full.additional_mounts.length > 0 && (
        <section className="mt-4">
          <h3 className="mb-1 text-[11px] uppercase tracking-wide text-muted">{t('Additional mounts')}</h3>
          <ul className="space-y-1">
            {full.additional_mounts.map((mount, index) => (
              <li
                key={`${mount.source}:${mount.destination}:${index}`}
                className="flex min-w-0 items-center gap-2 rounded-md border border-line bg-surface px-2 py-1 font-mono text-[11.5px]"
              >
                <span className="min-w-0 flex-1 overflow-hidden text-ellipsis whitespace-pre">{visiblePath(mount.source)}</span>
                <span className="shrink-0 text-muted">→</span>
                <span className="min-w-0 flex-1 overflow-hidden text-ellipsis whitespace-pre">{visiblePath(mount.destination)}</span>
                <span className="shrink-0 rounded bg-raised px-1.5 py-0.5 text-[10px] text-muted">
                  {mount.access ?? (mount.read_only ? 'ro' : 'cow')} {/* l10n-ignore: mount access values, as written in the configuration */}
                </span>
              </li>
            ))}
          </ul>
        </section>
      )}

      {notices.length > 0 && (
        <section className="mt-4 space-y-1.5">
          <h3 className="text-[11px] uppercase tracking-wide text-muted">{t('Notices')}</h3>
          {notices.map((notice, index) => (
            <div
              key={`${notice.label}:${index}`}
              className={`rounded-md border px-2.5 py-1.5 ${
                notice.danger ? 'border-danger/40 bg-danger/10' : 'border-line bg-surface'
              }`}
            >
              <p className={`text-[11px] font-medium ${notice.danger ? 'text-danger' : 'text-muted'}`}>
                {notice.label}
              </p>
              <p className="whitespace-pre-wrap break-words text-[12.5px] text-fg">{notice.text}</p>
            </div>
          ))}
        </section>
      )}
    </>
  );
}
