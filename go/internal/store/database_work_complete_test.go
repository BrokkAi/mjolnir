package store

import (
	"fmt"
	"path/filepath"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestWorkCompleteForwardMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.sqlite3")
	conn := schemaTestWriter(t, path)
	defer conn.Close()
	existing := session("legacy-baseline", "project")
	schemaTestMust(t, SaveSessionTo(path, &existing))
	schemaTestExec(t, conn, `DROP TABLE session_work_complete; DELETE FROM schema_migrations WHERE version > ?`, descendantInterruptsRevision)
	schemaTestExec(t, conn, fmt.Sprintf("PRAGMA user_version = %d", descendantInterruptsRevision))
	schemaTestExec(t, conn, "UPDATE schema_compatibility SET minimum_compatible_version=?1", harnessScopedChoicesRevision)
	schemaTestMust(t, migrateSchema(conn, nil))
	schemaTestExpectState(t, schemaTestState(t, conn), schemaVersion, minimumCompatibleVersion)
	if got := schemaTestInt(t, conn, `SELECT count(*) FROM sqlite_master WHERE type='table' AND name='session_work_complete'`); got != 1 {
		t.Fatalf("table count: %d", got)
	}
	// Existing pre-upgrade sessions stay untracked so the daemon baselines them
	// from their true live/materialized ordinal on first idle observation.
	if got := schemaTestInt(t, conn, `SELECT count(*) FROM session_work_complete`); got != 0 {
		t.Fatalf("pre-upgrade rows = %d, want 0", got)
	}

	// Brand-new top-level Provisioning sessions seed a dismissed ordinal-0
	// baseline at creation so a fast coalesced first turn still opens a card.
	fresh := core.SessionRecord{
		WorkspaceID:      core.DefaultWorkspaceID,
		ID:               "brand-new-session",
		Title:            "brand new",
		HarnessKind:      core.HarnessKindCodex,
		LastProfile:      "codex",
		BundleID:         "project",
		TargetTemplateID: "local",
		State:            core.SessionStateProvisioning,
		CreatedAt:        "2026-12-15T00:00:00Z",
		UpdatedAt:        "2026-12-15T00:00:00Z",
	}
	_, err := saveNewSessionWithPreferencesTo(path, &fresh, nil, NewSessionPreferences{})
	schemaTestMust(t, err)
	var state, episode string
	var ordinal int64
	schemaTestMust(t, conn.QueryRow(`SELECT state,episode_id,completed_ordinal FROM session_work_complete WHERE session_id='brand-new-session'`).Scan(&state, &episode, &ordinal))
	if state != "dismissed" || episode != "" || ordinal != 0 {
		t.Fatalf("new session baseline: %s %q %d", state, episode, ordinal)
	}

	// Imported/stopped sessions with historical state do NOT seed ordinal 0.
	imported := session("imported-session", "project")
	schemaTestMust(t, SaveSessionTo(path, &imported))
	if got := schemaTestInt(t, conn, `SELECT count(*) FROM session_work_complete WHERE session_id='imported-session'`); got != 0 {
		t.Fatalf("imported session unexpectedly seeded %d row(s)", got)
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
	row := WorkCompleteRow{SessionID: s.ID, State: WorkCompleteStateOpen, EpisodeID: "episode", ReplyID: "agent:first", CompletedOrdinal: 7, CompletedAtMs: 10, IdleSinceMs: 11, ArmedAtMs: 9, UpdatedAtMs: 12}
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
	if err != nil || notices[s.ID].EpisodeID != row.EpisodeID || notices[s.ID].ReplyID != row.ReplyID {
		t.Fatalf("notice: %+v %v", notices, err)
	}
	row.ReplyID = "agent:second"
	changed, err = ApplyWorkCompleteTransitions([]WorkCompleteMutation{{Row: row}})
	if err != nil || !changed {
		t.Fatalf("reply-only update: %v %v", changed, err)
	}
	rows, err = LoadWorkCompleteStates()
	if err != nil || rows[s.ID].ReplyID != row.ReplyID {
		t.Fatalf("reply update: %+v %v", rows, err)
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
	rows, err = LoadWorkCompleteStates()
	if err != nil || rows[s.ID].ReplyID != row.ReplyID {
		t.Fatalf("dismissal lost reply: %+v %v", rows, err)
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
		_, err := ReconcileWorkComplete(func(rows map[string]WorkCompleteRow, _ map[string]WorkCompleteSessionFact) ([]WorkCompleteMutation, error) {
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
	_, err := ReconcileWorkComplete(func(rows map[string]WorkCompleteRow, _ map[string]WorkCompleteSessionFact) ([]WorkCompleteMutation, error) {
		if rows[s.ID].State != WorkCompleteStateDismissed {
			return nil, fmt.Errorf("saw stale state %q", rows[s.ID].State)
		}
		return nil, nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
