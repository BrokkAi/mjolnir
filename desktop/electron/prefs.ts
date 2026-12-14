import { mkdir, readFile, rename, unlink, writeFile } from 'node:fs/promises';
import { randomUUID } from 'node:crypto';
import { dirname } from 'node:path';

export interface DesktopPrefs {
  afkOnLock: boolean;
  showTray: boolean;
  minimizeToTray: boolean;
  globalShortcuts: boolean;
  notificationSound: boolean;
  notifyUnfocusedSessions: boolean;
}

export const DEFAULT_DESKTOP_PREFS: DesktopPrefs = {
  afkOnLock: false, showTray: true, minimizeToTray: false,
  globalShortcuts: true, notificationSound: true, notifyUnfocusedSessions: false,
};

export function patchDesktopPrefs(current: DesktopPrefs, patch: unknown): DesktopPrefs {
  const result = { ...current };
  if (patch === null || typeof patch !== 'object') return result;
  const values = patch as Record<string, unknown>;
  for (const key of Object.keys(DEFAULT_DESKTOP_PREFS) as (keyof DesktopPrefs)[]) {
    if (typeof values[key] === 'boolean') result[key] = values[key];
  }
  return result;
}

export function normalizeDesktopPrefs(raw: unknown): DesktopPrefs {
  return patchDesktopPrefs(DEFAULT_DESKTOP_PREFS, raw);
}

export class DesktopPrefsStore {
  private state = normalizeDesktopPrefs(null);
  private writes: Promise<void> = Promise.resolve();
  private readonly filePath: string;
  constructor(filePath: string) { this.filePath = filePath; }

  async load(): Promise<DesktopPrefs> {
    try { this.state = normalizeDesktopPrefs(JSON.parse(await readFile(this.filePath, 'utf8')) as unknown); }
    catch { this.state = normalizeDesktopPrefs(null); }
    return this.get();
  }

  get(): DesktopPrefs { return { ...this.state }; }

  async update(patch: unknown): Promise<DesktopPrefs> {
    const write = this.writes.then(async () => {
      const next = patchDesktopPrefs(this.state, patch);
      await mkdir(dirname(this.filePath), { recursive: true });
      const temp = `${this.filePath}.${randomUUID()}.tmp`;
      try {
        await writeFile(temp, JSON.stringify(next, null, 2), { mode: 0o600 });
        await rename(temp, this.filePath);
      } catch (error) {
        await unlink(temp).catch(() => undefined);
        throw error;
      }
      this.state = next;
      return { ...next };
    });
    this.writes = write.then(() => undefined, () => undefined);
    return write;
  }
}
