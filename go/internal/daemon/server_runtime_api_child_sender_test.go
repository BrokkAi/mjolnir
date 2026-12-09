package daemon

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// Hard-won: 2f18a1e20: managed-child messages could be sent but recipients could not reply.
func TestSendMessageAcceptsChildSendersButPreservesRecipientRefusals(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	storeParentAndChild(t, "child-1")
	stopped := apiParentRecord("stopped-peer", "peer")
	stopped.State = core.SessionStateStopped
	if err := store.SaveSession(&stopped); err != nil {
		t.Fatal(err)
	}
	peer := apiParentRecord("peer-1", "peer")
	if err := store.SaveSession(&peer); err != nil {
		t.Fatal(err)
	}
	exports := newParkingTestExports(core.SessionStateRunning, nil, true)
	exports.protocol = core.RelaySessionMessageProtocol
	backend, delivered := parkedScriptedBackend(exports, "peer-1")
	for _, spec := range []struct{ sender, target, expected string }{{"parent-1", "stopped-peer", "stopped (suspended)"}, {"parent-1", "parent-1", "itself"}, {"child-1", "child-1", "itself"}, {"parent-1", "missing-peer", "does not exist or was destroyed"}} {
		request := core.SubagentToolRequest{RequestID: "refused-" + spec.target, CreatedAtMs: core.EpochMillis(), Action: core.SubagentToolActionSendMessage{ChildSessionID: spec.target, Message: "hello"}}
		answer := backend.executeSubagentToolPrepared(t.Context(), spec.sender, request, nil, nil, core.PeerEvidenceFromMailbox(false), nil)
		if !answer.IsError || !strings.Contains(answer.Message, spec.expected) {
			t.Fatalf("%s -> %s: %#v", spec.sender, spec.target, answer)
		}
	}
	pending, err := store.PendingMailboxEvents(10)
	if err != nil || len(pending) != 0 {
		t.Fatalf("pending = %#v, %v", pending, err)
	}
	sent, err := backend.DeliverMessage(t.Context(), "child-1", "peer-1", "hello", "child-sender", core.EpochMillis())
	if err != nil || sent.Via != "mailbox" {
		t.Fatalf("sent = %#v, %v", sent, err)
	}
	pending, err = store.PendingMailboxEvents(10)
	if err != nil || len(pending) != 1 {
		t.Fatalf("pending = %#v, %v", pending, err)
	}
	var event core.MailboxEvent
	if err := json.Unmarshal([]byte(pending[0].EventJSON), &event); err != nil {
		t.Fatal(err)
	}
	body, ok := event.Body.(core.MailboxEventBodySessionMessage)
	if !ok || body.From.Type != core.SenderSession || body.From.ID != "child-1" {
		t.Fatalf("event = %#v", event)
	}
	parked := apiParentRecord("child-1", "helper")
	parked.State = core.SessionStateParked
	if err := store.SaveSession(&parked); err != nil {
		t.Fatal(err)
	}
	exports.setChildState(core.SessionStateParked)
	replyBackend, _ := parkedScriptedBackend(exports, "child-1")
	reply, err := replyBackend.DeliverMessage(t.Context(), "peer-1", "child-1", "Here is the answer.", "peer-reply", core.EpochMillis())
	if err != nil || reply.Via != "mailbox" || exports.unparks.Load() != 1 {
		t.Fatalf("reply = %#v, unparks %d, %v", reply, exports.unparks.Load(), err)
	}
	nested, err := store.LoadSubagent("child-1")
	if err != nil || nested == nil {
		t.Fatalf("relation = %#v, %v", nested, err)
	}
	nested.Kind = core.SubagentKindReviewer
	nested.ChildSessionID = "nested-reviewer"
	nested.ParentSessionID = "child-1"
	nested.RequestKey = "nested-message-reviewer"
	reviewer := apiParentRecord("nested-reviewer", "reviewer")
	if err := store.SaveSubagentSession(&reviewer, nested); err != nil {
		t.Fatal(err)
	}
	if _, err := replyBackend.DeliverMessage(t.Context(), "nested-reviewer", "child-1", "A question for my parent.", "reviewer-parent-message", core.EpochMillis()); err != nil {
		t.Fatal(err)
	}
	for _, spec := range []struct{ key, sender string }{{"session-message-peer-reply", "peer-1"}, {"session-message-reviewer-parent-message", "nested-reviewer"}} {
		pending, err := store.PendingMailboxEvents(10)
		if err != nil {
			t.Fatal(err)
		}
		var found bool
		for _, row := range pending {
			if row.EventKey != spec.key {
				continue
			}
			found = true
			if row.TargetSessionID != "child-1" || !row.Unpark {
				t.Fatalf("row = %#v", row)
			}
			if err := json.Unmarshal([]byte(row.EventJSON), &event); err != nil {
				t.Fatal(err)
			}
			body, ok := event.Body.(core.MailboxEventBodySessionMessage)
			if !ok || body.From.Type != core.SenderSession || body.From.ID != spec.sender {
				t.Fatalf("event = %#v", event)
			}
		}
		if !found {
			t.Fatalf("key %s absent", spec.key)
		}
	}
	if _, ok, _ := delivered.submitted.TryRecv(); ok {
		t.Fatal("unexpected prompt turn")
	}
}

func TestSendMessageNamesTheSenderAsTheSessionListDoes(t *testing.T) {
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
	exports.protocol = core.RelaySessionMessageProtocol
	backend, _ := parkedScriptedBackend(exports, "peer-1")
	senderName := func(id string) string {
		t.Helper()
		request := core.SubagentToolRequest{RequestID: id, CreatedAtMs: core.EpochMillis(), Action: core.SubagentToolActionSendMessage{ChildSessionID: "peer-1", Message: "hello"}}
		answer := backend.executeSubagentToolPrepared(t.Context(), "parent-1", request, nil, nil, core.PeerEvidenceFromMailbox(false), nil)
		if answer.IsError {
			t.Fatal(answer.Message)
		}
		pending, err := store.PendingMailboxEvents(10)
		if err != nil {
			t.Fatal(err)
		}
		for _, row := range pending {
			var event core.MailboxEvent
			if err := json.Unmarshal([]byte(row.EventJSON), &event); err != nil {
				t.Fatal(err)
			}
			if event.Key == "session-message-"+id {
				body, ok := event.Body.(core.MailboxEventBodySessionMessage)
				if !ok || body.From.Type != core.SenderSession || body.From.ID != "parent-1" {
					t.Fatalf("event = %#v", event)
				}
				return body.From.Title
			}
		}
		t.Fatal("message not queued")
		return ""
	}
	parent := apiParentRecord("parent-1", "parent")
	parent.Title = "Fix the parser\n\n" + strings.Repeat("The prompt goes on for paragraphs. ", 20)
	if err := store.SaveSession(&parent); err != nil {
		t.Fatal(err)
	}
	name := senderName("sender-created-with")
	if strings.Contains(name, "\n") || !strings.HasPrefix(name, "Fix the parser The prompt goes on") || !strings.HasSuffix(name, "…") || len([]rune(name)) > core.MessageNameChars {
		t.Fatalf("created name = %q", name)
	}
	harness := "Harness name"
	parent.ACPSessionTitle = &harness
	if err := store.SaveSession(&parent); err != nil {
		t.Fatal(err)
	}
	if name := senderName("sender-harness"); name != "Harness name" {
		t.Fatalf("harness name = %q", name)
	}
	typed := "Typed name"
	parent.SessionTitleOverride = &typed
	if err := store.SaveSession(&parent); err != nil {
		t.Fatal(err)
	}
	if name := senderName("sender-typed"); name != "Typed name" {
		t.Fatalf("typed name = %q", name)
	}
}
