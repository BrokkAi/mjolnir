// Keeping the `mj` on this computer current.
//
// `mj` checks for a new release only when it starts in a terminal, where it
// can ask first. A person who uses only this app never sees that question, so
// the app asks `mj` to update itself: `mj update` installs the latest release
// the way that `mj` was installed (its own files for a release install, npm
// or Homebrew otherwise), and finding the daemon again afterwards replaces
// the running daemon with the new build. Sessions keep running across that,
// as they do when `mj` updates from a terminal.
//
// The app itself is updated by electron-updater, in main.ts.

import { dirname, resolve } from 'node:path';
import { CannotUpdateError, updateMj, type MjCommand } from './daemon.ts';
import { t, tf } from './l10n.ts';

/** Something the window tells the person once, as a toast. */
export interface Notice {
  kind: 'info' | 'error';
  text: string;
}

export interface MjUpdaterOptions {
  /** Resolves the local `mj`, or rejects when none is installed. */
  findLocal: () => Promise<MjCommand>;
  env: NodeJS.ProcessEnv;
  /** Where the release installer puts `mj` (`installerDirectory`), or null when it has no place here. */
  installerDirectory: string | null;
  /** Run the project's installer. Resolves with what went wrong, or null. */
  install: () => Promise<string | null>;
  /** The `mj` on disk is newer than the daemon that runs: find the daemon again, which replaces it. */
  reconnect: () => Promise<void>;
  notify: (notice: Notice) => void;
}

function samePath(a: string, b: string): boolean {
  const [left, right] = [resolve(a), resolve(b)];
  return process.platform === 'win32' ? left.toLowerCase() === right.toLowerCase() : left === right;
}

export class MjUpdater {
  private readonly options: MjUpdaterOptions;
  /** The check in flight, shared by every caller. */
  private checking: Promise<void> | null = null;
  /** The problem the person was last told about, so a check that fails the same way every hour says it once. */
  private told: string | null = null;
  /** The installer ran for an `mj` that cannot update itself. Once per run of the app: a second run would find the same release. */
  private reinstalled = false;

  constructor(options: MjUpdaterOptions) {
    this.options = options;
  }

  /** Update `mj` if its channel has a newer release. One check runs at a time. Never rejects. */
  check(): Promise<void> {
    this.checking ??= this.run()
      .catch((error: unknown) => this.problem('error', tf('Could not update Mjolnir: %s', error instanceof Error ? error.message : String(error))))
      .finally(() => {
        this.checking = null;
      });
    return this.checking;
  }

  private problem(kind: Notice['kind'], text: string): void {
    if (this.told === text) return;
    this.told = text;
    console.warn('Mjolnir update:', text);
    this.options.notify({ kind, text });
  }

  private async run(): Promise<void> {
    let command: MjCommand;
    try {
      command = await this.options.findLocal();
    } catch {
      return; // No `mj` here: the window already says so and offers to install it.
    }
    let update;
    try {
      update = await updateMj(command, this.options.env);
    } catch (error) {
      if (!(error instanceof CannotUpdateError)) throw error;
      await this.replaceOld(command);
      return;
    }
    if (update.outcome === 'manual') {
      this.problem('info', tf('Mjolnir %s is available. To update, run: %s', update.latest, update.command));
      return;
    }
    this.told = null;
    if (update.outcome === 'updated') {
      await this.options.reconnect();
      this.options.notify({ kind: 'info', text: tf('Mjolnir was updated to %s.', update.latest) });
    }
  }

  /**
   * An `mj` from before `mj update` cannot update itself for the app. When it
   * is the release installer's own file, running the installer again replaces
   * it, and the next check finds an `mj` that updates itself. Anywhere else
   * (npm, Homebrew, a path of the person's choosing, or the `mj` that opened
   * this app) the installer would leave a second copy, so the person is told
   * how that `mj` updates.
   */
  private async replaceOld(command: MjCommand): Promise<void> {
    const directory = this.options.installerDirectory;
    const installersOwn = !this.options.env.MJ_BIN && directory !== null && samePath(dirname(command.path), directory);
    if (!installersOwn || this.reinstalled) {
      this.problem('info', t('Mjolnir on this computer is too old to update itself from this app. Run `mj` in a terminal once and accept the update it offers.'));
      return;
    }
    this.reinstalled = true;
    const failure = await this.options.install();
    if (failure !== null) {
      this.problem('error', tf('Could not update Mjolnir: %s', failure));
      return;
    }
    this.told = null;
    await this.options.reconnect();
    this.options.notify({ kind: 'info', text: t('Mjolnir was updated to the latest release.') });
  }
}
