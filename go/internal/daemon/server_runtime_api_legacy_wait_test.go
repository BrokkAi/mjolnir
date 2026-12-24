package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func TestLegacyWorkerWaitRequestsAnswerImmediatelyWithoutMarkingReports(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	storeParentAndChild(t, "child-1")
	recordFinishedChildFixture(t, "child-1", "task-1", "ready report", 3, 9, 7)
	backend, _ := activeReportBackend(nil)
	for _, spec := range []struct{ id, wire string }{{"old-wait", "wait_agents"}, {"old-await", "await_children"}} {
		raw, err := json.Marshal(map[string]any{"request_id": spec.id, "created_at_ms": 1, "action": map[string]any{"action": spec.wire}})
		if err != nil {
			t.Fatal(err)
		}
		var request core.SubagentToolRequest
		if err := json.Unmarshal(raw, &request); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		answer, err := backend.executeSubagentToolDurableWithPeer(ctx, "parent-1", request, core.PeerEvidenceFromMailbox(false), nil)
		cancel()
		if err != nil || answer.result.IsError {
			t.Fatalf("answer = %#v, %v", answer, err)
		}
		var payload map[string]any
		if err := json.Unmarshal([]byte(answer.result.Message), &payload); err != nil {
			t.Fatal(err)
		}
		next, ok := payload["next_action"].(string)
		if payload["status"] != "reports_arrive_as_messages" || !ok || !strings.Contains(next, "end your turn") {
			t.Fatalf("payload = %v", payload)
		}
		prepared, stored, err := store.LoadDelegation("parent-1", spec.id)
		if err != nil || answer.persisted || prepared != nil || stored != nil {
			t.Fatalf("a wait has no effect to record, but left %#v, %#v, %v", prepared, stored, err)
		}
		child, err := store.LoadSubagent("child-1")
		if err != nil || child == nil || child.ReportedFinish != nil {
			t.Fatalf("child = %#v, %v", child, err)
		}
		request.RequestID = fmt.Sprintf("recover-%s", spec.id)
		if _, err := store.PrepareDelegation("parent-1", store.PreparedDelegation{Request: request}); err != nil {
			t.Fatal(err)
		}
		if err := store.RecordDelegationResult("parent-1", core.SubagentToolResult{RequestID: request.RequestID, CompletedAtMs: 1, Message: "old wait answer"}); err != nil {
			t.Fatal(err)
		}
		recovered, err := backend.executeSubagentToolDurableWithPeer(t.Context(), "parent-1", request, core.PeerEvidenceFromMailbox(false), nil)
		if err != nil {
			t.Fatal(err)
		}
		var replay map[string]any
		if err := json.Unmarshal([]byte(recovered.result.Message), &replay); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(replay, payload) {
			t.Fatalf("recovered = %v, want %v", replay, payload)
		}
		_, retained, err := store.LoadDelegation("parent-1", request.RequestID)
		if err != nil || retained == nil {
			t.Fatalf("retained = %#v, %v", retained, err)
		}
		var durable map[string]any
		if err := json.Unmarshal([]byte(retained.Result.Message), &durable); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(durable, payload) {
			t.Fatalf("durable = %v", durable)
		}
	}
	if err := backend.reconcileParentReports(t.Context(), "parent-1"); err != nil {
		t.Fatal(err)
	}
	events, err := store.PendingMailboxEvents(10)
	if err != nil || len(events) != 1 || !strings.Contains(events[0].EventJSON, "ready report") {
		t.Fatalf("events = %#v, %v", events, err)
	}
}
