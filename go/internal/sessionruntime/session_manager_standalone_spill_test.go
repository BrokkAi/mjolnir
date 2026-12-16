// Port of turn_end_spills_bulk_details_and_late_updates_recover_full_inputs
// from mj-session-runtime/src/session_manager/tests.rs.

//go:build unix

package sessionruntime

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	acpschema "github.com/BrokkAi/acp-go/schema"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/transcript"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
)

func TestTurnEndSpillsBulkDetailsAndLateUpdatesRecoverFullInputs(t *testing.T) {
	const child = "MJ_TEST_TURN_END_TOOL_DETAIL_CHILD"
	if !smIsChild(child) {
		smRunInIsolatedChild(t, child, "TestTurnEndSpillsBulkDetailsAndLateUpdatesRecoverFullInputs")
		return
	}
	ctx := context.Background()
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	RegisterLeasedRelaySession()
	root := smRelayRoot(t)
	opened, err := worker.DurableRelayOpen(root, core.LeasedRelaySession, "1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	relay := &lockedRelay{relay: opened}
	relayClient, peer := relayAckRacePeer(t, relay, nil)
	target := LeasedRelayTarget(root)
	connection, err := connectStandaloneInner(ctx, &target, relayClient, nil)
	if err != nil {
		t.Fatal(err)
	}
	start := func(relay *worker.DurableRelay) {
		t.Helper()
		if _, err := relay.RecordObservation(core.RelayObservationHarnessTurnStarted{StartedAtMs: core.EpochMillis()}); err != nil {
			t.Fatal(err)
		}
	}
	settle := func() {
		t.Helper()
		relay.mu.Lock()
		defer relay.mu.Unlock()
		if _, err := relay.relay.RecordObservation(core.RelayObservationHarnessTurnSettled{}); err != nil {
			t.Fatal(err)
		}
	}
	load := func() *core.MaterializedSession {
		t.Helper()
		projection, err := store.LoadMaterializedSession(core.LeasedRelaySession)
		if err != nil || projection == nil {
			t.Fatalf("load the projection: %v, %v", projection, err)
		}
		return projection
	}
	bodyBytes := func(projection *core.MaterializedSession) int {
		t.Helper()
		total := 0
		for _, item := range projection.Transcript {
			encoded, err := core.SerdeJSON(item.Body)
			if err != nil {
				t.Fatal(err)
			}
			total += len(encoded)
		}
		return total
	}
	toolItem := func(projection *core.MaterializedSession, id string) core.TranscriptItem {
		t.Helper()
		for _, item := range projection.Transcript {
			if item.StableID == id {
				return *item
			}
		}
		t.Fatalf("no transcript item %q", id)
		return core.TranscriptItem{}
	}
	detail := func(item *core.TranscriptItem) core.TranscriptBody {
		t.Helper()
		body, err := store.ReadStoredToolDetail(core.LeasedRelaySession, item)
		if err != nil {
			t.Fatal(err)
		}
		return body
	}
	recordUpdate := func(relay *worker.DurableRelay, update map[string]any) {
		t.Helper()
		encoded, err := json.Marshal(update)
		if err != nil {
			t.Fatal(err)
		}
		var decoded acpschema.SessionUpdate
		if err := json.Unmarshal(encoded, &decoded); err != nil {
			t.Fatal(err)
		}
		if _, err := relay.RecordSessionUpdate(decoded); err != nil {
			t.Fatal(err)
		}
	}
	callField := func(body core.TranscriptBody, path ...any) any {
		t.Helper()
		tool, ok := body.(core.TranscriptBodyTool)
		if !ok {
			t.Fatalf("expected tool, got %T", body)
		}
		var value any
		if err := json.Unmarshal(tool.Call.Value(), &value); err != nil {
			t.Fatal(err)
		}
		for _, step := range path {
			switch step := step.(type) {
			case string:
				value = value.(map[string]any)[step]
			case int:
				value = value.([]any)[step]
			}
		}
		return value
	}

	output := strings.Repeat("large tool output\n", 8*1024)
	var patchText strings.Builder
	for i := range 8192 {
		fmt.Fprintf(&patchText, "+changed line %05d\n", i)
	}
	patch := patchText.String()
	input := strings.Repeat("x", 64*1024)
	func() {
		relay.mu.Lock()
		defer relay.mu.Unlock()
		start(relay.relay)
		for _, tool := range []struct{ id, status string }{{"finished", "completed"}, {"background", "in_progress"}} {
			recordUpdate(relay.relay, map[string]any{
				"sessionUpdate": "tool_call", "toolCallId": tool.id, "title": "Edit",
				"kind": "edit", "status": tool.status, "rawInput": map[string]any{"source": input},
				"content": []any{
					map[string]any{"type": "content", "content": map[string]any{"type": "text", "text": output}},
					map[string]any{"type": "diff", "path": "notes.txt", "newText": patch},
					map[string]any{"type": "terminal", "terminalId": tool.id + "-terminal"},
				},
			})
		}
		if _, err := relay.relay.RecordObservation(core.RelayObservationTerminalOutput{
			TerminalID: "parked",
			Output:     strings.Repeat("one\n", 64*1024),
			ExitCode:   func() *uint32 { code := uint32(1); return &code }(),
		}); err != nil {
			t.Fatal(err)
		}
	}()
	if _, err := connection.SyncInPlace(ctx); err != nil {
		t.Fatal(err)
	}
	before := load()
	fullFinished := toolItem(before, "tool:finished")
	if bodyBytes(before) <= 700*1024 {
		t.Fatalf("the unspilled projection is only %d bytes", bodyBytes(before))
	}
	settle()
	if _, err := connection.SyncInPlace(ctx); err != nil {
		t.Fatal(err)
	}

	firstIdle := load()
	finished := toolItem(firstIdle, "tool:finished")
	if !core.TranscriptBodyDetailTrimmed(finished.Body) {
		t.Fatal("the finished tool's detail was not trimmed at turn end")
	}
	if inMemory := toolItem(&connection.Materialized, "tool:finished"); !core.TranscriptBodyDetailTrimmed(inMemory.Body) {
		t.Fatal("the connection's own projection kept the finished tool's detail")
	}
	if spilled := detail(&finished); spilled == nil || !core.ValueEqual(spilled, fullFinished.Body) {
		t.Fatalf("the spilled detail %#v is not the full tool", spilled)
	}
	for _, id := range []string{"tool:background", "terminal:parked"} {
		item := toolItem(firstIdle, id)
		if !core.ValueEqual(item, toolItem(before, id)) {
			t.Fatalf("%s changed at turn end", id)
		}
		if spilled := detail(&item); spilled != nil {
			t.Fatalf("%s has a spilled detail: %#v", id, spilled)
		}
	}

	func() {
		relay.mu.Lock()
		defer relay.mu.Unlock()
		start(relay.relay)
		for _, update := range []map[string]any{
			{"sessionUpdate": "tool_call_update", "toolCallId": "finished", "title": "Late title"},
			{"sessionUpdate": "tool_call_update", "toolCallId": "background", "status": "failed"},
		} {
			recordUpdate(relay.relay, update)
		}
	}()
	if _, err := connection.SyncInPlace(ctx); err != nil {
		t.Fatal(err)
	}
	updated := toolItem(load(), "tool:finished")
	if core.TranscriptBodyDetailTrimmed(updated.Body) {
		t.Fatal("a late update left the finished tool trimmed")
	}
	if spilled := detail(&updated); spilled != nil {
		t.Fatalf("the upsert must invalidate the old pointer: %#v", spilled)
	}
	if title := callField(updated.Body, "title"); title != "Late title" {
		t.Fatalf("title = %v", title)
	}
	if source := callField(updated.Body, "rawInput", "source"); source != input {
		t.Fatal("the late update lost the raw input")
	}
	if text := callField(updated.Body, "content", 0, "content", "text"); text != output {
		t.Fatal("the late update lost the content")
	}

	settle()
	if _, err := connection.SyncInPlace(ctx); err != nil {
		t.Fatal(err)
	}
	after := load()
	if bodyBytes(after)*5 >= bodyBytes(before) {
		t.Fatalf("the spilled projection is %d bytes, not a fifth of %d", bodyBytes(after), bodyBytes(before))
	}
	finished = toolItem(after, "tool:finished")
	if !core.TranscriptBodyDetailTrimmed(finished.Body) {
		t.Fatal("the finished tool was not trimmed again")
	}
	if spilled := detail(&finished); spilled == nil || !core.ValueEqual(spilled, updated.Body) {
		t.Fatalf("the spilled detail %#v is not the updated tool", spilled)
	}
	parked := toolItem(after, "terminal:parked")
	if !core.TranscriptBodyDetailTrimmed(parked.Body) {
		t.Fatal("the parked terminal output was not trimmed")
	}
	if spilled := detail(&parked); spilled == nil || !core.ValueEqual(spilled, toolItem(before, "terminal:parked").Body) {
		t.Fatalf("the spilled detail %#v is not the full terminal output", spilled)
	}

	idle := *before
	idle.Execution = core.MaterializedExecutionStateIdle{}
	fullCanonical, err := transcript.CanonicalSessionFromMaterializedOwned(idle)
	if err != nil {
		t.Fatal(err)
	}
	compactCanonical, err := transcript.CanonicalSessionFromMaterializedOwned(*after)
	if err != nil {
		t.Fatal(err)
	}
	compactBytes, err := core.SerdeJSON(compactCanonical)
	if err != nil {
		t.Fatal(err)
	}
	fullBytes, err := core.SerdeJSON(fullCanonical)
	if err != nil {
		t.Fatal(err)
	}
	if len(compactBytes)*5 >= len(fullBytes) {
		t.Fatalf("the compact archive is %d bytes, not a fifth of %d", len(compactBytes), len(fullBytes))
	}
	restored, err := transcript.MaterializedSessionFromCanonical(core.LeasedRelaySession, &compactCanonical)
	if err != nil {
		t.Fatal(err)
	}
	if !core.ValueEqual(toolItem(&restored, "terminal:parked"), parked) {
		t.Fatal("restoring the archive changed the parked terminal output")
	}

	relay.mu.Lock()
	exitCode := uint32(23)
	_, err = relay.relay.RecordObservation(core.RelayObservationTerminalOutput{
		TerminalID: "finished-terminal",
		Output:     strings.Repeat("late error\n", 8*1024),
		ExitCode:   &exitCode,
	})
	relay.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := connection.SyncInPlace(ctx); err != nil {
		t.Fatal(err)
	}
	newlyTrimmed := toolItem(load(), "tool:finished")
	full, ok := detail(&newlyTrimmed).(core.TranscriptBodyTool)
	if !ok {
		t.Fatalf("expected full tool, got %T", detail(&newlyTrimmed))
	}
	if source := callField(full, "rawInput", "source"); source != input {
		t.Fatal("the late terminal output lost the raw input")
	}
	if len(full.TerminalOutputs) == 0 {
		t.Fatal("the full tool has no terminal output")
	}
	if got := full.TerminalOutputs[0].ExitCode; got == nil || *got != 23 {
		t.Fatalf("exit code = %v, want 23", got)
	}
	if got := len(full.TerminalOutputs[0].Output.Text()); got <= 64*1024 {
		t.Fatalf("terminal output is %d bytes", got)
	}

	connection.Close()
	<-peer
}
