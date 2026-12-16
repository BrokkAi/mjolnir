import { languages, t } from '@/l10n';
import type { DesktopPrefs } from './bridge';
import { SHORTCUT_ACCELERATORS, type ShortcutStatus } from '../../electron/shortcuts';

type Props = {
  prefs: DesktopPrefs | null;
  shortcuts: ShortcutStatus;
  platform: string;
  onChange: (patch: Partial<DesktopPrefs>) => void;
};

/** A language's own name, as people looking for their language read it. */
function languageName(language: string): string {
  if (language === 'en') return 'English';
  try {
    const name = new Intl.DisplayNames([language], { type: 'language' }).of(language);
    if (name) return name.charAt(0).toLocaleUpperCase(language) + name.slice(1);
  } catch {
    // An unknown tag is shown as written.
  }
  return language;
}

function statusLabel(status: ShortcutStatus['priority']): string {
  switch (status) {
    case 'registered': return t('Registered');
    case 'unavailable': return t('Unavailable');
    case 'disabled': return t('Disabled');
  }
}

export function DesktopTriageSettings({ prefs, shortcuts, platform, onChange }: Props) {
  const accelerator = (value: string) => value.split('+').map(key => {
    if (key === 'CommandOrControl') return platform === 'darwin' ? '⌘' : 'Ctrl';
    if (key === 'Alt' && platform === 'darwin') return 'Option';
    return key;
  }).join(' ');
  return (
    <div className="space-y-4">
      <div>
        <label htmlFor="desktop-language" className="block font-medium">{t('Desktop language')}</label>
        <p id="desktop-language-help" className="mt-0.5 text-sm text-muted">
          {t("Language of the desktop app and its menus. It does not change Mjolnir's shared language setting.")}
        </p>
        <select
          id="desktop-language"
          aria-describedby="desktop-language-help"
          className="mt-2 h-9 rounded-lg border border-line bg-bg px-2 text-sm text-fg disabled:opacity-50"
          value={prefs?.language ?? 'daemon'}
          disabled={!prefs}
          onChange={event => onChange({ language: event.target.value as DesktopPrefs['language'] })}
        >
          <option value="daemon">{t("Use Mjolnir's language")}</option>
          <option value="auto">{t('Follow the system')}</option>
          {languages().map(language => (
            <option key={language} value={language}>{languageName(language)}</option>
          ))}
        </select>
      </div>
      <label className="flex items-start gap-3">
        <input type="checkbox" className="mt-1" checked={prefs?.showTray ?? false} disabled={!prefs} onChange={event => onChange({ showTray: event.target.checked })} />
        <span className="font-medium">{t('Show tray icon')}</span>
      </label>
      {platform !== 'darwin' && (
        <label className="flex items-start gap-3">
          <input type="checkbox" className="mt-1" checked={prefs?.minimizeToTray ?? false} disabled={!prefs || !prefs.showTray} onChange={event => onChange({ minimizeToTray: event.target.checked })} />
          <span className="font-medium">{t('Minimize to tray')}</span>
        </label>
      )}
      <div>
        <label className="flex items-start gap-3">
          <input type="checkbox" className="mt-1" checked={prefs?.globalShortcuts ?? false} disabled={!prefs} onChange={event => onChange({ globalShortcuts: event.target.checked })} />
          <span className="font-medium">{t('Enable global shortcuts')}</span>
        </label>
        <div className="ml-6 mt-1 space-y-1 text-sm text-muted" aria-live="polite">
          <div>{t('Priority')}: <kbd>{accelerator(SHORTCUT_ACCELERATORS.priority)}</kbd> — {statusLabel(shortcuts.priority)}</div>
          <div>{t('Dictate')}: <kbd>{accelerator(SHORTCUT_ACCELERATORS.dictate)}</kbd> — {statusLabel(shortcuts.dictate)}</div>
        </div>
      </div>
      <label className="flex items-start gap-3">
        <input type="checkbox" className="mt-1" checked={prefs?.notificationSound ?? false} disabled={!prefs} onChange={event => onChange({ notificationSound: event.target.checked })} />
        <span className="font-medium">{t('Notification sound')}</span>
      </label>
      <label className="flex items-start gap-3">
        <input type="checkbox" className="mt-1" checked={prefs?.notifyUnfocusedSessions ?? false} disabled={!prefs} onChange={event => onChange({ notifyUnfocusedSessions: event.target.checked })} />
        <span className="font-medium">{t('Notify about background sessions while focused')}</span>
      </label>
    </div>
  );
}
