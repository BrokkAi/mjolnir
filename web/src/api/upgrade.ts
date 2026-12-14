/** The daemon marks a refusal only when it did not accept the request. */
export function isUpgradeRefusal(response: Response): boolean {
  return response.status === 503 && response.headers.get('x-mj-upgrade') === 'pending';
}

function sleep(ms: number, signal?: AbortSignal): Promise<void> {
  return new Promise((resolve, reject) => {
    if (signal?.aborted) { reject(signal.reason); return; }
    const done = () => { signal?.removeEventListener('abort', abort); resolve(); };
    const timer = setTimeout(done, ms);
    const abort = () => { clearTimeout(timer); reject(signal?.reason); };
    signal?.addEventListener('abort', abort, { once: true });
  });
}

/** Wait for the daemon to serve again, stopping when the request loses its owner. */
export async function waitForUpgrade(
  probe: () => Promise<Response>, current: () => boolean, signal?: AbortSignal,
  pause: () => Promise<void> = () => sleep(250, signal),
): Promise<boolean> {
  while (current()) {
    await pause();
    signal?.throwIfAborted();
    if (!current()) return false;
    try {
      const response = await probe();
      await response.arrayBuffer().catch(() => {});
      if (!current()) return false;
      if (response.ok && response.headers.get('x-mj-upgrade') !== 'pending') return true;
    } catch (error) {
      if (signal?.aborted) throw error;
    }
  }
  return false;
}
