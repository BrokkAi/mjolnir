// Port of the tests in mj-store/src/database/delegation.rs.

package store

import (
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"slices"
	"testing"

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
		Run()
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
	delegationMust(t, DelegationDelivering("parent", "request"))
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
	if len(pending()) != 1 {
		t.Fatalf("reports = %d", len(pending()))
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

func TestFinishReportDropsAlreadyToldFailedDeliveries(t *testing.T) {
	if !delegationIsolated(t, "MJ_TEST_TOLD_FAILED_DELIVERIES", "told-failed-deliveries",
		"TestFinishReportDropsAlreadyToldFailedDeliveries") {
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
	identity := func(ordinal int, detail string) core.SubagentFinishIdentity {
		return delegationDecode[core.SubagentFinishIdentity](t, fmt.Sprintf(
			`{"kind":"terminal", "state":"completed", "detail":%q, "last_completed_ordinal":%d}`, detail, ordinal))
	}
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
	acked1 := `{"request_id":"req-ok-1","status":"acknowledged"}`
	acked2 := `{"request_id":"req-ok-2","status":"acknowledged"}`
	accept := func(key string, ordinal uint64) {
		t.Helper()
		command := core.MailboxCommandID(key)
		begun, err := BeginMailboxAttempt(key, command, "test-attempt")
		delegationMust(t, err)
		if !begun {
			t.Fatalf("the attempt to deliver %s was not begun", key)
		}
		delegationMust(t, MarkMailboxEventAcceptedForAttempt(key, command, ordinal, "test-attempt"))
	}
	first := identity(9, "first report")
	delegationMust(t, EnqueueSubagentReports("parent",
		[]SubagentFinishReport{{Identity: first, Report: report("first report", failedA, acked1)}}, nil))
	second := identity(10, "second report")
	delegationMust(t, EnqueueSubagentReports("parent",
		[]SubagentFinishReport{{Identity: second, Report: report("second report", failedA, failedB, acked1, acked2)}}, nil))
	deliveriesOf := func(finish core.SubagentFinishIdentity) [][2]string {
		t.Helper()
		key := SubagentReportKey("parent", "child", &finish)
		stored, err := submitDatabaseWrite("read finish report", func(connection *Connection) (string, error) {
			var storedText string
			err := connection.QueryRow("SELECT event_json FROM mailbox_outbox WHERE event_key=?1", key).Scan(&storedText)
			return storedText, err
		})
		delegationMust(t, err)
		event := delegationDecode[core.MailboxEvent](t, stored)
		finished, ok := event.Body.(core.MailboxEventBodySubagentFinished)
		if !ok || finished.Report == nil {
			t.Fatalf("wrong report %#v", event.Body)
		}
		var deliveries [][2]string
		for _, delivery := range finished.Report.MessageDeliveries {
			var fields struct {
				RequestID string `json:"request_id"`
				Status    string `json:"status"`
			}
			delegationMust(t, json.Unmarshal(delivery, &fields))
			deliveries = append(deliveries, [2]string{fields.RequestID, fields.Status})
		}
		return deliveries
	}
	firstKey := SubagentReportKey("parent", "child", &first)
	if got := deliveriesOf(first); !slices.Equal(got, [][2]string{{"req-a", "failed"}, {"req-ok-1", "acknowledged"}}) {
		t.Fatalf("first report deliveries = %v", got)
	}
	// Pending rows tell nothing: the first report is not accepted yet,
	// so the second finish still lists req-a beside its new req-b.
	if got := deliveriesOf(second); !slices.Equal(got, [][2]string{{"req-a", "failed"}, {"req-b", "failed"}, {"req-ok-1", "acknowledged"}, {"req-ok-2", "acknowledged"}}) {
		t.Fatalf("second report deliveries = %v, want pending first report to leave req-a listed", got)
	}
	// A pending notice row likewise leaves its failure listed.
	noticeKey, noticeErr := failedDeliveryKey("parent", "child", "req-c")
	delegationMust(t, noticeErr)
	_, err := submitDatabaseWrite("seed pending notice", func(connection *Connection) (struct{}, error) {
		_, err := connection.Exec(`INSERT INTO mailbox_outbox(event_key,target_session_id,event_json,wake,unpark,created_at,accepted_at,accepted_ordinal,failure)
                     VALUES (?1,'parent','{}',1,0,'2026-08-12T00:00:00Z',NULL,NULL,NULL)`, noticeKey)
		return struct{}{}, err
	})
	delegationMust(t, err)
	third := identity(11, "third report")
	delegationMust(t, EnqueueSubagentReports("parent",
		[]SubagentFinishReport{{Identity: third, Report: report("third report", failedC, acked1)}}, nil))
	if got := deliveriesOf(third); !slices.Equal(got, [][2]string{{"req-c", "failed"}, {"req-ok-1", "acknowledged"}}) {
		t.Fatalf("third report deliveries = %v, want pending notice to leave req-c listed", got)
	}
	// Once the telling row is accepted, it suppresses: accept the first
	// report row and the fourth finish drops req-a.
	accept(firstKey, 1)
	fourth := identity(12, "fourth report")
	delegationMust(t, EnqueueSubagentReports("parent",
		[]SubagentFinishReport{{Identity: fourth, Report: report("fourth report", failedA, acked2)}}, nil))
	if got := deliveriesOf(fourth); !slices.Equal(got, [][2]string{{"req-ok-2", "acknowledged"}}) {
		t.Fatalf("fourth report deliveries = %v, want accepted first report to drop req-a", got)
	}
	// An accepted notice row suppresses its failure too.
	accept(noticeKey, 2)
	fifth := identity(13, "fifth report")
	delegationMust(t, EnqueueSubagentReports("parent",
		[]SubagentFinishReport{{Identity: fifth, Report: report("fifth report", failedC, acked1)}}, nil))
	if got := deliveriesOf(fifth); !slices.Equal(got, [][2]string{{"req-ok-1", "acknowledged"}}) {
		t.Fatalf("fifth report deliveries = %v, want accepted notice to drop req-c", got)
	}
	// A failed telling row stops suppressing: fail the first report row.
	_, err = submitDatabaseWrite("fail first report", func(connection *Connection) (struct{}, error) {
		_, err := connection.Exec("UPDATE mailbox_outbox SET failure=?1 WHERE event_key=?2", MailboxClearedReason, firstKey)
		return struct{}{}, err
	})
	delegationMust(t, err)
	sixth := identity(14, "sixth report")
	delegationMust(t, EnqueueSubagentReports("parent",
		[]SubagentFinishReport{{Identity: sixth, Report: report("sixth report", failedA, acked1)}}, nil))
	if got := deliveriesOf(sixth); !slices.Equal(got, [][2]string{{"req-a", "failed"}, {"req-ok-1", "acknowledged"}}) {
		t.Fatalf("sixth report deliveries = %v, want failed first report to leave req-a listed", got)
	}
	// A discarded telling row likewise: discard the accepted notice row.
	_, err = submitDatabaseWrite("discard notice row", func(connection *Connection) (struct{}, error) {
		_, err := connection.Exec(`INSERT INTO mailbox_delivery_state(session_id,event_key,accepted_ordinal,updated_at_ms,discarded_reason)
                     VALUES ('parent',?1,2,1,?2)`, noticeKey, MailboxClearedReason)
		return struct{}{}, err
	})
	delegationMust(t, err)
	seventh := identity(15, "seventh report")
	delegationMust(t, EnqueueSubagentReports("parent",
		[]SubagentFinishReport{{Identity: seventh, Report: report("seventh report", failedC, acked2)}}, nil))
	if got := deliveriesOf(seventh); !slices.Equal(got, [][2]string{{"req-c", "failed"}, {"req-ok-2", "acknowledged"}}) {
		t.Fatalf("seventh report deliveries = %v, want discarded notice to leave req-c listed", got)
	}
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
