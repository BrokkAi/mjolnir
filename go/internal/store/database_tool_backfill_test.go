package store

import (
	"os"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

func TestToolDetailBackfillResumesSparseHistoryAndDrainsOnlyPendingSessions(t *testing.T) {
	const child = "MJ_TEST_TOOL_DETAIL_BACKFILL"
	if _, ok := os.LookupEnv(child); !ok {
		targets.NewIsolatedTest(targets.TestName("database::tests", t.Name())).Env(child, "1").IsolatedStore(t.TempDir()).Run(t)
		return
	}
	path := DatabasePath()
	const id = "sparse"
	record := TestSession(id, "project")
	dtOK(t, SaveSessionTo(path, &record))
	m := core.MaterializedSessionEmpty(id)
	const count = retentionBatchItems * retentionBatchItems
	m.AppliedEventOrdinal = count + 1
	m.AppliedEventDigest = EventDigest(m.AppliedEventOrdinal)
	item := toolItem(t, 1, "legacy", "old", "new")
	m.Transcript = []*core.TranscriptItem{item}
	dtOK(t, SaveMaterializedSessionTo(path, &m))
	c := dtMust(open(path))
	dtExec(t, c, `WITH RECURSIVE seq(n) AS (SELECT 2 UNION ALL SELECT n+1 FROM seq WHERE n<=?1)
 INSERT INTO materialized_transcript_items(session_id,stable_id,position,created_at_ms,last_changed_at_ms,body_json,item_kind,settled,update_ordinal)
 SELECT 'sparse','z'||n,n,n,n,'{}','agent',1,n FROM seq`, count)
	dtOK(t, c.Close())
	stampSchemaVersion(t, path, toolDetailPendingRevision-1)
	owner := InstallIsolatedTestWriter()
	read := dtOpenReader(t, path)
	cursorKey := func() string { return dtQuery[string](t, read, "SELECT stable_id FROM tool_detail_backfill") }
	initial := cursorKey()
	var cursor *ToolDetailBackfillCursor
	for i := range retentionBatchItems {
		cursor = dtMust(IndexToolDetailsPage(cursor))
		dtTrue(t, cursor != nil)
		if i < retentionBatchItems-1 {
			dtEqual(t, cursorKey(), initial)
		}
	}
	dtEqual(t, cursorKey(), item.StableID)
	checkDetail := func() {
		got := dtMust(LoadToolCallDetailFrom(path, id, item.StableID))
		dtEqual(t, got, core.ToolCallDetailResult(core.ToolCallDetailResultFull{Body: item.Body}))
	}
	checkDetail()
	dtOK(t, owner.Shutdown())
	restarted := InstallIsolatedTestWriter()
	defer restarted.Shutdown()
	dtTrue(t, dtMust(IndexToolDetailsPage(nil)) == nil)
	found, frontier, ok, err := NextToolDetailBackfillSession("")
	dtOK(t, err)
	dtTrue(t, ok)
	dtEqual(t, found, id)
	dtEqual(t, frontier, m.AppliedEventOrdinal)
	dtTrue(t, dtMust(BackfillToolDetailsBatch(found, frontier, nil)) == nil)
	checkDetail()
	dtTrue(t, dtMust(IndexToolDetailsPage(nil)) == nil)
	_, _, ok, err = NextToolDetailBackfillSession("")
	dtOK(t, err)
	dtTrue(t, !ok)
}
