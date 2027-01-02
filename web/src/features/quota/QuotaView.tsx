import {
  AlertTriangle,
  CheckCircle2,
  CircleHelp,
  Gauge,
  RefreshCw,
  Timer,
  XCircle,
} from 'lucide-react';
import { useEffect, useState } from 'react';
import { getUsageReport } from '../../api/client';
import type {
  AvailabilityVerdict,
  InternalInferenceUsageEstimate,
  ResetCountdownStyle,
  SessionUsageReport,
  ViewerProfile,
  ViewerQuota,
  ViewerQuotaWindow,
} from '../../api/types';
import { useServerNow, useSessionStore } from '../../stores/useSessionStore';
import { useUiStore } from '../../stores/useUiStore';
import { activeLocale, t, tc, tf, tn } from '../../l10n';
import { internalPurposeLabels } from '../usage/usageMath';
import { quotaBarTone, quotaRemainingPercent } from './quotaReading';

/** Props the shell passes. Keep this shape when replacing the placeholder. */
export type QuotaViewProps = Record<string, never>;

function formatPercent(value: number): string {
  const rounded = Math.round(value * 10) / 10;
  const digits = Number.isInteger(rounded) ? 0 : 1;
  return tf('%s%%', rounded.toLocaleString(activeLocale(), { minimumFractionDigits: digits, maximumFractionDigits: digits }));
}

/** Countdown text in the server's style: compact hours for 5-hour windows, days for long ones. */
export function formatResetCountdown(style: ResetCountdownStyle, seconds: number): string {
  const total = Math.max(0, Math.floor(seconds));
  if (total === 0) return t('now');
  const days = Math.floor(total / 86_400);
  const hours = Math.floor((total % 86_400) / 3_600);
  const minutes = Math.floor((total % 3_600) / 60);
  if (style === 'long') {
    if (days > 0) return tf('%dd %dh', days, hours);
    if (hours > 0) return tf('%dh %dm', hours, minutes);
    if (minutes > 0) return tf('%dm', minutes);
    return t('less than a minute');
  }
  if (hours > 0) return tf('%dh %dm', hours, minutes);
  if (minutes > 0) return tf('%dm', minutes);
  return t('less than a minute');
}

function formatTimestamp(epochSeconds: number | undefined): string | undefined {
  if (epochSeconds === undefined) return undefined;
  return new Date(epochSeconds * 1000).toLocaleString(activeLocale());
}

function AvailabilityBadge({ verdict }: { verdict: AvailabilityVerdict }) {
  if (verdict.status === 'available') {
    return (
      <span className="inline-flex items-center gap-1 rounded-full bg-ok/10 px-2 py-0.5 text-xs font-medium text-ok">
        <CheckCircle2 className="size-3" aria-hidden /> {tc('profile availability', 'Available')}
      </span>
    );
  }
  if (verdict.status === 'missing') {
    return (
      <span
        className="inline-flex items-center gap-1 rounded-full bg-danger/10 px-2 py-0.5 text-xs font-medium text-danger"
        title={verdict.reason}
      >
        <XCircle className="size-3" aria-hidden /> {tc('profile availability', 'Missing')}
      </span>
    );
  }
  return (
    <span className="inline-flex items-center gap-1 rounded-full bg-raised px-2 py-0.5 text-xs font-medium text-muted">
      <CircleHelp className="size-3" aria-hidden /> {tc('profile availability', 'Unknown')}
    </span>
  );
}

function QuotaWindow({ window, nowMs }: { window: ViewerQuotaWindow; nowMs: number }) {
  const remaining = quotaRemainingPercent(window);
  const tone = quotaBarTone(remaining);
  const resetSeconds =
    window.resets_at_epoch_seconds !== undefined
      ? window.resets_at_epoch_seconds - nowMs / 1000
      : undefined;
  const resetTimestamp = formatTimestamp(window.resets_at_epoch_seconds) ?? window.resets_at;

  return (
    <li className="flex flex-col gap-2 rounded-lg border border-line bg-bg/40 p-2.5">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <div className="flex min-w-0 flex-wrap items-center gap-1.5">
          <span className="truncate text-xs font-semibold text-fg">{window.label}</span>
          {window.pool && (
            <span className="rounded-full border border-line px-2 py-0.5 text-[10px] font-medium text-muted">
              {window.pool}
            </span>
          )}
        </div>
        <div className="flex flex-wrap items-center justify-end gap-1.5">
          {window.projects_exhaustion_before_reset && (
            <span className="inline-flex items-center gap-1 rounded-full bg-warn/10 px-2 py-0.5 text-[10px] font-semibold text-warn">
              <AlertTriangle className="size-3" aria-hidden /> {t('Projects may exhaust before reset')}
            </span>
          )}
          {window.banked_resets !== undefined && window.banked_resets > 0 && (
            <span className="rounded-full bg-accent/10 px-2 py-0.5 text-[10px] font-semibold text-accent">
              {tn(window.banked_resets, '%d banked reset', '%d banked resets', window.banked_resets)}
            </span>
          )}
        </div>
      </div>

      {remaining !== undefined && (
        <>
          <div
            role="progressbar"
            aria-label={tf('%s remaining', window.label)}
            aria-valuemin={0}
            aria-valuemax={100}
            aria-valuenow={Math.round(remaining)}
            className="h-2 overflow-hidden rounded-full bg-raised"
          >
            <div className={`h-full rounded-full ${tone}`} style={{ width: `${remaining}%` }} />
          </div>
          <div className="flex items-baseline justify-between gap-2 text-xs tabular-nums">
            <span className="text-fg">{tf('%s remaining', formatPercent(remaining))}</span>
          </div>
        </>
      )}

      <div className="flex flex-wrap items-center justify-between gap-2 text-xs">
        <span className="inline-flex items-center gap-1 text-muted">
          <Timer className="size-3.5" aria-hidden />
          {resetSeconds !== undefined ? (
            <>
              {resetSeconds <= 0 ? t('Reset due') : tf('Resets in %s', formatResetCountdown(window.reset_countdown_style, resetSeconds))}
            </>
          ) : (
            t('Reset time unavailable')
          )}
        </span>
        {resetTimestamp && (
          <time
            className="text-muted"
            dateTime={
              window.resets_at_epoch_seconds !== undefined
                ? new Date(window.resets_at_epoch_seconds * 1000).toISOString()
                : resetTimestamp
            }
          >
            {resetTimestamp}
          </time>
        )}
      </div>
    </li>
  );
}

function QuotaSection({
  profileId,
  quota,
  nowMs,
}: {
  profileId: string;
  quota: ViewerQuota;
  nowMs: number;
}) {
  const navigate = useUiStore(state => state.navigate);
  const rateLimitedUntil = formatTimestamp(quota.rate_limited_until_epoch_seconds);
  const hasBadges = Boolean(quota.stale || quota.has_error || quota.rate_limited_until_epoch_seconds !== undefined);
  return (
    <div className="flex flex-col gap-2.5">
      {(!quota.expired_login || hasBadges) && (
        <div className="flex flex-wrap items-start justify-between gap-2">
          {/* The expired-login panel below says the same thing in the viewer's language. */}
          {!quota.expired_login && <p className="text-sm text-fg">{quota.summary}</p>}
          <div className="flex flex-wrap justify-end gap-1">
            {quota.stale && (
              <span className="rounded-full bg-warn/10 px-2 py-0.5 text-[10px] font-semibold text-warn">
                {tc('reading', 'Stale')}
              </span>
            )}
            {quota.has_error && (
              <span className="rounded-full bg-danger/10 px-2 py-0.5 text-[10px] font-semibold text-danger">
                {t('Last check failed')}
              </span>
            )}
            {quota.rate_limited_until_epoch_seconds !== undefined && (
              <span className="rounded-full bg-warn/10 px-2 py-0.5 text-[10px] font-semibold text-warn">
                {rateLimitedUntil ? tf('Rate limited until %s', rateLimitedUntil) : t('Rate limited')}
              </span>
            )}
          </div>
        </div>
      )}

      {quota.expired_login && (
        <div role="status" className="flex flex-col gap-1 rounded-lg bg-danger/10 p-2 text-xs text-danger">
          <p className="font-medium">
            {tn(
              quota.expired_login.blocked_sessions,
              'Login expired. %d session is waiting for this profile.',
              'Login expired. %d sessions are waiting for this profile.',
              quota.expired_login.blocked_sessions,
            )}
          </p>
          <button
            type="button"
            className="self-start rounded bg-raised px-3 py-2 font-medium text-fg hover:underline"
            onClick={() => navigate({ name: 'settings', path: ['profiles', profileId] })}
          >
            {t('Sign in in Settings')}
          </button>
          <p>{t('Or run this command in a terminal to sign in again:')}</p>
          <code className="select-all break-all rounded bg-raised px-1.5 py-1 font-mono text-fg">
            {quota.expired_login.login_command}
          </code>
        </div>
      )}

      {quota.account_verification_url ? (
        <>
          <p className="text-xs text-fg">
            {t('Open this link in a browser where you’re signed in to this Google account, then select Refresh.')}
          </p>
          <a
            href={quota.account_verification_url}
            target="_blank"
            rel="noopener noreferrer"
            className="inline-flex h-8 items-center self-start rounded-lg border border-line px-2.5 text-xs font-medium text-fg hover:bg-raised"
          >
            {t('Verify account')}
          </a>
        </>
      ) : quota.windows?.length ? (
        <ul aria-label={t('Quota windows')} className="flex flex-col gap-2">
          {quota.windows.map((window, index) => (
            <QuotaWindow key={`${window.label}-${window.pool ?? ''}-${index}`} window={window} nowMs={nowMs} />
          ))}
        </ul>
      ) : (
        <p className="text-xs text-muted">{t('No quota windows reported.')}</p>
      )}

      <p className="text-xs text-muted">
        {quota.refreshed_at_epoch_seconds !== undefined
          ? tf('Refreshed %s', formatTimestamp(quota.refreshed_at_epoch_seconds) ?? '')
          : t('Refreshed unknown')}
        {quota.next_check_at_epoch_seconds !== undefined && (
          <> · {tf('next check %s', formatTimestamp(quota.next_check_at_epoch_seconds) ?? '')}</>
        )}
      </p>
    </div>
  );
}

function InternalUsage({ usage }: { usage: InternalInferenceUsageEstimate[] }) {
  if (!usage.length) return null;
  return (
    <div className="rounded-lg bg-raised/60 p-2 text-xs">
      <p className="font-medium text-fg">{t('Mjolnir internal work · last 24h')}</p>
      <ul className="mt-1 flex flex-col gap-0.5 text-muted">
        {usage.map((entry, index) => (
          <li key={`${entry.purpose}-${index}`}>
            {internalPurposeLabels[entry.purpose]?.() ?? entry.purpose} · {tn(entry.calls, '%d call', '%d calls', entry.calls)}
            {entry.models.length > 0 && <> · {entry.models.map(model => model.model ?? t('Unknown model')).join(', ')}</>}
          </li>
        ))}
      </ul>
    </div>
  );
}

function ProfileCard({
  profile,
  nowMs,
  refreshing,
  internalUsage,
  onRefresh,
}: {
  profile: ViewerProfile;
  nowMs: number;
  refreshing: boolean;
  internalUsage?: InternalInferenceUsageEstimate[];
  onRefresh: () => void;
}) {
  return (
    <article
      aria-labelledby={`profile-${profile.id}`}
      className="flex flex-col gap-3 rounded-xl border border-line bg-surface p-3.5"
    >
      <div className="flex items-start justify-between gap-3">
        <div className="min-w-0">
          <h3 id={`profile-${profile.id}`} className="truncate text-sm font-semibold">
            {profile.id}
          </h3>
          <p className="text-xs text-muted">{profile.harness_kind}</p>
        </div>
        <div className="flex shrink-0 flex-col items-end gap-1">
          <AvailabilityBadge verdict={profile.availability} />
          <button
            type="button"
            onClick={onRefresh}
            disabled={refreshing}
            aria-label={tf('Refresh quota for %s', profile.id)}
            className="inline-flex h-8 items-center gap-1.5 rounded-lg border border-line px-2.5 text-xs font-medium text-fg hover:bg-raised disabled:opacity-50"
          >
            <RefreshCw className={`size-3.5 ${refreshing ? 'animate-spin' : ''}`} aria-hidden />
            {t('Refresh')}
          </button>
        </div>
      </div>

      {profile.availability.status === 'missing' && (
        <p className="rounded-lg bg-danger/10 p-2 text-xs text-danger" role="alert">
          <span className="font-semibold">{t('Unavailable: ')}</span>
          {profile.availability.reason}
        </p>
      )}

      {profile.quota_pools?.length ? (
        <div className="flex flex-wrap gap-1.5" aria-label={t('Quota pools')}>
          {profile.quota_pools.map(pool => (
            <span
              key={pool}
              className="rounded-full border border-line px-2 py-0.5 text-[10px] font-medium text-muted"
            >
              {pool}
            </span>
          ))}
        </div>
      ) : null}

      {profile.quota ? (
        <QuotaSection profileId={profile.id} quota={profile.quota} nowMs={nowMs} />
      ) : (
        <p className="text-xs text-muted">{t('No quota has been reported for this profile.')}</p>
      )}
      {internalUsage && <InternalUsage usage={internalUsage} />}
    </article>
  );
}

export default function QuotaView(_props: QuotaViewProps) {
  const meta = useSessionStore(state => state.meta);
  const dispatchAction = useSessionStore(state => state.dispatchAction);
  const [busyProfile, setBusyProfile] = useState<string | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [usage, setUsage] = useState<SessionUsageReport | null>(null);

  const profiles = meta?.profiles ?? [];
  const nowMs = useServerNow();
  const refreshed = profiles.filter(profile => profile.quota?.refreshed_at_epoch_seconds).length;

  const loadUsage = (signal?: AbortSignal) => {
    getUsageReport({}, signal).then(setUsage).catch(() => undefined);
  };

  useEffect(() => {
    const controller = new AbortController();
    loadUsage(controller.signal);
    return () => controller.abort();
  }, []);

  const refresh = async (profileId: string) => {
    setBusyProfile(profileId);
    setError(null);
    try {
      await dispatchAction({ action: 'refresh-quota', profile_id: profileId });
      loadUsage();
    } catch (failure) {
      setError(failure instanceof Error ? failure.message : String(failure));
    } finally {
      setBusyProfile(null);
    }
  };

  if (!meta) {
    return (
      <section className="mx-auto flex max-w-3xl flex-col gap-3 p-4" aria-busy="true">
        <h2 className="text-lg font-semibold tracking-tight">{t('Quota')}</h2>
        <p role="status" className="text-sm text-muted">
          {t('Loading quota…')}
        </p>
      </section>
    );
  }

  return (
    <section className="mx-auto flex w-full max-w-4xl flex-col gap-3 p-3 pb-6 sm:p-4">
      <header className="flex flex-wrap items-start justify-between gap-3">
        <div>
          <h2 className="flex items-center gap-1.5 text-lg font-semibold tracking-tight">
            <Gauge className="size-5 text-muted" aria-hidden /> {t('Quota')}
          </h2>
          <p className="text-xs text-muted">
            {tn(profiles.length, '%d profile', '%d profiles', profiles.length)} ·{' '}
            {tn(refreshed, '%d reporting quota', '%d reporting quota', refreshed)}
          </p>
        </div>
      </header>

      {error && (
        <p role="alert" className="rounded-lg bg-danger/10 p-2.5 text-sm text-danger">
          {error}
        </p>
      )}

      {profiles.length === 0 ? (
        <p className="rounded-xl border border-line bg-surface p-3.5 text-sm text-muted">
          {t('No profiles are configured.')}
        </p>
      ) : (
        <div className="grid gap-3 lg:grid-cols-2">
          {profiles.map(profile => (
            <ProfileCard
              key={profile.id}
              profile={profile}
              nowMs={nowMs}
              refreshing={busyProfile === profile.id}
              internalUsage={usage?.internal_usage?.filter(entry => entry.profile === profile.id)}
              onRefresh={() => void refresh(profile.id)}
            />
          ))}
        </div>
      )}
    </section>
  );
}
