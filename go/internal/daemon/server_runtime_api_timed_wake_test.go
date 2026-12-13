package daemon

import (
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

func timedWakeFixture(t *testing.T, run func(*testing.T)) {
	t.Helper()
	const env = "MJ_TEST_TIMED_WAKE_PARITY"
	if os.Getenv(env) == "" {
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(apiTestsModule, t.Name())).Env(env, "1").IsolatedStore(t.TempDir()))
		return
	}
	synctest.Test(t, func(t *testing.T) {
		writer := store.InstallIsolatedTestWriter()
		defer func() {
			if err := writer.Shutdown(); err != nil {
				t.Errorf("shutdown writer: %v", err)
			}
		}()
		run(t)
	})
}
func sendMessageFixture(t *testing.T, backend *ApiBackend, id string, created int64, message string) core.SubagentToolResult {
	t.Helper()
	return backend.executeSubagentToolPrepared(t.Context(), "parent-1", core.SubagentToolRequest{RequestID: id, CreatedAtMs: created, Action: core.SubagentToolActionSendMessage{ChildSessionID: "child-1", Message: message}}, nil, nil, core.PeerEvidenceFromMailbox(false), nil)
}

// Hard-won: #1395: a wake slower than the 60 s attach window was reported as a failed delivery.
func TestAWakeThatIsReadyAfterTheAttachWindowDeliversTheMessageOnce(t *testing.T) {
	timedWakeFixture(t, func(t *testing.T) {
		storeParentAndChild(t, "child-1")
		exports := newParkingTestExports(core.SessionStateParked, nil, false)
		backend, delivered := parkedScriptedBackend(exports, "child-1")
		delivered.connectedAfter = time.Now().Add(61 * time.Second)
		answer := sendMessageFixture(t, backend, "slow-wake", core.EpochMillis(), "carry on")
		if answer.IsError {
			t.Fatal(answer.Message)
		}
		record, _ := exports.SessionRecord("child-1")
		if exports.unparks.Load() != 1 || record.State != core.SessionStateRunning || !reflect.DeepEqual(deliveredPromptFixture(delivered), []string{"carry on"}) {
			t.Fatalf("unparks = %d, state = %v", exports.unparks.Load(), record.State)
		}
	})
}

// Hard-won: #1445: the 30-minute window ran from creation, so an old queued request expired on pickup.
func TestARequestThatWaitedInTheQueueGetsItsFullWindowFromPickup(t *testing.T) {
	timedWakeFixture(t, func(t *testing.T) {
		storeParentAndChild(t, "child-1")
		exports := newParkingTestExports(core.SessionStateRunning, nil, false)
		backend, delivered := parkedScriptedBackend(exports, "child-1")
		created := core.EpochMillis() - 2*60*60*1000
		answer := sendMessageFixture(t, backend, "old-ready", created, "first")
		if answer.IsError {
			t.Fatal(answer.Message)
		}
		if got := deliveredPromptFixture(delivered); !reflect.DeepEqual(got, []string{"first"}) {
			t.Fatalf("prompts = %v", got)
		}
		backend, delivered = parkedScriptedBackend(exports, "child-1")
		delivered.connectedAfter = time.Now().Add(10 * time.Minute)
		answer = sendMessageFixture(t, backend, "old-slow", created, "second")
		if answer.IsError {
			t.Fatal(answer.Message)
		}
		if got := deliveredPromptFixture(delivered); !reflect.DeepEqual(got, []string{"second"}) {
			t.Fatalf("prompts = %v", got)
		}
	})
}

// Hard-won: #1381: an expired delivery to a busy child rewrote the child's state to failed.
func TestAnExpiredDeliveryLeavesABusyChildRunningAndIsReportedBesideItsRealState(t *testing.T) {
	timedWakeFixture(t, func(t *testing.T) {
		storeParentAndChild(t, "child-1")
		conversation := core.MaterializedSessionEmpty("child-1")
		conversation.AppliedEventOrdinal = 9
		conversation.AppliedEventDigest = fmt.Sprintf("%064x", 9)
		conversation.Execution = core.MaterializedExecutionStateRunning{StartedAtMs: 1}
		if err := store.SaveMaterializedSession(&conversation); err != nil {
			t.Fatal(err)
		}
		exports := newParkingTestExports(core.SessionStateRunning, nil, false)
		busy, delivered := parkedScriptedBackend(exports, "child-1")
		delivered.connectedAfter = time.Now().Add(3 * time.Hour)
		started := time.Now()
		expired := sendMessageFixture(t, busy, "follow-up", core.EpochMillis(), "also run X")
		elapsed := time.Since(started)
		// The disconnected-worker retry polls at most once per startPoll interval.
		if !expired.IsError || !strings.Contains(expired.Message, "within 30 minutes") || elapsed < 30*time.Minute || elapsed > 30*time.Minute+startPoll || len(deliveredPromptFixture(delivered)) != 0 {
			t.Fatalf("expired = %#v, elapsed = %s", expired, elapsed)
		}
		parent := continuationTestView("parent-1", false)
		parent.Snapshot.SubagentCompletions = core.NewSharedSnapshot([]core.SubagentCompletion{core.SubagentCompletionFrom(&expired)})
		backend := reportBackendForView(parent, exports)
		listing := backend.executeSubagentToolPrepared(t.Context(), "parent-1", core.SubagentToolRequest{RequestID: "observe", Action: core.SubagentToolActionListAgents{}}, nil, nil, core.PeerEvidenceFromMailbox(false), nil)
		if listing.IsError {
			t.Fatal(listing.Message)
		}
		var decoded map[string]any
		if err := json.Unmarshal([]byte(listing.Message), &decoded); err != nil {
			t.Fatal(err)
		}
		child := decoded["agents"].([]any)[0].(map[string]any)
		if child["state"] != "running" || child["message_deliveries"].([]any)[0].(map[string]any)["status"] != "failed" {
			t.Fatalf("child = %v", child)
		}
		for range 2 {
			if err := backend.reconcileParentReports(t.Context(), "parent-1"); err != nil {
				t.Fatal(err)
			}
		}
		events, err := store.PendingMailboxEvents(10)
		if err != nil || len(events) != 1 {
			t.Fatalf("events = %#v, %v", events, err)
		}
		var event core.MailboxEvent
		if err := json.Unmarshal([]byte(events[0].EventJSON), &event); err != nil {
			t.Fatal(err)
		}
		body, ok := event.Body.(core.MailboxEventBodySubagentFinished)
		if !ok || body.Report.State != "running" || body.Report.Finished {
			t.Fatalf("event = %#v", event)
		}
		rendered := core.RenderMailboxEvent(&event)
		if !strings.Contains(rendered, "State: running") || !strings.Contains(rendered, "Message follow-up failed: child was not ready for queued message within 30 minutes") {
			t.Fatalf("rendered = %s", rendered)
		}
		exports.setChildState(core.SessionStateError)
		// Real lifecycle transitions persist the session and invalidate its report check.
		record, _ := exports.SessionRecord("child-1")
		if err := store.SaveSession(&record); err != nil {
			t.Fatal(err)
		}
		if err := backend.reconcileParentReports(t.Context(), "parent-1"); err != nil {
			t.Fatal(err)
		}
		events, err = store.PendingMailboxEvents(10)
		if err != nil || len(events) != 2 {
			t.Fatalf("events = %#v, %v", events, err)
		}
		if err := json.Unmarshal([]byte(events[1].EventJSON), &event); err != nil {
			t.Fatal(err)
		}
		body, ok = event.Body.(core.MailboxEventBodySubagentFinished)
		if !ok || body.Report.State != "error" {
			t.Fatalf("event = %#v", event)
		}
		exports.setChildState(core.SessionStateStopped)
		if err := backend.reconcileParentReports(t.Context(), "parent-1"); err != nil {
			t.Fatal(err)
		}
		events, err = store.PendingMailboxEvents(10)
		if err != nil || len(events) != 2 {
			t.Fatalf("events = %#v, %v", events, err)
		}
		reconciled, err := backend.reconcileChildReport(t.Context(), "parent-1", "child-1", 1)
		if err != nil {
			t.Fatal(err)
		}
		notNews, ok := reconciled.(childReportNotNews)
		if !ok || notNews.value != "the child is stopping or stopped" {
			t.Fatalf("result = %#v", reconciled)
		}
		exports.setChildState(core.SessionStateRunning)
		record, _ = exports.SessionRecord("child-1")
		if !record.State.CanReceiveChildWork() {
			t.Fatal("child cannot receive work")
		}
		ready, delivered := parkedScriptedBackend(exports, "child-1")
		answer := sendMessageFixture(t, ready, "retry", core.EpochMillis(), "also run X")
		if answer.IsError {
			t.Fatal(answer.Message)
		}
		if got := deliveredPromptFixture(delivered); !reflect.DeepEqual(got, []string{"also run X"}) {
			t.Fatalf("prompts = %v", got)
		}
	})
}
