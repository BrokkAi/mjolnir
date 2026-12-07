// Port of mj-daemon/src/daemon/terminal_setup.rs.

package daemon

import (
	"context"
	"io"
	"os"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// Rust: `SetupOperations::set_quota_preferred`.
func (r *RuntimeState) SetQuotaPreferred(ctx context.Context, request client.SetQuotaPreferredRequest) error {
	panic("unported: mj-daemon/src/daemon/terminal_setup.rs RuntimeState::set_quota_preferred")
}

// Rust: `SetupOperations::config`.
func (r *RuntimeState) Config(ctx context.Context) (core.Config, error) {
	panic("unported: mj-daemon/src/daemon/terminal_setup.rs RuntimeState::config")
}

// Rust: `SetupOperations::first_run_setup_due`.
func (r *RuntimeState) FirstRunSetupDue(ctx context.Context) (bool, error) {
	panic("unported: mj-daemon/src/daemon/terminal_setup.rs RuntimeState::first_run_setup_due")
}

// Rust: `SetupOperations::run_first_run_setup`.
func (r *RuntimeState) RunFirstRunSetup(ctx context.Context, request client.RunFirstRunSetupRequest, shutdown context.Context) (client.FirstRunSetupReport, bool, error) {
	panic("unported: mj-daemon/src/daemon/terminal_setup.rs RuntimeState::run_first_run_setup")
}

// Rust: `SetupOperations::run_doctor`.
func (r *RuntimeState) RunDoctor(ctx context.Context) ([]string, error) {
	panic("unported: mj-daemon/src/daemon/terminal_setup.rs RuntimeState::run_doctor")
}

// Rust: `SetupOperations::save_setup`.
func (r *RuntimeState) SaveSetup(ctx context.Context, request client.SaveSetupRequest) (core.Config, error) {
	panic("unported: mj-daemon/src/daemon/terminal_setup.rs RuntimeState::save_setup")
}

// Rust: `SetupOperations::api_credential`.
func (r *RuntimeState) APICredential(ctx context.Context) (string, error) {
	panic("unported: mj-daemon/src/daemon/terminal_setup.rs RuntimeState::api_credential")
}

// Rust: `SetupOperations::web_access`.
func (r *RuntimeState) WebAccess(ctx context.Context) (client.WebViewerAccess, error) {
	panic("unported: mj-daemon/src/daemon/terminal_setup.rs RuntimeState::web_access")
}

// Rust: `SetupOperations::recover_web_viewer`.
func (r *RuntimeState) RecoverWebViewer(ctx context.Context, request client.RecoverWebViewerRequest) error {
	panic("unported: mj-daemon/src/daemon/terminal_setup.rs RuntimeState::recover_web_viewer")
}

// Rust: `SetupOperations::inspect_web_listener`.
func (r *RuntimeState) InspectWebListener(ctx context.Context) ([]client.WebListenerProcess, error) {
	panic("unported: mj-daemon/src/daemon/terminal_setup.rs RuntimeState::inspect_web_listener")
}

// Rust: `SetupOperations::save_spinner_style`.
func (r *RuntimeState) SaveSpinnerStyle(ctx context.Context, request client.SaveSpinnerStyleRequest) error {
	panic("unported: mj-daemon/src/daemon/terminal_setup.rs RuntimeState::save_spinner_style")
}

// Rust: `SetupOperations::check_availability`.
func (r *RuntimeState) CheckAvailability(ctx context.Context) error {
	panic("unported: mj-daemon/src/daemon/terminal_setup.rs RuntimeState::check_availability")
}

// Rust: `SetupOperations::host_capacity`.
func (r *RuntimeState) HostCapacity(ctx context.Context) ([]core.HostCapacityRow, error) {
	panic("unported: mj-daemon/src/daemon/terminal_setup.rs RuntimeState::host_capacity")
}

// Rust: `SetupOperations::refresh_capacity`.
func (r *RuntimeState) RefreshCapacity(ctx context.Context) error {
	panic("unported: mj-daemon/src/daemon/terminal_setup.rs RuntimeState::refresh_capacity")
}

// Rust: `SetupOperations::refresh_quota`.
func (r *RuntimeState) RefreshQuota(ctx context.Context) error {
	panic("unported: mj-daemon/src/daemon/terminal_setup.rs RuntimeState::refresh_quota")
}

// Rust: `SetupOperations::probe_quota_profiles`.
func (r *RuntimeState) ProbeQuotaProfiles(ctx context.Context, request client.ProbeQuotaProfilesRequest) error {
	panic("unported: mj-daemon/src/daemon/terminal_setup.rs RuntimeState::probe_quota_profiles")
}

// Rust: `SetupOperations::subagent_options`.
func (r *RuntimeState) SubagentOptions(ctx context.Context, request client.SubagentOptionsRequest) (core.SubagentOptions, error) {
	panic("unported: mj-daemon/src/daemon/terminal_setup.rs RuntimeState::subagent_options")
}

// Rust: `SetupOperations::warm_profile_capabilities`.
func (r *RuntimeState) WarmProfileCapabilities(ctx context.Context, request client.WarmProfileCapabilitiesRequest) error {
	panic("unported: mj-daemon/src/daemon/terminal_setup.rs RuntimeState::warm_profile_capabilities")
}

// Rust: `SetupOperations::rename_profile`.
func (r *RuntimeState) RenameProfile(ctx context.Context, request client.RenameProfileRequest) error {
	panic("unported: mj-daemon/src/daemon/terminal_setup.rs RuntimeState::rename_profile")
}

// Rust: `SetupOperations::rename_target`.
func (r *RuntimeState) RenameTarget(ctx context.Context, request client.RenameTargetRequest) error {
	panic("unported: mj-daemon/src/daemon/terminal_setup.rs RuntimeState::rename_target")
}

func runFirstRunSetup(ctx context.Context, state *RuntimeState, projectDirectory *string, shutdown context.Context) (client.FirstRunSetupReport, bool, error) {
	panic("unported: mj-daemon/src/daemon/terminal_setup.rs run_first_run_setup")
}

// Preserve the prerequisite timeout for each command while sharing the
// HTTP request's cancellation across the whole discovery pass.
type prerequisiteExecutor struct {
	value *core.CancellableProcessExecutor
}

func (p *prerequisiteExecutor) withProbeTimeout(command *core.CommandSpec, run func(*core.CancellableProcessExecutor) (core.CommandOutput, error)) (core.CommandOutput, error) {
	panic("unported: mj-daemon/src/daemon/terminal_setup.rs PrerequisiteExecutor::with_probe_timeout")
}

// Rust: `CommandExecutor::execute_to_file`.
func (p *prerequisiteExecutor) ExecuteToFile(command *core.CommandSpec, output *os.File) (core.CommandOutput, error) {
	panic("unported: mj-daemon/src/daemon/terminal_setup.rs PrerequisiteExecutor::execute_to_file")
}

// Rust: `CommandExecutor::pause_deadline`.
func (p *prerequisiteExecutor) PauseDeadline() core.DeadlinePause {
	panic("unported: mj-daemon/src/daemon/terminal_setup.rs PrerequisiteExecutor::pause_deadline")
}

// Rust: `CommandExecutor::execute_without_deadline`.
func (p *prerequisiteExecutor) ExecuteWithoutDeadline(command *core.CommandSpec) (core.CommandOutput, error) {
	panic("unported: mj-daemon/src/daemon/terminal_setup.rs PrerequisiteExecutor::execute_without_deadline")
}

// Rust: `CommandExecutor::execute_with_stdin_without_deadline`.
func (p *prerequisiteExecutor) ExecuteWithStdinWithoutDeadline(command *core.CommandSpec, input *io.Reader) (core.CommandOutput, error) {
	panic("unported: mj-daemon/src/daemon/terminal_setup.rs PrerequisiteExecutor::execute_with_stdin_without_deadline")
}

// Rust: `CommandExecutor::cancellation_requested_without_deadline`.
func (p *prerequisiteExecutor) CancellationRequestedWithoutDeadline() bool {
	panic("unported: mj-daemon/src/daemon/terminal_setup.rs PrerequisiteExecutor::cancellation_requested_without_deadline")
}

// Rust: `CommandExecutor::execute`.
func (p *prerequisiteExecutor) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	panic("unported: mj-daemon/src/daemon/terminal_setup.rs PrerequisiteExecutor::execute")
}

// Rust: `CommandExecutor::cancellation_requested`.
func (p *prerequisiteExecutor) CancellationRequested() bool {
	panic("unported: mj-daemon/src/daemon/terminal_setup.rs PrerequisiteExecutor::cancellation_requested")
}
