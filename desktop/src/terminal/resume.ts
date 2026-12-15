export type TerminalResumeAction = 'reattach' | 'abort' | 'attach';

/** Wake retires the current attempt, including initial shell discovery. */
export function terminalResumeAction(retryPending: boolean, attachInFlight: boolean): TerminalResumeAction {
  if (retryPending) return 'reattach';
  if (attachInFlight) return 'abort';
  return 'attach';
}
