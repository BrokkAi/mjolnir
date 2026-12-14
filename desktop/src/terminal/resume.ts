export type TerminalResumeAction = 'defer' | 'reattach' | 'abort' | 'attach';

/** Never repeat an initial create request on a wake until its shell id is known. */
export function terminalResumeAction(hasShell: boolean, retryPending: boolean, attachInFlight: boolean): TerminalResumeAction {
  if (!hasShell) return 'defer';
  if (retryPending) return 'reattach';
  if (attachInFlight) return 'abort';
  return 'attach';
}
