// Port of mj-core/src/state/handback_machine/hold_model.rs.
//
// A held child is re-evaluated after a daemon restart.

package core

import (
	"fmt"
	"iter"

	"github.com/BrokkAi/mjolnir/go/internal/modelcheck"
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
	// observedExpired and queryExpired: the worker decides that the wait is
	// over, so the daemon knows it only from what it last read.
	observedExpired bool
	queryAlive      bool
	queryExpired    bool
	queryReply      bool
	accepted        bool
	followupReply   bool
	sent            bool
	forgotten       bool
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
	if s.daemonUp && s.workerUp && s.observed && !s.sent && !s.followupReply &&
		(s.alive != s.observedAlive || s.expired != s.observedExpired) {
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
		n.queryAlive, n.queryExpired = s.alive, s.expired
	case holdActionRecheck:
		n.observed = false
	case holdActionQueryReply:
		n.queryReply = false
		image := ChildFinishImage{CompletedOrdinal: 2}
		if !slices.Contains(Recover(&image), ChildEffectOf(ChildEffectKindEnqueueReport)) || s.forgotten {
			return holdState{}, false
		}
		n.observed = true
		n.observedAlive, n.observedExpired = s.queryAlive, s.queryExpired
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
		if _, ok := ReminderSubmissionOf(true, true, false, false, false).(ReminderSubmissionFollowUpSent); !ok {
			return holdState{}, false
		}
		n.followupReply = false
		n.sent = true
	case holdActionLoseFollowUpReply:
		if _, ok := ReminderSubmissionOf(false, true, true, false, false).(ReminderSubmissionRetry); !ok {
			return holdState{}, false
		}
		n.followupReply = false
		n.faults.fire(hbFaultFollowUp)
		n.observed = false
	}
	return n, true
}

func (s holdState) Clone() holdState { return s }
func (s holdState) Key() string {
	return fmt.Sprintf("faults=%d/%d\nalive=%t expired=%t daemon=%t worker=%t\nobserved=%t observed_alive=%t observed_expired=%t query_alive=%t query_expired=%t query_reply=%t\naccepted=%t followup_reply=%t sent=%t forgotten=%t\n", s.faults.allowed, s.faults.fired, s.alive, s.expired, s.daemonUp, s.workerUp, s.observed, s.observedAlive, s.observedExpired, s.queryAlive, s.queryExpired, s.queryReply, s.accepted, s.followupReply, s.sent, s.forgotten)
}
func (m holdModel) Name() string { return "hold" }
func (m holdModel) Moves(s holdState) iter.Seq2[string, holdState] {
	return func(yield func(string, holdState) bool) {
		for _, action := range m.Actions(s) {
			next, ok := m.NextState(s, action)
			if ok && !yield(fmt.Sprintf("action %d", action), next) {
				return
			}
		}
	}
}
func (m holdModel) terminal(s holdState) bool {
	for range m.Moves(s) {
		return false
	}
	return true
}
func (m holdModel) system() *modelcheck.System[holdState] {
	sys := modelcheck.New(m.InitStates()...).Actor(m).Acyclic("acyclic")
	sys.Invariant("held_child_settles", func(s holdState) error {
		if !s.sent && m.terminal(s) {
			return fmt.Errorf("held child did not settle")
		}
		return nil
	})
	for _, entry := range holdActions {
		for _, fault := range entry.faults {
			var name string
			switch fault {
			case hbFaultDaemonCrash:
				name = "daemon_crash_reachable"
			case hbFaultWorkerCrash:
				name = "worker_crash_reachable"
			case hbFaultQuery:
				name = "query_reply_loss_reachable"
			case hbFaultFollowUp:
				name = "followup_reply_loss_reachable"
			default:
				panic("fault is not used in held-child scenario")
			}
			sys.Reachable(name, func(s holdState) bool { return s.faults.hasFired(fault) })
		}
	}
	return sys
}

func (m holdModel) decision(s holdState) ReminderDecision {
	turn := MaterializedTurnOutcome{
		CommandID:         HandbackReminderCommandID(1),
		TurnStartPosition: hbU64(1),
		CompletedOrdinal:  2,
		Outcome:           TurnOutcomeKindCompleted{StopReason: "end_turn"},
	}
	alive := uint32(0)
	if s.observedAlive {
		alive = 1
	}
	liveness := Liveness{Known: true, Liveness: &WorkLiveness{
		CompletedOrdinal: 2,
		Alive:            alive,
		WaitedOut:        &s.observedExpired,
	}}
	state := ReportStateOf(true, &SubagentReport{}, &turn, &liveness, nil, 0)
	return ReminderStep(state, false)
}

func TestHeldChildIsRecoveredAfterDaemonCrash(t *testing.T) {
	t.Parallel()
	model := holdModel{forgetOnCrash: false}
	res := model.system().Check(t, modelcheck.Options{})
	if res.Truncated {
		t.Fatal("exploration truncated")
	}
}

func TestDaemonRestartForgetsHeldChildMutant(t *testing.T) {
	t.Parallel()
	res := (holdModel{forgetOnCrash: true}).system().Explore(modelcheck.Options{})
	if res.Truncated {
		t.Fatal("exploration truncated")
	}
	for _, name := range []string{"daemon_crash_reachable", "worker_crash_reachable", "query_reply_loss_reachable", "followup_reply_loss_reachable"} {
		if _, ok := res.Witness(name); !ok {
			t.Errorf("missing fault witness %s", name)
		}
	}
	if v, ok := res.Violation("held_child_settles"); !ok {
		t.Fatal("mutant survived")
	} else {
		t.Log(modelcheck.FormatViolation(v))
	}
}
