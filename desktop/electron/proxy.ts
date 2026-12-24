// Forwards the renderer's /api and /auth requests to the active daemon.
//
// The renderer is served from the app's own origin and never learns a
// daemon's address or its session cookie. This is the one place that adds the
// cookie, keeps a renewed one, and reacts when the local daemon was restarted
// under the app.

import { LOCAL_ID, type Connections, type Target } from './connections.ts';
import type { Fetch } from './daemon.ts';
import { t, tf } from './l10n.ts';

/** Request headers that describe the renderer's own origin and must not reach the daemon. */
const DROPPED_REQUEST_HEADERS = ['host', 'origin', 'referer', 'cookie', 'connection', 'content-length', 'x-mj-desktop-lock', 'x-mj-desktop-action'];
/** Response headers the renderer must not see, or that no longer describe the body it gets. */
const DROPPED_RESPONSE_HEADERS = ['set-cookie', 'content-encoding', 'content-length', 'transfer-encoding', 'connection'];

function failure(status: number, error: string): Response {
  return new Response(JSON.stringify({ error }), {
    status,
    headers: { 'content-type': 'application/json', 'cache-control': 'no-store' },
  });
}

function unreachable(connections: Connections): Response {
  const state = connections.state();
  const reason = state.selectedId === LOCAL_ID && state.local.status === 'unavailable' ? state.local.message : t('The Mjolnir daemon is not reachable.');
  return failure(502, reason);
}

/**
 * Transfer ownership of an upstream response stream to a new ReadableStream.
 *
 * Passing `response.body` directly into `new Response(response.body, ...)` leaves
 * the upstream stream unlocked after `response` falls out of scope. In Undici
 * (Node's `fetch`), garbage-collecting the original `Response` triggers its
 * finalizer to cancel an unlocked stream, causing the wrapped `Response` to
 * fail with `TypeError: Body is unusable`. Locking the stream immediately via
 * `getReader()` transfers ownership for the lifetime of the returned stream
 * while preserving streaming, backpressure, error propagation, and cancellation.
 */
function transferBody(body: ReadableStream<Uint8Array> | null): ReadableStream<Uint8Array> | null {
  if (!body) return null;
  const reader = body.getReader();
  let released = false;
  let cancelled = false;
  const release = () => {
    if (released) return;
    released = true;
    reader.releaseLock();
  };
  return new ReadableStream<Uint8Array>({
    async pull(controller) {
      try {
        const { done, value } = await reader.read();
        if (cancelled) return;
        if (done) {
          controller.close();
          release();
          return;
        }
        controller.enqueue(value);
      } catch (error) {
        release();
        if (!cancelled) throw error;
      }
    },
    async cancel(reason) {
      cancelled = true;
      try {
        if (!released) await reader.cancel(reason);
      } finally {
        release();
      }
    },
  });
}

export function isDaemonPath(pathname: string): boolean {
  return pathname.startsWith('/api/') || pathname.startsWith('/auth/');
}

interface ForwardScope {
  current(): boolean;
  /** An alert's action was checked against one daemon's state, so it is never sent again: a replacement may answer. */
  notification?: boolean;
}

function connectionRefused(error: unknown): boolean {
  if (!(error instanceof Error)) return false;
  // Node fetch puts the socket error in cause. Electron net.fetch only
  // supplies Chromium's net error name as the entire message.
  const cause = error.cause;
  return cause instanceof Error && 'code' in cause
    ? cause.code === 'ECONNREFUSED'
    : error.message === 'net::ERR_CONNECTION_REFUSED';
}

export async function forward(request: Request, connections: Connections, fetchImpl: Fetch,
  scope: ForwardScope = { current: connections.selectionScope() }): Promise<Response> {
  const url = new URL(request.url);
  if (!scope.current()) return failure(409, t('The selected daemon changed.'));
  const headers = new Headers(request.headers);
  for (const name of DROPPED_REQUEST_HEADERS) headers.delete(name);
  // The body is read once so a refused request can be sent again unchanged.
  const read = request.method === 'GET' || request.method === 'HEAD';
  const body = read ? undefined : await request.arrayBuffer();

  /** The address and session the last attempt used, to tell whether they were since replaced. */
  let used: Target | null = null;
  const send = async (): Promise<Response | null> => {
    await connections.settled();
    if (!scope.current()) return failure(409, t('The selected daemon changed.'));
    request.signal.throwIfAborted();
    const target = connections.target();
    used = target;
    const usedLocal = connections.activeIsLocal;
    if (!target) return null;
    const outgoing = new Headers(headers);
    if (target.cookie) outgoing.set('cookie', target.cookie);
    const response = await fetchImpl(target.origin + url.pathname + url.search, {
      method: request.method,
      headers: outgoing,
      body,
      signal: request.signal,
      // A saved origin answers directly: connectRemote followed any redirect.
      // Electron rejects 'manual' as well, but Node, which runs the unit
      // tests, would pass the 3xx on.
      redirect: 'error',
    });
    if (scope.notification && usedLocal && response.status === 401) {
      await response.arrayBuffer().catch(() => undefined);
      return failure(409, t('This notification is no longer current.'));
    }
    if (scope.current()) await connections.noteCookies(target.origin, response);
    return response;
  };
  /**
   * Find the local daemon again, unless another request already did since
   * this one was sent: then the newer address and session are simply used.
   */
  const recover = async (): Promise<void> => {
    await connections.settled();
    if (scope.current() && connections.target() === used) await connections.refreshLocal();
  };

  let response: Response | null;
  for (let retry = false; ; retry = true) {
    try {
      response = await send();
    } catch (error) {
      if (request.signal.aborted) throw error;
      // Restore the local connection even when the daemon might already
      // have applied this write. Only a refused connection proves it didn't.
      if (connections.activeIsLocal) {
        await recover();
        if (!retry && !scope.notification && (read || connectionRefused(error))) continue;
      }
      return failure(502, tf('Could not reach the daemon: %s', error instanceof Error ? error.message : String(error)));
    }
    // A 401 explicitly refused admission. Renew the local session once.
    if (retry || response?.status !== 401 || !connections.activeIsLocal || url.pathname === '/auth/session') break;
    await response.arrayBuffer().catch(() => undefined);
    await recover();
  }
  if (!response) return unreachable(connections);

  const outgoing = new Headers(response.headers);
  for (const name of DROPPED_RESPONSE_HEADERS) outgoing.delete(name);
  const forwardedBody = response.status === 204 || response.status === 304 ? null : transferBody(response.body);
  if (!forwardedBody && response.body) void response.body.cancel().catch(() => undefined);
  return new Response(forwardedBody, {
    status: response.status,
    statusText: response.statusText,
    headers: outgoing,
  });
}
