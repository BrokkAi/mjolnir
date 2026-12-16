import { t } from '../l10n';
import { markActivityRead } from '../api/client';
import type { ActivityFeed } from '../api/types';
import { activityDecisionId, filterAcceptedActivity, projectActivity, workCompleteEntryId, type ActivityEntry } from '../features/notifications/notificationsLogic';
import { visibleLaunchFailures } from './selectors';
import { sameCursor, useSessionStore } from './useSessionStore';

type Session = ReturnType<typeof useSessionStore.getState>;

export function activityDeck(session: Session, feed: ActivityFeed) {
  const failures = visibleLaunchFailures(session.meta?.launch_failures, session.dismissedLaunchFailureIds);
  const live = filterAcceptedActivity(projectActivity(Object.values(session.sessionsById), session.decisionCards, failures),
    session.acceptedDismissals, session.acceptedWorkCompleteDismissals);
  const byId = new Map(live.map(entry => [entry.id, entry]));
  const fallback = new Map(live.flatMap(entry => entry.kind === 'notification' && entry.part === 'fallback'
    ? [[entry.sessionId, entry] as const] : []));
  const launches: Extract<ActivityEntry, { kind: 'launch' }>[] = [];
  const entries: ActivityEntry[] = [];
  const sequences: number[] = [];
  for (const ref of feed.entries) {
    if (ref.kind === 'launch') {
      // Only a browser can see or acknowledge a launch alert.
      if (!ref.launch_id || session.sessionsById[ref.session_id]?.notifications_ignored) continue;
      const id = `launch-failure:${ref.launch_id}`;
      const liveAlert = byId.get(id);
      const launch = liveAlert?.kind === 'launch' ? liveAlert : {
        kind: 'launch' as const, id, timestampMs: ref.created_at_ms, sessionId: ref.session_id || null,
        historical: true,
        failure: { id: ref.launch_id, workspace_id: ref.launch_workspace_id ?? '', session_id: ref.session_id || undefined,
          error: ref.headline, created_at_ms: ref.created_at_ms },
      };
      entries.push(launch);
      launches.push(launch);
      continue;
    }
    const { session_id: sessionId, created_at_ms: timestampMs, completion } = ref;
    const row = session.sessionsById[sessionId];
    if (!row) continue;
    const history = (id: string, label: string, headline = ref.headline ?? ''): ActivityEntry =>
      ({ kind: 'history', id, sessionId, timestampMs, row, headline, label, response: ref.response });
    let entry: ActivityEntry | undefined;
    const visibleDecision = !row.notifications_ignored || ref.review_checkin;
    switch (ref.kind) {
      case 'response':
        if (ref.response && visibleDecision) entry = history(`response:${ref.decision_id}`, t('Your decision'));
        break;
      case 'completion':
        if (completion && !row.notifications_ignored) entry = {
          kind: 'notification', id: `completion:${sessionId}:${completion.completed_ordinal}`, sessionId, timestampMs,
          item: { row, timestamp: timestampMs, badge: completion.kind }, part: 'entry', completion,
        };
        break;
      case 'decision': {
        if (!ref.decision_id) break;
        const id = activityDecisionId(ref.decision_id);
        entry = byId.get(id);
        if (!entry && visibleDecision) {
          entry = history(id, t('Decision'));
        }
        break;
      }
      case 'form': {
        if (row.notifications_ignored || !ref.request_id || !ref.holder || ref.form_message == null) break;
        if (ref.historical) {
          entry = history(`form:${sessionId}:${ref.seq}`, t('Input request'), ref.form_message);
          break;
        }
        const formRow = { ...row, notification_card: {
          badge: 'needs_input' as const, holder: ref.holder, entries: [], dismissal: null,
          form: { source: ref.native ? 'native' as const : 'elicitation' as const, request_id: ref.request_id,
            raised_at_ms: timestampMs, message: ref.form_message },
        } };
        entry = { kind: 'notification', id: `form:${sessionId}:${ref.seq}`, sessionId, timestampMs, part: 'form',
          item: { row: formRow, timestamp: timestampMs, badge: 'needs_input' } };
        break;
      }
      case 'work_complete': {
        if (row.notifications_ignored || !ref.episode_id) break;
        const id = workCompleteEntryId(sessionId, ref.episode_id);
        if (!ref.historical) entry = byId.get(id);
        entry ??= history(id, t('Work complete'), t('Agent has finished its work'));
        break;
      }
      case 'failure': {
        const target = row.notification_dismissal;
        const failure = fallback.get(sessionId);
        if (row.notifications_ignored) break;
        const id = `failure:${sessionId}:${ref.seq}`;
        if (!ref.historical && failure && row.attention === ref.failure_attention &&
            (target && 'failure' in target ? target.failure.generation : 0) === (ref.failure_gen ?? 0)) {
          entry = { ...failure, id };
        } else {
          entry = history(id, ref.failure_attention === 'unreachable' ? t('Unreachable') : t('Failed'));
        }
      }
    }
    if (entry) {
      sequences.push(ref.seq);
      entries.push(entry);
    }
  }
  return { entries, sequences, launches };
}

// A read belongs to one signed-in daemon incarnation. Retain the greatest
// rendered sequence while one request is in flight and forget stale replies.
export function activityReader(refresh: () => void) {
  let generation = 0;
  let incarnation = '';
  let highWater = 0;
  let desired = 0;
  let acknowledged = 0;
  let saving = false;
  let retry: ReturnType<typeof setTimeout> | undefined;
  let backoff = 1000;
  let seen = new Set<string>();
  function reset() {
    generation++;
    desired = acknowledged = highWater = 0;
    saving = false;
    clearTimeout(retry);
    retry = undefined;
    backoff = 1000;
    seen.clear();
  }
  function save() {
    if (saving || retry || desired <= acknowledged) return;
    const current = generation;
    saving = true;
    const sent = desired;
    void markActivityRead(sent, incarnation).then(result => {
      if (generation !== current) return;
      if (result.read_through_seq < sent) throw new Error('Activity changed before acknowledgement');
      saving = false;
      acknowledged = Math.max(acknowledged, result.read_through_seq);
      backoff = 1000;
      save();
      refresh();
    }).catch(error => {
      if (generation !== current) return;
      saving = false;
      console.warn('Could not save Activity read position, retrying', error);
      retry = setTimeout(() => { retry = undefined; save(); refresh(); }, backoff);
      backoff = Math.min(30000, backoff * 2);
      refresh();
    });
  }
  function project(session: Session, feed: ActivityFeed, visible: boolean) {
    if (incarnation !== feed.incarnation || feed.high_water_seq < highWater) {
      reset();
      incarnation = feed.incarnation;
    }
    highWater = feed.high_water_seq;
    const { entries, sequences, launches } = activityDeck(session, feed);
    acknowledged = Math.max(acknowledged, feed.read_through_seq);
    if (visible && session.auth === 'signed_in' && sameCursor(session.cursor, session.decisionCardsCursor)) {
      desired = Math.max(desired, sequences.at(-1) ?? 0);
      seen = new Set(launches.map(entry => entry.id));
      save();
    }
    const floor = saving ? Math.max(desired, acknowledged) : acknowledged;
    const count = sequences.filter(seq => seq > floor).length + launches.filter(entry => !seen.has(entry.id)).length;
    return { entries, count };
  }
  return { project, reset };
}
