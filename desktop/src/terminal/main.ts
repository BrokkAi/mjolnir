// A shell in one session's working directory, drawn by xterm.js.
//
// This page is loaded in a frame by the desktop window, once per session whose
// terminal was opened, with the session id in the URL fragment. The daemon
// owns the shell: opening `POST /api/v1/viewer/sessions/{id}/terminal` starts
// it on a pseudo-terminal at the session's target and streams its output as
// one JSON line per chunk, and closing that response ends it. Keystrokes and
// resizes go to `POST /api/v1/viewer/terminals/{terminal}/input`, one request
// at a time so they arrive in the order they were typed.

import { FitAddon } from '@xterm/addon-fit';
import { Terminal, type ITheme } from '@xterm/xterm';
import { ApiError, rawFetch } from '@/api/client';
import './terminal.css';

/** One line of the daemon's output stream (`client.TerminalOutput`). */
type Output = { Bytes: number[] } | { Exited: { code: number } } | { Failed: string };

/** What the frame tells the window around it. `input` is trusted input, which counts as presence for auto-AFK. */
export type TerminalFrameEvent = 'focus' | 'blur' | 'toggle' | 'input';

const TERMINAL_ID_HEADER = 'x-mjolnir-terminal-id';
/** Bytes of input per request: a paste is sent as several in-order requests, not one large body. */
const INPUT_CHUNK = 16 * 1024;

const sessionId = decodeURIComponent(location.hash.slice(1));
const host = document.getElementById('terminal');
if (!host || !sessionId) throw new Error('The terminal frame needs a session id and its #terminal element.');

const isMac = navigator.platform.toLowerCase().includes('mac');
const DIM = '\x1b[2m';
const RESET = '\x1b[0m';

/** The window's colours, read from the document that frames this one. */
function theme(): ITheme {
  const style = getComputedStyle(window.parent.document.documentElement);
  const token = (name: string, fallback: string) => style.getPropertyValue(name).trim() || fallback;
  const background = token('--mj-bg', '#0b0d12');
  const foreground = token('--mj-fg', '#e7eaf0');
  document.body.style.setProperty('--terminal-bg', background);
  const light = style.colorScheme.trim() === 'light';
  return {
    background,
    foreground,
    cursor: token('--mj-accent', '#6d97ff'),
    cursorAccent: background,
    selectionBackground: light ? '#2c5ce640' : '#6d97ff55',
    // xterm's default palette is drawn for a dark background; on a light one
    // its yellows and whites disappear.
    ...(light
      ? {
          black: '#141821', red: '#c9302c', green: '#11875d', yellow: '#8a6100', blue: '#2c5ce6', magenta: '#8e3fb8', cyan: '#0b7c8a', white: '#586177',
          brightBlack: '#586177', brightRed: '#d33a3a', brightGreen: '#0f9d6b', brightYellow: '#a96b00', brightBlue: '#3d6df0', brightMagenta: '#a44fd0', brightCyan: '#0d93a3', brightWhite: '#141821',
        }
      : {}),
  };
}

const terminal = new Terminal({
  cursorBlink: true,
  fontFamily: "'JetBrains Mono', ui-monospace, 'SF Mono', Menlo, Consolas, monospace",
  fontSize: 12.5,
  scrollback: 10_000,
  macOptionIsMeta: true,
  theme: theme(),
});
const fit = new FitAddon();
terminal.loadAddon(fit);
terminal.open(host);
fit.fit();

function tell(event: TerminalFrameEvent): void {
  window.parent.postMessage({ source: 'mj-terminal', sessionId, event }, location.origin);
}

/** The shell this frame is attached to, or why it has none. */
type State = { kind: 'connecting' } | { kind: 'open'; id: string } | { kind: 'ended' };
let state: State = { kind: 'ended' };
let connection: AbortController | null = null;

const encoder = new TextEncoder();
let typed: number[] = [];
let resized = false;
let sending = false;

async function post(id: string, input: unknown): Promise<boolean> {
  const response = await rawFetch(`/api/v1/viewer/terminals/${encodeURIComponent(id)}/input`, { method: 'POST', json: input });
  await response.arrayBuffer().catch(() => undefined);
  // 404: the shell ended while this was on its way; the output stream says so.
  return response.ok;
}

/** Send what was typed and the newest size, in order, one request at a time. */
async function pump(): Promise<void> {
  if (sending) return;
  sending = true;
  try {
    while (state.kind === 'open' && (resized || typed.length > 0)) {
      const id = state.id;
      if (resized) {
        resized = false;
        if (!(await post(id, { Resize: { cols: terminal.cols, rows: terminal.rows } }))) break;
        continue;
      }
      const chunk = typed.slice(0, INPUT_CHUNK);
      typed = typed.slice(chunk.length);
      if (!(await post(id, { Bytes: chunk }))) break;
    }
  } catch {
    // A request that could not be sent means the daemon went away; the
    // output stream ends for the same reason and reports it.
  } finally {
    sending = false;
  }
}

function ended(message: string): void {
  state = { kind: 'ended' };
  connection = null;
  typed = [];
  terminal.write(`\r\n${DIM}${message} Press Enter to start a new shell.${RESET}\r\n`);
}

async function describe(response: Response): Promise<string> {
  const text = await response.text().catch(() => '');
  try {
    const body = JSON.parse(text) as { error?: unknown };
    if (typeof body.error === 'string' && body.error) return body.error;
  } catch {
    // Not a JSON error body; fall through to the status.
  }
  if (response.status === 404) return 'This daemon does not serve terminals. Update Mjolnir on its machine.';
  return text.slice(0, 300) || `HTTP ${response.status}`;
}

async function connect(): Promise<void> {
  state = { kind: 'connecting' };
  const controller = new AbortController();
  connection = controller;
  fit.fit();
  let response: Response;
  try {
    response = await rawFetch(`/api/v1/viewer/sessions/${encodeURIComponent(sessionId)}/terminal`, {
      method: 'POST',
      json: { cols: terminal.cols, rows: terminal.rows },
      signal: controller.signal,
    });
  } catch (error) {
    if (controller.signal.aborted) return;
    ended(error instanceof ApiError && error.status === 401 ? 'You are signed out of this daemon.' : `Could not reach the daemon: ${error instanceof Error ? error.message : String(error)}.`);
    return;
  }
  const id = response.headers.get(TERMINAL_ID_HEADER);
  if (!response.ok || !id || !response.body) {
    ended(`Could not open a terminal: ${await describe(response)}`);
    return;
  }
  state = { kind: 'open', id };
  // The size may have changed while the shell was starting.
  resized = true;
  void pump();

  const reader = response.body.getReader();
  const decoder = new TextDecoder();
  let buffered = '';
  let outcome: string | null = null;
  try {
    for (;;) {
      const { done, value } = await reader.read();
      if (done) break;
      buffered += decoder.decode(value, { stream: true });
      for (let end = buffered.indexOf('\n'); end >= 0; end = buffered.indexOf('\n')) {
        const line = buffered.slice(0, end);
        buffered = buffered.slice(end + 1);
        if (!line) continue;
        const output = JSON.parse(line) as Output;
        if ('Bytes' in output) terminal.write(Uint8Array.from(output.Bytes));
        else if ('Exited' in output) outcome = `The shell exited${output.Exited.code ? ` with status ${output.Exited.code}` : ''}.`;
        else outcome = `The terminal failed: ${output.Failed}.`;
      }
    }
  } catch {
    // The stream was cut: the daemon stopped or restarted, or the network did.
  }
  if (controller.signal.aborted) return;
  ended(outcome ?? 'The connection to the daemon was lost, which ended this shell.');
}

terminal.onData(data => {
  if (state.kind === 'ended') {
    if (data === '\r') void connect();
    return;
  }
  for (const byte of encoder.encode(data)) typed.push(byte);
  void pump();
});
terminal.onBinary(data => {
  if (state.kind === 'ended') return;
  for (let index = 0; index < data.length; index += 1) typed.push(data.charCodeAt(index) & 0xff);
  void pump();
});
terminal.onResize(() => {
  resized = true;
  void pump();
});

terminal.attachCustomKeyEventHandler(event => {
  if (event.type !== 'keydown') return true;
  // Ctrl+` belongs to the window: it shows and hides this drawer.
  if (event.ctrlKey && !event.shiftKey && !event.altKey && !event.metaKey && event.code === 'Backquote') {
    tell('toggle');
    return false;
  }
  // Ctrl+C and Ctrl+V are the shell's; copy and paste take Shift, as in other
  // terminals. macOS uses Command, which the browser handles itself.
  if (!isMac && event.ctrlKey && event.shiftKey && !event.altKey) {
    if (event.code === 'KeyC') {
      const selection = terminal.getSelection();
      if (selection) void navigator.clipboard.writeText(selection);
      return false;
    }
    if (event.code === 'KeyV') {
      void navigator.clipboard.readText().then(text => terminal.paste(text));
      return false;
    }
  }
  return true;
});

// The frame is hidden, not removed, while another session is shown; a hidden
// frame has no size to fit, so fitting waits until it is laid out again.
new ResizeObserver(() => {
  if (host.clientWidth > 0 && host.clientHeight > 0) fit.fit();
}).observe(host);

terminal.textarea?.addEventListener('focus', () => tell('focus'));
// Input here never reaches the window's document, where auto-AFK listens.
for (const type of ['pointerdown', 'keydown', 'paste'] as const) {
  document.addEventListener(type, event => event.isTrusted && tell('input'), { capture: true, passive: true });
}
terminal.textarea?.addEventListener('blur', () => tell('blur'));
window.addEventListener('message', event => {
  if (event.origin !== location.origin) return;
  const data = event.data as { source?: unknown; command?: unknown } | null;
  if (data?.source === 'mj-desktop' && data.command === 'focus') terminal.focus();
});

// Follow the window's theme: a chosen one sets `data-theme` on its root, and
// the system one follows the colour-scheme media query.
const retheme = () => {
  terminal.options.theme = theme();
};
new MutationObserver(retheme).observe(window.parent.document.documentElement, { attributes: true, attributeFilter: ['data-theme'] });
window.matchMedia('(prefers-color-scheme: light)').addEventListener('change', retheme);

window.addEventListener('pagehide', () => connection?.abort());
void connect();
terminal.focus();
