import { act, cleanup, fireEvent, render, screen } from '@testing-library/react';
import { afterEach, beforeEach, expect, it, vi } from 'vitest';
import type { GuardianStatsResponse } from '../../api/types';
import { GuardianStatsCard } from './GuardianStatsCard';

const api = vi.hoisted(() => ({ getGuardianStats: vi.fn() }));
vi.mock('../../api/client', () => api);
afterEach(cleanup);
beforeEach(() => vi.resetAllMocks());

const response: GuardianStatsResponse = {
  available_gpus: [],
  stats: {
    total_reviews: 10, local_reviews: 7, stage2_reviews: 3, local_scored: 8,
    p50_local_latency_ms: 24, avg_local_latency_ms: 31,
    providers: [
      { harness: 'codex', display_name: 'Codex', total_reviews: 3, local_reviews: 2, stage2_reviews: 1, local_scored: 3, p50_local_latency_ms: 20, avg_local_latency_ms: 25 },
      { harness: 'claude', display_name: 'Claude', total_reviews: 7, local_reviews: 5, stage2_reviews: 2, local_scored: 0 },
      { harness: 'empty', display_name: 'Empty provider', total_reviews: 0, local_reviews: 0, stage2_reviews: 0, local_scored: 0 },
    ],
  },
};

it('renders proportional provider bars, percentages, and latency', async () => {
  api.getGuardianStats.mockResolvedValue(response);
  render(<GuardianStatsCard />);
  expect(await screen.findByText('10 reviews · Local 70% · Stage 2 30% · p50 24 ms · avg 31 ms')).toBeInTheDocument();
  expect(screen.getByText('Local (Wolf)')).toBeInTheDocument();
  const bar = screen.getByRole('img', { name: 'Codex: Local 2, Stage 2 1 reviews' });
  expect(bar.children[0]).toHaveStyle({ width: '67%' });
  expect(bar.children[1]).toHaveStyle({ width: '33%' });
  expect(screen.getByText('Local 67% · Stage 2 33% · p50 20 ms · avg 25 ms')).toBeInTheDocument();
  expect(screen.getByText('Local 71% · Stage 2 29% · —')).toBeInTheDocument();
  expect(screen.getByRole('img', { name: /Claude:/ }).children[0]).toHaveStyle({ width: '71%' });
  expect(screen.queryByText('Empty provider')).not.toBeInTheDocument();
});

it('shows the empty state and refreshes', async () => {
  api.getGuardianStats.mockResolvedValueOnce({ ...response, stats: { ...response.stats, total_reviews: 0 } }).mockResolvedValueOnce(response);
  render(<GuardianStatsCard />);
  expect(await screen.findByText('No Guardian reviews recorded yet.')).toBeInTheDocument();
  fireEvent.click(screen.getByRole('button', { name: 'Refresh' }));
  expect(await screen.findByText('Codex')).toBeInTheDocument();
  expect(api.getGuardianStats).toHaveBeenCalledTimes(2);
});

it('shows errors and allows retry', async () => {
  api.getGuardianStats.mockRejectedValueOnce(new Error('Unavailable')).mockResolvedValueOnce(response);
  render(<GuardianStatsCard />);
  expect(await screen.findByRole('alert')).toHaveTextContent('Unavailable');
  fireEvent.click(screen.getByRole('button', { name: 'Refresh' }));
  expect(await screen.findByText('Codex')).toBeInTheDocument();
});

it('ignores a response after unmount', async () => {
  let resolve!: (value: GuardianStatsResponse) => void;
  api.getGuardianStats.mockImplementation(() => new Promise(r => { resolve = r; }));
  const view = render(<GuardianStatsCard />);
  const signal = api.getGuardianStats.mock.calls[0][0] as AbortSignal;
  view.unmount();
  expect(signal.aborted).toBe(true);
  await act(async () => resolve(response));
});
