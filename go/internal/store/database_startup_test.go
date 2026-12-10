// Port of the tests in mj-store/src/database/startup.rs.

package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"

	acpschema "github.com/BrokkAi/acp-go/schema"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

func startupTestDelivery(commandID string, groupID *string) StartupDelivery {
	return StartupDelivery{
		SessionID: "session-1",
		CommandID: commandID,
		StepJSON:  fmt.Sprintf(`{"Prompt":{"text":"%s"}}`, commandID),
		Phase:     "pending",
		GroupID:   groupID,
	}
}

func startupTestRemaining(t *testing.T) []string {
	t.Helper()
	connection, err := openReader(DatabasePath())
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close()
	remaining, err := valuesQueryMap(connection, "SELECT command_id FROM startup_steps ORDER BY sequence", nil,
		func(rows *sql.Rows) (string, error) {
			var id string
			err := rows.Scan(&id)
			return id, err
		})
	if err != nil {
		t.Fatal(err)
	}
	return remaining
}

func TestSettledStepsLeaveTheTableOnceNothingWillReadThem(t *testing.T) {
	const child = "MJ_TEST_STARTUP_PRUNING"
	if _, ok := os.LookupEnv(child); !ok {
		root := t.TempDir()
		targets.NewIsolatedTest(targets.TestName(
			"mj_store::database::startup::tests",
			"TestSettledStepsLeaveTheTableOnceNothingWillReadThem",
		)).
			Env(child, "1").
			IsolatedStore(root).
			Run()
		return
	}
	writer := InstallIsolatedTestWriter()
	defer writer.Shutdown()
	group := "group-1"
	if _, err := EnqueueStartupDeliveries([]StartupDelivery{startupTestDelivery("startup-ungrouped", nil)}); err != nil {
		t.Fatal(err)
	}
	if _, err := EnqueueStartupDeliveries([]StartupDelivery{startupTestDelivery("startup-grouped", &group)}); err != nil {
		t.Fatal(err)
	}
	ordinal := uint64(3)
	for _, id := range []string{"startup-ungrouped", "startup-grouped"} {
		if err := SetStartupDeliveryPhase(id, "delivering", nil); err != nil {
			t.Fatal(err)
		}
		if err := SetStartupDeliveryAccepted(id, &ordinal); err != nil {
			t.Fatal(err)
		}
		if err := SetStartupDeliveryPhase(id, "done", nil); err != nil {
			t.Fatal(err)
		}
	}
	if remaining := startupTestRemaining(t); !slices.Equal(remaining, []string{"startup-grouped"}) {
		t.Fatalf("an ungrouped step has no status reader once done; a group keeps its status for the API: %v", remaining)
	}
	if err := DismissStartupGroup("session-1", "group-1"); err != nil {
		t.Fatal(err)
	}
	if remaining := startupTestRemaining(t); len(remaining) != 0 {
		t.Fatalf("a dismissed group is gone: %v", remaining)
	}

	// A store upgraded from a build that kept settled rows is pruned at
	// start.
	connection, err := open(DatabasePath())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := connection.Exec(`INSERT INTO startup_steps(session_id,group_id,command_id,step_json,phase)
                 VALUES ('session-1',NULL,'startup-legacy-done','{}','done'),
                        ('session-1','old','startup-legacy-dismissed','{}','dismissed'),
                        ('session-1','older','startup-superseded-done','{}','done'),
                        ('session-1','old','startup-legacy-failed','{}','failed'),
                        ('session-2','only','startup-latest-done','{}','done')`); err != nil {
		t.Fatal(err)
	}
	_ = connection.Close()
	if removed, err := PruneSettledStartupDeliveries(); err != nil || removed != 3 {
		t.Fatalf("first prune removed %d: %v", removed, err)
	}
	if removed, err := PruneSettledStartupDeliveries(); err != nil || removed != 0 {
		t.Fatalf("second prune removed %d: %v", removed, err)
	}
	if remaining := startupTestRemaining(t); !slices.Equal(remaining, []string{"startup-legacy-failed", "startup-latest-done"}) {
		t.Fatalf("a session's latest API group keeps its status until its client dismisses it; older settled groups are never read again: %v", remaining)
	}
}

func TestStartupStepPromptPreservesNilPromptAsNull(t *testing.T) {
	nilPromptJSON, err := json.Marshal(StartupStepPrompt{Text: "first"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(nilPromptJSON), `"prompt":null`) {
		t.Fatalf("nil StartupStepPrompt.Prompt must encode as null, got %s", nilPromptJSON)
	}
	decodedNil, err := UnmarshalStartupStep(nilPromptJSON)
	if err != nil {
		t.Fatal(err)
	}
	promptNil, ok := decodedNil.(StartupStepPrompt)
	if !ok || promptNil.Text != "first" || promptNil.Prompt != nil {
		t.Fatalf("round-trip nil Prompt = %#v, want Prompt == nil", decodedNil)
	}

	emptyPromptJSON, err := json.Marshal(StartupStepPrompt{Text: "second", Prompt: []acpschema.ContentBlock{}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(emptyPromptJSON), `"prompt":[]`) {
		t.Fatalf("non-nil empty StartupStepPrompt.Prompt must encode as [], got %s", emptyPromptJSON)
	}
	decodedEmpty, err := UnmarshalStartupStep(emptyPromptJSON)
	if err != nil {
		t.Fatal(err)
	}
	promptEmpty, ok := decodedEmpty.(StartupStepPrompt)
	if !ok || promptEmpty.Text != "second" || promptEmpty.Prompt == nil || len(promptEmpty.Prompt) != 0 {
		t.Fatalf("round-trip empty Prompt = %#v, want non-nil empty Prompt", decodedEmpty)
	}
}

func TestAgentTextBackfillMarksEmptyAndPopulatedSessionsDone(t *testing.T) {
	const child = "MJ_TEST_AGENT_TEXT_BACKFILL"
	if _, ok := os.LookupEnv(child); !ok {
		targets.NewIsolatedTest(targets.TestName("store", "TestAgentTextBackfillMarksEmptyAndPopulatedSessionsDone")).
			Env(child, "1").Env("MJ_INSTANCE", "agent-text-backfill").IsolatedStore(t.TempDir()).Run()
		return
	}
	writer := InstallIsolatedTestWriter()
	defer writer.Shutdown()
	for _, id := range []string{"a-text", "b-empty"} {
		record := session(id, "project")
		if err := SaveSession(&record); err != nil {
			t.Fatal(err)
		}
	}
	projection := core.MaterializedSessionEmpty("a-text")
	projection.AppliedEventOrdinal = 2
	projection.AppliedEventDigest = EventDigest(2)
	projection.LastAgentTextAtMs = dtPtr(int64(7))
	projection.Transcript = []*core.TranscriptItem{
		{StableID: "text", Position: 1, LatestContentEventOrdinal: dtPtr(uint64(1)), CreatedAtMs: 1, LastChangedAtMs: 7, Body: core.TranscriptBodyAgent{Chunks: []json.RawMessage{json.RawMessage(`{"content":{"type":"text","text":"hello"}}`)}}},
		{StableID: "image", Position: 2, LatestContentEventOrdinal: dtPtr(uint64(2)), CreatedAtMs: 2, LastChangedAtMs: 9, Body: core.TranscriptBodyAgent{Chunks: []json.RawMessage{json.RawMessage(`{"content":{"type":"image","data":"abc"}}`)}}},
	}
	if err := SaveMaterializedSession(&projection); err != nil {
		t.Fatal(err)
	}
	_, err := submitDatabaseWrite("clear watermark", func(c *Connection) (struct{}, error) {
		_, err := c.Exec("UPDATE materialized_sessions SET last_agent_text_at_ms = NULL WHERE session_id = 'a-text'")
		return struct{}{}, err
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := BackfillAgentText(cancelled, "a-text"); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled backfill = %v", err)
	}
	for _, want := range []string{"a-text", "b-empty"} {
		id, found, err := NextAgentTextBackfillSession(ctx, "")
		if err != nil || !found || id != want {
			t.Fatalf("next = %q, %v, %v", id, found, err)
		}
		got, err := BackfillAgentText(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if want == "a-text" && (got == nil || *got != 7) {
			t.Fatalf("text watermark = %v", got)
		}
		if want == "b-empty" && got != nil {
			t.Fatalf("empty watermark = %v", got)
		}
	}
	if id, found, err := NextAgentTextBackfillSession(ctx, ""); err != nil || found {
		t.Fatalf("unexpected next %q %v %v", id, found, err)
	}
}
