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

import { create } from 'zustand';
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
  /** Sessions whose detail row is older than the stream; a fetch replaces it in place. */
  staleDetailIds: Record<string, true>;
  /** Bumped by every row change and `detail_changed`, so an in-flight detail fetch can tell it is stale. */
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
  ensureSessionDetail: (id: string) => Promise<SessionRow | undefined>;
  dispatchAction: (action: ControllerAction) => Promise<ActionResult>;
  /** Toggle server mute state and reflect it optimistically unless the stream already moved this row. */
  setNotificationsIgnored: (id: string, ignored: boolean) => Promise<void>;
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
const muteRequests = new Map<string, number>();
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
        .ensureSessionDetail(id)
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
  const rows: Record<string, SessionRow> = extraSession
    ? { ...sessionsById, [extraSession.id]: extraSession }
    : sessionsById;
  const liveKeys = new Set<string>();
  const pendingSummaryIds = new Set<string>();
  for (const row of Object.values(rows)) {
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
      onUnauthorized: () => get().handleSignedOut(),
      onUpgrade: pending => set({ upgrading: pending }),
    });
    set({ auth: 'checking', bootError: null });
    // A conversation route starts its fetch now; the snapshot is not needed to ask for it.
    const route = parseRoute(location.hash);
    if (route.name === 'conversation') {
      void useTranscriptStore.getState().openConversation(route.sessionId);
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
    muteRequests.clear();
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
    set(state => ({
      meta: meta as SnapshotMetadata,
      decisionCards: snapshot.decision_cards !== undefined ? sortDecisionCards(snapshot.decision_cards) : state.decisionCards,
      decisionCardsCursor: snapshot.decision_cards !== undefined ? snapshot.cursor : null,
      sessionsById: rows,
      staleDetailIds: {},
      detailEpochs: Object.fromEntries(Object.keys(rows).map(id => [id, (state.detailEpochs[id] ?? 0) + 1])),
      interned,
      cursor,
      // A snapshot frame lists every session; the REST snapshot lists none, so keep what is known.
      conversationVersions: versions ? { ...versions } : state.conversationVersions,
    }));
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
        const conversationVersions = { ...current.conversationVersions };
        for (const [id, version] of versions) {
          if (current.sessionsById[id]) conversationVersions[id] = version;
        }
        return { conversationVersions };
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
    const interned: InternedTable = { ...state.interned, ...(frame.interned ?? {}) };
    // Resolve every row first: an unknown reference must leave state untouched.
    const changes = frame.sessions.map(([id, row]) => {
      if (row && row.id !== id) throw new Error('Invalid runtime session changes');
      return [id, row ? resolveSessionInterned(row, interned) : null] as const;
    });
    if (frame.metadata.decision_cards !== undefined) decisionCardBatch = null;
    set(current => {
      const sessionsById = { ...current.sessionsById };
      const staleDetailIds = { ...current.staleDetailIds };
      const detailEpochs = { ...current.detailEpochs };
      const conversationVersions = { ...current.conversationVersions };
      for (const [id, row] of changes) {
        detailEpochs[id] = (detailEpochs[id] ?? 0) + 1;
        const held = sessionsById[id];
        if (!row) {
          delete sessionsById[id];
          delete staleDetailIds[id];
          delete conversationVersions[id];
        } else if (held && held.detail !== false && row.detail === false) {
          // Keep the mounted detail row; the summary's fields are newer, the rest refreshes.
          sessionsById[id] = overlaySummary(held, row);
          staleDetailIds[id] = true;
        } else {
          sessionsById[id] = row;
          delete staleDetailIds[id];
        }
      }
      for (const id of frame.detail_changed ?? []) {
        detailEpochs[id] = (detailEpochs[id] ?? 0) + 1;
        const held = sessionsById[id];
        if (held && held.detail !== false) staleDetailIds[id] = true;
      }
      for (const [id, version] of Object.entries(frame.conversation_versions ?? {})) {
        if (sessionsById[id]) conversationVersions[id] = version;
      }
      const { sessions: _s, cursor: _c, interned: _i, ...metadata } = frame.metadata as Record<string, unknown>;
      return {
        sessionsById,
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

  ensureSessionDetail: async id => {
    const current = get().sessionsById[id];
    if (!current || (current.detail !== false && !get().staleDetailIds[id])) return current;
    const active = detailRequests.get(id);
    if (active) {
      await active;
      return get().sessionsById[id];
    }
    const epoch = get().detailEpochs[id] ?? 0;
    const request = (async () => {
      set(state => ({ detailLoadingIds: { ...state.detailLoadingIds, [id]: true } }));
      try {
        const result = await getSessionRow(id);
        if (!result?.row || result.row.id !== id) {
          throw new Error(t('The server returned an invalid session detail row'));
        }
        const row = result.row;
        let changedMeanwhile = false;
        set(state => {
          const held = state.sessionsById[id];
          if (!held) return state;
          changedMeanwhile = (state.detailEpochs[id] ?? 0) !== epoch;
          const { [id]: _error, ...detailErrors } = state.detailErrors;
          const { [id]: _stale, ...unstale } = state.staleDetailIds;
          if (!changedMeanwhile) {
            return { sessionsById: { ...state.sessionsById, [id]: row }, staleDetailIds: unstale, detailErrors };
          }
          // The stream moved while this answer was in flight. A detail row, even an older
          // one, lets the conversation mount now; the newer summary fields lie over it and
          // the row stays stale until a later fetch confirms it.
          if (held.detail !== false) return { detailErrors };
          return {
            sessionsById: { ...state.sessionsById, [id]: overlaySummary(row, held) },
            staleDetailIds: { ...state.staleDetailIds, [id]: true as const },
            detailErrors,
          };
        });
        if (changedMeanwhile) scheduleDetailRetry(id);
        else cancelDetailRetry(id);
        pruneElicitationSubmissionsForSessions(get().sessionsById);
      } catch (error) {
        if ((get().detailEpochs[id] ?? 0) !== epoch) {
          scheduleDetailRetry(id);
          return;
        }
        set(state => ({ detailErrors: { ...state.detailErrors, [id]: describe(error) } }));
        throw error;
      } finally {
        set(state => {
          const { [id]: _done, ...detailLoadingIds } = state.detailLoadingIds;
          return { detailLoadingIds };
        });
      }
    })();
    detailRequests.set(id, request);
    try {
      await request;
    } finally {
      if (detailRequests.get(id) === request) detailRequests.delete(id);
    }
    return get().sessionsById[id];
  },

  dispatchAction: action => postAction(action),

  setNotificationsIgnored: async (id, ignored) => {
    const generation = bootGeneration;
    const startEpoch = get().detailEpochs[id] ?? 0;
    const seq = (muteRequests.get(id) ?? 0) + 1;
    muteRequests.set(id, seq);
    try {
      await postAction({
        action: 'set-session-notifications-ignored',
        session_id: id,
        ignored,
      });
      set(state => {
        if (generation !== bootGeneration || muteRequests.get(id) !== seq) return state;
        if ((state.detailEpochs[id] ?? 0) !== startEpoch) return state;
        const current = state.sessionsById[id];
        if (!current || (current.notifications_ignored === true) === ignored) return state;
        return {
          sessionsById: {
            ...state.sessionsById,
            [id]: { ...current, notifications_ignored: ignored } as SessionRow,
          },
        };
      });
    } finally {
      if (muteRequests.get(id) === seq) muteRequests.delete(id);
    }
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
