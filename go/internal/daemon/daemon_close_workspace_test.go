// Port of the inline test module `tests` of
// mj-daemon/src/daemon/close_workspace.rs.

package daemon

import (
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// runtimeTestSession is `runtime_test_session` of daemon/tests.rs, which has
// no Go port yet. It sets the fields that file sets; the rest are the zero
// values Rust's `None`, `false` and empty give.
func runtimeTestSession(id string, workspaceID string, state core.SessionState) core.SessionRecord {
	return core.SessionRecord{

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
