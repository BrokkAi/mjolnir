// Terminal wake and input recovery against a fake daemon reached as a
// configured remote connection. The daemon records every terminal request
// and lets each test hold, refuse or drop responses deterministically.

import assert from 'node:assert/strict';
import { createServer, type IncomingMessage, type Server, type ServerResponse } from 'node:http';
import { createRequire } from 'node:module';
import type { AddressInfo } from 'node:net';
import { join } from 'node:path';
import { test, type TestContext } from 'node:test';
import type { ElectronApplication, Frame, Page } from 'playwright';
import { appRoot, cleanupFor, launchApp, tempDir, waitFor } from './harness.ts';

const require = createRequire(import.meta.url);
const fixtures = require(join(appRoot, '..', 'tests', 'e2e', 'web', 'fixtures.js')) as {
  snapshot: (options: { sessions?: unknown[]; meta?: Record<string, unknown>; sequence?: number }) => { cursor: unknown };
  liveSession: (id: string, overrides?: Record<string, unknown>) => unknown;
  transcript: (options?: Record<string, unknown>) => unknown;
};

type Json = Record<string, unknown>;

interface TerminalInput {
  terminalId: string;
  body: Json;
  attachment?: string;
  sequence?: string;
}

interface FakeDaemonOptions {
  onAttach?: (body: Json, response: ServerResponse, attempt: number, daemon: FakeDaemon) => void | Promise<void>;
  onInput?: (input: TerminalInput, response: ServerResponse, index: number, daemon: FakeDaemon) => void | Promise<void>;
  onEnd?: (response: ServerResponse) => void;
  onProbe?: (response: ServerResponse, count: number, daemon: FakeDaemon) => void | Promise<void>;
}

const encoder = new TextEncoder();

function bytesOf(input: TerminalInput): number[] | null {
  return Array.isArray(input.body.Bytes) ? input.body.Bytes as number[] : null;
}

function decodedBytes(input: TerminalInput): string {
  return new TextDecoder().decode(new Uint8Array(bytesOf(input) ?? []));
}

function bytesInputs(entries: readonly TerminalInput[]): TerminalInput[] {
  return entries.filter(entry => bytesOf(entry) !== null);
}

function resizeInputs(entries: readonly TerminalInput[]): TerminalInput[] {
  return entries.filter(entry => entry.body.Resize !== undefined);
}

class FakeDaemon {
  private server!: Server;
  origin = '';
  readonly cookie = 'mj_session=fake-session';
  readonly requests: { method: string; path: string; body?: Json }[] = [];
  readonly attaches: { body: Json }[] = [];
  readonly inputs: TerminalInput[] = [];
  /** Inputs the fake worker applied (accepted), in arrival order. */
  readonly accepted: TerminalInput[] = [];
  readonly probes: number[] = [];
  readonly streams = new Set<ServerResponse>();
  private sse = new Set<ServerResponse>();
  private shellCreated = false;
  output = Buffer.from('ready\r\n');
  snapshot = fixtures.snapshot({
    sessions: [fixtures.liveSession('s1', { title: 'Shell session', capabilities: { resume: false } })],
    meta: { language: 'en' },
  });
  readonly options: FakeDaemonOptions;

  constructor(options: FakeDaemonOptions = {}) { this.options = options; }

  static async start(options: FakeDaemonOptions = {}): Promise<FakeDaemon> {
    const daemon = new FakeDaemon(options);
    await daemon.listen();
    return daemon;
  }

  private async listen(): Promise<void> {
    this.server = createServer((request, response) => void this.handle(request, response));
    await new Promise<void>(resolve => this.server.listen(0, '127.0.0.1', resolve));
    this.origin = `http://127.0.0.1:${(this.server.address() as AddressInfo).port}`;
  }

  async close(): Promise<void> {
    for (const stream of this.streams) stream.end();
    for (const sse of this.sse) sse.end();
    this.streams.clear();
    this.sse.clear();
    this.server.closeAllConnections();
    await new Promise<void>(resolve => this.server.close(() => resolve()));
  }

  publishSession(sequence: number, overrides: Json) {
    this.snapshot = fixtures.snapshot({
      sessions: [fixtures.liveSession('s1', overrides)], meta: { language: 'en' }, sequence,
    });
    const frame = { kind: 'snapshot', cursor: this.snapshot.cursor, snapshot: this.snapshot };
    for (const stream of this.sse) stream.write(`event: runtime\ndata: ${JSON.stringify(frame)}\n\n`);
  }

  writeOutput(text: string): void {
    const offset = this.output.length;
    const bytes = Buffer.from(text, 'utf8');
    this.output = Buffer.concat([this.output, bytes]);
    const line = JSON.stringify({ offset, data: bytes.toString('base64') }) + '\n';
    for (const stream of this.streams) stream.write(line);
  }

  private async handle(request: IncomingMessage, response: ServerResponse): Promise<void> {
    const url = new URL(request.url ?? '/', 'http://daemon');
    const chunks: Buffer[] = [];
    for await (const chunk of request) chunks.push(chunk as Buffer);
    const raw = Buffer.concat(chunks);
    let body: Json | undefined;
    if (raw.length) {
      try { body = JSON.parse(raw.toString('utf8')) as Json; }
      catch { body = undefined; }
    }
    this.requests.push({ method: request.method ?? 'GET', path: url.pathname, ...(body ? { body } : {}) });
    const json = (value: unknown, status = 200): void => {
      response.writeHead(status, { 'content-type': 'application/json', 'cache-control': 'no-store' });
      response.end(JSON.stringify(value));
    };
    if (url.pathname === '/auth/session') {
      json({ signed_in: true });
      return;
    }
    if (url.pathname === '/api/v1/snapshot' && request.method === 'GET') {
      json(this.snapshot);
      return;
    }
    if (url.pathname === '/api/v1/viewer/events') {
      response.writeHead(200, { 'content-type': 'text/event-stream', 'cache-control': 'no-store', connection: 'keep-alive' });
      response.write(': connected\n\n');
      this.sse.add(response);
      request.on('close', () => this.sse.delete(response));
      return;
    }
    if (url.pathname === '/api/v1/conversations/s1' && request.method === 'GET') {
      json(fixtures.transcript({ entries: [] }));
      return;
    }
    if (url.pathname === '/api/v1/sessions/s1/client-state' && request.method === 'GET') {
      json({ draft: '', through_event_ordinal: 0 });
      return;
    }
    if (url.pathname === '/api/v1/sessions/s1/client-state' && request.method === 'PUT') {
      response.writeHead(204).end();
      return;
    }
    if (url.pathname === '/api/v1/viewer/sessions/s1/terminal' && request.method === 'POST') {
      const attempt = this.attaches.length + 1;
      this.attaches.push({ body: body ?? {} });
      if (this.options.onAttach) {
        await this.options.onAttach(body ?? {}, response, attempt, this);
        return;
      }
      this.attachDefault(body ?? {}, response);
      return;
    }
    const input = /^\/api\/v1\/viewer\/sessions\/s1\/terminal\/([^/]+)\/input$/.exec(url.pathname);
    if (input && request.method === 'POST') {
      const header = (name: string) => typeof request.headers[name] === 'string' ? request.headers[name] : undefined;
      const entry: TerminalInput = {
        terminalId: decodeURIComponent(input[1]), body: body ?? {},
        attachment: header('x-mjolnir-terminal-attachment'),
        sequence: header('x-mjolnir-terminal-input-sequence'),
      };
      this.inputs.push(entry);
      const index = this.inputs.length;
      if (this.options.onInput) {
        await this.options.onInput(entry, response, index, this);
        return;
      }
      this.acceptInput(entry, response);
      return;
    }
    if (/^\/api\/v1\/viewer\/sessions\/s1\/terminal\/[^/]+$/.test(url.pathname) && request.method === 'DELETE') {
      if (this.options.onEnd) return this.options.onEnd(response);
      response.writeHead(204).end();
      return;
    }
    if (url.pathname === '/' && request.method === 'HEAD') {
      const count = this.probes.length + 1;
      this.probes.push(count);
      if (this.options.onProbe) {
        await this.options.onProbe(response, count, this);
        return;
      }
      response.writeHead(200, { 'cache-control': 'no-store' }).end();
      return;
    }
    json({ error: `not mocked: ${request.method} ${url.pathname}` }, 404);
  }

  attachDefault(body: Json, response: ServerResponse): void {
    this.shellCreated = true;
    const id = typeof body.terminal_id === 'string' ? body.terminal_id : 't1';
    const after = typeof body.after === 'number' ? body.after : 0;
    const start = Math.min(after, this.output.length);
    const liveFrom = this.output.length;
    response.writeHead(200, {
      'content-type': 'application/x-ndjson',
      'cache-control': 'no-store',
      'x-mjolnir-terminal-id': id,
    });
    response.write(JSON.stringify({
      offset: start,
      data: this.output.subarray(start).toString('base64'),
      live_from: liveFrom,
    }) + '\n');
    this.streams.add(response);
    response.on('close', () => this.streams.delete(response));
  }

  acceptInput(input: TerminalInput, response: ServerResponse): void {
    this.accepted.push(input);
    response.writeHead(204).end();
  }

  get createdShell(): boolean { return this.shellCreated; }
}

async function openTerminal(page: Page) {
  await page.getByText('Shell session').first().waitFor({ timeout: 30_000 });
  await page.keyboard.press('Control+`');
  const frame = await waitFor(
    () => page.frames().find(candidate => /terminal\.html#s1/.test(candidate.url())),
    () => `no terminal frame; frames: ${page.frames().map(candidate => candidate.url()).join(', ')}`,
    30_000,
  );
  await frame.locator('textarea').waitFor({ state: 'attached' });
  return frame;
}

async function paste(frame: Frame, text: string): Promise<void> {
  await frame.locator('textarea').evaluate((element, value) => {
    const data = new DataTransfer();
    data.setData('text/plain', value);
    element.dispatchEvent(new ClipboardEvent('paste', { clipboardData: data, bubbles: true, cancelable: true }));
  }, text);
}

async function wake(app: ElectronApplication): Promise<void> {
  await app.evaluate(({ BrowserWindow }) => BrowserWindow.getAllWindows()[0]?.webContents.send('mj:resume'));
}

async function terminalText(frame: Frame): Promise<string> {
  return (await frame.locator('.xterm-rows').innerText()).replace(/\s+/g, ' ');
}

function warningCount(text: string): number {
  return (text.match(/Terminal input may have reached/g) ?? []).length;
}

async function openTerminalForScenario(t: TestContext, options: FakeDaemonOptions = {}) {
  const cleanup = cleanupFor(t);
  const daemon = await FakeDaemon.start(options);
  cleanup.defer(() => daemon.close());
  const running = await launchApp(cleanup, {
    userData: await tempDir(cleanup, 'mj-terminal-e2e-'),
    remote: { name: 'Fake', origin: daemon.origin, cookie: daemon.cookie },
  });
  const frame = await openTerminal(running.page);
  await waitFor(() => daemon.attaches.length >= 1);
  return { daemon, running, frame };
}

test('losing open during suspension preserves the frame until the session stops', async t => {
  const { daemon, running, frame } = await openTerminalForScenario(t);
  await waitFor(() => resizeInputs(daemon.accepted).length > 0);
  daemon.publishSession(2, { title: 'Moving session', transitioning: true, capabilities: { open: false } });
  await running.page.getByText('Moving session').first().waitFor();
  daemon.publishSession(3, { title: 'Suspending session', lifecycle: 'suspending', capabilities: { open: false } });
  await running.page.getByText('Suspending session').first().waitFor();
  assert.equal(frame.isDetached(), false);
  daemon.publishSession(4, { lifecycle: 'suspended', state: 'stopped', capabilities: { open: false } });
  await waitFor(() => frame.isDetached());
});

test('a refused close keeps the shell usable until a successful retry', async t => {
  let requests = 0;
  const { daemon, running, frame } = await openTerminalForScenario(t, {
    onEnd(response) {
      if (++requests === 1) response.writeHead(503).end(JSON.stringify({ error: 'worker unavailable' }));
      else response.writeHead(204).end();
    },
  });
  const close = running.page.getByRole('button', { name: 'End this shell' });
  await close.click();
  await waitFor(async () => (await terminalText(frame)).includes('worker unavailable'));
  await paste(frame, 'still here');
  await waitFor(() => bytesInputs(daemon.accepted).some(input => decodedBytes(input) === 'still here'));
  await close.click();
  await waitFor(() => frame.isDetached());
  assert.equal(requests, 2);
});

test('wake reattaches a live shell by terminal id and output offset, and recovers from a cut stream', async t => {
  const { daemon, running, frame } = await openTerminalForScenario(t);
  await waitFor(() => resizeInputs(daemon.accepted).length >= 1);
  daemon.writeOutput('before\r\n');
  await waitFor(() => daemon.output.toString('utf8').endsWith('before\r\n'));
  await frame.getByText('before', { exact: false }).waitFor({ timeout: 10_000 });
  const reached = daemon.output.length;

  // Cut the stream: the page attaches again by shell id and offset.
  for (const stream of [...daemon.streams]) stream.end();
  await waitFor(() => daemon.attaches.length === 2);
  assert.equal(daemon.attaches[1].body.terminal_id, 't1');
  assert.equal(daemon.attaches[1].body.after, reached);
  daemon.writeOutput('after-cut\r\n');
  await frame.getByText('after-cut', { exact: false }).waitFor({ timeout: 10_000 });
  const afterCut = daemon.output.length;

  // Wake retires the live attachment and attaches immediately from the offset it reached.
  await wake(running.app);
  await waitFor(() => daemon.attaches.length === 3);
  assert.equal(daemon.attaches[2].body.terminal_id, 't1');
  assert.equal(daemon.attaches[2].body.after, afterCut);
  daemon.writeOutput('after-wake\r\n');
  await frame.getByText('after-wake', { exact: false }).waitFor({ timeout: 10_000 });
  assert.equal(warningCount(await terminalText(frame)), 0);
  assert.deepEqual(running.failures, []);
});

test('Enter after a refused reattachment starts a new shell instead of asking for the old one', async t => {
  const { daemon, frame } = await openTerminalForScenario(t, {
    onAttach: (body, response, attempt, daemon) => {
      if (attempt === 2) response.writeHead(409).end(JSON.stringify({ error: 'no running worker' }));
      else daemon.attachDefault(body, response);
    },
  });
  await frame.getByText('ready', { exact: false }).waitFor({ timeout: 10_000 });
  for (const stream of [...daemon.streams]) stream.end();
  await waitFor(async () => (await terminalText(frame)).includes('Press Enter to start a new shell'));
  assert.equal(daemon.attaches[1].body.terminal_id, 't1');
  await frame.locator('textarea').press('Enter');
  await waitFor(() => daemon.attaches.length === 3);
  assert.equal('terminal_id' in daemon.attaches[2].body, false);
});

test('a terminal that never opened says why and can be removed', async t => {
  const { daemon, running, frame } = await openTerminalForScenario(t, {
    onAttach: (_, response, attempt) => {
      if (attempt === 1) response.writeHead(404).end();
      else response.writeHead(404).end(JSON.stringify({ error: 'no such session' }));
    },
  });
  const advice = 'Update Mjolnir on its machine';
  const occurrences = (text: string) => text.replace(/\s+/g, ' ').split(advice).length - 1;
  await waitFor(async () => occurrences(await terminalText(frame)) === 1);
  await frame.locator('textarea').press('Enter');
  await waitFor(async () => (await terminalText(frame)).includes('no such session'));
  assert.equal(occurrences(await terminalText(frame)), 1);
  assert.equal(daemon.attaches.length, 2);
  await running.page.getByRole('button', { name: 'End this shell' }).click();
  await waitFor(() => frame.isDetached());
});

test('wake recovers a stalled first open and ignores its late response', async t => {
  const held: { response: ServerResponse | null } = { response: null };
  const { daemon, running, frame } = await openTerminalForScenario(t, {
    onAttach: (body, response, attempt, daemon) => {
      if (attempt === 1) {
        held.response = response;
        return;
      }
      daemon.attachDefault(body, response);
    },
  });
  assert.equal(daemon.attaches.length, 1);
  assert.equal('terminal_id' in daemon.attaches[0].body, false);
  await wake(running.app);
  await waitFor(() => daemon.attaches.length === 2);
  assert.equal('terminal_id' in daemon.attaches[1].body, false);
  await frame.getByText('ready', { exact: false }).waitFor({ timeout: 10_000 });
  assert.equal(daemon.createdShell, true);

  // A late response from the retired first open must not replace the newer attachment.
  try {
    held.response?.writeHead(200, { 'content-type': 'application/x-ndjson', 'x-mjolnir-terminal-id': 't1' });
    held.response?.write(JSON.stringify({ offset: 0, data: Buffer.from('STALE\r\n').toString('base64'), live_from: 7 }) + '\n');
    held.response?.end();
  } catch {
    // The retired request may already have closed on the client.
  }
  await new Promise(resolve => setTimeout(resolve, 150));
  daemon.writeOutput('current\r\n');
  await frame.getByText('current', { exact: false }).waitFor({ timeout: 10_000 });
  assert.equal((await terminalText(frame)).includes('STALE'), false);
  assert.equal(daemon.attaches.length, 2);
  assert.equal(warningCount(await terminalText(frame)), 0);
  assert.deepEqual(running.failures, []);
});

test('a stale partial error body does not end a newer attachment', async t => {
  const stale: { response: ServerResponse | null } = { response: null };
  const { daemon, running, frame } = await openTerminalForScenario(t, {
    onAttach: (body, response, attempt, daemon) => {
      if (attempt === 1) {
        stale.response = response;
        response.writeHead(400, { 'content-type': 'application/json', 'cache-control': 'no-store' });
        response.write('{"error":"stale');
        return;
      }
      daemon.attachDefault(body, response);
    },
  });
  await wake(running.app);
  await waitFor(() => daemon.attaches.length === 2);
  await frame.getByText('ready', { exact: false }).waitFor({ timeout: 10_000 });
  try { stale.response?.end('"}'); } catch { /* closed by the retired request */ }
  await new Promise(resolve => setTimeout(resolve, 200));
  daemon.writeOutput('still-here\r\n');
  await frame.getByText('still-here', { exact: false }).waitFor({ timeout: 10_000 });
  const text = await terminalText(frame);
  assert.equal(text.includes('Could not open a terminal'), false);
  assert.equal(text.includes('Press Enter to start a new shell'), false);
  assert.equal(daemon.attaches.length, 2);
  assert.deepEqual(running.failures, []);
});

test('wake during a marked upgrade refusal keeps refused bytes and queued input once in order', async t => {
  const probe = { held: false };
  const firstChunk = 16 * 1024;
  const large = 'q'.repeat(40_000);
  const queued = 'TAIL';
  const { daemon, running, frame } = await openTerminalForScenario(t, {
    onProbe: (_response, _count, _daemon) => {
      probe.held = true;
    },
    onInput: (input, response, _index, daemon) => {
      const bytes = bytesOf(input);
      if (bytes !== null && daemon.accepted.filter(entry => bytesOf(entry)).length === 0 &&
          daemon.inputs.filter(entry => bytesOf(entry)).length === 1) {
        response.writeHead(503, { 'x-mj-upgrade': 'pending', 'content-type': 'application/json' }).end('{"error":"upgrading"}');
        return;
      }
      daemon.acceptInput(input, response);
    },
  });
  await waitFor(() => resizeInputs(daemon.accepted).length >= 1);
  await paste(frame, large);
  // The first chunk was explicitly refused and the readiness probe is held.
  await waitFor(() => bytesInputs(daemon.inputs).length === 1);
  assert.equal(bytesInputs(daemon.inputs)[0].body.Bytes ? (bytesInputs(daemon.inputs)[0].body.Bytes as number[]).length : 0, firstChunk);
  await waitFor(() => daemon.probes.length >= 1 && probe.held);
  assert.equal(bytesInputs(daemon.accepted).length, 0);

  // More input queued behind the refused write.
  await paste(frame, queued);
  assert.equal(bytesInputs(daemon.inputs).length, 1);

  await wake(running.app);
  await waitFor(() => daemon.attaches.length === 2);
  assert.equal(daemon.attaches[1].body.terminal_id, 't1');
  assert.equal(daemon.attaches[1].body.after, daemon.output.length);
  await waitFor(() => bytesInputs(daemon.accepted).reduce((sum, entry) => sum + (bytesOf(entry)?.length ?? 0), 0) === encoder.encode(large + queued).length);
  const delivered = bytesInputs(daemon.accepted).map(decodedBytes).join('');
  assert.equal(delivered, large + queued);
  const sizes = bytesInputs(daemon.accepted).map(entry => decodedBytes(entry).length);
  assert.deepEqual(sizes, [16 * 1024, 16 * 1024, large.length - 2 * 16 * 1024 + queued.length]);
  assert.equal(bytesInputs(daemon.inputs).length, 1 + bytesInputs(daemon.accepted).length);
  assert.equal(warningCount(await terminalText(frame)), 0);
  assert.deepEqual(running.failures, []);
});

test('a lost reply after an upgrade retry discards typeahead, warns once and preserves fresh typing', async t => {
  const held: { response: ServerResponse | null } = { response: null };
  const { daemon, running, frame } = await openTerminalForScenario(t, {
    onInput: (input, response, _index, daemon) => {
      const bytes = bytesOf(input);
      if (bytes === null) {
        daemon.acceptInput(input, response);
        return;
      }
      const byteRequests = bytesInputs(daemon.inputs).length;
      if (byteRequests === 1) {
        response.writeHead(503, { 'x-mj-upgrade': 'pending', 'content-type': 'application/json' }).end('{"error":"upgrading"}');
        return;
      }
      if (byteRequests === 2) {
        // The retried write reached the worker, but its acknowledgement is lost.
        daemon.accepted.push(input);
        held.response = response;
        return;
      }
      daemon.acceptInput(input, response);
    },
    onProbe: response => { response.writeHead(200, { 'cache-control': 'no-store' }).end(); },
  });
  await waitFor(() => resizeInputs(daemon.accepted).length >= 1);
  await paste(frame, 'A');
  await waitFor(() => bytesInputs(daemon.inputs).length === 2 && held.response !== null);
  assert.equal(decodedBytes(bytesInputs(daemon.accepted)[0]), 'A');
  assert.equal(warningCount(await terminalText(frame)), 0);

  // Typeahead queued while the acknowledgement is outstanding belongs to the same paste.
  await paste(frame, 'T');
  assert.equal(bytesInputs(daemon.inputs).length, 2);
  // The worker applied the retried write, then answered with a bare failure:
  // the acknowledgement is unknown and the write must not be replayed.
  held.response?.writeHead(503, { 'content-type': 'application/json' }).end('{"error":"worker acknowledgement unavailable"}');
  await waitFor(async () => warningCount(await terminalText(frame)) === 1);
  await new Promise(resolve => setTimeout(resolve, 100));
  assert.equal(bytesInputs(daemon.inputs).length, 2);
  assert.equal(bytesInputs(daemon.accepted).map(decodedBytes).join(''), 'A');

  // Typing after the warning still reaches the same shell; neither the uncertain
  // write nor the discarded tail is replayed.
  await paste(frame, 'F');
  await waitFor(() => bytesInputs(daemon.accepted).length === 2);
  assert.equal(bytesInputs(daemon.accepted).map(decodedBytes).join(''), 'AF');
  assert.equal(bytesInputs(daemon.inputs).length, 3);
  assert.equal(warningCount(await terminalText(frame)), 1);
  assert.deepEqual(running.failures, []);
});

test('a stalled resize preserves queued typing across wake', async t => {
  const resize: { response: ServerResponse | null } = { response: null };
  const { daemon, running, frame } = await openTerminalForScenario(t, {
    onInput: (input, response, _index, daemon) => {
      if (input.body.Resize !== undefined && resizeInputs(daemon.inputs).length === 1) {
        resize.response = response;
        return;
      }
      daemon.acceptInput(input, response);
    },
  });
  await waitFor(() => resize.response !== null);
  await paste(frame, 'abc');
  assert.equal(bytesInputs(daemon.inputs).length, 0);
  await wake(running.app);
  await waitFor(() => daemon.attaches.length === 2);
  assert.equal(daemon.attaches[1].body.terminal_id, 't1');
  await waitFor(() => bytesInputs(daemon.accepted).map(decodedBytes).join('') === 'abc');
  assert.equal(bytesInputs(daemon.accepted).length, 1);
  assert.ok(resizeInputs(daemon.accepted).length >= 1);
  // Let the retired resize response go after the newer attachment is carrying input.
  try { resize.response?.socket?.destroy(); } catch { /* already closed */ }
  assert.equal(warningCount(await terminalText(frame)), 0);
  assert.deepEqual(running.failures, []);
});

test('terminal input carries one viewer attachment identity and increasing sequences through a remote connection', async t => {
  const { daemon, running, frame } = await openTerminalForScenario(t);
  await waitFor(() => resizeInputs(daemon.accepted).length >= 1);
  assert.equal(resizeInputs(daemon.inputs)[0].attachment, undefined);
  assert.equal(resizeInputs(daemon.inputs)[0].sequence, undefined);

  await paste(frame, 'x');
  await waitFor(() => bytesInputs(daemon.inputs).length === 1);
  await paste(frame, 'y');
  await waitFor(() => bytesInputs(daemon.inputs).length === 2);
  const [first, second] = bytesInputs(daemon.inputs);
  assert.match(first.attachment ?? '', /^[0-9a-f]{32}$/);
  assert.equal(second.attachment, first.attachment);
  assert.deepEqual([first.sequence, second.sequence], ['1', '2']);
  assert.equal(decodedBytes(first), 'x');
  assert.equal(decodedBytes(second), 'y');

  // Reattaching the same terminal document keeps its identity and continues
  // the sequence; a new input request is not sequence one again.
  await wake(running.app);
  await waitFor(() => daemon.attaches.length === 2);
  await paste(frame, 'z');
  await waitFor(() => bytesInputs(daemon.accepted).length === 3);
  const third = bytesInputs(daemon.inputs)[2];
  assert.equal(third.attachment, first.attachment);
  assert.equal(third.sequence, '3');
  assert.equal(decodedBytes(third), 'z');
  assert.equal(warningCount(await terminalText(frame)), 0);
  assert.deepEqual(running.failures, []);
});
