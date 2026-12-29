// Port of mj-core/src/state/handback_machine/observer_model.rs.
//
// An observer is replaced when a parked child wakes for new input.
//
// The noticed turn is durable (the sub-agent record); the coordinator's
// dispatch cache is not. That cache is the delegation loop's running
// completions (completionIDs) and its retry entries (retry), and a daemon
// restart starts with both empty (daemon_delegation.go: startCompletions,
// observed, completionFinished).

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
	// The dispatch cache: a completion of the turn is running, and a retry
	// entry holds the settled turn until the next observation.
	judging bool
	held    bool
	// The running daemon judged the woken turn and decided to park the
	// child; history: a judgement reminded the child of a turn whose notice
	// the parent already has.
	judged   bool
	reminded bool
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
	obsActionJudge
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
	{obsActionRedispatch, nil}, {obsActionJudge, nil},
}

type observerModel struct {
	// heldAcrossObservations is the dispatch cache before #1807: it keeps the
	// settled turn when the observer is replaced, and only a daemon restart
	// empties it.
	heldAcrossObservations bool
	// judgeFromCache reads the settled turn from the dispatch cache instead
	// of the store.
	judgeFromCache bool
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
		// The turn was settled before the child parked.
		held: true,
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
	if s.daemonUp && s.waking && s.observed {
		out = append(out, obsActionRedispatch)
	}
	if s.daemonUp && s.judging {
		out = append(out, obsActionJudge)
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
		n.judging = false
		n.held = false
		// judged counts a judgement by the running daemon only.
		n.judged = false
		n.faults.fire(hbFaultDaemonCrash)
	case obsActionRestartDaemon:
		n.daemonUp = true
	case obsActionCrashWorker:
		n.workerUp = false
		n.faults.fire(hbFaultWorkerCrash)
	case obsActionRestartWorker:
		n.workerUp = true
	case obsActionLoseObserver:
		// An ended observer drops the child's retry entry.
		n.observerLive = false
		n.held = n.held && m.heldAcrossObservations
	case obsActionWake:
		n.waking = true
		n.observerLive = true
	case obsActionQueryWorker:
		n.queryReply = true
	case obsActionQueryReply:
		n.queryReply = false
		n.observed = true
		n.observerLive = true
		// An observation ends a retry entry that waits for one.
		n.held = n.held && m.heldAcrossObservations
	case obsActionLoseQueryReply:
		n.queryReply = false
		n.faults.fire(hbFaultQuery)
	case obsActionRedispatch:
		if !DispatchCompletion(s.judging, s.held) {
			return obsState{}, false
		}
		n.judging = true
	case obsActionJudge:
		// The completion (daemon_delegation.go: complete) reads the noticed
		// turn from the store, then, the parent having been told of the turn,
		// asks about the parent's turn and parks the child when nothing is
		// left to wait for.
		image := ChildFinishImage{CompletedOrdinal: 1}
		if s.noticed.some {
			image.NoticedTurn = hbU64(s.noticed.value)
		}
		if m.judgeFromCache && !s.held {
			image.NoticedTurn = nil
		}
		effects := Recover(&image)
		n.reminded = n.reminded || slices.Contains(effects, ChildEffectOf(ChildEffectKindRemind))
		image.ReportFact = ReportFactTold{}
		checksParent := slices.Contains(SettleChildStep(&image), ChildEffectOf(ChildEffectKindCheckParentTurn))
		image.ParentWait = new(bool)
		parks := slices.Contains(SettleChildStep(&image), ChildEffectOf(ChildEffectKindPark))
		// A settled completion holds the turn until the next observation.
		n.judging = false
		n.held = true
		n.judged = slices.Contains(effects, ChildEffectOf(ChildEffectKindEnqueueReport)) && checksParent && parks
	}
	return n, true
}

func (s obsState) Clone() obsState { return s }

func (s obsState) Key() string {
	return fmt.Sprintf("faults=%d/%d\nnoticed=%d/%t\nwaking=%t daemon=%t worker=%t\nobserver=%t observed=%t query=%t\njudging=%t held=%t judged=%t reminded=%t\n", s.faults.allowed, s.faults.fired, s.noticed.value, s.noticed.some, s.waking, s.daemonUp, s.workerUp, s.observerLive, s.observed, s.queryReply, s.judging, s.held, s.judged, s.reminded)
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

// quiescent: nothing is left to happen but a process crash. A crash would
// empty the dispatch cache, so a state that waits for one has not settled.
func (m observerModel) quiescent(s obsState) bool {
	for _, action := range m.Actions(s) {
		if _, ok := m.NextState(s, action); ok && action != obsActionCrashDaemon && action != obsActionCrashWorker {
			return false
		}
	}
	return true
}

func (m observerModel) system() *modelcheck.System[obsState] {
	sys := modelcheck.New(m.InitStates()...).Actor(m).Acyclic("acyclic")
	sys.Reachable("settled_turn_redispatched", func(s obsState) bool { return s.judged })
	// A woken child's settled turn is judged again for parking (#1807).
	sys.Invariant("waking_settles", func(s obsState) error {
		if m.quiescent(s) && !(s.waking && s.daemonUp && s.workerUp && s.observed && s.judged) {
			return fmt.Errorf("waking did not settle")
		}
		return nil
	})
	hbInvariant(sys, "settled_turn_not_reminded_again", func(s obsState) bool { return !s.reminded })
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
	// A restart empties the dispatch cache, and the turn it settled before
	// is judged again.
	sys.Reachable("judged_after_daemon_restart", func(s obsState) bool {
		return s.judged && s.faults.hasFired(hbFaultDaemonCrash)
	})
	return sys
}

var obsWitnesses = []string{"daemon_crash_reachable", "worker_crash_reachable", "query_reply_loss_reachable", "judged_after_daemon_restart"}

func TestObserverReplacementProperties(t *testing.T) {
	t.Parallel()
	res := observerModel{}.system().Check(t, modelcheck.Options{})
	if res.Truncated {
		t.Fatal("exploration truncated")
	}
	for _, name := range obsWitnesses {
		if _, ok := res.Witness(name); !ok {
			t.Errorf("missing witness %s", name)
		}
	}
}

// Before #1807 the coordinator kept the settled turn across the observer's
// replacement, so a woken child was never judged again unless the daemon
// restarted in between.
func TestDispatchCacheKeepsTheSettledTurnAcrossObserversMutant(t *testing.T) {
	t.Parallel()
	res := observerModel{heldAcrossObservations: true}.system().Explore(modelcheck.Options{})
	hbRequireFaults(t, res, obsWitnesses)
	v, ok := res.Violation("waking_settles")
	if !ok {
		t.Fatal("mutant survived")
	}
	if last := v.Trace[len(v.Trace)-1].State; last.faults.hasFired(hbFaultDaemonCrash) {
		t.Fatalf("the counterexample needs a restart: %s", modelcheck.FormatViolation(v))
	}
	t.Log(modelcheck.FormatViolation(v))
}

// The cache is empty whenever a woken turn is judged, so a judgement that
// reads it reminds the child of a turn the parent was already told about.
func TestJudgementReadsTheDispatchCacheMutant(t *testing.T) {
	t.Parallel()
	res := observerModel{judgeFromCache: true}.system().Explore(modelcheck.Options{})
	hbRequireFaults(t, res, obsWitnesses)
	hbRequireViolation(t, res, "settled_turn_not_reminded_again")
}
