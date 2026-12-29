// Port of the tests in mj-store/src/database/delegation.rs.

package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// delegationIsolated re-runs test alone with its own store, as Rust's
// IsolatedTest does for the tests that install the process's writer. It
// reports whether this process is the isolated child.
func delegationIsolated(t *testing.T, marker, instance, test string) bool {
	t.Helper()
	if os.Getenv(marker) != "" {
		return true
	}
	targets.NewIsolatedTest(targets.TestName("database::delegation::tests", test)).
		Env(marker, "1").
		Env("MJ_INSTANCE", instance).
		IsolatedStore(t.TempDir()).
		Run(t)
	return false
}

func delegationMust(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func delegationDecode[T any](t *testing.T, text string) T {
	t.Helper()
	var value T
	delegationMust(t, json.Unmarshal([]byte(text), &value))
	return value
}

func TestRestartPreservesSelectedTurnAndResultUntilAcknowledged(t *testing.T) {
	if !delegationIsolated(t, "MJ_TEST_DURABLE_DELEGATION", "concurrency-sweep-delegation",
		"TestRestartPreservesSelectedTurnAndResultUntilAcknowledged") {
		return
	}
	writer := InstallIsolatedTestWriter()
	original := "original-turn"
	prepared := PreparedDelegation{
		Request: core.SubagentToolRequest{
			RequestID:   "request",
			CreatedAtMs: 1,
			Action:      core.SubagentToolActionSendInput{ChildSessionID: "child", Message: "continue"},
		},
		TurnTarget: &original,
	}
	_, err := PrepareDelegation("parent", prepared)
	delegationMust(t, err)
	_, err = DelegationDelivering("parent", "request")
	delegationMust(t, err)
	if pending, err := HasPendingMutatingDelegations("parent"); err != nil || !pending {
		t.Fatalf("pending = %v, %v", pending, err)
	}
	delegationMust(t, writer.Shutdown())
	writer = InstallIsolatedTestWriter()
	defer writer.Shutdown()
	replacement := prepared
	later := "later-turn"
	replacement.TurnTarget = &later
	restored, err := PrepareDelegation("parent", replacement)
	delegationMust(t, err)
	if restored.TurnTarget == nil || *restored.TurnTarget != "original-turn" {
		t.Fatalf("turn target = %v", restored.TurnTarget)
	}
	result := core.SubagentToolResult{
		RequestID:     "request",
		CompletedAtMs: 2,
		IsError:       false,
		Message:       "original result",
	}
	delegationMust(t, RecordDelegationResult("parent", result))
	if pending, err := HasPendingMutatingDelegations("parent"); err != nil || pending {
		t.Fatalf("pending after the result = %v, %v", pending, err)
	}
	loaded, stored, err := LoadDelegation("parent", "request")
	delegationMust(t, err)
	if loaded == nil || loaded.TurnTarget == nil || *loaded.TurnTarget != "original-turn" {
		t.Fatalf("loaded = %+v", loaded)
	}
	if stored == nil || stored.Result.Message != "original result" {
		t.Fatalf("stored = %+v", stored)
	}
	// Acknowledgement is the end of the record's life: a later replay of
	// the same request id is a new request, and the table does not grow.
	delegationMust(t, AcknowledgeDelegation("parent", "request"))
	if loaded, _, err := LoadDelegation("parent", "request"); err != nil || loaded != nil {
		t.Fatalf("after acknowledgement = %+v, %v", loaded, err)
	}

	// A row an older build left acknowledged is pruned at start.
	_, err = PrepareDelegation("parent", *loaded)
	delegationMust(t, err)
	_, err = submitDatabaseWrite("mark legacy acknowledged", func(connection *Connection) (struct{}, error) {
		_, err := connection.Exec("UPDATE delegation_effects SET phase='acknowledged'")
		return struct{}{}, err
	})
	delegationMust(t, err)
	delegationMust(t, PruneAcknowledgedDelegations())
	if loaded, _, err := LoadDelegation("parent", "request"); err != nil || loaded != nil {
		t.Fatalf("after pruning = %+v, %v", loaded, err)
	}
}

func TestLegacyRawDelegationResultsLoadWithoutReportMarkers(t *testing.T) {
	result := core.SubagentToolResult{
		RequestID:     "legacy",
		CompletedAtMs: 2,
		IsError:       false,
		Message:       "old result shape",
	}
	encoded, err := json.Marshal(&result)
	delegationMust(t, err)
	restored, err := decodeStoredResult(string(encoded))
	delegationMust(t, err)
	if restored.Result != result {
		t.Fatalf("result = %+v", restored.Result)
	}
	if len(restored.ReportedFinishes) != 0 {
		t.Fatalf("markers = %+v", restored.ReportedFinishes)
	}
}

func TestFinishedReportOutboxAndMarkerCommitOrRollBackTogether(t *testing.T) {
	if !delegationIsolated(t, "MJ_TEST_REPORT_OUTBOX_ATOMIC", "report-outbox-atomic",
		"TestFinishedReportOutboxAndMarkerCommitOrRollBackTogether") {
		return
	}
	writer := InstallIsolatedTestWriter()
	defer writer.Shutdown()
	parent := CheckpointTestSession("parent")
	delegationMust(t, SaveSession(&parent))
	child := CheckpointTestSession("child")
	relation := delegationDecode[core.SubagentRecord](t, `{
            "child_session_id":"child", "parent_session_id":"parent", "task_name":"audit", "profile_id":"profile",
            "working_directory":"", "initial_prompt":"audit", "request_key":"task", "created_at":"now"
        }`)
	delegationMust(t, SaveSubagentSession(&child, &relation))
	report := delegationDecode[core.SubagentFinishedReport](t, `{
            "child_session_id":"child", "task_name":"audit", "state":"completed", "finished":true,
            "unanswered_event_keys":["A","B"],
            "output":"the report", "report_dir":"/reports/child"
        }`)
	identity := delegationDecode[core.SubagentFinishIdentity](t, `{
            "kind":"terminal", "state":"completed", "detail":"the report", "last_completed_ordinal":9
        }`)
	execute := func(label, batch string) {
		t.Helper()
		_, err := submitDatabaseWrite(label, func(connection *Connection) (struct{}, error) {
			_, err := connection.Exec(batch)
			return struct{}{}, err
		})
		delegationMust(t, err)
	}
	reportedFinish := func() *core.SubagentFinishIdentity {
		t.Helper()
		loaded, err := LoadSubagent("child")
		delegationMust(t, err)
		if loaded == nil {
			t.Fatal("the child relation is missing")
		}
		return loaded.ReportedFinish
	}
	pending := func() []MailboxOutboxEntry {
		t.Helper()
		entries, err := PendingMailboxEvents(10)
		delegationMust(t, err)
		return entries
	}
	execute("inject report marker failure", "CREATE TEMP TRIGGER fail_report_marker BEFORE UPDATE ON subagent_sessions BEGIN SELECT RAISE(ABORT, 'report marker failed'); END;")
	if EnqueueSubagentReports("parent", []SubagentFinishReport{{Identity: identity, Report: report}}, nil) == nil {
		t.Fatal("the refused marker must fail the enqueue")
	}
	if len(pending()) != 0 {
		t.Fatal("a rolled back marker must not leave its report")
	}
	if reportedFinish() != nil {
		t.Fatal("a rolled back report must not move the marker")
	}
	execute("clear report marker failure", "DROP TRIGGER fail_report_marker;")
	delegationMust(t, EnqueueSubagentReports("parent", []SubagentFinishReport{{Identity: identity, Report: report}}, nil))
	delegationMust(t, EnqueueSubagentReports("parent", []SubagentFinishReport{{Identity: identity, Report: report}}, nil))
	if rows := pending(); len(rows) != 1 || !rows[0].Unpark {
		t.Fatalf("reports = %+v", rows)
	}
	if marker := reportedFinish(); marker == nil || !reflect.DeepEqual(*marker, identity) {
		t.Fatalf("marker = %+v", marker)
	}
	newer := delegationDecode[core.SubagentFinishIdentity](t, `{
            "kind":"terminal", "state":"completed", "detail":"new report", "last_completed_ordinal":10
        }`)
	newerReport := report
	newOutput := "new report"
	newerReport.Output = &newOutput
	newerReport.UnansweredEventKeys = []string{"A", "B", "C"}
	newerReport.MessageDeliveries = nil
	for _, key := range []string{"A", "B", "C"} {
		newerReport.MessageDeliveries = append(newerReport.MessageDeliveries,
			json.RawMessage(fmt.Sprintf(`{"event_key":%q,"status":"unanswered"}`, key)))
	}
	delegationMust(t, EnqueueSubagentReports("parent", []SubagentFinishReport{{Identity: newer, Report: newerReport}}, nil))
	stale := report
	parked := true
	stale.Parked = &parked
	delegationMust(t, EnqueueSubagentReports("parent", []SubagentFinishReport{{Identity: identity, Report: stale}}, nil))
	rows := pending()
	if len(rows) != 2 {
		t.Fatalf("reports = %d", len(rows))
	}
	var advised [][]string
	for _, row := range rows {
		var event core.MailboxEvent
		delegationMust(t, json.Unmarshal([]byte(row.EventJSON), &event))
		finished, ok := event.Body.(core.MailboxEventBodySubagentFinished)
		if !ok {
			t.Fatalf("wrong report %#v", event.Body)
		}
		if slices.Equal(finished.Report.UnansweredEventKeys, []string{"C"}) {
			if len(finished.Report.MessageDeliveries) != 1 {
				t.Fatalf("deliveries %s", finished.Report.MessageDeliveries)
			}
			var delivery map[string]any
			delegationMust(t, json.Unmarshal(finished.Report.MessageDeliveries[0], &delivery))
			if delivery["event_key"] != "C" {
				t.Fatalf("delivery %v", delivery)
			}
		}
		advised = append(advised, finished.Report.UnansweredEventKeys)
	}
	slices.SortFunc(advised, slices.Compare[[]string])
	if !reflect.DeepEqual(advised, [][]string{{"A", "B"}, {"C"}}) {
		t.Fatalf("advised %q", advised)
	}
	if marker := reportedFinish(); marker == nil || !reflect.DeepEqual(*marker, newer) {
		t.Fatalf("marker = %+v", marker)
	}
}

// A completion notice that was decided before a settlement commits and is
// written after it keeps the settlement's reported finish. The notice and the
// settlement are queued behind a held write, so the settlement commits after
// the notice was requested and before the notice's write runs: a notice
// writer that reads the record outside the serialized write, or does not
// read it at all, writes back a record without the reported finish (#1821).
func TestNoticeQueuedBehindASettlementKeepsTheReportedFinish(t *testing.T) {
	if !delegationIsolated(t, "MJ_TEST_NOTICE_AFTER_SETTLEMENT", "notice-after-settlement",
		"TestNoticeQueuedBehindASettlementKeepsTheReportedFinish") {
		return
	}
	writer := InstallIsolatedTestWriter()
	defer writer.Shutdown()
	parent := CheckpointTestSession("parent")
	delegationMust(t, SaveSession(&parent))
	child := CheckpointTestSession("child")
	relation := delegationDecode[core.SubagentRecord](t, `{
            "child_session_id":"child", "parent_session_id":"parent", "task_name":"audit", "profile_id":"profile",
            "working_directory":"", "initial_prompt":"audit", "request_key":"task", "created_at":"now"
        }`)
	delegationMust(t, SaveSubagentSession(&child, &relation))
	report := delegationDecode[core.SubagentFinishedReport](t, `{
            "child_session_id":"child", "task_name":"audit", "state":"completed", "finished":true,
            "output":"the report", "report_dir":"/reports/child"
        }`)
	identity := delegationDecode[core.SubagentFinishIdentity](t, `{
            "kind":"turn", "start_position":1, "completed_ordinal":1, "state":"completed"
        }`)
	entered, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	releaseWriter := func() { releaseOnce.Do(func() { close(release) }) }
	defer releaseWriter()
	// queued waits until the writer's queue holds writes jobs, and fails at
	// once when a submission returns before it reached the queue.
	queued := func(writes int, submissions ...chan error) {
		t.Helper()
		for len(writer.Writer().sender) < writes {
			for _, submission := range submissions {
				select {
				case err := <-submission:
					releaseWriter()
					t.Fatalf("a write returned before it was queued: %v", err)
				default:
				}
			}
			time.Sleep(time.Millisecond)
		}
	}
	held := make(chan error, 1)
	go func() {
		_, err := submitDatabaseWrite("hold the writer", func(*Connection) (struct{}, error) {
			close(entered)
			<-release
			return struct{}{}, nil
		})
		held <- err
	}()
	select {
	case <-entered:
	case err := <-held:
		t.Fatalf("the held write did not run: %v", err)
	}
	settled := make(chan error, 1)
	go func() {
		settled <- EnqueueSubagentReports("parent", []SubagentFinishReport{{Identity: identity, Report: report}}, nil)
	}()
	queued(1, settled)
	noticed := make(chan error, 1)
	go func() { noticed <- MarkSubagentTurnNoticed("child", 1) }()
	queued(2, settled, noticed)
	releaseWriter()
	delegationMust(t, <-held)
	delegationMust(t, <-settled)
	delegationMust(t, <-noticed)
	loaded, err := LoadSubagent("child")
	delegationMust(t, err)
	if loaded == nil {
		t.Fatal("the child relation is missing")
	}
	if loaded.NoticedTurn == nil || *loaded.NoticedTurn != 1 {
		t.Fatalf("noticed turn = %v", loaded.NoticedTurn)
	}
	if loaded.ReportedFinish == nil || !reflect.DeepEqual(*loaded.ReportedFinish, identity) {
		t.Fatalf("the notice overwrote the settlement's reported finish: %+v", loaded.ReportedFinish)
	}
}

// Hard-won: #1924: a child's cumulative delivery list repeated a failure the
// parent had already read in every later finish report.
func TestFinishReportLeavesOutOnlyFailuresAnAcceptedRowTold(t *testing.T) {
	if !delegationIsolated(t, "MJ_TEST_TOLD_FAILED_DELIVERIES", "told-failed-deliveries",
		"TestFinishReportLeavesOutOnlyFailuresAnAcceptedRowTold") {
		return
	}
	writer := InstallIsolatedTestWriter()
	defer func() { delegationMust(t, writer.Shutdown()) }()
	parent := CheckpointTestSession("parent")
	delegationMust(t, SaveSession(&parent))
	child := CheckpointTestSession("child")
	relation := delegationDecode[core.SubagentRecord](t, `{
            "child_session_id":"child", "parent_session_id":"parent", "task_name":"audit", "profile_id":"profile",
            "working_directory":"", "initial_prompt":"audit", "request_key":"task", "created_at":"now"
        }`)
	delegationMust(t, SaveSubagentSession(&child, &relation))
	report := func(output string, deliveries ...string) core.SubagentFinishedReport {
		value := delegationDecode[core.SubagentFinishedReport](t, fmt.Sprintf(
			`{"child_session_id":"child", "task_name":"audit", "state":"completed", "finished":true, "output":%q, "report_dir":"/reports/child"}`, output))
		for _, delivery := range deliveries {
			value.MessageDeliveries = append(value.MessageDeliveries, json.RawMessage(delivery))
		}
		return value
	}
	failedA := `{"request_id":"req-a","status":"failed","error":"You've hit your weekly limit"}`
	failedB := `{"request_id":"req-b","status":"failed","error":"worker unavailable"}`
	failedC := `{"request_id":"req-c","status":"failed","error":"child was not ready"}`
	acked := `{"request_id":"req-ok","status":"acknowledged"}`
	ordinal := uint64(0)
	finishes := 0
	// finish enqueues a finish report listing deliveries, with notices
	// beside it, and returns its key and the deliveries it kept.
	finish := func(notices []FailedDeliveryNotice, deliveries ...string) (string, []string) {
		t.Helper()
		finishes++
		identity := delegationDecode[core.SubagentFinishIdentity](t, fmt.Sprintf(
			`{"kind":"terminal", "state":"completed", "detail":"report %d", "last_completed_ordinal":%d}`, finishes, finishes))
		delegationMust(t, EnqueueSubagentReports("parent",
			[]SubagentFinishReport{{Identity: identity, Report: report(fmt.Sprintf("report %d", finishes), deliveries...)}}, notices))
		key := SubagentReportKey("parent", "child", &identity)
		stored, err := submitDatabaseWrite("read finish report", func(connection *Connection) (string, error) {
			var storedText string
			err := connection.QueryRow("SELECT event_json FROM mailbox_outbox WHERE event_key=?1", key).Scan(&storedText)
			return storedText, err
		})
		delegationMust(t, err)
		finished, ok := delegationDecode[core.MailboxEvent](t, stored).Body.(core.MailboxEventBodySubagentFinished)
		if !ok || finished.Report == nil {
			t.Fatalf("finish %d stored no report", finishes)
		}
		var kept []string
		for _, delivery := range finished.Report.MessageDeliveries {
			var fields struct {
				RequestID string `json:"request_id"`
				Status    string `json:"status"`
			}
			delegationMust(t, json.Unmarshal(delivery, &fields))
			kept = append(kept, fields.RequestID+" "+fields.Status)
		}
		return key, kept
	}
	accept := func(key string) {
		t.Helper()
		ordinal++
		command := core.MailboxCommandID(key)
		begun, err := BeginMailboxAttempt(key, command, "test-attempt")
		delegationMust(t, err)
		if !begun {
			t.Fatalf("the attempt to deliver %s was not begun", key)
		}
		delegationMust(t, MarkMailboxEventAcceptedForAttempt(key, command, ordinal, "test-attempt"))
	}
	exec := func(query string, args ...any) {
		t.Helper()
		_, err := submitDatabaseWrite("edit a telling row", func(connection *Connection) (struct{}, error) {
			_, err := connection.Exec(query, args...)
			return struct{}{}, err
		})
		delegationMust(t, err)
	}
	expect := func(got []string, want ...string) {
		t.Helper()
		if !slices.Equal(got, want) {
			t.Fatalf("report %d kept %q, want %q", finishes, got, want)
		}
	}

	// Nothing has told req-a yet; then the first report, still pending,
	// tells nothing either, and req-b is new.
	first, kept := finish(nil, failedA, acked)
	expect(kept, "req-a failed", "req-ok acknowledged")
	second, kept := finish(nil, failedA, failedB, acked)
	expect(kept, "req-a failed", "req-b failed", "req-ok acknowledged")

	// The notice enqueued beside a report is pending, so the report
	// repeats its failure.
	notice, err := failedDeliveryKey("parent", "child", "req-c")
	delegationMust(t, err)
	_, kept = finish([]FailedDeliveryNotice{{RequestID: "req-c", Report: report("", failedC)}}, failedC, acked)
	expect(kept, "req-c failed", "req-ok acknowledged")

	// Accepted rows told: the first report told req-a, the notice req-c.
	accept(first)
	accept(notice)
	_, kept = finish(nil, failedA, failedB, failedC, acked)
	expect(kept, "req-b failed", "req-ok acknowledged")

	// A failed or discarded row told nothing.
	exec("UPDATE mailbox_outbox SET failure='the parent was destroyed' WHERE event_key=?1", first)
	exec(`INSERT INTO mailbox_delivery_state(session_id, event_key, updated_at_ms, discarded_reason) VALUES ('parent', ?1, 1, ?2)
         ON CONFLICT(session_id, event_key) DO UPDATE SET discarded_reason=excluded.discarded_reason`, notice, MailboxClearedReason)
	_, kept = finish(nil, failedA, failedC, acked)
	expect(kept, "req-a failed", "req-c failed", "req-ok acknowledged")

	// An accepted row whose acceptance is uncertain told nothing either,
	// until the uncertainty settles.
	accept(second)
	exec(`INSERT INTO mailbox_delivery_attempts(event_key, attempt_id, command_id, uncertain_reason) VALUES (?1, 'retry', 'retry', 'reply lost')
         ON CONFLICT(event_key) DO UPDATE SET uncertain_reason=excluded.uncertain_reason`, second)
	_, kept = finish(nil, failedB, acked)
	expect(kept, "req-b failed", "req-ok acknowledged")
	exec("UPDATE mailbox_delivery_attempts SET uncertain_reason=NULL WHERE event_key=?1", second)
	_, kept = finish(nil, failedA, failedB, acked)
	expect(kept, "req-ok acknowledged")
}

// Hard-won: #1725: a failed or /clear-discarded finish report never
// reached the parent, so it must not suppress resend advice on a later
// finish.
func TestUnansweredKeysIgnoreFailedAndClearDiscardedFinishReports(t *testing.T) {
	if !delegationIsolated(t, "MJ_TEST_UNANSWERED_KEYS_REPORT_STATE", "unanswered-report-state",
		"TestUnansweredKeysIgnoreFailedAndClearDiscardedFinishReports") {
		return
	}
	writer := InstallIsolatedTestWriter()
	defer writer.Shutdown()
	parent := CheckpointTestSession("parent")
	delegationMust(t, SaveSession(&parent))
	children := []string{"queued", "delivered", "failed", "discarded"}
	for _, child := range children {
		relation := delegationDecode[core.SubagentRecord](t, fmt.Sprintf(`{
            "child_session_id":%q, "parent_session_id":"parent", "task_name":"audit",
            "profile_id":"profile", "working_directory":"", "initial_prompt":"audit",
            "request_key":%q, "created_at":"now"
        }`, child, "task-"+child))
		session := CheckpointTestSession(child)
		delegationMust(t, SaveSubagentSession(&session, &relation))
	}
	seedIdentity := func(ordinal uint64) core.SubagentFinishIdentity {
		return delegationDecode[core.SubagentFinishIdentity](t, fmt.Sprintf(
			`{"kind":"terminal", "state":"completed", "detail":"prior report", "last_completed_ordinal":%d}`, ordinal))
	}
	report := func(child string, keys []string, deliveries bool) core.SubagentFinishedReport {
		value := map[string]any{
			"child_session_id": child, "task_name": "audit", "state": "completed",
			"finished": true, "unanswered_event_keys": keys,
			"output": "report", "report_dir": "/reports/child",
		}
		if deliveries {
			var list []any
			for _, key := range keys {
				list = append(list, map[string]any{"event_key": key, "status": "unanswered", "message": "queued"})
			}
			value["message_deliveries"] = list
		}
		encoded, err := json.Marshal(value)
		delegationMust(t, err)
		return delegationDecode[core.SubagentFinishedReport](t, string(encoded))
	}
	event := func(key string, report core.SubagentFinishedReport) string {
		encoded, err := json.Marshal(core.MailboxEvent{
			Key:         key,
			Source:      "mjolnir",
			Wake:        true,
			CreatedAtMs: 1,
			Body:        core.MailboxEventBodySubagentFinished{Report: &report},
		})
		delegationMust(t, err)
		return string(encoded)
	}
	text := func(value string) *string { return &value }
	ordinal := func(value uint64) *uint64 { return &value }
	type seed struct {
		child           string
		acceptedAt      *string
		acceptedOrdinal *uint64
		failure         *string
		state           bool
		discarded       bool
	}
	seeds := []seed{
		{child: "queued"},
		{child: "delivered", acceptedAt: text("2026-08-12T00:00:01Z"), acceptedOrdinal: ordinal(1), state: true},
		{child: "failed", acceptedAt: text("2026-08-12T00:00:02Z"), failure: text(MailboxClearedReason)},
		{child: "discarded", acceptedAt: text("2026-08-12T00:00:03Z"), acceptedOrdinal: ordinal(1), state: true, discarded: true},
	}
	_, err := submitDatabaseWrite("seed finish reports", func(connection *Connection) (struct{}, error) {
		for _, seed := range seeds {
			identity := seedIdentity(1)
			key := SubagentReportKey("parent", seed.child, &identity)
			if _, err := connection.Exec(`INSERT INTO mailbox_outbox(event_key,target_session_id,event_json,wake,unpark,created_at,accepted_at,accepted_ordinal,failure)
                     VALUES (?1,'parent',?2,1,0,'2026-08-12T00:00:00Z',?3,?4,?5)`,
				key, event(key, report(seed.child, []string{"A", "B"}, false)), seed.acceptedAt, seed.acceptedOrdinal, seed.failure); err != nil {
				return struct{}{}, err
			}
			if seed.state {
				var discarded *string
				if seed.discarded {
					discarded = text(MailboxClearedReason)
				}
				if _, err := connection.Exec(`INSERT INTO mailbox_delivery_state(session_id,event_key,accepted_ordinal,updated_at_ms,discarded_reason)
                         VALUES ('parent',?1,?2,1,?3)`, key, seed.acceptedOrdinal, discarded); err != nil {
					return struct{}{}, err
				}
			}
		}
		return struct{}{}, nil
	})
	delegationMust(t, err)
	type advice struct {
		keys       []string
		deliveries [][2]string
	}
	advised := map[string]advice{}
	for _, child := range children {
		identity := seedIdentity(2)
		delegationMust(t, EnqueueSubagentReports("parent",
			[]SubagentFinishReport{{Identity: identity, Report: report(child, []string{"A", "B", "C"}, true)}}, nil))
		key := SubagentReportKey("parent", child, &identity)
		stored, err := submitDatabaseWrite("read advised report", func(connection *Connection) (string, error) {
			var stored string
			err := connection.QueryRow("SELECT event_json FROM mailbox_outbox WHERE event_key=?1", key).Scan(&stored)
			return stored, err
		})
		delegationMust(t, err)
		event := delegationDecode[core.MailboxEvent](t, stored)
		finished, ok := event.Body.(core.MailboxEventBodySubagentFinished)
		if !ok {
			t.Fatal("wrong report")
		}
		var deliveries [][2]string
		for _, delivery := range finished.Report.MessageDeliveries {
			var fields struct {
				EventKey string `json:"event_key"`
				Status   string `json:"status"`
			}
			delegationMust(t, json.Unmarshal(delivery, &fields))
			deliveries = append(deliveries, [2]string{fields.EventKey, fields.Status})
		}
		advised[child] = advice{keys: finished.Report.UnansweredEventKeys, deliveries: deliveries}
	}
	if !slices.Equal(advised["queued"].keys, []string{"C"}) {
		t.Fatalf("a queued report was already advised: %v", advised["queued"].keys)
	}
	if !slices.Equal(advised["queued"].deliveries, [][2]string{{"C", "unanswered"}}) {
		t.Fatalf("%v", advised["queued"].deliveries)
	}
	if !slices.Equal(advised["delivered"].keys, []string{"C"}) {
		t.Fatalf("a delivered report was already advised: %v", advised["delivered"].keys)
	}
	if !slices.Equal(advised["failed"].keys, []string{"A", "B", "C"}) {
		t.Fatalf("a report that failed before acceptance never advised the parent: %v", advised["failed"].keys)
	}
	if !slices.Equal(advised["discarded"].keys, []string{"A", "B", "C"}) {
		t.Fatalf("a report discarded by /clear after acceptance never advised the parent: %v", advised["discarded"].keys)
	}
	if !slices.Equal(advised["discarded"].deliveries, [][2]string{{"A", "unanswered"}, {"B", "unanswered"}, {"C", "unanswered"}}) {
		t.Fatalf("%v", advised["discarded"].deliveries)
	}
	// A NULL item makes a history scan fail when scanned into a string.
	// Only a finish with keys or unanswered deliveries should consult it.
	_, err = submitDatabaseWrite("seed unreadable advice", func(c *Connection) (struct{}, error) {
		_, err := c.Exec(`INSERT INTO mailbox_outbox(event_key,target_session_id,event_json,wake,unpark,created_at) VALUES('subagent-finished-bad','parent','{"body":{"report":{"child_session_id":"queued","unanswered_event_keys":[null]}}}',1,0,'now')`)
		return struct{}{}, err
	})
	delegationMust(t, err)
	enqueue := func(n uint64, r core.SubagentFinishedReport) error {
		return EnqueueSubagentReports("parent", []SubagentFinishReport{{Identity: seedIdentity(n), Report: r}}, nil)
	}
	delegationMust(t, enqueue(3, report("queued", nil, false)))
	delegationMust(t, enqueue(1, report("queued", []string{"A"}, false)))
	if err := enqueue(4, report("queued", []string{"A"}, false)); err == nil {
		t.Fatal("keys alone must check earlier advice")
	}
	deliveryOnly := report("queued", []string{"A"}, true)
	deliveryOnly.UnansweredEventKeys = nil
	if err := enqueue(4, deliveryOnly); err == nil {
		t.Fatal("unanswered deliveries alone must check earlier advice")
	}

}

// Hard-won: #1302: an undelivered old wait owned reports that reconciliation skipped.
func TestRetiringLegacyWaitTransfersReportsAtomically(t *testing.T) {
	if !delegationIsolated(t, "MJ_TEST_LEGACY_WAIT_TRANSFER", "legacy-wait-transfer",
		"TestRetiringLegacyWaitTransfersReportsAtomically") {
		return
	}
	writer := InstallIsolatedTestWriter()
	defer writer.Shutdown()
	parent := CheckpointTestSession("parent")
	delegationMust(t, SaveSession(&parent))
	identityJSON := `{"kind":"terminal", "state":"completed", "detail":"retained report", "last_completed_ordinal":9}`
	identity := delegationDecode[core.SubagentFinishIdentity](t, identityJSON)
	relation := delegationDecode[core.SubagentRecord](t, fmt.Sprintf(`{
            "child_session_id":"child", "parent_session_id":"parent", "task_name":"audit", "profile_id":"profile",
            "working_directory":"", "initial_prompt":"audit", "request_key":"task", "created_at":"now",
            "reported_finish": %s
        }`, identityJSON))
	child := CheckpointTestSession("child")
	delegationMust(t, SaveSubagentSession(&child, &relation))
	prepared := delegationDecode[PreparedDelegation](t, `{
            "request":{"request_id":"old-wait", "created_at_ms":1, "action":{"action":"wait_agents"}}, "turn_target":null
        }`)
	_, err := PrepareDelegation("parent", prepared)
	delegationMust(t, err)
	report := `{"child_session_id":"child","state":"completed","finished":true,"output":"retained report","report_dir":"/reports/child"}`
	message, err := json.Marshal(fmt.Sprintf(`{"agents":[%s]}`, report))
	delegationMust(t, err)
	encodedIdentity, err := json.Marshal(&identity)
	delegationMust(t, err)
	stored := fmt.Sprintf(`{"result":{"request_id":"old-wait","completed_at_ms":2,"is_error":false,"message":%s},"reported_finishes":[["child",%s]]}`,
		message, encodedIdentity)
	_, err = submitDatabaseWrite("seed old result", func(connection *Connection) (struct{}, error) {
		if _, err := connection.Exec("UPDATE delegation_effects SET result_json=?1, phase='result'", stored); err != nil {
			return struct{}{}, err
		}
		_, err := connection.Exec("CREATE TEMP TRIGGER reject_retirement BEFORE UPDATE OF result_json ON delegation_effects BEGIN SELECT RAISE(ABORT, 'retirement failed'); END;")
		return struct{}{}, err
	})
	delegationMust(t, err)
	if _, err := RetireLegacyWait("parent", "old-wait"); err == nil {
		t.Fatal("the refused replacement must fail the retirement")
	}
	if entries, err := PendingMailboxEvents(10); err != nil || len(entries) != 0 {
		t.Fatalf("reports after a failed retirement = %d, %v", len(entries), err)
	}
	if loaded, _, err := LoadDelegation("parent", "old-wait"); err != nil || loaded == nil {
		t.Fatalf("the wait record must survive a failed retirement: %v", err)
	}
	_, err = submitDatabaseWrite("allow retirement", func(connection *Connection) (struct{}, error) {
		_, err := connection.Exec("DROP TRIGGER reject_retirement")
		return struct{}{}, err
	})
	delegationMust(t, err)
	replaced, err := RetireLegacyWait("parent", "old-wait")
	delegationMust(t, err)
	if replaced == nil {
		t.Fatal("the legacy wait must be retired")
	}
	retiredMail, err := PendingMailboxEvents(10)
	delegationMust(t, err)
	if len(retiredMail) == 0 || slices.ContainsFunc(retiredMail, func(entry MailboxOutboxEntry) bool { return !entry.Unpark }) {
		t.Fatalf("retired reports cannot start a parked parent: %+v", retiredMail)
	}
	again, err := RetireLegacyWait("parent", "old-wait")
	delegationMust(t, err)
	if again == nil || !reflect.DeepEqual(*again, *replaced) {
		t.Fatalf("a second retirement = %+v", again)
	}
	_, loadedResult, err := LoadDelegation("parent", "old-wait")
	delegationMust(t, err)
	if loadedResult == nil || !reflect.DeepEqual(*loadedResult, *replaced) {
		t.Fatalf("stored result = %+v", loadedResult)
	}
	var answer map[string]any
	delegationMust(t, json.Unmarshal([]byte(replaced.Result.Message), &answer))
	if answer["status"] != "reports_arrive_as_messages" {
		t.Fatalf("answer = %v", answer)
	}
	delegationMust(t, AcknowledgeDelegation("parent", "old-wait"))
	if retired, err := RetireLegacyWait("parent", "old-wait"); err != nil || retired != nil {
		t.Fatalf("retiring an acknowledged wait = %+v, %v", retired, err)
	}
	if loaded, _, err := LoadDelegation("parent", "old-wait"); err != nil || loaded != nil {
		t.Fatalf("after acknowledgement = %+v, %v", loaded, err)
	}
	rows, err := PendingMailboxEvents(10)
	delegationMust(t, err)
	if len(rows) != 1 {
		t.Fatalf("reports = %d", len(rows))
	}
	event := delegationDecode[core.MailboxEvent](t, rows[0].EventJSON)
	key := SubagentReportKey("parent", "child", &identity)
	if event.Key != key {
		t.Fatalf("event key = %s, want %s", event.Key, key)
	}
	body, ok := event.Body.(core.MailboxEventBodySubagentFinished)
	if !ok || body.Report == nil {
		t.Fatalf("expected child report: %+v", event.Body)
	}
	if body.Report.TaskName != "audit" {
		t.Fatalf("task name = %q", body.Report.TaskName)
	}
	if body.Report.Output == nil || *body.Report.Output != "retained report" {
		t.Fatalf("output = %v", body.Report.Output)
	}
	loaded, err := LoadSubagent("child")
	delegationMust(t, err)
	if loaded == nil || loaded.ReportedFinish == nil || !reflect.DeepEqual(*loaded.ReportedFinish, identity) {
		t.Fatalf("marker = %+v", loaded)
	}
}

// Hard-won: #1302: blocked targets filled every global outbox batch.
func TestPendingMailboxBatchesDoNotStarveOtherTargets(t *testing.T) {
	if !delegationIsolated(t, "MJ_TEST_OUTBOX_TARGET_BATCH", "outbox-target-batch",
		"TestPendingMailboxBatchesDoNotStarveOtherTargets") {
		return
	}
	writer := InstallIsolatedTestWriter()
	defer writer.Shutdown()
	for _, target := range []string{"blocked", "ready"} {
		record := CheckpointTestSession(target)
		delegationMust(t, SaveSession(&record))
	}
	_, err := submitDatabaseWrite("seed blocked backlog", func(connection *Connection) (struct{}, error) {
		enqueue := func(key, target, text string, createdAtMs uint64) error {
			event := core.MailboxEvent{
				Key:         key,
				Source:      "test",
				Wake:        true,
				CreatedAtMs: createdAtMs,
				Body:        core.MailboxEventBodyPlainText{Text: text},
			}
			encoded, err := json.Marshal(&event)
			if err != nil {
				return err
			}
			_, err = EnqueueMailboxEventWith(connection, key, target, string(encoded), true, false)
			return err
		}
		for n := range uint64(600) {
			if err := enqueue(fmt.Sprintf("blocked-%04d", n), "blocked", fmt.Sprint(n), n); err != nil {
				return struct{}{}, err
			}
		}
		return struct{}{}, enqueue("ready", "ready", "ready", 601)
	})
	delegationMust(t, err)
	entries, err := PendingMailboxEvents(256)
	delegationMust(t, err)
	if entries[len(entries)-1].EventKey != "ready" {
		t.Fatalf("last entry = %s", entries[len(entries)-1].EventKey)
	}
	var blocked []MailboxOutboxEntry
	for _, entry := range entries {
		if entry.TargetSessionID == "blocked" {
			blocked = append(blocked, entry)
		}
	}
	if len(blocked) != 256 {
		t.Fatalf("blocked batch = %d", len(blocked))
	}
	if !slices.IsSortedFunc(blocked, func(a, b MailboxOutboxEntry) int {
		switch {
		case a.EventKey < b.EventKey:
			return -1
		case a.EventKey > b.EventKey:
			return 1
		}
		return 0
	}) {
		t.Fatal("the blocked batch is in key order")
	}
	for i := 1; i < len(blocked); i++ {
		if blocked[i-1].EventKey >= blocked[i].EventKey {
			t.Fatal("blocked keys repeat")
		}
	}
	// Selection never drops blocked rows, and a later sweep sees the same
	// ordered batch.
	again, err := PendingMailboxEvents(256)
	delegationMust(t, err)
	if !reflect.DeepEqual(entries, again) {
		t.Fatal("a later sweep must see the same batch")
	}
	all, err := PendingMailboxEvents(1000)
	delegationMust(t, err)
	if len(all) != 601 {
		t.Fatalf("all = %d", len(all))
	}
}

func TestSubagentRegistrationReplaysBeforeWorkerCap(t *testing.T) {
	if !delegationIsolated(t, "MJ_TEST_REGISTRATION_REPLAY", "registration-replay", t.Name()) {
		return
	}
	writer := InstallIsolatedTestWriter()
	defer writer.Shutdown()
	parent := session("parent", "project")
	parent.State = core.SessionStateRunning
	delegationMust(t, SaveSession(&parent))
	register := func(id, key string) (core.SubagentRecord, bool, error) {
		child := session(id, "project")
		child.State = core.SessionStateRunning
		relation := testSubagent(parent.ID, id)
		relation.RequestKey = key
		limit := 1
		return RegisterSubagentWithStartupAdmitted(&child, &relation, nil, nil, nil, false, &limit, "")
	}
	first, created, err := register("first", "request")
	delegationMust(t, err)
	if !created || first.ChildSessionID != "first" {
		t.Fatalf("first registration = %+v, created=%v", first, created)
	}
	replay, created, err := register("retry", "request")
	delegationMust(t, err)
	if created || !reflect.DeepEqual(first, replay) {
		t.Fatalf("replay = %+v, created=%v, want %+v", replay, created, first)
	}
	committed, err := WriterCommittedState()
	delegationMust(t, err)
	if committed.State.Sessions.GetShared("retry") != nil {
		t.Fatal("replay inserted a second session")
	}
	_, _, err = register("other", "fresh")
	var full SlotsFullRefusal
	if !errors.As(err, &full) || len(full.Live) != 1 || full.Live[0].ChildSessionID != first.ChildSessionID {
		t.Fatalf("fresh request should be refused because first occupies the only slot, got %v", err)
	}
}
