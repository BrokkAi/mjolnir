package daemon

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/BrokkAi/acp-go/jsonvalue"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

type failAfterRouteFixture struct {
	inner  client.SessionControl
	failed core.SessionRecord
}

func (f failAfterRouteFixture) Session(ctx context.Context, id string) (client.SessionHandle, error) {
	return f.inner.Session(ctx, id)
}
func (f failAfterRouteFixture) ParentMessageRoute(ctx context.Context, id string) (client.ParentMessageRoute, error) {
	route, err := f.inner.ParentMessageRoute(ctx, id)
	if err != nil {
		return nil, err
	}
	if err := store.SaveStartupCleanupOutcome(&f.failed, true, nil); err != nil {
		return nil, err
	}
	return route, nil
}

// Hard-won: 9674cd6aa: failed launches left acknowledged parent messages pending.
// Hard-won: 4e37c532c: recoverable Error lost queued work and terminal enqueue returned false success.
// Hard-won: 7b9292ec6: delayed enqueue missed final failed-startup archival.
func TestFailedStartupSettlesQueuedParentMessagesWithoutAttachment(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	manager, err := sessionruntime.SpawnSessionManager(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	registration, err := manager.Control.RegisterStartingBlocking("child-1")
	if err != nil {
		t.Fatal(err)
	}
	storeParentAndChild(t, "child-1")
	if err := registration.Publish(); err != nil {
		t.Fatal(err)
	}
	exports := newParkingTestExports(core.SessionStateRunning, nil, true)
	backend := NewApiBackend(manager.Control.Client(), func(string) (core.SessionState, bool) { return core.SessionStateRunning, true }, exports)
	request := core.SubagentToolRequest{RequestID: "before-startup-failure", CreatedAtMs: 1, Action: core.SubagentToolActionSendMessage{ChildSessionID: "child-1", Message: "context during provisioning"}}
	if _, err := backend.deliverSubagentInput(t.Context(), "child-1", "context during provisioning", &request, core.PeerEvidenceFromMailbox(false)); err != nil {
		t.Fatal(err)
	}
	child, err := store.LoadSessionRecord("child-1")
	if err != nil || child == nil {
		t.Fatalf("child = %#v, %v", child, err)
	}
	child.State = core.SessionStateError
	failure := "fixture provisioning failed before the worker started"
	child.LastError = &failure
	expected := "child startup failed: fixture provisioning failed before the worker started"
	late := NewApiBackend(client.NewSessionControl(failAfterRouteFixture{inner: manager.Control.Client(), failed: *child}), func(string) (core.SessionState, bool) { return core.SessionStateRunning, true }, exports)
	lateRequest := request
	lateRequest.RequestID = "after-startup-failure"
	if _, err := late.deliverSubagentInput(t.Context(), "child-1", "late context", &lateRequest, core.PeerEvidenceFromMailbox(false)); err == nil || !strings.Contains(err.Error(), expected) {
		t.Fatalf("late error = %v", err)
	}
	for _, key := range []string{"subagent-message-before-startup-failure", "subagent-message-after-startup-failure", "subagent-message-before-startup-failure"} {
		state, err := store.MailboxDeliveryStateOf("child-1", key)
		if err != nil {
			t.Fatal(err)
		}
		failed, ok := state.(store.MailboxDeliveryStateFailed)
		if !ok || failed.Value != expected {
			t.Fatalf("%s state = %#v", key, state)
		}
	}
	pending, err := store.PendingMailboxEvents(10)
	if err != nil || len(pending) != 0 {
		t.Fatalf("pending = %#v, %v", pending, err)
	}
	progress, err := backend.subagentInputProgress(t.Context(), "parent-1")
	if err != nil {
		t.Fatal(err)
	}
	entry := jsonvalue.Object{}
	progress.Annotate("child-1", &entry)
	raw, _ := entry.Get("message_deliveries")
	reports, ok := raw.([]any)
	if !ok || len(reports) != 2 {
		t.Fatalf("reports = %#v", raw)
	}
	for _, item := range reports {
		report := item.(jsonvalue.Object)
		status, _ := report.Get("status")
		reason, _ := report.Get("error")
		if status != "failed" || reason != expected {
			t.Fatalf("report = %#v", report)
		}
	}
	storeParentAndChild(t, "child-recoverable")
	event := core.MailboxEvent{Key: "subagent-message-recoverable-error", Source: "parent", Wake: true, CreatedAtMs: 3, Body: core.MailboxEventBodyParentMessage{Text: "keep for recovery"}}
	encoded, err := json.Marshal(event)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.EnqueueMailboxEvent(event.Key, "child-recoverable", string(encoded), true, true); err != nil {
		t.Fatal(err)
	}
	recoverable, err := store.LoadSessionRecord("child-recoverable")
	if err != nil || recoverable == nil {
		t.Fatalf("recoverable = %#v, %v", recoverable, err)
	}
	recoverable.State = core.SessionStateError
	message := "Restart was cancelled; the environment was retained"
	recoverable.LastError = &message
	if err := store.SaveLifecycleSession(recoverable); err != nil {
		t.Fatal(err)
	}
	check := func() {
		t.Helper()
		state, err := store.MailboxDeliveryStateOf("child-recoverable", event.Key)
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := state.(store.MailboxDeliveryStatePending); !ok {
			t.Fatalf("state = %#v", state)
		}
	}
	check()
	recoverable.State = core.SessionStateRunning
	recoverable.LastError = nil
	if err := store.SaveLifecycleSession(recoverable); err != nil {
		t.Fatal(err)
	}
	check()
	if err := manager.Shutdown.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}
}
