package daemon

import (
	"context"
	"encoding/json"
	"os"
	"slices"
	"sync"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/accounts"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// checkedChildrenExports counts, per child, how often the reconcile loaded the
// child, and lets a test hold a close request on a child or run a hook when
// the reconcile asks about a close (which it does after it read the child).
type checkedChildrenExports struct {
	*parkingTestExports
	counts  sync.Mutex
	loads   map[string]int
	closing map[string]bool
	onClose func(child string)
}

func (e *checkedChildrenExports) ChildParkSnapshot(id string) (core.SessionRecord, core.ChildLife, bool, bool) {
	e.counts.Lock()
	e.loads[id]++
	closing := e.closing[id]
	e.counts.Unlock()
	record, life, closeRequested, found := e.parkingTestExports.ChildParkSnapshot(id)
	if found && closing {
		life = core.ChildLifeClosing
		closeRequested = true
	}
	return record, life, closeRequested, found
}

func (e *checkedChildrenExports) ChildReview(ctx context.Context, id string) childReview {
	e.counts.Lock()
	hook := e.onClose
	e.counts.Unlock()
	if hook != nil && id != "parent-1" {
		hook(id)
	}
	return e.parkingTestExports.ChildReview(ctx, id)
}

func (e *checkedChildrenExports) CloseIsRequested(id string) bool {
	e.counts.Lock()
	hook, closing := e.onClose, e.closing[id]
	e.counts.Unlock()
	if hook != nil && id != "parent-1" {
		hook(id)
	}
	return closing
}

func (e *checkedChildrenExports) setClosing(id string, closing bool) {
	e.counts.Lock()
	defer e.counts.Unlock()
	e.closing[id] = closing
}

// loaded is the children loaded since the last call, sorted.
func (e *checkedChildrenExports) loaded() []string {
	e.counts.Lock()
	defer e.counts.Unlock()
	var ids []string
	for id := range e.loads {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	e.loads = map[string]int{}
	return ids
}

// parkedReportedChildren stores a parent with parked children that each
// finished one turn, and a backend that reports for them.
func parkedReportedChildren(t *testing.T, ids ...string) (*ApiBackend, *checkedChildrenExports) {
	t.Helper()
	exports := &checkedChildrenExports{parkingTestExports: newParkingTestExports(core.SessionStateParked, nil, false), loads: map[string]int{}, closing: map[string]bool{}}
	for _, id := range ids {
		storeParentAndChild(t, id)
		recordFinishedChildFixture(t, id, "task-1", "first answer of "+id, 3, 9, 7)
		record := apiParentRecord(id, "helper")
		record.State = core.SessionStateParked
		exports.records[id] = record
	}
	view := continuationTestView("parent-1", false)
	exports.records["parent-1"] = apiParentRecord("parent-1", "parent")
	backend := NewApiBackend(client.NewSessionControl(parkingViewControl{id: "parent-1", view: view}), func(string) (core.SessionState, bool) { return core.SessionStateRunning, true }, exports)
	return &backend, exports
}

// reportsByChild counts the finish reports and failure notices the parent's
// mailbox holds, by child.
func reportsByChild(t *testing.T) map[string]int {
	t.Helper()
	events, err := store.PendingMailboxEvents(100)
	if err != nil {
		t.Fatal(err)
	}
	counts := map[string]int{}
	for _, row := range events {
		var event core.MailboxEvent
		if err := json.Unmarshal([]byte(row.EventJSON), &event); err != nil {
			t.Fatal(err)
		}
		if body, ok := event.Body.(core.MailboxEventBodySubagentFinished); ok {
			counts[body.Report.ChildSessionID]++
		}
	}
	return counts
}

func reconcileReports(t *testing.T, backend *ApiBackend, times int) {
	t.Helper()
	for range times {
		if err := backend.reconcileParentReports(t.Context(), "parent-1"); err != nil {
			t.Fatal(err)
		}
	}
}

func unreviewedParents(t *testing.T) []string {
	t.Helper()
	parents, err := store.UncheckedSubagentReportParents()
	if err != nil {
		t.Fatal(err)
	}
	return parents
}

// A parked child whose stored inputs did not change is not loaded again, and
// every change that needs a report still gets one: a finished turn, a failed
// message, and a finish that was held back (here by a close in progress)
// without any further write to the store.
func TestReportReconcileLoadsOnlyChildrenWhoseStoredInputsChanged(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	ids := []string{"child-1", "child-2", "child-3", "child-4"}
	backend, exports := parkedReportedChildren(t, ids...)

	// The first reconcile reports each finish; the second finds them reported
	// and records the children as checked.
	reconcileReports(t, backend, 2)
	if got := reportsByChild(t); !slices.Equal([]int{got["child-1"], got["child-2"], got["child-3"], got["child-4"]}, []int{1, 1, 1, 1}) {
		t.Fatalf("reports after the first reconciles = %v", got)
	}
	if parents := unreviewedParents(t); len(parents) != 0 {
		t.Fatalf("children are still unchecked: %v", parents)
	}
	exports.loaded()
	reconcileReports(t, backend, 1)
	if loaded := exports.loaded(); len(loaded) != 0 {
		t.Fatalf("unchanged parked children were loaded: %v", loaded)
	}

	// (a) child-1 finishes another turn through the projection.
	recordFinishedChildFixture(t, "child-1", "task-2", "second answer of child-1", 12, 20, 15)
	// (b) a message to child-2 fails in the outbox.
	key := core.ParentMessageEventKey("lost")
	event := core.MailboxEvent{Key: key, Source: "parent", Wake: true, CreatedAtMs: 7, Body: core.MailboxEventBodyParentMessage{Text: "keep going"}}
	encoded, err := json.Marshal(event)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.EnqueueMailboxEvent(key, "child-2", string(encoded), true, true); err != nil {
		t.Fatal(err)
	}
	if err := store.MarkMailboxEventFailed(key, "recipient unavailable"); err != nil {
		t.Fatal(err)
	}
	// (c) child-3 finishes another turn while a close of it is in progress.
	recordFinishedChildFixture(t, "child-3", "task-2", "second answer of child-3", 12, 20, 15)
	exports.setClosing("child-3", true)

	reconcileReports(t, backend, 1)
	if loaded := exports.loaded(); !slices.Equal(loaded, []string{"child-1", "child-2", "child-3"}) {
		t.Fatalf("loaded %v, want the three changed children and not child-4", loaded)
	}
	got := reportsByChild(t)
	if want := []int{2, 2, 1, 1}; !slices.Equal([]int{got["child-1"], got["child-2"], got["child-3"], got["child-4"]}, want) {
		t.Fatalf("reports = %v, want a second report for child-1, a failure notice for child-2, nothing yet for child-3", got)
	}

	// The close ends. Nothing is written to the store, yet the held finish is
	// reported, because a conclusion that read the close was not recorded.
	exports.setClosing("child-3", false)
	reconcileReports(t, backend, 1)
	got = reportsByChild(t)
	if want := []int{2, 2, 2, 1}; !slices.Equal([]int{got["child-1"], got["child-2"], got["child-3"], got["child-4"]}, want) {
		t.Fatalf("reports after the close = %v", got)
	}

	// Everything settles: each report was delivered once and nobody is loaded.
	reconcileReports(t, backend, 2)
	exports.loaded()
	reconcileReports(t, backend, 1)
	if loaded := exports.loaded(); len(loaded) != 0 {
		t.Fatalf("settled children were loaded: %v", loaded)
	}
	got = reportsByChild(t)
	if want := []int{2, 2, 2, 1}; !slices.Equal([]int{got["child-1"], got["child-2"], got["child-3"], got["child-4"]}, want) {
		t.Fatalf("reports after settling = %v", got)
	}
	if parents := unreviewedParents(t); len(parents) != 0 {
		t.Fatalf("children are still unchecked: %v", parents)
	}
}

// A write that lands after the reconcile read a child's counter must leave the
// child unchecked: the reconcile's conclusion does not include it.
func TestReportReconcileDoesNotRecordACheckOverAWriteItDidNotSee(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	backend, exports := parkedReportedChildren(t, "child-1")
	reconcileReports(t, backend, 2)
	if parents := unreviewedParents(t); len(parents) != 0 {
		t.Fatalf("child is still unchecked: %v", parents)
	}

	// Something touches the child's row, so the reconcile examines it. After it
	// has read the child (it then asks whether a close is in progress), the
	// child finishes another turn.
	if err := store.SaveSession(func() *core.SessionRecord {
		record := apiParentRecord("child-1", "helper")
		return &record
	}()); err != nil {
		t.Fatal(err)
	}
	wrote := false
	exports.onClose = func(string) {
		if wrote {
			return
		}
		wrote = true
		recordFinishedChildFixture(t, "child-1", "task-2", "answer written during the reconcile", 12, 20, 15)
	}
	reconcileReports(t, backend, 1)
	if !wrote {
		t.Fatal("the reconcile never examined the child")
	}
	if got := reportsByChild(t); got["child-1"] != 1 {
		t.Fatalf("the reconcile reported a turn it did not read: %v", got)
	}
	if parents := unreviewedParents(t); !slices.Equal(parents, []string{"parent-1"}) {
		t.Fatalf("unchecked parents = %v; the check was recorded over a write it did not see", parents)
	}
	reconcileReports(t, backend, 1)
	if got := reportsByChild(t); got["child-1"] != 2 {
		t.Fatalf("the finish written during the reconcile was not reported: %v", got)
	}
}

// A parent with a worker may hold failed or waiting messages to its children
// in a queue the store does not show, so the sweep reconciles it on every
// pass; a parent without one is reconciled only when a child's stored inputs
// change.
func TestReportSweepAlwaysIncludesParentsThatMayHaveAQueue(t *testing.T) {
	const child = "MJ_TEST_REPORT_SWEEP_LIVE_PARENTS"
	if _, isChild := os.LookupEnv(child); !isChild {
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(daemonTestsModule, t.Name())).
			Env(child, "1").
			Env("MJ_INSTANCE", "report-sweep-live-parents").
			IsolatedStore(t.TempDir()))
		return
	}
	installIsolatedWriter(t)
	parent := store.CheckpointTestSession("report-parent")
	parent.State = core.SessionStateRunning
	if err := store.SaveSession(&parent); err != nil {
		t.Fatal(err)
	}
	member := store.CheckpointTestSession("report-child")
	member.State = core.SessionStateParked
	relation := runtimeTestSubagent(member.ID, parent.ID)
	if err := store.SaveSubagentSession(&member, &relation); err != nil {
		t.Fatal(err)
	}
	state := testRuntimeStateLoadingTheStore(t)
	committed, err := store.SubscribeCommittedState()
	if err != nil {
		t.Fatal(err)
	}
	state.committed = committed
	if got := state.subagentReportLiveParentIDs(); !slices.Equal(got, []string{parent.ID}) {
		t.Fatalf("a running parent of a parked child: %q", got)
	}
	parent.State = core.SessionStateParked
	if err := store.SaveSession(&parent); err != nil {
		t.Fatal(err)
	}
	if got := state.subagentReportLiveParentIDs(); len(got) != 0 {
		t.Fatalf("a parked parent has no worker and no queue: %q", got)
	}
}

// A parked child whose suspension or move failed carries the failure in its
// session row. Its verdict reads only that stored error, so once the failure
// is reported the child is recorded as checked and not loaded again.
func TestReportReconcileRecordsAParkedChildWhoseSuspensionFailed(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	backend, exports := parkedReportedChildren(t, "child-1", "child-2")
	failed := "the suspension did not finish: Suspension could not save its recovery checkpoint"
	record := apiParentRecord("child-1", "helper")
	record.State = core.SessionStateParked
	record.LastError = &failed
	if err := store.SaveSession(&record); err != nil {
		t.Fatal(err)
	}
	exports.mu.Lock()
	exports.records["child-1"] = record
	exports.mu.Unlock()

	reconcileReports(t, backend, 3)
	if got := reportsByChild(t); got["child-1"] < 1 || got["child-2"] != 1 {
		t.Fatalf("reports = %v", got)
	}
	reported := reportsByChild(t)["child-1"]
	if parents := unreviewedParents(t); len(parents) != 0 {
		t.Fatalf("a reported failed parked child stays unchecked: %v", parents)
	}
	exports.loaded()
	reconcileReports(t, backend, 2)
	if loaded := exports.loaded(); len(loaded) != 0 {
		t.Fatalf("settled children were loaded: %v", loaded)
	}
	if got := reportsByChild(t)["child-1"]; got != reported {
		t.Fatalf("child-1 reported %d times, then %d", reported, got)
	}
}

func TestReportReconcileTracksQueueChanges(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	backend, exports := parkedReportedChildren(t, "success", "failed", "pending")
	reconcileReports(t, backend, 2)
	exports.loaded()
	view := continuationTestView("parent-1", false)
	view.Snapshot.SubagentCompletions = core.NewSharedSnapshot([]core.SubagentCompletion{
		{RequestID: "ok", InputDelivery: json.RawMessage(`{"child_session_id":"success","created_at_ms":1,"status":"completed"}`)},
		{RequestID: "bad", InputDelivery: json.RawMessage(`{"child_session_id":"failed","created_at_ms":2,"status":"failed"}`)},
	})
	view.Snapshot.SubagentRequests = core.NewSharedSnapshot([]core.SubagentToolRequest{{RequestID: "wait", Action: core.SubagentToolActionSendInput{ChildSessionID: "pending"}}})
	backend.sessions = client.NewSessionControl(parkingViewControl{id: "parent-1", view: view})
	recordFinishedChildFixture(t, "pending", "task-2", "new answer", 12, 20, 15)
	reconcileReports(t, backend, 1)
	if got := exports.loaded(); !slices.Equal(got, []string{"failed", "pending"}) {
		t.Fatalf("loaded %v, want failed and pending", got)
	}
	if got := reportsByChild(t)["pending"]; got != 1 {
		t.Fatalf("pending child's reports = %d, want 1", got)
	}
	view.Snapshot.SubagentRequests = core.NewSharedSnapshot([]core.SubagentToolRequest{})
	view.Snapshot.SubagentCompletions = core.NewSharedSnapshot([]core.SubagentCompletion{})
	reconcileReports(t, backend, 1)
	if got := exports.loaded(); !slices.Contains(got, "pending") {
		t.Fatalf("loaded %v after clearing request, want pending", got)
	}
	if got := reportsByChild(t)["pending"]; got != 2 {
		t.Fatalf("pending child's reports after clearing = %d, want 2", got)
	}
}

func TestReportReconcileKeepsUntoldMailboxFailureUncheckedWhileQueueUnread(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	backend, _ := parkedReportedChildren(t, "child-1")
	reconcileReports(t, backend, 2)

	backend.sessions = client.NewSessionControl(parkingViewControl{id: "parent-1", view: client.ManagedSessionView{}})
	key := core.ParentMessageEventKey("lost-while-unread")
	encoded, err := json.Marshal(core.MailboxEvent{Key: key, Source: "parent", Wake: true, CreatedAtMs: 7, Body: core.MailboxEventBodyParentMessage{Text: "keep going"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.EnqueueMailboxEvent(key, "child-1", string(encoded), true, true); err != nil {
		t.Fatal(err)
	}
	if err := store.MarkMailboxEventFailed(key, "recipient unavailable"); err != nil {
		t.Fatal(err)
	}

	reconcileReports(t, backend, 1)
	if got := reportsByChild(t)["child-1"]; got != 1 {
		t.Fatalf("failure reported while parent queue unread: reports = %d", got)
	}
	if parents := unreviewedParents(t); !slices.Equal(parents, []string{"parent-1"}) {
		t.Fatalf("unchecked parents while queue unread = %v, want [parent-1]", parents)
	}

	view := continuationTestView("parent-1", false)
	view.Snapshot.SubagentCompletions = core.NewSharedSnapshot([]core.SubagentCompletion{
		{RequestID: "lost-while-unread", InputDelivery: json.RawMessage(`{"child_session_id":"child-1","created_at_ms":7,"status":"sent","via":"mailbox"}`)},
	})
	backend.sessions = client.NewSessionControl(parkingViewControl{id: "parent-1", view: view})
	reconcileReports(t, backend, 1)
	if got := reportsByChild(t)["child-1"]; got != 2 {
		t.Fatalf("reports after parent queue returned = %d, want 2", got)
	}
}

func TestReportReconcileRecordsCheckForQuietDurableQueuedMailboxMessage(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	backend, exports := parkedReportedChildren(t, "child-1")
	reconcileReports(t, backend, 2)

	key := core.ParentMessageEventKey("queued-durable")
	encoded, err := json.Marshal(core.MailboxEvent{Key: key, Source: "parent", Wake: false, CreatedAtMs: 8, Body: core.MailboxEventBodyParentMessage{Text: "later"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.EnqueueMailboxEvent(key, "child-1", string(encoded), false, false); err != nil {
		t.Fatal(err)
	}

	reconcileReports(t, backend, 1)
	if parents := unreviewedParents(t); len(parents) != 0 {
		t.Fatalf("durable queued message left parent unchecked: %v", parents)
	}
	exports.loaded()
	reconcileReports(t, backend, 1)
	if loaded := exports.loaded(); len(loaded) != 0 {
		t.Fatalf("child with unchanged durable queued message was reloaded: %v", loaded)
	}
}

type autoSuspendedReportExports struct{ *checkedChildrenExports }

func (e autoSuspendedReportExports) ChildParkSnapshot(id string) (core.SessionRecord, core.ChildLife, bool, bool) {
	record, life, closing, found := e.checkedChildrenExports.ChildParkSnapshot(id)
	if id == "child-1" {
		record.State, life = core.SessionStateStopped, core.ChildLifeAutoSuspended
	}
	return record, life, closing, found
}

// #3336: a queued wake must not hide the account action needed to run it.
func TestParentSeesAccountHoldOnlyForPendingWake(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	b, exports := parkedReportedChildren(t, "child-1")
	publish := func(held bool) {
		report := quotaReport("helper", core.HarnessKindCodex, 60, 55)
		if held {
			failure, page := "verification required", "https://example.org/verify"
			report.Windows, report.Error, report.AccountVerificationURL = nil, &failure, &page
		}
		reports := b.quotaReports.Lock()
		defer b.quotaReports.Unlock()
		(*reports)["helper"] = accounts.QuotaReportPublication{Report: &report}
	}
	queue := func(key string, wake bool) {
		event := core.MailboxEvent{Key: core.ParentMessageEventKey(key), Source: "parent", Wake: wake, CreatedAtMs: 8, Body: core.MailboxEventBodyParentMessage{Text: key}}
		data, err := json.Marshal(event)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.EnqueueMailboxEvent(event.Key, "child-1", string(data), wake, wake); err != nil {
			t.Fatal(err)
		}
	}
	check := func(want string, pending int) notificationChildSnapshot {
		t.Helper()
		inputs, children, err := b.notificationChildren(t.Context(), "parent-1", nil)
		if err != nil || len(children) != 1 || children[0].state != want || len(inputs.pending["child-1"]) != pending {
			t.Fatalf("want %s, got %+v, pending %v, %v", want, children, inputs.pending, err)
		}
		response := b.executeSubagentToolPrepared(t.Context(), "parent-1", core.SubagentToolRequest{RequestID: "list", Action: core.SubagentToolActionListAgents{}}, nil, nil, core.PeerEvidenceFromMailbox(false), nil)
		_, agents, _ := parseListing(t, response)
		if len(agents) != 1 {
			t.Fatalf("agents %v", agents)
		}
		if state, _ := agents[0].Get("state"); state != want {
			t.Fatalf("want %s, listing %v", want, agents)
		}
		child := children[0]
		if want == "failed" {
			reason, _ := b.accountRefusal("helper")
			detail, _ := agents[0].Get("error")
			_, promptable := agents[0].Get("promptable")
			if promptable || detail != reason.English() || child.output == nil || *child.output != detail || child.identity == nil || child.identity.Kind != core.SubagentFinishIdentityTerminal || !child.progress.memoryDependent {
				t.Fatalf("held child %+v, listing %v", child, agents)
			}
		}
		return child
	}
	publish(true)
	check("completed", 0)
	queue("quiet", false)
	check("running", 1)
	queue("wake", true)
	check("failed", 2)
	b.exports = autoSuspendedReportExports{exports}
	check("failed", 2)
	b.exports = exports
	exports.setChildState(core.SessionStateRunning)
	check("running", 2)
	exports.setChildState(core.SessionStateParked)
	publish(false)
	if child := check("running", 2); !child.progress.memoryDependent {
		t.Fatal("wake without hold still depends on account state")
	}
}

func TestReportReconcileChecksSuppressedParkedHostLoss(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	const id = "child-1"
	backend, exports := parkedReportedChildren(t, id)
	record := exports.records[id]
	if err := store.SaveSession(&record); err != nil {
		t.Fatal(err)
	}
	key := core.ParentMessageEventKey("lost")
	event := core.MailboxEvent{Key: key, Source: "parent", Wake: true, CreatedAtMs: 7, Body: core.MailboxEventBodyParentMessage{Text: "keep going"}}
	encoded, err := json.Marshal(event)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.EnqueueMailboxEvent(key, id, string(encoded), true, true); err != nil {
		t.Fatal(err)
	}
	state, ok, err := store.MarkParkedTargetMissingIfCurrent(id, "host lost", "2026-12-01T00:00:00Z", record.UpdatedAt)
	if err != nil || !ok || state != core.SessionStateLost {
		t.Fatalf("mark lost: %v %v %v", state, ok, err)
	}
	lost := record
	lost.State = state
	exports.records[id] = lost
	reconcileReports(t, backend, 1)
	if len(reportsByChild(t)) != 0 || len(unreviewedParents(t)) != 0 {
		t.Fatal("suppressed child was reported or still unchecked")
	}
	exports.loaded()
	reconcileReports(t, backend, 1)
	if got := exports.loaded(); len(got) != 0 {
		t.Fatalf("reloaded suppressed child %v", got)
	}
	if err := store.MarkMailboxEventFailed(key, "recipient unavailable"); err != nil {
		t.Fatal(err)
	}
	reconcileReports(t, backend, 2)
	if got := reportsByChild(t)[id]; got != 1 {
		t.Fatalf("want one failure notice, got %d", got)
	}
	exports.loaded()
	exports.records[id] = record
	if err := store.SaveSession(&record); err != nil {
		t.Fatal(err)
	}
	reconcileReports(t, backend, 1)
	if got := exports.loaded(); !slices.Equal(got, []string{id}) || reportsByChild(t)[id] != 2 {
		t.Fatalf("after recovery loaded %v reports %v", got, reportsByChild(t))
	}
}

type racingReviewExports struct {
	*checkedChildrenExports
	opened, closed bool
	parks          int
}

func (e *racingReviewExports) ChildReview(_ context.Context, stringID string) childReview {
	if stringID == "child-1" && !e.closed {
		if e.opened {
			return childReviewOpen
		}
		e.opened = true
	}
	return childReviewClosed
}
func (e *racingReviewExports) HoldChildSettlement(ctx context.Context, id string) (childReview, func()) {
	return e.ChildReview(ctx, id), func() {}
}

func (e *racingReviewExports) ParkSubagent(context.Context, string, uint64) (core.ParkOutcome, error) {
	e.parks++
	return core.ParkOutcomeParked, nil
}

func TestReviewStartsBeforeFinishEnqueue(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	backend, exports := parkedReportedChildren(t, "child-1", "child-2")
	race := &racingReviewExports{checkedChildrenExports: exports}
	backend.exports = race
	reconcile := func() {
		if err := backend.reconcileParentReports(t.Context(), "parent-1"); err != nil {
			t.Fatal(err)
		}
	}
	report, err := backend.reconcileChildReport(t.Context(), "parent-1", "child-1", 9)
	if _, ok := report.(childReportAwaiting); err != nil || !ok {
		t.Fatalf("review opened before enqueue: report=%T err=%v", report, err)
	}
	relation, err := store.LoadSubagent("child-1")
	if err != nil || relation == nil {
		t.Fatal(err)
	}
	if got := reportsByChild(t); got["child-1"] != 0 || got["child-2"] != 1 || relation.ReportedFinish != nil {
		t.Fatalf("during review reports=%v reported finish=%v", got, relation.ReportedFinish)
	}
	race.closed = true
	reconcile()
	reconcile()
	if got := reportsByChild(t); got["child-1"] != 1 || got["child-2"] != 1 {
		t.Fatal(got)
	}
}

func TestSettleChildRetriesReviewWithoutANewObservation(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	backend, exports := parkedReportedChildren(t, "child-1")
	race := &racingReviewExports{checkedChildrenExports: exports}
	backend.exports = race
	turn := finishedTurnOutcome("task-1")
	if err := store.MarkSubagentTurnNoticed("child-1", turn.CompletedOrdinal); err != nil {
		t.Fatal(err)
	}
	relation, err := store.LoadSubagent("child-1")
	if err != nil || relation == nil {
		t.Fatal(err)
	}
	settle := func() (childCompletion, error) {
		work, err := core.UpgradeActivityUnlessDraining("test child settlement")
		if err != nil {
			t.Fatal(err)
		}
		return settleChild(t.Context(), nil, backend, work, *relation, childSeen{}, turn, false)
	}
	// The first attempt loses the hold. The second sees the same open review at the early read.
	for range 2 {
		done, err := settle()
		requireCompletion[childCompletionRetryPark](t, done, err)
	}
	if got := reportsByChild(t); len(got) != 0 || race.parks != 0 {
		t.Fatalf("during review: reports=%v parks=%d", got, race.parks)
	}
	// The review ends without publishing another child observation.
	race.closed = true
	done, err := settle()
	requireCompletion[childCompletionSettled](t, done, err)
	if got := reportsByChild(t); got["child-1"] != 1 || race.parks != 1 {
		t.Fatalf("after review: reports=%v parks=%d", got, race.parks)
	}
}
