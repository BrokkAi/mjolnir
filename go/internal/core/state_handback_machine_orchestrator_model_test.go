// Port of mj-core/src/state/handback_machine/orchestrator_model.rs.
//
// The daemon asks about descendants before settling an orchestrator.

package core

import (
	"slices"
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

func (m orchestratorModel) Properties() []ModelProperty[orchState] {
	properties := []ModelProperty[orchState]{
		ModelSometimesProperty("deferred_active", func(s orchState) bool { return s.deferredActive }),
		ModelSometimesProperty("report_after_descendants", func(s orchState) bool { return s.reportAfterDescendants }),
		ModelSometimesProperty("lost_query_retried", func(s orchState) bool { return s.retriedQuery }),
		ModelSometimesProperty("park_after_descendants", func(s orchState) bool { return s.parkDecided && !s.active }),
		ModelAlwaysProperty("descendants_hold_settlement", func(s orchState) bool { return !s.unsafeEffect }),
		ModelAlwaysProperty("settled_after_descendants", func(s orchState) bool {
			return !modelIsTerminal(m, s) || s.finished
		}),
	}
	for _, action := range orchAllActions {
		for _, fault := range action.faults() {
			switch fault {
			case hbFaultDaemonCrash:
				properties = append(properties, ModelSometimesProperty("daemon_crash", func(s orchState) bool {
					return s.faults.hasFired(hbFaultDaemonCrash)
				}))
			case hbFaultWorkerCrash:
				properties = append(properties, ModelSometimesProperty("worker_crash", func(s orchState) bool {
					return s.faults.hasFired(hbFaultWorkerCrash)
				}))
			case hbFaultQuery:
				properties = append(properties, ModelSometimesProperty("query_reply_loss", func(s orchState) bool {
					return s.faults.hasFired(hbFaultQuery)
				}))
			default:
				panic("add a witness for each action fault")
			}
		}
	}
	return properties
}

func (m orchestratorModel) Key(s orchState) string { return modelKey(s) }

// ValueKey identifies a state by its value: no field is a slice, map or
// function.
func (m orchestratorModel) ValueKey(s orchState) any { return s }

func TestOrchestratorWaitsForDescendants(t *testing.T) {
	t.Parallel()
	m := orchestratorModel{mutant: orchMutantNone}
	modelAssertAcyclic(t, m)
	c := modelCheck(m, 0)
	t.Logf("model_metrics states=%d unique=%d", c.StateCount(), c.UniqueStateCount())
	c.AssertProperties(t)
}

func orchCaught(t *testing.T, mutant orchMutant) {
	t.Helper()
	c := modelCheck(orchestratorModel{mutant: mutant}, 0)
	for _, p := range c.model.Properties() {
		if p.Expectation == ModelSometimes &&
			(p.Name == "daemon_crash" || p.Name == "worker_crash" || p.Name == "query_reply_loss") {
			c.AssertAnyDiscovery(t, p.Name)
		}
	}
	c.AssertAnyDiscovery(t, "descendants_hold_settlement")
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
	c := modelCheck(orchestratorModel{mutant: orchMutantStall}, 0)
	for _, p := range c.model.Properties() {
		if p.Expectation == ModelSometimes &&
			(p.Name == "daemon_crash" || p.Name == "worker_crash" || p.Name == "query_reply_loss") {
			c.AssertAnyDiscovery(t, p.Name)
		}
	}
	c.AssertAnyDiscovery(t, "settled_after_descendants")
}
