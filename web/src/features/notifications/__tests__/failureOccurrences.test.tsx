import { cleanup, render, screen, within } from '@testing-library/react';
import { afterEach, beforeEach, expect, it } from 'vitest';
import { liveRow, priorityActivity, priorityItem, snapshot } from '../../../test-utils';
import { useSessionStore } from '../../../stores/useSessionStore';
import { useUiStore } from '../../../stores/useUiStore';
import NotificationsView from '../NotificationsView';
import { failureDismissalTarget, isFailedSession } from '../notificationsLogic';

beforeEach(() => {
  useSessionStore.getState().handleSignedOut();
  useSessionStore.setState({ auth: 'signed_in' });
  useUiStore.setState({ route: { name: 'priority' }, priorityTab: 'activity' });
});

afterEach(() => {
  cleanup();
  useSessionStore.getState().handleSignedOut();
});

it('uses only the daemon failure dismissal identity for session menus', () => {
  const failure = { generation: 7, state: 'error', last_error: 'worker stopped' };
  const row = liveRow('s', { attention: 'failed', notification_dismissal: { failure } });
  expect(isFailedSession(row)).toBe(true);
  expect(failureDismissalTarget(row)).toEqual({ failure });
  expect(failureDismissalTarget(liveRow('s', { notification_dismissal: { read_through: 2 } }))).toBeNull();
});

it('distinguishes live failures from muted historical failures without Activity dismissal', () => {
  const live = priorityItem({
    id: 'live', session_id: 's1', kind: 'failure', failure_attention: 'failed', historical: false,
    headline: 'Current failure', actions: { open_session: true },
  });
  const historical = priorityItem({
    id: 'historical', session_id: 's2', kind: 'failure', failure_attention: 'unreachable', historical: true,
    headline: 'Earlier failure', actions: { open_session: true },
  });
  useSessionStore.getState().applySnapshot(snapshot([
    liveRow('s1', { title: 'Live session', attention: 'failed' }),
    liveRow('s2', { title: 'Historical session' }),
  ], { meta: { priority_activity: priorityActivity([live, historical]) } }));
  render(<NotificationsView />);
  const liveRowElement = document.querySelector('[data-priority-entry="live"]')!;
  const historicalRowElement = document.querySelector('[data-priority-entry="historical"]')!;
  expect(liveRowElement).toHaveAttribute('data-priority-live-failure', 'true');
  expect(liveRowElement.querySelector('.border-danger\\/50')).not.toBeNull();
  expect(historicalRowElement).not.toHaveAttribute('data-priority-live-failure');
  expect(historicalRowElement.querySelector('.border-danger\\/50')).toBeNull();
  expect(historicalRowElement).toHaveTextContent('Unreachable');
  expect(within(screen.getByRole('tabpanel', { name: 'Activity' })).queryByRole('button', { name: /Dismiss/ })).toBeNull();
});
