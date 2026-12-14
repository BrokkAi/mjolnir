import { isUpgradeRefusal, waitForUpgrade } from '../../web/src/api/upgrade.ts';
import { forward } from './proxy.ts';
import type { Connections } from './connections.ts';
import type { Fetch } from './daemon.ts';
import { t } from './l10n.ts';

/** Retry the lock only after the daemon explicitly refused it for upgrade. */
export async function setOperatorAway(
  origin: string, connections: Connections, fetchImpl: Fetch, current: () => boolean,
  pause?: () => Promise<void>,
): Promise<Response | null> {
  const scope = { current };
  while (current()) {
    const response = await forward(new Request(`${origin}/api/v1/actions`, {
      method: 'POST', headers: { 'content-type': 'application/json' },
      body: JSON.stringify({ action: 'set-operator-away', away: true }),
    }), connections, fetchImpl, scope);
    if (!current()) { await response.body?.cancel(); return null; }
    if (!isUpgradeRefusal(response)) return response;
    await response.arrayBuffer().catch(() => {});
    const ready = await waitForUpgrade(
      () => forward(new Request(`${origin}/`), connections, fetchImpl, scope), () => current() && connections.target() !== null, undefined, pause,
    );
    if (!ready) {
      if (current() && !connections.target()) throw new Error(connections.state().error ?? t('The Mjolnir daemon is not reachable.'));
      return null;
    }
  }
  return null;
}
