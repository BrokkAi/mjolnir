// Port of mj-controller/src/controller/test_support.rs.

// Fixtures shared by the controller submodule test suites.

package controller

import (
	"context"
	"io"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func WriteCheckpointGateArchive(directory string, sessionID string, eventFrontier uint64) core.CheckpointMetadata {
	panic("unported: mj-controller/src/controller/test_support.rs write_checkpoint_gate_archive")
}

// The same archive for a session whose harness is not Codex. Whether a resume
// keeps native continuity is decided by the archived harness kind, so a test
// about a same-harness move has to be able to name it. Its only callers are
// Unix-gated, so on Windows it would be dead code.
//
// With `native_history`, the archive also holds a conversation file of its
// native session where that harness keeps one, so a restore asks the harness
// to load the archived session. Without it, the archive is that of a session
// that never received a prompt.
// Rust: #[cfg(unix)]
func writeCheckpointGateArchiveForHarness(directory string, sessionID string, eventFrontier uint64, harnessKind core.HarnessKind, profileID string, nativeHistory bool) core.CheckpointMetadata {
	panic("unported: mj-controller/src/controller/test_support.rs write_checkpoint_gate_archive_for_harness")
}

// A raw session's archive with native harness state in it, which is what a
// conversion has to carry across unchanged.
func WriteCheckpointArchiveWithNativeState(directory string, sessionID string, eventFrontier uint64) core.CheckpointMetadata {
	panic("unported: mj-controller/src/controller/test_support.rs write_checkpoint_archive_with_native_state")
}

// Published Git part files for mirror selection and cleanup fixtures.
func MirrorGitParts(sessionID string, repositories []string) []checkpoint.ManifestFile {
	panic("unported: mj-controller/src/controller/test_support.rs mirror_git_parts")
}

func NetworkCheckpointRepository(sessionID string) checkpoint.RepositorySnapshot {
	panic("unported: mj-controller/src/controller/test_support.rs network_checkpoint_repository")
}

func WriteNetworkCheckpointArchive(directory string, sessionID string, eventFrontier uint64) core.CheckpointMetadata {
	panic("unported: mj-controller/src/controller/test_support.rs write_network_checkpoint_archive")
}

func writeCheckpointArchive(directory string, sessionID string, eventFrontier uint64, repositories []checkpoint.RepositorySnapshot, nativeArtifacts []core.NativeArtifact) core.CheckpointMetadata {
	panic("unported: mj-controller/src/controller/test_support.rs write_checkpoint_archive")
}

func WriteCheckpointArchiveInput(directory string, sessionID string, input checkpoint.ArchiveInput) core.CheckpointMetadata {
	panic("unported: mj-controller/src/controller/test_support.rs write_checkpoint_archive_input")
}

func CheckpointArchiveInput(sessionID string, eventFrontier uint64, repositories []checkpoint.RepositorySnapshot, nativeArtifacts []core.NativeArtifact) checkpoint.ArchiveInput {
	panic("unported: mj-controller/src/controller/test_support.rs checkpoint_archive_input")
}

// Config with one container target, one local bare target, and one SSH
// bare target, which is every shape `resume_compatibility` distinguishes.
func ResumeCompatibilityConfig() core.Config {
	panic("unported: mj-controller/src/controller/test_support.rs resume_compatibility_config")
}

func RawSessionOn(targetTemplateID string, directory string) core.SessionRecord {
	panic("unported: mj-controller/src/controller/test_support.rs raw_session_on")
}

func ManagedRawSession(target core.ManagedWorktreeTarget) core.SessionRecord {
	panic("unported: mj-controller/src/controller/test_support.rs managed_raw_session")
}

func SSHWorktreeTarget() core.ManagedWorktreeTarget {
	panic("unported: mj-controller/src/controller/test_support.rs ssh_worktree_target")
}

func CommittedRepository() string {
	panic("unported: mj-controller/src/controller/test_support.rs committed_repository")
}

// The network URL a fixture checkout records for its remote. Git reaches the
// bare repository on disk through `insteadOf`, so the code under test sees
// real network provenance without a network.
const FixtureFetchURL = "https://fetch.example.test/repo.git"

// A committed checkout whose `origin` is a bare repository on disk behind
// [`FIXTURE_FETCH_URL`], with `master` already pushed.
func CheckoutWithNetworkRemote() (string, string, string) {
	panic("unported: mj-controller/src/controller/test_support.rs checkout_with_network_remote")
}

// Give an existing checkout the pushed network remote a conversion requires.
func NetworkRemoteFor(checkout string) (string, string) {
	panic("unported: mj-controller/src/controller/test_support.rs network_remote_for")
}

// Rewrites the fixture's network URL for the steps that really contact a
// remote, the way `FixtureTransport` does in `network_git`.
type FixtureRemoteExecutor struct {
	remote string
}

// Rust: `CommandExecutor::pause_deadline`.
func (f *FixtureRemoteExecutor) PauseDeadline() core.DeadlinePause {
	panic("unported: mj-controller/src/controller/test_support.rs FixtureRemoteExecutor::pause_deadline")
}

// Rust: `CommandExecutor::cancellation_requested_without_deadline`.
func (f *FixtureRemoteExecutor) CancellationRequestedWithoutDeadline() bool {
	panic("unported: mj-controller/src/controller/test_support.rs FixtureRemoteExecutor::cancellation_requested_without_deadline")
}

// Rust: `CommandExecutor::execute_without_deadline`.
func (f *FixtureRemoteExecutor) ExecuteWithoutDeadline(command *core.CommandSpec) (core.CommandOutput, error) {
	panic("unported: mj-controller/src/controller/test_support.rs FixtureRemoteExecutor::execute_without_deadline")
}

// Rust: `CommandExecutor::execute_with_stdin_without_deadline`.
func (f *FixtureRemoteExecutor) ExecuteWithStdinWithoutDeadline(command *core.CommandSpec, input *io.Reader) (core.CommandOutput, error) {
	panic("unported: mj-controller/src/controller/test_support.rs FixtureRemoteExecutor::execute_with_stdin_without_deadline")
}

// Rust: `CommandExecutor::execute`.
func (f *FixtureRemoteExecutor) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	panic("unported: mj-controller/src/controller/test_support.rs FixtureRemoteExecutor::execute")
}

// A managed raw session whose worktree really exists in `repository`.
func ManagedWorktreeSession(repository string, sessionID string) core.SessionRecord {
	panic("unported: mj-controller/src/controller/test_support.rs managed_worktree_session")
}

// A managed raw session on an isolated clone of `repository`, created the
// way a session's clone is, so its `origin` is the one `repository` has.
// Rust: #[cfg(unix)]
func ManagedCloneSession(repository string, sessionID string) core.SessionRecord {
	panic("unported: mj-controller/src/controller/test_support.rs managed_clone_session")
}

func managedCheckoutSession(repository string, sessionID string, kind core.ManagedCheckoutKind) core.SessionRecord {
	panic("unported: mj-controller/src/controller/test_support.rs managed_checkout_session")
}

// An executor that fails the test if anything runs a command through it.
//
// `reason` names the step that was supposed to avoid running anything, so a
// failure says which expectation broke as well as which command ran.
type RefusingExecutor struct {
	Value string
}

// Rust: `CommandExecutor::pause_deadline`.
func (r *RefusingExecutor) PauseDeadline() core.DeadlinePause {
	panic("unported: mj-controller/src/controller/test_support.rs RefusingExecutor::pause_deadline")
}

// Rust: `CommandExecutor::cancellation_requested_without_deadline`.
func (r *RefusingExecutor) CancellationRequestedWithoutDeadline() bool {
	panic("unported: mj-controller/src/controller/test_support.rs RefusingExecutor::cancellation_requested_without_deadline")
}

// Rust: `CommandExecutor::execute_without_deadline`.
func (r *RefusingExecutor) ExecuteWithoutDeadline(command *core.CommandSpec) (core.CommandOutput, error) {
	panic("unported: mj-controller/src/controller/test_support.rs RefusingExecutor::execute_without_deadline")
}

// Rust: `CommandExecutor::execute_with_stdin_without_deadline`.
func (r *RefusingExecutor) ExecuteWithStdinWithoutDeadline(command *core.CommandSpec, input *io.Reader) (core.CommandOutput, error) {
	panic("unported: mj-controller/src/controller/test_support.rs RefusingExecutor::execute_with_stdin_without_deadline")
}

// Rust: `CommandExecutor::execute`.
func (r *RefusingExecutor) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	panic("unported: mj-controller/src/controller/test_support.rs RefusingExecutor::execute")
}

// Start a real checkpoint-only worker, hold its dispatch, then simulate a crash.
// Rust: #[cfg(unix)]
func SeedDeadWorkerMoveHold(ctx context.Context, controller *Controller, admission *core.SessionAdmission, operation *core.MoveOperation, executor core.CommandExecutor) error {
	panic("unported: mj-controller/src/controller/test_support.rs seed_dead_worker_move_hold")
}
