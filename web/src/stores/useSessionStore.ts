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
// `staleDetailIds`, and the next detail fetch replaces it. A mounted
// conversation therefore keeps its scroll, focus, attachments and open
// elicitations while its detail refreshes.

import { useEffect, useRef } from 'react';
import { create } from 'zustand';
import { attentionSessions } from './selectors';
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

interface SessionState {
  auth: AuthState;
  streamStatus: StreamStatus;
  upgrading: boolean;
  bootError: string | null;
  meta: SnapshotMetadata | null;
  decisionCards: DecisionCard[];
  decisionCardsCursor: RuntimeCursor | null;
  sessionsById: Record<string, SessionRow>;
  onDemandSessionsById: Record<string, ViewerSession>;
  onDemandOrder: string[];
  sessionRemovalEpoch: number;
  suspendedCatalogEpoch: number;
  childCatalogEpoch: number;
  childCatalogEpochs: Record<string, number>;
  catalogResetEpoch: number;
  attentionRowIds: ReadonlySet<string>;
  elicitationRowIds: ReadonlySet<string>;
  attentionCount: number;
  /** Sessions whose detail row is older than the stream; a fetch replaces it in place. */
  staleDetailIds: Record<string, true>;
  /**
   * Renewed by every row change and `detail_changed`, so an in-flight detail fetch can tell it
   * is stale. Kept only for sessions something can compare one against (`tracksDetailEpoch`):
   * every transition that ends that releases it (`releaseDetailEpochs`).
   */
  detailEpochs: Record<string, number>;
  detailLoadingIds: Record<string, true>;
  detailErrors: Record<string, string>;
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
  forgetDestroyedSession: (id: string) => void;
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
const detailRequests = new Map<string, Promise<void>>();
// Every detail epoch comes from this one counter, so a value is never reused:
// once an untracked session's epoch is dropped, nothing that captured it can
// see it again and mistake a changed session for an unchanged one.
let lastDetailEpoch = 0;
const nextDetailEpoch = () => ++lastDetailEpoch;
/** A session needs a detail epoch only while it has a held row, a cached detail row or a request in flight. */
function tracksDetailEpoch(id: string, rows: Record<string, SessionRow>, cache: Record<string, SessionRow>): boolean {
  return Boolean(rows[id] || cache[id]) || detailRequests.has(id);
}
/** `epochs` without the entries of those `ids` that nothing tracks any more. */
function releaseDetailEpochs(
  epochs: Record<string, number>,
  ids: Iterable<string>,
  rows: Record<string, SessionRow>,
  cache: Record<string, SessionRow>,
): Record<string, number> {
  let next = epochs;
  for (const id of ids) {
    if (!(id in next) || tracksDetailEpoch(id, rows, cache)) continue;
    if (next === epochs) next = { ...epochs };
    delete next[id];
  }
  return next;
}
/** Ref-counted session IDs currently mounted by open views so LRU never evicts them. */
const pinnedOnDemand = new Map<string, number>();

export function retainSessionDetail(id: string): () => void {
  pinnedOnDemand.set(id, (pinnedOnDemand.get(id) ?? 0) + 1);
  let released = false;
  return () => {
    if (released) return;
    released = true;
    const next = (pinnedOnDemand.get(id) ?? 1) - 1;
    if (next <= 0) pinnedOnDemand.delete(id);
    else pinnedOnDemand.set(id, next);
  };
}

/**
 * Single owner for keeping an open session's detail row hydrated, pinned against
 * on-demand LRU eviction, refreshed on live-to-stopped transitions, and refreshed
 * whenever `staleDetailIds` or summary rows mark it outdated.
 */
export function useRetainedSessionDetail(
  id: string | null | undefined,
  onError?: (error: unknown) => void,
): void {
  const inLive = useSessionStore(state => Boolean(id && state.sessionsById[id]));
  const needsDetail = useSessionStore(state =>
    Boolean(id && (state.sessionsById[id]?.detail === false || state.staleDetailIds[id] === true)),
  );
  const detailEpoch = useSessionStore(state => (id ? state.detailEpochs[id] ?? 0 : 0));
  const onErrorRef = useRef(onError);
  onErrorRef.current = onError;
  const prior = useRef({ id, inLive });

  useEffect(() => {
    if (!id) return;
    let cancelled = false;
    const release = retainSessionDetail(id);
    const state = useSessionStore.getState();
    const liveRow = state.sessionsById[id];
    if (!liveRow || liveRow.detail === false || state.staleDetailIds[id]) {
      void state.ensureSessionDetail(id).catch(error => {
        if (!cancelled) onErrorRef.current?.(error);
      });
    }
    return () => {
      cancelled = true;
      release();
    };
  }, [id]);

  useEffect(() => {
    const removed = prior.current.id === id && prior.current.inLive && !inLive;
    prior.current = { id, inLive };
    if (!removed || !id) return;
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
  }, [id, inLive]);

  useEffect(() => {
    if (!id || !needsDetail) return;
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
  }, [id, needsDetail, detailEpoch]);
}
/** Wait before reading a row again after the stream moved it mid-fetch; one timer per session. */
export const DETAIL_RETRY_BACKOFF_MS = 1000;
const detailRetries = new Map<string, ReturnType<typeof setTimeout>>();

function cancelDetailRetry(id: string): void {
  const timer = detailRetries.get(id);
  if (timer === undefined) return;
  clearTimeout(timer);
  detailRetries.delete(id);
}

function scheduleDetailRetry(id: string): void {
  if (detailRetries.has(id)) return;
  detailRetries.set(
    id,
    setTimeout(() => {
      detailRetries.delete(id);
      useSessionStore
        .getState()
        .ensureSessionDetail(id, { force: true })
        .catch(error => console.warn('Could not refresh session detail', error));
    }, DETAIL_RETRY_BACKOFF_MS),
  );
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
  onDemandSessionsById: {}, onDemandOrder: [], sessionRemovalEpoch: 0, suspendedCatalogEpoch: 0, childCatalogEpoch: 0, childCatalogEpochs: {}, catalogResetEpoch: 0,
  attentionRowIds: new Set(), elicitationRowIds: new Set(), attentionCount: 0,
  staleDetailIds: {},
  detailEpochs: {},
  detailLoadingIds: {},
  detailErrors: {},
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
    set({ auth: 'checking', bootError: null });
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
    detailRequests.clear();
    for (const id of [...detailRetries.keys()]) cancelDetailRetry(id);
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
  onDemandSessionsById: {}, onDemandOrder: [], sessionRemovalEpoch: 0, suspendedCatalogEpoch: 0, childCatalogEpoch: 0, childCatalogEpochs: {}, catalogResetEpoch: 0,
  attentionRowIds: new Set(), elicitationRowIds: new Set(), attentionCount: 0,
      staleDetailIds: {},
      detailEpochs: {},
      detailLoadingIds: {},
      detailErrors: {},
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
    set(state => {
      const membershipChanges = [
        ...Object.values(state.sessionsById).filter(row => !rows[row.id]),
        ...Object.values(rows).filter(row => !state.sessionsById[row.id]),
      ];
      const catalog = catalogEpochs(state, membershipChanges, false, []);
      const onDemandSessionsById = Object.fromEntries(Object.entries(state.onDemandSessionsById).filter(([id]) => !rows[id]));
      return {
      ...catalog,
      catalogResetEpoch: state.catalogResetEpoch + (state.meta !== null ? 1 : 0),
      meta: meta as SnapshotMetadata,
      decisionCards: snapshot.decision_cards !== undefined ? sortDecisionCards(snapshot.decision_cards) : state.decisionCards,
      decisionCardsCursor: snapshot.decision_cards !== undefined ? snapshot.cursor : null,
      sessionsById: rows,
      sessionRemovalEpoch: state.sessionRemovalEpoch + (Object.keys(state.sessionsById).some(id => !rows[id]) ? 1 : 0),
      ...derived(state, rows, Object.keys(rows), snapshot.decision_cards ?? state.decisionCards, meta.launch_failures, true),
      onDemandSessionsById,
      onDemandOrder: state.onDemandOrder.filter(id => !rows[id]),
      staleDetailIds: state.meta !== null ? Object.fromEntries(Object.keys(onDemandSessionsById).map(id => [id, true as const])) : {},
      detailEpochs: Object.fromEntries([...new Set([...Object.keys(rows), ...Object.keys(onDemandSessionsById), ...detailRequests.keys()])].map(id => [id, nextDetailEpoch()])),
      interned,
      cursor,
      // A snapshot frame lists every session; the REST snapshot lists none, so keep what is known.
      conversationVersions: versions ? { ...versions } : state.conversationVersions,
    }; });
    pruneElicitationSubmissionsForSessions(get().sessionsById);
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
      get().applySnapshot(frame.snapshot, frame.conversation_versions ?? {});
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
    const changes = frame.sessions.map(([id, row]) => {
      if (row && row.id !== id) throw new Error('Invalid runtime session changes');
      return [id, row ? resolveSessionInterned(row, interned) : null] as const;
    });
    if (frame.metadata.decision_cards !== undefined) decisionCardBatch = null;
    set(current => {
      const sessionsChanged = changes.length > 0;
      const detailChangedIds = frame.detail_changed ?? [];
      const sessionsById = sessionsChanged ? { ...current.sessionsById } : current.sessionsById;
      let staleDetailIds = sessionsChanged ? { ...current.staleDetailIds } : current.staleDetailIds;
      let detailEpochs = sessionsChanged ? { ...current.detailEpochs } : current.detailEpochs;
      let staleCloned = sessionsChanged;
      let epochsCloned = sessionsChanged;
      let conversationVersions = current.conversationVersions;
      let versionsCloned = false;
      let onDemandSessionsById = current.onDemandSessionsById;
      let onDemandCloned = false;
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
        detailEpochs[id] = nextDetailEpoch();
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
          delete staleDetailIds[id];
          removeVersion(id);
        } else if (held && held.detail !== false && row.detail === false) {
          // Keep the mounted detail row; the summary's fields are newer, the rest refreshes.
          sessionsById[id] = overlaySummary(held, row);
          staleDetailIds[id] = true;
        } else {
          sessionsById[id] = row;
          delete staleDetailIds[id];
        }
      }
      for (const [id, row] of changes) {
        if (row && onDemandSessionsById[id]) {
          if (!onDemandCloned) {
            onDemandSessionsById = { ...onDemandSessionsById };
            onDemandCloned = true;
          }
          delete onDemandSessionsById[id];
        }
      }
      if (onDemandCloned) {
        onDemandOrder = onDemandOrder.filter(key => Boolean(onDemandSessionsById[key]));
      }
      detailEpochs = releaseDetailEpochs(detailEpochs, changes.map(([id]) => id), sessionsById, onDemandSessionsById);
      for (const id of detailChangedIds) {
        if (!tracksDetailEpoch(id, sessionsById, onDemandSessionsById)) continue;
        const held = sessionsById[id];
        if (!epochsCloned) { detailEpochs = { ...detailEpochs }; epochsCloned = true; }
        detailEpochs[id] = nextDetailEpoch();
        if ((held && held.detail !== false) || (!held && onDemandSessionsById[id])) {
          if (!staleCloned) { staleDetailIds = { ...staleDetailIds }; staleCloned = true; }
          staleDetailIds[id] = true;
        }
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
        sessionsById, onDemandSessionsById, onDemandOrder, sessionRemovalEpoch,
        ...catalogEpochs(current, membershipChanges, frame.suspended_sessions_changed === true, frame.children_changed_parents ?? []),
        ...(needsDerived
          ? derived(current, sessionsById, changes.map(([id]) => id), frame.metadata.decision_cards ?? current.decisionCards, frame.metadata.launch_failures ?? current.meta?.launch_failures)
          : {}),
        staleDetailIds,
        detailEpochs,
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
    return true;
  },

  ensureSessionDetail: async (id, options) => {
    const current = get().sessionsById[id];
    if (!options?.force && current && current.detail !== false && !get().staleDetailIds[id]) return current;
    const active = detailRequests.get(id);
    if (active) {
      await active;
      return selectSessionRow(get(), id);
    }
    const epoch = get().detailEpochs[id] ?? 0;
    const generation = bootGeneration;
    const request = (async () => {
      try {
        const result = await getSessionRow(id);
        if (!result?.row || result.row.id !== id) {
          throw new Error(t('The server returned an invalid session detail row'));
        }
        const row = result.row;
        if (generation !== bootGeneration) return;
        let changedMeanwhile = false;
        set(state => {
          const held = state.sessionsById[id];
          if (!held) {
            changedMeanwhile = (state.detailEpochs[id] ?? 0) !== epoch;
            const { [id]: _error, ...detailErrors } = state.detailErrors;
            const order = [...state.onDemandOrder.filter(key => key !== id), id];
            const cache = { ...state.onDemandSessionsById, [id]: row };
            const staleDetailIds = { ...state.staleDetailIds };
            if (changedMeanwhile) staleDetailIds[id] = true;
            else delete staleDetailIds[id];
            const evicted: string[] = [];
            while (order.length > 64) {
              const index = order.findIndex(other => other !== id && !pinnedOnDemand.has(other));
              if (index < 0) break;
              const [gone] = order.splice(index, 1);
              evicted.push(gone);
              delete cache[gone];
              delete staleDetailIds[gone];
            }
            const detailEpochs = releaseDetailEpochs(state.detailEpochs, evicted, state.sessionsById, cache);
            return { onDemandSessionsById: cache, onDemandOrder: order, detailErrors, staleDetailIds, detailEpochs };
          }
          changedMeanwhile = (state.detailEpochs[id] ?? 0) !== epoch;
          const { [id]: _error, ...detailErrors } = state.detailErrors;
          const { [id]: _stale, ...unstale } = state.staleDetailIds;
          if (!changedMeanwhile) {
            const rows = { ...state.sessionsById, [id]: row };
            return { sessionsById: rows, ...derived(state, rows, [id], state.decisionCards, state.meta?.launch_failures), staleDetailIds: unstale, detailErrors };
          }
          // The stream moved while this answer was in flight. A detail row, even an older
          // one, lets the conversation mount now; the newer summary fields lie over it and
          // the row stays stale until a later fetch confirms it.
          if (held.detail !== false) return { detailErrors };
          const rows = { ...state.sessionsById, [id]: overlaySummary(row, held) };
          return {
            sessionsById: rows,
            ...derived(state, rows, [id], state.decisionCards, state.meta?.launch_failures),
            staleDetailIds: { ...state.staleDetailIds, [id]: true as const },
            detailErrors,
          };
        });
        if (changedMeanwhile) scheduleDetailRetry(id);
        else cancelDetailRetry(id);
        pruneElicitationSubmissionsForSessions(get().sessionsById);
      } catch (error) {
        if (generation !== bootGeneration) return;
        if ((get().detailEpochs[id] ?? 0) !== epoch) {
          scheduleDetailRetry(id);
          return;
        }
        set(state => {
          if (error instanceof ApiError && error.status === 404 && !state.sessionsById[id]) {
            const { [id]: _missing, ...onDemandSessionsById } = state.onDemandSessionsById;
            const { [id]: _stale, ...staleDetailIds } = state.staleDetailIds;
            return { onDemandSessionsById, onDemandOrder: state.onDemandOrder.filter(key => key !== id), staleDetailIds, detailErrors: { ...state.detailErrors, [id]: describe(error) } };
          }
          return { detailErrors: { ...state.detailErrors, [id]: describe(error) } };
        });
        throw error;
      }
    })();
    // The loading flag mirrors this request's slot: only the request that still
    // holds the slot ends it, so one from before a sign-out cannot end its replacement.
    detailRequests.set(id, request);
    set(state => ({ detailLoadingIds: { ...state.detailLoadingIds, [id]: true } }));
    try {
      await request;
    } finally {
      if (detailRequests.get(id) === request) {
        detailRequests.delete(id);
        set(state => {
          const { [id]: _done, ...detailLoadingIds } = state.detailLoadingIds;
          return { detailLoadingIds, detailEpochs: releaseDetailEpochs(state.detailEpochs, [id], state.sessionsById, state.onDemandSessionsById) };
        });
      }
    }
    return selectSessionRow(get(), id);
  },

  dispatchAction: async action => {
    const result = await postAction(action);
    if ('session_id' in action && get().onDemandSessionsById[action.session_id]) {
      void get().ensureSessionDetail(action.session_id, { force: true }).catch(error => console.warn('Could not refresh session detail', error));
    }
    return result;
  },

  forgetDestroyedSession: id => {
    cancelDetailRetry(id);
    set(state => {
      const { [id]: _removed, ...onDemandSessionsById } = state.onDemandSessionsById;
      const { [id]: _stale, ...staleDetailIds } = state.staleDetailIds;
      const row = state.sessionsById[id] ?? state.onDemandSessionsById[id];
      const detailEpochs = releaseDetailEpochs(state.detailEpochs, [id], state.sessionsById, onDemandSessionsById);
      return { onDemandSessionsById, onDemandOrder: state.onDemandOrder.filter(key => key !== id), staleDetailIds, detailEpochs, sessionRemovalEpoch: state.sessionRemovalEpoch + 1, ...catalogEpochs(state, row ? [row] : [], !row, []) };
    });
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

export function selectSessionRow(state: Pick<SessionState, 'sessionsById' | 'onDemandSessionsById'>, id: string): SessionRow | undefined {
  return state.sessionsById[id] ?? state.onDemandSessionsById[id];
}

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
    if (card.status === 'open' && row && (card.kind === 'review_checkin' || row.detail === false || row.notifications_ignored !== true)) counted.add(row.id);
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
