import type { DeepLinkTarget } from './deeplink.ts';

/** One pending navigation, optionally tied to the daemon that produced it. */
export class PendingOpen {
  private pending: { target: DeepLinkTarget; connectionId?: string } | null = null;
  set(target: DeepLinkTarget, connectionId?: string): void { this.pending = { target, connectionId }; }
  setIfEmpty(target: DeepLinkTarget): void { if (!this.pending) this.set(target); }
  clear(): void { this.pending = null; }
  take(connectionId: string | null): DeepLinkTarget | null {
    const pending = this.pending;
    this.pending = null;
    return pending && (pending.connectionId === undefined || pending.connectionId === connectionId) ? pending.target : null;
  }
}
