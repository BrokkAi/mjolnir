// The browser side of a profile's interactive sign-in terminal.
//
// The modal in the settings page frames `/login-terminal.html?profile=<id>`
// with this document. xterm.js draws the daemon's login PTY output, and its
// keyboard bytes and resizes go to the signed-in viewer's settings routes.
// The daemon owns the login process and ends it when this frame closes.

import { FitAddon } from '@xterm/addon-fit';
import { Terminal, type ITheme } from '@xterm/xterm';
import {
  ApiError,
  LOGIN_TERMINAL_ID_HEADER,
  openProfileLoginTerminal,
  sendProfileLoginInput,
} from '@/api/client';
import { startLanguage } from '@/l10n';
import './loginTerminal.css';

/** One line of the daemon's login terminal stream (`client.TerminalOutput`). */
type TerminalOutput =
  | { Bytes: number[] }
  | { Exited: { code: number } }
  | { Failed: string };

type TerminalEvent =
  | { event: 'ready' }
  | { event: 'exited'; code: number }
  | { event: 'failed'; message?: string }
  | { event: 'ended' };

const INPUT_CHUNK = 16 * 1024;

const profileId = new URLSearchParams(location.search).get('profile') ?? '';
const host = document.getElementById('terminal');

function tell(message: TerminalEvent): void {
  window.parent.postMessage({ source: 'mj-login-terminal', ...message }, location.origin);
}

function theme(): ITheme {
  let style: CSSStyleDeclaration | null = null;
  try {
    style = getComputedStyle(window.parent.document.documentElement);
  } catch {
    style = null;
  }
  const own = getComputedStyle(document.documentElement);
  const token = (name: string, fallback: string) =>
    style?.getPropertyValue(name).trim() || own.getPropertyValue(name).trim() || fallback;
  const background = token('--mj-bg', '#0b0d12');
  const foreground = token('--mj-fg', '#e7eaf0');
  document.body.style.setProperty('--terminal-bg', background);
  const light = (style?.colorScheme || own.colorScheme).trim() === 'light';
  return {
    background,
    foreground,
    cursor: token('--mj-accent', '#6d97ff'),
    cursorAccent: background,
    selectionBackground: light ? '#2c5ce640' : '#6d97ff55',
    ...(light
      ? {
          black: '#141821', red: '#c9302c', green: '#11875d', yellow: '#8a6100', blue: '#2c5ce6', magenta: '#8e3fb8', cyan: '#0b7c8a', white: '#586177',
          brightBlack: '#586177', brightRed: '#d33a3a', brightGreen: '#0f9d6b', brightYellow: '#a96b00', brightBlue: '#3d6df0', brightMagenta: '#a44fd0', brightCyan: '#0d93a3', brightWhite: '#141821',
        }
      : {}),
  };
}

function start(): void {
  if (!host || !profileId) throw new Error('The sign-in terminal needs a profile id and its #terminal element.');

  const terminal = new Terminal({
    cursorBlink: true,
    fontFamily: "'JetBrains Mono', ui-monospace, 'SF Mono', Menlo, Consolas, monospace",
    fontSize: 12.5,
    scrollback: 5000,
    macOptionIsMeta: true,
    theme: theme(),
  });
  const fit = new FitAddon();
  terminal.loadAddon(fit);
  terminal.open(host);
  fit.fit();

  let phase: 'connecting' | 'attached' | 'ended' = 'connecting';
  let terminalId: string | null = null;
  let finished = false;
  let controller: AbortController | null = null;
  const encoder = new TextEncoder();
  let typed: number[] = [];
  let resized: { cols: number; rows: number } | null = null;
  let sending = false;

  const finish = (message: TerminalEvent) => {
    if (finished) return;
    finished = true;
    phase = 'ended';
    typed = [];
    resized = null;
    tell(message);
  };

  async function pump(): Promise<void> {
    if (sending || phase !== 'attached' || !terminalId) return;
    sending = true;
    try {
      while (phase === 'attached' && terminalId && (resized || typed.length > 0)) {
        const size = resized;
        if (size) {
          resized = null;
          await sendProfileLoginInput(terminalId, { Resize: size });
          continue;
        }
        const chunk = typed.slice(0, INPUT_CHUNK);
        typed = typed.slice(chunk.length);
        await sendProfileLoginInput(terminalId, { Bytes: chunk });
      }
    } catch (error) {
      if (error instanceof ApiError && error.status === 404) {
        typed = [];
        resized = null;
      } else {
        finish({ event: 'failed', message: error instanceof ApiError ? error.message : undefined });
        controller?.abort();
      }
    } finally {
      sending = false;
    }
  }

  terminal.onData(data => {
    if (phase === 'ended') return;
    const bytes = encoder.encode(data);
    for (const byte of bytes) typed.push(byte);
    void pump();
  });
  terminal.onBinary(data => {
    if (phase === 'ended') return;
    for (let index = 0; index < data.length; index += 1) typed.push(data.charCodeAt(index) & 0xff);
    void pump();
  });
  terminal.onResize(() => {
    if (phase === 'ended') return;
    resized = { cols: terminal.cols, rows: terminal.rows };
    void pump();
  });

  new ResizeObserver(() => {
    if (host.clientWidth > 0 && host.clientHeight > 0) fit.fit();
  }).observe(host);

  const retheme = () => {
    terminal.options.theme = theme();
  };
  try {
    new MutationObserver(retheme).observe(window.parent.document.documentElement, { attributes: true, attributeFilter: ['data-theme'] });
  } catch {
    // The frame runs on its own origin only if something changed it; its
    // first theme still applies.
  }
  window.matchMedia('(prefers-color-scheme: light)').addEventListener('change', retheme);

  async function run(): Promise<void> {
    const current = new AbortController();
    controller = current;
    let response: Response;
    try {
      response = await openProfileLoginTerminal(profileId, terminal.cols, terminal.rows, current.signal);
    } catch (error) {
      if (current.signal.aborted) return;
      finish({ event: 'failed', message: error instanceof ApiError ? error.message : undefined });
      return;
    }
    const id = response.headers.get(LOGIN_TERMINAL_ID_HEADER);
    if (!id || !response.body) {
      await response.arrayBuffer().catch(() => undefined);
      finish({ event: 'failed' });
      return;
    }
    terminalId = id;
    phase = 'attached';
    tell({ event: 'ready' });
    resized = { cols: terminal.cols, rows: terminal.rows };
    void pump();
    terminal.focus();
    const reader = response.body.getReader();
    const decoder = new TextDecoder();
    let buffered = '';
    try {
      for (;;) {
        const { done, value } = await reader.read();
        if (done) break;
        buffered += decoder.decode(value, { stream: true });
        for (let end = buffered.indexOf('\n'); end >= 0; end = buffered.indexOf('\n')) {
          const line = buffered.slice(0, end);
          buffered = buffered.slice(end + 1);
          if (!line.trim()) continue;
          const frame = JSON.parse(line) as TerminalOutput;
          if ('Bytes' in frame) {
            terminal.write(new Uint8Array(frame.Bytes));
          } else if ('Exited' in frame) {
            finish({ event: 'exited', code: frame.Exited.code });
            await reader.cancel().catch(() => undefined);
            return;
          } else if ('Failed' in frame) {
            finish({ event: 'failed', message: frame.Failed });
            await reader.cancel().catch(() => undefined);
            return;
          }
        }
      }
    } catch {
      if (!current.signal.aborted) finish({ event: 'ended' });
      return;
    }
    if (!current.signal.aborted) finish({ event: 'ended' });
  }

  window.addEventListener('pagehide', () => {
    controller?.abort();
  });
  window.addEventListener('message', event => {
    if (event.origin !== location.origin) return;
    const data = event.data as { source?: unknown; command?: unknown } | null;
    if (data?.source === 'mj-login-terminal-host' && data.command === 'close') controller?.abort();
  });

  void run();
}

// Errors the daemon words for this frame use the language the settings page
// shows, cached in this origin's storage.
void startLanguage()
  .catch(error => console.error('The interface language could not load', error))
  .finally(() => start());
