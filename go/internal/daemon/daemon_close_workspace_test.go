// Port of the inline test module `tests` of
// mj-daemon/src/daemon/close_workspace.rs.

package daemon

import (
	"slices"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// runtimeTestSession is `runtime_test_session` of daemon/tests.rs, which has
// no Go port yet. It sets the fields that file sets; the rest are the zero
// values Rust's `None`, `false` and empty give.
func runtimeTestSession(id string, workspaceID string, state core.SessionState) core.SessionRecord {
	return core.SessionRecord{
		Oracle:           true,
		ID:               id,
		WorkspaceID:      workspaceID,
		Title:            id,
		HarnessKind:      core.HarnessKindCodex,
		LastProfile:      "codex",
		BundleID:         "project",
		TargetTemplateID: "local",
		State:            state,
		CreatedAt:        "2026-09-03T00:00:00Z",
		UpdatedAt:        "2026-09-03T00:00:00Z",
	}
}

// runtimeTestSubagent is `runtime_test_subagent` of daemon/tests.rs.
func runtimeTestSubagent(childSessionID string, parentSessionID string) core.SubagentRecord {
	return core.SubagentRecord{
		Kind:            core.SubagentKindWorker,
		ChildSessionID:  childSessionID,
		ParentSessionID: parentSessionID,
		TaskName:        "task",
		ProfileID:       "codex",
		InitialPrompt:   "do the task",
		RequestKey:      "request-" + childSessionID,
		CreatedAt:       "2026-09-03T00:00:00Z",
	}
}

func TestCloseRootsDoNotSubmitChildrenTwiceOrTouchOtherWorkspaces(t *testing.T) {
	state := core.NewStateState()
	for _, entry := range []struct {
		id        string
		workspace string
		status    core.SessionState
	}{
		{"parent", "a", core.SessionStateRunning},
		{"child", "a", core.SessionStateRunning},
		{"independent", "a", core.SessionStateRunning},
		{"owner-child", "a", core.SessionStateParked},
		{"history", "a", core.SessionStateStopped},
		{"other", "b", core.SessionStateRunning},
	} {
		session := runtimeTestSession(entry.id, entry.workspace, entry.status)
		state.Sessions.Insert(entry.id, session)
		state.EnvironmentOwners.Insert(entry.id, entry.id)
	}
	child := runtimeTestSubagent("child", "parent")
	state.Subagents.Insert("child", core.SubagentMetadataFrom(&child))
	state.EnvironmentOwners.Insert("child", "parent")
	owned := runtimeTestSubagent("owner-child", "parent")
	state.Subagents.Insert("owner-child", core.SubagentMetadataFrom(&owned))
	if got, want := closeRoots(&state, "a"), []string{"independent", "owner-child", "parent"}; !slices.Equal(got, want) {
		t.Fatalf("close roots = %v, want %v", got, want)
	}
	state.Sessions.GetMut("parent").State = core.SessionStateStopped
	if got, want := closeRoots(&state, "a"), []string{"child", "independent", "owner-child"}; !slices.Equal(got, want) {
		t.Fatalf("close roots after the parent stopped = %v, want %v", got, want)
	}
}
