// Port of mj-server/src/server/api/workspaces.rs.
//
// Workspace routes.

package server

import (
	"context"
	"net/http"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// listWorkspaces is `GET /api/v1/workspaces`: a WorkspaceListResponse.
func listWorkspaces(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	backend, err := backend(state)
	if err != nil {
		return nil, err
	}
	workspaces, err := backend.ListWorkspaces(ctx)
	if err != nil {
		return nil, err
	}
	return JSONResponse(http.StatusOK, WorkspaceListResponse{Workspaces: workspaces}), nil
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
	request, err := ExtractJSON[CreateWorkspaceRequest](r, true)
	if err != nil {
		return nil, err
	}
	name, nameKey, err := core.NormalizeWorkspaceName(request.Name)
	if err != nil {
		return nil, ApiFailureBadRequest(err.Error())
	}
	backend, err := backend(state)
	if err != nil {
		return nil, err
	}
	// The store keeps `default` for sessions made before a workspace was
	// required, and refuses the name while that workspace is not listed. The
	// name is the caller's mistake, so it is refused here like any other
	// unusable name rather than surfacing as the store's failure (launch
	// finding R2-4). A listed `default` holds sessions and is returned as usual.
	if nameKey == core.DefaultWorkspaceID {
		workspaces, err := backend.ListWorkspaces(ctx)
		if err != nil {
			return nil, err
		}
		listed := false
		for _, workspace := range workspaces {
			if strings.ToLower(workspace.Name) == nameKey {
				listed = true
				break
			}
		}
		if !listed {
			return nil, ApiFailureBadRequest(reservedWorkspaceName)
		}
	}
	return runAdmittedMutation(ctx, state, "workspace creation", func(ctx context.Context) (*Response, error) {
		workspace, err := backend.CreateWorkspace(ctx, name)
		if err != nil {
			return nil, err
		}
		return JSONResponse(http.StatusOK, CreateWorkspaceResponse{Workspace: workspace}), nil
	})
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
	if requested != nil {
		return *requested, nil
	}
	workspaces, err := backend.ListWorkspaces(ctx)
	if err != nil {
		return "", err
	}
	switch len(workspaces) {
	case 1:
		return workspaces[0].ID, nil
	case 0:
		return "", ApiFailureConflict("this instance has no workspace yet. Create one with POST /api/v1/workspaces " +
			"or `mj workspaces create NAME`, then name it in workspace_id")
	}
	return "", ApiFailureConflict("this instance holds more than one workspace. Supply workspace_id")
}

// renameWorkspace is `PATCH /api/v1/workspaces/{workspace_id}`. Extractors:
// Path<String>, Json<CreateWorkspaceRequest>.
func renameWorkspace(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	id := r.PathValue("workspace_id")
	request, err := ExtractJSON[CreateWorkspaceRequest](r, true)
	if err != nil {
		return nil, err
	}
	name, _, err := core.NormalizeWorkspaceName(request.Name)
	if err != nil {
		return nil, ApiFailureBadRequest(err.Error())
	}
	backend, err := backend(state)
	if err != nil {
		return nil, err
	}
	return runAdmittedMutation(ctx, state, "workspace rename", func(ctx context.Context) (*Response, error) {
		if err := store.RenameWorkspace(id, name); err != nil {
			return nil, err
		}
		if err := backend.RefreshWorkspaces(ctx); err != nil {
			return nil, err
		}
		return StatusResponse(http.StatusNoContent), nil
	})
}

// touchWorkspace is `POST /api/v1/workspaces/{workspace_id}/touch`.
func touchWorkspace(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	id := r.PathValue("workspace_id")
	backend, err := backend(state)
	if err != nil {
		return nil, err
	}
	return runAdmittedMutation(ctx, state, "workspace touch", func(ctx context.Context) (*Response, error) {
		if err := store.TouchWorkspace(id); err != nil {
			return nil, err
		}
		if err := backend.RefreshWorkspaces(ctx); err != nil {
			return nil, err
		}
		return StatusResponse(http.StatusNoContent), nil
	})
}

// closeWorkspace is `POST /api/v1/workspaces/{workspace_id}/close`.
func closeWorkspace(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	id := r.PathValue("workspace_id")
	backend, err := backend(state)
	if err != nil {
		return nil, err
	}
	admission, err := state.upgradeGate.EnterUnlessDraining("workspace close")
	if err != nil {
		return nil, ApiFailureHandoff()
	}
	// The single admission guard moves into CloseWorkspace, which releases it
	// right after the member suspensions are dispatched instead of holding
	// daemon handoff across slow suspensions.
	if _, err := runDetached(ctx, "workspace close", func(ctx context.Context) (unit, error) {
		return unit{}, backend.CloseWorkspace(ctx, id, admission)
	}); err != nil {
		return nil, err
	}
	return StatusResponse(http.StatusNoContent), nil
}

// cancelWorkspaceClose is `DELETE /api/v1/workspaces/{workspace_id}/close`.
func cancelWorkspaceClose(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	backend, err := backend(state)
	if err != nil {
		return nil, err
	}
	// Cancelling an in-flight close must still work while the upgrade gate is
	// draining, because the close itself holds an admission guard that blocks
	// daemon handoff.
	if err := backend.CancelWorkspaceClose(r.PathValue("workspace_id")); err != nil {
		return nil, err
	}
	return StatusResponse(http.StatusNoContent), nil
}

// removeProject is `DELETE /api/v1/bundles/{bundle_id}`.
func removeProject(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	id := r.PathValue("bundle_id")
	backend, err := backend(state)
	if err != nil {
		return nil, err
	}
	return runAdmittedMutation(ctx, state, "project removal", func(ctx context.Context) (*Response, error) {
		if err := backend.RemoveProject(ctx, id); err != nil {
			return nil, err
		}
		return StatusResponse(http.StatusNoContent), nil
	})
}

// listWorkspaceDrafts is `GET /api/v1/workspaces/drafts`. Extractors:
// HeaderMap.
func listWorkspaceDrafts(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	if err := requireTerminal(state, r.Header); err != nil {
		return nil, err
	}
	backend, err := backend(state)
	if err != nil {
		return nil, err
	}
	drafts, err := backend.ListWorkspaceDrafts(ctx)
	if err != nil {
		return nil, err
	}
	return JSONResponse(http.StatusOK, emptyCollection(drafts)), nil
}

// recoverDraft is `GET /api/v1/drafts/{draft_id}`. Extractors: Path<String>,
// HeaderMap.
func recoverDraft(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	id := r.PathValue("draft_id")
	if err := requireTerminal(state, r.Header); err != nil {
		return nil, err
	}
	draft, err := store.ReadDetachedDraft(id)
	if err != nil {
		return nil, err
	}
	if draft == nil {
		return nil, ApiFailureNotFound("no recoverable draft with that id")
	}
	return JSONResponse(http.StatusOK, client.RecoveredDraft{
		SessionID: draft.SessionID,
		Text:      draft.Text,
		Revision:  draft.Revision,
	}), nil
}

// discardDrafts is `POST /api/v1/workspaces/{workspace_id}/drafts/discard`.
// Extractors: Path<String>, HeaderMap, Json<client.DiscardDraftsRequest>.
func discardDrafts(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	id := r.PathValue("workspace_id")
	request, err := ExtractJSON[client.DiscardDraftsRequest](r, true)
	if err != nil {
		return nil, err
	}
	if err := requireTerminal(state, r.Header); err != nil {
		return nil, err
	}
	return runAdmittedMutation(ctx, state, "terminal draft discard", func(ctx context.Context) (*Response, error) {
		count, err := store.DiscardDetachedDrafts(id, request.DraftID)
		if err != nil {
			return nil, err
		}
		return JSONResponse(http.StatusOK, map[string]int{"count": count}), nil
	})
}

// persistTerminalDraft is `PUT /api/v1/sessions/{session_id}/terminal-draft`.
// Extractors: Path<String>, HeaderMap, Json<client.TerminalDraftRequest>.
func persistTerminalDraft(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	id := r.PathValue("session_id")
	request, err := ExtractJSON[client.TerminalDraftRequest](r, true)
	if err != nil {
		return nil, err
	}
	if err := requireTerminal(state, r.Header); err != nil {
		return nil, err
	}
	return runAdmittedMutation(ctx, state, "terminal draft save", func(ctx context.Context) (*Response, error) {
		if err := store.SaveTerminalDraft(id, request.ClientID, request.OwnerPid, request.Revision, request.Draft); err != nil {
			return nil, err
		}
		return StatusResponse(http.StatusNoContent), nil
	})
}

// persistReadReceipt is `POST /api/v1/sessions/{session_id}/read-receipt`.
// Extractors: Path<String>, HeaderMap, Json<client.ReadReceiptRequest>.
func persistReadReceipt(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	id := r.PathValue("session_id")
	request, err := ExtractJSON[client.ReadReceiptRequest](r, true)
	if err != nil {
		return nil, err
	}
	if err := requireTerminal(state, r.Header); err != nil {
		return nil, err
	}
	return runAdmittedMutation(ctx, state, "terminal read receipt", func(ctx context.Context) (*Response, error) {
		ordinal, err := store.PersistReadReceipt(request.ClientID, request.WorkspaceID, id, request.Through)
		if err != nil {
			return nil, err
		}
		return JSONResponse(http.StatusOK, map[string]uint64{"ordinal": ordinal}), nil
	})
}
