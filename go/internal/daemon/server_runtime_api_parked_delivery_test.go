package daemon

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func parkedScriptedBackend(exports *parkingTestExports, id string) (*ApiBackend, *parkingScript) {
	view := continuationTestView(id, false)
	op := view.Snapshot.Operational.Mut()
	native := "native-1"
	op.NativeSessionID = &native
	op.RelayProtocolVersion = &exports.protocol
	mode := core.MailboxDeliveryModeTurnBoundary
	op.MailboxDelivery = &mode
	script := &parkingScript{submitted: async.NewUnbounded[parkingSubmission]()}
	session := &parkingScriptedSession{parkingViewSession: parkingViewSession{id: id, view: view}, script: script, ordinal: 9}
	backend := NewApiBackend(client.NewSessionControl(parkingScriptedControl{session: session}), func(string) (core.SessionState, bool) { return core.SessionStateRunning, true }, exports)
	return &backend, script
}

// Hard-won: 70fc602025f: a full worker pool prevented parked oracles from answering follow-ups.
func TestParkedOracleWakesAtWorkerLimit(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	config := core.DefaultConfig()
	config.Subagents.MaxConcurrent = 1
	if err := config.Save(); err != nil {
		t.Fatal(err)
	}
	storeParentAndChild(t, "running-worker")
	exports := newParkingTestExports(core.SessionStateParked, nil, true)
	child := exports.records["child-1"]
	relation := runtimeTestSubagent(child.ID, "parent-1")
	relation.Kind = core.SubagentKindOracle
	if err := store.SaveSubagentSession(&child, &relation); err != nil {
		t.Fatal(err)
	}
	backend, _ := parkedScriptedBackend(exports, child.ID)
	if woke, err := backend.unparkChild(t.Context(), child.ID); err != nil || !woke {
		t.Fatalf("wake parked oracle at worker limit: woke=%v, err=%v", woke, err)
	}
}

func TestSendMessageToParkedChildUnparksOnceAndLegacyRequestUsesTheSameRoute(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	storeParentAndChild(t, "child-1")
	exports := newParkingTestExports(core.SessionStateParked, nil, true)
	backend, _ := parkedScriptedBackend(exports, "child-1")
	request := core.SubagentToolRequest{RequestID: "first-request", CreatedAtMs: core.EpochMillis(), Action: core.SubagentToolActionSendMessage{ChildSessionID: "child-1", Message: "keep going"}}
	call := func(b *ApiBackend, r core.SubagentToolRequest) map[string]any {
		t.Helper()
		answer := b.executeSubagentToolPrepared(t.Context(), "parent-1", r, nil, nil, core.PeerEvidenceFromMailbox(false), nil)
		if answer.IsError {
			t.Fatal(answer.Message)
		}
		var value map[string]any
		if err := json.Unmarshal([]byte(answer.Message), &value); err != nil {
			t.Fatal(err)
		}
		return value
	}
	for range 2 {
		result := call(backend, request)
		if result["status"] != "queued" || result["via"] != "mailbox" || result["child_session_id"] != "child-1" || result["mailbox_delivery"] != "turn_boundary" || result["note"] != "If the recipient is working, delivery is deferred until its current turn ends." {
			t.Fatalf("result = %v", result)
		}
		if _, ok := result["session_id"]; ok {
			t.Fatalf("session_id leaked: %v", result)
		}
		if _, ok := result["turn_id"]; ok {
			t.Fatalf("turn_id leaked: %v", result)
		}
	}
	pending, err := store.PendingMailboxEvents(10)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 1 || pending[0].TargetSessionID != "child-1" || !pending[0].Unpark {
		t.Fatalf("pending = %#v", pending)
	}
	var event core.MailboxEvent
	if err := json.Unmarshal([]byte(pending[0].EventJSON), &event); err != nil {
		t.Fatal(err)
	}
	if event.Source != "parent" || !event.Wake || event.Key != "subagent-message-first-request" || !reflect.DeepEqual(event.Body, core.MailboxEventBodyParentMessage{Text: "keep going"}) {
		t.Fatalf("event = %#v", event)
	}
	remote, err := sessionruntime.SpawnRemoteSessionManager(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	remote.Targets.SendReplace([]sessiontypes.RelaySessionTarget{{SessionID: "child-1", Spec: core.NewCommandSpec("true", nil)}})
	view := continuationTestView("child-1", false)
	protocol := core.RelayProtocolVersion
	view.Snapshot.Operational.Mut().RelayProtocolVersion = &protocol
	if err := remote.Publisher.Publish(t.Context(), "child-1", view); err != nil {
		t.Fatal(err)
	}
	if _, err := remote.Control.Client().WaitForSession(t.Context(), "child-1", 5*time.Second); err != nil {
		t.Fatal(err)
	}
	row := pending[0]
	machine := core.DeliveryRecover("child-1", []core.DeliveryRow{{Key: row.EventKey}})
	core.DeliveryStep(&machine, core.DeliveryEventRefresh{Rows: []core.DeliveryRow{{Key: row.EventKey}}})
	core.DeliveryStep(&machine, core.DeliveryEventPace{Sweep: true})
	done := make(chan bool, 1)
	go func() {
		_, held := deliverSessionEventsWithMachine(t.Context(), exports, remote.Control, context.Background(), "child-1", []store.MailboxOutboxEntry{row}, &machine)
		done <- held
	}()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	command, ok := remote.Requests.Recv(ctx)
	cancel()
	if !ok {
		t.Fatal("mailbox delivery did not submit")
	}
	submit, ok := command.(sessionruntime.RemoteSessionRequestSubmit)
	if !ok {
		t.Fatalf("request = %T", command)
	}
	if exports.unparks.Load() != 1 || submit.CommandID != store.MailboxCommandID("subagent-message-first-request") {
		t.Fatalf("unparks = %d, id = %s", exports.unparks.Load(), submit.CommandID)
	}
	want := core.RelayCommandDeliverMailboxEvent{Event: core.MailboxEvent{Key: "subagent-message-first-request", Source: "parent", Wake: true, CreatedAtMs: uint64(max(request.CreatedAtMs, 0)), Body: core.MailboxEventBodyParentMessage{Text: "keep going"}}}
	if !reflect.DeepEqual(submit.Command, want) {
		t.Fatalf("command = %#v, want %#v", submit.Command, want)
	}
	submit.Reply.Send(sessionruntime.ClientSubmitReply{Ordinal: 17})
	if <-done {
		t.Fatal("delivery remained pending")
	}
	if result := call(backend, request); result["via"] != "mailbox" {
		t.Fatalf("retry = %v", result)
	}
	pending, err = store.PendingMailboxEvents(10)
	if err != nil || len(pending) != 0 {
		t.Fatalf("pending = %#v, %v", pending, err)
	}
	messages, err := store.SubagentMailboxMessages("parent-1")
	if err != nil || len(messages) != 1 || !messages[0].Accepted || messages[0].AcceptedCommandID == nil || *messages[0].AcceptedCommandID != submit.CommandID {
		t.Fatalf("messages = %#v, %v", messages, err)
	}
	retryBackend, retryScript := parkedScriptedBackend(newParkingTestExports(core.SessionStateParked, nil, false), "child-1")
	if result := call(retryBackend, request); result["via"] != "mailbox" {
		t.Fatalf("legacy retry = %v", result)
	}
	if _, ok, _ := retryScript.submitted.TryRecv(); ok {
		t.Fatal("legacy retry submitted a turn")
	}
	messages, err = store.SubagentMailboxMessages("parent-1")
	if err != nil || len(messages) != 1 {
		t.Fatalf("messages = %#v, %v", messages, err)
	}
	raw := []byte(`{"originating_command_id":null,"request_id":"legacy-message-request","created_at_ms":1,"action":{"action":"send_message","params":{"child_session_id":"child-1","message":"legacy follow-up"}}}`)
	var legacy core.SubagentToolRequest
	if err := json.Unmarshal(raw, &legacy); err != nil {
		t.Fatal(err)
	}
	if result := call(backend, legacy); result["via"] != "mailbox" {
		t.Fatalf("legacy = %v", result)
	}
	pending, err = store.PendingMailboxEvents(10)
	if err != nil || len(pending) != 1 || pending[0].EventKey != "subagent-message-legacy-message-request" {
		t.Fatalf("pending = %#v, %v", pending, err)
	}
	alias := core.SubagentToolRequest{RequestID: "cached-input-alias", CreatedAtMs: core.EpochMillis(), Action: core.SubagentToolActionSendInput{ChildSessionID: "child-1", Message: "follow-up from a cached tool list"}}
	result := call(backend, alias)
	if result["via"] != "mailbox" || result["mailbox_delivery"] != "turn_boundary" || result["note"] != "If the recipient is working, delivery is deferred until its current turn ends." {
		t.Fatalf("alias = %v", result)
	}
	pending, err = store.PendingMailboxEvents(10)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, row := range pending {
		if row.EventKey == "subagent-message-cached-input-alias" {
			found = true
		}
	}
	if !found {
		t.Fatalf("pending = %#v", pending)
	}
	if err := remote.Shutdown.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func TestSendMessageCatchUpAcceptsAnAcceleratedDeliveryWithoutDuplicatingIt(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	storeParentAndChild(t, "child-1")
	requestID := "accelerated-catch-up"
	key := core.ParentMessageEventKey(requestID)
	commandID := store.MailboxCommandID(key)
	event := core.MailboxEvent{Key: key, Source: "parent", Wake: true, CreatedAtMs: 7, Body: core.MailboxEventBodyParentMessage{Text: "keep going"}}
	encoded, err := json.Marshal(event)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.EnqueueMailboxEvent(key, "child-1", string(encoded), true, true); err != nil {
		t.Fatal(err)
	}
	recordMailboxReceipt(t, key, commandID, 17)
	exports := newParkingTestExports(core.SessionStateRunning, nil, true)
	backend, script := parkedScriptedBackend(exports, "child-1")
	request := core.SubagentToolRequest{RequestID: requestID, CreatedAtMs: 7, Action: core.SubagentToolActionSendMessage{ChildSessionID: "child-1", Message: "keep going"}}
	answer := backend.executeSubagentToolPrepared(t.Context(), "parent-1", request, nil, nil, core.PeerEvidenceFromMailbox(false), nil)
	if answer.IsError {
		t.Fatal(answer.Message)
	}
	if submitted, ok, _ := script.submitted.TryRecv(); ok {
		t.Fatalf("accelerated catch-up unexpectedly submitted a relay command: %#v", submitted)
	}
	var result map[string]any
	if err := json.Unmarshal([]byte(answer.Message), &result); err != nil {
		t.Fatal(err)
	}
	if result["status"] != "accepted" || result["via"] != "mailbox" || result["event_key"] != key || result["child_session_id"] != "child-1" {
		t.Fatalf("result = %v", result)
	}
	if _, ok := result["turn_id"]; ok {
		t.Fatalf("mailbox result has turn: %v", result)
	}
	pending, err := store.PendingMailboxEvents(10)
	if err != nil || len(pending) != 0 {
		t.Fatalf("pending = %#v, %v", pending, err)
	}
	messages, err := store.SubagentMailboxMessages("parent-1")
	if err != nil || len(messages) != 1 || !messages[0].Accepted || messages[0].AcceptedCommandID == nil || *messages[0].AcceptedCommandID != commandID {
		t.Fatalf("messages = %#v, %v", messages, err)
	}
	parent := continuationTestView("parent-1", false)
	listBackend := NewApiBackend(client.NewSessionControl(parkingViewControl{id: "parent-1", view: parent}), func(string) (core.SessionState, bool) { return core.SessionStateRunning, true }, exports)
	listing := listBackend.executeSubagentToolPrepared(t.Context(), "parent-1", core.SubagentToolRequest{RequestID: "list-after-accelerated-send", CreatedAtMs: core.EpochMillis(), Action: core.SubagentToolActionListAgents{}}, nil, nil, core.PeerEvidenceFromMailbox(false), nil)
	if listing.IsError {
		t.Fatal(listing.Message)
	}
	var value map[string]any
	if err := json.Unmarshal([]byte(listing.Message), &value); err != nil {
		t.Fatal(err)
	}
	agents, ok := value["agents"].([]any)
	if !ok {
		t.Fatalf("listing = %v", value)
	}
	var child map[string]any
	for _, entry := range agents {
		a := entry.(map[string]any)
		if a["child_session_id"] == "child-1" {
			child = a
		}
	}
	if child == nil {
		t.Fatalf("child absent: %v", value)
	}
	deliveries, ok := child["message_deliveries"].([]any)
	if !ok || len(deliveries) != 1 {
		t.Fatalf("deliveries = %v", child)
	}
	delivery := deliveries[0].(map[string]any)
	if delivery["event_key"] != key || delivery["accepted_ordinal"] != float64(17) {
		t.Fatalf("delivery = %v", delivery)
	}
}
