import { render, screen, fireEvent, waitFor, within } from '@testing-library/react';
import { beforeEach, expect, it, vi } from 'vitest';
import UsageView from '../UsageView';
import { getUsageReport } from '../../../api/client';
vi.mock('../../../api/client', () => ({ getUsageReport: vi.fn() }));
const start = Math.floor(Date.now() / 3600000) * 3600000 - 23 * 3600000;
const hours = Array.from({length:24}, (_, i) => ({start_ms:start+i*3600000, known_cost_usd_ticks:100, has_unknown_cost:false}));
const report = {since_ms:start, until_ms:Date.now(), hours, profiles:['a'], profile_providers:{a:'OpenAI'}, sessions:[{session_id:'s',title:'Session one',profile:'a',suspended:false,subagent_count:0,models:[],coverage:{recorded_turns:1,full_turn_reports:1},cost_usd_ticks:{Ok:0}}], cost_usd_ticks:{Ok:0}, role_changes:[{id:1,changed_at_ms:start+5*3600000,summary:'Changed'}], quota_usage:[{profile:'a',consumed_basis_points:100,covered_seconds:6048,monthly_price_usd:100,partial:false}]};
beforeEach(() => { window.PointerEvent = MouseEvent as typeof PointerEvent; vi.mocked(getUsageReport).mockReset().mockResolvedValue(report as never); });
it('expands roles and selects post-change hours while retaining sessions', async () => { render(<UsageView />); const provider = await screen.findByRole('button',{name:/▸ OpenAI/}); fireEvent.click(provider); expect(screen.getByText('External / untracked')).toBeInTheDocument(); fireEvent.click(provider); expect(screen.queryByText('External / untracked')).not.toBeInTheDocument(); expect(screen.getByText(/Session one/)).toBeInTheDocument(); expect(screen.queryByText('Role totals')).not.toBeInTheDocument(); fireEvent.click(screen.getByRole('button',{name:/Changed/})); await waitFor(() => expect(vi.mocked(getUsageReport).mock.calls.at(-1)?.[0]?.hour_starts_ms).toEqual(hours.slice(5).map(h => h.start_ms))); });
it('selects single, toggle, shift and dragged ranges', async () => { render(<UsageView />); await screen.findByText('Sessions'); const bars = screen.getAllByRole('button',{name:/^Hour /}); fireEvent.pointerUp(bars[1]); await waitFor(() => expect(vi.mocked(getUsageReport).mock.calls.at(-1)?.[0]?.hour_starts_ms).toEqual([hours[1].start_ms])); fireEvent.pointerUp(bars[3],{ctrlKey:true}); await waitFor(() => expect(vi.mocked(getUsageReport).mock.calls.at(-1)?.[0]?.hour_starts_ms).toEqual([hours[1].start_ms,hours[3].start_ms])); fireEvent.pointerUp(bars[5],{shiftKey:true}); await waitFor(() => expect(vi.mocked(getUsageReport).mock.calls.at(-1)?.[0]?.hour_starts_ms).toEqual(hours.slice(3,6).map(h => h.start_ms))); fireEvent.pointerDown(bars[7]); fireEvent.pointerEnter(bars[9]); fireEvent.pointerUp(bars[9]); await waitFor(() => expect(vi.mocked(getUsageReport).mock.calls.at(-1)?.[0]?.hour_starts_ms).toEqual(hours.slice(7,10).map(h => h.start_ms))); });
it('toggles an hour off from all hours and commits a drag released outside', async () => {
  render(<UsageView />);
  await screen.findByText('Sessions');
  const bars = screen.getAllByRole('button', { name: /^Hour / });
  fireEvent.pointerUp(bars[2], { ctrlKey: true });
  await waitFor(() => expect(vi.mocked(getUsageReport).mock.calls.at(-1)?.[0]?.hour_starts_ms)
    .toEqual(hours.filter((_, i) => i !== 2).map(h => h.start_ms)));
  fireEvent.pointerDown(bars[7]);
  fireEvent.pointerEnter(bars[10]);
  fireEvent.pointerUp(window);
  await waitFor(() => expect(vi.mocked(getUsageReport).mock.calls.at(-1)?.[0]?.hour_starts_ms)
    .toEqual(hours.slice(7, 11).map(h => h.start_ms)));
});
it('displays partial role costs and highlights exhaustion at 100 percent pace', async () => {
  vi.mocked(getUsageReport).mockResolvedValue({ ...report,
    quota_projections: [{ profile_id: 'a', window_label: 'Weekly', remaining_percent: 10, resets_at_epoch_seconds: Date.now() / 1000 + 3 * 86400, observed_pct_per_hour: null, sustainable_pct_per_hour: null, pace_ratio: null, projected_exhaustion_epoch_seconds: null }],
    profile_role_usage: [{ profile: 'a', role: 'primary', cost_usd_ticks: { Err: null }, models: [{ model: 'priced', cost_usd_ticks: { Ok: 30000000000 }, totals: {} }, { model: 'unknown', cost_usd_ticks: { Err: null }, totals: {} }] }],
  } as never);
  render(<UsageView />); expect(await screen.findByText(/^dry in /)).toHaveClass('text-danger');
  fireEvent.click(screen.getByRole('button', { name: /▸ OpenAI/ })); expect(screen.getByText('$3.00+')).toBeInTheDocument();
});
it('clears rolled-off selections and anchors before a shift selection', async () => {
  const advancedHours = [...hours.slice(1), { ...hours[0], start_ms: hours[23].start_ms + 3600000 }];
  render(<UsageView />); await screen.findByText('Sessions');
  fireEvent.pointerUp(screen.getAllByRole('button', { name: /^Hour / })[0]);
  await waitFor(() => expect(vi.mocked(getUsageReport).mock.calls.at(-1)?.[0]?.hour_starts_ms).toEqual([hours[0].start_ms]));
  vi.mocked(getUsageReport).mockResolvedValue({ ...report, hours: advancedHours } as never);
  fireEvent.click(screen.getByRole('button', { name: /Refresh/ }));
  await waitFor(() => expect(vi.mocked(getUsageReport).mock.calls.at(-1)?.[0]?.hour_starts_ms).toBeUndefined());
  expect(await screen.findByText(/Last 24h/)).toBeInTheDocument();
  fireEvent.pointerUp(screen.getAllByRole('button', { name: /^Hour / })[2], { shiftKey: true });
  await waitFor(() => expect(vi.mocked(getUsageReport).mock.calls.at(-1)?.[0]?.hour_starts_ms).toEqual([advancedHours[2].start_ms]));
});

it.each([['payg', [{ profile: 'a', no_allowance: true, consumed_basis_points: null, monthly_price_usd: null, partial: false }]], ['unknown', []], ['unknown', [{ profile: 'a', consumed_basis_points: null, covered_seconds: 6048, monthly_price_usd: 100, partial: false }]]])('renders %s for expanded unmeasured roles', async (label, quota) => {
  vi.mocked(getUsageReport).mockResolvedValue({ ...report, quota_usage: quota, profile_role_usage: [{ profile: 'a', role: 'primary', cost_usd_ticks: { Ok: 1 }, models: [{ model: 'm', cost_usd_ticks: { Ok: 1 }, totals: {} }] }] } as never);
  render(<UsageView />); fireEvent.click(await screen.findByRole('button', { name: /▸ OpenAI/ }));
  expect(screen.getAllByText(label)).toHaveLength(2);
  expect(screen.getByText('Primary agents').parentElement).toHaveTextContent(label);
});
it('keeps loaded window metadata while a selection loads and after failure', async () => {
  render(<UsageView />); await screen.findByText('Sessions');
  let reject!: (reason: Error) => void;
  vi.mocked(getUsageReport).mockImplementationOnce(() => new Promise((_, fail) => { reject = fail; }));
  fireEvent.click(screen.getByRole('button', { name: /Changed/ }));
  expect(await screen.findByRole('status')).toHaveTextContent('Loading…');
  expect(screen.getByText(/Last 24h/)).toBeInTheDocument();
  expect(screen.getByRole('button', { name: /Changed/ })).toHaveAttribute('aria-pressed', 'false');
  reject(new Error('offline'));
  expect(await screen.findByRole('alert')).toHaveTextContent('offline');
  expect(screen.getByText(/Last 24h/)).toBeInTheDocument();
  expect(screen.queryByRole('status')).not.toBeInTheDocument();
});


it('renders session and model usage in aligned table columns', async () => {
  const token = (tokens: number) => ({ tokens, reported_turns: 1 });
  vi.mocked(getUsageReport).mockResolvedValue({ ...report, sessions: [{
    ...report.sessions[0], suspended: true, subagent_count: 2,
    coverage: { recorded_turns: 4, full_turn_reports: 2, unfinished_turns: 1 },
    cost_usd_ticks: { Ok: 82000000000 },
    models: [
      { model: 'Model A', cost_usd_ticks: { Ok: 82000000000 }, unreported_turns: 2,
        totals: { total_tokens: token(1200), input_tokens: token(900), output_tokens: token(300), cached_read_tokens: token(200), cached_write_tokens: token(50), thought_tokens: token(20) } },
      { model: null, cost_usd_ticks: { Err: null }, totals: { total_tokens: token(500), input_tokens: token(400) } },
    ],
  }] } as never);
  render(<UsageView />);
  const table = await screen.findByRole('table', { name: 'Sessions' });
  expect(within(table).getAllByRole('columnheader').map(header => header.textContent)).toEqual(['Session / Model', 'Profile', 'Est $', 'Tokens', 'Input', 'Output', 'Cached', 'Coverage']);
  expect(within(table).getAllByRole('row')).toHaveLength(2);
  fireEvent.click(within(table).getByRole('button', { name: 'Expand Session one' }));
  const rows = within(table).getAllByRole('row');
  expect(within(rows[1]).getAllByRole('cell').map(cell => cell.textContent)).toEqual(['a', '$8.20+', '1,700+', '1,300+', '300+', '250+', '2 sub · 2/4 turns · 1 active']);
  expect(within(rows[1]).getByText('Suspended')).toBeInTheDocument();
  expect(within(rows[1]).getByTitle('Read: 200 · Write: 50 · Thought: 20')).toHaveTextContent('250+');
  expect(within(rows[2]).getByRole('rowheader')).toHaveTextContent('├─ Model A');
  expect(within(rows[2]).getByRole('rowheader')).toHaveClass('pl-6');
  expect(within(rows[2]).getAllByRole('cell').map(cell => cell.textContent)).toEqual(['', '$8.20+', '1,200+', '900+', '300+', '250+', '2 unreported · thought: 20']);
  expect(within(rows[3]).getByRole('rowheader')).toHaveTextContent('└─ Unknown model');
  expect(within(rows[3]).getAllByRole('cell').map(cell => cell.textContent)).toEqual(['', '?', '500', '400', '—', '—', '']);
  fireEvent.click(within(table).getByRole('button', { name: 'Collapse Session one' }));
  expect(within(table).getAllByRole('row')).toHaveLength(2);
});

it('shows an empty sessions table when no sessions match', async () => {
  vi.mocked(getUsageReport).mockResolvedValue({ ...report, sessions: [] } as never);
  render(<UsageView />);
  const table = await screen.findByRole('table', { name: 'Sessions' });
  expect(within(table).getByText('No sessions match these filters.')).toHaveAttribute('colspan', '8');
});

it('clears the last hour by toggle, pointer and keyboard click, and toggles role changes', async () => {
  render(<UsageView />); await screen.findByText('Sessions');
  const bar = screen.getAllByRole('button', { name: /^Hour / })[1];
  for (const deselect of [() => fireEvent.pointerUp(bar, { ctrlKey: true }), () => { fireEvent.pointerDown(bar); fireEvent.pointerUp(bar); }, () => fireEvent.click(bar, { detail: 0 })]) {
    fireEvent.pointerUp(bar);
    await waitFor(() => expect(vi.mocked(getUsageReport).mock.calls.at(-1)?.[0]?.hour_starts_ms).toEqual([hours[1].start_ms]));
    // Draw the selection first, or the old "Last 24h" would satisfy the wait below.
    await screen.findByText(/1 selected hour/);
    deselect();
    await waitFor(() => expect(vi.mocked(getUsageReport).mock.calls.at(-1)?.[0]?.hour_starts_ms).toBeUndefined());
    expect(await screen.findByText(/Last 24h/)).toBeInTheDocument();
    expect(screen.queryByText('Show all 24h')).not.toBeInTheDocument();
  }
  const role = screen.getByRole('button', { name: /Changed/ });
  fireEvent.click(role); await waitFor(() => expect(role).toHaveAttribute('aria-pressed', 'true'));
  fireEvent.click(role); await waitFor(() => expect(vi.mocked(getUsageReport).mock.calls.at(-1)?.[0]?.hour_starts_ms).toBeUndefined());
});

it('orders sections and shows unavailable forecasts without live balances', async () => {
  vi.mocked(getUsageReport).mockResolvedValue({ ...report, profile_providers: { Zed: 'Zed', Alpha: 'Alpha', Low: 'Low' }, quota_usage: [
    { profile: 'Zed', consumed_basis_points: 115, covered_seconds: 6048, monthly_price_usd: 100, partial: true },
    { profile: 'Alpha', consumed_basis_points: 142, covered_seconds: 6048, monthly_price_usd: 100, partial: false },
    { profile: 'Low', consumed_basis_points: 100, covered_seconds: 6048, monthly_price_usd: 100, partial: false },
  ] } as never);
  render(<UsageView />);
  const timeline = await screen.findByText('Last 24 hours');
  const total = screen.getByText(/Total.*estimated API USD/);
  const pace = screen.getByRole('button', { name: /Weekly Pace/ });
  const sessions = screen.getByText('Sessions');
  expect(timeline.compareDocumentPosition(total) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
  expect(total.compareDocumentPosition(pace) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
  expect(pace.compareDocumentPosition(sessions) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
  expect(pace).toHaveAttribute('aria-expanded', 'true');
  fireEvent.click(pace);
  expect(pace).toHaveAttribute('aria-expanded', 'false');
  const summary = screen.getByText(/Forecast:/);
  expect(summary).toHaveTextContent('Forecast: Alpha unavailable, Low unavailable, Zed unavailable');
  expect(screen.queryByText('Tank / Share')).not.toBeInTheDocument();
});

it('shows a muted message when no providers exceed 100 percent', async () => {
  render(<UsageView />);
  fireEvent.click(await screen.findByRole('button', { name: /Weekly Pace/ }));
  expect(screen.getByText('Forecast:').parentElement).toHaveTextContent('OpenAI unavailable');
});


it('intersects provider and profile filters and clears removed choices', async () => {
  const data = { ...report, profiles: ['a', 'b'], profile_providers: { a: 'Alpha', b: 'Beta' } };
  vi.mocked(getUsageReport).mockResolvedValue(data as never);
  render(<UsageView />); await screen.findByText('Sessions');
  const provider = screen.getByLabelText('Provider');
  const profile = screen.getByLabelText('Profile');
  fireEvent.change(profile, { target: { value: 'b' } });
  fireEvent.change(provider, { target: { value: 'Alpha' } });
  await waitFor(() => expect(vi.mocked(getUsageReport).mock.calls.at(-1)?.[0]).toMatchObject({ provider: 'Alpha', profile: undefined }));
  expect(within(profile).queryByRole('option', { name: 'b' })).not.toBeInTheDocument();
  fireEvent.change(profile, { target: { value: 'a' } });
  vi.mocked(getUsageReport).mockResolvedValue({ ...data, profiles: ['b'], profile_providers: { b: 'Beta' } } as never);
  fireEvent.click(screen.getByRole('button', { name: /Refresh/ }));
  await waitFor(() => expect(vi.mocked(getUsageReport).mock.calls.at(-1)?.[0]).toMatchObject({ provider: undefined, profile: undefined }));
});

it('never shows another provider\'s figures after a failed filter change', async () => {
  const data = { ...report, profiles: ['a', 'b'], profile_providers: { a: 'Alpha', b: 'Beta' } };
  vi.mocked(getUsageReport).mockResolvedValue(data as never);
  render(<UsageView />); await screen.findByText('Sessions');
  let reject!: (reason: Error) => void;
  vi.mocked(getUsageReport).mockImplementationOnce(() => new Promise((_, fail) => { reject = fail; }));
  const provider = screen.getByLabelText('Provider');
  fireEvent.change(provider, { target: { value: 'Beta' } });
  expect(await screen.findByRole('status')).toHaveTextContent('Loading…');
  reject(new Error('offline'));
  expect(await screen.findByRole('alert')).toHaveTextContent('offline');
  expect(screen.queryByText('Sessions')).not.toBeInTheDocument();
  expect(provider).toHaveValue('Beta');
  fireEvent.click(screen.getByRole('button', { name: /Refresh/ }));
  await waitFor(() => expect(vi.mocked(getUsageReport).mock.calls.at(-1)?.[0]).toMatchObject({ provider: 'Beta' }));
  expect(await screen.findByText('Sessions')).toBeInTheDocument();
});

it('navigates and extends the hour selection with the keyboard', async () => {
  render(<UsageView />); await screen.findByText('Sessions');
  const bars = screen.getAllByRole('button', { name: /^Hour / });
  bars[2].focus(); fireEvent.keyDown(bars[2], { key: 'ArrowRight' });
  expect(bars[3]).toHaveFocus();
  fireEvent.keyDown(bars[3], { key: 'ArrowRight', shiftKey: true });
  await waitFor(() => expect(vi.mocked(getUsageReport).mock.calls.at(-1)?.[0]?.hour_starts_ms).toEqual(hours.slice(3, 5).map(h => h.start_ms)));
  fireEvent.keyDown(bars[4], { key: 'Escape' });
  await waitFor(() => expect(vi.mocked(getUsageReport).mock.calls.at(-1)?.[0]?.hour_starts_ms).toBeUndefined());
});

it('renders filtered agent role and model totals with partial counters', async () => {
  vi.mocked(getUsageReport).mockResolvedValue({ ...report, agent_usage: [{ role: 'primary', cost_usd_ticks: { Ok: 10000000000 }, models: [{ model: 'Model A', cost_usd_ticks: { Ok: 10000000000 }, unreported_turns: 1, totals: { total_tokens: { tokens: 1200, reported_turns: 1 } } },
    // Model B reported its total on fewer turns than its input counter.
    { model: 'Model B', cost_usd_ticks: { Ok: 0 }, totals: { total_tokens: { tokens: 500, reported_turns: 1 }, input_tokens: { tokens: 400, reported_turns: 2 } } }] }] } as never);
  render(<UsageView />);
  const heading = await screen.findByText('Usage by Role');
  const table = heading.parentElement!.querySelector('table')!;
  expect(within(table).getByText('Primary agents').parentElement).toHaveTextContent('$1.00+1,700+');
  expect(within(table).getByText('Model A').parentElement).toHaveTextContent('1 unreported');
  expect(within(table).getByText('Model B').parentElement!.querySelectorAll('td')[1]).toHaveTextContent(/^500\+$/);
});

it('shows Mjolnir internal inference calls by purpose, profile and model', async () => {
  vi.mocked(getUsageReport).mockResolvedValue({ ...report, internal_usage: [{
    profile: 'muse', purpose: 'guardian', calls: 12, cost_usd_ticks: { Ok: 500000000 },
    models: [{ model: 'muse-ember-1.1', cost_usd_ticks: { Ok: 500000000 }, totals: { total_tokens: { tokens: 2500000, reported_turns: 12 } } }],
  }] } as never);
  render(<UsageView />);
  const heading = await screen.findByText('Mjolnir internal work');
  const table = heading.parentElement!.querySelector('table')!;
  expect(within(table).getByText('Permission Guardian · muse').parentElement).toHaveTextContent('12$0.052,500,000');
  expect(within(table).getByText('muse-ember-1.1').parentElement).toHaveTextContent('$0.052,500,000');
});

it('groups removed profiles under Unknown and keeps their costs', async () => {
  vi.mocked(getUsageReport).mockResolvedValue({
    ...report,
    profile_providers: { a: 'Unknown' },
    profile_usage: ['old', 'older'].map(profile => ({
      profile, coverage: report.sessions[0].coverage, cost_usd_ticks: { Ok: 10000000000 },
    })),
  } as never);
  render(<UsageView />);
  const rows = await screen.findAllByRole('button', { name: /▸ Unknown/ });
  expect(rows).toHaveLength(2);
  expect(rows[1]).toHaveTextContent('$2.00');
  fireEvent.click(rows[1]);
  expect(rows[0]).toHaveAttribute('aria-expanded', 'false');
});

it('keeps unattributed turns separate from removed profiles without assuming API billing', async () => {
  const cost = { Ok: 10000000000 };
  vi.mocked(getUsageReport).mockResolvedValue({
    ...report, quota_usage: [],
    profile_usage: [null, 'old'].map(profile => ({ profile, coverage: report.sessions[0].coverage, cost_usd_ticks: cost })),
    profile_role_usage: [{ profile: null, role: 'primary', cost_usd_ticks: cost,
      models: [{ model: 'Legacy model', cost_usd_ticks: cost, totals: {} }] }],
  } as never);
  render(<UsageView />);
  const row = await screen.findByRole('button', { name: /Unattributed profile/ });
  expect(row).toHaveTextContent('$1.00');
  expect(row).toHaveTextContent('unmeasured');
  expect(row).not.toHaveTextContent(/API|payg|∞/);
  expect(screen.getByRole('button', { name: /▸ Unknown/ })).toHaveTextContent('$1.00');
  fireEvent.click(row);
  expect(screen.getByText(/Legacy model/)).toBeInTheDocument();
});
