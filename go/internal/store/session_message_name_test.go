package store

import (
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestResolveSessionMessageName(t *testing.T) {
	if !delegationIsolated(t, "MJ_TEST_SESSION_MESSAGE_NAME", "session-message-name", t.Name()) {
		return
	}
	writer := InstallIsolatedTestWriter()
	defer writer.Shutdown()
	parent := CheckpointTestSession("abcdef012345")
	parent.Title = "Creation"
	dtOK(t, SaveSession(&parent))
	acp := CheckpointTestSession("12345678aaaa")
	acp.ACPSessionTitle = dtPtr("Agent")
	dtOK(t, SaveSession(&acp))
	unnamed := CheckpointTestSession("12345678bbbb")
	unnamed.Title = unnamed.ID
	dtOK(t, SaveSession(&unnamed))
	for id, kind := range map[string]core.SubagentKind{"abcdef01cccc": core.SubagentKindReviewer, "87654321dddd": core.SubagentKindOracle} {
		child := CheckpointTestSession(id)
		relation := testSubagent(parent.ID, id)
		relation.Kind = kind
		dtOK(t, SaveSubagentSession(&child, &relation))
	}
	check := func(id, want string) {
		t.Helper()
		if got := ResolveSessionMessageName(id); got != want {
			t.Errorf("ResolveSessionMessageName(%q) = %q, want %q", id, got, want)
		}
	}
	check(parent.ID, "Creation")
	check(acp.ID, "Agent")
	check(unnamed.ID, "")
	check(" ABCDEF01 ", "Creation")
	check("abcdef0", "")
	check("12345678", "")
	check("abcdef01cccc", "")
	check("87654321dddd", "")
	check("87654321", "")
	dtOK(t, SetSessionTitleOverride(acp.ID, "Renamed", "2026-12-25T00:00:00Z"))
	check(acp.ID, "Renamed")
	check("12345678a", "Renamed")
}
