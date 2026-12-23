// Finding and signing in to the Mjolnir daemon on this computer.
//
// The app never links Mjolnir code. It runs the `mj` command the person
// already has, and uses only what that command prints: `mj daemon endpoint
// --json` starts the daemon when it is not running, waits until it serves, and
// prints its local API address and the credential that address accepts. The
// app trades that credential for a viewer session and keeps only the session.
//
// Nothing here waits for the daemon's Web UI. That listener starts on its own
// schedule after the daemon serves (fetching a Tailscale certificate can take
// seconds), and may not start at all when its port is taken or it is turned
// off; the app does not use it.

import { spawn } from 'node:child_process';
import { access, constants } from 'node:fs/promises';
import { homedir } from 'node:os';
import { delimiter, join } from 'node:path';
import { t, tf } from './l10n.ts';

export interface MjCommand {
  /** Absolute path of the `mj` executable. */
  path: string;
  /** Arguments placed before every subcommand, such as `--instance name`. */
  prefix: string[];
}

export interface LocalDaemon {
  /** Scheme, host and port of the daemon's local API, which also serves the viewer. */
  origin: string;
  /** The loopback credential that address accepts; used once, to sign in. */
  token: string;
}

/** A failure the person can act on; `message` is shown to them as written, in the language of the moment it was made. */
export class DaemonError extends Error {}

/** The `mj` on this computer is older than this app and starts a daemon that cannot sign the app in. */
export class OutdatedError extends DaemonError {}

function outdated(): string {
  return t('Mjolnir on this computer is older than this app, and cannot sign it in. Update Mjolnir, and the app connects.');
}

/** No `mj` command exists on this computer, which the app can fix by installing it. */
export class NotInstalledError extends DaemonError {}

/** The `mj` on this computer is from before `mj update --to`, so it cannot move itself to the app's release. */
export class CannotUpdateError extends DaemonError {}

const EXECUTABLE = process.platform === 'win32' ? 'mj.exe' : 'mj';

/**
 * Directories `mj` is installed to that a desktop launch may not have on its
 * PATH. A macOS or Linux app started from the dock gets the login PATH, not
 * the shell's, so the installers' own destinations are listed here:
 * the release installer's (`installerDirectory`), Cargo's bin (where
 * scripts/install.sh installed before, and an install from one of those runs
 * may still be), and Homebrew.
 */
function installDirectories(env: NodeJS.ProcessEnv): string[] {
  const home = homedir();
  const list = [
    join(home, '.local', 'bin'),
    env.CARGO_HOME ? join(env.CARGO_HOME, 'bin') : join(home, '.cargo', 'bin'),
    '/opt/homebrew/bin',
    '/usr/local/bin',
  ];
  if (env.LOCALAPPDATA) list.push(join(env.LOCALAPPDATA, 'Programs', 'Mjolnir', 'bin'));
  return list;
}

/**
 * Where the release installer puts `mj` when nothing tells it otherwise:
 * ~/.local/bin (install.sh, and scripts/install.sh) or
 * %LOCALAPPDATA%\Programs\Mjolnir\bin (install.ps1). An `mj` found there is
 * the installer's own file, which running the installer again replaces.
 */
export function installerDirectory(env: NodeJS.ProcessEnv = process.env, platform: NodeJS.Platform = process.platform): string | null {
  if (platform !== 'win32') return join(homedir(), '.local', 'bin');
  return env.LOCALAPPDATA ? join(env.LOCALAPPDATA, 'Programs', 'Mjolnir', 'bin') : null;
}

async function isExecutable(path: string): Promise<boolean> {
  try {
    await access(path, constants.X_OK);
    return true;
  } catch {
    return false;
  }
}

export async function findMj(env: NodeJS.ProcessEnv = process.env): Promise<string> {
  if (env.MJ_BIN) {
    if (await isExecutable(env.MJ_BIN)) return env.MJ_BIN;
    throw new DaemonError(tf('MJ_BIN is set to %s, which is not an executable file.', env.MJ_BIN));
  }
  const directories = [...(env.PATH ?? '').split(delimiter).filter(Boolean), ...installDirectories(env)];
  for (const directory of directories) {
    const candidate = join(directory, EXECUTABLE);
    if (await isExecutable(candidate)) return candidate;
  }
  throw new NotInstalledError(t('Mjolnir is not installed on this computer: no `mj` command was found.'));
}

/**
 * Pass each line a child prints on `stream` to `onLine` as it arrives,
 * including a last line with no line break, which is passed when the stream
 * ends.
 */
export function readLines(stream: NodeJS.ReadableStream, onLine: (line: string) => void): void {
  let pending = '';
  stream.setEncoding('utf8');
  stream.on('data', (chunk: string) => {
    const lines = (pending + chunk).split(/\r?\n/);
    pending = lines.pop() ?? '';
    for (const line of lines) onLine(line);
  });
  stream.on('end', () => {
    if (pending) onLine(pending);
  });
}

/**
 * Run `mj` and resolve with what it printed on standard output. What it prints
 * on standard error while it runs (`mj` reports a daemon that is slow to start
 * or is waiting for an upgrade there) is passed to `onLine` line by line.
 * Exit status 2 is `mj` not knowing the command or one of its options.
 */
function run(command: MjCommand, args: string[], env: NodeJS.ProcessEnv, onLine: (line: string) => void = () => {}): Promise<string> {
  return new Promise((resolve, reject) => {
    // No timeout: starting the daemon can include a store migration, and the
    // command reports its own failures. Both pipes are read as they fill.
    const child = spawn(command.path, [...command.prefix, ...args], { env, windowsHide: true, stdio: ['ignore', 'pipe', 'pipe'] });
    let stdout = '';
    const stderr: string[] = [];
    child.stdout.setEncoding('utf8').on('data', (chunk: string) => {
      stdout += chunk;
    });
    readLines(child.stderr, line => {
      stderr.push(line);
      if (line.trim()) onLine(line.trim());
    });
    child.on('error', error => reject(new DaemonError(tf('Could not run `%s`: %s', `mj ${args.join(' ')}`, error.message))));
    child.on('close', (code, signal) => {
      if (code === 0) {
        resolve(stdout);
        return;
      }
      const detail = (stderr.join('\n') || stdout).trim() || (code === null ? tf('stopped by %s', String(signal)) : tf('exit status %d', code));
      const failure = tf('`%s` failed:\n%s', `mj ${args.join(' ')}`, detail);
      reject(code === 2 ? new OutdatedError(`${outdated()}\n\n${failure}`) : new DaemonError(failure));
    });
  });
}

/** The local API's origin and credential from `mj daemon endpoint --json`. */
export function parseEndpoint(output: string): LocalDaemon {
  let endpoint: { api_address?: unknown; api_token?: unknown } | null = null;
  try {
    endpoint = JSON.parse(output) as { api_address?: unknown; api_token?: unknown };
  } catch {
    endpoint = null;
  }
  if (endpoint === null) {
    throw new DaemonError(tf('`%s` printed something other than JSON:\n%s', 'mj daemon endpoint --json', output.trim().slice(0, 400)));
  }
  // A current daemon on this computer always publishes its local API with
  // its control endpoint; one from before the local API publishes none.
  if (typeof endpoint.api_address !== 'string' || typeof endpoint.api_token !== 'string' || !endpoint.api_token) {
    throw new OutdatedError(`${outdated()}\n\n${tf('`%s` printed no local API address.', 'mj daemon endpoint --json')}`);
  }
  return { origin: new URL(`http://${endpoint.api_address}`).origin, token: endpoint.api_token };
}

/** Start the daemon if needed and wait until it serves; `onLine` hears what `mj` reports meanwhile. */
export async function discoverLocal(command: MjCommand, env: NodeJS.ProcessEnv = process.env, onLine?: (line: string) => void): Promise<LocalDaemon> {
  return parseEndpoint(await run(command, ['daemon', 'endpoint', '--json'], env, onLine));
}

/**
 * What `mj update --json` reports: `mj` needs no update, was replaced by
 * `latest`, can only be updated by the person running `command`, or is a
 * development build that its developer rebuilds.
 */
export type MjUpdate =
  | { outcome: 'up_to_date' | 'development_build'; current: string }
  | { outcome: 'updated'; current: string; latest: string }
  | { outcome: 'manual'; current: string; latest: string; command: string };

/** The report from the one line `mj update --json` prints. */
export function parseUpdate(output: string): MjUpdate {
  let parsed: unknown = null;
  try {
    parsed = JSON.parse(output);
  } catch {
    parsed = null;
  }
  const unreadable = () => new DaemonError(tf('`%s` printed something this app cannot read:\n%s', 'mj update --json', output.trim().slice(0, 400)));
  if (parsed === null || typeof parsed !== 'object') throw unreadable();
  const { outcome, current, latest, command } = parsed as { outcome?: unknown; current?: unknown; latest?: unknown; command?: unknown };
  if (typeof current !== 'string') throw unreadable();
  if (outcome === 'up_to_date' || outcome === 'development_build') return { outcome, current };
  if (outcome === 'updated' && typeof latest === 'string') return { outcome, current, latest };
  if (outcome === 'manual' && typeof latest === 'string' && typeof command === 'string') return { outcome, current, latest, command };
  throw unreadable();
}

/** What `mj` puts before each line that says what it is doing; a package manager it runs prints without it. */
const MJ_PROGRESS = 'mj: ';

/**
 * Have `mj` install `release` the way it was installed itself, unless it is
 * that release or a later one already: a release install replaces its own
 * files, and an npm or Homebrew install runs its package manager. It restarts
 * nothing; `discoverLocal` afterwards replaces the running daemon with the
 * new build. What `mj` says it is doing is passed to `onProgress`.
 */
export async function updateMj(command: MjCommand, release: string, env: NodeJS.ProcessEnv = process.env, onProgress: (line: string) => void = () => {}): Promise<MjUpdate> {
  let output: string;
  try {
    output = await run(command, ['update', '--to', release, '--json'], env, line => {
      if (line.startsWith(MJ_PROGRESS)) onProgress(line.slice(MJ_PROGRESS.length));
    });
  } catch (error) {
    // Exit status 2 is an `mj` that does not know the command or `--to`.
    if (error instanceof OutdatedError) throw new CannotUpdateError(error.message);
    throw error;
  }
  return parseUpdate(output);
}

export type Fetch = (url: string, init?: RequestInit) => Promise<Response>;

/**
 * GET `url`, following redirects, and resolve with the address that answered.
 * Each redirect is passed to `checkRedirect` before it is followed; what that
 * throws ends the probe. `Fetch` cannot do this in the app: Electron's
 * `net.fetch` reports neither a redirect nor the address it ended at.
 */
export type Probe = (url: string, options: { signal: AbortSignal; checkRedirect: (next: string) => void }) => Promise<{ url: string; status: number; body: string }>;

/** The `name=value` pairs of a response's Set-Cookie headers, ready for a Cookie header. */
export function cookiesFrom(response: Response): string | null {
  const pairs = response.headers
    .getSetCookie()
    .map(line => line.split(';', 1)[0]?.trim() ?? '')
    .filter(pair => pair.includes('='));
  return pairs.length > 0 ? pairs.join('; ') : null;
}

/**
 * Sign in to the daemon on this computer with its loopback credential.
 * Resolves with the session cookie. A daemon too old to issue one answers 404.
 */
export async function signInLocal(fetchImpl: Fetch, daemon: LocalDaemon): Promise<string> {
  const response = await fetchImpl(`${daemon.origin}/api/v1/terminal/viewer-session`, {
    method: 'POST',
    headers: { authorization: `Bearer ${daemon.token}` },
  });
  const cookie = cookiesFrom(response);
  await response.arrayBuffer().catch(() => undefined);
  if (response.status === 404) throw new OutdatedError(outdated());
  if (!response.ok || !cookie) {
    throw new DaemonError(tf('The daemon at %s refused to sign this app in (HTTP %d).', daemon.origin, response.status));
  }
  return cookie;
}
