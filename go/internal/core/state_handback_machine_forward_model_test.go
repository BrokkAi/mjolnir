// Port of mj-core/src/state/handback_machine/forward_model.rs.
//
// Forwarding a child's question follows the child's durable lifecycle.

package core

import "testing"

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

func (m forwardModel) Properties() []ModelProperty[fwdState] {
	props := []ModelProperty[fwdState]{
		ModelAlwaysProperty("no_forward_to_stopped_child", func(s fwdState) bool { return !s.forwardedAfterStop }),
		ModelAlwaysProperty("stopped_child_question_is_pruned", func(s fwdState) bool {
			return !s.stopped || !s.rowPending || !modelIsTerminal(m, s)
		}),
	}
	for _, entry := range fwdActions {
		for _, fault := range entry.faults {
			switch fault {
			case hbFaultDaemonCrash:
				props = append(props, ModelSometimesProperty("daemon_crash_reachable", func(s fwdState) bool {
					return s.faults.hasFired(hbFaultDaemonCrash)
				}))
			case hbFaultWorkerCrash:
				props = append(props, ModelSometimesProperty("worker_crash_reachable", func(s fwdState) bool {
					return s.faults.hasFired(hbFaultWorkerCrash)
				}))
			case hbFaultSnapshotRead:
				props = append(props, ModelSometimesProperty("query_reply_loss_reachable", func(s fwdState) bool {
					return s.faults.hasFired(hbFaultSnapshotRead)
				}))
			case hbFaultStopWrite:
				props = append(props, ModelSometimesProperty("stop_reply_loss_reachable", func(s fwdState) bool {
					return s.faults.hasFired(hbFaultStopWrite)
				}))
			case hbFaultForwardWrite:
				props = append(props, ModelSometimesProperty("forward_reply_loss_reachable", func(s fwdState) bool {
					return s.faults.hasFired(hbFaultForwardWrite)
				}))
			case hbFaultPruneWrite:
				props = append(props, ModelSometimesProperty("prune_reply_loss_reachable", func(s fwdState) bool {
					return s.faults.hasFired(hbFaultPruneWrite)
				}))
			default:
				panic("fault is not used by forward scenario")
			}
		}
	}
	return props
}

func (m forwardModel) Key(s fwdState) string { return modelKey(s) }

// ValueKey identifies a state by its value: no field is a slice, map or
// function.
func (m forwardModel) ValueKey(s fwdState) any { return s }

func TestStoppedChildDoesNotReceiveForwardedQuestions(t *testing.T) {
	t.Parallel()
	model := forwardModel{ignoreState: false, ignorePrune: false}
	modelAssertAcyclic(t, model)
	checker := modelCheck(model, 0)
	hbAssertFaultWitnesses(t, checker)
	t.Logf("model_metrics states=%d unique=%d", checker.StateCount(), checker.UniqueStateCount())
	checker.AssertProperties(t)
}

func TestStoppedChildReceivesForwardedQuestionMutant(t *testing.T) {
	t.Parallel()
	checker := modelCheck(forwardModel{ignoreState: true, ignorePrune: false}, 0)
	hbAssertFaultWitnesses(t, checker)
	t.Logf("model_metrics states=%d unique=%d", checker.StateCount(), checker.UniqueStateCount())
	checker.AssertAnyDiscovery(t, "no_forward_to_stopped_child")
}

func TestStaleQuestionIsNotPrunedMutant(t *testing.T) {
	t.Parallel()
	checker := modelCheck(forwardModel{ignoreState: false, ignorePrune: true}, 0)
	hbAssertFaultWitnesses(t, checker)
	t.Logf("model_metrics states=%d unique=%d", checker.StateCount(), checker.UniqueStateCount())
	checker.AssertAnyDiscovery(t, "stopped_child_question_is_pruned")
}
