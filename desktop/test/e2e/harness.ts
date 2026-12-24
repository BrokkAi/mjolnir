// What the end-to-end tests share: cleanup that runs however a test ends, the
// launch of the app, and polling.

import { once } from 'node:events';
import { mkdir, mkdtemp, rm, writeFile } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { dirname, join } from 'node:path';
import type { TestContext } from 'node:test';
import { fileURLToPath } from 'node:url';
import { _electron as electron, type ElectronApplication } from 'playwright';

export const appRoot = join(dirname(fileURLToPath(import.meta.url)), '..', '..');

/**
 * The test's cleanup, run newest first when the test ends. Defer each release
 * as soon as its resource exists, so a failed setup releases what it made. One
 * failed release does not stop the others, as it would with a `t.after` for
 * each: Node skips the hooks that follow one that throws.
 */
export function cleanupFor(t: TestContext): AsyncDisposableStack {
  const cleanup = new AsyncDisposableStack();
  t.after(() => cleanup.disposeAsync());
  return cleanup;
}

export async function tempDir(cleanup: AsyncDisposableStack, prefix: string): Promise<string> {
  const directory = await mkdtemp(join(tmpdir(), prefix));
  cleanup.defer(() => rm(directory, { recursive: true, force: true }));
  return directory;
}

/**
 * Closes the app, or kills it when that fails: a running app keeps the test
 * process alive and writes to the directory that is removed next.
 */
async function closeApp(app: ElectronApplication): Promise<void> {
  const main = app.process();
  try {
    await app.close();
  } catch (error) {
    if (main.exitCode === null && main.signalCode === null) {
      const exited = once(main, 'exit');
      // The group holds the app's helper processes. Its ID is the app's own
      // process ID, so this cannot reach the test's group: if the app leads no
      // group, there is none with that ID and the call throws.
      try { process.kill(-main.pid!, 'SIGKILL'); }
      catch { main.kill('SIGKILL'); }
      await exited;
    }
    throw error;
  }
}

export interface LaunchOptions {
  userData: string;
  /** The saved remote connection the window starts on. */
  remote?: { name: string; origin: string; cookie: string | null };
  env?: Record<string, string>;
  /** A packaged build to run in place of the checkout. */
  executablePath?: string;
}

export async function launchApp(cleanup: AsyncDisposableStack, { userData, remote, env, executablePath }: LaunchOptions) {
  if (remote) {
    await mkdir(userData, { recursive: true });
    await writeFile(join(userData, 'connections.json'), JSON.stringify({
      activeId: 'remote-1',
      remotes: [{ id: 'remote-1', ...remote, encrypted: false }],
    }));
  }
  const app = await electron.launch({
    executablePath,
    args: [
      '--no-sandbox',
      '--lang=en',
      // MJ_DESKTOP_HEADLESS=1 runs without a display, where there is no xvfb.
      ...(process.env.MJ_DESKTOP_HEADLESS ? ['--ozone-platform=headless'] : []),
      ...(executablePath ? [] : [appRoot]),
      `--user-data-dir=${userData}`,
    ],
    env,
  });
  cleanup.defer(() => closeApp(app));
  const page = await app.firstWindow();
  const failures: string[] = [];
  page.on('pageerror', error => failures.push(String(error)));
  return { app, page, failures };
}

/** Polls until `check` answers something truthy, and returns that. */
export async function waitFor<T>(
  check: () => T | Promise<T>,
  failure: string | (() => string) = 'condition did not become true in time',
  timeout = 10_000,
): Promise<NonNullable<T>> {
  const deadline = Date.now() + timeout;
  for (;;) {
    const value = await check();
    if (value) return value;
    if (Date.now() >= deadline) throw new Error(typeof failure === 'string' ? failure : failure());
    await new Promise(resolve => setTimeout(resolve, 20));
  }
}
