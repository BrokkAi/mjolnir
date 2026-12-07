// Port of mj-daemon/src/daemon/terminal_repositories.rs.

package daemon

import (
	"context"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// Rust: `RepositoriesOperations::new_session_remote_repairs`.
func (r *RuntimeState) NewSessionRemoteRepairs(ctx context.Context, request client.NewSessionRemoteRepairsRequest) ([]core.LocalRemoteRepair, error) {
	panic("unported: mj-daemon/src/daemon/terminal_repositories.rs RuntimeState::new_session_remote_repairs")
}

// Rust: `RepositoriesOperations::repair_repository_remotes`.
func (r *RuntimeState) RepairRepositoryRemotes(ctx context.Context, request client.RepairRepositoryRemotesRequest) error {
	panic("unported: mj-daemon/src/daemon/terminal_repositories.rs RuntimeState::repair_repository_remotes")
}

// Rust: `RepositoriesOperations::session_project_source`.
func (r *RuntimeState) SessionProjectSource(ctx context.Context, request client.SessionProjectSourceRequest) (core.ProjectSourceIdentity, error) {
	panic("unported: mj-daemon/src/daemon/terminal_repositories.rs RuntimeState::session_project_source")
}

// Rust: `RepositoriesOperations::scan_recovery`.
func (r *RuntimeState) ScanRecovery(ctx context.Context, request client.ScanRecoveryRequest) (core.RecoveryScan, error) {
	panic("unported: mj-daemon/src/daemon/terminal_repositories.rs RuntimeState::scan_recovery")
}

// Rust: `RepositoriesOperations::destroy_recovery`.
func (r *RuntimeState) DestroyRecovery(ctx context.Context, request client.DestroyRecoveryRequest) error {
	panic("unported: mj-daemon/src/daemon/terminal_repositories.rs RuntimeState::destroy_recovery")
}

// Rust: `RepositoriesOperations::resume_repository_preflight`.
func (r *RuntimeState) ResumeRepositoryPreflight(ctx context.Context, request client.ResumeRepositoryPreflightRequest) (core.ResumeRepositorySourcePreflight, error) {
	panic("unported: mj-daemon/src/daemon/terminal_repositories.rs RuntimeState::resume_repository_preflight")
}

// Rust: `RepositoriesOperations::replace_resume_repository_origin`.
func (r *RuntimeState) ReplaceResumeRepositoryOrigin(ctx context.Context, request client.ReplaceResumeRepositoryOriginRequest, shutdown context.Context) (core.ResumeRepositorySourcePreflight, error) {
	panic("unported: mj-daemon/src/daemon/terminal_repositories.rs RuntimeState::replace_resume_repository_origin")
}

// Rust: `RepositoriesOperations::archive_space_preview`.
func (r *RuntimeState) ArchiveSpacePreview(ctx context.Context, request client.ArchiveSpacePreviewRequest) (core.ArchiveSpacePreview, error) {
	panic("unported: mj-daemon/src/daemon/terminal_repositories.rs RuntimeState::archive_space_preview")
}

func replaceResumeRepositoryOrigin(ctx context.Context, state *RuntimeState, request client.ReplaceResumeRepositoryOriginRequest, shutdown context.Context) (core.ResumeRepositorySourcePreflight, error) {
	panic("unported: mj-daemon/src/daemon/terminal_repositories.rs replace_resume_repository_origin")
}
