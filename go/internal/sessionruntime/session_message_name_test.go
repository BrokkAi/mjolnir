package sessionruntime

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/BrokkAi/acp-go/schema"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func TestProjectSendMessageUsesLiveRecipientName(t *testing.T) {
	const marker = "MJ_TEST_PROJECT_SEND_MESSAGE"
	if !smIsChild(marker) {
		smRunInIsolatedChild(t, marker, t.Name())
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	RegisterLeasedRelaySession()
	recipient := store.CheckpointTestSession("abcdef0123456789")
	recipient.Title = "Original"
	if err := store.SaveSession(&recipient); err != nil {
		t.Fatal(err)
	}
	const id = core.LeasedRelaySession
	projection := core.MaterializedSessionEmpty(id)
	if err := store.SaveMaterializedSession(&projection); err != nil {
		t.Fatal(err)
	}
	generation, err := store.ReadProjectionGeneration(id)
	if err != nil {
		t.Fatal(err)
	}
	var window core.ProjectionWindow
	for i, name := range []string{"Original", "Renamed"} {
		if i > 0 {
			if err := store.SetSessionTitleOverride(recipient.ID, name, "2026-12-25T00:00:00Z"); err != nil {
				t.Fatal(err)
			}
		}
		var update schema.SessionUpdate
		raw := fmt.Sprintf(`{"sessionUpdate":"tool_call","toolCallId":"send-%d","title":"mj-agents.send_message","status":"completed","rawInput":{"session_id":"%s"},"rawOutput":{"status":"accepted","via":"mailbox"}}`, i, recipient.ID)
		if err := json.Unmarshal([]byte(raw), &update); err != nil {
			t.Fatal(err)
		}
		event := core.RelayEvent{Format: core.RelayEventFormatV1, Ordinal: projection.AppliedEventOrdinal + 1, PreviousDigest: projection.AppliedEventDigest, RecordedAtMs: int64(i+1) * 100, Observation: core.RelayObservationSessionUpdate{Update: update}}
		event.Digest, err = core.RelayEventDigest(&event)
		if err != nil {
			t.Fatal(err)
		}
		chunk, err := projectEventChunk(id, generation, projection, window, []core.RelayEvent{event})
		if err != nil {
			t.Fatal(err)
		}
		projection, window = chunk.projection, chunk.window
		durable, err := store.LoadMaterializedSession(id)
		if err != nil {
			t.Fatal(err)
		}
		for _, session := range []*core.MaterializedSession{&projection, durable} {
			if session == nil || len(session.Transcript) != i+1 {
				t.Fatalf("missing projected send %d", i)
			}
			tool, ok := session.Transcript[i].Body.(core.TranscriptBodyTool)
			if !ok || tool.Presentation == nil || tool.Presentation.Summary != "mj_send_message "+name {
				t.Fatalf("send %d presentation = %+v, want recipient %q", i, tool.Presentation, name)
			}
		}
	}
}
