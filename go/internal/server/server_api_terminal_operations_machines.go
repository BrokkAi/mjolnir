// Port of mj-server/src/server/api/terminal_operations/machines.rs.

package server

import (
	"context"
	"net/http"

	"github.com/BrokkAi/mjolnir/go/internal/client"
)

// MachinesOperations are the machine and target checks the daemon runs for the
// terminal.
type MachinesOperations interface {
	MachinePreviewBuildCache(ctx context.Context, request client.PreviewBuildCacheRequest) (client.BuildCacheAvailability, error)
	MachineInstallMbx(ctx context.Context, request client.InstallMbxRequest) (string, error)
	MachineValidateProjectDirectory(ctx context.Context, request client.ValidateProjectDirectoryRequest) (client.PreflightNew, error)
	MachineCheckpointArchiveSizes(ctx context.Context, request client.CheckpointArchiveSizesRequest) (client.ArchiveSizes, error)
	MachineTestTarget(ctx context.Context, request client.TestTargetRequest) error
	MachineProfileLoginStatuses(ctx context.Context) (client.ProfileLoginStatuses, error)
	MachineDiscoverSetup(ctx context.Context, request client.DiscoverSetupRequest) (client.SetupDetection, error)
	// MachineCheckProjectDirectories answers (path, exists) pairs.
	MachineCheckProjectDirectories(ctx context.Context, request client.CheckProjectDirectoriesRequest) ([]client.DaemonPair[string, bool], error)
	MachineResolveContainerPath(ctx context.Context, request client.ResolveContainerPathRequest) (string, error)
	MachineResolveSetupPath(ctx context.Context, request client.ResolveSetupPathRequest) (string, error)
	MachineValidateMountSource(ctx context.Context, request client.ValidateMountSourceRequest) (client.MountValidation, error)
	MachineValidateSessionMounts(ctx context.Context, request client.ValidateSessionMountsRequest) (client.SessionMountValidation, error)
}

// machinesRoutes is the machines route table.
//
// The routes, exactly as Rust's `Router` declares them (path => METHOD handler [layers]);
// the Go handler is the camelCase of the Rust name (a handler renamed to avoid a collision says so in its doc):
//
//	/machines/build-cache/preview => POST preview_build_cache
//	/machines/build-cache/install => POST install_mbx
//	/projects/directory/validate => POST validate_project_directory
//	/archives/sizes => POST checkpoint_archive_sizes
//	/machines/targets/test => POST test_target
//	/profiles/login-statuses => POST profile_login_statuses
//	/setup/discover => POST discover_setup
//	/projects/directories/check => POST check_project_directories
//	/machines/container-path/resolve => POST resolve_container_path
//	/setup/path/resolve => POST resolve_setup_path
//	/mounts/source/validate => POST validate_mount_source
//	/mounts/session/validate => POST validate_session_mounts
func machinesRoutes() *Router {
	return NewRouter().
		Route(http.MethodPost, "/machines/build-cache/preview", previewBuildCache).
		Route(http.MethodPost, "/machines/build-cache/install", installMbx).
		Route(http.MethodPost, "/projects/directory/validate", validateProjectDirectory).
		Route(http.MethodPost, "/archives/sizes", checkpointArchiveSizes).
		Route(http.MethodPost, "/machines/targets/test", testTarget).
		Route(http.MethodPost, "/profiles/login-statuses", profileLoginStatuses).
		Route(http.MethodPost, "/setup/discover", discoverSetup).
		Route(http.MethodPost, "/projects/directories/check", checkProjectDirectories).
		Route(http.MethodPost, "/machines/container-path/resolve", resolveContainerPath).
		Route(http.MethodPost, "/setup/path/resolve", resolveSetupPath).
		Route(http.MethodPost, "/mounts/source/validate", validateMountSource).
		Route(http.MethodPost, "/mounts/session/validate", validateSessionMounts)
}

// Each handler is `Json<Request>` in, `Json<Reply>` out; the Rust names are the
// operation names without the `machine_` prefix.

func previewBuildCache(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/terminal_operations/machines.rs preview_build_cache")
}

func installMbx(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/terminal_operations/machines.rs install_mbx")
}

func validateProjectDirectory(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/terminal_operations/machines.rs validate_project_directory")
}

func checkpointArchiveSizes(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/terminal_operations/machines.rs checkpoint_archive_sizes")
}

func testTarget(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/terminal_operations/machines.rs test_target")
}

// profileLoginStatuses takes no body.
func profileLoginStatuses(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/terminal_operations/machines.rs profile_login_statuses")
}

func discoverSetup(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/terminal_operations/machines.rs discover_setup")
}

func checkProjectDirectories(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/terminal_operations/machines.rs check_project_directories")
}

func resolveContainerPath(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/terminal_operations/machines.rs resolve_container_path")
}

func resolveSetupPath(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/terminal_operations/machines.rs resolve_setup_path")
}

func validateMountSource(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/terminal_operations/machines.rs validate_mount_source")
}

func validateSessionMounts(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/terminal_operations/machines.rs validate_session_mounts")
}
