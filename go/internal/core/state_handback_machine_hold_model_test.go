// Port of mj-core/src/state/handback_machine/hold_model.rs.
//
// A held child is re-evaluated after a daemon restart.

package core

import (
	"slices"
	"testing"
)

type holdState struct {
	alive         bool
	expired       bool
	faults        hbFaultBudget
	daemonUp      bool
	workerUp      bool
	observed      bool
	observedAlive bool
	queryAlive    bool
	queryReply    bool
	accepted      bool
	followupReply bool
	sent          bool
	forgotten     bool
}

type holdAction int

const (
	holdActionExitProcess holdAction = iota
	holdActionExpire
	holdActionCrash
	holdActionRestartDaemon
	holdActionWorkerCrash
	holdActionRestartWorker
	holdActionQuery
	holdActionRecheck
	holdActionQueryReply
	holdActionLoseQueryReply
	holdActionSendFollowUp
	holdActionFollowUpReply
	holdActionLoseFollowUpReply
)

// holdActions lists every action with its required faults, as the Rust
// hold_actions! macro declares them.
var holdActions = []struct {
	action holdAction
	faults []hbFault
}{
	{holdActionExitProcess, nil}, {holdActionExpire, nil},
	{holdActionCrash, []hbFault{hbFaultDaemonCrash}}, {holdActionRestartDaemon, nil},
	{holdActionWorkerCrash, []hbFault{hbFaultWorkerCrash}}, {holdActionRestartWorker, nil},
	{holdActionQuery, []hbFault{hbFaultQuery}}, {holdActionRecheck, nil},
	{holdActionQueryReply, nil}, {holdActionLoseQueryReply, nil},
	{holdActionSendFollowUp, []hbFault{hbFaultFollowUp}}, {holdActionFollowUpReply, nil},
	{holdActionLoseFollowUpReply, nil},
}

type holdModel struct {
	forgetOnCrash bool
}

func (m holdModel) InitStates() []holdState {
	var required uint64
	for _, entry := range holdActions {
		required |= hbFaultMask(entry.faults...)
	}
	return []holdState{{
		faults:   newHBFaultBudget(required, required),
		alive:    true,
		daemonUp: true,
		workerUp: true,
	}}
}

func (m holdModel) Actions(s holdState) []holdAction {
	var out []holdAction
	if s.alive {
		out = append(out, holdActionExitProcess)
	}
	if !s.expired {
		out = append(out, holdActionExpire)
	}
	if s.daemonUp && s.faults.available(hbFaultDaemonCrash) {
		out = append(out, holdActionCrash)
	}
	if !s.daemonUp {
		out = append(out, holdActionRestartDaemon)
	}
	if s.workerUp && s.faults.available(hbFaultWorkerCrash) {
		out = append(out, holdActionWorkerCrash)
	}
	if !s.workerUp {
		out = append(out, holdActionRestartWorker)
	}
	if s.daemonUp && s.workerUp && !s.observed && !s.queryReply {
		out = append(out, holdActionQuery)
	}
	if s.daemonUp && s.workerUp && s.observed && !s.sent && !s.followupReply && s.alive != s.observedAlive {
		out = append(out, holdActionRecheck)
	}
	if s.daemonUp && s.queryReply {
		out = append(out, holdActionQueryReply)
		if s.faults.available(hbFaultQuery) {
			out = append(out, holdActionLoseQueryReply)
		}
	}
	if s.daemonUp && s.workerUp && s.observed && !s.sent && !s.followupReply {
		out = append(out, holdActionSendFollowUp)
	}
	if s.daemonUp && s.followupReply {
		out = append(out, holdActionFollowUpReply)
		if s.faults.available(hbFaultFollowUp) {
			out = append(out, holdActionLoseFollowUpReply)
		}
	}
	return out
}

func (m holdModel) NextState(s holdState, action holdAction) (holdState, bool) {
	n := s
	switch action {
	case holdActionExitProcess:
		n.alive = false
	case holdActionExpire:
		n.expired = true
	case holdActionCrash:
		n.faults.fire(hbFaultDaemonCrash)
		n.daemonUp = false
		n.observed = false
		n.queryReply = false
		n.followupReply = false
		if m.forgetOnCrash && !s.sent {
			n.forgotten = true
		}
	case holdActionRestartDaemon:
		n.daemonUp = true
	case holdActionWorkerCrash:
		n.faults.fire(hbFaultWorkerCrash)
		n.workerUp = false
	case holdActionRestartWorker:
		n.workerUp = true
	case holdActionQuery:
		n.queryReply = true
		n.queryAlive = s.alive
	case holdActionRecheck:
		n.observed = false
	case holdActionQueryReply:
		n.queryReply = false
		image := ChildFinishImage{CompletedOrdinal: 2}
		if !slices.Contains(Recover(&image), ChildEffectOf(ChildEffectKindEnqueueReport)) || s.forgotten {
			return holdState{}, false
		}
		n.observed = true
		n.observedAlive = s.queryAlive
		if s.accepted {
			id := HoldFollowUpCommandID(HoldFollowUpKindProcessesExited, 2)
			if ReminderAdmissionOf(true, []string{id}) == ReminderAdmissionFollowUpSent {
				n.sent = true
			}
		}
	case holdActionLoseQueryReply:
		n.queryReply = false
		n.faults.fire(hbFaultQuery)
	case holdActionSendFollowUp:
		if _, followUp := m.decision(s).(ReminderDecisionFollowUp); s.forgotten || !followUp {
			return holdState{}, false
		}
		n.accepted = true
		n.followupReply = true
	case holdActionFollowUpReply:
		if _, ok := ReminderSubmissionOf(true, true, false, false, nil).(ReminderSubmissionFollowUpSent); !ok {
			return holdState{}, false
		}
		n.followupReply = false
		n.sent = true
	case holdActionLoseFollowUpReply:
		if _, ok := ReminderSubmissionOf(false, true, true, false, nil).(ReminderSubmissionRetry); !ok {
			return holdState{}, false
		}
		n.followupReply = false
		n.faults.fire(hbFaultFollowUp)
		n.observed = false
	}
	return n, true
}

func (m holdModel) Properties() []ModelProperty[holdState] {
	properties := []ModelProperty[holdState]{
		ModelAlwaysProperty("held_child_settles", func(s holdState) bool {
			return s.sent || !modelIsTerminal(m, s)
		}),
	}
	for _, entry := range holdActions {
		for _, fault := range entry.faults {
			switch fault {
			case hbFaultDaemonCrash:
				properties = append(properties, ModelSometimesProperty("daemon_crash_reachable", func(s holdState) bool {
					return s.faults.hasFired(hbFaultDaemonCrash)
				}))
			case hbFaultWorkerCrash:
				properties = append(properties, ModelSometimesProperty("worker_crash_reachable", func(s holdState) bool {
					return s.faults.hasFired(hbFaultWorkerCrash)
				}))
			case hbFaultQuery:
				properties = append(properties, ModelSometimesProperty("query_reply_loss_reachable", func(s holdState) bool {
					return s.faults.hasFired(hbFaultQuery)
				}))
			case hbFaultFollowUp:
				properties = append(properties, ModelSometimesProperty("followup_reply_loss_reachable", func(s holdState) bool {
					return s.faults.hasFired(hbFaultFollowUp)
				}))
			default:
				panic("fault is not used in held-child scenario")
			}
		}
	}
	return properties
}

func (m holdModel) decision(s holdState) ReminderDecision {
	turn := MaterializedTurnOutcome{
		CommandID:         HandbackReminderCommandID(1),
		TurnStartPosition: hbU64(1),
		CompletedOrdinal:  2,
		Outcome:           TurnOutcomeKindCompleted{StopReason: "end_turn"},
	}
	now := int64(0)
	if s.expired {
		now = HoldGiveUpMs
	}
	alive := uint32(0)
	if s.observedAlive {
		alive = 1
	}
	liveness := Liveness{Known: true, Liveness: &WorkLiveness{
		CompletedOrdinal: 2,
		Alive:            alive,
		CheckedAtMs:      uint64(now),
	}}
	state := ReportStateOf(true, &SubagentReport{}, &turn, &liveness, nil, now)
	return ReminderStep(state, now, nil)
}

func (m holdModel) Key(s holdState) string { return modelKey(s) }

// ValueKey identifies a state by its value: no field is a slice, map or
// function.
func (m holdModel) ValueKey(s holdState) any { return s }

func TestHeldChildIsRecoveredAfterDaemonCrash(t *testing.T) {
	t.Parallel()
	model := holdModel{forgetOnCrash: false}
	modelAssertAcyclic(t, model)
	checker := modelCheck(model, 0)
	hbAssertFaultWitnesses(t, checker)
	t.Logf("model_metrics states=%d unique=%d", checker.StateCount(), checker.UniqueStateCount())
	checker.AssertProperties(t)
}

func TestDaemonRestartForgetsHeldChildMutant(t *testing.T) {
	t.Parallel()
	checker := modelCheck(holdModel{forgetOnCrash: true}, 0)
	hbAssertFaultWitnesses(t, checker)
	t.Logf("model_metrics states=%d unique=%d", checker.StateCount(), checker.UniqueStateCount())
	t.Logf("%v", checker.AssertAnyDiscovery(t, "held_child_settles").IntoActions())
}
