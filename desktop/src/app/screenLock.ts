/** Own the lifetime of lock-triggered AFK requests and defer errors until unlock. */
export function screenLockHandler(options: {
  eligible: () => boolean;
  signedIn: () => boolean;
  request: (lockId: string, signal: AbortSignal) => Promise<string | null>;
  report: (error: string) => void;
}): { onLock: (lockId: string | null) => void; dispose: () => void } {
  let pending: AbortController | null = null;
  let error: string | null = null;
  let disposed = false;
  const abort = () => { pending?.abort(); pending = null; };
  return {
    onLock(lockId) {
      if (disposed) return;
      if (lockId === null) {
        abort();
        if (error && options.signedIn()) options.report(error);
        error = null;
        return;
      }
      abort();
      if (!options.eligible()) return;
      const controller = new AbortController();
      pending = controller;
      void options.request(lockId, controller.signal).then(result => {
        if (!controller.signal.aborted && result) error = result;
      }, reason => {
        if (!controller.signal.aborted) error = reason instanceof Error ? reason.message : String(reason);
      }).finally(() => {
        if (pending === controller) pending = null;
      });
    },
    dispose() { disposed = true; abort(); error = null; },
  };
}
