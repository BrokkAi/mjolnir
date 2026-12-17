// Keeping the `mj` on this computer at the app's own release.
//
// The app and the `mj` it drives are released together, and the person
// decides when both move by updating the app. So `mj` is brought to the app's
// release (`mj update --to`) in one place only: when the app first finds `mj`
// after it starts, before it connects to the daemon. The window shows that it
// is happening, and starting the daemon afterwards replaces a running one with
// the new build. Nothing replaces `mj` or the daemon while the app is open.
// Sessions keep running across the replacement, as they do when `mj` updates
// from a terminal.
//
// An `mj` newer than the app, which the person updated some other way, is
// left as it is.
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

export interface MjSyncOptions {
  /** The release this app is from, such as `3.11.0`, or null when `mj` is to be left as it is. */
  release: string | null;
  env: NodeJS.ProcessEnv;
  /** Where the release installer puts `mj` (`installerDirectory`), or null when it has no place here. */
  installerDirectory: string | null;
  /** Run the project's installer for the app's release. Resolves with what went wrong, or null. */
  install: (onLine: (line: string) => void) => Promise<string | null>;
  notify: (notice: Notice) => void;
}

function samePath(a: string, b: string): boolean {
  const [left, right] = [resolve(a), resolve(b)];
  return process.platform === 'win32' ? left.toLowerCase() === right.toLowerCase() : left === right;
}

export class MjSync {
  private readonly options: MjSyncOptions;
  /** Once per run of the app: the daemon is found again whenever it restarts, and that must never update anything. */
  private ran = false;

  constructor(options: MjSyncOptions) {
    this.options = options;
  }

  /**
   * Bring `command` to the app's release when it is older, the first time
   * this is called. `onProgress` hears what is being done, and nothing when
   * there is nothing to do. Never rejects: an `mj` that could not be updated
   * still connects, and the person is told.
   */
  async run(command: MjCommand, onProgress: (line: string) => void): Promise<void> {
    const { release } = this.options;
    if (release === null || this.ran) return;
    this.ran = true;
    try {
      await this.bringTo(release, command, onProgress);
    } catch (error) {
      this.failed(release, error instanceof Error ? error.message : String(error));
    }
  }

  private failed(release: string, problem: string): void {
    console.warn('Mjolnir update:', problem);
    this.options.notify({ kind: 'error', text: tf('Could not update Mjolnir to %s, the version of this app. The app tries again the next time it starts.\n%s', release, problem) });
  }

  private async bringTo(release: string, command: MjCommand, onProgress: (line: string) => void): Promise<void> {
    let update;
    try {
      update = await updateMj(command, release, this.options.env, onProgress);
    } catch (error) {
      if (!(error instanceof CannotUpdateError)) throw error;
      await this.replaceOld(release, command, onProgress);
      return;
    }
    if (update.outcome === 'manual') {
      this.options.notify({ kind: 'info', text: tf('Mjolnir %s is available. To update, run: %s', update.latest, update.command) });
    } else if (update.outcome === 'updated') {
      this.options.notify({ kind: 'info', text: tf('Mjolnir was updated to %s.', update.latest) });
    }
  }

  /**
   * An `mj` from before `mj update --to` is older than this app and cannot
   * move to the app's release. When it is the release installer's own file,
   * running the installer again replaces it. Anywhere else (npm, Homebrew, a
   * path of the person's choosing, or the `mj` that opened this app) the
   * installer would leave a second copy, so the person is told how that `mj`
   * updates.
   */
  private async replaceOld(release: string, command: MjCommand, onProgress: (line: string) => void): Promise<void> {
    const directory = this.options.installerDirectory;
    const installersOwn = !this.options.env.MJ_BIN && directory !== null && samePath(dirname(command.path), directory);
    if (!installersOwn) {
      this.options.notify({ kind: 'info', text: t('Mjolnir on this computer is too old to update itself from this app. Run `mj` in a terminal once and accept the update it offers.') });
      return;
    }
    const failure = await this.options.install(onProgress);
    if (failure !== null) this.failed(release, failure);
    else this.options.notify({ kind: 'info', text: tf('Mjolnir was updated to %s.', release) });
  }
}
