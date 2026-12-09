package daemon

import (
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func TestQuotaMovePreservesTheChildsStoredCategory(t *testing.T) {
	if !isolatedTestStore(t, quotaTestsModule) {
		return
	}
	parent := runtimeTestSession("parent", core.DefaultWorkspaceID, core.SessionStateRunning)
	if err := store.SaveSession(&parent); err != nil {
		t.Fatal(err)
	}
	for _, spec := range []struct {
		id       string
		category *string
	}{{"subtle-child", func() *string { s := "subtle"; return &s }()}, {"legacy-child", nil}} {
		child := runtimeTestSession(spec.id, core.DefaultWorkspaceID, core.SessionStateRunning)
		if err := store.SaveSession(&child); err != nil {
			t.Fatal(err)
		}
		relation := runtimeTestSubagent(spec.id, "parent")
		if err := store.RegisterSubagentWithStartup(&child, &relation, nil, nil, spec.category, false); err != nil {
			t.Fatal(err)
		}
	}
	if got, ok := storedChildCategory(t.Context(), "subtle-child"); !ok || got != "subtle" {
		t.Fatalf("subtle category = %q, %v", got, ok)
	}
	conn, err := store.OpenConnection(store.DatabasePath())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.Exec(`INSERT INTO session_turn_selections(session_id, command_id, category) VALUES ('legacy-child', 'turn', 'straightforward')`); err != nil {
		t.Fatal(err)
	}
	if got, ok := storedChildCategory(t.Context(), "legacy-child"); !ok || got != "straightforward" {
		t.Fatalf("legacy category = %q, %v", got, ok)
	}
}
