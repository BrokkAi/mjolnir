// Port of mj-server/src/server/api/terminal_operations/repositories.rs.

package server

import (
	"context"
	"net/http"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// RepositoriesOperations are the repository and recovery operations the
// daemon runs for the terminal.
type RepositoriesOperations interface {
	NewSessionRemoteRepairs(ctx context.Context, request client.NewSessionRemoteRepairsRequest) ([]core.LocalRemoteRepair, error)
	RepairRepositoryRemotes(ctx context.Context, request client.RepairRepositoryRemotesRequest) error
	SessionProjectSource(ctx context.Context, request client.SessionProjectSourceRequest) (core.ProjectSourceIdentity, error)
	ScanRecovery(ctx context.Context, request client.ScanRecoveryRequest) (core.RecoveryScan, error)
	DestroyRecovery(ctx context.Context, request client.DestroyRecoveryRequest) error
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
	panic("unported: mj-server/src/server/api/terminal_operations/repositories.rs new_session_remote_repairs")
}

func repairRepositoryRemotes(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/terminal_operations/repositories.rs repair_repository_remotes")
}

func sessionProjectSource(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/terminal_operations/repositories.rs session_project_source")
}

func scanRecovery(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/terminal_operations/repositories.rs scan_recovery")
}

func destroyRecovery(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/terminal_operations/repositories.rs destroy_recovery")
}

func resumeRepositoryPreflight(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/terminal_operations/repositories.rs resume_repository_preflight")
}

func replaceResumeRepositoryOrigin(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/terminal_operations/repositories.rs replace_resume_repository_origin")
}

func archiveSpacePreview(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/terminal_operations/repositories.rs archive_space_preview")
}
