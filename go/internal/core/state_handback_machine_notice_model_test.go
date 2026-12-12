// Port of mj-core/src/state/handback_machine/notice_model.rs.
//
// Failed messages are identified independently of the child's finish.

package core

import (
	"fmt"
	"iter"

	"github.com/BrokkAi/mjolnir/go/internal/modelcheck"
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

func (s noticeState) Clone() noticeState { return s }
func (s noticeState) Key() string {
	return fmt.Sprintf("faults=%v\nfailed=%v\nreported=%v\nrevision=%v\ndaemonUp=%v\nworkerUp=%v\nobservedRevision=%v\nobservedFailed=%v\nhandled=%v\nqueryReply=%v\nfailReply=%v\nfailRetry=%v\nreportReply=%v\n", s.faults, s.failed, s.reported, s.revision, s.daemonUp, s.workerUp, s.observedRevision, s.observedFailed, s.handled, s.queryReply, s.failReply, s.failRetry, s.reportReply)
}
func (m noticeModel) Name() string { return "notice" }
func (m noticeModel) Moves(s noticeState) iter.Seq2[string, noticeState] {
	return func(yield func(string, noticeState) bool) {
		for _, action := range m.Actions(s) {
			next, ok := m.NextState(s, action)
			if ok && !yield(fmt.Sprintf("action %v", action), next) {
				return
			}
		}
	}
}
func (m noticeModel) terminal(s noticeState) bool {
	for range m.Moves(s) {
		return false
	}
	return true
}
func (m noticeModel) system() (*modelcheck.System[noticeState], []string) {
	sys := modelcheck.New(m.InitStates()...).Actor(m).Acyclic("acyclic")
	var faults []string

	hbInvariant(sys, "every_failed_request_is_reported", func(s noticeState) bool {
		if !m.terminal(s) {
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
	})
	var seen uint64
	for _, entry := range noticeActions {
		for _, fault := range entry.faults {
			if seen&fault.bit() != 0 {
				continue
			}
			seen |= fault.bit()
			switch fault {
			case hbFaultDaemonCrash:
				faults = append(faults, "daemon_crash_reachable")
				sys.Reachable("daemon_crash_reachable", func(s noticeState) bool {
					return s.faults.hasFired(hbFaultDaemonCrash)
				})
			case hbFaultWorkerCrash:
				faults = append(faults, "worker_crash_reachable")
				sys.Reachable("worker_crash_reachable", func(s noticeState) bool {
					return s.faults.hasFired(hbFaultWorkerCrash)
				})
			case hbFaultSnapshotRead:
				faults = append(faults, "query_reply_loss_reachable")
				sys.Reachable("query_reply_loss_reachable", func(s noticeState) bool {
					return s.faults.hasFired(hbFaultSnapshotRead)
				})
			case hbFaultFailureWrite:
				faults = append(faults, "failure_write_reply_loss_reachable")
				sys.Reachable("failure_write_reply_loss_reachable", func(s noticeState) bool {
					return s.faults.hasFired(hbFaultFailureWrite)
				})
			case hbFaultNoticeWrite:
				faults = append(faults, "notice_write_reply_loss_reachable")
				sys.Reachable("notice_write_reply_loss_reachable", func(s noticeState) bool {
					return s.faults.hasFired(hbFaultNoticeWrite)
				})
			default:
				panic("fault is not used in failed-notice scenario")
			}
		}
	}
	return sys, faults
}

func TestFailedDeliveryNoticesSurviveOutOfOrderFailures(t *testing.T) {
	t.Parallel()
	model := noticeModel{foldByChild: false}
	sys, faults := (model).system()
	checker := sys.Explore(modelcheck.Options{})
	hbRequireFaults(t, checker, faults)
	for _, v := range checker.Violations {
		t.Error(modelcheck.FormatViolation(v))
	}
}

func TestFailedMessagesShareChildMarkerMutant(t *testing.T) {
	t.Parallel()
	sys, faults := (noticeModel{foldByChild: true}).system()
	checker := sys.Explore(modelcheck.Options{})
	hbRequireFaults(t, checker, faults)
	hbRequireViolation(t, checker, "every_failed_request_is_reported")
}
