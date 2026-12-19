import { expect, it } from 'vitest';
import { liveRow } from '../../../test-utils';
import { failureDismissalTarget, isFailedSession } from '../notificationsLogic';

it('uses only the daemon failure dismissal identity for session menus', () => {
  const failure = { generation: 7, state: 'error', last_error: 'worker stopped' };
  const row = liveRow('s', { attention: 'failed', notification_dismissal: { failure } });
  expect(isFailedSession(row)).toBe(true);
  expect(failureDismissalTarget(row)).toEqual({ failure });
  expect(failureDismissalTarget(liveRow('s', { notification_dismissal: { read_through: 2 } }))).toBeNull();
});
