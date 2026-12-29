// Per-session transcript cache.
//
// Opening a conversation shows whatever is cached at once. A request goes out
// only when the server's version for that session (latest sequence and
// presentation key, from the runtime stream) is unknown or ahead of the
// cache, and then only for what changed:
// `GET /conversations/{id}?after_seq=N&presentation_key=K`. Returning to an
// unchanged cached session sends nothing, and a stream delta about another
// session sends nothing.
//
// One owner decides whether a session needs a fetch: `needsSync`. Every
// trigger (open, a stream delta, a transition ending) asks it, and at most one
// request per session is in flight; triggers that arrive meanwhile coalesce
// into one follow-up.
//
// The daemon words part of every row in the language of the request, so the
// whole cache is in one language: a change of language starts it over.

import { create } from 'zustand';
import { ApiError, getConversation, getHistory } from '../api/client';
import { onLanguageChange } from '../l10n';
import type {
  BrowserTranscript,
  BrowserTranscriptEntry,
  ConversationVersion,
  HistoryEntry,
  HistoryPage,
  SessionRow,
  TranscriptCursor,
} from '../api/types';
import { selectDetailEpoch, selectSessionRow, useSessionStore } from './useSessionStore';

/** Sessions kept in memory. A phone holds a handful of open conversations; this bounds memory, not requests. */
export const TRANSCRIPT_CACHE_CAPACITY = 16;

export interface PendingLocalPrompt {
  commandId: string;
  text: string;
  createdAt: number;
}

export type TranscriptBlock = 'transitioning' | 'unavailable';

export interface CachedTranscript {
  id: string;
  entriesById: Record<string, BrowserTranscriptEntry>;
  /** Keys of `entriesById` in display order. */
  orderedIds: string[];
  latestSeq: number;
  presentationKey: string | null;
  windowStartSeq: number;
  /** Stored messages older than the live window, ascending by position. */
  olderItems: HistoryEntry[];
  /** Where the next older page starts; `null` until the first page is read. */
  historyCursor: TranscriptCursor | null;
  hasMoreHistory: boolean;
  /**
   * Incremented whenever the rendered window is replaced: a live/history mode
   * change, a disjoint stored-history refresh, or a live reset. An earlier page
   * requested against the old window is discarded, and the conversation scroll
   * never anchors across it.
   */
  historyEpoch: number;
  /**
   * Increases each time loading earlier messages adds visible rows above the
   * rendered ones. The conversation scroll anchors on its increase; refreshes,
   * window replacements and mode changes leave it alone.
   */
  olderPrepends: number;
  hasLoaded: boolean;
  /** True once `olderItems` holds the session's stored history rather than a live window. */
  historyLoaded: boolean;
  /** True when the session changed or reconnected after stored history was read. */
  historyStale: boolean;
  /** Loaded history still carries previews for a previous display setting. */
  displayStale: boolean;
  displayError: string | null;
  /** Session `latest_event_ordinal` observed when stored history was read, if known. */
  historyOrdinal: number | null;
  loading: boolean;
  loadingOlder: boolean;
  error: string | null;
  /** The server refused for a reason that ends on its own; a later stream change retries. */
  blocked: TranscriptBlock | null;
  pendingLocalPrompts: PendingLocalPrompt[];
}

export function combineConversationErrors(detailError: string | null | undefined, cached: CachedTranscript): string {
  const messages = [detailError, cached.error, cached.displayError];
  return [...new Set(messages.filter(Boolean))].join(' · ');
}

/** A row's stable identity: its durable id, else its start position. */
export function entryKey(entry: Pick<BrowserTranscriptEntry, 'stable_id' | 'id'>): string {
  return entry.stable_id ?? `ordinal:${entry.id}`;
}

export function emptyTranscript(id: string): CachedTranscript {
  return {
    id,
    entriesById: {},
    orderedIds: [],
    latestSeq: 0,
    presentationKey: null,
    windowStartSeq: 0,
    olderItems: [],
    historyCursor: null,
    hasMoreHistory: true,
    historyEpoch: 0,
    olderPrepends: 0,
    hasLoaded: false,
    historyLoaded: false,
    historyStale: false,
    displayStale: false,
    displayError: null,
    historyOrdinal: null,
    loading: false,
    loadingOlder: false,
    error: null,
    blocked: null,
    pendingLocalPrompts: [],
  };
}

/** Fold one `GET /conversations/{id}` answer into the cache. Pure. */
export function applyTranscriptResponse(
  cached: CachedTranscript,
  response: BrowserTranscript,
): CachedTranscript {
  const replace = response.reset || !cached.hasLoaded || cached.historyLoaded;
  // Replacing rows already on screen starts a new window; the first load does not.
  const newWindow = cached.historyLoaded || (response.reset && cached.hasLoaded);
  // The server owns row order: grouping can place a newer row before older collapsed ones.
  // A reset replaces the order with the response's; an increment keeps the cached order and
  // appends rows it has not seen, in the order the server listed them.
  const entriesById: Record<string, BrowserTranscriptEntry> = replace ? {} : { ...cached.entriesById };
  const orderedIds: string[] = replace ? [] : [...cached.orderedIds];
  for (const entry of response.entries) {
    const key = entryKey(entry);
    const existing = entriesById[key];
    if (!existing) orderedIds.push(key);
    if (!existing || entry.updated_seq >= existing.updated_seq) entriesById[key] = entry;
  }
  const answered = new Set(response.entries.map(entry => entry.command_id).filter(Boolean));
  return {
    ...cached,
    entriesById,
    orderedIds,
    latestSeq: response.latest_seq,
    presentationKey: response.presentation_key,
    windowStartSeq: response.window_start_seq,
    olderItems: cached.historyLoaded ? [] : cached.olderItems,
    displayStale: !cached.historyLoaded && cached.displayStale,
    displayError: cached.historyLoaded ? null : cached.displayError,
    historyCursor: cached.historyLoaded ? null : cached.historyCursor,
    hasMoreHistory: cached.historyLoaded ? true : cached.hasMoreHistory,
    historyEpoch: newWindow ? cached.historyEpoch + 1 : cached.historyEpoch,
    loadingOlder: newWindow ? false : cached.loadingOlder,
    hasLoaded: true,
    historyLoaded: false,
    historyStale: false,
    historyOrdinal: null,
    loading: false,
    error: null,
    blocked: null,
    pendingLocalPrompts: cached.pendingLocalPrompts.filter(prompt => !answered.has(prompt.commandId)),
  };
}

/** Position of the oldest live row; stored messages at or after it are already in the feed. */
export function oldestLivePosition(cached: CachedTranscript): number | null {
  let oldest: number | null = null;
  for (const key of cached.orderedIds) {
    const entry = cached.entriesById[key];
    if (!entry) continue;
    if (oldest === null || entry.id < oldest) oldest = entry.id;
  }
  return oldest;
}

/** Older stored messages that are not also live rows. */
export function visibleOlderItems(cached: CachedTranscript): HistoryEntry[] {
  const oldest = oldestLivePosition(cached);
  return oldest === null ? cached.olderItems : cached.olderItems.filter(item => item.position < oldest);
}

function isReadable(row: SessionRow | undefined): boolean {
  return Boolean(row && row.capabilities.open && !row.verdict.transition);
}

/**
 * A stopped sub-agent or reviewer: the daemon serves its stored history but no
 * live conversation (`read_history` without `open`).
 */
export function isHistoryOnly(row: SessionRow | undefined): boolean {
  return Boolean(row && row.capabilities.read_history && !row.capabilities.open);
}

function rowOrdinal(row: SessionRow | undefined): number | null {
  return row && row.detail !== false ? row.latest_event_ordinal : null;
}

export function isHistoryStale(cached: CachedTranscript, row: SessionRow | undefined): boolean {
  if (!cached.historyLoaded || cached.historyStale) return true;
  const ordinal = rowOrdinal(row);
  return ordinal !== null && cached.historyOrdinal !== null && ordinal > cached.historyOrdinal;
}

const utf8Encoder = new TextEncoder();

/** Match SQLite's default BINARY (UTF-8 byte) collation used by history cursors. */
function compareUtf8Binary(a: string, b: string): number {
  if (a === b) return 0;
  const ab = utf8Encoder.encode(a);
  const bb = utf8Encoder.encode(b);
  const len = Math.min(ab.length, bb.length);
  for (let i = 0; i < len; i += 1) {
    if (ab[i] !== bb[i]) return ab[i] - bb[i];
  }
  return ab.length - bb.length;
}

function compareHistoryOrder(
  a: Pick<HistoryEntry, 'position' | 'stable_id'>,
  b: Pick<HistoryEntry, 'position' | 'stable_id'>,
): number {
  return a.position - b.position || compareUtf8Binary(a.stable_id, b.stable_id);
}

/**
 * Merge a freshly fetched latest history page into an existing history-mode
 * window when the two windows overlap, preserving older pages the reader
 * already loaded without risking a silent gap. Disjoint refreshes (e.g. more
 * than one page arrived during a disconnect) or mode transitions replace the
 * window and advance `historyEpoch`.
 */
function mergeRefreshedHistory(
  current: CachedTranscript,
  page: HistoryPage,
): Pick<CachedTranscript, 'olderItems' | 'historyCursor' | 'hasMoreHistory' | 'historyEpoch' | 'loadingOlder'> {
  const sortedPage = [...page.items].sort(compareHistoryOrder);
  if (current.historyLoaded && current.olderItems.length > 0 && sortedPage.length > 0 && page.before !== null) {
    const existingIds = new Set(current.olderItems.map(item => item.stable_id));
    if (sortedPage.some(item => existingIds.has(item.stable_id))) {
      const oldestPage = sortedPage[0];
      const pageIds = new Set(sortedPage.map(item => item.stable_id));
      const preservedOlder = current.olderItems.filter(
        item => compareHistoryOrder(item, oldestPage) < 0 && !pageIds.has(item.stable_id),
      );
      const olderItems = [...preservedOlder, ...sortedPage];
      const currentIsOlderOrComplete =
        !current.hasMoreHistory ||
        (current.historyCursor !== null && compareHistoryOrder(current.historyCursor, page.before) <= 0);
      if (currentIsOlderOrComplete) {
        return {
          olderItems,
          historyCursor: current.historyCursor,
          hasMoreHistory: current.hasMoreHistory,
          historyEpoch: current.historyEpoch,
          loadingOlder: current.loadingOlder,
        };
      }
      return {
        olderItems,
        historyCursor: page.before,
        hasMoreHistory: true,
        historyEpoch: current.historyEpoch + 1,
        loadingOlder: false,
      };
    }
  }
  return {
    olderItems: sortedPage,
    historyCursor: page.before,
    hasMoreHistory: page.before !== null,
    historyEpoch: current.historyEpoch + 1,
    loadingOlder: false,
  };
}

interface TranscriptState {
  entries: Record<string, CachedTranscript>;
  /** Least recently used first. */
  order: string[];
  activeId: string | null;
  /** Additional open conversations watched alongside `activeId` (e.g. desktop split pane). */
  watchedIds: string[];

  openConversation: (id: string) => Promise<void>;
  closeConversation: () => void;
  watchConversation: (id: string) => Promise<void>;
  unwatchConversation: (id: string) => void;
  syncConversation: (id: string, options?: { force?: boolean }) => Promise<void>;
  loadEarlierHistory: (id: string) => Promise<void>;
  addOptimisticPrompt: (id: string, commandId: string, text: string) => void;
  removePendingPrompt: (id: string, commandId: string) => void;
  /** Drop optimistic prompts the session now lists in its queue: the queue shows them, not the transcript. */
  retireQueuedPrompts: (id: string, queuedIds: readonly string[]) => void;
  invalidateSession: (id: string) => void;
  /** Drop what the daemon sent for every conversation and read the open ones again. */
  reloadAll: () => void;
  clearAll: () => void;
}

const inflight = new Map<string, Promise<void>>();
const displayRequests = new Map<string, Promise<void>>();
const queued = new Map<string, { force: boolean }>();
/** Bumped when a session's cache is dropped or its display settings change. */
const epochs = new Map<string, number>();
const epochOf = (id: string) => epochs.get(id) ?? 0;
/**
 * Drop a session's cache generation: answers for the old cache are discarded,
 * and its running request no longer owns the in-flight or queued bookkeeping,
 * so it cannot clear or consume what a replacement request records there.
 */
function resetRequests(id: string) {
  epochs.set(id, epochOf(id) + 1);
  displayRequests.delete(id);
  inflight.delete(id);
  queued.delete(id);
}

function needsSync(cached: CachedTranscript | undefined, serverVersion: ConversationVersion | undefined): boolean {
  if (!cached) return false;
  return (
    !cached.hasLoaded ||
    !serverVersion ||
    serverVersion.latest_seq > cached.latestSeq ||
    (cached.presentationKey !== null && serverVersion.presentation_key !== cached.presentationKey)
  );
}

export const useTranscriptStore = create<TranscriptState>((set, get) => {
  const patch = (id: string, change: Partial<CachedTranscript> | ((c: CachedTranscript) => CachedTranscript)) =>
    set(state => {
      const current = state.entries[id];
      if (!current) return state;
      const next = typeof change === 'function' ? change(current) : { ...current, ...change };
      return { entries: { ...state.entries, [id]: next } };
    });

  const touch = (id: string) =>
    set(state => {
      const order = [...state.order.filter(other => other !== id), id];
      const entries = { ...state.entries };
      while (order.length > TRANSCRIPT_CACHE_CAPACITY) {
        const evict = order.findIndex(
          other => other !== state.activeId && other !== id && !state.watchedIds.includes(other),
        );
        if (evict < 0) break;
        const [gone] = order.splice(evict, 1);
        delete entries[gone];
        resetRequests(gone);
      }
      return { order, entries };
    });

  // Reread the loaded range, replacing rows by identity so a page boundary
  // shift cannot change pagination or erase a concurrent prepend.
  async function refreshDisplay(cached: CachedTranscript, epoch: number): Promise<void> {
    const { id, olderItems } = cached;
    // A live reset can cover some cached rows and uncover them later.
    const newest = olderItems[olderItems.length - 1];
    let before: TranscriptCursor | null = { position: newest.position + 1, stable_id: '' };
    const refreshed = new Map<string, HistoryEntry>();
    try {
      do {
        const page = await getHistory(id, { beforePosition: before.position, beforeId: before.stable_id });
        if (epochOf(id) !== epoch) return;
        for (const item of page.items) refreshed.set(item.stable_id, item);
        before = page.before;
      } while (before && compareHistoryOrder(before, olderItems[0]) > 0);
      // Keep any newer rows supplied by a concurrent stored-history read.
      const original = new Set(olderItems);
      patch(id, current => ({
        ...current,
        olderItems: current.olderItems.map(item =>
          original.has(item) ? refreshed.get(item.stable_id) ?? item : item,
        ),
        displayStale: false,
        displayError: null,
      }));
    } catch (error) {
      if (epochOf(id) === epoch && get().entries[id].displayStale) {
        patch(id, { displayError: error instanceof Error ? error.message : String(error) });
      }
    } finally {
      if (epochOf(id) === epoch) displayRequests.delete(id);
    }
  }

  /** Show a stopped session's stored history as its whole transcript. */
  async function loadStoredHistory(id: string, epoch: number): Promise<boolean> {
    const startState = useSessionStore.getState();
    const startRow = selectSessionRow(startState, id);
    const startDetailEpoch = selectDetailEpoch(startState, id);
    const startOrdinal = rowOrdinal(startRow);
    // This read covers any history-only trigger queued before it started. A new
    // trigger during the read remains queued and runs after it finishes.
    if (isHistoryOnly(startRow)) queued.delete(id);
    try {
      const page = await getHistory(id);
      if (epochOf(id) !== epoch) return true;
      const endState = useSessionStore.getState();
      const endRow = selectSessionRow(endState, id);
      // Session resumed while stored history was in flight: discard the stale history page.
      if (!startRow?.capabilities.open && endRow?.capabilities.open) {
        if (!queued.has(id) && isReadable(endRow) && openConversationIds(get()).includes(id)) {
          queued.set(id, { force: true });
        }
        if (!queued.has(id)) patch(id, { loading: false });
        return true;
      }
      const endOrdinal = rowOrdinal(endRow);
      const stale =
        (selectDetailEpoch(endState, id)) !== startDetailEpoch ||
        (endOrdinal !== null && startOrdinal !== null && endOrdinal > startOrdinal);
      patch(id, current => {
        const merged = mergeRefreshedHistory(current, page);
        // A replacement page only needs a display refresh if the merge
        // actually kept older rows from the previous display.
        const displayStale = current.displayStale && merged.olderItems.length > page.items.length;
        return {
          ...current,
          ...merged,
          displayStale,
          displayError: displayStale ? current.displayError : null,
          entriesById: {},
          orderedIds: [],
          latestSeq: 0,
          presentationKey: null,
          windowStartSeq: 0,
          hasLoaded: true,
          historyLoaded: true,
          historyStale: stale,
          historyOrdinal: startOrdinal,
          loading: false,
          error: null,
          blocked: null,
        };
      });
      if (stale && !queued.has(id) && openConversationIds(get()).includes(id)) {
        queued.set(id, { force: true });
      }
      return true;
    } catch (error) {
      if (epochOf(id) !== epoch) return true;
      const endRow = selectSessionRow(useSessionStore.getState(), id);
      if (!startRow?.capabilities.open && endRow?.capabilities.open) {
        if (!queued.has(id) && isReadable(endRow) && openConversationIds(get()).includes(id)) {
          queued.set(id, { force: true });
        }
        if (!queued.has(id)) patch(id, { loading: false });
        return true;
      }
      patch(id, { loading: false, error: error instanceof Error ? error.message : String(error) });
      return !(error instanceof ApiError && error.status === 401);
    }
  }

  async function fetchOnce(id: string, epoch: number): Promise<boolean> {
    const cached = get().entries[id];
    if (!cached) return true;
    patch(id, { loading: true, error: null });
    if (isHistoryOnly(selectSessionRow(useSessionStore.getState(), id))) {
      return loadStoredHistory(id, epoch);
    }
    try {
      const response = await getConversation(
        id,
        cached.hasLoaded && !cached.historyLoaded
          ? { afterSeq: cached.latestSeq, presentationKey: cached.presentationKey ?? undefined }
          : {},
      );
      if (epochOf(id) !== epoch) return true;
      // Session stopped while the live conversation request was in flight: discard it.
      if (isHistoryOnly(selectSessionRow(useSessionStore.getState(), id))) {
        if (!queued.has(id) && openConversationIds(get()).includes(id)) {
          queued.set(id, { force: true });
        }
        if (!queued.has(id)) patch(id, { loading: false });
        return true;
      }
      patch(id, current => applyTranscriptResponse(current, response));
      // After the cache holds this sequence, so recording it triggers no second fetch.
      useSessionStore
        .getState()
        .noteConversationVersion(id, { latest_seq: response.latest_seq, presentation_key: response.presentation_key });
      return true;
    } catch (error) {
      if (epochOf(id) !== epoch) return true;
      if (error instanceof ApiError && error.status === 401) {
        patch(id, { loading: false });
        return false;
      }
      const endRow = selectSessionRow(useSessionStore.getState(), id);
      if (isHistoryOnly(endRow)) {
        return loadStoredHistory(id, epoch);
      }
      if (error instanceof ApiError && error.status === 409) {
        patch(id, { loading: false, blocked: 'transitioning', error: null });
        return true;
      }
      if (error instanceof ApiError && error.status === 404) {
        // No live conversation, but the daemon may still hold stored history for it.
        if (!cached.historyLoaded && endRow?.capabilities.read_history) {
          return loadStoredHistory(id, epoch);
        }
        patch(id, { loading: false, blocked: 'unavailable', error: null });
        return true;
      }
      patch(id, { loading: false, error: error instanceof Error ? error.message : String(error) });
      return false;
    }
  }

  return {
    entries: {},
    order: [],
    activeId: null,
    watchedIds: [],

    openConversation: id => {
      set({ activeId: id });
      if (!get().entries[id]) set(state => ({ entries: { ...state.entries, [id]: emptyTranscript(id) } }));
      touch(id);
      return get().syncConversation(id);
    },

    closeConversation: () => set({ activeId: null }),

    watchConversation: id => {
      set(state => ({
        watchedIds: state.watchedIds.includes(id) ? state.watchedIds : [...state.watchedIds, id],
        entries: state.entries[id] ? state.entries : { ...state.entries, [id]: emptyTranscript(id) },
      }));
      touch(id);
      return get().syncConversation(id);
    },

    unwatchConversation: id =>
      set(state =>
        state.watchedIds.includes(id)
          ? { watchedIds: state.watchedIds.filter(other => other !== id) }
          : state,
      ),

    syncConversation: (id, options = {}) => {
      const force = options.force ?? false;
      const cached = get().entries[id];
      if (!cached) return Promise.resolve();
      // Display reads coalesce independently. A long history walk must never
      // hold up a live delta or clear an unrelated transcript error.
      let display = displayRequests.get(id);
      if (cached.displayStale && !display) {
        display = refreshDisplay(cached, epochOf(id));
        displayRequests.set(id, display);
      }
      const joined = (request: Promise<void>) => display ? Promise.all([display, request]).then(() => {}) : request;
      const running = inflight.get(id);
      if (running) {
        const pending = queued.get(id);
        queued.set(id, { force: force || (pending?.force ?? false) });
        return joined(running);
      }
      const row = selectSessionRow(useSessionStore.getState(), id);
      const historyOnly = isHistoryOnly(row);
      const staleHistory = isHistoryStale(cached, row);
      // Unchanged stored history of a stopped session needs no extra fetch.
      if (!force && !(historyOnly ? staleHistory : needsSync(cached, useSessionStore.getState().conversationVersions[id]))) {
        return display ?? Promise.resolve();
      }
      // The request owns the bookkeeping only for the cache generation it started in.
      const epoch = epochOf(id);
      const run = (async () => {
        let ok: boolean;
        try {
          ok = await fetchOnce(id, epoch);
        } finally {
          if (epochOf(id) === epoch) inflight.delete(id);
        }
        if (epochOf(id) !== epoch) return;
        const again = queued.get(id);
        queued.delete(id);
        // A failed fetch is not retried by itself: the next stream change or an explicit retry is.
        // A trigger that arrived while it ran is that next change, so run it once; it was
        // dequeued above, so a failing follow-up with no new trigger stops here. A 401 signs out.
        if (!again || (!ok && useSessionStore.getState().auth !== 'signed_in')) return;
        const latest = get().entries[id];
        if (again.force || needsSync(latest, useSessionStore.getState().conversationVersions[id])) {
          await get().syncConversation(id, { force: again.force });
        }
      })();
      inflight.set(id, run);
      return joined(run);
    },

    loadEarlierHistory: async id => {
      const cached = get().entries[id];
      if (!cached || cached.loadingOlder || !cached.hasMoreHistory) return;
      const epoch = epochOf(id);
      const historyEpoch = cached.historyEpoch;
      const oldest = oldestLivePosition(cached);
      const before = cached.historyCursor ?? (oldest === null ? null : { position: oldest, stable_id: '' });
      patch(id, { loadingOlder: true, error: null });
      try {
        const page = await getHistory(
          id,
          before ? { beforePosition: before.position, beforeId: before.stable_id } : undefined,
        );
        if (epochOf(id) !== epoch) return;
        patch(id, current => {
          if (current.historyEpoch !== historyEpoch) return current;
          const known = new Set(current.olderItems.map(item => item.stable_id));
          const olderItems = [...current.olderItems, ...page.items.filter(item => !known.has(item.stable_id))].sort(
            compareHistoryOrder,
          );
          const next = {
            ...current,
            olderItems,
            historyCursor: page.before,
            hasMoreHistory: page.before !== null,
            loadingOlder: false,
          };
          // Count it only when a newly visible row now leads the rendered ones:
          // an empty page, duplicates, or rows the live window still covers add
          // nothing above the reader.
          const previousHead = visibleOlderItems(current)[0];
          const head = visibleOlderItems(next)[0];
          const prepended = head !== undefined && (previousHead === undefined || compareHistoryOrder(head, previousHead) < 0);
          return prepended ? { ...next, olderPrepends: current.olderPrepends + 1 } : next;
        });
      } catch (error) {
        if (epochOf(id) !== epoch) return;
        patch(id, current =>
          current.historyEpoch !== historyEpoch
            ? current
            : { ...current, loadingOlder: false, error: error instanceof Error ? error.message : String(error) },
        );
      }
    },

    addOptimisticPrompt: (id, commandId, text) =>
      patch(id, current =>
        current.pendingLocalPrompts.some(prompt => prompt.commandId === commandId)
          ? current
          : {
              ...current,
              pendingLocalPrompts: [...current.pendingLocalPrompts, { commandId, text, createdAt: Date.now() }],
            },
      ),

    removePendingPrompt: (id, commandId) =>
      patch(id, current => ({
        ...current,
        pendingLocalPrompts: current.pendingLocalPrompts.filter(prompt => prompt.commandId !== commandId),
      })),

    retireQueuedPrompts: (id, queuedIds) =>
      patch(id, current =>
        current.pendingLocalPrompts.some(prompt => queuedIds.includes(prompt.commandId))
          ? {
              ...current,
              pendingLocalPrompts: current.pendingLocalPrompts.filter(prompt => !queuedIds.includes(prompt.commandId)),
            }
          : current,
      ),

    invalidateSession: id => {
      resetRequests(id);
      set(state => {
        const { [id]: _gone, ...entries } = state.entries;
        return { entries, order: state.order.filter(other => other !== id) };
      });
      if (get().activeId === id) void get().openConversation(id);
      else if (get().watchedIds.includes(id)) void get().watchConversation(id);
    },

    reloadAll: () => {
      const { entries } = get();
      for (const id of new Set([...Object.keys(entries), ...inflight.keys()])) resetRequests(id);
      set({
        entries: Object.fromEntries(
          Object.entries(entries).map(([id, { pendingLocalPrompts }]) => [id, { ...emptyTranscript(id), pendingLocalPrompts }]),
        ),
      });
      for (const id of openConversationIds(get())) void get().syncConversation(id);
    },

    clearAll: () => {
      for (const id of new Set([...get().order, ...inflight.keys()])) resetRequests(id);
      // Watch registrations belong to the panes that made them, which drop them
      // on unmount; a pane still mounted across a sign-out is reopened by boot.
      set({ entries: {}, order: [], activeId: null });
    },
  };
});

function openConversationIds(state: Pick<TranscriptState, 'activeId' | 'watchedIds'>): string[] {
  if (!state.activeId) return state.watchedIds;
  return state.watchedIds.includes(state.activeId) ? state.watchedIds : [state.activeId, ...state.watchedIds];
}

/**
 * Follow the runtime stream for every open conversation (`activeId` plus any
 * watched panes such as the desktop split pane). A delta triggers a fetch only
 * when the server's sequence moved past the cache, a transition ended, or
 * cached stored history became stale. A stream that comes back, or a browser
 * that comes back online, retries a conversation whose earlier fetch failed.
 * A change of language reads every open conversation again.
 * Returns the unsubscribe function.
 */
export function startTranscriptSync(): () => void {
  /** Fetch any open conversation whose cache is behind or stale. */
  const catchUp = () => {
    const transcripts = useTranscriptStore.getState();
    const sessions = useSessionStore.getState();
    for (const id of openConversationIds(transcripts)) {
      const cached = transcripts.entries[id];
      if (!cached) continue;
      const row = selectSessionRow(sessions, id);
      if (cached.displayStale || (isHistoryOnly(row) ? isHistoryStale(cached, row) : needsSync(cached, sessions.conversationVersions[id]))) {
        void transcripts.syncConversation(id);
      }
    }
  };

  const removedLiveIds = new Set<string>();
  const unsubscribe = useSessionStore.subscribe((state, previous) => {
    const transcripts = useTranscriptStore.getState();
    const openIds = openConversationIds(transcripts);
    const openSet = new Set(openIds);
    for (const staleRemoved of removedLiveIds) {
      if (!openSet.has(staleRemoved)) removedLiveIds.delete(staleRemoved);
    }
    const displayChanged =
      (state.meta?.tool_output === 'inline') !== (previous.meta?.tool_output === 'inline') ||
      (state.meta?.tool_output_lines ?? 5) !== (previous.meta?.tool_output_lines ?? 5);
    if (displayChanged) {
      const entries = { ...transcripts.entries };
      for (const [id, cached] of Object.entries(entries)) {
        if (!cached.olderItems.length && !cached.loadingOlder && !cached.loading) continue;
        // Advance request ownership without replacing the visible window.
        resetRequests(id);
        entries[id] = {
          ...cached,
          loading: false,
          loadingOlder: false,
          displayStale: cached.olderItems.length > 0,
          displayError: null,
        };
      }
      useTranscriptStore.setState({ entries });
    }
    const reconnected = state.catalogResetEpoch !== previous.catalogResetEpoch;
    if (state.details !== previous.details || reconnected) {
      const staleIds: string[] = [];
      for (const [cachedId, entry] of Object.entries(transcripts.entries)) {
        if (!entry.historyLoaded || entry.historyStale) continue;
        const liveRow = state.sessionsById[cachedId];
        const woke = Boolean(liveRow) && !isHistoryOnly(liveRow);
        const epochMoved = (selectDetailEpoch(state, cachedId)) !== (selectDetailEpoch(previous, cachedId));
        if (reconnected || woke || (!openSet.has(cachedId) && epochMoved)) staleIds.push(cachedId);
      }
      if (staleIds.length > 0) {
        useTranscriptStore.setState(current => {
          const entries = { ...current.entries };
          for (const staleId of staleIds) {
            const existing = entries[staleId];
            if (existing?.historyLoaded) entries[staleId] = { ...existing, historyStale: true };
          }
          return { entries };
        });
      }
    }
    if (openIds.length === 0) return;
    const latestEntries = useTranscriptStore.getState().entries;
    for (const id of openIds) {
      const cached = latestEntries[id];
      if (!cached) continue;
      if (previous.sessionsById[id] && !state.sessionsById[id]) removedLiveIds.add(id);
      // A transition ended or the conversation appeared. The first snapshot after boot is not
      // such a change: boot already asked for this conversation.
      const row = selectSessionRow(state, id);
      const before = selectSessionRow(previous, id);
      const becameReadable =
        isReadable(row) && !isReadable(before) && (before !== undefined || cached.blocked !== null || removedLiveIds.has(id));
      const rowChanged = row !== before;
      const becameHistoryReadable =
        isHistoryOnly(row) &&
        ((!isHistoryOnly(before) && rowChanged && (isHistoryStale(cached, row) || cached.blocked !== null || removedLiveIds.has(id))) ||
          (cached.historyLoaded && isHistoryStale(cached, row) && (rowChanged || reconnected)));
      if (displayChanged && transcripts.entries[id]?.loadingOlder) {
        void transcripts.loadEarlierHistory(id);
      }
      if (becameReadable || becameHistoryReadable) {
        removedLiveIds.delete(id);
        void transcripts.syncConversation(id, { force: true });
        continue;
      }
      if (displayChanged && (cached.displayStale || transcripts.entries[id]?.loading)) {
        void transcripts.syncConversation(id, { force: transcripts.entries[id].loading });
        continue;
      }
      const version = state.conversationVersions[id];
      if (version !== previous.conversationVersions[id] && version !== undefined && needsSync(cached, version)) {
        void transcripts.syncConversation(id);
      }
    }
    // The stream (re)connected: a fetch that failed during the drop is not
    // otherwise retried while the server's sequence stays the same.
    if (state.streamStatus === 'live' && previous.streamStatus !== 'live') catchUp();
  });
  window.addEventListener('online', catchUp);
  const offLanguage = onLanguageChange(() => useTranscriptStore.getState().reloadAll());
  return () => {
    unsubscribe();
    offLanguage();
    window.removeEventListener('online', catchUp);
  };
}
