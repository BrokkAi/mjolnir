// Port of mj-daemon/src/daemon/machine.rs.

package daemon

import (
	"context"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/setup"
)

// Rust: `MachinesOperations::machine_preview_build_cache`.
func (r *RuntimeState) MachinePreviewBuildCache(ctx context.Context, request client.PreviewBuildCacheRequest) (client.BuildCacheAvailability, error) {
	panic("unported: mj-daemon/src/daemon/machine.rs RuntimeState::machine_preview_build_cache")
}

// Rust: `MachinesOperations::machine_install_mbx`.
func (r *RuntimeState) MachineInstallMbx(ctx context.Context, request client.InstallMbxRequest) (string, error) {
	panic("unported: mj-daemon/src/daemon/machine.rs RuntimeState::machine_install_mbx")
}

// Rust: `MachinesOperations::machine_validate_project_directory`.
func (r *RuntimeState) MachineValidateProjectDirectory(ctx context.Context, request client.ValidateProjectDirectoryRequest) (client.PreflightNew, error) {
	panic("unported: mj-daemon/src/daemon/machine.rs RuntimeState::machine_validate_project_directory")
}

// Rust: `MachinesOperations::machine_checkpoint_archive_sizes`.
func (r *RuntimeState) MachineCheckpointArchiveSizes(ctx context.Context, request client.CheckpointArchiveSizesRequest) (client.ArchiveSizes, error) {
	panic("unported: mj-daemon/src/daemon/machine.rs RuntimeState::machine_checkpoint_archive_sizes")
}

// Rust: `MachinesOperations::machine_test_target`.
func (r *RuntimeState) MachineTestTarget(ctx context.Context, request client.TestTargetRequest) error {
	panic("unported: mj-daemon/src/daemon/machine.rs RuntimeState::machine_test_target")
}

// Rust: `MachinesOperations::machine_profile_login_statuses`.
func (r *RuntimeState) MachineProfileLoginStatuses(ctx context.Context) (client.ProfileLoginStatuses, error) {
	panic("unported: mj-daemon/src/daemon/machine.rs RuntimeState::machine_profile_login_statuses")
}

// Rust: `MachinesOperations::machine_discover_setup`.
func (r *RuntimeState) MachineDiscoverSetup(ctx context.Context, request client.DiscoverSetupRequest) (client.SetupDetection, error) {
	panic("unported: mj-daemon/src/daemon/machine.rs RuntimeState::machine_discover_setup")
}

// Rust: `MachinesOperations::machine_check_project_directories`.
func (r *RuntimeState) MachineCheckProjectDirectories(ctx context.Context, request client.CheckProjectDirectoriesRequest) ([]struct {
	V0 string
	V1 bool
}, error) {
	panic("unported: mj-daemon/src/daemon/machine.rs RuntimeState::machine_check_project_directories")
}

// Rust: `MachinesOperations::machine_resolve_container_path`.
func (r *RuntimeState) MachineResolveContainerPath(ctx context.Context, request client.ResolveContainerPathRequest) (string, error) {
	panic("unported: mj-daemon/src/daemon/machine.rs RuntimeState::machine_resolve_container_path")
}

// Rust: `MachinesOperations::machine_resolve_setup_path`.
func (r *RuntimeState) MachineResolveSetupPath(ctx context.Context, request client.ResolveSetupPathRequest) (string, error) {
	panic("unported: mj-daemon/src/daemon/machine.rs RuntimeState::machine_resolve_setup_path")
}

// Rust: `MachinesOperations::machine_validate_mount_source`.
func (r *RuntimeState) MachineValidateMountSource(ctx context.Context, request client.ValidateMountSourceRequest) (client.MountValidation, error) {
	panic("unported: mj-daemon/src/daemon/machine.rs RuntimeState::machine_validate_mount_source")
}

// Rust: `MachinesOperations::machine_validate_session_mounts`.
func (r *RuntimeState) MachineValidateSessionMounts(ctx context.Context, request client.ValidateSessionMountsRequest) (client.SessionMountValidation, error) {
	panic("unported: mj-daemon/src/daemon/machine.rs RuntimeState::machine_validate_session_mounts")
}

func machineRuntimeProbe(probe setup.MachineProbe) client.MachineRuntimeProbe {
	panic("unported: mj-daemon/src/daemon/machine.rs machine_runtime_probe")
}
