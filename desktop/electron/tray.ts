import type { Menu, MenuItemConstructorOptions, Tray } from 'electron';
import { t, tn } from './l10n.ts';
import type { TrayTarget } from './attentionContext.ts';
export type { TrayTarget } from './attentionContext.ts';
export interface TrayState {
  connectionId: string | null;
  /** The renderer document and connection selection these targets belong to. */
  pageIdentity: string | null;
  connected: boolean;
  count: number;
  working: number;
  urgent: TrayTarget[];
  away: boolean;
  minimizeToTray: boolean;
}
interface TrayOptions {
  platform: NodeJS.Platform;
  createTray: () => Pick<Tray, 'setToolTip' | 'setTitle' | 'setContextMenu' | 'destroy' | 'on'>;
  buildMenu: (items: MenuItemConstructorOptions[]) => Menu;
  onError?: (error: unknown) => void;
  getConnectionId: () => string | null;
  actions: {
    openPriority(): void;
    openTarget(target: TrayTarget): void;
    show(): void;
    setAway(away: boolean): void;
    setMinimizeToTray(enabled: boolean): void;
    quit(): void;
  };
}

const empty: TrayState = {
  connectionId: null, pageIdentity: null, connected: false, count: 0, working: 0, urgent: [], away: false, minimizeToTray: false,
};

/** Closing the window keeps the app in the tray unless the person chose to exit it. */
export function shouldHideWindowOnClose(
  platform: NodeJS.Platform,
  quitting: boolean,
  prefs: { showTray: boolean; minimizeToTray: boolean },
  trayActive: boolean,
): boolean {
  if (quitting) return false;
  if (platform === 'darwin') return true;
  return prefs.showTray && prefs.minimizeToTray && trayActive;
}

export class TrayController {
  private tray: ReturnType<TrayOptions['createTray']> | null = null;
  private linuxHostAvailable = false;
  private state = empty;
  private readonly options: TrayOptions;

  constructor(options: TrayOptions) {
    this.options = options;
    try {
      this.tray = options.createTray();
      this.tray.on('click', () => options.actions.show());
      this.refresh();
    } catch (error) {
      this.dispose();
      if (options.onError) options.onError(error);
      else console.warn('Could not create the system tray icon', error);
    }
  }

  setState(state: TrayState): void {
    if (JSON.stringify(state) === JSON.stringify(this.state)) return;
    this.state = state;
    this.refresh();
  }

  setMinimizeToTray(enabled: boolean): void {
    this.state = { ...this.state, minimizeToTray: enabled };
    this.refresh();
  }

  clearState(): void {
    this.setState({ ...empty, minimizeToTray: this.state.minimizeToTray });
  }

  /** Linux Tray creation succeeds without a status notifier host; only the probe proves it can restore a hidden window. */
  setLinuxHostAvailable(available: boolean): void {
    this.linuxHostAvailable = available;
  }

  isActive(): boolean {
    return this.tray !== null && (this.options.platform !== 'linux' || this.linuxHostAvailable);
  }

  dispose(): void {
    this.tray?.destroy();
    this.tray = null;
  }

  refresh(): void {
    if (!this.tray) return;
    const { actions, platform } = this.options;
    const state = this.state;
    const page = state.pageIdentity;
    const current = () => this.tray !== null && page !== null && this.state.pageIdentity === page &&
      this.state.connected && state.connectionId !== null && this.state.connectionId === state.connectionId &&
      state.connectionId === this.options.getConnectionId();
    const stillOffered = (target: TrayTarget) => this.state.urgent.some(item =>
      item.sessionId === target.sessionId && item.decisionId === target.decisionId);
    const { count, working } = state;
    const status = state.connected
      ? tn(count, '%d needs you', '%d need you', count) + ' · ' + tn(working, '%d working', '%d working', working)
      : t('Disconnected');
    this.tray.setToolTip(`Mjolnir — ${status}`);
    if (platform === 'darwin') this.tray.setTitle(count ? String(count) : '');
    const items: MenuItemConstructorOptions[] = [
      { label: status, enabled: false },
      { label: t('Open Priority'), enabled: state.connected, click: () => { if (current()) actions.openPriority(); } },
      ...state.urgent.slice(0, 6).map(target => ({
        label: target.label, enabled: state.connected,
        click: () => { if (current() && stillOffered(target)) actions.openTarget(target); },
      })),
      { type: 'separator' },
      { label: t('Show Mjolnir'), click: actions.show },
      { label: state.away ? t("I'm back") : t('Go AFK'), enabled: state.connected,
        click: () => { if (current()) actions.setAway(!this.state.away); } },
    ];
    if (platform !== 'darwin') {
      items.push({
        label: t('Minimize to tray'), type: 'checkbox', checked: state.minimizeToTray,
        click: item => { if (this.tray) actions.setMinimizeToTray(item.checked); },
      });
    }
    items.push({ type: 'separator' }, { label: t('Quit'), click: actions.quit });
    this.tray.setContextMenu(this.options.buildMenu(items));
  }
}
