//go:build unix

package daemon

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func TestSessionMessageManagedMoveQueuesUntilSourceCloses(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	const sender = "0305d10cd40fb1342e5ad6171d6ae993"
	const movingID = "0bf0983d553751026807d97d54857ede"
	const closingID = "11112222333344445555666677778888"
	caller := apiParentRecord(sender, "sender")
	if err := store.SaveSession(&caller); err != nil {
		t.Fatal(err)
	}
	storeParentAndChild(t, movingID)
	storeParentAndChild(t, closingID)
	moving, err := store.LoadSessionRecord(movingID)
	if err != nil || moving == nil {
		t.Fatalf("moving = %#v, %v", moving, err)
	}
	closing, err := store.LoadSessionRecord(closingID)
	if err != nil || closing == nil {
		t.Fatalf("closing = %#v, %v", closing, err)
	}
	moving.State = core.SessionStateClosing
	closing.State = core.SessionStateClosing
	if err := store.SaveSession(moving); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveSession(closing); err != nil {
		t.Fatal(err)
	}
	op := controller.SourceRecoveryOperation(moving)
	op.Phase = core.MovePhaseCapturing
	if err := store.SaveMoveOperation(&op); err != nil {
		t.Fatal(err)
	}
	runtime := testRuntimeStateLoadingTheStore(t)
	if withOwner(runtime, func(owner *runtimeStateOwner) bool { return owner.allowsLiveSubmission(movingID) }) {
		t.Fatal("moving session allows live submission")
	}
	backend := NewApiBackend(client.NewSessionControl(parkingViewControl{id: movingID, view: continuationTestView(movingID, false)}), func(string) (core.SessionState, bool) { return core.SessionStateRunning, true }, delegationExports{runtime})
	send := func(requestID, target string) core.SubagentToolResult {
		return backend.executeSubagentToolPrepared(t.Context(), sender, core.SubagentToolRequest{RequestID: requestID, Action: core.SubagentToolActionSendMessage{ChildSessionID: target, Message: "peer message"}}, nil, nil, core.PeerEvidenceFromMailbox(false), nil)
	}
	delivered := send("move-peer", movingID)
	if delivered.IsError {
		t.Fatal(delivered.Message)
	}
	var body map[string]any
	if err := json.Unmarshal([]byte(delivered.Message), &body); err != nil {
		t.Fatal(err)
	}
	if body["note"] != queuedUntilMoveNote || body["via"] != "mailbox" {
		t.Fatalf("body = %#v", body)
	}
	pending, err := store.PendingMailboxEvents(10)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, row := range pending {
		if row.EventKey == "session-message-move-peer" && row.TargetSessionID == movingID {
			found = true
		}
	}
	if !found {
		t.Fatalf("pending = %#v", pending)
	}
	hold := runtime.sessionGate().AcquireCloseKind(movingID, core.CloseKindClose)
	refused := send("permanent", movingID)
	hold.Release()
	if !refused.IsError || !strings.Contains(refused.Message, "child session is closing") {
		t.Fatalf("refused = %#v", refused)
	}
	refused = send("closing", closingID)
	if !refused.IsError || !strings.Contains(refused.Message, "Closing") {
		t.Fatalf("refused = %#v", refused)
	}
	for _, key := range []string{"session-message-permanent", "session-message-closing"} {
		exists, err := store.MailboxEventExists(key)
		if err != nil || exists {
			t.Fatalf("%s exists = %v, %v", key, exists, err)
		}
	}
}

// Hard-won: #1341: send_message refused a moving session as Closing and dropped the message.
func TestSendMessageQueuesInMailboxWhileTargetIsMovingInsteadOfRefusingClosing(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	const callerID = "0305d10cd40fb1342e5ad6171d6ae993"
	const movingID = "0bf0983d553751026807d97d54857ede"
	const closingID = "11112222333344445555666677778888"
	caller := apiParentRecord(callerID, "caller")
	moving := apiParentRecord(movingID, "moving")
	closing := apiParentRecord(closingID, "closing")
	moving.State = core.SessionStateClosing
	closing.State = core.SessionStateClosing
	for _, record := range []*core.SessionRecord{&caller, &moving, &closing} {
		if err := store.SaveSession(record); err != nil {
			t.Fatal(err)
		}
	}
	exports := newParkingTestExports(core.SessionStateClosing, nil, true)
	backend := parkingTestBackend(exports)
	send := func(requestID, target string) core.SubagentToolResult {
		return backend.executeSubagentToolPrepared(t.Context(), callerID, core.SubagentToolRequest{RequestID: requestID, CreatedAtMs: 1, Action: core.SubagentToolActionSendMessage{ChildSessionID: target, Message: "schema coordination notice"}}, nil, nil, core.PeerEvidenceFromMailbox(false), nil)
	}
	ordinary := send("ordinary-close", closingID)
	if !ordinary.IsError || !strings.Contains(ordinary.Message, "Closing and cannot receive messages") {
		t.Fatalf("ordinary = %#v", ordinary)
	}
	pending, err := store.PendingMailboxEvents(10)
	if err != nil || len(pending) != 0 {
		t.Fatalf("pending = %#v, %v", pending, err)
	}
	op := controller.SourceRecoveryOperation(&moving)
	op.Phase = core.MovePhaseCapturing
	if err := store.SaveMoveOperation(&op); err != nil {
		t.Fatal(err)
	}
	check := func(result core.SubagentToolResult, via, note string) {
		t.Helper()
		if result.IsError {
			t.Fatal(result.Message)
		}
		var body map[string]any
		if err := json.Unmarshal([]byte(result.Message), &body); err != nil {
			t.Fatal(err)
		}
		if body["via"] != via || body["note"] != note || body["session_id"] != movingID {
			t.Fatalf("body = %#v", body)
		}
	}
	check(send("moving-closing", movingID), "mailbox", queuedUntilMoveNote)
	check(send("moving-closing", movingID), "mailbox", queuedUntilMoveNote)
	moving.State = core.SessionStateStopped
	if err := store.SaveSession(&moving); err != nil {
		t.Fatal(err)
	}
	op.Phase = core.MovePhaseTransferring
	if err := store.SaveMoveOperation(&op); err != nil {
		t.Fatal(err)
	}
	check(send("moving-stopped", movingID), "mailbox", queuedUntilMoveNote)
	pending, err = store.PendingMailboxEvents(10)
	if err != nil || len(pending) != 2 || pending[0].EventKey != "session-message-moving-closing" || pending[1].EventKey != "session-message-moving-stopped" {
		t.Fatalf("pending = %#v, %v", pending, err)
	}
	command, step := sessionMessageStartupStep(&queuedSessionMessage{RequestID: "startup-first", SenderID: callerID, SenderTitle: caller.MessageName(), Text: "schema coordination notice", CreatedAtMs: 1})
	encoded, err := json.Marshal(step)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.EnqueueStartupDeliveries([]store.StartupDelivery{{SessionID: movingID, CommandID: command, StepJSON: string(encoded), Phase: "pending"}}); err != nil {
		t.Fatal(err)
	}
	check(send("startup-first", movingID), "queued", queuedUntilStartupNote)
	pending, err = store.PendingMailboxEvents(10)
	if err != nil || len(pending) != 2 {
		t.Fatalf("pending = %#v, %v", pending, err)
	}
	moving.State = core.SessionStateRunning
	if err := store.SaveSession(&moving); err != nil {
		t.Fatal(err)
	}
	legacy := newParkingTestExports(core.SessionStateRunning, nil, false)
	legacy.records[movingID] = moving
	remote, err := sessionruntime.SpawnRemoteSessionManager(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer remote.Shutdown.Close()
	remote.Targets.SendReplace([]sessiontypes.RelaySessionTarget{{SessionID: movingID, Spec: core.NewCommandSpec("true", nil)}})
	view := continuationTestView(movingID, false)
	protocol := core.RelaySessionMessageProtocol - 1
	view.Snapshot.Operational.Mut().RelayProtocolVersion = &protocol
	if err := remote.Publisher.Publish(t.Context(), movingID, view); err != nil {
		t.Fatal(err)
	}
	if _, err := remote.Control.Client().WaitForSession(t.Context(), movingID, 5*time.Second); err != nil {
		t.Fatal(err)
	}
	var event core.MailboxEvent
	if err := json.Unmarshal([]byte(pending[0].EventJSON), &event); err != nil {
		t.Fatal(err)
	}
	machine := core.DeliveryRecover(movingID, []core.DeliveryRow{{Key: event.Key}})
	core.DeliveryStep(&machine, core.DeliveryEventSweep{AttemptID: "attempt"})
	held, err := deliverMailboxEventWithMachine(t.Context(), legacy, &remote.Control, movingID, event, false, &machine, struct{ V0, V1 string }{store.MailboxCommandID(event.Key), "attempt"})
	delivery, ok := held.(sweepDeliveryDelivery)
	if err != nil || !ok {
		t.Fatalf("held = %#v, %v", held, err)
	}
	if _, ok := delivery.value.(store.MailboxEventDeliveryPending); !ok {
		t.Fatalf("delivery = %#v", delivery.value)
	}
	moving.State = core.SessionStateStopped
	if err := store.SaveSession(&moving); err != nil {
		t.Fatal(err)
	}
	op.Phase = core.MovePhaseFailed
	if err := store.SaveMoveOperation(&op); err != nil {
		t.Fatal(err)
	}
	failed := send("after-failure", movingID)
	if !failed.IsError || !strings.Contains(failed.Message, "stopped (suspended)") {
		t.Fatalf("failed = %#v", failed)
	}
}
