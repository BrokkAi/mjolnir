package daemon

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func TestSendMessagePeerAcceptedKeepsTheMailboxRouteWithoutAProtocol(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	storeParentAndChild(t, "child-1")
	peer := apiParentRecord("peer-1", "peer")
	peer.NoGithubEvents = true
	if err := store.SaveSession(&peer); err != nil {
		t.Fatal(err)
	}
	view := continuationTestView("peer-1", false)
	view.Snapshot.Operational.Mut().RelayProtocolVersion = nil
	script := &parkingScript{submitted: async.NewUnbounded[parkingSubmission]()}
	session := &parkingScriptedSession{parkingViewSession: parkingViewSession{id: "peer-1", view: view}, script: script, ordinal: 9}
	backend := NewApiBackend(client.NewSessionControl(parkingScriptedControl{session: session}), func(string) (core.SessionState, bool) { return core.SessionStateRunning, true }, newParkingTestExports(core.SessionStateRunning, nil, true))
	delivery, err := backend.deliverSessionMessage(t.Context(), "parent-1", "peer-1", "keep going", "peer-accepted-route", 7, core.PeerEvidenceFromMailbox(true))
	if err != nil {
		t.Fatal(err)
	}
	if delivery.Via != "mailbox" || delivery.TurnID != nil {
		t.Fatalf("delivery = %#v", delivery)
	}
	if _, ok, _ := script.submitted.TryRecv(); ok {
		t.Fatal("peer-accepted send submitted a prompt")
	}
	pending, err := store.PendingMailboxEvents(10)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 1 || pending[0].TargetSessionID != "peer-1" || pending[0].EventKey != "session-message-peer-accepted-route" {
		t.Fatalf("pending = %#v", pending)
	}
	fallback, err := backend.deliverSessionMessage(t.Context(), "parent-1", "peer-1", "control message", "peer-unpublished-control", 8, core.PeerEvidenceFromMailbox(false))
	if err != nil {
		t.Fatal(err)
	}
	if fallback.Via != "turn" || fallback.TurnID == nil {
		t.Fatalf("fallback = %#v", fallback)
	}
	sent, ok, _ := script.submitted.TryRecv()
	if !ok {
		t.Fatal("fallback prompt absent")
	}
	if _, ok := sent.command.(core.RelayCommandPrompt); !ok {
		t.Fatalf("fallback command = %#v", sent.command)
	}
}

func TestSendMessageToPeerQueuesTypedEventWithTheCallingSessionAsSender(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	storeParentAndChild(t, "child-1")
	peer := apiParentRecord("peer-1", "peer")
	peer.NoGithubEvents = true
	if err := store.SaveSession(&peer); err != nil {
		t.Fatal(err)
	}
	exports := newParkingTestExports(core.SessionStateRunning, nil, true)
	view := continuationTestView("peer-1", false)
	protocol := core.RelaySessionMessageProtocol
	mode := core.MailboxDeliveryModeTurnBoundary
	view.Snapshot.Operational.Mut().RelayProtocolVersion = &protocol
	view.Snapshot.Operational.Mut().MailboxDelivery = &mode
	script := &parkingScript{submitted: async.NewUnbounded[parkingSubmission]()}
	session := &parkingScriptedSession{parkingViewSession: parkingViewSession{id: "peer-1", view: view}, script: script, ordinal: 9}
	backend := NewApiBackend(client.NewSessionControl(parkingScriptedControl{session: session}), func(string) (core.SessionState, bool) { return core.SessionStateRunning, true }, exports)
	request := core.SubagentToolRequest{RequestID: "peer-message-1", CreatedAtMs: core.EpochMillis(), Action: core.SubagentToolActionSendMessage{ChildSessionID: "peer-1", Message: "Please check the retry path."}}
	answer := backend.executeSubagentToolPrepared(t.Context(), "parent-1", request, nil, nil, core.PeerEvidenceFromMailbox(false), nil)
	if answer.IsError {
		t.Fatal(answer.Message)
	}
	exports.mu.Lock()
	checkins := append([]string(nil), exports.checkins...)
	exports.mu.Unlock()
	if len(checkins) != 0 {
		t.Fatalf("checkins = %v", checkins)
	}
	var result map[string]any
	if err := json.Unmarshal([]byte(answer.Message), &result); err != nil {
		t.Fatal(err)
	}
	if result["via"] != "mailbox" || result["mailbox_delivery"] != "turn_boundary" || result["note"] != "If the recipient is working, delivery is deferred until its current turn ends." {
		t.Fatalf("result = %v", result)
	}
	pending, err := store.PendingMailboxEvents(10)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 1 || pending[0].TargetSessionID != "peer-1" || !pending[0].Unpark {
		t.Fatalf("pending = %#v", pending)
	}
	var event core.MailboxEvent
	if err := json.Unmarshal([]byte(pending[0].EventJSON), &event); err != nil {
		t.Fatal(err)
	}
	want := core.MailboxEventBodySessionMessage{From: core.Sender{Type: core.SenderSession, ID: "parent-1", Title: "parent"}, Text: "Please check the retry path."}
	if event.Source != "session_message" || !event.Wake || !reflect.DeepEqual(event.Body, want) {
		t.Fatalf("event = %#v", event)
	}
	rendered := core.RenderMailboxEvent(&event)
	for _, text := range []string{"Message from session \"parent\" (parent-1):", "session_id parent-1", "Please check the retry path."} {
		if !strings.Contains(rendered, text) {
			t.Fatalf("rendered = %q", rendered)
		}
	}
}

func TestPeerAcceptedSessionMessageBypassesTheStartupQueue(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	storeParentAndChild(t, "child-1")
	parent := apiParentRecord("parent-1", "parent")
	parent.State = core.SessionStateProvisioning
	parent.NoGithubEvents = true
	if err := store.SaveSession(&parent); err != nil {
		t.Fatal(err)
	}
	step, err := json.Marshal(store.StartupStepApiPrompt{Text: "boot"})
	if err != nil {
		t.Fatal(err)
	}
	group := "api-startup-parent-1"
	if _, err := store.EnqueueStartupDeliveries([]store.StartupDelivery{{SessionID: "parent-1", CommandID: "api-startup-parent-1-prompt", StepJSON: string(step), Phase: "pending", GroupID: &group}}); err != nil {
		t.Fatal(err)
	}
	view := continuationTestView("parent-1", false)
	protocol := core.RelaySessionMessageProtocol
	view.Snapshot.Operational.Mut().RelayProtocolVersion = &protocol
	script := &parkingScript{submitted: async.NewUnbounded[parkingSubmission]()}
	session := &parkingScriptedSession{parkingViewSession: parkingViewSession{id: "parent-1", view: view}, script: script, ordinal: 9}
	backend := NewApiBackend(client.NewSessionControl(parkingScriptedControl{session: session}), func(string) (core.SessionState, bool) { return core.SessionStateRunning, true }, newParkingTestExports(core.SessionStateRunning, nil, true))
	startupMessages := func() int {
		t.Helper()
		rows, err := store.LoadStartupDeliveries()
		if err != nil {
			t.Fatal(err)
		}
		count := 0
		for _, row := range rows {
			step, err := store.UnmarshalStartupStep([]byte(row.StepJSON))
			if err != nil {
				t.Fatal(err)
			}
			if _, ok := step.(store.StartupStepSessionMessage); row.SessionID == "parent-1" && ok {
				count++
			}
		}
		return count
	}
	delivery, err := backend.deliverSessionMessage(t.Context(), "child-1", "parent-1", "the report", "peer-accepted-startup", 7, core.PeerEvidenceFromMailbox(true))
	if err != nil || delivery.Via != "mailbox" {
		t.Fatalf("delivery = %#v, %v", delivery, err)
	}
	if n := startupMessages(); n != 0 {
		t.Fatalf("startup messages = %d", n)
	}
	pending, err := store.PendingMailboxEvents(10)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, row := range pending {
		if row.EventKey == "session-message-peer-accepted-startup" {
			found = true
		}
	}
	if !found {
		t.Fatalf("pending = %#v", pending)
	}
	control, err := backend.deliverSessionMessage(t.Context(), "child-1", "parent-1", "not delivered yet", "startup-control", 8, core.PeerEvidenceFromMailbox(false))
	if err != nil || control.Via != "queued" {
		t.Fatalf("control = %#v, %v", control, err)
	}
	if n := startupMessages(); n != 1 {
		t.Fatalf("startup messages = %d", n)
	}
}

func TestSendMessageToParkedTopLevelWithoutProtocolUsesDurableMailbox(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	storeParentAndChild(t, "child-1")
	peer := apiParentRecord("peer-1", "peer")
	peer.State = core.SessionStateParked
	if err := store.SaveSession(&peer); err != nil {
		t.Fatal(err)
	}
	exports := newParkingTestExports(core.SessionStateRunning, nil, true)
	exports.records[peer.ID] = peer
	backend := parkingTestBackend(exports)
	result, err := backend.deliverSessionMessage(t.Context(), "parent-1", peer.ID, "wake up", "parked-peer", 7, core.PeerEvidenceFromMailbox(false))
	if err != nil {
		t.Fatal(err)
	}
	if result.Via != "mailbox" || result.TurnID != nil {
		t.Fatalf("delivery = %#v", result)
	}
	pending, err := store.PendingMailboxEvents(10)
	if err != nil || len(pending) != 1 || pending[0].TargetSessionID != peer.ID || !pending[0].Unpark {
		t.Fatalf("pending = %#v, %v", pending, err)
	}
}
