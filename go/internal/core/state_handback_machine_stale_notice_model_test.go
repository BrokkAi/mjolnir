// Port of mj-core/src/state/handback_machine/stale_notice_model.rs.
//
// Two store writers race while the daemon and worker can restart.

package core

import (
	"slices"
	"testing"
)

type snImage struct {
	faults          hbFaultBudget
	daemonUp        bool
	daemonReady     bool
	workerUp        bool
	marker          bool
	row             bool
	noticed         bool
	readReply       hbOption[bool]
	capturedMarker  hbOption[bool]
	noticeReply     bool
	settlementReply bool
}

type snAction int

const (
	snActionCrashDaemon snAction = iota
	snActionRestartDaemon
	snActionCrashWorker
	snActionRestartWorker
	snActionReadStore
	snActionReadReply
	snActionLoseReadReply
	snActionCommitNotice
	snActionNoticeReply
	snActionLoseNoticeReply
	snActionCommitSettlement
	snActionSettlementReply
	snActionLoseSettlementReply
)

// snActions is the action list with each action's required faults, as the
// Rust stale_actions! macro declares them.
var snActions = []struct {
	action snAction
	faults []hbFault
}{
	{snActionCrashDaemon, []hbFault{hbFaultDaemonCrash}},
	{snActionRestartDaemon, nil},
	{snActionCrashWorker, []hbFault{hbFaultWorkerCrash}},
	{snActionRestartWorker, nil},
	{snActionReadStore, []hbFault{hbFaultSnapshotRead}},
	{snActionReadReply, nil},
	{snActionLoseReadReply, nil},
	{snActionCommitNotice, []hbFault{hbFaultNotice}},
	{snActionNoticeReply, nil},
	{snActionLoseNoticeReply, nil},
	{snActionCommitSettlement, []hbFault{hbFaultSettlement}},
	{snActionSettlementReply, nil},
	{snActionLoseSettlementReply, nil},
}

type staleNoticeModel struct {
	staleWrite bool
}

func snRequiredFaults() uint64 {
	var mask uint64
	for _, entry := range snActions {
		mask |= hbFaultMask(entry.faults...)
	}
	return mask
}

func snIdentity() *SubagentFinishIdentity {
	return &SubagentFinishIdentity{
		Kind:             SubagentFinishIdentityTurn,
		StartPosition:    1,
		CompletedOrdinal: 1,
		State:            "completed",
	}
}

func (m staleNoticeModel) InitStates() []snImage {
	required := snRequiredFaults()
	return []snImage{{
		faults:      newHBFaultBudget(required, required),
		daemonUp:    true,
		daemonReady: true,
		workerUp:    true,
	}}
}

func (m staleNoticeModel) Actions(s snImage) []snAction {
	var out []snAction
	if s.daemonUp && s.faults.available(hbFaultDaemonCrash) {
		out = append(out, snActionCrashDaemon)
	}
	if !s.daemonUp {
		out = append(out, snActionRestartDaemon)
	}
	if s.workerUp && s.faults.available(hbFaultWorkerCrash) {
		out = append(out, snActionCrashWorker)
	}
	if !s.workerUp {
		out = append(out, snActionRestartWorker)
	}
	if s.daemonUp && s.daemonReady && !s.noticed && s.readReply.isNone() && s.capturedMarker.isNone() {
		out = append(out, snActionReadStore)
	}
	if s.daemonUp && s.readReply.some {
		out = append(out, snActionReadReply)
		if s.faults.available(hbFaultSnapshotRead) {
			out = append(out, snActionLoseReadReply)
		}
	}
	if s.daemonUp && s.daemonReady && !s.noticed && s.capturedMarker.some {
		out = append(out, snActionCommitNotice)
	}
	if s.daemonUp && s.noticeReply {
		out = append(out, snActionNoticeReply)
		if s.faults.available(hbFaultNotice) {
			out = append(out, snActionLoseNoticeReply)
		}
	}
	if s.daemonUp && s.daemonReady && !s.row {
		out = append(out, snActionCommitSettlement)
	}
	if s.daemonUp && s.settlementReply {
		out = append(out, snActionSettlementReply)
		if s.faults.available(hbFaultSettlement) {
			out = append(out, snActionLoseSettlementReply)
		}
	}
	return out
}

func (m staleNoticeModel) NextState(s snImage, action snAction) (snImage, bool) {
	n := s
	switch action {
	case snActionCrashDaemon:
		n.daemonUp = false
		n.daemonReady = false
		n.readReply = hbOption[bool]{}
		n.capturedMarker = hbOption[bool]{}
		n.noticeReply = false
		n.settlementReply = false
		n.faults.fire(hbFaultDaemonCrash)
	case snActionRestartDaemon:
		image := ChildFinishImage{CompletedOrdinal: 1}
		if s.noticed {
			image.NoticedTurn = hbU64(1)
		}
		n.daemonUp = true
		n.daemonReady = slices.Contains(Recover(&image), ChildEffectOf(ChildEffectKindEnqueueReport))
	case snActionCrashWorker:
		n.workerUp = false
		n.faults.fire(hbFaultWorkerCrash)
	case snActionRestartWorker:
		n.workerUp = true
	case snActionReadStore:
		n.readReply = hbSomeOf(s.marker)
	case snActionReadReply:
		n.capturedMarker = s.readReply
		n.readReply = hbOption[bool]{}
	case snActionLoseReadReply:
		n.readReply = hbOption[bool]{}
		n.faults.fire(hbFaultSnapshotRead)
	case snActionCommitNotice:
		image := ChildFinishImage{CompletedOrdinal: 1}
		if !slices.Contains(SettleChildStep(&image), ChildEffectOf(ChildEffectKindMarkNoticed)) {
			return snImage{}, false
		}
		if m.staleWrite {
			if !s.capturedMarker.some {
				return snImage{}, false
			}
			n.marker = s.capturedMarker.value
		}
		n.noticed = true
		n.capturedMarker = hbOption[bool]{}
		n.noticeReply = true
	case snActionNoticeReply:
		n.noticeReply = false
	case snActionLoseNoticeReply:
		n.noticeReply = false
		n.faults.fire(hbFaultNotice)
	case snActionCommitSettlement:
		image := ChildFinishImage{PlainKey: "plain", CorrectionKey: "correction"}
		if _, ok := SettlementPlanOf(&image, snIdentity()).(SettlementPlanInsertPending); !ok {
			return snImage{}, false
		}
		n.marker = true
		n.row = true
		n.settlementReply = true
	case snActionSettlementReply:
		n.settlementReply = false
	case snActionLoseSettlementReply:
		n.settlementReply = false
		n.faults.fire(hbFaultSettlement)
	}
	return n, true
}

func (m staleNoticeModel) Properties() []ModelProperty[snImage] {
	properties := []ModelProperty[snImage]{
		ModelAlwaysProperty("marker_and_row", func(s snImage) bool { return s.marker == s.row }),
		ModelAlwaysProperty("writers_settle", func(s snImage) bool {
			return (s.noticed && s.row && s.daemonUp && s.workerUp) || !modelIsTerminal(m, s)
		}),
	}
	for _, entry := range snActions {
		for _, fault := range entry.faults {
			var property ModelProperty[snImage]
			switch fault {
			case hbFaultDaemonCrash:
				property = ModelSometimesProperty("daemon_crash_reachable", func(s snImage) bool {
					return s.faults.hasFired(hbFaultDaemonCrash)
				})
			case hbFaultWorkerCrash:
				property = ModelSometimesProperty("worker_crash_reachable", func(s snImage) bool {
					return s.faults.hasFired(hbFaultWorkerCrash)
				})
			case hbFaultSnapshotRead:
				property = ModelSometimesProperty("snapshot_read_loss_reachable", func(s snImage) bool {
					return s.faults.hasFired(hbFaultSnapshotRead)
				})
			case hbFaultNotice:
				property = ModelSometimesProperty("notice_reply_loss_reachable", func(s snImage) bool {
					return s.faults.hasFired(hbFaultNotice)
				})
			case hbFaultSettlement:
				property = ModelSometimesProperty("settlement_reply_loss_reachable", func(s snImage) bool {
					return s.faults.hasFired(hbFaultSettlement)
				})
			default:
				panic("fault is not used by the stale writer scenario")
			}
			properties = append(properties, property)
		}
	}
	return properties
}

func (m staleNoticeModel) Key(s snImage) string { return modelKey(s) }

// ValueKey identifies a state by its value: no field is a slice, map or
// function.
func (m staleNoticeModel) ValueKey(s snImage) any { return s }

func TestNoticedAndSettlementWritersPreserveTheMarkerAcrossCrashes(t *testing.T) {
	t.Parallel()
	model := staleNoticeModel{staleWrite: false}
	modelAssertAcyclic(t, model)
	checker := modelCheck(model, 0)
	hbAssertFaultWitnesses(t, checker)
	t.Logf("model_metrics states=%d unique=%d", checker.StateCount(), checker.UniqueStateCount())
	checker.AssertProperties(t)
}

func TestNoticedWriterUsesAStaleSnapshotMutant(t *testing.T) {
	t.Parallel()
	checker := modelCheck(staleNoticeModel{staleWrite: true}, 0)
	hbAssertFaultWitnesses(t, checker)
	t.Logf("model_metrics states=%d unique=%d", checker.StateCount(), checker.UniqueStateCount())
	t.Logf("%v", checker.AssertAnyDiscovery(t, "marker_and_row").IntoActions())
}
