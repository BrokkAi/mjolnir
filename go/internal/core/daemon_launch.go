// Port of mj-core/src/daemon_launch.rs.
//
// Pure decisions for the daemon launch protocol.

package core

import "fmt"

// DaemonFence is the store-lock and admission observations made by a daemon
// at startup.
type DaemonFence int

const (
	// DaemonFenceStoreBusy: another daemon owns the store.
	DaemonFenceStoreBusy DaemonFence = iota
	// DaemonFenceLaunchEnded: this launch no longer holds admission.
	DaemonFenceLaunchEnded
	// DaemonFenceAdmitted: this launch still holds admission and the store
	// was acquired.
	DaemonFenceAdmitted
)

// DaemonDecision is what the daemon does at the store-lock fence.
type DaemonDecision int

const (
	// DaemonDecisionExitStoreOwned: exit with the existing store-owned
	// status, 75.
	DaemonDecisionExitStoreOwned DaemonDecision = iota
	// DaemonDecisionExitSuperseded: exit with the superseded-launch status,
	// 76.
	DaemonDecisionExitSuperseded
	// DaemonDecisionStart: continue starting the daemon while holding the
	// store lock.
	DaemonDecisionStart
)

// DaemonAtFence decides whether a daemon may start after its store-lock
// attempt.
func DaemonAtFence(observation DaemonFence) DaemonDecision {
	switch observation {
	case DaemonFenceStoreBusy:
		return DaemonDecisionExitStoreOwned
	case DaemonFenceLaunchEnded:
		return DaemonDecisionExitSuperseded
	case DaemonFenceAdmitted:
		return DaemonDecisionStart
	}
	panic(fmt.Sprintf("unclassified daemon fence %d", observation))
}

// WaiterStart is what a waiter sees when it opens its launch's waiter file.
type WaiterStart int

const (
	// WaiterStartMissing: the launch's file has already been removed.
	WaiterStartMissing WaiterStart = iota
	// WaiterStartAcquired: the waiter obtained its launch's lock.
	WaiterStartAcquired
	// WaiterStartOccupied: another waiter already holds this launch's lock.
	WaiterStartOccupied
)

// WaiterDecision is the waiter's next step.
type WaiterDecision int

const (
	// WaiterDecisionSpawn: spawn the daemon and wait for it.
	WaiterDecisionSpawn WaiterDecision = iota
	// WaiterDecisionExit: exit without spawning or recording an exit.
	WaiterDecisionExit
	// WaiterDecisionRecordExit: record an abnormal daemon exit and then exit.
	WaiterDecisionRecordExit
)

// WaiterAtStart decides whether a waiter should spawn its daemon.
func WaiterAtStart(observation WaiterStart) WaiterDecision {
	if observation == WaiterStartAcquired {
		return WaiterDecisionSpawn
	}
	return WaiterDecisionExit
}

// WaiterAtExit decides whether the waiter's daemon exit should be recorded.
// exitCode is nil when the daemon did not exit with a code.
func WaiterAtExit(exitCode *int32) WaiterDecision {
	if exitCode != nil && (*exitCode == 0 || *exitCode == 75 || *exitCode == 76) {
		return WaiterDecisionExit
	}
	return WaiterDecisionRecordExit
}

// ServiceOutcome is the service manager's answer to a launch attempt.
type ServiceOutcome int

const (
	// ServiceOutcomeAccepted: the manager confirmed it accepted the unit.
	ServiceOutcomeAccepted ServiceOutcome = iota
	// ServiceOutcomeRejected: the manager confirmed it did not accept the
	// unit.
	ServiceOutcomeRejected
	// ServiceOutcomeUnknown: the manager's acceptance could not be
	// determined.
	ServiceOutcomeUnknown
)

// LaunchDecision is the launch client's next action after the service
// manager's answer.
type LaunchDecision int

const (
	// LaunchDecisionWaitForService: observe the service waiter and wait for
	// readiness.
	LaunchDecisionWaitForService LaunchDecision = iota
	// LaunchDecisionStartDetached: start a detached waiter for this launch.
	LaunchDecisionStartDetached
)

// LaunchAfterService decides how to proceed after a service launch attempt.
func LaunchAfterService(outcome ServiceOutcome) LaunchDecision {
	if outcome == ServiceOutcomeRejected {
		return LaunchDecisionStartDetached
	}
	return LaunchDecisionWaitForService
}

// PreflightObservation is what the client observes while holding the startup
// lock.
type PreflightObservation int

const (
	// PreflightObservationReady: a daemon answered the readiness probe.
	PreflightObservationReady PreflightObservation = iota
	// PreflightObservationStoreBusy: the store is owned by a daemon that may
	// still be starting.
	PreflightObservationStoreBusy
	// PreflightObservationStoreFree: the store is free while the client holds
	// the daemon fence.
	PreflightObservationStoreFree
)

// PreflightDecision is the client's next step after preflight.
type PreflightDecision int

const (
	// PreflightDecisionUseReady: use the ready daemon.
	PreflightDecisionUseReady PreflightDecision = iota
	// PreflightDecisionWait: wait for readiness or for the store to become
	// free.
	PreflightDecisionWait
	// PreflightDecisionLaunch: release the probe locks and create a new
	// launch.
	PreflightDecisionLaunch
)

// LaunchPreflight decides whether to use, wait for, or start a daemon.
func LaunchPreflight(observation PreflightObservation) PreflightDecision {
	switch observation {
	case PreflightObservationReady:
		return PreflightDecisionUseReady
	case PreflightObservationStoreBusy:
		return PreflightDecisionWait
	case PreflightObservationStoreFree:
		return PreflightDecisionLaunch
	}
	panic(fmt.Sprintf("unclassified preflight observation %d", observation))
}

// Readiness is an observation made while waiting for a daemon to become
// ready.
type Readiness int

const (
	// ReadinessReady: the daemon answered the readiness probe.
	ReadinessReady Readiness = iota
	// ReadinessWaiterExited: the waiter being observed has exited and no
	// other owner may start.
	ReadinessWaiterExited
	// ReadinessDeadlineExpired: the readiness deadline expired.
	ReadinessDeadlineExpired
	// ReadinessPending: the daemon has not answered and its owner may still
	// start it.
	ReadinessPending
)

// ReadinessDecision is what the client does with a readiness observation.
type ReadinessDecision int

const (
	// ReadinessDecisionReady: report a ready daemon.
	ReadinessDecisionReady ReadinessDecision = iota
	// ReadinessDecisionFailed: report failure.
	ReadinessDecisionFailed
	// ReadinessDecisionWait: keep observing.
	ReadinessDecisionWait
)

// LaunchReadiness decides the next step of a readiness wait.
func LaunchReadiness(observation Readiness) ReadinessDecision {
	switch observation {
	case ReadinessReady:
		return ReadinessDecisionReady
	case ReadinessWaiterExited, ReadinessDeadlineExpired:
		return ReadinessDecisionFailed
	case ReadinessPending:
		return ReadinessDecisionWait
	}
	panic(fmt.Sprintf("unclassified readiness %d", observation))
}

// StopRequest is the daemon's response to a graceful stop request.
type StopRequest int

const (
	// StopRequestAccepted: the daemon accepted the request and is draining.
	StopRequestAccepted StopRequest = iota
	// StopRequestFailedForce: the request failed and the caller asked for
	// forced recovery.
	StopRequestFailedForce
	// StopRequestFailedGraceful: the request failed without forced recovery.
	StopRequestFailedGraceful
)

// StopRequestDecision is what stop does after its graceful request.
type StopRequestDecision int

const (
	// StopRequestDecisionDrain: wait for the daemon to release the store.
	StopRequestDecisionDrain StopRequestDecision = iota
	// StopRequestDecisionForce: signal the daemon.
	StopRequestDecisionForce
	// StopRequestDecisionFail: report that the graceful request failed.
	StopRequestDecisionFail
)

// StopAfterRequest decides how to proceed after requesting a graceful stop.
func StopAfterRequest(observation StopRequest) StopRequestDecision {
	switch observation {
	case StopRequestAccepted:
		return StopRequestDecisionDrain
	case StopRequestFailedForce:
		return StopRequestDecisionForce
	case StopRequestFailedGraceful:
		return StopRequestDecisionFail
	}
	panic(fmt.Sprintf("unclassified stop request %d", observation))
}

// StopProbeObservation is what stop observes after unlinking stale admission
// files.
type StopProbeObservation int

const (
	// StopProbeObservationMetadataAvailable: a daemon has published metadata
	// and can be contacted.
	StopProbeObservationMetadataAvailable StopProbeObservation = iota
	// StopProbeObservationStoreBusy: the fenced store probe found an owner.
	StopProbeObservationStoreBusy
	// StopProbeObservationStoreFree: the fenced store probe found no owner.
	StopProbeObservationStoreFree
	// StopProbeObservationStoreBusyTimedOut: the bounded wait expired while a
	// daemon still owns the store.
	StopProbeObservationStoreBusyTimedOut
)

// StopProbeDecision is what stop does after checking metadata or probing the
// store.
type StopProbeDecision int

const (
	// StopProbeDecisionContactDaemon: ask the daemon for its launch and stop
	// it.
	StopProbeDecisionContactDaemon StopProbeDecision = iota
	// StopProbeDecisionWait: wait for metadata or for the store to become
	// free.
	StopProbeDecisionWait
	// StopProbeDecisionReportAbsent: report that no daemon is present.
	StopProbeDecisionReportAbsent
	// StopProbeDecisionReportStillRunning: report that a daemon is still
	// holding the store.
	StopProbeDecisionReportStillRunning
)

// StopAfterProbe decides how to proceed after the absent-daemon probe.
func StopAfterProbe(observation StopProbeObservation) StopProbeDecision {
	switch observation {
	case StopProbeObservationMetadataAvailable:
		return StopProbeDecisionContactDaemon
	case StopProbeObservationStoreBusy:
		return StopProbeDecisionWait
	case StopProbeObservationStoreFree:
		return StopProbeDecisionReportAbsent
	case StopProbeObservationStoreBusyTimedOut:
		return StopProbeDecisionReportStillRunning
	}
	panic(fmt.Sprintf("unclassified stop probe observation %d", observation))
}

// StopObservation is what stop observes after signaling the daemon and
// checking for its exit.
type StopObservation int

const (
	// StopObservationStillRunning: the daemon is still alive after the forced
	// signal.
	StopObservationStillRunning StopObservation = iota
	// StopObservationExitedWithoutLaunch: the daemon exited, but never
	// answered the launch request.
	StopObservationExitedWithoutLaunch
	// StopObservationExitedWaiterAlive: the daemon exited and the identified
	// waiter is still alive.
	StopObservationExitedWaiterAlive
	// StopObservationExitedWaiterGone: the daemon exited and the identified
	// waiter is gone.
	StopObservationExitedWaiterGone
)

// StopDecision is the next stop action or result.
type StopDecision int

const (
	// StopDecisionReportStillRunning: report that the daemon is still
	// running.
	StopDecisionReportStillRunning StopDecision = iota
	// StopDecisionReportStoppedUnconfirmed: report that the daemon stopped,
	// with an unconfirmed waiter notice.
	StopDecisionReportStoppedUnconfirmed
	// StopDecisionWaitForWaiter: wait for the identified launch's waiter.
	StopDecisionWaitForWaiter
	// StopDecisionReportStopped: report that both daemon and waiter have
	// exited.
	StopDecisionReportStopped
)

// StopAfterSignal decides what stop can report after it checks daemon
// liveness.
func StopAfterSignal(observation StopObservation) StopDecision {
	switch observation {
	case StopObservationStillRunning:
		return StopDecisionReportStillRunning
	case StopObservationExitedWithoutLaunch:
		return StopDecisionReportStoppedUnconfirmed
	case StopObservationExitedWaiterAlive:
		return StopDecisionWaitForWaiter
	case StopObservationExitedWaiterGone:
		return StopDecisionReportStopped
	}
	panic(fmt.Sprintf("unclassified stop observation %d", observation))
}
