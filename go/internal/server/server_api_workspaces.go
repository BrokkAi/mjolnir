// Port of mj-server/src/server/api/workspaces.rs.
//
// Workspace routes.

package server

import (
	"context"
	"net/http"
)

// listWorkspaces is `GET /api/v1/workspaces`: a WorkspaceListResponse.
func listWorkspaces(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/workspaces.rs list_workspaces")
}

// createWorkspace creates the named workspace, or returns the one that
// already carries the name.
//
// Names are the identity here (trimmed, at most 64 characters, unique
// case-insensitively), so this is idempotent and answers `200 OK` rather than
// claiming a creation it may not have performed. A script can therefore call
// it before every run without checking first. Extractors:
// Json<CreateWorkspaceRequest> (deny_unknown_fields).
func createWorkspace(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/workspaces.rs create_workspace")
}

// reservedWorkspaceName is why the name `default` cannot be used for a new
// workspace: the store keeps it for the workspace that holds sessions from
// before workspaces.
const reservedWorkspaceName = "the workspace name \"default\" is reserved: it holds sessions made before Mjolnir had workspaces; choose another name"

// workspaceForNewSession is the workspace a new session belongs to.
//
// When the caller omits the workspace, select the instance's sole workspace.
// If there are none, tell the caller how to create one. If there are several,
// ask the caller to name one.
func workspaceForNewSession(ctx context.Context, backend SubagentBackend, requested *string) (string, error) {
	panic("unported: mj-server/src/server/api/workspaces.rs workspace_for_new_session")
}

// renameWorkspace is `PATCH /api/v1/workspaces/{workspace_id}`. Extractors:
// Path<String>, Json<CreateWorkspaceRequest>.
func renameWorkspace(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/workspaces.rs rename_workspace")
}

// touchWorkspace is `POST /api/v1/workspaces/{workspace_id}/touch`.
func touchWorkspace(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/workspaces.rs touch_workspace")
}

// closeWorkspace is `POST /api/v1/workspaces/{workspace_id}/close`.
func closeWorkspace(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/workspaces.rs close_workspace")
}

// cancelWorkspaceClose is `DELETE /api/v1/workspaces/{workspace_id}/close`.
func cancelWorkspaceClose(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/workspaces.rs cancel_workspace_close")
}

// removeProject is `DELETE /api/v1/bundles/{bundle_id}`.
func removeProject(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/workspaces.rs remove_project")
}

// listWorkspaceDrafts is `GET /api/v1/workspaces/drafts`. Extractors:
// HeaderMap.
func listWorkspaceDrafts(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/workspaces.rs list_workspace_drafts")
}

// recoverDraft is `GET /api/v1/drafts/{draft_id}`. Extractors: Path<String>,
// HeaderMap.
func recoverDraft(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/workspaces.rs recover_draft")
}

// discardDrafts is `POST /api/v1/workspaces/{workspace_id}/drafts/discard`.
// Extractors: Path<String>, HeaderMap, Json<client.DiscardDraftsRequest>.
func discardDrafts(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/workspaces.rs discard_drafts")
}

// persistTerminalDraft is `PUT /api/v1/sessions/{session_id}/terminal-draft`.
// Extractors: Path<String>, HeaderMap, Json<client.TerminalDraftRequest>.
func persistTerminalDraft(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/workspaces.rs persist_terminal_draft")
}

// persistReadReceipt is `POST /api/v1/sessions/{session_id}/read-receipt`.
// Extractors: Path<String>, HeaderMap, Json<client.ReadReceiptRequest>.
func persistReadReceipt(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/workspaces.rs persist_read_receipt")
}
