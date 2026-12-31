import { act, cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { ViewerProfile } from '../../../api/types';
import { useSessionStore } from '../../../stores/useSessionStore';
import { useUiStore } from '../../../stores/useUiStore';
import { metadata, mockFetch } from '../../../test-utils';
import QuotaView from '../QuotaView';

const NOW_SECONDS = 1_800_000_000;

const profile = (overrides: Partial<ViewerProfile> = {}): ViewerProfile => ({
  id: 'p1',
  availability: { status: 'available' },
  capabilities_key: 'p1:claude',
  harness_kind: 'claude',
  quota_pools: ['claude', 'anthropic'],
  quota: {
    summary: 'Claude usage',
    windows: [
      {
        label: '5-hour window',
        pool: 'claude',
        resets_at_epoch_seconds: NOW_SECONDS + 5_400,
        reset_countdown_style: 'five_hour',
        banked_resets: 2,
        percent_used: 82,
        projects_exhaustion_before_reset: true,
      },
      {
        label: 'Weekly window',
        pool: 'claude',
        resets_at_epoch_seconds: NOW_SECONDS + 2 * 86_400 + 4 * 3_600,
        reset_countdown_style: 'long',
        banked_resets: 0,
        fable_remaining_percent: 35,
        projects_exhaustion_before_reset: false,
      },
    ],
    resets_at: '2027-01-01T00:00:00Z',
    stale: false,
    refreshed_at_epoch_seconds: NOW_SECONDS - 60,
    next_check_at_epoch_seconds: NOW_SECONDS + 120,
    has_error: false,
  },
  ...overrides,
});

beforeEach(() => {
  vi.useFakeTimers({ toFake: ['Date'], now: NOW_SECONDS * 1000 });
  useSessionStore.setState({
    meta: metadata({
      server_time_ms: NOW_SECONDS * 1000,
      profiles: [
        profile(),
        profile({
          id: 'p2',
          harness_kind: 'codex',
          capabilities_key: 'p2:codex',
          availability: { status: 'missing', reason: 'The API key is not configured.' },
          quota_pools: undefined,
          quota: {
            summary: 'No quota reported',
            stale: true,
            refreshed_at_epoch_seconds: NOW_SECONDS - 600,
            has_error: true,
          },
        }),
      ],
    }),
  });
});

afterEach(() => {
  cleanup();
  useSessionStore.setState({ meta: null });
  vi.useRealTimers();
  vi.unstubAllGlobals();
});

describe('QuotaView', () => {
  it('renders quota windows, countdowns, exhaustion warnings and error states', () => {
    render(<QuotaView />);

    expect(screen.getByText('p1')).toBeInTheDocument();
    expect(screen.getAllByText('claude').length).toBeGreaterThan(0);
    expect(screen.getAllByText('Available').length).toBeGreaterThan(0);
    expect(screen.getByText('Claude usage')).toBeInTheDocument();

    const fiveHour = screen.getByLabelText('5-hour window remaining');
    expect(fiveHour).toHaveAttribute('aria-valuenow', '18');
    expect(fiveHour.firstElementChild).toHaveStyle({ width: '18%' });
    expect(screen.getByText('18% remaining')).toBeInTheDocument();
    expect(screen.getByText('Projects may exhaust before reset')).toBeInTheDocument();
    expect(screen.getByText('2 banked resets')).toBeInTheDocument();
    expect(screen.getByText('Resets in 1h 30m')).toBeInTheDocument();

    // A `fable_remaining_percent` window fills its bar with the remaining share too.
    const weekly = screen.getByLabelText('Weekly window remaining');
    expect(weekly).toHaveAttribute('aria-valuenow', '35');
    expect(weekly.firstElementChild).toHaveStyle({ width: '35%' });
    expect(screen.getByText('35% remaining')).toBeInTheDocument();
    expect(screen.getByText('Resets in 2d 4h')).toBeInTheDocument();

    expect(screen.getByText('The API key is not configured.')).toBeInTheDocument();
    expect(screen.getByText('Missing')).toBeInTheDocument();
    expect(screen.getByText('Stale')).toBeInTheDocument();
    expect(screen.getByText('Last check failed')).toBeInTheDocument();
  });

  it('removes the verification link when the next quota check reports an ordinary failure', () => {
    const url = 'https://accounts.google.com/verify?flow=example';
    const failed = { stale: false, refreshed_at_epoch_seconds: NOW_SECONDS, has_error: true };
    useSessionStore.setState({
      meta: metadata({ profiles: [profile({
        quota: { ...failed, summary: 'verification required', account_verification_url: url },
      })] }),
    });
    render(<QuotaView />);

    const link = screen.getByRole('link', { name: 'Verify account' });
    expect(link).toHaveAttribute('href', url);
    expect(link).toHaveAttribute('target', '_blank');
    expect(link).toHaveAttribute('rel', 'noopener noreferrer');
    expect(screen.queryByText('No quota windows reported.')).not.toBeInTheDocument();

    act(() => {
      useSessionStore.setState({
        meta: metadata({ profiles: [profile({ quota: { ...failed, summary: 'Check failed' } })] }),
      });
    });
    expect(screen.queryByRole('link')).not.toBeInTheDocument();
    expect(screen.getByText('No quota windows reported.')).toBeInTheDocument();
  });

  it('opens the expired profile in Settings and clears the waiting count and sign-in options after recovery', () => {
    const base = { summary: 'login expired, 2 sessions waiting', stale: false, refreshed_at_epoch_seconds: NOW_SECONDS, has_error: true };
    const command = 'mj --instance work login --profile p1';
    useSessionStore.setState({
      meta: metadata({ profiles: [profile({
        quota: { ...base, expired_login: { blocked_sessions: 2, login_command: command } },
      })] }),
    });
    render(<QuotaView />);

    expect(screen.getByText('Login expired. 2 sessions are waiting for this profile.')).toBeInTheDocument();
    expect(screen.getByRole('status')).toBeInTheDocument();
    fireEvent.click(screen.getByRole('button', { name: 'Sign in in Settings' }));
    expect(useUiStore.getState().route).toEqual({ name: 'settings', path: ['profiles', 'p1'] });
    expect(useUiStore.getState().pendingSettingsAction).toBeNull();
    expect(screen.getByText(command).tagName).toBe('CODE');
    // The panel replaces the English summary, so the count shows once.
    expect(screen.queryByText(base.summary)).not.toBeInTheDocument();

    act(() => {
      useSessionStore.setState({
        meta: metadata({ profiles: [profile({
          quota: { ...base, expired_login: { blocked_sessions: 1, login_command: command } },
        })] }),
      });
    });
    expect(screen.getByText('Login expired. 1 session is waiting for this profile.')).toBeInTheDocument();

    act(() => {
      useSessionStore.setState({ meta: metadata({ profiles: [profile({ quota: { ...base, summary: 'Week 82% left', has_error: false } })] }) });
    });
    expect(screen.queryByRole('status')).not.toBeInTheDocument();
    expect(screen.queryByRole('button', { name: 'Sign in in Settings' })).not.toBeInTheDocument();
    expect(screen.queryByText(/Login expired/)).not.toBeInTheDocument();
    expect(screen.queryByText(command)).not.toBeInTheDocument();
    expect(screen.getByText('Week 82% left')).toBeInTheDocument();
  });

  it('shows Mjolnir internal work alongside the profile quota', async () => {
    const fetchMock = mockFetch({
      '/api/v1/usage/report': () => new Response(JSON.stringify({
        since_ms: 0, until_ms: 1, hours: [], profiles: ['p1'], sessions: [], cost_usd_ticks: { Ok: 0 },
        internal_usage: [{
          profile: 'p1', purpose: 'guardian', calls: 12, cost_usd_ticks: { Ok: 0 },
          models: [{ model: 'muse-ember-1.1', totals: {}, cost_usd_ticks: { Ok: 0 } }],
        }],
      }), { status: 200, headers: { 'Content-Type': 'application/json' } }),
    });
    render(<QuotaView />);

    expect(await screen.findByText('Mjolnir internal work · last 24h')).toBeInTheDocument();
    expect(screen.getByText(/Permission Guardian/)).toBeInTheDocument();
    expect(screen.getByText(/12 calls/)).toBeInTheDocument();
    expect(fetchMock.urls().some(url => url.startsWith('/api/v1/usage/report?') || url === '/api/v1/usage/report')).toBe(true);
  });

  it('refreshes one profile quota at a time', async () => {
    const fetchMock = mockFetch({
      '/api/v1/actions': () => new Response('', { status: 202 }),
      '/api/v1/usage/report': () => new Response(JSON.stringify({
        since_ms: 0, until_ms: 1, hours: [], profiles: [], sessions: [], cost_usd_ticks: { Ok: 0 },
      }), { status: 200, headers: { 'Content-Type': 'application/json' } }),
    });
    render(<QuotaView />);

    fireEvent.click(screen.getByRole('button', { name: 'Refresh quota for p2' }));
    await waitFor(() => expect(fetchMock.calls.filter(call => call.url === '/api/v1/actions')).toHaveLength(1));
    const action = fetchMock.calls.find(call => call.url === '/api/v1/actions');
    expect(JSON.parse(String(action?.init?.body))).toEqual({
      action: 'refresh-quota',
      profile_id: 'p2',
    });
  });
});
