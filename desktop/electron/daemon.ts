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

/** A failure the person can act on; `message` is shown to them as written. */
export class DaemonError extends Error {}

/** The `mj` on this computer is older than this app and starts a daemon that cannot sign the app in. */
export class OutdatedError extends DaemonError {}

const OUTDATED = 'Mjolnir on this computer is older than this app, and cannot sign it in. Update Mjolnir, and the app connects.';

/** No `mj` command exists on this computer, which the app can fix by installing it. */
export class NotInstalledError extends DaemonError {}

const EXECUTABLE = process.platform === 'win32' ? 'mj.exe' : 'mj';

/**
 * Directories `mj` is installed to that a desktop launch may not have on its
 * PATH. A macOS or Linux app started from the dock gets the login PATH, not
 * the shell's, so the installers' own destinations are listed here:
 * ~/.local/bin (install.sh and scripts/install.sh), Cargo's bin (where
 * scripts/install.sh installed before, and an install from one of those runs
 * may still be), Homebrew, and %LOCALAPPDATA%\Programs\Mjolnir\bin
 * (install.ps1).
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
    throw new DaemonError(`MJ_BIN is set to ${env.MJ_BIN}, which is not an executable file.`);
  }
  const directories = [...(env.PATH ?? '').split(delimiter).filter(Boolean), ...installDirectories(env)];
  for (const directory of directories) {
    const candidate = join(directory, EXECUTABLE);
    if (await isExecutable(candidate)) return candidate;
  }
  throw new NotInstalledError('Mjolnir is not installed on this computer: no `mj` command was found.');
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
    child.on('error', error => reject(new DaemonError(`Could not run \`mj ${args.join(' ')}\`: ${error.message}`)));
    child.on('close', (code, signal) => {
      if (code === 0) {
        resolve(stdout);
        return;
      }
      const detail = (stderr.join('\n') || stdout).trim() || (code === null ? `stopped by ${signal}` : `exit status ${code}`);
      const failure = `\`mj ${args.join(' ')}\` failed:\n${detail}`;
      reject(code === 2 ? new OutdatedError(`${OUTDATED}\n\n${failure}`) : new DaemonError(failure));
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
    throw new DaemonError(`\`mj daemon endpoint --json\` printed something other than JSON:\n${output.trim().slice(0, 400)}`);
  }
  // A current daemon on this computer always publishes its local API with
  // its control endpoint; one from before the local API publishes none.
  if (typeof endpoint.api_address !== 'string' || typeof endpoint.api_token !== 'string' || !endpoint.api_token) {
    throw new OutdatedError(`${OUTDATED}\n\n\`mj daemon endpoint --json\` printed no local API address.`);
  }
  return { origin: new URL(`http://${endpoint.api_address}`).origin, token: endpoint.api_token };
}

/** Start the daemon if needed and wait until it serves; `onLine` hears what `mj` reports meanwhile. */
export async function discoverLocal(command: MjCommand, env: NodeJS.ProcessEnv = process.env, onLine?: (line: string) => void): Promise<LocalDaemon> {
  return parseEndpoint(await run(command, ['daemon', 'endpoint', '--json'], env, onLine));
}

export type Fetch = (url: string, init?: RequestInit) => Promise<Response>;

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
  if (response.status === 404) throw new OutdatedError(OUTDATED);
  if (!response.ok || !cookie) {
    throw new DaemonError(`The daemon at ${daemon.origin} refused to sign this app in (HTTP ${response.status}).`);
  }
  return cookie;
}
