package store

import (
	"fmt"
	"maps"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestActivityFeedMigrationAndRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.sqlite3")
	c := schemaTestWriter(t, path)
	defer c.Close()
	s := session("activity", "project")
	s.ViewedThroughEventOrdinal = 7
	schemaTestMust(t, SaveSessionTo(path, &s))
	schemaTestExec(t, c, fmt.Sprintf(`DROP TABLE activity_read_frontier; DROP TABLE session_activity_cutoffs; DROP TABLE activity_feed_entries;
 DELETE FROM schema_migrations WHERE version>%[1]d; PRAGMA user_version=%[1]d;`, activityFrontierRevision-1))
	schemaTestExec(t, c, "UPDATE schema_compatibility SET minimum_compatible_version=?1", harnessScopedChoicesRevision)
	schemaTestMust(t, migrateSchema(c, nil))
	before, err := loadActivityState(c)
	schemaTestMust(t, err)
	if before.LegacyImportant[s.ID] != 7 || before.Cutoffs[s.ID] != 0 || before.ReadThroughSeq != 0 {
		t.Fatalf("upgrade: %+v", before)
	}
	after := *before
	after.Revision++
	after.HighWaterSeq = 2
	after.ReadThroughSeq = 1
	after.Cutoffs = maps.Clone(before.Cutoffs)
	after.Cutoffs[s.ID] = 10
	after.Rows = map[string]ActivityRow{"key": {State: ActivityRetained, ActivityFeedEntry: core.ActivityFeedEntry{Seq: 1, SessionID: s.ID, Kind: core.ActivityCompletion, Completion: &core.NotificationStackEntry{CompletedOrdinal: 10, Kind: core.NotificationKindImportant, Message: core.EntryMessageFound{Value: "message:10"}}}}}
	prompt := "Which project?"
	after.Rows["pending"] = ActivityRow{State: ActivityRetained, ActivityFeedEntry: core.ActivityFeedEntry{Kind: core.ActivityForm, SessionID: s.ID, Seq: 2, Holder: s.ID, RequestID: "a", FormMessage: &prompt}}
	schemaTestMust(t, commitActivity(c, before, &after))
	if err := commitActivity(c, before, &after); err == nil {
		t.Fatal("stale update succeeded")
	}
	s.ViewedThroughEventOrdinal = 20
	schemaTestMust(t, SaveSessionTo(path, &s))
	reader := schemaTestWriter(t, path)
	defer reader.Close()
	got, err := loadActivityState(reader)
	schemaTestMust(t, err)
	if !reflect.DeepEqual(*got, after) {
		t.Fatalf("reopen: %+v, want %+v", got, after)
	}
}
