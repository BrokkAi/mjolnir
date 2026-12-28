// Port of the mirror-handoff receipt test of
// mj-controller/src/controller/resume/tests.rs.

package controller

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func TestMirrorHandoffFailureKeepsReceiptsUntilProjectionRestoreCommits(t *testing.T) {
	if !preflightIsolatedRestoreSource(t) {
		return
	}
	installIsolatedWriter(t)
	id := "mirror-handoff-recipient"
	session := store.CheckpointTestSession(id)
	session.State = core.SessionStateRunning
	requireNoError(t, store.SaveSession(&session))
	empty := core.MaterializedSessionEmpty(id)
	requireNoError(t, store.SaveMaterializedSession(&empty))
	generation, err := store.ReadProjectionGeneration(id)
	requireNoError(t, err)
	event := core.MailboxEvent{
		Key:         "subagent-message-mirror-handoff",
		Source:      "parent",
		Wake:        true,
		CreatedAtMs: 1,
		Body:        core.MailboxEventBodyParentMessage{Text: "hello"},
	}
	encoded, err := json.Marshal(event)
	requireNoError(t, err)
	_, err = store.EnqueuePeerMailboxEvent(event.Key, id, string(encoded), true, true, "peer")
	requireNoError(t, err)
	command := core.MailboxCommandID(event.Key)
	requireNoError(t, store.MarkMailboxEventAcceptedForAttempt(event.Key, command, 26, "peer"))
	connection, err := sql.Open("sqlite", store.DatabasePath())
	requireNoError(t, err)
	defer connection.Close()
	_, err = connection.Exec("INSERT INTO mailbox_delivery_state(session_id,event_key,accepted_ordinal,updated_at_ms) VALUES (?1,?2,26,1)", id, event.Key)
	requireNoError(t, err)
	receiptPresent := func() bool {
		var present bool
		requireNoError(t, connection.QueryRow("SELECT EXISTS(SELECT 1 FROM mailbox_delivery_state WHERE session_id=?1 AND event_key=?2)", id, event.Key).Scan(&present))
		return present
	}
	canonical := resumeOriginClaudePriorSnapshot()
	cancellation, cancel := context.WithCancel(context.Background())
	cancel()
	config := core.Config{}
	if _, err := utilityHandoffWhileCancellable(
		context.Background(),
		id,
		&config,
		&canonical,
		nil,
		0,
		&RefusingExecutor{Value: "handoff cancelled"},
		cancellation,
	); !errors.Is(err, core.ErrOperationCancelled) {
		t.Fatalf("handoff error = %v, want %v", err, core.ErrOperationCancelled)
	}
	if !receiptPresent() {
		t.Fatal("the receipt was dropped before the projection restore committed")
	}
	if got, err := store.ReadProjectionGeneration(id); err != nil || got != generation {
		t.Fatalf("projection generation = %d, %v; want %d", got, err, generation)
	}
	state, err := store.MailboxDeliveryStateOf(id, event.Key)
	requireNoError(t, err)
	if accepted, ok := state.(store.MailboxDeliveryStateAccepted); !ok || accepted.Value != 26 {
		t.Fatalf("delivery state = %#v, want accepted at 26", state)
	}

	projection := core.MaterializedSessionEmpty(id)
	build := core.SpawnBlocking(func() async.Result[core.MaterializedSession] {
		return async.Result[core.MaterializedSession]{Value: projection}
	})
	mailbox := &struct {
		V0 core.CanonicalMailbox
		V1 uint64
	}{V1: 20}
	requireNoError(t, restoreArchiveProjection(context.Background(), id, &canonical, build, checkpoint.QueueRestorePolicyRestore, false, mailbox, mirrorProjectedResults{}))
	if got, err := store.ReadProjectionGeneration(id); err != nil || got != generation+1 {
		t.Fatalf("projection generation = %d, %v; want %d", got, err, generation+1)
	}
	if receiptPresent() {
		t.Fatal("the receipt survived the projection restore")
	}
	state, err = store.MailboxDeliveryStateOf(id, event.Key)
	requireNoError(t, err)
	if _, ok := state.(store.MailboxDeliveryStatePending); !ok {
		t.Fatalf("delivery state = %#v, want pending", state)
	}
}
