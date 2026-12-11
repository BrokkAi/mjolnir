// Port of mj-core/src/state/handback_machine/handback_gate_model.rs.
//
// Concurrent handbacks, carried turn identity, and harness-started turns.

package core

import (
	"slices"
	"testing"
)

type hgState struct {
	faults               hbFaultBudget
	daemonUp             bool
	workerUp             bool
	firstReply           bool
	secondReply          bool
	firstAck             bool
	secondAck            bool
	harness              bool
	firstStarted         bool
	firstFinished        bool
	secondStarted        bool
	secondFinished       bool
	firstOriginRefused   bool
	secondPublishedEarly bool
	messages             uint8
}

type hgAction int

const (
	hgActionCrashDaemon hgAction = iota
	hgActionRestartDaemon
	hgActionCrashWorker
	hgActionRestartWorker
	hgActionFirstReply
	hgActionLoseFirstReply
	hgActionSecondReply
	hgActionLoseSecondReply
	hgActionStartFirst
	hgActionFinishFirst
	hgActionStartSecond
	hgActionFinishSecond
)

var hgAllActions = []hgAction{
	hgActionCrashDaemon, hgActionRestartDaemon, hgActionCrashWorker, hgActionRestartWorker,
	hgActionFirstReply, hgActionLoseFirstReply, hgActionSecondReply, hgActionLoseSecondReply,
	hgActionStartFirst, hgActionFinishFirst, hgActionStartSecond, hgActionFinishSecond,
}

func (a hgAction) requiredFaults() []hbFault {
	switch a {
	case hgActionCrashDaemon:
		return []hbFault{hbFaultDaemonCrash}
	case hgActionCrashWorker:
		return []hbFault{hbFaultWorkerCrash}
	case hgActionStartFirst:
		return []hbFault{hbFaultFirstHandback}
	case hgActionStartSecond:
		return []hbFault{hbFaultSecondHandback}
	default:
		return nil
	}
}

type hgMutant int

const (
	hgMutantNone hgMutant = iota
	hgMutantPerRequestGate
	hgMutantRawCommandID
	hgMutantNoHarnessOrigin
	hgMutantFinishStalls
)

type handbackGateModel struct {
	mutant hgMutant
}

func hgRoot(harness bool) string {
	if harness {
		return HarnessTurnID(7)
	}
	return "turn"
}

func hgRequest(commandID string) SubagentHandback {
	return SubagentHandback{CommandID: commandID, Message: "answer"}
}

func (m handbackGateModel) InitStates() []hgState {
	var required uint64
	for _, action := range hgAllActions {
		required |= hbFaultMask(action.requiredFaults()...)
	}
	var states []hgState
	for _, harness := range []bool{false, true} {
		for _, accepted := range []bool{false, true} {
			state := hgState{
				faults:        newHBFaultBudget(required, required),
				daemonUp:      true,
				workerUp:      true,
				firstReply:    accepted,
				harness:       harness,
				firstFinished: accepted,
			}
			if accepted {
				state.messages = 1
			}
			states = append(states, state)
		}
	}
	return states
}

func (m handbackGateModel) Actions(s hgState) []hgAction {
	var out []hgAction
	if s.daemonUp && s.faults.available(hbFaultDaemonCrash) {
		out = append(out, hgActionCrashDaemon)
	}
	if !s.daemonUp {
		out = append(out, hgActionRestartDaemon)
	}
	if s.workerUp && s.faults.available(hbFaultWorkerCrash) {
		out = append(out, hgActionCrashWorker)
	}
	if !s.workerUp {
		out = append(out, hgActionRestartWorker)
	}
	if s.daemonUp && s.workerUp && !s.firstAck && !s.firstStarted && !s.firstReply {
		out = append(out, hgActionStartFirst)
	}
	if s.workerUp && s.firstStarted {
		out = append(out, hgActionFinishFirst)
	}
	if s.daemonUp && s.workerUp && !s.secondAck && !s.secondStarted && !s.secondReply {
		out = append(out, hgActionStartSecond)
	}
	if s.workerUp && s.secondStarted {
		out = append(out, hgActionFinishSecond)
	}
	if s.daemonUp && s.firstReply {
		out = append(out, hgActionFirstReply)
		if s.faults.available(hbFaultFirstHandback) {
			out = append(out, hgActionLoseFirstReply)
		}
	}
	if s.daemonUp && s.secondReply {
		out = append(out, hgActionSecondReply)
		if s.faults.available(hbFaultSecondHandback) {
			out = append(out, hgActionLoseSecondReply)
		}
	}
	return out
}

func (m handbackGateModel) NextState(s hgState, action hgAction) (hgState, bool) {
	n := s
	switch action {
	case hgActionCrashDaemon:
		n.daemonUp = false
		n.firstReply = false
		n.secondReply = false
		n.faults.fire(hbFaultDaemonCrash)
	case hgActionRestartDaemon:
		n.daemonUp = true
	case hgActionCrashWorker:
		n.workerUp = false
		n.firstStarted = false
		n.secondStarted = false
		n.firstReply = false
		n.secondReply = false
		n.faults.fire(hbFaultWorkerCrash)
	case hgActionRestartWorker:
		n.workerUp = true
	case hgActionFirstReply:
		n.firstReply = false
		n.firstAck = true
	case hgActionSecondReply:
		n.secondReply = false
		n.secondAck = true
	case hgActionLoseFirstReply:
		n.firstReply = false
		n.faults.fire(hbFaultFirstHandback)
	case hgActionLoseSecondReply:
		n.secondReply = false
		n.faults.fire(hbFaultSecondHandback)
	// Endpoint owns one Tokio mutex per child; the mutant keys by request.
	case hgActionStartFirst:
		if s.secondStarted && m.mutant != hgMutantPerRequestGate {
			return hgState{}, false
		}
		n.firstStarted = true
	case hgActionStartSecond:
		if (!s.firstStarted && !s.firstFinished) || (s.firstStarted && m.mutant != hgMutantPerRequestGate) {
			return hgState{}, false
		}
		n.secondStarted = true
	case hgActionFinishFirst:
		if m.mutant == hgMutantFinishStalls {
			return hgState{}, false
		}
		n.firstFinished = true
		n.firstStarted = false
		n.firstReply = true
		if s.harness && m.mutant == hgMutantNoHarnessOrigin {
			n.firstOriginRefused = true
		} else {
			journal := NewRelaySnapshot("child")
			if s.messages != 0 {
				journal.RecordedHandbacks = append(journal.RecordedHandbacks, hgRequest(hgRoot(s.harness)))
			}
			request := hgRequest(hgRoot(s.harness))
			if RecordLocalHandback(&journal, &request, false).Admission == HandbackAdmissionRecord {
				n.messages++
			}
		}
	case hgActionFinishSecond:
		n.secondFinished = true
		n.secondStarted = false
		n.secondReply = true
		if s.firstStarted {
			n.secondPublishedEarly = true
		}
		base := hgRoot(s.harness)
		continued := RestartContinuationID(base)
		journal := NewRelaySnapshot("child")
		if s.messages != 0 {
			journal.RecordedHandbacks = append(journal.RecordedHandbacks, hgRequest(base))
		}
		next := hgRequest(continued)
		var admission HandbackAdmission
		if m.mutant == hgMutantRawCommandID {
			if slices.ContainsFunc(journal.RecordedHandbacks, func(old SubagentHandback) bool {
				return old.CommandID == next.CommandID
			}) {
				admission = HandbackAdmissionAlreadyDelivered
			} else {
				admission = HandbackAdmissionRecord
			}
		} else {
			admission = RecordLocalHandback(&journal, &next, false).Admission
		}
		if admission == HandbackAdmissionRecord {
			n.messages++
		}
	}
	return n, true
}

func (m handbackGateModel) Properties() []ModelProperty[hgState] {
	props := []ModelProperty[hgState]{
		ModelAlwaysProperty("one_inflight_handback", func(s hgState) bool { return !s.secondPublishedEarly }),
		ModelAlwaysProperty("one_text_per_carried_turn", func(s hgState) bool { return s.messages <= 1 }),
		ModelAlwaysProperty("harness_turn_is_a_turn", func(s hgState) bool { return !s.firstOriginRefused }),
		ModelAlwaysProperty("handbacks_settle", func(s hgState) bool {
			return !modelIsTerminal(m, s) || (s.firstFinished && s.secondFinished)
		}),
	}
	for _, action := range hgAllActions {
		for _, fault := range action.requiredFaults() {
			switch fault {
			case hbFaultDaemonCrash:
				props = append(props, ModelSometimesProperty("daemon_crash", func(s hgState) bool {
					return s.faults.hasFired(hbFaultDaemonCrash)
				}))
			case hbFaultWorkerCrash:
				props = append(props, ModelSometimesProperty("worker_crash", func(s hgState) bool {
					return s.faults.hasFired(hbFaultWorkerCrash)
				}))
			case hbFaultFirstHandback:
				props = append(props, ModelSometimesProperty("first_reply_lost", func(s hgState) bool {
					return s.faults.hasFired(hbFaultFirstHandback)
				}))
			case hbFaultSecondHandback:
				props = append(props, ModelSometimesProperty("second_reply_lost", func(s hgState) bool {
					return s.faults.hasFired(hbFaultSecondHandback)
				}))
			default:
				panic("unreachable")
			}
		}
	}
	return props
}

func (m handbackGateModel) Key(s hgState) string { return modelKey(s) }

// ValueKey identifies a state by its value: no field is a slice, map or
// function.
func (m handbackGateModel) ValueKey(s hgState) any { return s }

func TestHandbackGateProperties(t *testing.T) {
	t.Parallel()
	model := handbackGateModel{mutant: hgMutantNone}
	modelAssertAcyclic(t, model)
	checker := modelCheck(model, 0)
	t.Logf("%d states (%d unique)", checker.StateCount(), checker.UniqueStateCount())
	checker.AssertProperties(t)
}

// hgMutantCaught waits, as the Rust handback_mutant! macro does, for the
// defect property and every `sometimes` property.
func hgMutantCaught(t *testing.T, mutant hgMutant, property string) {
	t.Helper()
	model := handbackGateModel{mutant: mutant}
	names := []string{property}
	for _, p := range model.Properties() {
		if p.Expectation == ModelSometimes && !slices.Contains(names, p.Name) {
			names = append(names, p.Name)
		}
	}
	checker := hbCheckUntil[hgState, hgAction](model, names)
	t.Logf("model_metrics states=%d unique=%d", checker.StateCount(), checker.UniqueStateCount())
	for _, name := range names {
		t.Logf("%v", checker.AssertAnyDiscovery(t, name).IntoActions())
	}
}

func TestHandbacksUsePerRequestGatesMutant(t *testing.T) {
	t.Parallel()
	hgMutantCaught(t, hgMutantPerRequestGate, "one_inflight_handback")
}

func TestRestartContinuationUsesRawIDMutant(t *testing.T) {
	t.Parallel()
	hgMutantCaught(t, hgMutantRawCommandID, "one_text_per_carried_turn")
}

func TestHarnessStartedTurnHasNoOriginMutant(t *testing.T) {
	t.Parallel()
	hgMutantCaught(t, hgMutantNoHarnessOrigin, "harness_turn_is_a_turn")
}

func TestHandbackFinishStallsMutant(t *testing.T) {
	t.Parallel()
	hgMutantCaught(t, hgMutantFinishStalls, "handbacks_settle")
}
