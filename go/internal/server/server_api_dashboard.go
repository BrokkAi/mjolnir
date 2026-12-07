// Port of mj-server/src/server/api/dashboard.rs.
//
// The terminal dashboard's operations, served under `/api/v1` to the Go and
// Rust `mj` dashboards.

package server

import (
	"context"
	"net/http"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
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
	panic("unported: mj-server/src/server/api/dashboard.rs dashboard_backend")
}

// DashboardBackend is the dashboard operations owned by the daemon runtime.
// It includes TerminalOperations (Rust's supertrait).
type DashboardBackend interface {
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
	SessionTail(ctx context.Context, sessionID string, cursor client.RuntimeCursor) (client.SessionTailReply, error)
	ResumeCandidates(ctx context.Context) (client.ResumeCandidates, error)
	SessionRecordWithVerdict(ctx context.Context, sessionID string) (*client.SessionRecordWithVerdict, error)
	GoStartupSession(ctx context.Context, workspaceID string, lastSessionID *string) (*core.SessionRecord, error)
	SessionTextSearch(ctx context.Context, q string) (client.SessionTextSearchPage, error)
	DismissNotification(ctx context.Context, sessionID string, target core.NotificationDismissal) (uint64, error)
	RecordOperatorActivity(ctx context.Context) error
	SetOperatorAway(ctx context.Context, away bool) error
	Attach(ctx context.Context, clientID string) error
	Detach(ctx context.Context, clientID string) error
	SaveSidebarSize(ctx context.Context, size core.PaneSize) error
	SaveWorkspacePaneSizes(ctx context.Context, workspaceID string, sizes core.PaneSizes) error
	SaveWorkspaceLayout(ctx context.Context, workspaceID string, layout core.ConversationLayout) error
	SetSessionTitle(ctx context.Context, sessionID, title string) (string, error)
	SetSessionNotificationsIgnored(ctx context.Context, sessionID string, ignored bool) error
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
	panic("unported: mj-server/src/server/api/dashboard.rs profile_providers")
}

// selectProviderProfile: Json<client.ProviderProfileSelectionRequest>.
func selectProviderProfile(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/dashboard.rs select_provider_profile")
}

// dashboardStartup: HeaderMap, Json<DashboardStartupRequest>.
func dashboardStartup(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/dashboard.rs dashboard_startup")
}

// workspaceLayoutsRequest is the body of the layouts read.
type workspaceLayoutsRequest struct {
	WorkspaceIDs []string `json:"workspace_ids"`
}

// workspaceLayouts: HeaderMap, Json<WorkspaceLayoutsRequest>.
func workspaceLayouts(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/dashboard.rs workspace_layouts")
}

// storedSessionMetadata: HeaderMap.
func storedSessionMetadata(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/dashboard.rs stored_session_metadata")
}

// storedProjectionTailRequest is the query of the projection tail.
type storedProjectionTailRequest struct {
	Items int `json:"items"`
}

// storedProjectionTail: HeaderMap, Path<String>,
// Query<StoredProjectionTailRequest>.
func storedProjectionTail(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/dashboard.rs stored_projection_tail")
}

// storedTranscriptItem: HeaderMap, Path<(String, String)>.
func storedTranscriptItem(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/dashboard.rs stored_transcript_item")
}

// storedAgentMessageThroughRequest is the query of the agent-message read.
type storedAgentMessageThroughRequest struct {
	Through uint64 `json:"through"`
}

// storedAgentMessageThrough: HeaderMap, Path<String>,
// Query<StoredAgentMessageThroughRequest>.
func storedAgentMessageThrough(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/dashboard.rs stored_agent_message_through")
}

// storedSessionSummary: HeaderMap, Path<String>.
func storedSessionSummary(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/dashboard.rs stored_session_summary")
}

// sessionTailRequest is the body of the session tail.
type sessionTailRequest struct {
	Cursor client.RuntimeCursor `json:"cursor"`
}

// sessionTail: HeaderMap, Path<String>, Json<SessionTailRequest>.
func sessionTail(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/dashboard.rs session_tail")
}

// resumeCandidates: HeaderMap.
func resumeCandidates(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/dashboard.rs resume_candidates")
}

// sessionRecordWithVerdict: HeaderMap, Path<String>.
func sessionRecordWithVerdict(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/dashboard.rs session_record_with_verdict")
}

// goStartupSessionRequest is the query of the go-startup read.
type goStartupSessionRequest struct {
	LastSessionID *string `json:"last_session_id"`
}

// goStartupSession: HeaderMap, Path<String>, Query<GoStartupSessionRequest>.
func goStartupSession(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/dashboard.rs go_startup_session")
}

// sessionTextSearchRequest is the query of the text search.
type sessionTextSearchRequest struct {
	Q string `json:"q"`
}

// sessionTextSearch: HeaderMap, Query<SessionTextSearchRequest>.
func sessionTextSearch(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/dashboard.rs session_text_search")
}

// dismissNotificationRequest is the body of a dismissal; Target is decoded
// through core's NotificationDismissal decoder.
type dismissNotificationRequest struct {
	Target core.NotificationDismissal `json:"target"`
}

// dismissNotification: Path<String>, Json<DismissNotificationRequest>.
func dismissNotification(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/dashboard.rs dismiss_notification")
}

func recordOperatorActivity(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/dashboard.rs record_operator_activity")
}

// setOperatorAwayRequest is the body of the away flag.
type setOperatorAwayRequest struct {
	Away bool `json:"away"`
}

func setOperatorAway(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/dashboard.rs set_operator_away")
}

// attach: HeaderMap, Path<String>.
func attach(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/dashboard.rs attach")
}

// detach: HeaderMap, Path<String>.
func detach(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/dashboard.rs detach")
}

// saveSidebarSizeRequest is the body of the sidebar size save.
type saveSidebarSizeRequest struct {
	Size core.PaneSize `json:"size"`
}

// saveSidebarSize: HeaderMap, Json<SaveSidebarSizeRequest>.
func saveSidebarSize(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/dashboard.rs save_sidebar_size")
}

// saveWorkspacePaneSizesRequest is the body of the pane sizes save.
type saveWorkspacePaneSizesRequest struct {
	Sizes core.PaneSizes `json:"sizes"`
}

// saveWorkspacePaneSizes: HeaderMap, Path<String>,
// Json<SaveWorkspacePaneSizesRequest>.
func saveWorkspacePaneSizes(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/dashboard.rs save_workspace_pane_sizes")
}

// saveWorkspaceLayoutRequest is the body of the layout save.
type saveWorkspaceLayoutRequest struct {
	Layout core.ConversationLayout `json:"layout"`
}

// saveWorkspaceLayout: HeaderMap, Path<String>,
// Json<SaveWorkspaceLayoutRequest>.
func saveWorkspaceLayout(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/dashboard.rs save_workspace_layout")
}

// setSessionTitleRequest is the body of a rename.
type setSessionTitleRequest struct {
	Title string `json:"title"`
}

func setSessionTitle(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/dashboard.rs set_session_title")
}

// setSessionNotificationsIgnoredRequest is the body of the ignore flag.
type setSessionNotificationsIgnoredRequest struct {
	Ignored bool `json:"ignored"`
}

func setSessionNotificationsIgnored(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/dashboard.rs set_session_notifications_ignored")
}

// setSessionWorkspaceRequest is the body of a workspace change.
type setSessionWorkspaceRequest struct {
	WorkspaceID string `json:"workspace_id"`
}

func setSessionWorkspace(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/dashboard.rs set_session_workspace")
}

// setSessionContainerSettings: HeaderMap, Path<String>,
// Json<client.ContainerSettingsRequest>.
func setSessionContainerSettings(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/dashboard.rs set_session_container_settings")
}
