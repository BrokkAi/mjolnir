// Port of mj-server/src/server/api/terminal_operations/repositories.rs.

package server

import (
	"context"
	"net/http"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// RepositoriesOperations are the repository and recovery operations the
// daemon runs for the terminal.
type RepositoriesOperations interface {
	NewSessionRemoteRepairs(ctx context.Context, request client.NewSessionRemoteRepairsRequest) ([]core.LocalRemoteRepair, error)
	RepairRepositoryRemotes(ctx context.Context, request client.RepairRepositoryRemotesRequest) error
	SessionProjectSource(ctx context.Context, request client.SessionProjectSourceRequest) (core.ProjectSourceIdentity, error)
	ScanRecovery(ctx context.Context, request client.ScanRecoveryRequest) (controller.OrphanScan, error)
	PrepareDestroyRecovery(ctx context.Context, request client.DestroyRecoveryRequest) error
	DestroyRecovery(ctx context.Context, request client.DestroyRecoveryRequest) (core.RecoveryDestroyOutcome, error)
	ResumeRepositoryPreflight(ctx context.Context, request client.ResumeRepositoryPreflightRequest) (core.ResumeRepositorySourcePreflight, error)
	ReplaceResumeRepositoryOrigin(ctx context.Context, request client.ReplaceResumeRepositoryOriginRequest, shutdown context.Context) (core.ResumeRepositorySourcePreflight, error)
	ArchiveSpacePreview(ctx context.Context, request client.ArchiveSpacePreviewRequest) (core.ArchiveSpacePreview, error)
}

// repositoriesRoutes is the repositories route table.
//
// The routes, exactly as Rust's `Router` declares them (path => METHOD handler [layers]);
// the Go handler is the camelCase of the Rust name (a handler renamed to avoid a collision says so in its doc):
//
//	/projects/remotes/preflight => POST new_session_remote_repairs
//	/projects/remotes/repair => POST repair_repository_remotes
//	/projects/session-source => POST session_project_source
//	/recovery/scan => POST scan_recovery
//	/recovery/destroy => POST destroy_recovery
//	/projects/resume/preflight => POST resume_repository_preflight
//	/projects/resume/replace-origin => POST replace_resume_repository_origin
//	/archives/space-preview => POST archive_space_preview
func repositoriesRoutes() *Router {
	return NewRouter().
		Route(http.MethodPost, "/projects/remotes/preflight", newSessionRemoteRepairs).
		Route(http.MethodPost, "/projects/remotes/repair", repairRepositoryRemotes).
		Route(http.MethodPost, "/projects/session-source", sessionProjectSource).
		Route(http.MethodPost, "/recovery/scan", scanRecovery).
		Route(http.MethodPost, "/recovery/destroy", destroyRecovery).
		Route(http.MethodPost, "/projects/resume/preflight", resumeRepositoryPreflight).
		Route(http.MethodPost, "/projects/resume/replace-origin", replaceResumeRepositoryOrigin).
		Route(http.MethodPost, "/archives/space-preview", archiveSpacePreview)
}

// Each handler is `Json<Request>` in, `Json<Reply>` out.

func newSessionRemoteRepairs(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	request, err := ExtractJSON[client.NewSessionRemoteRepairsRequest](r, false)
	if err != nil {
		return nil, err
	}
	backend, err := dashboardBackend(state)
	if err != nil {
		return nil, err
	}
	return runTerminalRead(ctx, state, func(ctx context.Context) ([]core.LocalRemoteRepair, error) {
		return backend.NewSessionRemoteRepairs(ctx, request)
	})
}

func repairRepositoryRemotes(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	request, err := ExtractJSON[client.RepairRepositoryRemotesRequest](r, false)
	if err != nil {
		return nil, err
	}
	backend, err := dashboardBackend(state)
	if err != nil {
		return nil, err
	}
	return runAdmittedMutation(ctx, state, "repository remote repair", func(ctx context.Context) (*Response, error) {
		if err := backend.RepairRepositoryRemotes(ctx, request); err != nil {
			return nil, err
		}
		return JSONResponse(http.StatusOK, nil), nil
	})
}

func sessionProjectSource(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	request, err := ExtractJSON[client.SessionProjectSourceRequest](r, false)
	if err != nil {
		return nil, err
	}
	recordRequestSession(ctx, request.SessionID)
	backend, err := dashboardBackend(state)
	if err != nil {
		return nil, err
	}
	return runTerminalRead(ctx, state, func(ctx context.Context) (core.ProjectSourceIdentity, error) {
		return backend.SessionProjectSource(ctx, request)
	})
}

func scanRecovery(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	request, err := ExtractJSON[client.ScanRecoveryRequest](r, false)
	if err != nil {
		return nil, err
	}
	backend, err := dashboardBackend(state)
	if err != nil {
		return nil, err
	}
	return runTerminalRead(ctx, state, func(ctx context.Context) (core.RecoveryScan, error) {
		scan, err := backend.ScanRecovery(ctx, request)
		return scan.In(requestLocalizer(ctx)), err
	})
}

func destroyRecovery(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	request, err := ExtractJSON[client.DestroyRecoveryRequest](r, false)
	if err != nil {
		return nil, err
	}
	recordRequestSession(ctx, request.SessionID)
	if err := controller.ValidateRecoveryDestroyConfirmation(request.SessionID, request.Confirmation); err != nil {
		return nil, ApiFailureFromError(ctx, err)
	}
	if state.upgradeGate.IsDraining() {
		return nil, ApiFailureHandoff()
	}
	backend, err := dashboardBackend(state)
	if err != nil {
		return nil, err
	}
	if err := backend.PrepareDestroyRecovery(ctx, request); err != nil {
		return nil, ApiFailureFromError(ctx, err)
	}
	admission, err := state.upgradeGate.EnterDestroyUnlessDraining(request.SessionID)
	if err != nil {
		return nil, ApiFailureHandoff()
	}
	outcome, err := runDetached(ctx, "destroy recovered environment", func(ctx context.Context) (core.RecoveryDestroyOutcome, error) {
		defer admission.Release()
		return backend.DestroyRecovery(ctx, request)
	})
	if err != nil {
		return nil, err
	}
	return JSONResponse(http.StatusOK, outcome), nil
}

func resumeRepositoryPreflight(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	request, err := ExtractJSON[client.ResumeRepositoryPreflightRequest](r, false)
	if err != nil {
		return nil, err
	}
	recordRequestSession(ctx, request.SessionID)
	backend, err := dashboardBackend(state)
	if err != nil {
		return nil, err
	}
	return runTerminalRead(ctx, state, func(ctx context.Context) (core.ResumeRepositorySourcePreflight, error) {
		return backend.ResumeRepositoryPreflight(ctx, request)
	})
}

func replaceResumeRepositoryOrigin(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	request, err := ExtractJSON[client.ReplaceResumeRepositoryOriginRequest](r, false)
	if err != nil {
		return nil, err
	}
	recordRequestSession(ctx, request.SessionID)
	backend, err := dashboardBackend(state)
	if err != nil {
		return nil, err
	}
	preflight, err := backend.ReplaceResumeRepositoryOrigin(ctx, request, state.shutdown)
	if err != nil {
		return nil, err
	}
	return JSONResponse(http.StatusOK, preflight), nil
}

func archiveSpacePreview(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	request, err := ExtractJSON[client.ArchiveSpacePreviewRequest](r, false)
	if err != nil {
		return nil, err
	}
	backend, err := dashboardBackend(state)
	if err != nil {
		return nil, err
	}
	return runTerminalRead(ctx, state, func(ctx context.Context) (core.ArchiveSpacePreview, error) {
		return backend.ArchiveSpacePreview(ctx, request)
	})
}
