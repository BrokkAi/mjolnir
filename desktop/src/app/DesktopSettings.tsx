import { useEffect, useState } from 'react';
import { t } from '@/l10n';
import { bridge, type DesktopPrefs } from './bridge';

export function DesktopSettingsCard() {
  const [prefs, setPrefs] = useState<DesktopPrefs | null>(null);
  const [error, setError] = useState(false);
  useEffect(() => {
    if (!bridge) return;
    let active = true;
    let changed = false;
    const unsubscribe = bridge.onDesktopPrefs(next => { changed = true; setError(false); setPrefs(next); });
    void bridge.getDesktopPrefs().then(next => { if (active && !changed) { setError(false); setPrefs(next); } }).catch(() => { if (active) setError(true); });
    return () => { active = false; unsubscribe(); };
  }, []);
  if (!bridge || (bridge.platform !== 'darwin' && bridge.platform !== 'win32')) return null;
  const desktop = bridge;
  return (
    <div className="mx-auto w-full max-w-3xl px-3 pt-3 sm:px-4 sm:pt-4">
      <div className="rounded-lg border border-line bg-surface p-4">
        <label className="flex items-start gap-3">
          <input type="checkbox" className="mt-1" checked={prefs?.afkOnLock ?? false} disabled={!prefs} onChange={event => {
            setError(false);
            void desktop.setDesktopPrefs({ afkOnLock: event.target.checked }).then(setPrefs).catch(() => setError(true));
          }} />
          <span>
            <span className="block font-medium">{t('Go AFK when screen locks')}</span>
            <span className="block text-sm text-muted">{t('After unlocking, the AFK screen remains visible. Press Enter or Esc to return. Manual AFK is preserved.')}</span>
          </span>
        </label>
        {error && <p role="alert" className="mt-2 text-sm text-danger">{t('Could not save or load desktop settings.')}</p>}
      </div>
    </div>
  );
}
