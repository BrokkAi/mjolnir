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

func TestActivityResponseMigrationStartsAtCurrentDecision(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.sqlite3")
	c := schemaTestWriter(t, path)
	defer c.Close()
	s := session("lead", "project")
	s.State = core.SessionStateRunning
	schemaTestMust(t, SaveSessionTo(path, &s))
	create := func(id string) string {
		t.Helper()
		out, err := proposeDecisionWith(c, ProposeDecisionInput{SessionID: s.ID, RequestID: id, Proposal: core.DecisionProposalInput{Headline: "Proceed?", Options: []core.DecisionOption{{ID: "yes", Label: "Proceed"}}}})
		schemaTestMust(t, err)
		return out.Card.DecisionID
	}
	answer := func(id string) {
		t.Helper()
		_, err := respondDecisionWith(c, RespondDecisionInput{SessionID: s.ID, DecisionID: id, Kind: core.DecisionResponseKindOption, OptionID: "yes"})
		schemaTestMust(t, err)
	}
	open := create("pending")
	answer(create("prior"))
	schemaTestExec(t, c, fmt.Sprintf(`UPDATE schema_compatibility SET minimum_compatible_version=%[2]d;
 ALTER TABLE activity_read_frontier DROP COLUMN decision_seq;
 DROP INDEX idx_decision_created_seq;
 ALTER TABLE decision_cards DROP COLUMN created_seq;
 DELETE FROM schema_migrations WHERE version>%[1]d; PRAGMA user_version=%[1]d;`, activityResponsesRevision-1, historyStoreRevision))
	schemaTestMust(t, migrateSchema(c, nil))
	state, err := loadActivityState(c)
	schemaTestMust(t, err)
	answer(open)
	seq, err := decisionChangeSeq(c)
	schemaTestMust(t, err)
	entries, err := decisionActivity(c, state.DecisionSeq, seq)
	schemaTestMust(t, err)
	if len(entries) != 1 || entries[0].DecisionID != open {
		t.Fatalf("post-upgrade responses: %+v", entries)
	}
}

func TestActivityReviewCheckinKindSurvivesAnswer(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.sqlite3")
	c := schemaTestWriter(t, path)
	defer c.Close()
	lead := session("lead", "project")
	lead.State = core.SessionStateRunning
	schemaTestMust(t, SaveSessionTo(path, &lead))
	card, err := makeReviewCheckinCard(c, "lead", "review", "/repo", 3, "finding")
	schemaTestMust(t, err)
	_, err = respondReviewCheckinDecisionWith(c, RespondDecisionInput{SessionID: "lead", DecisionID: card.DecisionID, Kind: core.DecisionResponseKindOption, OptionID: "continue"}, nil)
	schemaTestMust(t, err)
	through, err := decisionChangeSeq(c)
	schemaTestMust(t, err)
	entries, err := decisionActivity(c, 0, through)
	schemaTestMust(t, err)
	if len(entries) != 2 || !entries[0].ReviewCheckin || !entries[1].ReviewCheckin || entries[1].Response.Choice != "Continue" {
		t.Fatalf("review entries: %+v", entries)
	}
}

func TestActivityDismissedRepliesMigrationAndCascade(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.sqlite3")
	c := schemaTestWriter(t, path)
	defer c.Close()
	record := session("dismissed", "project")
	schemaTestMust(t, SaveSessionTo(path, &record))
	schemaTestExec(t, c, fmt.Sprintf(`DROP TABLE activity_dismissed_replies; DELETE FROM schema_migrations WHERE version>%[1]d; PRAGMA user_version=%[1]d`, priorityRedesignRevision))
	schemaTestMust(t, migrateSchema(c, nil))
	schemaTestExec(t, c, `INSERT INTO activity_dismissed_replies(session_id,reply_id) VALUES('dismissed','agent:r')`)
	state, err := loadActivityState(c)
	schemaTestMust(t, err)
	if _, ok := state.DismissedReplies[record.ID]["agent:r"]; !ok {
		t.Fatal("missing subject after reload")
	}
	schemaTestExec(t, c, `DELETE FROM sessions WHERE session_id='dismissed'`)
	if got := schemaTestInt(t, c, `SELECT COUNT(*) FROM activity_dismissed_replies`); got != 0 {
		t.Fatalf("cascade count %d", got)
	}
}

func TestActivityDismissPriorityReplyAtomic(t *testing.T) {
	if !delegationIsolated(t, "MJ_TEST_PRIORITY_ATOMIC", "priority-atomic", "TestActivityDismissPriorityReplyAtomic") {
		return
	}
	writer := InstallIsolatedTestWriter()
	defer writer.Shutdown()
	s := session("atomic", "project")
	if err := SaveSession(&s); err != nil {
		t.Fatal(err)
	}
	row := WorkCompleteRow{SessionID: s.ID, State: WorkCompleteStateOpen, EpisodeID: "ep", ReplyID: "agent:r"}
	if _, err := ApplyWorkCompleteTransitions([]WorkCompleteMutation{{Row: row}}); err != nil {
		t.Fatal(err)
	}
	before, err := LoadActivityState()
	if err != nil {
		t.Fatal(err)
	}
	after := *before
	after.Revision++
	after.HighWaterSeq = 1
	after.Rows = map[string]ActivityRow{"a": {State: ActivityRetained, ActivityFeedEntry: core.ActivityFeedEntry{Seq: 1, SessionID: s.ID, Kind: core.ActivityCompletion, AnswerDismissed: true, Completion: &core.NotificationStackEntry{CompletedOrdinal: 1, Message: core.EntryMessageFound{Value: "agent:r"}}}}}
	after.DismissedReplies = map[string]map[string]struct{}{s.ID: {"agent:r": {}}}
	stale := *before
	stale.Revision++
	published := false
	if _, err := DismissPriorityReply(&stale, &after, s.ID, "agent:r", 1, func(bool) { published = true }); err == nil {
		t.Fatal("stale update succeeded")
	}
	if published {
		t.Fatal("published rolled back transaction")
	}
	rows, err := LoadWorkCompleteStates()
	if err != nil || rows[s.ID].State != WorkCompleteStateOpen {
		t.Fatalf("partial work update: %+v %v", rows, err)
	}
	unchanged, err := LoadActivityState()
	if err != nil || len(unchanged.DismissedReplies) != 0 || len(unchanged.Rows) != 0 {
		t.Fatalf("partial activity update: %+v %v", unchanged, err)
	}
	changed, err := DismissPriorityReply(before, &after, s.ID, "agent:r", 2, nil)
	if err != nil || !changed {
		t.Fatalf("dismiss: %v %v", changed, err)
	}
	rows, err = LoadWorkCompleteStates()
	if err != nil || rows[s.ID].State != WorkCompleteStateDismissed {
		t.Fatalf("work: %+v %v", rows, err)
	}
	saved, err := LoadActivityState()
	if err != nil || !saved.Rows["a"].AnswerDismissed {
		t.Fatalf("activity: %+v %v", saved, err)
	}
	if _, ok := saved.DismissedReplies[s.ID]["agent:r"]; !ok {
		t.Fatal("subject not persisted")
	}
}
