// Port of mj-core/src/state/worker_restart_machine/model.rs.
//
// Bounded restart protocol: durable writes, process effects and reconnect.

package core

import (
	"fmt"
	"iter"

	"github.com/BrokkAi/mjolnir/go/internal/modelcheck"
	"testing"
)

type restartMutant int

const (
	restartMutantNone restartMutant = iota
	restartMutantBuild
	restartMutantPrepared
	restartMutantMove
	restartMutantSkipProbe
	restartMutantPreFailure
	restartMutantSameOpControllerSkipProbe
	restartMutantSameOpStagingDoubleStart
	restartMutantForeignTarget
	restartMutantPrematureReady
	restartMutantStartBeforeAwaitingReadiness
)

func (m restartMutant) String() string {
	return [...]string{
		"None", "Build", "Prepared", "Move", "SkipProbe", "PreFailure",
		"SameOpControllerSkipProbe", "SameOpStagingDoubleStart", "ForeignTarget",
		"PrematureReady", "StartBeforeAwaitingReadiness",
	}[m]
}

type restartWorker int

const (
	restartWorkerOld restartWorker = iota
	restartWorkerDead
	restartWorkerNew
)

// restartPhase is Option<Phase>.
type restartPhase struct {
	phase WorkerRestartMachinePhase
	some  bool
}

func restartSome(phase WorkerRestartMachinePhase) restartPhase {
	return restartPhase{phase: phase, some: true}
}

func (p restartPhase) is(phase WorkerRestartMachinePhase) bool { return p.some && p.phase == phase }

func (p restartPhase) pointer() *WorkerRestartMachinePhase {
	if !p.some {
		return nil
	}
	phase := p.phase
	return &phase
}

type restartState struct {
	effect                 WorkerRestartMachineEffect
	phase                  restartPhase
	worker                 restartWorker
	ready                  bool
	incompleteSeen         bool
	prematureSettlement    bool
	moveOwns               bool
	wrongBuild             bool
	wrongTarget            bool
	failure                bool
	emptyBuild             bool
	crashUsed              bool
	recovering             bool
	attemptedOther         bool
	otherAttempted         bool
	sameRetryUsed          bool
	probeReturn            WorkerRestartMachineEffect
	writeFailed            bool
	preFailure             bool
	failedStart            bool
	ambiguousStart         bool
	duplicateAfterAmbigous bool
	settled                bool
	accepted               bool
	activated              bool
	activatedFromPrepared  bool
	stopAfterPreFailure    bool
	unsafeEffect           bool
	wrongActivation        bool
	wrongTargetEffect      bool
	wrongTargetRetirement  bool
	preFailurePending      bool
}

type restartAction int

const (
	restartActionApply restartAction = iota
	restartActionCrash
	restartActionRecover
	restartActionOtherCaller
	restartActionSameOpControllerRetry
	restartActionSameOpStagingRetry
	restartActionObserve
	restartActionWorkerReady
	restartActionWorkerFailed
	restartActionDie
	restartActionPreFailure
	restartActionStartFailure
	restartActionAmbiguousStartFailure
	restartActionWriteFailure
)

func (a restartAction) String() string {
	return [...]string{
		"Apply", "Crash", "Recover", "OtherCaller", "SameOpControllerRetry",
		"SameOpStagingRetry", "Observe", "WorkerReady", "WorkerFailed", "Die",
		"PreFailure", "StartFailure", "AmbiguousStartFailure", "WriteFailure",
	}[a]
}

type restartModel struct {
	mutant restartMutant
}

// launchEffect: a successful launch gate records AwaitingReadiness before
// spawning.
func (m restartModel) launchEffect(phase restartPhase, same, probeLaunched bool) WorkerRestartMachineEffect {
	effect := WorkerRestartMachineLaunch(phase.pointer(), same, probeLaunched)
	if effect == WorkerRestartMachineEffectStartWorker && m.mutant != restartMutantStartBeforeAwaitingReadiness {
		return WorkerRestartMachineBeforeStartWorker()
	}
	return effect
}

func (m restartModel) InitStates() []restartState {
	var states []restartState
	for bits := 0; bits < 32; bits++ {
		// Move refusal has no other inputs; failure ignores the build.
		if !((bits&1 == 0 || bits == 1) && !(bits&8 != 0 && bits&2 != 0)) {
			continue
		}
		moveOwns := bits&1 != 0
		states = append(states, restartState{
			effect:                WorkerRestartMachineAdmission(moveOwns, false),
			phase:                 restartPhase{},
			worker:                restartWorkerOld,
			ready:                 true,
			moveOwns:              moveOwns,
			wrongBuild:            bits&2 != 0,
			wrongTarget:           bits&4 != 0,
			failure:               bits&8 != 0,
			emptyBuild:            bits&16 != 0,
			probeReturn:           WorkerRestartMachineEffectWait,
			activatedFromPrepared: false,
		})
	}
	return states
}

func (m restartModel) Actions(s restartState) []restartAction {
	var a []restartAction
	if s.settled {
		if s.worker == restartWorkerNew && !s.failedStart {
			a = append(a, restartActionDie)
		}
		return a
	}
	if s.recovering {
		return append(a, restartActionRecover)
	}
	if s.phase.some && !s.crashUsed {
		a = append(a, restartActionCrash)
	}
	if s.phase.some && s.worker != restartWorkerDead && !s.failedStart {
		a = append(a, restartActionDie)
	}
	if s.effect.Kind == WorkerRestartMachineEffectKindAdvancePhase && !s.writeFailed {
		a = append(a, restartActionWriteFailure)
	}
	if s.phase.some &&
		!s.otherAttempted &&
		s.effect != WorkerRestartMachineEffectProbeDeadAndSettle &&
		(s.crashUsed ||
			(s.phase.is(WorkerRestartMachinePhaseAwaitingReadiness) && s.effect == WorkerRestartMachineEffectWait)) {
		a = append(a, restartActionOtherCaller)
	}
	if (s.phase.is(WorkerRestartMachinePhaseSwapping) || s.phase.is(WorkerRestartMachinePhaseAwaitingReadiness)) &&
		s.effect == WorkerRestartMachineEffectWait &&
		!s.sameRetryUsed {
		a = append(a, restartActionSameOpControllerRetry, restartActionSameOpStagingRetry)
	}
	if s.phase.is(WorkerRestartMachinePhasePrepared) && !s.preFailure {
		a = append(a, restartActionPreFailure)
	}
	if s.effect == WorkerRestartMachineEffectStartWorker && !s.failedStart {
		a = append(a, restartActionStartFailure, restartActionAmbiguousStartFailure)
	}
	if s.worker == restartWorkerNew && !s.ready && !s.failure {
		a = append(a, restartActionWorkerReady)
		if s.effect == WorkerRestartMachineEffectWait {
			a = append(a, restartActionWorkerFailed)
		}
	}
	if s.effect == WorkerRestartMachineEffectWait && s.phase.some {
		if s.ready || s.failure || !s.incompleteSeen {
			a = append(a, restartActionObserve)
		}
	} else {
		a = append(a, restartActionApply)
	}
	return a
}

func (m restartModel) NextState(s restartState, action restartAction) (restartState, bool) {
	n := s
	switch action {
	case restartActionApply:
		effect := s.effect
		if m.mutant == restartMutantMove && s.effect == WorkerRestartMachineEffectRefuse && s.moveOwns {
			effect = WorkerRestartMachineEffectWriteIntent
		}
		switch effect {
		case WorkerRestartMachineEffectRefuse:
			n.settled = true
		case WorkerRestartMachineEffectWriteIntent:
			n.phase = restartSome(WorkerRestartMachinePhasePrepared)
			n.accepted = true
			n.effect = WorkerRestartMachineLaunch(n.phase.pointer(), true, false)
		case WorkerRestartMachineEffectAdvancePhase(WorkerRestartMachinePhaseSwapping):
			n.phase = restartSome(WorkerRestartMachinePhaseSwapping)
			if s.worker == restartWorkerDead {
				n.effect = m.launchEffect(n.phase, true, false)
			} else {
				n.effect = WorkerRestartMachinePreStop(true)
			}
		case WorkerRestartMachineEffectStopWorker:
			n.unsafeEffect = n.unsafeEffect || s.moveOwns ||
				(s.attemptedOther && s.worker != restartWorkerDead && !s.settled)
			n.stopAfterPreFailure = n.stopAfterPreFailure || s.preFailurePending
			n.worker = restartWorkerDead
			n.ambiguousStart = false
			n.effect = m.launchEffect(n.phase, true, false)
		case WorkerRestartMachineEffectStartWorker:
			n.duplicateAfterAmbigous = n.duplicateAfterAmbigous || (s.worker == restartWorkerNew && s.ambiguousStart)
			n.unsafeEffect = n.unsafeEffect || s.moveOwns || s.worker == restartWorkerNew
			n.worker = restartWorkerNew
			n.failure = false
			n.ready = false
			n.incompleteSeen = false
			if s.phase.is(WorkerRestartMachinePhaseSwapping) {
				n.effect = WorkerRestartMachineBeforeStartWorker()
			} else {
				n.effect = WorkerRestartMachineEffectWait
			}
		case WorkerRestartMachineEffectAdvancePhase(WorkerRestartMachinePhaseAwaitingReadiness):
			n.phase = restartSome(WorkerRestartMachinePhaseAwaitingReadiness)
			if s.worker == restartWorkerNew {
				n.effect = WorkerRestartMachineEffectWait
			} else {
				n.effect = WorkerRestartMachineEffectStartWorker
			}
		case WorkerRestartMachineEffectRetireIntent:
			n.phase = restartPhase{}
			n.settled = true
			n.preFailurePending = false
		case WorkerRestartMachineEffectActivateIntent:
			n.activatedFromPrepared = n.activatedFromPrepared || s.phase.is(WorkerRestartMachinePhasePrepared)
			n.phase = restartPhase{}
			n.settled = true
			n.activated = true
		case WorkerRestartMachineEffectProbeDeadAndSettle:
			n.attemptedOther = false
			if s.worker == restartWorkerDead {
				n.phase = restartPhase{}
				n.preFailurePending = false
				n.effect = WorkerRestartMachineLaunch(nil, true, false)
			} else {
				n.effect = s.probeReturn
			}
		default:
			return s, false
		}
	case restartActionCrash:
		n.crashUsed = true
		n.attemptedOther = false
		n.preFailurePending = false
		n.recovering = true
		n.effect = WorkerRestartMachineEffectWait
	case restartActionRecover:
		n.recovering = false
		liveness := "alive"
		if s.worker == restartWorkerDead {
			liveness = "dead"
		}
		switch WorkerRestartMachineRecoveryOf(liveness, s.phase.some, true) {
		case WorkerRestartMachineRecoveryDead:
			n.effect = WorkerRestartMachineLaunch(s.phase.pointer(), false, false)
		case WorkerRestartMachineRecoveryStarting:
			n.effect = WorkerRestartMachineEffectWait
		default:
			return s, false
		}
	case restartActionOtherCaller:
		n.attemptedOther = true
		n.otherAttempted = true
		n.probeReturn = s.effect
		if m.mutant == restartMutantSkipProbe {
			n.effect = WorkerRestartMachineEffectStopWorker
		} else {
			n.effect = WorkerRestartMachineLaunch(s.phase.pointer(), false, true)
		}
	case restartActionSameOpControllerRetry:
		n.sameRetryUsed = true
		n.attemptedOther = true
		n.probeReturn = s.effect
		if m.mutant == restartMutantSameOpControllerSkipProbe {
			n.effect = WorkerRestartMachineEffectStopWorker
		} else {
			n.effect = m.launchEffect(s.phase, true, true)
		}
	case restartActionSameOpStagingRetry:
		n.sameRetryUsed = true
		var decision WorkerRestartMachineEffect
		if m.mutant == restartMutantSameOpStagingDoubleStart {
			decision = WorkerRestartMachineEffectStartWorker
		} else {
			decision = m.launchEffect(s.phase, true, false)
		}
		// Refusal returns to the existing worker without settling it.
		if decision != WorkerRestartMachineEffectRefuse {
			n.effect = decision
		}
	case restartActionPreFailure:
		n.preFailure = true
		n.preFailurePending = true
		if m.mutant == restartMutantPreFailure {
			n.effect = WorkerRestartMachineEffectStopWorker
		} else {
			n.effect = WorkerRestartMachinePreStop(false)
		}
	case restartActionWriteFailure:
		n.writeFailed = true
		if s.phase.is(WorkerRestartMachinePhasePrepared) {
			n.preFailure = true
			n.preFailurePending = true
			n.effect = WorkerRestartMachinePreStop(false)
		} else {
			n.recovering = true
			n.effect = WorkerRestartMachineEffectWait
		}
	case restartActionAmbiguousStartFailure:
		n.failedStart = true
		n.ambiguousStart = true
		n.worker = restartWorkerNew
		n.failure = false
		n.ready = false
		n.incompleteSeen = false
		n.recovering = true
		n.effect = WorkerRestartMachineEffectWait
	case restartActionStartFailure:
		n.failedStart = true
		n.recovering = true
		n.effect = WorkerRestartMachineEffectWait
	case restartActionDie:
		n.settled = false
		n.attemptedOther = false
		n.preFailurePending = false
		n.worker = restartWorkerDead
		n.ambiguousStart = false
		n.ready = false
		n.failedStart = true
		n.recovering = true
	case restartActionWorkerReady:
		n.ready = true
	case restartActionWorkerFailed:
		n.failure = true
	case restartActionObserve:
		desired := "new"
		if s.emptyBuild {
			desired = ""
		}
		observed := "new"
		if s.worker == restartWorkerOld || s.wrongBuild {
			observed = "old"
		}
		phase := s.phase
		if m.mutant == restartMutantPrepared && s.phase.is(WorkerRestartMachinePhasePrepared) {
			phase = restartSome(WorkerRestartMachinePhaseSwapping)
		}
		reported := observed
		if m.mutant == restartMutantBuild {
			reported = "new"
		}
		out := WorkerRestartMachineStep(
			!s.wrongTarget || m.mutant == restartMutantForeignTarget,
			s.ready || m.mutant == restartMutantPrematureReady,
			s.failure,
			phase.pointer(),
			desired,
			&reported,
		)
		if !s.ready && !s.failure {
			n.incompleteSeen = true
			n.prematureSettlement = n.prematureSettlement || out != WorkerRestartMachineEffectWait
		}
		n.wrongTargetEffect = n.wrongTargetEffect ||
			(s.wrongTarget && (out == WorkerRestartMachineEffectActivateIntent || out == WorkerRestartMachineEffectRetireIntent))
		n.wrongTargetRetirement = n.wrongTargetRetirement ||
			(s.wrongTarget &&
				out == WorkerRestartMachineEffectRetireIntent &&
				(s.failure || (!s.emptyBuild && observed != "new")))
		switch out {
		case WorkerRestartMachineEffectWait:
			n.wrongTarget = false
		case WorkerRestartMachineEffectRetireIntent:
			n.effect = WorkerRestartMachineEffectRetireIntent
		case WorkerRestartMachineEffectActivateIntent:
			n.wrongActivation = n.wrongActivation ||
				s.failure || s.wrongTarget || (!s.emptyBuild && observed != "new")
			n.effect = WorkerRestartMachineEffectActivateIntent
		default:
			panic("observation returned an unrelated effect")
		}
	}
	return n, true
}

func (s restartState) Clone() restartState { return s }
func (s restartState) Key() string {
	return fmt.Sprintf("effect=%#v\nphase=%#v\nworker=%#v\nready=%#v\nincompleteSeen=%#v\nprematureSettlement=%#v\nmoveOwns=%#v\nwrongBuild=%#v\nwrongTarget=%#v\nfailure=%#v\nemptyBuild=%#v\ncrashUsed=%#v\nrecovering=%#v\nattemptedOther=%#v\notherAttempted=%#v\nsameRetryUsed=%#v\nprobeReturn=%#v\nwriteFailed=%#v\npreFailure=%#v\nfailedStart=%#v\nambiguousStart=%#v\nduplicateAfterAmbigous=%#v\nsettled=%#v\naccepted=%#v\nactivated=%#v\nactivatedFromPrepared=%#v\nstopAfterPreFailure=%#v\nunsafeEffect=%#v\nwrongActivation=%#v\nwrongTargetEffect=%#v\nwrongTargetRetirement=%#v\npreFailurePending=%#v\n", s.effect, s.phase, s.worker, s.ready, s.incompleteSeen, s.prematureSettlement, s.moveOwns, s.wrongBuild, s.wrongTarget, s.failure, s.emptyBuild, s.crashUsed, s.recovering, s.attemptedOther, s.otherAttempted, s.sameRetryUsed, s.probeReturn, s.writeFailed, s.preFailure, s.failedStart, s.ambiguousStart, s.duplicateAfterAmbigous, s.settled, s.accepted, s.activated, s.activatedFromPrepared, s.stopAfterPreFailure, s.unsafeEffect, s.wrongActivation, s.wrongTargetEffect, s.wrongTargetRetirement, s.preFailurePending)
}
func (m restartModel) Name() string { return "restart" }
func (m restartModel) Moves(s restartState) iter.Seq2[string, restartState] {
	return func(yield func(string, restartState) bool) {
		for _, action := range m.Actions(s) {
			if next, ok := m.NextState(s, action); ok && !yield(action.String(), next) {
				return
			}
		}
	}
}
func (m restartModel) system() *modelcheck.System[restartState] {
	sys := modelcheck.New(m.InitStates()...).Actor(m)
	add := func(name string, condition func(restartState) bool) {
		sys.Invariant(name, func(s restartState) error {
			if !condition(s) {
				return fmt.Errorf("%s", name)
			}
			return nil
		})
	}
	add("incomplete readiness", func(s restartState) bool { return !s.prematureSettlement })
	add("safe effects", func(s restartState) bool { return !s.unsafeEffect })
	add("ambiguous start", func(s restartState) bool { return !s.duplicateAfterAmbigous })
	add("build", func(s restartState) bool { return !s.wrongActivation })
	add("foreign target", func(s restartState) bool { return !s.wrongTargetEffect })
	add("foreign target retirement", func(s restartState) bool { return !s.wrongTargetRetirement })
	add("prepared", func(s restartState) bool { return !s.activatedFromPrepared })
	add("pre failure", func(s restartState) bool { return !s.stopAfterPreFailure })
	add("settles", func(s restartState) bool {
		for range m.Moves(s) {
			return true
		}
		return s.settled
	})
	return sys
}

func TestWorkerRestartMachineModel(t *testing.T) {
	t.Parallel()
	model := restartModel{mutant: restartMutantNone}
	res := model.system().Acyclic("acyclic").Check(t, modelcheck.Options{})
	if res.Truncated {
		t.Fatal("exploration truncated")
	}
}

func TestWorkerRestartMachineMutants(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		mutant   restartMutant
		property string
	}{
		{restartMutantBuild, "build"},
		{restartMutantPrepared, "prepared"},
		{restartMutantMove, "safe effects"},
		{restartMutantSkipProbe, "safe effects"},
		{restartMutantPreFailure, "pre failure"},
		{restartMutantSameOpControllerSkipProbe, "safe effects"},
		{restartMutantSameOpStagingDoubleStart, "safe effects"},
		{restartMutantForeignTarget, "foreign target"},
		{restartMutantPrematureReady, "incomplete readiness"},
		{restartMutantStartBeforeAwaitingReadiness, "safe effects"},
	} {
		res := (restartModel{mutant: tc.mutant}).system().Explore(modelcheck.Options{})
		if res.Truncated {
			t.Fatal("exploration truncated")
		}
		check := func(property string) {
			v, ok := res.Violation(property)
			if !ok {
				t.Errorf("%v: no violation of %s", tc.mutant, property)
			} else {
				t.Log(modelcheck.FormatViolation(v))
			}
		}
		check(tc.property)
		if tc.mutant == restartMutantStartBeforeAwaitingReadiness {
			check("ambiguous start")
		}
		if tc.mutant == restartMutantForeignTarget {
			check("foreign target retirement")
		}
	}
}
