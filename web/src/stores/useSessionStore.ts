// Auth, the runtime snapshot, and its live stream.
//
// Boot is deliberately thin: one `GET /api/v1/snapshot` answers both "am I
// signed in" (401 means no) and "what is the state". It does not call
// `/auth/session` or `/api/v1/options`. When the initial route is a
// conversation, that conversation's fetch starts in parallel with the
// snapshot, since neither needs the other.
//
// Rows live in `sessionsById`. A summary row (`detail: false`) is replaced by
// a detail row as soon as `ensureSessionDetail` fetches one, even when the
// stream moved the row meanwhile (the row then stays stale and is read again
// after a backoff). A later stream change (a new summary row or a `detail_changed`
// notice) never takes a detail row away: the row stays in place, marked in
// the stale flag, and the next detail fetch replaces it. A mounted
// conversation therefore keeps its scroll, focus, attachments and open
// elicitations while its detail refreshes.

import { useEffect, useRef } from 'react';
import { create } from 'zustand';
import { attentionSessions, countsDecisionCard } from './selectors';
import {
  ApiError,
  configureApi,
  dispatchAction as postAction,
  getSessionRow,
  getSnapshot,
  login,
  logout,
} from '../api/client';
import { ViewerEventStream, type StreamStatus } from '../api/events';
import { t, tf } from '../l10n';
import {
  resolveSessionInterned,
  type ActionResult,
  type ControllerAction,
  type ConversationVersion,
  type DecisionCard,
  type InternedTable,
  type RuntimeCursor,
  type SessionRow,
  type SessionSummary,
  type SnapshotMetadata,
  type ViewerFrame,
  type ViewerSession,
  type ViewerSnapshotWire,
} from '../api/types';
import { elicitationSubmissionKey, parseRoute, useUiStore } from './useUiStore';
import { useTranscriptStore } from './useTranscriptStore';
import { clearAllDraftState } from '../features/conversation/draftQueue';
import {
  clearAllElicitationDrafts,
  hasElicitationDrafts,
  pruneElicitationDrafts,
} from '../features/elicitation/elicitationDrafts';

export type AuthState = 'checking' | 'signed_out' | 'signed_in';
/** `upgrading` overrides the stream status while the daemon hands off. */
export type ConnectionState = StreamStatus | 'upgrading';

const sameCursor = (a: RuntimeCursor | null, b: RuntimeCursor | null): boolean =>
  Boolean(a && b && a.incarnation === b.incarnation && a.sequence === b.sequence);

interface SessionDetail {
  row?: ViewerSession;
  pins?: number;
  stale?: boolean;
  epoch: number;
  request?: { promise: Promise<void> };
  /** A scheduled re-read after the stream moved the session mid-fetch. */
  retry?: ReturnType<typeof setTimeout>;
  error?: string;
}

interface SessionState {
  auth: AuthState;
  streamStatus: StreamStatus;
  upgrading: boolean;
  bootError: string | null;
  meta: SnapshotMetadata | null;
  decisionCards: DecisionCard[];
  decisionCardsCursor: RuntimeCursor | null;
  sessionsById: Record<string, SessionRow>;
  details: Record<string, SessionDetail>;
  missingSessions: Record<string, true | RuntimeCursor>;
  onDemandOrder: string[];
  sessionRemovalEpoch: number;
  suspendedCatalogEpoch: number;
  childCatalogEpoch: number;
  childCatalogEpochs: Record<string, number>;
  catalogResetEpoch: number;
  attentionRowIds: ReadonlySet<string>;
  elicitationRowIds: ReadonlySet<string>;
  attentionCount: number;
  interned: InternedTable;
  cursor: RuntimeCursor | null;
  /** Latest server transcript version per session, from stream frames and conversation fetches. */
  conversationVersions: Record<string, ConversationVersion>;

  boot: () => Promise<void>;
  signIn: (code: string) => Promise<void>;
  signOut: () => Promise<void>;
  /** Install a snapshot and start the stream. Public so tests and re-sync can use it. */
  applySnapshot: (snapshot: ViewerSnapshotWire, versions?: Record<string, ConversationVersion>) => void;
  /** Apply a stream frame. Returns whether state changed. Throws when the frame cannot apply. */
  applyFrame: (frame: ViewerFrame) => boolean;
  /** Fetch detail for a summary row or a stale detail row; resolves with the fresh row. */
  ensureSessionDetail: (id: string, options?: { force?: boolean }) => Promise<SessionRow | undefined>;
  dispatchAction: (action: ControllerAction) => Promise<ActionResult>;
  noteDestroyRequested: (id: string) => void;
  /** Record a conversation version seen outside the stream; never lowers a known `latest_seq`. */
  noteConversationVersion: (id: string, version: ConversationVersion) => void;
  handleSignedOut: () => void;
}

let decisionCardBatch: { mode: 'replace' | 'patch'; entries: Map<string, DecisionCard | null> } | null = null;

function compareDecisionCards(a: DecisionCard, b: DecisionCard): number {
  return b.created_at_ms - a.created_at_ms || (a.decision_id < b.decision_id ? -1 : a.decision_id > b.decision_id ? 1 : 0);
}

function sortDecisionCards(cards: Iterable<DecisionCard>): DecisionCard[] {
  return [...cards].sort(compareDecisionCards);
}

function upsertSortedDecisionCard(cards: readonly DecisionCard[], card: DecisionCard): DecisionCard[] {
  const result = cards.filter(existing => existing.decision_id !== card.decision_id);
  const index = result.findIndex(existing => compareDecisionCards(card, existing) < 0);
  result.splice(index < 0 ? result.length : index, 0, card);
  return result;
}

let stream: ViewerEventStream | undefined;
let lastDetailEpoch = 0;

/**
 * Store `detail`, or drop it when nothing holds it (a live row, a cached row, a request,
 * a scheduled retry or a pin). Dropping revokes request authority, and a retry timer the
 * record no longer carries is cancelled.
 */
function putDetail(details: Record<string, SessionDetail>, id: string, detail: SessionDetail | undefined, live: boolean): void {
  const timer = details[id]?.retry;
  const keep = Boolean(detail && (live || detail.row || detail.request || detail.retry !== undefined || (detail.pins ?? 0) > 0));
  if (timer !== undefined && (!keep || detail?.retry !== timer)) clearTimeout(timer);
  if (detail && keep) details[id] = detail;
  else delete details[id];
}

/** Retain a view's detail until it unmounts. */
export function retainSessionDetail(id: string): () => void {
  useSessionStore.setState(state => ({ details: { ...state.details, [id]: {
    ...state.details[id], epoch: state.details[id]?.epoch ?? ++lastDetailEpoch,
    pins: (state.details[id]?.pins ?? 0) + 1,
  } } }));
  let released = false;
  return () => {
    if (released) return;
    released = true;
    useSessionStore.setState(state => {
      const existing = state.details[id];
      if (!existing?.pins) return state;
      const details = { ...state.details };
      putDetail(details, id, { ...existing, pins: existing.pins - 1 }, Boolean(state.sessionsById[id]));
      return { details };
    });
  };
}

/**
 * Single owner for keeping an open session's detail row hydrated, pinned against
 * on-demand LRU eviction, refreshed on live-to-stopped transitions, and refreshed
 * whenever the stale flag or summary rows mark it outdated.
 */
export function useRetainedSessionDetail(
  id: string | null | undefined,
  onError?: (error: unknown) => void,
): void {
  const signedOut = useSessionStore(state => state.auth === 'signed_out');
  const inLive = useSessionStore(state => Boolean(id && state.sessionsById[id]));
  const needsDetail = useSessionStore(state =>
    Boolean(id && (state.sessionsById[id]?.detail === false || state.details[id]?.stale === true || (!selectSessionRow(state, id) && !selectDetailError(state, id)))),
  );
  const detailEpoch = useSessionStore(state => (id ? state.details[id]?.epoch ?? 0 : 0));
  const onErrorRef = useRef(onError);
  onErrorRef.current = onError;
  const prior = useRef({ id, inLive });

  useEffect(() => {
    if (!id || signedOut) return;
    let cancelled = false;
    const release = retainSessionDetail(id);
    const state = useSessionStore.getState();
    const liveRow = state.sessionsById[id];
    if ((!liveRow || liveRow.detail === false || state.details[id]?.stale)) {
      void state.ensureSessionDetail(id).catch(error => {
        if (!cancelled) onErrorRef.current?.(error);
      });
    }
    return () => {
      cancelled = true;
      release();
    };
  }, [id, signedOut]);

  useEffect(() => {
    const removed = prior.current.id === id && prior.current.inLive && !inLive;
    prior.current = { id, inLive };
    if (!removed || !id || signedOut) return;
    let cancelled = false;
    void useSessionStore
      .getState()
      .ensureSessionDetail(id, { force: true })
      .catch(error => {
        if (!cancelled) onErrorRef.current?.(error);
      });
    return () => {
      cancelled = true;
    };
  }, [id, inLive, signedOut]);

  useEffect(() => {
    if (!id || signedOut || !needsDetail) return;
    let cancelled = false;
    void useSessionStore
      .getState()
      .ensureSessionDetail(id)
      .catch(error => {
        if (!cancelled) onErrorRef.current?.(error);
      });
    return () => {
      cancelled = true;
    };
  }, [id, needsDetail, detailEpoch, signedOut]);
}
/** Wait before reading a row again after the stream moved it mid-fetch; one timer per session. */
export const DETAIL_RETRY_BACKOFF_MS = 1000;
function setDetailRetry(id: string, retry: ReturnType<typeof setTimeout> | undefined): void {
  useSessionStore.setState(state => {
    const details = { ...state.details };
    const detail: SessionDetail = { ...state.details[id], epoch: state.details[id]?.epoch ?? ++lastDetailEpoch, retry };
    if (retry === undefined) delete detail.retry;
    putDetail(details, id, detail, Boolean(state.sessionsById[id]));
    return { details };
  });
}

function cancelDetailRetry(id: string): void {
  if (useSessionStore.getState().details[id]?.retry !== undefined) setDetailRetry(id, undefined);
}

function scheduleDetailRetry(id: string): void {
  if (useSessionStore.getState().details[id]?.retry !== undefined) return;
  const timer: ReturnType<typeof setTimeout> = setTimeout(() => {
    if (useSessionStore.getState().details[id]?.retry !== timer) return;
    setDetailRetry(id, undefined);
    useSessionStore
      .getState()
      .ensureSessionDetail(id, { force: true })
      .catch(error => console.warn('Could not refresh session detail', error));
  }, DETAIL_RETRY_BACKOFF_MS);
  setDetailRetry(id, timer);
}
let bootGeneration = 0;

function stopStream(): void {
  stream?.stop();
  stream = undefined;
}

/**
 * Retire non-submitting elicitation markers only once every cached session
 * projection has dropped the request. Reviewer permissions appear on both
 * the reviewed parent (`review.<child>.<inner>`) and the reviewer child
 * (`<inner>`), whose detail updates can arrive independently.
 */
export function pruneElicitationSubmissionsForSessions(
  sessionsById: Record<string, SessionRow>,
  extraSession?: ViewerSession,
): void {
  const hasSubmissions = Object.keys(useUiStore.getState().elicitationSubmissions).length > 0;
  const hasDrafts = hasElicitationDrafts();
  if (!hasSubmissions && !hasDrafts) return;
  const storeState = useSessionStore.getState();
  const rows = sessionsById === storeState.sessionsById
    ? [...storeState.elicitationRowIds]
        .filter(id => id !== extraSession?.id)
        .map(id => sessionsById[id])
        .filter((row): row is SessionRow => Boolean(row))
    : Object.values(sessionsById).filter(row => row.id !== extraSession?.id);
  if (extraSession) rows.push(extraSession);
  const liveKeys = new Set<string>();
  const pendingSummaryIds = new Set<string>();
  for (const row of rows) {
    if (row.detail === false) {
      for (const id of row.pending_elicitation_ids ?? []) {
        liveKeys.add(elicitationSubmissionKey(row.id, id));
      }
      if ((row.pending_elicitation_ids?.length ?? 0) === 0 && row.pending_elicitation_count > 0) {
        pendingSummaryIds.add(row.id);
        for (const reviewerId of row.reviewer_session_ids ?? []) {
          pendingSummaryIds.add(reviewerId);
        }
      }
    } else {
      for (const req of row.pending_elicitations ?? []) {
        liveKeys.add(elicitationSubmissionKey(row.id, req.id));
      }
    }
    const card = row.notification_card;
    const form = card?.form;
    if (form?.source === 'elicitation' && form.request_id) {
      liveKeys.add(elicitationSubmissionKey(card?.holder || row.id, form.request_id));
    }
  }
  const isLive = (key: string): boolean => {
    if (liveKeys.has(key)) return true;
    const sep = key.indexOf(':');
    return sep > 0 && pendingSummaryIds.has(key.slice(0, sep));
  };
  if (hasSubmissions) {
    useUiStore.getState().pruneElicitationSubmissions(isLive);
  }
  if (hasDrafts) {
    pruneElicitationDrafts(isLive);
  }
}

export const useSessionStore = create<SessionState>((set, get) => ({
  auth: 'checking',
  streamStatus: 'idle',
  upgrading: false,
  bootError: null,
  meta: null,
  decisionCards: [],
  decisionCardsCursor: null,
  sessionsById: {},
  details: {}, missingSessions: {}, onDemandOrder: [], sessionRemovalEpoch: 0, suspendedCatalogEpoch: 0, childCatalogEpoch: 0, childCatalogEpochs: {}, catalogResetEpoch: 0,
  attentionRowIds: new Set(), elicitationRowIds: new Set(), attentionCount: 0,
  interned: {},
  cursor: null,
  conversationVersions: {},

  boot: async () => {
    const generation = ++bootGeneration;
    configureApi({
      signIn: () => bootGeneration,
      onUnauthorized: () => get().handleSignedOut(),
      onUpgrade: pending => set({ upgrading: pending }),
    });
    set(state => {
      const details = { ...state.details };
      for (const [id, detail] of Object.entries(details)) {
        if (!detail.request) continue;
        const next = { ...detail };
        delete next.request;
        putDetail(details, id, next, Boolean(state.sessionsById[id]));
      }
      return { auth: 'checking', bootError: null, details };
    });
    // A conversation route starts its fetch now; the snapshot is not needed to ask for it.
    const route = parseRoute(location.hash);
    if (route.name === 'conversation') {
      void useTranscriptStore.getState().openConversation(route.sessionId);
    }
    // Panes that stayed mounted across a sign-out (the desktop split) watch
    // the same conversations again.
    for (const id of useTranscriptStore.getState().watchedIds) {
      void useTranscriptStore.getState().watchConversation(id);
    }
    try {
      const snapshot = await getSnapshot();
      if (generation !== bootGeneration) return;
      get().applySnapshot(snapshot);
      set({ auth: 'signed_in' });
      startStream();
    } catch (error) {
      if (generation !== bootGeneration) return;
      if (error instanceof ApiError && error.status === 401) return; // `handleSignedOut` already ran
      set({ auth: 'checking', bootError: error instanceof Error ? error.message : String(error) });
      useUiStore.getState().pushToast('error', tf('Could not load Mjolnir: %s', describe(error)));
    }
  },

  signIn: async code => {
    await login(code);
    await get().boot();
  },

  signOut: async () => {
    try {
      await logout();
    } catch (error) {
      useUiStore.getState().pushToast('error', tf('Could not sign out: %s', describe(error)));
      return;
    }
    get().handleSignedOut();
  },

  handleSignedOut: () => {
    bootGeneration += 1;
    stopStream();
    for (const detail of Object.values(get().details)) if (detail.retry !== undefined) clearTimeout(detail.retry);
    decisionCardBatch = null;
    // Nothing from the previous viewer survives a sign-out in this tab.
    useTranscriptStore.getState().clearAll();
    clearAllDraftState();
    clearAllElicitationDrafts();
    useUiStore.getState().clearElicitationSubmissions();
    set({
      auth: 'signed_out',
      streamStatus: 'idle',
      upgrading: false,
      bootError: null,
      meta: null,
      decisionCards: [],
      decisionCardsCursor: null,
      sessionsById: {},
  details: {}, missingSessions: {}, onDemandOrder: [], sessionRemovalEpoch: 0, suspendedCatalogEpoch: 0, childCatalogEpoch: 0, childCatalogEpochs: {}, catalogResetEpoch: 0,
  attentionRowIds: new Set(), elicitationRowIds: new Set(), attentionCount: 0,
      interned: {},
      cursor: null,
      conversationVersions: {},
    });
  },

  applySnapshot: (snapshot, versions) => {
    const interned = snapshot.interned ?? {};
    const rows: Record<string, SessionRow> = {};
    for (const wire of snapshot.sessions) {
      const row = resolveSessionInterned(wire, interned);
      rows[row.id] = row;
    }
    const { sessions: _sessions, cursor, interned: _interned, ...meta } = snapshot;
    decisionCardBatch = null;
    const unordered: string[] = [];
    set(state => {
      for (const id of Object.keys(rows)) {
        const order = streamRowOrder(state.missingSessions[id], cursor);
        if (order === 'unordered') unordered.push(id);
        if (order !== 'newer') delete rows[id];
      }
      const membershipChanges = [
        ...Object.values(state.sessionsById).filter(row => !rows[row.id]),
        ...Object.values(rows).filter(row => !state.sessionsById[row.id]),
      ];
      const catalog = catalogEpochs(state, membershipChanges, false, []);
      const details: Record<string, SessionDetail> = {};
      for (const id of new Set([...Object.keys(state.details), ...Object.keys(rows)])) {
        const old = state.details[id];
        const detail: SessionDetail = { ...old, epoch: ++lastDetailEpoch };
        if (rows[id]) { delete detail.row; delete detail.stale; }
        else if (detail.row && state.meta !== null) detail.stale = true;
        putDetail(details, id, detail, Boolean(rows[id]));
      }
      return {
      ...catalog,
      catalogResetEpoch: state.catalogResetEpoch + (state.meta !== null ? 1 : 0),
      meta: meta as SnapshotMetadata,
      decisionCards: snapshot.decision_cards !== undefined ? sortDecisionCards(snapshot.decision_cards) : state.decisionCards,
      decisionCardsCursor: snapshot.decision_cards !== undefined ? snapshot.cursor : null,
      sessionsById: rows,
      missingSessions: clearMissing(state.missingSessions, Object.keys(rows)),
      sessionRemovalEpoch: state.sessionRemovalEpoch + (Object.keys(state.sessionsById).some(id => !rows[id]) ? 1 : 0),
      ...derived(state, rows, Object.keys(rows), snapshot.decision_cards ?? state.decisionCards, meta.launch_failures, true),
      details,
      onDemandOrder: state.onDemandOrder.filter(id => Boolean(details[id]?.row)),
      interned,
      cursor,
      // A snapshot frame lists every session; the REST snapshot lists none, so keep what is known.
      conversationVersions: versions ? { ...versions } : state.conversationVersions,
    }; });
    pruneElicitationSubmissionsForSessions(get().sessionsById);
    revalidateMissing(unordered);
  },

  applyFrame: frame => {
    if (frame.kind === 'reset_required') {
      decisionCardBatch = null;
      // The snapshot that follows on the same stream replaces everything.
      set({ cursor: null, decisionCardsCursor: null });
      return false;
    }
    if (frame.kind === 'decision_cards_reset' || frame.kind === 'decision_cards_batch') {
      decisionCardBatch = { mode: frame.kind === 'decision_cards_reset' ? 'replace' : 'patch', entries: new Map() };
      return true;
    }
    if (frame.kind === 'decision_card') {
      if (decisionCardBatch !== null) {
        decisionCardBatch.entries.set(frame.card.decision_id, frame.card);
        return true;
      }
      set(state => ({ decisionCards: upsertSortedDecisionCard(state.decisionCards, frame.card) }));
      return true;
    }
    if (frame.kind === 'decision_cards_synced') {
      const batch = decisionCardBatch;
      decisionCardBatch = null;
      if (batch?.mode === 'replace') {
        set(state => ({ decisionCards: sortDecisionCards([...batch.entries.values()].filter((card): card is DecisionCard => card !== null)), decisionCardsCursor: state.cursor }));
      } else if (batch?.mode === 'patch') {
        set(state => {
          const byId = new Map(state.decisionCards.map(card => [card.decision_id, card]));
          for (const [id, card] of batch.entries) {
            if (card === null) byId.delete(id);
            else byId.set(id, card);
          }
          return { decisionCards: sortDecisionCards(byId.values()), decisionCardsCursor: state.cursor };
        });
      }
      return true;
    }
    if (frame.kind === 'decision_card_removed') {
      if (decisionCardBatch !== null) {
        if (decisionCardBatch.mode === 'replace') decisionCardBatch.entries.delete(frame.decision_id);
        else decisionCardBatch.entries.set(frame.decision_id, null);
        return true;
      }
      set(state => state.decisionCards.some(card => card.decision_id === frame.decision_id)
        ? { decisionCards: state.decisionCards.filter(card => card.decision_id !== frame.decision_id) }
        : state);
      return true;
    }
    if (frame.kind === 'snapshot') {
      get().applySnapshot({ ...frame.snapshot, cursor: frame.cursor }, frame.conversation_versions ?? {});
      set({ cursor: frame.cursor });
      return true;
    }
    if (frame.kind !== 'delta') throw new Error('Unknown runtime publication');
    const state = get();
    if (sameCursor(state.cursor, frame.cursor)) {
      // A transcript-only frame advances conversation versions without moving the runtime
      // cursor (from == cursor). Any other repeat of the current cursor is a duplicate.
      const versions = Object.entries(frame.conversation_versions ?? {});
      if (versions.length === 0 || !sameCursor(state.cursor, frame.from)) return false;
      set(current => {
        let conversationVersions = current.conversationVersions;
        let versionsCloned = false;
        for (const [id, version] of versions) {
          const previous = conversationVersions[id];
          if (current.sessionsById[id] && (previous?.latest_seq !== version.latest_seq || previous?.presentation_key !== version.presentation_key)) {
            if (!versionsCloned) {
              conversationVersions = { ...conversationVersions };
              versionsCloned = true;
            }
            conversationVersions[id] = version;
          }
        }
        return versionsCloned ? { conversationVersions } : current;
      });
      return true;
    }
    if (!sameCursor(state.cursor, frame.from)) throw new Error('Runtime cursor gap');
    if (
      !frame.cursor ||
      frame.cursor.incarnation !== frame.from.incarnation ||
      frame.cursor.sequence <= frame.from.sequence
    ) {
      throw new Error('Invalid runtime cursor');
    }
    const interned: InternedTable = Object.keys(frame.interned ?? {}).length ? { ...state.interned, ...frame.interned } : state.interned;
    // Resolve every row first: an unknown reference must leave state untouched.
    const resolvedChanges = frame.sessions.map(([id, row]) => {
      if (row && row.id !== id) throw new Error('Invalid runtime session changes');
      return [id, row ? resolveSessionInterned(row, interned) : null] as const;
    });
    if (frame.metadata.decision_cards !== undefined) decisionCardBatch = null;
    const unordered: string[] = [];
    set(current => {
      const changes = resolvedChanges.filter(([id, row]) => {
        if (!row) return true;
        const order = streamRowOrder(current.missingSessions[id], frame.cursor);
        if (order === 'unordered') unordered.push(id);
        return order === 'newer';
      });
      const sessionsChanged = changes.length > 0;
      const detailChangedIds = frame.detail_changed ?? [];
      const sessionsById = sessionsChanged ? { ...current.sessionsById } : current.sessionsById;
      let details = current.details;
      const editDetail = (id: string, edit: (detail: SessionDetail) => void) => {
        if (details === current.details) details = { ...details };
        const detail = { ...details[id], epoch: ++lastDetailEpoch };
        edit(detail);
        putDetail(details, id, detail, Boolean(sessionsById[id]));
      };
      let conversationVersions = current.conversationVersions;
      let versionsCloned = false;
      let onDemandOrder = current.onDemandOrder;
      let sessionRemovalEpoch = current.sessionRemovalEpoch;
      const membershipChanges: SessionRow[] = [];
      const cloneVersions = () => {
        if (!versionsCloned) {
          conversationVersions = { ...conversationVersions };
          versionsCloned = true;
        }
      };
      const removeVersion = (id: string) => {
        if (id in conversationVersions) {
          cloneVersions();
          delete conversationVersions[id];
        }
      };
      for (const [id, row] of changes) {
        const held = sessionsById[id];
        if (
          !held &&
          row &&
          (row.subagent_parent_id ||
            row.lifecycle === 'suspended' ||
            row.capabilities.resume === true ||
            row.state === 'lost' ||
            row.state === 'destroyed-with-data-loss')
        ) {
          membershipChanges.push(row);
        }
        if (held && !row) membershipChanges.push(held);
        if (!row) {
          if (held) sessionRemovalEpoch++;
          delete sessionsById[id];
          removeVersion(id);
        } else if (held && held.detail !== false && row.detail === false) {
          // Keep the mounted detail row; the summary's fields are newer, the rest refreshes.
          sessionsById[id] = overlaySummary(held, row);
        } else {
          sessionsById[id] = row;
        }
      }
      for (const [id, row] of changes) {
        const previous = current.sessionsById[id];
        editDetail(id, detail => {
          if (row) {
            delete detail.row;
            if (previous && previous.detail !== false && row.detail === false) detail.stale = true; else delete detail.stale;
          } else delete detail.stale;
        });
      }
      if (changes.length) onDemandOrder = onDemandOrder.filter(id => Boolean(details[id]?.row));
      for (const id of detailChangedIds) {
        if (!details[id]) continue;
        const held = sessionsById[id];
        editDetail(id, detail => {
          if ((held && held.detail !== false) || (!held && detail.row)) detail.stale = true;
        });
      }
      for (const [id, version] of Object.entries(frame.conversation_versions ?? {})) {
        if (sessionsById[id] && (conversationVersions[id]?.latest_seq !== version.latest_seq || conversationVersions[id]?.presentation_key !== version.presentation_key)) {
          cloneVersions();
          conversationVersions[id] = version;
        }
      }
      const { sessions: _s, cursor: _c, interned: _i, ...metadata } = frame.metadata as Record<string, unknown>;
      const needsDerived =
        changes.length > 0 ||
        frame.metadata.decision_cards !== undefined ||
        frame.metadata.launch_failures !== undefined;
      return {
        sessionsById, details, onDemandOrder, sessionRemovalEpoch,
        missingSessions: clearMissing(current.missingSessions, changes.filter(([, row]) => row).map(([id]) => id)),
        ...catalogEpochs(current, membershipChanges, frame.suspended_sessions_changed === true, frame.children_changed_parents ?? []),
        ...(needsDerived
          ? derived(current, sessionsById, changes.map(([id]) => id), frame.metadata.decision_cards ?? current.decisionCards, frame.metadata.launch_failures ?? current.meta?.launch_failures)
          : {}),
        conversationVersions,
        interned,
        meta: { ...(current.meta as SnapshotMetadata), ...(metadata as Partial<SnapshotMetadata>) },
        decisionCards: frame.metadata.decision_cards !== undefined ? sortDecisionCards(frame.metadata.decision_cards) : current.decisionCards,
        decisionCardsCursor: frame.metadata.decision_cards !== undefined || (!frame.decision_cards_changed && sameCursor(current.decisionCardsCursor, frame.from))
          ? frame.cursor : current.decisionCardsCursor,
        cursor: frame.cursor,
      };
    });
    pruneElicitationSubmissionsForSessions(get().sessionsById);
    revalidateMissing(unordered);
    return true;
  },

  ensureSessionDetail: async (id, options) => {
    const state = get();
    const current = state.sessionsById[id];
    if (!options?.force && current && current.detail !== false && !state.details[id]?.stale) return current;
    const active = state.details[id]?.request;
    if (active) { await active.promise; return selectSessionRow(get(), id); }
    const generation = bootGeneration;
    const epoch = state.details[id]?.epoch ?? ++lastDetailEpoch;
    let resolve!: () => void;
    let reject!: (error: unknown) => void;
    const token = { promise: new Promise<void>((ok, fail) => { resolve = ok; reject = fail; }) };
    set(state => ({ details: { ...state.details, [id]: { ...state.details[id], epoch, request: token, error: undefined } } }));
    const authoritative = () => generation === bootGeneration && get().details[id]?.request === token;
    void (async () => {
      try {
        const result = await getSessionRow(id);
        if (!authoritative()) return;
        if (!result?.row || result.row.id !== id) throw new Error(t('The server returned an invalid session detail row'));
        const row = result.row;
        let changed = false;
        set(state => {
          if (!authoritative()) return state;
          const detail = { ...state.details[id] };
          changed = detail.epoch !== epoch;
          detail.error = undefined;
          const held = state.sessionsById[id];
          const details = { ...state.details };
          let onDemandOrder = state.onDemandOrder;
          if (!held) {
            detail.row = row;
            if (changed) detail.stale = true; else delete detail.stale;
            onDemandOrder = [...onDemandOrder.filter(key => key !== id), id];
            while (onDemandOrder.length > 64) {
              const index = onDemandOrder.findIndex(other => other !== id && !(details[other]?.pins));
              if (index < 0) break;
              const [evicted] = onDemandOrder.splice(index, 1);
              const old = { ...details[evicted] };
              delete old.row;
              putDetail(details, evicted, old, Boolean(state.sessionsById[evicted]));
            }
            details[id] = detail;
            return { details, onDemandOrder, missingSessions: clearMissing(state.missingSessions, [id]) };
          }
          if (!changed || held.detail === false) {
            const rows = { ...state.sessionsById, [id]: changed ? overlaySummary(row, held as SessionSummary) : row };
            if (changed) detail.stale = true; else delete detail.stale;
            details[id] = detail;
            return { sessionsById: rows, details, missingSessions: clearMissing(state.missingSessions, [id]), ...derived(state, rows, [id], state.decisionCards, state.meta?.launch_failures) };
          }
          details[id] = detail;
          return { details, missingSessions: clearMissing(state.missingSessions, [id]) };
        });
        if (!authoritative()) return;
        if (changed) scheduleDetailRetry(id); else cancelDetailRetry(id);
        pruneElicitationSubmissionsForSessions(get().sessionsById);
      } catch (error) {
        if (!authoritative()) return;
        if (get().details[id]?.epoch !== epoch) { scheduleDetailRetry(id); return; }
        if (error instanceof ApiError && error.status === 404) {
          set(state => {
            const dropped = dropSessionDetail(state, id);
            const body = error.body as { cursor?: unknown } | null | undefined;
            const cursor = body?.cursor as Partial<RuntimeCursor> | undefined;
            const missing: true | RuntimeCursor = cursor && typeof cursor.incarnation === 'string' && typeof cursor.sequence === 'number' ? cursor as RuntimeCursor : true;
            const missingSessions = { ...state.missingSessions, [id]: missing };
            if (!state.sessionsById[id]) return { ...dropped, missingSessions };
            // A 404 outranks a live row the feed has not removed yet (ids are never reused),
            // so the row leaves as a removal frame would take it, and every reader agrees.
            const { [id]: _removed, ...sessionsById } = state.sessionsById;
            const { [id]: _version, ...conversationVersions } = state.conversationVersions;
            const details = { ...dropped.details };
            putDetail(details, id, details[id], false);
            return { ...dropped, details, missingSessions, sessionsById, conversationVersions, ...derived(state, sessionsById, [id], state.decisionCards, state.meta?.launch_failures) };
          });
          pruneElicitationSubmissionsForSessions(get().sessionsById);
          throw error;
        }
        set(state => ({ details: { ...state.details, [id]: { ...state.details[id], error: describe(error) } } }));
        throw error;
      } finally {
        if (authoritative()) set(state => {
          const details = { ...state.details };
          const detail = { ...details[id] };
          delete detail.request;
          putDetail(details, id, detail, Boolean(state.sessionsById[id]));
          return { details };
        });
      }
    })().then(resolve, reject);
    await token.promise;
    return selectSessionRow(get(), id);
  },

  dispatchAction: async action => {
    const result = await postAction(action);
    if ('session_id' in action && get().details[action.session_id]?.row) {
      void get().ensureSessionDetail(action.session_id, { force: true }).catch(error => console.warn('Could not refresh session detail', error));
    }
    return result;
  },

  noteDestroyRequested: id => {
    set(state => dropSessionDetail(state, id));
  },

  noteConversationVersion: (id, version) =>
    set(state => {
      const known = state.conversationVersions[id];
      // The event stream owns this fact; a fetch only seeds it when absent or
      // strictly ahead, so an in-flight response never replaces a newer key
      // announced at the same sequence.
      if (known && known.latest_seq >= version.latest_seq) return state;
      return { conversationVersions: { ...state.conversationVersions, [id]: version } };
    }),
}));

/** A summary row's fields laid over the detail row it must not unmount. */
function overlaySummary(held: SessionRow, summary: SessionSummary): SessionRow {
  const {
    detail: _detail,
    queued_prompt_count: _queued,
    pending_elicitation_count: _pending,
    pending_elicitation_ids: _ids,
    ...fields
  } = summary;
  // `notifications_ignored` is `omitempty` on the wire, so absence means false.
  return { ...held, ...fields, notifications_ignored: summary.notifications_ignored === true } as SessionRow;
}

function describe(error: unknown): string {
  return error instanceof Error ? error.message : String(error);
}

function startStream(): void {
  stopStream();
  stream = new ViewerEventStream({
    getCursor: () => useSessionStore.getState().cursor,
    getDecisionCardsCursor: () => useSessionStore.getState().decisionCardsCursor,
    onStatus: status => useSessionStore.setState({ streamStatus: status }),
    onFrame: frame => {
      useSessionStore.getState().applyFrame(frame);
    },
  });
  stream.start();
}

/** The connection the shell shows: an upgrade handoff outranks the stream's own status. */
export function selectConnection(state: Pick<SessionState, 'upgrading' | 'streamStatus'>): ConnectionState {
  return state.upgrading ? 'upgrading' : state.streamStatus;
}

export function selectSessionRow(state: Pick<SessionState, 'sessionsById' | 'details'>, id: string): SessionRow | undefined {
  return state.sessionsById[id] ?? state.details[id]?.row;
}
export const selectDetailLoading = (state: SessionState, id: string): boolean => Boolean(state.details[id]?.request);
export const selectDetailError = (state: SessionState, id: string): string | undefined => state.missingSessions[id] ? t('This session no longer exists.') : state.details[id]?.error;
/**
 * The row to show for `id`: the store's, else one the caller got elsewhere (a catalog
 * page, the row a menu opened with), but never once the store knows the session is gone.
 */
export function selectSessionRowOr(state: SessionState, id: string, fallback: SessionRow | undefined): SessionRow | undefined {
  return selectSessionRow(state, id) ?? (state.missingSessions[id] ? undefined : fallback);
}
export const selectDetailStale = (state: SessionState, id: string): boolean => state.details[id]?.stale === true;
export const selectDetailEpoch = (state: SessionState, id: string): number => state.details[id]?.epoch ?? 0;

function derived(state: SessionState, rows: Record<string, SessionRow>, ids: string[], cards: DecisionCard[], failures: SnapshotMetadata['launch_failures'] | undefined, reset = false) {
  const attentionRowIds = new Set(reset ? [] : state.attentionRowIds);
  const elicitationRowIds = new Set(reset ? [] : state.elicitationRowIds);
  for (const id of ids) {
    const row = rows[id];
    if (row && attentionSessions([row]).length) attentionRowIds.add(id); else attentionRowIds.delete(id);
    if (row && ((row.detail === false ? (row.pending_elicitation_count > 0 || (row.pending_elicitation_ids?.length ?? 0) > 0) : (row.pending_elicitations?.length ?? 0) > 0) || row.notification_card?.form?.source === 'elicitation')) elicitationRowIds.add(id); else elicitationRowIds.delete(id);
  }
  const counted = new Set(attentionRowIds);
  for (const card of cards) {
    const row = rows[card.session_id];
    if (countsDecisionCard(card, row)) counted.add(row.id);
  }
  return { attentionRowIds, elicitationRowIds, attentionCount: counted.size + (failures?.length ?? 0) };
}

useSessionStore.subscribe((state, previous) => {
  if (state.sessionsById !== previous.sessionsById && state.attentionRowIds === previous.attentionRowIds) {
    useSessionStore.setState(derived(state, state.sessionsById, Object.keys(state.sessionsById), state.decisionCards, state.meta?.launch_failures, true));
    return;
  }
  if (state.decisionCards !== previous.decisionCards || state.meta?.launch_failures !== previous.meta?.launch_failures) {
    const next = derived(state, state.sessionsById, [], state.decisionCards, state.meta?.launch_failures);
    if (next.attentionCount !== state.attentionCount) useSessionStore.setState({ attentionCount: next.attentionCount });
  }
});

function catalogEpochs(state: SessionState, membershipChanges: SessionRow[], suspendedChanged: boolean, changedParents: readonly string[]) {
  const parents = new Set(changedParents);
  for (const row of membershipChanges) {
    if (row.subagent_parent_id) parents.add(row.subagent_parent_id);
    else suspendedChanged = true;
  }
  let childCatalogEpochs = state.childCatalogEpochs;
  if (parents.size) {
    childCatalogEpochs = { ...childCatalogEpochs };
    for (const id of parents) childCatalogEpochs[id] = (childCatalogEpochs[id] ?? 0) + 1;
  }
  return {
    suspendedCatalogEpoch: state.suspendedCatalogEpoch + (suspendedChanged ? 1 : 0),
    childCatalogEpoch: state.childCatalogEpoch + (parents.size ? 1 : 0),
    childCatalogEpochs,
  };
}

/**
 * How a stream row for a session orders against the 404 that marked it missing. A later sequence
 * of the same daemon run is newer and clears the marker; an earlier one is stale. A row from
 * another run (the previous daemon's stream still draining during a handoff, or a session
 * published again by a replacement daemon) cannot be ordered against the lookup, so it is not
 * applied and the current daemon is asked instead (`revalidateMissing`). A 404 without a cursor
 * (an older daemon) is cleared by any row.
 */
function streamRowOrder(missing: true | RuntimeCursor | undefined, cursor: RuntimeCursor): 'newer' | 'stale' | 'unordered' {
  if (!missing || missing === true) return 'newer';
  if (cursor.incarnation !== missing.incarnation) return 'unordered';
  return cursor.sequence > missing.sequence ? 'newer' : 'stale';
}

/** Let the current daemon settle sessions the stream could not order against their 404. */
function revalidateMissing(ids: readonly string[]): void {
  for (const id of ids) {
    void useSessionStore.getState().ensureSessionDetail(id, { force: true }).catch(() => {
      // A second 404 stamps the marker with the current run; other failures stay on the record.
    });
  }
}

function clearMissing(missing: Record<string, true | RuntimeCursor>, ids: string[]): Record<string, true | RuntimeCursor> {
  if (!ids.some(id => missing[id])) return missing;
  const next = { ...missing };
  for (const id of ids) delete next[id];
  return next;
}

function dropSessionDetail(state: SessionState, id: string) {
  const row = selectSessionRow(state, id);
  const details = { ...state.details };
  putDetail(details, id, { epoch: ++lastDetailEpoch, pins: details[id]?.pins }, Boolean(state.sessionsById[id]));
  return { details, onDemandOrder: state.onDemandOrder.filter(key => key !== id), sessionRemovalEpoch: state.sessionRemovalEpoch + 1, ...catalogEpochs(state, row ? [row] : [], !row, []) };
}
