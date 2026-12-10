// Port of mj-core/src/state/handback_machine/notice_model.rs.
//
// Failed messages are identified independently of the child's finish.

package core

import (
	"slices"
	"testing"
)

// noticeSet is a BTreeSet<u8> of request ids 1 and 2: bit id-1 is set when id
// is a member. A value, so the state stays comparable.
type noticeSet uint8

func (s noticeSet) contains(id uint8) bool { return s&(1<<(id-1)) != 0 }

// insert is BTreeSet::insert: true when id was not a member.
func (s *noticeSet) insert(id uint8) bool {
	was := s.contains(id)
	*s |= 1 << (id - 1)
	return !was
}

type noticeQuery struct {
	revision uint8
	failed   noticeSet
}

type noticeState struct {
	faults hbFaultBudget
	// These facts and rows are in the store; the coordinator's view is not.
	failed noticeSet
	// reported is the BTreeMap<String, u8> keyed by the failed-delivery key:
	// slot 0 holds the key of request 1 and slot 1 the key of request 2.
	reported         [2]hbOptU8
	revision         uint8
	daemonUp         bool
	workerUp         bool
	observedRevision hbOptU8
	observedFailed   noticeSet
	handled          noticeSet
	queryReply       hbOption[noticeQuery]
	failReply        hbOptU8
	failRetry        hbOptU8
	reportReply      hbOptU8
}

type noticeAction int

const (
	noticeActionCrashDaemon noticeAction = iota
	noticeActionRestartDaemon
	noticeActionCrashWorker
	noticeActionRestartWorker
	noticeActionFailOne
	noticeActionFailTwo
	noticeActionFailReply
	noticeActionLoseFailReply
	noticeActionQueryStore
	noticeActionQueryReply
	noticeActionLoseQueryReply
	noticeActionReportOne
	noticeActionReportTwo
	noticeActionReportReply
	noticeActionLoseReportReply
)

// noticeActions lists every action with its required faults, as the Rust
// notice_actions! macro declares them.
var noticeActions = []struct {
	action noticeAction
	faults []hbFault
}{
	{noticeActionCrashDaemon, []hbFault{hbFaultDaemonCrash}}, {noticeActionRestartDaemon, nil},
	{noticeActionCrashWorker, []hbFault{hbFaultWorkerCrash}}, {noticeActionRestartWorker, nil},
	{noticeActionFailOne, []hbFault{hbFaultFailureWrite}}, {noticeActionFailTwo, []hbFault{hbFaultFailureWrite}},
	{noticeActionFailReply, nil}, {noticeActionLoseFailReply, nil},
	{noticeActionQueryStore, []hbFault{hbFaultSnapshotRead}}, {noticeActionQueryReply, nil}, {noticeActionLoseQueryReply, nil},
	{noticeActionReportOne, []hbFault{hbFaultNoticeWrite}}, {noticeActionReportTwo, []hbFault{hbFaultNoticeWrite}},
	{noticeActionReportReply, nil}, {noticeActionLoseReportReply, nil},
}

type noticeModel struct {
	foldByChild bool
}

func (m noticeModel) key(id uint8) string {
	request := "same"
	if !m.foldByChild {
		request = string('0' + rune(id))
	}
	key, err := FailedDeliveryKey("parent", "child", request)
	if err != nil {
		panic(err)
	}
	return key
}

// slot is the position of the map entry key(id) names: a request whose key is
// the one of request 1 shares its entry.
func (m noticeModel) slot(id uint8) int {
	if m.key(id) == m.key(1) {
		return 0
	}
	return 1
}

func (m noticeModel) InitStates() []noticeState {
	var required uint64
	for _, entry := range noticeActions {
		required |= hbFaultMask(entry.faults...)
	}
	return []noticeState{{
		faults:   newHBFaultBudget(required, required),
		daemonUp: true,
		workerUp: true,
	}}
}

func (m noticeModel) Actions(s noticeState) []noticeAction {
	var out []noticeAction
	if s.daemonUp && s.faults.available(hbFaultDaemonCrash) {
		out = append(out, noticeActionCrashDaemon)
	}
	if !s.daemonUp {
		out = append(out, noticeActionRestartDaemon)
	}
	if s.workerUp && s.faults.available(hbFaultWorkerCrash) {
		out = append(out, noticeActionCrashWorker)
	}
	if !s.workerUp {
		out = append(out, noticeActionRestartWorker)
	}
	if s.daemonUp && s.workerUp && !s.failReply.some {
		if (s.failRetry.some && s.failRetry.value == 1) || (!s.failRetry.some && !s.failed.contains(1)) {
			out = append(out, noticeActionFailOne)
		}
		if (s.failRetry.some && s.failRetry.value == 2) || (!s.failRetry.some && !s.failed.contains(2)) {
			out = append(out, noticeActionFailTwo)
		}
	}
	if s.daemonUp && s.failReply.some {
		out = append(out, noticeActionFailReply)
		if s.faults.available(hbFaultFailureWrite) {
			out = append(out, noticeActionLoseFailReply)
		}
	}
	if s.daemonUp && s.queryReply.isNone() && !(s.observedRevision.some && s.observedRevision.value == s.revision) {
		out = append(out, noticeActionQueryStore)
	}
	if s.daemonUp && s.queryReply.some {
		out = append(out, noticeActionQueryReply)
		if s.faults.available(hbFaultSnapshotRead) {
			out = append(out, noticeActionLoseQueryReply)
		}
	}
	if s.daemonUp && !s.reportReply.some {
		if s.observedFailed.contains(1) && !s.handled.contains(1) {
			out = append(out, noticeActionReportOne)
		}
		if s.observedFailed.contains(2) && !s.handled.contains(2) {
			out = append(out, noticeActionReportTwo)
		}
	}
	if s.daemonUp && s.reportReply.some {
		out = append(out, noticeActionReportReply)
		if s.faults.available(hbFaultNoticeWrite) {
			out = append(out, noticeActionLoseReportReply)
		}
	}
	return out
}

func (m noticeModel) NextState(s noticeState, action noticeAction) (noticeState, bool) {
	n := s
	switch action {
	case noticeActionCrashDaemon:
		n.daemonUp = false
		n.observedRevision = hbOptU8{}
		n.observedFailed = 0
		n.handled = 0
		n.queryReply = hbOption[noticeQuery]{}
		n.failReply = hbOptU8{}
		n.failRetry = hbOptU8{}
		n.reportReply = hbOptU8{}
		n.faults.fire(hbFaultDaemonCrash)
	case noticeActionRestartDaemon:
		n.daemonUp = true
	case noticeActionCrashWorker:
		n.workerUp = false
		n.faults.fire(hbFaultWorkerCrash)
	case noticeActionRestartWorker:
		n.workerUp = true
	case noticeActionFailOne, noticeActionFailTwo:
		id := uint8(2)
		if action == noticeActionFailOne {
			id = 1
		}
		if n.failed.insert(id) {
			n.revision++
		}
		n.failRetry = hbOptU8{}
		n.failReply = hbSome(id)
	case noticeActionFailReply:
		n.failReply = hbOptU8{}
	case noticeActionLoseFailReply:
		n.failRetry = s.failReply
		n.failReply = hbOptU8{}
		n.faults.fire(hbFaultFailureWrite)
	case noticeActionQueryStore:
		n.queryReply = hbSomeOf(noticeQuery{s.revision, s.failed})
	case noticeActionQueryReply:
		if !s.queryReply.some {
			return noticeState{}, false
		}
		reply := s.queryReply.value
		image := ChildFinishImage{CompletedOrdinal: 1}
		if !slices.Contains(Recover(&image), ChildEffectOf(ChildEffectKindEnqueueReport)) {
			return noticeState{}, false
		}
		n.queryReply = hbOption[noticeQuery]{}
		n.observedRevision = hbSome(reply.revision)
		n.observedFailed = reply.failed
		n.handled = 0
	case noticeActionLoseQueryReply:
		n.queryReply = hbOption[noticeQuery]{}
		n.faults.fire(hbFaultSnapshotRead)
	case noticeActionReportOne, noticeActionReportTwo:
		id := uint8(2)
		if action == noticeActionReportOne {
			id = 1
		}
		slot := m.slot(id)
		if !s.reported[slot].some {
			n.reported[slot] = hbSome(id)
		}
		n.handled.insert(id)
		n.reportReply = hbSome(id)
	case noticeActionReportReply:
		n.reportReply = hbOptU8{}
	case noticeActionLoseReportReply:
		n.reportReply = hbOptU8{}
		n.observedRevision = hbOptU8{}
		n.observedFailed = 0
		n.handled = 0
		n.faults.fire(hbFaultNoticeWrite)
	}
	return n, true
}

func (m noticeModel) Properties() []ModelProperty[noticeState] {
	props := []ModelProperty[noticeState]{
		ModelAlwaysProperty("every_failed_request_is_reported", func(s noticeState) bool {
			if !modelIsTerminal(m, s) {
				return true
			}
			for _, id := range []uint8{1, 2} {
				if !s.failed.contains(id) {
					continue
				}
				if !slices.ContainsFunc(s.reported[:], func(reported hbOptU8) bool {
					return reported.some && reported.value == id
				}) {
					return false
				}
			}
			return true
		}),
	}
	var seen uint64
	for _, entry := range noticeActions {
		for _, fault := range entry.faults {
			if seen&fault.bit() != 0 {
				continue
			}
			seen |= fault.bit()
			switch fault {
			case hbFaultDaemonCrash:
				props = append(props, ModelSometimesProperty("daemon_crash_reachable", func(s noticeState) bool {
					return s.faults.hasFired(hbFaultDaemonCrash)
				}))
			case hbFaultWorkerCrash:
				props = append(props, ModelSometimesProperty("worker_crash_reachable", func(s noticeState) bool {
					return s.faults.hasFired(hbFaultWorkerCrash)
				}))
			case hbFaultSnapshotRead:
				props = append(props, ModelSometimesProperty("query_reply_loss_reachable", func(s noticeState) bool {
					return s.faults.hasFired(hbFaultSnapshotRead)
				}))
			case hbFaultFailureWrite:
				props = append(props, ModelSometimesProperty("failure_write_reply_loss_reachable", func(s noticeState) bool {
					return s.faults.hasFired(hbFaultFailureWrite)
				}))
			case hbFaultNoticeWrite:
				props = append(props, ModelSometimesProperty("notice_write_reply_loss_reachable", func(s noticeState) bool {
					return s.faults.hasFired(hbFaultNoticeWrite)
				}))
			default:
				panic("fault is not used in failed-notice scenario")
			}
		}
	}
	return props
}

func (m noticeModel) Key(s noticeState) string { return modelKey(s) }

// ValueKey identifies a state by its value: no field is a slice, map or
// function.
func (m noticeModel) ValueKey(s noticeState) any { return s }

func TestFailedDeliveryNoticesSurviveOutOfOrderFailures(t *testing.T) {
	t.Parallel()
	model := noticeModel{foldByChild: false}
	modelAssertAcyclic(t, model)
	checker := modelCheck(model, 0)
	hbAssertFaultWitnesses(t, checker)
	t.Logf("model_metrics states=%d unique=%d", checker.StateCount(), checker.UniqueStateCount())
	checker.AssertProperties(t)
}

func TestFailedMessagesShareChildMarkerMutant(t *testing.T) {
	t.Parallel()
	checker := modelCheck(noticeModel{foldByChild: true}, 0)
	hbAssertFaultWitnesses(t, checker)
	t.Logf("model_metrics states=%d unique=%d", checker.StateCount(), checker.UniqueStateCount())
	t.Logf("%v", checker.AssertAnyDiscovery(t, "every_failed_request_is_reported").IntoActions())
}
