import type { CostUsdTicks, ModelUsageEstimate, SessionUsageReport } from '../../api/types';
import { activeLocale, t, tc, tf } from '../../l10n';

/** An amount in US dollars: the dollar sign first, then the active language's decimal mark (`$3.00`, `$3,00`). */
export function usd(dollars: number, digits = 2): string {
  const amount = dollars.toLocaleString(activeLocale(), {
    minimumFractionDigits: digits,
    maximumFractionDigits: digits,
    useGrouping: false,
  });
  return `$${amount}`;
}

export const ticks = (cost: CostUsdTicks) => 'Ok' in cost ? cost.Ok : 0;
export const money = (cost: CostUsdTicks) => 'Ok' in cost ? usd(cost.Ok / 1e10) : t('Unknown');

function allocate(values: number[], total: number): number[] {
  const sum = values.reduce((a, b) => a + b, 0);
  if (!sum) return values.map(() => 0);
  const raw = values.map(v => v / sum * total);
  const result = raw.map(Math.floor);
  const order = raw.map((v, i) => ({ i, remainder: v - result[i] }))
    .sort((a, b) => b.remainder - a.remainder || a.i - b.i);
  const missing = total - result.reduce((a, b) => a + b, 0);
  for (let i = 0; i < missing; i++) result[order[i].i]++;
  return result;
}

function mergeModels(models: ModelUsageEstimate[]): ModelUsageEstimate[] {
  const merged = new Map<string | null, ModelUsageEstimate>();
  for (const model of models) {
    let target = merged.get(model.model);
    if (!target) {
      target = { model: model.model, totals: {}, cost_usd_ticks: { Ok: 0 }, unreported_turns: 0 };
      merged.set(model.model, target);
    }
    target.cost_usd_ticks = 'Ok' in target.cost_usd_ticks && 'Ok' in model.cost_usd_ticks
      ? { Ok: target.cost_usd_ticks.Ok + model.cost_usd_ticks.Ok } : { Err: null };
    target.unreported_turns = (target.unreported_turns ?? 0) + (model.unreported_turns ?? 0);
    for (const [key, value] of Object.entries(model.totals)) {
      const old = target.totals[key] ?? { tokens: 0, reported_turns: 0 };
      target.totals[key] = { tokens: old.tokens + value.tokens, reported_turns: old.reported_turns + value.reported_turns };
    }
  }
  return [...merged.values()];
}

export const roleLabels: Record<string, () => string> = {
  primary: () => t('Primary agents'), orchestrator: () => t('Orchestrators'), subtle: () => t('Subtle subagents'),
  straightforward: () => t('Straightforward subagents'), oracle: () => t('Oracles'), reviewer: () => t('Reviewers'),
  subagent: () => t('Other subagents'), unclassified_subagent: () => t('Unclassified subagents'),
  internal_guardian: () => t('Permission Guardian'), internal_compaction: () => t('Handoff summaries'),
  internal_utility: () => t('Other utility work'),
};

export const internalPurposeLabels: Record<string, () => string> = {
  guardian: () => t('Permission Guardian'), compaction: () => t('Handoff summaries'),
  utility: () => t('Other utility work'),
};

export interface ProviderRow {
  key: string;
  usageBilled: boolean;
  accountCount: number;
  estimatedCost: string;
  name: string;
  pace: number | null;
  partial: boolean;
  tank: number | null;
  forecast: string;
  /** The forecast says the quota runs dry. */
  dry: boolean;
  tight: boolean;
  roles: { name: string; share: number; pace: number | null; cost: number; unknownCost: boolean; models: ModelUsageEstimate[] }[];
}

export function providerRows(report: SessionUsageReport, duration: number, nowSeconds: number): ProviderRow[] {
  const ids = new Set([
    ...(report.quota_usage ?? []).map(q => q.profile),
    ...(report.profile_role_usage ?? []).map(r => r.profile),
    ...(report.profile_usage ?? []).map(r => r.profile),
    ...(report.internal_usage ?? []).map(u => u.profile),
  ]);
  const groups = new Map<string | null, (string | null)[]>();
  const providers = new Map(Object.entries(report.profile_providers ?? {}));
  for (const id of ids) {
    const name = id === null ? null : providers.get(id)?.trim() || '';
    groups.set(name, [...(groups.get(name) ?? []), id]);
  }
  return [...groups].map(([provider, members]) => {
    const key = JSON.stringify(provider);
    const name = provider === null ? t('Unattributed profile') : provider || t('Unknown');
    const readings = (report.quota_usage ?? []).filter(q => members.includes(q.profile));
    const usage = readings.filter(q => !q.no_allowance);
    const quotaMembers = usage.map(q => q.profile);
    const weekly = quotaMembers.flatMap(id => {
      const projection = (report.quota_projections ?? []).find(p => p.profile_id === id
        && (p.is_weekly_window !== undefined ? p.is_weekly_window : !p.is_short_window && /^(week|weekly|7d)(\s|$)/i.test(p.window_label)));
      return projection ? [projection] : [];
    });
    const measured = (q: typeof usage[number]) => q.consumed_basis_points !== null && (q.covered_seconds ?? duration) >= 60;
    const measurable = usage.filter(measured);
    const rate = (samples: typeof usage, equal: boolean) => {
      let weight = 0;
      let sum = 0;
      for (const q of samples) {
        const seconds = q.covered_seconds ?? duration;
        if (!equal && q.plan_weights) {
          weight += q.plan_weights.price_seconds / seconds;
          sum += q.plan_weights.price_basis_points / seconds;
        } else {
          const price = equal ? 1 : q.monthly_price_usd!;
          weight += price;
          sum += price * q.consumed_basis_points! / seconds;
        }
      }
      return weight ? Math.round(sum / weight * 604800 / 100) : null;
    };
    const pace = rate(measurable, measurable.some(q => !q.monthly_price_usd && !q.plan_weights));
    const partial = measurable.length > 0 && (measurable.some(q => q.partial
      || (q.covered_seconds !== undefined && q.covered_seconds < duration)) || usage.length > measurable.length);
    // Forecast only from subscriptions with both readings and a live balance.
    const current = new Map(Object.entries(report.live_quota_usage ?? {}));
    const balancesByProfile = usage.map(q => current.get(q.profile) ?? q);
    const live = balancesByProfile.filter(q => measured(q) && weekly.some(p => p.profile_id === q.profile));
    const selected = weekly.filter(p => live.some(q => q.profile === p.profile_id));
    const weights = new Map(balancesByProfile.map(q => [q.profile, q.monthly_price_usd ?? 0]));
    function balance(accounts: typeof weekly) {
      const equal = accounts.some(p => !weights.get(p.profile_id));
      const weight = (id: string) => equal ? 1 : weights.get(id)!;
      const totalWeight = accounts.reduce((s, p) => s + weight(p.profile_id), 0);
      const left = accounts.reduce((s, p) => s + p.remaining_percent * weight(p.profile_id), 0);
      return { weight, totalWeight, equal, tank: totalWeight ? left / totalWeight : null };
    }
    const tank = balance(weekly).tank;
    const { weight, totalWeight, equal, tank: forecastTank } = balance(selected);
    const forecastPace = rate(live, equal);
    const usageBilled = readings.length === members.length && usage.length === 0;
    let forecast = usageBilled ? t('usage-billed') : usage.length ? t('unavailable') : t('unmeasured');
    let dryForecast = false;
    if (forecastPace === 0) forecast = tc('usage forecast', 'idle');
    if (forecastPace !== null && forecastPace > 0 && forecastTank !== null) {
      let remaining = forecastTank;
      let last = 0;
      let dry: number | null = null;
      let actualUnused = 0;
      const seenReset = new Set<string>();
      const balances = new Map(selected.map(p => [p.profile_id, p.remaining_percent * weight(p.profile_id) / totalWeight]));
      const events = selected.flatMap(p => {
        if (p.resets_at_epoch_seconds == null || p.resets_at_epoch_seconds <= nowSeconds) return [];
        const result: { t: number; cap: number; id: string }[] = [];
        for (let t = (p.resets_at_epoch_seconds - nowSeconds) / 3600; t <= 168; t += 168) {
          result.push({ t, cap: 100 * weight(p.profile_id) / totalWeight, id: p.profile_id });
        }
        return result;
      }).sort((a, b) => a.t - b.t);
      for (const event of [...events, { t: 168, cap: 0, id: '' }]) {
        let burn = (event.t - last) * forecastPace / 168;
        if (remaining <= burn) {
          dry = last + remaining * 168 / forecastPace;
          break;
        }
        remaining -= burn;
        while (burn > 1e-10) {
          const active = selected.filter(p => (balances.get(p.profile_id) ?? 0) > 1e-10);
          if (!active.length) break;
          const activeWeight = active.reduce((sum, p) => sum + weight(p.profile_id), 0);
          const initialBurn = burn;
          for (const p of active) {
            const old = balances.get(p.profile_id)!;
            const consumed = Math.min(old, initialBurn * weight(p.profile_id) / activeWeight);
            balances.set(p.profile_id, old - consumed);
            burn -= consumed;
          }
        }
        if (event.id) {
          const balance = balances.get(event.id)!;
          if (!seenReset.has(event.id)) {
            actualUnused += balance;
            seenReset.add(event.id);
          }
          remaining += event.cap - balance;
          balances.set(event.id, event.cap);
        }
        last = event.t;
      }
      if (dry !== null) {
        const minutes = Math.ceil(dry * 60);
        dryForecast = true;
        forecast = minutes === 0 ? t('dry now') : minutes >= 1440
          ? tf('dry in %dd %dh', Math.floor(minutes / 1440), Math.floor(minutes % 1440 / 60))
          : tf('dry in %dh %dm', Math.floor(minutes / 60), minutes % 60);
      } else {
        for (const p of selected) {
          if (!seenReset.has(p.profile_id)) actualUnused += balances.get(p.profile_id) ?? 0;
        }
        const unused = Math.min(Math.round(actualUnused), Math.round(forecastTank));
        forecast = forecastPace > 105 ? t('tight · safe 7d')
          : (unused >= 20 || (forecastPace < 80 && unused > 0)) ? tf('slack · ~%d%% unused', unused)
            : t('on pace · safe');
      }
    }
    const profileUsage = (report.profile_usage ?? []).filter(p => members.includes(p.profile));
    const internalUsage = (report.internal_usage ?? []).filter(u => members.includes(u.profile));
    const unknown = profileUsage.some(p => 'Err' in p.cost_usd_ticks) || internalUsage.some(u => 'Err' in u.cost_usd_ticks);
    const isPartial = profileUsage.some(p => p.coverage.full_turn_reports < p.coverage.recorded_turns || (p.coverage.unfinished_turns ?? 0) > 0);
    const internalCost = internalUsage.reduce((sum, u) => sum + ticks(u.cost_usd_ticks), 0);
    const estimatedCost = unknown ? '?' : `${usd((profileUsage.reduce((sum, p) => sum + ticks(p.cost_usd_ticks), 0) + internalCost) / 1e10)}${isPartial ? '+' : ''}`;
    const roleMap = new Map<string, { cost: number; tokens: number; subCost: number; subTokens: number; unknownCost: boolean; models: ModelUsageEstimate[] }>();
    for (const role of report.profile_role_usage ?? []) {
      if (!members.includes(role.profile)) continue;
      const entry = roleMap.get(role.role) ?? { cost: 0, tokens: 0, subCost: 0, subTokens: 0, unknownCost: false, models: [] };
      for (const model of role.models) {
        entry.cost += ticks(model.cost_usd_ticks);
        if (role.profile !== null && quotaMembers.includes(role.profile)) entry.subCost += ticks(model.cost_usd_ticks);
        entry.unknownCost ||= 'Err' in model.cost_usd_ticks || (model.unreported_turns ?? 0) > 0;
      }
      entry.models.push(...role.models);
      const tokens = role.models.reduce((s, m) => s + (m.totals.total_tokens?.tokens ?? 0), 0);
      entry.tokens += tokens;
      if (role.profile !== null && quotaMembers.includes(role.profile)) entry.subTokens += tokens;
      roleMap.set(role.role, entry);
    }
    for (const usage of internalUsage) {
      const role = `internal_${usage.purpose}`;
      const entry = roleMap.get(role) ?? { cost: 0, tokens: 0, subCost: 0, subTokens: 0, unknownCost: false, models: [] };
      for (const model of usage.models) {
        entry.cost += ticks(model.cost_usd_ticks);
        entry.subCost += ticks(model.cost_usd_ticks);
        entry.tokens += model.totals.total_tokens?.tokens ?? 0;
        entry.subTokens += model.totals.total_tokens?.tokens ?? 0;
        entry.unknownCost ||= 'Err' in model.cost_usd_ticks || (model.unreported_turns ?? 0) > 0;
      }
      entry.models.push(...usage.models);
      roleMap.set(role, entry);
    }
    const entries = [...roleMap];
    const useCost = entries.some(([, r]) => r.cost > 0);
    const vals = entries.map(([, r]) => useCost ? r.cost : r.tokens);
    const shares = allocate(vals, 100);
    const useSubCost = entries.some(([, r]) => r.subCost > 0);
    const subVals = entries.map(([, r]) => useSubCost ? r.subCost : r.subTokens);
    const paces = pace === null ? null : allocate(subVals, pace);
    const roles = entries.map(([role, r], i) => ({
      name: roleLabels[role]?.() ?? role.replaceAll('_', ' '), share: shares[i], pace: paces === null ? null : paces[i],
      cost: r.cost, unknownCost: r.unknownCost, models: mergeModels(r.models),
    }));
    if (!subVals.some(v => v > 0) && pace !== null && pace > 0) {
      roles.push({ name: t('External / untracked'), share: vals.some(v => v > 0) ? 0 : 100, pace, cost: 0, unknownCost: false, models: [] });
    }
    return { key, name, pace, partial, tank, forecast, dry: dryForecast, tight: !dryForecast && forecastPace !== null && forecastPace > 105, roles, usageBilled, accountCount: quotaMembers.length, estimatedCost };
  });
}
