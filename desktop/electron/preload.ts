// The only surface the renderer has onto the main process. It carries no
// daemon address, cookie or file access: connection facts are names and
// origins, and every action is a named request the main process validates.

import { contextBridge, ipcRenderer } from 'electron';
import type { DesktopPrefs } from './prefs.ts';
import type { DesktopNotification, NotificationAction } from './notifications.ts';
import type { SystemAttention } from './attentionContext.ts';
import type { ShortcutStatus } from './shortcuts.ts';
import type { AppUpdateState } from './appUpdate.ts';

function listen<T>(channel: string, handler: (value: T) => void): () => void {
  const listener = (_event: unknown, value: T) => handler(value);
  ipcRenderer.on(channel, listener);
  return () => ipcRenderer.removeListener(channel, listener);
}

contextBridge.exposeInMainWorld('mjDesktop', {
  platform: process.platform,
  setTheme: (theme: 'dark' | 'light') => ipcRenderer.send('mj:theme', theme),
  getDesktopPrefs: () => ipcRenderer.invoke('mj:prefs-get'),
  setDesktopPrefs: (patch: Partial<DesktopPrefs>) => ipcRenderer.invoke('mj:prefs-set', patch),
  onDesktopPrefs: (listener: (prefs: DesktopPrefs) => void) => listen('mj:prefs-changed', listener),
  onResume: (listener: () => void) => listen('mj:resume', listener),
  onScreenLock: (listener: (lockId: string | null) => void) => listen('mj:screen-lock', listener),
  appVersion: ipcRenderer.sendSync('mj:version') as string,
  stateNow: () => ipcRenderer.invoke('mj:state-now'),
  onConnectionState: (handler: (state: unknown) => void) => listen('mj:connection-state', handler),
  select: (id: string) => ipcRenderer.invoke('mj:select', id),
  connectRemote: (input: { name: string; url: string; token: string }) => ipcRenderer.invoke('mj:connect-remote', input),
  cancelConnect: (token: string) => ipcRenderer.send('mj:cancel-connect', token),
  remove: (id: string) => ipcRenderer.invoke('mj:remove', id),
  retryLocal: () => ipcRenderer.invoke('mj:retry-local'),
  install: () => ipcRenderer.invoke('mj:install'),
  onInstallOutput: (handler: (line: string) => void) => listen('mj:install-output', handler),
  openExternal: (url: string) => ipcRenderer.invoke('mj:open-external', url),
  getAttentionContext: () => ipcRenderer.invoke('mj:attention-context'),
  setSystemAttention: (input: SystemAttention) => ipcRenderer.send('mj:system-attention', input),
  notify: (input: DesktopNotification) => ipcRenderer.send('mj:notify', input),
  onNotificationAction: (listener: (event: NotificationAction) => void) => listen('mj:notification-action', listener),
  notificationActionError: (context: NotificationAction['context'], text: string) => ipcRenderer.send('mj:notification-action-error', { context, text }),
  getShortcutStatus: () => ipcRenderer.invoke('mj:shortcut-status'),
  onShortcutStatus: (listener: (status: ShortcutStatus) => void) => listen('mj:shortcut-status', listener),
  onOpenSession: (handler: (sessionId: string) => void) => listen('mj:open-session', handler),
  onOpenPriority: (handler: (target: { tab?: 'activity' | 'notifications' | null; decisionId?: string | null }) => void) => listen('mj:open-priority', handler),
  takePendingTarget: () => ipcRenderer.invoke('mj:take-pending-target'),
  onCommand: (handler: (command: string) => void) => listen('mj:command', handler),
  setTerminalFocus: (focused: boolean) => ipcRenderer.send('mj:terminal-focus', focused),
  setLanguage: (language: string) => ipcRenderer.send('mj:language', language),
  appUpdate: () => ipcRenderer.invoke('mj:app-update'),
  onAppUpdate: (handler: (state: AppUpdateState) => void) => listen('mj:app-update', handler),
  restartToUpdate: () => ipcRenderer.send('mj:restart-to-update'),
  onNotice: (handler: (notice: unknown) => void) => listen('mj:notice', handler),
});
