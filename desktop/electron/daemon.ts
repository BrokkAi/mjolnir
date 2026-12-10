// Finding and signing in to the Mjolnir daemon on this computer.
//
// The app never links Mjolnir code. It runs the `mj` command the person
// already has, and uses only
// what that command prints: `mj api-info --json` for the daemon's address
// (starting the daemon when it is not running) and `mj daemon status` for the
// viewer code. With the code it signs in exactly as a browser viewer does.

import { execFile } from 'node:child_process';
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
  /** Scheme, host and port the daemon serves its viewer and API on. */
  origin: string;
  viewerCode: string;
}

/** A failure the person can act on; `message` is shown to them as written. */
export class DaemonError extends Error {}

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

function run(command: MjCommand, args: string[], env: NodeJS.ProcessEnv): Promise<string> {
  return new Promise((resolve, reject) => {
    // No timeout: starting the daemon can include a store migration, and the
    // command reports its own failures. execFile reads both pipes as they fill.
    execFile(
      command.path,
      [...command.prefix, ...args],
      { env, windowsHide: true, maxBuffer: 16 * 1024 * 1024 },
      (error, stdout, stderr) => {
        if (error) {
          const detail = (stderr || stdout || error.message).trim();
          reject(new DaemonError(`\`mj ${args.join(' ')}\` failed:\n${detail}`));
        } else {
          resolve(stdout);
        }
      },
    );
  });
}

export function parseApiInfo(output: string): string {
  let base: unknown;
  try {
    base = (JSON.parse(output) as { base_url?: unknown }).base_url;
  } catch {
    base = undefined;
  }
  if (typeof base !== 'string') {
    throw new DaemonError(`\`mj api-info --json\` did not print a base_url. It printed:\n${output.trim().slice(0, 400)}`);
  }
  return new URL(base).origin;
}

/**
 * The six-digit code in `mj daemon status`, which prints
 * "web viewer <url>; viewer code <code>"; the test suite checks this against
 * the output of a real build.
 */
export function parseViewerCode(status: string): string {
  const match = /viewer code (\d+)/.exec(status);
  if (!match?.[1]) {
    throw new DaemonError(
      'The daemon is running without its web viewer, which this app needs.\n' +
        '`mj daemon status` printed:\n' +
        status.trim().slice(0, 400),
    );
  }
  return match[1];
}

export async function discoverLocal(command: MjCommand, env: NodeJS.ProcessEnv = process.env): Promise<LocalDaemon> {
  const origin = parseApiInfo(await run(command, ['api-info', '--json'], env));
  const viewerCode = parseViewerCode(await run(command, ['daemon', 'status'], env));
  return { origin, viewerCode };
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

/** Sign in with a viewer code, as the browser viewer's login form does. Resolves with the session cookie. */
export async function signIn(fetchImpl: Fetch, origin: string, code: string): Promise<string> {
  const response = await fetchImpl(`${origin}/auth/session`, {
    method: 'POST',
    headers: { 'content-type': 'application/json' },
    body: JSON.stringify({ code }),
  });
  const cookie = cookiesFrom(response);
  await response.arrayBuffer().catch(() => undefined);
  if (!response.ok || !cookie) {
    throw new DaemonError(`The daemon at ${origin} refused the viewer code (HTTP ${response.status}).`);
  }
  return cookie;
}
