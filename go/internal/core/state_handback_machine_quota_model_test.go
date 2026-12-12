// Port of mj-core/src/state/handback_machine/quota_model.rs.
//
// Handback recording and quota retry withdrawal share one journal transition.

package core

import (
	"fmt"
	"iter"

	"github.com/BrokkAi/mjolnir/go/internal/modelcheck"
	"slices"
	"testing"
)

type quotaState struct {
	faults           hbFaultBudget
	recorded         bool
	recordCount      uint8
	callerDone       bool
	cachedResult     bool
	resultNeedsCache bool
	handbackReply    bool
	daemonUp         bool
	workerUp         bool
	daemonReady      bool
	queryReply       hbOption[bool]
	turnEnded        bool
	retryQueued      bool
	deadlineArmed    bool
}

type quotaAction int

const (
	quotaActionHandback quotaAction = iota
	quotaActionCacheResult
	quotaActionHandbackReply
	quotaActionLoseHandbackReply
	quotaActionCrashDaemon
	quotaActionRestartDaemon
	quotaActionCrashWorker
	quotaActionRestartWorker
	quotaActionEndTurn
	quotaActionQueryWorker
	quotaActionQueryReply
	quotaActionLoseQueryReply
)

// quotaActions lists every action with its required faults, as the Rust
// quota_actions! macro declares them.
var quotaActions = []struct {
	action quotaAction
	faults []hbFault
}{
	{quotaActionHandback, []hbFault{hbFaultLocalHandback}},
	{quotaActionCacheResult, nil},
	{quotaActionHandbackReply, nil},
	{quotaActionLoseHandbackReply, nil},
	{quotaActionCrashDaemon, []hbFault{hbFaultDaemonCrash}},
	{quotaActionRestartDaemon, nil},
	{quotaActionCrashWorker, []hbFault{hbFaultWorkerCrash}},
	{quotaActionRestartWorker, nil},
	{quotaActionEndTurn, nil},
	{quotaActionQueryWorker, []hbFault{hbFaultQuery}},
	{quotaActionQueryReply, nil},
	{quotaActionLoseQueryReply, nil},
}

type quotaMutant int

const (
	quotaMutantNone quotaMutant = iota
	quotaMutantLeaveQueuedRetry
	quotaMutantLeaveRetryDeadline
	quotaMutantChangeRetryIdentity
)

type quotaModel struct {
	mutant quotaMutant
}

func (m quotaModel) InitStates() []quotaState {
	var required uint64
	for _, entry := range quotaActions {
		required |= hbFaultMask(entry.faults...)
	}
	return []quotaState{{
		faults:        newHBFaultBudget(required, required),
		daemonUp:      true,
		workerUp:      true,
		retryQueued:   true,
		deadlineArmed: true,
	}}
}

func (m quotaModel) Actions(s quotaState) []quotaAction {
	var out []quotaAction
	if s.workerUp && !s.callerDone && !s.handbackReply && !s.resultNeedsCache {
		out = append(out, quotaActionHandback)
	}
	if s.workerUp && s.resultNeedsCache {
		out = append(out, quotaActionCacheResult)
	}
	if s.workerUp && s.handbackReply {
		out = append(out, quotaActionHandbackReply)
		if s.faults.available(hbFaultLocalHandback) {
			out = append(out, quotaActionLoseHandbackReply)
		}
	}
	if s.daemonUp && s.faults.available(hbFaultDaemonCrash) {
		out = append(out, quotaActionCrashDaemon)
	}
	if !s.daemonUp {
		out = append(out, quotaActionRestartDaemon)
	}
	if s.workerUp && s.faults.available(hbFaultWorkerCrash) {
		out = append(out, quotaActionCrashWorker)
	}
	if !s.workerUp {
		out = append(out, quotaActionRestartWorker)
	}
	if s.workerUp && s.recorded && !s.turnEnded {
		out = append(out, quotaActionEndTurn)
	}
	if s.daemonUp && s.workerUp && s.turnEnded && !s.daemonReady && s.queryReply.isNone() {
		out = append(out, quotaActionQueryWorker)
	}
	if s.daemonUp && s.queryReply.some {
		out = append(out, quotaActionQueryReply)
		if s.faults.available(hbFaultQuery) {
			out = append(out, quotaActionLoseQueryReply)
		}
	}
	return out
}

func (m quotaModel) NextState(s quotaState, action quotaAction) (quotaState, bool) {
	n := s
	switch action {
	case quotaActionCrashDaemon:
		n.daemonUp = false
		n.daemonReady = false
		n.queryReply = hbOption[bool]{}
		n.faults.fire(hbFaultDaemonCrash)
	case quotaActionRestartDaemon:
		n.daemonUp = true
	case quotaActionCrashWorker:
		n.workerUp = false
		n.handbackReply = false
		n.resultNeedsCache = false
		n.faults.fire(hbFaultWorkerCrash)
	case quotaActionRestartWorker:
		n.workerUp = true
	case quotaActionEndTurn:
		n.turnEnded = true
	case quotaActionQueryWorker:
		n.queryReply = hbSomeOf(s.recorded)
	case quotaActionQueryReply:
		image := ChildFinishImage{CompletedOrdinal: 7}
		if !slices.Contains(Recover(&image), ChildEffectOf(ChildEffectKindEnqueueReport)) {
			return quotaState{}, false
		}
		if !s.queryReply.some {
			return quotaState{}, false
		}
		report := SubagentReport{}
		if s.queryReply.value {
			report.Handback = &SubagentHandback{CommandID: "turn", Message: "done"}
		}
		turn := MaterializedTurnOutcome{
			CommandID:         "turn",
			AcceptedOrdinal:   hbU64(1),
			TurnStartPosition: hbU64(1),
			CompletedOrdinal:  7,
			Outcome:           TurnOutcomeKindCompleted{StopReason: "end_turn"},
		}
		if _, delivered := ReportStateOf(true, &report, &turn, &Liveness{Known: true}, nil, 0).(ReportStateDelivered); !delivered {
			return quotaState{}, false
		}
		n.queryReply = hbOption[bool]{}
		n.daemonReady = true
	case quotaActionLoseQueryReply:
		n.queryReply = hbOption[bool]{}
		n.faults.fire(hbFaultQuery)
	case quotaActionCacheResult:
		n.resultNeedsCache = false
		n.cachedResult = true
		n.handbackReply = true
	case quotaActionHandbackReply:
		n.handbackReply = false
		n.callerDone = true
	case quotaActionLoseHandbackReply:
		n.handbackReply = false
		n.faults.fire(hbFaultLocalHandback)
	case quotaActionHandback:
		if s.cachedResult && m.mutant != quotaMutantChangeRetryIdentity {
			n.handbackReply = true
			return n, true
		}
		snapshot := NewRelaySnapshot("child")
		assessment := TurnAssessmentPending("turn", 7, 0, CompletionEvidence{StopReason: "QuotaLimit"})
		snapshot.Assessment = &assessment
		recovery := QuotaRecovery{
			UserCommandID:      "turn",
			CompletedCommandID: "turn",
			ProfileID:          "p",
			ResetAtMs:          hbI64(2),
			Notice:             "",
			Submitted:          false,
		}
		if s.deadlineArmed {
			recovery.RetryAtMs = hbI64(1)
		}
		snapshot.Continuation.QuotaRecovery = &recovery
		if s.retryQueued {
			snapshot.QueuedPrompts = append(snapshot.QueuedPrompts, QueuedRelayPrompt{
				CommandID: GeneratedPromptQuotaRetry.CommandID(7),
			})
		}
		if s.recorded {
			snapshot.RecordedHandbacks = append(snapshot.RecordedHandbacks, SubagentHandback{CommandID: "turn", Message: "done"})
		}
		handback := SubagentHandback{CommandID: "turn", Message: "done"}
		if s.recorded && m.mutant == quotaMutantChangeRetryIdentity {
			handback.CommandID = "other"
		}
		decision := RecordLocalHandback(&snapshot, &handback, false)
		if decision.Admission == HandbackAdmissionRecord {
			n.recorded = true
			n.recordCount++
		}
		n.resultNeedsCache = true
		if decision.ClearQuota && m.mutant != quotaMutantLeaveRetryDeadline {
			n.deadlineArmed = false
		}
		if len(decision.Withdraw) != 0 && m.mutant != quotaMutantLeaveQueuedRetry {
			n.retryQueued = false
		}
	}
	return n, true
}

func hbI64(value int64) *int64 { return &value }

func (s quotaState) Clone() quotaState { return s }
func (s quotaState) Key() string {
	return fmt.Sprintf("faults=%v\nrecorded=%v\nrecordCount=%v\ncallerDone=%v\ncachedResult=%v\nresultNeedsCache=%v\nhandbackReply=%v\ndaemonUp=%v\nworkerUp=%v\ndaemonReady=%v\nqueryReply=%v\nturnEnded=%v\nretryQueued=%v\ndeadlineArmed=%v\n", s.faults, s.recorded, s.recordCount, s.callerDone, s.cachedResult, s.resultNeedsCache, s.handbackReply, s.daemonUp, s.workerUp, s.daemonReady, s.queryReply, s.turnEnded, s.retryQueued, s.deadlineArmed)
}
func (m quotaModel) Name() string { return "quota" }
func (m quotaModel) Moves(s quotaState) iter.Seq2[string, quotaState] {
	return func(yield func(string, quotaState) bool) {
		for _, action := range m.Actions(s) {
			next, ok := m.NextState(s, action)
			if ok && !yield(fmt.Sprintf("action %v", action), next) {
				return
			}
		}
	}
}
func (m quotaModel) terminal(s quotaState) bool {
	for range m.Moves(s) {
		return false
	}
	return true
}
func (m quotaModel) system() (*modelcheck.System[quotaState], []string) {
	sys := modelcheck.New(m.InitStates()...).Actor(m).Acyclic("acyclic")
	var faults []string

	hbInvariant(sys, "handback_withdraws_quota_retry", func(s quotaState) bool {
		return !s.recorded || (!s.retryQueued && !s.deadlineArmed)
	})
	hbInvariant(sys, "one_handback_per_turn", func(s quotaState) bool { return s.recordCount <= 1 })
	hbInvariant(sys, "quota_settles", func(s quotaState) bool {
		return (s.recorded && s.callerDone && s.daemonUp && s.workerUp && s.daemonReady) || !m.terminal(s)
	})
	for _, entry := range quotaActions {
		for _, fault := range entry.faults {
			switch fault {
			case hbFaultDaemonCrash:
				faults = append(faults, "daemon_crash_reachable")
				sys.Reachable("daemon_crash_reachable", func(s quotaState) bool {
					return s.faults.hasFired(hbFaultDaemonCrash)
				})
			case hbFaultWorkerCrash:
				faults = append(faults, "worker_crash_reachable")
				sys.Reachable("worker_crash_reachable", func(s quotaState) bool {
					return s.faults.hasFired(hbFaultWorkerCrash)
				})
			case hbFaultQuery:
				faults = append(faults, "query_reply_loss_reachable")
				sys.Reachable("query_reply_loss_reachable", func(s quotaState) bool {
					return s.faults.hasFired(hbFaultQuery)
				})
			case hbFaultLocalHandback:
				faults = append(faults, "handback_reply_loss_reachable")
				sys.Reachable("handback_reply_loss_reachable", func(s quotaState) bool {
					return s.faults.hasFired(hbFaultLocalHandback)
				})
			default:
				panic("fault is not used in quota scenario")
			}
		}
	}
	return sys, faults
}

func TestHandbackQuotaSettlementProperties(t *testing.T) {
	t.Parallel()
	model := quotaModel{mutant: quotaMutantNone}
	sys, faults := (model).system()
	checker := sys.Explore(modelcheck.Options{})
	hbRequireFaults(t, checker, faults)
	for _, v := range checker.Violations {
		t.Error(modelcheck.FormatViolation(v))
	}
}

func quotaMutantCaught(t *testing.T, mutant quotaMutant, property string) {
	t.Helper()
	sys, faults := (quotaModel{mutant: mutant}).system()
	checker := sys.Explore(modelcheck.Options{})
	hbRequireFaults(t, checker, faults)
	hbRequireViolation(t, checker, property)
}

func TestHandbackKeepsQueuedQuotaRetryMutant(t *testing.T) {
	t.Parallel()
	quotaMutantCaught(t, quotaMutantLeaveQueuedRetry, "handback_withdraws_quota_retry")
}

func TestHandbackKeepsQuotaDeadlineMutant(t *testing.T) {
	t.Parallel()
	quotaMutantCaught(t, quotaMutantLeaveRetryDeadline, "handback_withdraws_quota_retry")
}

func TestRetryUsesANewTurnIdentityMutant(t *testing.T) {
	t.Parallel()
	quotaMutantCaught(t, quotaMutantChangeRetryIdentity, "one_handback_per_turn")
}
