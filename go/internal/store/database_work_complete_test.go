package store

import (
	"fmt"
	"path/filepath"
	"testing"
)

func TestWorkCompleteForwardMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.sqlite3")
	conn := schemaTestWriter(t, path)
	defer conn.Close()
	existing := session("legacy-baseline", "project")
	schemaTestMust(t, SaveSessionTo(path, &existing))
	schemaTestExec(t, conn, `INSERT INTO materialized_sessions(session_id,last_turn_outcome_json) VALUES ('legacy-baseline', '{"completed_ordinal":12,"completed_at_ms":123}') ON CONFLICT(session_id) DO UPDATE SET last_turn_outcome_json=excluded.last_turn_outcome_json`)
	schemaTestExec(t, conn, `DROP TABLE session_work_complete; DELETE FROM schema_migrations WHERE version > ?`, descendantInterruptsRevision)
	schemaTestExec(t, conn, fmt.Sprintf("PRAGMA user_version = %d", descendantInterruptsRevision))
	schemaTestMust(t, migrateSchema(conn, nil))
	schemaTestExpectState(t, schemaTestState(t, conn), schemaVersion, minimumCompatibleVersion)
	var state, episode string
	var ordinal, completedAt int64
	schemaTestMust(t, conn.QueryRow(`SELECT state,episode_id,completed_ordinal,completed_at_ms FROM session_work_complete WHERE session_id='legacy-baseline'`).Scan(&state, &episode, &ordinal, &completedAt))
	if state != "dismissed" || episode != "" || ordinal != 12 || completedAt != 123 {
		t.Fatalf("migration baseline: %s %q %d %d", state, episode, ordinal, completedAt)
	}
	if got := schemaTestInt(t, conn, `SELECT count(*) FROM sqlite_master WHERE type='table' AND name='session_work_complete'`); got != 1 {
		t.Fatalf("table count: %d", got)
	}
}

func TestWorkCompleteTransitionsAndDismissal(t *testing.T) {
	if !delegationIsolated(t, "MJ_TEST_WORK_COMPLETE", "work-complete", "TestWorkCompleteTransitionsAndDismissal") {
		return
	}
	writer := InstallIsolatedTestWriter()
	defer writer.Shutdown()
	s := session("work-complete-session", "project")
	if err := SaveSession(&s); err != nil {
		t.Fatal(err)
	}
	row := WorkCompleteRow{SessionID: s.ID, State: WorkCompleteStateOpen, EpisodeID: "episode", CompletedOrdinal: 7, CompletedAtMs: 10, IdleSinceMs: 11, ArmedAtMs: 9, UpdatedAtMs: 12}
	rev := DecisionCardsRevision()
	changed, err := ApplyWorkCompleteTransitions([]WorkCompleteMutation{{Row: row}})
	if err != nil || !changed || DecisionCardsRevision() <= rev {
		t.Fatalf("apply: %v %v", changed, err)
	}
	rows, err := LoadWorkCompleteStates()
	if err != nil || rows[s.ID] != row {
		t.Fatalf("load: %+v %v", rows, err)
	}
	notices, err := LoadOpenWorkCompleteNotices()
	if err != nil || notices[s.ID].EpisodeID != row.EpisodeID {
		t.Fatalf("notice: %+v %v", notices, err)
	}
	dismissed, err := DismissWorkComplete(s.ID, "old", 20)
	if err != nil || dismissed {
		t.Fatalf("stale dismissal: %v %v", dismissed, err)
	}
	dismissed, err = DismissWorkComplete(s.ID, "episode", 21)
	if err != nil || !dismissed {
		t.Fatalf("dismissal: %v %v", dismissed, err)
	}
	dismissed, err = DismissWorkComplete(s.ID, "episode", 22)
	if err != nil || dismissed {
		t.Fatalf("repeat: %v %v", dismissed, err)
	}
	notices, err = LoadOpenWorkCompleteNotices()
	if err != nil || len(notices) != 0 {
		t.Fatalf("dismissed notices: %+v %v", notices, err)
	}
	conn, err := openWriter(DatabasePath())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	schemaTestExec(t, conn, `DELETE FROM sessions WHERE session_id=?`, s.ID)
	rows, err = LoadWorkCompleteStates()
	if err != nil || len(rows) != 0 {
		t.Fatalf("cascade: %+v %v", rows, err)
	}
}

func TestWorkCompleteReconcileSerializesDismiss(t *testing.T) {
	if !delegationIsolated(t, "MJ_TEST_WORK_COMPLETE_SERIAL", "work-complete-serial", "TestWorkCompleteReconcileSerializesDismiss") {
		return
	}
	writer := InstallIsolatedTestWriter()
	defer writer.Shutdown()
	s := session("work-complete-serial", "project")
	if err := SaveSession(&s); err != nil {
		t.Fatal(err)
	}
	row := WorkCompleteRow{SessionID: s.ID, State: WorkCompleteStateOpen, EpisodeID: "one"}
	if _, err := ApplyWorkCompleteTransitions([]WorkCompleteMutation{{Row: row}}); err != nil {
		t.Fatal(err)
	}
	entered, release := make(chan struct{}), make(chan struct{})
	reconciled := make(chan error, 1)
	go func() {
		_, err := ReconcileWorkComplete(func(rows map[string]WorkCompleteRow) ([]WorkCompleteMutation, error) {
			close(entered)
			<-release
			return []WorkCompleteMutation{{Row: rows[s.ID]}}, nil
		})
		reconciled <- err
	}()
	<-entered
	dismissed := make(chan error, 1)
	go func() {
		ok, err := DismissWorkComplete(s.ID, "one", 123)
		if err == nil && !ok {
			err = fmt.Errorf("dismissal lost")
		}
		dismissed <- err
	}()
	close(release)
	if err := <-reconciled; err != nil {
		t.Fatal(err)
	}
	if err := <-dismissed; err != nil {
		t.Fatal(err)
	}
	_, err := ReconcileWorkComplete(func(rows map[string]WorkCompleteRow) ([]WorkCompleteMutation, error) {
		if rows[s.ID].State != WorkCompleteStateDismissed {
			return nil, fmt.Errorf("saw stale state %q", rows[s.ID].State)
		}
		return nil, nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
