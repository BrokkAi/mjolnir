// Port of mj-core/src/daemon_launch/model.rs and
// mj-core/src/daemon_launch/model/composed.rs.
//
// Bounded checks for the distributed daemon launch protocol.
//
// The first client exercises every service outcome. After its SIGKILL, the
// second client uses a ready daemon or starts a detached waiter. A reused
// waiter PID is represented by an unrelated live process, separately from the
// canonical daemon PID pool.
//
// Combined launch, waiter, daemon, and stop state. All process transitions
// share this state; fault budgets are spent only when a fault is injected.

package core

import (
	"fmt"
	"iter"
	"strconv"

	"github.com/BrokkAi/mjolnir/go/internal/modelcheck"
	"testing"
	"time"
)

// dlOpt is Option<T>.
type dlOpt[T comparable] struct {
	value T
	some  bool
}

func dlSome[T comparable](value T) dlOpt[T] { return dlOpt[T]{value: value, some: true} }

// is reports whether the option holds value (Rust: `opt == Some(value)`).
func (o dlOpt[T]) is(value T) bool { return o.some && o.value == value }

type dlClient int

const (
	dlClientServiceReply dlClient = iota
	dlClientUnlinkAdmission
	dlClientPreflight
	dlClientProbeFence
	dlClientProbeStoreHeld
	dlClientProbeFenceOnly
	dlClientWaitPrior
	dlClientCreating
	dlClientWaiting
	dlClientReady
	dlClientFailed
	dlClientKilled
)

type dlWaiter int

const (
	dlWaiterAbsent dlWaiter = iota
	dlWaiterStarting
	dlWaiterRunning
	dlWaiterDead
)

type dlDaemon int

const (
	dlDaemonAbsent dlDaemon = iota
	dlDaemonStarting
	dlDaemonAtFence
	dlDaemonAtRecheck
	dlDaemonBooting
	dlDaemonServing
	dlDaemonShuttingDown
	dlDaemonExiting
	dlDaemonDead
)

type dlStop int

const (
	dlStopNotStarted dlStop = iota
	dlStopUnlink
	dlStopProbe
	dlStopProbeFence
	dlStopProbeStoreHeld
	dlStopProbeFenceOnly
	dlStopAwait
	dlStopAsk
	dlStopRequest
	dlStopDrain
	dlStopObserve
	dlStopSignal
	dlStopWait
	dlStopReturned
)

type dlFenceOwnerKind int

const (
	dlFenceOwnerClient dlFenceOwnerKind = iota
	dlFenceOwnerStop
	dlFenceOwnerDeadClient
	dlFenceOwnerDaemon
)

// dlFenceOwner is FenceOwner: daemon is set for dlFenceOwnerDaemon.
type dlFenceOwner struct {
	kind   dlFenceOwnerKind
	daemon int
}

type dlStopResult int

const (
	dlStopResultAbsent dlStopResult = iota
	dlStopResultStopped
	dlStopResultUnconfirmed
	dlStopResultStillRunning
)

// dlPidLaunch is the (u8, usize) pair of a daemon's PID and launch.
type dlPidLaunch struct {
	pid    uint8
	launch int
}

type dlState struct {
	client                        dlClient
	currentLaunch                 int
	cleanupMask                   uint8
	clientUnlinkMask              uint8
	admission                     [3]bool
	admissionFile                 [3]bool
	waiterFile                    [3]bool
	servicePending                bool
	managerReachable              bool
	latestUnknown                 bool
	waiter                        [4]dlWaiter
	daemon                        [4]dlDaemon
	admitted                      [4]bool
	exitCode                      [4]dlOpt[int32]
	exitRecorded                  [4]bool
	waiterStartedAfterEnd         [4]bool
	waiterStartedBeforeStopReturn [4]bool
	waiterLaunch                  [4]int
	store                         dlOpt[int]
	fenceOwner                    dlOpt[dlFenceOwner]
	probeStoreHeld                bool
	stopStoreHeld                 bool
	stopUnlinkMask                uint8
	deadStoreHeld                 bool
	startupHeld                   bool
	deadStartupHeld               bool
	deadAdmissionHeld             dlOpt[int]
	firstLaunchCreated            bool
	stop                          dlStop
	stopLaunch                    dlOpt[int]
	stopWaitedLaunch              dlOpt[int]
	stopResult                    dlOpt[dlStopResult]
	absentMask                    uint8
	stopLaunchMask                uint8
	aliveWhenReported             bool
	waiterLock                    [3]dlOpt[int]
	waitingOn                     [4]dlOpt[int]
	metadata                      dlOpt[dlPidLaunch]
	metadataSource                dlOpt[int]
	stopTarget                    dlOpt[int]
	stopMetadata                  dlOpt[dlPidLaunch]
	reliedFault                   bool
	hungBoot                      dlOpt[int]
	faultBootHang                 bool
	timedOutWhilePending          bool
	sidecar                       dlOpt[dlPidLaunch]
	pid                           [4]dlOpt[uint8]
	faultsOpen                    bool
	secondClientStarted           bool
	reusedWaiterPid               dlOpt[int]
	faultPidReuse                 bool
	faultManager                  bool
	faultClient                   bool
	faultWaiterBefore             bool
	faultWaiterAfter              bool
	faultDaemon                   bool
}

// dlNormalizePids: PID values matter only for equality. Renaming them in a
// fixed order keeps fresh and reused identities distinct without retaining
// arbitrary numbers.
func dlNormalizePids(state *dlState) {
	var names [7]dlOpt[uint8]
	next := uint8(0)
	rename := func(pid *uint8) {
		entry := &names[*pid]
		if !entry.some {
			*entry = dlSome(next)
			next++
		}
		*pid = entry.value
	}
	for index := range state.pid {
		if state.pid[index].some {
			rename(&state.pid[index].value)
		}
	}
	for _, identity := range []*dlOpt[dlPidLaunch]{&state.metadata, &state.sidecar, &state.stopMetadata} {
		if identity.some {
			rename(&identity.value.pid)
		}
	}
}

func dlExistingLaunchMask(state *dlState) uint8 {
	var mask uint8
	for launch := 0; launch < 3; launch++ {
		if state.admissionFile[launch] || state.waiterFile[launch] {
			mask |= 1 << launch
		}
	}
	for i := 0; i < 4; i++ {
		if state.waiter[i] != dlWaiterAbsent {
			mask |= 1 << state.waiterLaunch[i]
		}
	}
	if state.servicePending {
		mask |= 1
	}
	return mask
}

func dlBeginLaunch(state *dlState, launch int) {
	state.currentLaunch = launch
	state.cleanupMask = 0
	for old := 0; old < 3; old++ {
		if state.admissionFile[old] {
			state.cleanupMask |= 1 << old
		}
		if state.waiterFile[old] {
			state.cleanupMask |= 1 << (old + 3)
		}
	}
	state.client = dlClientCreating
}

type dlActionKind int

const (
	dlServiceReply dlActionKind = iota
	dlServiceStarts
	dlManagerRecovers
	dlManagerFails
	dlReuseWaiterPid
	dlQueryActive
	dlQueryGone
	dlEndFaultWindow
	dlStartSecondClient
	dlUnlinkAdmission
	dlFinishClientUnlink
	dlAcquireProbeFence
	dlProbeStore
	dlReleaseProbeStore
	dlReleaseProbeFence
	dlReleaseDeadStartup
	dlReleaseDeadAdmission
	dlReleaseDeadFence
	dlReleaseDeadStore
	dlUsePrior
	dlObserveWaiterDead
	dlWaiterStarts
	dlWakeWaiter
	dlCleanup
	dlFinishLaunch
	dlSpawn
	dlAcquireDaemonFence
	dlAcquireStore
	dlFence
	dlPublishSidecar
	dlPublish
	dlReady
	dlDeadline
	dlWaiterExits
	dlKillClient
	dlKillWaiter
	dlCrashDaemon
	dlHangBoot
	dlReleaseStore
	dlDaemonExits
	dlBeginStop
	dlStopUnlinkAction
	dlStopProceed
	dlStopAcquireFence
	dlStopProbeStore
	dlStopReleaseStore
	dlStopReleaseFence
	dlStopWaitExpired
	dlStopAbsent
	dlAnswerStop
	dlNoAnswerStop
	dlGracefulAccepted
	dlGracefulRejected
	dlGracefulExit
	dlObserveExit
	dlObserveRunning
	dlSignal
	dlWaitForWaiter
)

var dlActionNames = [...]string{
	"ServiceReply", "ServiceStarts", "ManagerRecovers", "ManagerFails", "ReuseWaiterPid",
	"QueryActive", "QueryGone", "EndFaultWindow", "StartSecondClient", "ClientUnlinkAdmission",
	"FinishClientUnlink", "AcquireProbeFence", "ProbeStore", "ReleaseProbeStore",
	"ReleaseProbeFence", "ReleaseDeadStartup", "ReleaseDeadAdmission", "ReleaseDeadFence",
	"ReleaseDeadStore", "UsePrior", "ObserveWaiterDead", "WaiterStarts", "WakeWaiter", "Cleanup",
	"FinishLaunch", "Spawn", "AcquireDaemonFence", "AcquireStore", "Fence", "PublishSidecar",
	"Publish", "Ready", "Deadline", "WaiterExits", "KillClient", "KillWaiter", "CrashDaemon",
	"HangBoot", "ReleaseStore", "DaemonExits", "BeginStop", "StopUnlink", "StopProceed",
	"StopAcquireFence", "StopProbeStore", "StopReleaseStore", "StopReleaseFence", "StopWaitExpired",
	"StopAbsent", "AnswerStop", "NoAnswerStop", "GracefulAccepted", "GracefulRejected",
	"GracefulExit", "ObserveExit", "ObserveRunning", "Signal", "WaitForWaiter",
}

// dlAction is Action: index is the payload of the variants that carry a
// usize, and pid the second payload of Spawn.
type dlAction struct {
	kind  dlActionKind
	index int
	pid   uint8
}

func (a dlAction) String() string {
	switch a.kind {
	case dlSpawn:
		return fmt.Sprintf("Spawn(%d, %d)", a.index, a.pid)
	case dlReuseWaiterPid, dlUnlinkAdmission, dlWaiterStarts, dlWakeWaiter, dlCleanup,
		dlAcquireDaemonFence, dlAcquireStore, dlFence, dlPublishSidecar, dlPublish, dlWaiterExits,
		dlKillWaiter, dlCrashDaemon, dlHangBoot, dlReleaseStore, dlDaemonExits, dlStopUnlinkAction:
		return fmt.Sprintf("%s(%d)", dlActionNames[a.kind], a.index)
	default:
		return dlActionNames[a.kind]
	}
}

func dlPlain(kind dlActionKind) dlAction          { return dlAction{kind: kind} }
func dlIndexed(kind dlActionKind, i int) dlAction { return dlAction{kind: kind, index: i} }
func dlSpawnAction(i int, pid uint8) dlAction     { return dlAction{kind: dlSpawn, index: i, pid: pid} }

type dlMutant int

const (
	dlMutantNone dlMutant = iota
	dlMutantQueueFallback
	dlMutantExitFallback
	dlMutantSharedWaiterLock
	dlMutantWaiterAdmission
	dlMutantNonAtomicFence
	dlMutantClientUnlinksAfterProbe
	dlMutantNoStopFence
	dlMutantStopHung
	dlMutantSidecar
)

func (m dlMutant) String() string {
	return [...]string{
		"None", "QueueFallback", "ExitFallback", "SharedWaiterLock", "WaiterAdmission",
		"NonAtomicFence", "ClientUnlinksAfterProbe", "NoStopFence", "StopHung", "Sidecar",
	}[m]
}

type dlComposed struct {
	mutant                    dlMutant
	faultMask                 uint8
	managerInitiallyReachable bool
	preflightEnabled          bool
	outcome                   ServiceOutcome
	accepted                  bool
	acceptedPidKnown          bool
	ignoresSignal             bool
}

func (m dlComposed) lockIndex(launch int) int {
	if m.mutant == dlMutantSharedWaiterLock {
		return 0
	}
	return launch
}

func (m dlComposed) fallbackMutant() bool {
	return m.mutant == dlMutantQueueFallback || m.mutant == dlMutantExitFallback
}

func (m dlComposed) InitStates() []dlState {
	initial := dlState{
		client:             dlClientServiceReply,
		admission:          [3]bool{true, false, false},
		admissionFile:      [3]bool{true, false, false},
		waiterFile:         [3]bool{true, false, false},
		servicePending:     m.accepted,
		managerReachable:   m.managerInitiallyReachable,
		latestUnknown:      m.outcome == ServiceOutcomeUnknown,
		startupHeld:        true,
		firstLaunchCreated: true,
		faultsOpen:         true,
		faultManager:       !m.managerInitiallyReachable,
	}
	// Mutant checks start at the launch boundary; separate focused cases cover
	// the earlier preflight and predecessor interleavings.
	if m.mutant != dlMutantNone {
		return []dlState{initial}
	}
	preflight := initial
	preflight.client = dlClientUnlinkAdmission
	preflight.admission = [3]bool{}
	preflight.admissionFile = [3]bool{}
	preflight.waiterFile = [3]bool{}
	preflight.servicePending = false
	preflight.firstLaunchCreated = false
	states := []dlState{preflight}
	if m.outcome == ServiceOutcomeRejected {
		// An earlier accepted unit may start after its client ended. The next
		// client can already be in preflight when that happens.
		predecessor := preflight
		predecessor.currentLaunch = 1
		predecessor.admissionFile[0] = true
		predecessor.clientUnlinkMask = 1
		predecessor.waiterFile[0] = true
		predecessor.waiter[0] = dlWaiterRunning
		predecessor.waiterLock[0] = dlSome(0)
		predecessor.daemon[0] = dlDaemonStarting
		predecessor.pid[0] = dlSome(uint8(0))
		predecessor.waiterStartedAfterEnd[0] = true
		predecessor.waiterStartedBeforeStopReturn[0] = true
		states = append(states, predecessor)
	}
	states = append(states, initial)
	if m.outcome == ServiceOutcomeUnknown && m.managerInitiallyReachable && m.accepted {
		// A reachable query can be indeterminate or report an active unit.
		active := initial
		active.latestUnknown = false
		states = append(states, active)
	}
	return states
}

func (m dlComposed) Actions(state dlState) []dlAction {
	var actions []dlAction
	// The environment may stop injecting faults at any point. Closing this
	// window does not spend any of the individual fault budgets.
	if state.faultsOpen {
		actions = append(actions, dlPlain(dlEndFaultWindow))
	}
	if state.client == dlClientKilled &&
		!state.secondClientStarted &&
		!state.startupHeld &&
		(state.stop == dlStopNotStarted || state.stop == dlStopReturned) {
		actions = append(actions, dlPlain(dlStartSecondClient))
	}
	if state.client == dlClientWaiting {
		observable := false
		for i := 0; i < 4; i++ {
			if state.waiter[i] == dlWaiterDead &&
				state.waiterLaunch[i] == state.currentLaunch &&
				(i != 0 ||
					(m.outcome == ServiceOutcomeAccepted && (m.acceptedPidKnown || state.managerReachable))) &&
				(!state.reusedWaiterPid.is(i) || (i == 0 && !m.acceptedPidKnown)) &&
				!(i == 1 && m.fallbackMutant() && state.currentLaunch == 0) {
				observable = true
				break
			}
		}
		if observable {
			actions = append(actions, dlPlain(dlObserveWaiterDead))
		}
	}
	// An unrelated live process can reuse the PID of a dead waiter. The index
	// records which directly observed PID was reused.
	if state.faultsOpen &&
		m.faultMask&32 != 0 &&
		!state.faultPidReuse &&
		state.client == dlClientWaiting {
		for i := 0; i < 4; i++ {
			if state.waiter[i] == dlWaiterDead &&
				state.waiterLaunch[i] == state.currentLaunch &&
				(i != 0 || (m.outcome == ServiceOutcomeAccepted && m.acceptedPidKnown)) {
				actions = append(actions, dlIndexed(dlReuseWaiterPid, i))
			}
		}
	}
	if state.client == dlClientServiceReply {
		actions = append(actions, dlPlain(dlServiceReply))
	}
	if state.client == dlClientUnlinkAdmission {
		if state.clientUnlinkMask == 0 {
			actions = append(actions, dlPlain(dlFinishClientUnlink))
		}
		for launch := 0; launch < 3; launch++ {
			if state.clientUnlinkMask&(1<<launch) != 0 {
				actions = append(actions, dlIndexed(dlUnlinkAdmission, launch))
			}
		}
	}
	if state.deadStartupHeld {
		actions = append(actions, dlPlain(dlReleaseDeadStartup))
	}
	if state.deadAdmissionHeld.some {
		actions = append(actions, dlPlain(dlReleaseDeadAdmission))
	}
	if state.fenceOwner.is(dlFenceOwner{kind: dlFenceOwnerDeadClient}) {
		actions = append(actions, dlPlain(dlReleaseDeadFence))
	}
	if state.deadStoreHeld {
		actions = append(actions, dlPlain(dlReleaseDeadStore))
	}
	if (state.client == dlClientPreflight ||
		(state.client == dlClientWaitPrior && !state.store.some && !state.deadStoreHeld)) &&
		!state.fenceOwner.some {
		actions = append(actions, dlPlain(dlAcquireProbeFence))
	}
	if state.client == dlClientProbeFence {
		actions = append(actions, dlPlain(dlProbeStore))
	}
	if state.client == dlClientProbeStoreHeld {
		actions = append(actions, dlPlain(dlReleaseProbeStore))
	}
	if state.client == dlClientProbeFenceOnly {
		actions = append(actions, dlPlain(dlReleaseProbeFence))
	}
	if state.client == dlClientWaitPrior &&
		state.metadataSource.some && state.daemon[state.metadataSource.value] == dlDaemonServing {
		actions = append(actions, dlPlain(dlUsePrior))
	}
	if state.client == dlClientWaitPrior {
		actions = append(actions, dlPlain(dlDeadline))
	}
	if state.faultsOpen &&
		m.faultMask&16 != 0 &&
		!state.faultManager &&
		state.managerReachable &&
		state.client == dlClientWaiting &&
		state.currentLaunch == 0 &&
		m.outcome != ServiceOutcomeRejected {
		actions = append(actions, dlPlain(dlManagerFails))
	}
	if !state.managerReachable &&
		!m.fallbackMutant() &&
		state.client == dlClientWaiting &&
		state.currentLaunch == 0 {
		actions = append(actions, dlPlain(dlManagerRecovers))
	}
	if state.client == dlClientWaiting &&
		!m.fallbackMutant() &&
		state.currentLaunch == 0 &&
		state.managerReachable &&
		!(m.outcome == ServiceOutcomeAccepted && m.acceptedPidKnown) &&
		(m.outcome == ServiceOutcomeAccepted || m.outcome == ServiceOutcomeUnknown) {
		if !state.servicePending && (state.waiter[0] == dlWaiterAbsent || state.waiter[0] == dlWaiterDead) {
			actions = append(actions, dlPlain(dlQueryGone))
		} else if state.latestUnknown {
			actions = append(actions, dlPlain(dlQueryActive))
		}
	}
	if state.servicePending {
		actions = append(actions, dlPlain(dlServiceStarts))
	}
	switch state.client {
	case dlClientServiceReply, dlClientUnlinkAdmission, dlClientPreflight, dlClientProbeFence,
		dlClientProbeStoreHeld, dlClientProbeFenceOnly, dlClientWaitPrior, dlClientCreating, dlClientWaiting:
		if state.faultsOpen && !state.faultClient && m.faultMask&1 != 0 {
			actions = append(actions, dlPlain(dlKillClient))
		}
	default:
	}
	if state.client == dlClientCreating {
		if state.cleanupMask == 0 {
			actions = append(actions, dlPlain(dlFinishLaunch))
		}
		for entry := 0; entry < 6; entry++ {
			if state.cleanupMask&(1<<entry) != 0 {
				actions = append(actions, dlIndexed(dlCleanup, entry))
			}
		}
	}
	for i := 0; i < 4; i++ {
		launch := state.waiterLaunch[i]
		switch {
		case state.waiter[i] == dlWaiterStarting && !state.waitingOn[i].some:
			actions = append(actions, dlIndexed(dlWaiterStarts, i))
		case state.waiter[i] == dlWaiterStarting && !state.waiterLock[m.lockIndex(launch)].some:
			actions = append(actions, dlIndexed(dlWakeWaiter, i))
		case state.waiter[i] == dlWaiterRunning && state.daemon[i] == dlDaemonAbsent:
			// Keep one fresh PID and every free PID still named by a file or
			// stop snapshot. All other free PIDs are symmetric. At spawn there
			// are at most three live daemons and three named PIDs, so seven
			// values always include a fresh one.
			named := []dlOpt[dlPidLaunch]{state.metadata, state.sidecar, state.stopMetadata}
			fresh := false
			for pid := uint8(0); pid < 7; pid++ {
				used := false
				for _, candidate := range state.pid {
					if candidate.some && candidate.value == pid {
						used = true
					}
				}
				if used {
					continue
				}
				isNamed := false
				for _, identity := range named {
					if identity.some && identity.value.pid == pid {
						isNamed = true
					}
				}
				if isNamed || !fresh {
					actions = append(actions, dlSpawnAction(i, pid))
					if !isNamed {
						fresh = true
					}
				}
			}
		case state.waiter[i] == dlWaiterRunning && state.daemon[i] == dlDaemonDead:
			actions = append(actions, dlIndexed(dlWaiterExits, i))
		}
		if state.faultsOpen &&
			(state.waiter[i] == dlWaiterStarting || state.waiter[i] == dlWaiterRunning) &&
			((state.daemon[i] == dlDaemonAbsent && !state.faultWaiterBefore && m.faultMask&2 != 0) ||
				(state.daemon[i] != dlDaemonAbsent && !state.faultWaiterAfter && m.faultMask&4 != 0)) {
			actions = append(actions, dlIndexed(dlKillWaiter, i))
		}
		switch {
		case state.daemon[i] == dlDaemonStarting &&
			(!state.fenceOwner.some || m.mutant == dlMutantNonAtomicFence):
			actions = append(actions, dlIndexed(dlAcquireDaemonFence, i))
		case state.daemon[i] == dlDaemonAtFence:
			actions = append(actions, dlIndexed(dlAcquireStore, i))
		case state.daemon[i] == dlDaemonAtRecheck:
			actions = append(actions, dlIndexed(dlFence, i))
		case state.daemon[i] == dlDaemonBooting &&
			!state.hungBoot.is(i) &&
			!state.sidecar.is(dlPidLaunch{pid: state.pid[i].value, launch: launch}):
			actions = append(actions, dlIndexed(dlPublishSidecar, i))
		case state.daemon[i] == dlDaemonBooting &&
			!state.hungBoot.is(i) &&
			!state.metadata.is(dlPidLaunch{pid: state.pid[i].value, launch: launch}):
			actions = append(actions, dlIndexed(dlPublish, i))
		}
		if state.faultsOpen &&
			m.faultMask&64 != 0 &&
			!state.faultBootHang &&
			state.daemon[i] == dlDaemonBooting {
			actions = append(actions, dlIndexed(dlHangBoot, i))
		}
		if state.daemon[i] == dlDaemonShuttingDown {
			actions = append(actions, dlIndexed(dlReleaseStore, i))
		}
		if state.daemon[i] == dlDaemonExiting {
			actions = append(actions, dlIndexed(dlDaemonExits, i))
		}
		if state.faultsOpen &&
			(state.daemon[i] == dlDaemonBooting || state.daemon[i] == dlDaemonServing ||
				state.daemon[i] == dlDaemonShuttingDown || state.daemon[i] == dlDaemonExiting) &&
			!state.faultDaemon &&
			m.faultMask&8 != 0 {
			actions = append(actions, dlIndexed(dlCrashDaemon, i))
		}
	}
	if state.client == dlClientWaiting {
		if state.metadata.some {
			ready := false
			for i, daemon := range state.daemon {
				if daemon == dlDaemonServing && state.waiterLaunch[i] == state.metadata.value.launch {
					ready = true
				}
			}
			if ready {
				actions = append(actions, dlPlain(dlReady))
			}
		}
		// Production's readiness deadline bounds every readiness wait. The
		// focused fallback mutant cases choose the historical ordering so the
		// named defect, rather than a slow start, is hit.
		if m.mutant != dlMutantQueueFallback &&
			(m.mutant != dlMutantExitFallback ||
				(state.faultWaiterBefore &&
					state.waiter[0] == dlWaiterDead &&
					state.waiter[1] == dlWaiterDead)) {
			actions = append(actions, dlPlain(dlDeadline))
		}
	}
	finished := state.client == dlClientReady || state.client == dlClientFailed || state.client == dlClientKilled
	if state.stop == dlStopNotStarted &&
		!state.startupHeld &&
		finished &&
		(state.metadata.some || m.mutant != dlMutantNoStopFence) {
		actions = append(actions, dlPlain(dlBeginStop))
	}
	if state.stop == dlStopNotStarted &&
		!state.startupHeld &&
		finished &&
		!state.metadata.some &&
		m.mutant == dlMutantNoStopFence {
		actions = append(actions, dlPlain(dlStopAbsent))
	}
	if state.stop == dlStopAwait &&
		!state.metadata.some &&
		state.store.some && state.hungBoot.is(state.store.value) {
		actions = append(actions, dlPlain(dlStopWaitExpired))
	}
	switch {
	case state.stop == dlStopUnlink:
		if state.stopUnlinkMask == 0 {
			actions = append(actions, dlPlain(dlStopProceed))
		}
		for launch := 0; launch < 3; launch++ {
			if state.stopUnlinkMask&(1<<launch) != 0 {
				actions = append(actions, dlIndexed(dlStopUnlinkAction, launch))
			}
		}
	case state.stop == dlStopProbe && !state.fenceOwner.some:
		actions = append(actions, dlPlain(dlStopAcquireFence))
	case state.stop == dlStopProbeFence:
		actions = append(actions, dlPlain(dlStopProbeStore))
	case state.stop == dlStopProbeStoreHeld:
		actions = append(actions, dlPlain(dlStopReleaseStore))
	case state.stop == dlStopProbeFenceOnly:
		actions = append(actions, dlPlain(dlStopReleaseFence))
	case state.stop == dlStopAwait && state.metadata.some:
		actions = append(actions, dlPlain(dlStopProceed))
	case state.stop == dlStopAwait &&
		!state.store.some &&
		!state.deadStoreHeld &&
		!state.fenceOwner.some:
		actions = append(actions, dlPlain(dlStopAcquireFence))
	case state.stop == dlStopAsk:
		if state.store.some {
			i := state.store.value
			if state.daemon[i] == dlDaemonServing &&
				state.stopTarget.is(i) &&
				state.metadataSource == state.stopTarget &&
				state.stopMetadata.is(dlPidLaunch{pid: state.pid[i].value, launch: state.waiterLaunch[i]}) {
				actions = append(actions, dlPlain(dlAnswerStop))
			}
		}
		actions = append(actions, dlPlain(dlNoAnswerStop))
	case state.stop == dlStopRequest:
		if state.stopTarget.some && state.daemon[state.stopTarget.value] != dlDaemonDead {
			actions = append(actions, dlPlain(dlGracefulAccepted))
		}
		actions = append(actions, dlPlain(dlGracefulRejected))
	case state.stop == dlStopDrain:
		if state.stopTarget.some &&
			(state.daemon[state.stopTarget.value] == dlDaemonBooting || state.daemon[state.stopTarget.value] == dlDaemonServing) {
			actions = append(actions, dlPlain(dlGracefulExit))
		} else if state.stopTarget.some && state.daemon[state.stopTarget.value] == dlDaemonDead {
			actions = append(actions, dlPlain(dlObserveExit))
		}
	case state.stop == dlStopObserve:
		if state.stopTarget.some && state.daemon[state.stopTarget.value] == dlDaemonDead {
			actions = append(actions, dlPlain(dlObserveExit))
		} else {
			actions = append(actions, dlPlain(dlObserveRunning))
		}
	case state.stop == dlStopSignal:
		actions = append(actions, dlPlain(dlSignal))
	case state.stop == dlStopWait &&
		state.stopLaunch.some && !state.waiterLock[m.lockIndex(state.stopLaunch.value)].some:
		actions = append(actions, dlPlain(dlWaitForWaiter))
	}
	return actions
}

func (m dlComposed) NextState(state dlState, action dlAction) (dlState, bool) {
	switch action.kind {
	case dlEndFaultWindow:
		state.faultsOpen = false
	case dlStartSecondClient:
		state.reliedFault = false
		state.timedOutWhilePending = false
		state.secondClientStarted = true
		state.startupHeld = true
		// A client first probes an already published daemon before it starts
		// another launch.
		switch {
		case state.metadataSource.some && state.daemon[state.metadataSource.value] == dlDaemonServing:
			if got := LaunchPreflight(PreflightObservationReady); got != PreflightDecisionUseReady {
				panic(fmt.Sprintf("preflight on a ready daemon: %v", got))
			}
			state.client = dlClientReady
			state.startupHeld = false
		case m.preflightEnabled:
			state.clientUnlinkMask = 0
			for launch := 0; launch < 3; launch++ {
				if state.admissionFile[launch] {
					state.clientUnlinkMask |= 1 << launch
				}
			}
			if m.mutant == dlMutantClientUnlinksAfterProbe {
				state.clientUnlinkMask = 0
				state.client = dlClientPreflight
			} else {
				state.client = dlClientUnlinkAdmission
			}
		default:
			dlBeginLaunch(&state, 2)
		}
	case dlUnlinkAdmission:
		state.clientUnlinkMask &^= 1 << action.index
		state.admissionFile[action.index] = false
	case dlFinishClientUnlink:
		state.client = dlClientPreflight
	case dlAcquireProbeFence:
		state.fenceOwner = dlSome(dlFenceOwner{kind: dlFenceOwnerClient})
		state.client = dlClientProbeFence
	case dlProbeStore:
		if state.store.some || state.deadStoreHeld {
			if got := LaunchPreflight(PreflightObservationStoreBusy); got != PreflightDecisionWait {
				panic(fmt.Sprintf("preflight on a busy store: %v", got))
			}
			state.fenceOwner = dlOpt[dlFenceOwner]{}
			state.client = dlClientWaitPrior
		} else {
			if got := LaunchPreflight(PreflightObservationStoreFree); got != PreflightDecisionLaunch {
				panic(fmt.Sprintf("preflight on a free store: %v", got))
			}
			state.probeStoreHeld = true
			state.client = dlClientProbeStoreHeld
		}
	case dlReleaseProbeStore:
		state.probeStoreHeld = false
		state.client = dlClientProbeFenceOnly
	case dlReleaseProbeFence:
		state.fenceOwner = dlOpt[dlFenceOwner]{}
		launch := state.currentLaunch
		if state.secondClientStarted {
			launch = 2
		}
		dlBeginLaunch(&state, launch)
	case dlReleaseDeadStartup:
		state.deadStartupHeld = false
		state.startupHeld = false
	case dlReleaseDeadAdmission:
		launch := state.deadAdmissionHeld.value
		state.deadAdmissionHeld = dlOpt[int]{}
		state.admission[launch] = false
	case dlReleaseDeadFence:
		state.fenceOwner = dlOpt[dlFenceOwner]{}
	case dlReleaseDeadStore:
		state.deadStoreHeld = false
	case dlUsePrior:
		if got := LaunchPreflight(PreflightObservationReady); got != PreflightDecisionUseReady {
			panic(fmt.Sprintf("preflight on a ready daemon: %v", got))
		}
		state.client = dlClientReady
		state.startupHeld = false
	case dlObserveWaiterDead:
		if got := LaunchReadiness(ReadinessWaiterExited); got != ReadinessDecisionFailed {
			panic(fmt.Sprintf("readiness after the waiter exited: %v", got))
		}
		state.client = dlClientFailed
		state.startupHeld = false
		state.admission[state.currentLaunch] = false
	case dlReuseWaiterPid:
		state.faultPidReuse = true
		state.reusedWaiterPid = dlSome(action.index)
	case dlManagerRecovers:
		state.managerReachable = true
	case dlManagerFails:
		state.managerReachable = false
		state.latestUnknown = true
		state.faultManager = true
	case dlQueryActive:
		state.latestUnknown = false
	case dlQueryGone:
		state.admission[state.currentLaunch] = false
		state.client = dlClientFailed
		state.startupHeld = false
	case dlServiceReply:
		if m.outcome == ServiceOutcomeUnknown && !m.managerInitiallyReachable && m.fallbackMutant() {
			state.waiter[1] = dlWaiterStarting
			state.waiterLaunch[1] = 0
			state.waiterStartedBeforeStopReturn[1] = state.stop != dlStopReturned
		} else {
			switch LaunchAfterService(m.outcome) {
			case LaunchDecisionWaitForService:
			case LaunchDecisionStartDetached:
				state.waiterStartedBeforeStopReturn[1] = state.stop != dlStopReturned
				state.waiter[1] = dlWaiterStarting
				state.waiterLaunch[1] = state.currentLaunch
			}
		}
		state.client = dlClientWaiting
	case dlServiceStarts:
		state.servicePending = false
		state.waiterStartedAfterEnd[0] = !state.admission[0]
		state.waiterStartedBeforeStopReturn[0] = state.stop != dlStopReturned
		state.waiter[0] = dlWaiterStarting
		state.waiterLaunch[0] = 0
	case dlCleanup:
		entry := action.index
		state.cleanupMask &^= 1 << entry
		launch := entry % 3
		if entry < 3 {
			state.admissionFile[launch] = false
		} else if !state.waiterLock[m.lockIndex(launch)].some {
			state.waiterFile[launch] = false
		}
	case dlFinishLaunch:
		launch := state.currentLaunch
		state.admission[launch] = true
		state.admissionFile[launch] = true
		state.waiterFile[launch] = true
		if !state.firstLaunchCreated && !state.secondClientStarted {
			state.firstLaunchCreated = true
			state.servicePending = m.accepted
			state.client = dlClientServiceReply
		} else {
			waiter := 1
			if launch == 2 {
				waiter = 2
			}
			state.waiter[waiter] = dlWaiterStarting
			state.waiterLaunch[waiter] = launch
			state.waiterStartedBeforeStopReturn[waiter] = state.stop != dlStopReturned
			state.client = dlClientWaiting
		}
	case dlWaiterStarts:
		i := action.index
		launch := state.waiterLaunch[i]
		switch {
		case !state.waiterFile[launch]:
			if got := WaiterAtStart(WaiterStartMissing); got != WaiterDecisionExit {
				panic(fmt.Sprintf("waiter on a missing file: %v", got))
			}
			state.waiter[i] = dlWaiterDead
		case state.waiterLock[m.lockIndex(launch)].some:
			owner := state.waiterLock[m.lockIndex(launch)].value
			if m.mutant == dlMutantQueueFallback || m.mutant == dlMutantSharedWaiterLock {
				state.waitingOn[i] = dlSome(state.waiterLaunch[owner])
			} else {
				if got := WaiterAtStart(WaiterStartOccupied); got != WaiterDecisionExit {
					panic(fmt.Sprintf("waiter on an occupied file: %v", got))
				}
				state.waiter[i] = dlWaiterDead
			}
		case m.mutant == dlMutantWaiterAdmission && !state.admission[launch]:
			state.waiter[i] = dlWaiterDead
		default:
			if got := WaiterAtStart(WaiterStartAcquired); got != WaiterDecisionSpawn {
				panic(fmt.Sprintf("waiter that acquired its file: %v", got))
			}
			state.waiterLock[m.lockIndex(launch)] = dlSome(i)
			state.waiter[i] = dlWaiterRunning
		}
	case dlWakeWaiter:
		state.waitingOn[action.index] = dlOpt[int]{}
	case dlSpawn:
		state.pid[action.index] = dlSome(action.pid)
		state.daemon[action.index] = dlDaemonStarting
	case dlAcquireDaemonFence:
		i := action.index
		launch := state.waiterLaunch[i]
		switch {
		case m.mutant == dlMutantNonAtomicFence:
			state.daemon[i] = dlDaemonAtFence
		case m.mutant != dlMutantWaiterAdmission && !(state.admissionFile[launch] && state.admission[launch]):
			if got := DaemonAtFence(DaemonFenceLaunchEnded); got != DaemonDecisionExitSuperseded {
				panic(fmt.Sprintf("daemon at a ended launch: %v", got))
			}
			state.daemon[i] = dlDaemonDead
			state.exitCode[i] = dlSome(int32(76))
			state.pid[i] = dlOpt[uint8]{}
		default:
			state.fenceOwner = dlSome(dlFenceOwner{kind: dlFenceOwnerDaemon, daemon: i})
			state.daemon[i] = dlDaemonAtFence
		}
	case dlAcquireStore:
		i := action.index
		if state.store.some || state.probeStoreHeld || state.stopStoreHeld || state.deadStoreHeld {
			if got := DaemonAtFence(DaemonFenceStoreBusy); got != DaemonDecisionExitStoreOwned {
				panic(fmt.Sprintf("daemon at a busy store: %v", got))
			}
			state.daemon[i] = dlDaemonDead
			state.exitCode[i] = dlSome(int32(75))
			state.pid[i] = dlOpt[uint8]{}
			if state.fenceOwner.is(dlFenceOwner{kind: dlFenceOwnerDaemon, daemon: i}) {
				state.fenceOwner = dlOpt[dlFenceOwner]{}
			}
		} else {
			state.store = dlSome(i)
			state.daemon[i] = dlDaemonAtRecheck
		}
	case dlFence:
		i := action.index
		launch := state.waiterLaunch[i]
		admission := state.admissionFile[launch] && state.admission[launch]
		observation := DaemonFenceLaunchEnded
		if m.mutant == dlMutantWaiterAdmission || admission {
			observation = DaemonFenceAdmitted
		}
		switch DaemonAtFence(observation) {
		case DaemonDecisionStart:
			state.admitted[i] = admission
			state.daemon[i] = dlDaemonBooting
		case DaemonDecisionExitSuperseded:
			state.daemon[i] = dlDaemonDead
			state.exitCode[i] = dlSome(int32(76))
			state.store = dlOpt[int]{}
			state.pid[i] = dlOpt[uint8]{}
		case DaemonDecisionExitStoreOwned:
			panic("unreachable")
		}
		if state.fenceOwner.is(dlFenceOwner{kind: dlFenceOwnerDaemon, daemon: i}) {
			state.fenceOwner = dlOpt[dlFenceOwner]{}
		}
	case dlPublishSidecar:
		i := action.index
		state.sidecar = dlSome(dlPidLaunch{pid: state.pid[i].value, launch: state.waiterLaunch[i]})
	case dlPublish:
		i := action.index
		identity := dlPidLaunch{pid: state.pid[i].value, launch: state.waiterLaunch[i]}
		state.metadata = dlSome(identity)
		state.metadataSource = dlSome(i)
		state.daemon[i] = dlDaemonServing
	case dlReady:
		if got := LaunchReadiness(ReadinessReady); got != ReadinessDecisionReady {
			panic(fmt.Sprintf("readiness of a ready daemon: %v", got))
		}
		state.client = dlClientReady
		state.startupHeld = false
		state.admission[state.currentLaunch] = false
	case dlDeadline:
		pending := state.client == dlClientWaitPrior || (state.currentLaunch == 0 && state.servicePending)
		for i := 0; i < 4 && !pending; i++ {
			if state.waiterLaunch[i] == state.currentLaunch &&
				(state.waiter[i] == dlWaiterStarting || state.waiter[i] == dlWaiterRunning ||
					state.daemon[i] == dlDaemonStarting || state.daemon[i] == dlDaemonAtFence ||
					state.daemon[i] == dlDaemonAtRecheck || state.daemon[i] == dlDaemonBooting ||
					state.daemon[i] == dlDaemonServing || state.daemon[i] == dlDaemonShuttingDown ||
					state.daemon[i] == dlDaemonExiting) {
				pending = true
			}
		}
		state.timedOutWhilePending = pending
		if got := LaunchReadiness(ReadinessDeadlineExpired); got != ReadinessDecisionFailed {
			panic(fmt.Sprintf("readiness at the deadline: %v", got))
		}
		state.client = dlClientFailed
		state.startupHeld = false
		state.admission[state.currentLaunch] = false
	case dlWaiterExits:
		i := action.index
		var code *int32
		if state.exitCode[i].some {
			value := state.exitCode[i].value
			code = &value
		}
		state.exitRecorded[i] = WaiterAtExit(code) == WaiterDecisionRecordExit
		state.waiter[i] = dlWaiterDead
		state.waitingOn[i] = dlOpt[int]{}
		launch := state.waiterLaunch[i]
		if state.waiterLock[m.lockIndex(launch)].is(i) {
			state.waiterLock[m.lockIndex(launch)] = dlOpt[int]{}
		}
	case dlKillClient:
		state.faultClient = true
		state.deadStartupHeld = state.startupHeld
		if state.fenceOwner.is(dlFenceOwner{kind: dlFenceOwnerClient}) {
			state.fenceOwner = dlSome(dlFenceOwner{kind: dlFenceOwnerDeadClient})
		}
		if state.probeStoreHeld {
			state.probeStoreHeld = false
			state.deadStoreHeld = true
		}
		state.client = dlClientKilled
		if state.admission[state.currentLaunch] {
			state.deadAdmissionHeld = dlSome(state.currentLaunch)
		}
	case dlKillWaiter:
		i := action.index
		if !(state.secondClientStarted && state.currentLaunch == 0) &&
			state.waiterLaunch[i] == state.currentLaunch &&
			(i != 0 ||
				m.outcome == ServiceOutcomeAccepted ||
				(m.outcome == ServiceOutcomeUnknown && m.accepted && !m.fallbackMutant())) {
			state.reliedFault = true
		}
		if state.daemon[i] == dlDaemonAbsent {
			state.faultWaiterBefore = true
		} else {
			state.faultWaiterAfter = true
		}
		state.waiter[i] = dlWaiterDead
		state.waitingOn[i] = dlOpt[int]{}
		launch := state.waiterLaunch[i]
		if state.waiterLock[m.lockIndex(launch)].is(i) {
			state.waiterLock[m.lockIndex(launch)] = dlOpt[int]{}
		}
	case dlReleaseStore:
		i := action.index
		if state.metadataSource.is(i) {
			state.metadata = dlOpt[dlPidLaunch]{}
			state.metadataSource = dlOpt[int]{}
		}
		if state.sidecar.is(dlPidLaunch{pid: state.pid[i].value, launch: state.waiterLaunch[i]}) {
			state.sidecar = dlOpt[dlPidLaunch]{}
		}
		if state.store.is(i) {
			state.store = dlOpt[int]{}
		}
		state.daemon[i] = dlDaemonExiting
	case dlDaemonExits:
		i := action.index
		state.daemon[i] = dlDaemonDead
		state.pid[i] = dlOpt[uint8]{}
	case dlHangBoot:
		i := action.index
		state.hungBoot = dlSome(i)
		state.faultBootHang = true
		if !(state.secondClientStarted && state.currentLaunch == 0) &&
			state.waiterLaunch[i] == state.currentLaunch &&
			(i != 0 ||
				m.outcome == ServiceOutcomeAccepted ||
				(m.outcome == ServiceOutcomeUnknown && m.accepted && !m.fallbackMutant())) {
			state.reliedFault = true
		}
	case dlCrashDaemon:
		i := action.index
		if !(state.secondClientStarted && state.currentLaunch == 0) &&
			state.waiterLaunch[i] == state.currentLaunch &&
			(i != 0 ||
				m.outcome == ServiceOutcomeAccepted ||
				(m.outcome == ServiceOutcomeUnknown && m.accepted && !m.fallbackMutant())) {
			state.reliedFault = true
		}
		state.faultDaemon = true
		if state.hungBoot.is(i) {
			state.hungBoot = dlOpt[int]{}
		}
		state.daemon[i] = dlDaemonDead
		if state.store.is(i) {
			state.store = dlOpt[int]{}
		}
		state.exitCode[i] = dlOpt[int32]{}
		state.pid[i] = dlOpt[uint8]{}
	case dlStopWaitExpired:
		if !state.store.some {
			panic("the timed-out store is held")
		}
		owner := state.store.value
		if !state.hungBoot.is(owner) {
			panic(fmt.Sprintf("hung boot %v, want %d", state.hungBoot, owner))
		}
		if got := StopAfterProbe(StopProbeObservationStoreBusyTimedOut); got != StopProbeDecisionReportStillRunning {
			panic(fmt.Sprintf("stop after a timed-out probe: %v", got))
		}
		state.stopTarget = dlSome(owner)
		state.aliveWhenReported = true
		state.stopResult = dlSome(dlStopResultStillRunning)
		state.stop = dlStopReturned
		state.startupHeld = false
	case dlStopAbsent:
		state.stop = dlStopReturned
		state.stopResult = dlSome(dlStopResultAbsent)
		state.absentMask = dlExistingLaunchMask(&state)
	case dlBeginStop:
		state.startupHeld = true
		state.stopLaunchMask = dlExistingLaunchMask(&state)
		state.stopUnlinkMask = 0
		for launch := 0; launch < 3; launch++ {
			if state.admissionFile[launch] {
				state.stopUnlinkMask |= 1 << launch
			}
		}
		state.stop = dlStopUnlink
	case dlStopUnlinkAction:
		state.stopUnlinkMask &^= 1 << action.index
		state.admissionFile[action.index] = false
	case dlStopProceed:
		if state.metadata.some {
			if got := StopAfterProbe(StopProbeObservationMetadataAvailable); got != StopProbeDecisionContactDaemon {
				panic(fmt.Sprintf("stop with metadata: %v", got))
			}
			state.stopTarget = state.metadataSource
			state.stopMetadata = state.metadata
			state.stop = dlStopAsk
		} else {
			state.stop = dlStopProbe
		}
	case dlStopAcquireFence:
		state.fenceOwner = dlSome(dlFenceOwner{kind: dlFenceOwnerStop})
		state.stop = dlStopProbeFence
	case dlStopProbeStore:
		if state.store.some || state.deadStoreHeld || state.probeStoreHeld {
			if got := StopAfterProbe(StopProbeObservationStoreBusy); got != StopProbeDecisionWait {
				panic(fmt.Sprintf("stop on a busy store: %v", got))
			}
			state.fenceOwner = dlOpt[dlFenceOwner]{}
			state.stop = dlStopAwait
		} else {
			state.stopStoreHeld = true
			state.stop = dlStopProbeStoreHeld
		}
	case dlStopReleaseStore:
		state.stopStoreHeld = false
		state.stop = dlStopProbeFenceOnly
	case dlStopReleaseFence:
		if got := StopAfterProbe(StopProbeObservationStoreFree); got != StopProbeDecisionReportAbsent {
			panic(fmt.Sprintf("stop on a free store: %v", got))
		}
		state.fenceOwner = dlOpt[dlFenceOwner]{}
		state.stop = dlStopReturned
		state.stopResult = dlSome(dlStopResultAbsent)
		state.startupHeld = false
		state.absentMask = state.stopLaunchMask
	case dlAnswerStop:
		state.stopLaunch = dlOpt[int]{}
		if state.stopMetadata.some {
			state.stopLaunch = dlSome(state.stopMetadata.value.launch)
		}
		state.stop = dlStopRequest
	case dlNoAnswerStop:
		if m.mutant == dlMutantSidecar {
			state.stopLaunch = dlOpt[int]{}
			if state.sidecar.some && state.stopMetadata.some && state.stopMetadata.value.pid == state.sidecar.value.pid {
				state.stopLaunch = dlSome(state.sidecar.value.launch)
			}
		}
		state.stop = dlStopSignal
	case dlGracefulAccepted:
		if got := StopAfterRequest(StopRequestAccepted); got != StopRequestDecisionDrain {
			panic(fmt.Sprintf("stop after an accepted request: %v", got))
		}
		state.stop = dlStopDrain
	case dlGracefulRejected:
		if got := StopAfterRequest(StopRequestFailedForce); got != StopRequestDecisionForce {
			panic(fmt.Sprintf("stop after a rejected request: %v", got))
		}
		state.stop = dlStopSignal
	case dlGracefulExit:
		if state.stopTarget.some {
			target := state.stopTarget.value
			state.daemon[target] = dlDaemonShuttingDown
			state.exitCode[target] = dlSome(int32(0))
		}
	case dlSignal:
		if !m.ignoresSignal && state.store.some && state.stopMetadata.some &&
			state.pid[state.store.value].is(state.stopMetadata.value.pid) {
			i := state.store.value
			state.daemon[i] = dlDaemonShuttingDown
			state.exitCode[i] = dlSome(int32(0))
		}
		state.stop = dlStopObserve
	case dlObserveRunning:
		if m.mutant == dlMutantStopHung && state.stopLaunch.some {
			state.stopWaitedLaunch = state.stopLaunch
			state.stop = dlStopWait
		} else {
			if got := StopAfterSignal(StopObservationStillRunning); got != StopDecisionReportStillRunning {
				panic(fmt.Sprintf("stop on a running daemon: %v", got))
			}
			state.aliveWhenReported = true
			state.stopResult = dlSome(dlStopResultStillRunning)
			state.stop = dlStopReturned
			state.startupHeld = false
		}
	case dlObserveExit:
		if state.stopLaunch.some {
			launch := state.stopLaunch.value
			state.stopWaitedLaunch = dlSome(launch)
			if state.waiterLock[m.lockIndex(launch)].some {
				if got := StopAfterSignal(StopObservationExitedWaiterAlive); got != StopDecisionWaitForWaiter {
					panic(fmt.Sprintf("stop with a live waiter: %v", got))
				}
				state.stop = dlStopWait
			} else {
				if got := StopAfterSignal(StopObservationExitedWaiterGone); got != StopDecisionReportStopped {
					panic(fmt.Sprintf("stop with the waiter gone: %v", got))
				}
				state.stopResult = dlSome(dlStopResultStopped)
				state.stop = dlStopReturned
				state.startupHeld = false
			}
		} else {
			if got := StopAfterSignal(StopObservationExitedWithoutLaunch); got != StopDecisionReportStoppedUnconfirmed {
				panic(fmt.Sprintf("stop without a launch: %v", got))
			}
			state.stopResult = dlSome(dlStopResultUnconfirmed)
			state.stop = dlStopReturned
			state.startupHeld = false
		}
	case dlWaitForWaiter:
		state.stopResult = dlSome(dlStopResultStopped)
		state.stop = dlStopReturned
		state.startupHeld = false
	}
	// Once fault injection is closed these budgets cannot affect any future
	// transition. Keep the historical waiter fault only for the focused
	// non-queuing mutant witness.
	if !state.faultsOpen {
		state.faultClient = false
		state.faultManager = false
		state.faultPidReuse = false
		state.faultWaiterAfter = false
		state.faultDaemon = false
		state.faultBootHang = false
		if m.mutant != dlMutantExitFallback {
			state.faultWaiterBefore = false
		}
	}
	// Only the first service launch queries the manager. Once the client
	// leaves that wait, these observations cannot affect a step.
	if state.currentLaunch != 0 ||
		state.client == dlClientReady || state.client == dlClientFailed || state.client == dlClientKilled {
		state.managerReachable = true
		state.latestUnknown = false
	}
	for i := 0; i < 4; i++ {
		if state.waiter[i] == dlWaiterDead {
			state.exitCode[i] = dlOpt[int32]{}
			state.exitRecorded[i] = false
			state.waiterStartedBeforeStopReturn[i] = false
		}
		if state.daemon[i] == dlDaemonDead {
			state.admitted[i] = false
			if state.waiter[i] == dlWaiterDead {
				state.waiterStartedAfterEnd[i] = false
			}
		}
	}
	dlNormalizePids(&state)
	return state, true
}

func (m dlComposed) system() *modelcheck.System[dlState] {
	sys := modelcheck.New(m.InitStates()...).Actor(m).Acyclic("acyclic")
	dlInvariant(sys, "no_late_server_after_absent_stop", func(state dlState) bool {
		for i := 0; i < 4; i++ {
			if state.absentMask&(1<<state.waiterLaunch[i]) != 0 && state.daemon[i] == dlDaemonServing {
				return false
			}
		}
		return true
	})
	dlInvariant(sys, "one_server", func(state dlState) bool {
		serving := 0
		for _, daemon := range state.daemon {
			if daemon == dlDaemonServing {
				serving++
			}
		}
		return serving <= 1
	})
	dlInvariant(sys, "fence", func(state dlState) bool {
		for i := 0; i < 4; i++ {
			if state.daemon[i] == dlDaemonServing && !state.admitted[i] {
				return false
			}
		}
		return true
	})
	dlInvariant(sys, "late_waiters_harmless", func(state dlState) bool {
		for i := 0; i < 4; i++ {
			if state.waiterStartedAfterEnd[i] && state.daemon[i] == dlDaemonServing {
				return false
			}
		}
		return true
	})
	dlInvariant(sys, "launches_independent", func(state dlState) bool {
		for i := 0; i < 4; i++ {
			if state.waitingOn[i].some && state.waitingOn[i].value != state.waiterLaunch[i] {
				return false
			}
		}
		return true
	})
	dlInvariant(sys, "own_launch", func(state dlState) bool {
		return !state.stopWaitedLaunch.some ||
			(state.stopTarget.some && state.stopWaitedLaunch.is(state.waiterLaunch[state.stopTarget.value]))
	})
	dlInvariant(sys, "truthful_confirmed_stop", func(state dlState) bool {
		if !state.stopResult.is(dlStopResultStopped) {
			return true
		}
		if !(state.stopTarget.some && state.daemon[state.stopTarget.value] == dlDaemonDead && state.stopLaunch.some) {
			return false
		}
		id := state.stopLaunch.value
		for i := 0; i < 4; i++ {
			if state.waiterLaunch[i] == id &&
				state.waiterStartedBeforeStopReturn[i] &&
				(state.waiter[i] == dlWaiterStarting || state.waiter[i] == dlWaiterRunning) {
				return false
			}
		}
		return true
	})
	dlInvariant(sys, "truthful_unconfirmed_stop", func(state dlState) bool {
		return !state.stopResult.is(dlStopResultUnconfirmed) ||
			(!state.stopLaunch.some &&
				state.stopTarget.some && state.daemon[state.stopTarget.value] == dlDaemonDead)
	})
	dlInvariant(sys, "truthful_still_running", func(state dlState) bool {
		return !state.stopResult.is(dlStopResultStillRunning) || state.aliveWhenReported
	})
	dlInvariant(sys, "launch_succeeds", func(state dlState) bool {
		return !m.terminal(state) ||
			state.client != dlClientFailed ||
			state.reliedFault ||
			state.timedOutWhilePending ||
			(state.currentLaunch == 0 && m.outcome == ServiceOutcomeUnknown && !m.accepted)
	})
	dlInvariant(sys, "everyone_settles", func(state dlState) bool {
		if !m.terminal(state) {
			return true
		}
		if !(state.client == dlClientReady || state.client == dlClientFailed || state.client == dlClientKilled) {
			return false
		}
		if !(state.stop == dlStopNotStarted || state.stop == dlStopReturned) {
			return false
		}
		for _, waiting := range state.waitingOn {
			if waiting.some {
				return false
			}
		}
		return true
	})
	return sys
}

// dlRun applies actions in order to state, failing the test when one is not
// enabled where it is applied.
func dlRun(t *testing.T, model dlComposed, state dlState, actions ...dlAction) dlState {
	t.Helper()
	for _, action := range actions {
		dlRequireEnabled(t, model, state, action)
		state, _ = model.NextState(state, action)
	}
	return state
}

func dlRequireEnabled(t *testing.T, model dlComposed, state dlState, action dlAction) {
	t.Helper()
	for _, enabled := range model.Actions(state) {
		if enabled == action {
			return
		}
	}
	t.Fatalf("%v is not enabled in %+v", action, state)
}

func dlRequireDisabled(t *testing.T, model dlComposed, state dlState, action dlAction) {
	t.Helper()
	for _, enabled := range model.Actions(state) {
		if enabled == action {
			t.Fatalf("%v is enabled in %+v", action, state)
		}
	}
}

func TestDaemonLaunchAtomicFenceStillAllowsPostFenceKillRace(t *testing.T) {
	model := dlComposed{
		mutant:                    dlMutantNone,
		faultMask:                 1,
		managerInitiallyReachable: true,
		preflightEnabled:          false,
		outcome:                   ServiceOutcomeRejected,
	}
	states := model.InitStates()
	state := states[len(states)-1]
	for _, action := range []dlAction{
		dlPlain(dlServiceReply),
		dlIndexed(dlWaiterStarts, 1),
		dlSpawnAction(1, 0),
		dlIndexed(dlAcquireDaemonFence, 1),
		dlIndexed(dlAcquireStore, 1),
		dlIndexed(dlFence, 1),
		dlPlain(dlKillClient),
		dlPlain(dlReleaseDeadStartup),
		dlPlain(dlStartSecondClient),
		dlIndexed(dlCleanup, 0),
		dlIndexed(dlCleanup, 3),
		dlPlain(dlFinishLaunch),
		dlIndexed(dlWaiterStarts, 2),
		dlSpawnAction(2, 1),
		dlIndexed(dlAcquireDaemonFence, 2),
		dlIndexed(dlAcquireStore, 2),
		dlIndexed(dlWaiterExits, 2),
		dlPlain(dlObserveWaiterDead),
	} {
		state = dlRun(t, model, state, action)
		if action == dlIndexed(dlAcquireStore, 2) && state.exitCode[2] != dlSome(int32(75)) {
			t.Fatalf("exit code %+v, want 75", state.exitCode[2])
		}
	}
	if state.daemon[1] != dlDaemonBooting {
		t.Fatalf("daemon 1 is %v", state.daemon[1])
	}
	if state.store != dlSome(1) {
		t.Fatalf("store %+v", state.store)
	}
	if state.exitCode[2].some { // waiter observed the 75 exit
		t.Fatalf("exit code %+v", state.exitCode[2])
	}
	if state.client != dlClientFailed {
		t.Fatalf("client %v", state.client)
	}
	if state.reliedFault {
		t.Fatal("relied on a fault")
	}
	if state.timedOutWhilePending {
		t.Fatal("timed out while pending")
	}
}

func TestDaemonLaunchStopWaitsPastStoreRelease(t *testing.T) {
	model := dlComposed{
		mutant:                    dlMutantNone,
		faultMask:                 0,
		managerInitiallyReachable: true,
		preflightEnabled:          true,
		outcome:                   ServiceOutcomeAccepted,
		accepted:                  true,
		acceptedPidKnown:          true,
	}
	states := model.InitStates()
	state := states[len(states)-1]
	state = dlRun(t, model, state,
		dlPlain(dlEndFaultWindow),
		dlPlain(dlServiceReply),
		dlPlain(dlServiceStarts),
		dlIndexed(dlWaiterStarts, 0),
		dlSpawnAction(0, 0),
		dlIndexed(dlAcquireDaemonFence, 0),
		dlIndexed(dlAcquireStore, 0),
		dlIndexed(dlFence, 0),
		dlIndexed(dlPublishSidecar, 0),
		dlIndexed(dlPublish, 0),
		dlPlain(dlReady),
		dlPlain(dlBeginStop),
		dlIndexed(dlStopUnlinkAction, 0),
		dlPlain(dlStopProceed),
		dlPlain(dlAnswerStop),
		dlPlain(dlGracefulAccepted),
		dlPlain(dlGracefulExit),
		dlIndexed(dlReleaseStore, 0),
	)
	if state.store.some {
		t.Fatalf("store %+v", state.store)
	}
	if state.daemon[0] != dlDaemonExiting {
		t.Fatalf("daemon 0 is %v", state.daemon[0])
	}
	if state.stop != dlStopDrain {
		t.Fatalf("stop %v", state.stop)
	}
	dlRequireDisabled(t, model, state, dlPlain(dlObserveExit))
	state = dlRun(t, model, state,
		dlIndexed(dlDaemonExits, 0),
		dlPlain(dlObserveExit),
		dlIndexed(dlWaiterExits, 0),
		dlPlain(dlWaitForWaiter),
	)
	if !state.stopResult.is(dlStopResultStopped) {
		t.Fatalf("stop result %+v", state.stopResult)
	}
}

func dlCheckCandidate(t *testing.T, outcome ServiceOutcome, accepted, reachable, pidKnown, ignoresSignal bool) {
	t.Helper()
	t.Parallel()
	model := dlComposed{
		mutant:                    dlMutantNone,
		faultMask:                 127,
		managerInitiallyReachable: reachable,
		preflightEnabled:          true,
		outcome:                   outcome,
		accepted:                  accepted,
		acceptedPidKnown:          pidKnown,
		ignoresSignal:             ignoresSignal,
	}
	start := time.Now()
	res := model.system().Check(t, modelcheck.Options{MaxStates: 5_000_000})
	if res.Truncated {
		t.Error("exploration truncated")
	}
	t.Logf("outcome=%v accepted=%v reachable=%v pid_known=%v ignores=%v: %d states in %v", outcome, accepted, reachable, pidKnown, ignoresSignal, res.States, time.Since(start))
}

func TestDaemonLaunchRejected(t *testing.T) {
	dlCheckCandidate(t, ServiceOutcomeRejected, false, true, false, false)
}

func TestDaemonLaunchAcceptedUnknownPid(t *testing.T) {
	dlCheckCandidate(t, ServiceOutcomeAccepted, true, true, false, false)
}

func TestDaemonLaunchAcceptedKnownPid(t *testing.T) {
	dlCheckCandidate(t, ServiceOutcomeAccepted, true, true, true, false)
}

func TestDaemonLaunchAcceptedHung(t *testing.T) {
	dlCheckCandidate(t, ServiceOutcomeAccepted, true, true, false, true)
}

func TestDaemonLaunchUnknownUnreachableRejected(t *testing.T) {
	dlCheckCandidate(t, ServiceOutcomeUnknown, false, false, false, false)
}

func TestDaemonLaunchUnknownUnreachableAccepted(t *testing.T) {
	dlCheckCandidate(t, ServiceOutcomeUnknown, true, false, false, false)
}

func TestDaemonLaunchUnknownUnreachableHung(t *testing.T) {
	dlCheckCandidate(t, ServiceOutcomeUnknown, true, false, false, true)
}

func TestDaemonLaunchUnknownReachableRejected(t *testing.T) {
	dlCheckCandidate(t, ServiceOutcomeUnknown, false, true, false, false)
}

func TestDaemonLaunchUnknownReachableAccepted(t *testing.T) {
	dlCheckCandidate(t, ServiceOutcomeUnknown, true, true, false, false)
}

func TestDaemonLaunchHistoricalMutantsAreDetected(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		mutant        dlMutant
		outcome       ServiceOutcome
		accepted      bool
		reachable     bool
		ignoresSignal bool
		faultMask     uint8
		property      string
	}{
		{dlMutantQueueFallback, ServiceOutcomeUnknown, true, false, false, 0, "truthful_confirmed_stop"},
		{dlMutantExitFallback, ServiceOutcomeUnknown, true, false, false, 2, "launch_succeeds"},
		{dlMutantSharedWaiterLock, ServiceOutcomeAccepted, true, true, false, 1, "launches_independent"},
		{dlMutantWaiterAdmission, ServiceOutcomeUnknown, true, false, false, 1, "fence"},
		{dlMutantStopHung, ServiceOutcomeAccepted, true, true, true, 0, "everyone_settles"},
		{dlMutantSidecar, ServiceOutcomeRejected, false, true, false, 13, "own_launch"},
		{dlMutantNonAtomicFence, ServiceOutcomeRejected, false, true, false, 1, "launch_succeeds"},
		{dlMutantNoStopFence, ServiceOutcomeUnknown, true, false, false, 1, "no_late_server_after_absent_stop"},
		{dlMutantClientUnlinksAfterProbe, ServiceOutcomeUnknown, true, false, false, 1, "launch_succeeds"},
	} {
		t.Run(tc.mutant.String(), func(t *testing.T) {
			t.Parallel()
			model := dlComposed{
				mutant:                    tc.mutant,
				faultMask:                 tc.faultMask,
				managerInitiallyReachable: tc.reachable,
				preflightEnabled:          true,
				outcome:                   tc.outcome,
				accepted:                  tc.accepted,
				acceptedPidKnown:          true,
				ignoresSignal:             tc.ignoresSignal,
			}
			start := time.Now()
			res := model.system().Explore(modelcheck.Options{MaxStates: 5_000_000})
			if res.Truncated {
				t.Fatal("exploration truncated")
			}
			if v, ok := res.Violation("acyclic"); ok {
				t.Error(modelcheck.FormatViolation(v))
			}
			v, ok := res.Violation(tc.property)
			if !ok {
				t.Errorf("mutant did not violate %s", tc.property)
			} else {
				t.Logf("%v: %d states in %v: %s", tc.mutant, res.States, time.Since(start), modelcheck.FormatViolation(v))
			}
		})
	}
}

func TestDaemonLaunchUnknownUnacceptedFailsVisibly(t *testing.T) {
	for _, reachable := range []bool{true, false} {
		model := dlComposed{
			mutant:                    dlMutantNone,
			faultMask:                 0,
			managerInitiallyReachable: reachable,
			preflightEnabled:          true,
			outcome:                   ServiceOutcomeUnknown,
			accepted:                  false,
			acceptedPidKnown:          false,
		}
		states := model.InitStates()
		state := states[len(states)-1]
		actions := []dlAction{dlPlain(dlServiceReply), dlPlain(dlDeadline)}
		if reachable {
			actions = []dlAction{dlPlain(dlServiceReply), dlPlain(dlQueryGone)}
		}
		state = dlRun(t, model, state, actions...)
		if state.client != dlClientFailed {
			t.Fatalf("reachable=%v: client %v", reachable, state.client)
		}
	}
}

func TestDaemonLaunchPreflightWaitsForReadinessOrStoreRelease(t *testing.T) {
	model := dlComposed{
		mutant:                    dlMutantNone,
		faultMask:                 9,
		managerInitiallyReachable: true,
		preflightEnabled:          true,
		outcome:                   ServiceOutcomeRejected,
	}
	states := model.InitStates()
	state := states[len(states)-1]
	state = dlRun(t, model, state,
		dlPlain(dlServiceReply),
		dlIndexed(dlWaiterStarts, 1),
		dlSpawnAction(1, 0),
		dlIndexed(dlAcquireDaemonFence, 1),
		dlIndexed(dlAcquireStore, 1),
		dlIndexed(dlFence, 1),
		dlPlain(dlKillClient),
		dlPlain(dlReleaseDeadStartup),
		dlPlain(dlStartSecondClient),
		dlIndexed(dlUnlinkAdmission, 0),
		dlPlain(dlFinishClientUnlink),
		dlPlain(dlAcquireProbeFence),
		dlPlain(dlProbeStore),
	)
	if state.client != dlClientWaitPrior {
		t.Fatalf("client %v", state.client)
	}

	ready := dlRun(t, model, state,
		dlIndexed(dlPublishSidecar, 1),
		dlIndexed(dlPublish, 1),
		dlPlain(dlUsePrior),
	)
	if ready.client != dlClientReady {
		t.Fatalf("client %v", ready.client)
	}

	state = dlRun(t, model, state,
		dlIndexed(dlCrashDaemon, 1),
		dlPlain(dlAcquireProbeFence),
		dlPlain(dlProbeStore),
		dlPlain(dlReleaseProbeStore),
		dlPlain(dlReleaseProbeFence),
	)
	if state.client != dlClientCreating {
		t.Fatalf("client %v", state.client)
	}
}

func TestDaemonLaunchLateAcceptedUnitIsFencedAfterDeadline(t *testing.T) {
	model := dlComposed{
		mutant:                    dlMutantNone,
		faultMask:                 0,
		managerInitiallyReachable: false,
		preflightEnabled:          true,
		outcome:                   ServiceOutcomeUnknown,
		accepted:                  true,
		acceptedPidKnown:          false,
	}
	states := model.InitStates()
	state := states[len(states)-1]
	state = dlRun(t, model, state,
		dlPlain(dlEndFaultWindow),
		dlPlain(dlServiceReply),
		dlPlain(dlDeadline),
		dlPlain(dlServiceStarts),
		dlIndexed(dlWaiterStarts, 0),
		dlSpawnAction(0, 0),
		dlIndexed(dlAcquireDaemonFence, 0),
	)
	if state.client != dlClientFailed {
		t.Fatalf("client %v", state.client)
	}
	if state.exitCode[0] != dlSome(int32(76)) {
		t.Fatalf("exit code %+v", state.exitCode[0])
	}
	if state.store.some {
		t.Fatalf("store %+v", state.store)
	}
	if state.daemon[0] != dlDaemonDead {
		t.Fatalf("daemon 0 is %v", state.daemon[0])
	}
}

func TestDaemonLaunchUnknownAcceptedReachesReadyWithManagerUnreachable(t *testing.T) {
	model := dlComposed{
		mutant:                    dlMutantNone,
		faultMask:                 0,
		managerInitiallyReachable: false,
		preflightEnabled:          true,
		outcome:                   ServiceOutcomeUnknown,
		accepted:                  true,
		acceptedPidKnown:          false,
	}
	states := model.InitStates()
	state := states[len(states)-1]
	state = dlRun(t, model, state,
		dlPlain(dlEndFaultWindow),
		dlPlain(dlServiceReply),
		dlPlain(dlServiceStarts),
		dlIndexed(dlWaiterStarts, 0),
		dlSpawnAction(0, 0),
		dlIndexed(dlAcquireDaemonFence, 0),
		dlIndexed(dlAcquireStore, 0),
		dlIndexed(dlFence, 0),
		dlIndexed(dlPublishSidecar, 0),
		dlIndexed(dlPublish, 0),
		dlPlain(dlReady),
	)
	if state.client != dlClientReady {
		t.Fatalf("client %v", state.client)
	}
	if state.daemon[0] != dlDaemonServing {
		t.Fatalf("daemon 0 is %v", state.daemon[0])
	}
}

func TestDaemonLaunchKilledPreflightReleasesLocksInAnyOrder(t *testing.T) {
	model := dlComposed{
		mutant:                    dlMutantNone,
		faultMask:                 1,
		managerInitiallyReachable: true,
		preflightEnabled:          true,
		outcome:                   ServiceOutcomeRejected,
	}
	state := model.InitStates()[0]
	state = dlRun(t, model, state,
		dlPlain(dlFinishClientUnlink),
		dlPlain(dlAcquireProbeFence),
		dlPlain(dlProbeStore),
		dlPlain(dlKillClient),
		dlPlain(dlReleaseDeadStartup),
		dlPlain(dlStartSecondClient),
		dlPlain(dlFinishClientUnlink),
		dlPlain(dlReleaseDeadFence),
		dlPlain(dlAcquireProbeFence),
		dlPlain(dlProbeStore),
	)
	if state.client != dlClientWaitPrior {
		t.Fatalf("client %v", state.client)
	}
	if !state.deadStoreHeld {
		t.Fatal("the dead client's store lock is not held")
	}
	state = dlRun(t, model, state,
		dlPlain(dlReleaseDeadStore),
		dlPlain(dlAcquireProbeFence),
		dlPlain(dlProbeStore),
		dlPlain(dlReleaseProbeStore),
		dlPlain(dlReleaseProbeFence),
	)
	if state.client != dlClientCreating {
		t.Fatalf("client %v", state.client)
	}
}

func TestDaemonLaunchRechecksAdmissionAfterClientIsKilled(t *testing.T) {
	model := dlComposed{
		mutant:                    dlMutantNone,
		faultMask:                 1,
		managerInitiallyReachable: true,
		preflightEnabled:          true,
		outcome:                   ServiceOutcomeAccepted,
		accepted:                  true,
		acceptedPidKnown:          true,
	}
	states := model.InitStates()
	state := states[len(states)-1]
	state = dlRun(t, model, state,
		dlPlain(dlServiceReply),
		dlPlain(dlServiceStarts),
		dlIndexed(dlWaiterStarts, 0),
		dlSpawnAction(0, 0),
		dlIndexed(dlAcquireDaemonFence, 0),
		dlPlain(dlKillClient),
		dlPlain(dlReleaseDeadStartup),
		dlPlain(dlStartSecondClient),
		dlIndexed(dlUnlinkAdmission, 0),
		dlPlain(dlFinishClientUnlink),
	)
	dlRequireDisabled(t, model, state, dlPlain(dlAcquireProbeFence))
	state = dlRun(t, model, state,
		dlIndexed(dlAcquireStore, 0),
		dlPlain(dlReleaseDeadAdmission),
		dlIndexed(dlFence, 0),
	)
	if state.exitCode[0] != dlSome(int32(76)) {
		t.Fatalf("exit code %+v", state.exitCode[0])
	}
	if state.store.some {
		t.Fatalf("store %+v", state.store)
	}
	if state.fenceOwner.some {
		t.Fatalf("fence owner %+v", state.fenceOwner)
	}
}

func TestDaemonLaunchExpiredDaemonNeverProbesDeadClientsStoreLock(t *testing.T) {
	model := dlComposed{
		mutant:                    dlMutantNone,
		faultMask:                 1,
		managerInitiallyReachable: true,
		preflightEnabled:          true,
		outcome:                   ServiceOutcomeRejected,
	}
	state := model.InitStates()[1]
	state = dlRun(t, model, state,
		dlIndexed(dlUnlinkAdmission, 0),
		dlPlain(dlFinishClientUnlink),
		dlPlain(dlAcquireProbeFence),
		dlPlain(dlProbeStore),
		dlPlain(dlKillClient),
		dlPlain(dlReleaseDeadStartup),
		dlPlain(dlStartSecondClient),
		dlPlain(dlFinishClientUnlink),
		dlPlain(dlReleaseDeadFence),
		dlIndexed(dlAcquireDaemonFence, 0),
	)
	if !state.deadStoreHeld {
		t.Fatal("the dead client's store lock is not held")
	}
	if state.store.some {
		t.Fatalf("store %+v", state.store)
	}
	if state.daemon[0] != dlDaemonDead {
		t.Fatalf("daemon 0 is %v", state.daemon[0])
	}
	if state.exitCode[0] != dlSome(int32(76)) {
		t.Fatalf("exit code %+v", state.exitCode[0])
	}
}

func TestDaemonLaunchCanServeAfterAbsentStopDuringClientTeardown(t *testing.T) {
	model := dlComposed{
		mutant:                    dlMutantNoStopFence,
		faultMask:                 1,
		managerInitiallyReachable: false,
		preflightEnabled:          true,
		outcome:                   ServiceOutcomeUnknown,
		accepted:                  true,
		acceptedPidKnown:          false,
	}
	states := model.InitStates()
	state := states[len(states)-1]
	state = dlRun(t, model, state,
		dlPlain(dlServiceReply),
		dlPlain(dlKillClient),
		dlPlain(dlReleaseDeadStartup),
		dlPlain(dlStopAbsent),
		dlPlain(dlServiceStarts),
		dlIndexed(dlWaiterStarts, 0),
		dlSpawnAction(0, 0),
		dlIndexed(dlAcquireDaemonFence, 0),
		dlIndexed(dlAcquireStore, 0),
		dlIndexed(dlFence, 0),
		dlPlain(dlReleaseDeadAdmission),
		dlIndexed(dlPublishSidecar, 0),
		dlIndexed(dlPublish, 0),
	)
	if !state.stopResult.is(dlStopResultAbsent) {
		t.Fatalf("stop result %+v", state.stopResult)
	}
	if state.daemon[0] != dlDaemonServing {
		t.Fatalf("daemon 0 is %v", state.daemon[0])
	}
	if state.absentMask&1 == 0 {
		t.Fatalf("absent mask %d", state.absentMask)
	}
}

func TestDaemonLaunchStopReportsHungBootWithoutMetadata(t *testing.T) {
	model := dlComposed{
		mutant:                    dlMutantNone,
		faultMask:                 64,
		managerInitiallyReachable: true,
		preflightEnabled:          true,
		outcome:                   ServiceOutcomeAccepted,
		accepted:                  true,
		acceptedPidKnown:          true,
	}
	states := model.InitStates()
	state := states[len(states)-1]
	state = dlRun(t, model, state,
		dlPlain(dlServiceReply),
		dlPlain(dlServiceStarts),
		dlIndexed(dlWaiterStarts, 0),
		dlSpawnAction(0, 0),
		dlIndexed(dlAcquireDaemonFence, 0),
		dlIndexed(dlAcquireStore, 0),
		dlIndexed(dlFence, 0),
		dlIndexed(dlHangBoot, 0),
		dlPlain(dlDeadline),
		dlPlain(dlBeginStop),
		dlIndexed(dlStopUnlinkAction, 0),
		dlPlain(dlStopProceed),
		dlPlain(dlStopAcquireFence),
		dlPlain(dlStopProbeStore),
		dlPlain(dlStopWaitExpired),
	)
	if !state.stopResult.is(dlStopResultStillRunning) {
		t.Fatalf("stop result %+v", state.stopResult)
	}
	if state.store != dlSome(0) {
		t.Fatalf("store %+v", state.store)
	}
	if state.daemon[0] != dlDaemonBooting {
		t.Fatalf("daemon 0 is %v", state.daemon[0])
	}
	if state.fenceOwner.some {
		t.Fatalf("fence owner %+v", state.fenceOwner)
	}
}

func (s dlState) Clone() dlState { return s }
func (s dlState) Key() string {
	b := make([]byte, 0, 2048)
	b = append(b, "client= "...)
	b = strconv.AppendInt(b, int64(s.client), 10)
	b = append(b, '\n')
	b = append(b, "currentLaunch= "...)
	b = strconv.AppendInt(b, int64(s.currentLaunch), 10)
	b = append(b, '\n')
	b = append(b, "cleanupMask= "...)
	b = strconv.AppendInt(b, int64(s.cleanupMask), 10)
	b = append(b, '\n')
	b = append(b, "clientUnlinkMask= "...)
	b = strconv.AppendInt(b, int64(s.clientUnlinkMask), 10)
	b = append(b, '\n')
	b = append(b, "admission[0]= "...)
	b = strconv.AppendBool(b, s.admission[0])
	b = append(b, '\n')
	b = append(b, "admission[1]= "...)
	b = strconv.AppendBool(b, s.admission[1])
	b = append(b, '\n')
	b = append(b, "admission[2]= "...)
	b = strconv.AppendBool(b, s.admission[2])
	b = append(b, '\n')
	b = append(b, "admissionFile[0]= "...)
	b = strconv.AppendBool(b, s.admissionFile[0])
	b = append(b, '\n')
	b = append(b, "admissionFile[1]= "...)
	b = strconv.AppendBool(b, s.admissionFile[1])
	b = append(b, '\n')
	b = append(b, "admissionFile[2]= "...)
	b = strconv.AppendBool(b, s.admissionFile[2])
	b = append(b, '\n')
	b = append(b, "waiterFile[0]= "...)
	b = strconv.AppendBool(b, s.waiterFile[0])
	b = append(b, '\n')
	b = append(b, "waiterFile[1]= "...)
	b = strconv.AppendBool(b, s.waiterFile[1])
	b = append(b, '\n')
	b = append(b, "waiterFile[2]= "...)
	b = strconv.AppendBool(b, s.waiterFile[2])
	b = append(b, '\n')
	b = append(b, "servicePending= "...)
	b = strconv.AppendBool(b, s.servicePending)
	b = append(b, '\n')
	b = append(b, "managerReachable= "...)
	b = strconv.AppendBool(b, s.managerReachable)
	b = append(b, '\n')
	b = append(b, "latestUnknown= "...)
	b = strconv.AppendBool(b, s.latestUnknown)
	b = append(b, '\n')
	b = append(b, "waiter[0]= "...)
	b = strconv.AppendInt(b, int64(s.waiter[0]), 10)
	b = append(b, '\n')
	b = append(b, "waiter[1]= "...)
	b = strconv.AppendInt(b, int64(s.waiter[1]), 10)
	b = append(b, '\n')
	b = append(b, "waiter[2]= "...)
	b = strconv.AppendInt(b, int64(s.waiter[2]), 10)
	b = append(b, '\n')
	b = append(b, "waiter[3]= "...)
	b = strconv.AppendInt(b, int64(s.waiter[3]), 10)
	b = append(b, '\n')
	b = append(b, "daemon[0]= "...)
	b = strconv.AppendInt(b, int64(s.daemon[0]), 10)
	b = append(b, '\n')
	b = append(b, "daemon[1]= "...)
	b = strconv.AppendInt(b, int64(s.daemon[1]), 10)
	b = append(b, '\n')
	b = append(b, "daemon[2]= "...)
	b = strconv.AppendInt(b, int64(s.daemon[2]), 10)
	b = append(b, '\n')
	b = append(b, "daemon[3]= "...)
	b = strconv.AppendInt(b, int64(s.daemon[3]), 10)
	b = append(b, '\n')
	b = append(b, "admitted[0]= "...)
	b = strconv.AppendBool(b, s.admitted[0])
	b = append(b, '\n')
	b = append(b, "admitted[1]= "...)
	b = strconv.AppendBool(b, s.admitted[1])
	b = append(b, '\n')
	b = append(b, "admitted[2]= "...)
	b = strconv.AppendBool(b, s.admitted[2])
	b = append(b, '\n')
	b = append(b, "admitted[3]= "...)
	b = strconv.AppendBool(b, s.admitted[3])
	b = append(b, '\n')
	b = append(b, "exitCode[0]= "...)
	b = strconv.AppendBool(b, s.exitCode[0].some)
	b = append(b, '/')
	b = strconv.AppendInt(b, int64(s.exitCode[0].value), 10)
	b = append(b, '\n')
	b = append(b, "exitCode[1]= "...)
	b = strconv.AppendBool(b, s.exitCode[1].some)
	b = append(b, '/')
	b = strconv.AppendInt(b, int64(s.exitCode[1].value), 10)
	b = append(b, '\n')
	b = append(b, "exitCode[2]= "...)
	b = strconv.AppendBool(b, s.exitCode[2].some)
	b = append(b, '/')
	b = strconv.AppendInt(b, int64(s.exitCode[2].value), 10)
	b = append(b, '\n')
	b = append(b, "exitCode[3]= "...)
	b = strconv.AppendBool(b, s.exitCode[3].some)
	b = append(b, '/')
	b = strconv.AppendInt(b, int64(s.exitCode[3].value), 10)
	b = append(b, '\n')
	b = append(b, "exitRecorded[0]= "...)
	b = strconv.AppendBool(b, s.exitRecorded[0])
	b = append(b, '\n')
	b = append(b, "exitRecorded[1]= "...)
	b = strconv.AppendBool(b, s.exitRecorded[1])
	b = append(b, '\n')
	b = append(b, "exitRecorded[2]= "...)
	b = strconv.AppendBool(b, s.exitRecorded[2])
	b = append(b, '\n')
	b = append(b, "exitRecorded[3]= "...)
	b = strconv.AppendBool(b, s.exitRecorded[3])
	b = append(b, '\n')
	b = append(b, "waiterStartedAfterEnd[0]= "...)
	b = strconv.AppendBool(b, s.waiterStartedAfterEnd[0])
	b = append(b, '\n')
	b = append(b, "waiterStartedAfterEnd[1]= "...)
	b = strconv.AppendBool(b, s.waiterStartedAfterEnd[1])
	b = append(b, '\n')
	b = append(b, "waiterStartedAfterEnd[2]= "...)
	b = strconv.AppendBool(b, s.waiterStartedAfterEnd[2])
	b = append(b, '\n')
	b = append(b, "waiterStartedAfterEnd[3]= "...)
	b = strconv.AppendBool(b, s.waiterStartedAfterEnd[3])
	b = append(b, '\n')
	b = append(b, "waiterStartedBeforeStopReturn[0]= "...)
	b = strconv.AppendBool(b, s.waiterStartedBeforeStopReturn[0])
	b = append(b, '\n')
	b = append(b, "waiterStartedBeforeStopReturn[1]= "...)
	b = strconv.AppendBool(b, s.waiterStartedBeforeStopReturn[1])
	b = append(b, '\n')
	b = append(b, "waiterStartedBeforeStopReturn[2]= "...)
	b = strconv.AppendBool(b, s.waiterStartedBeforeStopReturn[2])
	b = append(b, '\n')
	b = append(b, "waiterStartedBeforeStopReturn[3]= "...)
	b = strconv.AppendBool(b, s.waiterStartedBeforeStopReturn[3])
	b = append(b, '\n')
	b = append(b, "waiterLaunch[0]= "...)
	b = strconv.AppendInt(b, int64(s.waiterLaunch[0]), 10)
	b = append(b, '\n')
	b = append(b, "waiterLaunch[1]= "...)
	b = strconv.AppendInt(b, int64(s.waiterLaunch[1]), 10)
	b = append(b, '\n')
	b = append(b, "waiterLaunch[2]= "...)
	b = strconv.AppendInt(b, int64(s.waiterLaunch[2]), 10)
	b = append(b, '\n')
	b = append(b, "waiterLaunch[3]= "...)
	b = strconv.AppendInt(b, int64(s.waiterLaunch[3]), 10)
	b = append(b, '\n')
	b = append(b, "store= "...)
	b = strconv.AppendBool(b, s.store.some)
	b = append(b, '/')
	b = strconv.AppendInt(b, int64(s.store.value), 10)
	b = append(b, '\n')
	b = append(b, "fenceOwner= "...)
	b = strconv.AppendBool(b, s.fenceOwner.some)
	b = append(b, '/')
	b = strconv.AppendInt(b, int64(s.fenceOwner.value.kind), 10)
	b = append(b, '/')
	b = strconv.AppendInt(b, int64(s.fenceOwner.value.daemon), 10)
	b = append(b, '\n')
	b = append(b, "probeStoreHeld= "...)
	b = strconv.AppendBool(b, s.probeStoreHeld)
	b = append(b, '\n')
	b = append(b, "stopStoreHeld= "...)
	b = strconv.AppendBool(b, s.stopStoreHeld)
	b = append(b, '\n')
	b = append(b, "stopUnlinkMask= "...)
	b = strconv.AppendInt(b, int64(s.stopUnlinkMask), 10)
	b = append(b, '\n')
	b = append(b, "deadStoreHeld= "...)
	b = strconv.AppendBool(b, s.deadStoreHeld)
	b = append(b, '\n')
	b = append(b, "startupHeld= "...)
	b = strconv.AppendBool(b, s.startupHeld)
	b = append(b, '\n')
	b = append(b, "deadStartupHeld= "...)
	b = strconv.AppendBool(b, s.deadStartupHeld)
	b = append(b, '\n')
	b = append(b, "deadAdmissionHeld= "...)
	b = strconv.AppendBool(b, s.deadAdmissionHeld.some)
	b = append(b, '/')
	b = strconv.AppendInt(b, int64(s.deadAdmissionHeld.value), 10)
	b = append(b, '\n')
	b = append(b, "firstLaunchCreated= "...)
	b = strconv.AppendBool(b, s.firstLaunchCreated)
	b = append(b, '\n')
	b = append(b, "stop= "...)
	b = strconv.AppendInt(b, int64(s.stop), 10)
	b = append(b, '\n')
	b = append(b, "stopLaunch= "...)
	b = strconv.AppendBool(b, s.stopLaunch.some)
	b = append(b, '/')
	b = strconv.AppendInt(b, int64(s.stopLaunch.value), 10)
	b = append(b, '\n')
	b = append(b, "stopWaitedLaunch= "...)
	b = strconv.AppendBool(b, s.stopWaitedLaunch.some)
	b = append(b, '/')
	b = strconv.AppendInt(b, int64(s.stopWaitedLaunch.value), 10)
	b = append(b, '\n')
	b = append(b, "stopResult= "...)
	b = strconv.AppendBool(b, s.stopResult.some)
	b = append(b, '/')
	b = strconv.AppendInt(b, int64(s.stopResult.value), 10)
	b = append(b, '\n')
	b = append(b, "absentMask= "...)
	b = strconv.AppendInt(b, int64(s.absentMask), 10)
	b = append(b, '\n')
	b = append(b, "stopLaunchMask= "...)
	b = strconv.AppendInt(b, int64(s.stopLaunchMask), 10)
	b = append(b, '\n')
	b = append(b, "aliveWhenReported= "...)
	b = strconv.AppendBool(b, s.aliveWhenReported)
	b = append(b, '\n')
	b = append(b, "waiterLock[0]= "...)
	b = strconv.AppendBool(b, s.waiterLock[0].some)
	b = append(b, '/')
	b = strconv.AppendInt(b, int64(s.waiterLock[0].value), 10)
	b = append(b, '\n')
	b = append(b, "waiterLock[1]= "...)
	b = strconv.AppendBool(b, s.waiterLock[1].some)
	b = append(b, '/')
	b = strconv.AppendInt(b, int64(s.waiterLock[1].value), 10)
	b = append(b, '\n')
	b = append(b, "waiterLock[2]= "...)
	b = strconv.AppendBool(b, s.waiterLock[2].some)
	b = append(b, '/')
	b = strconv.AppendInt(b, int64(s.waiterLock[2].value), 10)
	b = append(b, '\n')
	b = append(b, "waitingOn[0]= "...)
	b = strconv.AppendBool(b, s.waitingOn[0].some)
	b = append(b, '/')
	b = strconv.AppendInt(b, int64(s.waitingOn[0].value), 10)
	b = append(b, '\n')
	b = append(b, "waitingOn[1]= "...)
	b = strconv.AppendBool(b, s.waitingOn[1].some)
	b = append(b, '/')
	b = strconv.AppendInt(b, int64(s.waitingOn[1].value), 10)
	b = append(b, '\n')
	b = append(b, "waitingOn[2]= "...)
	b = strconv.AppendBool(b, s.waitingOn[2].some)
	b = append(b, '/')
	b = strconv.AppendInt(b, int64(s.waitingOn[2].value), 10)
	b = append(b, '\n')
	b = append(b, "waitingOn[3]= "...)
	b = strconv.AppendBool(b, s.waitingOn[3].some)
	b = append(b, '/')
	b = strconv.AppendInt(b, int64(s.waitingOn[3].value), 10)
	b = append(b, '\n')
	b = append(b, "metadata= "...)
	b = strconv.AppendBool(b, s.metadata.some)
	b = append(b, '/')
	b = strconv.AppendInt(b, int64(s.metadata.value.pid), 10)
	b = append(b, '/')
	b = strconv.AppendInt(b, int64(s.metadata.value.launch), 10)
	b = append(b, '\n')
	b = append(b, "metadataSource= "...)
	b = strconv.AppendBool(b, s.metadataSource.some)
	b = append(b, '/')
	b = strconv.AppendInt(b, int64(s.metadataSource.value), 10)
	b = append(b, '\n')
	b = append(b, "stopTarget= "...)
	b = strconv.AppendBool(b, s.stopTarget.some)
	b = append(b, '/')
	b = strconv.AppendInt(b, int64(s.stopTarget.value), 10)
	b = append(b, '\n')
	b = append(b, "stopMetadata= "...)
	b = strconv.AppendBool(b, s.stopMetadata.some)
	b = append(b, '/')
	b = strconv.AppendInt(b, int64(s.stopMetadata.value.pid), 10)
	b = append(b, '/')
	b = strconv.AppendInt(b, int64(s.stopMetadata.value.launch), 10)
	b = append(b, '\n')
	b = append(b, "reliedFault= "...)
	b = strconv.AppendBool(b, s.reliedFault)
	b = append(b, '\n')
	b = append(b, "hungBoot= "...)
	b = strconv.AppendBool(b, s.hungBoot.some)
	b = append(b, '/')
	b = strconv.AppendInt(b, int64(s.hungBoot.value), 10)
	b = append(b, '\n')
	b = append(b, "faultBootHang= "...)
	b = strconv.AppendBool(b, s.faultBootHang)
	b = append(b, '\n')
	b = append(b, "timedOutWhilePending= "...)
	b = strconv.AppendBool(b, s.timedOutWhilePending)
	b = append(b, '\n')
	b = append(b, "sidecar= "...)
	b = strconv.AppendBool(b, s.sidecar.some)
	b = append(b, '/')
	b = strconv.AppendInt(b, int64(s.sidecar.value.pid), 10)
	b = append(b, '/')
	b = strconv.AppendInt(b, int64(s.sidecar.value.launch), 10)
	b = append(b, '\n')
	b = append(b, "pid[0]= "...)
	b = strconv.AppendBool(b, s.pid[0].some)
	b = append(b, '/')
	b = strconv.AppendInt(b, int64(s.pid[0].value), 10)
	b = append(b, '\n')
	b = append(b, "pid[1]= "...)
	b = strconv.AppendBool(b, s.pid[1].some)
	b = append(b, '/')
	b = strconv.AppendInt(b, int64(s.pid[1].value), 10)
	b = append(b, '\n')
	b = append(b, "pid[2]= "...)
	b = strconv.AppendBool(b, s.pid[2].some)
	b = append(b, '/')
	b = strconv.AppendInt(b, int64(s.pid[2].value), 10)
	b = append(b, '\n')
	b = append(b, "pid[3]= "...)
	b = strconv.AppendBool(b, s.pid[3].some)
	b = append(b, '/')
	b = strconv.AppendInt(b, int64(s.pid[3].value), 10)
	b = append(b, '\n')
	b = append(b, "faultsOpen= "...)
	b = strconv.AppendBool(b, s.faultsOpen)
	b = append(b, '\n')
	b = append(b, "secondClientStarted= "...)
	b = strconv.AppendBool(b, s.secondClientStarted)
	b = append(b, '\n')
	b = append(b, "reusedWaiterPid= "...)
	b = strconv.AppendBool(b, s.reusedWaiterPid.some)
	b = append(b, '/')
	b = strconv.AppendInt(b, int64(s.reusedWaiterPid.value), 10)
	b = append(b, '\n')
	b = append(b, "faultPidReuse= "...)
	b = strconv.AppendBool(b, s.faultPidReuse)
	b = append(b, '\n')
	b = append(b, "faultManager= "...)
	b = strconv.AppendBool(b, s.faultManager)
	b = append(b, '\n')
	b = append(b, "faultClient= "...)
	b = strconv.AppendBool(b, s.faultClient)
	b = append(b, '\n')
	b = append(b, "faultWaiterBefore= "...)
	b = strconv.AppendBool(b, s.faultWaiterBefore)
	b = append(b, '\n')
	b = append(b, "faultWaiterAfter= "...)
	b = strconv.AppendBool(b, s.faultWaiterAfter)
	b = append(b, '\n')
	b = append(b, "faultDaemon= "...)
	b = strconv.AppendBool(b, s.faultDaemon)
	b = append(b, '\n')
	return string(b)
}
func (m dlComposed) Name() string { return "launch" }
func (m dlComposed) Moves(s dlState) iter.Seq2[string, dlState] {
	return func(yield func(string, dlState) bool) {
		for _, action := range m.Actions(s) {
			if next, ok := m.NextState(s.Clone(), action); ok && !yield(action.String(), next) {
				return
			}
		}
	}
}
func (m dlComposed) terminal(s dlState) bool {
	for _, action := range m.Actions(s) {
		if _, ok := m.NextState(s, action); ok {
			return false
		}
	}
	return true
}
func dlInvariant(sys *modelcheck.System[dlState], name string, condition func(dlState) bool) {
	sys.Invariant(name, func(s dlState) error {
		if !condition(s) {
			return fmt.Errorf("condition failed")
		}
		return nil
	})
}
