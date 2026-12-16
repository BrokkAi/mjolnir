// Desktop preferences, shared by the window's language choice and its Settings
// card. The main process owns the file; one subscription here mirrors every
// change it reports back to both readers.

import { useSyncExternalStore } from 'react';
import { bridge, type DesktopPrefs } from './bridge';

export interface DesktopPrefsState {
  prefs: DesktopPrefs | null;
  /** The main process has answered, or could not be reached. */
  ready: boolean;
  /** Loading failed, so the card cannot show the saved preferences. */
  loadFailed: boolean;
}

let state: DesktopPrefsState = { prefs: null, ready: false, loadFailed: false };
let started = false;
let received = false;
const listeners = new Set<() => void>();

function publish(next: DesktopPrefsState): void {
  state = next;
  for (const listener of listeners) listener();
}

function start(): void {
  if (started) return;
  started = true;
  if (!bridge) {
    publish({ prefs: null, ready: true, loadFailed: false });
    return;
  }
  const desktop = bridge;
  desktop.onDesktopPrefs(next => {
    received = true;
    publish({ prefs: next, ready: true, loadFailed: false });
  });
  void desktop.getDesktopPrefs().then(next => {
    if (!received) publish({ prefs: next, ready: true, loadFailed: false });
  }).catch(() => {
    if (!received) publish({ prefs: null, ready: true, loadFailed: true });
  });
}

function subscribe(listener: () => void): () => void {
  listeners.add(listener);
  start();
  return () => { listeners.delete(listener); };
}

function snapshot(): DesktopPrefsState { return state; }

export function useDesktopPrefs(): DesktopPrefsState {
  return useSyncExternalStore(subscribe, snapshot, snapshot);
}

export async function saveDesktopPrefs(patch: Partial<DesktopPrefs>): Promise<DesktopPrefs> {
  if (!bridge) throw new Error('Desktop preferences are unavailable');
  const next = await bridge.setDesktopPrefs(patch);
  received = true;
  publish({ prefs: next, ready: true, loadFailed: false });
  return next;
}
