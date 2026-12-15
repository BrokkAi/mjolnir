package sessionwiki

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/mjimport"
)

func TestHistoryActionsVisibilityCoverage(t *testing.T) {
	TagsTestingLock(t)
	db := TagsTestingIsolatedIndex(t)
	for _, id := range []string{"good", "bad", "child"} {
		TagsTestingIndexRow(t, db, id, "codex")
	}
	badPath := filepath.Join(t.TempDir(), "019a0000-0000-7000-8000-000000000003.jsonl")
	if err := os.Mkdir(badPath, 0700); err != nil {
		t.Fatal(err)
	}
	childPath := filepath.Join(t.TempDir(), "019a0000-0000-7000-8000-000000000004.jsonl")
	topLevelTestWrite(t, childPath, `{"type":"session_meta","payload":{"id":"019a0000-0000-7000-8000-000000000004","source":{"subagent":{"parent_thread_id":"parent"}}}}`+"\n")
	historyExec(t, db, `UPDATE files SET path=?2, project='/other' WHERE session_id=?1`, "bad", badPath)
	historyExec(t, db, `UPDATE files SET path=?2 WHERE session_id=?1`, "child", childPath)
	historyExec(t, db, `INSERT INTO mj_tool_actions_sessions(session_id,path,mtime,size,msg_count,archived) SELECT session_id,path,mtime,size,msg_count,0 FROM files`)
	run := func(q core.HistoryQueryQueryActions, caller *string, deps *HistoryDeps, want string) {
		t.Helper()
		v, err := historyQueryInForDeps(db, historyTestRequest(q), &topLevelSnapshot{}, mjimport.NewNativeScanCache(), caller, deps)
		if err != nil {
			t.Fatal(err)
		}
		if got := testJSONAt(testJSONOf(t, v), "actions_coverage"); got != want {
			t.Fatalf("coverage = %v, want %s: %#v", got, want, v)
		}
	}
	run(core.HistoryQueryQueryActions{Limit: 10}, nil, nil, "partial")
	project := "other"
	run(core.HistoryQueryQueryActions{Limit: 10, Project: &project}, nil, nil, "unavailable")
	project = "project"
	run(core.HistoryQueryQueryActions{Limit: 10, Project: &project}, nil, nil, "complete")
	id := "good"
	run(core.HistoryQueryQueryActions{Limit: 10, SessionID: &id}, nil, nil, "complete")
	caller := "bad"
	run(core.HistoryQueryQueryActions{Limit: 10}, &caller, nil, "complete")
	workspace := "/workspace/project"
	deps := &HistoryDeps{ProjectMatcher: func(context.Context, string) (HistoryProjectMatcher, error) {
		return func(id, _ string) (string, bool) { return id, true }, nil
	}}
	run(core.HistoryQueryQueryActions{Limit: 10, Project: &workspace}, nil, deps, "partial")
	historyExec(t, db, `DROP TABLE mj_tool_actions; DROP TABLE mj_tool_actions_sessions`)
	project = "not-present"
	run(core.HistoryQueryQueryActions{Limit: 10, Project: &project}, nil, nil, "complete")
}
