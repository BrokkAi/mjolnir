// AFK in the desktop window. While the person is away a screen covers the
// whole window, as the terminal dashboard's AFK dialog does, whoever turned
// AFK on: this window, another client, `mj daemon afk on` or auto-AFK. Coming
// back is one click or one key.

import { useEffect, useMemo, useRef } from 'react';
import { Hammer, LoaderCircle } from 'lucide-react';
import type { SessionRow } from '@/api/types';
import { afkExplanation, setOperatorAway, useOperatorAway } from '@/features/notifications/operatorPresence';
import { countsDecisionCard } from '@/stores/selectors';
import { useSessionStore } from '@/stores/useSessionStore';
import { useUiStore } from '@/stores/useUiStore';
import { t, tf, tn } from '@/l10n';
import { lastActivityMs } from './model';
import { Button, withElements } from './ui';

/** Go AFK from a button, the palette, a shortcut or the menu. */
export function goAfk(): void {
  void setOperatorAway(true).then(error => {
    if (error) useUiStore.getState().pushToast('error', tf('Could not go AFK: %s', error));
  });
}

function comeBack(): void {
  // A failure reopens this screen, which shows the error.
  void setOperatorAway(false);
}

/** Sessions waiting for the person: a question, a permission or an open Decision Card. */
function useWaiting(): SessionRow[] {
  const rows = useSessionStore(state => state.sessionsById);
  const cards = useSessionStore(state => state.decisionCards);
  return useMemo(() => {
    const ids = new Set(cards.filter(card => countsDecisionCard(card, rows[card.session_id])).map(card => card.session_id));
    return Object.values(rows)
      .filter(row => row.attention === 'needs_input' || ids.has(row.id))
      .sort((a, b) => lastActivityMs(b) - lastActivityMs(a));
  }, [rows, cards]);
}

const LISTED = 5;

export function AwayScreen() {
  const { away, error } = useOperatorAway();
  const waiting = useWaiting();
  const dialog = useRef<HTMLDivElement>(null);
  useEffect(() => {
    if (!away) return;
    const before = document.activeElement instanceof HTMLElement ? document.activeElement : null;
    // Take the keyboard from the message box or the terminal frame, whose
    // keys would otherwise never reach this window's handler.
    dialog.current?.focus();
    // The screen owns every key that reaches the page while it shows, so
    // nothing typed reaches the message box or a shortcut under it; menu
    // accelerators skip this handler and `runCommand` refuses them instead.
    // Enter and Escape come back. Copy still works, so an error shown here
    // can be copied.
    const onKey = (event: KeyboardEvent) => {
      event.stopPropagation();
      if ((event.metaKey || event.ctrlKey) && event.key.toLowerCase() === 'c') return;
      event.preventDefault();
      if (event.key === 'Enter' || event.key === 'Escape') comeBack();
    };
    window.addEventListener('keydown', onKey, true);
    return () => {
      window.removeEventListener('keydown', onKey, true);
      if (before?.isConnected) before.focus();
    };
  }, [away]);
  if (!away) return null;
  const failed = error && !error.away ? error.message : null;
  return (
    <div className="drag-region fixed inset-0 z-[70] grid place-items-center bg-bg/95 p-6">
      <div ref={dialog} tabIndex={-1} role="dialog" aria-modal="true" aria-labelledby="afk-title" className="no-drag outline-none flex w-[520px] max-w-full flex-col items-center gap-4 rounded-lg border border-warn/50 bg-surface p-8 text-center shadow-2xl">
        <Hammer size={40} className="text-warn" aria-hidden />
        <h2 id="afk-title" className="text-[22px] font-semibold tracking-wide text-warn">{t('AFK')}</h2>
        <p className="text-muted">{afkExplanation()}</p>
        {waiting.length === 0 ? (
          <p className="text-muted">{t('No sessions are waiting for you.')}</p>
        ) : (
          <div className="w-full text-left">
            <p className="text-[11px] font-semibold uppercase tracking-wide text-muted">{t('Waiting for you')}</p>
            <ul className="mt-1 divide-y divide-line rounded border border-line">
              {waiting.slice(0, LISTED).map(row => (
                <li key={row.id} className="truncate px-3 py-1.5">{row.title || row.id}</li>
              ))}
            </ul>
            {waiting.length > LISTED && <p className="mt-1 text-[12px] text-muted">{tn(waiting.length - LISTED, 'and %d more', 'and %d more', waiting.length - LISTED)}</p>}
          </div>
        )}
        <div className="flex items-center gap-2">
          <Button primary onClick={comeBack} title={t('End AFK: questions go to you again (Enter or Esc)')}>
            {t("I'm back")}
          </Button>
          <span className="text-[12px] text-muted">{withElements(t('%s or %s'), <kbd>Enter</kbd>, <kbd>Esc</kbd>)}</span>
        </div>
        {failed && <p role="alert" className="select-text text-[12px] text-danger">{tf('Could not end AFK: %s', failed)}</p>}
      </div>
    </div>
  );
}

/** The title bar's AFK control: always visible, one click to go AFK. */
export function AwayButton({ shortcut }: { shortcut: string }) {
  const { away, pending } = useOperatorAway();
  const going = pending === true;
  return (
    <button
      type="button"
      onClick={goAfk}
      disabled={going || away}
      title={tf('Go AFK (%s). %s', shortcut, afkExplanation())}
      className="inline-flex h-7 shrink-0 items-center gap-1.5 whitespace-nowrap rounded border border-line px-2 text-[12px] font-medium text-fg hover:border-warn hover:text-warn disabled:opacity-60"
    >
      {going ? <LoaderCircle size={13} className="animate-spin" aria-hidden /> : <Hammer size={13} aria-hidden />}
      {going ? t('Going AFK…') : t('Go AFK')}
    </button>
  );
}
