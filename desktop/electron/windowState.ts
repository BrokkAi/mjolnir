import { randomUUID } from 'node:crypto';
import { mkdir, readFile, rename, unlink, writeFile } from 'node:fs/promises';
import { dirname } from 'node:path';

export interface WindowBounds { x: number; y: number; width: number; height: number }
export interface DisplayRect { x: number; y: number; width: number; height: number }
export type ResolvedTheme = 'dark' | 'light';
export interface PersistedWindowState { bounds?: WindowBounds; maximized?: boolean; zoomLevel?: number; resolvedTheme?: ResolvedTheme }
export interface WindowDefaults { width: number; height: number; minWidth: number; minHeight: number }
export const DEFAULT_WINDOW_SIZE: WindowDefaults = { width: 1500, height: 950, minWidth: 900, minHeight: 600 };
export const MIN_ZOOM_LEVEL = -4;
export const MAX_ZOOM_LEVEL = 4;
export const ZOOM_STEP = 0.5;
const clamp = (n: number, min: number, max: number): number => Math.min(max, Math.max(min, n));
export function clampZoomLevel(level: number): number {
  return Number.isFinite(level) ? Math.round(clamp(level, MIN_ZOOM_LEVEL, MAX_ZOOM_LEVEL) * 100) / 100 : 0;
}
export function windowAppearanceFor(theme: ResolvedTheme): { backgroundColor: string; symbolColor: string } {
  return theme === 'dark' ? { backgroundColor: '#0b0d12', symbolColor: '#e7eaf0' } : { backgroundColor: '#f5f6f9', symbolColor: '#141821' };
}
const validBounds = (b: WindowBounds | undefined): b is WindowBounds => !!b && [b.x, b.y, b.width, b.height].every(Number.isFinite) && b.width > 0 && b.height > 0;
export function resolveInitialBounds(saved: WindowBounds | undefined, displays: readonly DisplayRect[], defaults: WindowDefaults = DEFAULT_WINDOW_SIZE): { x?: number; y?: number; width: number; height: number; minWidth: number; minHeight: number } {
  if (!displays.length) return { width: Math.max(defaults.minWidth, Math.round(saved?.width ?? defaults.width)), height: Math.max(defaults.minHeight, Math.round(saved?.height ?? defaults.height)), minWidth: defaults.minWidth, minHeight: defaults.minHeight };
  const primary = displays[0]!;
  const fit = (w: number, h: number, area: DisplayRect) => {
    const aw = Math.max(1, Math.round(area.width));
    const ah = Math.max(1, Math.round(area.height));
    const minWidth = Math.min(defaults.minWidth, aw);
    const minHeight = Math.min(defaults.minHeight, ah);
    return { width: clamp(Math.round(w), minWidth, aw), height: clamp(Math.round(h), minHeight, ah), minWidth, minHeight };
  };
  if (!validBounds(saved)) return fit(defaults.width, defaults.height, primary);
  let display: DisplayRect | undefined;
  let largestOverlap = 0;
  for (const area of displays) {
    const width = Math.max(0, Math.min(saved.x + saved.width, area.x + area.width) - Math.max(saved.x, area.x));
    const height = Math.max(0, Math.min(saved.y + saved.height, area.y + area.height) - Math.max(saved.y, area.y));
    const overlap = width * height;
    if (overlap > largestOverlap) {
      largestOverlap = overlap;
      display = area;
    }
  }
  if (!display) {
    const size = fit(saved.width, saved.height, primary);
    return { x: Math.round(primary.x + (primary.width - size.width) / 2), y: Math.round(primary.y + (primary.height - size.height) / 2), ...size };
  }
  const size = fit(saved.width, saved.height, display);
  return { x: Math.round(clamp(saved.x, display.x, display.x + display.width - size.width)), y: Math.round(clamp(saved.y, display.y, display.y + display.height - size.height)), ...size };
}
export function normalizeWindowState(raw: unknown): PersistedWindowState {
  if (raw === null || typeof raw !== 'object') return {};
  const value = raw as Record<string, unknown>;
  const result: PersistedWindowState = {};
  if (value.bounds && typeof value.bounds === 'object') {
    const b = value.bounds as WindowBounds;
    if (validBounds(b)) result.bounds = { x: b.x, y: b.y, width: b.width, height: b.height };
  }
  if (typeof value.maximized === 'boolean') result.maximized = value.maximized;
  if (typeof value.zoomLevel === 'number' && Number.isFinite(value.zoomLevel)) result.zoomLevel = clampZoomLevel(value.zoomLevel);
  if (value.resolvedTheme === 'dark' || value.resolvedTheme === 'light') result.resolvedTheme = value.resolvedTheme;
  return result;
}
export class WindowStateStore {
  private state: PersistedWindowState = {};
  private dirty = false;
  private writes: Promise<void> = Promise.resolve();
  private inFlightWrites = 0;
  private timer: ReturnType<typeof setTimeout> | undefined;
  private readonly filePath: string;
  private readonly debounceMs: number;
  constructor(filePath: string, debounceMs = 300) { this.filePath = filePath; this.debounceMs = debounceMs; }
  async load(): Promise<PersistedWindowState> {
    try { this.state = normalizeWindowState(JSON.parse(await readFile(this.filePath, 'utf8')) as unknown); }
    catch { this.state = {}; }
    return this.get();
  }
  get(): PersistedWindowState { return { ...this.state, ...(this.state.bounds ? { bounds: { ...this.state.bounds } } : {}) }; }
  update(patch: Partial<PersistedWindowState>): void {
    this.state = { ...this.state, ...normalizeWindowState(patch) };
    this.dirty = true;
    if (this.timer) clearTimeout(this.timer);
    this.timer = setTimeout(() => { void this.flush(); }, this.debounceMs);
    this.timer.unref?.();
  }
  hasPendingWork(): boolean { return this.dirty || this.timer !== undefined || this.inFlightWrites > 0; }
  flush(): Promise<void> {
    if (this.timer) clearTimeout(this.timer);
    this.timer = undefined;
    if (!this.dirty) return this.writes;
    this.dirty = false;
    const snapshot = this.get();
    this.inFlightWrites++;
    this.writes = this.writes.then(async () => {
      let temp: string | undefined;
      try {
        await mkdir(dirname(this.filePath), { recursive: true });
        temp = `${this.filePath}.${randomUUID()}.tmp`;
        await writeFile(temp, JSON.stringify(snapshot, null, 2), { mode: 0o600 });
        await rename(temp, this.filePath);
      } catch (error) {
        if (temp) await unlink(temp).catch(() => undefined);
        console.warn('Could not save window state', error);
      } finally {
        this.inFlightWrites--;
      }
    });
    return this.writes;
  }
  dispose(): void { if (this.timer) clearTimeout(this.timer); this.timer = undefined; }
}
