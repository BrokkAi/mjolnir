// Port of mj-session-runtime/src/session_manager/recovery.rs.

package sessionruntime

import (
	"context"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
)

// WorkerConnectNeedsRestart reports whether a relay failure means the
// transport to the worker is gone, so restarting that worker is the only
// recovery left.
//
// Every failure that proves it is marked with RelayTransportDead where it is
// produced, and this decision unwraps for that marker (errors.As). Message
// text is never read: a reworded diagnostic must not be able to disable
// auto-restart.
func WorkerConnectNeedsRestart(err error) bool {
	panic("unported: mj-session-runtime/src/session_manager/recovery.rs worker_connect_needs_restart")
}

func WorkerConnectAllowsLiveRestart(err error) bool {
	panic("unported: mj-session-runtime/src/session_manager/recovery.rs worker_connect_allows_live_restart")
}

// WorkerRecoveryOutcomeKind names how a worker recovery attempt ended.
type WorkerRecoveryOutcomeKind int

const (
	WorkerRecoveryOutcomeKindAlive WorkerRecoveryOutcomeKind = iota
	WorkerRecoveryOutcomeKindStarting
	WorkerRecoveryOutcomeKindTargetMissing
	WorkerRecoveryOutcomeKindSuppressed
	WorkerRecoveryOutcomeKindAdmissionRefused
	WorkerRecoveryOutcomeKindWorkspaceMissing
	WorkerRecoveryOutcomeKindStorageFull
	WorkerRecoveryOutcomeKindHarnessStartupFailed
	WorkerRecoveryOutcomeKindRestartedDead
	WorkerRecoveryOutcomeKindRestartedUnresponsive
)

// WorkerRecoveryOutcome is how a worker recovery attempt ended. It is one
// struct with a kind field: only AdmissionRefused, WorkspaceMissing and
// StorageFull carry data (the matching fields).
type WorkerRecoveryOutcome struct {
	Kind WorkerRecoveryOutcomeKind
	// AdmissionRefused is the gate's refusal of the AdmissionRefused kind
	// (Rust's recovery_gate::Refusal, which the actor reads the cause and the
	// holders of).
	AdmissionRefused *core.RecoveryRefusal
	// WorkspaceMissing is the missing directory of the WorkspaceMissing kind.
	WorkspaceMissing string
	// Host is the host of the StorageFull kind. The target's disk is full.
	// Nothing was restarted: a restart writes to the target, and a worker
	// started there would stop again at once.
	Host string
	// Problem is the sentence of the StorageFull kind.
	Problem string
}

// deadWorkerStartupFailure reads the exit record before restarting would
// replace it. A full-disk exit updates the storage owner; an ACP startup
// failure ends recovery.
func deadWorkerStartupFailure(plan *sessiontypes.WorkerRecoveryPlan, sessionID *string, executor core.CommandExecutor) (*core.WorkerHarnessStartupFailure, error) {
	panic("unported: mj-session-runtime/src/session_manager/recovery.rs dead_worker_startup_failure")
}

func planWorkspace(plan *sessiontypes.WorkerRecoveryPlan) (string, bool) {
	panic("unported: mj-session-runtime/src/session_manager/recovery.rs plan_workspace")
}

// restartStorageProblem is the host and sentence while a filesystem a restart
// of plan's worker writes to is full. Recovery and the actor's storage wait
// both ask this.
func restartStorageProblem(plan *sessiontypes.WorkerRecoveryPlan, sessionID string) (host string, problem string, ok bool) {
	panic("unported: mj-session-runtime/src/session_manager/recovery.rs restart_storage_problem")
}

func storageForbidsRestart(plan *sessiontypes.WorkerRecoveryPlan, sessionID *string) (WorkerRecoveryOutcome, bool) {
	panic("unported: mj-session-runtime/src/session_manager/recovery.rs storage_forbids_restart")
}

func RefreshWorkerBinaryIfStale(executor core.CommandExecutor, refresh sessiontypes.WorkerBinaryRefresh) error {
	panic("unported: mj-session-runtime/src/session_manager/recovery.rs refresh_worker_binary_if_stale")
}

func RefreshWorkerLaunchIfStale(executor core.CommandExecutor, plan *sessiontypes.WorkerLaunchRefreshPlan) error {
	panic("unported: mj-session-runtime/src/session_manager/recovery.rs refresh_worker_launch_if_stale")
}

func RecoverWorkerForSession(ctx context.Context, gate *core.RecoveryGate, plan sessiontypes.WorkerRecoveryPlan, restartUnresponsive bool, sessionID *string) (WorkerRecoveryOutcome, error) {
	panic("unported: mj-session-runtime/src/session_manager/recovery.rs recover_worker_for_session")
}

func RecoverWorkerAdmitted(plan sessiontypes.WorkerRecoveryPlan, restartUnresponsive bool, sessionID *string, admission *core.SessionAdmission, executor core.CommandExecutor) (WorkerRecoveryOutcome, error) {
	panic("unported: mj-session-runtime/src/session_manager/recovery.rs recover_worker_admitted")
}

func recoverWorkerWithAdmission(plan sessiontypes.WorkerRecoveryPlan, restartUnresponsive bool, sessionID *string, admission *core.SessionAdmission, executor core.CommandExecutor) (WorkerRecoveryOutcome, error) {
	panic("unported: mj-session-runtime/src/session_manager/recovery.rs recover_worker_with_admission")
}

// restartOwnedWorker: preparation runs without daemon admission. Only the
// bounded process swap holds admission; its durable intent protects journal
// replay after handoff.
func restartOwnedWorker(plan *sessiontypes.WorkerRecoveryPlan, sessionID *string, executor core.CommandExecutor, provedDead bool) error {
	panic("unported: mj-session-runtime/src/session_manager/recovery.rs restart_owned_worker")
}

func RecoverWorkerControlled(plan sessiontypes.WorkerRecoveryPlan, restartUnresponsive bool, sessionID *string, executor core.CommandExecutor) (WorkerRecoveryOutcome, error) {
	panic("unported: mj-session-runtime/src/session_manager/recovery.rs recover_worker_controlled")
}
