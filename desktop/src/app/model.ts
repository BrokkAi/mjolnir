// Derived views of the daemon's session rows for the desktop shell. Every
// fact here comes from a row the daemon computed; nothing is recomputed that
// the daemon already decided (attention, verdicts, capabilities).

import { isParkedRoot, type DecisionCard, type SessionAttention, type SessionRow, type SnapshotMetadata } from '@/api/types';
import { sessionActivityLabel } from '@/features/dashboard/SessionCard';
import { t, tf } from '@/l10n';
import { compareSessionCreation } from '../../../web/src/features/conversation/sessionOrder';

export function countsDecisionCard(card: DecisionCard, row: SessionRow | undefined): row is SessionRow {
  return row !== undefined && card.status === 'open' && card.hidden_in_priority !== true;
}

const RANK: Record<SessionAttention, number> = {
  needs_input: 0,
  failed: 1,
  important: 2,
  unread: 3,
  working: 4,
  unreachable: 5,
  idle: 6,
  unknown: 6,
  inactive: 7,
};

export function rank(attention: SessionAttention): number {
  return RANK[attention] ?? 6;
}

export function visibleDecisionCounts(cards: readonly DecisionCard[], rows: Record<string, SessionRow>): Map<string, number> {
  const counts = new Map<string, number>();
  for (const card of cards) {
    if (!countsDecisionCard(card, rows[card.session_id])) continue;
    counts.set(card.session_id, (counts.get(card.session_id) ?? 0) + 1);
  }
  return counts;
}

export function newestDecisionForSession(
  cards: readonly DecisionCard[],
  rows: Record<string, SessionRow>,
  sessionId: string,
): DecisionCard | undefined {
  return cards.find(card => card.session_id === sessionId && countsDecisionCard(card, rows[sessionId]));
}

/** A suspend in progress is not agent work, even while the daemon reports its transition as working. */
export function isSuspending(row: SessionRow): boolean {
  return row.lifecycle === 'suspending' ||
    row.operation?.kind === 'suspend' ||
    row.verdict?.transition === 'suspending';
}

export function effectiveAttention(row: SessionRow, decisionCounts?: ReadonlyMap<string, number>): SessionAttention {
  void decisionCounts;
  if (isSuspending(row) && row.attention === 'working') return 'inactive';
  return row.attention;
}

/** The glyph and its tooltip for a row, keeping its suspend status instead of showing Working. */
export function displayAttention(row: SessionRow): { attention: SessionAttention; label?: string } {
  const attention = effectiveAttention(row);
  if (isSuspending(row) && row.attention === 'working') return { attention, label: t('Suspending') };
  return { attention };
}

/** What each attention state is called, in the language shown when it is drawn. */
export const ATTENTION_LABEL: Record<SessionAttention, () => string> = {
  needs_input: () => t('Needs your answer'),
  failed: () => t('Failed'),
  important: () => t('Important'),
  unread: () => t('Unread'),
  working: () => t('Working'),
  unreachable: () => t('Unreachable'),
  idle: () => t('Idle'),
  unknown: () => t('Unknown'),
  inactive: () => t('Inactive'),
};

export interface Tree {
  roots: SessionRow[];
  childrenOf: (id: string) => SessionRow[];
  /** The most urgent attention in a session's tree, so a waiting child lifts its parent. */
  treeAttention: (row: SessionRow) => SessionAttention;
}

export function buildTree(rows: Record<string, SessionRow>, decisionCounts?: ReadonlyMap<string, number>): Tree {
  const children = new Map<string, SessionRow[]>();
  const roots: SessionRow[] = [];
  for (const row of Object.values(rows)) {
    const parent = row.subagent_parent_id;
    if (parent && rows[parent]) {
      const list = children.get(parent);
      if (list) list.push(row);
      else children.set(parent, [row]);
    } else {
      roots.push(row);
    }
  }
  for (const list of children.values()) list.sort(compareSessionCreation);
  const childrenOf = (id: string) => children.get(id) ?? [];
  const treeAttention = (row: SessionRow): SessionAttention => {
    let best = effectiveAttention(row, decisionCounts);
    const visit = (id: string) => {
      for (const child of childrenOf(id)) {
        const attention = effectiveAttention(child, decisionCounts);
        if (rank(attention) < rank(best)) best = attention;
        visit(child.id);
      }
    };
    visit(row.id);
    return best;
  };
  return { roots, childrenOf, treeAttention };
}

export function lastActivityMs(row: SessionRow): number {
  return row.last_activity_at_ms ?? row.last_message_at_ms ?? Date.parse(row.updated_at) ?? 0;
}

export function relativeAge(ms: number, now: number): string {
  const seconds = Math.max(0, Math.round((now - ms) / 1000));
  if (seconds < 45) return t('now');
  if (seconds < 3600) return tf('%dm', Math.round(seconds / 60));
  if (seconds < 86400) return tf('%dh', Math.round(seconds / 3600));
  return tf('%dd', Math.round(seconds / 86400));
}

/**
 * One line that says what the session is doing or waiting for. A question
 * comes first; a session doing something shows the same activity label the web
 * viewer's cards use, as does a parked one; a quiet one shows the last line it
 * said. `now` is on the daemon's clock.
 */
export function snippet(row: SessionRow, now: number): string {
  if (row.question_message) return row.question_message;
  const message = row.notification_card?.entries.at(-1)?.message;
  if (message && typeof message === 'object') return message.found;
  const label = sessionActivityLabel(row, now);
  if (row.verdict.waiting_for) return label;
  const quiet = row.lifecycle === 'live' && !isParkedRoot(row) && !row.operation && !row.verdict.transition && !row.verdict.working && row.chat_phase !== 'running';
  if (quiet && row.detail !== false) {
    const last = [...(row.preview ?? [])].reverse().find(line => line.trim() && !line.trim().startsWith('```'));
    if (last) return last.replace(/^Mjolnir: /, '');
  }
  if (row.lifecycle === 'suspended' && !row.operation) return t('Suspended');
  return label === '[idle]' ? t('Idle') : label;
}

export function projectOf(row: SessionRow): string {
  return row.project_label || row.display_location || t('No project');
}

export function targetKind(meta: SnapshotMetadata | null, targetId: string): string {
  return meta?.targets.find(target => target.id === targetId)?.kind ?? '';
}

export function profileHarness(meta: SnapshotMetadata | null, profileId: string): string {
  return meta?.profiles.find(profile => profile.id === profileId)?.harness_kind ?? '';
}

export function configValue(row: SessionRow, key: string): string | undefined {
  if (row.detail === false) return undefined;
  return row.config_options?.find(option => option.key === key)?.current ?? undefined;
}
