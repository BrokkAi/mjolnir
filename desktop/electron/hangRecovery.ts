// Recovery for a window whose renderer still runs but has stopped answering.
// An unexpected renderer exit is crashRecovery.ts's job; this owns only the
// hang: when to ask, when to stop asking, and which exit it asked for.
//
// Each phase holds the resources it needs (the open question, the timer that
// asks again), and every transition goes through `enter`, which releases the
// old phase's resources. A timer or a question cannot outlive its phase.

import type { RendererExit } from './crashRecovery.ts';

/** How long Wait gives the renderer before the question comes back. */
export const ASK_AGAIN_AFTER_MS = 15_000;

export interface HangRecoveryPorts {
  /**
   * Ask whether to reload. Resolves true for Reload, false for Wait. Closes the
   * question when `signal` aborts; whatever it resolves to then is ignored.
   */
  ask(signal: AbortSignal): Promise<boolean>;
  /** End the stuck renderer. Its exit arrives at `exited`. */
  terminate(): void;
  /** Reload a renderer that is answering. */
  reload(): void;
  setTimer(run: () => void, ms: number): unknown;
  clearTimer(timer: unknown): void;
  /** A failed question; the controller asks again after the Wait delay. */
  reportError(error: unknown): void;
}

type Phase =
  | { name: 'responsive' }
  /** Not answering, but nobody may be asked now: the window is hidden or the app is quitting. */
  | { name: 'hung' }
  | { name: 'asking'; abort: AbortController }
  | { name: 'waiting'; timer: unknown }
  /** Reload was chosen; the renderer is being ended. */
  | { name: 'replacing' }
  /** The window closed or the app is quitting. */
  | { name: 'stopped' };

export type HangPhase = Phase['name'];

export class HangRecovery {
  private phase: Phase = { name: 'responsive' };
  private askable: boolean;
  private readonly ports: HangRecoveryPorts;
  private readonly askAgainAfterMs: number;

  constructor(ports: HangRecoveryPorts, opts: { askable: boolean; askAgainAfterMs?: number }) {
    this.ports = ports;
    this.askable = opts.askable;
    this.askAgainAfterMs = opts.askAgainAfterMs ?? ASK_AGAIN_AFTER_MS;
  }

  get state(): HangPhase {
    return this.phase.name;
  }

  unresponsive(): void {
    if (this.phase.name === 'responsive') this.notAnswering();
  }

  responsive(): void {
    const name = this.phase.name;
    if (name === 'hung' || name === 'asking' || name === 'waiting') this.enter({ name: 'responsive' });
  }

  /**
   * Whether a question may be shown now: the window is visible and the app is
   * not quitting. Changes when the window is shown, hidden, minimized or
   * restored, and when a quit starts or the page cancels it.
   */
  setAskable(askable: boolean): void {
    this.askable = askable;
    const name = this.phase.name;
    if (!askable && (name === 'asking' || name === 'waiting')) this.enter({ name: 'hung' });
    else if (askable && name === 'hung') this.ask();
  }

  /** The person chose Reload from the menu. */
  reloadRequested(): void {
    switch (this.phase.name) {
      case 'responsive': this.ports.reload(); return;
      // Reloading a renderer that does not answer waits on it; ask now, with
      // the warning about unsaved changes, and end it if the answer is Reload.
      case 'hung': case 'waiting': if (this.askable) this.ask(); return;
      case 'asking': case 'replacing': case 'stopped': return;
    }
  }

  /**
   * The renderer exited. Returns whether Reload asked for it, or null once
   * stopped. The caller starts the replacement either way.
   */
  exited(): RendererExit | null {
    const name = this.phase.name;
    if (name === 'stopped') return null;
    this.enter({ name: 'responsive' });
    return name === 'replacing' ? 'requested' : 'unexpected';
  }

  stop(): void {
    this.enter({ name: 'stopped' });
  }

  private notAnswering(): void {
    if (this.askable) this.ask();
    else this.enter({ name: 'hung' });
  }

  private ask(): void {
    const phase: Phase = { name: 'asking', abort: new AbortController() };
    this.enter(phase);
    this.ports.ask(phase.abort.signal).then(reload => {
      if (this.phase !== phase) return;
      if (reload) {
        this.enter({ name: 'replacing' });
        this.ports.terminate();
      } else this.waitThenAsk();
    }, (error: unknown) => {
      if (this.phase !== phase) return;
      this.ports.reportError(error);
      this.waitThenAsk();
    });
  }

  private waitThenAsk(): void {
    const phase: Phase = { name: 'waiting', timer: undefined };
    this.enter(phase);
    phase.timer = this.ports.setTimer(() => { if (this.phase === phase) this.notAnswering(); }, this.askAgainAfterMs);
  }

  private enter(next: Phase): void {
    const previous = this.phase;
    this.phase = next;
    if (previous.name === 'asking') previous.abort.abort();
    else if (previous.name === 'waiting') this.ports.clearTimer(previous.timer);
  }
}
