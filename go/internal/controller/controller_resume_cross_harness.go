// Port of mj-controller/src/controller/resume.rs (the cross-harness handoff
// lanes and the Move keep directory).

// Provisioning and the cross-harness compaction run as two joined lanes; a
// source's native transcript is read while watching for cancellation.

package controller

import (
	"context"
	"io"
	"os"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/mjimport"
)

// Provisioning currently performs its target plan synchronously inside an
// async function. Run the network-bound cross-harness handoff on a joined
// side runtime so it can make progress during that plan without borrowing
// the mutable controller or leaving work behind on failure.
type crossHarnessProvisionExecutor[E core.CommandExecutor] struct {
	inner        E
	cancellation context.Context
}

// Rust: `CommandExecutor::execute_to_file`.
func (c *crossHarnessProvisionExecutor[E]) ExecuteToFile(command *core.CommandSpec, output *os.File) (core.CommandOutput, error) {
	panic("unported: mj-controller/src/controller/resume.rs CrossHarnessProvisionExecutor::execute_to_file")
}

// Rust: `CommandExecutor::pause_deadline`.
func (c *crossHarnessProvisionExecutor[E]) PauseDeadline() core.DeadlinePause {
	panic("unported: mj-controller/src/controller/resume.rs CrossHarnessProvisionExecutor::pause_deadline")
}

// Rust: `CommandExecutor::cancellation_requested_without_deadline`.
func (c *crossHarnessProvisionExecutor[E]) CancellationRequestedWithoutDeadline() bool {
	panic("unported: mj-controller/src/controller/resume.rs CrossHarnessProvisionExecutor::cancellation_requested_without_deadline")
}

// Rust: `CommandExecutor::execute`.
func (c *crossHarnessProvisionExecutor[E]) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	panic("unported: mj-controller/src/controller/resume.rs CrossHarnessProvisionExecutor::execute")
}

// Rust: `CommandExecutor::cancellation_requested`.
func (c *crossHarnessProvisionExecutor[E]) CancellationRequested() bool {
	panic("unported: mj-controller/src/controller/resume.rs CrossHarnessProvisionExecutor::cancellation_requested")
}

// Rust: `CommandExecutor::shutdown_interrupted`.
func (c *crossHarnessProvisionExecutor[E]) ShutdownInterrupted() bool {
	panic("unported: mj-controller/src/controller/resume.rs CrossHarnessProvisionExecutor::shutdown_interrupted")
}

// Rust: `CommandExecutor::stage_started`.
func (c *crossHarnessProvisionExecutor[E]) StageStarted(stage core.ProvisionStage) {
	panic("unported: mj-controller/src/controller/resume.rs CrossHarnessProvisionExecutor::stage_started")
}

// Rust: `CommandExecutor::stage_finished`.
func (c *crossHarnessProvisionExecutor[E]) StageFinished(stage core.ProvisionStage) {
	panic("unported: mj-controller/src/controller/resume.rs CrossHarnessProvisionExecutor::stage_finished")
}

// Rust: `CommandExecutor::notify_notice`.
func (c *crossHarnessProvisionExecutor[E]) NotifyNotice(notice string) {
	panic("unported: mj-controller/src/controller/resume.rs CrossHarnessProvisionExecutor::notify_notice")
}

// Rust: `CommandExecutor::execute_with_stdin`.
func (c *crossHarnessProvisionExecutor[E]) ExecuteWithStdin(command *core.CommandSpec, input *io.Reader) (core.CommandOutput, error) {
	panic("unported: mj-controller/src/controller/resume.rs CrossHarnessProvisionExecutor::execute_with_stdin")
}

// Rust: `CommandExecutor::execute_without_deadline`.
func (c *crossHarnessProvisionExecutor[E]) ExecuteWithoutDeadline(command *core.CommandSpec) (core.CommandOutput, error) {
	panic("unported: mj-controller/src/controller/resume.rs CrossHarnessProvisionExecutor::execute_without_deadline")
}

// Rust: `CommandExecutor::execute_with_stdin_without_deadline`.
func (c *crossHarnessProvisionExecutor[E]) ExecuteWithStdinWithoutDeadline(command *core.CommandSpec, input *io.Reader) (core.CommandOutput, error) {
	panic("unported: mj-controller/src/controller/resume.rs CrossHarnessProvisionExecutor::execute_with_stdin_without_deadline")
}

func provisionWithCrossHarnessHandoff(controller *Controller, sessionID string, executor core.CommandExecutor, githubToken *string, config *core.Config, snapshot *core.CanonicalSessionSnapshot, prior *mjimport.PriorCompaction, contextBytes int, moveManifest *core.ArchiveManifest) (string, error) {
	panic("unported: mj-controller/src/controller/resume.rs provision_with_cross_harness_handoff")
}

// Each joined OS thread must own the Tokio reactor used by provisioning and
// handoff I/O. A plain futures executor cannot drive Tokio sockets or timers.
func blockOnCrossHarnessLane[T any](name string, work func(ctx context.Context) (T, error)) (T, error) {
	panic("unported: mj-controller/src/controller/resume.rs block_on_cross_harness_lane")
}

// Run the two independent cross-harness lanes together, cancelling and
// joining the peer as soon as either lane fails. The lane order is stable so
// diagnostics do not depend on which worker happened to finish first.
func executeJoinedCrossHarnessWork[A any, B any](firstName string, first func(context.Context) (A, error), secondName string, second func(context.Context) (B, error)) (A, B, error) {
	panic("unported: mj-controller/src/controller/resume.rs execute_joined_cross_harness_work")
}

func nativePriorWhileCancellable(ctx context.Context, sessionID string, archive *verifiedResumeArchive, executor core.CommandExecutor) (mjimport.PriorCompaction, bool, error) {
	panic("unported: mj-controller/src/controller/resume.rs native_prior_while_cancellable")
}

// POSIX scripts that print a source session's native transcript, taking the
// harness home as `$1` and the native session ID as `$2`. They follow no
// symlink and print nothing when the transcript is absent.
const claudeTranscriptReadScript = "if [ -d \"$1/projects\" ] && [ ! -L \"$1/projects\" ]; then for d in \"$1\"/projects/*; do [ -d \"$d\" ] && [ ! -L \"$d\" ] && [ \"${d##*/}\" != subagents ] && f=\"$d/$2.jsonl\" && [ -f \"$f\" ] && [ ! -L \"$f\" ] && exec cat -- \"$f\"; done; fi; exit 0"

const antigravityTranscriptReadScript = "d=\"$1\"; for part in antigravity-cli brain \"$2\" .system_generated logs; do d=\"$d/$part\"; [ -d \"$d\" ] && [ ! -L \"$d\" ] || exit 0; done; f=\"$d/transcript_full.jsonl\"; [ -f \"$f\" ] && [ ! -L \"$f\" ] && exec cat -- \"$f\"; exit 0"

func nativePriorFromTargetWhileCancellable(ctx context.Context, sessionID string, sourceBackend *core.TargetsTargetLocator, sourceHarnessKind core.HarnessKind, nativeSessionID *string, snapshot *core.CanonicalSessionSnapshot, executor core.CommandExecutor) (mjimport.PriorCompaction, bool, error) {
	panic("unported: mj-controller/src/controller/resume.rs native_prior_from_target_while_cancellable")
}

// Cooperatively stop native parsing on cancellation and join its blocking
// task before releasing the source and lifecycle ownership.
func nativePriorSourceWhileCancellable(ctx context.Context, sessionID string, source mjimport.NativePriorSource, snapshot *core.CanonicalSessionSnapshot, executor core.CommandExecutor) (mjimport.PriorCompaction, bool, error) {
	panic("unported: mj-controller/src/controller/resume.rs native_prior_source_while_cancellable")
}

// Discover a utility model and compact the cross-harness handoff while still
// watching for cancellation. Discovery and compaction can both make several
// network requests, so a cancelled resume must not wait them out.
func utilityHandoffWhileCancellable(ctx context.Context, sessionID string, config *core.Config, snapshot *core.CanonicalSessionSnapshot, prior *mjimport.PriorCompaction, contextBytes int, executor core.CommandExecutor, cancellation context.Context) (string, error) {
	panic("unported: mj-controller/src/controller/resume.rs utility_handoff_while_cancellable")
}

func (c *Controller) moveSourceKeepDir(source *core.SessionRecord, backend *core.TargetsTargetLocator, executor core.CommandExecutor) (string, error) {
	panic("unported: mj-controller/src/controller/resume.rs Controller::move_source_keep_dir")
}

func resolveMoveKeepDir(executor core.CommandExecutor, backend *core.TargetsTargetLocator, sessionID string, cwd string) (string, error) {
	panic("unported: mj-controller/src/controller/resume.rs resolve_move_keep_dir")
}
