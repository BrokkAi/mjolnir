// Port of mj-core/src/state/handback_machine/marker_model.rs.
//
// Same-turn finish identities and overlapping reconciliation snapshots.

package core

import (
	"fmt"
	"iter"

	"github.com/BrokkAi/mjolnir/go/internal/modelcheck"
	"slices"
	"testing"
)

type markerReplyKind int

const (
	markerReplyOriginalCommit markerReplyKind = iota
	markerReplyFailedQuery
	markerReplyOriginalQuery
	markerReplyFailedCommit
	markerReplyReconcile
	markerReplyRecoveryQuery
)

// markerReply is Reply; told is the payload of Reconcile(bool).
type markerReply struct {
	kind markerReplyKind
	told bool
}

type markerState struct {
	faults hbFaultBudget
	// Store and worker facts survive both crashes.
	plainA         bool
	markerB        bool
	unparked       bool
	unanswered     bool
	reconciled     bool
	unansweredTold bool
	// The coordinator's workflow, captured projections, and in-flight replies
	// are volatile. Recovery rebuilds them from the surviving facts.
	daemonUp         bool
	workerUp         bool
	needsRecovery    bool
	aborted          bool
	phase            uint8
	capturedFailed   bool
	capturedOriginal bool
	reply            hbOption[markerReply]
}

type markerAction int

const (
	markerActionCrashDaemon markerAction = iota
	markerActionRestartDaemon
	markerActionCrashWorker
	markerActionRestartWorker
	markerActionCommitOriginal
	markerActionCaptureFailedWake
	markerActionUnpark
	markerActionMessageBecomesUnanswered
	markerActionCaptureOriginal
	markerActionCommitFailedWake
	markerActionReconcileOriginal
	markerActionRecoveryRead
	markerActionReply
	markerActionLoseReply
)

// markerActions lists every action with its required faults, as the Rust
// marker_actions! macro declares them.
var markerActions = []struct {
	action markerAction
	faults []hbFault
}{
	{markerActionCrashDaemon, []hbFault{hbFaultDaemonCrash}}, {markerActionRestartDaemon, nil},
	{markerActionCrashWorker, []hbFault{hbFaultWorkerCrash}}, {markerActionRestartWorker, nil},
	{markerActionCommitOriginal, []hbFault{hbFaultMarkerOriginalCommit}},
	{markerActionCaptureFailedWake, []hbFault{hbFaultMarkerFailedQuery}},
	{markerActionUnpark, nil}, {markerActionMessageBecomesUnanswered, nil},
	{markerActionCaptureOriginal, []hbFault{hbFaultMarkerOriginalQuery}},
	{markerActionCommitFailedWake, []hbFault{hbFaultMarkerFailedCommit}},
	{markerActionReconcileOriginal, []hbFault{hbFaultMarkerReconcile}},
	{markerActionRecoveryRead, []hbFault{hbFaultMarkerRecoveryQuery}},
	{markerActionReply, nil}, {markerActionLoseReply, nil},
}

type markerModel struct{}

func markerIdentity(wakeFailed bool) *SubagentFinishIdentity {
	progress := Progress{
		FinishedSpan:         &[2]uint64{1, 7},
		LastCompletedOrdinal: hbU64(7),
		Report:               ReportStateFallback{},
		WakeError:            wakeFailed,
		ReportView:           ReportViewUnloaded{},
	}
	state := "completed"
	if wakeFailed {
		state = "failed"
	}
	identity := FinishIdentity(state, nil, &progress)
	return &identity
}

func markerReplyFault(reply markerReply) hbFault {
	switch reply.kind {
	case markerReplyOriginalCommit:
		return hbFaultMarkerOriginalCommit
	case markerReplyFailedQuery:
		return hbFaultMarkerFailedQuery
	case markerReplyOriginalQuery:
		return hbFaultMarkerOriginalQuery
	case markerReplyFailedCommit:
		return hbFaultMarkerFailedCommit
	case markerReplyReconcile:
		return hbFaultMarkerReconcile
	case markerReplyRecoveryQuery:
		return hbFaultMarkerRecoveryQuery
	}
	panic("unclassified marker reply")
}

func markerRequiredFaults() uint64 {
	var mask uint64
	for _, entry := range markerActions {
		mask |= hbFaultMask(entry.faults...)
	}
	return mask
}

// markerRecoverPhase is MarkerModel::recover_phase.
func markerRecoverPhase(s markerState) (uint8, bool) {
	image := ChildFinishImage{CompletedOrdinal: 7}
	if !slices.Contains(Recover(&image), ChildEffectOf(ChildEffectKindEnqueueReport)) {
		return 0, false
	}
	switch {
	case !s.plainA:
		return 0, true
	case !s.unparked:
		return 1, true
	case s.markerB:
		if s.capturedOriginal {
			return 6, true
		}
		return 4, true
	case !s.capturedFailed:
		return 0, false
	case !s.unanswered:
		return 3, true
	case !s.capturedOriginal:
		return 4, true
	default:
		return 5, true
	}
}

func (markerModel) InitStates() []markerState {
	required := markerRequiredFaults()
	return []markerState{{
		faults:   newHBFaultBudget(required, required),
		daemonUp: true,
		workerUp: true,
	}}
}

func (markerModel) Actions(s markerState) []markerAction {
	var out []markerAction
	if s.reconciled || s.aborted {
		if !s.daemonUp {
			out = append(out, markerActionRestartDaemon)
		}
		if !s.workerUp {
			out = append(out, markerActionRestartWorker)
		}
		return out
	}
	if s.daemonUp && s.faults.available(hbFaultDaemonCrash) {
		out = append(out, markerActionCrashDaemon)
	}
	if !s.daemonUp {
		out = append(out, markerActionRestartDaemon)
	}
	if s.workerUp && s.faults.available(hbFaultWorkerCrash) {
		out = append(out, markerActionCrashWorker)
	}
	if !s.workerUp {
		out = append(out, markerActionRestartWorker)
	}
	if !s.daemonUp {
		return out
	}
	if s.reply.some {
		out = append(out, markerActionReply)
		if s.faults.available(markerReplyFault(s.reply.value)) {
			out = append(out, markerActionLoseReply)
		}
		return out
	}
	if s.needsRecovery {
		return append(out, markerActionRecoveryRead)
	}
	switch {
	case s.phase == 0:
		out = append(out, markerActionCommitOriginal)
	case s.phase == 1 && s.workerUp:
		out = append(out, markerActionCaptureFailedWake)
	case s.phase == 2:
		out = append(out, markerActionUnpark)
	case s.phase == 3:
		out = append(out, markerActionMessageBecomesUnanswered)
	case s.phase == 4 && s.workerUp:
		out = append(out, markerActionCaptureOriginal)
	case s.phase == 5:
		out = append(out, markerActionCommitFailedWake)
	case s.phase == 6:
		out = append(out, markerActionReconcileOriginal)
	}
	return out
}

func (m markerModel) NextState(s markerState, action markerAction) (markerState, bool) {
	n := s
	switch action {
	case markerActionCrashDaemon:
		n.daemonUp = false
		n.needsRecovery = true
		n.reply = hbOption[markerReply]{}
		n.capturedFailed = false
		n.capturedOriginal = false
		n.faults.fire(hbFaultDaemonCrash)
	case markerActionRestartDaemon:
		n.daemonUp = true
	case markerActionCrashWorker:
		n.workerUp = false
		n.faults.fire(hbFaultWorkerCrash)
	case markerActionRestartWorker:
		n.workerUp = true
	case markerActionCommitOriginal:
		image := ChildFinishImage{PlainKey: "a", CorrectionKey: "ac"}
		if _, ok := SettlementPlanOf(&image, markerIdentity(false)).(SettlementPlanInsertPending); !ok {
			return markerState{}, false
		}
		n.plainA = true
		n.reply = hbSomeOf(markerReply{kind: markerReplyOriginalCommit})
	case markerActionCaptureFailedWake:
		n.reply = hbSomeOf(markerReply{kind: markerReplyFailedQuery})
	case markerActionUnpark:
		n.unparked = true
		n.phase = 3
	case markerActionMessageBecomesUnanswered:
		n.unanswered = true
		n.phase = 4
	case markerActionCaptureOriginal:
		n.reply = hbSomeOf(markerReply{kind: markerReplyOriginalQuery})
	case markerActionCommitFailedWake:
		image := ChildFinishImage{ReportedFinish: markerIdentity(false), PlainKey: "b", CorrectionKey: "bc"}
		if _, ok := SettlementPlanOf(&image, markerIdentity(true)).(SettlementPlanInsertPending); !ok {
			return markerState{}, false
		}
		n.markerB = true
		n.reply = hbSomeOf(markerReply{kind: markerReplyFailedCommit})
	case markerActionReconcileOriginal:
		image := ChildFinishImage{
			ReportedFinish: markerIdentity(true),
			PlainExists:    s.plainA,
			Unanswered:     s.unanswered,
			PeerPossible:   true,
			PlainKey:       "a",
			CorrectionKey:  "ac",
		}
		_, told := SettlementPlanOf(&image, markerIdentity(false)).(SettlementPlanInsertPending)
		n.reply = hbSomeOf(markerReply{kind: markerReplyReconcile, told: told})
	case markerActionRecoveryRead:
		n.reply = hbSomeOf(markerReply{kind: markerReplyRecoveryQuery})
	case markerActionReply:
		n.reply = hbOption[markerReply]{}
		if !s.reply.some {
			return markerState{}, false
		}
		switch reply := s.reply.value; reply.kind {
		case markerReplyOriginalCommit:
			n.phase = 1
		case markerReplyFailedQuery:
			n.capturedFailed = true
			n.phase = 2
		case markerReplyOriginalQuery:
			n.capturedOriginal = true
			if s.markerB {
				n.phase = 6
			} else {
				n.phase = 5
			}
		case markerReplyFailedCommit:
			n.phase = 6
		case markerReplyReconcile:
			n.reconciled = true
			n.unansweredTold = reply.told
		case markerReplyRecoveryQuery:
			n.needsRecovery = false
			if phase, ok := markerRecoverPhase(s); ok {
				n.phase = phase
			} else {
				n.aborted = true
			}
		}
	case markerActionLoseReply:
		if !s.reply.some {
			return markerState{}, false
		}
		reply := s.reply.value
		n.reply = hbOption[markerReply]{}
		n.faults.fire(markerReplyFault(reply))
		switch reply.kind {
		case markerReplyOriginalCommit, markerReplyFailedCommit, markerReplyReconcile:
			n.needsRecovery = true
		case markerReplyFailedQuery, markerReplyOriginalQuery, markerReplyRecoveryQuery:
		}
	}
	return n, true
}

func (s markerState) Clone() markerState { return s }
func (s markerState) Key() string {
	return fmt.Sprintf("faults=%v\nplainA=%v\nmarkerB=%v\nunparked=%v\nunanswered=%v\nreconciled=%v\nunansweredTold=%v\ndaemonUp=%v\nworkerUp=%v\nneedsRecovery=%v\naborted=%v\nphase=%v\ncapturedFailed=%v\ncapturedOriginal=%v\nreply=%v\n", s.faults, s.plainA, s.markerB, s.unparked, s.unanswered, s.reconciled, s.unansweredTold, s.daemonUp, s.workerUp, s.needsRecovery, s.aborted, s.phase, s.capturedFailed, s.capturedOriginal, s.reply)
}
func (m markerModel) Name() string { return "marker" }
func (m markerModel) Moves(s markerState) iter.Seq2[string, markerState] {
	return func(yield func(string, markerState) bool) {
		for _, a := range m.Actions(s) {
			n, ok := m.NextState(s, a)
			if ok && !yield(fmt.Sprintf("action %d", a), n) {
				return
			}
		}
	}
}
func (m markerModel) system() (*modelcheck.System[markerState], []string) {
	sys := modelcheck.New(m.InitStates()...).Actor(m).Acyclic("acyclic")
	var names []string
	hbInvariant(sys, "unanswered_not_dropped", func(s markerState) bool {
		return !s.reconciled || s.unansweredTold
	})
	hbInvariant(sys, "marker_differs_with_old_row", func(s markerState) bool {
		return !(s.plainA && s.markerB)
	})
	faultProperties := map[hbFault]string{
		hbFaultDaemonCrash:          "daemon_crash_reachable",
		hbFaultWorkerCrash:          "worker_crash_reachable",
		hbFaultMarkerOriginalCommit: "original_commit_reply_loss",
		hbFaultMarkerFailedQuery:    "failed_query_reply_loss",
		hbFaultMarkerOriginalQuery:  "original_query_reply_loss",
		hbFaultMarkerFailedCommit:   "failed_commit_reply_loss",
		hbFaultMarkerReconcile:      "reconcile_reply_loss",
		hbFaultMarkerRecoveryQuery:  "recovery_query_reply_loss",
	}
	for _, entry := range markerActions {
		for _, fault := range entry.faults {
			name, ok := faultProperties[fault]
			if !ok {
				panic("fault is not used in marker scenario")
			}
			names = append(names, name)
			sys.Reachable(name, func(s markerState) bool {
				return s.faults.hasFired(fault)
			})
		}
	}
	return sys, names
}

// #1810: a conditional same-ordinal marker replacement can skip a stale correction.
func TestSameOrdinalMarkerReplacementCanSkipAStaleCorrection(t *testing.T) {
	t.Parallel()
	model := markerModel{}
	sys, faults := model.system()
	// Check the full graph for livelock, then seek every required discovery.
	cycle := sys.Explore(modelcheck.Options{})
	if cycle.Truncated {
		t.Fatal("exploration truncated")
	}
	if v, ok := cycle.Violation("acyclic"); ok {
		t.Fatal(modelcheck.FormatViolation(v))
	}
	required := []string{"marker_differs_with_old_row", "unanswered_not_dropped"}
	for _, name := range faults {
		if !slices.Contains(required, name) {
			required = append(required, name)
		}
	}
	for _, name := range required {
		hbRequireNamed(t, sys, name)
	}
}
