// Port of mj-core/src/state/handback_machine/observer_model.rs.
//
// An observer is replaced when a parked child wakes for new input.

package core

import (
	"slices"
	"testing"
)

type obsState struct {
	faults hbFaultBudget
	// The noticed turn and wake request are durable; observer and query are not.
	noticed      hbOption[uint64]
	waking       bool
	daemonUp     bool
	workerUp     bool
	observerLive bool
	observed     bool
	queryReply   bool
	redispatched bool
}

type obsAction int

const (
	obsActionCrashDaemon obsAction = iota
	obsActionRestartDaemon
	obsActionCrashWorker
	obsActionRestartWorker
	obsActionLoseObserver
	obsActionWake
	obsActionQueryWorker
	obsActionQueryReply
	obsActionLoseQueryReply
	obsActionRedispatch
)

// obsActions lists every action with its required faults, as the Rust
// observer_actions! macro declares them.
var obsActions = []struct {
	action obsAction
	faults []hbFault
}{
	{obsActionCrashDaemon, []hbFault{hbFaultDaemonCrash}}, {obsActionRestartDaemon, nil},
	{obsActionCrashWorker, []hbFault{hbFaultWorkerCrash}}, {obsActionRestartWorker, nil},
	{obsActionLoseObserver, nil}, {obsActionWake, nil},
	{obsActionQueryWorker, []hbFault{hbFaultQuery}}, {obsActionQueryReply, nil}, {obsActionLoseQueryReply, nil},
	{obsActionRedispatch, nil},
}

type observerModel struct {
	forgetOnLoss bool
}

func obsRequiredFaults() uint64 {
	var mask uint64
	for _, entry := range obsActions {
		mask |= hbFaultMask(entry.faults...)
	}
	return mask
}

func (m observerModel) InitStates() []obsState {
	required := obsRequiredFaults()
	return []obsState{{
		faults:       newHBFaultBudget(required, required),
		noticed:      hbSomeOf(uint64(1)),
		daemonUp:     true,
		workerUp:     true,
		observerLive: true,
	}}
}

func (m observerModel) Actions(s obsState) []obsAction {
	var out []obsAction
	if s.daemonUp && s.faults.available(hbFaultDaemonCrash) {
		out = append(out, obsActionCrashDaemon)
	}
	if !s.daemonUp {
		out = append(out, obsActionRestartDaemon)
	}
	if s.workerUp && s.faults.available(hbFaultWorkerCrash) {
		out = append(out, obsActionCrashWorker)
	}
	if !s.workerUp {
		out = append(out, obsActionRestartWorker)
	}
	if s.daemonUp && s.observerLive && !s.waking {
		out = append(out, obsActionLoseObserver)
	}
	if s.daemonUp && s.workerUp && !s.observerLive && !s.waking {
		out = append(out, obsActionWake)
	}
	if s.daemonUp && s.workerUp && s.waking && !s.observed && !s.queryReply {
		out = append(out, obsActionQueryWorker)
	}
	if s.daemonUp && s.queryReply {
		out = append(out, obsActionQueryReply)
		if s.faults.available(hbFaultQuery) {
			out = append(out, obsActionLoseQueryReply)
		}
	}
	if s.daemonUp && s.waking && s.observed && !s.redispatched {
		out = append(out, obsActionRedispatch)
	}
	return out
}

func (m observerModel) NextState(s obsState, action obsAction) (obsState, bool) {
	n := s
	switch action {
	case obsActionCrashDaemon:
		n.daemonUp = false
		n.observerLive = false
		n.observed = false
		n.queryReply = false
		n.faults.fire(hbFaultDaemonCrash)
	case obsActionRestartDaemon:
		n.daemonUp = true
	case obsActionCrashWorker:
		n.workerUp = false
		n.faults.fire(hbFaultWorkerCrash)
	case obsActionRestartWorker:
		n.workerUp = true
	case obsActionLoseObserver:
		n.observerLive = false
		if m.forgetOnLoss || ForgetNoticed(true) {
			n.noticed = hbOption[uint64]{}
		}
	case obsActionWake:
		n.waking = true
		n.observerLive = true
	case obsActionQueryWorker:
		n.queryReply = true
	case obsActionQueryReply:
		image := ChildFinishImage{CompletedOrdinal: 1}
		if s.noticed.some {
			image.NoticedTurn = hbU64(s.noticed.value)
		}
		if !slices.Contains(Recover(&image), ChildEffectOf(ChildEffectKindEnqueueReport)) {
			return obsState{}, false
		}
		n.queryReply = false
		n.observed = true
		n.observerLive = true
	case obsActionLoseQueryReply:
		n.queryReply = false
		n.faults.fire(hbFaultQuery)
	case obsActionRedispatch:
		var noticed *uint64
		if s.noticed.some {
			noticed = hbU64(s.noticed.value)
		}
		if !DispatchCompletion(noticed, 1, false, false) {
			return obsState{}, false
		}
		n.redispatched = true
	}
	return n, true
}

func (m observerModel) Properties() []ModelProperty[obsState] {
	props := []ModelProperty[obsState]{
		ModelAlwaysProperty("settled_turn_not_redispatched", func(s obsState) bool { return !s.redispatched }),
		ModelAlwaysProperty("waking_settles", func(s obsState) bool {
			return !modelIsTerminal(m, s) || (s.waking && s.daemonUp && s.workerUp && s.observed)
		}),
	}
	for _, entry := range obsActions {
		for _, fault := range entry.faults {
			switch fault {
			case hbFaultDaemonCrash:
				props = append(props, ModelSometimesProperty("daemon_crash_reachable", func(s obsState) bool {
					return s.faults.hasFired(hbFaultDaemonCrash)
				}))
			case hbFaultWorkerCrash:
				props = append(props, ModelSometimesProperty("worker_crash_reachable", func(s obsState) bool {
					return s.faults.hasFired(hbFaultWorkerCrash)
				}))
			case hbFaultQuery:
				props = append(props, ModelSometimesProperty("query_reply_loss_reachable", func(s obsState) bool {
					return s.faults.hasFired(hbFaultQuery)
				}))
			default:
				panic("fault is not used by observer scenario")
			}
		}
	}
	return props
}

func (m observerModel) Key(s obsState) string { return modelKey(s) }

// ValueKey identifies a state by its value: no field is a slice, map or
// function.
func (m observerModel) ValueKey(s obsState) any { return s }

func TestObserverReplacementProperties(t *testing.T) {
	model := observerModel{forgetOnLoss: false}
	modelAssertAcyclic(t, model)
	checker := modelCheck(model, 0)
	hbAssertFaultWitnesses(t, checker)
	t.Logf("model_metrics states=%d unique=%d", checker.StateCount(), checker.UniqueStateCount())
	checker.AssertProperties(t)
}

func TestObserverLossForgetsSettledTurnMutant(t *testing.T) {
	checker := modelCheck(observerModel{forgetOnLoss: true}, 0)
	hbAssertFaultWitnesses(t, checker)
	t.Logf("model_metrics states=%d unique=%d", checker.StateCount(), checker.UniqueStateCount())
	t.Logf("%v", checker.AssertAnyDiscovery(t, "settled_turn_not_redispatched").IntoActions())
}
