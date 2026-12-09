// Port of mj-client/src/http/workspaces.rs.

package client

import (
	"context"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// TerminalDraftRequest is the body of `PUT /sessions/{id}/terminal-draft`.
// Rust: deny_unknown_fields.
type TerminalDraftRequest struct {
	ClientID string                    `json:"client_id"`
	OwnerPid uint32                    `json:"owner_pid"`
	Revision uint64                    `json:"revision"`
	Draft    core.DetachedSessionDraft `json:"draft"`
}

func (v *TerminalDraftRequest) UnmarshalJSON(data []byte) error {
	type plain TerminalDraftRequest
	return wiretypes.DaemonDecodeStruct(data, (*plain)(v), true)
}

// ReadReceiptRequest is the body of `POST /sessions/{id}/read-receipt`.
// Rust: deny_unknown_fields.
type ReadReceiptRequest struct {
	ClientID    string `json:"client_id"`
	WorkspaceID string `json:"workspace_id"`
	Through     uint64 `json:"through"`
}

func (v *ReadReceiptRequest) UnmarshalJSON(data []byte) error {
	type plain ReadReceiptRequest
	return wiretypes.DaemonDecodeStruct(data, (*plain)(v), true)
}

// DiscardDraftsRequest is the body of
// `POST /workspaces/{id}/drafts/discard`. Rust: deny_unknown_fields.
type DiscardDraftsRequest struct {
	DraftID *string `json:"draft_id"`
}

func (v *DiscardDraftsRequest) UnmarshalJSON(data []byte) error {
	type plain DiscardDraftsRequest
	return wiretypes.DaemonDecodeStruct(data, (*plain)(v), true)
}

// RecoveredDraft is a detached draft's session, text and revision.
type RecoveredDraft struct {
	SessionID string `json:"session_id"`
	Text      string `json:"text"`
	Revision  *int64 `json:"revision"`
}

func (v *RecoveredDraft) UnmarshalJSON(data []byte) error {
	type plain RecoveredDraft
	return wiretypes.DaemonDecodeStruct(data, (*plain)(v), false)
}

// workspaceListing, createdWorkspace, discardedDrafts and readReceipt are
// the replies of the workspace routes.
type workspaceListing struct {
	Workspaces []core.WorkspaceRecord `json:"workspaces"`
}

func (v *workspaceListing) UnmarshalJSON(data []byte) error {
	type plain workspaceListing
	return wiretypes.DaemonDecodeStruct(data, (*plain)(v), false)
}

type createdWorkspace struct {
	Workspace core.WorkspaceRecord `json:"workspace"`
}

func (v *createdWorkspace) UnmarshalJSON(data []byte) error {
	type plain createdWorkspace
	return wiretypes.DaemonDecodeStruct(data, (*plain)(v), false)
}

type discardedDrafts struct {
	Count uint64 `json:"count"`
}

func (v *discardedDrafts) UnmarshalJSON(data []byte) error {
	type plain discardedDrafts
	return wiretypes.DaemonDecodeStruct(data, (*plain)(v), false)
}

type readReceipt struct {
	Ordinal uint64 `json:"ordinal"`
}

func (v *readReceipt) UnmarshalJSON(data []byte) error {
	type plain readReceipt
	return wiretypes.DaemonDecodeStruct(data, (*plain)(v), false)
}

func workspacePath(id, suffix string) (string, error) {
	segment, err := encodeSegment(id)
	if err != nil {
		return "", err
	}
	return "/api/v1/workspaces/" + segment + suffix, nil
}

func (c *HttpDaemonClient) ListWorkspaces(ctx context.Context) ([]core.WorkspaceRecord, error) {
	listing, err := HttpGetJSON[workspaceListing](ctx, c, "/api/v1/workspaces")
	if err != nil {
		return nil, err
	}
	return listing.Workspaces, nil
}

func (c *HttpDaemonClient) ListWorkspaceDrafts(ctx context.Context) ([]WorkspaceDrafts, error) {
	return HttpGetJSON[[]WorkspaceDrafts](ctx, c, "/api/v1/workspaces/drafts")
}

func (c *HttpDaemonClient) CreateWorkspace(ctx context.Context, name string) (core.WorkspaceRecord, error) {
	created, err := HttpPostJSON[createdWorkspace](ctx, c, "/api/v1/workspaces", map[string]any{"name": name})
	if err != nil {
		return core.WorkspaceRecord{}, err
	}
	return created.Workspace, nil
}

func (c *HttpDaemonClient) RenameWorkspace(ctx context.Context, workspaceID, name string) error {
	path, err := workspacePath(workspaceID, "")
	if err != nil {
		return err
	}
	return c.PatchJSONNoContent(ctx, path, map[string]any{"name": name})
}

func (c *HttpDaemonClient) TouchWorkspace(ctx context.Context, workspaceID string) error {
	path, err := workspacePath(workspaceID, "/touch")
	if err != nil {
		return err
	}
	return c.PostEmptyNoContent(ctx, path)
}

func (c *HttpDaemonClient) CloseWorkspace(ctx context.Context, workspaceID string) error {
	path, err := workspacePath(workspaceID, "/close")
	if err != nil {
		return err
	}
	return c.PostEmptyNoContent(ctx, path)
}

func (c *HttpDaemonClient) CancelWorkspaceClose(ctx context.Context, workspaceID string) error {
	path, err := workspacePath(workspaceID, "/close")
	if err != nil {
		return err
	}
	return c.DeleteNoContent(ctx, path)
}

// RecoverDraft reads the source. The destination terminal save retires it
// atomically.
func (c *HttpDaemonClient) RecoverDraft(ctx context.Context, draftID string) (RecoveredDraft, error) {
	segment, err := encodeSegment(draftID)
	if err != nil {
		return RecoveredDraft{}, err
	}
	return HttpGetJSON[RecoveredDraft](ctx, c, "/api/v1/drafts/"+segment)
}

func (c *HttpDaemonClient) DiscardDrafts(ctx context.Context, workspaceID string, draftID *string) (uint64, error) {
	path, err := workspacePath(workspaceID, "/drafts/discard")
	if err != nil {
		return 0, err
	}
	discarded, err := HttpPostJSON[discardedDrafts](ctx, c, path, DiscardDraftsRequest{DraftID: draftID})
	if err != nil {
		return 0, err
	}
	return discarded.Count, nil
}

func (c *HttpDaemonClient) PersistTerminalDraft(
	ctx context.Context,
	clientID, sessionID string,
	ownerPid uint32,
	revision uint64,
	draft core.DetachedSessionDraft,
) error {
	path, err := sessionPath(sessionID, "/terminal-draft")
	if err != nil {
		return err
	}
	return c.PutJSONNoContent(ctx, path, TerminalDraftRequest{
		ClientID: clientID,
		OwnerPid: ownerPid,
		Revision: revision,
		Draft:    draft,
	})
}

func (c *HttpDaemonClient) PersistReadReceipt(ctx context.Context, clientID, workspaceID, sessionID string, through uint64) (uint64, error) {
	path, err := sessionPath(sessionID, "/read-receipt")
	if err != nil {
		return 0, err
	}
	receipt, err := HttpPostJSON[readReceipt](ctx, c, path, ReadReceiptRequest{ClientID: clientID, WorkspaceID: workspaceID, Through: through})
	if err != nil {
		return 0, err
	}
	return receipt.Ordinal, nil
}
