// Port of mj-core/src/state/handback_machine/forward_model.rs.
//
// Forwarding a child's question follows the child's durable lifecycle.

package core

import (
	"fmt"
	"github.com/BrokkAi/mjolnir/go/internal/modelcheck"
	"iter"
	"testing"
)

type fwdQuery struct {
	stopped  bool
	question bool
}

type fwdState struct {
	faults hbFaultBudget
	// The stopped record, pending question, and outbox row survive crashes.
	stopped            bool
	questionWaiting    bool
	rowPending         bool
	pruned             bool
	forwardedAfterStop bool
	daemonUp           bool
	workerUp           bool
	observed           bool
	due                bool
	queryReply         hbOption[fwdQuery]
	forwardReply       bool
	stopReply          bool
	pruneReply         bool
}

type fwdAction int

const (
	fwdActionCrashDaemon fwdAction = iota
	fwdActionRestartDaemon
	fwdActionCrashWorker
	fwdActionRestartWorker
	fwdActionQueryStore
	fwdActionQueryReply
	fwdActionLoseQueryReply
	fwdActionStop
	fwdActionStopReply
	fwdActionLoseStopReply
	fwdActionForward
	fwdActionForwardReply
	fwdActionLoseForwardReply
	fwdActionPrune
	fwdActionPruneReply
	fwdActionLosePruneReply
)

// fwdActions lists every action with its required faults, as the Rust
// forward_actions! macro declares them.
var fwdActions = []struct {
	action fwdAction
	faults []hbFault
}{
	{fwdActionCrashDaemon, []hbFault{hbFaultDaemonCrash}}, {fwdActionRestartDaemon, nil},
	{fwdActionCrashWorker, []hbFault{hbFaultWorkerCrash}}, {fwdActionRestartWorker, nil},
	{fwdActionQueryStore, []hbFault{hbFaultSnapshotRead}}, {fwdActionQueryReply, nil}, {fwdActionLoseQueryReply, nil},
	{fwdActionStop, []hbFault{hbFaultStopWrite}}, {fwdActionStopReply, nil}, {fwdActionLoseStopReply, nil},
	{fwdActionForward, []hbFault{hbFaultForwardWrite}}, {fwdActionForwardReply, nil}, {fwdActionLoseForwardReply, nil},
	{fwdActionPrune, []hbFault{hbFaultPruneWrite}}, {fwdActionPruneReply, nil}, {fwdActionLosePruneReply, nil},
}

type forwardModel struct {
	ignoreState bool
	ignorePrune bool
}

func fwdRequiredFaults() uint64 {
	var mask uint64
	for _, entry := range fwdActions {
		mask |= hbFaultMask(entry.faults...)
	}
	return mask
}

func fwdLifecycle(stopped bool) SessionState {
	if stopped {
		return SessionStateStopped
	}
	return SessionStateRunning
}

func (m forwardModel) InitStates() []fwdState {
	required := fwdRequiredFaults()
	initial := fwdState{
		faults:          newHBFaultBudget(required, required),
		questionWaiting: true,
		daemonUp:        true,
		workerUp:        true,
	}
	priorPrune := initial
	priorPrune.stopped = true
	priorPrune.questionWaiting = false
	priorPrune.pruned = true
	priorPrune.pruneReply = true
	return []fwdState{initial, priorPrune}
}

func (m forwardModel) Actions(s fwdState) []fwdAction {
	var out []fwdAction
	if s.daemonUp && s.faults.available(hbFaultDaemonCrash) {
		out = append(out, fwdActionCrashDaemon)
	}
	if !s.daemonUp {
		out = append(out, fwdActionRestartDaemon)
	}
	if s.workerUp && s.faults.available(hbFaultWorkerCrash) {
		out = append(out, fwdActionCrashWorker)
	}
	if !s.workerUp {
		out = append(out, fwdActionRestartWorker)
	}
	if s.daemonUp && !s.observed && s.queryReply.isNone() {
		out = append(out, fwdActionQueryStore)
	}
	if s.daemonUp && s.queryReply.some {
		out = append(out, fwdActionQueryReply)
		if s.faults.available(hbFaultSnapshotRead) {
			out = append(out, fwdActionLoseQueryReply)
		}
	}
	if s.daemonUp && !s.stopped && !s.stopReply {
		out = append(out, fwdActionStop)
	}
	if s.daemonUp && s.stopReply {
		out = append(out, fwdActionStopReply)
		if s.faults.available(hbFaultStopWrite) {
			out = append(out, fwdActionLoseStopReply)
		}
	}
	if s.daemonUp && s.observed && s.due && !s.forwardReply {
		out = append(out, fwdActionForward)
	}
	if s.daemonUp && s.forwardReply {
		out = append(out, fwdActionForwardReply)
		if s.faults.available(hbFaultForwardWrite) {
			out = append(out, fwdActionLoseForwardReply)
		}
	}
	if s.daemonUp && s.rowPending && !s.pruneReply {
		out = append(out, fwdActionPrune)
	}
	if s.daemonUp && s.pruneReply {
		out = append(out, fwdActionPruneReply)
		if s.faults.available(hbFaultPruneWrite) {
			out = append(out, fwdActionLosePruneReply)
		}
	}
	return out
}

func (m forwardModel) NextState(s fwdState, action fwdAction) (fwdState, bool) {
	n := s
	switch action {
	case fwdActionCrashDaemon:
		n.daemonUp = false
		n.observed = false
		n.due = false
		n.queryReply = hbOption[fwdQuery]{}
		n.forwardReply = false
		n.stopReply = false
		n.pruneReply = false
		n.faults.fire(hbFaultDaemonCrash)
	case fwdActionRestartDaemon:
		n.daemonUp = true
	case fwdActionCrashWorker:
		n.workerUp = false
		n.faults.fire(hbFaultWorkerCrash)
	case fwdActionRestartWorker:
		n.workerUp = true
	case fwdActionQueryStore:
		n.queryReply = hbSomeOf(fwdQuery{s.stopped, s.questionWaiting})
	case fwdActionQueryReply:
		if !s.queryReply.some {
			return fwdState{}, false
		}
		reply := s.queryReply.value
		n.queryReply = hbOption[fwdQuery]{}
		n.observed = true
		// Startup reconciliation reads the durable question and uses
		// the same lifecycle predicate as the store writer.
		n.due = reply.question && fwdLifecycle(reply.stopped).CanReceiveChildWork()
	case fwdActionLoseQueryReply:
		n.queryReply = hbOption[fwdQuery]{}
		n.faults.fire(hbFaultSnapshotRead)
	case fwdActionStop:
		n.stopped = true
		n.stopReply = true
	case fwdActionStopReply:
		n.stopReply = false
	case fwdActionLoseStopReply:
		n.stopReply = false
		n.observed = false
		n.due = false
		n.faults.fire(hbFaultStopWrite)
	case fwdActionForward:
		receivable := fwdLifecycle(s.stopped).CanReceiveChildWork()
		if (receivable || m.ignoreState) && !s.rowPending && !s.pruned {
			n.rowPending = true
			n.forwardedAfterStop = s.stopped
		}
		n.due = false
		n.forwardReply = true
	case fwdActionForwardReply:
		n.forwardReply = false
	case fwdActionLoseForwardReply:
		n.forwardReply = false
		n.observed = false
		n.faults.fire(hbFaultForwardWrite)
	case fwdActionPrune:
		if fwdLifecycle(s.stopped).CanReceiveChildWork() || m.ignorePrune {
			return fwdState{}, false
		}
		row := OutboxRow{}
		if _, pruned := ApplyRow(&row, RowEventPrune{Reason: "child cannot receive work"}).(RowDecisionPruned); !pruned {
			return fwdState{}, false
		}
		n.rowPending = false
		n.pruned = true
		n.pruneReply = true
	case fwdActionPruneReply:
		n.pruneReply = false
	case fwdActionLosePruneReply:
		n.pruneReply = false
		n.faults.fire(hbFaultPruneWrite)
	}
	return n, true
}

func (s fwdState) Clone() fwdState { return s }
func (s fwdState) Key() string {
	return fmt.Sprintf("faults=%v\nstopped=%v\nquestionWaiting=%v\nrowPending=%v\npruned=%v\nforwardedAfterStop=%v\ndaemonUp=%v\nworkerUp=%v\nobserved=%v\ndue=%v\nqueryReply=%v\nforwardReply=%v\nstopReply=%v\npruneReply=%v\n", s.faults, s.stopped, s.questionWaiting, s.rowPending, s.pruned, s.forwardedAfterStop, s.daemonUp, s.workerUp, s.observed, s.due, s.queryReply, s.forwardReply, s.stopReply, s.pruneReply)
}
func (m forwardModel) Name() string { return "forward" }
func (m forwardModel) Moves(s fwdState) iter.Seq2[string, fwdState] {
	return func(yield func(string, fwdState) bool) {
		for _, action := range m.Actions(s) {
			next, ok := m.NextState(s, action)
			if ok && !yield(fmt.Sprintf("action %v", action), next) {
				return
			}
		}
	}
}
func (m forwardModel) terminal(s fwdState) bool {
	for range m.Moves(s) {
		return false
	}
	return true
}
func (m forwardModel) system() (*modelcheck.System[fwdState], []string) {
	sys := modelcheck.New(m.InitStates()...).Actor(m).Acyclic("acyclic")
	var faults []string

	hbInvariant(sys, "no_forward_to_stopped_child", func(s fwdState) bool { return !s.forwardedAfterStop })
	hbInvariant(sys, "stopped_child_question_is_pruned", func(s fwdState) bool {
		return !s.stopped || !s.rowPending || !m.terminal(s)
	})
	for _, entry := range fwdActions {
		for _, fault := range entry.faults {
			switch fault {
			case hbFaultDaemonCrash:
				faults = append(faults, "daemon_crash_reachable")
				sys.Reachable("daemon_crash_reachable", func(s fwdState) bool {
					return s.faults.hasFired(hbFaultDaemonCrash)
				})
			case hbFaultWorkerCrash:
				faults = append(faults, "worker_crash_reachable")
				sys.Reachable("worker_crash_reachable", func(s fwdState) bool {
					return s.faults.hasFired(hbFaultWorkerCrash)
				})
			case hbFaultSnapshotRead:
				faults = append(faults, "query_reply_loss_reachable")
				sys.Reachable("query_reply_loss_reachable", func(s fwdState) bool {
					return s.faults.hasFired(hbFaultSnapshotRead)
				})
			case hbFaultStopWrite:
				faults = append(faults, "stop_reply_loss_reachable")
				sys.Reachable("stop_reply_loss_reachable", func(s fwdState) bool {
					return s.faults.hasFired(hbFaultStopWrite)
				})
			case hbFaultForwardWrite:
				faults = append(faults, "forward_reply_loss_reachable")
				sys.Reachable("forward_reply_loss_reachable", func(s fwdState) bool {
					return s.faults.hasFired(hbFaultForwardWrite)
				})
			case hbFaultPruneWrite:
				faults = append(faults, "prune_reply_loss_reachable")
				sys.Reachable("prune_reply_loss_reachable", func(s fwdState) bool {
					return s.faults.hasFired(hbFaultPruneWrite)
				})
			default:
				panic("fault is not used by forward scenario")
			}
		}
	}
	return sys, faults
}

func TestStoppedChildDoesNotReceiveForwardedQuestions(t *testing.T) {
	t.Parallel()
	model := forwardModel{ignoreState: false, ignorePrune: false}
	sys, faults := (model).system()
	checker := sys.Explore(modelcheck.Options{})
	hbRequireFaults(t, checker, faults)
	for _, v := range checker.Violations {
		t.Error(modelcheck.FormatViolation(v))
	}
}

func TestStoppedChildReceivesForwardedQuestionMutant(t *testing.T) {
	t.Parallel()
	sys, faults := (forwardModel{ignoreState: true, ignorePrune: false}).system()
	checker := sys.Explore(modelcheck.Options{})
	hbRequireFaults(t, checker, faults)
	hbRequireViolation(t, checker, "no_forward_to_stopped_child")
}

func TestStaleQuestionIsNotPrunedMutant(t *testing.T) {
	t.Parallel()
	sys, faults := (forwardModel{ignoreState: false, ignorePrune: true}).system()
	checker := sys.Explore(modelcheck.Options{})
	hbRequireFaults(t, checker, faults)
	hbRequireViolation(t, checker, "stopped_child_question_is_pruned")
}
