import { randomUUID } from 'node:crypto';

/** An item of the daemon's Notifications list. */
export interface NotificationItem {
  itemId: string;
  /** The group in Priority, used for the title and Mute. */
  sessionId: string;
  /** The session where the person answers. */
  targetSessionId: string;
}

export type TrayTarget = NotificationItem & { decisionId?: string; label: string };

export function stillOffered(waiting: readonly TrayTarget[], target: NotificationItem): boolean {
  return waiting.some(item => item.itemId === target.itemId && item.sessionId === target.sessionId);
}

export interface SystemAttention extends AttentionContext {
  connected: boolean;
  notificationCount: number;
  badgeCount: number;
  working: number;
  image: string | null;
  urgent: TrayTarget[];
  away: boolean;
}

export interface AttentionContext { connectionId: string; epoch: string }

/** One epoch belongs to one renderer document and connection selection. */
export class AttentionContexts {
  private epoch = randomUUID();

  invalidate(): void { this.epoch = randomUUID(); }
  capture(): string { return this.epoch; }
  current(epoch: string): boolean { return epoch === this.epoch; }
  matches(context: AttentionContext, selectedId: string | null): boolean {
    return this.current(context.epoch) && context.connectionId === selectedId;
  }
}

/** A request keeps the document epoch and, for lock actions, its lock lifetime. */
export function actionScope(contexts: AttentionContexts, epoch: string | null, required: boolean, lockCurrent?: () => boolean): () => boolean {
  return () => (epoch === null ? !required : contexts.current(epoch)) && (lockCurrent?.() ?? true);
}

/** Capture the document at admission, before a connection or request body can wait. */
export function documentScope(contexts: AttentionContexts, active: boolean, additional?: () => boolean): () => boolean {
  const epoch = active ? contexts.capture() : null;
  return () => epoch !== null && contexts.current(epoch) && (additional?.() ?? true);
}
