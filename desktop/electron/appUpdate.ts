// The desktop app's own update, as the window and the quit path see it.
//
// electron-updater downloads the release in the background. It installs only
// when the person asks: Restart to update in the title bar, or Install and
// Restart when quitting with an update waiting. It must never start the
// installer silently on ordinary quit, because then there is nothing to see,
// no way to tell when the wait is over, and opening the app during it
// interrupts the installation.

export type AppUpdateState =
  | { phase: 'idle' }
  | { phase: 'downloading'; version: string; percent: number | null }
  | { phase: 'ready'; version: string }
  | { phase: 'installing'; version: string };

export const IDLE_APP_UPDATE: AppUpdateState = { phase: 'idle' };

export interface AppUpdateOptions {
  /** Install the downloaded update and open the app again. */
  install: () => void;
  /** The state the window draws changed. */
  onChange: (state: AppUpdateState) => void;
  /** A newer version finished downloading. */
  onDownloaded: (version: string) => void;
  /** The person's request to install the downloaded update failed to start. */
  onError: (message: string) => void;
}

export class AppUpdateTracker {
  private state: AppUpdateState = IDLE_APP_UPDATE;
  private readonly options: AppUpdateOptions;

  constructor(options: AppUpdateOptions) {
    this.options = options;
  }

  get current(): AppUpdateState {
    return this.state;
  }

  /** The version downloaded and waiting to install, if any. */
  readyVersion(): string | null {
    return this.state.phase === 'ready' ? this.state.version : null;
  }

  available(version: string): void {
    if (this.state.phase === 'ready' || this.state.phase === 'installing') return;
    this.set({ phase: 'downloading', version, percent: null });
  }

  progress(percent: number): void {
    if (this.state.phase !== 'downloading') return;
    const rounded = Math.max(0, Math.min(100, Math.round(percent)));
    if (this.state.percent === rounded) return;
    this.set({ phase: 'downloading', version: this.state.version, percent: rounded });
  }

  downloaded(version: string): void {
    if (this.state.phase === 'installing') return;
    if (this.state.phase === 'ready' && this.state.version === version) return;
    this.set({ phase: 'ready', version });
    this.options.onDownloaded(version);
  }

  /** An updater error. A check failure keeps the state; a failed install returns to ready. */
  failed(message: string): void {
    if (this.state.phase === 'installing') {
      this.set({ phase: 'ready', version: this.state.version });
      this.options.onError(message);
    } else if (this.state.phase === 'downloading') {
      this.set(IDLE_APP_UPDATE);
    }
  }

  /** Install the downloaded update and reopen the app. Returns whether it started. */
  installNow(): boolean {
    if (this.state.phase !== 'ready') return false;
    const version = this.state.version;
    this.set({ phase: 'installing', version });
    try {
      this.options.install();
      return true;
    } catch (error) {
      this.set({ phase: 'ready', version });
      this.options.onError(error instanceof Error ? error.message : String(error));
      return false;
    }
  }

  private set(next: AppUpdateState): void {
    this.state = next;
    this.options.onChange(next);
  }
}
