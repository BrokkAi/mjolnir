// Elapsed times and countdowns compare the daemon's timestamps with the
// daemon's clock, so they must not change when the browser's clock is wrong.

import { act, cleanup, fireEvent, render, screen } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { SessionUsageReport, ViewerFrame, ViewerProfile, ViewerSession } from '../api/types';
import { LiveActivityBars } from '../features/conversation/LiveActivityBars';
import { SessionCard } from '../features/dashboard/SessionCard';
import NotificationsView from '../features/notifications/NotificationsView';
import QuotaView from '../features/quota/QuotaView';
import UsageView from '../features/usage/UsageView';
import { serverNow, useSessionStore } from '../stores/useSessionStore';
import { useUiStore } from '../stores/useUiStore';
import { cursor, jsonResponse, liveRow, mockFetch, priorityActivity, priorityItem, priorityNotifications, snapshot } from '../test-utils';

const MINUTE = 60_000;
const HOUR = 60 * MINUTE;
/** The daemon's time when the first snapshot arrives. */
const DAEMON = Date.UTC(2026, 11, 24, 12, 0, 0);
const SKEWS = [['the right time', 0], ['an hour ahead', HOUR], ['an hour behind', -HOUR]] as const;
const store = () => useSessionStore.getState();

function setBrowserClock(ms: number) {
  vi.setSystemTime(ms);
}

function connect(row: ViewerSession = liveRow('s1'), meta: Parameters<typeof snapshot>[1] = {}) {
  store().applySnapshot(snapshot([row], { ...meta, meta: { server_time_ms: DAEMON, ...meta?.meta } }));
}

function delta(from: number, metadata: Extract<ViewerFrame, { kind: 'delta' }>['metadata'], extra: Partial<Extract<ViewerFrame, { kind: 'delta' }>> = {}): ViewerFrame {
  return { kind: 'delta', from: cursor(from), cursor: cursor(from + 1), metadata, sessions: [], detail_changed: [], interned: {}, ...extra };
}

beforeEach(() => {
  vi.useFakeTimers({ toFake: ['Date'], now: DAEMON });
  store().handleSignedOut();
  mockFetch({});
});

afterEach(() => {
  cleanup();
  store().handleSignedOut();
  vi.useRealTimers();
  vi.unstubAllGlobals();
});

describe.each(SKEWS)('with the browser clock at %s', (_name, skew) => {
  beforeEach(() => setBrowserClock(DAEMON + skew));

  it('shows how long shells and background tasks have run', () => {
    const row = liveRow('s1', {
      active_user_shells: [{ id: 'sh', command: 'make', started_at_ms: DAEMON - 125_000 }],
      background_tasks: [{ id: 'bg', command: 'serve', started_at_ms: DAEMON - 10 * MINUTE, can_stop: true }],
    });
    connect(row);
    render(<LiveActivityBars session={row} />);
    fireEvent.click(screen.getByRole('button', { name: /Background tasks/ }));
    expect(screen.getByText('2m 5s')).toBeInTheDocument();
    expect(screen.getByText('10m')).toBeInTheDocument();
  });

  it('shows operation time and the provider retry countdown on a session card', () => {
    const moving = liveRow('s1', { operation: { kind: 'move', started_at_epoch_seconds: DAEMON / 1000 - 90 } as ViewerSession['operation'] });
    const retrying = liveRow('s2', { capacity_retry: { retry_at_ms: DAEMON + 45_000 } as ViewerSession['capacity_retry'] });
    connect(moving);
    render(<><SessionCard session={moving} /><SessionCard session={retrying} /></>);
    expect(screen.getByText('Moving 1m30s')).toBeInTheDocument();
    expect(screen.getByText('Provider unavailable · retrying in 45s')).toBeInTheDocument();
  });

  it('counts down to a quota reset, and keeps counting between updates', () => {
    const profile = {
      id: 'p1', availability: { status: 'available' }, capabilities_key: 'k', harness_kind: 'claude',
      quota: { summary: 'Claude', stale: false, has_error: false, refreshed_at_epoch_seconds: DAEMON / 1000, windows: [{
        label: '5-hour window', resets_at_epoch_seconds: DAEMON / 1000 + 5_400, reset_countdown_style: 'five_hour',
        banked_resets: 0, percent_used: 10, projects_exhaustion_before_reset: false,
      }] },
    } as ViewerProfile;
    connect(liveRow('s1'), { meta: { profiles: [profile] } });
    const view = render(<QuotaView />);
    expect(screen.getByText('Resets in 1h 30m')).toBeInTheDocument();
    setBrowserClock(DAEMON + skew + 30 * MINUTE);
    view.rerender(<QuotaView />);
    expect(screen.getByText('Resets in 1h 0m')).toBeInTheDocument();
  });

  it('shows the age of a notification, and keeps aging it between updates', () => {
    const item = priorityItem({
      id: 'reply:s1:r1', session_id: 's1', kind: 'follow_up', created_at_ms: DAEMON - 10 * MINUTE, reasons: ['work_complete'],
      episode_id: 'e1', message: { message_id: 'r1', revision: 1 }, actions: { dismiss: true, open_session: true },
    });
    useUiStore.setState({ route: { name: 'priority' }, priorityTab: 'notifications' });
    connect(liveRow('s1'), { meta: { priority_notifications: priorityNotifications([item]), priority_activity: priorityActivity([item]) } });
    const view = render(<NotificationsView />);
    expect(screen.getByText('10m ago')).toBeInTheDocument();
    setBrowserClock(DAEMON + skew + 5 * MINUTE);
    view.rerender(<NotificationsView />);
    expect(screen.getByText('15m ago')).toBeInTheDocument();
  });

  it('forecasts quota use from the daemon time', async () => {
    const hour = Math.floor(DAEMON / HOUR) * HOUR;
    const report = {
      since_ms: DAEMON - 24 * HOUR, until_ms: DAEMON, hours: [{ start_ms: hour, known_cost_usd_ticks: 100, has_unknown_cost: false }],
      profiles: ['a'], profile_providers: { a: 'OpenAI' }, sessions: [], cost_usd_ticks: { Ok: 0 }, role_changes: [],
      quota_usage: [{ profile: 'a', consumed_basis_points: 200, covered_seconds: 6048, monthly_price_usd: 100, partial: false }],
      // Two weekly allowances a week: the refill in 5 hours lasts 84 hours more.
      quota_projections: [{ profile_id: 'a', window_label: 'Weekly', remaining_percent: 10, resets_at_epoch_seconds: (DAEMON + 5 * HOUR) / 1000,
        observed_pct_per_hour: null, sustainable_pct_per_hour: null, pace_ratio: null, projected_exhaustion_epoch_seconds: null }],
    } as unknown as SessionUsageReport;
    mockFetch({ '/api/v1/usage/report': () => jsonResponse(report) });
    connect();
    render(<UsageView />);
    expect(await screen.findByText('dry in 3d 17h')).toBeInTheDocument();
  });
});

describe('the daemon clock offset', () => {
  beforeEach(() => setBrowserClock(DAEMON + HOUR));

  it('is read from the REST snapshot, a stream snapshot and a delta', () => {
    connect();
    expect(serverNow()).toBe(DAEMON);
    store().applyFrame({ kind: 'snapshot', cursor: cursor(1), snapshot: snapshot([], { meta: { server_time_ms: DAEMON + 5 } }) });
    expect(serverNow()).toBe(DAEMON + 5);
    // The person corrects the browser's clock; the next update follows it.
    setBrowserClock(DAEMON + 20);
    store().applyFrame(delta(1, { revision: 2, server_time_ms: DAEMON + 20, generated_at: 't' }));
    expect(serverNow()).toBe(DAEMON + 20);
  });

  it('survives a delta that does not name the daemon time', () => {
    connect();
    setBrowserClock(DAEMON + HOUR + MINUTE);
    // What the daemon sends when only a transcript moved.
    store().applyFrame(delta(1, {}, { cursor: cursor(1), conversation_versions: { s1: { latest_seq: 4, presentation_key: 'k' } } }));
    expect(serverNow()).toBe(DAEMON + MINUTE);
    store().applyFrame(delta(1, { revision: 2, server_time_ms: 0 }));
    expect(serverNow()).toBe(DAEMON + MINUTE);
  });

  it.each([undefined, 0])('is dropped for the browser clock when a new snapshot has daemon time %s', time => {
    connect();
    connect(liveRow('s1'), { meta: { server_time_ms: time as number } });
    expect(serverNow()).toBe(Date.now());
  });

  it('is dropped on sign-out', () => {
    connect();
    act(() => store().handleSignedOut());
    expect(serverNow()).toBe(Date.now());
  });
});
