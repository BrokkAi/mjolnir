// Port of the tests in mj-daemon/src/server_runtime/api/subagent_input.rs.

package daemon

import (
	"fmt"
	"path/filepath"
	"slices"
	"testing"

	"github.com/BrokkAi/acp-go/jsonvalue"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// deliveryMember is `delivery[key]` of a `serde_json::Value` object: a
// missing member reads as null.
func deliveryMember(delivery any, key string) any {
	object, ok := delivery.(jsonvalue.Object)
	if !ok {
		return nil
	}
	value, _ := object.Get(key)
	return value
}

// Hard-won: 60adf13fe: a queued message turned a child whose close was running back to "running".
func TestAQueuedMessageDoesNotHideARunningClose(t *testing.T) {
	record := store.CheckpointTestSession("child")
	record.State = core.SessionStateRunning
	progress := inputProgress{
		pending:    map[string][]string{"child": {"message-1"}},
		deliveries: map[string][]jsonvalue.Object{},
		queueKnown: true,
	}
	type status = struct {
		V0 string
		V1 *string
		V2 bool
	}
	state, output, finished := progress.Status("child", &record, status{"stopping", nil, false})
	if state != "stopping" || output != nil || finished {
		t.Fatalf("a running close = (%q, %v, %v), want (\"stopping\", nil, false)", state, output, finished)
	}
	state, output, finished = progress.Status("child", &record, status{"completed", nil, true})
	if state != "running" || output != nil || finished {
		t.Fatalf("a child that can take the queued message is about to run: (%q, %v, %v)", state, output, finished)
	}
}

func TestMailboxProjectionReportsEachStatusAndPathWithoutStaleDelivery(t *testing.T) {
	progress := inputProgress{}
	progress.pending = map[string][]string{}
	progress.deliveries = map[string][]jsonvalue.Object{
		"child": {{
			{Key: "request_id", Value: "unknown"},
			{Key: "status", Value: "delivered"},
			{Key: "via", Value: "mailbox"},
		}},
	}
	makeDelivery := func(key string, status core.ProjectedMailboxStatus, path *core.ProjectedMailboxPath) store.ProjectedMailboxDelivery {
		delivery := store.ProjectedMailboxDelivery{
			EventKey:     "subagent-message-" + key,
			FromParent:   true,
			DeliveryPath: path,
			Status:       status,
		}
		if status == core.ProjectedMailboxStatusFailed {
			reason := "transport failed"
			delivery.Reason = &reason
		}
		return delivery
	}
	wake, prompt, toolHook, steering := core.ProjectedMailboxPathWake, core.ProjectedMailboxPathPrompt,
		core.ProjectedMailboxPathToolHook, core.ProjectedMailboxPathSteering
	deliveries := []store.ProjectedMailboxDelivery{
		makeDelivery("queued", core.ProjectedMailboxStatusQueued, nil),
		makeDelivery("accepted", core.ProjectedMailboxStatusAccepted, nil),
		makeDelivery("sent", core.ProjectedMailboxStatusSent, &wake),
		makeDelivery("ack", core.ProjectedMailboxStatusAcknowledged, &toolHook),
		makeDelivery("steering", core.ProjectedMailboxStatusAcknowledged, &steering),
		makeDelivery("unanswered", core.ProjectedMailboxStatusUnanswered, &prompt),
		makeDelivery("failed", core.ProjectedMailboxStatusFailed, nil),
		makeDelivery("carrier-failed", core.ProjectedMailboxStatusFailed, &wake),
		makeDelivery("unknown", core.ProjectedMailboxStatusUnknown, nil),
	}
	progress.addMailboxMessages(nil, map[string][]store.ProjectedMailboxDelivery{"child": deliveries})
	value := &jsonvalue.Object{}
	progress.Annotate("child", value)
	listed, _ := value.Get("message_deliveries")
	values := listed.([]any)
	find := func(request string) any {
		t.Helper()
		for _, candidate := range values {
			if deliveryMember(candidate, "request_id") == request {
				return candidate
			}
		}
		t.Fatalf("no delivery for %q in %v", request, values)
		return nil
	}
	for _, expected := range []struct{ request, status string }{
		{"queued", "queued"},
		{"accepted", "accepted"},
		{"sent", "sent"},
		{"ack", "acknowledged"},
		{"steering", "acknowledged"},
		{"unanswered", "unanswered"},
		{"failed", "failed"},
		{"unknown", "unknown"},
	} {
		item := find(expected.request)
		if got := deliveryMember(item, "status"); got != expected.status {
			t.Errorf("%s status = %v, want %s", expected.request, got, expected.status)
		}
		if got, want := deliveryMember(item, "event_key"), "subagent-message-"+expected.request; got != want {
			t.Errorf("%s event_key = %v, want %s", expected.request, got, want)
		}
	}
	if got := deliveryMember(find("ack"), "delivery_path"); got != "tool_hook" {
		t.Errorf("ack delivery_path = %v, want tool_hook", got)
	}
	if got := deliveryMember(find("steering"), "delivery_path"); got != "steering" {
		t.Errorf("steering delivery_path = %v, want steering", got)
	}
	var failed []string
	for delivery := range progress.FailedDeliveries("child") {
		failed = append(failed, delivery.RequestID)
	}
	if !slices.Equal(failed, []string{"failed"}) {
		t.Errorf("failed deliveries = %v, want [failed]", failed)
	}
}

func TestOlderParentAndPeerDeliveriesKeepOutboxTimestampsAndOrder(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.sqlite3")
	child := store.CheckpointTestSession("child")
	if err := store.SaveSessionTo(path, &child); err != nil {
		t.Fatal(err)
	}
	conn, err := store.OpenConnection(path)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	var recent []store.SubagentMailboxMessage
	for index := range 66 {
		parent := index != 1
		var key string
		if parent {
			key = fmt.Sprintf("subagent-message-%02d", index)
		} else {
			key = "peer-message"
		}
		var createdAtMs uint64
		switch index {
		case 0:
			createdAtMs = 100
		case 1:
			createdAtMs = 250
		default:
			createdAtMs = uint64(300 + index)
		}
		var body core.MailboxEventBody
		if parent {
			body = core.MailboxEventBodyParentMessage{Text: "parent"}
		} else {
			body = core.MailboxEventBodySessionMessage{
				From: core.Sender{Type: core.SenderSession, ID: "peer", Title: "Peer"},
				Text: "peer",
			}
		}
		event := core.MailboxEvent{Key: key, Source: "fixture", Wake: true, CreatedAtMs: createdAtMs, Body: body}
		encoded, err := core.SerdeJSON(event)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := conn.Exec("INSERT INTO mailbox_outbox(event_key,target_session_id,event_json,wake,created_at) VALUES (?1,'child',?2,1,?3)",
			event.Key, string(encoded), fmt.Sprintf("%02d", index)); err != nil {
			t.Fatal(err)
		}
		if index < 2 {
			if _, err := conn.Exec("INSERT INTO mailbox_delivery_state(session_id,event_key,updated_at_ms) VALUES ('child',?1,1)", event.Key); err != nil {
				t.Fatal(err)
			}
		} else {
			recent = append(recent, store.SubagentMailboxMessage{
				EventKey:        event.Key,
				TargetSessionID: "child",
				EventJSON:       string(encoded),
			})
		}
	}
	if len(recent) != 64 {
		t.Fatalf("recent messages = %d, want 64", len(recent))
	}
	projected, err := store.LoadProjectedMailboxDeliveries(conn, "child")
	if err != nil {
		t.Fatal(err)
	}
	progress := inputProgress{}
	progress.addMailboxMessages(recent, map[string][]store.ProjectedMailboxDelivery{"child": projected})
	listed := &jsonvalue.Object{}
	progress.Annotate("child", listed)
	member, _ := listed.Get("message_deliveries")
	rows := member.([]any)
	if len(rows) != 66 {
		t.Fatalf("rows = %d, want 66", len(rows))
	}
	if got := deliveryMember(rows[0], "event_key"); got != "subagent-message-00" {
		t.Errorf("rows[0] event_key = %v", got)
	}
	if got := deliveryMember(rows[0], "created_at_ms"); !jsonvalue.Equal(got, 100) {
		t.Errorf("rows[0] created_at_ms = %v, want 100", got)
	}
	if got := deliveryMember(rows[1], "event_key"); got != "peer-message" {
		t.Errorf("rows[1] event_key = %v", got)
	}
	if got := deliveryMember(rows[1], "created_at_ms"); !jsonvalue.Equal(got, 250) {
		t.Errorf("rows[1] created_at_ms = %v, want 250", got)
	}
	if got := deliveryMember(rows[2], "created_at_ms"); !jsonvalue.Equal(got, 302) {
		t.Errorf("rows[2] created_at_ms = %v, want 302", got)
	}
	for index := 0; index+1 < len(rows); index++ {
		before, _ := jsonAsI64(deliveryMember(rows[index], "created_at_ms"))
		after, _ := jsonAsI64(deliveryMember(rows[index+1], "created_at_ms"))
		if before > after {
			t.Fatalf("created_at_ms goes backwards at row %d: %d then %d", index, before, after)
		}
	}
}

// The compaction assertions of `queued_input_is_visible_through_wait_and_
// list_agents` in server_runtime/api/tests.rs. That test's snapshot and
// queue fixtures are not ported, so its delivery list is built here through
// the same `Annotate` the listing runs, in the Rust fixture's order: four
// projected acknowledgements (created 0..3), then the turn fixtures
// (created 3, delivered/sent/accepted/unknown/failed).
func TestListAgentsCompactionKeepsThreeRecentSuccesses(t *testing.T) {
	delivery := func(request, status, via string, created int64) jsonvalue.Object {
		return jsonvalue.Object{
			{Key: "request_id", Value: request},
			{Key: "created_at_ms", Value: created},
			{Key: "status", Value: status},
			{Key: "via", Value: via},
		}
	}
	deliveries := []jsonvalue.Object{}
	for index := range 4 {
		deliveries = append(deliveries, delivery(fmt.Sprintf("projected-ack-%d", index), "acknowledged", "mailbox", int64(index)))
	}
	for _, status := range []string{"delivered", "sent", "accepted", "unknown", "failed"} {
		deliveries = append(deliveries, delivery("fixture-"+status, status, "turn", 3))
	}
	progress := inputProgress{
		pending:    map[string][]string{},
		deliveries: map[string][]jsonvalue.Object{"child-1": deliveries},
		queueKnown: true,
	}
	entry := &jsonvalue.Object{}
	progress.Annotate("child-1", entry)
	compactDeliveredEntries(entry)
	omitted, found := entry.Get("omitted_delivered_count")
	if !found || !jsonvalue.Equal(omitted, 2) {
		t.Fatalf("omitted_delivered_count = %v (found %v), want 2", omitted, found)
	}
	listed, _ := entry.Get("message_deliveries")
	rows, ok := listed.([]any)
	if !ok {
		t.Fatalf("message_deliveries = %#v, want an array", listed)
	}
	present := func(request string) bool {
		for _, row := range rows {
			if deliveryMember(row, "request_id") == request {
				return true
			}
		}
		return false
	}
	for index := range 4 {
		request := fmt.Sprintf("projected-ack-%d", index)
		if got, want := present(request), index >= 2; got != want {
			t.Errorf("%s present = %v, want %v", request, got, want)
		}
	}
	if !present("fixture-delivered") {
		t.Errorf("fixture-delivered is absent, want the third recent success kept")
	}
	for _, status := range []string{"sent", "accepted", "unknown", "failed"} {
		found := false
		for _, row := range rows {
			if deliveryMember(row, "request_id") == "fixture-"+status && deliveryMember(row, "status") == status {
				found = true
			}
		}
		if !found {
			t.Errorf("fixture-%s with its status is absent from %v", status, rows)
		}
	}
	alias, found := entry.Get("input_deliveries")
	if !found {
		t.Fatal("input_deliveries is absent, want the compacted alias")
	}
	aliasRows, ok := alias.([]any)
	if !ok || len(aliasRows) != len(rows) {
		t.Fatalf("input_deliveries = %#v, want the compacted list", alias)
	}
	for index := range rows {
		if deliveryMember(aliasRows[index], "request_id") != deliveryMember(rows[index], "request_id") {
			t.Fatalf("input_deliveries diverges from message_deliveries at %d", index)
		}
	}
	// Without a history both fields stay absent, as the listing test's
	// no-history child shows.
	empty := &jsonvalue.Object{}
	progress.Annotate("no-such-child", empty)
	compactDeliveredEntries(empty)
	if _, found := empty.Get("message_deliveries"); found {
		t.Errorf("message_deliveries = %#v, want absent without a history", fieldOf(empty, "message_deliveries"))
	}
	if _, found := empty.Get("input_deliveries"); found {
		t.Errorf("input_deliveries = %#v, want absent without a history", fieldOf(empty, "input_deliveries"))
	}
	if _, found := empty.Get("omitted_delivered_count"); found {
		t.Errorf("omitted_delivered_count = %#v, want absent without a history", fieldOf(empty, "omitted_delivered_count"))
	}
}

func fieldOf(object *jsonvalue.Object, key string) any {
	value, _ := object.Get(key)
	return value
}
