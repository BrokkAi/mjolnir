//go:build unix

package daemon

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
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
