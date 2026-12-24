package daemon

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

type startupMessageFixture struct {
	command, text string
	created       uint64
	group         *string
}

func startupMessagesFixture(t *testing.T, id string) []startupMessageFixture {
	t.Helper()
	rows, err := store.LoadStartupDeliveries()
	if err != nil {
		t.Fatal(err)
	}
	var messages []startupMessageFixture
	for _, row := range rows {
		step, err := store.UnmarshalStartupStep([]byte(row.StepJSON))
		if err != nil {
			t.Fatal(err)
		}
		if message, ok := step.(store.StartupStepSessionMessage); ok && row.SessionID == id {
			messages = append(messages, startupMessageFixture{row.CommandID, message.Text, message.CreatedAtMs, message.WaitedOnGroup})
		}
	}
	return messages
}
func TestSendMessageWhileStartingIsQueuedOnce(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	parent := apiParentRecord("parent-1", "parent")
	if err := store.SaveSession(&parent); err != nil {
		t.Fatal(err)
	}
	peer := apiParentRecord("peer-1", "peer")
	peer.NoGithubEvents = true
	if err := store.SaveSession(&peer); err != nil {
		t.Fatal(err)
	}
	provisioning := apiParentRecord("peer-2", "peer")
	provisioning.State = core.SessionStateProvisioning
	provisioning.NoGithubEvents = true
	if err := store.SaveSession(&provisioning); err != nil {
		t.Fatal(err)
	}
	boot, err := json.Marshal(store.StartupStepApiPrompt{Text: "boot"})
	if err != nil {
		t.Fatal(err)
	}
	group := "api-startup-peer-1"
	if _, err := store.EnqueueStartupDeliveries([]store.StartupDelivery{{SessionID: "peer-1", CommandID: "api-startup-peer-1-prompt", StepJSON: string(boot), Phase: "pending", GroupID: &group}}); err != nil {
		t.Fatal(err)
	}
	exports := newParkingTestExports(core.SessionStateRunning, nil, true)
	exports.protocol = core.RelaySessionMessageProtocol
	backend, delivered := parkedScriptedBackend(exports, "peer-1")
	send := func(id, target, text string, at int64) core.SubagentToolResult {
		return backend.executeSubagentToolPrepared(t.Context(), "parent-1", core.SubagentToolRequest{RequestID: id, CreatedAtMs: at, Action: core.SubagentToolActionSendMessage{ChildSessionID: target, Message: text}}, nil, nil, core.PeerEvidenceFromMailbox(false), nil)
	}
	parse := func(answer core.SubagentToolResult) map[string]any {
		t.Helper()
		var result map[string]any
		if err := json.Unmarshal([]byte(answer.Message), &result); err != nil {
			t.Fatal(err)
		}
		return result
	}
	first := send("while-starting-1", "peer-1", "context for the first turn", 10)
	if first.IsError {
		t.Fatal(first.Message)
	}
	result := parse(first)
	if result["via"] != "queued" || result["status"] != "queued" || result["note"] != queuedUntilStartupNote || result["turn_id"] != nil {
		t.Fatalf("result = %v", result)
	}
	pending, err := store.PendingMailboxEvents(10)
	if err != nil || len(pending) != 0 {
		t.Fatalf("pending = %#v, %v", pending, err)
	}
	if _, ok, _ := delivered.submitted.TryRecv(); ok {
		t.Fatal("prompt delivered before startup")
	}
	retry := send("while-starting-1", "peer-1", "context for the first turn", 99)
	if retry.IsError || parse(retry)["via"] != "queued" {
		t.Fatalf("retry = %#v", retry)
	}
	held := startupMessagesFixture(t, "peer-1")
	if len(held) != 1 || held[0].text != "context for the first turn" || held[0].created != 10 || held[0].group == nil || *held[0].group != group {
		t.Fatalf("held = %#v", held)
	}
	conflict := send("while-starting-1", "peer-1", "a different message", 100)
	if !conflict.IsError {
		t.Fatal(conflict.Message)
	}
	problem, ok := parse(conflict)["error"].(string)
	if !ok || !strings.Contains(problem, "different payload") || len(startupMessagesFixture(t, "peer-1")) != 1 {
		t.Fatalf("conflict = %#v", conflict)
	}
	step, err := store.LoadStartupDelivery(held[0].command)
	if err != nil || step == nil {
		t.Fatalf("step = %#v, %v", step, err)
	}
	undelivered, err := core.SerdeJSON(core.MailboxEvent{
		Key: "undelivered", Source: "startup", Wake: true,
		Body: core.MailboxEventBodyPlainText{Text: "not delivered"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.FailSessionMessageStep(step.CommandID, "the message was not delivered: the session is Error",
		"undelivered", "no-such-sender", string(undelivered)); err != nil {
		t.Fatal(err)
	}
	if _, err := store.PruneSettledStartupDeliveries(); err != nil {
		t.Fatal(err)
	}
	refused := send("while-starting-1", "peer-1", "context for the first turn", 101)
	if !refused.IsError {
		t.Fatal(refused.Message)
	}
	problem, ok = parse(refused)["error"].(string)
	if !ok || !strings.Contains(problem, "was not delivered") {
		t.Fatalf("refused = %#v", refused)
	}
	provisioned := send("while-provisioning-1", "peer-2", "before the actor exists", 11)
	if provisioned.IsError {
		t.Fatal(provisioned.Message)
	}
	result = parse(provisioned)
	if result["via"] != "queued" || result["session_id"] != "peer-2" {
		t.Fatalf("provisioned = %v", result)
	}
	held = startupMessagesFixture(t, "peer-2")
	if len(held) != 1 || held[0].text != "before the actor exists" || held[0].group != nil {
		t.Fatalf("held = %#v", held)
	}
	pending, err = store.PendingMailboxEvents(10)
	if err != nil || len(pending) != 0 {
		t.Fatalf("pending = %#v, %v", pending, err)
	}
}
