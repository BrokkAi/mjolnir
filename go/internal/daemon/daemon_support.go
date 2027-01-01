// Port of mj-daemon/src/daemon/support.rs.

package daemon

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"iter"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/chat"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// takeUpgradeWork empties a lifecycle's admission slot and returns what it
// held (Rust's `Option::take`); the caller owns the returned work and must
// release it.
func takeUpgradeWork(slot *async.Mutex[*core.UpgradeWork]) *core.UpgradeWork {
	held := slot.Lock()
	defer slot.Unlock()
	work := *held
	*held = nil
	return work
}

// Publication is deliberately synchronous: I/O settles in the coordinators.
func publishBackgroundResults(state *RuntimeState, upgrades iter.Seq[WorkerUpgradeResult]) {
	for result := range upgrades {
		reportWorkerUpgrade(state, &result)
	}
}

// Log one finished worker upgrade, and tell the surfaces about the one that
// changed something. The coordinator has already logged a failure.
func reportWorkerUpgrade(state *RuntimeState, result *WorkerUpgradeResult) {
	sessionID := result.SessionID
	if result.Cancelled {
		slog.Debug("worker upgrade was preempted", "session_id", sessionID)
		return
	}
	if result.Outcome.Err != nil {
		return
	}
	switch outcome := result.Outcome.Value.(type) {
	case controller.WorkerUpgradeOutcomeUpgraded:
		slog.Info("replaced the session worker with the current build", "session_id", sessionID, "build", outcome.Build)
		snapshot := withOwner(state, func(owner *runtimeStateOwner) core.StateState { return owner.controller().State })
		name := sessionID
		if session := snapshot.Sessions.GetShared(sessionID); session != nil {
			name = chat.NewSessionNames(&snapshot).Name(session).FitDisambiguated(chat.NoticeNameCells, chat.TruncateSummary)
		}
		state.pushNoticef(sessionID, "Upgraded the worker for %s.", name)
	case controller.WorkerUpgradeOutcomeAlreadyCurrent:
		slog.Debug("session worker already runs the current build", "session_id", sessionID, "build", outcome.Build)
	case controller.WorkerUpgradeOutcomeDeferred:
		slog.Debug("worker upgrade deferred: the session or its live sync is working", "session_id", sessionID)
	}
}

type daemonStageReportingExecutor[E core.CommandExecutor] struct {
	inner       E
	state       *RuntimeState
	sessionID   string
	operationID *string
	// A parent Delete also reports cleanup warnings from its children.
	requestedSessionID string
}

// Rust: `DaemonStageReportingExecutor::new`.
func newDaemonStageReportingExecutor[E core.CommandExecutor](inner E, state *RuntimeState, sessionID string) daemonStageReportingExecutor[E] {
	var operationID *string
	withOwner(state, func(owner *runtimeStateOwner) struct{} {
		if active, ok := owner.lifecycle[sessionID]; ok {
			id := active.operationID
			operationID = &id
		}
		return struct{}{}
	})
	return daemonStageReportingExecutor[E]{inner: inner, state: state, sessionID: sessionID, operationID: operationID}
}

func (d *daemonStageReportingExecutor[E]) stagedStream(command *core.CommandSpec, run func(*core.CommandSpec) (core.CommandOutput, error)) (core.CommandOutput, error) {
	return d.staged(command, true, func() (core.CommandOutput, error) {
		if d.operationID == nil {
			return run(command)
		}
		operationID := *d.operationID
		streamID, ok := d.state.allocateLifecycleStreamID(d.sessionID, operationID)
		if !ok {
			return run(command)
		}
		state := d.state
		sessionID := d.sessionID
		purpose := command.Purpose
		defer state.endLifecycleStream(sessionID, operationID, streamID)
		observed := command.Observe(func(activity core.CommandActivity) {
			state.recordLifecycleCommandActivity(sessionID, operationID, streamID, purpose, activity)
		})
		return run(&observed)
	})
}

// Hold the command's lifecycle stage while `run` executes it, and log the
// outcome.
func (d *daemonStageReportingExecutor[E]) staged(command *core.CommandSpec, streaming bool, run func() (core.CommandOutput, error)) (core.CommandOutput, error) {
	if command.Stage != nil {
		guard := core.NewProvisionStageGuard(d, *command.Stage)
		defer guard.End()
	}
	started := time.Now()
	result, err := run()
	stage := "command"
	if command.Stage != nil {
		stage = command.Stage.Label()
	}
	level := slog.LevelDebug
	attrs := []any{"session_id", d.sessionID, "stage", stage, "purpose", command.Purpose,
		"duration_ms", time.Since(started).Milliseconds(), "succeeded", err == nil && result.Status == 0}
	if streaming {
		slog.Log(context.Background(), level, "session streaming command stage finished", attrs...)
	} else {
		slog.Log(context.Background(), level, "session command stage finished", attrs...)
	}
	return result, err
}

// Rust: `CommandExecutor::execute_to_file`.
func (d *daemonStageReportingExecutor[E]) ExecuteToFile(command *core.CommandSpec, output *os.File) (core.CommandOutput, error) {
	return d.stagedStream(command, func(command *core.CommandSpec) (core.CommandOutput, error) {
		return core.ExecuteCommandToFile(d.inner, command, output)
	})
}

// Rust: `CommandExecutor::pause_deadline`.
func (d *daemonStageReportingExecutor[E]) PauseDeadline() *core.DeadlinePause {
	return d.inner.PauseDeadline()
}

// Rust: `CommandExecutor::cancellation_requested_without_deadline`.
func (d *daemonStageReportingExecutor[E]) CancellationRequestedWithoutDeadline() bool {
	return d.inner.CancellationRequestedWithoutDeadline()
}

// Rust: `CommandExecutor::execute_cleanup`.
func (d *daemonStageReportingExecutor[E]) ExecuteCleanup(command *core.CommandSpec) (core.CommandOutput, error) {
	return d.staged(command, false, func() (core.CommandOutput, error) {
		return d.inner.ExecuteCleanup(command)
	})
}

// Rust: `CommandExecutor::execute_cleanup_with_timeout`.
func (d *daemonStageReportingExecutor[E]) ExecuteCleanupWithTimeout(command *core.CommandSpec, timeout time.Duration) (core.CommandOutput, error) {
	return d.staged(command, false, func() (core.CommandOutput, error) {
		return d.inner.ExecuteCleanupWithTimeout(command, timeout)
	})
}

// Rust: `CommandExecutor::execute`.
func (d *daemonStageReportingExecutor[E]) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	return d.staged(command, false, func() (core.CommandOutput, error) {
		return d.inner.Execute(command)
	})
}

// Rust: `CommandExecutor::execute_with_stdin`.
func (d *daemonStageReportingExecutor[E]) ExecuteWithStdin(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	return d.stagedStream(command, func(command *core.CommandSpec) (core.CommandOutput, error) {
		return d.inner.ExecuteWithStdin(command, input)
	})
}

// Rust: `CommandExecutor::execute_without_deadline`.
func (d *daemonStageReportingExecutor[E]) ExecuteWithoutDeadline(command *core.CommandSpec) (core.CommandOutput, error) {
	// Staging that precedes a timeout-bound command is still session work, so
	// it shows in the lifecycle stage and the log like any other command.
	return d.staged(command, false, func() (core.CommandOutput, error) {
		return d.inner.ExecuteWithoutDeadline(command)
	})
}

// Rust: `CommandExecutor::execute_with_stdin_without_deadline`.
func (d *daemonStageReportingExecutor[E]) ExecuteWithStdinWithoutDeadline(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	return d.stagedStream(command, func(command *core.CommandSpec) (core.CommandOutput, error) {
		return d.inner.ExecuteWithStdinWithoutDeadline(command, input)
	})
}

// Rust: `CommandExecutor::cancellation_requested`.
func (d *daemonStageReportingExecutor[E]) CancellationRequested() bool {
	return d.inner.CancellationRequested()
}

// Rust: `CommandExecutor::stage_started`.
func (d *daemonStageReportingExecutor[E]) StageStarted(stage core.ProvisionStage) {
	if d.operationID != nil {
		d.state.changeLifecycleStage(d.sessionID, *d.operationID, stage, true)
	}
}

// Rust: `CommandExecutor::stage_finished`.
func (d *daemonStageReportingExecutor[E]) StageFinished(stage core.ProvisionStage) {
	if d.operationID != nil {
		d.state.changeLifecycleStage(d.sessionID, *d.operationID, stage, false)
	}
}

// Commands stopped. Leave the durable record for the replacement daemon
// or the destroy taking over the session.
func (d *daemonStageReportingExecutor[E]) ShutdownInterrupted() bool {
	return withOwner(d.state, func(owner *runtimeStateOwner) bool {
		active, ok := owner.lifecycle[d.sessionID]
		return ok && d.operationID != nil && *d.operationID == active.operationID && active.control.commandsInterrupted()
	})
}

func (d *daemonStageReportingExecutor[E]) HoldsUpgradeAdmission() bool {
	return withOwner(d.state, func(owner *runtimeStateOwner) bool {
		active, ok := owner.lifecycle[d.sessionID]
		if !ok || d.operationID == nil || *d.operationID != active.operationID {
			return false
		}
		slot := active.upgradeWork.Lock()
		defer active.upgradeWork.Unlock()
		return *slot != nil
	})
}

// Rust: `CommandExecutor::begin_resumable_work`.
func (d *daemonStageReportingExecutor[E]) BeginResumableWork() error {
	return withOwner(d.state, func(owner *runtimeStateOwner) error {
		active, ok := owner.lifecycle[d.sessionID]
		if !ok {
			return errors.New("resumable lifecycle missing")
		}
		if d.operationID == nil || *d.operationID != active.operationID {
			return errors.New("resumable lifecycle changed")
		}
		takeUpgradeWork(active.upgradeWork).Release()
		return nil
	})
}

// Rust: `CommandExecutor::yield_admission_if_resumable`.
func (d *daemonStageReportingExecutor[E]) YieldAdmissionIfResumable() bool {
	return withOwner(d.state, func(owner *runtimeStateOwner) bool {
		active, ok := owner.lifecycle[d.sessionID]
		if !ok {
			return false
		}
		// A sub-agent close is replayed from its durable request by the next
		// daemon; other stops have no such record before they commit.
		if d.operationID == nil || *d.operationID != active.operationID || active.kind != lifecycleKindSuspend ||
			!owner.controller().State.Subagents.ContainsKey(d.sessionID) {
			return false
		}
		work := takeUpgradeWork(active.upgradeWork)
		if work == nil {
			return false
		}
		work.Release()
		return true
	})
}

// Rust: `CommandExecutor::end_resumable_work`.
func (d *daemonStageReportingExecutor[E]) EndResumableWork(label string) error {
	settlingCleanup := withOwner(d.state, func(owner *runtimeStateOwner) bool {
		active, ok := owner.lifecycle[d.sessionID]
		return ok && d.operationID != nil && *d.operationID == active.operationID &&
			(active.kind == lifecycleKindCleanup || active.kind == lifecycleKindArchiveStopped)
	})
	var admitted *core.UpgradeWork
	var admitErr error
	if settlingCleanup {
		// An accepted Destroy may already hold admission while it waits
		// for this cleanup or archive-owned cleanup. The short settlement
		// must be able to finish while that hold is draining.
		admitted, admitErr = core.UpgradeActivity(label)
	} else {
		// Workspace copies can wait for the drain to lapse or close.
		admitted, admitErr = core.UpgradeGate().EnterAfterDraining(label)
	}
	if admitErr != nil {
		withOwner(d.state, func(owner *runtimeStateOwner) struct{} {
			if active, ok := owner.lifecycle[d.sessionID]; ok && d.operationID != nil && *d.operationID == active.operationID {
				active.interruptForShutdown()
			}
			return struct{}{}
		})
		return admitErr
	}
	err := withOwner(d.state, func(owner *runtimeStateOwner) error {
		active, ok := owner.lifecycle[d.sessionID]
		if !ok {
			return errors.New("resumable lifecycle missing")
		}
		if d.operationID == nil || *d.operationID != active.operationID {
			return errors.New("resumable lifecycle changed")
		}
		slot := active.upgradeWork.Lock()
		defer active.upgradeWork.Unlock()
		// Replacing the held work drops it, as Rust's assignment does.
		if *slot != nil {
			(*slot).Release()
		}
		*slot = admitted
		return nil
	})
	if err != nil {
		// The work was never installed, so nothing else owns the admission.
		admitted.Release()
	}
	return err
}

// Rust: `CommandExecutor::stop_borrowed_workers_before_quiesce`.
func (d *daemonStageReportingExecutor[E]) StopBorrowedWorkersBeforeQuiesce(ctx context.Context) error {
	return d.state.stopBorrowedWorkers(ctx, d.sessionID)
}

// Rust: `CommandExecutor::reserve_move_destination`.
func (d *daemonStageReportingExecutor[E]) ReserveMoveDestination() string {
	if d.operationID == nil {
		return ""
	}
	return d.state.reserveMoveDestination(d.sessionID, *d.operationID)
}

// Rust: `CommandExecutor::notify_notice`.
func (d *daemonStageReportingExecutor[E]) NotifyNotice(notice l10n.Message) {
	if d.operationID != nil {
		d.state.setLifecycleNotice(d.sessionID, *d.operationID, notice)
	}
}

// Keep cleanup warnings after completion, but reject callbacks from an
// operation that has already finished or been replaced.
func (d *daemonStageReportingExecutor[E]) ReportSessionNotice(notice core.SessionNotice) {
	withOwner(d.state, func(owner *runtimeStateOwner) struct{} {
		if d.operationID != nil {
			active := owner.lifecycle[d.sessionID]
			if active == nil || active.operationID != *d.operationID || !active.isRunning() {
				return struct{}{}
			}
		}
		if notice.Public {
			for _, id := range d.cleanupNoticeSessions() {
				d.state.pushSurfaceNoticeWords(id, notice.Words, &notice.Words)
			}
		} else {
			d.state.pushNoticeMsg(d.sessionID, notice.Words)
		}
		return struct{}{}
	})
}

func (d *daemonStageReportingExecutor[E]) cleanupNoticeSessions() []string {
	if d.requestedSessionID != "" && d.requestedSessionID != d.sessionID {
		return []string{d.requestedSessionID, d.sessionID}
	}
	return []string{d.sessionID}
}

func epochSeconds() uint64 {
	now := time.Now().Unix()
	if now < 0 {
		return 0
	}
	return uint64(now)
}

// Rust notes: const generic N is the parameter n
func randomHex(n int) (string, error) {
	bytes := make([]byte, n)
	if _, err := rand.Read(bytes); err != nil {
		return "", fmt.Errorf("generate daemon secret: %v", err)
	}
	return hex.EncodeToString(bytes), nil
}

func writeMetadata(path string, metadata any) error {
	parent := filepath.Dir(path)
	if path == "" || parent == path {
		return errors.New("daemon metadata path has no parent")
	}
	if err := core.CreateOwnerOnlyDirectory(parent); err != nil {
		return fmt.Errorf("create daemon data directory %s: %w", parent, err)
	}
	body, err := core.SerdeJSONPretty(metadata)
	if err != nil {
		return err
	}
	// AtomicWrite replaces a record that a client is reading. A plain rename
	// is refused on Windows while any handle holds the destination.
	if err := core.AtomicWrite(path, body); err != nil {
		return fmt.Errorf("publish daemon metadata %s: %w", path, err)
	}
	return nil
}
