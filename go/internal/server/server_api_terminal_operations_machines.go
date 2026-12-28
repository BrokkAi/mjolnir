// Port of mj-server/src/server/api/terminal_operations/machines.rs.

package server

import (
	"context"
	"net/http"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// MachinesOperations are the machine and target checks the daemon runs for the
// terminal.
type MachinesOperations interface {
	MachinePreviewBuildCache(ctx context.Context, request client.PreviewBuildCacheRequest) (client.BuildCacheAvailability, error)
	MachineInstallMbx(ctx context.Context, request client.InstallMbxRequest) (string, error)
	MachineValidateProjectDirectory(ctx context.Context, request client.ValidateProjectDirectoryRequest) (client.PreflightNew, error)
	MachineCheckpointArchiveSizes(ctx context.Context, request client.CheckpointArchiveSizesRequest) (client.ArchiveSizes, error)
	// MachineTestTarget answers the target's warnings, which the route words
	// in the request's language.
	MachineTestTarget(ctx context.Context, request client.TestTargetRequest) ([]l10n.Message, error)
	MachineProfileLoginStatuses(ctx context.Context) (client.ProfileLoginStatuses, error)
	MachineDiscoverSetup(ctx context.Context, request client.DiscoverSetupRequest) (client.SetupDetection, error)
	// MachineCheckProjectDirectories answers (path, exists) pairs.
	MachineCheckProjectDirectories(ctx context.Context, request client.CheckProjectDirectoriesRequest) ([]wiretypes.DaemonPair[string, bool], error)
	MachineResolveContainerPath(ctx context.Context, request client.ResolveContainerPathRequest) (string, error)
	MachineResolveSetupPath(ctx context.Context, request client.ResolveSetupPathRequest) (string, error)
	MachineValidateMountSource(ctx context.Context, request client.ValidateMountSourceRequest) (client.MountValidation, error)
	MachineValidateSessionMounts(ctx context.Context, request client.ValidateSessionMountsRequest) (*wiretypes.DaemonPair[string, l10n.Message], error)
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
	request, err := ExtractJSON[client.PreviewBuildCacheRequest](r, false)
	if err != nil {
		return nil, err
	}
	backend, err := dashboardBackend(state)
	if err != nil {
		return nil, err
	}
	return runTerminalRead(ctx, state, func(ctx context.Context) (client.BuildCacheAvailability, error) {
		return backend.MachinePreviewBuildCache(ctx, request)
	})
}

func installMbx(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	request, err := ExtractJSON[client.InstallMbxRequest](r, false)
	if err != nil {
		return nil, err
	}
	backend, err := dashboardBackend(state)
	if err != nil {
		return nil, err
	}
	return runTerminalRead(ctx, state, func(ctx context.Context) (string, error) {
		return backend.MachineInstallMbx(ctx, request)
	})
}

func validateProjectDirectory(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	request, err := ExtractJSON[client.ValidateProjectDirectoryRequest](r, false)
	if err != nil {
		return nil, err
	}
	backend, err := dashboardBackend(state)
	if err != nil {
		return nil, err
	}
	localizer := requestLocalizer(ctx)
	return runTerminalRead(ctx, state, func(ctx context.Context) (client.PreflightNew, error) {
		preflight, err := backend.MachineValidateProjectDirectory(ctx, request)
		return preflight.In(localizer), err
	})
}

func checkpointArchiveSizes(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	request, err := ExtractJSON[client.CheckpointArchiveSizesRequest](r, false)
	if err != nil {
		return nil, err
	}
	backend, err := dashboardBackend(state)
	if err != nil {
		return nil, err
	}
	return runTerminalRead(ctx, state, func(ctx context.Context) (client.ArchiveSizes, error) {
		return backend.MachineCheckpointArchiveSizes(ctx, request)
	})
}

func testTarget(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	request, err := ExtractJSON[client.TestTargetRequest](r, false)
	if err != nil {
		return nil, err
	}
	backend, err := dashboardBackend(state)
	if err != nil {
		return nil, err
	}
	localizer := requestLocalizer(ctx)
	return runTerminalRead(ctx, state, func(ctx context.Context) (client.TargetTestResult, error) {
		warnings, err := backend.MachineTestTarget(ctx, request)
		var result client.TargetTestResult
		for _, warning := range warnings {
			result.Warnings = append(result.Warnings, warning.In(localizer))
		}
		return result, err
	})
}

// profileLoginStatuses takes no body.
func profileLoginStatuses(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	backend, err := dashboardBackend(state)
	if err != nil {
		return nil, err
	}
	return runTerminalRead(ctx, state, backend.MachineProfileLoginStatuses)
}

func discoverSetup(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	request, err := ExtractJSON[client.DiscoverSetupRequest](r, false)
	if err != nil {
		return nil, err
	}
	backend, err := dashboardBackend(state)
	if err != nil {
		return nil, err
	}
	return runTerminalRead(ctx, state, func(ctx context.Context) (client.SetupDetection, error) {
		return backend.MachineDiscoverSetup(ctx, request)
	})
}

func checkProjectDirectories(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	request, err := ExtractJSON[client.CheckProjectDirectoriesRequest](r, false)
	if err != nil {
		return nil, err
	}
	backend, err := dashboardBackend(state)
	if err != nil {
		return nil, err
	}
	return runTerminalRead(ctx, state, func(ctx context.Context) ([]wiretypes.DaemonPair[string, bool], error) {
		return backend.MachineCheckProjectDirectories(ctx, request)
	})
}

func resolveContainerPath(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	request, err := ExtractJSON[client.ResolveContainerPathRequest](r, false)
	if err != nil {
		return nil, err
	}
	backend, err := dashboardBackend(state)
	if err != nil {
		return nil, err
	}
	return runTerminalRead(ctx, state, func(ctx context.Context) (string, error) {
		return backend.MachineResolveContainerPath(ctx, request)
	})
}

func resolveSetupPath(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	request, err := ExtractJSON[client.ResolveSetupPathRequest](r, false)
	if err != nil {
		return nil, err
	}
	backend, err := dashboardBackend(state)
	if err != nil {
		return nil, err
	}
	return runTerminalRead(ctx, state, func(ctx context.Context) (string, error) {
		return backend.MachineResolveSetupPath(ctx, request)
	})
}

func validateMountSource(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	request, err := ExtractJSON[client.ValidateMountSourceRequest](r, false)
	if err != nil {
		return nil, err
	}
	backend, err := dashboardBackend(state)
	if err != nil {
		return nil, err
	}
	return runTerminalRead(ctx, state, func(ctx context.Context) (client.MountValidation, error) {
		return backend.MachineValidateMountSource(ctx, request)
	})
}

func validateSessionMounts(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	request, err := ExtractJSON[client.ValidateSessionMountsRequest](r, false)
	if err != nil {
		return nil, err
	}
	backend, err := dashboardBackend(state)
	if err != nil {
		return nil, err
	}
	return runTerminalRead(ctx, state, func(ctx context.Context) (client.SessionMountValidation, error) {
		failure, err := backend.MachineValidateSessionMounts(ctx, request)
		if err != nil || failure == nil {
			return nil, err
		}
		return &wiretypes.DaemonPair[string, string]{First: failure.First, Second: failure.Second.In(requestLocalizer(ctx))}, nil
	})
}
