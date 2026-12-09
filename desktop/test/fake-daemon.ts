// A stand-in for a Mjolnir daemon and for the `mj` command that finds it,
// for testing the main process's connection handling. It speaks the same
// routes the app uses to sign in: POST /auth/session with a viewer code
// answers 204 and a session cookie; every /api route wants that cookie.

import { createServer, type IncomingMessage, type Server, type ServerResponse } from 'node:http';
import { mkdtemp, writeFile } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import type { AddressInfo } from 'node:net';
import type { MjCommand } from '../electron/daemon.ts';

export interface FakeDaemon {
  origin: string;
  code: string;
  /** How many times a client signed in. */
  signIns: number;
  /** Cookie values the daemon currently accepts. */
  sessions: Set<string>;
  /** Bodies received by POST /api/v1/echo, in order. */
  received: Buffer[];
  /** Make the next accepted /api response renew the session cookie to this value. */
  renewTo: string | null;
  close(): Promise<void>;
}

function read(request: IncomingMessage): Promise<Buffer> {
  return new Promise(resolve => {
    const chunks: Buffer[] = [];
    request.on('data', chunk => chunks.push(chunk as Buffer));
    request.on('end', () => resolve(Buffer.concat(chunks)));
  });
}

function cookieOf(request: IncomingMessage): string | null {
  const match = /(?:^|;\s*)mj_session=([^;]+)/.exec(request.headers.cookie ?? '');
  return match?.[1] ?? null;
}

export async function startFakeDaemon(code: string): Promise<FakeDaemon> {
  let server: Server;
  const daemon: FakeDaemon = {
    origin: '',
    code,
    signIns: 0,
    sessions: new Set(),
    received: [],
    renewTo: null,
    close: () => new Promise<void>(resolve => {
      server.closeAllConnections();
      server.close(() => resolve());
    }),
  };
  const handle = async (request: IncomingMessage, response: ServerResponse): Promise<void> => {
    const url = new URL(request.url ?? '/', 'http://daemon');
    if (url.pathname === '/auth/session' && request.method === 'POST') {
      const body = JSON.parse((await read(request)).toString() || '{}') as { code?: string };
      if (body.code !== daemon.code) {
        response.writeHead(401, { 'content-type': 'application/json' }).end('{"error":"unauthorized"}');
        return;
      }
      daemon.signIns += 1;
      const value = `s${daemon.signIns}-${daemon.code}`;
      daemon.sessions.add(value);
      response.writeHead(204, { 'set-cookie': `mj_session=${value}; Path=/; HttpOnly; SameSite=Strict` }).end();
      return;
    }
    if (url.pathname === '/auth/session') {
      const session = cookieOf(request);
      response.writeHead(200, { 'content-type': 'application/json' }).end(JSON.stringify({ signed_in: Boolean(session && daemon.sessions.has(session)) }));
      return;
    }
    const session = cookieOf(request);
    if (!session || !daemon.sessions.has(session)) {
      await read(request);
      response.writeHead(401, { 'content-type': 'application/json', 'mj-api-version': '1' }).end('{"error":"unauthorized"}');
      return;
    }
    const headers: Record<string, string> = { 'mj-api-version': '1' };
    if (daemon.renewTo) {
      daemon.sessions.delete(session);
      daemon.sessions.add(daemon.renewTo);
      headers['set-cookie'] = `mj_session=${daemon.renewTo}; Path=/; HttpOnly`;
      daemon.renewTo = null;
    }
    if (url.pathname === '/api/v1/echo') {
      const body = await read(request);
      daemon.received.push(body);
      response.writeHead(200, { ...headers, 'content-type': 'application/json' }).end(JSON.stringify({ bytes: body.length, session, origin: request.headers.origin ?? null }));
      return;
    }
    if (url.pathname === '/api/v1/events') {
      response.writeHead(200, { ...headers, 'content-type': 'text/event-stream' });
      response.write('id: 1\ndata: first\n\n');
      // The second event is sent only after the first was flushed, so a
      // forwarder that buffered the whole body would never deliver the first.
      request.on('close', () => response.end());
      return;
    }
    response.writeHead(404, headers).end();
  };
  server = createServer((request, response) => void handle(request, response));
  await new Promise<void>(resolve => server.listen(0, '127.0.0.1', resolve));
  daemon.origin = `http://127.0.0.1:${(server.address() as AddressInfo).port}`;
  return daemon;
}

/**
 * A fake `mj`: a script run by this Node binary that answers `api-info --json`
 * and `daemon status` from a state file the test rewrites when "the daemon
 * restarts". It also counts its runs, so a test can tell how many discoveries
 * happened.
 */
export async function fakeMj(): Promise<{ command: MjCommand; point: (daemon: Pick<FakeDaemon, 'origin' | 'code'>) => Promise<void>; runs: () => Promise<number> }> {
  const directory = await mkdtemp(join(tmpdir(), 'mj-desktop-test-'));
  const state = join(directory, 'state.json');
  const counter = join(directory, 'runs');
  const script = join(directory, 'mj.mjs');
  await writeFile(counter, '');
  await writeFile(
    script,
    `import { appendFileSync, readFileSync } from 'node:fs';
const state = JSON.parse(readFileSync(${JSON.stringify(state)}, 'utf8'));
const args = process.argv.slice(2).join(' ');
if (args === 'api-info --json') {
  appendFileSync(${JSON.stringify(counter)}, 'x');
  console.log(JSON.stringify({ base_url: state.origin + '/api/v1' }));
} else if (args === 'daemon status') {
  console.log('Mjolnir daemon 1 (version 3.0.0) started now; 0 attached clients; web viewer ' + state.origin + '/; viewer code ' + state.code + '; local only');
} else {
  console.error('unexpected arguments: ' + args);
  process.exit(2);
}
`,
  );
  const { readFile } = await import('node:fs/promises');
  return {
    command: { path: process.execPath, prefix: [script] },
    point: daemon => writeFile(state, JSON.stringify({ origin: daemon.origin, code: daemon.code })),
    runs: async () => (await readFile(counter, 'utf8')).length,
  };
}
