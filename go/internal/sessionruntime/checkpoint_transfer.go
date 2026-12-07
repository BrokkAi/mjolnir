// Port of mj-session-runtime/src/checkpoint_transfer.rs.

// Controller-side checkpoint transport and verified teardown gates.

package sessionruntime

import (
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// ExportStdinCommand exports by streaming the spec to the worker's standard
// input.
//
// Every wrapper this builds keeps the target's stdin attached: the container
// engines are invoked with `exec -i` and `ssh` forwards stdin by default.
//
// The spec crosses SSH gzipped. The decompression runs in the SSH shell, so it
// works with any worker version.
func ExportStdinCommand(locator *core.TargetsTargetLocator, sessionID string) (core.CommandSpec, error) {
	panic("unported: mj-session-runtime/src/checkpoint_transfer.rs export_stdin_command")
}

func SuspendPreflightStdinCommand(locator *core.TargetsTargetLocator, sessionID string) (core.CommandSpec, error) {
	panic("unported: mj-session-runtime/src/checkpoint_transfer.rs suspend_preflight_stdin_command")
}

func SuspendPreflightStdinCommandWithBinary(locator *core.TargetsTargetLocator, sessionID string, binaryName string) (core.CommandSpec, error) {
	panic("unported: mj-session-runtime/src/checkpoint_transfer.rs suspend_preflight_stdin_command_with_binary")
}

func ResolveSuspendBlockersStdinCommand(locator *core.TargetsTargetLocator, sessionID string) (core.CommandSpec, error) {
	panic("unported: mj-session-runtime/src/checkpoint_transfer.rs resolve_suspend_blockers_stdin_command")
}

func ResolveSuspendBlockersStdinCommandWithBinary(locator *core.TargetsTargetLocator, sessionID string, binaryName string) (core.CommandSpec, error) {
	panic("unported: mj-session-runtime/src/checkpoint_transfer.rs resolve_suspend_blockers_stdin_command_with_binary")
}

func CaptureStdinCommand(locator *core.TargetsTargetLocator, sessionID string) (core.CommandSpec, error) {
	panic("unported: mj-session-runtime/src/checkpoint_transfer.rs capture_stdin_command")
}

// PackStdinCommand packs a captured checkpoint by streaming
// `CheckpointPackSpec` (which carries `canonical_session`) over stdin, gzipped
// across SSH.
func PackStdinCommand(locator *core.TargetsTargetLocator, sessionID string) (core.CommandSpec, error) {
	panic("unported: mj-session-runtime/src/checkpoint_transfer.rs pack_stdin_command")
}

func checkpointStdinCommand(locator *core.TargetsTargetLocator, sessionID string, subcommand string, purpose string) (core.CommandSpec, error) {
	panic("unported: mj-session-runtime/src/checkpoint_transfer.rs checkpoint_stdin_command")
}

func ExportCommand(locator *core.TargetsTargetLocator, sessionID string, specPath string) (core.CommandSpec, error) {
	panic("unported: mj-session-runtime/src/checkpoint_transfer.rs export_command")
}

// RestoreStdinCommand restores by streaming the spec to the worker's standard
// input, gzipped over SSH. The worker must be this controller's build: an older
// `restore-checkpoint` would read `-` as a file name.
func RestoreStdinCommand(locator *core.TargetsTargetLocator, sessionID string) (core.CommandSpec, error) {
	panic("unported: mj-session-runtime/src/checkpoint_transfer.rs restore_stdin_command")
}

type CheckpointTransfer struct {
	Locator                     *core.TargetsTargetLocator
	SessionID                   string
	OperationID                 string
	RemoteArchive               string
	Destination                 string
	ExpectedSHA256              string
	ExpectedEventFrontier       uint64
	ExpectedEventFrontierDigest string
}

// VerifiedCheckpoint is unforgeable outside this package: proof that a
// controller-local archive has the exact digest reported by the target after
// its atomic install. Its fields are unexported; only a transfer makes one.
type VerifiedCheckpoint struct {
	sessionID           string
	archivePath         string
	sha256              string
	eventFrontier       uint64
	eventFrontierDigest string
}

func (v *VerifiedCheckpoint) ArchivePath() string { return v.archivePath }

func (v *VerifiedCheckpoint) SHA256() string { return v.sha256 }

func (v *VerifiedCheckpoint) EventFrontier() uint64 { return v.eventFrontier }

func (v *VerifiedCheckpoint) EventFrontierDigest() string { return v.eventFrontierDigest }

func (v *VerifiedCheckpoint) TeardownAllowed() bool { return true }

// RetainedHostStaging is a host staging archive on an SSH container host that
// was downloaded and verified but not yet removed. The caller owns its removal
// (see CleanupHostStaging) or promotes it in place.
type RetainedHostStaging struct {
	// StagingPath is the home-relative path of the staged archive on the SSH
	// host.
	StagingPath string
	// RemoteHome is the host's `$HOME`, reported by the staging command
	// itself, when it reported one.
	RemoteHome *string
}

// HostStagingNotRemoved is error context marking that the retained host
// staging file may still exist because its removal failed. An error without it
// means the file is gone or was never created.
type HostStagingNotRemoved struct{}

func (HostStagingNotRemoved) Error() string {
	panic("unported: mj-session-runtime/src/checkpoint_transfer.rs HostStagingNotRemoved::fmt")
}

// HostStagingMayRemain is whether the failed
// CheckpointTransfer.ExecuteRetainingHostStaging left its host staging file in
// place.
func HostStagingMayRemain(err error) bool {
	panic("unported: mj-session-runtime/src/checkpoint_transfer.rs host_staging_may_remain")
}

const remoteHomeMarker = "MJ_REMOTE_HOME="

func (t *CheckpointTransfer) Execute(executor core.CommandExecutor) (VerifiedCheckpoint, error) {
	panic("unported: mj-session-runtime/src/checkpoint_transfer.rs CheckpointTransfer::execute")
}

// HostStagingPath is the host staging path this transfer uses, when its
// target is a container or host-bare worker behind SSH. ok is false when it
// has none.
func (t *CheckpointTransfer) HostStagingPath() (path string, ok bool, err error) {
	panic("unported: mj-session-runtime/src/checkpoint_transfer.rs CheckpointTransfer::host_staging_path")
}

// ExecuteRetainingHostStaging is Execute, except that an SSH target's host
// staging archive is kept after verification so the caller can promote it
// without uploading it again. The caller must remove it with
// CleanupHostStaging or consume it. A failure removes the staging file itself;
// HostStagingMayRemain reports when that failed. staging is nil when there is
// none.
func (t *CheckpointTransfer) ExecuteRetainingHostStaging(executor core.CommandExecutor) (VerifiedCheckpoint, *RetainedHostStaging, error) {
	panic("unported: mj-session-runtime/src/checkpoint_transfer.rs CheckpointTransfer::execute_retaining_host_staging")
}

func (t *CheckpointTransfer) run(executor core.CommandExecutor, retainHostStaging bool) (VerifiedCheckpoint, *RetainedHostStaging, error) {
	panic("unported: mj-session-runtime/src/checkpoint_transfer.rs CheckpointTransfer::run")
}

func (t *CheckpointTransfer) CleanupPlan(gate *VerifiedCheckpoint) (core.CommandPlan, error) {
	panic("unported: mj-session-runtime/src/checkpoint_transfer.rs CheckpointTransfer::cleanup_plan")
}

// CleanupHostStaging removes the host-side staging copy of an SSH transfer.
// Other targets have none, so this does nothing for them.
//
// Containers need a host-side copy, and host-bare targets need an ASCII path
// that SCP can address safely. The copy is disposable; the target archive
// remains gated by CheckpointTransfer.CleanupPlan until the local copy is
// verified.
func CleanupHostStaging(locator *core.TargetsTargetLocator, staging string, executor core.CommandExecutor) error {
	panic("unported: mj-session-runtime/src/checkpoint_transfer.rs cleanup_host_staging")
}

// abandonHostStaging removes retained host staging after err, reporting a
// removal failure both in the message and through HostStagingMayRemain.
func abandonHostStaging(locator *core.TargetsTargetLocator, staging string, executor core.CommandExecutor, err error) error {
	panic("unported: mj-session-runtime/src/checkpoint_transfer.rs abandon_host_staging")
}

// parseRemoteHome is the `$HOME` the staging command printed, if it printed an
// absolute one.
func parseRemoteHome(stdout []byte) (string, bool) {
	panic("unported: mj-session-runtime/src/checkpoint_transfer.rs parse_remote_home")
}

func TransferPlan(locator *core.TargetsTargetLocator, sessionID string, remoteArchive string, localTemporary string, staging string) (core.CommandPlan, error) {
	panic("unported: mj-session-runtime/src/checkpoint_transfer.rs transfer_plan")
}

func cleanupPlan(locator *core.TargetsTargetLocator, sessionID string, remote string) (core.CommandPlan, error) {
	panic("unported: mj-session-runtime/src/checkpoint_transfer.rs cleanup_plan")
}

func remoteStagingPath(sessionID string, operationID string) (string, error) {
	panic("unported: mj-session-runtime/src/checkpoint_transfer.rs remote_staging_path")
}

func validateCheckpointPath(locator *core.TargetsTargetLocator, path string) error {
	panic("unported: mj-session-runtime/src/checkpoint_transfer.rs validate_checkpoint_path")
}

func validateRemotePath(path string) error {
	panic("unported: mj-session-runtime/src/checkpoint_transfer.rs validate_remote_path")
}
