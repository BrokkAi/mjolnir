// The Electron main process: one window, the app's own protocol, and the
// operating-system integration. Everything about sessions lives in the
// renderer and the daemon; this file owns only what a browser tab cannot do.

import { app, autoUpdater as nativeUpdater, BrowserWindow, clipboard, dialog, globalShortcut, ipcMain, Menu, nativeImage, nativeTheme, net, Notification, powerMonitor, protocol, safeStorage, screen, session, shell, systemPreferences, Tray, type MenuItemConstructorOptions, type MessageBoxOptions } from 'electron';
import { readFile, writeFile, mkdir } from 'node:fs/promises';
import { randomUUID } from 'node:crypto';
import { extname, join, normalize, sep } from 'node:path';
import { text } from 'node:stream/consumers';
import { autoUpdater } from 'electron-updater';
import { AppUpdateTracker, IDLE_APP_UPDATE } from './appUpdate.ts';
import { Connections, type ConnectRemoteResult, type Persisted, type StoredConnection } from './connections.ts';
import { findMj, installerDirectory, type Fetch, type Probe } from './daemon.ts';
import { parseDeepLink, validLinkId, type DeepLinkTarget } from './deeplink.ts';
import { installerEnvironment, installerFor, installMjolnir } from './installer.ts';
import { activeLanguage, setLanguage, t, tc, tf } from './l10n.ts';
import { forward, isDaemonPath } from './proxy.ts';
import { MjSync, type Notice } from './updates.ts';
import { DesktopPrefsStore } from './prefs.ts';
import { WindowStateStore, resolveInitialBounds, clampZoomLevel, windowAppearanceFor, ZOOM_STEP } from './windowState.ts';
import { buildContextMenuTemplate, isSafeHttpUrl } from './contextMenu.ts';
import { CrashRecoveryTracker } from './crashRecovery.ts';
import { HangRecovery } from './hangRecovery.ts';
import { actionScope, documentScope, stillOffered, AttentionContexts, type AttentionContext, type SystemAttention } from './attentionContext.ts';
import { PendingOpen } from './pendingOpen.ts';
import { probeLinuxTrayHost } from './linuxTray.ts';
import { shouldHideWindowOnClose, TrayController, type TrayTarget } from './tray.ts';
import { GlobalShortcutManager, type ShortcutStatus } from './shortcuts.ts';
import { NotificationManager, notificationTarget, type DesktopNotification } from './notifications.ts';
import { parseBadgePayload } from './badge.ts';

const SCHEME = 'mj';
const APP_ORIGIN = `${SCHEME}://app`;
const DEEP_LINK = 'mjolnir';
const APP_URL = APP_ORIGIN + '/';
const windowState = new WindowStateStore(join(app.getPath('userData'), 'window-state.json'));
const desktopPrefs = new DesktopPrefsStore(join(app.getPath('userData'), 'desktop-prefs.json'));
const crashRecovery = new CrashRecoveryTracker();
let quitting = false;
/** The open window's hang recovery; null while no window is open. */
let windowHang: HangRecovery | null = null;
let flushedBeforeQuit = false;
let skipUpdatePrompt = false;
let quitPromptOpen = false;
function beginQuit(): void {
  quitting = true;
  updateHangAskable();
  invalidateDocument();
}
/** Whether a hang question may be shown over the window now. */
function hangAskable(win: BrowserWindow): boolean {
  return !quitting && win.isVisible() && !win.isMinimized();
}
function updateHangAskable(): void {
  if (windowHang && window && !window.isDestroyed()) windowHang.setAskable(hangAskable(window));
}
// An update can fail before quitting. On success the native updater closes
// windows before app's before-quit event, so allow those closes here too.
nativeUpdater.on('before-quit-for-update', beginQuit);
app.on('before-quit', event => {
  if (!quitting && !skipUpdatePrompt && appUpdate?.readyVersion() != null) {
    event.preventDefault();
    void offerUpdateOnQuit();
    return;
  }
  beginQuit();
  if (flushedBeforeQuit || (!windowState.hasPendingWork() && !connections.hasPendingSave())) return;
  event.preventDefault();
  flushedBeforeQuit = true;
  let timer: ReturnType<typeof setTimeout> | undefined;
  void Promise.race([
    Promise.all([windowState.flush(), connections.flush()]),
    new Promise<void>(resolve => { timer = setTimeout(resolve, 1500); }),
  ]).finally(() => {
    if (timer) clearTimeout(timer);
    app.quit();
  });
});
const rendererRoot = join(__dirname, '..', 'dist');

// Must run before the app is ready. `standard` gives the scheme real origins
// and relative URLs; `secure` makes it a secure context; `stream` lets the
// daemon's event stream pass through as it arrives.
protocol.registerSchemesAsPrivileged([
  { scheme: SCHEME, privileges: { standard: true, secure: true, supportFetchAPI: true, stream: true } },
]);

/** `--instance <name>` selects an isolated Mjolnir instance, as it does for `mj`. */
function instanceArgument(): string[] {
  const at = process.argv.indexOf('--instance');
  const name = at >= 0 ? process.argv[at + 1] : undefined;
  return name ? ['--instance', name] : [];
}

// Requests to daemons go through Chromium's network stack, so system proxies
// and certificate stores apply. They must skip this app's own protocol.
const daemonFetch: Fetch = (url, init) => net.fetch(url, { ...init, bypassCustomProtocolHandlers: true });

const probeDaemon: Probe = async (url, { signal, checkRedirect }) => {
  signal.throwIfAborted();
  const request = net.request({ url, redirect: 'manual' });
  const abort = () => request.abort();
  try {
    return await new Promise((resolve, reject) => {
      signal.addEventListener('abort', abort);
      request.on('abort', () => reject(signal.reason));
      request.on('error', reject);
      request.on('redirect', (_status, _method, next) => {
        try {
          checkRedirect(next);
          url = next;
          request.followRedirect();
        } catch (error) {
          reject(error);
          request.abort();
        }
      });
      request.on('response', response => {
        text(response as unknown as NodeJS.ReadableStream).then(body => resolve({ url, status: response.statusCode, body }), reject);
      });
      request.end();
    });
  } finally {
    signal.removeEventListener('abort', abort);
  }
};

function connectionsFile(): string {
  return join(app.getPath('userData'), 'connections.json');
}

interface FileShape {
  activeId: string | null;
  remotes: (Omit<StoredConnection, 'cookie'> & { cookie: string | null; encrypted?: boolean })[];
}

/** Session cookies are stored encrypted with the operating system's key store when it has one. */
async function loadConnections(): Promise<Persisted> {
  let parsed: FileShape;
  try {
    parsed = JSON.parse(await readFile(connectionsFile(), 'utf8')) as FileShape;
  } catch {
    return { activeId: null, remotes: [] };
  }
  const remotes = (parsed.remotes ?? []).map(remote => {
    let cookie = remote.cookie;
    if (cookie && remote.encrypted) {
      try {
        cookie = safeStorage.decryptString(Buffer.from(cookie, 'base64'));
      } catch {
        cookie = null; // The key store changed; the person signs in again.
      }
    }
    return { id: remote.id, name: remote.name, origin: remote.origin, cookie };
  });
  return { activeId: parsed.activeId ?? null, remotes };
}

/**
 * The language the window showed last, kept so the next launch draws its
 * menus, and what it says before the window has loaded, in it. The window's
 * own copy (`mj-language` in its local storage) is out of this process's
 * reach, so this is the same choice under the same name in a file.
 */
function languageFile(): string {
  return join(app.getPath('userData'), 'mj-language');
}

async function loadLanguage(): Promise<void> {
  let saved: string;
  try {
    saved = await readFile(languageFile(), 'utf8');
  } catch {
    return; // Never saved: English until the window says.
  }
  setLanguage(saved.trim());
}

/** Saves run one after another, so the last language reported is the one kept. */
let languageSaved: Promise<void> = Promise.resolve();

function saveLanguage(language: string): void {
  languageSaved = languageSaved
    .then(async () => {
      await mkdir(app.getPath('userData'), { recursive: true });
      await writeFile(languageFile(), language);
    })
    .catch((error: unknown) => console.warn('Could not keep the interface language:', error));
}

async function saveConnections(state: Persisted): Promise<void> {
  const encrypt = safeStorage.isEncryptionAvailable();
  const file: FileShape = {
    activeId: state.activeId,
    remotes: state.remotes.map(remote => ({
      id: remote.id,
      name: remote.name,
      origin: remote.origin,
      // Without a key store the cookie is kept for this run only.
      cookie: remote.cookie && encrypt ? safeStorage.encryptString(remote.cookie).toString('base64') : null,
      encrypted: Boolean(remote.cookie && encrypt),
    })),
  };
  await mkdir(app.getPath('userData'), { recursive: true });
  await writeFile(connectionsFile(), JSON.stringify(file, null, 2), { mode: 0o600 });
}

const connections = new Connections({
  fetch: daemonFetch,
  probe: probeDaemon,
  findLocal: async () => ({ path: await findMj(process.env), prefix: instanceArgument() }),
  beforeDaemon: (command, onProgress) => mjSync.run(command, onProgress),
  env: process.env,
  load: loadConnections,
  save: saveConnections,
  onSaveError: error => reportSystemError(tf('Could not save daemon connections: %s', String(error))),
  // The window draws where finding the daemon has got to while it waits.
  onChange: () => send('mj:connection-state', connections.state()),
});

const CONTENT_TYPES: Record<string, string> = {
  '.html': 'text/html; charset=utf-8',
  '.js': 'text/javascript; charset=utf-8',
  '.css': 'text/css; charset=utf-8',
  '.json': 'application/json',
  '.svg': 'image/svg+xml',
  '.png': 'image/png',
  '.woff2': 'font/woff2',
  '.map': 'application/json',
};

// The same policy the daemon serves its viewer with: nothing inline, nothing
// from another origin. Daemon calls are same-origin because they go through
// this protocol. The one addition is that the window may frame its own pages,
// which is how it embeds the terminal.
const CONTENT_SECURITY_POLICY =
  "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self' data: blob:; font-src 'self'; " +
  "connect-src 'self'; media-src 'self' blob:; frame-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'";

// The terminal frame draws with xterm.js, which writes inline styles, so it
// is a document of its own with its own policy: the window, which renders
// transcripts and tool output, keeps the strict one. Inline styles can load
// nothing here either, since images and fonts are same-origin only.
const TERMINAL_DOCUMENT = 'terminal.html';
const LOGIN_TERMINAL_DOCUMENT = 'login-terminal.html';
const TERMINAL_CONTENT_SECURITY_POLICY =
  "default-src 'none'; script-src 'self'; style-src 'self' 'unsafe-inline'; font-src 'self'; " +
  "connect-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'self'";

async function serveRenderer(pathname: string): Promise<Response> {
  const relative = pathname === '/' ? 'index.html' : decodeURIComponent(pathname.slice(1));
  const file = normalize(join(rendererRoot, relative));
  if (file !== rendererRoot && !file.startsWith(rendererRoot + sep)) return new Response('Not found', { status: 404 });
  try {
    const body = await readFile(file);
    return new Response(new Uint8Array(body), {
      headers: {
        'content-type': CONTENT_TYPES[extname(file)] ?? 'application/octet-stream',
        'content-security-policy':
          relative === TERMINAL_DOCUMENT || relative === LOGIN_TERMINAL_DOCUMENT
            ? TERMINAL_CONTENT_SECURITY_POLICY
            : CONTENT_SECURITY_POLICY,
        'x-content-type-options': 'nosniff',
        // Hashed bundles never change; the page itself is read fresh.
        'cache-control': relative.startsWith('assets/') ? 'public, max-age=31536000, immutable' : 'no-store',
      },
    });
  } catch {
    return new Response('Not found', { status: 404 });
  }
}

function handleProtocol(request: Request): Promise<Response> {
  const url = new URL(request.url);
  if (url.host !== 'app') return Promise.resolve(new Response('Not found', { status: 404 }));
  // The viewer probes the daemon's root during upgrade handoff with HEAD.
  const daemonRequest = isDaemonPath(url.pathname) || (url.pathname === '/' && request.method === 'HEAD');
  if (daemonRequest) {
    const lockId = request.headers.get('x-mj-desktop-lock');
    const lock = screenLock;
    const epoch = request.headers.get('x-mj-desktop-action');
    const presence = request.method === 'PUT' && url.pathname === '/api/v1/operator/away';
    const lockCurrent = lockId === null ? undefined : () =>
      lock !== null && screenLock === lock && lock.id === lockId && lock.current() && desktopPrefs.get().afkOnLock;
    const additional = actionScope(attentionContexts, epoch, presence, lockCurrent);
    return forward(request, connections, daemonFetch, {
      current: documentScope(attentionContexts, documentActive, additional),
      notification: epoch !== null && !presence && lockId === null,
    });
  }
  return serveRenderer(url.pathname);
}

let window: BrowserWindow | null = null;
let ready = false;
let rendererReady = false;
let screenLock: { id: string; current: () => boolean } | null = null;

function invalidateScreenLock(): void {
  if (!screenLock) return;
  screenLock = null;
  if (rendererReady && window && !window.isDestroyed()) send('mj:screen-lock', null);
}

const pendingOpen = new PendingOpen();
let documentActive = false;
let selectionGeneration = 0;
let pendingCommand: string | null = null;
let notificationDialogOpen = false;
const attentionContexts = new AttentionContexts();
let tray: TrayController | null = null;
let notifications: NotificationManager | null = null;
let notificationsReady: Promise<NotificationManager | null> | null = null;
let shortcutStatus: ShortcutStatus = { priority: 'disabled', dictate: 'disabled' };
let shortcuts: GlobalShortcutManager | null = null;

function invalidateDocument(): void {
  connections.cancelConnect();
  invalidateScreenLock();
  rendererReady = false;
  documentActive = false;
  attentionContexts.invalidate();
  currentTrayState = null;
  tray?.clearState();
  if (process.platform !== 'win32') app.setBadgeCount(0);
  if (process.platform === 'win32' && window && !window.isDestroyed()) window.setOverlayIcon(null, '');
}

function invalidateSelection(): number {
  selectionGeneration++;
  pendingOpen.clear();
  invalidateDocument();
  return selectionGeneration;
}

function isPrimary(event: Electron.IpcMainEvent | Electron.IpcMainInvokeEvent): boolean {
  return !!window && !window.isDestroyed() && event.sender === window.webContents && event.senderFrame === window.webContents.mainFrame;
}

function showWindow(): void {
  if (!window) { if (ready) createWindow(); return; }
  if (window.isMinimized()) window.restore();
  window.show();
  window.focus();
}

function reloadWindow(): void {
  if (quitting || !window || window.isDestroyed()) return;
  invalidateDocument();
  window.webContents.reload();
}

async function changeSelection(id: string, target?: DeepLinkTarget): Promise<void> {
  if (quitting) return;
  await connections.select(id, () => {
    invalidateSelection();
    if (target) pendingOpen.set(target, id);
    if (!window) { if (ready) createWindow(); }
    else reloadWindow();
  });
}

function notificationNotice(text: string, kind: 'info' | 'error' = 'info'): void {
  showWindow();
  if (rendererReady) send('mj:notice', { kind, text });
  else if (window && !window.isDestroyed()) void dialog.showMessageBox(window, { type: kind, message: text });
}

async function openNotification(connectionId: string, target: DeepLinkTarget): Promise<void> {
  if (connections.selectedId === connectionId) { openTarget(target, connectionId); return; }
  const destination = connections.destination(connectionId);
  if (!destination) { notificationNotice(t('The daemon for this notification is no longer available.')); return; }
  if (notificationDialogOpen) return;
  notificationDialogOpen = true;
  const generation = selectionGeneration;
  const sameSelection = connections.selectionScope();
  showWindow();
  try {
    if (!window || window.isDestroyed()) return;
    const { response } = await dialog.showMessageBox(window, { type: 'question', message: tf('Switch to %s to open this notification?', destination.local ? t('This computer') : destination.name), buttons: [t('Switch'), t('Cancel')], defaultId: 0, cancelId: 1 });
    if (response !== 0 || generation !== selectionGeneration || !sameSelection()) return;
    if (!connections.destination(connectionId)) { notificationNotice(t('The daemon for this notification is no longer available.')); return; }
    await changeSelection(connectionId, target);
  } finally { notificationDialogOpen = false; }
}

function send(channel: string, value: unknown): void {
  window?.webContents.send(channel, value);
}

function command(name: string): () => void {
  return () => send('mj:command', name);
}

function deliverTarget(target: DeepLinkTarget): void {
  if (target.kind === 'session') send('mj:open-session', target.sessionId);
  else send('mj:open-priority', { tab: target.tab, decisionId: target.decisionId });
}

function openTarget(target: DeepLinkTarget, connectionId?: string): void {
  if (!window) {
    pendingOpen.set(target, connectionId);
    if (ready) createWindow();
    return;
  }
  if (window.isMinimized()) window.restore();
  window.show();
  window.focus();
  if (!rendererReady) {
    pendingOpen.set(target, connectionId);
    return;
  }
  deliverTarget(target);
}

/**
 * The application menu in the language the window shows. Electron names the
 * items of a role (Undo, Hide, Minimize…) in English whatever the language,
 * so every role item here carries its label, and the Edit and Window menus
 * are spelled out as Electron would build them.
 */
function buildMenu(): Menu {
  const mac = process.platform === 'darwin';
  const settings: MenuItemConstructorOptions = { label: t('Settings…'), accelerator: 'CmdOrCtrl+,', click: command('settings') };
  const quit: MenuItemConstructorOptions = { role: 'quit', label: mac ? tf('Quit %s', app.name) : process.platform === 'win32' ? t('Exit') : t('Quit') };
  const template: MenuItemConstructorOptions[] = [
    // The `appMenu` role has no place for Settings, so the menu is spelled out.
    ...(mac
      ? [{
          role: 'appMenu',
          submenu: [
            { role: 'about', label: tf('About %s', app.name) },
            { type: 'separator' },
            settings,
            { type: 'separator' },
            { role: 'services', label: t('Services') },
            { type: 'separator' },
            { role: 'hide', label: tf('Hide %s', app.name) },
            { role: 'hideOthers', label: t('Hide Others') },
            { role: 'unhide', label: t('Show All') },
            { type: 'separator' },
            quit,
          ],
        } as MenuItemConstructorOptions]
      : []),
    {
      label: tc('menu', 'File'),
      submenu: [
        { label: t('New Session'), accelerator: 'CmdOrCtrl+N', click: command('new-session') },
        { label: t('Resume Session…'), click: command('resume-session') },
        { type: 'separator' },
        { label: t('Go AFK'), accelerator: 'CmdOrCtrl+L', click: command('go-afk') },
        { type: 'separator' },
        // macOS keeps Settings in the application menu.
        ...(mac ? [] : [settings, { type: 'separator' } as MenuItemConstructorOptions]),
        { label: t('Open on Your Phone…'), click: command('phone') },
        { type: 'separator' },
        mac ? { role: 'close', label: t('Close Window') } : quit,
      ],
    },
    {
      role: 'editMenu',
      label: tc('menu', 'Edit'),
      submenu: [
        { role: 'undo', label: t('Undo') },
        { role: 'redo', label: t('Redo') },
        { type: 'separator' },
        { role: 'cut', label: t('Cut') },
        { role: 'copy', label: t('Copy') },
        { role: 'paste', label: t('Paste') },
        ...(mac
          ? ([
              { role: 'pasteAndMatchStyle', label: t('Paste and Match Style') },
              { role: 'delete', label: t('Delete') },
              { role: 'selectAll', label: t('Select All') },
              { type: 'separator' },
              {
                label: t('Speech'),
                submenu: [
                  { role: 'startSpeaking', label: t('Start Speaking') },
                  { role: 'stopSpeaking', label: t('Stop Speaking') },
                ],
              },
            ] as MenuItemConstructorOptions[])
          : ([{ role: 'delete', label: t('Delete') }, { type: 'separator' }, { role: 'selectAll', label: t('Select All') }] as MenuItemConstructorOptions[])),
        { type: 'separator' },
        { label: t('Find…'), accelerator: 'CmdOrCtrl+F', registerAccelerator: false, click: command('find') },
      ],
    },
    {
      label: tc('menu', 'View'),
      submenu: [
        { label: t('Command Palette…'), accelerator: 'CmdOrCtrl+K', click: command('palette') },
        { label: t('Priority'), accelerator: 'CmdOrCtrl+P', click: command('priority') },
        { label: t('Toggle Sidebar'), accelerator: 'CmdOrCtrl+B', click: command('toggle-sidebar') },
        { label: t('Toggle Changes Panel'), accelerator: 'CmdOrCtrl+D', click: command('toggle-panel') },
        { label: t('Toggle Split View'), accelerator: 'CmdOrCtrl+\\', click: command('toggle-split') },
        { label: t('Toggle Terminal'), accelerator: 'Ctrl+`', click: command('toggle-terminal') },
        { label: t('Start or Stop Dictation'), accelerator: 'CmdOrCtrl+Shift+M', click: command('dictate') },
        { type: 'separator' },
        { label: t('Actual Size'), accelerator: 'CmdOrCtrl+0', click: () => { if (window && !window.isDestroyed()) applyZoom(window, 0); } },
        { label: t('Zoom In'), accelerator: 'CmdOrCtrl+=', click: () => { if (window && !window.isDestroyed()) applyZoom(window, window.webContents.getZoomLevel() + ZOOM_STEP); } },
        { label: t('Zoom In'), accelerator: 'CmdOrCtrl+Plus', visible: false, click: () => { if (window && !window.isDestroyed()) applyZoom(window, window.webContents.getZoomLevel() + ZOOM_STEP); } },
        ...(process.platform === 'darwin'
          ? [{ label: t('Zoom In'), accelerator: 'CmdOrCtrl+Shift+=', visible: false, click: () => { if (window && !window.isDestroyed()) applyZoom(window, window.webContents.getZoomLevel() + ZOOM_STEP); } }]
          : []),
        { label: t('Zoom Out'), accelerator: 'CmdOrCtrl+-', click: () => { if (window && !window.isDestroyed()) applyZoom(window, window.webContents.getZoomLevel() - ZOOM_STEP); } },
        { role: 'togglefullscreen', label: t('Toggle Full Screen') },
        { type: 'separator' },
        // Not role 'reload': a window that has stopped answering needs hang recovery, not a reload that waits on it.
        { label: t('Reload'), accelerator: 'CmdOrCtrl+R', click: () => windowHang?.reloadRequested() },
        { role: 'toggleDevTools', label: t('Toggle Developer Tools') },
      ],
    },
    {
      role: 'windowMenu',
      label: tc('menu', 'Window'),
      submenu: [
        { role: 'minimize', label: t('Minimize') },
        { role: 'zoom', label: t('Zoom') },
        ...(mac
          ? ([{ type: 'separator' }, { role: 'front', label: t('Bring All to Front') }] as MenuItemConstructorOptions[])
          : ([{ role: 'close', label: t('Close') }] as MenuItemConstructorOptions[])),
      ],
    },
    {
      role: 'help',
      label: tc('menu', 'Help'),
      submenu: [
        { label: t('Keyboard Shortcuts'), accelerator: 'CmdOrCtrl+/', click: command('shortcuts') },
        { label: t('Mjolnir Documentation'), click: () => void shell.openExternal('https://mjolnir.brokk.ai/') },
      ],
    },
  ];
  return Menu.buildFromTemplate(template);
}

function applyZoom(target: BrowserWindow, next: number): void {
  const clamped = clampZoomLevel(next);
  target.webContents.setZoomLevel(clamped);
  windowState.update({ zoomLevel: clamped });
}

function applyWindowTheme(theme: 'dark' | 'light'): void {
  windowState.update({ resolvedTheme: theme });
  if (window && !window.isDestroyed()) {
    const appearance = windowAppearanceFor(theme);
    window.setBackgroundColor(appearance.backgroundColor);
    if (process.platform !== 'darwin' && typeof window.setTitleBarOverlay === 'function') {
      window.setTitleBarOverlay({ color: '#00000000', symbolColor: appearance.symbolColor, height: 40 });
    }
  }
}

function createWindow(): void {
  const initialTheme = windowState.get().resolvedTheme ?? (nativeTheme.shouldUseDarkColors ? 'dark' : 'light');
  const appearance = windowAppearanceFor(initialTheme);
  const displays = screen.getAllDisplays().map(d => d.workArea);
  const primary = screen.getPrimaryDisplay().workArea;
  const ordered = [primary, ...displays.filter(d => d.x !== primary.x || d.y !== primary.y || d.width !== primary.width || d.height !== primary.height)];
  const bounds = resolveInitialBounds(windowState.get().bounds, ordered);
  const created = new BrowserWindow({
    ...bounds,
    show: false,
    backgroundColor: appearance.backgroundColor,
    title: 'Mjolnir',
    ...(process.platform === 'darwin'
      ? { titleBarStyle: 'hiddenInset' as const, titleBarOverlay: true, trafficLightPosition: { x: 14, y: 14 } }
      : { titleBarStyle: 'hidden' as const, titleBarOverlay: { color: '#00000000', symbolColor: appearance.symbolColor, height: 40 }, autoHideMenuBar: true, icon: join(__dirname, '..', 'build', 'icon.png') }),
    webPreferences: {
      preload: join(__dirname, 'preload.cjs'), contextIsolation: true,
      sandbox: true, nodeIntegration: false, spellcheck: true,
    },
  });
  window = created;
  rendererReady = false;
  let crashReloadTimer: ReturnType<typeof setTimeout> | undefined;
  let crashPromptOpen = false;
  // A page can cancel this reload, so the document stays active until the
  // navigation starts (did-start-navigation invalidates it then).
  const loadAgain = () => {
    if (created.webContents.getURL()) created.webContents.reload();
    else void created.loadURL(APP_URL);
  };
  // After the renderer exited: nothing is left to cancel the load.
  const reloadRenderer = () => {
    if (quitting || created.isDestroyed() || window !== created) return;
    invalidateDocument();
    loadAgain();
  };
  const hang = new HangRecovery({
    ask: signal => dialog.showMessageBox(created, {
      type: 'warning',
      title: t('Mjolnir is not responding'),
      message: t('The Mjolnir window is not responding.'),
      detail: t('You can wait for it to respond or reload it. Reloading discards anything that is not saved yet, such as settings you changed but did not save, or the newest text in a message draft.'),
      buttons: [t('Wait'), t('Reload')], defaultId: 0, cancelId: 0, signal,
    }).then(({ response }) => response === 1),
    // The exit reaches render-process-gone, which loads the same address in a new renderer.
    terminate: () => created.webContents.forcefullyCrashRenderer(),
    reload: loadAgain,
    setTimer: (run, ms) => setTimeout(run, ms),
    clearTimer: timer => clearTimeout(timer as ReturnType<typeof setTimeout>),
    reportError: error => console.warn('Could not ask about the unresponsive window:', error),
  }, { askable: hangAskable(created) });
  windowHang = hang;
  created.on('show', updateHangAskable);
  created.on('hide', updateHangAskable);
  created.on('minimize', updateHangAskable);
  created.on('restore', updateHangAskable);
  // The renderer's own hang reports. BrowserWindow's unresponsive event also
  // fires five seconds after any close the page cancels, which is no hang.
  created.webContents.on('unresponsive', () => hang.unresponsive());
  created.webContents.on('responsive', () => hang.responsive());
  // A page with unsaved changes cancels a quit, and the app goes on running.
  created.webContents.on('will-prevent-unload', () => {
    if (!quitting) return;
    quitting = false;
    updateHangAskable();
  });
  const recordBounds = () => {
    if (!created.isDestroyed() && !created.isMinimized() && !created.isMaximized() && !created.isFullScreen()) {
      windowState.update({ bounds: created.getNormalBounds() });
    }
  };
  created.once('ready-to-show', () => { if (windowState.get().maximized) created.maximize(); created.show(); });
  created.on('focus', () => {
    if (pendingNotificationFailure === null) return;
    const message = pendingNotificationFailure;
    pendingNotificationFailure = null;
    reportSystemError(message);
  });
  created.on('move', recordBounds);
  created.on('resize', recordBounds);
  created.on('maximize', () => windowState.update({ maximized: true }));
  created.on('unmaximize', () => { windowState.update({ maximized: false }); recordBounds(); });
  let forceClosing = false;
  let linuxCloseCheck = false;
  const finishClose = () => {
    forceClosing = true;
    if (!created.isDestroyed()) created.close();
  };
  created.on('close', event => {
    if (forceClosing || quitting) {
      invalidateScreenLock();
      void windowState.flush();
      return;
    }
    const prefs = desktopPrefs.get();
    if (prefs.showTray && prefs.minimizeToTray && tray && process.platform === 'linux') {
      event.preventDefault();
      if (linuxCloseCheck) return;
      linuxCloseCheck = true;
      void probeLinuxTrayHost().then(available => {
        linuxCloseCheck = false;
        if (created.isDestroyed() || quitting) return;
        tray?.setLinuxHostAvailable(available);
        if (shouldHideWindowOnClose(process.platform, quitting, desktopPrefs.get(), tray?.isActive() === true)) {
          created.hide();
          return;
        }
        if (!skipUpdatePrompt && appUpdate?.readyVersion() != null) {
          void offerUpdateOnQuit();
          return;
        }
        finishClose();
      }).catch((error: unknown) => {
        linuxCloseCheck = false;
        console.warn('Could not check for a Linux tray host:', error);
        if (!created.isDestroyed() && !quitting) finishClose();
      });
      return;
    }
    if (shouldHideWindowOnClose(process.platform, quitting, prefs, tray?.isActive() === true)) {
      event.preventDefault();
      created.hide();
      return;
    }
    if (!skipUpdatePrompt && appUpdate?.readyVersion() != null) {
      event.preventDefault();
      void offerUpdateOnQuit();
      return;
    }
    invalidateScreenLock();
    void windowState.flush();
  });
  created.on('closed', () => {
    invalidateSelection();
    if (crashReloadTimer) clearTimeout(crashReloadTimer);
    hang.stop();
    if (windowHang === hang) windowHang = null;
    window = null;
    rendererReady = false;
  });
  created.webContents.on('did-finish-load', () => {
    const z = windowState.get().zoomLevel;
    if (typeof z === 'number') created.webContents.setZoomLevel(z);
  });
  created.webContents.on('zoom-changed', (_event, direction) => applyZoom(created, created.webContents.getZoomLevel() + (direction === 'in' ? ZOOM_STEP : -ZOOM_STEP)));
  created.webContents.on('context-menu', (_event, params) => {
    const template = buildContextMenuTemplate(params, {
      replaceMisspelling: word => created.webContents.replaceMisspelling(word),
      addToDictionary: word => { created.webContents.session.addWordToSpellCheckerDictionary(word); },
      openLink: url => { if (isSafeHttpUrl(url)) void shell.openExternal(url); },
      copyText: text => clipboard.writeText(text),
      copyImageAt: (x, y) => created.webContents.copyImageAt(x, y),
    });
    if (template.length > 0) Menu.buildFromTemplate(template).popup({ window: created });
  });
  created.webContents.on('render-process-gone', (_event, details) => {
    if (quitting || created.isDestroyed() || window !== created) return;
    const exit = hang.exited();
    if (exit === null) return;
    invalidateDocument();
    if (crashReloadTimer) clearTimeout(crashReloadTimer);
    const decision = crashRecovery.record(details.reason, exit);
    if (decision.action === 'ignore') return;
    if (exit === 'unexpected') console.warn('Mjolnir renderer process gone:', details.reason, details.exitCode);
    if (decision.action === 'reload') {
      crashReloadTimer = setTimeout(() => {
        crashReloadTimer = undefined;
        reloadRenderer();
      }, decision.delayMs);
    } else if (!crashPromptOpen) {
      crashPromptOpen = true;
      created.show();
      created.focus();
      void dialog.showMessageBox(created, { type: 'error', title: t('Mjolnir stopped unexpectedly'), message: t('The Mjolnir window stopped unexpectedly.'), detail: tf('Reason: %s (exit code %d).', details.reason, details.exitCode), buttons: [t('Reload'), t('Quit')], defaultId: 0, cancelId: 1 }).then(({ response }) => {
        crashPromptOpen = false;
        if (response === 0 && !created.isDestroyed()) { crashRecovery.reset(); reloadRenderer(); }
        else if (!created.isDestroyed()) app.quit();
      });
    }
  });
  // The window only ever shows the app. Links open in the person's browser.
  window.webContents.setWindowOpenHandler(({ url }) => {
    if (/^https?:\/\//i.test(url)) void shell.openExternal(url);
    return { action: 'deny' };
  });
  window.webContents.on('will-navigate', (event, url) => {
    if (url.startsWith(APP_ORIGIN + '/')) return;
    event.preventDefault();
    if (/^https?:\/\//i.test(url)) void shell.openExternal(url);
  });
  window.webContents.on('did-start-navigation', (_event, _url, isInPlace, isMainFrame) => {
    if (isMainFrame && !isInPlace) invalidateDocument();
  });
  window.webContents.on('did-frame-navigate', (_event, _url, _status, _statusText, isMainFrame) => {
    if (isMainFrame) documentActive = !quitting;
  });
  void window.loadURL(APP_ORIGIN + '/');
}

function registerIpc(): void {
  ipcMain.on('mj:theme', (_event, value: unknown) => { if (value === 'dark' || value === 'light') applyWindowTheme(value); });
  ipcMain.handle('mj:prefs-get', () => desktopPrefs.get());
  ipcMain.handle('mj:prefs-set', async (_event, patch: unknown) => {
    const next = await desktopPrefs.update(patch);
    // Locks can arrive during the write. Retire whichever lock is active
    // when the saved preference takes effect, including any pending retry.
    if (!next.afkOnLock) invalidateScreenLock();
    applyDesktopPrefs();
    send('mj:prefs-changed', next);
    return next;
  });
  ipcMain.on('mj:version', event => {
    event.returnValue = app.getVersion();
  });
  // What is known now, without waiting for a discovery in flight.
  ipcMain.handle('mj:state-now', () => connections.state());
  ipcMain.handle('mj:select', async (event, id: unknown) => {
    if (quitting || !documentActive || !isPrimary(event) || typeof id !== 'string') return;
    await changeSelection(id);
  });
  ipcMain.handle('mj:connect-remote', (event, input: unknown): Promise<ConnectRemoteResult> | ConnectRemoteResult => {
    if (quitting || !documentActive || !isPrimary(event)) return { status: 'cancelled' };
    const { name, url, token } = (input ?? {}) as { name?: unknown; url?: unknown; token?: unknown };
    if (typeof name !== 'string' || typeof url !== 'string' || typeof token !== 'string' || !token) {
      return { status: 'error', error: t('Give the daemon a name and an address.') };
    }
    return connections.connectRemote(
      { name: name.slice(0, 80), url: url.slice(0, 2000), token },
      () => {
        invalidateSelection();
        reloadWindow();
      },
    );
  });
  ipcMain.on('mj:cancel-connect', (event, token: unknown) => {
    if (isPrimary(event) && typeof token === 'string' && token) connections.cancelConnect(token);
  });
  ipcMain.handle('mj:remove', async (event, id: unknown) => {
    if (quitting || !documentActive || !isPrimary(event) || typeof id !== 'string') return;
    notifications?.clearConnection(id);
    await connections.remove(id, () => {
      invalidateSelection();
      reloadWindow();
    });
  });
  ipcMain.handle('mj:install', async event => {
    if (quitting || !documentActive || !isPrimary(event)) return null;
    const failure = await runInstaller(line => send('mj:install-output', line));
    if (failure === null && !quitting) {
      await changeSelection('local');
    }
    return failure;
  });
  ipcMain.handle('mj:retry-local', async event => {
    if (quitting || !documentActive || !isPrimary(event)) return;
    await changeSelection('local');
  });
  ipcMain.handle('mj:open-external', (_event, url: unknown) => {
    if (typeof url === 'string' && /^https?:\/\//i.test(url)) return shell.openExternal(url);
    return undefined;
  });
  ipcMain.on('mj:terminal-focus', (_event, focused: unknown) => {
    // While the terminal has the keyboard, Ctrl+D, Ctrl+B, Ctrl+K, Ctrl+L,
    // Ctrl+N and Ctrl+P are the shell's, not the menu's. macOS needs none of this: its menu
    // shortcuts use Command, which a shell does not, and copy and paste there
    // are menu shortcuts the terminal must keep.
    if (process.platform !== 'darwin') window?.webContents.setIgnoreMenuShortcuts(focused === true);
  });
  // The window reports the language it shows whenever that changes; the
  // menus are drawn again in it, and the next launch starts in it.
  ipcMain.on('mj:language', (_event, language: unknown) => {
    if (typeof language !== 'string' || !setLanguage(language)) return;
    Menu.setApplicationMenu(buildMenu());
    tray?.refresh();
    saveLanguage(activeLanguage());
  });
  // A window that loads after the download finished still learns of it.
  ipcMain.handle('mj:app-update', () => appUpdate?.current ?? IDLE_APP_UPDATE);
  // The renderer claims any deep link or notification target queued while the
  // window was launching or reloading, and opens direct delivery for later ones.
  ipcMain.handle('mj:take-pending-target', event => {
    if (!isPrimary(event) || !documentActive) return null;
    rendererReady = true;
    if (pendingNotice) { send('mj:notice', pendingNotice); pendingNotice = null; }
    const target = pendingOpen.take(connections.selectedId);
    if (pendingCommand) { send('mj:command', pendingCommand); pendingCommand = null; }
    return target;
  });
  ipcMain.on('mj:restart-to-update', () => {
    // Installs the downloaded version and reopens the app when it finishes.
    appUpdate?.installNow();
  });
  registerAttentionIpc();
}

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === 'object' && value !== null && !Array.isArray(value);
}

function validContext(value: unknown): value is AttentionContext {
  return isRecord(value) && typeof value.connectionId === 'string' && typeof value.epoch === 'string'
    && attentionContexts.matches(value as unknown as AttentionContext, connections.selectedId);
}

function validNotificationItem(value: Record<string, unknown>): boolean {
  return typeof value.itemId === 'string' && !!value.itemId && typeof value.sessionId === 'string' && !!value.sessionId
    && validLinkId(value.targetSessionId);
}

function validOffer(value: unknown): value is DesktopNotification {
  if (!isRecord(value) || !validContext(value.context) || !validNotificationItem(value)
    || typeof value.title !== 'string' || typeof value.body !== 'string' || typeof value.foregroundRelevant !== 'boolean') return false;
  if (value.category !== 'decision') return value.decision === undefined &&
    (value.category === 'ready' || value.category === 'answer' || value.category === 'completed');
  const decision = value.decision;
  return isRecord(decision) && validLinkId(decision.decisionId)
    && typeof decision.canDismiss === 'boolean'
    && (decision.recommendedOptionId === undefined || typeof decision.recommendedOptionId === 'string');
}

let currentTrayState: Omit<SystemAttention, 'image' | 'badgeCount'> | null = null;

function reportSystemError(message: string): void {
  if (rendererReady) send('mj:notice', { kind: 'error', text: message });
  else void dialog.showMessageBox({ type: 'error', message });
}
let registeredShortcuts: boolean | null = null;

function applyDesktopPrefs(): void {
  const prefs = desktopPrefs.get();
  if (prefs.showTray && !tray) {
    tray = new TrayController({
      platform: process.platform,
      createTray: () => {
        const icon = nativeImage.createFromPath(join(__dirname, '..', 'build', process.platform === 'darwin' ? 'trayTemplate.png' : 'icons/32x32.png'));
        if (process.platform === 'darwin') icon.setTemplateImage(true);
        return new Tray(icon);
      },
      buildMenu: items => Menu.buildFromTemplate(items),
      onError: error => reportSystemError(tf('Could not show the tray icon: %s', String(error))),
      getConnectionId: () => connections.selectedId,
      actions: {
        openPriority: () => openTarget({ kind: 'priority', tab: null, decisionId: null }),
        openTarget: target => openTarget(notificationTarget(target.targetSessionId, target.decisionId)),
        show: showWindow,
        setAway: away => { if (rendererReady) { showWindow(); send('mj:command', away ? 'go-afk' : 'end-afk'); } else notificationNotice(t('Open Mjolnir before changing your AFK status.')); },
        setMinimizeToTray: enabled => { void desktopPrefs.update({ minimizeToTray: enabled }).then(next => { applyDesktopPrefs(); send('mj:prefs-changed', next); }).catch((error: unknown) => { applyDesktopPrefs(); reportSystemError(tf('Could not save desktop settings: %s', String(error))); }); },
        quit: () => app.quit(),
      },
    });
  } else if (!prefs.showTray && tray) {
    tray.dispose(); tray = null;
    if (window && !window.isDestroyed() && !window.isVisible()) showWindow();
  }
  if (tray && currentTrayState && currentTrayState.connectionId === connections.selectedId) {
    tray.setState({
      connectionId: currentTrayState.connectionId,
      pageIdentity: currentTrayState.epoch,
      connected: currentTrayState.connected,
      count: currentTrayState.notificationCount,
      working: currentTrayState.working,
      urgent: currentTrayState.urgent,
      away: currentTrayState.away,
      minimizeToTray: prefs.minimizeToTray,
    });
  } else {
    tray?.setMinimizeToTray(prefs.minimizeToTray);
  }
  if (registeredShortcuts !== prefs.globalShortcuts) {
    registeredShortcuts = prefs.globalShortcuts;
    shortcuts?.setEnabled(prefs.globalShortcuts);
  }
}

function setupSystemIntegration(): void {
  shortcuts = new GlobalShortcutManager({
    shortcut: globalShortcut,
    onStatus: status => { shortcutStatus = status; send('mj:shortcut-status', status); },
    onCommand: command => {
      if (command === 'priority') openTarget({ kind: 'priority', tab: null, decisionId: null });
      else { showWindow(); if (rendererReady) send('mj:command', 'dictate'); else pendingCommand = 'dictate'; }
    },
  });
  notificationsReady = NotificationManager.create(Notification, process.platform, () => ({
      urgentDecisions: t('Urgent decisions'), readyForInput: t('Ready for input'), answers: t('Answers'), completedSessions: t('Completed sessions'),
      acceptRecommendation: t('Accept recommendation'), dismiss: t('Dismiss'), muteSession: t('Mute session'), reply: t('Reply'),
    }), {
      onOpen: (connectionId, target) => {
        void openNotification(connectionId, target).catch((error: unknown) => reportSystemError(tf('Could not open notification: %s', String(error))));
      },
      onAction: (context, intent) => {
        if (rendererReady && window && !window.isDestroyed() && attentionContexts.matches(context, connections.selectedId)) send('mj:notification-action', { context, intent });
        else notificationNotice(t('This notification action is no longer available.'));
      },
      onError: reportNotificationFailure,
    }).then(manager => {
      if (quitting) { manager.dispose(); return null; }
      notifications = manager;
      return manager;
    }).catch((error: unknown) => { reportSystemError(tf('Could not initialize desktop notifications: %s', String(error))); return null; });
  applyDesktopPrefs();
}

let pendingNotificationFailure: string | null = null;

function reportNotificationFailure(error: unknown): void {
  const message = tf('Could not show desktop notification: %s', String(error));
  if (window && !window.isDestroyed() && window.isVisible() && window.isFocused()) reportSystemError(message);
  else pendingNotificationFailure = message;
}

function registerAttentionIpc(): void {
  ipcMain.on('mj:notification-action-error', (event, input: unknown) => {
    if (!isPrimary(event) || !rendererReady || !isRecord(input) || !validContext(input.context) || typeof input.text !== 'string') return;
    notificationNotice(input.text, 'error');
  });
  ipcMain.handle('mj:attention-context', async event => {
    if (!isPrimary(event) || !documentActive) return null;
    const epoch = attentionContexts.capture();
    await connections.settled();
    const connectionId = connections.selectedId;
    if (!isPrimary(event) || !documentActive || !attentionContexts.current(epoch) || !connectionId) return null;
    return { connectionId, epoch };
  });
  ipcMain.handle('mj:shortcut-status', event => isPrimary(event) ? shortcutStatus : null);
  ipcMain.on('mj:system-attention', (event, input: unknown) => {
    if (!isPrimary(event) || !isRecord(input) || !validContext(input) || !Array.isArray(input.urgent)
      || typeof input.connected !== 'boolean' || typeof input.away !== 'boolean' || !Number.isSafeInteger(input.working) || (input.working as number) < 0) return;
    const { notificationCount } = input;
    if (typeof notificationCount !== 'number' || !Number.isSafeInteger(notificationCount) || notificationCount < 0) return;
    const badge = parseBadgePayload(input.badgeCount, input.image);
    if (!badge || !input.urgent.every(item => isRecord(item) && validNotificationItem(item) &&
      typeof item.label === 'string' && (item.decisionId === undefined || validLinkId(item.decisionId)))) return;
    currentTrayState = { connectionId: input.connectionId as string, epoch: input.epoch as string, connected: input.connected,
      notificationCount: input.connected ? notificationCount : 0, working: input.connected ? input.working as number : 0,
      urgent: input.connected ? input.urgent as TrayTarget[] : [], away: input.connected && input.away };
    if (process.platform !== 'win32') app.setBadgeCount(input.connected ? badge.count : 0);
    if (currentTrayState.connected) notifications?.retain(currentTrayState.connectionId, currentTrayState.urgent);
    if (process.platform === 'win32' && window && !window.isDestroyed()) window.setOverlayIcon(input.connected && badge.image && badge.count ? nativeImage.createFromBuffer(badge.image) : null, input.connected && badge.count ? String(badge.count) : '');
    applyDesktopPrefs();
  });
  ipcMain.on('mj:notify', (event, input: unknown) => {
    if (!isPrimary(event) || !validOffer(input)) return;
    const prefs = desktopPrefs.get();
    if (window?.isFocused() && (input.foregroundRelevant || !prefs.notifyUnfocusedSessions)) return;
    const offer = { ...input, silent: !prefs.notificationSound };
    void notificationsReady?.then(manager => {
      const stillUrgent = currentTrayState?.connected && stillOffered(currentTrayState.urgent, input);
      if (manager && stillUrgent && rendererReady && attentionContexts.matches(input.context, connections.selectedId)
        && (!window?.isFocused() || (!input.foregroundRelevant && desktopPrefs.get().notifyUnfocusedSessions))) manager.offer(offer);
    }).catch(reportNotificationFailure);
  });
}

// One installation at a time: a second request joins the one that is running.
let installing: Promise<string | null> | null = null;

/**
 * The release this app is from, which is also the release of `mj` it drives.
 * Null for a build no release made: one run from a checkout, or packaged from
 * one, which carries the version of desktop/package.json.
 */
const APP_RELEASE = app.isPackaged && app.getVersion() !== '0.0.0' ? app.getVersion() : null;

/** Run the project's installer for the app's own release. Resolves with what went wrong, or null. */
function runInstaller(onLine: (line: string) => void): Promise<string | null> {
  installing ??= installMjolnir(daemonFetch, installerFor(process.platform), installerEnvironment(process.env, APP_RELEASE), onLine).finally(() => {
    installing = null;
  });
  return installing;
}

/**
 * How often the app looks for a new release while it stays open. Releases
 * are at most daily, and one check is two small requests to GitHub.
 */
const UPDATE_CHECK_INTERVAL_MS = 60 * 60 * 1000;

const appUpdate = new AppUpdateTracker({
  // On Windows this opens the installer's progress window; build/installer.nsh
  // skips its other pages for updates and opens the app again when done.
  install: () => autoUpdater.quitAndInstall(false, true),
  onChange: state => send('mj:app-update', state),
  onDownloaded: version => {
    if (quitting || !Notification.isSupported()) return;
    new Notification({ title: t('Mjolnir update ready'), body: tf('Version %s is ready to install. Restart Mjolnir, or choose Install and Restart when you quit.', version) }).show();
  },
  onError: message => reportSystemError(tf('Could not install the Mjolnir update: %s', message)),
});

/**
 * Ask what to do with a downloaded update when the person quits. Cancelling
 * leaves the app running; quitting without installing starts nothing in the
 * background, so starting the app again never interrupts an installation.
 */
async function promptUpdateOnQuit(): Promise<'install' | 'quit' | 'cancel'> {
  if (quitPromptOpen) return 'cancel';
  const version = appUpdate.readyVersion();
  if (version === null) return 'quit';
  quitPromptOpen = true;
  try {
    const options: MessageBoxOptions = {
      type: 'question',
      title: app.name,
      message: tf('Install Mjolnir Desktop %s?', version),
      detail: t('Mjolnir Desktop will install the update, reopen, and update Mjolnir on this computer to the same version. Your sessions keep running.'),
      buttons: [t('Install and Restart'), t('Quit Without Installing'), t('Cancel')],
      defaultId: 0,
      cancelId: 2,
      noLink: true,
    };
    const { response } = window && !window.isDestroyed()
      ? await dialog.showMessageBox(window, options)
      : await dialog.showMessageBox(options);
    if (response === 0) return 'install';
    if (response === 1) return 'quit';
    return 'cancel';
  } finally {
    quitPromptOpen = false;
  }
}

async function offerUpdateOnQuit(): Promise<void> {
  let choice: 'install' | 'quit' | 'cancel';
  try {
    choice = await promptUpdateOnQuit();
  } catch (error) {
    console.warn('Could not ask about installing the update:', error);
    return;
  }
  if (choice === 'install') {
    appUpdate.installNow();
  } else if (choice === 'quit') {
    skipUpdatePrompt = true;
    app.quit();
  }
}

/** What became of updating `mj`, until a window is ready to show it. */
let pendingNotice: Notice | null = null;

/** Brings the `mj` on this computer to the app's release as the app connects; see updates.ts. */
const mjSync = new MjSync({
  release: process.env.MJOLNIR_NO_UPDATE_CHECK === undefined ? APP_RELEASE : null,
  env: process.env,
  installerDirectory: installerDirectory(process.env),
  install: runInstaller,
  notify: notice => {
    if (rendererReady) send('mj:notice', notice);
    else pendingNotice = notice;
  },
});

/**
 * The app follows the GitHub release: it looks at launch and then hourly, so
 * a window left open for days learns of a new version. An installed build
 * downloads it in the background; the title bar shows the download and then
 * offers "Restart to update". A downloaded update installs only when asked,
 * including from the quit prompt, and the app reopens when the installer
 * finishes. A build run from a checkout has nothing to update. A failed check
 * (offline, or a macOS build that is not signed) is logged and never
 * interrupts the person.
 *
 * Nothing here touches `mj` or the daemon: they move with the app, when it
 * starts as the new version (`mjSync`).
 *
 * `MJOLNIR_NO_UPDATE_CHECK` turns both off, as it does for `mj`.
 */
function keepUpdated(): void {
  if (process.env.MJOLNIR_NO_UPDATE_CHECK !== undefined || !app.isPackaged) return;
  // A silent installer on ordinary quit gives no sign of when it is done,
  // and starting the app during it interrupts the installation.
  autoUpdater.autoInstallOnAppQuit = false;
  autoUpdater.on('error', error => {
    console.warn('Mjolnir update failed:', error.message);
    appUpdate.failed(error.message);
  });
  autoUpdater.on('update-available', info => appUpdate.available(info.version));
  autoUpdater.on('download-progress', progress => appUpdate.progress(progress.percent));
  autoUpdater.on('update-downloaded', info => appUpdate.downloaded(info.version));
  const check = () => void autoUpdater.checkForUpdates().catch(() => undefined);
  check();
  setInterval(check, UPDATE_CHECK_INTERVAL_MS);
}

if (!app.requestSingleInstanceLock()) {
  app.quit();
} else {
  app.setAsDefaultProtocolClient(DEEP_LINK);
  app.on('second-instance', (_event, argv) => {
    const target = parseDeepLink(argv.find(argument => argument.startsWith(`${DEEP_LINK}://`)));
    if (target) openTarget(target);
    else showWindow();
  });
  app.on('open-url', (event, url) => {
    event.preventDefault();
    const target = parseDeepLink(url);
    if (target) openTarget(target);
  });
  app.on('will-quit', () => { shortcuts?.dispose(); tray?.dispose(); notifications?.dispose(); });
  app.on('window-all-closed', () => {
    // Sessions run in the daemon and its workers; closing the window stops nothing.
    if (process.platform !== 'darwin') app.quit();
  });
  app.on('activate', () => {
    if (ready) showWindow();
  });

  void app.whenReady().then(async () => {
    await Promise.all([windowState.load(), desktopPrefs.load()]);
    powerMonitor.on('resume', () => send('mj:resume', undefined));
    powerMonitor.on('lock-screen', () => {
      invalidateScreenLock();
      if (!desktopPrefs.get().afkOnLock || !rendererReady || !window || window.isDestroyed()) return;
      screenLock = { id: randomUUID(), current: connections.selectionScope() };
      send('mj:screen-lock', screenLock.id);
    });
    powerMonitor.on('unlock-screen', invalidateScreenLock);
    protocol.handle(SCHEME, handleProtocol);
    // The renderer needs the clipboard, notifications and, for voice input,
    // the microphone. Everything else a page could ask for is refused.
    const allowed = new Set(['clipboard-read', 'clipboard-sanitized-write', 'notifications', 'media']);
    session.defaultSession.setPermissionRequestHandler((contents, permission, callback) => {
      const granted = contents.getURL().startsWith(APP_ORIGIN + '/') && allowed.has(permission);
      // macOS asks the person once whether this app may use the microphone;
      // until they answer yes, granting it to the page records silence.
      if (granted && permission === 'media' && process.platform === 'darwin') {
        void systemPreferences.askForMediaAccess('microphone').then(callback, () => callback(false));
        return;
      }
      callback(granted);
    });
    setupSystemIntegration();
    registerIpc();
    // Before anything is drawn or said: the menus, and what finding the daemon reports.
    await loadLanguage();
    Menu.setApplicationMenu(buildMenu());
    // Preserve a macOS `open-url` target received before `whenReady` settled.
    const initialTarget = parseDeepLink(process.argv.find(argument => argument.startsWith(`${DEEP_LINK}://`)));
    if (initialTarget) pendingOpen.setIfEmpty(initialTarget);
    // The window opens at once and shows "Connecting…"; finding or starting
    // the daemon must not hold up the first paint.
    void connections.start();
    ready = true;
    createWindow();
    keepUpdated();
  });
}
