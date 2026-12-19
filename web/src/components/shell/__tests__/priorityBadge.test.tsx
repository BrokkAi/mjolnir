import { cleanup, fireEvent, render, screen } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { useSessionStore } from '../../../stores/useSessionStore';
import { useUiStore } from '../../../stores/useUiStore';
import { BottomNav } from '../BottomNav';
import { MobileHeader } from '../MobileHeader';
import { NavContent } from '../NavContent';

const activity = vi.hoisted(() => ({ count: 0 }));
vi.mock('../../../stores/activitySinceViewed', () => ({ useActivitySinceViewed: () => activity.count }));

beforeEach(() => {
  activity.count = 0;
  useUiStore.setState({ route: { name: 'workspace' }, implicitRoute: false, priorityTab: 'notifications' });
  useSessionStore.setState({ auth: 'signed_in' });
});
afterEach(cleanup);

describe.each([['sidebar', NavContent], ['bottom navigation', BottomNav]] as const)('%s Priority button', (_name, Component) => {
  it('opens Activity when it has a badge', () => {
    activity.count = 2;
    render(<Component />);
    fireEvent.click(screen.getByRole('button', { name: /Priority/ }));
    expect(useUiStore.getState().route.name).toBe('priority');
    expect(useUiStore.getState().priorityTab).toBe('activity');
  });

  it('preserves the last tab without a badge', () => {
    render(<Component />);
    fireEvent.click(screen.getByRole('button', { name: /Priority/ }));
    expect(useUiStore.getState().route.name).toBe('priority');
    expect(useUiStore.getState().priorityTab).toBe('notifications');
  });
});

it('opens Activity from the mobile header badge', () => {
  activity.count = 1;
  render(<MobileHeader />);
  fireEvent.click(screen.getByRole('button', { name: 'Activity (1)' }));
  expect(useUiStore.getState().route.name).toBe('priority');
  expect(useUiStore.getState().priorityTab).toBe('activity');
});
