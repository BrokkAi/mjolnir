import { create } from 'zustand';
import { sessions as fixtureSessions, transcriptFor, type Attention, type Session, type TranscriptItem } from './mock/fixtures';

export type GroupBy = 'attention' | 'project' | 'host';
export type PanelMode = 'changes' | 'review' | 'both' | 'agents';

interface State {
  sessions: Session[];
  transcripts: Record<string, TranscriptItem[]>;
  /** One or two conversation panes, each showing a session. */
  panes: string[];
  focused: number;
  groupBy: GroupBy;
  filter: string;
  collapsed: Record<string, boolean>;
  sidebarOpen: boolean;
  panel: PanelMode | null;
  terminalOpen: boolean;
  paletteOpen: boolean;
  newSessionOpen: boolean;
  theme: 'dark' | 'light';
  toast: string | null;

  open(id: string, inSplit?: boolean): void;
  closePane(index: number): void;
  focus(index: number): void;
  toggleSplit(): void;
  set(patch: Partial<State>): void;
  toggleCollapsed(id: string): void;
  send(id: string, text: string): void;
  answer(id: string, questionId: string, answer: string): void;
  notify(text: string): void;
}

const RANK: Record<Attention, number> = {
  needs_input: 0,
  failed: 1,
  important: 2,
  unread: 3,
  working: 4,
  unreachable: 5,
  idle: 6,
};

export function rank(attention: Attention): number {
  return RANK[attention];
}

export function childrenOf(sessions: Session[], id: string): Session[] {
  return sessions.filter(session => session.parentId === id);
}

/** A parent sorts by the most urgent state in its tree, so a child that needs
    the person lifts the whole tree. The daemon computes each session's own
    attention; the mock only takes the minimum. */
export function treeAttention(sessions: Session[], session: Session): Attention {
  return childrenOf(sessions, session.id).reduce<Attention>(
    (best, child) => (rank(child.attention) < rank(best) ? child.attention : best),
    session.attention,
  );
}

/** Sub-agents are folded away until one of them needs the person; a click on
    the chevron overrides that either way. */
export function isCollapsed(state: Pick<State, 'sessions' | 'collapsed'>, id: string): boolean {
  const chosen = state.collapsed[id];
  if (chosen !== undefined) return chosen;
  return !childrenOf(state.sessions, id).some(child => rank(child.attention) <= 2);
}

function withTranscript(state: State, id: string): TranscriptItem[] {
  const session = state.sessions.find(item => item.id === id)!;
  return state.transcripts[id] ?? transcriptFor(session);
}

export const useApp = create<State>((set, get) => ({
  sessions: fixtureSessions,
  transcripts: {},
  panes: ['contract'],
  focused: 0,
  groupBy: 'attention',
  filter: '',
  collapsed: {},
  sidebarOpen: true,
  panel: 'changes',
  terminalOpen: false,
  paletteOpen: false,
  newSessionOpen: false,
  theme: 'dark',
  toast: null,

  open(id, inSplit) {
    const { panes, focused, sessions } = get();
    // Opening an unread session reads it.
    const next = sessions.map(session =>
      session.id === id && session.attention === 'unread' ? { ...session, attention: 'idle' as const } : session,
    );
    if (inSplit) {
      const other = panes[0] === id ? panes[1] ?? panes[0] : panes[0];
      set({ sessions: next, panes: [other, id], focused: 1 });
      return;
    }
    const updated = [...panes];
    updated[focused] = id;
    set({ sessions: next, panes: updated });
  },
  closePane(index) {
    const { panes } = get();
    if (panes.length < 2) return;
    set({ panes: panes.filter((_, i) => i !== index), focused: 0 });
  },
  focus(index) {
    set({ focused: index });
  },
  toggleSplit() {
    const { panes, sessions } = get();
    if (panes.length === 2) {
      set({ panes: [panes[get().focused]], focused: 0 });
      return;
    }
    const other = sessions.find(session => session.id !== panes[0] && !session.parentId);
    if (other) set({ panes: [panes[0], other.id], focused: 1 });
  },
  set(patch) {
    set(patch);
  },
  toggleCollapsed(id) {
    const state = get();
    const now = id.startsWith('group:') ? !!state.collapsed[id] : isCollapsed(state, id);
    set({ collapsed: { ...state.collapsed, [id]: !now } });
  },
  send(id, text) {
    const state = get();
    set({
      transcripts: {
        ...state.transcripts,
        [id]: [...withTranscript(state, id), { kind: 'user', text }, { kind: 'tool', tool: 'search', title: 'Working…', status: 'running' }],
      },
      sessions: state.sessions.map(session =>
        session.id === id ? { ...session, attention: 'working', snippet: 'Working…', age: 'now' } : session,
      ),
    });
  },
  answer(id, questionId, answer) {
    const state = get();
    set({
      transcripts: {
        ...state.transcripts,
        [id]: [
          ...withTranscript(state, id).map(item =>
            item.kind === 'question' && item.id === questionId ? { ...item, answer } : item,
          ),
          { kind: 'tool', tool: 'search', title: 'Continuing…', status: 'running' },
        ],
      },
      sessions: state.sessions.map(session =>
        session.id === id ? { ...session, attention: 'working', snippet: 'Continuing after your answer', age: 'now' } : session,
      ),
    });
  },
  notify(text) {
    set({ toast: text });
    window.setTimeout(() => {
      if (get().toast === text) set({ toast: null });
    }, 2600);
  },
}));

export function useSession(id: string): Session {
  return useApp(state => state.sessions.find(session => session.id === id)!);
}

export function useTranscript(id: string): TranscriptItem[] {
  const stored = useApp(state => state.transcripts[id]);
  const session = useSession(id);
  return stored ?? transcriptFor(session);
}
