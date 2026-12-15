export const CRASH_MAX_ATTEMPTS = 3;
export const CRASH_WINDOW_MS = 60_000;
export const CRASH_RELOAD_DELAY_MS = 500;
export const RECOVERABLE_CRASH_REASONS = new Set(['crashed', 'oom', 'killed', 'abnormal-exit', 'memory-eviction']);
export type CrashDecision = { action: 'ignore' } | { action: 'reload'; delayMs: number } | { action: 'prompt' };
export class CrashRecoveryTracker {
  private attempts: number[] = [];
  private readonly maxAttempts: number;
  private readonly windowMs: number;
  private readonly reloadDelayMs: number;
  constructor(opts: { maxAttempts?: number; windowMs?: number; reloadDelayMs?: number } = {}) {
    this.maxAttempts = opts.maxAttempts ?? CRASH_MAX_ATTEMPTS;
    this.windowMs = opts.windowMs ?? CRASH_WINDOW_MS;
    this.reloadDelayMs = opts.reloadDelayMs ?? CRASH_RELOAD_DELAY_MS;
  }
  record(reason: string, now = Date.now()): CrashDecision {
    if (reason === 'clean-exit') return { action: 'ignore' };
    if (!RECOVERABLE_CRASH_REASONS.has(reason)) return { action: 'prompt' };
    this.attempts = this.attempts.filter(time => time > now - this.windowMs);
    if (this.attempts.length >= this.maxAttempts) return { action: 'prompt' };
    this.attempts.push(now);
    return { action: 'reload', delayMs: this.reloadDelayMs };
  }
  reset(): void { this.attempts = []; }
}
