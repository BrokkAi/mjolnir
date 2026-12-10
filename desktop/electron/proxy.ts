// Forwards the renderer's /api and /auth requests to the active daemon.
//
// The renderer is served from the app's own origin and never learns a
// daemon's address or its session cookie. This is the one place that adds the
// cookie, keeps a renewed one, and reacts when the local daemon was restarted
// under the app.

import type { Connections, Target } from './connections.ts';
import type { Fetch } from './daemon.ts';
import { t, tf } from './l10n.ts';

/** Request headers that describe the renderer's own origin and must not reach the daemon. */
const DROPPED_REQUEST_HEADERS = ['host', 'origin', 'referer', 'cookie', 'connection', 'content-length'];
/** Response headers the renderer must not see, or that no longer describe the body it gets. */
const DROPPED_RESPONSE_HEADERS = ['set-cookie', 'content-encoding', 'content-length', 'transfer-encoding', 'connection'];

function failure(status: number, error: string): Response {
  return new Response(JSON.stringify({ error }), {
    status,
    headers: { 'content-type': 'application/json', 'cache-control': 'no-store' },
  });
}

function unreachable(connections: Connections): Response {
  const reason = connections.state().error ?? t('The Mjolnir daemon is not reachable.');
  return failure(502, reason);
}

export function isDaemonPath(pathname: string): boolean {
  return pathname.startsWith('/api/') || pathname.startsWith('/auth/');
}

export async function forward(request: Request, connections: Connections, fetchImpl: Fetch): Promise<Response> {
  const url = new URL(request.url);
  const headers = new Headers(request.headers);
  for (const name of DROPPED_REQUEST_HEADERS) headers.delete(name);
  // The body is read once so a refused request can be sent again unchanged.
  const body = request.method === 'GET' || request.method === 'HEAD' ? undefined : await request.arrayBuffer();

  /** The address and session the last attempt used, to tell whether they were since replaced. */
  let used: Target | null = null;
  const send = async (): Promise<Response | null> => {
    await connections.settled();
    const target = connections.target();
    used = target;
    if (!target) return null;
    const outgoing = new Headers(headers);
    if (target.cookie) outgoing.set('cookie', target.cookie);
    const response = await fetchImpl(target.origin + url.pathname + url.search, {
      method: request.method,
      headers: outgoing,
      body,
      signal: request.signal,
      redirect: 'manual',
    });
    await connections.noteCookies(target.origin, response);
    return response;
  };
  /**
   * Find the local daemon again, unless another request already did since
   * this one was sent: then the newer address and session are simply used.
   */
  const recover = async (): Promise<void> => {
    await connections.settled();
    if (connections.target() === used) await connections.refreshLocal();
  };

  let response: Response | null;
  try {
    response = await send();
    // The local daemon refused this app's session: it was signed out, or the
    // key that signs sessions was replaced. The refusal means the request was
    // not accepted: sign in again and send the same request once more.
    if (response?.status === 401 && connections.activeIsLocal && url.pathname !== '/auth/session') {
      await response.arrayBuffer().catch(() => undefined);
      await recover();
      response = await send();
    }
  } catch (error) {
    if (request.signal.aborted) throw error;
    if (!connections.activeIsLocal) return failure(502, tf('Could not reach the daemon: %s', error instanceof Error ? error.message : String(error)));
    // Nothing answered at the local address: the daemon stopped, or restarted
    // on another port. Find (and if needed start) it, then try once more. A
    // connection that was never made delivered nothing, so this is safe for
    // any method.
    await recover();
    try {
      response = await send();
    } catch {
      return unreachable(connections);
    }
  }
  if (!response) return unreachable(connections);

  const outgoing = new Headers(response.headers);
  for (const name of DROPPED_RESPONSE_HEADERS) outgoing.delete(name);
  return new Response(response.status === 204 || response.status === 304 ? null : response.body, {
    status: response.status,
    statusText: response.statusText,
    headers: outgoing,
  });
}
