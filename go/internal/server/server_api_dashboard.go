// Port of mj-server/src/server/api/dashboard.rs.
//
// The terminal dashboard's operations, served under `/api/v1` to the Go and
// Rust `mj` dashboards.

package server

import (
	"context"
	"encoding/json"
	"net/http"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// dashboardRoutes is the dashboard's route table.
//
// The routes, exactly as Rust's `Router` declares them (path => METHOD handler [layers]);
// the Go handler is the camelCase of the Rust name (a handler renamed to avoid a collision says so in its doc):
//
//	/dashboard/startup => POST dashboard_startup
//	/profiles/providers => GET profile_providers
//	/profiles/select => POST select_provider_profile
//	/workspaces/layouts => POST workspace_layouts
//	/sessions/stored-metadata => GET stored_session_metadata
//	/sessions/{session_id}/stored-projection-tail => GET stored_projection_tail
//	/sessions/{session_id}/stored-items/{stable_id} => GET stored_transcript_item
//	/sessions/{session_id}/stored-agent-message => GET stored_agent_message_through
//	/sessions/{session_id}/stored-summary => GET stored_session_summary
//	/sessions/{session_id}/tail => POST session_tail
//	/sessions/resume-candidates => GET resume_candidates
//	/sessions/{session_id}/record => GET session_record_with_verdict
//	/workspaces/{workspace_id}/go-startup => GET go_startup_session
//	/sessions/text-search => GET session_text_search
//	/sessions/{session_id}/notifications/dismiss => POST dismiss_notification
//	/operator/activity => POST record_operator_activity
//	/sessions/{session_id}/decisions/{decision_id}/artifacts/{artifact_id} => GET decision_artifact
//	/operator/away => PUT set_operator_away
//	/terminal-clients/{client_id}/attach => POST attach
//	/terminal-clients/{client_id}/detach => POST detach
//	/ui/sidebar-size => PUT save_sidebar_size
//	/workspaces/{workspace_id}/pane-sizes => PUT save_workspace_pane_sizes
//	/workspaces/{workspace_id}/layout => PUT save_workspace_layout
//	/sessions/{session_id}/title => PUT set_session_title
//	/sessions/{session_id}/notifications-ignored => PUT set_session_notifications_ignored
//	/sessions/{session_id}/workspace => PUT set_session_workspace
//	/sessions/{session_id}/container-settings => PUT set_session_container_settings
func dashboardRoutes() *Router {
	return NewRouter().
		Route(http.MethodPost, "/dashboard/startup", dashboardStartup).
		Route(http.MethodGet, "/profiles/providers", profileProviders).
		Route(http.MethodPost, "/profiles/select", selectProviderProfile).
		Route(http.MethodPost, "/workspaces/layouts", workspaceLayouts).
		Route(http.MethodGet, "/sessions/stored-metadata", storedSessionMetadata).
		Route(http.MethodGet, "/sessions/{session_id}/stored-projection-tail", storedProjectionTail).
		Route(http.MethodGet, "/sessions/{session_id}/stored-items/{stable_id}", storedTranscriptItem).
		Route(http.MethodGet, "/sessions/{session_id}/stored-agent-message", storedAgentMessageThrough).
		Route(http.MethodGet, "/sessions/{session_id}/stored-summary", storedSessionSummary).
		Route(http.MethodPost, "/sessions/{session_id}/tail", sessionTail).
		Route(http.MethodGet, "/sessions/resume-candidates", resumeCandidates).
		Route(http.MethodGet, "/sessions/{session_id}/record", sessionRecordWithVerdict).
		Route(http.MethodGet, "/workspaces/{workspace_id}/go-startup", goStartupSession).
		Route(http.MethodGet, "/sessions/text-search", sessionTextSearch).
		Route(http.MethodPost, "/sessions/{session_id}/notifications/dismiss", dismissNotification).
		Route(http.MethodPost, "/sessions/{session_id}/decisions/{decision_id}/respond", respondDecision).
		Route(http.MethodPost, "/sessions/{session_id}/decisions/{decision_id}/ask", askDecisionQuestion).
		Route(http.MethodGet, "/sessions/{session_id}/decisions/{decision_id}/artifacts/{artifact_id}", decisionArtifact).
		Route(http.MethodPost, "/decision-cards/stream", streamDecisionCards).
		Route(http.MethodPost, "/activity/read", markActivityRead).
		Route(http.MethodPost, "/priority/action", priorityAction).
		Route(http.MethodPost, "/operator/activity", recordOperatorActivity).
		Route(http.MethodPut, "/operator/away", setOperatorAway).
		Route(http.MethodPost, "/terminal-clients/{client_id}/attach", attach).
		Route(http.MethodPost, "/terminal-clients/{client_id}/detach", detach).
		Route(http.MethodPut, "/ui/sidebar-size", saveSidebarSize).
		Route(http.MethodPut, "/workspaces/{workspace_id}/pane-sizes", saveWorkspacePaneSizes).
		Route(http.MethodPut, "/workspaces/{workspace_id}/layout", saveWorkspaceLayout).
		Route(http.MethodPut, "/sessions/{session_id}/title", setSessionTitle).
		Route(http.MethodPut, "/sessions/{session_id}/notifications-ignored", setSessionNotificationsIgnored).
		Route(http.MethodPut, "/sessions/{session_id}/workspace", setSessionWorkspace).
		Route(http.MethodPut, "/sessions/{session_id}/container-settings", setSessionContainerSettings)
}

// dashboardBackend is the installed backend's DashboardBackend, or a 503
// failure when there is none.
func dashboardBackend(state *serverState) (DashboardBackend, error) {
	backend, err := backend(state)
	if err != nil {
		return nil, err
	}
	dashboard := backend.DashboardBackend()
	if dashboard == nil {
		return nil, controllerUnavailable()
	}
	return dashboard, nil
}

// dashboardMutation runs work as a mutation admitted by the upgrade gate. Rust
// resolves the dashboard backend before it asks for the admission and reports a
// missing one from inside the admitted task, so a draining gate is refused
// before an absent backend is reported. Go-only: every `run_admitted_mutation`
// of the dashboard and terminal operations spells that out.
func dashboardMutation(ctx context.Context, state *serverState, label string, work func(ctx context.Context, backend DashboardBackend) (*Response, error)) (*Response, error) {
	backend, backendErr := dashboardBackend(state)
	return runAdmittedMutation(ctx, state, label, func(ctx context.Context) (*Response, error) {
		if backendErr != nil {
			return nil, backendErr
		}
		return work(ctx, backend)
	})
}

// DashboardBackend is the dashboard operations owned by the daemon runtime.
// It includes TerminalOperations (Rust's supertrait).
type DashboardBackend interface {
	PriorityAction(context.Context, core.PriorityActionRequest) (core.PriorityActionResult, error)
	AskDecisionQuestion(context.Context, store.AskDecisionQuestionInput) (store.AskDecisionQuestionOutcome, error)
	// DecisionArtifact is the bytes and MIME type of a ready image copy, or
	// store.ErrDecisionArtifactNotFound.
	DecisionArtifact(ctx context.Context, sessionID, decisionID, artifactID string) ([]byte, string, error)
	RespondDecision(context.Context, store.RespondDecisionInput) (store.RespondDecisionOutcome, error)
	TerminalOperations
	ProfileProviders(ctx context.Context) (map[string]core.QuotaProvider, error)
	SelectProviderProfile(ctx context.Context, request client.ProviderProfileSelectionRequest) (string, error)
	DashboardStartup(ctx context.Context, clientID, workspaceID string) (client.DashboardStartup, error)
	WorkspaceLayouts(ctx context.Context, workspaceIDs []string) (client.WorkspaceLayouts, error)
	StoredSessionMetadata(ctx context.Context) (client.StoredSessionMetadata, error)
	StoredProjectionTail(ctx context.Context, sessionID string, items int) (*core.MaterializedSession, error)
	StoredTranscriptItem(ctx context.Context, sessionID, stableID string) (*core.TranscriptItem, error)
	StoredAgentMessageThrough(ctx context.Context, sessionID string, through uint64) (*core.TranscriptItem, error)
	StoredSessionSummary(ctx context.Context, sessionID string) (*core.MaterializedSessionSummary, error)
	SessionTail(ctx context.Context, sessionID string, cursor wiretypes.RuntimeCursor) (wiretypes.SessionTailReply, error)
	// DecisionCardsAt is the open Decision Cards at a feed cursor, newest
	// first, or when from is not nil the cards that changed or closed
	// between from and the cursor; false when the daemon no longer holds
	// either cursor.
	DecisionCardsAt(ctx context.Context, from *wiretypes.RuntimeCursor, cursor wiretypes.RuntimeCursor) (wiretypes.KeyChanges[core.DecisionCard], bool, error)
	ResumeCandidates(ctx context.Context) (client.ResumeCandidates, error)
	SessionRecordWithVerdict(ctx context.Context, sessionID string) (*client.SessionRecordWithVerdict, error)
	GoStartupSession(ctx context.Context, workspaceID string, lastSessionID *string) (*core.SessionRecord, error)
	SessionTextSearch(ctx context.Context, q string, userOnly bool) (client.SessionTextSearchPage, error)
	DismissNotification(ctx context.Context, sessionID string, target core.NotificationDismissal) (uint64, error)
	MarkActivityRead(ctx context.Context, through uint64, incarnation string) (client.ActivityRead, error)
	RecordOperatorActivity(ctx context.Context) error
	SetOperatorAway(ctx context.Context, away bool) error
	Attach(ctx context.Context, clientID string) error
	Detach(ctx context.Context, clientID string) error
	SaveSidebarSize(ctx context.Context, size core.PaneSize) error
	SaveWorkspacePaneSizes(ctx context.Context, workspaceID string, sizes core.PaneSizes) error
	SaveWorkspaceLayout(ctx context.Context, workspaceID string, layout core.ConversationLayout) error
	SetSessionTitle(ctx context.Context, sessionID, title string) (string, error)
	SetSessionNotificationsIgnored(ctx context.Context, sessionID string, change core.NotificationIgnoreChange) error
	SetSessionWorkspace(ctx context.Context, sessionID, workspaceID string) error
	SetSessionContainerSettings(ctx context.Context, sessionID string, settings client.ContainerSettingsRequest) (client.ContainerSettingsResponse, error)
}

// dashboardStartupRequest is the body of the dashboard startup.
type dashboardStartupRequest struct {
	ClientID    string `json:"client_id"`
	WorkspaceID string `json:"workspace_id"`
}

// profileProvidersResponse answers the provider listing.
type profileProvidersResponse struct {
	Providers map[string]core.QuotaProvider `json:"providers"`
}

func profileProviders(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	backend, err := dashboardBackend(state)
	if err != nil {
		return nil, err
	}
	providers, err := backend.ProfileProviders(ctx)
	if err != nil {
		return nil, err
	}
	return JSONResponse(http.StatusOK, profileProvidersResponse{Providers: providers}), nil
}

// selectProviderProfile: Json<client.ProviderProfileSelectionRequest>.
func selectProviderProfile(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	request, err := ExtractJSON[client.ProviderProfileSelectionRequest](r, false)
	if err != nil {
		return nil, err
	}
	if request.MoveSessionID != nil && !loopbackAuthenticated(state, r.Header) {
		snapshot := state.snapshotRx.Borrow()
		if _, err := decideOnView(state, &snapshot, func(view *ViewerSnapshot) error { return validateMoveSession(*request.MoveSessionID, view) }); err != nil {
			return nil, err
		}
	}
	backend, err := dashboardBackend(state)
	if err != nil {
		return nil, err
	}
	profile, err := backend.SelectProviderProfile(ctx, request)
	if err != nil {
		return nil, err
	}
	return JSONResponse(http.StatusOK, profile), nil
}

// dashboardStartup: HeaderMap, Json<DashboardStartupRequest>.
func dashboardStartup(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	request, err := ExtractJSON[dashboardStartupRequest](r, false)
	if err != nil {
		return nil, err
	}
	if err := requireTerminal(state, r.Header); err != nil {
		return nil, err
	}
	backend, err := dashboardBackend(state)
	if err != nil {
		return nil, err
	}
	startup, err := backend.DashboardStartup(ctx, request.ClientID, request.WorkspaceID)
	if err != nil {
		return nil, err
	}
	startup.Runtime.Projection = startup.Runtime.Projection.In(requestLocalizer(ctx))
	response := JSONResponse(http.StatusOK, startup)
	startup.Metadata.Revision.WriteHeader(response.Header)
	return response, nil
}

// workspaceLayoutsRequest is the body of the layouts read.
type workspaceLayoutsRequest struct {
	WorkspaceIDs []string `json:"workspace_ids"`
}

// workspaceLayouts: HeaderMap, Json<WorkspaceLayoutsRequest>.
func workspaceLayouts(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	request, err := ExtractJSON[workspaceLayoutsRequest](r, false)
	if err != nil {
		return nil, err
	}
	if err := requireTerminal(state, r.Header); err != nil {
		return nil, err
	}
	backend, err := dashboardBackend(state)
	if err != nil {
		return nil, err
	}
	layouts, err := backend.WorkspaceLayouts(ctx, request.WorkspaceIDs)
	if err != nil {
		return nil, err
	}
	return JSONResponse(http.StatusOK, layouts), nil
}

// storedSessionMetadata: HeaderMap.
func storedSessionMetadata(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	if err := requireTerminal(state, r.Header); err != nil {
		return nil, err
	}
	backend, err := dashboardBackend(state)
	if err != nil {
		return nil, err
	}
	metadata, err := backend.StoredSessionMetadata(ctx)
	if err != nil {
		return nil, err
	}
	response := JSONResponse(http.StatusOK, metadata)
	metadata.Revision.WriteHeader(response.Header)
	return response, nil
}

// storedProjectionTailRequest is the query of the projection tail.
type storedProjectionTailRequest struct {
	Items int `json:"items"`
}

// storedProjectionTail: HeaderMap, Path<String>,
// Query<StoredProjectionTailRequest>.
func storedProjectionTail(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	sessionID := r.PathValue("session_id")
	query, err := ExtractQuery[storedProjectionTailRequest](r, false)
	if err != nil {
		return nil, err
	}
	if err := requireTerminal(state, r.Header); err != nil {
		return nil, err
	}
	backend, err := dashboardBackend(state)
	if err != nil {
		return nil, err
	}
	session, err := backend.StoredProjectionTail(ctx, sessionID, query.Items)
	if err != nil {
		return nil, err
	}
	return JSONResponse(http.StatusOK, session.QuestionsIn(requestLocalizer(ctx))), nil
}

// storedTranscriptItem: HeaderMap, Path<(String, String)>.
func storedTranscriptItem(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	sessionID, stableID := r.PathValue("session_id"), r.PathValue("stable_id")
	if err := requireTerminal(state, r.Header); err != nil {
		return nil, err
	}
	backend, err := dashboardBackend(state)
	if err != nil {
		return nil, err
	}
	item, err := backend.StoredTranscriptItem(ctx, sessionID, stableID)
	if err != nil {
		return nil, err
	}
	if item == nil {
		return nil, ApiFailureNotFoundf("transcript item not found")
	}
	return JSONResponse(http.StatusOK, item), nil
}

// storedAgentMessageThroughRequest is the query of the agent-message read.
type storedAgentMessageThroughRequest struct {
	Through uint64 `json:"through"`
}

// storedAgentMessageThrough: HeaderMap, Path<String>,
// Query<StoredAgentMessageThroughRequest>.
func storedAgentMessageThrough(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	sessionID := r.PathValue("session_id")
	query, err := ExtractQuery[storedAgentMessageThroughRequest](r, false)
	if err != nil {
		return nil, err
	}
	if err := requireTerminal(state, r.Header); err != nil {
		return nil, err
	}
	backend, err := dashboardBackend(state)
	if err != nil {
		return nil, err
	}
	item, err := backend.StoredAgentMessageThrough(ctx, sessionID, query.Through)
	if err != nil {
		return nil, err
	}
	if item == nil {
		return nil, ApiFailureNotFoundf("transcript item not found")
	}
	return JSONResponse(http.StatusOK, item), nil
}

// storedSessionSummary: HeaderMap, Path<String>.
func storedSessionSummary(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	sessionID := r.PathValue("session_id")
	if err := requireTerminal(state, r.Header); err != nil {
		return nil, err
	}
	backend, err := dashboardBackend(state)
	if err != nil {
		return nil, err
	}
	summary, err := backend.StoredSessionSummary(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	return JSONResponse(http.StatusOK, summary), nil
}

// sessionTailRequest is the body of the session tail.
type sessionTailRequest struct {
	Cursor wiretypes.RuntimeCursor `json:"cursor"`
}

// sessionTail: HeaderMap, Path<String>, Json<SessionTailRequest>.
func sessionTail(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	sessionID := r.PathValue("session_id")
	request, err := ExtractJSON[sessionTailRequest](r, false)
	if err != nil {
		return nil, err
	}
	if err := requireTerminal(state, r.Header); err != nil {
		return nil, err
	}
	backend, err := dashboardBackend(state)
	if err != nil {
		return nil, err
	}
	reply, err := backend.SessionTail(ctx, sessionID, request.Cursor)
	if err != nil {
		return nil, err
	}
	return JSONResponse(http.StatusOK, reply.In(requestLocalizer(ctx))), nil
}

// resumeCandidates: HeaderMap.
func resumeCandidates(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	if err := requireTerminal(state, r.Header); err != nil {
		return nil, err
	}
	backend, err := dashboardBackend(state)
	if err != nil {
		return nil, err
	}
	candidates, err := backend.ResumeCandidates(ctx)
	if err != nil {
		return nil, err
	}
	return JSONResponse(http.StatusOK, candidates), nil
}

// sessionRecordWithVerdict: HeaderMap, Path<String>.
func sessionRecordWithVerdict(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	sessionID := r.PathValue("session_id")
	if err := requireTerminal(state, r.Header); err != nil {
		return nil, err
	}
	backend, err := dashboardBackend(state)
	if err != nil {
		return nil, err
	}
	record, err := backend.SessionRecordWithVerdict(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	if record == nil {
		return nil, ApiFailureNotFoundf("session record not found")
	}
	return JSONResponse(http.StatusOK, record), nil
}

// goStartupSessionRequest is the query of the go-startup read.
type goStartupSessionRequest struct {
	LastSessionID *string `json:"last_session_id"`
}

// goStartupSession: HeaderMap, Path<String>, Query<GoStartupSessionRequest>.
func goStartupSession(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	workspaceID := r.PathValue("workspace_id")
	query, err := ExtractQuery[goStartupSessionRequest](r, false)
	if err != nil {
		return nil, err
	}
	if err := requireTerminal(state, r.Header); err != nil {
		return nil, err
	}
	backend, err := dashboardBackend(state)
	if err != nil {
		return nil, err
	}
	record, err := backend.GoStartupSession(ctx, workspaceID, query.LastSessionID)
	if err != nil {
		return nil, err
	}
	return JSONResponse(http.StatusOK, record), nil
}

// sessionTextSearchRequest is the query of the text search.
type sessionTextSearchRequest struct {
	Q        string `json:"q"`
	UserOnly *bool  `json:"user_only" serde:"default"`
}

// sessionTextSearch: HeaderMap, Query<SessionTextSearchRequest>.
func sessionTextSearch(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	query, err := ExtractQuery[sessionTextSearchRequest](r, false)
	if err != nil {
		return nil, err
	}
	if err := requireTerminal(state, r.Header); err != nil {
		return nil, err
	}
	backend, err := dashboardBackend(state)
	if err != nil {
		return nil, err
	}
	page, err := backend.SessionTextSearch(ctx, query.Q, query.UserOnly != nil && *query.UserOnly)
	if err != nil {
		return nil, err
	}
	return JSONResponse(http.StatusOK, page), nil
}

// dismissNotificationRequest is the body of a dismissal; Target is decoded
// through core's NotificationDismissal decoder.
type dismissNotificationRequest struct {
	Target core.NotificationDismissal `json:"target"`
}

// UnmarshalJSON decodes the target through core's NotificationDismissal
// decoder (a sealed interface plain decoding cannot fill).
func (v *dismissNotificationRequest) UnmarshalJSON(data []byte) error {
	var wire struct {
		Target json.RawMessage `json:"target"`
	}
	if err := core.SerdeDecodeStruct(data, &wire, false); err != nil {
		return err
	}
	target, err := core.UnmarshalNotificationDismissal(wire.Target)
	if err != nil {
		return err
	}
	v.Target = target
	return nil
}

// dismissNotification: Path<String>, Json<DismissNotificationRequest>.
func dismissNotification(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	sessionID := r.PathValue("session_id")
	request, err := ExtractJSON[dismissNotificationRequest](r, false)
	if err != nil {
		return nil, err
	}
	return dashboardMutation(ctx, state, "notification dismissal", func(ctx context.Context, backend DashboardBackend) (*Response, error) {
		ordinal, err := backend.DismissNotification(ctx, sessionID, request.Target)
		if err != nil {
			return nil, err
		}
		return JSONResponse(http.StatusOK, ordinal), nil
	})
}

func priorityAction(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	request, err := ExtractJSON[core.PriorityActionRequest](r, false)
	if err != nil {
		return nil, err
	}
	return dashboardMutation(ctx, state, "priority action", func(ctx context.Context, backend DashboardBackend) (*Response, error) {
		result, err := backend.PriorityAction(ctx, request)
		if err != nil {
			return nil, err
		}
		return JSONResponse(http.StatusOK, result), nil
	})
}

func markActivityRead(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	request, err := ExtractJSON[struct {
		Through     uint64 `json:"through_seq"`
		Incarnation string `json:"incarnation" serde:"default"`
	}](r, false)
	if err != nil {
		return nil, err
	}
	return dashboardMutation(ctx, state, "read Activity", func(ctx context.Context, b DashboardBackend) (*Response, error) {
		result, err := b.MarkActivityRead(ctx, request.Through, request.Incarnation)
		if err != nil {
			return nil, err
		}
		return JSONResponse(http.StatusOK, result), nil
	})
}

func recordOperatorActivity(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	backend, err := dashboardBackend(state)
	if err != nil {
		return nil, err
	}
	if err := backend.RecordOperatorActivity(ctx); err != nil {
		return nil, err
	}
	return StatusResponse(http.StatusNoContent), nil
}

// setOperatorAwayRequest is the body of the away flag.
type setOperatorAwayRequest struct {
	Away bool `json:"away"`
}

func setOperatorAway(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	request, err := ExtractJSON[setOperatorAwayRequest](r, false)
	if err != nil {
		return nil, err
	}
	return dashboardMutation(ctx, state, "operator away setting", func(ctx context.Context, backend DashboardBackend) (*Response, error) {
		if err := backend.SetOperatorAway(ctx, request.Away); err != nil {
			return nil, err
		}
		return StatusResponse(http.StatusNoContent), nil
	})
}

// attach: HeaderMap, Path<String>.
func attach(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	clientID := r.PathValue("client_id")
	if err := requireTerminal(state, r.Header); err != nil {
		return nil, err
	}
	return dashboardMutation(ctx, state, "terminal client attach", func(ctx context.Context, backend DashboardBackend) (*Response, error) {
		if err := backend.Attach(ctx, clientID); err != nil {
			return nil, err
		}
		return StatusResponse(http.StatusNoContent), nil
	})
}

// detach: HeaderMap, Path<String>.
func detach(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	clientID := r.PathValue("client_id")
	if err := requireTerminal(state, r.Header); err != nil {
		return nil, err
	}
	return dashboardMutation(ctx, state, "terminal client detach", func(ctx context.Context, backend DashboardBackend) (*Response, error) {
		if err := backend.Detach(ctx, clientID); err != nil {
			return nil, err
		}
		return StatusResponse(http.StatusNoContent), nil
	})
}

// saveSidebarSizeRequest is the body of the sidebar size save.
type saveSidebarSizeRequest struct {
	Size core.PaneSize `json:"size"`
}

// wirePaneSize reads a PaneSize as serde does: one of its three snake_case
// names.
type wirePaneSize core.PaneSize

func (s *wirePaneSize) UnmarshalJSON(data []byte) error {
	var text string
	if err := json.Unmarshal(data, &text); err != nil {
		return err
	}
	switch size := core.PaneSize(text); size {
	case core.PaneSizeMinimized, core.PaneSizeStandard, core.PaneSizeMaximized:
		*s = wirePaneSize(size)
		return nil
	}
	return serdeUnknownVariantError(text, []string{"minimized", "standard", "maximized"})
}

func (v *saveSidebarSizeRequest) UnmarshalJSON(data []byte) error {
	var wire struct {
		Size wirePaneSize `json:"size"`
	}
	if err := core.SerdeDecodeStruct(data, &wire, false); err != nil {
		return err
	}
	v.Size = core.PaneSize(wire.Size)
	return nil
}

// saveSidebarSize: HeaderMap, Json<SaveSidebarSizeRequest>.
func saveSidebarSize(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	request, err := ExtractJSON[saveSidebarSizeRequest](r, false)
	if err != nil {
		return nil, err
	}
	if err := requireTerminal(state, r.Header); err != nil {
		return nil, err
	}
	return dashboardMutation(ctx, state, "sidebar size setting", func(ctx context.Context, backend DashboardBackend) (*Response, error) {
		if err := backend.SaveSidebarSize(ctx, request.Size); err != nil {
			return nil, err
		}
		return StatusResponse(http.StatusNoContent), nil
	})
}

// saveWorkspacePaneSizesRequest is the body of the pane sizes save.
type saveWorkspacePaneSizesRequest struct {
	Sizes core.PaneSizes `json:"sizes"`
}

func (v *saveWorkspacePaneSizesRequest) UnmarshalJSON(data []byte) error {
	var wire struct {
		Sizes wirePaneSizes `json:"sizes"`
	}
	if err := core.SerdeDecodeStruct(data, &wire, false); err != nil {
		return err
	}
	v.Sizes = core.PaneSizes{
		Sessions: core.PaneSize(wire.Sizes.Sessions),
		Targets:  core.PaneSize(wire.Sizes.Targets),
		Quota:    core.PaneSize(wire.Sizes.Quota),
	}
	return nil
}

// wirePaneSizes reads PaneSizes as serde does: all three panes are required.
type wirePaneSizes struct {
	Sessions wirePaneSize `json:"sessions"`
	Targets  wirePaneSize `json:"targets"`
	Quota    wirePaneSize `json:"quota"`
}

func (s *wirePaneSizes) UnmarshalJSON(data []byte) error {
	type plain wirePaneSizes
	return core.SerdeDecodeStruct(data, (*plain)(s), false)
}

// saveWorkspacePaneSizes: HeaderMap, Path<String>,
// Json<SaveWorkspacePaneSizesRequest>.
func saveWorkspacePaneSizes(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	workspaceID := r.PathValue("workspace_id")
	request, err := ExtractJSON[saveWorkspacePaneSizesRequest](r, false)
	if err != nil {
		return nil, err
	}
	if err := requireTerminal(state, r.Header); err != nil {
		return nil, err
	}
	return dashboardMutation(ctx, state, "workspace pane sizes", func(ctx context.Context, backend DashboardBackend) (*Response, error) {
		if err := backend.SaveWorkspacePaneSizes(ctx, workspaceID, request.Sizes); err != nil {
			return nil, err
		}
		return StatusResponse(http.StatusNoContent), nil
	})
}

// saveWorkspaceLayoutRequest is the body of the layout save.
type saveWorkspaceLayoutRequest struct {
	Layout core.ConversationLayout `json:"layout"`
}

// saveWorkspaceLayout: HeaderMap, Path<String>,
// Json<SaveWorkspaceLayoutRequest>.
func saveWorkspaceLayout(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	workspaceID := r.PathValue("workspace_id")
	request, err := ExtractJSON[saveWorkspaceLayoutRequest](r, false)
	if err != nil {
		return nil, err
	}
	if err := requireTerminal(state, r.Header); err != nil {
		return nil, err
	}
	return dashboardMutation(ctx, state, "workspace layout", func(ctx context.Context, backend DashboardBackend) (*Response, error) {
		if err := backend.SaveWorkspaceLayout(ctx, workspaceID, request.Layout); err != nil {
			return nil, err
		}
		return StatusResponse(http.StatusNoContent), nil
	})
}

// setSessionTitleRequest is the body of a rename.
type setSessionTitleRequest struct {
	Title string `json:"title"`
}

func setSessionTitle(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	sessionID := r.PathValue("session_id")
	request, err := ExtractJSON[setSessionTitleRequest](r, false)
	if err != nil {
		return nil, err
	}
	return dashboardMutation(ctx, state, "session title", func(ctx context.Context, backend DashboardBackend) (*Response, error) {
		title, err := backend.SetSessionTitle(ctx, sessionID, request.Title)
		if err != nil {
			return nil, err
		}
		return JSONResponse(http.StatusOK, title), nil
	})
}

func setSessionNotificationsIgnored(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	sessionID := r.PathValue("session_id")
	request, err := ExtractJSON[core.NotificationIgnoreChange](r, false)
	if err != nil {
		return nil, err
	}
	return dashboardMutation(ctx, state, "session notification filter", func(ctx context.Context, backend DashboardBackend) (*Response, error) {
		if err := backend.SetSessionNotificationsIgnored(ctx, sessionID, request); err != nil {
			return nil, err
		}
		return StatusResponse(http.StatusNoContent), nil
	})
}

// setSessionWorkspaceRequest is the body of a workspace change.
type setSessionWorkspaceRequest struct {
	WorkspaceID string `json:"workspace_id"`
}

func setSessionWorkspace(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	sessionID := r.PathValue("session_id")
	request, err := ExtractJSON[setSessionWorkspaceRequest](r, false)
	if err != nil {
		return nil, err
	}
	return dashboardMutation(ctx, state, "session workspace", func(ctx context.Context, backend DashboardBackend) (*Response, error) {
		if err := backend.SetSessionWorkspace(ctx, sessionID, request.WorkspaceID); err != nil {
			return nil, err
		}
		return StatusResponse(http.StatusNoContent), nil
	})
}

// setSessionContainerSettings: HeaderMap, Path<String>,
// Json<client.ContainerSettingsRequest>.
func setSessionContainerSettings(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	sessionID := r.PathValue("session_id")
	settings, err := ExtractJSON[client.ContainerSettingsRequest](r, false)
	if err != nil {
		return nil, err
	}
	if err := requireTerminal(state, r.Header); err != nil {
		return nil, err
	}
	backend, err := dashboardBackend(state)
	if err != nil {
		return nil, err
	}
	response, err := backend.SetSessionContainerSettings(ctx, sessionID, settings)
	if err != nil {
		return nil, err
	}
	return JSONResponse(http.StatusOK, response), nil
}
