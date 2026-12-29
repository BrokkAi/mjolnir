import { act, cleanup, render, screen, within } from '@testing-library/react';
import { afterEach, beforeEach, expect, it, vi } from 'vitest';
import { configureLanguage } from '../../../l10n';
import { useSessionStore } from '../../../stores/useSessionStore';
import { liveRow, mockFetch, snapshot } from '../../../test-utils';
import { LiveActivityBars } from '../LiveActivityBars';

const DAEMON = Date.UTC(2026, 11, 24, 12, 0, 0);

beforeEach(() => {
  vi.useFakeTimers({ toFake: ['Date', 'setInterval', 'clearInterval'], now: DAEMON });
  useSessionStore.getState().handleSignedOut();
  mockFetch({});
});

afterEach(async () => {
  cleanup();
  useSessionStore.getState().handleSignedOut();
  vi.useRealTimers();
  vi.unstubAllGlobals();
  await configureLanguage('en');
});

it('lists scheduled wakes read-only on the daemon clock, apart from background tasks', () => {
  // The browser clock is an hour off; the countdown follows the daemon's.
  vi.setSystemTime(DAEMON + 3_600_000);
  const row = liveRow('s1', {
    scheduled_wakes: [
      { id: 'w1', description: 'check the deploy', next_fire_at_ms: DAEMON + 125_000 },
      { id: 'w2', description: 'nightly sweep', next_fire_at_ms: DAEMON - 1_000 },
    ],
  });
  useSessionStore.getState().applySnapshot(snapshot([row], { meta: { server_time_ms: DAEMON } }));
  render(<LiveActivityBars session={row} />);

  const section = screen.getByRole('heading', { name: 'Scheduled wakes (2)' }).closest('section') as HTMLElement;
  expect(within(section).getByText('check the deploy')).toBeInTheDocument();
  expect(within(section).getByText('Next in 2m 5s')).toBeInTheDocument();
  expect(within(section).getByText('Due now')).toBeInTheDocument();
  expect(within(section).queryByRole('button')).toBeNull();
  expect(screen.queryByText(/Background tasks/)).toBeNull();
  expect(screen.queryByText('Stop')).toBeNull();
});

it('draws nothing for a session with no scheduled wake', () => {
  render(<LiveActivityBars session={liveRow('s1')} />);
  expect(screen.queryByTestId('live-activity-bars')).toBeNull();
});

it('words the scheduled wakes in the reader\'s language', async () => {
  await configureLanguage('fr');
  render(<LiveActivityBars session={liveRow('s1', { scheduled_wakes: [{ id: 'w1', description: 'x', next_fire_at_ms: DAEMON - 1 }] })} />);
  expect(screen.getByRole('heading', { name: /^Réveils planifiés \(1\)$/ })).toBeInTheDocument();
  expect(screen.getByText('Dû maintenant')).toBeInTheDocument();
});

it('counts down on the daemon clock without session updates', () => {
  vi.setSystemTime(DAEMON + 3_600_000);
  const row = liveRow('s1', {
    scheduled_wakes: [{ id: 'w1', description: 'check the deploy', next_fire_at_ms: DAEMON + 2_000 }],
  });
  useSessionStore.getState().applySnapshot(snapshot([row], { meta: { server_time_ms: DAEMON } }));
  render(<LiveActivityBars session={row} />);

  expect(screen.getByText('Next in 2s')).toBeInTheDocument();
  act(() => { vi.advanceTimersByTime(1_000); });
  expect(screen.getByText('Next in 1s')).toBeInTheDocument();
  act(() => { vi.advanceTimersByTime(1_000); });
  expect(screen.getByText('Due now')).toBeInTheDocument();
});
