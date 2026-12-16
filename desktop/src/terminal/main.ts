// A shell in one session's working directory, drawn by xterm.js.
//
// This page is loaded in a frame by the desktop window, once per session whose
// terminal was opened, with the session id in the URL fragment. The session's
// worker owns the shell and the tail of what it printed, so neither depends
// on this page or on the daemon: `POST /api/v1/viewer/sessions/{id}/terminal`
// attaches to the shell (starting one when the session has none) and streams
// its output as one JSON line per chunk, each with the offset of its first
// byte. When the stream is cut, because the daemon restarted or the network
// dropped, the page attaches again and names the shell and the offset it had
// reached, so the screen simply continues. Keystrokes and resizes go to
// `.../terminal/{terminal}/input`, one request at a time so they arrive in the
// order they were typed, and wait there while the page is reattaching. (The
// window reloads when it finds a daemon that was started anew; what was typed
// and not yet sent is lost then, and the screen is drawn again from the
// worker's copy.)
//
// Wake retires a stalled attachment and immediately attaches again. A request
// the daemon explicitly refused before admission stays queued; a request whose
// delivery is uncertain discards the rest of its paste with a warning.

import { FitAddon } from '@xterm/addon-fit';
import { Terminal, type ITheme } from '@xterm/xterm';
import { ApiError, rawFetch, type ApiAttemptState } from '@/api/client';
import { startLanguage, t, tf } from '@/l10n';
import { terminalResumeAction } from './resume';
import './terminal.css';

/** One line of the stream (`server.SessionTerminalFrame`). */
interface Frame {
  /** Where `data` begins in everything the shell has printed. */
  offset: number;
  /** Base64 of the output. */
  data: string;
  /** Output before `offset` was not kept: clear the screen first. */
  reset?: boolean;
  /** The shell's exit status; the last frame. */
  exited?: number;
  /** The shell named in the request no longer exists; the last frame. */
  gone?: boolean;
  /** On the first frame: how much the shell had printed when this page attached. Output before it is history. */
  live_from?: number;
}

/** What the frame tells the window around it. `input` is trusted input, which counts as presence for auto-AFK. */
export type TerminalFrameEvent = 'focus' | 'blur' | 'toggle' | 'input' | 'ended';

const TERMINAL_ID_HEADER = 'x-mjolnir-terminal-id';
/** Names this viewer document on each input request so a transport retry is applied once. */
const TERMINAL_ATTACHMENT_HEADER = 'x-mjolnir-terminal-attachment';
/** This viewer document's monotonically increasing byte-write number. */
const TERMINAL_INPUT_SEQUENCE_HEADER = 'x-mjolnir-terminal-input-sequence';
/** Bytes of input per request: a paste is sent as several in-order requests, not one large body. */
const INPUT_CHUNK = 16 * 1024;
/** Waits between attempts to attach again, in milliseconds; the last one repeats. */
const REATTACH_DELAYS = [250, 500, 1000, 2000, 5000];

interface Shell {
  id: string;
  next: number;
}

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

/** The shell this page shows: its id, and the offset of the first output byte the page lacks. */
let shell: Shell | null = null;
/**
 * attached: the stream is open. attaching: it is being opened, again after a
 * cut. ended: there is no shell to show until the person asks for one.
 */
let phase: 'attaching' | 'attached' | 'ended' = 'ended';
/** The attempt in flight; aborting it is how this page lets go of the stream. */
let attempt: AbortController | null = null;
/** One retry timer belongs to the current attempt; wake can cancel it. */
let retryTimer: number | null = null;
let disposed = false;
/** Consecutive attempts that did not attach, for the wait before the next. */
let failures = 0;

/**
 * History being drawn. A program that ran earlier asked the terminal
 * questions (its size, its colours, where the cursor is), and xterm answers
 * each one it is shown. Those programs stopped waiting long ago: an answer
 * sent now would arrive at the shell's prompt as typed text. So while history
 * is being drawn, nothing the terminal says is sent.
 */
let replaying = 0;

const encoder = new TextEncoder();
const inputAttachment = Array.from(crypto.getRandomValues(new Uint8Array(16)),
  byte => byte.toString(16).padStart(2, '0')).join('');
let inputSequence = 0;
let typed: number[] = [];
let resized = false;
let resizeVersion = 0;
let sending = false;

function decode(base64: string): Uint8Array {
  const binary = atob(base64);
  const bytes = new Uint8Array(binary.length);
  for (let index = 0; index < binary.length; index += 1) bytes[index] = binary.charCodeAt(index);
  return bytes;
}

/** Send what was typed and the newest size in order, retaining work across attachments. */
function pump(): void {
  if (sending || phase !== 'attached' || !attempt || attempt.signal.aborted || !shell) return;
  const owner = attempt;
  const ownerShell = shell;
  sending = true;
  void pumpAttempt(owner, ownerShell).finally(() => {
    sending = false;
    if (phase === 'attached' && attempt && attempt !== owner && shell && (resized || typed.length > 0)) pump();
  });
}

function discardUncertainInput(ownerShell: Shell, queuedAfterAttempt: number[]): void {
  if (shell !== ownerShell || typed !== queuedAfterAttempt) return;
  typed = [];
  terminal.write(`\r\n\x1b[1;33m${t('Terminal input may have reached the shell. Unsent input was discarded.')}${RESET}\r\n`);
}

async function pumpAttempt(owner: AbortController, ownerShell: Shell): Promise<void> {
  while (!owner.signal.aborted && attempt === owner && phase === 'attached' && shell === ownerShell && (resized || typed.length > 0)) {
    const sizing = resized;
    const requestQueue = typed;
    const requestResizeVersion = resizeVersion;
    const chunk = sizing ? [] : requestQueue.slice(0, INPUT_CHUNK);
    const input = sizing ? { Resize: { cols: terminal.cols, rows: terminal.rows } } : { Bytes: chunk };
    // A byte write becomes non-replayable once transport takes it. Keep only
    // its tail queued, in its own array, so fresh typing survives a late result.
    if (!sizing) typed = requestQueue.slice(chunk.length);
    const queuedAfterAttempt = typed;
    const attemptState: ApiAttemptState = { refused: false };
    let settled = false;
    const unsettled = (): void => {
      if (sizing) return;
      if (attemptState.refused) {
        // The daemon explicitly refused admission, so nothing was delivered.
        if (shell === ownerShell && phase !== 'ended') typed = [...chunk, ...typed];
      } else {
        discardUncertainInput(ownerShell, queuedAfterAttempt);
      }
    };
    const onAbort = (): void => {
      if (settled) return;
      settled = true;
      unsettled();
    };
    owner.signal.addEventListener('abort', onAbort, { once: true });
    const identity = sizing ? undefined : {
      [TERMINAL_ATTACHMENT_HEADER]: inputAttachment,
      [TERMINAL_INPUT_SEQUENCE_HEADER]: String(++inputSequence),
    };
    let response: Response;
    try {
      response = await rawFetch(`/api/v1/viewer/sessions/${encodeURIComponent(sessionId)}/terminal/${encodeURIComponent(ownerShell.id)}/input`, {
        method: 'POST', json: input, headers: identity, signal: owner.signal, retrySignal: owner.signal, attemptState,
      });
    } catch {
      owner.signal.removeEventListener('abort', onAbort);
      if (!settled) {
        settled = true;
        unsettled();
      }
      break;
    }
    owner.signal.removeEventListener('abort', onAbort);
    if (settled) break;
    settled = true;
    if (response.ok) {
      await response.arrayBuffer().catch(() => undefined);
      if (sizing && shell === ownerShell && resizeVersion === requestResizeVersion) resized = false;
      continue;
    }
    // 410 means the shell ended. Any other non-success response does not prove
    // the worker rejected the bytes; a bare 503 is not the marked upgrade refusal.
    void response.body?.cancel().catch(() => undefined);
    if (!sizing) {
      if (response.status === 410) {
        if (shell === ownerShell) typed = [];
      } else {
        discardUncertainInput(ownerShell, queuedAfterAttempt);
      }
    }
    break;
  }
}

function ended(message: string): void {
  if (retryTimer !== null) window.clearTimeout(retryTimer);
  retryTimer = null;
  phase = 'ended';
  shell = null;
  attempt = null;
  typed = [];
  terminal.write(`\r\n${DIM}${tf('%s Press Enter to start a new shell.', message)}${RESET}\r\n`);
}

async function describe(response: Response): Promise<string> {
  const text = await response.text().catch(() => '');
  try {
    const body = JSON.parse(text) as { error?: unknown };
    if (typeof body.error === 'string' && body.error) return body.error;
  } catch {
    // Not a JSON error body; fall through to the status.
  }
  if (response.status === 404) return t('This daemon does not serve terminals. Update Mjolnir on its machine.');
  return text.slice(0, 300) || `HTTP ${response.status}`;
}

/** Try again after a cut or a daemon that did not answer. Each wait is longer than the last, up to five seconds. */
function reattachLater(controller: AbortController): void {
  if (failures === 1) terminal.write(`\r\n${DIM}${t('Reconnecting to the daemon…')}${RESET}\r\n`);
  const delay = REATTACH_DELAYS[Math.min(failures, REATTACH_DELAYS.length) - 1] ?? 5000;
  if (retryTimer !== null) window.clearTimeout(retryTimer);
  retryTimer = window.setTimeout(() => {
    retryTimer = null;
    if (attempt === controller && !disposed) {
      attempt = null;
      attach();
    }
  }, delay);
}

/** Attach to the session's shell: the one this page already shows, from where it stopped, or the session's own. */
function attach(): void {
  // The attempt is the single owner of both the stream and its retry timer.
  if (attempt || disposed) return;
  phase = 'attaching';
  const controller = new AbortController();
  attempt = controller;
  fit.fit();
  void attachAttempt(controller)
    .catch(error => {
      console.warn('Terminal attach failed unexpectedly', error);
      return null;
    })
    .then(message => {
      if (attempt !== controller) return;
      if (disposed) {
        controller.abort();
        return;
      }
      if (message !== null) {
        ended(message);
        controller.abort();
        return;
      }
      // Retire this attachment's stream and any input or resize request that
      // still uses it before deciding what happens next.
      controller.abort();
      phase = 'attaching';
      failures += 1;
      reattachLater(controller);
    });
}

async function attachAttempt(controller: AbortController): Promise<string | null> {
  let response: Response;
  try {
    response = await rawFetch(`/api/v1/viewer/sessions/${encodeURIComponent(sessionId)}/terminal`, {
      method: 'POST',
      json: { cols: terminal.cols, rows: terminal.rows, ...(shell ? { terminal_id: shell.id, after: shell.next } : {}) },
      signal: controller.signal,
    });
  } catch (error) {
    if (controller.signal.aborted) return null;
    if (error instanceof ApiError && error.status === 401) {
      return t('You are signed out of this daemon.');
    }
    return null;
  }
  if (controller.signal.aborted) return null;
  const id = response.headers.get(TERMINAL_ID_HEADER);
  if (!response.ok || !id || !response.body) {
    // 502 and 503 are the daemon or the worker being away for a moment.
    if (response.status === 502 || response.status === 503) {
      await response.arrayBuffer().catch(() => undefined);
      return null;
    }
    const detail = await describe(response);
    // A stale error body must not finish a newer attachment on wake.
    if (controller.signal.aborted) return null;
    return tf('Could not open a terminal: %s', detail);
  }
  if (shell?.id !== id) shell = { id, next: 0 };
  const attached = shell;
  if (failures > 0) terminal.write(`${DIM}${t('Reconnected.')}${RESET}\r\n`);
  failures = 0;
  phase = 'attached';
  // The size may have changed while this was attaching.
  resized = true;
  resizeVersion += 1;
  void pump();

  const reader = response.body.getReader();
  const decoder = new TextDecoder();
  let buffered = '';
  let outcome: string | null = null;
  /** Where history ends for this attachment; everything is history until the first frame says. */
  let liveFrom = Number.POSITIVE_INFINITY;
  try {
    for (;;) {
      const { done, value } = await reader.read();
      if (controller.signal.aborted) return null;
      if (done) break;
      buffered += decoder.decode(value, { stream: true });
      for (let end = buffered.indexOf('\n'); end >= 0; end = buffered.indexOf('\n')) {
        const line = buffered.slice(0, end);
        buffered = buffered.slice(end + 1);
        if (!line) continue;
        const frame = JSON.parse(line) as Frame;
        if (frame.live_from !== undefined) liveFrom = frame.live_from;
        if (frame.reset) terminal.reset();
        const bytes = decode(frame.data ?? '');
        if (bytes.length > 0) {
          if (frame.offset < liveFrom) {
            replaying += 1;
            terminal.write(bytes, () => {
              replaying -= 1;
            });
          } else {
            terminal.write(bytes);
          }
        }
        attached.next = frame.offset + bytes.length;
        if (frame.exited !== undefined) outcome = frame.exited ? tf('The shell exited with status %d.', frame.exited) : t('The shell exited.');
        else if (frame.gone) outcome = t('That shell has ended.');
      }
    }
  } catch {
    // The stream was cut: the daemon stopped or restarted, or the network did.
  }
  if (controller.signal.aborted) return null;
  return outcome;
}

/** End the shell for good, then tell the window, which removes this frame. */
async function end(): Promise<void> {
  const ending = shell;
  if (retryTimer !== null) window.clearTimeout(retryTimer);
  retryTimer = null;
  phase = 'ended';
  shell = null;
  typed = [];
  attempt?.abort();
  attempt = null;
  if (ending) {
    try {
      const response = await rawFetch(`/api/v1/viewer/sessions/${encodeURIComponent(sessionId)}/terminal/${encodeURIComponent(ending.id)}`, { method: 'DELETE' });
      await response.arrayBuffer().catch(() => undefined);
    } catch {
      // The daemon is away; the shell goes when the session's worker stops.
    }
  }
  tell('ended');
}

terminal.onData(data => {
  if (replaying > 0) return;
  if (phase === 'ended') {
    if (data === '\r') void attach();
    return;
  }
  for (const byte of encoder.encode(data)) typed.push(byte);
  void pump();
});
terminal.onBinary(data => {
  if (phase === 'ended' || replaying > 0) return;
  for (let index = 0; index < data.length; index += 1) typed.push(data.charCodeAt(index) & 0xff);
  void pump();
});
terminal.onResize(() => {
  resized = true;
  resizeVersion += 1;
  pump();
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
    // The browser has actions of its own on these keys (Ctrl+Shift+V pastes
    // as plain text, which xterm would then paste a second time).
    if (event.code === 'KeyC') {
      event.preventDefault();
      const selection = terminal.getSelection();
      if (selection) void navigator.clipboard.writeText(selection);
      return false;
    }
    if (event.code === 'KeyV') {
      event.preventDefault();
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
  const data = event.data as { source?: unknown; command?: unknown; type?: unknown } | null;
  if (event.source === window.parent && data?.type === 'mj-system-resume') {
    if (disposed || phase === 'ended') return;
    const action = terminalResumeAction(retryTimer !== null, attempt !== null);
    failures = 0;
    if (action === 'reattach') {
      if (retryTimer !== null) window.clearTimeout(retryTimer);
      retryTimer = null;
      attempt = null;
      attach();
    } else if (action === 'abort') {
      phase = 'attaching';
      const previous = attempt;
      attempt = null;
      previous?.abort();
      attach();
    } else if (action === 'attach') {
      attach();
    }
    return;
  }
  if (data?.source !== 'mj-desktop') return;
  if (data.command === 'focus') terminal.focus();
  else if (data.command === 'end') void end();
});

// Follow the window's theme: a chosen one sets `data-theme` on its root, and
// the system one follows the colour-scheme media query.
const retheme = () => {
  terminal.options.theme = theme();
};
new MutationObserver(retheme).observe(window.parent.document.documentElement, { attributes: true, attributeFilter: ['data-theme'] });
window.matchMedia('(prefers-color-scheme: light)').addEventListener('change', retheme);

// Leaving the page only detaches: the shell stays with its session.
window.addEventListener('pagehide', () => {
  disposed = true;
  if (retryTimer !== null) window.clearTimeout(retryTimer);
  retryTimer = null;
  attempt?.abort();
  attempt = null;
});
// The frame speaks the window's language, which the window keeps in this
// origin's storage; what it writes into the terminal waits for the catalog.
void startLanguage()
  .catch(error => console.error('The interface language could not load', error))
  .finally(() => void attach());
terminal.focus();
