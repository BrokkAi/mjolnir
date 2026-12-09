package daemon

import (
	"encoding/json"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func enqueueParentFixture(t *testing.T, key, text string) {
	t.Helper()
	event := core.MailboxEvent{Key: key, Source: "parent", Wake: true, CreatedAtMs: 1, Body: core.MailboxEventBodyParentMessage{Text: text}}
	encoded, err := json.Marshal(event)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.EnqueueMailboxEvent(key, "child-1", string(encoded), true, true); err != nil {
		t.Fatal(err)
	}
}

// Hard-won: b0a5dd7c0: daemon replacement forgot mailbox routing for a recovered child create.
func TestRecoveredChildCreateQueuesNewMessagesBeforeAttachment(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	storeParentAndChild(t, "child-1")
	child, err := store.LoadSessionRecord("child-1")
	if err != nil || child == nil {
		t.Fatalf("child = %#v, %v", child, err)
	}
	child.State = core.SessionStateProvisioning
	if err := store.SaveStartupCleanupOutcome(child, false); err != nil {
		t.Fatal(err)
	}
	first, err := sessionruntime.SpawnSessionManager(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	registration, err := first.Control.RegisterStartingBlocking("child-1")
	if err != nil {
		t.Fatal(err)
	}
	if err := registration.Publish(); err != nil {
		t.Fatal(err)
	}
	request := core.SubagentToolRequest{RequestID: "before-daemon-replacement", CreatedAtMs: 1, Action: core.SubagentToolActionSendMessage{ChildSessionID: "child-1", Message: "queued context"}}
	backend := NewApiBackend(first.Control.Client(), func(string) (core.SessionState, bool) { return core.SessionStateRunning, true }, newParkingTestExports(core.SessionStateRunning, nil, true))
	delivery, err := backend.deliverSubagentInput(t.Context(), "child-1", "queued context", &request, core.PeerEvidenceFromMailbox(false))
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := delivery.(subagentInputDeliveryMailbox); !ok {
		t.Fatalf("delivery = %#v", delivery)
	}
	if err := first.Shutdown.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}
	intents, err := store.LoadSessionCreateIntents()
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, intent := range intents {
		if intent.SessionID == "child-1" {
			found = true
		}
	}
	if !found {
		t.Fatalf("intents = %#v", intents)
	}
	recovered, err := sessionruntime.SpawnSessionManager(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := recovered.Control.RestoreStarting(t.Context(), "child-1"); err != nil {
			t.Fatal(err)
		}
	}
	handle, err := recovered.Control.Client().FindSession(t.Context(), "child-1")
	if err != nil || handle != nil {
		t.Fatalf("handle = %#v, %v", handle, err)
	}
	backend = NewApiBackend(recovered.Control.Client(), func(string) (core.SessionState, bool) { return core.SessionStateRunning, true }, newParkingTestExports(core.SessionStateRunning, nil, true))
	followup := request
	followup.RequestID = "after-daemon-replacement"
	delivery, err = backend.deliverSubagentInput(t.Context(), "child-1", "new context", &followup, core.PeerEvidenceFromMailbox(false))
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := delivery.(subagentInputDeliveryMailbox); !ok {
		t.Fatalf("delivery = %#v", delivery)
	}
	pending, err := store.PendingMailboxEvents(10)
	if err != nil || len(pending) != 2 {
		t.Fatalf("pending = %#v, %v", pending, err)
	}
	for _, r := range []core.SubagentToolRequest{request, followup} {
		_, found, err := store.LoadPromptAcceptance("child-1", core.GeneratedPromptSubagentInputID(r.RequestID))
		if err != nil || found {
			t.Fatalf("acceptance = %v, %v", found, err)
		}
	}
	if err := recovered.Shutdown.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}
}

// Hard-won: 7b9292ec6: intermediate cleanup lost the queued message and launch registration before retry.
func TestStartupRetryPreservesParentMessageAndLaunchRegistration(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	manager, err := sessionruntime.SpawnSessionManager(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	held, err := manager.Control.RegisterStartingBlocking("child-1")
	if err != nil {
		t.Fatal(err)
	}
	storeParentAndChild(t, "child-1")
	if err := held.Publish(); err != nil {
		t.Fatal(err)
	}
	enqueueParentFixture(t, "subagent-message-retry", "survive retry")
	child, err := store.LoadSessionRecord("child-1")
	if err != nil || child == nil {
		t.Fatalf("child = %#v, %v", child, err)
	}
	child.State = core.SessionStateStartupCleanup
	failure := "pre-socket worker failure"
	child.LastError = &failure
	if err := store.SaveLifecycleSession(child); err != nil {
		t.Fatal(err)
	}
	check := func() {
		t.Helper()
		route, err := manager.Control.Client().ParentMessageRoute(t.Context(), "child-1")
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := route.(client.ParentMessageRouteStarting); !ok {
			t.Fatalf("route = %#v", route)
		}
	}
	check()
	child.State = core.SessionStateProvisioning
	child.LastError = nil
	if err := store.SaveStartupCleanupOutcome(child, false); err != nil {
		t.Fatal(err)
	}
	check()
	state, err := store.MailboxDeliveryStateOf("child-1", "subagent-message-retry")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := state.(store.MailboxDeliveryStatePending); !ok {
		t.Fatalf("state = %#v", state)
	}
	if err := manager.Shutdown.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}
}

// Hard-won: 7b9292ec6: an in-progress destroy masked a valid worker acceptance receipt.
func TestDestroyingPreservesWorkerMailboxAcceptance(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	storeParentAndChild(t, "child-1")
	enqueueParentFixture(t, "subagent-message-accepted", "accepted before teardown")
	begun, err := store.BeginMailboxAttempt("subagent-message-accepted", "worker-receipt", "test-attempt")
	if err != nil || !begun {
		t.Fatalf("begun = %v, %v", begun, err)
	}
	child, err := store.LoadSessionRecord("child-1")
	if err != nil || child == nil {
		t.Fatalf("child = %#v, %v", child, err)
	}
	child.State = core.SessionStateDestroying
	if err := store.SaveLifecycleSession(child); err != nil {
		t.Fatal(err)
	}
	if err := store.MarkMailboxEventAcceptedForAttempt("subagent-message-accepted", "worker-receipt", 42, "test-attempt"); err != nil {
		t.Fatal(err)
	}
	check := func() {
		t.Helper()
		state, err := store.MailboxDeliveryStateOf("child-1", "subagent-message-accepted")
		if err != nil {
			t.Fatal(err)
		}
		value, ok := state.(store.MailboxDeliveryStateAccepted)
		if !ok || value.Value != 42 {
			t.Fatalf("state = %#v", state)
		}
	}
	check()
	child.State = core.SessionStateError
	if err := store.SaveStartupCleanupOutcome(child, true); err != nil {
		t.Fatal(err)
	}
	check()
}

// Hard-won: 9674cd6aa: failed and removed children that never published a target leaked launch reservations.
func TestLaunchReservationReleasesOnPrecommitAbortAndTerminalPublication(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	manager, err := sessionruntime.SpawnSessionManager(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	registration, err := manager.Control.RegisterStartingBlocking("precommit-abort")
	if err != nil {
		t.Fatal(err)
	}
	route, err := manager.Control.Client().ParentMessageRoute(t.Context(), "precommit-abort")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := route.(client.ParentMessageRouteStarting); !ok {
		t.Fatalf("route = %#v", route)
	}
	registration.Close()
	route, err = manager.Control.Client().ParentMessageRoute(t.Context(), "precommit-abort")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := route.(client.ParentMessageRouteUnmanaged); !ok {
		t.Fatalf("route = %#v", route)
	}
	for _, spec := range []struct{ id, transition string }{{"child-after-handover", "after"}, {"child-before-handover", "before"}, {"child-removed", "removed"}} {
		registration, err := manager.Control.RegisterStartingBlocking(spec.id)
		if err != nil {
			t.Fatal(err)
		}
		storeParentAndChild(t, spec.id)
		if spec.transition == "after" {
			if err := registration.Publish(); err != nil {
				t.Fatal(err)
			}
			registration = nil
		}
		if spec.transition == "removed" {
			if err := store.DeleteSession(spec.id); err != nil {
				t.Fatal(err)
			}
		} else {
			child, err := store.LoadSessionRecord(spec.id)
			if err != nil || child == nil {
				t.Fatalf("child = %#v, %v", child, err)
			}
			child.State = core.SessionStateError
			failure := "launch never published a target"
			child.LastError = &failure
			if err := store.SaveStartupCleanupOutcome(child, true); err != nil {
				t.Fatal(err)
			}
		}
		if registration != nil {
			if err := registration.Publish(); err != nil {
				t.Fatal(err)
			}
		}
		route, err := manager.Control.Client().ParentMessageRoute(t.Context(), spec.id)
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := route.(client.ParentMessageRouteUnmanaged); !ok {
			t.Fatalf("%s route = %#v", spec.transition, route)
		}
	}
	if err := manager.Shutdown.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}
}
