// The daemons this app knows, and the one viewer session it holds for each.
//
// One owner decides "which daemon, at which address, with which session":
// this class. The proxy asks it for every request, and reports back when the
// daemon refuses the session or stops answering, so a restarted local daemon
// (new port, new viewer code) is found again in one place.

import { cookiesFrom, DaemonError, discoverLocal, NotInstalledError, signIn, type Fetch, type MjCommand } from './daemon.ts';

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
  name: string;
  origin: string;
  local: boolean;
}

export interface ConnectionState {
  connections: ConnectionView[];
  activeId: string | null;
  error: string | null;
  /** The error is that Mjolnir is not installed here, which the app offers to fix. */
  notInstalled: boolean;
}

export interface Target {
  origin: string;
  cookie: string | null;
}

export const LOCAL_ID = 'local';

export interface ConnectionsOptions {
  fetch: Fetch;
  /** Resolves the local `mj`, or rejects with a DaemonError when none is installed. */
  findLocal: () => Promise<MjCommand>;
  env: NodeJS.ProcessEnv;
  load: () => Promise<Persisted>;
  save: (state: Persisted) => Promise<void>;
}

export class Connections {
  private readonly options: ConnectionsOptions;
  private activeId: string | null = null;
  private remotes: StoredConnection[] = [];
  private local: Target | null = null;
  private localError: string | null = null;
  private localMissing = false;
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
    this.activeId = persisted.activeId;
    if (this.activeId !== LOCAL_ID && !this.remotes.some(remote => remote.id === this.activeId)) {
      this.activeId = LOCAL_ID;
    }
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
    };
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

  /**
   * Find the local daemon again and sign in to it. Concurrent callers share
   * one attempt. Never rejects: a failure is kept for the window to show.
   */
  refreshLocal(): Promise<void> {
    if (!this.discovering) {
      this.discovering = (async () => {
        try {
          const command = await this.options.findLocal();
          const daemon = await discoverLocal(command, this.options.env);
          const cookie = await signIn(this.options.fetch, daemon.origin, daemon.viewerCode);
          this.local = { origin: daemon.origin, cookie };
          this.localError = null;
          this.localMissing = false;
        } catch (error) {
          this.local = null;
          this.localMissing = error instanceof NotInstalledError;
          this.localError = error instanceof DaemonError ? error.message : `Could not reach the local daemon: ${String(error)}`;
        } finally {
          this.discovering = null;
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

  /** Add a remote daemon after checking that a Mjolnir viewer answers there. Resolves with the problem, or null. */
  async add(input: { name: string; url: string }): Promise<string | null> {
    let origin: string;
    try {
      const url = new URL(/^https?:\/\//i.test(input.url) ? input.url : `https://${input.url}`);
      origin = url.origin;
    } catch {
      return 'That is not a valid address. Use the form https://host:port.';
    }
    try {
      const response = await this.options.fetch(`${origin}/auth/session`);
      const body = (await response.json().catch(() => null)) as { signed_in?: unknown } | null;
      if (!response.ok || typeof body?.signed_in !== 'boolean') {
        return `${origin} answered, but not as a Mjolnir daemon (HTTP ${response.status}).`;
      }
    } catch (error) {
      return `Could not reach ${origin}: ${error instanceof Error ? error.message : String(error)}`;
    }
    const id = `remote-${Date.now().toString(36)}`;
    this.remotes.push({ id, name: input.name || new URL(origin).hostname, origin, cookie: null });
    await this.persist();
    return null;
  }

  async remove(id: string): Promise<void> {
    this.remotes = this.remotes.filter(remote => remote.id !== id);
    if (this.activeId === id) {
      this.activeId = LOCAL_ID;
      await this.refreshLocal();
    }
    await this.persist();
  }

  private persist(): Promise<void> {
    return this.options.save({ activeId: this.activeId, remotes: this.remotes });
  }
}
