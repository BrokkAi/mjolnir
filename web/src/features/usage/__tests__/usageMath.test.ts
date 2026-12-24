import { describe, expect, it } from 'vitest';
import type { SessionUsageReport } from '../../../api/types';
import { providerRows } from '../usageMath';

function projectedForecast(pace: number, accounts: { remaining: number; resetHours: number }[]) {
  const r = report();
  r.profiles = accounts.map((_, i) => `account-${i}`);
  r.profile_providers = Object.fromEntries(r.profiles.map(id => [id, "OpenAI"]));
  r.quota_usage = r.profiles.map(profile => ({ profile, consumed_basis_points: pace * 100, covered_seconds: 604800, partial: false, monthly_price_usd: 100 }));
  r.quota_projections = accounts.map((account, i) => ({
    profile_id: r.profiles[i], window_label: 'Weekly', remaining_percent: account.remaining,
    resets_at_epoch_seconds: account.resetHours * 3600, observed_pct_per_hour: null,
    sustainable_pct_per_hour: null, pace_ratio: null, projected_exhaustion_epoch_seconds: null,
  }));
  return providerRows(r, 604800, 0)[0];
}

describe('simulated unused quota', () => {
  it('does not count burned initial balances across staggered resets', () => {
    const row = projectedForecast(54, [
      { remaining: 0, resetHours: 24 },
      ...[48, 72, 96, 120, 144].map(resetHours => ({ remaining: 13.2, resetHours })),
    ]);
    expect(row.tank).toBeCloseTo(11);
    expect(row.forecast).toBe('on pace · safe');
  });
  it('reports the low balance left at a soon reset', () => {
    expect(projectedForecast(54, [{ remaining: 11, resetHours: 24 }]).forecast).toBe('slack · ~3% unused');
  });
  it('reports unused quota at a soon reset even at an on-pace rate', () => {
    expect(projectedForecast(90, [{ remaining: 90, resetHours: 24 }]).forecast).toBe('slack · ~77% unused');
  });
  it('reports the unused balance at the end of a fresh weekly tank', () => {
    expect(projectedForecast(60, [{ remaining: 100, resetHours: 168 }]).forecast).toBe('slack · ~40% unused');
  });
});
function report(): SessionUsageReport { return { since_ms: 0, until_ms: 3600000, hours: [], profiles: ['a','b'], profile_providers: {a:'OpenAI', b:'OpenAI'}, sessions: [], cost_usd_ticks: {Ok:0}, quota_usage: [ {profile:'a', consumed_basis_points: 100, covered_seconds: 6048, partial:false, monthly_price_usd:100}, {profile:'b', consumed_basis_points:200, covered_seconds:6048, partial:false, monthly_price_usd:300} ] }; }
describe('provider pace', () => {
  it('shows a removed API profile without counting a subscription', () => {
    const r = report();
    r.quota_usage = [{ profile: 'former', no_allowance: true, consumed_basis_points: null, partial: false, monthly_price_usd: null }];
    expect(providerRows(r, 3600, 0)).toMatchObject([{ name: 'Unknown', accountCount: 0, usageBilled: true }]);
  });
  it('keeps API billing for selected hours despite a current weekly balance', () => {
    const r = report();
    r.quota_usage = [{ profile: 'a', no_allowance: true, consumed_basis_points: null, partial: false, monthly_price_usd: null }];
    r.quota_projections = [{ profile_id: 'a', window_label: 'Weekly', remaining_percent: 90, resets_at_epoch_seconds: null,
      observed_pct_per_hour: null, sustainable_pct_per_hour: null, pace_ratio: null, projected_exhaustion_epoch_seconds: null }];
    expect(providerRows(r, 3600, 0)).toMatchObject([{ accountCount: 0, usageBilled: true, tank: null, forecast: 'usage-billed' }]);
  });
  it('weights covered rates by plan price and marks partial coverage', () => { const row = providerRows(report(), 7200, 0)[0]; expect(row.pace).toBe(175); expect(row.partial).toBe(true); });
  it('keeps historical pace but forecasts only against matching weekly balances', () => { const r = report(); r.quota_projections = [{profile_id:'a', window_label:'5h', is_short_window:true, remaining_percent:0, resets_at_epoch_seconds:1, observed_pct_per_hour:null,sustainable_pct_per_hour:null,pace_ratio:null,projected_exhaustion_epoch_seconds:null}, {profile_id:'a',window_label:'Weekly',remaining_percent:100,resets_at_epoch_seconds:3600,observed_pct_per_hour:null,sustainable_pct_per_hour:null,pace_ratio:null,projected_exhaustion_epoch_seconds:null}]; const row = providerRows(r, 6048, 0)[0]; expect(row.tank).toBe(100); expect(row.pace).toBe(175); expect(row.forecast).toBe('slack · ~99% unused'); });
  it('allocates rounded role pace and shares and displays external usage', () => { const r = report(); expect(providerRows(r, 6048, 0)[0].roles[0].name).toBe('External / untracked'); r.profile_role_usage = ['primary','oracle','reviewer'].map(role => ({profile:'a', role, cost_usd_ticks:{Ok:1}, models:[{model:role, cost_usd_ticks:{Ok:1}, totals:{}}]})); const row = providerRows(r, 6048, 0)[0]; expect(row.roles.reduce((n,x) => n+(x.pace ?? 0),0)).toBe(row.pace); expect(row.roles.reduce((n,x) => n+x.share,0)).toBe(100); });
});
it('does not invent quota when an empty account resets', () => {
  const r = report();
  r.quota_usage!.forEach(q => { q.monthly_price_usd = 100; q.consumed_basis_points = 175; });
  const projection = (profile_id: string, remaining_percent: number, resets_at_epoch_seconds: number | null) => ({
    profile_id, remaining_percent, resets_at_epoch_seconds, window_label: 'Weekly', observed_pct_per_hour: null,
    sustainable_pct_per_hour: null, pace_ratio: null, projected_exhaustion_epoch_seconds: null,
  });
  r.quota_projections = [projection('a', 0, 24 * 3600), projection('b', 100, null)];
  expect(providerRows(r, 6048, 0)[0].forecast).toBe('dry in 4d 0h');
});
it('merges the same model across provider accounts', () => {
  const r = report();
  r.profile_role_usage = ['a', 'b'].map(profile => ({
    profile, role: 'primary', cost_usd_ticks: { Ok: 5 },
    models: [{ model: 'gpt', cost_usd_ticks: { Ok: 5 }, unreported_turns: 1, totals: { input: { tokens: 7, reported_turns: 1 } } }],
  }));
  const role = providerRows(r, 6048, 0)[0].roles[0];
  expect(role.name).toBe('Primary agents');
  expect(role.models).toEqual([{ model: 'gpt', cost_usd_ticks: { Ok: 10 }, unreported_turns: 2, totals: { input: { tokens: 14, reported_turns: 2 } } }]);
});
it('groups by resolved quota provider before harness kind', () => {
  const r = report(); r.profiles = ['a', 'b', 'c'];
  r.profile_providers = { a: ' DeepSeek ', b: 'Anthropic', c: 'Anthropic' };
  r.quota_usage = r.profiles.map(profile => ({ profile, consumed_basis_points: 100, covered_seconds: 6048, partial: false, monthly_price_usd: 100 }));
  expect(providerRows(r, 6048, 0).map(row => [row.name, row.accountCount])).toEqual([['DeepSeek', 1], ['Anthropic', 2]]);
});
it('retains priced model costs for role shares when another model is unknown', () => {
  const r = report();
  r.profile_role_usage = [
    { profile: 'a', role: 'primary', cost_usd_ticks: { Err: null }, models: [{ model: 'priced', totals: {}, cost_usd_ticks: { Ok: 30000000000 } }, { model: 'unknown', totals: {}, cost_usd_ticks: { Err: null } }] },
    { profile: 'a', role: 'oracle', cost_usd_ticks: { Ok: 10000000000 }, models: [{ model: 'other', totals: {}, cost_usd_ticks: { Ok: 10000000000 } }] },
  ];
  expect(providerRows(r, 6048, 0)[0].roles.map(role => [role.cost, role.unknownCost, role.share, role.pace])).toEqual([[30000000000, true, 75, 131], [10000000000, false, 25, 44]]);
});
it('uses total tokens alone for fallback shares', () => {
  const r = report(); const total = (tokens: number) => ({ tokens, reported_turns: 1 });
  r.profile_role_usage = [
    { profile: 'a', role: 'primary', cost_usd_ticks: { Err: null }, models: [{ model: 'a', cost_usd_ticks: { Err: null }, totals: { input_tokens: total(90), output_tokens: total(10), total_tokens: total(100) } }] },
    { profile: 'a', role: 'oracle', cost_usd_ticks: { Err: null }, models: [{ model: 'b', cost_usd_ticks: { Err: null }, totals: { total_tokens: total(100) } }] },
  ];
  expect(providerRows(r, 6048, 0)[0].roles.map(role => role.share)).toEqual([50, 50]);
});
it('forecasts exhaustion at an on-pace rate with a low tank', () => {
  const r = report(); r.profiles = ['a']; r.quota_usage = [r.quota_usage![0]];
  r.quota_projections = [{ profile_id: 'a', window_label: 'Weekly', remaining_percent: 10, resets_at_epoch_seconds: 3 * 86400, observed_pct_per_hour: null, sustainable_pct_per_hour: null, pace_ratio: null, projected_exhaustion_epoch_seconds: null }];
  const row = providerRows(r, 6048, 0)[0]; expect(row.pace).toBe(100); expect(row.forecast).toMatch(/^dry in /);
});

it('does not create provider rows from unfiltered dropdown profiles', () => {
  const r = report(); r.quota_usage = [r.quota_usage![0]];
  r.profile_providers = { a: 'OpenAI', b: 'Anthropic' };
  expect(providerRows(r, 6048, 0).map(row => row.name)).toEqual(['OpenAI']);
});
it('excludes explicitly nonweekly windows and drains an account without a reset', () => {
  const r = report(); r.quota_usage = [r.quota_usage![0]];
  const base = { profile_id: 'a', remaining_percent: 10, resets_at_epoch_seconds: null, observed_pct_per_hour: null, sustainable_pct_per_hour: null, pace_ratio: null, projected_exhaustion_epoch_seconds: null };
  r.quota_projections = [{ ...base, window_label: 'Weekly', is_weekly_window: false, remaining_percent: 99 }, { ...base, window_label: 'Plan', is_weekly_window: true }];
  const row = providerRows(r, 6048, 0)[0];
  expect(row.tank).toBe(10); expect(row.forecast).toBe('dry in 16h 48m');
  r.quota_projections = [{ ...base, window_label: 'Daily' }];
  expect(providerRows(r, 6048, 0)[0].tank).toBeNull();
});
it('allocates subscription pace only to subscription roles', () => {
  const r = report(); r.quota_usage = [r.quota_usage![0]];
  r.profile_role_usage = ['a', 'b'].map((profile, i) => ({ profile, role: i ? 'oracle' : 'primary', cost_usd_ticks: { Ok: 1 }, models: [{ model: 'm', cost_usd_ticks: { Ok: i ? 9 : 1 }, totals: {} }] }));
  expect(providerRows(r, 6048, 0)[0].roles.map(role => role.pace)).toEqual([100, 0]);
  r.profile_role_usage = r.profile_role_usage.slice(1);
  expect(providerRows(r, 6048, 0)[0].roles.map(role => [role.name, role.pace])).toEqual([['Oracles', 0], ['External / untracked', 100]]);
});

it('shows every live balance but only forecasts accounts with measured usage', () => {
  const r = report();
  r.quota_usage![1].monthly_price_usd = 100;
  r.quota_usage![1].consumed_basis_points = null;
  r.quota_projections = r.profiles.map((profile_id, i) => ({
    profile_id, remaining_percent: i * 100, window_label: 'Weekly', resets_at_epoch_seconds: null,
    observed_pct_per_hour: null, sustainable_pct_per_hour: null, pace_ratio: null, projected_exhaustion_epoch_seconds: null,
  }));
  expect(providerRows(r, 6048, 0)[0]).toMatchObject({ tank: 50, forecast: 'dry now' });
  r.quota_projections = [];
  expect(providerRows(r, 6048, 0)[0]).toMatchObject({ pace: 100, tank: null, forecast: 'unavailable' });
});

it('forecasts from the current login while showing the whole profile history', () => {
  const r = report();
  r.quota_usage = [r.quota_usage![0]];
  r.live_quota_usage = { a: { ...r.quota_usage[0], consumed_basis_points: 0 } };
  r.quota_projections = [{ profile_id: 'a', window_label: 'Weekly', remaining_percent: 10, resets_at_epoch_seconds: null,
    observed_pct_per_hour: null, sustainable_pct_per_hour: null, pace_ratio: null, projected_exhaustion_epoch_seconds: null }];
  expect(providerRows(r, 6048, 0)[0]).toMatchObject({ pace: 100, tank: 10, forecast: 'idle' });
});

it('weights plan changes by their measured consumption and time before pooling profiles', () => {
  const r = report();
  const [peer, changed] = r.quota_usage!;
  changed.monthly_price_usd = null;
  changed.plan_weights = { price_basis_points: 12000, price_seconds: 483840 };
  r.quota_usage = [changed];
  expect(providerRows(r, 6048, 0)[0].pace).toBe(150);
  r.profile_providers!.unmeasured = 'OpenAI';
  r.quota_usage.push(peer, { ...peer, profile: 'unmeasured', consumed_basis_points: null, monthly_price_usd: null });
  expect(providerRows(r, 6048, 0)[0].pace).toBe(122);
});
