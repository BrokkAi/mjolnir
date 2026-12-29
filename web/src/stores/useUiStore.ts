// UI-only state: the hash route, theme, mobile drawer, the back-layer stack
// and toasts. Nothing here talks to the daemon.
//
// The URL is the state. Back, Forward, reload and a shared link work because
// nothing but `navigate` writes `location.hash` and every screen renders from
// the parsed route. Hash formats match the previous viewer so bookmarks and
// push-notification links keep working.

import { useEffect } from 'react';
import { create } from 'zustand';
import type { DecisionCard } from '../api/types';

/* -------------------------------------------------------------------------- */
/* Routes                                                                     */
/* -------------------------------------------------------------------------- */

export type ChildKind = 'reviewer';

export type Route =
  | { name: 'priority'; image?: { decisionId: string; artifactId: string; natural: boolean } }
  /** The dashboard of one workspace, or of one parent's children. */
  | { name: 'workspace'; workspaceId?: string; subagentParentId?: string; childKind?: ChildKind }
  | {
      name: 'conversation';
      sessionId: string;
      subagentParentId?: string;
      childKind?: ChildKind;
      from?: 'priority';
    }
  | { name: 'new'; workspaceId: string }
  | {
      name: 'resume';
      workspaceId: string;
      sessionId?: string;
      wikiId?: string;
      from?: 'priority';
    }
  | { name: 'move'; workspaceId: string; sessionId: string }
  | { name: 'targets' }
  | { name: 'quota' }
  | { name: 'usage' }
  | { name: 'settings'; path: string[] };

/**
 * A Decision Card's interaction state: the highlighted option, the Quick Reply
 * text, and whether it can be answered. One owner for all of it, so a card that
 * remounts (Open Session and Back, or a filter change) neither loses the draft
 * nor offers a second submission once the first has started.
 */
export interface DecisionDraft {
  askId?: string;
  selected: string | null;
  draft: string;
  /**
   * What blocks a new request. A symbol is the request in flight, and only that
   * request may settle this draft. 'answered' means the daemon accepted an
   * answer; the draft then stays until the card leaves the list.
   */
  pending: symbol | 'answered' | null;
  error: string | null;
}

const EMPTY_DRAFT: DecisionDraft = { selected: null, draft: '', pending: null, error: null };

/**
 * Parse a daemon-prefixed reviewer question id (`review.<role>.<inner>`),
 * mirroring `wiretypes.ParseReviewerQuestionID`.
 */
export function parseReviewerQuestionId(id: string | undefined): { role: string; inner: string } | null {
  if (!id || !id.startsWith('review.')) return null;
  const rest = id.slice('review.'.length);
  const dot = rest.indexOf('.');
  if (dot <= 0 || dot === rest.length - 1) return null;
  return { role: rest.slice(0, dot), inner: rest.slice(dot + 1) };
}

/**
 * Shared submission state for one pending elicitation/permission request,
 * keyed canonically so switching between Activity, Decisions, Conversation,
 * or between a reviewed parent's `review.<child>.<inner>` projection and the
 * reviewer child's raw `<inner>` projection neither loses in-flight state nor
 * offers an already-answered permission a second time.
 */
export interface ElicitationSubmission {
  status: 'submitting' | 'answered' | 'error';
  error?: string;
}

export function elicitationSubmissionKey(sessionId: string, requestId: string): string {
  const reviewer = parseReviewerQuestionId(requestId);
  if (reviewer) {
    return `${reviewer.role}:${reviewer.inner}`;
  }
  return `${sessionId}:${requestId}`;
}

export interface PriorityAnchor {
  key: string;
  offset: number;
}

/** Priority's two views: everything chronologically, or Decision Cards grouped by session. */
export type PriorityTab = 'activity' | 'notifications';

const ID = '[A-Za-z0-9_-]+';
const ROUTE_PATTERNS: [RegExp, (m: string[]) => Route][] = [
  [new RegExp(`^subagents/(${ID})/(${ID})$`), ([p, s]) => ({ name: 'conversation', sessionId: s, subagentParentId: p })],
  [new RegExp(`^subagents/(${ID})$`), ([p]) => ({ name: 'workspace', subagentParentId: p })],
  [new RegExp(`^reviewers/(${ID})/(${ID})$`), ([p, s]) => ({ name: 'conversation', sessionId: s, subagentParentId: p, childKind: 'reviewer' })],
  [new RegExp(`^reviewers/(${ID})$`), ([p]) => ({ name: 'workspace', subagentParentId: p, childKind: 'reviewer' })],
  [new RegExp(`^workspace/(${ID})/new$`), ([w]) => ({ name: 'new', workspaceId: w })],
  [new RegExp(`^workspace/(${ID})/resume/archive/(${ID})$`), ([w, wiki]) => ({ name: 'resume', workspaceId: w, wikiId: wiki })],
  [new RegExp(`^workspace/(${ID})/resume/(${ID})$`), ([w, s]) => ({ name: 'resume', workspaceId: w, sessionId: s })],
  [new RegExp(`^workspace/(${ID})/resume$`), ([w]) => ({ name: 'resume', workspaceId: w })],
  [new RegExp(`^workspace/(${ID})/move/(${ID})$`), ([w, s]) => ({ name: 'move', workspaceId: w, sessionId: s })],
  [new RegExp(`^workspace/(${ID})$`), ([w]) => ({ name: 'workspace', workspaceId: w })],
  [new RegExp(`^conversation/(${ID})$`), ([s]) => ({ name: 'conversation', sessionId: s })],
  // Routes opened from the Priority screen carry that origin for Back.
  // `#notifications` is the old name of Priority; bookmarks and Web Push URLs
  // still use it, so it parses to the same routes. Only `#priority` is written.
  // ':' cannot occur in a workspace or session ID.
  [/^priority\/decision:([^/]+\/[^/]+)\/(fit|100)$/, ([path, zoom]) => {
    const [decisionId, artifactId] = decodedSegments('/' + path);
    return { name: 'priority', image: decisionId && artifactId ? { decisionId, artifactId, natural: zoom === '100' } : undefined };
  }],
  [new RegExp(`^(?:priority|notifications)/(${ID})/(${ID})$`), ([w, s]) => ({ name: 'resume', workspaceId: w, sessionId: s, from: 'priority' })],
  [new RegExp(`^(?:priority|notifications)/(${ID})$`), ([s]) => ({ name: 'conversation', sessionId: s, from: 'priority' })],
  [/^(?:priority|notifications)$/, () => ({ name: 'priority' })],
  [/^targets$/, () => ({ name: 'targets' })],
  [/^quota$/, () => ({ name: 'quota' })],
  [/^usage$/, () => ({ name: 'usage' })],
  // A settings path names keys the user chose, so each segment is URI-encoded.
  [/^settings((?:\/[^/]*)*)$/, ([rest]) => ({ name: 'settings', path: decodedSegments(rest ?? '') })],
];

function decodedSegments(rest: string): string[] {
  try {
    return rest.split('/').slice(1).map(decodeURIComponent);
  } catch {
    return [];
  }
}

/** Parse `location.hash`. Accepts `#conversation/x` and `#/conversation/x`. An empty or unknown hash is the default workspace route. */
export function parseRoute(hash: string): Route {
  const path = hash.replace(/^#\/?/, '');
  for (const [pattern, build] of ROUTE_PATTERNS) {
    const match = pattern.exec(path);
    if (match) return build(match.slice(1));
  }
  return { name: 'workspace' };
}

/** Whether the hash names no screen, so the app picks one. */
export function isImplicitRoute(hash: string): boolean {
  const path = hash.replace(/^#\/?/, '');
  return !ROUTE_PATTERNS.some(([pattern]) => pattern.test(path));
}

export function routeHash(route: Route): string {
  if ('subagentParentId' in route && route.subagentParentId) {
    const prefix = route.childKind === 'reviewer' ? 'reviewers' : 'subagents';
    return route.name === 'conversation'
      ? `#${prefix}/${route.subagentParentId}/${route.sessionId}`
      : `#${prefix}/${route.subagentParentId}`;
  }
  switch (route.name) {
    case 'new':
      return `#workspace/${route.workspaceId}/new`;
    case 'resume':
      if (route.from === 'priority' && route.sessionId) {
        return `#priority/${route.workspaceId}/${route.sessionId}`;
      }
      if (route.wikiId) return `#workspace/${route.workspaceId}/resume/archive/${route.wikiId}`;
      return route.sessionId
        ? `#workspace/${route.workspaceId}/resume/${route.sessionId}`
        : `#workspace/${route.workspaceId}/resume`;
    case 'move':
      return `#workspace/${route.workspaceId}/move/${route.sessionId}`;
    case 'conversation':
      return route.from === 'priority'
        ? `#priority/${route.sessionId}`
        : `#conversation/${route.sessionId}`;
    case 'priority':
      return route.image
        ? `#priority/decision:${encodeURIComponent(route.image.decisionId)}/${encodeURIComponent(route.image.artifactId)}/${route.image.natural ? '100' : 'fit'}`
        : '#priority';
    case 'targets':
      return '#targets';
    case 'quota':
      return '#quota';
    case 'usage':
      return '#usage';
    case 'settings':
      return `#settings${route.path.map(key => `/${encodeURIComponent(key)}`).join('')}`;
    case 'workspace':
      return route.workspaceId ? `#workspace/${route.workspaceId}` : '';
  }
}

/** Top-level screens: the ones the bottom navigation and the drawer switch between. */
export function isTopLevelRoute(route: Route): boolean {
  return (
    route.name === 'priority' ||
    route.name === 'workspace' ||
    route.name === 'targets' ||
    route.name === 'quota' ||
    route.name === 'usage' ||
    route.name === 'settings'
  );
}

/* -------------------------------------------------------------------------- */
/* Theme                                                                      */
/* -------------------------------------------------------------------------- */

export type Theme = 'system' | 'dark' | 'light';
const THEME_KEY = 'mj-theme';

function readTheme(): Theme {
  try {
    const stored = localStorage.getItem(THEME_KEY);
    if (stored === 'dark' || stored === 'light' || stored === 'system') return stored;
  } catch {
    // Storage can be unavailable (private mode); the default applies.
  }
  return 'system';
}

/** Apply without an inline pre-paint script: the stylesheet defaults to dark and follows `prefers-color-scheme` until this runs. */
export function applyTheme(theme: Theme): void {
  const root = document.documentElement;
  if (theme === 'system') root.removeAttribute('data-theme');
  else root.setAttribute('data-theme', theme);
}

/* -------------------------------------------------------------------------- */
/* Back layers                                                                */
/* -------------------------------------------------------------------------- */

interface BackLayer {
  id: number;
  close: () => void;
}

/* -------------------------------------------------------------------------- */
/* Toasts                                                                     */
/* -------------------------------------------------------------------------- */

export type ToastKind = 'info' | 'success' | 'error';

export interface Toast {
  id: number;
  kind: ToastKind;
  text: string;
}

/* -------------------------------------------------------------------------- */
/* Store                                                                      */
/* -------------------------------------------------------------------------- */

export interface ReplyDraft {
  draft: string;
  pending?: boolean;
  error?: string | null;
  editGen?: number;
  pendingCommandId?: string | null;
}

interface UiState {
  route: Route;
  /**
   * The page opened on a hash that names no screen, and the shell has not yet
   * chosen the first one. Once a screen is chosen this never becomes true again.
   */
  implicitRoute: boolean;
  theme: Theme;
  selectedWorkspaceId: string | null;
  setSelectedWorkspaceId: (id: string | null) => void;
  /** Priority view state that survives opening a session and coming Back. */
  priorityTab: PriorityTab;
  setPriorityTab: (tab: PriorityTab) => void;
  /** The decision Previous and Next step from; it survives Open Session and Back. */
  activeDecisionId: string | null;
  setActiveDecisionId: (id: string | null) => void;
  /** A requested decision to scroll to and activate once its card renders in Priority → Decisions. */
  pendingDecisionId: string | null;
  setPendingDecisionId: (id: string | null) => void;
  /** Deferred Priority items in FIFO order. */
  skippedPriorityIds: string[];
  skipPriority: (id: string) => void;
  replyDrafts: Record<string, ReplyDraft>;
  setReplyDraft: (key: string, patch: Partial<ReplyDraft>) => void;
  decisionDrafts: Record<string, DecisionDraft>;
  setDecisionDraft: (decisionId: string, patch: Partial<DecisionDraft>) => void;
  /** Forget answered decisions whose card is no longer among `cards`. */
  retireAnsweredDecisions: (cards: readonly DecisionCard[]) => void;
  /** Elicitation/permission submission state by canonical `${holderSessionId}:${requestId}`. */
  elicitationSubmissions: Record<string, ElicitationSubmission>;
  setElicitationSubmission: (
    sessionId: string,
    requestId: string,
    submission: ElicitationSubmission | null,
  ) => void;
  pruneElicitationSubmissions: (isLive: (key: string) => boolean) => void;
  /**
   * Drop what the signed-in viewer typed, sent or deferred. A request still in
   * flight finds its entry gone and must not write it back.
   */
  clearViewerState: () => void;
  /** Per tab: the Priority entry in view, and its distance below the top of the scrollport. */
  priorityAnchor: Record<PriorityTab, PriorityAnchor | null>;
  setPriorityAnchor: (tab: PriorityTab, anchor: PriorityAnchor | null) => void;
  priorityScrollTop: Record<PriorityTab, number>;
  setPriorityScrollTop: (tab: PriorityTab, scrollTop: number) => void;
  drawerOpen: boolean;
  layers: BackLayer[];
  toasts: Toast[];
  /**
   * The screen Add machine or Detect runtimes was chosen from, which Settings
   * offers to go back to once nothing there is unsaved. Leaving Settings by
   * any route clears it.
   */
  settingsReturn: Route | null;
  /**
   * The settings action another screen asked for, which Settings runs as soon
   * as the page offering it shows. Leaving Settings by any route clears it.
   */
  pendingSettingsAction: string | null;

  /** `replace` takes the place of the current history entry, so Back does not return to it. */
  navigate: (route: Route, options?: { replace?: boolean }) => void;
  /** Open Settings on the prompt for a new machine, remembering `from`. */
  addMachine: (from: Route) => void;
  /** Open Settings on Runtimes and run Detect runtimes, remembering `from`. */
  detectRuntimes: (from: Route) => void;
  /** Go to an app URL (from a notification) by its hash. */
  navigateToUrl: (url: string) => void;
  setTheme: (theme: Theme) => void;
  setDrawerOpen: (open: boolean) => void;
  /** Register an overlay the Back button and Escape should close. Returns the unregister function. */
  registerBackLayer: (close: () => void) => () => void;
  /** Close the topmost overlay. Returns whether one was open. */
  closeTopmostBackLayer: () => boolean;
  pushToast: (kind: ToastKind, text: string) => number;
  dismissToast: (id: number) => void;
}

let pendingNavigationHash: string | null = null;
let nextLayerId = 0;
let nextToastId = 0;
/** History entries the app pushed for layers and has since removed itself; their `popstate` is ignored. */
let suppressedPops = 0;
/** Layer ids whose history entry the browser already popped. */
const consumedLayers = new Set<number>();

function initialHash(): string {
  return typeof location === 'undefined' ? '' : location.hash;
}

export function readSelectedWorkspaceId(): string | null {
  try { return localStorage.getItem('mj.web.selected_workspace'); } catch { return null; }
}

function priorityTarget(route: Route) {
  if (route.name !== 'priority') return { pendingDecisionId: null };
  return route.image ? { priorityTab: 'notifications' as const, pendingDecisionId: route.image.decisionId } : {};
}

const initialRoute = parseRoute(initialHash());

export const useUiStore = create<UiState>((set, get) => ({
  route: initialRoute,
  implicitRoute: isImplicitRoute(initialHash()),
  theme: readTheme(),
  selectedWorkspaceId: readSelectedWorkspaceId(),
  setSelectedWorkspaceId: id => {
    try {
      if (id === null) localStorage.removeItem('mj.web.selected_workspace');
      else localStorage.setItem('mj.web.selected_workspace', id);
    } catch { /* The choice remains available for this page. */ }
    set({ selectedWorkspaceId: id });
  },
  priorityTab: 'activity',
  setPriorityTab: priorityTab =>
    set({
      priorityTab,
      ...(priorityTab === 'notifications' ? {} : { pendingDecisionId: null }),
    }),
  activeDecisionId: null,
  setActiveDecisionId: activeDecisionId => set({ activeDecisionId }),
  pendingDecisionId: null,
  ...priorityTarget(initialRoute),
  setPendingDecisionId: pendingDecisionId => set({ pendingDecisionId }),
  skippedPriorityIds: [],
  skipPriority: id => set(state => ({
    skippedPriorityIds: [...state.skippedPriorityIds.filter(existing => existing !== id), id],
  })),
  replyDrafts: {},
  setReplyDraft: (key, patch) => set(state => {
    const existing = state.replyDrafts[key] ?? { draft: '' };
    const editGen = patch.draft !== undefined && patch.draft !== existing.draft
      ? (existing.editGen ?? 0) + 1
      : existing.editGen;
    return { replyDrafts: { ...state.replyDrafts, [key]: { ...existing, ...patch, editGen } } };
  }),
  decisionDrafts: {},
  setDecisionDraft: (decisionId, patch) =>
    set(state => ({
      decisionDrafts: {
        ...state.decisionDrafts,
        [decisionId]: { ...EMPTY_DRAFT, ...state.decisionDrafts[decisionId], ...patch },
      },
    })),
  retireAnsweredDecisions: cards =>
    set(state => {
      const kept = Object.entries(state.decisionDrafts).filter(([id, draft]) =>
        draft.pending !== 'answered' || cards.some(card => card.decision_id === id));
      return kept.length === Object.keys(state.decisionDrafts).length ? state : { decisionDrafts: Object.fromEntries(kept) };
    }),
  elicitationSubmissions: {},
  setElicitationSubmission: (sessionId, requestId, submission) =>
    set(state => {
      const key = elicitationSubmissionKey(sessionId, requestId);
      if (submission === null) {
        if (!(key in state.elicitationSubmissions)) return state;
        const { [key]: _removed, ...rest } = state.elicitationSubmissions;
        return { elicitationSubmissions: rest };
      }
      return {
        elicitationSubmissions: {
          ...state.elicitationSubmissions,
          [key]: submission,
        },
      };
    }),
  pruneElicitationSubmissions: isLive =>
    set(state => {
      let changed = false;
      const next: Record<string, ElicitationSubmission> = {};
      for (const [key, entry] of Object.entries(state.elicitationSubmissions)) {
        if (entry.status !== 'submitting' && !isLive(key)) {
          changed = true;
          continue;
        }
        next[key] = entry;
      }
      return changed ? { elicitationSubmissions: next } : state;
    }),
  clearViewerState: () =>
    set({ skippedPriorityIds: [], replyDrafts: {}, decisionDrafts: {}, elicitationSubmissions: {} }),
  priorityAnchor: { activity: null, notifications: null },
  setPriorityAnchor: (tab, anchor) =>
    set(state => ({ priorityAnchor: { ...state.priorityAnchor, [tab]: anchor } })),
  priorityScrollTop: { activity: 0, notifications: 0 },
  setPriorityScrollTop: (tab, scrollTop) =>
    set(state => ({ priorityScrollTop: { ...state.priorityScrollTop, [tab]: scrollTop } })),
  drawerOpen: false,
  layers: [],
  toasts: [],
  settingsReturn: null,
  pendingSettingsAction: null,

  addMachine: from => {
    get().navigate({ name: 'settings', path: ['machines'] });
    set({ settingsReturn: from });
  },

  detectRuntimes: from => {
    get().navigate({ name: 'settings', path: ['targets'] });
    set({ settingsReturn: from, pendingSettingsAction: 'targets.detect' });
  },

  navigate: (route, options) => {
    const hash = routeHash(route);
    const changesHash = location.hash !== hash && !(hash === '' && location.hash === '');
    if (changesHash) {
      // Navigating retires overlays now, not at `hashchange`. A dialog that
      // navigates and then closes itself in the same tick would otherwise
      // still look open and `history.back()` over the new route.
      for (const layer of get().layers) consumedLayers.add(layer.id);
    }
    set({
      route,
      implicitRoute: false,
      drawerOpen: false,
      ...(changesHash ? { layers: [] } : {}),
      ...priorityTarget(route),
      ...(route.name === 'settings' ? {} : { settingsReturn: null, pendingSettingsAction: null }),
    });
    if (changesHash) {
      pendingNavigationHash = hash;
      // `history.replaceState` would fire no `hashchange`, which `installUiListeners` tracks.
      if (options?.replace) location.replace(hash || '#');
      else location.hash = hash;
    }
  },

  navigateToUrl: url => {
    let target: URL;
    try {
      target = new URL(url, location.origin);
    } catch {
      return;
    }
    if (target.origin !== location.origin) return;
    location.hash = target.hash;
    syncRouteFromLocation();
  },

  setTheme: theme => {
    try {
      localStorage.setItem(THEME_KEY, theme);
    } catch {
      // Not persisted; the choice still applies for this page.
    }
    applyTheme(theme);
    set({ theme });
  },

  setDrawerOpen: open => set({ drawerOpen: open }),

  registerBackLayer: close => {
    const id = ++nextLayerId;
    set(state => ({ layers: [...state.layers, { id, close }] }));
    history.pushState({ mjLayer: id }, '');
    return () => {
      const present = get().layers.some(layer => layer.id === id);
      if (!present) return;
      set(state => ({ layers: state.layers.filter(layer => layer.id !== id) }));
      if (consumedLayers.delete(id)) return;
      // Closed by the app: drop the history entry it pushed.
      suppressedPops += 1;
      history.back();
    };
  },

  closeTopmostBackLayer: () => {
    const { layers } = get();
    const top = layers[layers.length - 1];
    if (!top) return false;
    top.close();
    return true;
  },

  pushToast: (kind, text) => {
    const id = ++nextToastId;
    set(state => ({ toasts: [...state.toasts, { id, kind, text }] }));
    return id;
  },

  dismissToast: id => set(state => ({ toasts: state.toasts.filter(toast => toast.id !== id) })),
}));

/** Make the store's route match `location.hash` (called on `hashchange`). */
export function syncRouteFromLocation(): void {
  const route = parseRoute(location.hash);
  const current = useUiStore.getState();
  const implicit = current.implicitRoute && isImplicitRoute(location.hash);
  if (routeHash(current.route) === routeHash(route) && current.implicitRoute === implicit) return;
  useUiStore.setState({
    route,
    implicitRoute: implicit,
    drawerOpen: false,
    ...priorityTarget(route),
    ...(route.name === 'settings' ? {} : { settingsReturn: null, pendingSettingsAction: null }),
  });
}

/**
 * Wire the browser to the store: `hashchange`, Back for overlays, Escape and
 * the service worker's notification-open message. Returns the teardown.
 */
export function installUiListeners(): () => void {
  applyTheme(useUiStore.getState().theme);
  let lastHash = location.hash;

  const onHashChange = () => {
    // Navigating to another screen retires overlays without touching history.
    if (location.hash !== lastHash) {
      lastHash = location.hash;
      for (const layer of useUiStore.getState().layers) consumedLayers.add(layer.id);
      useUiStore.setState({ layers: [] });
    }
    if (pendingNavigationHash === location.hash && routeHash(useUiStore.getState().route) === location.hash) {
      pendingNavigationHash = null;
      return;
    }
    pendingNavigationHash = null;
    syncRouteFromLocation();
  };

  const onPopState = () => {
    if (suppressedPops > 0) {
      suppressedPops -= 1;
      return;
    }
    if (location.hash !== lastHash) return; // a route change; `hashchange` handles it
    const { layers } = useUiStore.getState();
    const top = layers[layers.length - 1];
    if (!top) return;
    // The browser already popped this layer's history entry.
    consumedLayers.add(top.id);
    top.close();
  };

  const onKeyDown = (event: KeyboardEvent) => {
    if (event.key !== 'Escape' || event.defaultPrevented) return;
    if (useUiStore.getState().closeTopmostBackLayer()) event.preventDefault();
  };

  const onServiceWorkerMessage = (event: MessageEvent) => {
    const data = event.data as { type?: unknown; url?: unknown } | null;
    if (data?.type === 'mj-notification-open' && typeof data.url === 'string') {
      useUiStore.getState().navigateToUrl(data.url);
    }
  };

  window.addEventListener('hashchange', onHashChange);
  window.addEventListener('popstate', onPopState);
  document.addEventListener('keydown', onKeyDown);
  navigator.serviceWorker?.addEventListener('message', onServiceWorkerMessage);
  return () => {
    window.removeEventListener('hashchange', onHashChange);
    window.removeEventListener('popstate', onPopState);
    document.removeEventListener('keydown', onKeyDown);
    navigator.serviceWorker?.removeEventListener('message', onServiceWorkerMessage);
  };
}

let pendingDecisionGuards = 0;
let removePendingDecisionListeners: (() => void) | null = null;

/** Cancel a deferred navigation on fresh user input without consuming it. */
export function listenForNavigationInput(cancel: () => void): () => void {
  if (typeof window === 'undefined') return () => {};
  const onKeyDown = (event: KeyboardEvent) => {
    if (event.key === 'Shift' || event.key === 'Control' || event.key === 'Alt' || event.key === 'Meta') return;
    // Send & Next can still be held while the destination loads.
    if (event.repeat && event.key === 'Enter') return;
    cancel();
  };
  window.addEventListener('wheel', cancel, { capture: true, passive: true });
  window.addEventListener('pointerdown', cancel, { capture: true, passive: true });
  window.addEventListener('touchstart', cancel, { capture: true, passive: true });
  window.addEventListener('keydown', onKeyDown, true);
  return () => {
    window.removeEventListener('wheel', cancel, true);
    window.removeEventListener('pointerdown', cancel, true);
    window.removeEventListener('touchstart', cancel, true);
    window.removeEventListener('keydown', onKeyDown, true);
  };
}

function syncPendingDecisionListeners(): void {
  if (typeof window === 'undefined') return;
  const { route, priorityTab, pendingDecisionId } = useUiStore.getState();
  const shouldListen =
    pendingDecisionGuards > 0 &&
    route.name === 'priority' &&
    priorityTab === 'notifications' &&
    pendingDecisionId !== null;
  if (shouldListen && !removePendingDecisionListeners) {
    removePendingDecisionListeners = listenForNavigationInput(() => useUiStore.getState().setPendingDecisionId(null));
  } else if (!shouldListen && removePendingDecisionListeners) {
    removePendingDecisionListeners();
    removePendingDecisionListeners = null;
  }
}

useUiStore.subscribe(syncPendingDecisionListeners);

/**
 * Cancel an armed `pendingDecisionId` jump on explicit user input anywhere in
 * the window, including while the Priority route is still lazy-loading. Only
 * enabled in signed-in shells (and standalone Priority mounts) so signing in
 * on a 401 prompt does not discard an incoming decision deep link.
 */
export function usePendingDecisionInputGuard(enabled = true): void {
  useEffect(() => {
    if (!enabled) return;
    pendingDecisionGuards += 1;
    syncPendingDecisionListeners();
    return () => {
      pendingDecisionGuards -= 1;
      syncPendingDecisionListeners();
    };
  }, [enabled]);
}
