// A stand-in for a Mjolnir daemon and for the `mj` command that finds it,
// for testing the main process's connection handling. It speaks the same
// routes the app uses to sign in: POST /api/v1/terminal/viewer-session with
// the loopback credential, and POST /auth/session with a viewer code, each
// answer 204 and a session cookie; every other /api route wants that cookie.
// `code` stands for both credentials, which change when the daemon restarts.

import { createServer, type IncomingMessage, type Server, type ServerResponse } from 'node:http';
import { mkdtemp, readFile, rename, rm, writeFile } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import type { TestContext } from 'node:test';
import type { AddressInfo } from 'node:net';
import type { Fetch, MjCommand, Probe } from '../electron/daemon.ts';

export interface FakeDaemon {
  origin: string;
  code: string;
  /** How many times a client signed in. */
  signIns: number;
  /** Cookie values the daemon currently accepts. */
  sessions: Set<string>;
  /** Bodies received by POST /api/v1/echo, in order. */
  received: Buffer[];
  dropReply?: boolean;
  /** Make the next accepted /api response renew the session cookie to this value. */
  renewTo: string | null;
  /** Answer the local sign-in route with 404, as a daemon that predates it does. */
  predatesLocalSignIn: boolean;
  /** Never rejects, and may be called again: a test closes the daemon itself and in its `t.after`. */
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
    predatesLocalSignIn: false,
    close: () => new Promise<void>(resolve => {
      server.closeAllConnections();
      server.close(() => resolve());
    }),
  };
  const handle = async (request: IncomingMessage, response: ServerResponse): Promise<void> => {
    const url = new URL(request.url ?? '/', 'http://daemon');
    if (url.pathname === '/api/v1/terminal/viewer-session' && request.method === 'POST') {
      if (daemon.predatesLocalSignIn) {
        response.writeHead(404, { 'mj-api-version': '1' }).end();
        return;
      }
      if (request.headers.authorization !== `Bearer ${daemon.code}`) {
        response.writeHead(401, { 'content-type': 'application/json' }).end('{"error":"unauthorized"}');
        return;
      }
      daemon.signIns += 1;
      const value = `s${daemon.signIns}-${daemon.code}`;
      daemon.sessions.add(value);
      response.writeHead(204, { 'set-cookie': `mj_session=${value}; Path=/; HttpOnly; SameSite=Strict` }).end();
      return;
    }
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
      if (daemon.dropReply) {
        response.destroy();
        return;
      }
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

/** The app's probe over Node's `fetch`, which unlike Electron's hands a redirect back to follow by hand. */
export function probeWith(fetchImpl: Fetch): Probe {
  return async (url, { signal, checkRedirect }) => {
    for (;;) {
      const response = await fetchImpl(url, { signal, redirect: 'manual' });
      const location = response.headers.get('location');
      if (!location) return { url, status: response.status, body: await response.text() };
      const next = new URL(location, url).href;
      checkRedirect(next);
      url = next;
    }
  };
}

/**
 * A fake `mj`: a script run by this Node binary that answers `daemon endpoint
 * --json` from a state file the test rewrites when "the daemon restarts". It
 * counts its runs, so a test can tell how many discoveries happened. With
 * `notices` in the state it first reports them on standard error, a line at a
 * time, and waits for the test to remove them before it answers, as `mj` does
 * while a daemon is slow to start. It answers `update --to <release> --json`
 * with the line the test gave `answerUpdate`, after saying on standard error
 * what it does and letting a package manager print there; until then it does
 * not know `--to` and exits with status 2, as an older `mj` does. `calls`
 * lists every command it was given, in order.
 * Its directory is removed when the test `t` ends.
 */
export async function fakeMj(t: TestContext): Promise<{
  command: MjCommand;
  point: (daemon: Pick<FakeDaemon, 'origin' | 'code'>, notices?: string[]) => Promise<void>;
  runs: () => Promise<number>;
  calls: () => Promise<string[]>;
  answerUpdate: (line: string | null) => Promise<void>;
}> {
  const directory = await mkdtemp(join(tmpdir(), 'mj-desktop-test-'));
  t.after(() => rm(directory, { recursive: true, force: true }));
  const state = join(directory, 'state.json');
  const counter = join(directory, 'runs');
  const script = join(directory, 'mj.mjs');
  const update = join(directory, 'update');
  const calls = join(directory, 'calls');
  await writeFile(counter, '');
  await writeFile(calls, '');
  await writeFile(
    script,
    `import { appendFileSync, existsSync, readFileSync } from 'node:fs';
const read = () => JSON.parse(readFileSync(${JSON.stringify(state)}, 'utf8'));
const args = process.argv.slice(2).join(' ');
appendFileSync(${JSON.stringify(calls)}, args + String.fromCharCode(10));
if (args === 'daemon endpoint --json') {
  appendFileSync(${JSON.stringify(counter)}, 'x');
  for (const notice of read().notices ?? []) process.stderr.write(notice + String.fromCharCode(10));
  while (read().notices) await new Promise(resolve => setTimeout(resolve, 20));
  const state = read();
  console.log(JSON.stringify({ protocol_version: 1, build_version: '3.0.0', control_address: '127.0.0.1:1', token: 'control', instance_id: 'i', api_address: state.origin.replace('http://', ''), api_token: state.code }));
} else if (/^update --to [^ ]+ --json$/.test(args) && existsSync(${JSON.stringify(update)})) {
  console.error('mj: running the package manager');
  console.error('added 1 package');
  console.log(readFileSync(${JSON.stringify(update)}, 'utf8'));
} else {
  console.error('unexpected arguments: ' + args);
  process.exit(2);
}
`,
  );
  return {
    command: { path: process.execPath, prefix: [script] },
    point: async (daemon, notices) => {
      // The fake command polls this file while discovery is waiting.
      const next = state + '.next';
      await writeFile(next, JSON.stringify({ origin: daemon.origin, code: daemon.code, notices }));
      await rename(next, state);
    },
    runs: async () => (await readFile(counter, 'utf8')).length,
    calls: async () => (await readFile(calls, 'utf8')).split('\n').filter(Boolean),
    answerUpdate: line => (line === null ? rm(update, { force: true }) : writeFile(update, line)),
  };
}
