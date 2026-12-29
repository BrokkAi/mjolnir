package store

import (
	"fmt"
	"path/filepath"
	"slices"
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
	select {
	case <-entered:
	case err := <-reconciled:
		t.Fatalf("reconcile returned before callback: %v", err)
	}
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

func TestReconcileWorkCompleteForSessions(t *testing.T) {
	if !delegationIsolated(t, "MJ_TEST_WORK_COMPLETE_FOR_SESSIONS", "work-complete-for-sessions", "TestReconcileWorkCompleteForSessions") {
		return
	}
	writer := InstallIsolatedTestWriter()
	defer writer.Shutdown()
	var ids []string
	for _, name := range []string{"one", "two", "three"} {
		s := session("work-complete-"+name, "project")
		if err := SaveSession(&s); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, s.ID)
		row := WorkCompleteRow{SessionID: s.ID, State: WorkCompleteStateOpen, EpisodeID: name}
		if _, err := ApplyWorkCompleteTransitions([]WorkCompleteMutation{{Row: row}}); err != nil {
			t.Fatal(err)
		}
	}
	watcher := NewWorkCompleteWatcher()
	defer watcher.Close()

	// Only the named sessions are read, and a session with no record has no fact.
	var sawRows map[string]WorkCompleteRow
	var sawFacts map[string]WorkCompleteSessionFact
	revision := DecisionCardsRevision()
	changed, err := ReconcileWorkCompleteForSessions([]string{ids[0], "missing"}, func(rows map[string]WorkCompleteRow, facts map[string]WorkCompleteSessionFact) ([]WorkCompleteMutation, error) {
		sawRows, sawFacts = rows, facts
		return nil, nil
	})
	if err != nil || changed || DecisionCardsRevision() != revision {
		t.Fatalf("read only: %v %v", changed, err)
	}
	if len(sawRows) != 1 || sawRows[ids[0]].EpisodeID != "one" || len(sawFacts) != 1 {
		t.Fatalf("read %+v %+v", sawRows, sawFacts)
	}

	// A mutation that changes nothing reports no change; one that does, does,
	// and it is marked for a watcher, which a reconcile that changes nothing is not.
	same := sawRows[ids[0]]
	if changed, err = ReconcileWorkCompleteForSessions([]string{ids[0]}, func(map[string]WorkCompleteRow, map[string]WorkCompleteSessionFact) ([]WorkCompleteMutation, error) {
		return []WorkCompleteMutation{{Row: same}}, nil
	}); err != nil || changed {
		t.Fatalf("no-op: %v %v", changed, err)
	}
	if marked := watcher.Take(); len(marked) != 0 {
		t.Fatalf("no-op marked %v", marked)
	}
	same.ReplyID = "agent:reply"
	if changed, err = ReconcileWorkCompleteForSessions([]string{ids[0]}, func(map[string]WorkCompleteRow, map[string]WorkCompleteSessionFact) ([]WorkCompleteMutation, error) {
		return []WorkCompleteMutation{{Row: same}}, nil
	}); err != nil || !changed || DecisionCardsRevision() <= revision {
		t.Fatalf("update: %v %v", changed, err)
	}
	if ok, err := DismissWorkComplete(ids[1], "two", 5); err != nil || !ok {
		t.Fatalf("dismiss: %v %v", ok, err)
	}
	if _, err = ApplyWorkCompleteTransitions([]WorkCompleteMutation{{Row: WorkCompleteRow{SessionID: ids[2], State: WorkCompleteStateArmed}}}); err != nil {
		t.Fatal(err)
	}
	marked := watcher.Take()
	slices.Sort(marked)
	if want := slices.Sorted(slices.Values(ids)); !slices.Equal(marked, want) {
		t.Fatalf("marked %v, want the updated, dismissed and applied sessions %v", marked, want)
	}
	rows, err := LoadWorkCompleteStates()
	if err != nil || rows[ids[0]].ReplyID != "agent:reply" || rows[ids[1]].State != WorkCompleteStateDismissed || rows[ids[2]].State != WorkCompleteStateArmed {
		t.Fatalf("stored: %+v %v", rows, err)
	}

	// The read and the write are one write-lock span, as for the full pass.
	entered, release := make(chan struct{}), make(chan struct{})
	reconciled := make(chan error, 1)
	go func() {
		_, err := ReconcileWorkCompleteForSessions([]string{ids[0]}, func(rows map[string]WorkCompleteRow, _ map[string]WorkCompleteSessionFact) ([]WorkCompleteMutation, error) {
			close(entered)
			<-release
			return []WorkCompleteMutation{{Row: rows[ids[0]]}}, nil
		})
		reconciled <- err
	}()
	select {
	case <-entered:
	case err := <-reconciled:
		t.Fatalf("reconcile returned before callback: %v", err)
	}
	dismissed := make(chan error, 1)
	go func() {
		ok, err := DismissWorkComplete(ids[0], "one", 123)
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
	if _, err = ReconcileWorkCompleteForSessions([]string{ids[0]}, func(rows map[string]WorkCompleteRow, _ map[string]WorkCompleteSessionFact) ([]WorkCompleteMutation, error) {
		if rows[ids[0]].State != WorkCompleteStateDismissed {
			return nil, fmt.Errorf("saw stale state %q", rows[ids[0]].State)
		}
		return nil, nil
	}); err != nil {
		t.Fatal(err)
	}
}
