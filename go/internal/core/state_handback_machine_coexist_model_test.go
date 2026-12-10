// Port of mj-core/src/state/handback_machine/coexist_model.rs.
//
// A correction and an accepted plain receipt may coexist after another
// same-ordinal finish replaces the latest marker.

package core

import (
	"slices"
	"testing"
)

type coexQuery struct {
	revision uint8
	receipt  bool
}

type coexState struct {
	faults hbFaultBudget
	// Durable rows, marker, parent acceptance, and worker receipt.
	correction    bool
	plain         bool
	plainAccepted bool
	laterRow      bool
	marker        hbOptU8
	peerAccepted  hbJournal
	receipts      hbJournal
	unanswered    bool
	// Volatile process state and request/reply slots.
	daemonUp         bool
	workerUp         bool
	peerAttempted    bool
	peerInflight     bool
	peerReply        bool
	queryReply       hbOption[coexQuery]
	observedRevision hbOptU8
	observedReceipt  bool
	workerRevision   uint8
	aReply           bool
	bReply           bool
}

type coexAction int

const (
	coexActionCrashDaemon coexAction = iota
	coexActionRestartDaemon
	coexActionCrashWorker
	coexActionRestartWorker
	coexActionQueryWorker
	coexActionQueryReply
	coexActionLoseQueryReply
	coexActionPeerSend
	coexActionPeerAccept
	coexActionPeerReply
	coexActionLosePeerReply
	coexActionRecordReceipt
	coexActionReconcileA
	coexActionAReply
	coexActionLoseAReply
	coexActionReconcileB
	coexActionBReply
	coexActionLoseBReply
)

// coexActions lists every action with its required faults, as the Rust
// coexist_actions! macro declares them.
var coexActions = []struct {
	action coexAction
	faults []hbFault
}{
	{coexActionCrashDaemon, []hbFault{hbFaultDaemonCrash}}, {coexActionRestartDaemon, nil},
	{coexActionCrashWorker, []hbFault{hbFaultWorkerCrash}}, {coexActionRestartWorker, nil},
	{coexActionQueryWorker, []hbFault{hbFaultQuery}}, {coexActionQueryReply, nil}, {coexActionLoseQueryReply, nil},
	{coexActionPeerSend, nil}, {coexActionPeerAccept, []hbFault{hbFaultPeer}}, {coexActionPeerReply, nil},
	{coexActionLosePeerReply, nil}, {coexActionRecordReceipt, nil},
	{coexActionReconcileA, []hbFault{hbFaultCoexistA}}, {coexActionAReply, nil}, {coexActionLoseAReply, nil},
	{coexActionReconcileB, []hbFault{hbFaultCoexistB}}, {coexActionBReply, nil}, {coexActionLoseBReply, nil},
}

type coexistModel struct {
	fakeReceipt bool
}

func coexTurn(state string) *SubagentFinishIdentity {
	return &SubagentFinishIdentity{
		Kind:             SubagentFinishIdentityTurn,
		StartPosition:    1,
		CompletedOrdinal: 7,
		State:            state,
	}
}

func coexMarker(s coexState) *SubagentFinishIdentity {
	if !s.marker.some {
		return nil
	}
	if s.marker.value == 1 {
		return coexTurn("completed")
	}
	return coexTurn("failed")
}

func (m coexistModel) InitStates() []coexState {
	var required uint64
	for _, entry := range coexActions {
		required |= hbFaultMask(entry.faults...)
	}
	var states []coexState
	for _, unanswered := range []bool{false, true} {
		states = append(states, coexState{
			faults:     newHBFaultBudget(required, required),
			unanswered: unanswered,
			daemonUp:   true,
			workerUp:   true,
		})
	}
	return states
}

func (m coexistModel) Actions(s coexState) []coexAction {
	var out []coexAction
	if s.daemonUp && s.faults.available(hbFaultDaemonCrash) {
		out = append(out, coexActionCrashDaemon)
	}
	if !s.daemonUp {
		out = append(out, coexActionRestartDaemon)
	}
	if s.workerUp && s.faults.available(hbFaultWorkerCrash) {
		out = append(out, coexActionCrashWorker)
	}
	if !s.workerUp {
		out = append(out, coexActionRestartWorker)
	}
	if s.daemonUp && s.workerUp && s.queryReply.isNone() &&
		!(s.observedRevision.some && s.observedRevision.value == s.workerRevision) {
		out = append(out, coexActionQueryWorker)
	}
	if s.daemonUp && s.queryReply.some {
		out = append(out, coexActionQueryReply)
		if s.faults.available(hbFaultQuery) {
			out = append(out, coexActionLoseQueryReply)
		}
	}
	if s.workerUp && !s.peerAttempted {
		out = append(out, coexActionPeerSend)
	}
	if s.workerUp && s.peerInflight && !s.peerAccepted.containsKey(1) {
		out = append(out, coexActionPeerAccept)
	}
	if s.workerUp && s.peerInflight && s.peerAccepted.containsKey(1) && !s.peerReply {
		out = append(out, coexActionPeerReply)
		if s.faults.available(hbFaultPeer) {
			out = append(out, coexActionLosePeerReply)
		}
	}
	if s.workerUp && s.peerReply {
		out = append(out, coexActionRecordReceipt)
	}
	if s.daemonUp && s.observedRevision.some && !s.aReply {
		out = append(out, coexActionReconcileA)
	}
	if s.daemonUp && s.observedRevision.some && !s.bReply {
		out = append(out, coexActionReconcileB)
	}
	if s.daemonUp && s.aReply {
		out = append(out, coexActionAReply)
		if s.faults.available(hbFaultCoexistA) {
			out = append(out, coexActionLoseAReply)
		}
	}
	if s.daemonUp && s.bReply {
		out = append(out, coexActionBReply)
		if s.faults.available(hbFaultCoexistB) {
			out = append(out, coexActionLoseBReply)
		}
	}
	return out
}

func (m coexistModel) NextState(s coexState, action coexAction) (coexState, bool) {
	n := s
	switch action {
	case coexActionCrashDaemon:
		n.daemonUp = false
		n.queryReply = hbOption[coexQuery]{}
		n.observedRevision = hbOptU8{}
		n.observedReceipt = false
		n.aReply = false
		n.bReply = false
		n.faults.fire(hbFaultDaemonCrash)
	case coexActionRestartDaemon:
		n.daemonUp = true
	case coexActionCrashWorker:
		n.workerUp = false
		n.peerInflight = false
		n.peerReply = false
		n.faults.fire(hbFaultWorkerCrash)
	case coexActionRestartWorker:
		n.workerUp = true
	case coexActionQueryWorker:
		n.queryReply = hbSomeOf(coexQuery{s.workerRevision, s.receipts.containsKey(1)})
	case coexActionQueryReply:
		if !s.queryReply.some {
			return coexState{}, false
		}
		reply := s.queryReply.value
		image := ChildFinishImage{CompletedOrdinal: 7}
		if !slices.Contains(Recover(&image), ChildEffectOf(ChildEffectKindEnqueueReport)) {
			return coexState{}, false
		}
		n.queryReply = hbOption[coexQuery]{}
		n.observedRevision = hbSome(reply.revision)
		n.observedReceipt = reply.receipt || m.fakeReceipt
	case coexActionLoseQueryReply:
		n.queryReply = hbOption[coexQuery]{}
		n.faults.fire(hbFaultQuery)
	case coexActionPeerSend:
		n.peerAttempted = true
		n.peerInflight = true
	case coexActionPeerAccept:
		n.peerAccepted.insert(1, 1)
	case coexActionPeerReply:
		n.peerReply = true
	case coexActionLosePeerReply:
		_, effects := PeerFinishStep(PeerFinishStateSubmitted{}, PeerOutcomeLostAck{})
		if len(effects) != 0 {
			return coexState{}, false
		}
		n.peerInflight = false
		n.faults.fire(hbFaultPeer)
	case coexActionRecordReceipt:
		_, effects := PeerFinishStep(PeerFinishStateSubmitted{}, PeerOutcomeAccepted{Ordinal: 1})
		if !slices.Contains(effects, PeerEffect{RecordReceipt: 1}) {
			return coexState{}, false
		}
		n.receipts.insert(1, 1)
		n.workerRevision = 1
		n.peerInflight = false
		n.peerReply = false
	case coexActionReconcileA:
		image := ChildFinishImage{
			ReportedFinish:   coexMarker(s),
			PlainExists:      s.plain,
			CorrectionExists: s.correction,
			Unanswered:       s.unanswered && !s.correction,
			PeerPossible:     true,
			PlainKey:         "plain",
			CorrectionKey:    "correction",
		}
		if s.observedReceipt {
			image.ConfirmedOrdinal = hbU64(1)
		}
		switch plan := SettlementPlanOf(&image, coexTurn("completed")).(type) {
		case SettlementPlanInsertAccepted:
			n.plain = true
			n.plainAccepted = true
		case SettlementPlanInsertPending:
			if plan.Key == "correction" {
				n.correction = true
			} else {
				n.plain = true
			}
		case SettlementPlanSkip:
			return coexState{}, false
		}
		n.marker = hbSome(1)
		n.aReply = true
	case coexActionAReply:
		n.aReply = false
	case coexActionLoseAReply:
		n.aReply = false
		n.observedRevision = hbOptU8{}
		n.faults.fire(hbFaultCoexistA)
	case coexActionReconcileB:
		image := ChildFinishImage{
			ReportedFinish: coexMarker(s),
			PlainExists:    s.laterRow,
			PlainKey:       "later",
			CorrectionKey:  "later-correction",
		}
		if _, ok := SettlementPlanOf(&image, coexTurn("failed")).(SettlementPlanInsertPending); !ok {
			return coexState{}, false
		}
		n.laterRow = true
		n.marker = hbSome(2)
		n.bReply = true
	case coexActionBReply:
		n.bReply = false
	case coexActionLoseBReply:
		n.bReply = false
		n.observedRevision = hbOptU8{}
		n.faults.fire(hbFaultCoexistB)
	}
	return n, true
}

func (m coexistModel) Properties() []ModelProperty[coexState] {
	props := []ModelProperty[coexState]{
		ModelAlwaysProperty("both_keys_require_peer_and_unanswered", func(s coexState) bool {
			return !(s.plain && s.correction) || (s.peerAccepted.containsKey(1) && s.unanswered)
		}),
		ModelSometimesProperty("both_keys_reachable", func(s coexState) bool { return s.plain && s.correction }),
	}
	for _, entry := range coexActions {
		for _, fault := range entry.faults {
			switch fault {
			case hbFaultDaemonCrash:
				props = append(props, ModelSometimesProperty("daemon_crash_reachable", func(s coexState) bool {
					return s.faults.hasFired(hbFaultDaemonCrash)
				}))
			case hbFaultWorkerCrash:
				props = append(props, ModelSometimesProperty("worker_crash_reachable", func(s coexState) bool {
					return s.faults.hasFired(hbFaultWorkerCrash)
				}))
			case hbFaultQuery:
				props = append(props, ModelSometimesProperty("query_reply_loss_reachable", func(s coexState) bool {
					return s.faults.hasFired(hbFaultQuery)
				}))
			case hbFaultPeer:
				props = append(props, ModelSometimesProperty("peer_reply_loss_reachable", func(s coexState) bool {
					return s.faults.hasFired(hbFaultPeer)
				}))
			case hbFaultCoexistA:
				props = append(props, ModelSometimesProperty("original_commit_reply_loss_reachable", func(s coexState) bool {
					return s.faults.hasFired(hbFaultCoexistA)
				}))
			case hbFaultCoexistB:
				props = append(props, ModelSometimesProperty("later_commit_reply_loss_reachable", func(s coexState) bool {
					return s.faults.hasFired(hbFaultCoexistB)
				}))
			default:
				panic("fault is not used in coexist scenario")
			}
		}
	}
	return props
}

func (m coexistModel) Key(s coexState) string { return modelKey(s) }

// ValueKey identifies a state by its value: no field is a slice, map or
// function.
func (m coexistModel) ValueKey(s coexState) any { return s }

func TestCorrectionAndConfirmedPeerReceiptCanCoexist(t *testing.T) {
	t.Parallel()
	model := coexistModel{fakeReceipt: false}
	modelAssertAcyclic(t, model)
	checker := modelCheck(model, 0)
	hbAssertFaultWitnesses(t, checker)
	t.Logf("model_metrics states=%d unique=%d", checker.StateCount(), checker.UniqueStateCount())
	checker.AssertProperties(t)
}

func TestFabricatedReceiptAllowsTwoRowsMutant(t *testing.T) {
	t.Parallel()
	checker := modelCheck(coexistModel{fakeReceipt: true}, 0)
	hbAssertFaultWitnesses(t, checker)
	t.Logf("model_metrics states=%d unique=%d", checker.StateCount(), checker.UniqueStateCount())
	t.Logf("%v", checker.AssertAnyDiscovery(t, "both_keys_require_peer_and_unanswered").IntoActions())
}
