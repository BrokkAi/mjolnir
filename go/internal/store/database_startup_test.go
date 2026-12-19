// Port of the tests in mj-store/src/database/startup.rs.

package store

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"

	acpschema "github.com/BrokkAi/acp-go/schema"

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
                        ('session-2','only','startup-latest-done','{}','done'),
                        ('session-3','prior','startup-exposed-done','{}','done'),
                        ('session-3','newest','startup-newest-dismissed','{}','dismissed'),
                        ('session-4','mixed','startup-mixed-done','{}','done'),
                        ('session-4','mixed','startup-mixed-pending','{}','pending'),
                        ('session-4','newer','startup-newer-pending','{}','pending'),
                        ('session-5',NULL,'prompt-done','{"Prompt":{"prompt":[]}}','done'),
                        ('session-5',NULL,'prompt-failed','{"Prompt":{"prompt":[]}}','failed'),
                        ('session-5',NULL,'prompt-dismissed','{"Prompt":{"prompt":[]}}','dismissed')`); err != nil {
		t.Fatal(err)
	}
	_ = connection.Close()
	if removed, err := PruneSettledStartupDeliveries(); err != nil || removed != 5 {
		t.Fatalf("first prune removed %d: %v", removed, err)
	}
	if removed, err := PruneSettledStartupDeliveries(); err != nil || removed != 0 {
		t.Fatalf("second prune removed %d: %v", removed, err)
	}
	if remaining := startupTestRemaining(t); !slices.Equal(remaining, []string{
		"startup-legacy-failed", "startup-latest-done", "startup-exposed-done",
		"startup-mixed-pending", "startup-newer-pending", "prompt-done", "prompt-failed", "prompt-dismissed",
	}) {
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

func TestStartupStepPromptDismissPriorityItemRoundTripAndCompatibility(t *testing.T) {
	withoutItem, err := json.Marshal(StartupStepPrompt{Text: "ordinary"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(withoutItem), `"dismiss_priority_item"`) {
		t.Fatalf("ordinary startup prompt gained a dismissal field: %s", withoutItem)
	}

	item := "reply:session-1:message:with:colons"
	encoded, err := json.Marshal(StartupStepPrompt{Text: "quick reply", DismissPriorityItem: &item})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(encoded), `"dismiss_priority_item":"`+item+`"`) {
		t.Fatalf("startup prompt lost its dismissal subject: %s", encoded)
	}
	decoded, err := UnmarshalStartupStep(encoded)
	if err != nil {
		t.Fatal(err)
	}
	prompt, ok := decoded.(StartupStepPrompt)
	if !ok || prompt.DismissPriorityItem == nil || *prompt.DismissPriorityItem != item {
		t.Fatalf("round-trip dismissal subject = %#v", decoded)
	}
}
