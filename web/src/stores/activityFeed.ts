import { markActivityRead } from '../api/client';
import type { PriorityActivity } from '../api/types';

interface Session {
  auth: string;
  sessionsById: Record<string, unknown>;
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

  function project(session: Session, activity: PriorityActivity, visible: boolean) {
    if (incarnation !== activity.incarnation || activity.high_water_seq < highWater) {
      reset();
      incarnation = activity.incarnation;
    }
    highWater = activity.high_water_seq;
    acknowledged = Math.max(acknowledged, activity.read_through_seq);
    const launches = activity.items.filter(item => item.kind === 'launch');
    const renderedNonLaunch = activity.items.filter(item => item.kind !== 'launch' && session.sessionsById[item.session_id]);
    if (visible && session.auth === 'signed_in') {
      for (const item of renderedNonLaunch) desired = Math.max(desired, item.unread_seq ?? 0);
      seen = new Set(launches.map(item => item.id));
      save();
    }
    const floor = saving ? Math.max(desired, acknowledged) : acknowledged;
    const nonLaunch = renderedNonLaunch.filter(item => (item.unread_seq ?? 0) > floor).length;
    const count = nonLaunch + launches.filter(item => !seen.has(item.id)).length;
    return { entries: activity.items, count };
  }

  return { project, reset };
}
