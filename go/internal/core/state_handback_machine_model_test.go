// Port of mj-core/src/state/handback_machine/model.rs.
//
// Bounded composition of worker handback, peer receipt and daemon outbox.

package core

import (
	"fmt"
	"iter"

	"github.com/BrokkAi/mjolnir/go/internal/modelcheck"
	"os"
	"slices"
	"strconv"
	"testing"
)

type hmState struct {
	faults                     hbFaultBudget
	daemonHandback             hbOptU8
	daemonRequestID            hbOptU8
	handbackStoreReplyPending  bool
	daemonHandbackReplyPending bool
	localRequestID             hbOptU8
	localCached                bool
	localResultNeedsCache      bool
	localReplyPending          bool
	localDone                  bool
	daemonReport               hbOptU8
	peerReport                 hbOptU8
	handbacks                  hbJournal
	receipts                   hbJournal
	ended                      bool
	daemonUp                   bool
	workerUp                   bool
	daemonObserved             bool
	queryReply                 bool
	reminderSent               bool
	reminderReplyPending       bool
	reminderRecordPending      bool
	reminderStoreReplyPending  bool
	reminderRunning            bool
	reminderResolved           bool
	reminderJudged             bool
	reminderHandback           bool
	notNews                    bool
	peerAttempted              bool
	peerAccepted               bool
	peerReceived               bool
	receiptWriteSucceeded      bool
	parentKeys                 hbJournal
	parentCommands             hbJournal
	peerInflight               bool
	deliveries                 uint8
	evicted                    bool
	reconciledAfterEviction    bool
	marked                     bool
	noticed                    bool
	noticeReplyPending         bool
	settlementReplyPending     bool
	plain                      bool
	correction                 bool
	pending                    bool
	outboxReplyPending         bool
	outboxWaitSweep            bool
	attemptWritten             bool
	attemptReplyPending        bool
	attemptReady               bool
	receiptWritePending        bool
	receiptReplyPending        bool
	unanswered                 bool
	parentTurnStarted          bool
	parentTurnEnded            bool
	parentToldUnanswered       bool
	parked                     bool
	parkUnsafe                 bool
	staleLoaded                bool
	staleWritten               bool
}

type hmAction int

const (
	hmActionDaemonCrash hmAction = iota
	hmActionRestartDaemon
	hmActionWorkerCrash
	hmActionRestartWorker
	hmActionQueryWorker
	hmActionQueryReply
	hmActionLoseQueryReply
	hmActionNotice
	hmActionDaemonHandback
	hmActionHandbackStoreReply
	hmActionLoseHandbackStoreReply
	hmActionDaemonHandbackReply
	hmActionLoseDaemonHandbackReply
	hmActionLocalHandback
	hmActionCacheLocalResult
	hmActionLocalHandbackReply
	hmActionLoseLocalHandbackReply
	hmActionEnd
	hmActionReminderReply
	hmActionRecordReminder
	hmActionReminderStoreReply
	hmActionLoseReminderStoreReply
	hmActionNoticeReply
	hmActionLoseNoticeReply
	hmActionSettlementReply
	hmActionLoseSettlementReply
	hmActionLoseReminderReply
	hmActionReminderHandback
	hmActionReminderFallback
	hmActionNotNews
	hmActionPeerBegin
	hmActionPeerAccept
	hmActionPeerReply
	hmActionPeerLostAck
	hmActionPeerLostBeforeAccept
	hmActionPeerRefusal
	hmActionReconcile
	hmActionBeginDeliveryAttempt
	hmActionAttemptReply
	hmActionLoseAttemptReply
	hmActionDeliver
	hmActionDeliveryReply
	hmActionCommitDeliveryReceipt
	hmActionReceiptReply
	hmActionLoseReceiptReply
	hmActionLoseDeliveryReply
	hmActionOutboxSweep
	hmActionEvict
	hmActionParentEnd
	hmActionCancelParentTurn
	hmActionPark
	hmActionLoadStaleNotice
	hmActionStaleNoticeWrite
)

// hmActions is the action list with each action's required faults: every
// action must declare its fault requirements, including an empty list for
// local events, and the same declaration enumerates the scenario's actions.
var hmActions = []struct {
	action hmAction
	faults []hbFault
}{
	{hmActionDaemonCrash, []hbFault{hbFaultDaemonCrash}},
	{hmActionRestartDaemon, nil},
	{hmActionWorkerCrash, []hbFault{hbFaultWorkerCrash}},
	{hmActionRestartWorker, nil},
	{hmActionQueryWorker, []hbFault{hbFaultQuery}},
	{hmActionQueryReply, nil},
	{hmActionLoseQueryReply, nil},
	{hmActionNotice, []hbFault{hbFaultReminder, hbFaultNotice}},
	{hmActionDaemonHandback, []hbFault{hbFaultHandbackStore}},
	{hmActionHandbackStoreReply, []hbFault{hbFaultHandbackReply}},
	{hmActionLoseHandbackStoreReply, nil},
	{hmActionDaemonHandbackReply, nil},
	{hmActionLoseDaemonHandbackReply, nil},
	{hmActionLocalHandback, []hbFault{hbFaultLocalHandback}},
	{hmActionCacheLocalResult, nil},
	{hmActionLocalHandbackReply, nil},
	{hmActionLoseLocalHandbackReply, nil},
	{hmActionEnd, nil},
	{hmActionReminderReply, nil},
	{hmActionRecordReminder, []hbFault{hbFaultReminderStore}},
	{hmActionReminderStoreReply, nil},
	{hmActionLoseReminderStoreReply, nil},
	{hmActionNoticeReply, nil},
	{hmActionLoseNoticeReply, nil},
	{hmActionSettlementReply, nil},
	{hmActionLoseSettlementReply, nil},
	{hmActionLoseReminderReply, nil},
	{hmActionReminderHandback, nil},
	{hmActionReminderFallback, nil},
	{hmActionNotNews, nil},
	{hmActionPeerBegin, nil},
	{hmActionPeerAccept, []hbFault{hbFaultPeer}},
	{hmActionPeerReply, nil},
	{hmActionPeerLostAck, nil},
	{hmActionPeerLostBeforeAccept, nil},
	{hmActionPeerRefusal, nil},
	{hmActionReconcile, []hbFault{hbFaultSettlement}},
	{hmActionBeginDeliveryAttempt, []hbFault{hbFaultAttempt}},
	{hmActionAttemptReply, nil},
	{hmActionLoseAttemptReply, nil},
	{hmActionDeliver, []hbFault{hbFaultOutbox}},
	{hmActionDeliveryReply, nil},
	{hmActionCommitDeliveryReceipt, []hbFault{hbFaultReceipt}},
	{hmActionReceiptReply, nil},
	{hmActionLoseReceiptReply, nil},
	{hmActionLoseDeliveryReply, nil},
	{hmActionOutboxSweep, nil},
	{hmActionEvict, nil},
	{hmActionParentEnd, nil},
	{hmActionCancelParentTurn, nil},
	{hmActionPark, nil},
	{hmActionLoadStaleNotice, nil},
	{hmActionStaleNoticeWrite, nil},
}

type hmMutant int

const (
	hmMutantNone hmMutant = iota
	hmMutantSplitTransaction
	hmMutantStaleNotice
	hmMutantNoPeerAdmission
	hmMutantCollapseCorrectionKeys
	hmMutantCountDiscardedAdvice
	hmMutantCancelDropsAccepted
	hmMutantDropReceipt
	hmMutantParkPending
	hmMutantIgnoreParentWait
	hmMutantReminderStalls
	hmMutantReceiptWithoutAcceptance
)

type hmScenario int

const (
	hmScenarioPeer hmScenario = iota
	hmScenarioReminder
	hmScenarioCrossRoute
	hmScenarioFull
)

type handbackModel struct {
	scenario       hmScenario
	unanswered     bool
	parentCloses   bool
	eviction       bool
	inspectDefects bool
	mutant         hmMutant
}

func (m handbackModel) allowsPeer() bool { return m.scenario != hmScenarioReminder }

func (m handbackModel) allowsReminder() bool {
	return m.scenario == hmScenarioReminder || m.scenario == hmScenarioFull
}

func (m handbackModel) allowsLocalHandback() bool {
	return m.scenario == hmScenarioCrossRoute || m.scenario == hmScenarioFull
}

func (m handbackModel) requiredFaults() uint64 {
	var mask uint64
	for _, entry := range hmActions {
		for _, fault := range entry.faults {
			applies := true
			switch fault {
			case hbFaultPeer:
				applies = m.allowsPeer()
			case hbFaultReminder, hbFaultReminderStore:
				applies = m.allowsReminder()
			case hbFaultLocalHandback, hbFaultHandbackStore, hbFaultHandbackReply:
				applies = m.allowsLocalHandback()
			default:
			}
			if applies {
				mask |= fault.bit()
			}
		}
	}
	return mask
}

func hmIdentity() *SubagentFinishIdentity {
	return &SubagentFinishIdentity{
		Kind:             SubagentFinishIdentityTurn,
		StartPosition:    1,
		CompletedOrdinal: 1,
		State:            "completed",
	}
}

func hmText(value uint8) string { return strconv.Itoa(int(value)) }

func hmReportStateFor(s hmState) ReportState {
	reminderID := HandbackReminderCommandID(1)
	turnID := "turn"
	if s.reminderResolved {
		turnID = reminderID
	}
	var handback hbOptU8
	if s.reminderResolved {
		if s.reminderHandback {
			handback = hbSome(1)
		}
	} else if s.daemonHandback.some {
		handback = s.daemonHandback
	} else if value, ok := s.handbacks.get(1); ok {
		handback = hbSome(value)
	}
	report := SubagentReport{}
	if handback.some {
		report.Handback = &SubagentHandback{CommandID: turnID, Message: hmText(handback.value)}
	}
	if s.reminderSent {
		report.Reminder = &HandbackReminder{CommandID: reminderID, ForCommandID: "turn"}
	}
	turn := MaterializedTurnOutcome{
		CommandID:         turnID,
		AcceptedOrdinal:   hbU64(1),
		TurnStartPosition: hbU64(1),
		CompletedOrdinal:  1,
		Outcome:           TurnOutcomeKindCompleted{StopReason: "end_turn"},
	}
	var inFlight []string
	if s.reminderRunning {
		inFlight = []string{reminderID}
	}
	return ReportStateOf(true, &report, &turn, &Liveness{Known: true}, inFlight, 0)
}

func (m handbackModel) InitStates() []hmState {
	unansweredValues := []bool{m.unanswered}
	if m.scenario == hmScenarioFull {
		unansweredValues = []bool{false, true}
	}
	var states []hmState
	for _, unanswered := range unansweredValues {
		state := hmState{
			faults:         newHBFaultBudget(m.requiredFaults(), m.requiredFaults()),
			localDone:      !m.allowsLocalHandback(),
			daemonUp:       true,
			workerUp:       true,
			daemonObserved: true,
			unanswered:     unanswered,
		}
		if m.scenario == hmScenarioPeer {
			state.handbacks.insert(1, 2)
		}
		states = append(states, state)
	}
	if m.mutant == hmMutantSplitTransaction {
		// A row committed before the faulty writer was installed still
		// has a delivery attempt and acknowledgement in this scenario.
		existing := states[0]
		existing.ended = true
		existing.noticed = true
		existing.marked = true
		existing.correction = true
		existing.pending = true
		existing.settlementReplyPending = true
		states = append(states, existing)
	}
	if m.mutant == hmMutantReminderStalls {
		// Work already reminded before the faulty receiver was installed.
		completed := states[0]
		completed.ended = true
		completed.reminderSent = true
		completed.reminderResolved = true
		states = append(states, completed)
	}
	return states
}

func (m handbackModel) Actions(s hmState) []hmAction {
	var out []hmAction
	// A closed parent ends this scenario; no delivery remains owed.
	if s.notNews {
		return out
	}
	if s.daemonUp && s.faults.available(hbFaultDaemonCrash) && !s.parked {
		out = append(out, hmActionDaemonCrash)
	}
	if !s.daemonUp {
		out = append(out, hmActionRestartDaemon)
	}
	if s.workerUp && s.faults.available(hbFaultWorkerCrash) && !s.parked {
		out = append(out, hmActionWorkerCrash)
	}
	if !s.workerUp {
		out = append(out, hmActionRestartWorker)
	}
	if s.daemonUp && s.workerUp && !s.daemonObserved && !s.queryReply {
		out = append(out, hmActionQueryWorker)
	}
	if s.daemonUp && s.queryReply {
		out = append(out, hmActionQueryReply)
		if s.faults.available(hbFaultQuery) {
			out = append(out, hmActionLoseQueryReply)
		}
	}
	if !s.ended {
		// Most scenarios use one route. The cross-route defect scenario
		// includes the additional daemon handback actor.
		if m.allowsLocalHandback() && s.daemonUp && s.workerUp && s.daemonHandback.isNone() {
			out = append(out, hmActionDaemonHandback)
		}
		if m.allowsLocalHandback() &&
			(m.scenario != hmScenarioCrossRoute ||
				(s.daemonHandback.some && !s.handbackStoreReplyPending && !s.daemonHandbackReplyPending)) &&
			s.workerUp && !s.localDone && !s.localReplyPending && !s.localResultNeedsCache {
			out = append(out, hmActionLocalHandback)
		}
	}
	if s.workerUp && s.localResultNeedsCache {
		out = append(out, hmActionCacheLocalResult)
	}
	if s.workerUp && s.localReplyPending {
		out = append(out, hmActionLocalHandbackReply)
		if s.faults.available(hbFaultLocalHandback) {
			out = append(out, hmActionLoseLocalHandbackReply)
		}
	}
	if s.daemonUp && s.workerUp && s.handbackStoreReplyPending {
		out = append(out, hmActionHandbackStoreReply)
		if s.faults.available(hbFaultHandbackStore) {
			out = append(out, hmActionLoseHandbackStoreReply)
		}
	}
	if s.workerUp && s.daemonHandbackReplyPending {
		out = append(out, hmActionDaemonHandbackReply)
		if s.faults.available(hbFaultHandbackReply) {
			out = append(out, hmActionLoseDaemonHandbackReply)
		}
	}
	if !s.ended && (m.scenario != hmScenarioCrossRoute || (s.daemonHandback.some && !s.handbacks.isEmpty())) {
		out = append(out, hmActionEnd)
	}
	if s.daemonUp && s.reminderReplyPending {
		out = append(out, hmActionReminderReply)
		if s.faults.available(hbFaultReminder) {
			out = append(out, hmActionLoseReminderReply)
		}
	}
	if s.daemonUp && s.reminderRecordPending {
		out = append(out, hmActionRecordReminder)
	}
	if s.daemonUp && s.reminderStoreReplyPending {
		out = append(out, hmActionReminderStoreReply)
		if s.faults.available(hbFaultReminderStore) {
			out = append(out, hmActionLoseReminderStoreReply)
		}
	}
	if s.daemonUp && s.noticeReplyPending {
		out = append(out, hmActionNoticeReply)
		if s.faults.available(hbFaultNotice) {
			out = append(out, hmActionLoseNoticeReply)
		}
	}
	if s.daemonUp && s.settlementReplyPending {
		out = append(out, hmActionSettlementReply)
		if s.faults.available(hbFaultSettlement) {
			out = append(out, hmActionLoseSettlementReply)
		}
	}
	if s.workerUp && s.reminderRunning {
		out = append(out, hmActionReminderHandback)
		out = append(out, hmActionReminderFallback)
	}
	if m.parentCloses && s.ended && !s.notNews {
		out = append(out, hmActionNotNews)
	}
	if m.allowsPeer() && s.workerUp && s.ended && !s.parked && !s.peerAttempted && !s.reminderRunning && !s.notNews {
		out = append(out, hmActionPeerBegin)
	}
	if s.workerUp && s.peerInflight {
		if s.peerReceived {
			out = append(out, hmActionPeerReply)
			if s.faults.available(hbFaultPeer) {
				out = append(out, hmActionPeerLostAck)
			}
		} else {
			out = append(out, hmActionPeerAccept)
			out = append(out, hmActionPeerLostBeforeAccept)
			out = append(out, hmActionPeerRefusal)
		}
	}
	if s.daemonUp && s.daemonObserved && s.ended && !s.reminderReplyPending && !s.notNews {
		out = append(out, hmActionNotice)
	}
	if s.daemonUp && s.daemonObserved && s.ended && !s.reminderRunning && !s.noticeReplyPending &&
		!s.settlementReplyPending && !s.notNews {
		out = append(out, hmActionReconcile)
	}
	if s.daemonUp && s.pending && !s.outboxReplyPending && !s.outboxWaitSweep && !s.attemptReplyPending &&
		!s.attemptReady && !s.receiptWritePending {
		out = append(out, hmActionBeginDeliveryAttempt)
	}
	if s.daemonUp && s.attemptReplyPending {
		out = append(out, hmActionAttemptReply)
		if s.faults.available(hbFaultAttempt) {
			out = append(out, hmActionLoseAttemptReply)
		}
	}
	if s.daemonUp && s.attemptReady {
		out = append(out, hmActionDeliver)
	}
	if s.daemonUp && s.receiptWritePending {
		out = append(out, hmActionCommitDeliveryReceipt)
	}
	if s.daemonUp && s.receiptReplyPending {
		out = append(out, hmActionReceiptReply)
		if s.faults.available(hbFaultReceipt) {
			out = append(out, hmActionLoseReceiptReply)
		}
	}
	if s.daemonUp && s.outboxReplyPending {
		out = append(out, hmActionDeliveryReply)
		if s.faults.available(hbFaultOutbox) {
			out = append(out, hmActionLoseDeliveryReply)
		}
	}
	if s.daemonUp && s.outboxWaitSweep {
		out = append(out, hmActionOutboxSweep)
	}
	if m.eviction && s.faults.hasFired(hbFaultPeer) && s.parentTurnEnded && !s.evicted && s.parentKeys.containsKey(1) {
		out = append(out, hmActionEvict)
	}
	if s.parentTurnStarted && !s.parentTurnEnded {
		out = append(out, hmActionParentEnd)
		out = append(out, hmActionCancelParentTurn)
	}
	if s.daemonUp && s.workerUp && !s.parked && (!s.peerInflight || m.mutant == hmMutantNoPeerAdmission) {
		out = append(out, hmActionPark)
	}
	if m.mutant == hmMutantStaleNotice && s.noticed && !s.marked && !s.staleLoaded {
		out = append(out, hmActionLoadStaleNotice)
	}
	if m.mutant == hmMutantStaleNotice && s.marked && s.staleLoaded && !s.staleWritten {
		out = append(out, hmActionStaleNoticeWrite)
	}
	return out
}

// hmOutboxRow is the OutboxRow of a delivery attempt that was written (or
// not) with its attempt and command ids.
func hmOutboxRow(attemptWritten bool) OutboxRow {
	row := OutboxRow{}
	if attemptWritten {
		attempt, command := "attempt", "command"
		row.AttemptID = &attempt
		row.AttemptCommandID = &command
	}
	return row
}

func hmDeliveryKey(correction bool) string {
	if correction {
		return "correction"
	}
	return "plain"
}

func hmHasWait(effects []DeliveryEffect) bool {
	return slices.ContainsFunc(effects, func(effect DeliveryEffect) bool {
		_, wait := effect.(DeliveryEffectWait)
		return wait
	})
}

func hmNoticedTurn(noticed bool) *uint64 {
	if noticed {
		return hbU64(1)
	}
	return nil
}

func (m handbackModel) NextState(s hmState, a hmAction) (hmState, bool) {
	n := s
	switch a {
	case hmActionDaemonCrash:
		n.daemonUp = false
		n.faults.fire(hbFaultDaemonCrash)
		n.daemonObserved = false
		n.queryReply = false
		n.reminderReplyPending = false
		n.outboxReplyPending = false
		n.outboxWaitSweep = false
		n.attemptReplyPending = false
		n.attemptReady = false
		n.receiptWritePending = false
		n.receiptReplyPending = false
		n.reminderRecordPending = false
		n.reminderStoreReplyPending = false
		n.noticeReplyPending = false
		n.settlementReplyPending = false
		n.handbackStoreReplyPending = false
		n.daemonHandbackReplyPending = false
		n.reminderJudged = false
	case hmActionRestartDaemon:
		n.daemonUp = true
	case hmActionWorkerCrash:
		n.workerUp = false
		n.faults.fire(hbFaultWorkerCrash)
		n.peerInflight = false
		n.localResultNeedsCache = false
		n.localReplyPending = false
		n.handbackStoreReplyPending = false
		n.daemonHandbackReplyPending = false
		if s.ended {
			n.peerAttempted = true
		}
	case hmActionRestartWorker:
		n.workerUp = true
	case hmActionQueryWorker:
		n.queryReply = true
	case hmActionQueryReply:
		image := ChildFinishImage{CompletedOrdinal: 1, NoticedTurn: hmNoticedTurn(s.noticed)}
		if !slices.Contains(Recover(&image), ChildEffectOf(ChildEffectKindEnqueueReport)) {
			return hmState{}, false
		}
		n.queryReply = false
		n.daemonObserved = true
	case hmActionLoseQueryReply:
		n.queryReply = false
		n.faults.fire(hbFaultQuery)
	case hmActionNotice:
		image := ChildFinishImage{
			CompletedOrdinal: 1,
			NoticedTurn:      hmNoticedTurn(s.noticed),
			ReviewOpen:       false,
			HandbackQueued:   false,
			ReminderTurn:     s.reminderResolved && !s.reminderJudged,
		}
		if !slices.Contains(SettleChildStep(&image), ChildEffectOf(ChildEffectKindRemind)) {
			return hmState{}, false
		}
		reminderID := HandbackReminderCommandID(1)
		var inflight []string
		if s.reminderRunning {
			inflight = []string{reminderID}
		}
		if ReminderAdmissionOf(true, inflight) == ReminderAdmissionNotOwed {
			if s.noticed {
				return hmState{}, false
			}
			n.noticed = true
			n.noticeReplyPending = true
			return n, true
		}
		switch ReminderStep(hmReportStateFor(s), false).(type) {
		case ReminderDecisionRemind:
			if !s.faults.applicable(hbFaultReminder) {
				panic("scenario unexpectedly sent a reminder")
			}
			n.reminderReplyPending = true
			if m.mutant != hmMutantReminderStalls {
				n.reminderRunning = true
			}
		case ReminderDecisionNotOwed:
			n.noticed = true
			n.noticeReplyPending = true
			if s.reminderResolved {
				n.reminderJudged = true
			}
		default:
			return hmState{}, false
		}
	case hmActionDaemonHandback:
		n.daemonHandback = hbSome(1)
		n.daemonRequestID = hbSome(1)
		n.handbackStoreReplyPending = true
	case hmActionHandbackStoreReply:
		n.handbackStoreReplyPending = false
		n.daemonHandbackReplyPending = true
	case hmActionLoseHandbackStoreReply:
		n.handbackStoreReplyPending = false
		n.faults.fire(hbFaultHandbackStore)
	case hmActionDaemonHandbackReply:
		n.daemonHandbackReplyPending = false
	case hmActionLoseDaemonHandbackReply:
		n.daemonHandbackReplyPending = false
		n.faults.fire(hbFaultHandbackReply)
	case hmActionCacheLocalResult:
		n.localResultNeedsCache = false
		n.localCached = true
		n.localReplyPending = true
	case hmActionLocalHandbackReply:
		n.localReplyPending = false
		n.localDone = true
	case hmActionLoseLocalHandbackReply:
		n.localReplyPending = false
		n.faults.fire(hbFaultLocalHandback)
	case hmActionLocalHandback:
		if s.localCached {
			n.localReplyPending = true
			return n, true
		}
		// Request 2 is a new ID, so request 1's daemon binding does not
		// force this attempt onto the daemon route.
		if s.daemonRequestID == hbSome(2) {
			return hmState{}, false
		}
		n.localRequestID = hbSome(2)
		journal := NewRelaySnapshot("child")
		for _, text := range s.handbacks.values() {
			journal.RecordedHandbacks = append(journal.RecordedHandbacks, SubagentHandback{CommandID: "turn", Message: hmText(text)})
		}
		request := SubagentHandback{CommandID: "turn", Message: "2"}
		if RecordLocalHandback(&journal, &request, false).Admission == HandbackAdmissionRecord {
			n.handbacks.insert(1, 2)
		}
		n.localResultNeedsCache = true
	case hmActionEnd:
		n.ended = true
	case hmActionReminderReply:
		if _, ok := ReminderSubmissionOf(true, false, false, false, false).(ReminderSubmissionRecordReminder); !ok {
			return hmState{}, false
		}
		n.reminderReplyPending = false
		n.reminderRecordPending = true
	case hmActionRecordReminder:
		n.reminderRecordPending = false
		n.reminderSent = true
		n.reminderStoreReplyPending = true
	case hmActionReminderStoreReply:
		n.reminderStoreReplyPending = false
	case hmActionLoseReminderStoreReply:
		n.reminderStoreReplyPending = false
		n.faults.fire(hbFaultReminderStore)
		n.daemonObserved = false
	case hmActionNoticeReply:
		n.noticeReplyPending = false
	case hmActionLoseNoticeReply:
		n.noticeReplyPending = false
		n.faults.fire(hbFaultNotice)
		n.daemonObserved = false
	case hmActionSettlementReply:
		n.settlementReplyPending = false
	case hmActionLoseSettlementReply:
		n.settlementReplyPending = false
		n.faults.fire(hbFaultSettlement)
		n.daemonObserved = false
	case hmActionLoseReminderReply:
		if _, ok := ReminderSubmissionOf(false, false, true, false, false).(ReminderSubmissionRetry); !ok {
			return hmState{}, false
		}
		n.reminderReplyPending = false
		n.faults.fire(hbFaultReminder)
	case hmActionReminderHandback:
		n.reminderRunning = false
		n.reminderResolved = true
		n.reminderHandback = true
		n.daemonHandback = hbSome(1)
	case hmActionReminderFallback:
		n.reminderRunning = false
		n.reminderResolved = true
	case hmActionNotNews:
		image := ChildFinishImage{ReportFact: ReportFactNotNews{}}
		if !slices.Contains(SettleChildStep(&image), ChildEffectOf(ChildEffectKindSettled)) {
			return hmState{}, false
		}
		// A closed parent terminates the scenario. Earlier states
		// already checked all safety properties, so its remaining
		// durable details do not affect any successor.
		initial := m.InitStates()
		n = initial[len(initial)-1]
		n.ended = true
		n.notNews = true
	case hmActionPeerBegin:
		facts := LocalTurnFacts{HandbackRequired: true, HasHandback: !s.handbacks.isEmpty()}
		if _, reported := LocalFinishDecision(&facts).(LocalFinishReport); !reported {
			return hmState{}, false
		}
		n.peerAttempted = true
		n.peerInflight = true
	case hmActionPeerLostBeforeAccept, hmActionPeerRefusal:
		n.peerInflight = false
		var outcome PeerOutcome = PeerOutcomeLostAck{}
		if a == hmActionPeerRefusal {
			outcome = PeerOutcomeNotAccepted{}
		}
		_, effects := PeerFinishStep(PeerFinishStateSubmitted{}, outcome)
		if len(effects) != 0 {
			panic("assertion failed: effects.is_empty()")
		}
	case hmActionPeerAccept:
		n.peerReceived = true
		n.peerAccepted = m.mutant != hmMutantReceiptWithoutAcceptance
		if value, ok := s.handbacks.get(1); ok {
			n.peerReport = hbSome(value)
		} else {
			n.peerReport = hbOptU8{}
		}
		if !n.parentKeys.containsKey(1) {
			n.parentKeys.insert(1, 1)
			n.parentCommands.insert(1, 1)
			n.parentTurnStarted = true
			n.parentTurnEnded = false
			n.deliveries++
		}
	case hmActionPeerLostAck:
		n.peerInflight = false
		state, effects := PeerFinishStep(PeerFinishStateSubmitted{}, PeerOutcomeLostAck{})
		if state != (PeerFinishStateDeferred{Deferral: PeerDeferralUnknown}) {
			panic("assertion failed: peer state is Deferred(Unknown)")
		}
		if len(effects) != 0 {
			panic("assertion failed: effects.is_empty()")
		}
		n.faults.fire(hbFaultPeer)
	case hmActionPeerReply:
		n.peerInflight = false
		_, effects := PeerFinishStep(PeerFinishStateSubmitted{}, PeerOutcomeAccepted{Ordinal: 1})
		n.receiptWriteSucceeded = true
		if slices.Contains(effects, PeerEffect{RecordReceipt: 1}) && m.mutant != hmMutantDropReceipt {
			n.receipts.insert(1, 1)
		}
	case hmActionReconcile:
		image := ChildFinishImage{
			CompletedOrdinal: 1,
			NoticedTurn:      hmNoticedTurn(s.noticed),
			ReviewOpen:       false,
			HandbackQueued:   false,
			ReminderTurn:     s.reminderResolved && !s.reminderJudged,
		}
		effects := SettleChildStep(&image)
		if !slices.Contains(effects, ChildEffectOf(ChildEffectKindEnqueueReport)) ||
			slices.Contains(SettleChildStep(&image), ChildEffectOf(ChildEffectKindRemind)) {
			return hmState{}, false
		}
		n.reconciledAfterEviction = s.evicted
		if m.mutant == hmMutantSplitTransaction && !s.marked {
			n.marked = true
			n.settlementReplyPending = true
			return n, true
		}
		image = ChildFinishImage{
			CompletedOrdinal: 1,
			NoticedTurn:      hmNoticedTurn(s.noticed),
			Unanswered:       s.unanswered && m.mutant != hmMutantCountDiscardedAdvice,
			PeerPossible:     true,
			PlainExists:      s.plain,
			CorrectionExists: s.correction,
			PlainKey:         "plain",
			CorrectionKey:    "correction",
		}
		if s.marked {
			image.ReportedFinish = hmIdentity()
		}
		if receipt, ok := s.receipts.get(1); ok {
			image.ConfirmedOrdinal = hbU64(uint64(receipt))
		}
		if slices.Contains(SettleChildStep(&image), ChildEffectOf(ChildEffectKindMarkNoticed)) {
			n.noticed = true
		}
		switch plan := SettlementPlanOf(&image, hmIdentity()).(type) {
		case SettlementPlanSkip:
			return hmState{}, false
		case SettlementPlanInsertAccepted:
			row := OutboxRow{}
			if _, ok := ApplyRow(&row, RowEventPeerAccepted{CommandID: "plain", Ordinal: plan.Ordinal}).(RowDecisionAccepted); ok {
				n.plain = true
				n.marked = true
				n.settlementReplyPending = true
			}
		case SettlementPlanInsertPending:
			key := plan.Key
			if m.mutant == hmMutantCollapseCorrectionKeys {
				key = "plain"
			}
			n.plain = key == "plain"
			n.correction = key == "correction"
			n.pending = true
			n.marked = true
			n.settlementReplyPending = true
			if s.daemonHandback.some {
				n.daemonReport = s.daemonHandback
			} else if value, ok := s.handbacks.get(1); ok {
				n.daemonReport = hbSome(value)
			} else {
				n.daemonReport = hbOptU8{}
			}
		}
	case hmActionBeginDeliveryAttempt:
		row := hmOutboxRow(s.attemptWritten)
		if _, ok := ApplyRow(&row, RowEventBeginAttempt{AttemptID: "attempt", CommandID: "command"}).(RowDecisionBeginAttempt); !ok {
			return hmState{}, false
		}
		n.attemptWritten = true
		n.attemptReplyPending = true
	case hmActionAttemptReply:
		n.attemptReplyPending = false
		n.attemptReady = true
	case hmActionLoseAttemptReply:
		machine := DeliveryRecover("parent", []DeliveryRow{{Key: hmDeliveryKey(s.correction)}})
		DeliveryStep(&machine, DeliveryEventSweep{AttemptID: "attempt"})
		if !hmHasWait(DeliveryStep(&machine, DeliveryEventAttemptRecordFailed{})) {
			return hmState{}, false
		}
		n.attemptReplyPending = false
		n.faults.fire(hbFaultAttempt)
		n.outboxWaitSweep = true
	case hmActionDeliver:
		n.attemptReady = false
		n.outboxReplyPending = true
		key := uint8(1)
		if s.correction {
			key = 2
		}
		if !n.parentKeys.containsKey(key) && !n.parentCommands.containsKey(key) {
			n.parentKeys.insert(key, 1)
			n.parentCommands.insert(key, 1)
			n.parentTurnStarted = true
			n.parentTurnEnded = false
			if s.unanswered && m.mutant != hmMutantCountDiscardedAdvice {
				n.parentToldUnanswered = true
			}
			if key == 1 {
				n.deliveries++
			}
		}
	case hmActionDeliveryReply:
		n.outboxReplyPending = false
		n.receiptWritePending = true
	case hmActionCommitDeliveryReceipt:
		row := hmOutboxRow(s.attemptWritten)
		if _, ok := ApplyRow(&row, RowEventAccepted{AttemptID: "attempt", CommandID: "command", Ordinal: 1}).(RowDecisionAccepted); !ok {
			return hmState{}, false
		}
		n.receiptWritePending = false
		n.receiptReplyPending = true
		n.pending = false
	case hmActionReceiptReply:
		n.receiptReplyPending = false
	case hmActionLoseReceiptReply:
		n.receiptReplyPending = false
		n.faults.fire(hbFaultReceipt)
		n.daemonObserved = false
	case hmActionLoseDeliveryReply:
		delivery := DeliveryRecover("parent", []DeliveryRow{{Key: hmDeliveryKey(s.correction)}})
		DeliveryStep(&delivery, DeliveryEventSweep{AttemptID: "attempt"})
		DeliveryStep(&delivery, DeliveryEventAttemptRecorded{})
		if !hmHasWait(DeliveryStep(&delivery, DeliveryEventAttemptResult{Result: AttemptResultRetry{}})) {
			return hmState{}, false
		}
		n.outboxReplyPending = false
		n.faults.fire(hbFaultOutbox)
		n.outboxWaitSweep = true
	case hmActionOutboxSweep:
		n.outboxWaitSweep = false
	case hmActionEvict:
		// Abstract the 512 newer mailbox deliveries and terminal
		// commands that evict both bounded retry windows.
		n.parentKeys.remove(1)
		n.parentCommands.remove(1)
		n.evicted = true
	case hmActionParentEnd:
		n.parentTurnEnded = true
	case hmActionCancelParentTurn:
		n.parentTurnEnded = true
		if m.mutant == hmMutantCancelDropsAccepted {
			n.parentKeys.clear()
			n.parentCommands.clear()
		}
	case hmActionPark:
		var report ReportFact
		switch {
		case s.notNews:
			report = ReportFactNotNews{}
		case !s.ended:
			report = ReportFactNotFinished{NewerOrActive: false}
		case !s.marked:
			report = ReportFactAwaiting{}
		default:
			report = ReportFactTold{}
		}
		parentWait := !pgParentEnded(!s.pending, s.parentTurnStarted, !s.parentTurnStarted, s.parentTurnEnded, !s.parentTurnEnded, false)
		fact := report
		if _, awaiting := report.(ReportFactAwaiting); awaiting && m.mutant == hmMutantParkPending {
			fact = ReportFactTold{}
		}
		wait := parentWait && m.mutant != hmMutantIgnoreParentWait
		image := ChildFinishImage{ReportFact: fact, ParentWait: &wait}
		if !slices.Contains(SettleChildStep(&image), ChildEffectOf(ChildEffectKindPark)) {
			return hmState{}, false
		}
		n.parkUnsafe = !s.marked || !s.parentTurnStarted || !s.parentTurnEnded
		n.parked = true
	case hmActionLoadStaleNotice:
		n.staleLoaded = true
	case hmActionStaleNoticeWrite:
		n.marked = false
		n.staleWritten = true
	}
	return n, true
}

// hmFaultProperty is fault_property.
func hmFaultName(fault hbFault) string {
	var name string
	switch fault {
	case hbFaultDaemonCrash:
		name = "daemon_crash_reachable"
	case hbFaultWorkerCrash:
		name = "worker_crash_reachable"
	case hbFaultQuery:
		name = "query_reply_loss_reachable"
	case hbFaultPeer:
		name = "peer_reply_loss_reachable"
	case hbFaultReminder:
		name = "reminder_reply_loss_reachable"
	case hbFaultReminderStore:
		name = "reminder_store_reply_loss_reachable"
	case hbFaultNotice:
		name = "notice_reply_loss_reachable"
	case hbFaultSettlement:
		name = "settlement_reply_loss_reachable"
	case hbFaultAttempt:
		name = "attempt_reply_loss_reachable"
	case hbFaultOutbox:
		name = "outbox_reply_loss_reachable"
	case hbFaultReceipt:
		name = "receipt_commit_reply_loss_reachable"
	case hbFaultHandbackStore:
		name = "handback_store_reply_loss_reachable"
	case hbFaultHandbackReply:
		name = "daemon_handback_reply_loss_reachable"
	case hbFaultLocalHandback:
		name = "local_handback_reply_loss_reachable"
	default:
		panic("this scenario does not use that request")
	}
	return name
}

func (s hmState) Clone() hmState { return s }
func (s hmState) Key() string {
	b := make([]byte, 0, 2048)
	b = hbKeyUint(b, "faults.allowed", s.faults.allowed)
	b = hbKeyUint(b, "faults.fired", s.faults.fired)
	b = hbKeyOpt(b, "daemonHandback", s.daemonHandback)
	b = hbKeyOpt(b, "daemonRequestID", s.daemonRequestID)
	b = hbKeyBool(b, "handbackStoreReplyPending", s.handbackStoreReplyPending)
	b = hbKeyBool(b, "daemonHandbackReplyPending", s.daemonHandbackReplyPending)
	b = hbKeyOpt(b, "localRequestID", s.localRequestID)
	b = hbKeyBool(b, "localCached", s.localCached)
	b = hbKeyBool(b, "localResultNeedsCache", s.localResultNeedsCache)
	b = hbKeyBool(b, "localReplyPending", s.localReplyPending)
	b = hbKeyBool(b, "localDone", s.localDone)
	b = hbKeyOpt(b, "daemonReport", s.daemonReport)
	b = hbKeyOpt(b, "peerReport", s.peerReport)
	b = hbKeyJournal(b, "handbacks", s.handbacks)
	b = hbKeyJournal(b, "receipts", s.receipts)
	b = hbKeyBool(b, "ended", s.ended)
	b = hbKeyBool(b, "daemonUp", s.daemonUp)
	b = hbKeyBool(b, "workerUp", s.workerUp)
	b = hbKeyBool(b, "daemonObserved", s.daemonObserved)
	b = hbKeyBool(b, "queryReply", s.queryReply)
	b = hbKeyBool(b, "reminderSent", s.reminderSent)
	b = hbKeyBool(b, "reminderReplyPending", s.reminderReplyPending)
	b = hbKeyBool(b, "reminderRecordPending", s.reminderRecordPending)
	b = hbKeyBool(b, "reminderStoreReplyPending", s.reminderStoreReplyPending)
	b = hbKeyBool(b, "reminderRunning", s.reminderRunning)
	b = hbKeyBool(b, "reminderResolved", s.reminderResolved)
	b = hbKeyBool(b, "reminderJudged", s.reminderJudged)
	b = hbKeyBool(b, "reminderHandback", s.reminderHandback)
	b = hbKeyBool(b, "notNews", s.notNews)
	b = hbKeyBool(b, "peerAttempted", s.peerAttempted)
	b = hbKeyBool(b, "peerAccepted", s.peerAccepted)
	b = hbKeyBool(b, "peerReceived", s.peerReceived)
	b = hbKeyBool(b, "receiptWriteSucceeded", s.receiptWriteSucceeded)
	b = hbKeyJournal(b, "parentKeys", s.parentKeys)
	b = hbKeyJournal(b, "parentCommands", s.parentCommands)
	b = hbKeyBool(b, "peerInflight", s.peerInflight)
	b = hbKeyUint(b, "deliveries", uint64(s.deliveries))
	b = hbKeyBool(b, "evicted", s.evicted)
	b = hbKeyBool(b, "reconciledAfterEviction", s.reconciledAfterEviction)
	b = hbKeyBool(b, "marked", s.marked)
	b = hbKeyBool(b, "noticed", s.noticed)
	b = hbKeyBool(b, "noticeReplyPending", s.noticeReplyPending)
	b = hbKeyBool(b, "settlementReplyPending", s.settlementReplyPending)
	b = hbKeyBool(b, "plain", s.plain)
	b = hbKeyBool(b, "correction", s.correction)
	b = hbKeyBool(b, "pending", s.pending)
	b = hbKeyBool(b, "outboxReplyPending", s.outboxReplyPending)
	b = hbKeyBool(b, "outboxWaitSweep", s.outboxWaitSweep)
	b = hbKeyBool(b, "attemptWritten", s.attemptWritten)
	b = hbKeyBool(b, "attemptReplyPending", s.attemptReplyPending)
	b = hbKeyBool(b, "attemptReady", s.attemptReady)
	b = hbKeyBool(b, "receiptWritePending", s.receiptWritePending)
	b = hbKeyBool(b, "receiptReplyPending", s.receiptReplyPending)
	b = hbKeyBool(b, "unanswered", s.unanswered)
	b = hbKeyBool(b, "parentTurnStarted", s.parentTurnStarted)
	b = hbKeyBool(b, "parentTurnEnded", s.parentTurnEnded)
	b = hbKeyBool(b, "parentToldUnanswered", s.parentToldUnanswered)
	b = hbKeyBool(b, "parked", s.parked)
	b = hbKeyBool(b, "parkUnsafe", s.parkUnsafe)
	b = hbKeyBool(b, "staleLoaded", s.staleLoaded)
	b = hbKeyBool(b, "staleWritten", s.staleWritten)
	return string(b)
}
func (m handbackModel) Name() string { return "handback" }
func (m handbackModel) Moves(s hmState) iter.Seq2[string, hmState] {
	return func(yield func(string, hmState) bool) {
		for _, a := range m.Actions(s) {
			n, ok := m.NextState(s, a)
			if ok && !yield(fmt.Sprintf("action %d", a), n) {
				return
			}
		}
	}
}
func (m handbackModel) terminal(s hmState) bool {
	for range m.Moves(s) {
		return false
	}
	return true
}
func (m handbackModel) system() (*modelcheck.System[hmState], []string) {
	sys := modelcheck.New(m.InitStates()...).Actor(m).Acyclic("acyclic")
	var names []string
	hbInvariant(sys, "marker_and_row", func(s hmState) bool { return s.marked == (s.plain || s.correction) })
	hbInvariant(sys, "park_after_report", func(s hmState) bool { return !s.parkUnsafe })
	hbInvariant(sys, "park_respects_peer_admission", func(s hmState) bool { return !s.parked || !s.peerInflight })
	hbInvariant(sys, "accepted_peer_mail_survives_parent_cancellation", func(s hmState) bool {
		return !s.peerAccepted || s.evicted || s.parentKeys.containsKey(1) || s.parentCommands.containsKey(1)
	})
	hbInvariant(sys, "successful_peer_receipt_is_journaled", func(s hmState) bool {
		return !s.receiptWriteSucceeded || s.receipts.containsKey(1)
	})
	hbInvariant(sys, "receipt_after_acceptance", func(s hmState) bool {
		return s.receipts.isEmpty() || s.peerAccepted
	})
	hbInvariant(sys, "terminal_settled", func(s hmState) bool {
		return s.notNews ||
			(s.parked && s.marked && !s.pending && s.parentTurnStarted && (!s.unanswered || s.parentToldUnanswered)) ||
			!m.terminal(s)
	})
	if m.allowsReminder() {
		sys.Reachable("reminder_handback_reachable", func(s hmState) bool { return s.reminderHandback && s.parked })
		sys.Reachable("reminder_fallback_reachable", func(s hmState) bool {
			return s.reminderResolved && !s.reminderHandback && s.parked
		})
	}
	required := m.requiredFaults()
	for _, entry := range hmActions {
		for _, fault := range entry.faults {
			if required&fault.bit() != 0 {
				name := hmFaultName(fault)
				if !slices.Contains(names, name) {
					names = append(names, name)
					sys.Reachable(name, func(s hmState) bool { return s.faults.hasFired(fault) })
				}
			}
		}
	}
	if m.parentCloses {
		sys.Reachable("not_news_reachable", func(s hmState) bool { return s.notNews })
	}
	if !m.eviction {
		hbInvariant(sys, "delivered_once_while_retained", func(s hmState) bool { return s.deliveries <= 1 })
	}
	if m.inspectDefects {
		hbInvariant(sys, "one_handback_text", func(s hmState) bool {
			return s.daemonReport.isNone() || s.peerReport.isNone() || s.daemonReport == s.peerReport
		})
		hbInvariant(sys, "delivered_once", func(s hmState) bool {
			return !s.faults.hasFired(hbFaultPeer) || !s.reconciledAfterEviction || s.deliveries <= 1
		})
	}
	return sys, names
}

// hmDefectNames is defect_discoveries: the defect property and every fault
// property the scenario requires, which the search waits for.
func hmDefectNames(model handbackModel, defect string) []string {
	required := model.requiredFaults()
	names := []string{defect}
	for _, entry := range hmActions {
		for _, fault := range entry.faults {
			if required&fault.bit() != 0 {
				if name := hmFaultName(fault); !slices.Contains(names, name) {
					names = append(names, name)
				}
			}
		}
	}
	return names
}

// hmRunIgnored skips a test Rust marks #[ignore]; MJ_RUN_IGNORED_TESTS=1
// runs it, as `cargo test -- --ignored` does.
func hmRunIgnored(t *testing.T, reason string) {
	t.Helper()
	if os.Getenv("MJ_RUN_IGNORED_TESTS") != "1" {
		t.Skip(reason + "; run with MJ_RUN_IGNORED_TESTS=1, as Rust's --ignored")
	}
}

func TestSettlementProperties(t *testing.T) {
	t.Parallel()
	model := handbackModel{scenario: hmScenarioPeer, unanswered: true}
	sys, faults := model.system()
	checker := sys.Explore(modelcheck.Options{MaxStates: 10000000})
	hbRequireFaults(t, checker, faults)
	for _, v := range checker.Violations {
		t.Error(modelcheck.FormatViolation(v))
	}
}

func TestSettlementPropertiesAfterReminder(t *testing.T) {
	t.Parallel()
	model := handbackModel{scenario: hmScenarioReminder, unanswered: true}
	sys, faults := model.system()
	checker := sys.Explore(modelcheck.Options{MaxStates: 10000000})
	hbRequireFaults(t, checker, faults)
	for _, v := range checker.Violations {
		t.Error(modelcheck.FormatViolation(v))
	}
}

func TestSettlementPropertiesWithRetentionEviction(t *testing.T) {
	t.Parallel()
	hmRunIgnored(t, "explores retention eviction interleavings")
	model := handbackModel{scenario: hmScenarioPeer, eviction: true}
	sys, faults := model.system()
	checker := sys.Explore(modelcheck.Options{MaxStates: 10000000})
	hbRequireFaults(t, checker, faults)
	for _, v := range checker.Violations {
		t.Error(modelcheck.FormatViolation(v))
	}
}

// hmDefectCaught searches until the defect and every fault witness are
// discovered (Rust: finish_when(defect_discoveries)).
func hmDefectCaught(t *testing.T, model handbackModel, defect string) {
	t.Helper()
	names := hmDefectNames(model, defect)
	sys, _ := model.system()
	for _, name := range names {
		hbRequireNamed(t, sys, name)
	}
}

// Known defect: #1808: daemon and local handbacks can produce different reports for one turn.
func TestKnownDefectDaemonThenLocalRetryCanUseTwoReports(t *testing.T) {
	t.Parallel()
	hmDefectCaught(t, handbackModel{scenario: hmScenarioCrossRoute, inspectDefects: true}, "one_handback_text")
}

// Known defect: #1809: a lost peer acknowledgement can outlive both dedup windows.
func TestKnownDefectLostAckAfterRetentionCanDeliverTwice(t *testing.T) {
	t.Parallel()
	hmDefectCaught(t, handbackModel{scenario: hmScenarioPeer, eviction: true, inspectDefects: true}, "delivered_once")
}

func hmMutantCaught(t *testing.T, model handbackModel, property string) {
	t.Helper()
	sys, faults := model.system()
	checker := sys.Explore(modelcheck.Options{MaxStates: 10000000})
	hbRequireFaults(t, checker, faults)
	hbRequireViolation(t, checker, property)
}

func TestSplitMarkerAndOutboxTransactionsMutant(t *testing.T) {
	t.Parallel()
	hmMutantCaught(t, handbackModel{scenario: hmScenarioPeer, unanswered: true, mutant: hmMutantSplitTransaction}, "marker_and_row")
}

func TestNoticedWriterReadsOutsideSerializedTransactionMutant(t *testing.T) {
	t.Parallel()
	hmRunIgnored(t, "the full settlement graph is covered by a narrower stale-writer scenario")
	hmMutantCaught(t, handbackModel{scenario: hmScenarioPeer, unanswered: true, mutant: hmMutantStaleNotice}, "marker_and_row")
}

func TestLocalFinishReleasesAdmissionBeforeReceiptMutant(t *testing.T) {
	t.Parallel()
	hmMutantCaught(t, handbackModel{scenario: hmScenarioPeer, unanswered: true, mutant: hmMutantNoPeerAdmission},
		"park_respects_peer_admission")
}

func TestCorrectionReusesPlainKeyMutant(t *testing.T) {
	t.Parallel()
	hmMutantCaught(t, handbackModel{scenario: hmScenarioPeer, unanswered: true, mutant: hmMutantCollapseCorrectionKeys},
		"terminal_settled")
}

func TestDiscardedReportCountsAsPriorAdviceMutant(t *testing.T) {
	t.Parallel()
	hmMutantCaught(t, handbackModel{scenario: hmScenarioPeer, unanswered: true, mutant: hmMutantCountDiscardedAdvice},
		"terminal_settled")
}

func TestCancelledParentTurnDiscardsAcceptedReportMutant(t *testing.T) {
	t.Parallel()
	hmMutantCaught(t, handbackModel{scenario: hmScenarioPeer, unanswered: true, mutant: hmMutantCancelDropsAccepted},
		"accepted_peer_mail_survives_parent_cancellation")
}

func TestSuccessfulPeerAcceptanceDropsReceiptMutant(t *testing.T) {
	t.Parallel()
	hmMutantCaught(t, handbackModel{scenario: hmScenarioPeer, unanswered: true, mutant: hmMutantDropReceipt},
		"successful_peer_receipt_is_journaled")
}

func TestPendingReportIsTreatedAsToldMutant(t *testing.T) {
	t.Parallel()
	hmMutantCaught(t, handbackModel{scenario: hmScenarioPeer, unanswered: true, mutant: hmMutantParkPending},
		"park_after_report")
}

func TestParkIgnoresParentWaitMutant(t *testing.T) {
	t.Parallel()
	hmMutantCaught(t, handbackModel{scenario: hmScenarioPeer, unanswered: true, mutant: hmMutantIgnoreParentWait},
		"park_after_report")
}

func TestReminderThatMakesNoProgressMutant(t *testing.T) {
	t.Parallel()
	hmMutantCaught(t, handbackModel{scenario: hmScenarioReminder, unanswered: true, mutant: hmMutantReminderStalls},
		"terminal_settled")
}

func TestPeerReportsAcceptanceWithoutParentAcceptingMutant(t *testing.T) {
	t.Parallel()
	hmMutantCaught(t, handbackModel{scenario: hmScenarioPeer, unanswered: true, mutant: hmMutantReceiptWithoutAcceptance},
		"receipt_after_acceptance")
}

func TestSettlementPropertiesFullComposition(t *testing.T) {
	t.Parallel()
	hmRunIgnored(t, "explores the complete handback composition")
	model := handbackModel{scenario: hmScenarioFull, unanswered: true, parentCloses: true, eviction: true}
	sys, faults := model.system()
	checker := sys.Explore(modelcheck.Options{MaxStates: 10000000})
	hbRequireFaults(t, checker, faults)
	for _, v := range checker.Violations {
		t.Error(modelcheck.FormatViolation(v))
	}
}

// This narrower scenario begins after the durable parent record has gone. It
// has no peer, reminder, outbox, or store request: the only decision is how
// the coordinator settles the supplied NotNews fact.

type pgoneImage struct {
	faults   hbFaultBudget
	daemonUp bool
	workerUp bool
	settled  bool
}

type pgoneAction int

const (
	pgoneActionCrashDaemon pgoneAction = iota
	pgoneActionRestartDaemon
	pgoneActionCrashWorker
	pgoneActionRestartWorker
	pgoneActionObserve
)

// pgoneActions lists every action with its required faults, as the Rust
// closure_actions! macro declares them.
var pgoneActions = []struct {
	action pgoneAction
	faults []hbFault
}{
	{pgoneActionCrashDaemon, []hbFault{hbFaultDaemonCrash}},
	{pgoneActionRestartDaemon, nil},
	{pgoneActionCrashWorker, []hbFault{hbFaultWorkerCrash}},
	{pgoneActionRestartWorker, nil},
	{pgoneActionObserve, nil},
}

type parentGoneModel struct {
	wrongFact bool
}

func pgoneRequiredFaults() uint64 {
	var mask uint64
	for _, entry := range pgoneActions {
		mask |= hbFaultMask(entry.faults...)
	}
	return mask
}

func (m parentGoneModel) image() ChildFinishImage {
	if m.wrongFact {
		return ChildFinishImage{ReportFact: ReportFactAwaiting{}}
	}
	return ChildFinishImage{ReportFact: ReportFactNotNews{}}
}

func (m parentGoneModel) InitStates() []pgoneImage {
	required := pgoneRequiredFaults()
	return []pgoneImage{{faults: newHBFaultBudget(required, required), daemonUp: true, workerUp: true}}
}

func (m parentGoneModel) Actions(s pgoneImage) []pgoneAction {
	var out []pgoneAction
	if s.daemonUp && s.faults.available(hbFaultDaemonCrash) {
		out = append(out, pgoneActionCrashDaemon)
	}
	if !s.daemonUp {
		out = append(out, pgoneActionRestartDaemon)
	}
	if s.workerUp && s.faults.available(hbFaultWorkerCrash) {
		out = append(out, pgoneActionCrashWorker)
	}
	if !s.workerUp {
		out = append(out, pgoneActionRestartWorker)
	}
	if s.daemonUp && !s.settled {
		out = append(out, pgoneActionObserve)
	}
	return out
}

func (m parentGoneModel) NextState(s pgoneImage, action pgoneAction) (pgoneImage, bool) {
	n := s
	switch action {
	case pgoneActionCrashDaemon:
		n.daemonUp = false
		n.settled = false
		n.faults.fire(hbFaultDaemonCrash)
	case pgoneActionRestartDaemon:
		n.daemonUp = true
		image := m.image()
		n.settled = slices.Contains(Recover(&image), ChildEffectOf(ChildEffectKindSettled))
	case pgoneActionCrashWorker:
		n.workerUp = false
		n.faults.fire(hbFaultWorkerCrash)
	case pgoneActionRestartWorker:
		n.workerUp = true
	case pgoneActionObserve:
		image := m.image()
		if !slices.Contains(SettleChildStep(&image), ChildEffectOf(ChildEffectKindSettled)) {
			return pgoneImage{}, false
		}
		n.settled = true
	}
	return n, true
}

func (s pgoneImage) Clone() pgoneImage { return s }
func (s pgoneImage) Key() string {
	return fmt.Sprintf("faults=%v\ndaemonUp=%v\nworkerUp=%v\nsettled=%v\n", s.faults, s.daemonUp, s.workerUp, s.settled)
}
func (m parentGoneModel) Name() string { return "parent gone" }
func (m parentGoneModel) Moves(s pgoneImage) iter.Seq2[string, pgoneImage] {
	return func(yield func(string, pgoneImage) bool) {
		for _, a := range m.Actions(s) {
			n, ok := m.NextState(s, a)
			if ok && !yield(fmt.Sprintf("action %d", a), n) {
				return
			}
		}
	}
}
func (m parentGoneModel) terminal(s pgoneImage) bool {
	for range m.Moves(s) {
		return false
	}
	return true
}
func (m parentGoneModel) system() (*modelcheck.System[pgoneImage], []string) {
	sys := modelcheck.New(m.InitStates()...).Actor(m).Acyclic("acyclic")
	hbInvariant(sys, "parent_gone_settles", func(s pgoneImage) bool { return (s.settled && s.daemonUp && s.workerUp) || !m.terminal(s) })
	sys.Reachable("not_news_reachable", func(s pgoneImage) bool { return s.settled })
	var names []string
	for _, entry := range pgoneActions {
		for _, fault := range entry.faults {
			var name string
			switch fault {
			case hbFaultDaemonCrash:
				name = "daemon_crash_reachable"
			case hbFaultWorkerCrash:
				name = "worker_crash_reachable"
			default:
				panic("closure scenario uses no requests")
			}
			names = append(names, name)
			sys.Reachable(name, func(s pgoneImage) bool { return s.faults.hasFired(fault) })
		}
	}
	return sys, names
}

func TestParentGoneSettlesAcrossRestarts(t *testing.T) {
	t.Parallel()
	model := parentGoneModel{wrongFact: false}
	sys, faults := model.system()
	checker := sys.Explore(modelcheck.Options{MaxStates: 10000000})
	hbRequireFaults(t, checker, faults)
	for _, v := range checker.Violations {
		t.Error(modelcheck.FormatViolation(v))
	}
}

func TestParentGoneIsTreatedAsAwaitingMutant(t *testing.T) {
	t.Parallel()
	sys, faults := (parentGoneModel{wrongFact: true}).system()
	checker := sys.Explore(modelcheck.Options{})
	hbRequireFaults(t, checker, faults)
	hbRequireViolation(t, checker, "parent_gone_settles")
}
