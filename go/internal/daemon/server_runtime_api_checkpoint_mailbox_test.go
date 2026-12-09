package daemon

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/BrokkAi/acp-go/jsonvalue"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/transcript"
)

func TestCrossStoreCheckpointMailboxKeyWithoutSidecarIsUnknown(t *testing.T) {
	dir := t.TempDir()
	source, destination := filepath.Join(dir, "source.sqlite3"), filepath.Join(dir, "destination.sqlite3")
	record := store.CheckpointTestSession("child")
	for _, path := range []string{source, destination} {
		if err := store.SaveSessionTo(path, &record); err != nil {
			t.Fatal(err)
		}
	}
	projection := core.MaterializedSessionEmpty("child")
	projection.AppliedEventOrdinal = 1
	projection.AppliedEventDigest = fmt.Sprintf("%064x", 1)
	one := uint64(1)
	projection.QueuedPrompts = append(projection.QueuedPrompts, core.MaterializedQueuedPrompt{CommandID: "mailbox-wake-12345678", Kind: core.QueuedCommandKindPrompt{}, Content: []any{}, QueuedAtMs: 1, AcceptedOrdinal: &one})
	if err := store.SaveMaterializedSessionTo(source, &projection); err != nil {
		t.Fatal(err)
	}
	archive, err := transcript.CanonicalSessionFromMaterialized(&projection)
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(archive)
	if err != nil {
		t.Fatal(err)
	}
	var decoded core.CanonicalSessionSnapshot
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatal(err)
	}
	restored, err := transcript.MaterializedSessionFromCanonical("child", &decoded)
	if err != nil {
		t.Fatal(err)
	}
	if len(restored.QueuedPrompts) != 1 || restored.QueuedPrompts[0].CommandID != "mailbox-wake-12345678" {
		t.Fatalf("queued prompts = %#v", restored.QueuedPrompts)
	}
	if err := store.SaveMaterializedSessionTo(destination, &restored); err != nil {
		t.Fatal(err)
	}
	deliveries, err := store.ProjectedMailboxDeliveriesFrom(destination, "child")
	if err != nil || len(deliveries) != 0 {
		t.Fatalf("deliveries = %#v, %v", deliveries, err)
	}
	snapshot := continuationTestView("parent", false).Snapshot
	result := core.SubagentToolResult{RequestID: "known", CompletedAtMs: 2, Message: `{"child_session_id":"child","created_at_ms":1,"status":"delivered","via":"mailbox","event_key":"subagent-message-known"}`}
	snapshot.SubagentCompletions = core.NewSharedSnapshot([]core.SubagentCompletion{core.SubagentCompletionFrom(&result)})
	progress := inputProgressFromSnapshot(snapshot)
	entry := jsonvalue.Object{}
	// This is the same join used by list_agents after loading each child's
	// projected mailbox state from the store.
	progress.addMailboxMessages(nil, map[string][]store.ProjectedMailboxDelivery{"child": deliveries})
	progress.Annotate("child", &entry)
	raw, _ := entry.Get("message_deliveries")
	rows, ok := raw.([]any)
	if !ok || len(rows) != 1 {
		t.Fatalf("deliveries = %#v", raw)
	}
	row := rows[0].(jsonvalue.Object)
	key, _ := row.Get("event_key")
	status, _ := row.Get("status")
	if key != "subagent-message-known" || status != "unknown" {
		t.Fatalf("delivery = %#v", row)
	}
	// A control row in the restored store must override the historical
	// completion: this proves the real projection participates in the join.
	conn, err := store.OpenConnection(destination)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.Exec(`INSERT INTO mailbox_delivery_state(session_id,event_key,from_parent,explicitly_acknowledged,updated_at_ms) VALUES ('child','subagent-message-known',1,1,2)`); err != nil {
		t.Fatal(err)
	}
	deliveries, err = store.ProjectedMailboxDeliveriesFrom(destination, "child")
	if err != nil || len(deliveries) != 1 {
		t.Fatalf("control deliveries = %#v, %v", deliveries, err)
	}
	progress = inputProgressFromSnapshot(snapshot)
	progress.addMailboxMessages(nil, map[string][]store.ProjectedMailboxDelivery{"child": deliveries})
	entry = jsonvalue.Object{}
	progress.Annotate("child", &entry)
	raw, _ = entry.Get("message_deliveries")
	rows, ok = raw.([]any)
	if !ok || len(rows) != 1 {
		t.Fatalf("control deliveries = %#v", raw)
	}
	row = rows[0].(jsonvalue.Object)
	key, _ = row.Get("event_key")
	status, _ = row.Get("status")
	if key != "subagent-message-known" || status != "acknowledged" {
		t.Fatalf("control delivery = %#v", row)
	}

}
