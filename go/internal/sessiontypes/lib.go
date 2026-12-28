// Port of mj-session-types/src/lib.rs.

// Package sessiontypes holds types that more than one part of the daemon
// side names, kept apart from all of them: the plan the session runtime
// follows to recover a worker, which worker staging fills in, and the
// failure a harness reports while it prepares.
//
// Staging builds these plans and the session runtime executes them. With the
// types in either one, the other would have to depend on it; here both
// depend only on this package. Put a type here when two packages that should
// not depend on each other both need it, and keep behaviour out: a plan is
// data.
//
// Rust's `enable_test_fixtures_on_startup!` (under `cfg(test)`) is the init
// function in lib_test.go.
package sessiontypes

import (
	"fmt"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

type RelaySessionTarget struct {
	SessionID string
	Spec      core.CommandSpec
	// WorkerRecovery proves the exact worker is absent before restarting it
	// in place. Direct relay clients omit recovery; controller-managed
	// sessions self-heal without turning a shared transport outage into
	// destructive restarts.
	WorkerRecovery *WorkerRecoveryPlan
	ProjectMemory  *ProjectMemorySyncTarget
}

// SameActorIdentity reports whether other keeps the live session actor: the
// same session, command, project memory and recovery source target. Other
// recovery plan changes are applied to the running actor in place.
func (t *RelaySessionTarget) SameActorIdentity(other *RelaySessionTarget) bool {
	return t.SessionID == other.SessionID &&
		t.Spec.Equal(other.Spec) &&
		projectMemorySyncTargetEqual(t.ProjectMemory, other.ProjectMemory) &&
		core.ValueEqual(recoverySourceTarget(t.WorkerRecovery), recoverySourceTarget(other.WorkerRecovery))
}

// recoverySourceTarget is the plan's source target, nil without a plan
// (Rust's `worker_recovery.as_ref().map(|plan| &plan.source_target)`).
func recoverySourceTarget(plan *WorkerRecoveryPlan) *core.TargetLocator {
	if plan == nil {
		return nil
	}
	return &plan.SourceTarget
}

type ProjectMemorySyncTarget struct {
	CanonicalRoot string
	Relay         core.CommandSpec
}

// projectMemorySyncTargetEqual is Option<ProjectMemorySyncTarget>'s derived
// PartialEq.
func projectMemorySyncTargetEqual(left, right *ProjectMemorySyncTarget) bool {
	if left == nil || right == nil {
		return left == right
	}
	return core.PathEqual(left.CanonicalRoot, right.CanonicalRoot) && left.Relay.Equal(right.Relay)
}

// WorkerWorkspace is the working directory a bare-target worker must be able
// to enter before it can serve a relay handshake. Container availability is
// checked separately by the target recovery plan; bare targets have no
// runtime object to inspect.
type WorkerWorkspace struct {
	Target    core.ManagedWorktreeTarget
	Directory string
}

type WorkerRecoveryPlan struct {
	// SourceTarget is the durable target identity when this plan was built.
	// A stale actor must never recover a resource after the session moves or
	// starts destruction.
	SourceTarget core.TargetLocator
	Target       *core.TargetRecoveryPlan
	Workspace    *WorkerWorkspace
	// Storage is what a restart of the worker writes to, as the capacity
	// poller and the dashboard see it (core.StateState.SessionStorage).
	// Recovery waits while one of them is full. A borrower's workspace is its
	// environment owner's checkout; a working directory outside it is not
	// listed yet (#3142).
	Storage core.SessionStoragePaths
	// LivenessProbe runs the control worker, so it installs it first.
	LivenessProbe targets.WorkerControlPlan

	// ExitRecord reads the previous exit record; remote Windows uses its probe.
	ExitRecord *targets.WorkerExitRecordRead
	// ReadExitFromRoot builds the reader after selecting the root layout.
	ReadExitFromRoot    bool
	WindowsProbeLocator *core.TargetsTargetLocator
	WindowsProbeRoot    string

	// BinaryRefresh refreshes a stale installed worker before restarting it.
	// The digest is computed inside the recovery task so hashing a large
	// binary never blocks a controller UI loop. Nil is Rust's None.
	BinaryRefresh WorkerBinaryRefresh
	// LaunchRefresh keeps the worker executable and its launch schema
	// paired. Configuration bytes travel through redacted stdin only when
	// their digest is stale.
	LaunchRefresh *WorkerLaunchRefreshPlan
	// LaunchLocator and LaunchRoot identify the target fence for recovery.
	LaunchLocator core.TargetsTargetLocator
	LaunchRoot    string
	Restart       targets.WorkerControlPlan
}

// WorkerBinaryRefresh is how recovery refreshes a stale installed worker
// binary before restarting.
//
// A caller with a known source can supply a prepared copy plan. Controller
// target planning always defers resolution: selecting the right
// architecture, downloading and hashing binaries belong in the background
// recovery task.
//
// Variants: WorkerBinaryRefreshPrepared, WorkerBinaryRefreshDeferred.
//
//sumtype:decl
type WorkerBinaryRefresh interface {
	isWorkerBinaryRefresh()
}

// WorkerBinaryRefreshPrepared is Rust's `WorkerBinaryRefresh::Prepared`.
type WorkerBinaryRefreshPrepared struct {
	Plan WorkerBinaryRefreshPlan
}

// WorkerBinaryRefreshDeferred is Rust's `WorkerBinaryRefresh::Deferred`.
type WorkerBinaryRefreshDeferred struct {
	Refresh DeferredWorkerBinaryRefresh
}

func (WorkerBinaryRefreshPrepared) isWorkerBinaryRefresh() {}
func (WorkerBinaryRefreshDeferred) isWorkerBinaryRefresh() {}

type WorkerBinaryRefreshPlan struct {
	Source          string
	InstalledDigest core.CommandSpec
	Replace         core.CommandPlan
}

// DeferredWorkerBinaryRefresh is a worker refresh resolved at recovery
// time: select the worker binary for the target's own architecture, compare
// it to the installed one, and copy only when they differ.
type DeferredWorkerBinaryRefresh struct {
	Locator         core.TargetsTargetLocator
	SessionID       string
	InstalledDigest core.CommandSpec
}

type WorkerLaunchRefreshPlan struct {
	Settings []byte
}

// HarnessPreparationFailure is a harness that could not be prepared for a
// session: the step that failed and what it reported.
//
// Rust's field `error` is ErrorText: Go forbids a field named like the
// Error method.
type HarnessPreparationFailure struct {
	Step      string
	ErrorText string
}

func (f HarnessPreparationFailure) Error() string {
	return fmt.Sprintf("harness preparation failed at %s: %s", f.Step, f.ErrorText)
}

// LifecycleFailureReason is trusted public guidance attached at the failing
// lifecycle boundary. Never derive it from an error chain, which can contain
// credentials and host paths.
type LifecycleFailureReason int

const (
	LifecycleFailureReasonWorkerContact LifecycleFailureReason = iota
	LifecycleFailureReasonSuspendPending
	LifecycleFailureReasonCheckpoint
	LifecycleFailureReasonRestartCheckpoint
	LifecycleFailureReasonCleanup
	LifecycleFailureReasonRetainedMoveSource
	LifecycleFailureReasonUnsealedMoveSource
	LifecycleFailureReasonHarnessUnavailable
)

// Words is the reason as a sentence for the person, in pieces.
func (r LifecycleFailureReason) Words() l10n.Message {
	switch r {
	case LifecycleFailureReasonWorkerContact:
		return l10n.Msg("Mjolnir could not contact the worker. Resume the session to repair its runtime, then try again.")
	case LifecycleFailureReasonSuspendPending:
		return l10n.Msg("Mjolnir could not finish observing the accepted work. Try again to continue.")
	case LifecycleFailureReasonCheckpoint:
		return l10n.Msg("The recovery checkpoint could not be saved; the existing environment was kept. Try again.")
	case LifecycleFailureReasonRestartCheckpoint:
		return l10n.Msg("Environment kept; Restart could not save its recovery checkpoint. Retry Restart.")
	case LifecycleFailureReasonCleanup:
		return l10n.Msg("Mjolnir could not finish removing the session's target. Try again to finish cleanup; retained environments and recovery data were kept.")
	case LifecycleFailureReasonRetainedMoveSource:
		return l10n.Msg("The stop interrupted Move before the destination was ready; the source workspace was kept. Resume the session to repair its runtime, then try again.")
	case LifecycleFailureReasonUnsealedMoveSource:
		return l10n.Msg("Mjolnir could not establish a sealed Move checkpoint. %s Existing environments and recovery data were kept.", UnsealedMoveSourceRemedy())
	case LifecycleFailureReasonHarnessUnavailable:
		return l10n.Msg("Mjolnir could not save the session without its harness, which failed to open; the environment was kept. Resume the session to retry its harness, or destroy it.")
	}
	return l10n.Msg("%s", fmt.Sprintf("LifecycleFailureReason(%d)", int(r)))
}

// These reasons named Suspension before #2874. Their keys stay in the
// catalogs so stored words keep their translations.
var _ = []l10n.Message{
	l10n.Msg("Resume the session with `mj resume` using its current profile and target, then try again, or run `mj destroy --session <id>` to discard the session."),
	l10n.Msg("Suspension could not contact the worker. Resume the session to repair its runtime, then retry suspension."),
	l10n.Msg("Suspension could not finish observing the accepted work. Retry Suspend to continue."),
	l10n.Msg("Suspension could not finish removing its target. Retry suspension to finish cleanup; retained environments and recovery data were kept."),
	l10n.Msg("Suspension interrupted Move before the destination was ready; the source workspace was kept. Resume the session to repair its runtime, then retry suspension."),
	l10n.Msg("Suspension could not establish a sealed Move checkpoint. %s Existing environments and recovery data were kept.", ""),
	l10n.Msg("Suspension could not save the session without its harness, which failed to open; the environment was kept. Resume the session to retry its harness, or destroy it."),
}

// String is the reason in English: what a log and an error chain read.
func (r LifecycleFailureReason) String() string { return r.Words().English() } //l10n:ignore the English of Words, for logs and error chains

func (r LifecycleFailureReason) Error() string { return r.String() }

// UnsealedMoveSourceRemedy is how to proceed after
// LifecycleFailureReasonUnsealedMoveSource, for the refusal and for the
// suspend preflight that predicts it.
func UnsealedMoveSourceRemedy() l10n.Message {
	return l10n.Msg("Resume the session with `%s` using its current profile and target, then try again, or run `%s` to discard the session.",
		core.MjCommand("resume"), core.MjCommand("destroy --session <id>"))
}

type RegisterSubagentRequest struct {
	// Placement is a tentative local quota reservation. Only the writer of
	// a new registration commits it. The caller releases it on return.
	Placement core.ReviewReservationCommit `json:"-"`

	ReplacesOracle      string            `json:"replaces_oracle,omitempty"`
	ExpectedHarness     *core.HarnessKind `json:"expected_harness,omitempty"`
	SpawnWorktree       *core.SpawnWorktree
	NoGithubCredentials bool
	Kind                core.SubagentKind
	Orchestrator        bool
	ReviewerLaunch      *core.ReviewerLaunchConfig
	ParentSessionID     string
	TaskName            string
	ProfileID           string
	Model               *string
	Effort              *string
	FastMode            bool
	// WorkingDirectory: empty means the parent's working directory. An
	// absolute path is used as-is; a relative path is resolved against the
	// parent's working directory. The path is interpreted on the parent's
	// target and must exist there; no other restriction applies.
	WorkingDirectory string
	InitialPrompt    string
	RequestKey       string
	// ReportRoot is the absolute directory on the parent's target that holds
	// its children's report directories, prepared by the controller. Nil
	// registers a child without one.
	ReportRoot *string
	// Category is the canonical task category stored on the accounting row:
	// `primary`, `straightforward`, `subtle`, `oracle`, `reviewer`, or
	// `brief_writer`.
	Category string
}
