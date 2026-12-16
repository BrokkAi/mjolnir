import { useEffect, useState } from 'react';
import { t } from '@/l10n';
import { bridge, type DesktopPrefs } from './bridge';
import { DesktopTriageSettings } from './DesktopTriageSettings';
import type { ShortcutStatus } from '../../electron/shortcuts';

export function DesktopSettingsCard() {
  const [saved, setSaved] = useState<DesktopPrefs | null>(null);
  const [pending, setPending] = useState<Partial<DesktopPrefs> | null>(null);
  const prefs = saved && pending ? { ...saved, ...pending } : saved;
  const [error, setError] = useState(false);
  const [shortcuts, setShortcuts] = useState<ShortcutStatus>({ priority: 'disabled', dictate: 'disabled' });
  useEffect(() => {
    if (!bridge) return;
    let active = true;
    let changed = false;
    const unsubscribe = bridge.onDesktopPrefs(next => { changed = true; setError(false); setSaved(next); });
    void bridge.getDesktopPrefs().then(next => { if (active && !changed) { setError(false); setSaved(next); } }).catch(() => { if (active) setError(true); });
    return () => { active = false; unsubscribe(); };
  }, []);
  useEffect(() => {
    if (!bridge) return;
    let active = true;
    let changed = false;
    const off = bridge.onShortcutStatus(status => { changed = true; setShortcuts(status); });
    void bridge.getShortcutStatus().then(status => { if (active && !changed) setShortcuts(status); }).catch(() => { if (active) setError(true); });
    return () => { active = false; off(); };
  }, []);
  if (!bridge) return null;
  const desktop = bridge;
  const update = (patch: Partial<DesktopPrefs>) => {
    setError(false);
    setPending(patch);
    void desktop.setDesktopPrefs(patch).then(setSaved).catch(() => setError(true)).finally(() => setPending(null));
  };
  return (
    <div className="mx-auto w-full max-w-3xl px-3 pt-3 sm:px-4 sm:pt-4">
      <fieldset disabled={pending !== null} className="rounded-lg border border-line bg-surface p-4">
        <DesktopTriageSettings prefs={prefs} shortcuts={shortcuts} platform={desktop.platform} onChange={update} />
        {(desktop.platform === 'darwin' || desktop.platform === 'win32') && <label className="mt-4 flex items-start gap-3">
          <input type="checkbox" className="mt-1" checked={prefs?.afkOnLock ?? false} disabled={!prefs} onChange={event => {
            update({ afkOnLock: event.target.checked });
          }} />
          <span>
            <span className="block font-medium">{t('Go AFK when screen locks')}</span>
            <span className="block text-sm text-muted">{t('After unlocking, the AFK screen remains visible. Press Enter or Esc to return. Manual AFK is preserved.')}</span>
          </span>
        </label>}
        {error && <p role="alert" className="mt-2 text-sm text-danger">{t('Could not save or load desktop settings.')}</p>}
      </fieldset>
    </div>
  );
}
