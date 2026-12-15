import { randomUUID } from 'node:crypto';

export type TrayTarget = { sessionId: string; decisionId?: string; label: string };
export interface SystemAttention extends AttentionContext {
  connected: boolean;
  count: number;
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
