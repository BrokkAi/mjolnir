import { useEffect, useRef } from 'react';
import { SquareTerminal, Trash2, X } from 'lucide-react';
import { selectSessionRow, useSessionStore } from '@/stores/useSessionStore';
import { noteFrameActivity } from '@/features/notifications/operatorPresence';
import { t, tf } from '@/l10n';
import { bridge } from './bridge';
import { shortcutKeys } from './Chrome';
import { projectOf } from './model';
import { useDesktop } from './store';
import { IconButton } from './ui';

/** What a terminal frame posts to this window (see src/terminal/main.ts). */
interface FrameMessage {
  source?: unknown;
  sessionId?: unknown;
  event?: unknown;
}

const TERMINAL_RESUME_EVENT = 'mj-terminal-resume';

export function notifyTerminalsResume(): void {
  window.dispatchEvent(new Event(TERMINAL_RESUME_EVENT));
}

/**
 * The drawer under the conversation: a shell in the focused session's working
 * directory, on the session's own target.
 *
 * Each session whose terminal was opened has one frame. The shell itself
 * belongs to the session's worker: it is still there after this window, or
 * the daemon, restarts, and the frame attaches to it again. The frames stay
 * mounted while the drawer is closed or another session is shown, so each
 * keeps its screen; only the trash button, or the session stopping, ends a
 * shell.
 */
export function TerminalDrawer({ sessionId }: { sessionId: string | null }) {
  const visible = useDesktop(state => state.terminalOpen);
  const terminals = useDesktop(state => state.terminals);
  const height = useDesktop(state => state.terminalHeight);
  const frames = useRef(new Map<string, HTMLIFrameElement>());
  const { set, openTerminal, setTerminalCanEnd, endTerminal } = useDesktop.getState();
  const session = useSessionStore(state => (sessionId ? selectSessionRow(state, sessionId) : undefined));
  const canStart = useSessionStore(state => {
    const row = sessionId ? state.sessionsById[sessionId] : undefined;
    return row?.lifecycle === 'live' && row.capabilities.open === true;
  });
  const stopped = useSessionStore(state =>
    terminals
      .filter(({ id }) => {
        const row = state.sessionsById[id];
        return !row || row.lifecycle === 'suspended' || row.lifecycle === 'failed';
      })
      .map(item => item.id).join('\n'),
  );
  const terminalTitles = useSessionStore(state =>
    terminals.map(({ id }) => selectSessionRow(state, id)?.title || id).join('\0'),
  );
  const titles = terminalTitles ? terminalTitles.split('\0') : [];

  // Opening the drawer on a running session starts its shell.
  useEffect(() => {
    if (visible && sessionId && canStart) openTerminal(sessionId);
  }, [visible, sessionId, canStart, openTerminal]);

  // A session that stopped or was destroyed took its worker, and so its
  // shell, with it; the frame has nothing left to end.
  useEffect(() => {
    for (const id of stopped ? stopped.split('\n') : []) endTerminal(id);
  }, [stopped, endTerminal]);

  useEffect(() => {
    const onMessage = (event: MessageEvent<FrameMessage | null>) => {
      if (event.origin !== window.location.origin || event.data?.source !== 'mj-terminal') return;
      const { sessionId: id, event: action } = event.data;
      if (typeof id !== 'string' || frames.current.get(id)?.contentWindow !== event.source) return;
      if (action === 'toggle') set({ terminalOpen: false });
      else if (action === 'focus') bridge?.setTerminalFocus(true);
      else if (action === 'blur') bridge?.setTerminalFocus(false);
      else if (action === 'input') noteFrameActivity();
      else if (action === 'attached' || action === 'ending' || action === 'exited') setTerminalCanEnd(id, action === 'attached');
      else if (action === 'ended') {
        endTerminal(id);
        if (id === sessionId) set({ terminalOpen: false });
      }
    };
    window.addEventListener('message', onMessage);
    return () => window.removeEventListener('message', onMessage);
  }, [set, endTerminal, setTerminalCanEnd, sessionId]);

  useEffect(() => {
    const onResume = () => {
      for (const iframe of frames.current.values()) {
        iframe.contentWindow?.postMessage({ type: 'mj-system-resume' }, window.location.origin);
      }
    };
    window.addEventListener(TERMINAL_RESUME_EVENT, onResume);
    return () => window.removeEventListener(TERMINAL_RESUME_EVENT, onResume);
  }, []);

  // A frame that is removed while it has the keyboard never says it lost it,
  // and the window's shortcuts would stay suspended for it.
  const mounted = terminals.map(item => item.id).join('\n');
  useEffect(() => {
    if (!(document.activeElement instanceof HTMLIFrameElement)) bridge?.setTerminalFocus(false);
  }, [mounted]);

  // Showing the drawer, or another session's shell in it, hands that shell the
  // keyboard; hiding it takes the keyboard back for the window.
  useEffect(() => {
    if (visible && sessionId) {
      frames.current.get(sessionId)?.contentWindow?.postMessage({ source: 'mj-desktop', command: 'focus' }, window.location.origin);
      return;
    }
    bridge?.setTerminalFocus(false);
    if (document.activeElement instanceof HTMLIFrameElement) document.activeElement.blur();
  }, [visible, sessionId]);

  const frame = terminals.find(item => item.id === sessionId);
  return (
    <section
      aria-label={t('Terminal')}
      aria-hidden={!visible}
      className={visible ? 'flex shrink-0 flex-col border-t border-line bg-bg' : 'hidden'}
      ref={node => {
        // CSSOM assignment: the window's policy allows no style attributes.
        if (node) node.style.height = `${height}px`;
      }}
    >
      <div
        role="separator"
        aria-orientation="horizontal"
        onPointerDown={event => {
          event.preventDefault();
          // The frame swallows pointer events once the pointer is over it.
          for (const frame of frames.current.values()) frame.style.pointerEvents = 'none';
          const move = (moved: PointerEvent) => set({ terminalHeight: Math.max(120, Math.min(window.innerHeight - 240, window.innerHeight - moved.clientY - 28)) });
          const up = () => {
            for (const frame of frames.current.values()) frame.style.pointerEvents = '';
            window.removeEventListener('pointermove', move);
            window.removeEventListener('pointerup', up);
          };
          window.addEventListener('pointermove', move);
          window.addEventListener('pointerup', up);
        }}
        className="-mt-1 h-1.5 shrink-0 cursor-row-resize hover:bg-accent/60"
      />
      <header className="flex h-8 shrink-0 items-center gap-2 border-b border-line bg-surface px-3 text-[12px]">
        <SquareTerminal size={13} className="text-muted" aria-hidden />
        <span className="font-medium">{t('Terminal')}</span>
        {session && (
          <span className="min-w-0 truncate text-muted">
            {tf('%s · %s on %s', session.title || session.id, projectOf(session), session.target_id)}
          </span>
        )}
        <span className="ml-auto flex items-center gap-1">
          {frame && (
            <IconButton
              title={t('End this shell')}
              disabled={!frame.canEnd}
              onClick={() => sessionId && frames.current.get(sessionId)?.contentWindow?.postMessage({ source: 'mj-desktop', command: 'end' }, window.location.origin)}
            >
              <Trash2 size={14} />
            </IconButton>
          )}
          <IconButton title={tf('Hide the terminal (%s)', shortcutKeys('toggle-terminal'))} onClick={() => set({ terminalOpen: false })}><X size={14} /></IconButton>
        </span>
      </header>
      <div className="relative min-h-0 flex-1">
        {terminals.map(({ id }, index) => (
          <iframe
            key={id}
            title={tf('Terminal for %s', titles[index] || id)}
            src={`/terminal.html#${encodeURIComponent(id)}`}
            ref={node => {
              if (node) frames.current.set(id, node);
              else frames.current.delete(id);
            }}
            className={id === sessionId ? 'absolute inset-0 size-full border-0' : 'hidden'}
          />
        ))}
        {!frame && (
          <div className="flex h-full flex-col items-center justify-center gap-2 px-6 text-center text-muted">
            {!sessionId ? (
              <p>{t('Select a session to open a shell in its working directory.')}</p>
            ) : canStart ? (
              <p>{t('Starting a shell…')}</p>
            ) : (
              <p>
                {session?.lifecycle === 'suspended'
                  ? t('This session is not running, so there is nowhere to open a shell. Resume it first.')
                  : t('This session is not running, so there is nowhere to open a shell.')}
              </p>
            )}
          </div>
        )}
      </div>
    </section>
  );
}
