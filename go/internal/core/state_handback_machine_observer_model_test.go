// Port of mj-core/src/state/handback_machine/observer_model.rs.
//
// An observer is replaced when a parked child wakes for new input.

package core

import (
	"fmt"
	"iter"
	"slices"

	"github.com/BrokkAi/mjolnir/go/internal/modelcheck"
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

type observerModel struct{}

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
		if !DispatchCompletion(false, false) {
			return obsState{}, false
		}
		n.redispatched = true
	}
	return n, true
}

func (s obsState) Clone() obsState { return s }

func (s obsState) Key() string {
	return fmt.Sprintf("faults=%d/%d\nnoticed=%d/%t\nwaking=%t daemon=%t worker=%t\nobserver=%t observed=%t query=%t redispatched=%t\n", s.faults.allowed, s.faults.fired, s.noticed.value, s.noticed.some, s.waking, s.daemonUp, s.workerUp, s.observerLive, s.observed, s.queryReply, s.redispatched)
}

func (m observerModel) Name() string { return "observer" }

func (m observerModel) Moves(s obsState) iter.Seq2[string, obsState] {
	return func(yield func(string, obsState) bool) {
		for _, action := range m.Actions(s) {
			next, ok := m.NextState(s, action)
			if ok && !yield(fmt.Sprintf("action %d", action), next) {
				return
			}
		}
	}
}

func (m observerModel) terminal(s obsState) bool {
	for range m.Moves(s) {
		return false
	}
	return true
}

func TestObserverReplacementProperties(t *testing.T) {
	t.Parallel()
	model := observerModel{}
	sys := modelcheck.New(model.InitStates()...).Actor(model).Acyclic("acyclic")
	sys.Reachable("settled_turn_redispatched", func(s obsState) bool { return s.redispatched })
	sys.Invariant("waking_settles", func(s obsState) error {
		if model.terminal(s) && !(s.waking && s.daemonUp && s.workerUp && s.observed) {
			return fmt.Errorf("waking did not settle")
		}
		return nil
	})
	for _, entry := range obsActions {
		for _, fault := range entry.faults {
			var name string
			switch fault {
			case hbFaultDaemonCrash:
				name = "daemon_crash_reachable"
			case hbFaultWorkerCrash:
				name = "worker_crash_reachable"
			case hbFaultQuery:
				name = "query_reply_loss_reachable"
			default:
				panic("fault is not used by observer scenario")
			}
			sys.Reachable(name, func(s obsState) bool { return s.faults.hasFired(fault) })
		}
	}
	res := sys.Check(t, modelcheck.Options{})
	if res.Truncated {
		t.Fatal("exploration truncated")
	}
	for _, name := range []string{"daemon_crash_reachable", "worker_crash_reachable", "query_reply_loss_reachable"} {
		if _, ok := res.Witness(name); !ok {
			t.Errorf("missing fault witness %s", name)
		}
	}
}
