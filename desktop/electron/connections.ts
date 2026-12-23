// The daemons this app knows, and the one viewer session it holds for each.
//
// One owner decides "which daemon, at which address, with which session":
// this class. The proxy asks it for every request, and reports back when the
// daemon refuses the session or stops answering, so a restarted local daemon
// (on a new port, perhaps refusing the old session) is found again in one
// place.

import { randomUUID } from 'node:crypto';
import { cookiesFrom, DaemonError, discoverLocal, NotInstalledError, OutdatedError, signInLocal, type Fetch, type MjCommand } from './daemon.ts';
import { t, tf } from './l10n.ts';

export interface StoredConnection {
  id: string;
  name: string;
  origin: string;
  /** The viewer session cookie, or null until the person signs in. */
  cookie: string | null;
}

export interface Persisted {
  activeId: string | null;
  remotes: StoredConnection[];
}

export interface ConnectionView {
  id: string;
  /** The name the person gave a remote daemon. The window names the local one itself, in the language it shows. */
  name: string;
  origin: string;
  local: boolean;
}

/** Where finding the local daemon has got to, while it is under way. */
export interface ConnectionProgress {
  /** finding: looking for `mj`. updating: `mj` is being brought to this app's release. daemon: `mj` is starting the daemon, or waiting for one to serve. signing-in: the daemon serves. */
  step: 'finding' | 'updating' | 'daemon' | 'signing-in';
  /** The last thing `mj` reported during the step, if anything. */
  detail: string | null;
  /** When this attempt began, in milliseconds since the epoch. */
  since: number;
}

export interface ConnectionState {
  connections: ConnectionView[];
  activeId: string | null;
  error: string | null;
  /** The error is that Mjolnir is not installed here, which the app offers to fix. */
  notInstalled: boolean;
  /** The error is that Mjolnir here is older than this app, which installing fixes too. */
  outdated: boolean;
  /** Set while the local daemon is being found. */
  progress: ConnectionProgress | null;
}

export interface Target {
  origin: string;
  cookie: string | null;
}

export const LOCAL_ID = 'local';

/** What adding a remote daemon came to: the new connection, or why there is none. */
export type AddResult = { id: string; name: string } | { error: string };

export interface ConnectionsOptions {
  fetch: Fetch;
  /** Resolves the local `mj`, or rejects with a DaemonError when none is installed. */
  findLocal: () => Promise<MjCommand>;
  /** Told the `mj` that was found before it is asked for the daemon, which it may replace with another build until it resolves. `onProgress` is shown. */
  beforeDaemon?: (command: MjCommand, onProgress: (line: string) => void) => Promise<void>;
  env: NodeJS.ProcessEnv;
  load: () => Promise<Persisted>;
  save: (state: Persisted) => Promise<void>;
  /** Saving failed; live connection changes still take effect. */
  onSaveError?: (error: unknown) => void;
  /** Told whenever what state() answers may have changed. */
  onChange?: () => void;
}

export class Connections {
  private readonly options: ConnectionsOptions;
  private selection: { id: string | null } = { id: null };
  private get activeId(): string | null { return this.selection.id; }
  private set activeId(id: string | null) {
    if (id !== this.selection.id) this.selection = { id };
  }

  /** The selection cannot become current again after switching away and back. */
  selectionScope(): () => boolean {
    const selected = this.selection;
    return () => this.selection === selected;
  }
  private remotes: StoredConnection[] = [];
  private local: Target | null = null;
  private localError: string | null = null;
  private localMissing = false;
  private localOutdated = false;
  private progress: ConnectionProgress | null = null;
  /** The discovery in flight, shared by every caller that needs it. */
  private discovering: Promise<void> | null = null;
  private started: Promise<void> | null = null;

  constructor(options: ConnectionsOptions) {
    this.options = options;
  }

  /** Load what was saved and connect. Safe to call more than once. */
  start(): Promise<void> {
    this.started ??= this.load();
    return this.started;
  }

  /**
   * Resolves once the saved connections are loaded and no discovery is in
   * flight. Every reader waits here first, so a window that opens while the
   * daemon is still being found sees the answer, not the gap before it.
   */
  async settled(): Promise<void> {
    await this.start();
    while (this.discovering) await this.discovering;
  }

  private async load(): Promise<void> {
    const persisted = await this.options.load();
    this.remotes = persisted.remotes;
    this.activeId = persisted.activeId === LOCAL_ID || this.remotes.some(remote => remote.id === persisted.activeId)
      ? persisted.activeId : LOCAL_ID;
    // A window that asked before the saved connections were read learns
    // which daemon it is waiting for.
    this.options.onChange?.();
    if (this.activeId === LOCAL_ID) await this.refreshLocal();
  }

  state(): ConnectionState {
    const connections: ConnectionView[] = [];
    if (this.local) connections.push({ id: LOCAL_ID, name: 'This computer', origin: this.local.origin, local: true });
    for (const remote of this.remotes) connections.push({ id: remote.id, name: remote.name, origin: remote.origin, local: false });
    return {
      connections,
      activeId: this.activeId === LOCAL_ID && !this.local ? null : this.activeId,
      error: this.activeId === LOCAL_ID ? this.localError : null,
      notInstalled: this.activeId === LOCAL_ID && this.localMissing,
      outdated: this.activeId === LOCAL_ID && this.localOutdated,
      progress: this.activeId === LOCAL_ID ? this.progress : null,
    };
  }

  private report(progress: ConnectionProgress | null): void {
    this.progress = progress;
    this.options.onChange?.();
  }

  /** Where the next request goes, or null when no daemon is connected. */
  target(): Target | null {
    if (this.activeId === LOCAL_ID) return this.local;
    const remote = this.remotes.find(item => item.id === this.activeId);
    return remote ? { origin: remote.origin, cookie: remote.cookie } : null;
  }

  get activeIsLocal(): boolean {
    return this.activeId === LOCAL_ID;
  }

  /** A configured destination, including the local daemon while it is unreachable. */
  destination(id: string): { name: string; local: boolean } | null {
    if (id === LOCAL_ID) return { name: 'This computer', local: true };
    const remote = this.remotes.find(item => item.id === id);
    return remote ? { name: remote.name, local: false } : null;
  }

  /** The selected connection, including a local daemon still being discovered. */
  get selectedId(): string | null {
    return this.activeId;
  }

  /**
   * Find the local daemon again and sign in to it. Concurrent callers share
   * one attempt. Never rejects: a failure is kept for the window to show.
   */
  refreshLocal(): Promise<void> {
    if (!this.discovering) {
      this.discovering = (async () => {
        const since = Date.now();
        this.report({ step: 'finding', detail: null, since });
        try {
          const command = await this.options.findLocal();
          await this.options.beforeDaemon?.(command, line => this.report({ step: 'updating', detail: line, since }));
          this.report({ step: 'daemon', detail: null, since });
          const daemon = await discoverLocal(command, this.options.env, line => this.report({ step: 'daemon', detail: line, since }));
          this.report({ step: 'signing-in', detail: null, since });
          // The credential signs in once and is not kept: the session cookie
          // is what every later request carries.
          const cookie = await signInLocal(this.options.fetch, daemon);
          this.local = { origin: daemon.origin, cookie };
          this.localError = null;
          this.localMissing = false;
          this.localOutdated = false;
        } catch (error) {
          this.local = null;
          this.localMissing = error instanceof NotInstalledError;
          this.localOutdated = error instanceof OutdatedError;
          this.localError = error instanceof DaemonError ? error.message : tf('Could not reach the local daemon: %s', String(error));
        } finally {
          this.discovering = null;
          this.report(null);
        }
      })();
    }
    return this.discovering;
  }

  /** A response from the active daemon carried new session cookies (sign-in or renewal). */
  async noteCookies(origin: string, response: Response): Promise<void> {
    const cookie = cookiesFrom(response);
    if (!cookie) return;
    if (this.activeId === LOCAL_ID) {
      if (this.local?.origin === origin) this.local = { origin, cookie };
      return;
    }
    const remote = this.remotes.find(item => item.id === this.activeId);
    if (!remote || remote.origin !== origin || remote.cookie === cookie) return;
    remote.cookie = cookie;
    await this.persist();
  }

  async select(id: string): Promise<void> {
    if (id !== LOCAL_ID && !this.remotes.some(remote => remote.id === id)) return;
    this.activeId = id;
    await this.persist();
    if (id === LOCAL_ID) await this.refreshLocal();
  }

  /**
   * Add a remote daemon after checking that a Mjolnir viewer answers there.
   * It does not select it: only the person's choice changes the selection.
   */
  async add(input: { name: string; url: string }): Promise<AddResult> {
    let origin: string;
    try {
      const url = new URL(/^https?:\/\//i.test(input.url) ? input.url : `https://${input.url}`);
      origin = url.origin;
    } catch {
      return { error: t('That is not a valid address. Use the form https://host:port.') };
    }
    try {
      const response = await this.options.fetch(`${origin}/auth/session`);
      const body = (await response.json().catch(() => null)) as { signed_in?: unknown } | null;
      if (!response.ok || typeof body?.signed_in !== 'boolean') {
        return { error: tf('%s answered, but not as a Mjolnir daemon (HTTP %d).', origin, response.status) };
      }
    } catch (error) {
      return { error: tf('Could not reach %s: %s', origin, error instanceof Error ? error.message : String(error)) };
    }
    // One saved connection per address: adding it again, even while an
    // earlier add of it is still being checked, answers with the one saved.
    const existing = this.remotes.find(remote => remote.origin === origin);
    if (existing) return { id: existing.id, name: existing.name };
    // Unique even for two adds in the same millisecond, since each caller connects by it.
    const id = `remote-${randomUUID()}`;
    const name = input.name || new URL(origin).hostname;
    this.remotes.push({ id, name, origin, cookie: null });
    this.options.onChange?.();
    await this.persist();
    return { id, name };
  }

  async remove(id: string): Promise<void> {
    this.remotes = this.remotes.filter(remote => remote.id !== id);
    this.options.onChange?.();
    if (this.activeId === id) {
      this.activeId = LOCAL_ID;
      await this.refreshLocal();
    }
    await this.persist();
  }

  /** The save in progress, if any; the next one waits for it. */
  private saving: Promise<void> = Promise.resolve();

  /**
   * Save the connections. Saves run one at a time, each writing the state as
   * it is when it starts, so overlapping changes never interleave their writes
   * and the last write holds the latest state.
   */
  private persist(): Promise<void> {
    const next = this.saving.then(() => this.write());
    this.saving = next;
    return next;
  }

  /** Never rejects: a failure is reported, and the change stays live. */
  private async write(): Promise<void> {
    try {
      await this.options.save({ activeId: this.activeId, remotes: this.remotes });
    } catch (error) {
      try {
        if (this.options.onSaveError) this.options.onSaveError(error);
        else console.error('Could not save daemon connections:', error);
      } catch (reportError) {
        console.error('Could not report daemon connection save failure:', reportError);
      }
    }
  }
}
