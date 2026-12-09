import { useEffect } from 'react';
import { CommandPalette, NewSession, StatusBar, TerminalDrawer, TitleBar } from './components/Chrome';
import { Conversation } from './components/Conversation';
import { RightPanel } from './components/RightPanel';
import { Sidebar, visibleSessionIds } from './components/Sidebar';
import { useApp } from './state';

function useShortcuts() {
  useEffect(() => {
    const onKey = (event: KeyboardEvent) => {
      const state = useApp.getState();
      const mod = event.metaKey || event.ctrlKey;
      const key = event.key.toLowerCase();
      if (mod && key === 'k') { event.preventDefault(); state.set({ paletteOpen: !state.paletteOpen }); return; }
      if (mod && key === 'b') { event.preventDefault(); state.set({ sidebarOpen: !state.sidebarOpen }); return; }
      if (mod && key === 'j') { event.preventDefault(); state.set({ terminalOpen: !state.terminalOpen }); return; }
      if (mod && key === 'd') { event.preventDefault(); state.set({ panel: state.panel ? null : 'changes' }); return; }
      if (mod && key === '\\') { event.preventDefault(); state.toggleSplit(); return; }
      if (event.key === 'Escape') { state.set({ paletteOpen: false, newSessionOpen: false }); return; }

      const target = event.target as HTMLElement;
      const typing = target.tagName === 'INPUT' || target.tagName === 'TEXTAREA' || target.tagName === 'SELECT';
      if (typing || mod || event.altKey || state.paletteOpen || state.newSessionOpen) return;
      if (key === 'n') { event.preventDefault(); state.set({ newSessionOpen: true }); return; }
      if (key === 'j' || key === 'k') {
        // Move through the sidebar in the order it is shown.
        const ids = visibleSessionIds();
        const at = ids.indexOf(state.panes[state.focused]);
        const next = ids[Math.max(0, Math.min(ids.length - 1, at + (key === 'j' ? 1 : -1)))];
        if (next) {
          state.open(next);
          document.querySelector(`[data-session="${next}"]`)?.scrollIntoView({ block: 'nearest' });
        }
        return;
      }
      if (/^[1-9]$/.test(key)) {
        // Number keys answer the open question in the focused session.
        const button = document.querySelectorAll<HTMLButtonElement>(`[data-pane="${state.focused}"] [data-option]`)[Number(key) - 1];
        button?.click();
      }
    };
    window.addEventListener('keydown', onKey);
    return () => window.removeEventListener('keydown', onKey);
  }, []);
}

export function App() {
  const panes = useApp(state => state.panes);
  const focused = useApp(state => state.focused);
  const sidebarOpen = useApp(state => state.sidebarOpen);
  const panel = useApp(state => state.panel);
  const terminalOpen = useApp(state => state.terminalOpen);
  const paletteOpen = useApp(state => state.paletteOpen);
  const newSessionOpen = useApp(state => state.newSessionOpen);
  const theme = useApp(state => state.theme);
  const toast = useApp(state => state.toast);
  const current = panes[focused] ?? panes[0];
  useShortcuts();
  useEffect(() => {
    document.documentElement.dataset.theme = theme;
  }, [theme]);

  return (
    <div className="flex h-full flex-col">
      <TitleBar />
      <div className="flex min-h-0 flex-1">
        {sidebarOpen && <Sidebar />}
        <div className="flex min-w-0 flex-1 flex-col">
          <div className="flex min-h-0 flex-1">
            <div className="flex min-w-0 flex-1">
              {panes.map((id, index) => (
                <div key={index + ':' + id} data-pane={index} className="flex min-w-0 flex-1">
                  <Conversation sessionId={id} paneIndex={index} />
                </div>
              ))}
            </div>
            {panel && <RightPanel sessionId={current} />}
          </div>
          {terminalOpen && <TerminalDrawer sessionId={current} />}
        </div>
      </div>
      <StatusBar />
      {paletteOpen && <CommandPalette />}
      {newSessionOpen && <NewSession />}
      {toast && <div className="fixed bottom-10 left-1/2 z-50 -translate-x-1/2 rounded-md border border-line bg-raised px-3 py-2 shadow-xl">{toast}</div>}
    </div>
  );
}
