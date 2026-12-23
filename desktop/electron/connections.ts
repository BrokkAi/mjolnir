// The daemons this app knows, and the one viewer session it holds for each.
//
// One owner decides "which daemon, at which address, with which session":
// this class. The proxy asks it for every request, and reports back when the
// daemon refuses the session or stops answering, so a restarted local daemon
// (on a new port, perhaps refusing the old session) is found again in one
// place.

import { LOCAL_ID } from '../src/app/connectionState.ts';
import { randomUUID } from 'node:crypto';
import { cookiesFrom, DaemonError, discoverLocal, NotInstalledError, OutdatedError, signInLocal, type Fetch, type MjCommand, type Probe } from './daemon.ts';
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

export type LocalStatus =
  | { status: 'idle' }
  | { status: 'discovering'; progress: ConnectionProgress }
  | { status: 'ready'; origin: string }
  | { status: 'unavailable'; reason: 'not-installed' | 'outdated' | 'failed'; message: string };

export interface ConnectionState {
  revision: number;
  loaded: boolean;
  connections: ConnectionView[];
  selectedId: string | null;
  activeId: string | null;
  local: LocalStatus;
}

export interface Target {
  origin: string;
  cookie: string | null;
}

export { LOCAL_ID };

export type ConnectRemoteResult =
  | { status: 'connected'; id: string; name: string }
  | { status: 'cancelled' }
  | { status: 'error'; error: string };

export interface ConnectionsOptions {
  fetch: Fetch;
  /** Finds the address that answers for a remote being added. */
  probe: Probe;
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

/** Whether `body` is what a daemon answers to GET /auth/session. */
function isSessionStatus(body: string): boolean {
  try {
    return typeof (JSON.parse(body) as { signed_in?: unknown } | null)?.signed_in === 'boolean';
  } catch {
    return false;
  }
}

export class Connections {
  private readonly options: ConnectionsOptions;
  private selection: { id: string | null } = { id: null };
  private get activeId(): string | null { return this.selection.id; }

  /** The selection cannot become current again after switching away and back. */
  selectionScope(): () => boolean {
    const selected = this.selection;
    return () => this.selection === selected;
  }
  private remotes: StoredConnection[] = [];
  private local: Target | null = null;
  private revision = 0;
  private persistedReady = false;
  private localStatus: LocalStatus = { status: 'idle' };
  private pendingConnect: { token: string; abort: AbortController } | null = null;
  /** The discovery in flight, shared by every caller that needs it. */
  private discovering: Promise<void> | null = null;
  private loading: Promise<void> | null = null;
  private started: Promise<void> | null = null;

  constructor(options: ConnectionsOptions) {
    this.options = options;
  }

  private emit(): void {
    this.revision++;
    this.options.onChange?.();
  }

  private ensureLoaded(): Promise<void> {
    this.loading ??= this.options.load().then(persisted => {
      this.remotes = persisted.remotes;
      if (this.activeId === null) {
        const id = this.remotes.some(remote => remote.id === persisted.activeId) ? persisted.activeId : LOCAL_ID;
        this.selection = { id };
      }
      this.persistedReady = true;
      this.emit();
    });
    return this.loading;
  }

  /** Load what was saved and connect. Safe to call more than once. */
  start(): Promise<void> {
    this.started ??= this.ensureLoaded().then(() => {
      if (this.activeId === LOCAL_ID) return this.refreshLocal();
    });
    return this.started;
  }

  async settled(): Promise<void> {
    await this.ensureLoaded();
    while (this.activeId === LOCAL_ID && this.discovering) await this.discovering;
  }

  state(): ConnectionState {
    const connections: ConnectionView[] = [];
    if (this.local) connections.push({ id: LOCAL_ID, name: 'This computer', origin: this.local.origin, local: true });
    for (const remote of this.remotes) connections.push({ id: remote.id, name: remote.name, origin: remote.origin, local: false });
    return {
      revision: this.revision,
      loaded: this.persistedReady,
      connections,
      selectedId: this.activeId,
      activeId: this.activeId === LOCAL_ID && !this.local ? null : this.activeId,
      local: this.localStatus,
    };
  }

  private report(progress: ConnectionProgress): void {
    this.localStatus = { status: 'discovering', progress };
    this.emit();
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
          this.localStatus = { status: 'ready', origin: daemon.origin };
        } catch (error) {
          this.local = null;
          const reason = error instanceof NotInstalledError ? 'not-installed' : error instanceof OutdatedError ? 'outdated' : 'failed';
          const message = error instanceof DaemonError ? error.message : tf('Could not reach the local daemon: %s', String(error));
          this.localStatus = { status: 'unavailable', reason, message };
        } finally {
          this.discovering = null;
          this.emit();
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

  async select(id: string, onCommit?: () => void): Promise<boolean> {
    await this.ensureLoaded();
    if (id !== LOCAL_ID && !this.remotes.some(remote => remote.id === id)) return false;
    this.cancelConnect();
    this.selection = { id };
    const scope = this.selectionScope();
    // Arm local discovery synchronously before `onCommit` reloads the window
    // so the fresh document sees `discovering` and waits in `settled()`.
    const alreadyDiscovering = this.discovering !== null;
    const discovery = id === LOCAL_ID ? this.refreshLocal() : null;
    onCommit?.();
    if (!discovery || alreadyDiscovering) this.emit();
    await this.persist();
    if (discovery) await discovery;
    return scope();
  }

  cancelConnect(token?: string): void {
    const pending = this.pendingConnect;
    if (!pending || (token !== undefined && pending.token !== token)) return;
    this.pendingConnect = null;
    pending.abort.abort();
  }

  async connectRemote(
    input: { name: string; url: string; token: string },
    onCommit?: (id: string) => void,
  ): Promise<ConnectRemoteResult> {
    this.cancelConnect();
    const failure = (error: string): ConnectRemoteResult => ({ status: 'error', error });
    const cancelled: ConnectRemoteResult = { status: 'cancelled' };
    let origin: string;
    try {
      const address = input.url.trim();
      const url = new URL(/^[a-z][a-z\d+.-]*:\/\//i.test(address) ? address : `https://${address}`);
      if (url.protocol !== 'https:' && url.protocol !== 'http:') throw new Error();
      origin = url.origin;
    } catch {
      return failure(t('That is not a valid address. Use the form https://host:port.'));
    }

    const attempt = { token: input.token, abort: new AbortController() };
    this.pendingConnect = attempt;
    await this.ensureLoaded();
    if (this.pendingConnect !== attempt) return cancelled;
    const notDaemon = (next: string): string => tf('%s redirects to %s, which is not the address of a Mjolnir daemon.', origin, next.split(/[?#]/, 1)[0]);
    // Requests go to the saved origin and never follow a redirect, so what is
    // saved is the origin that answered. An address entered as https is not
    // exchanged for one that is not encrypted.
    const checkRedirect = (next: string): void => {
      const to = new URL(next);
      if (to.protocol === 'https:') return;
      if (to.protocol !== 'http:') throw new DaemonError(notDaemon(next));
      if (origin.startsWith('https:')) {
        throw new DaemonError(tf('%s redirects to %s, which is not encrypted. To connect without encryption, enter that address.', origin, to.origin));
      }
    };
    let answer: Awaited<ReturnType<Probe>>;
    try {
      answer = await this.options.probe(`${origin}/auth/session`, { signal: attempt.abort.signal, checkRedirect });
    } catch (error) {
      if (this.pendingConnect !== attempt) return cancelled;
      this.pendingConnect = null;
      if (error instanceof DaemonError) return failure(error.message);
      return failure(tf('Could not reach %s: %s', origin, error instanceof Error ? error.message : String(error)));
    }
    if (this.pendingConnect !== attempt) return cancelled;
    this.pendingConnect = null;
    const answered = new URL(answer.url).origin;
    if (answer.url !== `${answered}/auth/session`) return failure(notDaemon(answer.url));
    origin = answered;
    if (answer.status !== 200 || !isSessionStatus(answer.body)) {
      return failure(tf('%s answered, but not as a Mjolnir daemon (HTTP %d).', origin, answer.status));
    }

    // Commit in one turn. The host starts reloading inside `onCommit` before
    // disk persistence awaits, so there is no post-commit window where the old
    // form looks cancellable or a replacement document can be reloaded late.
    let remote = this.remotes.find(item => item.origin === origin);
    if (!remote) {
      remote = { id: `remote-${randomUUID()}`, name: input.name.trim() || new URL(origin).hostname, origin, cookie: null };
      this.remotes.push(remote);
    }
    this.selection = { id: remote.id };
    onCommit?.(remote.id);
    this.emit();
    await this.persist();
    return { status: 'connected', id: remote.id, name: remote.name };
  }

  async remove(id: string, onDeactivate?: () => void): Promise<boolean> {
    await this.ensureLoaded();
    if (!this.remotes.some(remote => remote.id === id)) return false;
    const wasActive = this.activeId === id;
    this.remotes = this.remotes.filter(remote => remote.id !== id);
    const alreadyDiscovering = this.discovering !== null;
    let discovery: Promise<void> | null = null;
    if (wasActive) {
      this.cancelConnect();
      this.selection = { id: LOCAL_ID };
      discovery = this.refreshLocal();
      onDeactivate?.();
    }
    const scope = this.selectionScope();
    if (!discovery || alreadyDiscovering) this.emit();
    await this.persist();
    if (discovery) await discovery;
    return wasActive && scope();
  }

  /** The save in progress, if any; the next one waits for it. */
  private saving: Promise<void> = Promise.resolve();
  private pendingSaves = 0;

  hasPendingSave(): boolean {
    return this.pendingSaves > 0;
  }

  flush(): Promise<void> {
    return this.saving;
  }

  /**
   * Save the connections. Saves run one at a time, each writing the state as
   * it is when it starts, so overlapping changes never interleave their writes
   * and the last write holds the latest state.
   */
  private persist(): Promise<void> {
    this.pendingSaves++;
    const next = this.saving.then(() => this.write()).finally(() => {
      this.pendingSaves--;
    });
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
