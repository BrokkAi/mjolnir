// Port of mj-daemon/src/daemon/dashboard_api.rs.

package daemon

import (
	"context"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// Rust: `DashboardBackend::profile_providers`.
func (r *RuntimeState) ProfileProviders(ctx context.Context) (map[string]core.QuotaProvider, error) {
	panic("unported: mj-daemon/src/daemon/dashboard_api.rs RuntimeState::profile_providers")
}

// Rust: `DashboardBackend::select_provider_profile`.
func (r *RuntimeState) SelectProviderProfile(ctx context.Context, request client.ProviderProfileSelectionRequest) (string, error) {
	panic("unported: mj-daemon/src/daemon/dashboard_api.rs RuntimeState::select_provider_profile")
}

// Rust: `DashboardBackend::dashboard_startup`.
func (r *RuntimeState) DashboardStartup(ctx context.Context, clientID string, workspaceID string) (client.DashboardStartup, error) {
	panic("unported: mj-daemon/src/daemon/dashboard_api.rs RuntimeState::dashboard_startup")
}

// Rust: `DashboardBackend::workspace_layouts`.
func (r *RuntimeState) WorkspaceLayouts(ctx context.Context, workspaceIDs []string) (client.WorkspaceLayouts, error) {
	panic("unported: mj-daemon/src/daemon/dashboard_api.rs RuntimeState::workspace_layouts")
}

// Rust: `DashboardBackend::stored_session_metadata`.
func (r *RuntimeState) StoredSessionMetadata(ctx context.Context) (client.StoredSessionMetadata, error) {
	panic("unported: mj-daemon/src/daemon/dashboard_api.rs RuntimeState::stored_session_metadata")
}

// Rust: `DashboardBackend::stored_projection_tail`.
func (r *RuntimeState) StoredProjectionTail(ctx context.Context, sessionID string, items int) (*core.MaterializedSession, error) {
	panic("unported: mj-daemon/src/daemon/dashboard_api.rs RuntimeState::stored_projection_tail")
}

// Rust: `DashboardBackend::stored_transcript_item`.
func (r *RuntimeState) StoredTranscriptItem(ctx context.Context, sessionID string, stableID string) (*core.TranscriptItem, error) {
	panic("unported: mj-daemon/src/daemon/dashboard_api.rs RuntimeState::stored_transcript_item")
}

// Rust: `DashboardBackend::stored_agent_message_through`.
func (r *RuntimeState) StoredAgentMessageThrough(ctx context.Context, sessionID string, through uint64) (*core.TranscriptItem, error) {
	panic("unported: mj-daemon/src/daemon/dashboard_api.rs RuntimeState::stored_agent_message_through")
}

// Rust: `DashboardBackend::stored_session_summary`.
func (r *RuntimeState) StoredSessionSummary(ctx context.Context, sessionID string) (*core.MaterializedSessionSummary, error) {
	panic("unported: mj-daemon/src/daemon/dashboard_api.rs RuntimeState::stored_session_summary")
}

// Rust: `DashboardBackend::session_tail`.
func (r *RuntimeState) SessionTail(ctx context.Context, sessionID string, cursor client.RuntimeCursor) (client.SessionTailReply, error) {
	panic("unported: mj-daemon/src/daemon/dashboard_api.rs RuntimeState::session_tail")
}

// Rust: `DashboardBackend::resume_candidates`.
func (r *RuntimeState) ResumeCandidates(ctx context.Context) (client.ResumeCandidates, error) {
	panic("unported: mj-daemon/src/daemon/dashboard_api.rs RuntimeState::resume_candidates")
}

// Rust: `DashboardBackend::session_record_with_verdict`.
func (r *RuntimeState) SessionRecordWithVerdict(ctx context.Context, sessionID string) (*client.SessionRecordWithVerdict, error) {
	panic("unported: mj-daemon/src/daemon/dashboard_api.rs RuntimeState::session_record_with_verdict")
}

// Rust: `DashboardBackend::go_startup_session`.
func (r *RuntimeState) GoStartupSession(ctx context.Context, workspaceID string, lastSessionID *string) (*core.SessionRecord, error) {
	panic("unported: mj-daemon/src/daemon/dashboard_api.rs RuntimeState::go_startup_session")
}

// Rust: `DashboardBackend::dismiss_notification`.
func (r *RuntimeState) DismissNotification(ctx context.Context, sessionID string, target core.NotificationDismissal) (uint64, error) {
	panic("unported: mj-daemon/src/daemon/dashboard_api.rs RuntimeState::dismiss_notification")
}

// Rust: `DashboardBackend::attach`.
func (r *RuntimeState) Attach(ctx context.Context, clientID string) error {
	panic("unported: mj-daemon/src/daemon/dashboard_api.rs RuntimeState::attach")
}

// Rust: `DashboardBackend::detach`.
func (r *RuntimeState) Detach(ctx context.Context, clientID string) error {
	panic("unported: mj-daemon/src/daemon/dashboard_api.rs RuntimeState::detach")
}

// Rust: `DashboardBackend::save_sidebar_size`.
func (r *RuntimeState) SaveSidebarSize(ctx context.Context, size core.PaneSize) error {
	panic("unported: mj-daemon/src/daemon/dashboard_api.rs RuntimeState::save_sidebar_size")
}

// Rust: `DashboardBackend::save_workspace_pane_sizes`.
func (r *RuntimeState) SaveWorkspacePaneSizes(ctx context.Context, workspaceID string, sizes core.PaneSizes) error {
	panic("unported: mj-daemon/src/daemon/dashboard_api.rs RuntimeState::save_workspace_pane_sizes")
}

// Rust: `DashboardBackend::save_workspace_layout`.
func (r *RuntimeState) SaveWorkspaceLayout(ctx context.Context, workspaceID string, layout core.ConversationLayout) error {
	panic("unported: mj-daemon/src/daemon/dashboard_api.rs RuntimeState::save_workspace_layout")
}

// Rust: `DashboardBackend::set_session_title`.
func (r *RuntimeState) SetSessionTitle(ctx context.Context, sessionID string, title string) (string, error) {
	panic("unported: mj-daemon/src/daemon/dashboard_api.rs RuntimeState::set_session_title")
}

// Rust: `DashboardBackend::set_session_notifications_ignored`.
func (r *RuntimeState) SetSessionNotificationsIgnored(ctx context.Context, sessionID string, ignored bool) error {
	panic("unported: mj-daemon/src/daemon/dashboard_api.rs RuntimeState::set_session_notifications_ignored")
}

// Rust: `DashboardBackend::set_session_workspace`.
func (r *RuntimeState) SetSessionWorkspace(ctx context.Context, sessionID string, workspaceID string) error {
	panic("unported: mj-daemon/src/daemon/dashboard_api.rs RuntimeState::set_session_workspace")
}

// Rust: `DashboardBackend::set_session_container_settings`.
func (r *RuntimeState) SetSessionContainerSettings(ctx context.Context, sessionID string, settings client.ContainerSettingsRequest) (client.ContainerSettingsResponse, error) {
	panic("unported: mj-daemon/src/daemon/dashboard_api.rs RuntimeState::set_session_container_settings")
}

// dashboardBackend is the runtime as the server's `DashboardBackend`. Rust
// implements the trait on the runtime itself; in Go the inherent
// `RecordOperatorActivity` (no result) and the trait's (with an error) share a
// name, so the trait is answered through this wrapper, which takes every other
// method from the runtime. `SessionTextSearch` and `SetOperatorAway` of the
// runtime already are the trait's methods, which Rust only delegates to.
type dashboardBackend struct {
	*RuntimeState
}

// Rust: `DashboardBackend::record_operator_activity`.
func (d dashboardBackend) RecordOperatorActivity(ctx context.Context) error {
	d.RuntimeState.RecordOperatorActivity(ctx)
	return nil
}

// asDashboardBackend is the runtime as `Arc<dyn DashboardBackend>`. The
// compile-time check that it satisfies `server.DashboardBackend` is waiting on
// dmn-u12: `MachineCheckProjectDirectories` in daemon_machine.go answers
// `[]struct{V0 string; V1 bool}` where the server's interface wants
// `[]client.DaemonPair[string, bool]`.
func (r *RuntimeState) asDashboardBackend() dashboardBackend {
	return dashboardBackend{r}
}
