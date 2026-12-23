// What the Electron preload script exposes to the renderer. In a plain
// browser (`npm run dev`) there is no bridge and the app runs without it.

import { t } from '@/l10n';
import type { DesktopPrefs } from '../../electron/prefs';
import type { AttentionContext, DesktopNotification, NotificationAction } from '../../electron/notifications';
import type { SystemAttention } from '../../electron/attentionContext';
import type { ShortcutStatus } from '../../electron/shortcuts';
import type { AppUpdateState } from '../../electron/appUpdate';
import type { AddResult } from '../../electron/connections';
export type { AttentionContext, NotificationIntent } from '../../electron/notifications';
export type { DesktopNotification, NotificationAction, SystemAttention };
export type { ShortcutStatus } from '../../electron/shortcuts';
export type { AppUpdateState } from '../../electron/appUpdate';

export type { DesktopPrefs } from '../../electron/prefs';

export interface Connection {
  id: string;
  /** The name the person gave a remote daemon; draw a connection's name with `connectionName`. */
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
  /** The error is that Mjolnir on this computer is older than this app. */
  outdated: boolean;
  /** Where finding the local daemon has got to, while it is under way. */
  progress: ConnectionProgress | null;
}

export interface ConnectionProgress {
  /** finding: looking for `mj`. updating: `mj` is being brought to this app's release. daemon: `mj` is starting the daemon, or waiting for one to serve. signing-in: the daemon serves. */
  step: 'finding' | 'updating' | 'daemon' | 'signing-in';
  /** The last thing `mj` reported during the step, if anything. */
  detail: string | null;
  /** When this attempt began, in milliseconds since the epoch. */
  since: number;
}

export interface OpenPriorityTarget {
  tab?: 'activity' | 'notifications' | null;
  decisionId?: string | null;
}

export type PendingTarget =
  | { kind: 'session'; sessionId: string }
  | { kind: 'priority'; tab: 'activity' | 'notifications' | null; decisionId: string | null };

export interface DesktopBridge {
  setTheme(theme: 'dark' | 'light'): void;
  getDesktopPrefs(): Promise<DesktopPrefs>;
  setDesktopPrefs(patch: Partial<DesktopPrefs>): Promise<DesktopPrefs>;
  onDesktopPrefs(listener: (prefs: DesktopPrefs) => void): () => void;
  onResume(listener: () => void): () => void;
  onScreenLock(listener: (lockId: string | null) => void): () => void;
  platform: 'darwin' | 'win32' | 'linux';
  appVersion: string;
  /** The connection state once any discovery in flight has finished. */
  state(): Promise<ConnectionState>;
  /** The connection state now, mid-discovery included. */
  stateNow(): Promise<ConnectionState>;
  /** Called with the connection state whenever it changes. */
  onConnectionState(handler: (state: ConnectionState) => void): () => void;
  /** Connect to another daemon; the window reloads against it. */
  select(id: string): Promise<void>;
  /** Resolves with what went wrong, or null when the daemon answered. */
  /** Check the address, save it and switch the window to it; a newer add, a selection or `cancelAdd` abandons it. */
  add(input: { name: string; url: string }): Promise<AddResult>;
  cancelAdd(): Promise<void>;
  remove(id: string): Promise<void>;
  /** Look for the local daemon again, starting it if needed. */
  retryLocal(): Promise<void>;
  /** Install Mjolnir with the project's installer. Resolves with what went wrong, or null; on success the window reloads connected. */
  install(): Promise<string | null>;
  onInstallOutput(handler: (line: string) => void): () => void;
  openExternal(url: string): Promise<void>;
  getAttentionContext(): Promise<AttentionContext | null>;
  setSystemAttention(input: SystemAttention): void;
  notify(input: DesktopNotification): void;
  onNotificationAction(listener: (event: NotificationAction) => void): () => void;
  notificationActionError(context: AttentionContext, text: string): void;
  getShortcutStatus(): Promise<ShortcutStatus>;
  onShortcutStatus(listener: (status: ShortcutStatus) => void): () => void;
  onOpenSession(handler: (sessionId: string) => void): () => void;
  onOpenPriority(handler: (target: OpenPriorityTarget) => void): () => void;
  /** Claim a deep link or notification target queued while the renderer was starting, and mark it ready for live ones. */
  takePendingTarget(): Promise<PendingTarget | null>;
  onCommand(handler: (command: string) => void): () => void;
  /**
   * The terminal has the keyboard, or gave it up. While it has it on Linux
   * and Windows, the application menu's shortcuts are the shell's keys: Ctrl+D
   * ends input and Ctrl+B is tmux's prefix, not "toggle the changes panel" or
   * the sidebar.
   */
  setTerminalFocus(focused: boolean): void;
  /**
   * The language the window shows now (`activeLanguage()`), so the main
   * process draws its menus, and the messages it sends, in it too.
   */
  setLanguage(language: string): void;
  /** The downloaded update of this app: downloading, ready to install, installing, or none. */
  appUpdate(): Promise<AppUpdateState>;
  onAppUpdate(handler: (state: AppUpdateState) => void): () => void;
  /** Quit, install the downloaded version and open the app again. Sessions keep running in the daemon. */
  restartToUpdate(): void;
  /** Something the main process tells the person once, such as an update of Mjolnir on this computer. */
  onNotice(handler: (notice: { kind: 'info' | 'error'; text: string }) => void): () => void;
}

declare global {
  interface Window {
    mjDesktop?: DesktopBridge;
  }
}

const desktop = window.mjDesktop;
let documentContext: Promise<AttentionContext | null> | undefined;
/** A document keeps its first context, even if selection changes before it reloads. */
export const bridge: DesktopBridge | undefined = desktop ? {
  ...desktop,
  getAttentionContext: () => documentContext ??= desktop.getAttentionContext(),
} : undefined;
export const isMac = (bridge?.platform ?? (navigator.platform.toLowerCase().includes('mac') ? 'darwin' : 'linux')) === 'darwin';
export const MOD = isMac ? '⌘' : 'Ctrl';

/** What the person calls a connection: the name they gave a remote one, and "This computer" in the window's language. */
export function connectionName(connection: Connection): string {
  return connection.local ? t('This computer') : connection.name;
}
