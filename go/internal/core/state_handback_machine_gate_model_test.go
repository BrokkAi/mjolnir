// Port of mj-core/src/state/handback_machine/gate_model.rs.
//
// Queue ownership and review admission around a child's ended turn.

package core

import (
	"fmt"
	"iter"

	"github.com/BrokkAi/mjolnir/go/internal/modelcheck"
	"slices"
	"testing"
)

type gateQuery struct {
	revision    uint8
	review      bool
	queued      bool
	noticedTurn hbOption[uint64]
}

type gateReview struct {
	review   bool
	finished bool
}

type gateState struct {
	faults           hbFaultBudget
	reviewer         bool
	legacy           bool
	successorActive  bool
	projectionFresh  bool
	noticedTurn      hbOption[uint64]
	observedNotice   hbOption[uint64]
	reviewReply      bool
	reconcileReply   hbOption[gateReview]
	reconciledReview hbOption[gateReview]
	// Review and worker queue facts survive a daemon restart.
	reviewOpen    bool
	reviewUnknown bool
	reviewOpened  bool
	queued        bool
	revision      uint8
	localRecorded bool
	localCached   bool
	// These are coordinator and worker volatile observations.
	daemonUp                   bool
	workerUp                   bool
	queryReply                 hbOption[gateQuery]
	observedRevision           hbOption[uint8]
	observedQueue              bool
	observedReview             bool
	recoveryWaits              bool
	judged                     bool
	judgedDuringQueue          bool
	judgedDuringReview         bool
	judgedDuringObservedReview bool
	localResultNeedsCache      bool
	localReply                 bool
	attemptedLocal             bool
	acceptedDuringReview       bool
	attemptedFinish            bool
	localReportedWhileBlocked  bool
}

type gateAction int

const (
	gateActionCrashDaemon gateAction = iota
	gateActionRestartDaemon
	gateActionCrashWorker
	gateActionRestartWorker
	gateActionQueryWorker
	gateActionQueryReply
	gateActionLoseQueryReply
	gateActionCloseReview
	gateActionResolveUnknown
	gateActionStartSuccessor
	gateActionCatchUpView
	gateActionNoticeSuccessor
	gateActionOpenReview
	gateActionReviewOpenReply
	gateActionLoseReviewOpenReply
	gateActionResolveQueue
	gateActionReconcileQuery
	gateActionReconcileReply
	gateActionLoseReconcileReply
	gateActionJudge
	gateActionLocalHandback
	gateActionCacheLocalResult
	gateActionLocalHandbackReply
	gateActionLoseLocalHandbackReply
	gateActionLocalFinish
)

// gateActions lists every action with its required faults, as the Rust
// gate_actions! macro declares them.
var gateActions = []struct {
	action gateAction
	faults []hbFault
}{
	{gateActionCrashDaemon, []hbFault{hbFaultDaemonCrash}}, {gateActionRestartDaemon, nil},
	{gateActionCrashWorker, []hbFault{hbFaultWorkerCrash}}, {gateActionRestartWorker, nil},
	{gateActionQueryWorker, []hbFault{hbFaultQuery}}, {gateActionQueryReply, nil}, {gateActionLoseQueryReply, nil},
	{gateActionCloseReview, nil}, {gateActionResolveUnknown, nil}, {gateActionStartSuccessor, nil},
	{gateActionCatchUpView, nil}, {gateActionNoticeSuccessor, nil},
	{gateActionOpenReview, []hbFault{hbFaultReviewOpen}}, {gateActionReviewOpenReply, nil},
	{gateActionLoseReviewOpenReply, nil}, {gateActionResolveQueue, nil},
	{gateActionReconcileQuery, []hbFault{hbFaultReconcileReview}}, {gateActionReconcileReply, nil},
	{gateActionLoseReconcileReply, nil},
	{gateActionJudge, nil}, {gateActionLocalHandback, []hbFault{hbFaultLocalHandback}}, {gateActionCacheLocalResult, nil},
	{gateActionLocalHandbackReply, nil}, {gateActionLoseLocalHandbackReply, nil}, {gateActionLocalFinish, nil},
}

type gateMutant int

const (
	gateMutantNone gateMutant = iota
	gateMutantIgnoreReview
	gateMutantStaleReview
	gateMutantIgnoreQueue
	gateMutantReviewerIgnoresQueue
	gateMutantLocalIgnoresReview
	gateMutantFinishIgnoresReview
	gateMutantForgetQueuedOnCrash
	gateMutantJudgeStalls
)

type gateModel struct {
	mutant gateMutant
	local  bool
}

func (m gateModel) enabledAction(a gateAction) bool {
	switch a {
	case gateActionLocalHandback, gateActionCacheLocalResult, gateActionLocalHandbackReply,
		gateActionLoseLocalHandbackReply, gateActionLocalFinish:
		return m.local
	case gateActionCrashDaemon, gateActionRestartDaemon, gateActionCrashWorker, gateActionRestartWorker:
		return true
	default:
		return !m.local
	}
}

func (m gateModel) requiredFaults() uint64 {
	var mask uint64
	for _, entry := range gateActions {
		if m.enabledAction(entry.action) {
			mask |= hbFaultMask(entry.faults...)
		}
	}
	return mask
}

func (m gateModel) InitStates() []gateState {
	required := m.requiredFaults()
	var states []gateState
	for _, reviewer := range []bool{false, true} {
		for review := 0; review < 3; review++ {
			for _, legacy := range []bool{false, true} {
				states = append(states, gateState{
					faults:        newHBFaultBudget(required, required),
					reviewer:      reviewer,
					legacy:        legacy,
					reviewOpen:    review == 0,
					reviewUnknown: review == 1,
					reviewOpened:  review != 2,
					queued:        true,
					daemonUp:      true,
					workerUp:      true,
				})
			}
		}
	}
	return states
}

func (m gateModel) Actions(s gateState) []gateAction {
	var out []gateAction
	if s.daemonUp && s.faults.available(hbFaultDaemonCrash) {
		out = append(out, gateActionCrashDaemon)
	}
	if !s.daemonUp {
		out = append(out, gateActionRestartDaemon)
	}
	if s.workerUp && s.faults.available(hbFaultWorkerCrash) {
		out = append(out, gateActionCrashWorker)
	}
	if !s.workerUp {
		out = append(out, gateActionRestartWorker)
	}
	if s.daemonUp && s.workerUp && s.queryReply.isNone() &&
		!(s.observedRevision.some && s.observedRevision.value == s.revision) {
		out = append(out, gateActionQueryWorker)
	}
	if s.daemonUp && s.queryReply.some {
		out = append(out, gateActionQueryReply)
		if s.faults.available(hbFaultQuery) {
			out = append(out, gateActionLoseQueryReply)
		}
	}
	if s.successorActive && !s.projectionFresh {
		out = append(out, gateActionCatchUpView)
	}
	if s.successorActive && s.noticedTurn.isNone() {
		out = append(out, gateActionNoticeSuccessor)
	}
	if s.reviewOpen {
		out = append(out, gateActionCloseReview)
	}
	if s.reviewUnknown {
		out = append(out, gateActionResolveUnknown)
	}
	if s.legacy && s.workerUp && !s.judged && !s.successorActive && !s.reviewOpened {
		out = append(out, gateActionStartSuccessor)
	}
	// A legacy tool call needs a child turn; a person may start review directly.
	if s.daemonUp && !s.judged && !s.reviewOpen && !s.reviewUnknown && !s.reviewOpened &&
		((s.legacy && s.successorActive) || !s.legacy) && !s.reviewReply {
		out = append(out, gateActionOpenReview)
	}
	if s.reviewReply {
		out = append(out, gateActionReviewOpenReply)
		if s.faults.available(hbFaultReviewOpen) {
			out = append(out, gateActionLoseReviewOpenReply)
		}
	}
	if s.queued {
		out = append(out, gateActionResolveQueue)
	}
	if s.daemonUp && s.observedRevision.some && !s.judged && !s.recoveryWaits &&
		s.reconcileReply.isNone() && s.reconciledReview.isNone() {
		out = append(out, gateActionReconcileQuery)
	}
	if s.daemonUp && s.reconcileReply.some {
		out = append(out, gateActionReconcileReply)
		if s.faults.available(hbFaultReconcileReview) {
			out = append(out, gateActionLoseReconcileReply)
		}
	}
	if s.daemonUp && s.observedRevision.some && !s.judged && (s.recoveryWaits || s.reconciledReview.some) {
		out = append(out, gateActionJudge)
	}
	if s.workerUp && !s.attemptedLocal && !s.localResultNeedsCache && !s.localReply {
		out = append(out, gateActionLocalHandback)
	}
	if s.workerUp && s.localResultNeedsCache {
		out = append(out, gateActionCacheLocalResult)
	}
	if s.workerUp && s.localReply {
		out = append(out, gateActionLocalHandbackReply)
		if s.faults.available(hbFaultLocalHandback) {
			out = append(out, gateActionLoseLocalHandbackReply)
		}
	}
	if s.workerUp && !s.attemptedFinish {
		out = append(out, gateActionLocalFinish)
	}
	return out
}

func (m gateModel) NextState(s gateState, action gateAction) (gateState, bool) {
	if !m.enabledAction(action) {
		return gateState{}, false
	}
	n := s
	switch action {
	case gateActionCrashDaemon:
		n.daemonUp = false
		n.queryReply = hbOption[gateQuery]{}
		n.observedRevision = hbOption[uint8]{}
		n.observedQueue = false
		n.observedReview = false
		n.recoveryWaits = false
		n.observedNotice = hbOption[uint64]{}
		n.reconcileReply = hbOption[gateReview]{}
		n.reconciledReview = hbOption[gateReview]{}
		n.reviewReply = false
		n.judged = false
		n.faults.fire(hbFaultDaemonCrash)
	case gateActionRestartDaemon:
		n.daemonUp = true
	case gateActionCrashWorker:
		n.workerUp = false
		n.localResultNeedsCache = false
		n.localReply = false
		n.reviewReply = false
		n.faults.fire(hbFaultWorkerCrash)
	case gateActionRestartWorker:
		n.workerUp = true
	case gateActionQueryWorker:
		n.queryReply = hbSomeOf(gateQuery{s.revision, s.reviewOpen || s.reviewUnknown, s.queued, s.noticedTurn})
	case gateActionQueryReply:
		if !s.queryReply.some {
			return gateState{}, false
		}
		reply := s.queryReply.value
		queue := reply.queued && m.mutant != gateMutantIgnoreQueue &&
			!(m.mutant == gateMutantForgetQueuedOnCrash && s.faults.hasFired(hbFaultDaemonCrash))
		image := ChildFinishImage{
			CompletedOrdinal: 1,
			ReviewOpen:       reply.review && m.mutant != gateMutantIgnoreReview,
			HandbackQueued:   queue,
		}
		if reply.noticedTurn.some {
			image.NoticedTurn = hbU64(reply.noticedTurn.value)
		}
		n.recoveryWaits = slices.ContainsFunc(Recover(&image), func(effect ChildEffect) bool {
			return effect.Kind == ChildEffectKindWait
		})
		n.queryReply = hbOption[gateQuery]{}
		n.observedRevision = hbSomeOf(reply.revision)
		n.observedNotice = reply.noticedTurn
		n.observedQueue = queue
		n.observedReview = reply.review
	case gateActionLoseQueryReply:
		n.queryReply = hbOption[gateQuery]{}
		n.faults.fire(hbFaultQuery)
	case gateActionCloseReview:
		n.reviewOpen = false
		n.revision++
	case gateActionResolveUnknown:
		n.reviewUnknown = false
		n.revision++
	case gateActionStartSuccessor:
		n.successorActive = true
	case gateActionCatchUpView:
		n.projectionFresh = true
	case gateActionNoticeSuccessor:
		n.noticedTurn = hbSomeOf(uint64(2))
	case gateActionOpenReview:
		n.reviewReply = true
		n.reviewOpen = true
		n.reviewOpened = true
		n.revision++
	case gateActionReviewOpenReply:
		n.reviewReply = false
	case gateActionLoseReviewOpenReply:
		n.reviewReply = false
		n.faults.fire(hbFaultReviewOpen)
	case gateActionReconcileQuery:
		newest := uint64(1)
		if s.successorActive && s.projectionFresh {
			newest = 2
		}
		finished := projViewHasFinished(newest, 1)
		n.reconcileReply = hbSomeOf(gateReview{s.reviewOpen || s.reviewUnknown, finished})
	case gateActionReconcileReply:
		n.reconciledReview = s.reconcileReply
		n.reconcileReply = hbOption[gateReview]{}
	case gateActionLoseReconcileReply:
		n.reconcileReply = hbOption[gateReview]{}
		n.faults.fire(hbFaultReconcileReview)
	case gateActionResolveQueue:
		n.queued = false
		n.revision++
	case gateActionJudge:
		obsoleteImage := ChildFinishImage{CompletedOrdinal: 1}
		if s.observedNotice.some {
			obsoleteImage.NoticedTurn = hbU64(s.observedNotice.value)
		}
		obsolete := slices.Contains(SettleChildStep(&obsoleteImage), ChildEffectOf(ChildEffectKindSettled))
		var blocked bool
		if s.reviewer {
			blocked = ReviewerWaitsForHandback(false, s.observedQueue && m.mutant != gateMutantReviewerIgnoresQueue)
		} else {
			// Settlement and the host's grant are atomic. If a review opened
			// after reconciliation, retry once the host can grant the hold.
			blocked = s.recoveryWaits || (m.mutant != gateMutantStaleReview && (s.reviewOpen || s.reviewUnknown))
		}
		if blocked || m.mutant == gateMutantJudgeStalls {
			return gateState{}, false
		}
		// Reconciliation can see an open review or a newer active turn.
		var review, finished bool
		if s.reviewer {
			review, finished = false, true
		} else {
			if !s.reconciledReview.some {
				return gateState{}, false
			}
			review, finished = s.reconciledReview.value.review, s.reconciledReview.value.finished
		}
		var report ReportFact
		if review {
			report = ReportFactAwaiting{}
		} else {
			switch FinishDispositionOf(finished, finished, false) {
			case FinishDispositionNotFinished:
				report = ReportFactNotFinished{NewerOrActive: s.successorActive}
			case FinishDispositionReported:
				report = ReportFactTold{}
			case FinishDispositionReady:
				panic("scenario starts with its finish marker")
			}
		}
		noWait := false
		effect := SettleChildStep(&ChildFinishImage{ReportFact: report, ParentWait: &noWait})
		if !obsolete && slices.Contains(effect, ChildEffectOf(ChildEffectKindRetryPark)) {
			// Reuse the observation but ask for a fresh report. Collapse
			// retries while the host would still give the same answer.
			if s.reviewOpen || s.reviewUnknown {
				return gateState{}, false
			}
			n.reconciledReview = hbOption[gateReview]{}
			return n, true
		}
		n.judged = true
		acted := !obsolete && slices.Contains(effect, ChildEffectOf(ChildEffectKindPark))
		n.judgedDuringQueue = n.judgedDuringQueue || (!obsolete && s.queued)
		n.judgedDuringReview = n.judgedDuringReview || (acted && !s.reviewer && (s.reviewOpen || s.reviewUnknown))
		n.judgedDuringObservedReview = n.judgedDuringObservedReview || (!obsolete && !s.reviewer && s.observedReview)
	case gateActionLocalFinish:
		n.attemptedFinish = true
		facts := LocalTurnFacts{
			ReviewOpen: (s.reviewOpen || s.reviewUnknown) && m.mutant != gateMutantFinishIgnoresReview,
		}
		_, reported := LocalFinishDecision(&facts).(LocalFinishReport)
		n.localReportedWhileBlocked = (s.reviewOpen || s.reviewUnknown) && reported
	case gateActionLocalHandback:
		if s.localCached {
			n.localReply = true
			return n, true
		}
		snapshot := NewRelaySnapshot("child")
		request := SubagentHandback{CommandID: "turn", Message: "answer"}
		if s.localRecorded {
			snapshot.RecordedHandbacks = append(snapshot.RecordedHandbacks, request)
		}
		decision := RecordLocalHandback(&snapshot, &request,
			(s.reviewOpen || s.reviewUnknown) && m.mutant != gateMutantLocalIgnoresReview)
		n.acceptedDuringReview = n.acceptedDuringReview ||
			((s.reviewOpen || s.reviewUnknown) && decision.Admission == HandbackAdmissionRecord)
		if decision.Admission == HandbackAdmissionRecord {
			n.localRecorded = true
		}
		n.localResultNeedsCache = true
	case gateActionCacheLocalResult:
		n.localResultNeedsCache = false
		n.localCached = true
		n.localReply = true
	case gateActionLocalHandbackReply:
		n.localReply = false
		n.attemptedLocal = true
	case gateActionLoseLocalHandbackReply:
		n.localReply = false
		n.faults.fire(hbFaultLocalHandback)
	}
	return n, true
}

func (s gateState) Clone() gateState { return s }
func (s gateState) Key() string {
	return fmt.Sprintf("faults=%v\nreviewer=%v\nlegacy=%v\nsuccessorActive=%v\nprojectionFresh=%v\nnoticedTurn=%v\nobservedNotice=%v\nreviewReply=%v\nreconcileReply=%v\nreconciledReview=%v\nreviewOpen=%v\nreviewUnknown=%v\nreviewOpened=%v\nqueued=%v\nrevision=%v\nlocalRecorded=%v\nlocalCached=%v\ndaemonUp=%v\nworkerUp=%v\nqueryReply=%v\nobservedRevision=%v\nobservedQueue=%v\nobservedReview=%v\nrecoveryWaits=%v\njudged=%v\njudgedDuringQueue=%v\njudgedDuringReview=%v\njudgedDuringObservedReview=%v\nlocalResultNeedsCache=%v\nlocalReply=%v\nattemptedLocal=%v\nacceptedDuringReview=%v\nattemptedFinish=%v\nlocalReportedWhileBlocked=%v\n", s.faults, s.reviewer, s.legacy, s.successorActive, s.projectionFresh, s.noticedTurn, s.observedNotice, s.reviewReply, s.reconcileReply, s.reconciledReview, s.reviewOpen, s.reviewUnknown, s.reviewOpened, s.queued, s.revision, s.localRecorded, s.localCached, s.daemonUp, s.workerUp, s.queryReply, s.observedRevision, s.observedQueue, s.observedReview, s.recoveryWaits, s.judged, s.judgedDuringQueue, s.judgedDuringReview, s.judgedDuringObservedReview, s.localResultNeedsCache, s.localReply, s.attemptedLocal, s.acceptedDuringReview, s.attemptedFinish, s.localReportedWhileBlocked)
}
func (m gateModel) Name() string { return "gate" }
func (m gateModel) Moves(s gateState) iter.Seq2[string, gateState] {
	return func(yield func(string, gateState) bool) {
		for _, a := range m.Actions(s) {
			n, ok := m.NextState(s, a)
			if ok && !yield(fmt.Sprintf("action %d", a), n) {
				return
			}
		}
	}
}
func (m gateModel) terminal(s gateState) bool {
	for range m.Moves(s) {
		return false
	}
	return true
}
func (m gateModel) system() (*modelcheck.System[gateState], []string) {
	sys := modelcheck.New(m.InitStates()...).Actor(m).Acyclic("acyclic")
	if !m.local {
		hbInvariant(sys, "queue_owns_handback", func(s gateState) bool { return !s.judgedDuringQueue })
		hbInvariant(sys, "review_holds_plain_child", func(s gateState) bool { return !s.judgedDuringObservedReview })
		hbInvariant(sys, "review_holds_current_child", func(s gateState) bool { return !s.judgedDuringReview })
		hbInvariant(sys, "review_holds_person_child", func(s gateState) bool { return !(!s.legacy && s.judgedDuringReview) })
		hbInvariant(sys, "review_holds_legacy_child", func(s gateState) bool { return !(s.legacy && s.successorActive && s.judgedDuringReview) })
		hbInvariant(sys, "gate_settled", func(s gateState) bool { return !m.terminal(s) || s.judged })
	} else {
		hbInvariant(sys, "review_refuses_local_handback", func(s gateState) bool { return !s.acceptedDuringReview })
		hbInvariant(sys, "local_finish_defers_to_review", func(s gateState) bool { return !s.localReportedWhileBlocked })
	}
	var names []string
	for _, entry := range gateActions {
		if !m.enabledAction(entry.action) {
			continue
		}
		for _, fault := range entry.faults {
			var name string
			switch fault {
			case hbFaultDaemonCrash:
				name = "daemon_crash_reachable"
			case hbFaultWorkerCrash:
				name = "worker_crash_reachable"
			case hbFaultQuery:
				name = "query_reply_loss_reachable"
			case hbFaultReviewOpen:
				name = "review_open_reply_loss_reachable"
			case hbFaultReconcileReview:
				name = "reconcile_review_reply_loss_reachable"
			case hbFaultLocalHandback:
				name = "handback_reply_loss_reachable"
			default:
				panic("fault is not used in gate scenario")
			}
			names = append(names, name)
			sys.Reachable(name, func(s gateState) bool { return s.faults.hasFired(fault) })
		}
	}
	return sys, names
}

func TestReviewAndHandbackQueueProperties(t *testing.T) {
	t.Parallel()
	model := gateModel{local: false, mutant: gateMutantNone}
	sys, _ := model.system()
	checker := sys.Check(t, modelcheck.Options{})
	if checker.Truncated {
		t.Fatal("exploration truncated")
	}
}

// gateNames is the defect property plus every `sometimes` property of the
// model, the names the Rust tests wait on with finish_when.
func gateAssertAllDiscovered(t *testing.T, model gateModel, defect string) {
	t.Helper()
	sys, faults := model.system()
	names := []string{defect}
	for _, name := range faults {
		if !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	for _, name := range names {
		hbRequireNamed(t, sys, name)
	}
}

func gateMutantModel(mutant gateMutant) gateModel {
	return gateModel{
		local:  mutant == gateMutantLocalIgnoresReview || mutant == gateMutantFinishIgnoresReview,
		mutant: mutant,
	}
}

func TestOpenReviewIsJudgedMutant(t *testing.T) {
	t.Parallel()
	gateAssertAllDiscovered(t, gateMutantModel(gateMutantIgnoreReview), "review_holds_plain_child")
}

func TestQueuedHandbackIsJudgedMutant(t *testing.T) {
	t.Parallel()
	gateAssertAllDiscovered(t, gateMutantModel(gateMutantIgnoreQueue), "queue_owns_handback")
}

func TestReviewerQueuedHandbackIsJudgedMutant(t *testing.T) {
	t.Parallel()
	gateAssertAllDiscovered(t, gateMutantModel(gateMutantReviewerIgnoresQueue), "queue_owns_handback")
}

func TestLocalHandbackIgnoresReviewMutant(t *testing.T) {
	t.Parallel()
	gateAssertAllDiscovered(t, gateMutantModel(gateMutantLocalIgnoresReview), "review_refuses_local_handback")
}

func TestLocalFinishIgnoresReviewMutant(t *testing.T) {
	t.Parallel()
	gateAssertAllDiscovered(t, gateMutantModel(gateMutantFinishIgnoresReview), "local_finish_defers_to_review")
}

func TestDaemonRestartForgetsQueuedHandbackMutant(t *testing.T) {
	t.Parallel()
	gateAssertAllDiscovered(t, gateMutantModel(gateMutantForgetQueuedOnCrash), "queue_owns_handback")
}

func TestJudgeStallsMutant(t *testing.T) {
	t.Parallel()
	gateAssertAllDiscovered(t, gateMutantModel(gateMutantJudgeStalls), "gate_settled")
}

// The stale-review mutant misses a person's review opened after reconciliation.
func TestStaleReviewObservationAfterPersonOpensReview(t *testing.T) {
	t.Parallel()
	gateAssertAllDiscovered(t, gateMutantModel(gateMutantStaleReview),
		"review_holds_person_child")
}

func TestLocalReviewAdmissionProperties(t *testing.T) {
	t.Parallel()
	model := gateModel{mutant: gateMutantNone, local: true}
	sys, _ := model.system()
	checker := sys.Check(t, modelcheck.Options{})
	if checker.Truncated {
		t.Fatal("exploration truncated")
	}
}

// The stale-review mutant misses a legacy successor's review while
// its noticed turn and projection still lag.
func TestStaleReviewObservationAfterLegacySuccessorStarts(t *testing.T) {
	t.Parallel()
	gateAssertAllDiscovered(t, gateMutantModel(gateMutantStaleReview),
		"review_holds_legacy_child")
}
