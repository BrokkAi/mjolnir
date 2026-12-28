import { resolveSessionInterned, type ViewerSessionsQuery, type ViewerSessionsResponse, type ViewerSessionsPage } from './types';
// HTTP transport for the Mjolnir viewer API.
//
// One entry point, `apiFetch`, owns the cross-cutting rules:
// - Credentials ride on the session cookie (`credentials: 'include'`).
// - `401` tells the auth owner the session ended and fails the request.
// - `503` with `x-mj-upgrade: pending` is the daemon explicitly refusing
//   admission during an upgrade handoff. The request was not accepted, so the
//   exact same request (same body, same command IDs) is sent again once the
//   daemon answers `/` normally, unless the caller opts out for an action
//   tied to a snapshot. Any other failure is reported, never retried.
// - Error bodies are `{ error, code? }`; `ApiError` keeps both.

import type {
  ActionResult,
  AuthSessionStatus,
  BrowserTranscript,
  ManagedProfileResponse,
  CompletePathRequest,
  ContainerUpgradePreview,
  ControllerAction,
  CreateBundleRequest,
  CreateBundleResponse,
  CreatedProject,
  CreateProjectRequest,
  GitIdentity,
  GuardianStatsResponse,
  HistoryPage,
  LaunchOptions,
  MovePreparation,
  MoveSelection,
  NativeHistoryPage,
  NewSessionPreflightRequest,
  NotificationMessage,
  NotificationMessageSelector,
  PathCompletion,
  PreflightNew,
  ProviderProfileSelectionRequest,
  QuotaProvider,
  PreflightResume,
  PreflightResumeRequest,
  ProjectCatalogView,
  ProjectDiscovery,
  ProjectDiscoveryRequest,
  ProfileLoginStatuses,
  PromptHistory,
  PromptHistoryScope,
  PushDeviceStatus,
  PushKey,
  SessionDiff,
  SessionRowResponse,
  SettingsDocument,
  SettingsEdit,
  SettingsEditResponse,
  SettingsPageResponse,
  SubagentOptions,
  SessionListing,
  SuspendPreflight,
  SuspendPreflightQuery,
  ToolCallDetailResponse,
  TranscriptionStatus,
  UploadedAttachment,
  ViewerClientState,
  ViewerSnapshotWire,
  WebViewerAccess,
  WikiBrief,
  WikiHitTranscript,
  WikiRestoreBody,
  WikiRestoreResponse,
  WikiSearchPage,
  WikiSessionInfo,
  WikiSyncStatus,
  JsonValue,
} from './types';
import { activeLanguage, t } from '../l10n';

export class ApiError extends Error {
  readonly status: number;
  readonly code?: string;
  constructor(message: string, status: number, code?: string) {
    super(message);
    this.name = 'ApiError';
    this.status = status;
    this.code = code;
  }
}

/** The auth owner and the upgrade banner register here; the transport stays store-free. */
export interface ApiHooks {
  /**
   * The auth owner's current sign-in. A request belongs to the sign-in it
   * started under and runs the hooks below only while that sign-in is current.
   */
  signIn: () => number;
  /** A request got `401`. */
  onUnauthorized: () => void;
  /** An upgrade handoff started (`true`) or ended (`false`). */
  onUpgrade: (pending: boolean) => void;
  /** The desktop daemon epoch; omitted in the web viewer. */
  presenceEpoch?: () => Promise<string | null>;
}

let hooks: ApiHooks = { signIn: () => 0, onUnauthorized: () => {}, onUpgrade: () => {} };
let upgradeWaits: { signIn: number; count: number } | undefined;

export function configureApi(next: Partial<ApiHooks>): void {
  hooks = { ...hooks, ...next };
  if (next.signIn) upgradeWaits = undefined;
}

export function currentApiSignIn(signIn = hooks.signIn()): () => boolean {
  return () => hooks.signIn() === signIn;
}

/** Outcome of the attempt in flight, for callers that cannot replay uncertain writes. */
export interface ApiAttemptState {
  /** True only while the daemon explicitly refused admission and the request is waiting to be retried. */
  refused: boolean;
}

export interface ApiRequest {
  method?: 'GET' | 'POST' | 'PUT' | 'DELETE';
  /** Serialized as JSON with `content-type: application/json`. */
  json?: unknown;
  /** A raw body (attachments); the caller sets `content-type`. */
  body?: BodyInit;
  headers?: Record<string, string>;
  query?: Record<string, string | number | boolean | string[] | undefined | null>;
  signal?: AbortSignal;
  /** Cancels only attempts not yet accepted, including upgrade waits. */
  retrySignal?: AbortSignal;
  /** Report an upgrade refusal instead of replaying an action after handoff. */
  retryOnUpgrade?: boolean;
  /** Updated synchronously around attempts so a caller can tell refusal from a lost acknowledgement. */
  attemptState?: ApiAttemptState;
}

const UPGRADE_POLL_MS = 250;

function withQuery(path: string, query: ApiRequest['query']): string {
  if (!query) return path;
  const params = new URLSearchParams();
  for (const [key, value] of Object.entries(query)) {
    if (value === undefined || value === null) continue;
    if (Array.isArray(value)) for (const item of value) params.append(key, item);
    else params.set(key, String(value));
  }
  const text = params.toString();
  return text ? `${path}?${text}` : path;
}

export function sleep(ms: number, signal?: AbortSignal): Promise<void> {
  return new Promise((resolve, reject) => {
    if (signal?.aborted) { reject(signal.reason); return; }
    const done = () => { signal?.removeEventListener('abort', abort); resolve(); };
    const timer = setTimeout(done, ms);
    const abort = () => { clearTimeout(timer); reject(signal?.reason); };
    signal?.addEventListener('abort', abort, { once: true });
  });
}

/** Read a body nobody needs to its end so Chromium does not report an aborted fetch. */
async function drain(response: Response): Promise<void> {
  await response.arrayBuffer().catch(() => {});
}

/** Wait out an upgrade handoff; stops early once the request's sign-in ends. */
async function waitForUpgrade(signal: AbortSignal | undefined, signIn: number, current: () => boolean): Promise<void> {
  if (!current()) return;
  if (!upgradeWaits || upgradeWaits.signIn !== signIn) upgradeWaits = { signIn, count: 0 };
  const waits = upgradeWaits;
  if (waits.count++ === 0) hooks.onUpgrade(true);
  try {
    for (;;) {
      await sleep(UPGRADE_POLL_MS, signal);
      if (!current()) return;
      try {
        // On desktop GET / loads the shell. HEAD / reaches the daemon.
        const probe = await fetch('/', { method: 'HEAD', signal, cache: 'no-store' });
        await drain(probe);
        if (probe.ok && probe.headers.get('x-mj-upgrade') !== 'pending') return;
      } catch (error) {
        if (signal?.aborted) throw error;
      }
    }
  } finally {
    waits.count--;
    if (upgradeWaits === waits && current() && waits.count === 0) hooks.onUpgrade(false);
  }
}

/**
 * One request with credentials, upgrade handling and sign-in ownership.
 * `read` turns the response into the caller's result; a request whose
 * sign-in ended before that finished fails instead of handing its result,
 * or its error, to the next sign-in.
 */
async function send<T>(path: string, request: ApiRequest, read: (response: Response) => Promise<T>): Promise<T> {
  const url = withQuery(path, request.query);
  // The daemon words its refusals in the language this page is shown in.
  const headers: Record<string, string> = { 'accept-language': activeLanguage(), ...request.headers };
  let body = request.body;
  if (request.json !== undefined) {
    headers['content-type'] = 'application/json';
    body = JSON.stringify(request.json);
  }
  const init: RequestInit = {
    method: request.method ?? (body === undefined ? 'GET' : 'POST'),
    credentials: 'include',
    headers,
    body,
    signal: request.signal,
  };
  const signIn = hooks.signIn();
  const current = currentApiSignIn(signIn);
  for (;;) {
    request.retrySignal?.throwIfAborted();
    if (request.attemptState) request.attemptState.refused = false;
    const response = await fetch(url, init);
    // A request its owner cancelled while the body drained decides nothing,
    // and one whose sign-in has ended speaks for no one: neither raises the
    // upgrade banner or signs the viewer out.
    if (request.retryOnUpgrade !== false && response.status === 503 && response.headers.get('x-mj-upgrade') === 'pending') {
      if (request.attemptState) request.attemptState.refused = true;
      if (request.retrySignal) {
        // This response explicitly refused admission; its body cannot block cancellation.
        void response.body?.cancel().catch(() => {});
      } else {
        await drain(response);
      }
      const retrySignal = request.retrySignal ?? request.signal;
      retrySignal?.throwIfAborted();
      await waitForUpgrade(retrySignal, signIn, current);
      // Never resend under a later sign-in; fail as that sign-in's requests do.
      if (!current()) throw new ApiError(t('unauthorized'), 401);
      continue;
    }
    if (response.status === 401) {
      await drain(response);
      request.signal?.throwIfAborted();
      if (current()) hooks.onUnauthorized();
      throw new ApiError(t('unauthorized'), 401);
    }
    const settled = await read(response).then(
      value => ({ ok: true as const, value }),
      (error: unknown) => ({ ok: false as const, error }),
    );
    if (!current()) throw new ApiError(t('unauthorized'), 401);
    if (!settled.ok) throw settled.error;
    return settled.value;
  }
}

/**
 * Fetch with credentials and upgrade handling; the caller reads the body, so
 * only the response, not the body, is checked against the sign-in. For
 * streams outside the signed-in viewer (the desktop terminal window).
 */
export function rawFetch(path: string, request: ApiRequest = {}): Promise<Response> {
  return send(path, request, async response => response);
}

/** `unexplained` is the message for a refusal that carries no reason from the daemon. */
async function failure(response: Response, unexplained?: string): Promise<ApiError> {
  const text = await response.text().catch(() => '');
  let message = unexplained ?? (response.statusText || `HTTP ${response.status}`);
  let code: string | undefined;
  if (text) {
    try {
      const body = JSON.parse(text) as { error?: unknown; code?: unknown };
      if (typeof body.error === 'string' && body.error) message = body.error;
      if (typeof body.code === 'string') code = body.code;
    } catch {
      message = unexplained ?? text.slice(0, 500);
    }
  }
  return new ApiError(message, response.status, code);
}

/** JSON request. Resolves `undefined` for `202`/`204` (empty body). */
export function apiFetch<T>(path: string, request: ApiRequest = {}): Promise<T> {
  return send(path, request, async response => {
    if (!response.ok) throw await failure(response);
    if (response.status === 202 || response.status === 204) {
      await drain(response);
      return undefined as T;
    }
    return (await response.json()) as T;
  });
}

export function apiFetchText(path: string, request: ApiRequest = {}): Promise<string> {
  return send(path, request, async response => {
    if (!response.ok) throw await failure(response);
    return response.text();
  });
}

const seg = encodeURIComponent;

/* -------------------------------------------------------------------------- */
/* Auth                                                                       */
/* -------------------------------------------------------------------------- */

export const getAuthSession = (signal?: AbortSignal) =>
  apiFetch<AuthSessionStatus>('/auth/session', { signal });

/** `204` on success, `401` bad code, `429` locked out. */
export async function login(code: string): Promise<void> {
  const response = await fetch('/auth/session', {
    method: 'POST',
    credentials: 'include',
    headers: { 'content-type': 'application/json' },
    body: JSON.stringify({ code }),
  });
  if (response.ok) {
    await drain(response);
    return;
  }
  // A wrong code is a `401` the login form shows itself, not a signed-out event.
  throw await failure(response);
}

export async function logout(): Promise<void> {
  const response = await fetch('/auth/session', { method: 'DELETE', credentials: 'include' });
  if (!response.ok) throw await failure(response);
  await drain(response);
}

/* -------------------------------------------------------------------------- */
/* Snapshot and rows                                                          */
/* -------------------------------------------------------------------------- */

export const getSnapshot = (signal?: AbortSignal) =>
  apiFetch<ViewerSnapshotWire>('/api/v1/snapshot', { signal });

/** A page of a keep directory, newest first. `encodedPath` is percent-encoded: a path need not be text. */
export const listKeepFiles = (
  id: string,
  encodedPath: string,
  offset: number,
  limit: number,
  signal?: AbortSignal,
) =>
  apiFetch<SessionListing>(`/api/v1/sessions/${seg(id)}/files?path=${encodedPath}&list=true&keep=true&sort=newest&offset=${offset}&limit=${limit}`, {
    signal,
  });

export const getSessionRow = (id: string, signal?: AbortSignal) =>
  apiFetch<SessionRowResponse>(`/api/v1/sessions/${seg(id)}/row`, { signal });

/* -------------------------------------------------------------------------- */
/* Conversations                                                              */
/* -------------------------------------------------------------------------- */

export interface ConversationQuery {
  afterSeq?: number;
  presentationKey?: string;
}

export const getConversation = (id: string, query: ConversationQuery = {}, signal?: AbortSignal) =>
  apiFetch<BrowserTranscript>(`/api/v1/conversations/${seg(id)}`, {
    query: { after_seq: query.afterSeq, presentation_key: query.presentationKey },
    signal,
  });

export const markActivityRead = (through_seq: number, incarnation: string) =>
  apiFetch<{ read_through_seq: number; high_water_seq: number }>('/api/v1/activity/read', {
    method: 'POST', json: { through_seq, incarnation },
  });

export const markConversationRead = (id: string, through: number) =>
  apiFetch<void>(`/api/v1/conversations/${seg(id)}/read`, { method: 'POST', json: { through } });

export const markWorkspaceRead = (workspaceId: string) =>
  apiFetch<void>(`/api/v1/workspaces/${seg(workspaceId)}/read`, { method: 'POST' });

export interface HistoryCursorQuery {
  beforePosition?: number;
  beforeId?: string;
}

export const getHistory = (id: string, before?: HistoryCursorQuery, signal?: AbortSignal) =>
  apiFetch<HistoryPage>(`/api/v1/sessions/${seg(id)}/history`, {
    query: { before_position: before?.beforePosition, before_id: before?.beforeId },
    signal,
  });

export const getNativeAgentHistory = (
  id: string,
  childId: string,
  before?: HistoryCursorQuery,
  signal?: AbortSignal,
) =>
  apiFetch<NativeHistoryPage>(`/api/v1/sessions/${seg(id)}/native-agents/${seg(childId)}/history`, {
    query: { before_position: before?.beforePosition, before_id: before?.beforeId },
    signal,
  });

export const getToolDetail = (
  id: string,
  stableId: string,
  nativeChildId?: string,
  signal?: AbortSignal,
) =>
  apiFetch<ToolCallDetailResponse>(
    nativeChildId
      ? `/api/v1/sessions/${seg(id)}/native-agents/${seg(nativeChildId)}/items/${seg(stableId)}/detail`
      : `/api/v1/sessions/${seg(id)}/items/${seg(stableId)}/detail`,
    { signal },
  );

export const getSessionDiff = (
  id: string,
  options: { base?: string; paths?: string[] } = {},
  signal?: AbortSignal,
) =>
  apiFetch<SessionDiff>(`/api/v1/sessions/${seg(id)}/diff`, {
    query: { json: true, base: options.base, path: options.paths },
    signal,
  });

export const getClientState = (id: string, signal?: AbortSignal) =>
  apiFetch<ViewerClientState>(`/api/v1/sessions/${seg(id)}/client-state`, { signal });

export const putDraft = (id: string, draft: string) =>
  apiFetch<void>(`/api/v1/sessions/${seg(id)}/draft`, { method: 'PUT', json: { draft } });

export function uploadAttachment(
  id: string,
  file: Blob & { name?: string },
  kind: 'image' | 'file',
  signal?: AbortSignal,
): Promise<UploadedAttachment> {
  const headers: Record<string, string> = {
    'content-type': file.type || 'application/octet-stream',
  };
  if (kind === 'file') headers['X-Mjolnir-Filename'] = encodeURIComponent(file.name || 'attachment');
  return apiFetch<UploadedAttachment>(`/api/v1/sessions/${seg(id)}/attachments`, {
    method: 'POST',
    body: file,
    headers,
    query: kind === 'file' ? { mode: 'file' } : undefined,
    signal,
  });
}

/** How a phone or another computer signs in to this daemon's Web UI. */
export const getWebAccess = (signal?: AbortSignal) =>
  apiFetch<WebViewerAccess>('/api/v1/viewer/web-access', { signal });

/** What the daemon would transcribe speech with; `profile`'s own login is tried first. */
export const getTranscriptionStatus = (profile: string, signal?: AbortSignal) =>
  apiFetch<TranscriptionStatus>('/api/v1/viewer/audio/transcription-status', {
    query: { preferred_profile: profile },
    signal,
  });

/** Transcribe a WAV recording through the daemon. */
export const transcribeAudio = (profile: string, wav: Blob, signal?: AbortSignal) =>
  apiFetch<{ text: string }>('/api/v1/viewer/audio/transcribe', {
    method: 'POST',
    body: wav,
    headers: { 'content-type': 'audio/wav' },
    query: { preferred_profile: profile },
    signal,
  });

export const getPromptHistory = (
  id: string,
  options: { q?: string; scope?: PromptHistoryScope } = {},
  signal?: AbortSignal,
) =>
  apiFetch<PromptHistory>(`/api/v1/sessions/${seg(id)}/prompt-history`, {
    query: { q: options.q, scope: options.scope },
    signal,
  });

export const getNotificationMessage = (
  id: string,
  selector: NotificationMessageSelector,
  signal?: AbortSignal,
) =>
  apiFetch<NotificationMessage>(`/api/v1/sessions/${seg(id)}/notification-message`, {
    query: selector as unknown as Record<string, string | number>,
    signal,
  });

/* -------------------------------------------------------------------------- */
/* Actions                                                                    */
/* -------------------------------------------------------------------------- */

export type ActionOptions = Pick<ApiRequest, 'headers' | 'signal' | 'retryOnUpgrade'>;

export async function putOperatorAway(away: boolean, options?: ActionOptions): Promise<void> {
  const current = currentApiSignIn();
  options?.signal?.throwIfAborted();
  const epochProvider = hooks.presenceEpoch;
  let epoch: string | null = null;
  if (epochProvider) {
    epoch = await epochProvider().catch(() => null);
    options?.signal?.throwIfAborted();
    if (!current()) throw new ApiError(t('unauthorized'), 401);
    if (!epoch) throw new ApiError(t('The selected daemon changed.'), 409);
  }
  return apiFetch<void>('/api/v1/operator/away', {
    method: 'PUT', json: { away }, headers: epoch ? { ...options?.headers, 'x-mj-desktop-action': epoch } : options?.headers,
    retrySignal: options?.signal,
  });
}

/**
 * `POST /api/v1/actions`. New and Move can return a notice with their `202`;
 * `set-container-settings` may answer a `ContainerUpgradePreview` instead.
 */
export function dispatchAction(action: ControllerAction, options?: ActionOptions): Promise<ActionResult> {
  return send('/api/v1/actions', { method: 'POST', json: action, headers: options?.headers, signal: options?.signal, retryOnUpgrade: options?.retryOnUpgrade }, async (response): Promise<ActionResult> => {
    if (!response.ok) throw await failure(response);
    if ((action.action === 'new' || action.action === 'move') && response.status === 202) {
      const body = await response.text();
      return body ? { accepted: true, notice: JSON.parse(body).notice } : { accepted: true };
    }
    if (response.status === 202 || response.status === 204) {
      await drain(response);
      return { accepted: true };
    }
    if (action.action === 'set-container-settings') {
      const preview = (await response.json()) as ContainerUpgradePreview;
      return { accepted: true, preview };
    }
    if (action.action === 'priority-action') {
      const priority_action = (await response.json()) as import('./types').PriorityActionResult;
      return { accepted: true, priority_action };
    }
    await drain(response);
    return { accepted: true };
  });
}

/**
 * The container upgrade the daemon retained for a session whose upgrade
 * committed; the upgrade request echoes it unchanged.
 */
export const getContainerUpgradePreview = (id: string, signal?: AbortSignal) =>
  apiFetch<ContainerUpgradePreview>(`/api/v1/sessions/${seg(id)}/container-upgrade`, { signal });

/** `ControllerAction::Destroy` is `#[serde(skip)]`; destroy has its own route. */
export const destroySession = (id: string) =>
  apiFetch<void>(`/api/v1/sessions/${seg(id)}/destroy`, { method: 'POST', json: {} });

/* -------------------------------------------------------------------------- */
/* Launch, projects, preflight                                                */
/* -------------------------------------------------------------------------- */

export const getProfileProviders = (signal?: AbortSignal) =>
  apiFetch<{ providers: Record<string, QuotaProvider> }>('/api/v1/profiles/providers', { signal });

export const selectProviderProfile = (request: ProviderProfileSelectionRequest, signal?: AbortSignal) =>
  apiFetch<string>('/api/v1/profiles/select', { method: 'POST', json: request, signal });

export const getLaunchOptions = (signal?: AbortSignal) =>
  apiFetch<LaunchOptions>('/api/v1/options', { signal });

export const getProjects = (signal?: AbortSignal) =>
  apiFetch<ProjectCatalogView>('/api/v1/projects', { signal });

export const refreshProjects = (retry = false, signal?: AbortSignal) =>
  apiFetch<ProjectCatalogView>('/api/v1/projects', { method: 'POST', query: { retry }, signal });

export const discoverProjects = (request: ProjectDiscoveryRequest, signal?: AbortSignal) =>
  apiFetch<ProjectDiscovery>('/api/v1/projects/discover', { method: 'POST', json: request, signal });

export const createProject = (request: CreateProjectRequest) =>
  apiFetch<CreatedProject>('/api/v1/projects/create', { method: 'POST', json: request });

export const completePath = (request: CompletePathRequest, signal?: AbortSignal) =>
  apiFetch<PathCompletion>('/api/v1/paths/complete', { method: 'POST', json: request, signal });

export const createBundle = (request: CreateBundleRequest) =>
  apiFetch<CreateBundleResponse>('/api/v1/bundles', { method: 'POST', json: { ...request, include_project: true } });

export const deleteBundle = (bundleId: string) =>
  apiFetch<void>(`/api/v1/bundles/${seg(bundleId)}`, { method: 'DELETE' });

export const preflightNew = (request: NewSessionPreflightRequest, signal?: AbortSignal) =>
  apiFetch<PreflightNew>('/api/v1/preflight/new', { method: 'POST', json: request, signal });

export const preflightResume = (request: PreflightResumeRequest, signal?: AbortSignal) =>
  apiFetch<PreflightResume>('/api/v1/preflight/resume', { method: 'POST', json: request, signal });

export const getSubagentOptions = (
  profileId: string,
  query: { model?: string; harness?: string; unrestricted?: boolean; with_disabled?: boolean } = {},
  signal?: AbortSignal,
) =>
  apiFetch<SubagentOptions>(profileId ? `/api/v1/profiles/${seg(profileId)}/subagent-options` : '/api/v1/subagent-options', {
    query,
    signal,
  });

export const prepareMove = (selection: MoveSelection, signal?: AbortSignal) =>
  apiFetch<MovePreparation>('/api/v1/moves/prepare', { method: 'POST', json: selection, signal, query: { include_recovery_hint: true } });

export const suspendPreflight = (
  id: string,
  query: SuspendPreflightQuery = {},
  signal?: AbortSignal,
) =>
  apiFetch<SuspendPreflight>(`/api/v1/sessions/${seg(id)}/suspend-preflight`, {
    query: { ...query },
    signal,
  });

/* -------------------------------------------------------------------------- */
/* Wiki                                                                       */
/* -------------------------------------------------------------------------- */

export const searchWiki = (q?: string, limit?: number, signal?: AbortSignal) =>
  apiFetch<WikiSearchPage>('/api/v1/wiki/search', { query: { q, limit, archive_error: true }, signal });

/** The startup archive import's status. Asking for it never starts a scan. */
export const getWikiArchiveStatus = (signal?: AbortSignal) =>
  apiFetch<WikiSyncStatus>('/api/v1/wiki/sync', { method: 'POST', signal });

export const startWikiSync = () => apiFetch<WikiSyncStatus>('/api/v1/wiki/sync', { method: 'POST', query: { native: true } });

export const watchWikiSync = (epoch: string | number, after: number, signal?: AbortSignal) =>
  apiFetch<WikiSyncStatus>('/api/v1/wiki/sync/watch', { query: { epoch, after }, signal });

export const getWikiSession = (wikiId: string, signal?: AbortSignal) =>
  apiFetch<WikiSessionInfo>(`/api/v1/wiki/sessions/${seg(wikiId)}`, { signal });

export const getWikiBrief = (wikiId: string, maxChars?: number, signal?: AbortSignal) =>
  apiFetch<WikiBrief>(`/api/v1/wiki/sessions/${seg(wikiId)}/brief`, {
    query: { max_chars: maxChars },
    signal,
  });

export const getWikiHits = (
  wikiId: string,
  query: { q: string; context_messages?: number; per_message_chars?: number },
  signal?: AbortSignal,
) => apiFetch<WikiHitTranscript>(`/api/v1/wiki/sessions/${seg(wikiId)}/hits`, { query, signal });

export const restoreWikiSession = (wikiId: string, body: WikiRestoreBody) =>
  apiFetch<WikiRestoreResponse>(`/api/v1/wiki/sessions/${seg(wikiId)}/restore`, {
    method: 'POST',
    json: body,
  });

/* -------------------------------------------------------------------------- */
/* Settings, git identity, push                                               */
/* -------------------------------------------------------------------------- */

export const getGuardianStats = (signal?: AbortSignal) =>
  apiFetch<GuardianStatsResponse>('/api/v1/guardian/stats', { signal });

export const getSettings = (signal?: AbortSignal) =>
  apiFetch<SettingsDocument>('/api/v1/settings', { signal });

// The daemon draws the settings pages, so each request names the language
// this page shows; the daemon's own is English.

export const getSettingsPage = (draft: JsonValue, path: string[], signal?: AbortSignal) =>
  apiFetch<SettingsPageResponse>('/api/v1/settings/page', {
    method: 'POST',
    json: { draft, path, language: activeLanguage() },
    signal,
  });

export const editSettings = (draft: JsonValue, page: string[], edit: SettingsEdit) =>
  apiFetch<SettingsEditResponse>('/api/v1/settings/edit', {
    method: 'POST',
    json: { draft, page, edit, language: activeLanguage() },
  });

export const saveSettings = (original: JsonValue, draft: JsonValue, page: string[] = []) =>
  apiFetch<SettingsDocument>('/api/v1/settings/save', {
    method: 'POST',
    json: { original, draft, page, language: activeLanguage() },
  });

export const getProfileLoginStatuses = (signal?: AbortSignal) =>
  apiFetch<ProfileLoginStatuses>('/api/v1/settings/profiles/login-statuses', { method: 'POST', signal });

export const createManagedProfile = (
  original: JsonValue,
  draft: JsonValue,
  harness: string,
  key?: string,
  signal?: AbortSignal,
) =>
  apiFetch<ManagedProfileResponse>('/api/v1/settings/profiles/managed', {
    method: 'POST',
    json: {
      original,
      draft,
      harness,
      ...(key ? { key } : {}),
      language: activeLanguage(),
    },
    signal,
  });

const sessionTerminal = (id: string) => `/api/v1/viewer/sessions/${seg(id)}/terminal`;

export async function attachSessionTerminal(
  id: string,
  attach: { cols: number; rows: number; terminal_id?: string; after?: number },
  signal: AbortSignal,
) {
  const response = await rawFetch(sessionTerminal(id), { json: attach, signal });
  // A daemon from before terminals has no such route. A missing session is a 404 with a reason.
  if (!response.ok) throw await failure(response, response.status === 404
    ? t('This daemon does not serve terminals. Update Mjolnir on its machine.') : undefined);
  const terminalId = response.headers.get('x-mjolnir-terminal-id');
  if (!terminalId || !response.body) {
    void response.body?.cancel().catch(() => {});
    throw new ApiError(`HTTP ${response.status}`, response.status);
  }
  return { terminalId, stream: response.body };
}

type TerminalInput = { Bytes: number[] } | { Resize: { cols: number; rows: number } };

export function sendSessionTerminalInput(
  id: string, terminalId: string, input: TerminalInput, signal: AbortSignal, attemptState: ApiAttemptState,
  identity?: { attachment: string; sequence: number },
): Promise<Response> {
  return rawFetch(`${sessionTerminal(id)}/${seg(terminalId)}/input`, {
    json: input, signal, retrySignal: signal, attemptState,
    headers: identity && {
      'x-mjolnir-terminal-attachment': identity.attachment,
      'x-mjolnir-terminal-input-sequence': String(identity.sequence),
    },
  });
}

export const endSessionTerminal = (id: string, terminalId: string) =>
  apiFetch<void>(`${sessionTerminal(id)}/${seg(terminalId)}`, { method: 'DELETE' });

export const LOGIN_TERMINAL_ID_HEADER = 'x-mjolnir-terminal-id';

/** Open the daemon-owned interactive sign-in terminal for a saved profile. */
export async function openProfileLoginTerminal(
  profileId: string,
  cols: number,
  rows: number,
  signal?: AbortSignal,
): Promise<Response> {
  const response = await rawFetch('/api/v1/settings/profiles/login-terminal', {
    method: 'POST',
    json: { profile_id: profileId, cols, rows },
    signal,
  });
  if (!response.ok) throw await failure(response);
  return response;
}

/** Send keyboard bytes or a resize to an open login terminal. */
export async function sendProfileLoginInput(
  terminalId: string,
  input: TerminalInput,
  signal?: AbortSignal,
): Promise<void> {
  const response = await rawFetch(`/api/v1/settings/profiles/login-terminal/${seg(terminalId)}/input`, {
    method: 'POST',
    json: input,
    signal,
  });
  if (!response.ok) throw await failure(response);
  await drain(response);
}

export const getGitIdentity = (signal?: AbortSignal) =>
  apiFetch<GitIdentity>('/api/v1/git-identity', { signal });

export const saveGitIdentity = (name: string, email: string) =>
  apiFetch<GitIdentity>('/api/v1/git-identity', { method: 'POST', json: { name, email } });

export const getPushKey = (signal?: AbortSignal) => apiFetch<PushKey>('/api/v1/push/key', { signal });

export const getPushStatus = (endpoint: string, signal?: AbortSignal) =>
  apiFetch<PushDeviceStatus>('/api/v1/push/status', { query: { endpoint }, signal });

export function getUsageReport(query: import('./types').UsageReportQuery = {}, signal?: AbortSignal): Promise<import('./types').SessionUsageReport> {
  const params = new URLSearchParams();
  if (query.provider !== undefined) params.set('provider', query.provider);
  if (query.profile !== undefined) params.set('profile', query.profile);
  if (query.hour_start_ms !== undefined) params.set('hour_start_ms', String(query.hour_start_ms));
  if (query.hour_starts_ms !== undefined) params.set('hour_starts_ms', query.hour_starts_ms.join(','));
  if (query.include_suspended !== undefined) params.set('include_suspended', String(query.include_suspended));
  const suffix = params.toString();
  return apiFetch(`/api/v1/usage/report${suffix ? `?${suffix}` : ''}`, { signal });
}

export async function getViewerSessions(params: ViewerSessionsQuery, signal?: AbortSignal): Promise<ViewerSessionsPage> {
  const response = await apiFetch<ViewerSessionsResponse>('/api/v1/viewer/sessions', { query: { ...params }, signal });
  return { ...response, sessions: response.sessions.map(row => resolveSessionInterned(row, response.interned ?? {})) };
}
