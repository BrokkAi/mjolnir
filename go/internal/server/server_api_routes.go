// Port of mj-server/src/server/api/routes.rs.
//
// The `/api/v1` router, its authentication and response-header layers, and the
// query types of its list routes.

package server

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// router builds the `/api/v1` routes (nested under `/api/v1` by routesRouter):
// the viewer's own routes (snapshot, conversations, actions, preflights,
// bundles, projects, images), the session, workspace, wiki, usage and
// checkpoint routes, the cookie-only settings routes, and the dashboard and
// terminal-operation routes merged from their modules. The route table, with
// each route's method, path, body limit and layers (`named_body_limit`,
// `require_api_auth`, `require_session`, `api_response_headers`, the last
// outermost so a 401 carries the version header), is the body of Rust's
// `router`; port it route for route. A Rust `{*path}` wildcard is a Go
// `{path...}` segment.
//
// The routes, exactly as Rust's `Router` declares them (path => METHOD handler [layers]);
// the Go handler is the camelCase of the Rust name (a handler renamed to avoid a collision says so in its doc):
//
//	/settings => GET read_settings
//	/settings/page => POST render_settings_page [named_body_limit(MAX_SETTINGS_BODY_BYTES)]
//	/settings/edit => POST edit_settings [named_body_limit(MAX_SETTINGS_BODY_BYTES)]
//	/settings/save => POST save_settings [named_body_limit(MAX_SETTINGS_BODY_BYTES)]
//	/settings/profiles/login-statuses => POST profile_login_statuses [require_session]
//	/settings/profiles/login-terminal => POST open_profile_login_terminal [require_session]
//	/settings/profiles/login-terminal/{terminal_id}/input => POST send_login_input [require_session]
//	/settings/profiles/managed => POST managed_profile_settings [named_body_limit(MAX_SETTINGS_BODY_BYTES), require_session]
//	/viewer/web-access => GET web_access [require_session]
//	/viewer/sessions/{session_id}/terminal => POST attach_session_terminal [require_session]
//	/viewer/sessions/{session_id}/terminal/{terminal_id}/input => POST session_terminal_input [require_session]
//	/viewer/sessions/{session_id}/terminal/{terminal_id} => DELETE end_session_terminal [require_session]
//	/viewer/audio/transcription-status => GET transcription_status [require_session]
//	/viewer/audio/transcribe => POST transcribe_audio [require_session, named_body_limit(25 * 1024 * 1024)]
//	/push/key => GET push_key
//	/push/status => GET push_device_status
//	/snapshot => GET viewer::snapshot
//	/sessions/{session_id}/row => GET viewer::session_row
//	/sessions/{session_id}/notification-message => GET viewer::notification_message
//	/conversations/{session_id} => GET viewer::conversation
//	/conversations/{session_id}/read => POST viewer::mark_conversation_read
//	/viewer/events => GET viewer::events
//	/bundles => POST viewer::create_bundle
//	/bundles/{bundle_id} => DELETE remove_project
//	/preflight/new => POST viewer::preflight_new
//	/preflight/resume => POST viewer::preflight_resume
//	/paths/complete => POST viewer::complete_path
//	/projects/discover => POST viewer::discover_projects
//	/projects/create => POST createProject
//	/projects => GET viewer::read_projects, POST viewer::refresh_projects
//	/git-identity => GET viewer::read_git_identity, POST viewer::save_git_identity
//	/moves/prepare => POST viewer::prepare_move
//	/sessions/{session_id}/client-state => GET viewer::client_state
//	/sessions/{session_id}/attachments => POST viewer::upload_attachment [named_body_limit(MAX_ATTACHMENT_UPLOAD_BYTES)]
//	/sessions/{session_id}/draft => PUT viewer::save_draft [named_body_limit(MAX_PROMPT_TEXT_BODY_BYTES)]
//	/sessions/{session_id}/prompt-history => GET viewer::prompt_history
//	/workspaces/{workspace_id}/read => POST viewer::mark_workspace_read
//	/actions => POST viewer::action [named_body_limit(MAX_PROMPT_BODY_BYTES)]
//	/images/build => POST images::start
//	/images/status => POST images::status
//	/images/operations/{id} => GET images::follow, DELETE images::cancel
//	/sessions/{session_id}/native-agents/{child_id}/history => GET native_agent_history
//	/sessions/{session_id}/native-agents/{child_id}/items/{stable_id}/detail => GET native_agent_tool_call_detail
//	/sessions/{session_id}/items/{stable_id}/detail => GET tool_call_detail
//	/events => GET events::events
//	/github-token => GET github_token
//	/profiles/login-errors => GET profile_login_errors
//	/telemetry/status => GET telemetry_status
//	/profiles/{profile_id}/config => GET profile_config
//	/profiles/{profile_id}/subagent-options => GET subagent_options
//	/options => GET options
//	/usage/report => GET usage_report
//	/guardian/stats => GET guardian_stats
//	/sessions/{session_id}/config => PATCH set_config
//	/workspaces => GET list_workspaces, POST create_workspace
//	/workspaces/drafts => GET list_workspace_drafts
//	/workspaces/{workspace_id} => PATCH rename_workspace
//	/workspaces/{workspace_id}/touch => POST touch_workspace
//	/workspaces/{workspace_id}/close => POST close_workspace
//	/workspaces/{workspace_id}/drafts/discard => POST discard_drafts
//	/drafts/{draft_id} => GET recover_draft
//	/sessions/{session_id}/terminal-draft => PUT persist_terminal_draft [named_body_limit(mj_client::daemon::MAX_FRAME_BYTES)]
//	/sessions/{session_id}/read-receipt => POST persist_read_receipt
//	/sessions => GET list_sessions, POST start_session [named_body_limit(MAX_PROMPT_TEXT_BODY_BYTES)]
//	/sessions/cancel-new => POST cancelNewSession
//	/sessions/{session_id} => GET get_session
//	/sessions/{session_id}/subagents => GET list_subagents, POST spawn_subagent [named_body_limit(MAX_PROMPT_TEXT_BODY_BYTES)]
//	/sessions/{session_id}/turn-control => POST turn_control
//	/sessions/{session_id}/prompt => POST prompt [named_body_limit(MAX_PROMPT_TEXT_BODY_BYTES)]
//	/sessions/{session_id}/message => POST mailbox::send_message [named_body_limit(MAX_PROMPT_TEXT_BODY_BYTES)]
//	/sessions/{session_id}/queued-prompts/clear => POST clear_queue
//	/sessions/{session_id}/events => POST mailbox::enqueue_event [named_body_limit(MAX_PROMPT_TEXT_BODY_BYTES)]
//	/sessions/{session_id}/transcript => GET transcript
//	/sessions/{session_id}/history => GET transcript_history
//	/sessions/{session_id}/usage => GET usage
//	/sessions/{session_id}/usage/tree => GET usage_tree
//	/sessions/{session_id}/wait => POST wait
//	/sessions/{session_id}/suspend => POST suspend
//	/sessions/{session_id}/suspend-resolve-blockers => POST resolve_suspend_blockers
//	/sessions/{session_id}/suspend-preflight => GET suspend_preflight
//	/sessions/{session_id}/working-context => GET session_working_context
//	/sessions/{session_id}/git-status => GET session_git_status
//	/sessions/{session_id}/restart => POST restart_agent
//	/sessions/{session_id}/container-upgrade => GET container_upgrade_preview, POST upgrade_container, DELETE cancel_container_upgrade
//	/sessions/{session_id}/destroy => POST destroy
//	/sessions/{session_id}/notices => GET session_notices
//	/sessions/{session_id}/resume => POST resume
//	/sessions/{session_id}/background-tasks/stop => POST stop_background_task
//	/sessions/{session_id}/interrupt-turn => POST interrupt_turn
//	/sessions/{session_id}/review => GET review_status, POST start_review
//	/sessions/{session_id}/reviews => GET finished_review
//	/sessions/{session_id}/diff => GET diff
//	/sessions/{session_id}/files => GET read_file, PUT write_file
//	/sessions/{session_id}/elicitations => GET elicitations
//	/sessions/{session_id}/elicitations/{elicitation_id} => POST respond_elicitation
//	/sessions/{session_id}/export => POST export
//	/checkpoints/purge-untracked => POST purge_untracked
//	/ui/requests => POST request_ui
//	/wiki/search => GET wiki_search
//	/wiki/sync => POST wiki_sync_request
//	/wiki/sync/watch => GET wiki_sync_watch
//	/wiki/sessions/{wiki_id} => GET wiki_session
//	/wiki/sessions/{wiki_id}/brief => GET wiki_brief
//	/wiki/sessions/{wiki_id}/hits => GET wiki_hits
//	/wiki/sessions/{wiki_id}/restore => POST wiki_restore
//	/history/sessions => POST history_sessions
//	/history/search => POST history_search
//	/history/read => POST history_read
//	/history/actions => POST history_actions
//	/history/actions/summary => POST history_summary
//	/prove => GET prove_http_identity
func router(state *serverState) *Router {
	const (
		get    = http.MethodGet
		post   = http.MethodPost
		put    = http.MethodPut
		patch  = http.MethodPatch
		delete = http.MethodDelete
	)
	// Settings can edit the daemon configuration and require a signed viewer cookie.
	settings := NewRouter().
		Route(get, "/settings", readSettings).
		Route(post, "/settings/page", renderSettingsPage, namedBodyLimit(maxSettingsBodyBytes)).
		Route(post, "/settings/edit", editSettings, namedBodyLimit(maxSettingsBodyBytes)).
		Route(post, "/settings/save", saveSettings, namedBodyLimit(maxSettingsBodyBytes)).
		Route(post, "/settings/profiles/login-statuses", profileLoginStatuses).
		Route(post, "/settings/profiles/login-terminal", openProfileLoginTerminal).
		Route(post, "/settings/profiles/login-terminal/{terminal_id}/input", sendLoginInput).
		Route(post, "/settings/profiles/managed", managedProfileSettings, namedBodyLimit(maxSettingsBodyBytes)).
		RouteLayer(requireSession)
	// What only the person at a signed-in viewer may do: read the phone
	// sign-in details (the viewer code and the QR login URL are credentials),
	// dictate through the daemon's transcription, and hold a shell in a
	// session's working directory. The terminal `mj` reaches the first two
	// backends on its loopback routes; an API token reaches none of them.
	viewerOnly := NewRouter().
		Route(get, "/viewer/web-access", webAccess).
		Route(post, "/viewer/sessions/{session_id}/terminal", attachSessionTerminal).
		Route(post, "/viewer/sessions/{session_id}/terminal/{terminal_id}/input", sessionTerminalInput).
		Route(delete, "/viewer/sessions/{session_id}/terminal/{terminal_id}", endSessionTerminal).
		Route(get, "/viewer/audio/transcription-status", transcriptionStatus).
		// The same documented upload limit as the terminal's route.
		Route(post, "/viewer/audio/transcribe", transcribeAudio, namedBodyLimit(25*1024*1024)).
		RouteLayer(requireSession)

	promptBody := namedBodyLimit(maxPromptTextBodyBytes)
	return NewRouter().
		Merge(dashboardRoutes()).
		Merge(terminalOperationRoutes(state)).
		Route(get, "/push/key", pushKey).
		Route(get, "/push/status", pushDeviceStatus).
		Route(get, "/snapshot", snapshot).
		Route(get, "/viewer/sessions", viewerSessions).
		Route(get, "/sessions/{session_id}/row", sessionRow).
		Route(get, "/sessions/{session_id}/notification-message", notificationMessage).
		Route(get, "/conversations/{session_id}", conversation).
		Route(post, "/conversations/{session_id}/read", markConversationRead).
		Route(get, "/viewer/events", handlersEvents).
		Route(post, "/bundles", createBundle).
		Route(delete, "/bundles/{bundle_id}", removeProject).
		Route(post, "/preflight/new", preflightNew).
		Route(post, "/preflight/resume", preflightResume).
		Route(post, "/paths/complete", completePath).
		Route(post, "/projects/discover", discoverProjects).
		Route(post, "/projects/create", createProject).
		Route(get, "/projects", readProjects).
		Route(post, "/projects", refreshProjects).
		Route(get, "/git-identity", readGitIdentity).
		Route(post, "/git-identity", saveGitIdentity).
		Route(post, "/moves/prepare", prepareMove).
		Route(get, "/sessions/{session_id}/client-state", clientState).
		Route(post, "/sessions/{session_id}/attachments", uploadAttachment, namedBodyLimit(maxAttachmentUploadBytes)).
		Route(put, "/sessions/{session_id}/draft", saveDraft, promptBody).
		Route(get, "/sessions/{session_id}/prompt-history", promptHistory).
		Route(post, "/workspaces/{workspace_id}/read", markWorkspaceRead).
		Route(post, "/actions", action, namedBodyLimit(maxPromptBodyBytes)).
		Route(post, "/images/build", imagesStart).
		Route(post, "/images/status", imagesStatus).
		Route(get, "/images/operations/{id}", imagesFollow).
		Route(delete, "/images/operations/{id}", imagesCancel).
		Route(get, "/sessions/{session_id}/native-agents/{child_id}/history", nativeAgentHistory).
		Route(get, "/sessions/{session_id}/native-agents/{child_id}/items/{stable_id}/detail", nativeAgentToolCallDetail).
		Route(get, "/sessions/{session_id}/items/{stable_id}/detail", toolCallDetail).
		Route(get, "/events", events).
		Route(get, "/github-token", githubToken).
		Route(get, "/profiles/login-errors", profileLoginErrors).
		Route(get, "/telemetry/status", telemetryStatus).
		Route(get, "/profiles/{profile_id}/config", profileConfig).
		Route(get, "/profiles/{profile_id}/subagent-options", subagentOptions).
		Route(get, "/subagent-options", subagentOptions).
		Route(get, "/options", options).
		Route(get, "/usage/report", usageReport).
		Route(get, "/usage/rollup", usageRollup).
		Route(get, "/guardian/stats", guardianStats).
		Route(patch, "/sessions/{session_id}/config", setConfig).
		Route(get, "/workspaces", listWorkspaces).
		Route(post, "/workspaces", createWorkspace).
		Route(get, "/workspaces/drafts", listWorkspaceDrafts).
		Route(patch, "/workspaces/{workspace_id}", renameWorkspace).
		Route(post, "/workspaces/{workspace_id}/touch", touchWorkspace).
		Route(post, "/workspaces/{workspace_id}/close", closeWorkspace).
		Route(post, "/workspaces/{workspace_id}/drafts/discard", discardDrafts).
		Route(get, "/drafts/{draft_id}", recoverDraft).
		Route(put, "/sessions/{session_id}/terminal-draft", persistTerminalDraft, namedBodyLimit(client.MaxFrameBytes)).
		Route(post, "/sessions/{session_id}/read-receipt", persistReadReceipt).
		Route(get, "/sessions", listSessions, promptBody).
		Route(post, "/sessions", startSession, promptBody).
		Route(post, "/sessions/cancel-new", cancelNewSession).
		Route(get, "/sessions/{session_id}", getSession).
		Route(get, "/sessions/{session_id}/subagents", listSubagents, promptBody).
		Route(post, "/sessions/{session_id}/subagents", spawnSubagent, promptBody).
		Route(post, "/sessions/{session_id}/turn-control", turnControl).
		Route(post, "/sessions/{session_id}/prompt", prompt, promptBody).
		Route(post, "/sessions/{session_id}/message", sendMessage, promptBody).
		Route(post, "/sessions/{session_id}/queued-prompts/clear", clearQueue).
		Route(post, "/sessions/{session_id}/events", enqueueEvent, promptBody).
		Route(get, "/sessions/{session_id}/transcript", transcript).
		Route(get, "/sessions/{session_id}/history", transcriptHistory).
		Route(get, "/sessions/{session_id}/usage", usage).
		Route(get, "/sessions/{session_id}/usage/tree", usageTree).
		Route(post, "/sessions/{session_id}/wait", wait).
		Route(post, "/sessions/{session_id}/suspend", suspend).
		Route(post, "/sessions/{session_id}/suspend-resolve-blockers", resolveSuspendBlockers).
		Route(get, "/sessions/{session_id}/suspend-preflight", suspendPreflight).
		Route(get, "/sessions/{session_id}/working-context", sessionWorkingContext).
		Route(get, "/sessions/{session_id}/git-status", sessionGitStatus).
		Route(post, "/sessions/{session_id}/restart", restartAgent).
		Route(get, "/sessions/{session_id}/container-upgrade", containerUpgradePreview).
		Route(post, "/sessions/{session_id}/container-upgrade", upgradeContainer).
		Route(delete, "/sessions/{session_id}/container-upgrade", cancelContainerUpgrade).
		Route(post, "/sessions/{session_id}/destroy", destroy).
		Route(get, "/sessions/{session_id}/notices", sessionNotices).
		Route(post, "/sessions/{session_id}/resume", resume).
		Route(post, "/sessions/{session_id}/background-tasks/stop", stopBackgroundTask).
		Route(post, "/sessions/{session_id}/interrupt-turn", interruptTurn).
		Route(get, "/sessions/{session_id}/review", reviewStatus).
		Route(post, "/sessions/{session_id}/review", startReview).
		Route(get, "/sessions/{session_id}/reviews", finishedReview).
		Route(get, "/sessions/{session_id}/diff", diff).
		Route(get, "/sessions/{session_id}/files", readFile).
		Route(put, "/sessions/{session_id}/files", writeFile).
		Route(get, "/sessions/{session_id}/elicitations", elicitations).
		Route(post, "/sessions/{session_id}/elicitations/{elicitation_id}", respondElicitation).
		Route(post, "/sessions/{session_id}/export", export).
		Route(post, "/checkpoints/purge-untracked", purgeUntracked).
		Route(post, "/ui/requests", requestUI).
		Route(get, "/wiki/search", wikiSearch).
		Route(post, "/wiki/search", wikiSearch, disableBodyLimit).
		Route(post, "/wiki/sync", wikiSyncRequest).
		Route(get, "/wiki/sync/watch", wikiSyncWatch).
		Route(get, "/wiki/sessions/{wiki_id}", wikiSession).
		Route(get, "/wiki/sessions/{wiki_id}/brief", wikiBrief).
		Route(get, "/wiki/sessions/{wiki_id}/hits", wikiHits).
		Route(post, "/history/sessions", historySessions).
		Route(post, "/history/search", historySearch).
		Route(post, "/history/read", historyRead).
		Route(post, "/history/actions", historyActions).
		Route(post, "/history/actions/summary", historySummary).
		Route(post, "/wiki/sessions/{wiki_id}/restore", wikiRestore).
		RouteLayer(requireAPIAuth).
		Merge(settings).
		Merge(viewerOnly).
		Route(get, "/prove", proveHTTPIdentity).
		// Outside the auth layers so a 401 carries the version header too: a
		// client must be able to tell "wrong token" from "wrong server".
		Layer(apiResponseHeaders)
}

// proofQuery is the query of the identity proof route.
type proofQuery struct {
	Nonce *string `json:"nonce"`
}

// proveHTTPIdentity answers `GET /api/v1/prove`: the HMAC of the caller's
// nonce under the loopback token (client.HTTPAPIProofHex), which lets a client
// check it reached the daemon it expects. It answers 404 when the server has no
// loopback token, 400 when the query does not parse (Rust's `QueryRejection`,
// handled by the handler itself) or the nonce is not a valid proof nonce, and
// otherwise `{"mac": ...}` with `cache-control: no-store`.
func proveHTTPIdentity(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	if state.loopbackToken == "" {
		return StatusResponse(http.StatusNotFound), nil
	}
	query, err := ExtractQuery[proofQuery](r, false)
	if err != nil {
		return StatusResponse(http.StatusBadRequest), nil
	}
	if query.Nonce == nil || !client.IsValidProofNonce(*query.Nonce) {
		return StatusResponse(http.StatusBadRequest), nil
	}
	mac := client.HTTPAPIProofHex(state.loopbackToken, *query.Nonce)
	response := JSONResponse(http.StatusOK, struct {
		Mac string `json:"mac"`
	}{Mac: mac})
	response.Header.Set("Cache-Control", "no-store")
	return response, nil
}

// requireAPIAuth accepts the loopback credential, the bearer token or the
// viewer's own session cookie. A cancelled shutdown context answers 503 with
// the DaemonHandoffCode first, even for an unauthenticated probe.
//
// The cookie is accepted because a browser already signed in to the viewer is
// the same user, and it makes the API reachable from the viewer page without
// handing the page a second secret.
func requireAPIAuth(state *serverState, r *http.Request, next Next) (*Response, error) {
	// Shutdown is authoritative even for the unauthenticated API probe. A
	// reconnect must never identify this daemon as healthy after its transfer
	// streams have been cancelled.
	if state.shutdown != nil && state.shutdown.Err() != nil {
		code := DaemonHandoffCode
		return nil, ApiFailureUnavailablef("the daemon is shutting down; reconnect").WithCode(&code)
	}
	if loopbackAuthenticated(state, r.Header) {
		return next(r), nil
	}
	if apiTokenAuthenticated(state, r.Header) {
		recordClientSSHAgent(r.Header)
		return next(r), nil
	}
	cookie, err := authenticatedViewer(state, r.Header)
	if err != nil {
		var refusal *apiError
		if errors.As(err, &refusal) && refusal.status == http.StatusUnauthorized {
			return nil, NewApiFailuref(http.StatusUnauthorized, "supply the API token from the api-token file as a bearer token")
		}
		return nil, ApiFailureFromError(r.Context(), err)
	}
	recordClientSSHAgent(r.Header)
	response := next(r)
	if err := renewViewerResponse(state, &cookie, response); err != nil {
		return nil, ApiFailureFromError(r.Context(), err)
	}
	return response, nil
}

// recordClientSSHAgent remembers the agent socket the client's login session
// is using. An authenticated request is the client telling this daemon where
// its current agent lives; the daemon validates it before using it (see
// core.RecordClientSocket).
func recordClientSSHAgent(headers http.Header) {
	values := headers.Values(client.SSHAuthSockHeader)
	if len(values) == 0 {
		return
	}
	value := values[0]
	// `HeaderValue::to_str` reads only visible ASCII (and tab).
	for i := 0; i < len(value); i++ {
		if c := value[i]; c < 32 && c != '\t' || c > 126 {
			return
		}
	}
	core.RecordClientSocket(value)
}

// bearerToken is the trimmed token of an `Authorization: Bearer ...` header,
// when it is not empty. Like `HeaderValue::to_str`, it reads only visible
// ASCII.
func bearerToken(headers http.Header) *string {
	value := headers.Get("Authorization")
	for i := 0; i < len(value); i++ {
		if c := value[i]; c < 32 && c != '\t' || c > 126 {
			return nil
		}
	}
	rest, ok := strings.CutPrefix(value, "Bearer ")
	if !ok {
		return nil
	}
	token := strings.TrimSpace(rest)
	if token == "" {
		return nil
	}
	return &token
}

// loopbackAuthenticated reports whether the request carries the daemon's
// loopback credential.
func loopbackAuthenticated(state *serverState, headers http.Header) bool {
	if state.loopbackToken == "" {
		return false
	}
	token := bearerToken(headers)
	return token != nil && constantTimeEq([]byte(state.loopbackToken), []byte(*token))
}

// apiTokenAuthenticated reports whether the request carries the bearer token
// of the documented API.
func apiTokenAuthenticated(state *serverState, headers http.Header) bool {
	token := bearerToken(headers)
	return token != nil && constantTimeEq([]byte(state.apiToken), []byte(*token))
}

// hasCredential reports whether the request carries any credential the server
// accepts. Which of them a route accepts is for its own auth layer to decide.
func hasCredential(state *serverState, headers http.Header) bool {
	if loopbackAuthenticated(state, headers) || apiTokenAuthenticated(state, headers) {
		return true
	}
	_, err := authenticatedViewer(state, headers)
	return err == nil
}

// apiResponseHeaders stamps the contract version and forbids caching on every
// API response, including failures.
func apiResponseHeaders(state *serverState, r *http.Request, next Next) (*Response, error) {
	response := next(r)
	response.Header.Set(APIVersionHeader, APIVersion)
	response.Header.Set("Cache-Control", "no-store")
	return response, nil
}

// SessionListQuery is the query of `GET /sessions`. Rust: deny_unknown_fields.
//
// The CLI sends it as a URL query (serde_urlencoded): an absent WorkspaceID
// is left out and All is `true` or `false`.
type SessionListQuery struct {
	WorkspaceID *string `json:"workspace_id"`
	// All defaults to true: older API clients omit it and retain the
	// historical all-sessions list.
	All bool `json:"all" serde:"default"`
}

// DefaultSessionListQuery is Rust's `SessionListQuery::default()`: every
// session.
func DefaultSessionListQuery() SessionListQuery {
	return SessionListQuery{All: true}
}

// DefaultQuery makes ExtractQuery start from Rust's `default_all_sessions`.
func (SessionListQuery) DefaultQuery() SessionListQuery { return DefaultSessionListQuery() }

// profileConfigQuery is the query of the profile configuration routes. Rust:
// deny_unknown_fields.
type subagentOptionsQuery struct {
	Model   *string `json:"model"`
	Harness *string `json:"harness"`
}

type profileConfigQuery struct {
	Model *string `json:"model"`
	// Unrestricted returns the catalogue the harness advertises, before the
	// profile's `models` allow-list. `mj doctor` compares the two.
	Unrestricted bool `json:"unrestricted" serde:"default"`
	// WithDisabled answers for a disabled profile too; discovery itself
	// refuses an id the configuration does not have.
	WithDisabled bool `json:"with_disabled" serde:"default"`
}

// SetConfigRequest is the body of `PATCH /sessions/{id}/config`. Rust:
// deny_unknown_fields.
type SetConfigRequest struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}
