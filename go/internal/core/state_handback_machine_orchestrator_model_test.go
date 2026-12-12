// Port of mj-core/src/state/handback_machine/orchestrator_model.rs.
//
// The daemon asks about descendants before settling an orchestrator.

package core

import (
	"fmt"
	"iter"
	"slices"

	"github.com/BrokkAi/mjolnir/go/internal/modelcheck"
	"testing"
)

type orchState struct {
	faults                 hbFaultBudget
	daemon                 bool
	worker                 bool
	active                 bool
	reply                  hbOption[bool]
	observed               hbOption[bool]
	finished               bool
	unsafeEffect           bool
	deferredActive         bool
	retriedQuery           bool
	reportAfterDescendants bool
	parkDecided            bool
}

type orchAction int

const (
	orchActionCrashDaemon orchAction = iota
	orchActionRestartDaemon
	orchActionCrashWorker
	orchActionRestartWorker
	orchActionQuery
	orchActionReply
	orchActionLoseReply
	orchActionDescendantsSettle
	orchActionEvaluate
	orchActionDecidePark
)

var orchAllActions = []orchAction{
	orchActionCrashDaemon,
	orchActionRestartDaemon,
	orchActionCrashWorker,
	orchActionRestartWorker,
	orchActionQuery,
	orchActionReply,
	orchActionLoseReply,
	orchActionDescendantsSettle,
	orchActionEvaluate,
	orchActionDecidePark,
}

func (a orchAction) faults() []hbFault {
	switch a {
	case orchActionCrashDaemon:
		return []hbFault{hbFaultDaemonCrash}
	case orchActionCrashWorker:
		return []hbFault{hbFaultWorkerCrash}
	case orchActionQuery:
		return []hbFault{hbFaultQuery}
	default:
		return nil
	}
}

type orchMutant int

const (
	orchMutantNone orchMutant = iota
	orchMutantSkipLookup
	orchMutantIgnoreActive
	orchMutantStall
)

type orchestratorModel struct {
	mutant orchMutant
}

func (m orchestratorModel) InitStates() []orchState {
	var required uint64
	for _, action := range orchAllActions {
		for _, fault := range action.faults() {
			required |= fault.bit()
		}
	}
	return []orchState{{
		faults: newHBFaultBudget(required, required),
		daemon: true,
		worker: true,
		active: true,
	}}
}

func (m orchestratorModel) Actions(s orchState) []orchAction {
	var out []orchAction
	if s.daemon && s.faults.available(hbFaultDaemonCrash) {
		out = append(out, orchActionCrashDaemon)
	}
	if !s.daemon {
		out = append(out, orchActionRestartDaemon)
	}
	if s.worker && s.faults.available(hbFaultWorkerCrash) {
		out = append(out, orchActionCrashWorker)
	}
	if !s.worker {
		out = append(out, orchActionRestartWorker)
	}
	if s.daemon && s.reply.isNone() && s.observed.isNone() && !s.finished {
		out = append(out, orchActionQuery)
	}
	if s.daemon && s.reply.some {
		out = append(out, orchActionReply)
		if s.faults.available(hbFaultQuery) {
			out = append(out, orchActionLoseReply)
		}
	}
	if s.active {
		out = append(out, orchActionDescendantsSettle)
	}
	if s.daemon && !s.finished {
		out = append(out, orchActionEvaluate)
	}
	if s.daemon && s.finished && !s.parkDecided {
		out = append(out, orchActionDecidePark)
	}
	return out
}

func (m orchestratorModel) NextState(s orchState, a orchAction) (orchState, bool) {
	n := s
	switch a {
	case orchActionCrashDaemon:
		n.daemon = false
		n.reply = hbOption[bool]{}
		n.observed = hbOption[bool]{}
		n.finished = false
		n.faults.fire(hbFaultDaemonCrash)
	case orchActionRestartDaemon:
		n.daemon = true
		image := ChildFinishImage{Orchestrator: true, ActiveChildren: nil}
		if !slices.Contains(Recover(&image), ChildEffectOf(ChildEffectKindCheckChildren)) {
			panic("assertion failed: recover(&image).contains(&ChildEffect::CheckChildren)")
		}
	case orchActionCrashWorker:
		n.worker = false
		n.faults.fire(hbFaultWorkerCrash)
	case orchActionRestartWorker:
		n.worker = true
	case orchActionQuery:
		n.reply = hbSomeOf(s.active)
		n.retriedQuery = n.retriedQuery || s.faults.hasFired(hbFaultQuery)
	case orchActionReply:
		n.observed = s.reply
		n.reply = hbOption[bool]{}
	case orchActionLoseReply:
		n.reply = hbOption[bool]{}
		n.faults.fire(hbFaultQuery)
	case orchActionDescendantsSettle:
		n.active = false
		n.observed = hbOption[bool]{}
	case orchActionDecidePark:
		told := false
		image := ChildFinishImage{ReportFact: ReportFactTold{}, ParentWait: &told}
		if !slices.Contains(SettleChildStep(&image), ChildEffectOf(ChildEffectKindPark)) {
			return orchState{}, false
		}
		n.parkDecided = true
		n.unsafeEffect = n.unsafeEffect || s.active
	case orchActionEvaluate:
		var active *bool
		if s.observed.some {
			observed := s.observed.value
			active = &observed
		}
		switch {
		case m.mutant == orchMutantSkipLookup && s.observed.isNone():
			no := false
			active = &no
		case m.mutant == orchMutantIgnoreActive && s.observed.some && s.observed.value:
			no := false
			active = &no
		}
		image := ChildFinishImage{Orchestrator: true, ActiveChildren: active}
		effects := SettleChildStep(&image)
		acts := slices.ContainsFunc(effects, func(effect ChildEffect) bool {
			switch effect.Kind {
			case ChildEffectKindRemind, ChildEffectKindEnqueueReport, ChildEffectKindPark:
				return true
			default:
				return false
			}
		})
		switch {
		case acts && m.mutant == orchMutantStall:
			return orchState{}, false
		case acts:
			n.finished = true
			n.reportAfterDescendants = n.reportAfterDescendants || !s.active
			n.unsafeEffect = s.active
		case s.active && slices.Contains(effects, ChildEffectWait(WaitReasonChildren)) && !s.deferredActive:
			n.deferredActive = true
		case s.observed.some && s.observed.value && !s.active:
			n.observed = hbOption[bool]{}
		default:
			return orchState{}, false
		}
	}
	return n, true
}

func (s orchState) Clone() orchState { return s }
func (s orchState) Key() string {
	return fmt.Sprintf("faults=%d/%d\nprocess=%t/%t active=%t\nreply=%t/%t observed=%t/%t\nfinished=%t unsafe=%t deferred=%t retried=%t reported=%t park=%t\n", s.faults.allowed, s.faults.fired, s.daemon, s.worker, s.active, s.reply.value, s.reply.some, s.observed.value, s.observed.some, s.finished, s.unsafeEffect, s.deferredActive, s.retriedQuery, s.reportAfterDescendants, s.parkDecided)
}
func (m orchestratorModel) Name() string { return "orchestrator" }
func (m orchestratorModel) Moves(s orchState) iter.Seq2[string, orchState] {
	return func(yield func(string, orchState) bool) {
		for _, action := range m.Actions(s) {
			next, ok := m.NextState(s, action)
			if ok && !yield(fmt.Sprintf("action %d", action), next) {
				return
			}
		}
	}
}
func (m orchestratorModel) terminal(s orchState) bool {
	for range m.Moves(s) {
		return false
	}
	return true
}
func (m orchestratorModel) system() *modelcheck.System[orchState] {
	sys := modelcheck.New(m.InitStates()...).Actor(m).Acyclic("acyclic")
	sys.Reachable("deferred_active", func(s orchState) bool { return s.deferredActive })
	sys.Reachable("report_after_descendants", func(s orchState) bool { return s.reportAfterDescendants })
	sys.Reachable("lost_query_retried", func(s orchState) bool { return s.retriedQuery })
	sys.Reachable("park_after_descendants", func(s orchState) bool { return s.parkDecided && !s.active })
	sys.Invariant("descendants_hold_settlement", func(s orchState) error {
		if s.unsafeEffect {
			return fmt.Errorf("unsafe effect")
		}
		return nil
	})
	sys.Invariant("settled_after_descendants", func(s orchState) error {
		if m.terminal(s) && !s.finished {
			return fmt.Errorf("not settled")
		}
		return nil
	})
	for _, action := range orchAllActions {
		for _, fault := range action.faults() {
			var name string
			switch fault {
			case hbFaultDaemonCrash:
				name = "daemon_crash"
			case hbFaultWorkerCrash:
				name = "worker_crash"
			case hbFaultQuery:
				name = "query_reply_loss"
			default:
				panic("add a witness for each action fault")
			}
			sys.Reachable(name, func(s orchState) bool { return s.faults.hasFired(fault) })
		}
	}
	return sys
}
func orchRequire(t *testing.T, res modelcheck.Result[orchState], property string) {
	t.Helper()
	if res.Truncated {
		t.Fatal("exploration truncated")
	}
	for _, name := range []string{"daemon_crash", "worker_crash", "query_reply_loss"} {
		if _, ok := res.Witness(name); !ok {
			t.Errorf("missing fault witness %s", name)
		}
	}
	if v, ok := res.Violation(property); !ok {
		t.Fatalf("mutant survived %s", property)
	} else {
		t.Log(modelcheck.FormatViolation(v))
	}
}

func TestOrchestratorWaitsForDescendants(t *testing.T) {
	t.Parallel()
	m := orchestratorModel{mutant: orchMutantNone}
	res := m.system().Check(t, modelcheck.Options{})
	if res.Truncated {
		t.Fatal("exploration truncated")
	}
}

func orchCaught(t *testing.T, mutant orchMutant) {
	t.Helper()
	res := (orchestratorModel{mutant: mutant}).system().Explore(modelcheck.Options{})
	orchRequire(t, res, "descendants_hold_settlement")
}

func TestSkippingDescendantLookupMutant(t *testing.T) {
	t.Parallel()
	orchCaught(t, orchMutantSkipLookup)
}

func TestIgnoringActiveDescendantsMutant(t *testing.T) {
	t.Parallel()
	orchCaught(t, orchMutantIgnoreActive)
}

func TestSettlementStallsAfterDescendantsMutant(t *testing.T) {
	t.Parallel()
	res := (orchestratorModel{mutant: orchMutantStall}).system().Explore(modelcheck.Options{})
	orchRequire(t, res, "settled_after_descendants")
}
