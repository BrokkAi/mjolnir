// Port of mj-core/src/state/worker_restart_machine.rs.
//
// Decisions for durable worker replacement. Effects and ownership stay with
// callers.

package core

import "fmt"

type WorkerRestartMachinePhase int

const (
	WorkerRestartMachinePhasePrepared WorkerRestartMachinePhase = iota
	WorkerRestartMachinePhaseSwapping
	WorkerRestartMachinePhaseAwaitingReadiness
)

// Transition is the pair of intent phases a transition into this phase moves
// between.
func (p WorkerRestartMachinePhase) Transition() (string, string) {
	switch p {
	case WorkerRestartMachinePhasePrepared:
		return "prepared", "prepared"
	case WorkerRestartMachinePhaseSwapping:
		return "prepared", "swapping"
	case WorkerRestartMachinePhaseAwaitingReadiness:
		return "swapping", "awaiting_readiness"
	}
	panic(fmt.Sprintf("unclassified worker restart phase %d", p))
}

// SnapshotReadiness is the readiness facts shared by live replacement and
// reconnect observation.
func SnapshotReadiness(operational *RelayOperationalState) (ready, failed bool) {
	failed = operational.HarnessPreparationFailed()
	ready = operational.NativeSessionIsReady() ||
		operational.CheckpointOnly ||
		operational.Execution == RelayExecutionStateClosed
	return ready, failed
}

// WorkerRestartNativeReady requires a usable native session to complete a
// parked Move. Preparation failure takes precedence over a ready snapshot.
func WorkerRestartNativeReady(operational *RelayOperationalState) bool {
	return operational != nil && !operational.HarnessPreparationFailed() && operational.NativeSessionIsReady()
}

// WorkerRestartMachineIsObservable: a snapshot can settle an intent only on
// its target and after boot resolves.
func WorkerRestartMachineIsObservable(targetMatches, ready, failed bool) bool {
	return targetMatches && (ready || failed)
}

// WorkerRestartMachineStep: the caller adopts the worker identity before
// performing ActivateIntent. phase and observed are nil when absent.
func WorkerRestartMachineStep(
	targetMatches, ready, failed bool,
	phase *WorkerRestartMachinePhase,
	desired string,
	observed *string,
) WorkerRestartMachineEffect {
	if !WorkerRestartMachineIsObservable(targetMatches, ready, failed) {
		return WorkerRestartMachineEffectWait
	} else if !failed &&
		!(phase != nil && *phase == WorkerRestartMachinePhasePrepared) &&
		(desired == "" || (observed != nil && *observed == desired)) {
		return WorkerRestartMachineEffectActivateIntent
	}
	return WorkerRestartMachineEffectRetireIntent
}

// NativeSessionAccepted reports whether the native session a replacement
// opened is the one it replaces, or the unused one it superseded.
func NativeSessionAccepted(previous, opened string, replacedUnused *string) bool {
	return opened == previous || (replacedUnused != nil && *replacedUnused == previous)
}

// WorkerRestartMachineEffectKind is the variant of a WorkerRestartMachineEffect.
type WorkerRestartMachineEffectKind int

const (
	WorkerRestartMachineEffectKindRefuse WorkerRestartMachineEffectKind = iota
	WorkerRestartMachineEffectKindWriteIntent
	WorkerRestartMachineEffectKindProbeDeadAndSettle
	WorkerRestartMachineEffectKindAdvancePhase
	WorkerRestartMachineEffectKindStopWorker
	WorkerRestartMachineEffectKindStartWorker
	WorkerRestartMachineEffectKindActivateIntent
	WorkerRestartMachineEffectKindRetireIntent
	WorkerRestartMachineEffectKindWait
)

// WorkerRestartMachineEffect is a protocol effect, performed by the caller
// after the ownership check. Phase is meaningful for AdvancePhase only and
// zero for every other kind, so effects compare as Rust's derived equality
// does.
type WorkerRestartMachineEffect struct {
	Kind  WorkerRestartMachineEffectKind
	Phase WorkerRestartMachinePhase
}

var (
	WorkerRestartMachineEffectRefuse             = WorkerRestartMachineEffect{Kind: WorkerRestartMachineEffectKindRefuse}
	WorkerRestartMachineEffectWriteIntent        = WorkerRestartMachineEffect{Kind: WorkerRestartMachineEffectKindWriteIntent}
	WorkerRestartMachineEffectProbeDeadAndSettle = WorkerRestartMachineEffect{Kind: WorkerRestartMachineEffectKindProbeDeadAndSettle}
	WorkerRestartMachineEffectStopWorker         = WorkerRestartMachineEffect{Kind: WorkerRestartMachineEffectKindStopWorker}
	WorkerRestartMachineEffectStartWorker        = WorkerRestartMachineEffect{Kind: WorkerRestartMachineEffectKindStartWorker}
	WorkerRestartMachineEffectActivateIntent     = WorkerRestartMachineEffect{Kind: WorkerRestartMachineEffectKindActivateIntent}
	WorkerRestartMachineEffectRetireIntent       = WorkerRestartMachineEffect{Kind: WorkerRestartMachineEffectKindRetireIntent}
	WorkerRestartMachineEffectWait               = WorkerRestartMachineEffect{Kind: WorkerRestartMachineEffectKindWait}
)

// WorkerRestartMachineEffectAdvancePhase is Effect::AdvancePhase(phase).
func WorkerRestartMachineEffectAdvancePhase(phase WorkerRestartMachinePhase) WorkerRestartMachineEffect {
	return WorkerRestartMachineEffect{Kind: WorkerRestartMachineEffectKindAdvancePhase, Phase: phase}
}

// WorkerRestartMachineAdmission: a new intent must not replace a Move or an
// already-owned worker boot.
func WorkerRestartMachineAdmission(moveOwnsSource, existingIntent bool) WorkerRestartMachineEffect {
	if moveOwnsSource || existingIntent {
		return WorkerRestartMachineEffectRefuse
	}
	return WorkerRestartMachineEffectWriteIntent
}

// WorkerRestartMachineLaunch decides the next durable launch action from the
// current intent image. The controller may probe an already launched boot;
// the launch helper itself refuses to launch the same operation twice. phase
// is nil when there is no intent.
func WorkerRestartMachineLaunch(phase *WorkerRestartMachinePhase, sameOperation, probeSameLaunched bool) WorkerRestartMachineEffect {
	switch {
	case phase == nil:
		return WorkerRestartMachineEffectWriteIntent
	case !sameOperation:
		return WorkerRestartMachineEffectProbeDeadAndSettle
	case *phase == WorkerRestartMachinePhasePrepared:
		return WorkerRestartMachineEffectAdvancePhase(WorkerRestartMachinePhaseSwapping)
	case *phase == WorkerRestartMachinePhaseSwapping:
		return WorkerRestartMachineEffectStartWorker
	case probeSameLaunched:
		return WorkerRestartMachineEffectProbeDeadAndSettle
	}
	return WorkerRestartMachineEffectRefuse
}

// WorkerRestartMachineBeforeStartWorker fences the detached launch before it
// can leave a live worker behind.
func WorkerRestartMachineBeforeStartWorker() WorkerRestartMachineEffect {
	return WorkerRestartMachineEffectAdvancePhase(WorkerRestartMachinePhaseAwaitingReadiness)
}

// WorkerRestartMachinePreStop: a failed preparation cannot authorize stopping
// the incumbent.
func WorkerRestartMachinePreStop(prepared bool) WorkerRestartMachineEffect {
	if prepared {
		return WorkerRestartMachineEffectStopWorker
	}
	return WorkerRestartMachineEffectRetireIntent
}

// WorkerRestartMachineRecovery: recovery acts on a live pending boot only
// after it has been proved dead.
type WorkerRestartMachineRecovery int

const (
	WorkerRestartMachineRecoveryStarting WorkerRestartMachineRecovery = iota
	WorkerRestartMachineRecoveryAlive
	WorkerRestartMachineRecoveryRestartUnresponsive
	WorkerRestartMachineRecoveryDead
	WorkerRestartMachineRecoveryUnknown
)

// WorkerRestartMachineRecoveryOf is worker_restart_machine::recovery.
func WorkerRestartMachineRecoveryOf(liveness string, pending, restartUnresponsive bool) WorkerRestartMachineRecovery {
	switch {
	case liveness == "alive" && pending:
		return WorkerRestartMachineRecoveryStarting
	case liveness == "starting":
		return WorkerRestartMachineRecoveryStarting
	case liveness == "alive" && !restartUnresponsive:
		return WorkerRestartMachineRecoveryAlive
	case liveness == "alive":
		return WorkerRestartMachineRecoveryRestartUnresponsive
	case liveness == "dead":
		return WorkerRestartMachineRecoveryDead
	}
	return WorkerRestartMachineRecoveryUnknown
}
