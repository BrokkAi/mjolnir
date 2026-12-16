import { mkdir, readFile, rename, unlink, writeFile } from 'node:fs/promises';
import { randomUUID } from 'node:crypto';
import { dirname } from 'node:path';

import { languages } from './l10n.ts';

/** `daemon` follows Mjolnir's shared language; `auto` follows the system locale; anything else is a catalog tag. */
export type DesktopLanguage = string;

export function isDesktopLanguage(value: unknown): value is DesktopLanguage {
  return typeof value === 'string'
    && (value === 'daemon' || value === 'auto' || languages().includes(value));
}

export interface DesktopPrefs {
  language: DesktopLanguage;
  afkOnLock: boolean;
  showTray: boolean;
  minimizeToTray: boolean;
  globalShortcuts: boolean;
  notificationSound: boolean;
  notifyUnfocusedSessions: boolean;
}

export const DEFAULT_DESKTOP_PREFS: DesktopPrefs = {
  language: 'daemon',
  afkOnLock: false, showTray: true, minimizeToTray: true,
  globalShortcuts: true, notificationSound: true, notifyUnfocusedSessions: false,
};

const BOOLEAN_PREFS = [
  'afkOnLock', 'showTray', 'minimizeToTray', 'globalShortcuts', 'notificationSound', 'notifyUnfocusedSessions',
] as const;

export function patchDesktopPrefs(current: DesktopPrefs, patch: unknown): DesktopPrefs {
  const result = { ...current };
  if (patch === null || typeof patch !== 'object') return result;
  const values = patch as Record<string, unknown>;
  for (const key of BOOLEAN_PREFS) {
    if (typeof values[key] === 'boolean') result[key] = values[key];
  }
  if (isDesktopLanguage(values.language)) result.language = values.language;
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
