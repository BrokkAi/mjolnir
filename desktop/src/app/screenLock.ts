/** Own the lifetime of lock-triggered AFK requests and defer errors until unlock. */
export function screenLockHandler(options: {
  eligible: () => boolean;
  signedIn: () => boolean;
  currentSignIn: () => () => boolean;
  request: (lockId: string, signal: AbortSignal) => Promise<string | null>;
  report: (error: string) => void;
}): { onLock: (lockId: string | null) => void; dispose: () => void } {
  let pending: AbortController | null = null;
  let error: { message: string; current: () => boolean } | null = null;
  let locked = false;
  let disposed = false;
  const abort = () => { pending?.abort(); pending = null; };
  return {
    onLock(lockId) {
      if (disposed) return;
      if (lockId === null) {
        locked = false;
        abort();
        if (error && error.current() && options.signedIn()) options.report(error.message);
        error = null;
        return;
      }
      locked = true;
      abort();
      if (!options.eligible()) return;
      const current = options.currentSignIn();
      const controller = new AbortController();
      pending = controller;
      const failed = (message: string) => {
        if (disposed || !current() || !options.signedIn()) return;
        if (locked) error = { message, current };
        else options.report(message);
      };
      void options.request(lockId, controller.signal).then(result => {
        if (result) failed(result);
      }, reason => {
        if (controller.signal.aborted && reason === controller.signal.reason) return;
        failed(reason instanceof Error ? reason.message : String(reason));
      }).finally(() => {
        if (pending === controller) pending = null;
      });
    },
    dispose() { disposed = true; abort(); error = null; },
  };
}
