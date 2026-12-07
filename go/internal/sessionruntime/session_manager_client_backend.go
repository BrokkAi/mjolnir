// Port of mj-session-runtime/src/session_manager/client_backend.rs.

package sessionruntime

import (
	"context"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// ClientSessionHandle adapts a ManagedSessionHandle to
// client.SessionHandleBackend (and its optional extensions).
type ClientSessionHandle struct {
	Handle *ManagedSessionHandle
}

func (h *ClientSessionHandle) ToolCallDetail(ctx context.Context, stableID string) (*core.ToolCallDetailResult, error) {
	panic("unported: mj-session-runtime/src/session_manager/client_backend.rs ClientSessionHandle::tool_call_detail")
}

func (h *ClientSessionHandle) TranscriptHistory(ctx context.Context, before *core.TranscriptCursor) (core.TranscriptHistoryPage, error) {
	panic("unported: mj-session-runtime/src/session_manager/client_backend.rs ClientSessionHandle::transcript_history")
}

func (h *ClientSessionHandle) SearchPrompts(ctx context.Context, bundleID string, scope core.HistoryScope, query string, after *core.HistoryCursor, limit int) (core.PromptHistoryPage, error) {
	panic("unported: mj-session-runtime/src/session_manager/client_backend.rs ClientSessionHandle::search_prompts")
}

func (h *ClientSessionHandle) SessionPrompts(ctx context.Context) ([]core.PromptHistoryEntry, error) {
	panic("unported: mj-session-runtime/src/session_manager/client_backend.rs ClientSessionHandle::session_prompts")
}

// ConfigResult is the stored result of a config command: the outer pointer is
// nil when the command is unknown, the inner one nil when it succeeded.
func (h *ClientSessionHandle) ConfigResult(ctx context.Context, commandID string) (**string, error) {
	panic("unported: mj-session-runtime/src/session_manager/client_backend.rs ClientSessionHandle::config_result")
}

func (h *ClientSessionHandle) CloneBox() client.SessionHandleBackend {
	panic("unported: mj-session-runtime/src/session_manager/client_backend.rs ClientSessionHandle::clone_box")
}

func (h *ClientSessionHandle) SessionID() string {
	panic("unported: mj-session-runtime/src/session_manager/client_backend.rs ClientSessionHandle::session_id")
}

func (h *ClientSessionHandle) View() client.ManagedSessionView {
	panic("unported: mj-session-runtime/src/session_manager/client_backend.rs ClientSessionHandle::view")
}

func (h *ClientSessionHandle) IsStopped() bool {
	panic("unported: mj-session-runtime/src/session_manager/client_backend.rs ClientSessionHandle::is_stopped")
}

func (h *ClientSessionHandle) HasChanged() (bool, error) {
	panic("unported: mj-session-runtime/src/session_manager/client_backend.rs ClientSessionHandle::has_changed")
}

func (h *ClientSessionHandle) Changed(ctx context.Context) (client.ManagedSessionView, error) {
	panic("unported: mj-session-runtime/src/session_manager/client_backend.rs ClientSessionHandle::changed")
}

func (h *ClientSessionHandle) EnqueueSubmit(ctx context.Context, commandID string, command core.RelayCommand) (client.PendingRelaySubmit, error) {
	panic("unported: mj-session-runtime/src/session_manager/client_backend.rs ClientSessionHandle::enqueue_submit")
}

func (h *ClientSessionHandle) EnqueueSync(ctx context.Context) (client.PendingRelaySync, error) {
	panic("unported: mj-session-runtime/src/session_manager/client_backend.rs ClientSessionHandle::enqueue_sync")
}

func (h *ClientSessionHandle) RespondElicitation(ctx context.Context, elicitationID string, response core.ElicitationResponse) error {
	panic("unported: mj-session-runtime/src/session_manager/client_backend.rs ClientSessionHandle::respond_elicitation")
}

func (h *ClientSessionHandle) StopBackgroundTask(ctx context.Context, backgroundTaskID string) error {
	panic("unported: mj-session-runtime/src/session_manager/client_backend.rs ClientSessionHandle::stop_background_task")
}

func (h *ClientSessionHandle) InstallGithubToken(ctx context.Context, token string) error {
	panic("unported: mj-session-runtime/src/session_manager/client_backend.rs ClientSessionHandle::install_github_token")
}

func (h *ClientSessionHandle) ClaimSubagentRequests(ctx context.Context, requestIDs []string) (client.SubagentRequestClaim, error) {
	panic("unported: mj-session-runtime/src/session_manager/client_backend.rs ClientSessionHandle::claim_subagent_requests")
}

func (h *ClientSessionHandle) Reviewer(ctx context.Context, role *string, action client.ReviewerAction) (client.ReviewerOutcome, error) {
	panic("unported: mj-session-runtime/src/session_manager/client_backend.rs ClientSessionHandle::reviewer")
}

// ClientSessionControl adapts a SessionManagerControl to
// client.SessionControlBackend.
type ClientSessionControl struct {
	Control SessionManagerControl
}

func (c *ClientSessionControl) ParentMessageRoute(ctx context.Context, sessionID string) (client.ParentMessageRoute, error) {
	panic("unported: mj-session-runtime/src/session_manager/client_backend.rs ClientSessionControl::parent_message_route")
}

func (c *ClientSessionControl) Snapshot(ctx context.Context, sessionID string) (core.MaterializedSession, error) {
	panic("unported: mj-session-runtime/src/session_manager/client_backend.rs ClientSessionControl::snapshot")
}

func (c *ClientSessionControl) Session(ctx context.Context, sessionID string) (client.SessionHandle, error) {
	panic("unported: mj-session-runtime/src/session_manager/client_backend.rs ClientSessionControl::session")
}

func (c *ClientSessionControl) FindSession(ctx context.Context, sessionID string) (*client.SessionHandle, error) {
	panic("unported: mj-session-runtime/src/session_manager/client_backend.rs ClientSessionControl::find_session")
}

// RegisterStartingBlocking is called off the runtime before committing a
// newly addressable child.
func (c SessionManagerControl) RegisterStartingBlocking(sessionID string) (*StartingSessionRegistration, error) {
	panic("unported: mj-session-runtime/src/session_manager/client_backend.rs SessionManagerControl::register_starting_blocking")
}

// RestoreStarting restores ownership of an already committed child create
// before serving messages or resuming its launch after daemon replacement.
func (c SessionManagerControl) RestoreStarting(ctx context.Context, sessionID string) error {
	panic("unported: mj-session-runtime/src/session_manager/client_backend.rs SessionManagerControl::restore_starting")
}

// Client narrows this controller-owned manager to session lookup for a
// control surface.
func (c SessionManagerControl) Client() client.SessionControl {
	panic("unported: mj-session-runtime/src/session_manager/client_backend.rs SessionManagerControl::client")
}

func (c SessionManagerControl) Session(ctx context.Context, sessionID string) (*ManagedSessionHandle, error) {
	panic("unported: mj-session-runtime/src/session_manager/client_backend.rs SessionManagerControl::session")
}

// FindSession is the session's handle, or nil while it has no actor.
func (c SessionManagerControl) FindSession(ctx context.Context, sessionID string) (*ManagedSessionHandle, error) {
	panic("unported: mj-session-runtime/src/session_manager/client_backend.rs SessionManagerControl::find_session")
}

// WaitForSessionReady waits until the session manager has a live actor
// matching the session's current target, without polling or a guessed
// timeout.
func (c SessionManagerControl) WaitForSessionReady(ctx context.Context, sessionID string) (*ManagedSessionHandle, error) {
	panic("unported: mj-session-runtime/src/session_manager/client_backend.rs SessionManagerControl::wait_for_session_ready")
}

func (c SessionManagerControl) WaitForSession(ctx context.Context, sessionID string, timeout time.Duration) (*ManagedSessionHandle, error) {
	panic("unported: mj-session-runtime/src/session_manager/client_backend.rs SessionManagerControl::wait_for_session")
}
