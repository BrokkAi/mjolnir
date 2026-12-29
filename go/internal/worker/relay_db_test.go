// Port of mj-worker/src/relay/db/tests.rs.

package worker

import (
	"bytes"
	"compress/gzip"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"

	acpschema "github.com/BrokkAi/acp-go/schema"
	_ "modernc.org/sqlite"
	sqlite "modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func init() {
	// Rust's test builds reload and compare every commit; so do the tests.
	relayDBVerifyCommits = true
}

func dbMust[T any](value T, err error) T {
	if err != nil {
		panic(fmt.Sprintf("called unwrap on an error: %v", err))
	}
	return value
}

func dbNoErr(err error) {
	if err != nil {
		panic(fmt.Sprintf("called unwrap on an error: %v", err))
	}
}

// dbCommit is commit_batch(..).unwrap().
func dbCommit(db *relayDB, state *core.RelaySnapshot, events []core.RelayEvent, prune *uint64) uint64 {
	ordinal, err := db.commitBatch(state, events, prune)
	if err != nil {
		panic(fmt.Sprintf("called unwrap on an error: %v", err))
	}
	return ordinal
}

func dbOpen(root string) (*relayDB, core.RelaySnapshot) {
	db, snapshot, err := relayDBOpenOrMigrate(root, "test")
	dbNoErr(err)
	dbEmptyMaps(&snapshot)
	return db, snapshot
}

func dbNonNilMap[K comparable, V any](entries map[K]V) map[K]V {
	if entries == nil {
		return map[K]V{}
	}
	return entries
}

// dbEmptyMaps makes the snapshot's maps empty rather than nil, as every
// BTreeMap of a Rust RelaySnapshot is, so a test can insert into any of them.
func dbEmptyMaps(s *core.RelaySnapshot) {
	s.PendingElicitations = dbNonNilMap(s.PendingElicitations)
	s.CancelSteerReceivers = dbNonNilMap(s.CancelSteerReceivers)
	s.NativeAgents = dbNonNilMap(s.NativeAgents)
	s.CommandRetention = dbNonNilMap(s.CommandRetention)
	s.DeliveredMailboxEventKeys = dbNonNilMap(s.DeliveredMailboxEventKeys)
	s.MailboxPromptContexts = dbNonNilMap(s.MailboxPromptContexts)
	s.QuotaPromptContexts = dbNonNilMap(s.QuotaPromptContexts)
	s.SteeredPromptContexts = dbNonNilMap(s.SteeredPromptContexts)
	s.FrozenPromptContexts = dbNonNilMap(s.FrozenPromptContexts)
	s.ActiveUserShells = dbNonNilMap(s.ActiveUserShells)
}

func dbClose(db *relayDB) { dbNoErr(db.conn.Close()) }

func dbEqual(t *testing.T, got, want core.RelaySnapshot) {
	t.Helper()
	if !core.ValueEqual(got, want) {
		gotJSON, _ := core.SerdeJSON(got)
		wantJSON, _ := core.SerdeJSON(want)
		t.Fatalf("snapshots differ:\n got %s\nwant %s", gotJSON, wantJSON)
	}
}

func dbSchemaConnection(t *testing.T, root string) *relayDBConnection {
	t.Helper()
	conn := dbMust(relayDBOpenConnection(root))
	dbNoErr(relayDBCreateSchema(conn))
	return conn
}

func dbExec(conn relayDBExecer, query string, args ...any) {
	_, err := conn.Exec(query, args...)
	dbNoErr(err)
}

// dbPersist is the transaction around persist_snapshot_diff.
func dbPersist(conn *relayDBConnection, prev *core.RelaySnapshot, next *core.RelaySnapshot) {
	tx := dbMust(conn.begin(false))
	dbMust(relayDBPersistSnapshotDiff(tx, prev, next))
	dbNoErr(tx.Commit())
}

// relayDBApplyOpWithRollback restores just the failed operation, preserving
// earlier operations in a batch (Rust's #[cfg(test)] apply_op_with_rollback).
func relayDBApplyOpWithRollback[T any](working *core.RelaySnapshot, op func(*core.RelaySnapshot) (T, error)) (T, error) {
	before := working.Clone()
	value, err := op(working)
	if err != nil {
		*working = before
		var zero T
		return zero, err
	}
	return value, nil
}

// setFault is the failure the next commit makes (Rust's #[cfg(test)]
// RelayDb::set_fault).
func (d *relayDB) setFault(fault relayCommitFault) {
	d.fault = &fault
}

// readOutboxPage is read_outbox_page_for against the committed retained
// frontier (Rust's #[cfg(test)] RelayDb::read_outbox_page).
func (d *relayDB) readOutboxPage(afterOrdinal uint64, afterDigest string, byteBudget int) (relayOutboxPage, error) {
	snapshot := d.committed
	return d.readOutboxPageFor(afterOrdinal, afterDigest, snapshot.RetainedThrough(), snapshot.RetainedDigest(), byteBudget)
}

func TestLiveRelayRollsBackWriteFailureAndFencesSyncFailure(t *testing.T) {
	root := t.TempDir()
	relay := dbMust(openRelay(t, root, "fault-test", "test"))
	defer relay.Shutdown()
	before := relay.LatestOrdinal()
	relay.injectCommitWriteFault()
	if _, err := relay.RecordObservation(core.RelayObservationWarning{Message: "write"}); err == nil {
		t.Fatal("the write fault must fail the record")
	}
	if relay.LatestOrdinal() != before {
		t.Fatalf("latest ordinal = %d, want %d", relay.LatestOrdinal(), before)
	}
	dbMust(relay.RecordObservation(core.RelayObservationWarning{Message: "retry"}))
	beforeSync := relay.LatestOrdinal()
	relay.injectCommitSyncFault()
	if _, err := relay.RecordObservation(core.RelayObservationWarning{Message: "sync"}); err == nil {
		t.Fatal("the sync fault must fail the record")
	}
	if relay.LatestOrdinal() != beforeSync {
		t.Fatalf("latest ordinal = %d, want %d", relay.LatestOrdinal(), beforeSync)
	}
	if _, err := relay.RecordObservation(core.RelayObservationWarning{Message: "fenced"}); err == nil {
		t.Fatal("a sync failure must fence later writes")
	}
	if relay.LatestOrdinal() != beforeSync {
		t.Fatalf("latest ordinal = %d, want %d", relay.LatestOrdinal(), beforeSync)
	}
}

func TestAcknowledgementStaysInMemoryUntilADurableCommit(t *testing.T) {
	root := t.TempDir()
	relay := dbMust(openRelay(t, root, "ack-test", "test"))
	defer relay.Shutdown()
	ordinal := dbMust(relay.RecordObservation(core.RelayObservationWarning{Message: "event"}))
	before := relay.db.committedSnapshot()
	acknowledgeRelay(relay, "ack", ordinal)
	if relay.snapshot.AcknowledgedThrough != ordinal {
		t.Fatalf("acknowledged = %d, want %d", relay.snapshot.AcknowledgedThrough, ordinal)
	}
	if before != relay.db.committedSnapshot() {
		t.Fatal("the acknowledgement replaced the committed snapshot")
	}
	dbNoErr(relay.flushForCleanShutdown())
	if got := relay.db.committedSnapshot().AcknowledgedThrough; got != ordinal {
		t.Fatalf("committed acknowledgement = %d, want %d", got, ordinal)
	}
}

func TestRolledBackWritePreservesAcceptedNonSyncingAcknowledgement(t *testing.T) {
	root := t.TempDir()
	relay := dbMust(openRelay(t, root, "ack-rollback-test", "test"))
	ordinal := dbMust(relay.RecordObservation(core.RelayObservationWarning{Message: "first"}))
	digest := relay.LatestDigest()
	acknowledgeRelay(relay, "ack", ordinal)
	if relay.snapshot.AcknowledgedThrough != ordinal {
		t.Fatalf("acknowledged = %d, want %d", relay.snapshot.AcknowledgedThrough, ordinal)
	}
	if got := relay.db.committedSnapshot().AcknowledgedThrough; got != 0 {
		t.Fatalf("committed acknowledgement = %d", got)
	}

	// Recoverable write failure rolls back the failed write without discarding the accepted ACK.
	relay.injectCommitWriteFault()
	if _, err := relay.RecordObservation(core.RelayObservationWarning{Message: "failed"}); err == nil {
		t.Fatal("the write fault must fail the record")
	}
	if relay.snapshot.AcknowledgedThrough != ordinal {
		t.Fatalf("acknowledged = %d, want %d", relay.snapshot.AcknowledgedThrough, ordinal)
	}
	if relay.snapshot.AcknowledgedDigest != digest {
		t.Fatalf("acknowledged digest = %s, want %s", relay.snapshot.AcknowledgedDigest, digest)
	}

	// Attaching below the accepted frontier must remain Desynchronized.
	response := relay.Handle(core.RelayRequestEnvelope{
		RequestID:       "attach-below",
		ProtocolVersion: core.RelayProtocolVersion,
		Request: core.RelayRequestAttach{
			AfterOrdinal: 0,
			AfterDigest:  core.RelayEventGenesisDigest,
		},
	})
	failure, isError := response.Body.(core.RelayResponseBodyError)
	if !isError || failure.Error.Code != core.RelayErrorCodeDesynchronized {
		t.Fatalf("attach below the frontier answered %#v", response.Body)
	}

	// Once storage recovers, clean shutdown flushes the accepted acknowledgement durably.
	dbNoErr(relay.flushForCleanShutdown())
	if got := relay.db.committedSnapshot().AcknowledgedThrough; got != ordinal {
		t.Fatalf("committed acknowledgement = %d, want %d", got, ordinal)
	}
	relay.Shutdown()

	reopened := dbMust(openRelay(t, root, "ack-rollback-test", "test"))
	defer reopened.Shutdown()
	if reopened.snapshot.AcknowledgedThrough != ordinal {
		t.Fatalf("reopened acknowledgement = %d, want %d", reopened.snapshot.AcknowledgedThrough, ordinal)
	}
	if reopened.snapshot.AcknowledgedDigest != digest {
		t.Fatalf("reopened digest = %s, want %s", reopened.snapshot.AcknowledgedDigest, digest)
	}
}

func TestDatabaseAndWalAreOwnerOnly(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix file modes")
	}
	root := t.TempDir()
	db, state := dbOpen(root)
	defer dbClose(db)
	nativeSessionID := "pending-in-wal"
	state.NativeSessionID = &nativeSessionID
	dbCommit(db, &state, nil, nil)
	for _, name := range []string{"relay.db", "relay.db-wal"} {
		info := dbMust(os.Stat(filepath.Join(root, name)))
		if mode := info.Mode().Perm(); mode != 0o600 {
			t.Fatalf("%s mode = %o", name, mode)
		}
	}
}

func TestFailedOperationRestoresItsOwnSnapshotOnly(t *testing.T) {
	snapshot := core.NewRelaySnapshot("test")
	run := func(id string, fail bool) error {
		_, err := relayDBApplyOpWithRollback(&snapshot, func(state *core.RelaySnapshot) (struct{}, error) {
			state.SessionID = id
			if fail {
				return struct{}{}, errors.New("failed")
			}
			return struct{}{}, nil
		})
		return err
	}
	dbNoErr(run("first", false))
	if run("second", true) == nil {
		t.Fatal("the failing operation must fail")
	}
	if snapshot.SessionID != "first" {
		t.Fatalf("session = %q", snapshot.SessionID)
	}
	dbNoErr(run("second", false))
	if snapshot.SessionID != "second" {
		t.Fatalf("session = %q", snapshot.SessionID)
	}
}

func TestExclusiveWALBlocksOtherConnectionsWithoutSHM(t *testing.T) {
	root := t.TempDir()
	conn := dbMust(relayDBOpenConnection(root))
	defer conn.Close()
	dbNoErr(relayDBCreateSchema(conn))
	competing := dbMust(sql.Open("sqlite", core.SQLiteFileURI(filepath.Join(root, "relay.db"), "mode=rwc")))
	defer competing.Close()
	_, err := competing.Exec("CREATE TABLE other (x INTEGER)")
	var failure *sqlite.Error
	if !errors.As(err, &failure) || failure.Code()&0xff != sqlite3.SQLITE_BUSY {
		t.Fatalf("competing write = %v, want a busy database", err)
	}
	if _, err := os.Stat(filepath.Join(root, "relay.db-shm")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a shared-memory file exists: %v", err)
	}
	// Windows has no file modes (Go reports every writable file as 0666);
	// an owner-only ACL there is #1788.
	if info := dbMust(os.Stat(filepath.Join(root, "relay.db"))); runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %o", info.Mode().Perm())
	}
}

func TestSnapshotDiffPreservesOptionState(t *testing.T) {
	root := t.TempDir()
	conn := dbMust(relayDBOpenConnection(root))
	defer conn.Close()
	dbNoErr(relayDBCreateSchema(conn))
	dbExec(conn, "INSERT INTO meta VALUES(1,1,'complete',NULL,NULL,'test',0,'',0,'',0,'')")
	state := core.NewRelaySnapshot("test")
	seal := "legacy-seal"
	state.CommandLedgerSeal = &seal
	state.RetainedCommandReceipts = append(state.RetainedCommandReceipts, "legacy-receipt")
	state.CancelledCommandAdmissions = append(state.CancelledCommandAdmissions, "legacy-cancel")
	empty := ""
	state.StoreID = &empty
	replay := map[string]core.NativeAgent{}
	state.NativeAgentReplay = &replay
	state.PendingElicitations = map[string]*core.ElicitationRequest{"unknown": nil}
	dbPersist(conn, nil, &state)
	dbEqual(t, dbMust(relayDBLoadSnapshot(conn)), state)
	previous := state.Clone()
	state.NativeAgentReplay = nil
	state.StoreID = nil
	state.PendingElicitations = map[string]*core.ElicitationRequest{}
	dbPersist(conn, &previous, &state)
	dbEqual(t, dbMust(relayDBLoadSnapshot(conn)), state)
}

func TestBatchFailurePreservesCommittedSnapshot(t *testing.T) {
	root := t.TempDir()
	conn := dbMust(relayDBOpenConnection(root))
	dbNoErr(relayDBCreateSchema(conn))
	dbExec(conn, "INSERT INTO meta VALUES(1,1,'complete',NULL,NULL,'test',0,'',0,'',0,'')")
	initial := core.NewRelaySnapshot("test")
	dbPersist(conn, nil, &initial)
	committed := initial.Clone()
	db := &relayDB{root: root, conn: conn, committed: &committed}
	defer dbClose(db)
	next := initial.Clone()
	next.SessionID = "changed"
	kind := func(err *relayCommitError) relayCommitErrorKind {
		t.Helper()
		if err == nil {
			t.Fatal("the commit must fail")
		}
		return err.kind
	}
	db.setFault(relayCommitFaultWrite)
	_, err := db.commitBatch(&next, nil, nil)
	if kind(err) != relayCommitWriteRolledBack {
		t.Fatalf("%v", err)
	}
	dbEqual(t, *db.committedSnapshot(), initial)
	dbEqual(t, dbMust(relayDBLoadSnapshot(db.conn)), initial)
	db.setFault(relayCommitFaultSync)
	_, err = db.commitBatch(&next, nil, nil)
	if kind(err) != relayCommitFsyncFatal {
		t.Fatalf("%v", err)
	}
	dbEqual(t, *db.committedSnapshot(), initial)
	if ordinal := dbCommit(db, &next, nil, nil); ordinal != 0 {
		t.Fatalf("ordinal = %d", ordinal)
	}
	dbEqual(t, *db.committedSnapshot(), next)
	page := dbMust(db.readOutboxPage(0, next.LatestDigest, 0))
	if len(page.events) != 0 || page.throughOrdinal != 0 || page.throughDigest != next.LatestDigest {
		t.Fatalf("page = %+v", page)
	}
	if runtime.GOOS == "windows" {
		// Windows does not remove a root whose relay.db is open, so a commit
		// never finds its root gone there.
		return
	}
	dbNoErr(os.RemoveAll(root))
	_, err = db.commitBatch(&next, nil, nil)
	if kind(err) != relayCommitWriteRolledBack || !strings.Contains(err.Error(), "worker root") {
		t.Fatalf("%v", err)
	}
	dbEqual(t, *db.committedSnapshot(), next)
}

func TestMigrationKeepsMatchingLegacyAndReimportsDifferentLegacy(t *testing.T) {
	root := t.TempDir()
	statePath := filepath.Join(root, "relay-state.json")
	legacy := core.NewRelaySnapshot("test")
	legacyBytes := dbMust(core.SerdeJSON(legacy))
	dbNoErr(os.WriteFile(statePath, legacyBytes, 0o666))
	db, state := dbOpen(root)
	newer := "newer"
	state.StoreID = &newer
	dbCommit(db, &state, nil, nil)
	dbClose(db)
	dbNoErr(os.WriteFile(statePath, legacyBytes, 0o666))
	db, kept := dbOpen(root)
	dbEqual(t, kept, state)
	dbClose(db)
	downgraded := legacy.Clone()
	marker := "downgraded"
	downgraded.StoreID = &marker
	dbNoErr(os.WriteFile(statePath, dbMust(core.SerdeJSON(downgraded)), 0o666))
	db, imported := dbOpen(root)
	dbEqual(t, imported, downgraded)
	dbClose(db)
	dbNoErr(os.Remove(filepath.Join(root, "relay.db")))
	if _, _, err := relayDBOpenOrMigrate(root, "test"); err == nil {
		t.Fatal("a missing database under the fence has no recovery source")
	}
}

func dbWriteSeed(root string, value string) []byte {
	seed := core.RestoredRelaySeed{
		UncertainSteering:    nil,
		PendingPromptContext: &value,
		CommandLedger:        nil,
		AssessmentState:      nil,
		NotificationStack:    nil,
		EventFrontier:        0,
		EventFrontierDigest:  core.RelayEventGenesisDigest,
		QueuedPrompts:        nil,
		AcceptedConfig:       nil,
		NativeSessionUnused:  false,
		Mailbox:              nil,
		NativeUseEvidence:    nil,
	}
	encoded := dbMust(core.SerdeJSON(seed))
	dbNoErr(os.WriteFile(filepath.Join(root, "relay-seed.json"), encoded, 0o666))
	return encoded
}

func TestSeedAuthorityAndInterruptedInitialization(t *testing.T) {
	root := t.TempDir()
	encoded := dbWriteSeed(root, "first")
	db, state := dbOpen(root)
	newer := "newer"
	state.StoreID = &newer
	dbCommit(db, &state, nil, nil)
	dbClose(db)
	dbNoErr(os.WriteFile(filepath.Join(root, "relay-seed.json"), encoded, 0o666))
	db, kept := dbOpen(root)
	dbEqual(t, kept, state)
	dbClose(db)
	dbWriteSeed(root, "second")
	db, restored := dbOpen(root)
	if restored.PendingPromptContext == nil || restored.PendingPromptContext.Text != "second" {
		t.Fatalf("restored = %+v", restored.PendingPromptContext)
	}
	dbClose(db)
	dbNoErr(os.Remove(filepath.Join(root, "relay.db")))
	dbWriteSeed(root, "third")
	db, restored = dbOpen(root)
	if restored.PendingPromptContext == nil || restored.PendingPromptContext.Text != "third" {
		t.Fatalf("restored = %+v", restored.PendingPromptContext)
	}
	dbClose(db)
	dbNoErr(os.Remove(filepath.Join(root, "relay-state.json")))
	conn := dbMust(relayDBOpenConnection(root))
	dbExec(conn, "UPDATE meta SET migration_state='in_progress'")
	dbNoErr(conn.Close())
	db, fresh := dbOpen(root)
	if fresh.StoreID == nil {
		t.Fatal("a fresh database must assign a store ID")
	}
	expected := core.NewRelaySnapshot("test")
	expected.StoreID = fresh.StoreID
	dbEqual(t, fresh, expected)
	dbClose(db)
}

func TestDowngradeFenceRefusesTheLegacyWorker(t *testing.T) {
	root := t.TempDir()
	db, _ := dbOpen(root)
	dbClose(db)
	stub := dbMust(os.ReadFile(filepath.Join(root, "relay-state.json")))
	var snapshot core.RelaySnapshot
	dbNoErr(json.Unmarshal(stub, &snapshot))
	if snapshot.FormatVersion != 1036 {
		t.Fatalf("format version = %d", snapshot.FormatVersion)
	}
	dbNoErr(os.Remove(filepath.Join(root, "relay.db")))
	dbMust(os.Create(filepath.Join(root, "worker.lock"))).Close()
	_, err := InspectRoot(root, "summary", nil)
	var unsupported InspectUnsupportedError
	if !errors.As(err, &unsupported) || unsupported.Version != 1036 {
		t.Fatalf("inspect = %v, want unsupported 1036", err)
	}
}

func TestAuthorityRecoversPartialImportsAndRefusesMissingDatabase(t *testing.T) {
	for _, hasSource := range []bool{false, true} {
		root := t.TempDir()
		db, _ := dbOpen(root)
		dbClose(db)
		conn := dbMust(relayDBOpenConnection(root))
		dbExec(conn, "UPDATE meta SET migration_state='in_progress'")
		dbNoErr(conn.Close())
		if hasSource {
			legacy := core.NewRelaySnapshot("test")
			marker := "legacy"
			legacy.StoreID = &marker
			dbNoErr(os.WriteFile(filepath.Join(root, "relay-state.json"), dbMust(core.SerdeJSON(legacy)), 0o666))
			db, loaded := dbOpen(root)
			dbEqual(t, loaded, legacy)
			dbClose(db)
		} else if _, _, err := relayDBOpenOrMigrate(root, "test"); err == nil {
			t.Fatal("an incomplete database without a recovery source must fail")
		}
	}
	for _, hasStub := range []bool{false, true} {
		root := t.TempDir()
		db, _ := dbOpen(root)
		dbClose(db)
		if !hasStub {
			dbNoErr(os.Remove(filepath.Join(root, "relay-state.json")))
		}
		conn := dbMust(relayDBOpenConnection(root))
		dbExec(conn, "UPDATE meta SET migration_state='in_progress'")
		dbNoErr(conn.Close())
		dbWriteSeed(root, "restored")
		db, loaded := dbOpen(root)
		if loaded.PendingPromptContext == nil || loaded.PendingPromptContext.Text != "restored" {
			t.Fatalf("loaded = %+v", loaded.PendingPromptContext)
		}
		dbClose(db)
	}
}

func TestAuthorityRestoresFenceAndRejectsUnknownVersions(t *testing.T) {
	root := t.TempDir()
	db, state := dbOpen(root)
	dbClose(db)
	dbNoErr(os.Remove(filepath.Join(root, "relay-state.json")))
	db, reopened := dbOpen(root)
	dbEqual(t, state, reopened)
	dbClose(db)
	journal := filepath.Join(root, "relay-journal")
	dbNoErr(os.Mkdir(journal, 0o777))
	dbNoErr(os.WriteFile(filepath.Join(journal, "leftover"), []byte("old"), 0o666))
	db, _ = dbOpen(root)
	dbClose(db)
	if relayPathExists(journal) {
		t.Fatal("the journal directory survived the open")
	}
	future := state.Clone()
	future.FormatVersion = 1037
	dbNoErr(os.WriteFile(filepath.Join(root, "relay-state.json"), dbMust(core.SerdeJSON(future)), 0o666))
	if _, _, err := relayDBOpenOrMigrate(root, "test"); err == nil {
		t.Fatal("an unknown version must be refused")
	}
}

func dbMailboxEvent(key string) core.MailboxEvent {
	return core.MailboxEvent{
		Key:         key,
		Source:      "test",
		Wake:        false,
		CreatedAtMs: 0,
		Body:        core.MailboxEventBodyOperatorAway{Request: key},
	}
}

func TestMailboxInsertRemoveAndReorderRoundTrip(t *testing.T) {
	root := t.TempDir()
	db, state := dbOpen(root)
	state.PendingMailboxEvents = []core.MailboxEvent{dbMailboxEvent("b"), dbMailboxEvent("c")}
	dbCommit(db, &state, nil, nil)
	state.PendingMailboxEvents = slices.Insert(state.PendingMailboxEvents, 0, dbMailboxEvent("a"))
	dbCommit(db, &state, nil, nil)
	state.PendingMailboxEvents = slices.Delete(state.PendingMailboxEvents, 1, 2)
	dbCommit(db, &state, nil, nil)
	slices.Reverse(state.PendingMailboxEvents)
	dbCommit(db, &state, nil, nil)
	dbClose(db)
	db, reloaded := dbOpen(root)
	dbEqual(t, state, reloaded)
	dbClose(db)
}

func TestCommittedOutboxPagesAndPruningSurviveReopen(t *testing.T) {
	root := t.TempDir()
	db, state := dbOpen(root)
	genesis := state.LatestDigest
	var firstDigest string
	for ordinal := uint64(1); ordinal <= 2; ordinal++ {
		event := core.RelayEvent{
			Format:         1,
			Ordinal:        ordinal,
			PreviousDigest: state.LatestDigest,
			RecordedAtMs:   0,
			Observation: core.RelayObservationSessionOpened{
				NativeSessionID: fmt.Sprintf("native-%d", ordinal),
			},
		}
		event.Digest = dbMust(core.RelayEventDigest(&event))
		if ordinal == 1 {
			firstDigest = event.Digest
		}
		dbNoErr(core.ApplyRelayEvent(&state, &event))
		dbCommit(db, &state, []core.RelayEvent{event}, nil)
	}
	page := dbMust(db.readOutboxPage(0, genesis, 1))
	if len(page.events) != 1 || page.throughOrdinal != 1 {
		t.Fatalf("page = %+v", page)
	}
	next := dbMust(db.readOutboxPage(1, firstDigest, 1))
	if len(next.events) != 1 || next.throughOrdinal != 2 {
		t.Fatalf("next = %+v", next)
	}
	if recent := dbMust(db.recentOutboxEvents(1)); !core.ValueEqual(recent, next.events) {
		t.Fatalf("recent = %+v, want %+v", recent, next.events)
	}
	if after := dbMust(db.eventsAfter(1, firstDigest, 1, firstDigest)); !core.ValueEqual(after, next.events) {
		t.Fatalf("after = %+v, want %+v", after, next.events)
	}
	if _, err := db.readOutboxPageFor(0, genesis, 1, firstDigest, 1); err == nil {
		t.Fatal("a cursor below the retained history must be refused")
	}
	if _, err := db.readOutboxPageFor(1, "incorrect", 1, firstDigest, 1); err == nil {
		t.Fatal("a cursor with the wrong digest must be refused")
	}
	if page := dbMust(db.readOutboxPageFor(1, firstDigest, 1, firstDigest, 1)); !core.ValueEqual(page.events, next.events) {
		t.Fatalf("page = %+v, want %+v", page.events, next.events)
	}
	state.AcknowledgedThrough = 1
	state.AcknowledgedDigest = firstDigest
	through := uint64(1)
	dbCommit(db, &state, nil, &through)
	operational := state.OperationalState()
	expectedDigest := dbMust(core.RelayStateDigest(&operational))
	dbClose(db)
	db, reloaded := dbOpen(root)
	defer dbClose(db)
	dbEqual(t, state, reloaded)
	reloadedOperational := reloaded.OperationalState()
	if got := dbMust(core.RelayStateDigest(&reloadedOperational)); got != expectedDigest {
		t.Fatalf("state digest = %s, want %s", got, expectedDigest)
	}
	next = dbMust(db.readOutboxPage(1, firstDigest, 1))
	if len(next.events) != 1 {
		t.Fatalf("next = %+v", next)
	}
}

func TestLegacyImportReplaysCrashTailAndIgnoresTornRecord(t *testing.T) {
	root := t.TempDir()
	relay := dbMust(openRelay(t, root, "test-session", "test"))
	path := filepath.Join(root, "relay-state.json")
	before := dbMust(core.SerdeJSON(&relay.snapshot))
	dbMust(relay.RecordObservation(core.RelayObservationSessionOpened{NativeSessionID: "native"}))
	expected := relay.snapshot.Clone()
	expected.IdleSinceMs = nil
	expected.ActivityWasIdle = nil
	exportLegacyRoot(relay)
	dbNoErr(os.WriteFile(path, before, 0o666))
	journal := dbMust(os.OpenFile(filepath.Join(root, "relay-journal/active.jsonl"), os.O_WRONLY|os.O_APPEND, 0))
	dbMust(journal.Write([]byte("{\"torn\":")))
	dbNoErr(journal.Close())
	db, recovered, err := relayDBOpenOrMigrate(root, "test-session")
	dbNoErr(err)
	defer dbClose(db)
	dbEqual(t, recovered, expected)
	page := dbMust(db.readOutboxPage(0, core.RelayEventGenesisDigest, 1024*1024))
	if len(page.events) != 1 {
		t.Fatalf("events = %d", len(page.events))
	}
}

func dbAgent(reason *string, stable *string, parent *string) core.NativeAgent {
	return core.NativeAgent{
		Availability:       core.NativeAgentAvailabilityUnknown,
		AvailabilityReason: reason,
		StableID:           stable,
		OwnerSessionID:     "owner",
		SessionID:          "agent",
		ParentSessionID:    parent,
		Name:               "name",
		Task:               "task",
		Capabilities:       core.NativeAgentCapabilities{},
		State:              core.NativeAgentStateRunning,
	}
}

func TestRatingRetryChangesOnlyItsOwnRowAfterUpgrade(t *testing.T) {
	root := t.TempDir()
	db, before := dbOpen(root)
	// A relay from before message ratings, including read-only inspection.
	dbExec(db.conn, "DROP TABLE message_ratings")
	dbEqual(t, dbMust(relayDBLoadSnapshot(db.conn)), before)
	dbClose(db)

	db, s := dbOpen(root)
	defer dbClose(db)
	s.PendingRatings = make(map[string]core.SharedSnapshot[core.TurnAssessment])
	for i, id := range []string{"agent:first", "agent:next"} {
		ordinal := uint64(i + 1)
		a := core.TurnAssessmentPending(id, ordinal, 100, core.CompletionEvidence{})
		a.Message = &core.MessagePosition{First: ordinal, Named: true}
		a.Evidence = &core.TurnEvidence{Phase: core.TurnPhaseMessage}
		s.PendingRatings[id] = core.NewSharedSnapshot(a)
	}
	dbCommit(db, &s, nil, nil)
	dbExec(db.conn, `CREATE TEMP TRIGGER keep_other_jobs BEFORE UPDATE ON message_ratings
		WHEN old.message_id != 'agent:first' BEGIN SELECT RAISE(ABORT, 'rewrote another rating'); END`)
	dbExec(db.conn, `CREATE TEMP TRIGGER keep_state BEFORE INSERT ON state_parts
		BEGIN SELECT RAISE(ABORT, 'rewrote a snapshot part'); END`)

	first := s.PendingRatings["agent:first"].IntoInner()
	first.Status, first.Failures = core.StatusFailed, 1
	dbNoErr(s.ApplyTurnAssessmentUpdated(&first, 3, 101))
	dbCommit(db, &s, nil, nil)
	dbEqual(t, dbMust(relayDBLoadSnapshot(db.conn)), s)
}

func TestFrontierCommitDeletesBothCommandHalvesAcrossRollback(t *testing.T) {
	db, state := dbOpen(t.TempDir())
	defer dbClose(db)
	for _, id := range []string{"expired", "keep"} {
		state.HandledCommands[id] = core.HandledRelayCommand{}
		state.Dispatches[id] = core.RelayDispatchRecord{Command: core.RelayCommandClearQueuedPrompts{}, State: core.RelayDispatchStateQueued}
	}
	dbCommit(db, &state, nil, nil)
	reader := db.committedSnapshot()
	next := state.Clone()
	delete(next.HandledCommands, "expired")
	delete(next.Dispatches, "expired")
	event := journalTestSignedEvent(t, core.RelayEvent{
		Format: 1, Ordinal: 1, PreviousDigest: state.LatestDigest,
		Observation: core.RelayObservationWarning{Message: "advance"},
	})
	dbNoErr(core.ApplyRelayEvent(&next, &event))
	tx := dbMust(db.conn.begin(true))
	diff := dbMust(relayDBPersistSnapshotDiff(tx, reader, &next))
	dbNoErr(tx.Rollback())
	if !diff.frontierOnly || len(diff.deletedCommands) != 1 || diff.deletedCommands[0] != "expired" {
		t.Fatalf("unexpected frontier diff: %+v", diff)
	}
	if _, err := db.commitFrontierEvent(&next, &event, nil); err != nil {
		t.Fatal(err)
	}
	check := func() {
		t.Helper()
		dbEqual(t, *reader, state)
		dbEqual(t, *db.committedSnapshot(), next)
		dbEqual(t, dbMust(relayDBLoadSnapshot(db.conn)), next)
	}
	check()
	retry := next.Clone()
	retry.HandledCommands["expired"] = state.HandledCommands["expired"]
	retry.Dispatches["expired"] = state.Dispatches["expired"]
	db.setFault(relayCommitFaultWrite)
	if _, err := db.commitBatch(&retry, nil, nil); err == nil || err.kind != relayCommitWriteRolledBack {
		t.Fatalf("expected write rollback, got %v", err)
	}
	check()
}

func TestIndependentKeyedRowsSurviveDiffAndReload(t *testing.T) {
	root := t.TempDir()
	db, state := dbOpen(root)
	receipt := core.HandledRelayCommand{}
	dispatch := core.RelayDispatchRecord{Command: core.RelayCommandClearQueuedPrompts{}, State: core.RelayDispatchStateQueued}
	state.HandledCommands["handled"] = receipt
	state.HandledCommands["both"] = receipt
	state.Dispatches["dispatch"] = dispatch
	state.Dispatches["both"] = dispatch
	state.PendingElicitations["none"] = nil
	state.PendingElicitations["some"] = &core.ElicitationRequest{ID: "some", Message: "request", Fields: []core.ElicitationField{}}
	agent := dbAgent(nil, nil, nil)
	state.NativeAgents["live"] = agent
	replay := map[string]core.NativeAgent{"replay": agent}
	state.NativeAgentReplay = &replay
	dbCommit(db, &state, nil, nil)
	dbClose(db)
	db, reloaded := dbOpen(root)
	dbEqual(t, state, reloaded)
	dbClose(db)
}

type relayDBCodedError struct{ code int }

func (e relayDBCodedError) Error() string { return fmt.Sprintf("sqlite code %d", e.code) }
func (e relayDBCodedError) Code() int     { return e.code }

func TestSQLiteSyncErrorsAreFatalAndFullIsRolledBack(t *testing.T) {
	for _, code := range []int{sqlite3.SQLITE_IOERR_FSYNC, sqlite3.SQLITE_IOERR_DIR_FSYNC} {
		if err := relayDBCommitError(relayDBCodedError{code}); err.kind != relayCommitFsyncFatal {
			t.Fatalf("code %d is not fatal: %v", code, err)
		}
	}
	if err := relayDBCommitError(relayDBCodedError{sqlite3.SQLITE_FULL}); err.kind != relayCommitWriteRolledBack {
		t.Fatalf("a full disk is rolled back: %v", err)
	}
}

func TestSnapshotOnlyControlMutationsSurviveEachCommit(t *testing.T) {
	root := t.TempDir()
	db, state := dbOpen(root)
	commit := func() { dbCommit(db, &state, nil, nil) }
	state.InitialCommandIDs = append(state.InitialCommandIDs, "initial")
	commit()
	state.QueuedPrompts = append(state.QueuedPrompts, core.QueuedRelayPrompt{CommandID: "queued", CreatedAtMs: 1})
	commit()
	eleven, twelve, idle := int64(11), int64(12), true
	state.IdleSinceMs, state.ActivityWasIdle, state.ActivityTurnStartedAtMs = &eleven, &idle, &twelve
	commit()
	native := "native"
	state.NativeSessionUsed = true
	state.NativeSessionID = &native
	commit()
	state.HandledCommands["move"] = core.HandledRelayCommand{}
	commit()
	state.Config["model"] = "one"
	state.PendingPromptContext = &core.PendingPromptContext{Text: "context"}
	commit()
	model := "one"
	state.AcceptedLaunch = &core.AcceptedLaunch{Harness: core.HarnessKindCodex, InitialModel: &model}
	commit()
	state.InPlaceMoveHold = &core.InPlaceMoveHold{OperationID: "move", CapturedPendingCommandIDs: []string{"queued"}}
	commit()
	state.InPlaceMoveHold.ReloadPhase = &core.InPlaceReloadPhase{Phase: core.InPlaceReloadPhaseCommitted}
	commit()
	state.InPlaceMoveHold.HarnessRestarted = true
	commit()
	state.InPlaceMoveHold.ReloadPhase = &core.InPlaceReloadPhase{Phase: core.InPlaceReloadPhaseStarted}
	commit()
	state.InPlaceMoveHold = nil
	commit()
	state.Dispatches["queued"] = core.RelayDispatchRecord{Command: core.RelayCommandClearQueuedPrompts{}, State: core.RelayDispatchStatePending}
	commit()
	record := state.Dispatches["queued"]
	record.State = core.RelayDispatchStateInFlight
	state.Dispatches["queued"] = record
	commit()
	record.State = core.RelayDispatchStatePending
	state.Dispatches["queued"] = record
	commit()
	delete(state.Dispatches, "queued")
	delete(state.HandledCommands, "move")
	commit()
	state.CommandRetention["move"] = []string{"reason"}
	state.LegacyCommandRetention = true
	commit()
	state.PendingPromptContext = nil
	commit()
	state.AcknowledgedThrough = 0
	state.AcknowledgedDigest = state.LatestDigest
	commit()
	dbClose(db)
	db, reloaded := dbOpen(root)
	dbEqual(t, state, reloaded)
	dbClose(db)
}

func TestPerOperationRollbackPreservesPriorOperationInBatch(t *testing.T) {
	root := t.TempDir()
	db, working := dbOpen(root)
	defer dbClose(db)
	apply := func(op func(*core.RelaySnapshot) error) error {
		_, err := relayDBApplyOpWithRollback(&working, func(s *core.RelaySnapshot) (struct{}, error) {
			return struct{}{}, op(s)
		})
		return err
	}
	dbNoErr(apply(func(s *core.RelaySnapshot) error { s.Config["key"] = "value"; return nil }))
	if apply(func(s *core.RelaySnapshot) error { delete(s.Config, "key"); return errors.New("reject") }) == nil {
		t.Fatal("the operation must be rejected")
	}
	dbCommit(db, &working, nil, nil)
	if got, ok := dbMust(relayDBLoadSnapshot(db.conn)).Config["key"]; !ok || got != "value" {
		t.Fatalf("config key = %q, %v", got, ok)
	}
	dbNoErr(apply(func(s *core.RelaySnapshot) error { s.Config["another"] = "value"; return nil }))
	dbNoErr(apply(func(s *core.RelaySnapshot) error {
		delete(s.Config, "key")
		delete(s.Config, "another")
		return nil
	}))
	dbCommit(db, &working, nil, nil)
	loaded := dbMust(relayDBLoadSnapshot(db.conn))
	if _, ok := loaded.Config["another"]; ok {
		t.Fatal("another survived")
	}
	if _, ok := loaded.Config["key"]; ok {
		t.Fatal("key survived")
	}
}

func TestNewerDatabaseSchemaIsNotDeleted(t *testing.T) {
	root := t.TempDir()
	db, _ := dbOpen(root)
	dbClose(db)
	conn := dbMust(relayDBOpenConnection(root))
	dbExec(conn, "UPDATE meta SET schema_version=2")
	dbNoErr(conn.Close())
	if _, _, err := relayDBOpenOrMigrate(root, "test"); err == nil {
		t.Fatal("a newer schema must be refused")
	}
	conn = dbMust(relayDBOpenConnection(root))
	defer conn.Close()
	var version uint32
	dbNoErr(conn.QueryRow("SELECT schema_version FROM meta").Scan(&version))
	if version != 2 {
		t.Fatalf("schema version = %d", version)
	}
}

func TestChangingOneKeyedColumnDoesNotSerializeTheOther(t *testing.T) {
	root := t.TempDir()
	conn := dbSchemaConnection(t, root)
	defer conn.Close()
	dbExec(conn, "INSERT INTO commands VALUES('key','unchanged','1')")
	unchanged := map[string]relayDBPanicOnEncode{"key": {}}
	oldB := map[string]int{"key": 1}
	newB := map[string]int{"key": 2}
	tx := dbMust(conn.begin(false))
	dbMust(relayDBSyncPairs(tx, relayDBKeyedTable{"commands", "command_id", "handled_json", "dispatch_json"},
		unchanged, unchanged, oldB, newB))
	dbNoErr(tx.Commit())
	var handled, dispatch string
	dbNoErr(conn.QueryRow("SELECT handled_json,dispatch_json FROM commands WHERE command_id='key'").Scan(&handled, &dispatch))
	if handled != "unchanged" || dispatch != "2" {
		t.Fatalf("row = %q, %q", handled, dispatch)
	}
}

// relayDBPanicOnEncode panics if it is ever serialized: an unchanged column
// must not be.
type relayDBPanicOnEncode struct{}

func (relayDBPanicOnEncode) MarshalJSON() ([]byte, error) {
	panic("unchanged value was serialized")
}

func TestCorruptPartialDBReimportsFromLegacyButFenceRefusesCorruptDB(t *testing.T) {
	root := t.TempDir()
	legacy := core.NewRelaySnapshot("test")
	dbNoErr(os.WriteFile(filepath.Join(root, "relay-state.json"), dbMust(core.SerdeJSON(legacy)), 0o666))
	dbNoErr(os.WriteFile(filepath.Join(root, "relay.db"), []byte("not a sqlite file"), 0o666))
	db, imported := dbOpen(root)
	if imported.StoreID == nil {
		t.Fatal("an import must assign a store ID")
	}
	expected := legacy.Clone()
	expected.StoreID = imported.StoreID
	dbEqual(t, imported, expected)
	dbClose(db)
	// Now the downgrade fence is written and no recovery source exists: a
	// corrupt relay.db must fail loudly rather than wiping state.
	dbNoErr(os.WriteFile(filepath.Join(root, "relay.db"), []byte("not a sqlite file"), 0o666))
	if _, _, err := relayDBOpenOrMigrate(root, "test"); err == nil {
		t.Fatal("a corrupt database under the fence must fail")
	}
}

// TestRelayDBPartsCoverEverySnapshotField holds Go to what Rust's exhaustive
// destructuring of RelaySnapshot enforces: every field is stored.
func TestRelayDBPartsCoverEverySnapshotField(t *testing.T) {
	covered := map[string]bool{}
	for _, name := range relayDBOtherFields {
		covered[name] = true
	}
	for _, part := range relayDBParts {
		for _, field := range part.fields {
			if covered[field.name] {
				t.Fatalf("%s is stored twice", field.name)
			}
			covered[field.name] = true
		}
	}
	delete(covered, "replay_present")
	snapshotType := reflect.TypeFor[core.RelaySnapshot]()
	for index := range snapshotType.NumField() {
		tag := strings.Split(snapshotType.Field(index).Tag.Get("json"), ",")[0]
		if tag == "" || tag == "-" {
			continue
		}
		if !covered[tag] {
			t.Errorf("snapshot field %s is not stored in the relay database", tag)
		}
		delete(covered, tag)
	}
	for name := range covered {
		t.Errorf("%s is stored but is not a snapshot field", name)
	}
}

func dbDecode[T any](text string) T {
	var value T
	dbNoErr(json.Unmarshal([]byte(text), &value))
	return value
}

func TestRichSnapshotRoundTripAndSinglePartUpdate(t *testing.T) {
	root := t.TempDir()
	db, s := dbOpen(root)
	defer dbClose(db)
	str := func(text string) *string { return &text }
	u64 := func(value uint64) *uint64 { return &value }
	s.ReviewOpen = true
	s.ManagedSubagent = true
	s.PendingRatings = map[string]core.SharedSnapshot[core.TurnAssessment]{"delivery": core.NewSharedSnapshot(core.TurnAssessmentPending("delivery", 6, 100, core.CompletionEvidence{}))}
	s.PublishedRatings = map[string]core.MessagePosition{"agent:test": {First: 4, Named: true, Published: 5}}
	s.MessageStream = &core.MessageStream{Open: "agent:test", Position: core.MessagePosition{First: 4, Named: true}, Last: 5}
	s.CompletedReplyMessage = str("reply")
	s.LastReplyItemID, s.LastReplyItemOrdinal, s.LastReplyItemKnown = "agent:reply", 6, true
	s.ReplyEscapeItem, s.ReplyEscape = "agent:next", "\x1b]"
	s.WorkLiveness = &core.WorkLiveness{CompletedOrdinal: 7, Alive: 1, CheckedAtMs: 99}
	unavailable := core.WorkFactsUnavailable("fixture")
	s.HarnessTurnWork = &core.HarnessTurnWork{CompletedOrdinal: 7, Facts: unavailable}
	s.HandbackChecks.AssignmentID = str("assignment")
	s.HandbackChecks.Checked = append(s.HandbackChecks.Checked, "checked")
	s.RecordedHandbacks = append(s.RecordedHandbacks, core.SubagentHandback{CommandID: "cmd", Message: "report", RecordedAtMs: 4})
	s.LocallyReportedFinishes = append(s.LocallyReportedFinishes, core.LocalFinishReceipt{
		CompletedOrdinal: 7,
		CommandID:        "cmd",
		EventKey:         "finish",
		Identity: core.SubagentFinishIdentity{
			Kind:             core.SubagentFinishIdentityTurn,
			StartPosition:    2,
			CompletedOrdinal: 7,
			State:            "done",
		},
		ParentAcceptedOrdinal: u64(8),
	})
	s.LatestPromptAcceptedOrdinal = u64(2)
	s.AssessmentQuestions = append(s.AssessmentQuestions, "question")
	s.PendingElicitations["unknown"] = nil
	s.PendingElicitations["some"] = &core.ElicitationRequest{ID: "some", Message: "request", Title: str("title"), Fields: []core.ElicitationField{}}
	evidence := core.TurnEvidence{
		Harness:            core.HarnessKindCodex,
		Phase:              core.TurnPhaseReplied,
		SilentForS:         3,
		ToolsInFlight:      []core.ToolEvidence{},
		TranscriptSummary:  "summary",
		BackgroundCommands: 1,
		QueuedCommands:     2,
		UserPromptTail:     "input",
		AssistantTextTail:  "output",
	}
	completion := core.CompletionEvidenceBounded("done", nil)
	evidence.Completion = &completion
	assessment := core.TurnAssessmentPending("turn", 7, 9, core.CompletionEvidenceBounded("done", nil))
	s.Assessment = &assessment
	s.RetryAssessment = &core.RetryAssessment{CommandID: "turn", Ordinal: 7, Evidence: evidence}
	s.Request = &core.OpenRequest{Question: core.InferredQuestion{TurnID: "turn", CompletedOrdinal: 7}, QuestionMessage: str("message")}
	s.NotificationStack = core.NotificationStack{Revision: 7, Entries: []core.NotificationStackEntry{{
		CompletedOrdinal: 7,
		CompletedAtMs:    9,
		Kind:             core.NotificationKindNeedsInput,
		Message:          core.EntryMessageFound{Value: "question"},
	}}}
	s.AssessmentContext = &core.ContextHistory{Messages: []core.EvidenceMessage{}, OpenAssistantID: str("assistant")}
	s.Steering = &core.SteeringOperation{CommandID: "steer", ActivePromptID: "active", QueuedPromptID: "queued", Status: core.SteeringStatusUnconfirmed, Message: str("message")}
	s.Goal.Known = true
	s.Goal.AnsweredResume = str("answer")
	capacity := core.NewCapacityRetry(2, 7, 9)
	s.CapacityRetry = &capacity
	s.StoreID = str("")
	s.InitialCommandIDs = append(s.InitialCommandIDs, "initial")
	s.LegacyCommandRetention = true
	s.CommandRetention["cmd"] = []string{"owner"}
	s.NativeSessionID = str("native")
	s.NativeSessionUsed = true
	s.RecordNativeUse(core.NativeSessionUseUsed)
	s.AcceptedLaunch = &core.AcceptedLaunch{Harness: core.HarnessKindCodex, InitialModel: str("model")}
	s.PendingPromptContext = &core.PendingPromptContext{Text: "context", AttachedCommandID: str("cmd")}
	phase := core.InPlaceReloadPhase{Phase: core.InPlaceReloadPhaseStarted}
	s.InPlaceMoveHold = &core.InPlaceMoveHold{OperationID: "move", CapturedPendingCommandIDs: []string{"cmd"}, HarnessRestarted: true, ReloadPhase: &phase}
	receipt := core.HandledRelayCommand{AcceptedOrdinal: 1}
	dispatch := core.RelayDispatchRecord{Command: core.RelayCommandClearQueuedPrompts{}, State: core.RelayDispatchStatePending}
	s.HandledCommands["handled"] = receipt
	s.HandledCommands["both"] = receipt
	s.Dispatches["dispatch"] = dispatch
	s.Dispatches["both"] = dispatch
	agent := dbAgent(str("reason"), str("stable"), str("parent"))
	s.NativeAgents["live"] = agent
	replay := map[string]core.NativeAgent{"replay": agent}
	s.NativeAgentReplay = &replay
	event := func(key string) core.MailboxEvent {
		return core.MailboxEvent{Key: key, Source: "source", Wake: true, CreatedAtMs: 3, Body: core.MailboxEventBodyOperatorAway{Request: key}}
	}
	s.PendingMailboxEvents = []core.MailboxEvent{event("b"), event("a")}
	s.DeliveredMailboxEventKeys["delivered"] = 5
	released := core.SubagentReportKey("parent", "child", nil)
	s.DeliveredMailboxEventKeys[released] = 5
	s.ReleasedFinishedKeys = []string{released}
	s.NotificationsReadThrough = 2
	s.PersonInputThrough = 3
	s.TrustedUserInputs = append(s.TrustedUserInputs, core.TrustedUserInput{
		ID: "input", Kind: core.TrustedUserInputKindUserAnswer, Title: str("title"), Prompt: "prompt",
		Action: "accept", Answers: []core.TrustedUserAnswerField{}, LegacyReply: str("reply"),
	})
	s.DelegatedParentInstructions = append(s.DelegatedParentInstructions, core.DelegatedParentInstruction{
		ID: "instruction", Kind: core.DelegatedParentInstructionKindParentMessage, Text: "text",
	})
	s.DelegatedParentInstructionsOmitted = true
	s.PriorGuardianReviews = append(s.PriorGuardianReviews, core.PriorGuardianReview{
		ReviewID: str("review"), Tool: "tool", ActionSummary: "action", Outcome: core.OutcomeAllow, Rationale: str("reason"),
	})
	s.TurnCompletion = &core.TurnCompletion{CommandID: "cmd", CompletedOrdinal: 7, Decision: core.DecisionKeepCurrent}
	s.Continuation.Attempts = 2
	s.CancelSteerReceivers["cancel"] = "receiver"
	s.OperatorInterruptID = "interrupt-turn-123"
	s.CancellingPromptID = str("prompt")
	eight, nine := int64(8), int64(9)
	notIdle := false
	s.ActivityTurnStartedAtMs, s.IdleSinceMs, s.ActivityWasIdle = &eight, &nine, &notIdle
	s.Execution = core.RelayExecutionStateRunning
	s.LatestOrdinal = 10
	s.LatestDigest = strings.Repeat("a", 64)
	s.AcknowledgedThrough = 8
	s.AcknowledgedDigest = strings.Repeat("b", 64)
	s.RecoveryFloorOrdinal = 7
	s.RecoveryFloorDigest = strings.Repeat("c", 64)
	s.NativeContinuityLost = true
	s.ReplacedUnusedNativeSessionID = str("old")
	s.NativeSessionOpenedOrdinal = u64(3)
	s.RestoredNativeSessionUnused = true
	s.FormatVersion = 35
	s.ConfigOptions = []acpschema.SessionConfigOption{dbDecode[acpschema.SessionConfigOption](
		`{"id":"thinking","name":"Thinking","type":"select","currentValue":"on","options":[{"value":"on","name":"On"}]}`)}
	// Rust's AgentCapabilities::default(), whose nested capabilities are present.
	capabilities := dbDecode[acpschema.AgentCapabilities](`{"loadSession":false,"promptCapabilities":{"image":false,"audio":false,"embeddedContext":false},"mcpCapabilities":{"http":false,"sse":false},"sessionCapabilities":{},"auth":{}}`)
	s.AgentCapabilities = &capabilities
	info := dbDecode[acpschema.Implementation](`{"name":"agent","version":"1"}`)
	s.AgentInfo = &info
	runtimeID := "runtime"
	s.Runtime = &core.RuntimeReceipt{
		Identity: core.RuntimeIdentity{
			ID: &runtimeID, Harness: core.HarnessKindCodex, Platform: "linux",
			Provenance: core.RuntimeProvenanceManagedInstallation, Components: []core.RuntimeComponent{},
		},
		EventOrdinal: 3,
		ObservedAtMs: 4,
	}
	modes := dbDecode[acpschema.SessionModeState](`{"currentModeId":"mode","availableModes":[]}`)
	s.Modes = &modes
	s.AvailableCommands = []acpschema.AvailableCommand{dbDecode[acpschema.AvailableCommand](`{"name":"help","description":"help"}`)}
	s.Config["model"] = "one"
	s.ActivePrompt = &core.ActiveRelayPrompt{CommandID: "prompt", CreatedAtMs: 1, StartedAtMs: 2}
	s.QueuedPrompts = append(s.QueuedPrompts, core.QueuedRelayPrompt{CommandID: "queued", CreatedAtMs: 1})
	s.PendingUserShellContexts = append(s.PendingUserShellContexts, core.PendingUserShellContext{
		ShellCommandID: "shell", AcceptedOrdinal: 2, Text: "output", AttachedCommandID: str("cmd"),
	})
	s.MailboxHookLease = &core.MailboxHookLease{LeaseID: "lease", Events: []core.MailboxEvent{event("lease")}, HookEvent: "hook", ExpiresAtMs: 30}
	s.MailboxPromptContexts["cmd"] = "mail"
	s.QuotaInterruptedInput = append(s.QuotaInterruptedInput, acpschema.ContentBlock{Kind: acpschema.ContentBlockKindText, Text: &acpschema.TextContent{Text: "input"}})
	s.QuotaPromptContexts["cmd"] = slices.Clone(s.QuotaInterruptedInput)
	s.SteeredPromptContexts["cmd"] = slices.Clone(s.QuotaInterruptedInput)
	s.FrozenPromptContexts["cmd"] = "frozen"
	two := int64(2)
	s.ActiveUserShells["shell"] = core.ActiveUserShell{CommandID: "shell", Command: "true", CreatedAtMs: 1, StartedAtMs: &two}
	s.CommandLedgerSeal = str("seal")
	s.CheckpointBarrier = str("barrier")
	s.CheckpointReadyThrough = u64(7)
	s.CheckpointReadyDigest = str(strings.Repeat("d", 64))
	s.HarnessTurn = &core.StoredHarnessTurn{Autonomous: true, StartedAtMs: 5, FirstOrdinal: 4}
	s.LastHarnessTurnStartedOrdinal = u64(4)
	s.CancellingHarnessTurn = &core.HarnessTurnCancel{FirstOrdinal: 4, Applied: true}
	s.ParkInquiry = &core.ParkInquiry{State: core.ParkStateAsked, Since: 4, WaitingFor: "a build", Worked: true, Reserved: true}
	s.RetainedCommandReceipts = append(s.RetainedCommandReceipts, "receipt")
	s.CancelledCommandAdmissions = append(s.CancelledCommandAdmissions, "cancelled")
	s.FinishedKeyPins = map[string]string{"finished:child": "pin"}
	s.ScheduledWakes = []core.ScheduledWake{{
		ID: "cron-poll", Cron: "*/5 * * * *", Reason: "poll", Prompt: "check",
		Recurring: true, NextFireAtMs: 5, ExpiresAtMs: &nine,
	}}
	var fixtureFields map[string]json.RawMessage
	dbNoErr(json.Unmarshal(dbMust(core.SerdeJSON(s)), &fixtureFields))
	for _, name := range relayDBOtherFields {
		if _, ok := fixtureFields[name]; !ok {
			t.Errorf("fixture does not populate %s", name)
		}
	}
	for _, part := range relayDBParts {
		for _, field := range part.fields {
			if _, ok := fixtureFields[field.name]; !ok && field.name != "replay_present" {
				t.Errorf("fixture does not populate %s", field.name)
			}
		}
	}
	dbCommit(db, &s, nil, nil)
	loaded := dbMust(relayDBLoadSnapshot(db.conn))
	dbEqual(t, s, loaded)
	sOperational, loadedOperational := s.OperationalState(), loaded.OperationalState()
	if dbMust(core.RelayStateDigest(&sOperational)) != dbMust(core.RelayStateDigest(&loadedOperational)) {
		t.Fatal("the reloaded state digests differently")
	}
	totalChanges := func() int64 {
		var changes int64
		dbNoErr(db.conn.QueryRow("SELECT total_changes()").Scan(&changes))
		return changes
	}
	changes := totalChanges()
	s.PendingPromptContext.Text = "changed"
	dbCommit(db, &s, nil, nil)
	if got := totalChanges() - changes; got != 1 {
		t.Fatalf("one state part must be the only SQL row changed, %d changed", got)
	}
	dbEqual(t, dbMust(relayDBLoadSnapshot(db.conn)), s)
}

func TestOutboxPageReadsFromAcknowledgedFrontierWhenRecoveryFloorIsAhead(t *testing.T) {
	root := t.TempDir()
	db, state := dbOpen(root)
	defer dbClose(db)
	notice := func(ordinal uint64, recordedAt int64, message string) core.RelayEvent {
		event := core.RelayEvent{
			Format:       core.RelayEventFormatV2,
			Ordinal:      ordinal,
			RecordedAtMs: recordedAt,
			Observation:  core.RelayObservationNotice{Message: message},
		}
		event.Digest = dbMust(core.RelayEventDigest(&event))
		return event
	}
	first, second := notice(1, 10, "one"), notice(2, 20, "two")
	state.LatestOrdinal = 2
	state.LatestDigest = second.Digest
	state.AcknowledgedThrough = 0
	state.AcknowledgedDigest = core.RelayEventGenesisDigest
	// Simulate checkpoint advancing recovery floor ahead of controller ACK.
	state.RecoveryFloorOrdinal = 1
	state.RecoveryFloorDigest = first.Digest
	dbCommit(db, &state, []core.RelayEvent{first, second}, nil)
	page := dbMust(db.readOutboxPage(0, core.RelayEventGenesisDigest, 1024*1024))
	if len(page.events) != 2 || page.throughOrdinal != 2 || page.throughDigest != second.Digest {
		t.Fatalf("page = %+v", page)
	}
}

func TestFailedReplacementImportPreservesExistingCommittedDatabase(t *testing.T) {
	root := t.TempDir()
	db, state := dbOpen(root)
	committedStore := "committed-store"
	state.StoreID = &committedStore
	dbCommit(db, &state, nil, nil)
	dbClose(db)
	// Write a mismatched-session legacy snapshot alongside the committed DB.
	badLegacy := core.NewRelaySnapshot("other-session")
	dbNoErr(os.WriteFile(filepath.Join(root, core.RelayStateFile), dbMust(core.SerdeJSON(badLegacy)), 0o666))
	if _, _, err := relayDBOpenOrMigrate(root, "test"); err == nil {
		t.Fatal("a legacy snapshot of another session must be refused")
	}
	if relayPathExists(filepath.Join(root, "relay.db.new")) {
		t.Fatal("the staged database was left behind")
	}
	// Remove the invalid legacy file and verify the committed DB is untouched.
	dbNoErr(os.Remove(filepath.Join(root, core.RelayStateFile)))
	db, reopened := dbOpen(root)
	defer dbClose(db)
	if reopened.StoreID == nil || *reopened.StoreID != "committed-store" {
		t.Fatalf("store ID = %v", reopened.StoreID)
	}
}

func TestBusyDatabaseIsNotUnlinkedWhenLegacySourceExists(t *testing.T) {
	root := t.TempDir()
	legacy := core.NewRelaySnapshot("test")
	legacyBytes := dbMust(core.SerdeJSON(legacy))
	dbNoErr(os.WriteFile(filepath.Join(root, core.RelayStateFile), legacyBytes, 0o666))
	db, state := dbOpen(root)
	owner := "active-owner"
	state.StoreID = &owner
	dbCommit(db, &state, nil, nil)
	// Reintroduce a legacy file while `db` still holds the exclusive WAL lock.
	dbNoErr(os.WriteFile(filepath.Join(root, core.RelayStateFile), legacyBytes, 0o666))
	_, _, err := relayDBOpenOrMigrate(root, "test")
	if err == nil {
		t.Fatal("second opener must fail with busy lock")
	}
	var failure *sqlite.Error
	if !errors.As(err, &failure) || (failure.Code()&0xff != sqlite3.SQLITE_BUSY && failure.Code()&0xff != sqlite3.SQLITE_LOCKED) {
		t.Fatalf("expected SQLITE_BUSY/LOCKED, got: %v", err)
	}
	dbClose(db)
	// The original database was neither unlinked nor overwritten.
	db, reopened := dbOpen(root)
	defer dbClose(db)
	if reopened.StoreID == nil || *reopened.StoreID != "active-owner" {
		t.Fatalf("store ID = %v", reopened.StoreID)
	}
}

func TestLegacyImportAppliesShippedSnapshotUpgradesBeforeFencing(t *testing.T) {
	root := t.TempDir()
	legacy := core.NewRelaySnapshot("test")
	legacy.FormatVersion = 24
	legacy.Continuation.QuotaSuppressed = true
	legacy.Continuation.WithdrawnOrdinal = nil
	legacy.LegacyCommandRetention = false
	dbNoErr(os.WriteFile(filepath.Join(root, core.RelayStateFile), dbMust(core.SerdeJSON(legacy)), 0o666))
	db, imported := dbOpen(root)
	defer dbClose(db)
	if imported.FormatVersion != core.RelayStateVersion {
		t.Fatalf("format version = %d", imported.FormatVersion)
	}
	if imported.Continuation.WithdrawnOrdinal == nil || *imported.Continuation.WithdrawnOrdinal != 0 {
		t.Fatalf("withdrawn ordinal = %v", imported.Continuation.WithdrawnOrdinal)
	}
	if !imported.LegacyCommandRetention {
		t.Fatal("the import must keep legacy command retention")
	}
}

func TestLegacyImportSkipsObsoleteDamagedSealedSegment(t *testing.T) {
	root := t.TempDir()
	snap := core.NewRelaySnapshot("test")
	var events []core.RelayEvent
	for ordinal := uint64(1); ordinal <= 3; ordinal++ {
		event := core.RelayEvent{
			Ordinal:        ordinal,
			Format:         core.RelayEventFormatV1,
			PreviousDigest: snap.LatestDigest,
			RecordedAtMs:   int64(ordinal),
			Observation:    core.RelayObservationWarning{Message: fmt.Sprintf("w%d", ordinal)},
		}
		event.Digest = dbMust(core.RelayEventDigest(&event))
		dbNoErr(core.ApplyRelayEvent(&snap, &event))
		events = append(events, event)
	}
	snap.AcknowledgedThrough = 2
	snap.AcknowledgedDigest = events[1].Digest
	snap.RecoveryFloorOrdinal = 2
	snap.RecoveryFloorDigest = events[1].Digest
	journal := filepath.Join(root, core.RelayJournalDir)
	dbNoErr(os.MkdirAll(journal, 0o777))
	// Corrupt obsolete sealed segment completely below the retained frontier.
	dbNoErr(os.WriteFile(filepath.Join(journal, "segment-1-2.jsonl.gz"), []byte("not a valid gzip stream"), 0o666))
	dbNoErr(os.WriteFile(filepath.Join(journal, core.RelayActiveSegment), append(dbMust(core.SerdeJSON(events[2])), '\n'), 0o666))
	dbNoErr(os.WriteFile(filepath.Join(root, core.RelayStateFile), dbMust(core.SerdeJSON(snap)), 0o666))
	db, imported := dbOpen(root)
	defer dbClose(db)
	if imported.LatestOrdinal != 3 {
		t.Fatalf("latest ordinal = %d", imported.LatestOrdinal)
	}
	page := dbMust(db.readOutboxPage(2, events[1].Digest, 64*1024))
	if len(page.events) != 1 || page.events[0].Ordinal != 3 {
		t.Fatalf("page = %+v", page)
	}
}

func TestOpenOrMigrateAssignsDurableStoreIDAndPreservesExisting(t *testing.T) {
	// 1. Fresh root gets a durable 32-hex-char store_id that survives reopen.
	fresh := t.TempDir()
	db, opened := relayDBOpenOrMigrateForTest(fresh, "fresh")
	if opened.StoreID == nil {
		t.Fatal("fresh root must assign store_id")
	}
	assigned := *opened.StoreID
	if len(assigned) != 32 {
		t.Fatalf("store ID = %q", assigned)
	}
	dbClose(db)
	db2, reopened := relayDBOpenOrMigrateForTest(fresh, "fresh")
	defer dbClose(db2)
	if reopened.StoreID == nil || *reopened.StoreID != assigned {
		t.Fatalf("reopened store ID = %v, want %s", reopened.StoreID, assigned)
	}

	// 2. Restored seed without store_id gets one assigned durably.
	seedDir := t.TempDir()
	dbWriteSeed(seedDir, "seeded")
	dbSeed, seeded := relayDBOpenOrMigrateForTest(seedDir, "seeded")
	if seeded.StoreID == nil || len(*seeded.StoreID) != 32 {
		t.Fatalf("seeded store ID = %v", seeded.StoreID)
	}
	dbClose(dbSeed)

	// 3. Legacy snapshot with an existing store_id preserves it verbatim.
	preserved := t.TempDir()
	legacy := core.NewRelaySnapshot("legacy")
	existing := "0123456789abcdef0123456789abcdef"
	legacy.StoreID = &existing
	dbNoErr(os.WriteFile(filepath.Join(preserved, core.RelayStateFile), dbMust(core.SerdeJSON(legacy)), 0o666))
	db3, imported := relayDBOpenOrMigrateForTest(preserved, "legacy")
	defer dbClose(db3)
	if imported.StoreID == nil || *imported.StoreID != existing {
		t.Fatalf("imported store ID = %v", imported.StoreID)
	}
}

// relayDBOpenOrMigrateForTest is open_or_migrate(..).unwrap() for a session.
func relayDBOpenOrMigrateForTest(root, sessionID string) (*relayDB, core.RelaySnapshot) {
	db, snapshot, err := relayDBOpenOrMigrate(root, sessionID)
	dbNoErr(err)
	return db, snapshot
}

func TestLegacyImportRejectsSnapshotDigestMismatchAtRetainedFrontier(t *testing.T) {
	root := t.TempDir()
	snap := core.NewRelaySnapshot("test")
	snap.LatestOrdinal = 5
	snap.LatestDigest = strings.Repeat("a", 64)
	snap.AcknowledgedThrough = 5
	snap.AcknowledgedDigest = strings.Repeat("b", 64)
	snap.RecoveryFloorOrdinal = 5
	snap.RecoveryFloorDigest = strings.Repeat("b", 64)
	dbNoErr(os.WriteFile(filepath.Join(root, core.RelayStateFile), dbMust(core.SerdeJSON(snap)), 0o666))
	_, _, err := relayDBOpenOrMigrate(root, "test")
	if err == nil {
		t.Fatal("conflicting snapshot and retained digests must fail")
	}
	if !strings.Contains(err.Error(), "conflicts with retained frontier") {
		t.Fatalf("unexpected error: %v", err)
	}
	// Legacy state must stay untouched on rejection.
	if relayPathExists(filepath.Join(root, core.RelayDBFile)) {
		t.Fatal("a rejected import left a database")
	}
}

func TestLegacyImportRecoversRetainedPendingQuestionDespiteDamagedOlderHistory(t *testing.T) {
	root := t.TempDir()
	snap := core.NewRelaySnapshot("test")
	request := core.ElicitationRequest{ID: "q-retained", Message: "Proceed?", Fields: []core.ElicitationField{}}
	observations := []core.RelayObservation{
		core.RelayObservationWarning{Message: "old"},
		core.RelayObservationWarning{Message: "ack-point"},
		core.RelayObservationElicitationRequested{Request: request},
	}
	var events []core.RelayEvent
	for index, observation := range observations {
		ordinal := uint64(index + 1)
		event := core.RelayEvent{
			Ordinal:        ordinal,
			Format:         core.RelayEventFormatV1,
			PreviousDigest: snap.LatestDigest,
			RecordedAtMs:   int64(ordinal),
			Observation:    observation,
		}
		event.Digest = dbMust(core.RelayEventDigest(&event))
		dbNoErr(core.ApplyRelayEvent(&snap, &event))
		events = append(events, event)
	}
	// Simulate a pre-pending-elicitations legacy snapshot where
	// `assessment_questions` records both an older missing ID and a retained
	// ID, while `pending_elicitations` is empty and the older segment between
	// recovery_floor (0) and ack (2) is damaged.
	snap.RecoveryFloorOrdinal = 0
	snap.RecoveryFloorDigest = core.NewRelaySnapshot("test").LatestDigest
	snap.AcknowledgedThrough = 2
	snap.AcknowledgedDigest = events[1].Digest
	snap.AssessmentQuestions = append(snap.AssessmentQuestions, "q-old", "q-retained")
	clear(snap.PendingElicitations)
	journal := filepath.Join(root, core.RelayJournalDir)
	dbNoErr(os.MkdirAll(journal, 0o777))
	dbNoErr(os.WriteFile(filepath.Join(journal, "segment-1-2.jsonl.gz"), []byte("damaged gzip bytes"), 0o666))
	dbNoErr(os.WriteFile(filepath.Join(journal, core.RelayActiveSegment), append(dbMust(core.SerdeJSON(events[2])), '\n'), 0o666))
	dbNoErr(os.WriteFile(filepath.Join(root, core.RelayStateFile), dbMust(core.SerdeJSON(snap)), 0o666))
	db, imported := dbOpen(root)
	defer dbClose(db)
	retained, ok := imported.PendingElicitations["q-retained"]
	if !ok || retained == nil || !core.ValueEqual(*retained, request) {
		t.Fatalf("retained pending question body must be recovered even when older segment is damaged: %+v, %v", retained, ok)
	}
	if old, ok := imported.PendingElicitations["q-old"]; !ok || old != nil {
		t.Fatalf("genuinely unrecoverable older ID stays marked unavailable: %+v, %v", old, ok)
	}
}

func TestNewerDatabaseSchemaWithChangedMetaColumnsIsNotOverwritten(t *testing.T) {
	// Case 1: newer `meta` table dropped `migration_state` /
	// `import_source_digest` while keeping `schema_version = 2`, alongside a
	// legacy `relay-state.json`.
	root1 := t.TempDir()
	conn := dbMust(relayDBOpenConnection(root1))
	dbExec(conn, "CREATE TABLE meta (id INTEGER PRIMARY KEY, schema_version INTEGER NOT NULL); INSERT INTO meta VALUES (1, 2);")
	dbNoErr(conn.Close())
	dbNoErr(os.WriteFile(filepath.Join(root1, core.RelayStateFile), dbMust(core.SerdeJSON(core.NewRelaySnapshot("test"))), 0o666))
	_, _, err := relayDBOpenOrMigrate(root1, "test")
	if err == nil || !strings.Contains(err.Error(), "unsupported relay database schema 2") {
		t.Fatalf("newer schema_version must be refused even when schema-1 columns are absent: %v", err)
	}
	// Database must remain intact (still schema_version 2, not overwritten).
	check := dbMust(sql.Open("sqlite", core.SQLiteFileURI(filepath.Join(root1, core.RelayDBFile), "mode=rwc")))
	defer check.Close()
	var version uint32
	dbNoErr(check.QueryRow("SELECT schema_version FROM meta WHERE id=1").Scan(&version))
	if version != 2 {
		t.Fatalf("schema version = %d", version)
	}

	// Case 2: newer schema sets PRAGMA user_version = 3 and renames `meta`.
	root2 := t.TempDir()
	conn2 := dbMust(relayDBOpenConnection(root2))
	dbExec(conn2, "PRAGMA user_version = 3; CREATE TABLE meta_v3 (id INTEGER PRIMARY KEY);")
	dbNoErr(conn2.Close())
	dbNoErr(os.WriteFile(filepath.Join(root2, core.RelayStateFile), dbMust(core.SerdeJSON(core.NewRelaySnapshot("test"))), 0o666))
	_, _, err = relayDBOpenOrMigrate(root2, "test")
	if err == nil || !strings.Contains(err.Error(), "unsupported relay database schema 3") {
		t.Fatalf("newer PRAGMA user_version must be refused even without meta table: %v", err)
	}
}

func TestLegacyImportReplaysJournalWhenSnapshotIsAbsent(t *testing.T) {
	warning := func(ordinal uint64, previous string, recordedAt int64, message string) core.RelayEvent {
		event := core.RelayEvent{
			Ordinal:        ordinal,
			Format:         core.RelayEventFormatV1,
			PreviousDigest: previous,
			RecordedAtMs:   recordedAt,
			Observation:    core.RelayObservationWarning{Message: message},
		}
		event.Digest = dbMust(core.RelayEventDigest(&event))
		return event
	}
	// 1. Journal-only root (no relay-state.json, no relay-seed.json).
	root := t.TempDir()
	expected := core.NewRelaySnapshot("journal-only")
	first := warning(1, expected.LatestDigest, 10, "survived without snapshot")
	dbNoErr(core.ApplyRelayEvent(&expected, &first))
	journal := filepath.Join(root, core.RelayJournalDir)
	dbNoErr(os.MkdirAll(journal, 0o777))
	dbNoErr(os.WriteFile(filepath.Join(journal, core.RelayActiveSegment), append(dbMust(core.SerdeJSON(first)), '\n'), 0o666))
	db, imported, err := relayDBOpenOrMigrate(root, "journal-only")
	dbNoErr(err)
	if imported.LatestOrdinal != 1 || imported.LatestDigest != first.Digest {
		t.Fatalf("imported frontier = %d %s", imported.LatestOrdinal, imported.LatestDigest)
	}
	page := dbMust(db.readOutboxPage(0, core.NewRelaySnapshot("journal-only").LatestDigest, 64*1024))
	if len(page.events) != 1 || page.events[0].Ordinal != 1 {
		t.Fatalf("page = %+v", page)
	}
	dbClose(db)

	// 2. Restored seed + journal (no relay-state.json).
	seeded := t.TempDir()
	dbWriteSeed(seeded, "from-seed")
	seedBase := dbMust(restoredRelaySnapshot(seeded, "seed-j"))
	second := warning(seedBase.LatestOrdinal+1, seedBase.LatestDigest, 20, "replayed after seed")
	seededJournal := filepath.Join(seeded, core.RelayJournalDir)
	dbNoErr(os.MkdirAll(seededJournal, 0o777))
	dbNoErr(os.WriteFile(filepath.Join(seededJournal, core.RelayActiveSegment), append(dbMust(core.SerdeJSON(second)), '\n'), 0o666))
	db2, imported2, err := relayDBOpenOrMigrate(seeded, "seed-j")
	dbNoErr(err)
	defer dbClose(db2)
	if imported2.LatestOrdinal != second.Ordinal || imported2.LatestDigest != second.Digest {
		t.Fatalf("imported frontier = %d %s", imported2.LatestOrdinal, imported2.LatestDigest)
	}
	if imported2.PendingPromptContext == nil || imported2.PendingPromptContext.Text != "from-seed" {
		t.Fatalf("pending context = %+v", imported2.PendingPromptContext)
	}
	page2 := dbMust(db2.readOutboxPage(seedBase.LatestOrdinal, seedBase.LatestDigest, 64*1024))
	if len(page2.events) != 1 || page2.events[0].Ordinal != second.Ordinal {
		t.Fatalf("page = %+v", page2)
	}
}

func TestUnreadableExistingDatabaseIsNotOverwrittenOnOpenError(t *testing.T) {
	root := t.TempDir()
	db, state := dbOpen(root)
	preserved := "preserve-me"
	state.StoreID = &preserved
	dbCommit(db, &state, nil, nil)
	dbClose(db)
	// Replace fence with a legacy snapshot and make relay.db unwritable while
	// leaving the directory writable. Opening fails before schema detection
	// and must refuse rather than overwriting the existing database.
	legacy := core.NewRelaySnapshot("test")
	stale := "stale-legacy"
	legacy.StoreID = &stale
	dbNoErr(os.WriteFile(filepath.Join(root, core.RelayStateFile), dbMust(core.SerdeJSON(legacy)), 0o666))
	dbPath := filepath.Join(root, core.RelayDBFile)
	dbNoErr(os.Chmod(dbPath, 0o400))
	probe, err := os.OpenFile(dbPath, os.O_WRONLY, 0)
	enforced := err != nil
	if err == nil {
		probe.Close()
	}
	if enforced {
		_, _, result := relayDBOpenOrMigrate(root, "test")
		dbNoErr(os.Chmod(dbPath, 0o600))
		if result == nil {
			t.Fatal("non-corruption open failure must refuse rather than overwrite relay.db")
		}
		// Verify original committed database survived untouched.
		dbNoErr(os.Remove(filepath.Join(root, core.RelayStateFile)))
		db2, reopened := dbOpen(root)
		defer dbClose(db2)
		if reopened.StoreID == nil || *reopened.StoreID != "preserve-me" {
			t.Fatalf("store ID = %v", reopened.StoreID)
		}
	} else {
		dbNoErr(os.Chmod(dbPath, 0o600))
	}
}

func TestDualEngineDifferentialSessionLifecycleMatchesExactDigestsAndState(t *testing.T) {
	// 1. Drive a multi-turn lifecycle through live DurableRelay (SQLite RelayDb).
	liveRoot := t.TempDir()
	live := dbMust(openRelay(t, liveRoot, "diff-session", "1.0.0"))
	live.setAcpReady(true)
	if live.snapshot.StoreID == nil {
		t.Fatal("store_id assigned")
	}
	storeID := *live.snapshot.StoreID

	submitRelay(live, "config-01", core.RelayCommandSetConfig{Key: "model", Value: "claude-opus-4-6"})
	claimed := dbMust(live.ClaimPendingCommands(true))
	if len(claimed) != 1 {
		t.Fatalf("claimed %d commands", len(claimed))
	}
	dbMust(live.RecordCommandCompleted("config-01", core.RelayCommandOutcomeConfigured{}))

	submitRelay(live, "prompt-01", prompt("Explain the relay design"))
	claimed = dbMust(live.ClaimPendingCommands(true))
	if len(claimed) != 1 {
		t.Fatalf("claimed %d commands", len(claimed))
	}
	for _, piece := range []string{"First ", "coalesced ", "chunk."} {
		dbMust(live.RecordSessionUpdate(journalTestTextChunk(piece)))
	}
	question := dbMust(core.ElicitationRequestFromACPParams("elicit-1", json.RawMessage(`{
		"mode": "form",
		"sessionId": "diff-session",
		"message": "Proceed?",
		"requestedSchema": {"type": "object", "properties": {}}
	}`)))
	dbMust(live.RecordObservation(core.RelayObservationElicitationRequested{Request: question}))
	reply := "yes"
	dbMust(live.RecordObservation(core.RelayObservationElicitationResolved{
		ElicitationID: "elicit-1",
		Action:        "accept",
		Reply:         &reply,
	}))
	dbMust(live.RecordCommandCompleted("prompt-01", core.RelayCommandOutcomePrompt{StopReason: "end_turn"}))

	// Mailbox enqueue -> hook lease drain -> ack.
	mail := core.MailboxEvent{
		Key:         "mail-1",
		CreatedAtMs: 100,
		Source:      "peer",
		Wake:        false,
		Body:        core.MailboxEventBodyParentMessage{Text: "check tests"},
	}
	submitRelay(live, "deliver-mail-01", core.RelayCommandDeliverMailboxEvent{Event: mail})
	drained := live.Handle(relayRequest("drain-1", core.RelayRequestDrainMailbox{HookEvent: "PostToolBatch"}))
	ok, isOk := drained.Body.(core.RelayResponseBodyOk)
	if !isOk {
		t.Fatalf("expected leased mailbox drain, got %#v", drained.Body)
	}
	leased, isLeased := ok.Payload.(core.RelayResponsePayloadMailboxDrained)
	if !isLeased || leased.LeaseID == nil || leased.Count != 1 {
		t.Fatalf("expected leased mailbox drain, got %#v", drained.Body)
	}
	live.Handle(relayRequest("ack-mail-1", core.RelayRequestAckMailbox{LeaseID: *leased.LeaseID}))

	// Checkpoint cut and completion.
	reason := "differential"
	submitRelay(live, "checkpoint-01", core.RelayCommandBeginCheckpoint{Reason: &reason, PreservesUncertainSteering: false})
	claimed = dbMust(live.ClaimPendingCommands(true))
	if len(claimed) != 1 {
		t.Fatalf("claimed %d commands", len(claimed))
	}
	dbMust(live.RecordCheckpointReady("checkpoint-01"))
	submitRelay(live, "checkpoint-done-01", core.RelayCommandCompleteCheckpoint{BarrierCommandID: "checkpoint-01"})

	liveEvents := dbMust(live.EventsAfter(0, core.RelayEventGenesisDigest))
	if len(liveEvents) == 0 {
		t.Fatal("the live relay recorded no events")
	}
	liveStateBeforeAck := live.OperationalState()

	// 2. Replay the exact event stream from genesis through the legacy JSONL
	//    path (`ApplyRelayEvent` + `relay-state.json` + `active.jsonl`) and
	//    import via `relayDBOpenOrMigrate`.
	legacyRoot := t.TempDir()
	genesisSnapshot := core.NewRelaySnapshot("diff-session")
	genesisSnapshot.StoreID = &storeID
	dbNoErr(os.WriteFile(filepath.Join(legacyRoot, core.RelayStateFile), dbMust(core.SerdeJSON(&genesisSnapshot)), 0o666))
	journalDir := filepath.Join(legacyRoot, core.RelayJournalDir)
	dbNoErr(os.MkdirAll(journalDir, 0o777))
	var jsonl []byte
	pureApplied := genesisSnapshot.Clone()
	for index := range liveEvents {
		event := &liveEvents[index]
		jsonl = append(append(jsonl, dbMust(core.SerdeJSON(event))...), '\n')
		dbNoErr(core.ApplyRelayEvent(&pureApplied, event))
		pureApplied.LatestOrdinal = event.Ordinal
		pureApplied.LatestDigest = event.Digest
	}
	dbNoErr(os.WriteFile(filepath.Join(journalDir, core.RelayActiveSegment), jsonl, 0o666))

	importedDB, importedSnapshot, err := relayDBOpenOrMigrate(legacyRoot, "diff-session")
	dbNoErr(err)
	if importedSnapshot.LatestOrdinal != live.snapshot.LatestOrdinal {
		t.Fatalf("imported ordinal = %d, live %d", importedSnapshot.LatestOrdinal, live.snapshot.LatestOrdinal)
	}
	if importedSnapshot.LatestDigest != live.snapshot.LatestDigest {
		t.Fatalf("imported digest = %s, live %s", importedSnapshot.LatestDigest, live.snapshot.LatestDigest)
	}
	importedEvents := dbMust(importedDB.eventsAfter(0, core.RelayEventGenesisDigest, 0, core.RelayEventGenesisDigest))
	if len(importedEvents) != len(liveEvents) {
		t.Fatalf("imported %d events, live %d", len(importedEvents), len(liveEvents))
	}
	for index := range liveEvents {
		liveEvent, importedEvent := liveEvents[index], importedEvents[index]
		if liveEvent.Ordinal != importedEvent.Ordinal || liveEvent.Format != importedEvent.Format ||
			liveEvent.PreviousDigest != importedEvent.PreviousDigest || liveEvent.Digest != importedEvent.Digest {
			t.Fatalf("event %d differs: live %+v, imported %+v", index, liveEvent, importedEvent)
		}
	}

	// Reopen both roots as DurableRelay and compare full operational state digests.
	dbClose(importedDB)
	midOrdinal := liveEvents[len(liveEvents)/2].Ordinal
	acknowledgeRelay(live, "ack-live", midOrdinal)
	dbNoErr(live.flushForCleanShutdown())
	expectedLiveSnapshot := live.snapshot.Clone()
	live.Shutdown()

	reopenedImported := dbMust(openRelay(t, legacyRoot, "diff-session", "1.0.0"))
	reopenedImported.setAcpReady(true)
	// Pure genesis replay has no pre-reopen live idle_since_ms timestamp; every
	// event-derived field and digest must match bit-for-bit.
	normalizedLive := liveStateBeforeAck
	normalizedImported := reopenedImported.OperationalState()
	normalizedLive.IdleSinceMs = nil
	normalizedImported.IdleSinceMs = nil
	normalizedLive.InferredIdleSinceMs = nil
	normalizedImported.InferredIdleSinceMs = nil
	normalizedLive.Activity = core.ActivityState{}
	normalizedImported.Activity = core.ActivityState{}
	if !core.ValueEqual(normalizedImported, normalizedLive) {
		t.Fatalf("live SQLite engine and legacy JSONL replay/import must yield identical operational state\n imported %s\n live     %s",
			dbMust(core.SerdeJSON(normalizedImported)), dbMust(core.SerdeJSON(normalizedLive)))
	}
	if got, want := dbMust(core.RelayStateDigest(&normalizedImported)), dbMust(core.RelayStateDigest(&normalizedLive)); got != want {
		t.Fatalf("live SQLite engine and legacy JSONL replay/import must yield identical state digests: %s != %s", got, want)
	}
	acknowledgeRelay(reopenedImported, "ack-imp", midOrdinal)
	dbNoErr(reopenedImported.flushForCleanShutdown())
	reopenedImported.Shutdown()

	reopenedLive := dbMust(openRelay(t, liveRoot, "diff-session", "1.0.0"))
	defer reopenedLive.Shutdown()
	if reopenedLive.snapshot.LatestOrdinal != expectedLiveSnapshot.LatestOrdinal {
		t.Fatalf("reopened ordinal = %d, want %d", reopenedLive.snapshot.LatestOrdinal, expectedLiveSnapshot.LatestOrdinal)
	}
	if reopenedLive.snapshot.LatestDigest != expectedLiveSnapshot.LatestDigest {
		t.Fatalf("reopened digest = %s, want %s", reopenedLive.snapshot.LatestDigest, expectedLiveSnapshot.LatestDigest)
	}
	if reopenedLive.snapshot.AcknowledgedThrough != midOrdinal {
		t.Fatalf("acknowledged = %d, want %d", reopenedLive.snapshot.AcknowledgedThrough, midOrdinal)
	}
	if !relayDBOptionalStringEqual(reopenedLive.snapshot.StoreID, expectedLiveSnapshot.StoreID) {
		t.Fatalf("store id = %v, want %v", reopenedLive.snapshot.StoreID, expectedLiveSnapshot.StoreID)
	}
	reopenedImported = dbMust(openRelay(t, legacyRoot, "diff-session", "1.0.0"))
	defer reopenedImported.Shutdown()
	liveReopenedState := reopenedLive.OperationalState()
	importedReopenedState := reopenedImported.OperationalState()
	liveReopenedState.IdleSinceMs = nil
	importedReopenedState.IdleSinceMs = nil
	liveReopenedState.InferredIdleSinceMs = nil
	importedReopenedState.InferredIdleSinceMs = nil
	liveReopenedState.Activity = core.ActivityState{}
	importedReopenedState.Activity = core.ActivityState{}
	if got, want := dbMust(core.RelayStateDigest(&liveReopenedState)), dbMust(core.RelayStateDigest(&importedReopenedState)); got != want {
		t.Fatalf("reopened state digests differ: %s != %s", got, want)
	}
	if pureApplied.LatestOrdinal != reopenedLive.snapshot.LatestOrdinal {
		t.Fatalf("pure replay ordinal = %d, reopened %d", pureApplied.LatestOrdinal, reopenedLive.snapshot.LatestOrdinal)
	}
	if pureApplied.LatestDigest != reopenedLive.snapshot.LatestDigest {
		t.Fatalf("pure replay digest = %s, reopened %s", pureApplied.LatestDigest, reopenedLive.snapshot.LatestDigest)
	}
}

func TestUnreadableOutboxAttachReportsARecoveryCursor(t *testing.T) {
	for _, corruption := range []string{"json", "metadata", "gap", "link", "link_and_self", "v2_previous_digest", "latest", "missing_frontier"} {
		root := t.TempDir()
		relay := dbMust(openRelay(t, root, "corrupt-test", "test"))
		for index := 1; index <= 4; index++ {
			dbMust(relay.RecordObservation(core.RelayObservationWarning{Message: fmt.Sprintf("event %d", index)}))
		}
		events := dbMust(relay.db.recentOutboxEvents(4))
		switch corruption {
		case "json":
			dbExec(relay.db.conn, "UPDATE outbox_events SET payload = x'ff' WHERE ordinal = 2")
		case "link":
			event := events[1]
			event.Format = core.RelayEventFormatV1
			event.PreviousDigest = core.RelayEventGenesisDigest
			event.Digest = dbMust(core.RelayEventDigest(&event))
			dbExec(relay.db.conn, "UPDATE outbox_events SET digest = ?1, payload = ?2 WHERE ordinal = 2", event.Digest, dbMust(core.SerdeJSON(event)))
		case "link_and_self":
			// A v1 row out of place in the chain whose own digest also
			// fails: the self-digest failure must not make it skippable.
			event := events[1]
			event.Format = core.RelayEventFormatV1
			event.PreviousDigest = core.RelayEventGenesisDigest
			dbExec(relay.db.conn, "UPDATE outbox_events SET payload = ?1 WHERE ordinal = 2", dbMust(core.SerdeJSON(event)))
		case "v2_previous_digest":
			// A structural error, not damaged bytes: a v2 event must not
			// carry previous_digest, so its digest cannot even be computed.
			event := events[1]
			event.PreviousDigest = core.RelayEventGenesisDigest
			dbExec(relay.db.conn, "UPDATE outbox_events SET payload = ?1 WHERE ordinal = 2", dbMust(core.SerdeJSON(event)))
		case "metadata":
			dbExec(relay.db.conn, "UPDATE outbox_events SET digest = 'invalid' WHERE ordinal = 2")
		case "gap":
			dbExec(relay.db.conn, "DELETE FROM outbox_events WHERE ordinal = 2")
		case "missing_frontier":
			dbExec(relay.db.conn, "DELETE FROM outbox_events WHERE ordinal = 4")
		default:
			dbExec(relay.db.conn, "UPDATE outbox_events SET payload = x'ff' WHERE ordinal = 4")
		}
		request := core.RelayRequestEnvelope{
			RequestID:       "attach",
			ProtocolVersion: core.RelayProtocolVersion,
			Request: core.RelayRequestAttach{
				AfterOrdinal: 0,
				AfterDigest:  core.RelayEventGenesisDigest,
			},
		}
		expected := events[2]
		if corruption == "latest" || corruption == "missing_frontier" {
			expected = events[3]
		}
		response := relay.Handle(request)
		failure, isError := response.Body.(core.RelayResponseBodyError)
		if !isError {
			t.Fatalf("expected corruption: %s", corruption)
		}
		if failure.Error.Code != core.RelayErrorCodeDesynchronized {
			t.Fatalf("%s: code %v", corruption, failure.Error.Code)
		}
		if failure.Error.Retryable {
			t.Fatalf("%s: the refusal is retryable", corruption)
		}
		detail, isDetail := failure.Error.Detail.(core.RelayErrorDetailDesynchronized)
		if !isDetail {
			t.Fatalf("%s: wrong detail %#v", corruption, failure.Error.Detail)
		}
		if detail.EarliestAvailable != expected.Ordinal || detail.EarliestDigest != expected.Digest {
			t.Fatalf("%s: recovery cursor %d/%s, want %d/%s", corruption,
				detail.EarliestAvailable, detail.EarliestDigest, expected.Ordinal, expected.Digest)
		}
		// None of these is one self-invalid event, so the daemon must
		// treat the recovery cursor as ordinary desynchronization.
		if detail.UnreadableHistory {
			t.Fatalf("%s: recovery-cursor refusal flags unreadable_history: %#v", corruption, detail)
		}
		var attachErr error
		raw, err := relay.takeRawAttach(&request, nil)
		switch {
		case err != nil:
			attachErr = err
		case raw != nil:
			_, attachErr = raw.finishPayload()
			if attachErr == nil {
				t.Fatalf("%s: the corrupt page was served", corruption)
			}
		default:
			t.Fatalf("%s: expected raw attach", corruption)
		}
		var corrupt *unreadableRelayOutbox
		if !errors.As(attachErr, &corrupt) {
			t.Fatalf("%s: %v is not an unreadable outbox", corruption, attachErr)
		}
		refusal := dbMust(relay.desynchronizedAfterUnreadableOutbox(0, core.RelayEventGenesisDigest, corrupt))
		refusalDetail, isDetail := refusal.Detail.(core.RelayErrorDetailDesynchronized)
		if !isDetail || refusalDetail.EarliestAvailable != expected.Ordinal || refusalDetail.EarliestDigest != expected.Digest {
			t.Fatalf("%s: refusal detail %#v", corruption, refusal.Detail)
		}
		if corruption != "latest" && corruption != "missing_frontier" {
			retry := relay.Handle(core.RelayRequestEnvelope{
				RequestID:       "retry",
				ProtocolVersion: core.RelayProtocolVersion,
				Request: core.RelayRequestAttach{
					AfterOrdinal: expected.Ordinal,
					AfterDigest:  expected.Digest,
				},
			})
			if _, isOk := retry.Body.(core.RelayResponseBodyOk); !isOk {
				t.Fatalf("%s: the retry answered %#v", corruption, retry.Body)
			}
		}
		if _, err := relay.db.recentOutboxEvents(4); err == nil {
			t.Fatalf("%s: the damaged outbox warmed", corruption)
		}
		relay.Shutdown()
		// Startup validates outbox rows without letting a damaged warm-cache
		// row strand an intact committed snapshot: reopen succeeds with an
		// empty hot-event cache and Attach still reports the recovery cursor.
		reopened := dbMust(openRelay(t, root, "corrupt-test", "test"))
		if len(reopened.hotEvents) != 0 {
			t.Fatalf("corrupt outbox rows must never warm turn context: %s", corruption)
		}
		reopenedAttach := reopened.Handle(request)
		failure, isError = reopenedAttach.Body.(core.RelayResponseBodyError)
		var reopenedDetail core.RelayErrorDetailDesynchronized
		if isError {
			reopenedDetail, isDetail = failure.Error.Detail.(core.RelayErrorDetailDesynchronized)
		}
		if !isError || failure.Error.Code != core.RelayErrorCodeDesynchronized || !isDetail ||
			reopenedDetail.EarliestAvailable != expected.Ordinal || reopenedDetail.EarliestDigest != expected.Digest {
			t.Fatalf("reopened attach must still offer recovery cursor: %s: %#v", corruption, reopenedAttach.Body)
		}
		reopened.Shutdown()
	}
}

// A self-invalid event mid-page leaves its readable prefix available and
// names the damaged row in the refusal.
func TestUnreadableOutboxSelfInvalidEventServesPrefixAndNamesDamage(t *testing.T) {
	root := t.TempDir()
	relay := dbMust(DurableRelayOpen(root, "skip-test", "test"))
	defer relay.Shutdown()
	for index := 1; index <= 4; index++ {
		dbMust(relay.RecordObservation(core.RelayObservationWarning{Message: fmt.Sprintf("event %d", index)}))
	}
	events := dbMust(relay.db.recentOutboxEvents(4))

	damaged := events[2]
	payload := dbMust(core.SerdeJSON(&damaged))
	payload = bytes.Replace(payload, []byte(`"event 3"`), []byte(`"corrupted"`), 1)
	var corrupted core.RelayEvent
	dbNoErr(json.Unmarshal(payload, &corrupted))
	if err := core.ValidateRelayEventSelf(&corrupted); err == nil {
		t.Fatal("corrupted event verifies")
	}
	dbExec(relay.db.conn, "UPDATE outbox_events SET payload = ?1 WHERE ordinal = 3", payload)

	attach := func(afterOrdinal uint64, afterDigest string) core.RelayResponseEnvelope {
		return relay.Handle(core.RelayRequestEnvelope{
			RequestID:       "attach",
			ProtocolVersion: core.RelayProtocolVersion,
			Request:         core.RelayRequestAttach{AfterOrdinal: afterOrdinal, AfterDigest: afterDigest},
		})
	}
	attached := func(response core.RelayResponseEnvelope) core.RelayResponsePayloadAttached {
		t.Helper()
		body, isOk := response.Body.(core.RelayResponseBodyOk)
		if !isOk {
			t.Fatalf("attach = %#v, want OK", response.Body)
		}
		payload, isAttached := body.Payload.(core.RelayResponsePayloadAttached)
		if !isAttached {
			t.Fatalf("attach payload = %#v, want Attached", body.Payload)
		}
		return payload
	}

	// The readable prefix before the damage is a normal page ending at
	// the last good event.
	prefix := attached(attach(events[0].Ordinal, events[0].Digest))
	if len(prefix.Events) != 1 || prefix.Events[0].Ordinal != 2 ||
		prefix.ThroughOrdinal != 2 || prefix.ThroughDigest != events[1].Digest {
		t.Fatalf("prefix page events=%d through=%d/%s, want [2] through 2", len(prefix.Events), prefix.ThroughOrdinal, prefix.ThroughDigest)
	}

	// The damaged event first after the cursor: the refusal names it by
	// its ordinal and stored row digest.
	response := attach(events[1].Ordinal, events[1].Digest)
	failure, isError := response.Body.(core.RelayResponseBodyError)
	if !isError || failure.Error.Code != core.RelayErrorCodeDesynchronized || failure.Error.Retryable {
		t.Fatalf("damaged-first attach = %#v, want a non-retryable Desynchronized refusal", response.Body)
	}
	detail, isDetail := failure.Error.Detail.(core.RelayErrorDetailDesynchronized)
	if !isDetail || !detail.UnreadableHistory || detail.EarliestAvailable != 3 ||
		detail.EarliestDigest != damaged.Digest || detail.Latest != 4 {
		t.Fatalf("refusal detail = %#v, want unreadable event 3 at its stored digest", failure.Error.Detail)
	}

	// Attaching after the damaged event with its stored digest works.
	rest := attached(attach(3, damaged.Digest))
	if len(rest.Events) != 1 || rest.Events[0].Ordinal != 4 ||
		rest.ThroughOrdinal != 4 || rest.ThroughDigest != events[3].Digest {
		t.Fatalf("post-damage page events=%d through=%d/%s, want [4] through 4", len(rest.Events), rest.ThroughOrdinal, rest.ThroughDigest)
	}
}

func TestLegacyImportOpensPastDamagedHistoricalSealedSegmentAndAttachRecovers(t *testing.T) {
	root := t.TempDir()
	snapshot := core.NewRelaySnapshot("damaged-sealed")
	var events []core.RelayEvent
	for index := uint64(1); index <= 6; index++ {
		event := core.RelayEvent{
			Ordinal:        index,
			Format:         core.RelayEventFormatV1,
			PreviousDigest: snapshot.LatestDigest,
			RecordedAtMs:   int64(index),
			Observation:    core.RelayObservationWarning{Message: fmt.Sprintf("event-%d", index)},
		}
		event.Digest = dbMust(core.RelayEventDigest(&event))
		dbNoErr(core.ApplyRelayEvent(&snapshot, &event))
		events = append(events, event)
	}
	// Snapshot covers ordinals 1..=5; ordinal 6 is an unpersisted crash tail.
	persisted := core.NewRelaySnapshot("damaged-sealed")
	for index := range events[:5] {
		dbNoErr(core.ApplyRelayEvent(&persisted, &events[index]))
	}
	journal := filepath.Join(root, core.RelayJournalDir)
	dbNoErr(os.MkdirAll(journal, 0o777))
	// Corrupt sealed segment 1..=2 entirely before the snapshot frontier.
	dbNoErr(os.WriteFile(filepath.Join(journal, "segment-00000000000000000001-00000000000000000002.jsonl.gz"), []byte("not a gzip stream"), 0o666))
	// Intact sealed segment 3..=4 before the snapshot frontier.
	var compressed bytes.Buffer
	encoder := gzip.NewWriter(&compressed)
	for index := range events[2:4] {
		dbMust(fmt.Fprintf(encoder, "%s\n", dbMust(core.SerdeJSON(&events[2+index]))))
	}
	dbNoErr(encoder.Close())
	dbNoErr(os.WriteFile(filepath.Join(journal, "segment-00000000000000000003-00000000000000000004.jsonl.gz"), compressed.Bytes(), 0o666))
	// Active segment holds ordinal 5 (boundary) + ordinal 6 (unpersisted crash tail).
	dbNoErr(os.WriteFile(filepath.Join(journal, core.RelayActiveSegment),
		[]byte(fmt.Sprintf("%s\n%s\n", dbMust(core.SerdeJSON(&events[4])), dbMust(core.SerdeJSON(&events[5])))), 0o666))
	dbNoErr(os.WriteFile(filepath.Join(root, core.RelayStateFile), dbMust(core.SerdeJSON(&persisted)), 0o666))

	// Opening must migrate cleanly, replay crash tail 6, and serve operational state.
	relay := dbMust(openRelay(t, root, "damaged-sealed", "1.0.0"))
	defer relay.Shutdown()
	if relay.LatestOrdinal() != 6 {
		t.Fatalf("latest ordinal = %d", relay.LatestOrdinal())
	}
	if relay.LatestDigest() != events[5].Digest {
		t.Fatalf("latest digest = %s", relay.LatestDigest())
	}

	// Attach from genesis reports Desynchronized pointing to the first readable
	// event after the corrupt sealed segment (ordinal 3).
	response := relay.Handle(core.RelayRequestEnvelope{
		RequestID:       "attach-corrupt",
		ProtocolVersion: core.RelayProtocolVersion,
		Request: core.RelayRequestAttach{
			AfterOrdinal: 0,
			AfterDigest:  core.RelayEventGenesisDigest,
		},
	})
	failure, isError := response.Body.(core.RelayResponseBodyError)
	if !isError {
		t.Fatalf("expected Desynchronized, got %#v", response)
	}
	if failure.Error.Code != core.RelayErrorCodeDesynchronized {
		t.Fatalf("code = %v", failure.Error.Code)
	}
	detail, isDetail := failure.Error.Detail.(core.RelayErrorDetailDesynchronized)
	if !isDetail {
		t.Fatalf("expected Desynchronized detail: %#v", failure.Error)
	}
	if detail.EarliestAvailable != 3 || detail.EarliestDigest != events[2].Digest || detail.Latest != 6 {
		t.Fatalf("recovery cursor = %+v", detail)
	}

	// Re-attaching at the recovery cursor delivers events 4, 5, and 6 cleanly.
	recovered := relay.Handle(core.RelayRequestEnvelope{
		RequestID:       "attach-recover",
		ProtocolVersion: core.RelayProtocolVersion,
		Request: core.RelayRequestAttach{
			AfterOrdinal: detail.EarliestAvailable,
			AfterDigest:  detail.EarliestDigest,
		},
	})
	ok, isOk := recovered.Body.(core.RelayResponseBodyOk)
	attached, isAttached := ok.Payload.(core.RelayResponsePayloadAttached)
	if !isOk || !isAttached {
		t.Fatalf("expected recovered Attach payload, got %#v", recovered)
	}
	var ordinals []uint64
	for _, event := range attached.Events {
		ordinals = append(ordinals, event.Ordinal)
	}
	if !slices.Equal(ordinals, []uint64{4, 5, 6}) {
		t.Fatalf("ordinals = %v", ordinals)
	}
}

func TestRelayDBLoadsMailboxPendingWithoutReleasedFinishedKeys(t *testing.T) {
	root := t.TempDir()
	db, snapshot := dbOpen(root)
	snapshot.PendingMailboxEvents = []core.MailboxEvent{mailboxFixtureEvent("legacy-pending", false)}
	dbCommit(db, &snapshot, nil, nil)
	dbExec(db.conn, "UPDATE state_parts SET payload_json = json_remove(payload_json, '$.released_finished_keys') WHERE part = 'mailbox_pending'")
	dbClose(db)
	db, loaded := dbOpen(root)
	defer dbClose(db)
	rtEqual(t, loaded.PendingMailboxEvents, snapshot.PendingMailboxEvents)
	if len(loaded.ReleasedFinishedKeys) != 0 {
		t.Fatalf("unexpected released keys: %v", loaded.ReleasedFinishedKeys)
	}
}

// withoutRelayCommitVerify checks the final commit once after a bulk fill.
func withoutRelayCommitVerify(db *relayDB, fn func()) {
	previous := db.skipVerify
	db.skipVerify = true
	defer func() { db.skipVerify = previous }()
	fn()
	if relayDBVerifyCommits && !previous {
		db.verifyCommittedSnapshot(db.committedSnapshot())
	}
}
