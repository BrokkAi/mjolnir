import { Fragment, useEffect, useMemo, useRef, useState } from 'react';
import { RefreshCw } from 'lucide-react';
import { getUsageReport } from '../../api/client';
import type { ModelUsageEstimate, SessionUsageReport } from '../../api/types';
import { useSessionStore } from '../../stores/useSessionStore';
import { internalPurposeLabels, money, providerRows, roleLabels, usd } from './usageMath';
import { activeLocale, t, tc, tf, tn } from '../../l10n';

const HOUR = 3600000;
const pins = (n: number) => n < 20 ? String.fromCodePoint(0x2460 + n) : `(${n + 1})`;
const columns = 'grid min-w-[760px] grid-cols-[minmax(140px,1fr)_minmax(180px,2fr)_80px_100px_90px_minmax(160px,1fr)] items-center gap-3';

function tokenSum(models: ModelUsageEstimate[], keys: string[]): number | null {
  const values = models.flatMap(model => keys.flatMap(key => model.totals[key] ? [model.totals[key].tokens] : []));
  return values.length ? values.reduce((sum, value) => sum + value, 0) : null;
}

function counterPartial(models: ModelUsageEstimate[], keys: string[], basePartial: boolean): boolean {
  if (basePartial) return true;
  return models.some(model => {
    if ((model.unreported_turns ?? 0) > 0) return true;
    const present = keys.flatMap(key => model.totals[key] ? [model.totals[key]] : []);
    if (!present.length) return true;
    // A counter reported on fewer turns than the model's best-reported counter missed some.
    const reportedTurns = Math.max(0, ...Object.values(model.totals).map(counter => counter.reported_turns));
    return reportedTurns > 0 && present.every(counter => counter.reported_turns < reportedTurns);
  });
}

function tokenText(value: number | null, partial = false) {
  return value === null ? '—' : `${value.toLocaleString(activeLocale())}${partial ? '+' : ''}`;
}

function cachedTitle(models: ModelUsageEstimate[]) {
  const counters: [string, () => string][] = [
    ['cached_read_tokens', () => tc('cached tokens', 'Read')],
    ['cached_write_tokens', () => tc('cached tokens', 'Write')],
    ['thought_tokens', () => tc('cached tokens', 'Thought')],
  ];
  return counters
    .flatMap(([key, label]) => {
      const value = tokenSum(models, [key]);
      return value === null ? [] : [tf('%s: %s', label(), value.toLocaleString(activeLocale()))];
    }).join(' · ') || undefined;
}

function costText(cost: SessionUsageReport['cost_usd_ticks'], partial: boolean) {
  return 'Ok' in cost ? `${money(cost)}${partial ? '+' : ''}` : '?';
}

function Gauge({ pace, thin = false, payg = false }: { pace: number | null; thin?: boolean; payg?: boolean }) {
  const color = pace === null ? 'bg-muted' : pace < 80 ? 'bg-accent' : pace <= 105 ? 'bg-ok' : pace <= 130 ? 'bg-warn' : 'bg-danger';
  return (
    <div className={`relative w-full rounded bg-raised ${thin ? 'h-1.5' : 'h-3'}`}>
      <div className="absolute inset-y-[-3px] left-1/2 z-10 border-l border-muted/60" />
      {pace === null
        ? <div className={`h-full w-full border-t border-dashed ${payg ? 'border-accent' : 'border-muted'}`} />
        : <div className={`h-full rounded ${color}`} style={{ width: `${Math.min(100, pace / 2)}%` }} />}
    </div>
  );
}

export default function UsageView() {
  const profiles = useSessionStore(s => s.meta?.profiles) ?? [];
  const [report, setReport] = useState<SessionUsageReport | null>(null);
  const [provider, setProvider] = useState('');
  const [profile, setProfile] = useState('');
  const [suspended, setSuspended] = useState(false);
  const [selected, setSelected] = useState<number[] | null>(null);
  // The query the shown report answers; its hours drive the selection labels.
  const [applied, setApplied] = useState<{ provider: string; profile: string; suspended: boolean; hours: number[] | null } | null>(null);
  const [loading, setLoading] = useState(true);
  const [refresh, setRefresh] = useState(0);
  const [paceExpanded, setPaceExpanded] = useState(true);
  const [expandedSessions, setExpandedSessions] = useState<Set<string>>(new Set());
  const [expanded, setExpanded] = useState<Set<string>>(new Set());
  const [error, setError] = useState('');
  const [preview, setPreview] = useState<number[] | null>(null);
  const [dragging, setDragging] = useState(false);
  const anchor = useRef<number | null>(null);
  const drag = useRef<{ start: number; end: number } | null>(null);
  const generation = useRef(0);

  useEffect(() => {
    const controller = new AbortController();
    const current = ++generation.current;
    setError('');
    setLoading(true);
    getUsageReport({ provider: provider || undefined, profile: profile || undefined, include_suspended: suspended, hour_starts_ms: selected ?? undefined }, controller.signal)
      .then(value => { if (current === generation.current) { setReport(value); setApplied({ provider, profile, suspended, hours: selected }); } })
      .catch(e => { if (!controller.signal.aborted && current === generation.current) setError(String(e)); })
      .finally(() => { if (!controller.signal.aborted && current === generation.current) setLoading(false); });
    return () => controller.abort();
  }, [provider, profile, suspended, selected, refresh]);

  useEffect(() => {
    if (!report) return;
    const providers = Object.values(report.profile_providers ?? {});
    const availableProfiles = new Set([...report.profiles, ...Object.keys(report.profile_providers ?? {})]);
    if (provider && !providers.includes(provider)) setProvider('');
    const effectiveProvider = providers.includes(provider) ? provider : '';
    if (profile && (!availableProfiles.has(profile) || (effectiveProvider && report.profile_providers?.[profile] !== effectiveProvider))) setProfile('');
    const visibleHours = new Set(report.hours.map(h => h.start_ms));
    if (anchor.current !== null && !visibleHours.has(anchor.current)) anchor.current = null;
    setSelected(current => {
      if (current === null) return null;
      const reconciled = current.filter(h => visibleHours.has(h));
      if (!reconciled.length) { anchor.current = null; return null; }
      return reconciled.length === current.length ? current : reconciled;
    });
  }, [report, provider, profile]);

  const appliedSelection = applied?.hours ?? null;
  // A report for other filters is dimmed while the new one loads and hidden
  // once that request fails; the dropdown choices still come from it.
  const staleFilters = applied !== null && (applied.provider !== provider || applied.profile !== profile || applied.suspended !== suspended);
  const hours = report?.hours ?? [];
  const range = (a: number, b: number) => hours.map(h => h.start_ms)
    .filter(h => h >= Math.min(a, b) && h <= Math.max(a, b));
  const duration = !report ? 0 : appliedSelection === null
    ? Math.max(0, (report.until_ms - report.since_ms) / 1000)
    : appliedSelection.reduce((s, h) => s + Math.max(0, Math.min(h + HOUR - 1, report.until_ms) - h + 1) / 1000, 0);
  const rows = useMemo(() => report ? providerRows(report, profiles, duration) : [], [report, profiles, duration]);
  const selection = preview ?? selected;
  const reportPartial = report?.sessions.some(s => s.coverage.full_turn_reports < s.coverage.recorded_turns || (s.coverage.unfinished_turns ?? 0) > 0) ?? false;
  const forecasts = [...rows].sort((a, b) => (a.dry ? 0 : a.tight ? 1 : 2) - (b.dry ? 0 : b.tight ? 1 : 2) || a.name.localeCompare(b.name));
  const providerOptions = [...new Set(Object.values(report?.profile_providers ?? {}))].sort();
  const profileOptions = [...new Set([...(report?.profiles ?? []), ...Object.keys(report?.profile_providers ?? {})])].sort()
    .filter(id => !provider || report?.profile_providers?.[id] === provider);

  useEffect(() => {
    if (!dragging) return;
    const finish = (event: PointerEvent) => {
      const current = drag.current;
      if (!current) return;
      if (event.type === 'pointerup') {
        if (current.start === current.end) choose(current.start, false, false);
        else {
          const values = range(current.start, current.end);
          setSelected(values.length ? values : null);
          anchor.current = values.length ? current.start : null;
        }
      }
      drag.current = null;
      setPreview(null);
      setDragging(false);
    };
    window.addEventListener('pointerup', finish);
    window.addEventListener('pointercancel', finish);
    return () => {
      window.removeEventListener('pointerup', finish);
      window.removeEventListener('pointercancel', finish);
    };
  }, [dragging, hours, selected]);

  function choose(hour: number, shift: boolean, toggle: boolean) {
    const base = selected ?? hours.map(h => h.start_ms);
    if (shift && anchor.current !== null) {
      const values = range(anchor.current, hour);
      setSelected(toggle ? [...new Set([...base, ...values])].sort((a, b) => a - b) : values);
    } else if (toggle) {
      const values = base.includes(hour) ? base.filter(h => h !== hour) : [...base, hour].sort((a, b) => a - b);
      setSelected(values.length ? values : null);
      anchor.current = values.length ? hour : null;
    } else {
      const deselect = selected?.length === 1 && selected[0] === hour;
      setSelected(deselect ? null : [hour]);
      anchor.current = deselect ? null : hour;
    }
  }

  const max = Math.max(1, ...hours.map(h => h.known_cost_usd_ticks));
  return (
    <main aria-busy={loading} className="h-full overflow-auto bg-bg p-4 text-fg md:p-6">
      <div className="mx-auto max-w-6xl space-y-6">
        <h1 className="text-xl font-semibold">{t('Usage Dashboard')}</h1>
        <div className="flex flex-wrap items-center gap-3 rounded-lg border border-line bg-surface p-3 text-sm">
          <label>
            {t('Provider')} <select className="ml-1 rounded border border-line bg-raised p-1" value={provider} onChange={e => {
              const next = e.target.value;
              setProvider(next);
              if (next && profile && report?.profile_providers?.[profile] !== next) setProfile('');
            }}>
              <option value="">{tc('usage filter', 'All')}</option>
              {providerOptions.map(name => <option key={name}>{name}</option>)}
            </select>
          </label>
          <label>
            {t('Profile')} <select className="ml-1 rounded border border-line bg-raised p-1" value={profile} onChange={e => setProfile(e.target.value)}>
              <option value="">{tc('usage filter', 'All')}</option>
              {profileOptions.map(p => <option key={p}>{p}</option>)}
            </select>
          </label>
          <label><input type="checkbox" checked={suspended} onChange={e => setSuspended(e.target.checked)} /> {t('Include suspended sessions')}</label>
          {loading && <span role="status">{t('Loading…')}</span>}
          {selected !== null && <button onClick={() => { setSelected(null); anchor.current = null; }} className="text-accent">{t('Show all 24h')}</button>}
          <button onClick={() => setRefresh(x => x + 1)} className="flex items-center gap-1 rounded border border-line px-2 py-1">
            <RefreshCw className="size-4" /> {t('Refresh')}
          </button>
        </div>
        {error && <p role="alert" className="text-danger">{error}</p>}
        {report && !(staleFilters && error) && <div className={`space-y-6 ${staleFilters ? 'opacity-50' : ''}`}>
          <section className="rounded-lg border border-line bg-surface p-4">
            <h2 className="font-semibold">{t('Last 24 hours')}</h2>
            <div className="mt-4 flex gap-2">
              <div className="flex h-36 flex-col justify-between text-xs text-muted">
                <span>{usd(max / 1e10)}</span><span>{usd(max / 2e10)}</span><span>{usd(0, 0)}</span>
              </div>
              <div className="grid min-w-0 flex-1 touch-none grid-cols-[repeat(24,minmax(0,1fr))] gap-0.5">
                {hours.map(h => <div key={h.start_ms} className="min-w-0">
                  <button
                    aria-label={tf('Hour %s', new Date(h.start_ms).toLocaleTimeString(activeLocale(), { hour: '2-digit', minute: '2-digit' }))}
                    aria-pressed={selection?.includes(h.start_ms) ?? false}
                    className={`flex h-36 w-full items-end border-b-2 ${selection?.includes(h.start_ms) ? 'border-accent bg-accent/10' : 'border-line'}`}
                    onKeyDown={e => {
                      if (e.key === 'Escape') {
                        e.preventDefault(); setSelected(null); anchor.current = null; return;
                      }
                      if (e.key !== 'ArrowLeft' && e.key !== 'ArrowRight') return;
                      e.preventDefault();
                      const index = hours.findIndex(hour => hour.start_ms === h.start_ms);
                      const next = hours[Math.max(0, Math.min(hours.length - 1, index + (e.key === 'ArrowLeft' ? -1 : 1)))];
                      if (e.shiftKey && anchor.current === null) anchor.current = h.start_ms;
                      if (e.shiftKey || e.ctrlKey || e.metaKey) choose(next.start_ms, e.shiftKey, e.ctrlKey || e.metaKey);
                      else { setSelected([next.start_ms]); anchor.current = next.start_ms; }
                      const buttons = e.currentTarget.closest('.grid')?.querySelectorAll<HTMLButtonElement>('button');
                      buttons?.[hours.indexOf(next)]?.focus();
                    }}
                    onClick={e => { if (e.detail === 0) choose(h.start_ms, e.shiftKey, e.ctrlKey || e.metaKey); }}
                    onPointerDown={e => {
                      if (e.shiftKey || e.ctrlKey || e.metaKey) return;
                      drag.current = { start: h.start_ms, end: h.start_ms };
                      setDragging(true);
                      if (e.currentTarget.hasPointerCapture?.(e.pointerId)) e.currentTarget.releasePointerCapture(e.pointerId);
                    }}
                    onPointerEnter={() => {
                      if (drag.current) {
                        drag.current.end = h.start_ms;
                        setPreview(range(drag.current.start, h.start_ms));
                      }
                    }}
                    onPointerUp={e => {
                      if (drag.current) {
                        if (drag.current.start === drag.current.end) choose(drag.current.start, false, false);
                        else {
                          const values = range(drag.current.start, drag.current.end);
                          setSelected(values.length ? values : null);
                          anchor.current = values.length ? drag.current.start : null;
                        }
                        drag.current = null;
                        setDragging(false);
                        setPreview(null);
                      } else {
                        choose(h.start_ms, e.shiftKey, e.ctrlKey || e.metaKey);
                      }
                    }}
                  >
                    <span className={`w-full ${h.has_unknown_cost ? 'border border-dashed border-warn bg-warn/30' : 'bg-accent'}`}
                      style={{ height: `${Math.max(h.has_unknown_cost ? 5 : 0, h.known_cost_usd_ticks / max * 100)}%` }} />
                  </button>
                  <div className="h-6 text-center text-xs text-warn">
                    {(report.role_changes ?? []).map((c, i) => Math.floor(c.changed_at_ms / HOUR) * HOUR === h.start_ms ? pins(i) : null)}
                  </div>
                  <div className="overflow-hidden text-[9px] text-muted">{new Date(h.start_ms).toLocaleTimeString(activeLocale(), { hour: 'numeric' })}</div>
                </div>)}
              </div>
            </div>
            {!!report.role_changes?.length && <div className="mt-3 text-sm">
              <h3 className="font-medium">{t('Role changes on timeline')}</h3>
              {report.role_changes.map((change, i) => {
                const start = Math.floor(change.changed_at_ms / HOUR) * HOUR;
                const postChange = hours.filter(h => h.start_ms >= start).map(h => h.start_ms);
                const active = appliedSelection !== null && appliedSelection.length === postChange.length && postChange.every(h => appliedSelection.includes(h));
                const isSelected = selected !== null && selected.length === postChange.length && postChange.every(h => selected.includes(h));
                return <button key={change.id} aria-pressed={active} className={`block rounded px-1 py-1 text-left text-accent ${active ? 'bg-accent/15 font-semibold' : ''}`}
                  onClick={() => { const clear = isSelected || !postChange.length; setSelected(clear ? null : postChange); anchor.current = clear ? null : start; }}>
                  {pins(i)} {new Date(change.changed_at_ms).toLocaleTimeString(activeLocale(), { hour: '2-digit', minute: '2-digit' })} {change.summary}
                </button>;
              })}
            </div>}
          </section>
          <section className="rounded-lg border border-line bg-surface p-4 text-sm">
            {tf(
              'Total %s · %s · estimated API USD',
              costText(report.cost_usd_ticks, reportPartial),
              appliedSelection === null
                ? t('Last 24h')
                : tn(appliedSelection.length, '%d selected hour', '%d selected hours', appliedSelection.length),
            )}
          </section>
          <section className="overflow-x-auto rounded-lg border border-line bg-surface p-4">
            <h2 className="font-semibold"><button type="button" aria-expanded={paceExpanded} onClick={() => setPaceExpanded(value => !value)}>{paceExpanded ? '▾' : '▸'} {t('Weekly Pace')}</button></h2>
            {!paceExpanded && <div className="truncate text-sm text-muted">{forecasts.length ? <>{t('Forecast: ')}{forecasts.map((row, i) => <Fragment key={row.name}>{i > 0 && ', '}<span className={row.dry ? 'text-danger' : row.tight ? 'text-warn' : 'text-muted'}>{row.name} {row.forecast}</span></Fragment>)}</> : t('Forecast: none')}</div>}
            {paceExpanded && <>
            <div className={`${columns} pb-2 text-xs text-muted`}>
              <span>{t('Provider')}</span><span className="flex justify-between"><span>0%</span><span>100%</span><span>200%+</span></span>
              <span>{t('Pace')}</span><span>{t('Tank / Share')}</span><span>{t('Est $')}</span><span>{t('Forecast / Models')}</span>
            </div>
            {rows.map(row => <div key={row.name} className="border-t border-line py-3">
              <button aria-expanded={expanded.has(row.name)} onClick={() => setExpanded(old => {
                const next = new Set(old);
                next.has(row.name) ? next.delete(row.name) : next.add(row.name);
                return next;
              })} className={`${columns} w-full text-left text-sm`}>
                <span>{expanded.has(row.name) ? '▾' : '▸'} {row.name} <span className="text-muted">{row.hasQuota ? `×${row.accountCount}` : 'API'}</span></span> {/* l10n-ignore: API is written the same in every language */}
                <Gauge pace={row.pace} payg={!row.hasQuota} />
                <span>{row.pace === null ? (row.hasQuota ? tc('usage pace', 'unknown') : t('payg')) : `${row.partial ? '~' : ''}${row.pace}%`}</span>
                <span>{row.tank === null ? (row.hasQuota ? '—' : '∞') : `${Math.round(row.tank)}%`}</span>
                <span>{row.estimatedCost}</span><span className={row.dry ? 'text-danger' : undefined}>{row.forecast}</span>
              </button>
              {expanded.has(row.name) && row.roles.map(role => <div key={role.name} className={`${columns} mt-3 text-xs`}>
                <span className="pl-4">{role.name}</span><Gauge pace={role.pace} thin />
                <span>{role.pace === null ? (row.hasQuota ? tc('usage pace', 'unknown') : t('payg')) : `${role.pace}%`}</span><span>{tf('%d%% share', role.share)}</span><span>{role.unknownCost && role.cost === 0 ? '?' : `${usd(role.cost / 1e10)}${role.unknownCost ? '+' : ''}`}</span>
                <span>{role.models.map(m => `${m.model ?? t('Unknown')}${m.unreported_turns ? ` (${tn(m.unreported_turns, '%d unreported', '%d unreported', m.unreported_turns)})` : ''}`).join(', ')}</span>
              </div>)}
            </div>)}
            </>}
          </section>
          {!!report.internal_usage?.length && <section className="rounded-lg border border-line bg-surface p-4">
            <h2 className="font-semibold">{t('Mjolnir internal work')}</h2>
            <p className="mt-1 text-xs text-muted">{t('Model calls Mjolnir makes for itself, such as permission reviews and handoff summaries.')}</p>
            <div className="mt-3 overflow-x-auto"><table className="w-full text-sm"><thead><tr className="text-left text-muted"><th>{t('Purpose / Model / Profile')}</th><th className="px-2 py-2 text-right tabular-nums">{t('Calls')}</th><th className="px-2 py-2 text-right tabular-nums">{t('Est $')}</th><th className="px-2 py-2 text-right tabular-nums">{t('Tokens')}</th></tr></thead>
              <tbody>{report.internal_usage.map((usage, index) => <Fragment key={`${usage.profile}-${usage.purpose}-${index}`}>
                <tr className="border-t border-line"><th className="py-2 text-left">{internalPurposeLabels[usage.purpose]?.() ?? usage.purpose.replaceAll('_', ' ')} · {usage.profile}</th><td className="px-2 py-2 text-right tabular-nums">{usage.calls.toLocaleString(activeLocale())}</td><td className="px-2 py-2 text-right tabular-nums">{costText(usage.cost_usd_ticks, usage.models.some(m => (m.unreported_turns ?? 0) > 0))}</td><td className="px-2 py-2 text-right tabular-nums">{tokenText(tokenSum(usage.models, ['total_tokens']), counterPartial(usage.models, ['total_tokens'], false))}</td></tr>
                {usage.models.map((m, i) => <tr key={i} className="border-t border-line/40 text-muted"><th className="py-2 pl-6 text-left font-normal">{m.model ?? t('Unknown model')}</th><td /><td className="px-2 py-2 text-right tabular-nums">{costText(m.cost_usd_ticks, (m.unreported_turns ?? 0) > 0)}</td><td className="px-2 py-2 text-right tabular-nums">{tokenText(tokenSum([m], ['total_tokens']), counterPartial([m], ['total_tokens'], false))}</td></tr>)}
              </Fragment>)}</tbody></table></div>
          </section>}
          {!!report.agent_usage?.length && <section className="rounded-lg border border-line bg-surface p-4">
            <h2 className="font-semibold">{t('Usage by Role')}</h2>
            <div className="mt-3 overflow-x-auto"><table className="w-full text-sm"><thead><tr className="text-left text-muted"><th>{t('Role / Model')}</th><th className="px-2 py-2 text-right tabular-nums">{t('Est $')}</th><th className="px-2 py-2 text-right tabular-nums">{t('Tokens')}</th><th /></tr></thead>
              <tbody>{report.agent_usage.map(role => <Fragment key={role.role}>
                <tr className="border-t border-line"><th className="py-2 text-left">{roleLabels[role.role]?.() ?? role.role.replaceAll('_', ' ')}</th><td className="px-2 py-2 text-right tabular-nums">{costText(role.cost_usd_ticks, role.models.some(m => (m.unreported_turns ?? 0) > 0))}</td><td className="px-2 py-2 text-right tabular-nums">{tokenText(tokenSum(role.models, ['total_tokens']), counterPartial(role.models, ['total_tokens'], false))}</td><td /></tr>
                {role.models.map((m, i) => <tr key={i} className="border-t border-line/40 text-muted"><th className="py-2 pl-6 text-left font-normal">{m.model ?? t('Unknown model')}</th><td className="px-2 py-2 text-right tabular-nums">{costText(m.cost_usd_ticks, (m.unreported_turns ?? 0) > 0)}</td><td className="px-2 py-2 text-right tabular-nums">{tokenText(tokenSum([m], ['total_tokens']), counterPartial([m], ['total_tokens'], false))}</td><td className="pl-3">{(m.unreported_turns ?? 0) > 0 && tn(m.unreported_turns ?? 0, '%d unreported', '%d unreported', m.unreported_turns ?? 0)}</td></tr>)}
              </Fragment>)}</tbody></table></div>
          </section>}
          <section className="rounded-lg border border-line bg-surface p-4">
            <h2 className="font-semibold">{t('Sessions')}</h2>
            <div className="mt-3 overflow-x-auto">
              <table aria-label={t('Sessions')} className="w-full border-collapse text-sm">
                <thead><tr className="text-xs text-muted">
                  <th scope="col" className="px-2 py-2 text-left">{t('Session / Model')}</th>
                  <th scope="col" className="px-2 py-2 text-left">{t('Profile')}</th>
                  {[t('Est $'), t('Tokens'), t('Input'), t('Output'), t('Cached')].map(label => <th key={label} scope="col" className="px-2 py-2 text-right tabular-nums">{label}</th>)}
                  <th scope="col" className="px-2 py-2 text-left">{t('Coverage')}</th>
                </tr></thead>
                <tbody>
                  {report.sessions.length === 0 && <tr><td colSpan={8} className="border-t border-line px-2 py-3 text-muted">{t('No sessions match these filters.')}</td></tr>}
                  {report.sessions.map(s => {
                    const partial = s.coverage.full_turn_reports < s.coverage.recorded_turns || (s.coverage.unfinished_turns ?? 0) > 0;
                    const isExpanded = expandedSessions.has(s.session_id);
                    return <Fragment key={s.session_id}>
                      <tr className="border-t border-line bg-raised/40">
                        <th scope="row" className="px-2 py-2 text-left font-medium text-fg">{s.models.length > 0 ? <button type="button" aria-expanded={isExpanded} aria-label={isExpanded ? tf('Collapse %s', s.title) : tf('Expand %s', s.title)} onClick={() => setExpandedSessions(old => {
                          const next = new Set(old); next.has(s.session_id) ? next.delete(s.session_id) : next.add(s.session_id); return next;
                        })}>{isExpanded ? '▾' : '▸'}</button> : <span aria-hidden="true" className="inline-block w-3" />} {s.title} {s.suspended && <span className="rounded bg-raised px-1.5 py-0.5 text-xs text-warn">{t('Suspended')}</span>}</th>
                        <td className="px-2 py-2 text-left">{s.profile}</td>
                        <td className="px-2 py-2 text-right tabular-nums">{costText(s.cost_usd_ticks, partial)}</td>
                        <td className="px-2 py-2 text-right tabular-nums">{tokenText(tokenSum(s.models, ['total_tokens']), counterPartial(s.models, ['total_tokens'], partial))}</td>
                        <td className="px-2 py-2 text-right tabular-nums">{tokenText(tokenSum(s.models, ['input_tokens']), counterPartial(s.models, ['input_tokens'], partial))}</td>
                        <td className="px-2 py-2 text-right tabular-nums">{tokenText(tokenSum(s.models, ['output_tokens']), counterPartial(s.models, ['output_tokens'], partial))}</td>
                        <td title={cachedTitle(s.models)} className="px-2 py-2 text-right tabular-nums">{tokenText(tokenSum(s.models, ['cached_read_tokens', 'cached_write_tokens']), counterPartial(s.models, ['cached_read_tokens', 'cached_write_tokens'], partial))}</td>
                        <td className="px-2 py-2 text-left text-xs text-muted">{tf('%d sub · %d/%d turns', s.subagent_count, s.coverage.full_turn_reports, s.coverage.recorded_turns)}{(s.coverage.unfinished_turns ?? 0) > 0 ? ` · ${tn(s.coverage.unfinished_turns ?? 0, '%d active', '%d active', s.coverage.unfinished_turns ?? 0)}` : ''}</td>
                      </tr>
                      {isExpanded && s.models.map((m, i) => <tr key={i} className="border-t border-line/40 text-xs text-muted">
                        <th scope="row" className="py-2 pl-6 pr-2 text-left font-normal">{i === s.models.length - 1 ? '└─' : '├─'} {m.model ?? t('Unknown model')}</th>
                        <td />
                        <td className="px-2 py-2 text-right tabular-nums">{costText(m.cost_usd_ticks, (m.unreported_turns ?? 0) > 0)}</td>
                        <td className="px-2 py-2 text-right tabular-nums">{tokenText(tokenSum([m], ['total_tokens']), counterPartial([m], ['total_tokens'], false))}</td>
                        <td className="px-2 py-2 text-right tabular-nums">{tokenText(tokenSum([m], ['input_tokens']), counterPartial([m], ['input_tokens'], false))}</td>
                        <td className="px-2 py-2 text-right tabular-nums">{tokenText(tokenSum([m], ['output_tokens']), counterPartial([m], ['output_tokens'], false))}</td>
                        <td title={cachedTitle([m])} className="px-2 py-2 text-right tabular-nums">{tokenText(tokenSum([m], ['cached_read_tokens', 'cached_write_tokens']), counterPartial([m], ['cached_read_tokens', 'cached_write_tokens'], false))}</td>
                        <td className="px-2 py-2 text-left text-xs text-muted">{[(m.unreported_turns ?? 0) > 0 ? tn(m.unreported_turns ?? 0, '%d unreported', '%d unreported', m.unreported_turns ?? 0) : '', (m.totals.thought_tokens?.tokens ?? 0) > 0 ? tf('thought: %s', m.totals.thought_tokens.tokens.toLocaleString(activeLocale())) : ''].filter(Boolean).join(' · ')}</td>
                      </tr>)}
                    </Fragment>;
                  })}
                </tbody>
              </table>
            </div>
          </section>
        </div>}
      </div>
    </main>
  );
}
