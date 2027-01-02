// Port of the tests in mj-store/src/database/session_move.rs.

package store

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// moveTestOperation is the tests' Move intent for session: Rust's
// operation().
func moveTestOperation(session *core.SessionRecord) core.MoveOperation {
	destination, local := "destination", "local"
	mounts := []core.AdditionalMount{}
	var checkpoint *core.CheckpointMetadata
	if session.Checkpoint != nil {
		copied := *session.Checkpoint
		checkpoint = &copied
	}
	recovery := *session
	return core.MoveOperation{
		OperationID: "move-one",
		Selection: core.MoveSelection{
			SessionID:        session.ID,
			ProfileID:        &destination,
			TargetTemplateID: &local,
			AdditionalMounts: &mounts,
		},
		SourceProfileID:          session.LastProfile,
		SourceTargetTemplateID:   session.TargetTemplateID,
		SourceTarget:             session.Target,
		SourceNativeSessionID:    session.NativeSessionID,
		SourceAdditionalMounts:   session.AdditionalMounts,
		SourceResourceAllocation: session.ResourceAllocation,
		ConfigurationFingerprint: "fingerprint",
		Checkpoint:               checkpoint,
		RecoverySession:          &recovery,
		Queue:                    core.ResumeQueueDispositionStart,
		Phase:                    core.MovePhaseCapturing,
		CreatedAt:                session.CreatedAt,
		UpdatedAt:                session.UpdatedAt,
	}
}

func moveTestOpen(t *testing.T, path string) *Connection {
	t.Helper()
	connection, err := open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { connection.Close() })
	return connection
}

func moveTestLoad(t *testing.T, connection Queryer, sessionID string) *core.MoveOperation {
	t.Helper()
	operation, err := loadMoveOperationWith(connection, sessionID)
	if err != nil {
		t.Fatal(err)
	}
	return operation
}

func moveTestSave(t *testing.T, connection Queryer, operation *core.MoveOperation) {
	t.Helper()
	if err := saveMoveOperationWith(connection, operation); err != nil {
		t.Fatal(err)
	}
}

func moveTestSaveSession(t *testing.T, path string, record *core.SessionRecord) {
	t.Helper()
	if err := SaveSessionTo(path, record); err != nil {
		t.Fatal(err)
	}
}

// moveTestSet sets the member at the end of keys in value, an object tree
// in jsonvalue form, and returns the changed tree.
func moveTestSet(value any, member any, keys ...string) any {
	object, _ := value.(jsonvalue.Object)
	if len(keys) == 1 {
		object.Set(keys[0], member)
		return object
	}
	inner, _ := object.Get(keys[0])
	object.Set(keys[0], moveTestSet(inner, member, keys[1:]...))
	return object
}

// A dormant fenced in-place failure still owns the worker's hold, so it must
// accept a cancellation request; a resolved or cross-target failure must
// not.
func TestRequestMoveCancellationCoversAFencedFailedMove(t *testing.T) {
	const child = "MJ_TEST_FENCED_FAILED_CANCEL"
	if _, ok := os.LookupEnv(child); !ok {
		root := t.TempDir()
		targets.NewIsolatedTest(targets.TestName(
			"mj_store::database::session_move::tests",
			"TestRequestMoveCancellationCoversAFencedFailedMove",
		)).
			Env(child, "1").
			Env("MJ_INSTANCE", "fenced-failed-cancel").
			IsolatedStore(root).
			Run(t)
		return
	}
	writer := InstallIsolatedTestWriter()
	defer writer.Shutdown()
	cancellationRequested := func(sessionID string) bool {
		t.Helper()
		saved := dtMust(LoadMoveOperation(sessionID))
		if saved == nil {
			t.Fatal("called unwrap on a None value")
		}
		return saved.CancellationRequested
	}
	record := session("fenced-failed", "project")
	dtOK(t, SaveSession(&record))
	fenced := moveTestOperation(&record)
	fenced.OperationID = "move-fenced"
	fenced.Phase = core.MovePhaseFailed
	fenced.InPlace = true
	fenced.InPlaceState.FenceDispatch("store-1")
	dtOK(t, SaveMoveOperation(&fenced))
	dtOK(t, RequestMoveCancellationForOperation(record.ID, "move-fenced"))
	dtTrue(t, cancellationRequested(record.ID))

	// The session-wide form covers the same fenced failure.
	fencedSession := moveTestOperation(&record)
	fencedSession.OperationID = "move-fenced-session"
	fencedSession.Phase = core.MovePhaseFailed
	fencedSession.InPlace = true
	fencedSession.InPlaceState.FenceDispatch("store-1")
	dtOK(t, SaveMoveOperation(&fencedSession))
	dtOK(t, RequestMoveCancellation(record.ID))
	dtTrue(t, cancellationRequested(record.ID))

	// Upgrade-era active phases remain cancellable, while unknown or
	// non-string phases must not cause an unrelated row to be changed.
	for _, entry := range []struct {
		phase    string
		expected bool
	}{
		{`"preparing"`, true},
		{`"starting_queue"`, true},
		{`"future_phase"`, false},
		{"42", false},
	} {
		pending := moveTestOperation(&record)
		pending.OperationID = "move-persisted-phase"
		dtOK(t, SaveMoveOperation(&pending))
		connection := dtRaw(t, DatabasePath())
		dtMust(connection.Exec("UPDATE session_moves SET operation_json=json_set(operation_json, '$.phase', json(?2), '$.cancellation_requested', json('false')) WHERE session_id=?1",
			record.ID, entry.phase))
		dtOK(t, RequestMoveCancellationForOperation(record.ID, pending.OperationID))
		var cancelled bool
		dtOK(t, connection.QueryRow("SELECT json_extract(operation_json, '$.cancellation_requested') FROM session_moves WHERE session_id=?1", record.ID).Scan(&cancelled))
		dtEqual(t, cancelled, entry.expected, "phase "+entry.phase)
	}

	// Restore the session's fenced row for the isolation checks below.
	dtOK(t, SaveMoveOperation(&fencedSession))

	// A cancel for session A never reaches a fenced failure stored for a
	// different session, in either form.
	other := session("fenced-other", "project")
	dtOK(t, SaveSession(&other))
	otherMove := moveTestOperation(&other)
	otherMove.OperationID = "other-fenced"
	otherMove.Phase = core.MovePhaseFailed
	otherMove.InPlace = true
	otherMove.InPlaceState.FenceDispatch("store-1")
	dtOK(t, SaveMoveOperation(&otherMove))
	dtOK(t, RequestMoveCancellation(record.ID))
	dtOK(t, RequestMoveCancellationForOperation(record.ID, "move-fenced-session"))
	dtTrue(t, !cancellationRequested(other.ID), "a cancel bound to session A must not touch session B")

	// A resolved failure (no fence) and a cross-target failure keep their
	// settled outcome.
	for _, entry := range []struct {
		operationID string
		inPlace     bool
		fence       *string
	}{
		{"move-unfenced", true, nil},
		{"move-cross-target", false, dtPtr("store-1")},
	} {
		operation := moveTestOperation(&record)
		operation.OperationID = entry.operationID
		operation.Phase = core.MovePhaseFailed
		operation.InPlace = entry.inPlace
		if entry.fence != nil {
			operation.InPlaceState.FenceDispatch(*entry.fence)
		}
		dtOK(t, SaveMoveOperation(&operation))
		dtOK(t, RequestMoveCancellation(record.ID))
		dtTrue(t, !cancellationRequested(record.ID), entry.operationID, " must stay untouched")
	}
}

// Cancellation and close intent name exactly one operation, so a stale
// caller can never mutate a newer row for the same session.
func TestMoveCancellationAndCloseIntentAreScopedToOneOperation(t *testing.T) {
	const child = "MJ_TEST_SCOPED_MOVE_CANCEL"
	if _, ok := os.LookupEnv(child); !ok {
		root := t.TempDir()
		targets.NewIsolatedTest(targets.TestName(
			"mj_store::database::session_move::tests",
			"TestMoveCancellationAndCloseIntentAreScopedToOneOperation",
		)).
			Env(child, "1").
			Env("MJ_INSTANCE", "scoped-move-cancel").
			IsolatedStore(root).
			Run(t)
		return
	}
	writer := InstallIsolatedTestWriter()
	defer writer.Shutdown()
	record := session("scoped-move", "project")
	record.State = core.SessionStateRunning
	dtOK(t, SaveSession(&record))
	first := moveTestOperation(&record)
	first.OperationID = "move-first"
	first.Phase = core.MovePhaseCapturing
	first.InPlace = true
	dtOK(t, SaveMoveOperation(&first))
	dtTrue(t, !dtMust(MoveHasCloseRequest(record.ID, "move-first")))

	connection := dtRaw(t, DatabasePath())
	dtMust(connection.Exec(`UPDATE session_moves SET close_requested_operation_id='move-first'
                 WHERE session_id=?1`, record.ID))
	dtTrue(t, dtMust(MoveHasCloseRequest(record.ID, "move-first")))
	dtTrue(t, !dtMust(MoveHasCloseRequest(record.ID, "move-second")))

	// A newer row replaces the old one; a stale cancellation must not flip
	// the new row's flag.
	second := moveTestOperation(&record)
	second.OperationID = "move-second"
	second.Phase = core.MovePhaseCapturing
	second.InPlace = true
	dtOK(t, SaveMoveOperation(&second))
	dtOK(t, RequestMoveCancellationForOperation(record.ID, "move-first"))
	saved := dtMust(LoadMoveOperation(record.ID))
	if saved == nil {
		t.Fatal("called unwrap on a None value")
	}
	dtEqual(t, saved.OperationID, "move-second")
	dtTrue(t, !saved.CancellationRequested)
	dtTrue(t, !dtMust(MoveHasCloseRequest(record.ID, "move-second")))

	dtOK(t, RequestMoveCancellationForOperation(record.ID, "move-second"))
	saved = dtMust(LoadMoveOperation(record.ID))
	if saved == nil {
		t.Fatal("called unwrap on a None value")
	}
	dtTrue(t, saved.CancellationRequested)

	// Hard-won: dc20d9a50: a loaded Move shared what its pointers reach with
	// the committed cache, so an edit reached other readers before any save.
	saved.RecoverySession.ID = "edited"
	dtMust(LoadMoveOperations())[0].RecoverySession.ID = "edited"
	dtEqual(t, dtMust(LoadMoveOperation(record.ID)).RecoverySession.ID, record.ID)

	closing := record
	closing.State = core.SessionStateClosing
	dtOK(t, SaveSuspensionIntentWithOrigins(&closing, nil, &core.SuspendConsent{},
		map[string]core.AcceptedOrigin{"repo": {Kind: core.AcceptedOriginKindNoOrigin}}, false, nil, core.CloseKindSuspend))
	dtTrue(t, dtMust(MoveHasCloseRequest(record.ID, "move-second")))
	dtOK(t, RollbackSuspensionAcceptance(&record, false))
	rolledBack := dtMust(LoadSessionRecord(record.ID))
	if rolledBack == nil {
		t.Fatal("called unwrap on a None value")
	}
	dtEqual(t, rolledBack.State, core.SessionStateRunning)
	dtTrue(t, dtMust(LoadClosingConsent(record.ID)) == nil)
	dtTrue(t, !dtMust(MoveHasCloseRequest(record.ID, "move-second")))
}

func TestMoveQueueAdmissionReleasesGenerationWithDiscard(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.sqlite")
	record := session("queue-boundary", "project")
	dtOK(t, saveNewSessionTo(path, &record, nil, false, false))
	connection := moveTestOpen(t, path)
	dtMust(connection.Exec("INSERT INTO session_suspend_generations(session_id, generation) VALUES (?1, 1)", record.ID))
	queued := core.MaterializedQueuedPrompt{
		CommandID:       "queued",
		Kind:            core.QueuedCommandKindPrompt{},
		Content:         []any{map[string]any{"type": "text", "text": "hello"}},
		QueuedAtMs:      1,
		AcceptedOrdinal: nil,
	}
	tx, err := connection.Begin()
	dtOK(t, err)
	dtOK(t, replaceMaterializedQueue(tx, record.ID, []core.MaterializedQueuedPrompt{queued}))
	dtOK(t, tx.Commit())
	intent := moveTestOperation(&record)
	intent.Queue = core.ResumeQueueDispositionDiscard
	intent.QueueAdmissionFinished = true
	dtOK(t, finishMoveQueueAdmissionWith(connection, &intent))
	remaining, err := readMaterializedQueuedPrompts(connection, record.ID)
	dtOK(t, err)
	dtEqual(t, len(remaining), 0)
	var exists bool
	dtOK(t, connection.QueryRow("SELECT EXISTS(SELECT 1 FROM session_suspend_generations WHERE session_id=?1)", record.ID).Scan(&exists))
	dtTrue(t, !exists)
	saved := moveTestLoad(t, connection, record.ID)
	if saved == nil {
		t.Fatal("called unwrap on a None value")
	}
	dtTrue(t, saved.QueueAdmissionFinished)
}

// Discard clears the queue but keeps the started work the Move carried, which
// is already at the destination.
func TestMoveQueueAdmissionDiscardKeepsCarriedWork(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.sqlite")
	record := session("queue-carried", "project")
	dtOK(t, saveNewSessionTo(path, &record, nil, false, false))
	connection := moveTestOpen(t, path)
	row := func(id string) core.MaterializedQueuedPrompt {
		return core.MaterializedQueuedPrompt{
			CommandID: id, Kind: core.QueuedCommandKindPrompt{},
			Content: []any{map[string]any{"type": "text", "text": id}}, QueuedAtMs: 1,
		}
	}
	tx, err := connection.Begin()
	dtOK(t, err)
	dtOK(t, replaceMaterializedQueue(tx, record.ID, []core.MaterializedQueuedPrompt{row("P"), row("Q1"), row("later"), row("Q2")}))
	dtOK(t, tx.Commit())
	intent := moveTestOperation(&record)
	intent.Queue = core.ResumeQueueDispositionDiscard
	intent.QueueAdmissionFinished = true
	intent.AcceptedPreparation = &core.MovePreparation{
		CarriedCommands: []core.MaterializedQueuedPrompt{row("P")},
		QueuedCommands:  []core.MaterializedQueuedPrompt{row("Q1"), row("Q2")},
	}
	dtOK(t, finishMoveQueueAdmissionWith(connection, &intent))
	remaining, err := readMaterializedQueuedPrompts(connection, record.ID)
	dtOK(t, err)
	var ids []string
	for _, prompt := range remaining {
		ids = append(ids, prompt.CommandID)
	}
	dtEqual(t, strings.Join(ids, ","), "P")
}

func TestSchemaPreservesLegacyMoveOrchestratorChoices(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy-move.sqlite")
	source := session("source", "project")
	source.Subagents = &core.SubagentPolicy{
		Mode:            core.SubagentPolicyMjolnir,
		Straightforward: &core.SubagentChoice{Model: "my-worker-model"},
		Orchestrators:   true,
	}
	connection := moveTestOpen(t, path)
	tx, err := connection.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if err := insertSession(tx, &source, configuredSessionsRoot()); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	operation := moveTestOperation(&source)
	encoded, err := json.Marshal(&operation)
	if err != nil {
		t.Fatal(err)
	}
	intent, err := jsonvalue.Parse(encoded)
	if err != nil {
		t.Fatal(err)
	}
	intent = moveTestSet(intent, false, "selection", "supervisors")
	intent = moveTestSet(intent, true, "recovery_session", "supervisors")
	recovery, _ := intent.(jsonvalue.Object).Get("recovery_session")
	subagents, _ := recovery.(jsonvalue.Object).Get("subagents")
	policy := subagents.(jsonvalue.Object)
	policy.Delete("orchestrators")
	intent = moveTestSet(intent, policy, "recovery_session", "subagents")
	text, err := jsonvalue.Marshal(intent)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := connection.Exec("INSERT INTO session_moves(session_id, operation_id, operation_json) VALUES (?1, ?2, ?3)",
		source.ID, operation.OperationID, string(text)); err != nil {
		t.Fatal(err)
	}
	restored := moveTestLoad(t, connection, source.ID)
	if restored == nil || restored.RecoverySession == nil {
		t.Fatal("the legacy intent must decode")
	}
	if !reflect.DeepEqual(restored.RecoverySession.Subagents, source.Subagents) {
		t.Fatalf("recovery policy = %+v", restored.RecoverySession.Subagents)
	}
	selected := restored.Selection.Subagents
	if selected == nil || selected.Mode != core.SubagentPolicyMjolnir || selected.Orchestrators ||
		selected.Straightforward == nil || selected.Straightforward.Model != "my-worker-model" {
		t.Fatalf("selection policy = %+v", selected)
	}
	canonical, err := json.Marshal(&restored.Selection)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(canonical), "supervisors") {
		t.Fatalf("canonical selection kept the legacy opt-in: %s", canonical)
	}

	intent = moveTestSet(intent, nil, "recovery_session")
	text, err = jsonvalue.Marshal(intent)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := connection.Exec("UPDATE session_moves SET operation_json=?2 WHERE session_id=?1", source.ID, string(text)); err != nil {
		t.Fatal(err)
	}
	withoutSnapshot := moveTestLoad(t, connection, source.ID)
	if withoutSnapshot == nil || !reflect.DeepEqual(withoutSnapshot.Selection, restored.Selection) {
		t.Fatalf("selection without a snapshot = %+v", withoutSnapshot)
	}
}

func TestMigrationPreconditionsCarryTerminalMovesAndBlockActiveOrOwnedMoves(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "store.sqlite3")
	source := session("source", "project")
	schemaTestSaveSession(t, path, source)
	connection := schemaTestOpen(t, path)
	schemaTestExec(t, connection, "DELETE FROM session_targets")
	intent := moveTestOperation(&source)
	intent.RecoverySession = nil
	intent.Phase = core.MovePhaseCompleted
	encode := func(value any) string {
		t.Helper()
		encoded, err := core.SerdeJSON(value)
		schemaTestMust(t, err)
		return string(encoded)
	}
	schemaTestExec(t, connection, "INSERT INTO session_moves(session_id,operation_id,operation_json) VALUES (?1,?2,?3)",
		source.ID, intent.OperationID, encode(intent))
	inspect := func() MigrationPreconditions {
		t.Helper()
		result, err := InspectMigrationPreconditions(connection, root)
		schemaTestMust(t, err)
		return result
	}
	update := func(text string) {
		t.Helper()
		schemaTestExec(t, connection, "UPDATE session_moves SET operation_json=?1", text)
	}
	carried := inspect()
	if carried.CarriedMoves != 1 || len(carried.Blockers) != 0 {
		t.Fatalf("%+v", carried)
	}
	intent.Phase = core.MovePhaseFailed
	update(encode(intent))
	if got := inspect().CarriedMoves; got != 1 {
		t.Fatalf("failed: %d carried", got)
	}
	intent.Phase = core.MovePhaseCancelled
	intent.QueueAdmissionFinished = true
	update(encode(intent))
	if got := inspect().CarriedMoves; got != 1 {
		t.Fatalf("cancelled: %d carried", got)
	}
	intent.Phase = core.MovePhaseCapturing
	update(encode(intent))
	if got := inspect().Blockers; len(got) != 1 {
		t.Fatalf("capturing: %q", got)
	}
	intent.Phase = core.MovePhaseFailed
	intent.InPlace = true
	store := "worker-store"
	intent.InPlaceState.FenceDispatch(store)
	update(encode(intent))
	if got := inspect().Blockers; len(got) != 1 {
		t.Fatalf("in place: %q", got)
	}
	var legacy map[string]any
	schemaTestMust(t, json.Unmarshal([]byte(encode(intent)), &legacy))
	legacy["phase"] = "closing_source"
	legacy["in_place"] = false
	legacy["selection"] = nil
	decoded, err := core.DecodeStoredMoveOperationJSON(encode(legacy))
	schemaTestMust(t, err)
	if decoded.Legacy == nil {
		t.Fatal("the edited intent does not decode as a legacy Move")
	}
	update(encode(legacy))
	if got := inspect().Blockers; len(got) != 1 {
		t.Fatalf("legacy closing: %q", got)
	}
	legacy["phase"] = "completed"
	update(encode(legacy))
	if got := inspect().CarriedMoves; got != 1 {
		t.Fatalf("legacy completed: %d carried", got)
	}
}

// Acceptance removes the settings and queues the line that says so together: a
// refused one leaves the settings saved and says nothing.
func TestMoveAcceptanceDropsSettingsAndQueuesTheirNoticeTogether(t *testing.T) {
	const name = "TestMoveAcceptanceDropsSettingsAndQueuesTheirNoticeTogether"
	const marker = "MJ_TEST_MOVE_DROPPED_SETTINGS"
	if _, ok := os.LookupEnv(marker); !ok {
		targets.NewIsolatedTest(targets.TestName("mj_store::database::session_move::tests", name)).
			Env(marker, "1").
			IsolatedStore(t.TempDir()).
			Run(t)
		return
	}
	writer := InstallIsolatedTestWriter()
	defer writer.Shutdown()
	parent := session("parent-session", "project")
	parent.State = core.SessionStateRunning
	dtOK(t, SaveSession(&parent))
	child := session("borrower-session", "project")
	child.State = core.SessionStateParked
	child.ResourceAllocation = core.SessionResourceAllocationContainer{Cpus: 4, MemoryBytes: 8 << 30}
	child.AdditionalMounts = []core.AdditionalMount{{Source: "/saved/library", Destination: "/library", Access: core.MountAccessRo}}
	relation := testSubagent(parent.ID, child.ID)
	dtOK(t, SaveSubagentSession(&child, &relation))
	moving := moveTestOperation(&child)
	moving.InPlace = true
	moving.Selection.ClearResourceAllocation = true
	words := l10n.Msg("Dropped %s.", "/saved/library")
	stored := func() (core.SessionResourceAllocation, []core.AdditionalMount, []SessionNotice) {
		t.Helper()
		record := dtMust(LoadSessionRecord(child.ID))
		return record.ResourceAllocation, record.AdditionalMounts, dtMust(LoadSessionNotices(child.ID))
	}

	dtMust(BeginContainerUpgrade(parent.ID, "upgrade", new(atomic.Bool), targets.ContainerUpgradeTestPlan(parent.ID), nil))
	if !dtMust(TryCommitContainerUpgrade(parent.ID, "upgrade", nil)).IsCommitted() {
		t.Fatal("the upgrade did not commit")
	}
	if err := AcceptMoveOperation(&moving, true, &words); err == nil {
		t.Fatal("a Move was accepted during the upgrade")
	}
	if size, mounts, notices := stored(); size != child.ResourceAllocation || !reflect.DeepEqual(mounts, child.AdditionalMounts) || len(notices) != 0 {
		t.Fatalf("a refused Move left %+v, %+v and %+v", size, mounts, notices)
	}
	// A write that fails after the notice is queued takes the notice with it.
	broken := moving.Selection
	writable := core.AdditionalMount{Source: "/other", Destination: "/other", Access: core.MountAccessRw}
	twice := []core.AdditionalMount{writable, writable}
	broken.AdditionalMounts = &twice
	if err := AcceptUnchangedMove("move-broken", &broken, &words); err == nil {
		t.Fatal("the same directory was attached twice")
	}
	if size, mounts, notices := stored(); size != child.ResourceAllocation || !reflect.DeepEqual(mounts, child.AdditionalMounts) || len(notices) != 0 {
		t.Fatalf("a failed Move left %+v, %+v and %+v", size, mounts, notices)
	}

	// Repeating an acceptance whose answer was lost queues nothing more.
	for range 2 {
		dtOK(t, AcceptUnchangedMove(moving.OperationID, &moving.Selection, &words))
		size, mounts, notices := stored()
		want := []SessionNotice{{CommandID: "move-one-settings-notice", SessionID: child.ID, Text: "Dropped /saved/library.", Words: &words}}
		if size != nil || len(mounts) != 0 || !reflect.DeepEqual(notices, want) {
			t.Fatalf("the Move left %+v, %+v and %+v", size, mounts, notices)
		}
	}
}

func TestBorrowedMoveAndContainerUpgradeAreTransactionallyExclusive(t *testing.T) {
	const name = "TestBorrowedMoveAndContainerUpgradeAreTransactionallyExclusive"
	const marker = "MJ_TEST_MOVE_UPGRADE_FENCE"
	if _, ok := os.LookupEnv(marker); !ok {
		directory := t.TempDir()
		targets.NewIsolatedTest(targets.TestName("mj_store::database::session_move::tests", name)).
			Env(marker, "1").
			IsolatedStore(directory).
			Run(t)
		return
	}
	writer := InstallIsolatedTestWriter()
	defer writer.Shutdown()
	parent := session("parent-session", "project")
	parent.State = core.SessionStateRunning
	dtOK(t, SaveSession(&parent))
	child := session("borrower-session", "project")
	child.State = core.SessionStateParked
	relation := testSubagent(parent.ID, child.ID)
	dtOK(t, SaveSubagentSession(&child, &relation))
	moving := moveTestOperation(&child)
	moving.InPlace = true
	dtOK(t, AcceptMoveOperation(&moving, true, nil))
	dtMust(BeginContainerUpgrade(parent.ID, "upgrade", new(atomic.Bool), targets.ContainerUpgradeTestPlan(parent.ID), nil))
	if dtMust(TryCommitContainerUpgrade(parent.ID, "upgrade", nil)).IsCommitted() {
		t.Fatal("the upgrade committed across an active borrowed Move")
	}
	moving.Phase = core.MovePhaseCompleted
	dtOK(t, SaveMoveOperation(&moving))
	if !dtMust(TryCommitContainerUpgrade(parent.ID, "upgrade", nil)).IsCommitted() {
		t.Fatal("the upgrade did not commit once the Move completed")
	}
	moving.Phase = core.MovePhaseCapturing
	err := AcceptMoveOperation(&moving, true, nil)
	if err == nil || !strings.Contains(err.Error(), "being upgraded") {
		t.Fatalf("accepting a Move during the upgrade: %v", err)
	}
}

func TestMoveDestinationFencePurgesOnlySourceAndHistoricalClosedBorrowers(t *testing.T) {
	const name = "TestMoveDestinationFencePurgesOnlySourceAndHistoricalClosedBorrowers"
	const child = "MJ_TEST_MOVE_BORROWED_TRANSCRIPTS"
	if _, ok := os.LookupEnv(child); !ok {
		directory := t.TempDir()
		targets.NewIsolatedTest(targets.TestName("mj_store::database::session_move::tests", name)).
			Env(child, "1").
			IsolatedStore(directory).
			Run(t)
		return
	}
	writer := InstallIsolatedTestWriter()
	defer writer.Shutdown()
	parent := session("parent", "project")
	parent.State = core.SessionStateRunning
	place := func(parent *core.SessionRecord, generation string) {
		t.Helper()
		parent.Target = core.TargetLocatorLocalBare{WorkerRoot: core.LocalPathFixture(fmt.Sprintf("/fixture/%s/parent", generation))}
		dtOK(t, SaveSession(parent))
	}
	addChild := func(id, parentID string, state core.SessionState, own bool) {
		t.Helper()
		record := session(id, "project")
		record.State = state
		relation := testSubagent(parentID, id)
		relation.Orchestrator = id == "old" || id == "orchestrator"
		if id == "independent-reviewer" {
			relation.Kind = core.SubagentKindReviewer
		}
		dtOK(t, RegisterSubagentWithStartup(&record, &relation, []StartupDelivery{}, nil, nil, own))
		body := string(dtMust(json.Marshal(core.TranscriptBody(core.TranscriptBodySystem{Text: id}))))
		dtMust(AppendToolDetail(core.CurrentDataLayout().Root(), id, "detail", body))
	}
	exists := func(id string) bool {
		t.Helper()
		row := dtMust(LoadSessionRecord(id)) != nil
		// Rust's `is_file`: follows symlinks and accepts only a regular file.
		info, err := os.Stat(filepath.Join(core.CurrentDataLayout().ToolDetailsDir(), id+".mjtd"))
		if file := err == nil && info.Mode().IsRegular(); row != file {
			t.Fatalf("%s: row %v, tool details %v", id, row, file)
		}
		return row
	}
	place(&parent, "historical")
	addChild("old", "parent", core.SessionStateRunning, false)
	addChild("nested", "old", core.SessionStateStopped, false)
	addChild("orchestrator", "parent", core.SessionStateRunning, true)
	addChild("orchestrator-child", "orchestrator", core.SessionStateStopped, false)
	addChild("ancestor", "parent", core.SessionStateRunning, false)
	addChild("independent-reviewer", "ancestor", core.SessionStateStopped, true)
	for _, update := range []struct {
		id    string
		state core.SessionState
	}{
		{"old", core.SessionStateError},
		{"orchestrator", core.SessionStateStopped},
		{"ancestor", core.SessionStateStopped},
	} {
		owner := dtMust(LoadSessionRecord(update.id))
		if owner == nil {
			t.Fatalf("called unwrap on None: %s", update.id)
		}
		owner.State = update.state
		dtOK(t, SaveLifecycleSession(owner))
	}
	place(&parent, "source")
	addChild("source", "parent", core.SessionStateStopped, false)
	intent := moveTestOperation(&parent)
	intent.InPlace = true
	intent.Phase = core.MovePhaseDispatchReleased
	dtOK(t, CommitInPlaceDispatchReleased(&intent))
	if !(exists("source") && exists("old")) {
		t.Fatal("an in-place dispatch must not purge")
	}
	intent.InPlace = false
	intent.Phase = core.MovePhaseCancelled
	dtOK(t, SaveMoveOperation(&intent))
	if !(exists("source") && exists("old")) {
		t.Fatal("a cancelled Move must not purge")
	}
	intent.Phase = core.MovePhaseDestinationStarting
	dtOK(t, SaveMoveOperation(&intent))

	place(&parent, "destination")
	addChild("destination", "parent", core.SessionStateStopped, false)
	addChild("live", "parent", core.SessionStateRunning, false)
	intent.Phase = core.MovePhaseDestinationOwns
	intent.DestinationTarget = parent.Target
	intent.QueueAdmissionStarted = true
	connection := dtMust(open(DatabasePath()))
	defer connection.Close()
	dtMust(connection.Exec(`CREATE TRIGGER reject_purge BEFORE DELETE ON sessions
            WHEN OLD.session_id='source' BEGIN SELECT RAISE(ABORT, 'injected purge failure'); END;`))
	err := CommitMoveDestinationOwns(&intent, &parent, nil)
	if err == nil || !strings.Contains(err.Error(), "injected purge failure") {
		t.Fatalf("commit error = %v", err)
	}
	dtEqual(t, dtMust(LoadMoveOperation("parent")).Phase, core.MovePhaseDestinationStarting)
	if !(exists("nested") && exists("old") && exists("source")) {
		t.Fatal("a failed purge must keep every borrower")
	}

	dtMust(connection.Exec("DROP TRIGGER reject_purge"))
	dtOK(t, CommitMoveDestinationOwns(&intent, &parent, nil))
	dtEqual(t, dtMust(LoadMoveOperation("parent")).Phase, core.MovePhaseDestinationOwns)
	for _, id := range []string{"old", "nested", "source"} {
		if exists(id) {
			t.Fatalf("%s survived the ownership fence", id)
		}
	}
	for _, id := range []string{
		"destination",
		"live",
		"orchestrator",
		"orchestrator-child",
		"ancestor",
		"independent-reviewer",
	} {
		if !exists(id) {
			t.Fatalf("%s was purged", id)
		}
	}
}

func TestInPlaceMoveOutcomeDoesNotFailACloseOwnedRow(t *testing.T) {
	path := filepath.Join(t.TempDir(), "controller.sqlite")
	record := session("moving", "project")
	record.State = core.SessionStateClosing
	moveTestSaveSession(t, path, &record)
	connection := moveTestOpen(t, path)
	intent := moveTestOperation(&record)
	intent.InPlace = true
	intent.Phase = core.MovePhaseCancelled
	intent.CancellationRequested = true
	moveTestSave(t, connection, &intent)
	if _, err := connection.Exec("UPDATE session_moves SET close_requested_operation_id=operation_id WHERE session_id=?1", record.ID); err != nil {
		t.Fatal(err)
	}
	failure := "failure"
	stateOf := func() core.SessionState {
		t.Helper()
		state, err := LoadStateFrom(path)
		if err != nil {
			t.Fatal(err)
		}
		return state.Sessions.Index(record.ID).State
	}
	failed, err := saveMoveOutcomeWith(connection, &intent, &failure, &core.KindedSessionFailure{Kind: core.SessionFailureMove, Text: failure}, true, core.NoInPlaceMoveNotice)
	if err != nil {
		t.Fatal(err)
	}
	if failed {
		t.Fatal("the Move failed a Close-owned row")
	}
	if state := stateOf(); state != core.SessionStateClosing {
		t.Fatalf("state %s", state)
	}
	if _, err := connection.Exec("UPDATE session_moves SET close_requested_operation_id=NULL WHERE session_id=?1", record.ID); err != nil {
		t.Fatal(err)
	}
	failed, err = saveMoveOutcomeWith(connection, &intent, &failure, &core.KindedSessionFailure{Kind: core.SessionFailureMove, Text: failure}, true, core.NoInPlaceMoveNotice)
	if err != nil {
		t.Fatal(err)
	}
	if !failed {
		t.Fatal("the Move did not fail its own Closing row")
	}
	if state := stateOf(); state != core.SessionStateError {
		t.Fatalf("state %s", state)
	}
}

// Hard-won: #1709: Move-owned Closing without durable Suspend consent was torn down on restart.
func TestInPlaceMoveOutcomeRequiresDurableCloseAuthority(t *testing.T) {
	for _, test := range []struct {
		inPlace, resolved bool
		marker            int
		consent           bool
		expectedError     bool
	}{
		{false, false, 1, false, true},
		{true, false, 1, false, false},
		{true, false, 0, false, true},
		{true, false, 2, false, true},
		{true, true, 1, false, false},
		{true, true, 0, true, true},
		{true, true, 2, true, true},
		{true, true, 1, true, false},
		{true, false, 1, true, false},
		{true, false, 0, true, true},
		{true, true, 0, false, true},
	} {
		label := fmt.Sprintf("in_place=%t resolved=%t marker=%d consent=%t", test.inPlace, test.resolved, test.marker, test.consent)
		path := filepath.Join(t.TempDir(), "controller.sqlite")
		record := session("moving", "project")
		record.State = core.SessionStateClosing
		moveTestSaveSession(t, path, &record)
		connection := moveTestOpen(t, path)
		intent := moveTestOperation(&record)
		intent.InPlace = test.inPlace
		intent.Phase = core.MovePhaseCancelled
		intent.CancellationRequested = true
		intent.QueueAdmissionStarted = false
		intent.QueueAdmissionFinished = test.resolved
		moveTestSave(t, connection, &intent)
		switch test.marker {
		case 1:
			if _, err := connection.Exec("UPDATE session_moves SET close_requested_operation_id=operation_id WHERE session_id=?1", record.ID); err != nil {
				t.Fatal(err)
			}
		case 2:
			if _, err := connection.Exec("UPDATE session_moves SET close_requested_operation_id='stale-operation' WHERE session_id=?1", record.ID); err != nil {
				t.Fatal(err)
			}
		}
		if test.consent {
			if _, err := connection.Exec("UPDATE sessions SET closing_consent='{}' WHERE session_id=?1", record.ID); err != nil {
				t.Fatal(err)
			}
		}
		failure := "failure"
		failed, err := saveMoveOutcomeWith(connection, &intent, &failure, &core.KindedSessionFailure{Kind: core.SessionFailureMove, Text: failure}, true, core.NoInPlaceMoveNotice)
		if err != nil {
			t.Fatalf("%s: %v", label, err)
		}
		if failed != test.expectedError {
			t.Fatalf("%s: failed %t", label, failed)
		}
		var state string
		var savedConsent *string
		if err := connection.QueryRow("SELECT state, closing_consent FROM sessions WHERE session_id=?1", record.ID).Scan(&state, &savedConsent); err != nil {
			t.Fatal(err)
		}
		wantState := "closing"
		if test.expectedError {
			wantState = "error"
		}
		if state != wantState {
			t.Fatalf("%s: state %s", label, state)
		}
		if test.consent && !test.expectedError {
			if savedConsent == nil || *savedConsent != "{}" {
				t.Fatalf("%s: consent %v", label, savedConsent)
			}
		} else if savedConsent != nil {
			t.Fatalf("%s: consent %q", label, *savedConsent)
		}
		connection.Close()
	}
}

func TestInPlaceMoveOutcomeRollsBackIfItsNoticeCannotBeQueued(t *testing.T) {
	path := filepath.Join(t.TempDir(), "controller.sqlite")
	record := session("moving", "project")
	moveTestSaveSession(t, path, &record)
	connection := moveTestOpen(t, path)
	intent := moveTestOperation(&record)
	intent.InPlace = true
	moveTestSave(t, connection, &intent)
	if _, err := connection.Exec(`CREATE TRIGGER refuse_move_notice BEFORE INSERT ON session_notices
		BEGIN SELECT RAISE(ABORT, 'notice write failed'); END;`); err != nil {
		t.Fatal(err)
	}
	intent.Phase = core.MovePhaseCancelled
	intent.QueueAdmissionFinished = true
	if _, err := saveMoveOutcomeWith(connection, &intent, nil, nil, false, core.InPlaceMoveCancelledAfterSwitch); err == nil || !strings.Contains(err.Error(), "notice write failed") {
		t.Fatalf("save cancelled Move: %v", err)
	}
	if loaded := moveTestLoad(t, connection, record.ID); loaded == nil || loaded.Phase != core.MovePhaseCapturing {
		t.Fatalf("Move committed without its notice: %+v", loaded)
	}
}

func TestMoveOutcomeCommitsTheMessageWithTheResultAndRollsBackBothOnFailure(t *testing.T) {
	path := filepath.Join(t.TempDir(), "controller.sqlite")
	record := session("moving", "project")
	record.State = core.SessionStateClosing
	record.DraftInput = "a concurrent draft"
	moveTestSaveSession(t, path, &record)
	connection := moveTestOpen(t, path)
	if _, err := connection.Exec("UPDATE sessions SET close_kind='close' WHERE session_id=?1", record.ID); err != nil {
		t.Fatal(err)
	}
	intent := moveTestOperation(&record)
	moveTestSave(t, connection, &intent)
	if _, err := connection.Exec(`CREATE TRIGGER refuse_move_message BEFORE UPDATE OF last_error ON sessions
             BEGIN SELECT RAISE(ABORT, 'message write failed'); END;`); err != nil {
		t.Fatal(err)
	}
	intent.Phase = core.MovePhaseFailed
	diagnostic, message := "private diagnostic", "public message"
	intent.Error = &diagnostic
	if _, err := saveMoveOutcomeWith(connection, &intent, &message, &core.KindedSessionFailure{Kind: core.SessionFailureMove, Text: message}, true, core.NoInPlaceMoveNotice); err == nil {
		t.Fatal("the refused message must fail the outcome")
	}
	if loaded := moveTestLoad(t, connection, record.ID); loaded == nil || loaded.Phase != core.MovePhaseCapturing {
		t.Fatalf("intent after the failed outcome = %+v", loaded)
	}
	failedWrite, err := LoadStateFrom(path)
	if err != nil {
		t.Fatal(err)
	}
	if stored := failedWrite.Sessions.Index(record.ID); stored.LastError != nil || stored.State != core.SessionStateClosing {
		t.Fatalf("session after the failed outcome = %v, %s", stored.LastError, stored.State)
	}
	if _, err := connection.Exec("DROP TRIGGER refuse_move_message"); err != nil {
		t.Fatal(err)
	}
	if _, err := saveMoveOutcomeWith(connection, &intent, &message, &core.KindedSessionFailure{Kind: core.SessionFailureMove, Text: message}, true, core.NoInPlaceMoveNotice); err != nil {
		t.Fatal(err)
	}
	var closeKind *string
	if err := connection.QueryRow("SELECT close_kind FROM sessions WHERE session_id=?1", record.ID).Scan(&closeKind); err != nil {
		t.Fatal(err)
	}
	if closeKind != nil {
		t.Fatalf("a failed move leaves close kind %q", *closeKind)
	}
	connection.Close()
	restored, err := LoadStateFrom(path)
	if err != nil {
		t.Fatal(err)
	}
	stored := restored.Sessions.Index(record.ID)
	if stored.State != core.SessionStateError {
		t.Fatalf("state = %s", stored.State)
	}
	if stored.LastError == nil || *stored.LastError != "public message" {
		t.Fatalf("last error = %v", stored.LastError)
	}
	if stored.DraftInput != "a concurrent draft" {
		t.Fatalf("draft = %q", stored.DraftInput)
	}
	reader, err := openReader(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	if loaded := moveTestLoad(t, reader, record.ID); loaded == nil || !reflect.DeepEqual(*loaded, intent) {
		t.Fatalf("stored intent = %+v", loaded)
	}
}

func TestStoppedMoveSourcePreservesSuspendKindUntilResume(t *testing.T) {
	path := filepath.Join(t.TempDir(), "move-close.sqlite")
	child := session("child", "project")
	child.State = core.SessionStateStopped
	moveTestSaveSession(t, path, &child)
	parent := session("parent", "project")
	moveTestSaveSession(t, path, &parent)
	connection := moveTestOpen(t, path)
	for _, statement := range []string{
		"INSERT INTO subagent_sessions(child_session_id,parent_session_id,request_key,record_json) VALUES ('child','parent','child','{}')",
		"UPDATE sessions SET close_kind='suspend' WHERE session_id='child'",
	} {
		if _, err := connection.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	kind := func() *string {
		t.Helper()
		var stored *string
		if err := connection.QueryRow("SELECT close_kind FROM sessions WHERE session_id='child'").Scan(&stored); err != nil {
			t.Fatal(err)
		}
		return stored
	}
	if err := saveResumedSessionTo(path, &child, nil); err != nil {
		t.Fatal(err)
	}
	if stored := kind(); stored == nil || *stored != "suspend" {
		t.Fatalf("close kind %v", stored)
	}
	suspend := core.CloseKindSuspend
	disposition := core.RecipientDispositionOf(ptrTo(core.SessionStateStopped), &suspend, nil, false, true, false)
	if disposition != core.RecipientDispositionResumable {
		t.Fatalf("disposition %v", disposition)
	}
	child.State = core.SessionStateRunning
	if err := saveResumedSessionTo(path, &child, nil); err != nil {
		t.Fatal(err)
	}
	if stored := kind(); stored != nil {
		t.Fatalf("close kind %q after resume", *stored)
	}
}

func ptrTo[T any](value T) *T { return &value }

func TestCommittedMovesFollowPhaseChangesAndCascadingDeletion(t *testing.T) {
	path := filepath.Join(t.TempDir(), "controller.sqlite")
	record := session("moving", "project")
	moveTestSaveSession(t, path, &record)
	intent := moveTestOperation(&record)
	moveTestSave(t, moveTestOpen(t, path), &intent)
	writer := committedTestWriter(t, path)
	held := committedSnapshot(t, writer.writer)
	if !reflect.DeepEqual(*held.Moves.Index("moving"), intent) {
		t.Fatalf("bootstrapped move = %+v", *held.Moves.Index("moving"))
	}
	failed := intent
	failed.Phase = core.MovePhaseFailed
	if err := committedExecute(writer.writer, "fail move", func(connection *Connection) error {
		return saveMoveOperationWith(connection, &failed)
	}); err != nil {
		t.Fatal(err)
	}
	if phase := committedSnapshot(t, writer.writer).Moves.Index("moving").Phase; phase != core.MovePhaseFailed {
		t.Fatalf("published phase = %s", phase)
	}
	if phase := held.Moves.Index("moving").Phase; phase != core.MovePhaseCapturing {
		t.Fatalf("held phase = %s", phase)
	}
	if err := committedExecute(writer.writer, "delete moving session", func(connection *Connection) error {
		_, err := connection.Exec("DELETE FROM sessions WHERE session_id='moving'")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if !committedSnapshot(t, writer.writer).Moves.IsEmpty() {
		t.Fatal("a cascading delete must withdraw the move")
	}
}

func TestMoveBoundariesSurviveDatabaseReopenAndRetainTheSourceLocator(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mj.sqlite3")
	record := session("move-reopen", "project")
	template, err := core.UnmarshalTargetTemplateJSON([]byte(`{"kind":"ssh-podman","host":"original.test","image":"test","user":"builder"}`))
	if err != nil {
		t.Fatal(err)
	}
	runtimeSettings := core.TargetRuntimeSettingsFromTemplate(template)
	runtimeSettings.MachineFingerprint = strings.Repeat("a", 64)
	record.TargetRuntime = &runtimeSettings
	record.Target = core.TargetLocatorSshPodman{
		Host:             "original.test",
		ContainerID:      "source-container",
		WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{},
	}
	moveTestSaveSession(t, path, &record)
	intent := moveTestOperation(&record)
	for _, phase := range []core.MovePhase{
		core.MovePhaseCapturing,
		core.MovePhaseTransferring,
		core.MovePhaseRestoring,
		core.MovePhaseDestinationOwns,
		core.MovePhaseFailed,
		core.MovePhaseCompleted,
	} {
		intent.Phase = phase
		if phase == core.MovePhaseDestinationOwns {
			intent.QueueAdmissionStarted = true
			intent.DestinationTarget = record.Target
			store := "durable-destination"
			intent.DestinationStoreID = &store
		}
		if phase == core.MovePhaseCompleted {
			intent.QueueAdmissionFinished = true
		}
		connection, err := open(path)
		if err != nil {
			t.Fatal(err)
		}
		moveTestSave(t, connection, &intent)
		connection.Close()
		reopened, err := openReader(path)
		if err != nil {
			t.Fatal(err)
		}
		restored := moveTestLoad(t, reopened, record.ID)
		reopened.Close()
		if restored == nil || !reflect.DeepEqual(*restored, intent) {
			t.Fatalf("%s: restored = %+v", phase, restored)
		}
		if !reflect.DeepEqual(restored.SourceTarget, record.Target) {
			t.Fatalf("%s: source target = %+v", phase, restored.SourceTarget)
		}
		if restored.RetainsCheckpoint() != (phase != core.MovePhaseCompleted) {
			t.Fatalf("%s: retains checkpoint = %v", phase, restored.RetainsCheckpoint())
		}
	}
}

// moveTestRemoveHarness rewrites a stored recovery snapshot to name a harness
// the current binary no longer knows.
func moveTestRemoveHarness(t *testing.T, connection *Connection) {
	t.Helper()
	result, err := connection.Exec(`UPDATE session_moves
                 SET operation_json = replace(operation_json, '"harness_kind":"codex"', '"harness_kind":"zcode"')
                 WHERE session_id = 'move-removed-harness'`)
	if err != nil {
		t.Fatal(err)
	}
	if rewritten, _ := result.RowsAffected(); rewritten != 1 {
		t.Fatalf("the test session must store a codex harness to rewrite: %d", rewritten)
	}
}

// Hard-won: 04d4b7f0: a completed move naming a removed harness stopped daemon startup.
func TestBulkLoadSkipsAMoveIntentWhoseHarnessNoLongerDecodes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mj.sqlite3")
	good := session("move-good", "project")
	staleSession := session("move-removed-harness", "project")
	moveTestSaveSession(t, path, &good)
	moveTestSaveSession(t, path, &staleSession)
	connection := moveTestOpen(t, path)
	goodOperation := moveTestOperation(&good)
	moveTestSave(t, connection, &goodOperation)
	staleOperation := moveTestOperation(&staleSession)
	staleOperation.OperationID = "move-two"
	moveTestSave(t, connection, &staleOperation)
	// Simulate a row recorded before a harness was removed: rewrite the
	// stored recovery snapshot to name a harness the current binary no
	// longer knows, so the row fails to decode.
	moveTestRemoveHarness(t, connection)
	loaded, err := loadMoveOperationsWith(connection)
	if err != nil {
		t.Fatal(err)
	}
	if len(loaded) != 1 {
		t.Fatalf("the undecodable row must be skipped, not fail the load: %d", len(loaded))
	}
	if loaded[0].Selection.SessionID != good.ID {
		t.Fatalf("loaded %s", loaded[0].Selection.SessionID)
	}
}

func TestInPlaceIntentRoundTripsAndALegacyRowWithoutItReadsAsAFreshEnvironment(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mj.sqlite3")
	record := session("move-in-place", "project")
	moveTestSaveSession(t, path, &record)
	connection := moveTestOpen(t, path)
	intent := moveTestOperation(&record)
	intent.InPlace = true
	reason := "Weekly quota exhausted"
	continuation := core.QuotaMoveContinuationResumeGoal
	intent.QuotaStopReason = &reason
	intent.QuotaContinuation = &continuation
	intent.LoginRecovery = &core.MoveLoginRecovery{CompletedOrdinal: 7, RejectedLogin: "rejected-login"}
	moveTestSave(t, connection, &intent)
	var stored string
	if err := connection.QueryRow("SELECT operation_json FROM session_moves WHERE session_id=?1", record.ID).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stored, `"in_place":true`) {
		t.Fatalf("the in-place choice must be durable: %s", stored)
	}
	if restored := moveTestLoad(t, connection, record.ID); restored == nil || !reflect.DeepEqual(*restored, intent) {
		t.Fatalf("restored = %+v", restored)
	}
	legacyConsent := strings.Replace(stored, `"discard_untracked":"None"`, `"discard_untracked":{"Shown":[{"Path":{"path":"notes"}}]}`, 1)
	legacyConsent = strings.Replace(legacyConsent, `"abort_operations":"None"`, `"abort_operations":{"Shown":[{"kind":"Merge"}]}`, 1)
	schemaTestExec(t, connection, "UPDATE session_moves SET operation_json=?1 WHERE session_id=?2", legacyConsent, record.ID)
	restored := moveTestLoad(t, connection, record.ID)
	if restored == nil || !bool(restored.Consent.DiscardUntracked && restored.Consent.AbortOperations) {
		t.Fatalf("legacy move consent: %+v", restored)
	}
	moveTestSave(t, connection, restored)
	var saved string
	if err := connection.QueryRow("SELECT operation_json FROM session_moves WHERE session_id=?1", record.ID).Scan(&saved); err != nil || !strings.Contains(saved, `"discard_untracked":"Any"`) || !strings.Contains(saved, `"abort_operations":"Any"`) {
		t.Fatalf("saved move %s: %v", saved, err)
	}
	// Older builds stored the preflight the user was shown, in their own form.
	shown := core.MovePreparation{Selection: intent.Selection, SuspendPreflight: &core.SuspendPreflight{SessionID: record.ID}}
	accepted := intent
	core.MoveMachineStep(&accepted, core.MoveMachineEventAccepted(&shown, false))
	encoded, err := json.Marshal(accepted)
	schemaTestMust(t, err)
	if strings.Contains(string(encoded), "suspend_preflight") {
		t.Fatalf("an accepted Move stores what the user was shown: %s", encoded)
	}
	accepted.AcceptedPreparation = &shown
	encoded, err = json.Marshal(accepted)
	schemaTestMust(t, err)
	olderPreflight := strings.Replace(string(encoded), `"keep_dirs":[]`, `"keep_dir_entries":[{"checkout":{"repository_id":"workspace","checkout_path":""},"path":"a","identity":"abc","bytes":1}],"keep_dir_bytes":1`, 1)
	if olderPreflight == string(encoded) {
		t.Fatalf("no preflight in %s", encoded)
	}
	schemaTestExec(t, connection, "UPDATE session_moves SET operation_json=?1 WHERE session_id=?2", olderPreflight, record.ID)
	if restored := moveTestLoad(t, connection, record.ID); restored == nil || restored.AcceptedPreparation == nil {
		t.Fatalf("a Move accepted by an older build was lost: %+v", restored)
	}
	legacyValue, err := jsonvalue.Parse([]byte(stored))
	if err != nil {
		t.Fatal(err)
	}
	legacyObject := legacyValue.(jsonvalue.Object)
	legacyObject.Delete("quota_stop_reason")
	legacyObject.Delete("quota_continuation")
	legacyText, err := jsonvalue.Marshal(legacyObject)
	if err != nil {
		t.Fatal(err)
	}
	var legacyIntent core.MoveOperation
	if err := json.Unmarshal(legacyText, &legacyIntent); err != nil {
		t.Fatal(err)
	}
	if legacyIntent.QuotaStopReason != nil || legacyIntent.QuotaContinuation != nil {
		t.Fatal("a legacy intent has no quota continuation")
	}
	reencoded, err := json.Marshal(&legacyIntent)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(reencoded), "quota_stop_reason") || strings.Contains(string(reencoded), "quota_continuation") {
		t.Fatalf("a legacy intent writes no quota fields: %s", reencoded)
	}
	// Unknown fields from a newer daemon are skipped by every store reader.
	newerValue, err := jsonvalue.Parse([]byte(stored))
	if err != nil {
		t.Fatal(err)
	}
	newer := newerValue.(jsonvalue.Object)
	newer.Set("future_quota_field", "new intent")
	newerText, err := jsonvalue.Marshal(newer)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := connection.Exec("UPDATE session_moves SET operation_json=?2 WHERE session_id=?1", record.ID, string(newerText)); err != nil {
		t.Fatal(err)
	}
	if moveTestLoad(t, connection, record.ID) != nil {
		t.Fatal("an intent with unknown fields must read as absent")
	}
	if all, err := loadMoveOperationsWith(connection); err != nil || len(all) != 0 {
		t.Fatalf("bulk load = %d, %v", len(all), err)
	}
	moveTestSave(t, connection, &intent)
	// A row written before this field existed must still decode, as the
	// full fresh-environment move it was.
	result, err := connection.Exec(`UPDATE session_moves
                 SET operation_json = replace(operation_json, '"in_place":true,', '')
                 WHERE session_id = ?1`, record.ID)
	if err != nil {
		t.Fatal(err)
	}
	if rewritten, _ := result.RowsAffected(); rewritten != 1 {
		t.Fatalf("rewritten = %d", rewritten)
	}
	legacy := moveTestLoad(t, connection, record.ID)
	if legacy == nil {
		t.Fatal("a row without in_place must still decode")
	}
	if legacy.InPlace {
		t.Fatal("a row without in_place is a fresh-environment move")
	}
}

// Hard-won: 61db26ba: close failed on a completed move row after its harness was removed.
func TestPerSessionLoadTreatsAnIntentWhoseHarnessNoLongerDecodesAsAbsent(t *testing.T) {
	// The stop, checkpoint, recovery, and new-move paths each read the one
	// intent for their session. A completed move whose recovery snapshot
	// names a removed harness must not fail those operations.
	path := filepath.Join(t.TempDir(), "mj.sqlite3")
	staleSession := session("move-removed-harness", "project")
	moveTestSaveSession(t, path, &staleSession)
	connection := moveTestOpen(t, path)
	staleOperation := moveTestOperation(&staleSession)
	staleOperation.Phase = core.MovePhaseCompleted
	moveTestSave(t, connection, &staleOperation)
	moveTestRemoveHarness(t, connection)
	loaded, err := loadMoveOperationWith(connection, staleSession.ID)
	if err != nil {
		t.Fatalf("an undecodable intent must not fail the read: %v", err)
	}
	if loaded != nil {
		t.Fatal("the undecodable intent is treated as absent")
	}
}

// Hard-won: c5f1cbad: completed removed-harness move rows wedged daemon startup.
func TestReapingDeletesAFinishedMoveOnlyOnceItsCheckpointArchiveIsGone(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "mj.sqlite3")
	present := filepath.Join(directory, "present.hel.zip")
	if err := os.WriteFile(present, []byte("archive"), 0o644); err != nil {
		t.Fatal(err)
	}
	gone := filepath.Join(directory, "gone.hel.zip")
	// session id, phase, whether its archive is still on disk, whether its
	// queue admission is half done, and whether the row must survive.
	cases := []struct {
		sessionID      string
		phase          core.MovePhase
		archivePresent bool
		midAdmission   bool
		survives       bool
	}{
		{"completed-retained", core.MovePhaseCompleted, true, false, true},
		{"completed-gone", core.MovePhaseCompleted, false, false, false},
		{"completed-admitting", core.MovePhaseCompleted, false, true, true},
		{"cancelled-retained", core.MovePhaseCancelled, true, false, true},
		{"cancelled-gone", core.MovePhaseCancelled, false, false, false},
		{"failed-gone", core.MovePhaseFailed, false, false, true},
		{"running-gone", core.MovePhaseRestoring, false, false, true},
	}
	for _, c := range cases {
		record := session(c.sessionID, "project")
		moveTestSaveSession(t, path, &record)
		connection, err := open(path)
		if err != nil {
			t.Fatal(err)
		}
		intent := moveTestOperation(&record)
		intent.OperationID = fmt.Sprintf("%s-operation", c.sessionID)
		intent.Phase = c.phase
		intent.QueueAdmissionStarted = c.midAdmission
		archive := gone
		if c.archivePresent {
			archive = present
		}
		intent.Checkpoint = &core.CheckpointMetadata{
			ArchivePath:   archive,
			Sha256:        strings.Repeat("b", 64),
			CreatedAt:     record.CreatedAt,
			EventFrontier: 6,
		}
		moveTestSave(t, connection, &intent)
		connection.Close()
	}
	connection := moveTestOpen(t, path)
	reaped, err := reapFinishedMoveIntentsWith(connection)
	if err != nil {
		t.Fatal(err)
	}
	expected := 0
	for _, c := range cases {
		if !c.survives {
			expected++
		}
	}
	if reaped != expected {
		t.Fatalf("only the finished moves whose archive is gone are reaped: %d, want %d", reaped, expected)
	}
	for _, c := range cases {
		if survived := moveTestLoad(t, connection, c.sessionID) != nil; survived != c.survives {
			t.Fatalf("%s row survival = %v", c.sessionID, survived)
		}
	}
	if again, err := reapFinishedMoveIntentsWith(connection); err != nil || again != 0 {
		t.Fatalf("a second sweep finds nothing left to reap: %d, %v", again, err)
	}
}

func TestConcurrentPhaseSaveCannotEraseDurableCancellation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mj.sqlite3")
	record := session("move-cancel", "project")
	moveTestSaveSession(t, path, &record)
	connection := moveTestOpen(t, path)
	intent := moveTestOperation(&record)
	moveTestSave(t, connection, &intent)
	cancelled := intent
	cancelled.CancellationRequested = true
	moveTestSave(t, connection, &cancelled)
	intent.Phase = core.MovePhaseTransferring
	moveTestSave(t, connection, &intent)
	restored := moveTestLoad(t, connection, record.ID)
	if restored == nil || !restored.CancellationRequested || restored.Phase != core.MovePhaseTransferring {
		t.Fatalf("restored = %+v", restored)
	}
	intent.OperationID = "explicit-new-operation"
	moveTestSave(t, connection, &intent)
	if restored := moveTestLoad(t, connection, record.ID); restored == nil || restored.CancellationRequested {
		t.Fatalf("a new operation starts uncancelled: %+v", restored)
	}
}

func TestCancellingPartialQueueAdmissionDoesNotReleaseItsArchive(t *testing.T) {
	record := session("move-queue", "project")
	intent := moveTestOperation(&record)
	intent.Phase = core.MovePhaseCancelled
	intent.QueueAdmissionStarted = true
	if !intent.RetainsCheckpoint() {
		t.Fatal("a half-admitted queue keeps its archive")
	}
	intent.QueueAdmissionFinished = true
	if intent.RetainsCheckpoint() {
		t.Fatal("a finished admission releases its archive")
	}
}

func TestReconnectRepairPreservesAdmissionForActiveInPlaceMovesOnly(t *testing.T) {
	record := session("move-admission-repair", "project")
	intent := moveTestOperation(&record)
	intent.InPlace = true
	for _, phase := range []core.MovePhase{
		core.MovePhaseCapturing,
		core.MovePhaseTransferring,
		core.MovePhaseRestoring,
		core.MovePhaseDestinationOwns,
	} {
		intent.Phase = phase
		if !moveHoldsSubagentGate(&intent) {
			t.Fatalf("%s", phase)
		}
	}
	for _, phase := range []core.MovePhase{
		core.MovePhaseCompleted,
		core.MovePhaseFailed,
		core.MovePhaseCancelled,
	} {
		intent.Phase = phase
		if moveHoldsSubagentGate(&intent) {
			t.Fatalf("%s", phase)
		}
	}
	intent.InPlace = false
	intent.Phase = core.MovePhaseTransferring
	if moveHoldsSubagentGate(&intent) {
		t.Fatal("a fresh-environment move does not hold the gate")
	}
}

func TestDestinationRecordInstallKeepsDraftsAndTitlesEditedDuringMove(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mj.sqlite3")
	stale := session("move-draft", "project")
	moveTestSaveSession(t, path, &stale)
	connection := moveTestOpen(t, path)
	operation := moveTestOperation(&stale)
	moveTestSave(t, connection, &operation)
	if _, err := connection.Exec("UPDATE sessions SET draft_input='keep this draft', session_title_override='new title' WHERE session_id=?1", stale.ID); err != nil {
		t.Fatal(err)
	}
	stale.LastProfile = "destination"
	destinationTeam := "destination-team"
	stale.StagedAwsProfile = &destinationTeam
	stale.State = core.SessionStateProvisioning
	moveTestSaveSession(t, path, &stale)
	state, err := LoadStateFrom(path)
	if err != nil {
		t.Fatal(err)
	}
	current, ok := state.Sessions.Remove(stale.ID)
	if !ok {
		t.Fatal("the session is missing")
	}
	if current.DraftInput != "keep this draft" {
		t.Fatalf("draft = %q", current.DraftInput)
	}
	if current.SessionTitleOverride == nil || *current.SessionTitleOverride != "new title" {
		t.Fatalf("title override = %v", current.SessionTitleOverride)
	}
	if current.LastProfile != "destination" {
		t.Fatalf("profile = %q", current.LastProfile)
	}
	if current.StagedAwsProfile == nil || *current.StagedAwsProfile != "destination-team" {
		t.Fatalf("staged AWS profile = %v", current.StagedAwsProfile)
	}

	// A no-op Move's omitted choices cannot overwrite a settings edit.
	allocation := core.SessionResourceAllocationContainer{Cpus: 8, MemoryBytes: 16 << 30}
	if _, err := setSessionContainerSettingsTo(path, stale.ID, &ValidatedContainerSettings{
		Change:   core.ContainerSettingsChange{ResourceAllocation: allocation, Mounts: current.AdditionalMounts},
		Baseline: ContainerSettingsBaselineOf(&current),
	}, current.UpdatedAt); err != nil {
		t.Fatal(err)
	}
	selection := moveTestOperation(&stale).Selection
	selection.AdditionalMounts = nil
	writer := moveTestOpen(t, path)
	applyRequests := func() {
		t.Helper()
		tx, err := writer.Begin()
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if err := updateMoveRequests(tx, "move", &selection, nil); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	applyRequests()
	retained, err := loadSessionWith(writer, stale.ID, configuredSessionsRoot())
	if err != nil || retained == nil {
		t.Fatalf("load retained: %v, %v", retained, err)
	}
	if !reflect.DeepEqual(retained.ResourceAllocation, core.SessionResourceAllocation(allocation)) {
		t.Fatalf("allocation = %+v", retained.ResourceAllocation)
	}
	if !reflect.DeepEqual(retained.AdditionalMounts, current.AdditionalMounts) {
		t.Fatalf("mounts = %+v", retained.AdditionalMounts)
	}

	// An explicit choice still applies when no environment change is
	// needed.
	selection.ClearResourceAllocation = true
	selection.AdditionalMounts = &[]core.AdditionalMount{}
	applyRequests()
	changed, err := loadSessionWith(writer, stale.ID, configuredSessionsRoot())
	if err != nil || changed == nil {
		t.Fatalf("load changed: %v, %v", changed, err)
	}
	if changed.ResourceAllocation != nil {
		t.Fatalf("allocation = %+v", changed.ResourceAllocation)
	}
	if len(changed.AdditionalMounts) != 0 {
		t.Fatalf("mounts = %+v", changed.AdditionalMounts)
	}
}

func TestMoveAcceptanceCarriesOnlyGrantsPersistedAtAcceptAndFinishedOnlyCleanupSparesActiveMoves(t *testing.T) {
	const name = "TestMoveAcceptanceCarriesOnlyGrantsPersistedAtAcceptAndFinishedOnlyCleanupSparesActiveMoves"
	const marker = "MJ_TEST_MOVE_CARRIED_GRANTS"
	if _, ok := os.LookupEnv(marker); !ok {
		targets.NewIsolatedTest(targets.TestName("mj_store::database::session_move::tests", name)).
			Env(marker, "1").
			IsolatedStore(t.TempDir()).
			Run(t)
		return
	}
	writer := InstallIsolatedTestWriter()
	defer writer.Shutdown()
	record := session("carry-session", "project")
	dtOK(t, SaveSession(&record))
	first := core.GrantedMoveKey{Host: "host-a", Comment: "a"}
	second := core.GrantedMoveKey{Host: "host-b", Comment: "b"}
	granted := func() []core.GrantedMoveKey {
		t.Helper()
		return dtMust(LoadMoveGrantedKeys(record.ID)).Keys
	}

	finished := moveTestOperation(&record)
	finished.Phase = core.MovePhaseCompleted
	finished.GrantedKeys = []core.GrantedMoveKey{first, second}
	dtOK(t, SaveMoveOperation(&finished))

	// Background cleanup retires a grant after a caller read the old row. A new
	// Move built from that stale copy must not bring the grant back.
	if got := dtMust(RemoveRevokedMoveGrantedKeys(record.ID, []core.GrantedMoveKey{first}, "now", true)); !reflect.DeepEqual(got, []core.GrantedMoveKey{first}) {
		t.Fatalf("finished Move cleanup removed %v", got)
	}
	next := moveTestOperation(&record)
	next.OperationID = "move-two"
	next.GrantedKeys = []core.GrantedMoveKey{first, second}
	dtOK(t, AcceptMoveOperation(&next, true, nil))
	if got := granted(); !reflect.DeepEqual(got, []core.GrantedMoveKey{second}) {
		t.Fatalf("a new Move stored grants %v, want only %v", got, second)
	}

	// The same holds for a retry saved from a copy loaded before cleanup.
	stale := dtMust(LoadMoveOperation(record.ID))
	stale.GrantedKeys = []core.GrantedMoveKey{first, second}
	dtOK(t, AcceptMoveOperation(stale, false, nil))
	if got := granted(); !reflect.DeepEqual(got, []core.GrantedMoveKey{second}) {
		t.Fatalf("a retried Move stored grants %v, want only %v", got, second)
	}

	// While the Move is active, finished-only cleanup keeps its grants; an
	// unconditional cleanup, which recovery uses, still removes them.
	if got := dtMust(RemoveRevokedMoveGrantedKeys(record.ID, []core.GrantedMoveKey{second}, "now", true)); got != nil {
		t.Fatalf("finished-only cleanup removed %v from an active Move", got)
	}
	if got := granted(); !reflect.DeepEqual(got, []core.GrantedMoveKey{second}) {
		t.Fatalf("an active Move holds grants %v, want %v", got, second)
	}
	if got := dtMust(RemoveRevokedMoveGrantedKeys(record.ID, []core.GrantedMoveKey{second}, "now", false)); !reflect.DeepEqual(got, []core.GrantedMoveKey{second}) {
		t.Fatalf("unconditional cleanup removed %v", got)
	}
}
