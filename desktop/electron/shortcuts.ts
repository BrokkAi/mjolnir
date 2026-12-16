export const SHORTCUT_ACCELERATORS = { priority: 'CommandOrControl+Shift+Alt+P', dictate: 'CommandOrControl+Shift+Alt+M' } as const;
export type ShortcutCommand = keyof typeof SHORTCUT_ACCELERATORS;
export type ShortcutStatus = Record<ShortcutCommand, 'registered' | 'unavailable' | 'disabled'>;

type ShortcutAPI = Pick<typeof import('electron').globalShortcut, 'register' | 'unregister' | 'isRegistered'>;
export class GlobalShortcutManager {
  private owned = new Set<ShortcutCommand>();
  private status: ShortcutStatus = { priority: 'disabled', dictate: 'disabled' };
  private options: { shortcut: ShortcutAPI; onCommand: (command: ShortcutCommand) => void; onStatus: (status: ShortcutStatus) => void };
  constructor(options: { shortcut: ShortcutAPI; onCommand: (command: ShortcutCommand) => void; onStatus: (status: ShortcutStatus) => void }) { this.options = options; }
  setEnabled(enabled: boolean): void {
    this.dispose();
    if (enabled) {
      for (const command of ['priority', 'dictate'] as const) {
        const accelerator = SHORTCUT_ACCELERATORS[command];
        try {
          const registered = this.options.shortcut.register(accelerator, () => this.options.onCommand(command));
          if (registered) this.owned.add(command);
          this.status[command] = registered && this.options.shortcut.isRegistered(accelerator) ? 'registered' : 'unavailable';
        } catch { this.status[command] = 'unavailable'; }
      }
    }
    this.options.onStatus({ ...this.status });
  }
  dispose(): void {
    for (const command of this.owned) this.options.shortcut.unregister(SHORTCUT_ACCELERATORS[command]);
    this.owned.clear();
    this.status = { priority: 'disabled', dictate: 'disabled' };
  }
}
