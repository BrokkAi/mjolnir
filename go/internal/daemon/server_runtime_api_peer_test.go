package daemon

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/server"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func TestPeerRefusalKeepsCommittedMailboxRouteWithoutTargetActor(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	storeParentAndChild(t, "child-1")
	peer := apiParentRecord("peer-1", "peer")
	if err := store.SaveSession(&peer); err != nil {
		t.Fatal(err)
	}
	backend := parkingTestBackend(newParkingTestExports(core.SessionStateRunning, nil, true))
	delivery, err := backend.deliverSessionMessage(t.Context(), "parent-1", "peer-1", "message", "peer-refused-route", 1, core.PeerEvidence{Mailbox: true, MayHaveDelivered: false})
	if err != nil {
		t.Fatal(err)
	}
	if delivery.Via != "mailbox" {
		t.Fatalf("delivery = %#v", delivery)
	}
	exists, err := store.MailboxEventExists("session-message-peer-refused-route")
	if err != nil || !exists {
		t.Fatalf("event exists = %v, %v", exists, err)
	}
	next, err := store.NextStartupDelivery("peer-1")
	if err != nil || next != nil {
		t.Fatalf("startup delivery = %#v, %v", next, err)
	}
}

func TestSubagentMessageResultReportsDestroyedPeerInEveryOrder(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	storeParentAndChild(t, "child-1")
	backend := parkingTestBackend(newParkingTestExports(core.SessionStateRunning, nil, true))
	accepted := core.PeerEvidence{Mailbox: true, MayHaveDelivered: true}
	refused := core.PeerEvidence{Mailbox: true, MayHaveDelivered: false}
	for _, spec := range []struct {
		target                      string
		destroyBefore, deleteBefore bool
	}{{"deleted-peer", false, true}, {"destroyed-peer", true, false}, {"destroyed-later", false, false}, {"deleted-later", false, false}} {
		peer := apiParentRecord(spec.target, "peer")
		if err := store.SaveSession(&peer); err != nil {
			t.Fatal(err)
		}
		if spec.deleteBefore {
			if err := store.DeleteSession(spec.target); err != nil {
				t.Fatal(err)
			}
		}
		if spec.destroyBefore {
			peer.State = core.SessionStateDestroyedWithDataLoss
			if err := store.SaveLifecycleSession(&peer); err != nil {
				t.Fatal(err)
			}
		}
		request := spec.target + "-request"
		delivery, err := backend.deliverSessionMessage(t.Context(), "parent-1", spec.target, "hello", request, 1, accepted)
		if err != nil {
			t.Fatal(err)
		}
		wire, err := json.Marshal(delivery)
		if err != nil {
			t.Fatal(err)
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(wire, &fields); err != nil {
			t.Fatal(err)
		}
		if _, ok := fields["uncertain_reason"]; ok {
			t.Fatalf("wire = %s", wire)
		}
		var decoded server.SessionMessageResponse
		if err := json.Unmarshal(wire, &decoded); err != nil {
			t.Fatal(err)
		}
		if decoded.UncertainReason != nil {
			t.Fatalf("decoded = %#v", decoded)
		}
		if spec.target == "destroyed-later" {
			peer.State = core.SessionStateDestroyedWithDataLoss
			if err := store.SaveLifecycleSession(&peer); err != nil {
				t.Fatal(err)
			}
		} else if spec.target == "deleted-later" {
			if err := store.DeleteSession(spec.target); err != nil {
				t.Fatal(err)
			}
		}
		value, err := subagentMessageResult(t.Context(), delivery, request)
		if err != nil {
			t.Fatal(err)
		}
		encoded, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		var result map[string]any
		if err := json.Unmarshal(encoded, &result); err != nil {
			t.Fatal(err)
		}
		note, ok := result["note"].(string)
		if result["status"] != "uncertain" || !ok || !strings.Contains(note, "do not automatically resend") {
			t.Fatalf("%s result = %v", spec.target, result)
		}
		if _, err := backend.deliverSessionMessage(t.Context(), "parent-1", spec.target, "hello", spec.target+"-refused", 1, refused); err == nil {
			t.Fatalf("%s refusal accepted", spec.target)
		}
	}
	for _, id := range []string{"abcdef01111111111111111111111111", "abcdef01222222222222222222222222"} {
		peer := apiParentRecord(id, "peer")
		if err := store.SaveSession(&peer); err != nil {
			t.Fatal(err)
		}
	}
	for _, target := range []string{"abcdef01", "parent-1"} {
		if _, err := backend.deliverSessionMessage(t.Context(), "parent-1", target, "hello", target, 1, accepted); err == nil {
			t.Fatalf("target %s accepted", target)
		}
	}
	child, err := store.LoadSessionRecord("child-1")
	if err != nil || child == nil {
		t.Fatalf("child = %#v, %v", child, err)
	}
	child.State = core.SessionStateDestroyedWithDataLoss
	if err := store.SaveLifecycleSession(child); err != nil {
		t.Fatal(err)
	}
	delivery, err := backend.deliverToOwnChild(t.Context(), "child-1", "hello", "child-destroyed", 1, accepted)
	if err != nil {
		t.Fatal(err)
	}
	value, err := subagentMessageResult(t.Context(), delivery, "child-destroyed")
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	var result map[string]any
	if err := json.Unmarshal(encoded, &result); err != nil {
		t.Fatal(err)
	}
	if result["status"] != "uncertain" {
		t.Fatalf("child result = %v", result)
	}
}

func TestDeletedChildPeerCatchupKeepsOriginalEventKey(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	const child = "aabbccddeeff00112233445566778899"
	storeParentAndChild(t, child)
	if err := store.DeleteSession(child); err != nil {
		t.Fatal(err)
	}
	relation, err := store.LoadSubagent(child)
	if err != nil || relation != nil {
		t.Fatalf("relation = %#v, %v", relation, err)
	}
	backend := parkingTestBackend(newParkingTestExports(core.SessionStateRunning, nil, true))
	request := core.SubagentToolRequest{RequestID: "deleted-child-request", CreatedAtMs: 1, Action: core.SubagentToolActionSendMessage{ChildSessionID: child, Message: "hello"}}
	key := core.ParentMessageEventKey(request.RequestID)
	response, err := backend.executeSubagentToolDurableWithPeer(t.Context(), "parent-1", request, core.PeerEvidence{Mailbox: true, MayHaveDelivered: true}, &key)
	if err != nil {
		t.Fatal(err)
	}
	if response.result.IsError {
		t.Fatal(response.result.Message)
	}
	var value map[string]any
	if err := json.Unmarshal([]byte(response.result.Message), &value); err != nil {
		t.Fatal(err)
	}
	if value["status"] != "uncertain" || value["event_key"] != key || value["child_session_id"] != child {
		t.Fatalf("result = %v", value)
	}
}

func TestSubagentInputPeerRefusalNeverBypassesStoppedRecipients(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	storeParentAndChild(t, "child-1")
	child, err := store.LoadSessionRecord("child-1")
	if err != nil || child == nil {
		t.Fatalf("child = %#v, %v", child, err)
	}
	child.State = core.SessionStateStopped
	if err := store.SaveSuspendedSession(child); err != nil {
		t.Fatal(err)
	}
	peer := apiParentRecord("peer-1", "peer")
	peer.State = core.SessionStateStopped
	if err := store.SaveSession(&peer); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveSuspendedSession(&peer); err != nil {
		t.Fatal(err)
	}
	backend := parkingTestBackend(newParkingTestExports(core.SessionStateStopped, nil, true))
	refused := core.PeerEvidence{Mailbox: true, MayHaveDelivered: false}
	accepted := core.PeerEvidence{Mailbox: true, MayHaveDelivered: true}
	if _, err := backend.deliverToOwnChild(t.Context(), "child-1", "x", "refused-child", 1, refused); err == nil {
		t.Fatal("stopped child accepted refused attempt")
	}
	if _, err := backend.deliverSessionMessage(t.Context(), "parent-1", "peer-1", "x", "refused-peer", 1, refused); err == nil {
		t.Fatal("stopped peer accepted refused attempt")
	}
	c, err := backend.deliverToOwnChild(t.Context(), "child-1", "x", "accepted-child", 1, accepted)
	if err != nil || c.Via != "mailbox" {
		t.Fatalf("child delivery = %#v, %v", c, err)
	}
	p, err := backend.deliverSessionMessage(t.Context(), "parent-1", "peer-1", "x", "accepted-peer", 1, accepted)
	if err != nil || p.Via != "mailbox" {
		t.Fatalf("peer delivery = %#v, %v", p, err)
	}
	_, uncertainty, err := store.MailboxDeliveryStateAndUncertainty("child-1", "subagent-message-accepted-child")
	if err != nil || uncertainty == nil {
		t.Fatalf("child uncertainty = %v, %v", uncertainty, err)
	}
	_, uncertainty, err = store.MailboxDeliveryStateAndUncertainty("peer-1", "session-message-accepted-peer")
	if err != nil || uncertainty != nil {
		t.Fatalf("peer uncertainty = %v, %v", uncertainty, err)
	}
	if err := store.PromoteDurableCloseKind("peer-1"); err != nil {
		t.Fatal(err)
	}
	p, err = backend.deliverSessionMessage(t.Context(), "parent-1", "peer-1", "x", "closed-peer", 1, accepted)
	if err != nil || p.Via != "mailbox" {
		t.Fatalf("closed delivery = %#v, %v", p, err)
	}
	_, uncertainty, err = store.MailboxDeliveryStateAndUncertainty("peer-1", "session-message-closed-peer")
	if err != nil || uncertainty == nil {
		t.Fatalf("closed uncertainty = %v, %v", uncertainty, err)
	}
	destroyed, err := store.LoadSessionRecord("peer-1")
	if err != nil || destroyed == nil {
		t.Fatalf("peer = %#v, %v", destroyed, err)
	}
	destroyed.State = core.SessionStateDestroyedWithDataLoss
	if err := store.SaveLifecycleSession(destroyed); err != nil {
		t.Fatal(err)
	}
	p, err = backend.deliverSessionMessage(t.Context(), "parent-1", "peer-1", "x", "destroyed-peer", 1, accepted)
	if err != nil || p.Via != "mailbox" || p.Note == nil || !strings.Contains(*p.Note, "uncertain") {
		t.Fatalf("destroyed delivery = %#v, %v", p, err)
	}
	exists, err := store.MailboxEventExists("session-message-destroyed-peer")
	if err != nil || exists {
		t.Fatalf("destroyed event = %v, %v", exists, err)
	}
	if _, err := backend.deliverSessionMessage(t.Context(), "parent-1", "peer-1", "x", "refused-destroyed", 1, refused); err == nil {
		t.Fatal("destroyed peer accepted refused attempt")
	}
	destroyedChild, err := store.LoadSessionRecord("child-1")
	if err != nil || destroyedChild == nil {
		t.Fatalf("child = %#v, %v", destroyedChild, err)
	}
	destroyedChild.State = core.SessionStateDestroyedWithDataLoss
	if err := store.SaveLifecycleSession(destroyedChild); err != nil {
		t.Fatal(err)
	}
	c, err = backend.deliverToOwnChild(t.Context(), "child-1", "x", "destroyed-child", 1, accepted)
	if err != nil || c.Via != "mailbox" || c.Note == nil || !strings.Contains(*c.Note, "uncertain") {
		t.Fatalf("destroyed child delivery = %#v, %v", c, err)
	}
	for _, key := range []string{"subagent-message-refused-child", "session-message-refused-peer"} {
		exists, err := store.MailboxEventExists(key)
		if err != nil || exists {
			t.Fatalf("event %s exists = %v, %v", key, exists, err)
		}
	}
}
