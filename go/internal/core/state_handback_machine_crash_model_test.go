// Port of mj-core/src/state/handback_machine/crash_model.rs.
//
// The daemon and child worker lose volatile state independently.

package core

import (
	"fmt"
	"iter"

	"github.com/BrokkAi/mjolnir/go/internal/modelcheck"
	"slices"
	"sync"
	"testing"
)

type crashState struct {
	faults hbFaultBudget
	// Durable child journal, daemon store, and parent journal. The two maps
	// retain one identity, the bounded window for this single-turn scenario.
	handbacks               hbJournal
	noticed                 bool
	marker                  bool
	noticeReplyPending      bool
	settlementReplyPending  bool
	row                     bool
	outboxPending           bool
	outboxReply             hbOptU8
	attemptWritten          bool
	attemptReply            bool
	attemptReady            bool
	receiptWrite            hbOptU8
	receiptReply            bool
	outboxWaitSweep         bool
	peerAccepted            hbOptU8
	outboxAccepted          hbOptU8
	receipts                hbJournal
	receiptWithoutPeerReply bool
	rowAcceptedOrdinal      hbOptU8
	parentFinishedThrough   uint8
	correction              bool
	unanswered              bool
	parkOrderViolation      bool
	// Volatile coordinator and worker state.
	daemonUp             bool
	daemonObserved       bool
	queryReply           bool
	workerUp             bool
	openTurn             bool
	retainedStart        bool
	restartedOpenTurn    bool
	evictedOpenTurn      bool
	untrackedLocalReport bool
	pendingLocalFinish   bool
	peerInflight         bool
	peerReply            hbOptU8
	parked               bool
	// Each crash may happen at most once, and witnesses name its window.
	daemonNoticeWindow  bool
	workerReceiptWindow bool
	workerPendingWindow bool
}

type crashAction int

const (
	crashActionNotice crashAction = iota
	crashActionNoticeReply
	crashActionLoseNoticeReply
	crashActionSettlementReply
	crashActionLoseSettlementReply
	crashActionQueryWorker
	crashActionQueryReply
	crashActionLoseQueryReply
	crashActionDaemonCrash
	crashActionRestartDaemon
	crashActionPeerSend
	crashActionParentAccept
	crashActionPeerReply
	crashActionLosePeerReply
	crashActionRecordReceipt
	crashActionWorkerCrash
	crashActionRestartWorker
	crashActionFinishOpenTurn
	crashActionSettle
	crashActionBeginAttempt
	crashActionAttemptReply
	crashActionLoseAttemptReply
	crashActionDeliver
	crashActionDeliveryReply
	crashActionCommitReceipt
	crashActionReceiptReply
	crashActionLoseReceiptReply
	crashActionOutboxSweep
	crashActionLoseDeliveryReply
	crashActionParentEnd
	crashActionPark
)

// crashActions lists every action with its required faults, as the Rust
// crash_actions! macro declares them.
var crashActions = []struct {
	action crashAction
	faults []hbFault
}{
	{crashActionNotice, []hbFault{hbFaultNotice}},
	{crashActionNoticeReply, nil},
	{crashActionLoseNoticeReply, nil},
	{crashActionSettlementReply, nil},
	{crashActionLoseSettlementReply, nil},
	{crashActionQueryWorker, []hbFault{hbFaultQuery}},
	{crashActionQueryReply, nil},
	{crashActionLoseQueryReply, nil},
	{crashActionDaemonCrash, []hbFault{hbFaultDaemonCrash}},
	{crashActionRestartDaemon, nil},
	{crashActionPeerSend, nil},
	{crashActionParentAccept, []hbFault{hbFaultPeer}},
	{crashActionPeerReply, nil},
	{crashActionLosePeerReply, nil},
	{crashActionRecordReceipt, nil},
	{crashActionWorkerCrash, []hbFault{hbFaultWorkerCrash}},
	{crashActionRestartWorker, nil},
	{crashActionFinishOpenTurn, nil},
	{crashActionSettle, []hbFault{hbFaultSettlement}},
	{crashActionBeginAttempt, []hbFault{hbFaultAttempt}},
	{crashActionAttemptReply, nil},
	{crashActionLoseAttemptReply, nil},
	{crashActionDeliver, []hbFault{hbFaultOutbox}},
	{crashActionDeliveryReply, nil},
	{crashActionCommitReceipt, []hbFault{hbFaultReceipt}},
	{crashActionReceiptReply, nil},
	{crashActionLoseReceiptReply, nil},
	{crashActionOutboxSweep, nil},
	{crashActionLoseDeliveryReply, nil},
	{crashActionParentEnd, nil},
	{crashActionPark, nil},
}

type crashCase int

const (
	crashCaseCompletedPlain crashCase = iota
	crashCaseCompletedCorrection
	crashCaseOpenRetained
	crashCaseOpenEvicted
)

type crashModel struct {
	crashCase         crashCase
	ignoreRowGate     bool
	receiptFromOutbox bool
	forgetRecovery    bool
	keepVolatile      bool
	ignoreTracker     bool
}

func (m crashModel) requiredFaults() uint64 {
	var mask uint64
	for _, entry := range crashActions {
		mask |= hbFaultMask(entry.faults...)
	}
	return mask
}

func crashIdentity() *SubagentFinishIdentity {
	return &SubagentFinishIdentity{
		Kind:             SubagentFinishIdentityTurn,
		StartPosition:    1,
		CompletedOrdinal: 1,
		State:            "completed",
	}
}

// crashOptOrZero is Option<u8>::unwrap_or(0).
func crashOptOrZero(o hbOptU8) uint8 {
	if o.some {
		return o.value
	}
	return 0
}

func crashNoticedTurn(noticed bool) *uint64 {
	if noticed {
		return hbU64(1)
	}
	return nil
}

func (m crashModel) InitStates() []crashState {
	var unanswered, openTurn, retainedStart bool
	switch m.crashCase {
	case crashCaseCompletedPlain:
		unanswered, openTurn, retainedStart = false, false, true
	case crashCaseCompletedCorrection:
		unanswered, openTurn, retainedStart = true, false, true
	case crashCaseOpenRetained:
		unanswered, openTurn, retainedStart = true, true, true
	case crashCaseOpenEvicted:
		unanswered, openTurn, retainedStart = true, true, false
	}
	var handbacks hbJournal
	handbacks.insert(1, 1)
	return []crashState{{
		faults:             newHBFaultBudget(m.requiredFaults(), m.requiredFaults()),
		handbacks:          handbacks,
		unanswered:         unanswered,
		daemonUp:           true,
		workerUp:           true,
		openTurn:           openTurn,
		retainedStart:      retainedStart,
		pendingLocalFinish: !openTurn,
	}}
}

func (m crashModel) Actions(s crashState) []crashAction {
	var out []crashAction
	if s.daemonUp && s.daemonObserved && !s.openTurn {
		out = append(out, crashActionNotice)
	}
	if s.daemonUp && s.noticeReplyPending {
		out = append(out, crashActionNoticeReply)
		if s.faults.available(hbFaultNotice) {
			out = append(out, crashActionLoseNoticeReply)
		}
	}
	if s.daemonUp && s.settlementReplyPending {
		out = append(out, crashActionSettlementReply)
		if s.faults.available(hbFaultSettlement) {
			out = append(out, crashActionLoseSettlementReply)
		}
	}
	if s.daemonUp && !s.daemonObserved && s.workerUp && !s.queryReply {
		out = append(out, crashActionQueryWorker)
	}
	if s.daemonUp && s.queryReply {
		out = append(out, crashActionQueryReply)
		if s.faults.available(hbFaultQuery) {
			out = append(out, crashActionLoseQueryReply)
		}
	}
	if s.daemonUp && s.faults.available(hbFaultDaemonCrash) && !s.parked {
		out = append(out, crashActionDaemonCrash)
	}
	if !s.daemonUp {
		out = append(out, crashActionRestartDaemon)
	}
	if s.workerUp && !s.parked && s.pendingLocalFinish {
		out = append(out, crashActionPeerSend)
	}
	if s.peerInflight && !s.peerAccepted.some {
		out = append(out, crashActionParentAccept)
	}
	if s.peerInflight && s.peerAccepted.some && !s.peerReply.some {
		out = append(out, crashActionPeerReply)
		if s.faults.available(hbFaultPeer) {
			out = append(out, crashActionLosePeerReply)
		}
	}
	if s.workerUp && !s.receipts.containsKey(1) &&
		(s.peerReply.some || (m.receiptFromOutbox && s.outboxAccepted.some)) {
		out = append(out, crashActionRecordReceipt)
	}
	if s.workerUp && s.faults.available(hbFaultWorkerCrash) && !s.parked {
		out = append(out, crashActionWorkerCrash)
	}
	if !s.workerUp {
		out = append(out, crashActionRestartWorker)
	}
	if s.workerUp && s.openTurn {
		out = append(out, crashActionFinishOpenTurn)
	}
	if s.daemonUp && s.daemonObserved && !s.openTurn {
		out = append(out, crashActionSettle)
	}
	if s.daemonUp && s.outboxPending && !s.outboxReply.some && !s.attemptReply && !s.attemptReady &&
		!s.receiptWrite.some && !s.outboxWaitSweep {
		out = append(out, crashActionBeginAttempt)
	}
	if s.daemonUp && s.attemptReply {
		out = append(out, crashActionAttemptReply)
		if s.faults.available(hbFaultAttempt) {
			out = append(out, crashActionLoseAttemptReply)
		}
	}
	if s.daemonUp && s.attemptReady {
		out = append(out, crashActionDeliver)
	}
	if s.daemonUp && s.outboxReply.some {
		out = append(out, crashActionDeliveryReply)
		if s.faults.available(hbFaultOutbox) {
			out = append(out, crashActionLoseDeliveryReply)
		}
	}
	if s.daemonUp && s.receiptWrite.some {
		out = append(out, crashActionCommitReceipt)
	}
	if s.daemonUp && s.receiptReply {
		out = append(out, crashActionReceiptReply)
		if s.faults.available(hbFaultReceipt) {
			out = append(out, crashActionLoseReceiptReply)
		}
	}
	if s.daemonUp && s.outboxWaitSweep {
		out = append(out, crashActionOutboxSweep)
	}
	newest := max(crashOptOrZero(s.rowAcceptedOrdinal), crashOptOrZero(s.peerAccepted), crashOptOrZero(s.outboxAccepted))
	if newest > s.parentFinishedThrough {
		out = append(out, crashActionParentEnd)
	}
	if s.daemonUp && s.workerUp && !s.peerInflight && !s.parked {
		out = append(out, crashActionPark)
	}
	return out
}

// crashOutboxRow is the OutboxRow the attempt and receipt writes start from.
func crashOutboxRow(s crashState, command string) OutboxRow {
	row := OutboxRow{}
	if s.attemptWritten {
		attempt := "attempt"
		row.AttemptID = &attempt
		row.AttemptCommandID = &command
	}
	return row
}

func (m crashModel) NextState(s crashState, action crashAction) (crashState, bool) {
	n := s
	switch action {
	case crashActionNotice:
		image := ChildFinishImage{CompletedOrdinal: 1, NoticedTurn: crashNoticedTurn(s.noticed)}
		if !slices.Contains(SettleChildStep(&image), ChildEffectOf(ChildEffectKindMarkNoticed)) {
			return crashState{}, false
		}
		n.noticed = true
		n.noticeReplyPending = true
	case crashActionNoticeReply:
		n.noticeReplyPending = false
	case crashActionLoseNoticeReply:
		n.noticeReplyPending = false
		n.faults.fire(hbFaultNotice)
		n.daemonObserved = false
	case crashActionSettlementReply:
		n.settlementReplyPending = false
	case crashActionLoseSettlementReply:
		n.settlementReplyPending = false
		n.faults.fire(hbFaultSettlement)
		n.daemonObserved = false
	case crashActionQueryWorker:
		n.queryReply = true
	case crashActionQueryReply:
		image := ChildFinishImage{CompletedOrdinal: 1, NoticedTurn: crashNoticedTurn(s.noticed)}
		n.queryReply = false
		n.daemonObserved = s.handbacks.containsKey(1) &&
			slices.Contains(Recover(&image), ChildEffectOf(ChildEffectKindEnqueueReport)) &&
			!(m.forgetRecovery && s.faults.hasFired(hbFaultDaemonCrash))
	case crashActionLoseQueryReply:
		n.queryReply = false
		n.faults.fire(hbFaultQuery)
	case crashActionDaemonCrash:
		n.daemonUp = false
		n.daemonObserved = false
		n.outboxReply = hbOptU8{}
		n.attemptReply = false
		n.attemptReady = false
		n.receiptWrite = hbOptU8{}
		n.receiptReply = false
		n.outboxWaitSweep = false
		n.queryReply = false
		n.noticeReplyPending = false
		n.settlementReplyPending = false
		n.faults.fire(hbFaultDaemonCrash)
		n.daemonNoticeWindow = s.noticed && !s.marker
	case crashActionRestartDaemon:
		n.daemonUp = true
	case crashActionPeerSend:
		n.pendingLocalFinish = false
		n.peerInflight = true
	case crashActionParentAccept:
		if !s.correction {
			if s.outboxAccepted.some {
				n.peerAccepted = hbSome(s.outboxAccepted.value)
			} else {
				n.peerAccepted = hbSome(1)
			}
		} else {
			n.peerAccepted = hbSome(1)
		}
	case crashActionPeerReply:
		n.peerReply = s.peerAccepted
	case crashActionLosePeerReply:
		state, effects := PeerFinishStep(PeerFinishStateSubmitted{}, PeerOutcomeLostAck{})
		if state != (PeerFinishStateDeferred{Deferral: PeerDeferralUnknown}) || len(effects) != 0 {
			return crashState{}, false
		}
		n.peerInflight = false
		n.faults.fire(hbFaultPeer)
	case crashActionRecordReceipt:
		var ordinal uint8
		switch {
		case s.peerReply.some:
			ordinal = s.peerReply.value
		case m.receiptFromOutbox && s.outboxAccepted.some:
			ordinal = s.outboxAccepted.value
		default:
			return crashState{}, false
		}
		_, effects := PeerFinishStep(PeerFinishStateSubmitted{}, PeerOutcomeAccepted{Ordinal: uint64(ordinal)})
		if !slices.Contains(effects, PeerEffect{RecordReceipt: uint64(ordinal)}) {
			return crashState{}, false
		}
		n.receiptWithoutPeerReply = s.peerReply != hbSome(ordinal)
		n.receipts.insert(1, ordinal)
		n.peerInflight = false
	case crashActionWorkerCrash:
		n.workerUp = false
		n.pendingLocalFinish = false
		n.peerInflight = false
		if !m.keepVolatile {
			n.peerReply = hbOptU8{}
		}
		n.faults.fire(hbFaultWorkerCrash)
		n.workerReceiptWindow = s.peerInflight && s.peerAccepted.some && !s.receipts.containsKey(1)
		n.workerPendingWindow = s.pendingLocalFinish
	case crashActionRestartWorker:
		n.workerUp = true
	case crashActionFinishOpenTurn:
		n.openTurn = false
		n.restartedOpenTurn = s.faults.hasFired(hbFaultWorkerCrash)
		n.evictedOpenTurn = s.faults.hasFired(hbFaultWorkerCrash) && !s.retainedStart
		retained := s.faults.available(hbFaultWorkerCrash) || s.retainedStart
		supplied := retained || m.ignoreTracker
		var tracked *uint64
		if supplied {
			tracked = hbU64(1)
		}
		start := TrackedLocalTurnStart(tracked, hbU64(1), supplied)
		facts := LocalTurnFacts{HandbackRequired: true, HasHandback: s.handbacks.containsKey(1)}
		_, reported := LocalFinishDecision(&facts).(LocalFinishReport)
		if start != nil && reported {
			n.pendingLocalFinish = true
			n.untrackedLocalReport = !retained
		}
	case crashActionSettle:
		progress := ChildFinishImage{CompletedOrdinal: 1, NoticedTurn: crashNoticedTurn(s.noticed)}
		effects := SettleChildStep(&progress)
		if !slices.Contains(effects, ChildEffectOf(ChildEffectKindEnqueueReport)) ||
			slices.Contains(effects, ChildEffectOf(ChildEffectKindRemind)) {
			return crashState{}, false
		}
		image := ChildFinishImage{
			Unanswered:    s.unanswered,
			PeerPossible:  true,
			PlainKey:      "plain",
			CorrectionKey: "correction",
		}
		if s.marker {
			image.ReportedFinish = crashIdentity()
		}
		if receipt, ok := s.receipts.get(1); ok {
			image.ConfirmedOrdinal = hbU64(uint64(receipt))
		}
		switch plan := SettlementPlanOf(&image, crashIdentity()).(type) {
		case SettlementPlanInsertAccepted:
			row := OutboxRow{}
			if _, ok := ApplyRow(&row, RowEventPeerAccepted{CommandID: "plain", Ordinal: plan.Ordinal}).(RowDecisionAccepted); !ok {
				return crashState{}, false
			}
			n.marker = true
			n.settlementReplyPending = true
			n.row = true
			n.rowAcceptedOrdinal = hbSome(uint8(plan.Ordinal))
		case SettlementPlanInsertPending:
			n.correction = plan.Key == "correction"
			n.marker = true
			n.settlementReplyPending = true
			n.row = true
			n.outboxPending = true
		case SettlementPlanSkip:
			return crashState{}, false
		}
	case crashActionBeginAttempt:
		command := "plain"
		if s.correction {
			command = "correction"
		}
		row := crashOutboxRow(s, command)
		if _, ok := ApplyRow(&row, RowEventBeginAttempt{AttemptID: "attempt", CommandID: command}).(RowDecisionBeginAttempt); !ok {
			return crashState{}, false
		}
		n.attemptWritten = true
		n.attemptReply = true
	case crashActionAttemptReply:
		n.attemptReply = false
		n.attemptReady = true
	case crashActionLoseAttemptReply:
		key := "plain"
		if s.correction {
			key = "correction"
		}
		machine := DeliveryRecover("parent", []DeliveryRow{{Key: key}})
		DeliveryStep(&machine, DeliveryEventSweep{AttemptID: "attempt"})
		if !slices.ContainsFunc(DeliveryStep(&machine, DeliveryEventAttemptRecordFailed{}), func(effect DeliveryEffect) bool {
			_, wait := effect.(DeliveryEffectWait)
			return wait
		}) {
			return crashState{}, false
		}
		n.attemptReply = false
		n.outboxWaitSweep = true
		n.faults.fire(hbFaultAttempt)
	case crashActionDeliver:
		ordinal := uint8(2)
		if !s.correction && s.peerAccepted.some {
			ordinal = s.peerAccepted.value
		}
		n.attemptReady = false
		n.outboxAccepted = hbSome(ordinal)
		n.outboxReply = hbSome(ordinal)
	case crashActionDeliveryReply:
		n.receiptWrite = s.outboxReply
		n.outboxReply = hbOptU8{}
	case crashActionCommitReceipt:
		if !s.receiptWrite.some {
			return crashState{}, false
		}
		ordinal := s.receiptWrite.value
		command := "plain"
		if s.correction {
			command = "correction"
		}
		row := crashOutboxRow(s, command)
		if _, ok := ApplyRow(&row, RowEventAccepted{CommandID: command, Ordinal: uint64(ordinal), AttemptID: "attempt"}).(RowDecisionAccepted); !ok {
			return crashState{}, false
		}
		n.outboxPending = false
		n.receiptWrite = hbOptU8{}
		n.rowAcceptedOrdinal = hbSome(ordinal)
		n.receiptReply = true
	case crashActionReceiptReply:
		n.receiptReply = false
	case crashActionLoseReceiptReply:
		n.receiptReply = false
		n.faults.fire(hbFaultReceipt)
		n.daemonObserved = false
	case crashActionLoseDeliveryReply:
		key := "plain"
		if s.correction {
			key = "correction"
		}
		delivery := DeliveryRecover("parent", []DeliveryRow{{Key: key}})
		DeliveryStep(&delivery, DeliveryEventSweep{AttemptID: "attempt"})
		DeliveryStep(&delivery, DeliveryEventAttemptRecorded{})
		if !slices.ContainsFunc(DeliveryStep(&delivery, DeliveryEventAttemptResult{Result: AttemptResultRetry{}}), func(effect DeliveryEffect) bool {
			_, wait := effect.(DeliveryEffectWait)
			return wait
		}) {
			return crashState{}, false
		}
		n.outboxReply = hbOptU8{}
		n.outboxWaitSweep = true
		n.faults.fire(hbFaultOutbox)
	case crashActionOutboxSweep:
		n.outboxWaitSweep = false
	case crashActionParentEnd:
		n.parentFinishedThrough = max(crashOptOrZero(s.rowAcceptedOrdinal), crashOptOrZero(s.peerAccepted), crashOptOrZero(s.outboxAccepted))
	case crashActionPark:
		parentWait := !s.rowAcceptedOrdinal.some || s.parentFinishedThrough < s.rowAcceptedOrdinal.value
		var fact ReportFact
		switch {
		case s.openTurn:
			fact = ReportFactNotFinished{NewerOrActive: false}
		case s.marker:
			fact = ReportFactTold{}
		default:
			fact = ReportFactAwaiting{}
		}
		wait := parentWait && !m.ignoreRowGate
		image := ChildFinishImage{ReportFact: fact, ParentWait: &wait}
		if !slices.Contains(SettleChildStep(&image), ChildEffectOf(ChildEffectKindPark)) {
			return crashState{}, false
		}
		n.parkOrderViolation = !s.marker || parentWait
		n.parked = true
		n.pendingLocalFinish = false
	}
	return n, true
}

func (s crashState) Clone() crashState { return s }
func (s crashState) Key() string {
	b := make([]byte, 0, 2048)
	b = hbKeyUint(b, "faults.allowed", s.faults.allowed)
	b = hbKeyUint(b, "faults.fired", s.faults.fired)
	b = hbKeyJournal(b, "handbacks", s.handbacks)
	b = hbKeyBool(b, "noticed", s.noticed)
	b = hbKeyBool(b, "marker", s.marker)
	b = hbKeyBool(b, "noticeReplyPending", s.noticeReplyPending)
	b = hbKeyBool(b, "settlementReplyPending", s.settlementReplyPending)
	b = hbKeyBool(b, "row", s.row)
	b = hbKeyBool(b, "outboxPending", s.outboxPending)
	b = hbKeyOpt(b, "outboxReply", s.outboxReply)
	b = hbKeyBool(b, "attemptWritten", s.attemptWritten)
	b = hbKeyBool(b, "attemptReply", s.attemptReply)
	b = hbKeyBool(b, "attemptReady", s.attemptReady)
	b = hbKeyOpt(b, "receiptWrite", s.receiptWrite)
	b = hbKeyBool(b, "receiptReply", s.receiptReply)
	b = hbKeyBool(b, "outboxWaitSweep", s.outboxWaitSweep)
	b = hbKeyOpt(b, "peerAccepted", s.peerAccepted)
	b = hbKeyOpt(b, "outboxAccepted", s.outboxAccepted)
	b = hbKeyJournal(b, "receipts", s.receipts)
	b = hbKeyBool(b, "receiptWithoutPeerReply", s.receiptWithoutPeerReply)
	b = hbKeyOpt(b, "rowAcceptedOrdinal", s.rowAcceptedOrdinal)
	b = hbKeyUint(b, "parentFinishedThrough", uint64(s.parentFinishedThrough))
	b = hbKeyBool(b, "correction", s.correction)
	b = hbKeyBool(b, "unanswered", s.unanswered)
	b = hbKeyBool(b, "parkOrderViolation", s.parkOrderViolation)
	b = hbKeyBool(b, "daemonUp", s.daemonUp)
	b = hbKeyBool(b, "daemonObserved", s.daemonObserved)
	b = hbKeyBool(b, "queryReply", s.queryReply)
	b = hbKeyBool(b, "workerUp", s.workerUp)
	b = hbKeyBool(b, "openTurn", s.openTurn)
	b = hbKeyBool(b, "retainedStart", s.retainedStart)
	b = hbKeyBool(b, "restartedOpenTurn", s.restartedOpenTurn)
	b = hbKeyBool(b, "evictedOpenTurn", s.evictedOpenTurn)
	b = hbKeyBool(b, "untrackedLocalReport", s.untrackedLocalReport)
	b = hbKeyBool(b, "pendingLocalFinish", s.pendingLocalFinish)
	b = hbKeyBool(b, "peerInflight", s.peerInflight)
	b = hbKeyOpt(b, "peerReply", s.peerReply)
	b = hbKeyBool(b, "parked", s.parked)
	b = hbKeyBool(b, "daemonNoticeWindow", s.daemonNoticeWindow)
	b = hbKeyBool(b, "workerReceiptWindow", s.workerReceiptWindow)
	b = hbKeyBool(b, "workerPendingWindow", s.workerPendingWindow)
	return string(b)
}
func (m crashModel) Name() string { return "crash" }
func (m crashModel) Moves(s crashState) iter.Seq2[string, crashState] {
	return func(yield func(string, crashState) bool) {
		for _, a := range m.Actions(s) {
			n, ok := m.NextState(s, a)
			if ok && !yield(fmt.Sprintf("action %d", a), n) {
				return
			}
		}
	}
}
func (m crashModel) terminal(s crashState) bool {
	for range m.Moves(s) {
		return false
	}
	return true
}
func (m crashModel) system() (*modelcheck.System[crashState], []string) {
	sys := modelcheck.New(m.InitStates()...).Actor(m).Acyclic("acyclic")
	var names []string
	hbInvariant(sys, "evicted_open_turn_defers", func(s crashState) bool { return !s.untrackedLocalReport })
	hbInvariant(sys, "park_waits_for_authorizing_row", func(s crashState) bool { return !s.parkOrderViolation })
	hbInvariant(sys, "marker_and_row_commit_together", func(s crashState) bool { return s.marker == s.row })
	hbInvariant(sys, "receipt_requires_peer_reply", func(s crashState) bool { return !s.receiptWithoutPeerReply })
	hbInvariant(sys, "receipt_requires_parent_acceptance", func(s crashState) bool {
		ordinal, ok := s.receipts.get(1)
		return !ok || s.peerAccepted == hbSome(ordinal)
	})
	hbInvariant(sys, "crash_recovery_settles", func(s crashState) bool {
		return !m.terminal(s) ||
			(s.daemonUp && s.workerUp && s.parked && s.marker && s.row &&
				(s.peerAccepted.some || s.outboxAccepted.some) && !s.outboxPending)
	})
	hbInvariant(sys, "crashed_processes_drop_volatile_state", func(s crashState) bool {
		return (s.daemonUp || !s.daemonObserved) &&
			(s.workerUp || (!s.pendingLocalFinish && !s.peerInflight && !s.peerReply.some))
	})
	sys.Reachable("worker_pending_finish_crash_reachable", func(s crashState) bool { return s.workerPendingWindow })
	sys.Reachable("daemon_notice_crash_reachable", func(s crashState) bool { return s.daemonNoticeWindow })
	sys.Reachable("worker_receipt_crash_reachable", func(s crashState) bool { return s.workerReceiptWindow })
	sys.Reachable("both_crashes_recover", func(s crashState) bool {
		return s.daemonNoticeWindow && s.workerReceiptWindow && s.daemonUp && s.workerUp && s.parked
	})
	if m.crashCase == crashCaseOpenRetained {
		sys.Reachable("retained_open_turn_restarts", func(s crashState) bool {
			return s.restartedOpenTurn && !s.evictedOpenTurn
		})
	}
	if m.crashCase == crashCaseOpenEvicted {
		sys.Reachable("evicted_open_turn_restarts", func(s crashState) bool {
			return s.restartedOpenTurn && s.evictedOpenTurn
		})
	}
	for _, entry := range crashActions {
		for _, fault := range entry.faults {
			switch fault {
			case hbFaultDaemonCrash:
				names = append(names, "daemon_crash_reachable")
				sys.Reachable("daemon_crash_reachable", func(s crashState) bool {
					return s.faults.hasFired(hbFaultDaemonCrash)
				})
			case hbFaultWorkerCrash:
				names = append(names, "worker_crash_reachable")
				sys.Reachable("worker_crash_reachable", func(s crashState) bool {
					return s.faults.hasFired(hbFaultWorkerCrash)
				})
			case hbFaultQuery:
				names = append(names, "query_reply_loss_reachable")
				sys.Reachable("query_reply_loss_reachable", func(s crashState) bool {
					return s.faults.hasFired(hbFaultQuery)
				})
			case hbFaultPeer:
				names = append(names, "peer_reply_loss_reachable")
				sys.Reachable("peer_reply_loss_reachable", func(s crashState) bool {
					return s.faults.hasFired(hbFaultPeer)
				})
			case hbFaultNotice:
				names = append(names, "notice_reply_loss_reachable")
				sys.Reachable("notice_reply_loss_reachable", func(s crashState) bool {
					return s.faults.hasFired(hbFaultNotice)
				})
			case hbFaultSettlement:
				names = append(names, "settlement_reply_loss_reachable")
				sys.Reachable("settlement_reply_loss_reachable", func(s crashState) bool {
					return s.faults.hasFired(hbFaultSettlement)
				})
			case hbFaultAttempt:
				names = append(names, "attempt_reply_loss_reachable")
				sys.Reachable("attempt_reply_loss_reachable", func(s crashState) bool {
					return s.faults.hasFired(hbFaultAttempt)
				})
			case hbFaultReceipt:
				names = append(names, "receipt_commit_reply_loss_reachable")
				sys.Reachable("receipt_commit_reply_loss_reachable", func(s crashState) bool {
					return s.faults.hasFired(hbFaultReceipt)
				})
			case hbFaultOutbox:
				names = append(names, "outbox_reply_loss_reachable")
				sys.Reachable("outbox_reply_loss_reachable", func(s crashState) bool {
					return s.faults.hasFired(hbFaultOutbox)
				})
			default:
				panic("fault is not used in crash scenario")
			}
		}
	}
	return sys, names
}

func checkCrashCase(t *testing.T, c crashCase) {
	t.Helper()
	model := crashModel{crashCase: c}
	sys, faults := model.system()
	checker := sys.Explore(modelcheck.Options{MaxStates: 10000000})
	hbRequireFaults(t, checker, faults)
	for _, v := range checker.Violations {
		t.Error(modelcheck.FormatViolation(v))
	}
}

func TestCompletedPlainCrashRecovery(t *testing.T) {
	t.Parallel()
	checkCrashCase(t, crashCaseCompletedPlain)
}

func TestCompletedCorrectionCrashRecovery(t *testing.T) {
	t.Parallel()
	checkCrashCase(t, crashCaseCompletedCorrection)
}

func TestRetainedOpenTurnCrashRecovery(t *testing.T) {
	t.Parallel()
	checkCrashCase(t, crashCaseOpenRetained)
}

func TestEvictedOpenTurnCrashRecovery(t *testing.T) {
	t.Parallel()
	checkCrashCase(t, crashCaseOpenEvicted)
}

func crashMutantCaught(t *testing.T, model crashModel, property string) {
	t.Helper()
	sys, faults := model.system()
	checker := sys.Explore(modelcheck.Options{MaxStates: 10000000})
	hbRequireFaults(t, checker, faults)
	hbRequireViolation(t, checker, property)
}

func TestParkIgnoresAuthorizingRowTurnMutant(t *testing.T) {
	t.Parallel()
	crashMutantCaught(t, crashModel{crashCase: crashCaseCompletedCorrection, ignoreRowGate: true},
		"park_waits_for_authorizing_row")
}

var outboxReceiptMutant = sync.OnceValue(func() modelcheck.Result[crashState] {
	sys, _ := (crashModel{crashCase: crashCaseCompletedPlain, receiptFromOutbox: true}).system()
	return sys.Explore(modelcheck.Options{MaxStates: 10000000})
})

func assertOutboxReceiptMutant(t *testing.T, property string) {
	t.Helper()
	checker := outboxReceiptMutant()
	_, faults := (crashModel{crashCase: crashCaseCompletedPlain, receiptFromOutbox: true}).system()
	hbRequireFaults(t, checker, faults)
	hbRequireViolation(t, checker, property)
}

func TestOutboxAcceptanceIsUsedAsPeerReceiptMutant(t *testing.T) {
	t.Parallel()
	assertOutboxReceiptMutant(t, "receipt_requires_peer_reply")
}

func TestRecoveryDiscardsRediscoveredWorkMutant(t *testing.T) {
	t.Parallel()
	model := crashModel{crashCase: crashCaseCompletedPlain, forgetRecovery: true}
	sys, faults := model.system()
	checker := sys.Explore(modelcheck.Options{MaxStates: 10000000})
	hbRequireFaults(t, checker, faults)
}

func TestWorkerCrashKeepsVolatileStateMutant(t *testing.T) {
	t.Parallel()
	crashMutantCaught(t, crashModel{crashCase: crashCaseCompletedPlain, keepVolatile: true},
		"crashed_processes_drop_volatile_state")
}

func TestOutboxReceiptWithoutParentPeerAcceptanceMutant(t *testing.T) {
	t.Parallel()
	assertOutboxReceiptMutant(t, "receipt_requires_parent_acceptance")
}

func TestEvictedStartIsFabricatedMutant(t *testing.T) {
	t.Parallel()
	crashMutantCaught(t, crashModel{crashCase: crashCaseOpenEvicted, ignoreTracker: true},
		"evicted_open_turn_defers")
}
