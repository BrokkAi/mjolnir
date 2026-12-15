import { describe, expect, it } from 'vitest';
import type { DecisionCard, NotificationCard } from '../../../api/types';
import { liveRow } from '../../../test-utils';
import { activityEntries } from '../notificationsLogic';

describe('Activity projection', () => {
  it('interleaves each completion, form, decision and launch failure by event time', () => {
    const card: NotificationCard = {
      badge: 'needs_input', holder: 'holder', dismissal: null, since_ms: 1,
      entries: [9, 10].map(completed_ordinal => ({ completed_ordinal, completed_at_ms: 10, kind: 'needs_input', message: 'none' })),
      form: { request_id: 'request', raised_at_ms: 30, message: 'Question' },
    };
    const row = liveRow('s', { notification_card: card });
    const decision = { decision_id: 'd', session_id: 's', status: 'open', created_at_ms: 10, updated_at_ms: 10, headline: 'Decide', options: [] } as DecisionCard;
    const entries = activityEntries([row], [decision], [{ id: 'f', workspace_id: 'w', created_at_ms: 20 }]);
    expect(entries.map(entry => entry.id)).toEqual(['completion:s:9', 'completion:s:10', 'decision:d', 'launch-failure:f', 'form:s:holder:request:30']);
  });

  it('orders equal-time non-decisions before decisions, then decisions by descending ID', () => {
    const rows = [liveRow('a', { attention: 'failed', last_activity_at_ms: 10 }), liveRow('z')];
    const cards = ['a', 'b'].map(id => ({
      decision_id: id, session_id: 'z', status: 'open', created_at_ms: 10,
      updated_at_ms: 10, headline: id, options: [],
    }) as DecisionCard);
    expect(activityEntries(rows, cards, []).map(entry => entry.id))
      .toEqual(['notification:a', 'decision:b', 'decision:a']);
  });

  it('retains the newest thousand events with stable completion identities', () => {
    const card: NotificationCard = {
      badge: 'important', holder: null, dismissal: null, form: null,
      entries: Array.from({ length: 1002 }, (_, completed_ordinal) => ({ completed_ordinal, completed_at_ms: completed_ordinal, kind: 'important', message: 'none' })),
    };
    const entries = activityEntries([liveRow('s', { notification_card: card })], [], []);
    expect(entries).toHaveLength(1000);
    expect(entries[0].id).toBe('completion:s:2');
    expect(entries.at(-1)?.id).toBe('completion:s:1001');
  });
});
