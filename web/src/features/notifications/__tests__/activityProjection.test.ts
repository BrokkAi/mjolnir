import { describe, expect, it } from 'vitest';
import type { DecisionCard, NotificationCard } from '../../../api/types';
import { liveRow } from '../../../test-utils';
import { activityEntries, projectActivity, retainActivity } from '../notificationsLogic';

describe('Activity projection', () => {
  it('orders dated simultaneous launch arrivals by event time and undated failures last', () => {
    const row = liveRow('s', { notification_card: {
      badge: 'important', holder: null, dismissal: null, form: null,
      entries: [{ completed_ordinal: 1, completed_at_ms: 20, kind: 'important', message: 'none' }],
    } });
    const first = retainActivity(projectActivity([], [], [{ id: 'first', workspace_id: 'w', created_at_ms: 100 }]));
    const launches = [
      { id: 'first', workspace_id: 'w', created_at_ms: 100 },
      { id: 'after', workspace_id: 'w', created_at_ms: 30 },
      { id: 'before', workspace_id: 'w', created_at_ms: 10 },
      { id: 'undated', workspace_id: 'w' },
    ];
    const next = retainActivity(projectActivity([row, liveRow('failed', { attention: 'failed' })], [], launches), first);
    expect(next.entries.map(entry => entry.id)).toEqual([
      'launch-failure:first', 'launch-failure:before', 'completion:s:1', 'launch-failure:after',
      'launch-failure:undated', 'failure:failed:observed:0',
    ]);
    const later = retainActivity(projectActivity([row], [], [...launches, { id: 'late', workspace_id: 'w', created_at_ms: 1 }]), next);
    expect(later.entries.at(-1)?.id).toBe('launch-failure:late');
  });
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
      .toEqual(['failure:a:observed:0', 'decision:b', 'decision:a']);
  });

  it('keys recorded failures by their database occurrence generation', () => {
    const row = (generation: number) => liveRow('s', {
      attention: 'failed', notification_dismissal: { failure: { generation, state: 'error' } },
    });
    expect(activityEntries([row(7)], [], [])[0].id).toBe('failure:s:7:failed:observed:0');
    expect(activityEntries([row(8)], [], [])[0].id).toBe('failure:s:8:failed:observed:0');
  });

  it('retains the newest thousand events with stable completion identities', () => {
    const card: NotificationCard = {
      badge: 'important', holder: null, dismissal: null, form: null,
      entries: Array.from({ length: 1002 }, (_, completed_ordinal) => ({ completed_ordinal, completed_at_ms: completed_ordinal + 1, kind: 'important', message: 'none' })),
    };
    const entries = activityEntries([liveRow('s', { notification_card: card })], [], []);
    expect(entries).toHaveLength(1000);
    expect(entries[0].id).toBe('completion:s:2');
    expect(entries.at(-1)?.id).toBe('completion:s:1001');
  });
});
