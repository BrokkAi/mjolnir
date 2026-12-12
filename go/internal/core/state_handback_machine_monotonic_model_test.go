// Port of mj-core/src/state/handback_machine/monotonic_model.rs.
//
// Stale turn observations against serialized settlement writes.

package core

import (
	"fmt"
	"iter"

	"github.com/BrokkAi/mjolnir/go/internal/modelcheck"
	"slices"
	"testing"
)

type monoState struct {
	faults hbFaultBudget
	// Store records and the worker's latest turn survive either crash.
	noticed      uint8
	reported     uint8
	workerLatest uint8
	// Pending writers and query/store replies are daemon-owned volatile state.
	daemonUp        bool
	workerUp        bool
	observed        bool
	needsRecovery   bool
	queryReply      hbOption[uint8]
	markPending     [2]bool
	enqueuePending  [2]bool
	markReply       hbOption[uint8]
	enqueueReply    hbOption[uint8]
	noticeRegressed bool
	reportRegressed bool
}

type monoAction int

const (
	monoActionCrashDaemon monoAction = iota
	monoActionRestartDaemon
	monoActionCrashWorker
	monoActionRestartWorker
	monoActionQueryWorker
	monoActionQueryReply
	monoActionLoseQueryReply
	monoActionMarkOld
	monoActionMarkNew
	monoActionMarkReply
	monoActionLoseMarkReply
	monoActionEnqueueOld
	monoActionEnqueueNew
	monoActionEnqueueReply
	monoActionLoseEnqueueReply
)

// monoActions lists every action with its required faults, as the Rust
// monotonic_actions! macro declares them.
var monoActions = []struct {
	action monoAction
	faults []hbFault
}{
	{monoActionCrashDaemon, []hbFault{hbFaultDaemonCrash}}, {monoActionRestartDaemon, nil},
	{monoActionCrashWorker, []hbFault{hbFaultWorkerCrash}}, {monoActionRestartWorker, nil},
	{monoActionQueryWorker, []hbFault{hbFaultQuery}}, {monoActionQueryReply, nil}, {monoActionLoseQueryReply, nil},
	{monoActionMarkOld, []hbFault{hbFaultNoticeOld}}, {monoActionMarkNew, []hbFault{hbFaultNoticeNew}},
	{monoActionMarkReply, nil}, {monoActionLoseMarkReply, nil},
	{monoActionEnqueueOld, []hbFault{hbFaultSettlementOld}}, {monoActionEnqueueNew, []hbFault{hbFaultSettlementNew}},
	{monoActionEnqueueReply, nil}, {monoActionLoseEnqueueReply, nil},
}

type monoMutant int

const (
	monoMutantNone monoMutant = iota
	monoMutantIgnoreNewerNotice
	monoMutantIgnoreNewerReport
	monoMutantDropRecovery
)

type monotonicModel struct {
	mutant monoMutant
}

func monoIdentity(ordinal uint8) *SubagentFinishIdentity {
	return &SubagentFinishIdentity{
		Kind:             SubagentFinishIdentityTurn,
		StartPosition:    uint64(ordinal),
		CompletedOrdinal: uint64(ordinal),
		State:            "completed",
	}
}

func monoNoticeFault(ordinal uint8) hbFault {
	if ordinal == 1 {
		return hbFaultNoticeOld
	}
	return hbFaultNoticeNew
}

func monoSettlementFault(ordinal uint8) hbFault {
	if ordinal == 1 {
		return hbFaultSettlementOld
	}
	return hbFaultSettlementNew
}

func (m monotonicModel) InitStates() []monoState {
	var required uint64
	for _, entry := range monoActions {
		required |= hbFaultMask(entry.faults...)
	}
	return []monoState{{
		faults:         newHBFaultBudget(required, required),
		workerLatest:   2,
		daemonUp:       true,
		workerUp:       true,
		observed:       true,
		markPending:    [2]bool{true, true},
		enqueuePending: [2]bool{true, true},
	}}
}

func (m monotonicModel) Actions(s monoState) []monoAction {
	var out []monoAction
	if s.daemonUp && s.faults.available(hbFaultDaemonCrash) {
		out = append(out, monoActionCrashDaemon)
	}
	if !s.daemonUp {
		out = append(out, monoActionRestartDaemon)
	}
	if s.workerUp && s.faults.available(hbFaultWorkerCrash) {
		out = append(out, monoActionCrashWorker)
	}
	if !s.workerUp {
		out = append(out, monoActionRestartWorker)
	}
	if s.daemonUp && s.workerUp && !s.observed && s.queryReply.isNone() {
		out = append(out, monoActionQueryWorker)
	}
	if s.daemonUp && s.queryReply.some {
		out = append(out, monoActionQueryReply)
		if s.faults.available(hbFaultQuery) {
			out = append(out, monoActionLoseQueryReply)
		}
	}
	if s.daemonUp && s.observed && s.markReply.isNone() {
		if s.markPending[0] {
			out = append(out, monoActionMarkOld)
		}
		if s.markPending[1] {
			out = append(out, monoActionMarkNew)
		}
	}
	if s.markReply.some && s.daemonUp {
		out = append(out, monoActionMarkReply)
		if s.faults.available(monoNoticeFault(s.markReply.value)) {
			out = append(out, monoActionLoseMarkReply)
		}
	}
	if s.daemonUp && s.observed && s.enqueueReply.isNone() {
		if s.enqueuePending[0] {
			out = append(out, monoActionEnqueueOld)
		}
		if s.enqueuePending[1] {
			out = append(out, monoActionEnqueueNew)
		}
	}
	if s.enqueueReply.some && s.daemonUp {
		out = append(out, monoActionEnqueueReply)
		if s.faults.available(monoSettlementFault(s.enqueueReply.value)) {
			out = append(out, monoActionLoseEnqueueReply)
		}
	}
	return out
}

func (m monotonicModel) NextState(s monoState, action monoAction) (monoState, bool) {
	n := s
	noticedTurn := func() *uint64 {
		if s.noticed > 0 {
			return hbU64(uint64(s.noticed))
		}
		return nil
	}
	switch action {
	case monoActionCrashDaemon:
		n.daemonUp = false
		n.observed = false
		n.needsRecovery = true
		n.queryReply = hbOption[uint8]{}
		n.markPending = [2]bool{}
		n.enqueuePending = [2]bool{}
		n.markReply = hbOption[uint8]{}
		n.enqueueReply = hbOption[uint8]{}
		n.faults.fire(hbFaultDaemonCrash)
	case monoActionRestartDaemon:
		n.daemonUp = true
	case monoActionCrashWorker:
		n.workerUp = false
		n.faults.fire(hbFaultWorkerCrash)
	case monoActionRestartWorker:
		n.workerUp = true
	case monoActionQueryWorker:
		n.queryReply = hbSomeOf(s.workerLatest)
	case monoActionQueryReply:
		if !s.queryReply.some {
			return monoState{}, false
		}
		ordinal := s.queryReply.value
		image := ChildFinishImage{CompletedOrdinal: uint64(ordinal), NoticedTurn: noticedTurn()}
		effects := Recover(&image)
		n.queryReply = hbOption[uint8]{}
		n.observed = true
		if m.mutant != monoMutantDropRecovery {
			n.markPending[ordinal-1] = slices.Contains(effects, ChildEffectOf(ChildEffectKindMarkNoticed))
			n.enqueuePending[ordinal-1] = slices.Contains(effects, ChildEffectOf(ChildEffectKindEnqueueReport))
			n.needsRecovery = false
		}
	case monoActionLoseQueryReply:
		n.queryReply = hbOption[uint8]{}
		n.faults.fire(hbFaultQuery)
	case monoActionMarkOld, monoActionMarkNew:
		ordinal := uint8(2)
		if action == monoActionMarkOld {
			ordinal = 1
		}
		n.markPending[ordinal-1] = false
		image := ChildFinishImage{NoticedTurn: noticedTurn(), CompletedOrdinal: uint64(ordinal)}
		if m.mutant == monoMutantIgnoreNewerNotice ||
			slices.Contains(SettleChildStep(&image), ChildEffectOf(ChildEffectKindMarkNoticed)) {
			n.noticeRegressed = n.noticeRegressed || ordinal < s.noticed
			n.noticed = ordinal
		}
		n.markReply = hbSomeOf(ordinal)
	case monoActionMarkReply:
		n.markReply = hbOption[uint8]{}
	case monoActionLoseMarkReply:
		if !s.markReply.some {
			return monoState{}, false
		}
		ordinal := s.markReply.value
		n.markReply = hbOption[uint8]{}
		n.markPending[ordinal-1] = true
		n.faults.fire(monoNoticeFault(ordinal))
	case monoActionEnqueueOld, monoActionEnqueueNew:
		ordinal := uint8(2)
		if action == monoActionEnqueueOld {
			ordinal = 1
		}
		n.enqueuePending[ordinal-1] = false
		var reportedFinish *SubagentFinishIdentity
		if s.reported > 0 {
			reportedFinish = monoIdentity(s.reported)
		}
		var reportedForNewer *SubagentFinishIdentity
		if s.reported > 0 {
			reportedForNewer = monoIdentity(s.reported)
		}
		image := ChildFinishImage{
			ReportedFinish: reportedFinish,
			Newer:          NewerFinish(reportedForNewer, monoIdentity(ordinal)) && m.mutant != monoMutantIgnoreNewerReport,
			PlainKey:       "plain",
			CorrectionKey:  "correction",
		}
		if _, skipped := SettlementPlanOf(&image, monoIdentity(ordinal)).(SettlementPlanSkip); !skipped {
			n.reportRegressed = n.reportRegressed || ordinal < s.reported
			n.reported = ordinal
		}
		n.enqueueReply = hbSomeOf(ordinal)
	case monoActionEnqueueReply:
		n.enqueueReply = hbOption[uint8]{}
	case monoActionLoseEnqueueReply:
		if !s.enqueueReply.some {
			return monoState{}, false
		}
		ordinal := s.enqueueReply.value
		n.enqueueReply = hbOption[uint8]{}
		n.enqueuePending[ordinal-1] = true
		n.faults.fire(monoSettlementFault(ordinal))
	}
	return n, true
}

func (s monoState) Clone() monoState { return s }
func (s monoState) Key() string {
	return fmt.Sprintf("faults=%v\nnoticed=%v\nreported=%v\nworkerLatest=%v\ndaemonUp=%v\nworkerUp=%v\nobserved=%v\nneedsRecovery=%v\nqueryReply=%v\nmarkPending=%v\nenqueuePending=%v\nmarkReply=%v\nenqueueReply=%v\nnoticeRegressed=%v\nreportRegressed=%v\n", s.faults, s.noticed, s.reported, s.workerLatest, s.daemonUp, s.workerUp, s.observed, s.needsRecovery, s.queryReply, s.markPending, s.enqueuePending, s.markReply, s.enqueueReply, s.noticeRegressed, s.reportRegressed)
}
func (m monotonicModel) Name() string { return "monotonic" }
func (m monotonicModel) Moves(s monoState) iter.Seq2[string, monoState] {
	return func(yield func(string, monoState) bool) {
		for _, action := range m.Actions(s) {
			next, ok := m.NextState(s, action)
			if ok && !yield(fmt.Sprintf("action %v", action), next) {
				return
			}
		}
	}
}
func (m monotonicModel) terminal(s monoState) bool {
	for range m.Moves(s) {
		return false
	}
	return true
}
func (m monotonicModel) system() (*modelcheck.System[monoState], []string) {
	sys := modelcheck.New(m.InitStates()...).Actor(m).Acyclic("acyclic")
	var faults []string

	hbInvariant(sys, "noticed_turn_never_decreases", func(s monoState) bool { return !s.noticeRegressed })
	hbInvariant(sys, "reported_finish_never_decreases", func(s monoState) bool { return !s.reportRegressed })
	hbInvariant(sys, "writes_settle", func(s monoState) bool {
		return !m.terminal(s) ||
			(!s.needsRecovery && s.markPending == [2]bool{} && s.enqueuePending == [2]bool{})
	})
	for _, entry := range monoActions {
		for _, fault := range entry.faults {
			switch fault {
			case hbFaultDaemonCrash:
				faults = append(faults, "daemon_crash_reachable")
				sys.Reachable("daemon_crash_reachable", func(s monoState) bool {
					return s.faults.hasFired(hbFaultDaemonCrash)
				})
			case hbFaultWorkerCrash:
				faults = append(faults, "worker_crash_reachable")
				sys.Reachable("worker_crash_reachable", func(s monoState) bool {
					return s.faults.hasFired(hbFaultWorkerCrash)
				})
			case hbFaultQuery:
				faults = append(faults, "query_reply_loss_reachable")
				sys.Reachable("query_reply_loss_reachable", func(s monoState) bool {
					return s.faults.hasFired(hbFaultQuery)
				})
			case hbFaultNoticeOld:
				faults = append(faults, "old_notice_reply_loss_reachable")
				sys.Reachable("old_notice_reply_loss_reachable", func(s monoState) bool {
					return s.faults.hasFired(hbFaultNoticeOld)
				})
			case hbFaultNoticeNew:
				faults = append(faults, "new_notice_reply_loss_reachable")
				sys.Reachable("new_notice_reply_loss_reachable", func(s monoState) bool {
					return s.faults.hasFired(hbFaultNoticeNew)
				})
			case hbFaultSettlementOld:
				faults = append(faults, "old_settlement_reply_loss_reachable")
				sys.Reachable("old_settlement_reply_loss_reachable", func(s monoState) bool {
					return s.faults.hasFired(hbFaultSettlementOld)
				})
			case hbFaultSettlementNew:
				faults = append(faults, "new_settlement_reply_loss_reachable")
				sys.Reachable("new_settlement_reply_loss_reachable", func(s monoState) bool {
					return s.faults.hasFired(hbFaultSettlementNew)
				})
			default:
				panic("fault is not used by monotonic scenario")
			}
		}
	}
	return sys, faults
}

func TestStaleTurnWritesDoNotRegressProgress(t *testing.T) {
	t.Parallel()
	model := monotonicModel{mutant: monoMutantNone}
	sys, faults := (model).system()
	checker := sys.Explore(modelcheck.Options{})
	hbRequireFaults(t, checker, faults)
	for _, v := range checker.Violations {
		t.Error(modelcheck.FormatViolation(v))
	}
}

func monoMutantCaught(t *testing.T, mutant monoMutant, property string) {
	t.Helper()
	sys, faults := (monotonicModel{mutant: mutant}).system()
	checker := sys.Explore(modelcheck.Options{})
	hbRequireFaults(t, checker, faults)
	hbRequireViolation(t, checker, property)
}

func TestOlderNoticeReplacesNewerMutant(t *testing.T) {
	t.Parallel()
	monoMutantCaught(t, monoMutantIgnoreNewerNotice, "noticed_turn_never_decreases")
}

func TestOlderReportReplacesNewerMutant(t *testing.T) {
	t.Parallel()
	monoMutantCaught(t, monoMutantIgnoreNewerReport, "reported_finish_never_decreases")
}

func TestRecoveryDropsLatestWriteMutant(t *testing.T) {
	t.Parallel()
	monoMutantCaught(t, monoMutantDropRecovery, "writes_settle")
}
