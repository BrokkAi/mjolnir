// Window state that belongs to the desktop shell and to nothing else: which
// panels are open, how the sidebar is grouped, and the second pane of a split.
// The first pane's session is the web stores' route, which stays its owner.

import { create } from 'zustand';
import type { SessionRow } from '@/api/types';
import { type Route, useUiStore } from '@/stores/useUiStore';

export type GroupBy = 'attention' | 'project' | 'target';
export type PanelMode = 'changes' | 'review' | 'agents' | 'info';
export type ConversationTarget = string | Extract<Route, { name: 'conversation' }>;

export function openPriority(target?: { tab?: 'activity' | 'decisions' | null; decisionId?: string | null }): void {
  const desktop = useDesktop.getState();
  if (desktop.paletteOpen || desktop.shortcutsOpen) desktop.set({ paletteOpen: false, shortcutsOpen: false });
  const ui = useUiStore.getState();
  const decisionId = target?.decisionId ?? null;
  if (decisionId) ui.setPriorityTab('decisions');
  else if (target?.tab) ui.setPriorityTab(target.tab);
  ui.setPendingDecisionId(decisionId);
  ui.navigate({ name: 'priority' });
}

interface Saved {
  groupBy: GroupBy;
  sidebarOpen: boolean;
  panel: PanelMode | null;
  sidebarWidth: number;
  splitPercent: number;
  panelWidth: number;
  /** Height of the terminal drawer, in pixels. */
  terminalHeight: number;
}

const KEY = 'mj-desktop-layout';
const DEFAULTS: Saved = { groupBy: 'attention', sidebarOpen: true, panel: null, sidebarWidth: 320, splitPercent: 50, panelWidth: 520, terminalHeight: 280 };

// Keep both panes reachable even when the window changes size.
export const SPLIT_MIN = 20;
export const SPLIT_MAX = 100 - SPLIT_MIN;
export function splitPosition(percent: number): number {
  return Number.isFinite(percent) ? Math.max(SPLIT_MIN, Math.min(SPLIT_MAX, Math.round(percent))) : DEFAULTS.splitPercent;
}

function load(): Saved {
  try {
    const saved = { ...DEFAULTS, ...(JSON.parse(localStorage.getItem(KEY) ?? '{}') as Partial<Saved>) };
    return { ...saved, splitPercent: splitPosition(saved.splitPercent) };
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
  /** The conversation route in the second pane, when the view is split. */
  splitRoute: Extract<Route, { name: 'conversation' }> | null;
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

  open: (target: ConversationTarget, inSplit?: boolean) => void;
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
  splitRoute: null,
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

  open(target, inSplit) {
    const destination = typeof target === 'string' ? { name: 'conversation' as const, sessionId: target } : target;
    const id = destination.sessionId;
    const { focused, splitRoute } = get();
    const route = useUiStore.getState().route;
    const mainId = route.name === 'conversation' ? route.sessionId : null;
    if (inSplit && mainId && mainId !== id) {
      set({ splitRoute: destination, focused: 'split' });
      return;
    }
    if (!inSplit && focused === 'split' && splitRoute && mainId) {
      if (id !== mainId) set({ splitRoute: destination });
      return;
    }
    useUiStore.getState().navigate(destination);
  },
  closeSplit() {
    set({ splitRoute: null, focused: 'main' });
  },
  focus(pane) {
    if (get().focused !== pane) set({ focused: pane });
  },
  set(patch) {
    set(patch);
    const { groupBy, sidebarOpen, panel, sidebarWidth, splitPercent, panelWidth, terminalHeight } = get();
    try {
      localStorage.setItem(KEY, JSON.stringify({ groupBy, sidebarOpen, panel, sidebarWidth, splitPercent, panelWidth, terminalHeight } satisfies Saved));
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
  const splitId = useDesktop(state => state.splitRoute?.sessionId ?? null);
  const focused = useDesktop(state => state.focused);
  return focused === 'split' && splitId ? splitId : mainId;
}
