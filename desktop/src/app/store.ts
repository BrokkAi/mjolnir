// Window state that belongs to the desktop shell and to nothing else: which
// panels are open, how the sidebar is grouped, and the second pane of a split.
// The first pane's session is the web stores' route, which stays its owner.

import { create } from 'zustand';
import type { SessionRow } from '@/api/types';
import { useUiStore } from '@/stores/useUiStore';

export type GroupBy = 'attention' | 'project' | 'target';
export type PanelMode = 'changes' | 'review' | 'agents' | 'info';

export function openPriority(target?: { tab?: 'activity' | 'decisions' | null; decisionId?: string | null }): void {
  const desktop = useDesktop.getState();
  if (desktop.paletteOpen || desktop.shortcutsOpen) desktop.set({ paletteOpen: false, shortcutsOpen: false });
  const ui = useUiStore.getState();
  const decisionId = target?.decisionId;
  if (decisionId) ui.setPriorityTab('decisions');
  else if (target?.tab) ui.setPriorityTab(target.tab);
  if (decisionId) {
    ui.setActiveDecisionId(decisionId);
    ui.setPriorityAnchor('decisions', { key: `decision:${decisionId}`, offset: 64 });
  }
  ui.navigate({ name: 'priority' });
  if (!decisionId) return;
  requestAnimationFrame(() => {
    const main = document.querySelector('main');
    const card = Array.from(document.querySelectorAll<HTMLElement>('[data-decision-id]'))
      .find(element => element.dataset.decisionId === decisionId);
    if (!main || !card || !main.contains(card)) return;
    const group = card.closest('[data-decision-session-group]');
    const anchor = group?.querySelector('[data-decision-id]') === card && group ? group : card;
    const barHeight = main.querySelector('[role="navigation"]')?.getBoundingClientRect().height ?? 0;
    main.scrollTop += anchor.getBoundingClientRect().top - main.getBoundingClientRect().top - barHeight;
    card.querySelector<HTMLElement>('article')?.focus({ preventScroll: true });
  });
}

interface Saved {
  groupBy: GroupBy;
  sidebarOpen: boolean;
  panel: PanelMode | null;
  sidebarWidth: number;
  panelWidth: number;
  /** Height of the terminal drawer, in pixels. */
  terminalHeight: number;
}

const KEY = 'mj-desktop-layout';
const DEFAULTS: Saved = { groupBy: 'attention', sidebarOpen: true, panel: null, sidebarWidth: 320, panelWidth: 520, terminalHeight: 280 };

function load(): Saved {
  try {
    return { ...DEFAULTS, ...(JSON.parse(localStorage.getItem(KEY) ?? '{}') as Partial<Saved>) };
  } catch {
    return DEFAULTS;
  }
}

/** An open session actions menu: whose it is, what opened it, and where it hangs. */
export interface SessionMenuAnchor {
  sessionId: string;
  row?: SessionRow;
  /** A row's menu also offers what the conversation header shows as buttons. */
  from: 'row' | 'header';
  x: number;
  y: number;
  /** `end` hangs the menu's right edge from x (under a button); `start` its left edge (at the pointer). */
  align: 'start' | 'end';
}

interface DesktopState extends Saved {
  /** The session in the second pane, when the view is split. */
  splitId: string | null;
  focused: 'main' | 'split';
  filter: string;
  /** Explicit fold choices; absent means "use the default for this row". */
  collapsed: Record<string, boolean>;
  /** The terminal drawer is showing. Closing it hides the terminals; their shells run on. */
  terminalOpen: boolean;
  /** Sessions whose terminal was opened in this window, each in its own frame. */
  terminals: string[];
  paletteOpen: boolean;
  phoneOpen: boolean;
  shortcutsOpen: boolean;
  /** The one open session actions menu, whichever control opened it. */
  sessionMenu: SessionMenuAnchor | null;
  /** The session whose Push branch dialog is open. It outlives the menu that opened it. */
  pushBranchFor: string | null;

  open: (id: string, inSplit?: boolean) => void;
  closeSplit: () => void;
  focus: (pane: 'main' | 'split') => void;
  set: (patch: Partial<DesktopState>) => void;
  setCollapsed: (key: string, value: boolean) => void;
  /** Start a shell for the session unless it has one. */
  openTerminal: (id: string) => void;
  /** Remove the session's terminal frame, once its shell has been ended or its session has stopped. */
  endTerminal: (id: string) => void;
}

export const useDesktop = create<DesktopState>((set, get) => ({
  ...load(),
  splitId: null,
  focused: 'main',
  filter: '',
  collapsed: {},
  terminalOpen: false,
  terminals: [],
  paletteOpen: false,
  phoneOpen: false,
  shortcutsOpen: false,
  sessionMenu: null,
  pushBranchFor: null,

  open(id, inSplit) {
    const { focused, splitId } = get();
    const route = useUiStore.getState().route;
    const mainId = route.name === 'conversation' ? route.sessionId : null;
    if (inSplit && mainId && mainId !== id) {
      set({ splitId: id, focused: 'split' });
      return;
    }
    if (!inSplit && focused === 'split' && splitId && mainId) {
      if (id !== mainId) set({ splitId: id });
      return;
    }
    if (id === splitId) set({ splitId: null });
    set({ focused: 'main' });
    useUiStore.getState().navigate({ name: 'conversation', sessionId: id });
  },
  closeSplit() {
    set({ splitId: null, focused: 'main' });
  },
  focus(pane) {
    if (get().focused !== pane) set({ focused: pane });
  },
  set(patch) {
    set(patch);
    const { groupBy, sidebarOpen, panel, sidebarWidth, panelWidth, terminalHeight } = get();
    try {
      localStorage.setItem(KEY, JSON.stringify({ groupBy, sidebarOpen, panel, sidebarWidth, panelWidth, terminalHeight } satisfies Saved));
    } catch {
      // Layout is a convenience; a full or disabled store only loses it.
    }
  },
  setCollapsed(key, value) {
    set({ collapsed: { ...get().collapsed, [key]: value } });
  },
  openTerminal(id) {
    if (!get().terminals.includes(id)) set({ terminals: [...get().terminals, id] });
  },
  endTerminal(id) {
    set({ terminals: get().terminals.filter(item => item !== id) });
  },
}));

/** The session the side panel and the terminal drawer describe: the focused pane's. */
export function useFocusedSessionId(): string | null {
  const mainId = useUiStore(state => (state.route.name === 'conversation' ? state.route.sessionId : null));
  const splitId = useDesktop(state => state.splitId);
  const focused = useDesktop(state => state.focused);
  return focused === 'split' && splitId ? splitId : mainId;
}
