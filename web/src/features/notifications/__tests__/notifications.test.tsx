import { cleanup, render, screen, waitFor } from '@testing-library/react';
import { afterEach, expect, it, vi } from 'vitest';
import { jsonResponse, mockFetch } from '../../../test-utils';
import { LazyMessage } from '../NotificationItem';
import { priorityMessageSelector } from '../notificationsLogic';

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

it('maps Priority message references to exactly one lazy selector', async () => {
  expect(priorityMessageSelector({ message_id: 'reply-1', revision: 2 })).toEqual({ message_id: 'reply-1' });
  expect(priorityMessageSelector({ through_ordinal: 7, revision: 3 })).toEqual({ through: 7 });
  const { calls } = mockFetch({
    '/api/v1/sessions/s1/notification-message': () => jsonResponse({ session_id: 's1', text: 'Full **answer**' }),
  });
  render(<LazyMessage sessionId="s1" selector={priorityMessageSelector({ message_id: 'reply-1', revision: 2 })} />);
  expect(await screen.findByText('answer')).toBeInTheDocument();
  await waitFor(() => expect(calls).toHaveLength(1));
  expect(calls[0].url).toContain('message_id=reply-1');
  expect(calls[0].url).not.toContain('through=');
});
