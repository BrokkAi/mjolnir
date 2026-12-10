// What the Electron preload script exposes to the renderer. In a plain
// browser (`npm run dev`) there is no bridge and the app runs without it.

export interface Connection {
  id: string;
  /** What the person calls it: "This computer" or the name they gave. */
  name: string;
  /** The daemon's web address, for opening the browser viewer. */
  origin: string;
  local: boolean;
}

export interface ConnectionState {
  connections: Connection[];
  activeId: string | null;
  /** Why no daemon is connected, when none is. */
  error: string | null;
  /** The error is that Mjolnir is not installed on this computer. */
  notInstalled: boolean;
}

export interface DesktopBridge {
  platform: 'darwin' | 'win32' | 'linux';
  appVersion: string;
  state(): Promise<ConnectionState>;
  /** Connect to another daemon; the window reloads against it. */
  select(id: string): Promise<void>;
  /** Resolves with what went wrong, or null when the daemon answered. */
  add(input: { name: string; url: string }): Promise<string | null>;
  remove(id: string): Promise<void>;
  /** Look for the local daemon again, starting it if needed. */
  retryLocal(): Promise<void>;
  /** Install Mjolnir with the project's installer. Resolves with what went wrong, or null; on success the window reloads connected. */
  install(): Promise<string | null>;
  onInstallOutput(handler: (line: string) => void): () => void;
  openExternal(url: string): Promise<void>;
  setAttention(count: number): void;
  notify(input: { title: string; body: string; sessionId: string }): void;
  onOpenSession(handler: (sessionId: string) => void): () => void;
  onCommand(handler: (command: string) => void): () => void;
  /**
   * The terminal has the keyboard, or gave it up. While it has it on Linux
   * and Windows, the application menu's shortcuts are the shell's keys: Ctrl+D
   * ends input and Ctrl+B is tmux's prefix, not "toggle the changes panel" or
   * the sidebar.
   */
  setTerminalFocus(focused: boolean): void;
}

declare global {
  interface Window {
    mjDesktop?: DesktopBridge;
  }
}

export const bridge: DesktopBridge | undefined = window.mjDesktop;
export const isMac = (bridge?.platform ?? (navigator.platform.toLowerCase().includes('mac') ? 'darwin' : 'linux')) === 'darwin';
export const MOD = isMac ? '⌘' : 'Ctrl';
