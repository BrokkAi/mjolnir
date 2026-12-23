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
  /** Ordinary requests keep local recovery; presence, notification and terminal input actions do not replay uncertain writes. */
  kind: 'ordinary' | 'notification' | 'presence' | 'terminal';
}

export async function forward(request: Request, connections: Connections, fetchImpl: Fetch, scope?: ForwardScope): Promise<Response> {
  const url = new URL(request.url);
  if (scope && !scope.current()) return failure(409, t('The selected daemon changed.'));
  // A lost response must not replay a presence toggle after a newer one.
  if (!scope && request.method === 'PUT' && url.pathname === '/api/v1/operator/away') {
    scope = { current: connections.selectionScope(), kind: 'presence' };
  }
  // Terminal input becomes non-replayable once transport takes it; a lost
  // acknowledgement must not type the same bytes twice. Switching away and
  // back also invalidates the page that typed them.
  const terminalInput = request.method === 'POST' && /^\/api\/v1\/viewer\/sessions\/[^/]+\/terminal\/[^/]+\/input$/.test(url.pathname);
  if (terminalInput) {
    scope = { current: scope?.current ?? connections.selectionScope(), kind: 'terminal' };
  }
  const headers = new Headers(request.headers);
  for (const name of DROPPED_REQUEST_HEADERS) headers.delete(name);
  // The body is read once so a refused request can be sent again unchanged.
  const body = request.method === 'GET' || request.method === 'HEAD' ? undefined : await request.arrayBuffer();

  /** The address and session the last attempt used, to tell whether they were since replaced. */
  let used: Target | null = null;
  const send = async (): Promise<Response | null> => {
    await connections.settled();
    if (scope && !scope.current()) return failure(409, t('The selected daemon changed.'));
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
    if (scope?.kind === 'notification' && usedLocal && response.status === 401) {
      await response.arrayBuffer().catch(() => undefined);
      return failure(409, t('This notification is no longer current.'));
    }
    if (!scope || scope.current()) await connections.noteCookies(target.origin, response);
    return response;
  };
  /**
   * Find the local daemon again, unless another request already did since
   * this one was sent: then the newer address and session are simply used.
   */
  const recover = async (): Promise<void> => {
    await connections.settled();
    if ((!scope || scope.current()) && connections.target() === used) await connections.refreshLocal();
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
    // The daemon may already have applied a scoped mutation. Only an explicit
    // refusal (above) authorizes replay, even when setting a boolean.
    if ((scope && scope.kind !== 'ordinary' && request.method !== 'GET' && request.method !== 'HEAD') || !connections.activeIsLocal) {
      return failure(502, tf('Could not reach the daemon: %s', error instanceof Error ? error.message : String(error)));
    }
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
  const forwardedBody = response.status === 204 || response.status === 304 ? null : transferBody(response.body);
  if (!forwardedBody && response.body) void response.body.cancel().catch(() => undefined);
  return new Response(forwardedBody, {
    status: response.status,
    statusText: response.statusText,
    headers: outgoing,
  });
}
