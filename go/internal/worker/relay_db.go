// Port of mj-worker/src/relay/db/mod.rs.
//
// SQLite persistence-image building blocks for the relay writer: an
// exclusive WAL database that holds the relay snapshot as parts and keyed
// rows, and the retained event outbox beside it.

package worker

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	sqlite3 "modernc.org/sqlite/lib"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// relayDB is the relay database a writer owns: the connection with its
// exclusive lock, and the snapshot last committed to it.
type relayDB struct {
	root      string
	conn      *relayDBConnection
	committed *core.RelaySnapshot
	// fault is the failure a test injects into the next commit (Rust's
	// #[cfg(test)] field; a Go struct cannot leave a field out of a build, so
	// only tests set it).
	fault *relayCommitFault
	// faultAfter is how many commits succeed before fault fails one. Only
	// tests set it.
	faultAfter int
	// skipVerify turns off relayDBVerifyCommits for this database. Verifying
	// reloads and compares the whole snapshot, so a test that grows one row to
	// megabytes over dozens of commits pays quadratic time for it. Only tests
	// set it.
	skipVerify bool
}

type relayCommitErrorKind int

const (
	// relayCommitWriteRolledBack: the write failed and was rolled back; the
	// committed snapshot is unchanged.
	relayCommitWriteRolledBack relayCommitErrorKind = iota
	// relayCommitFsyncFatal: a sync failed, so what the database holds is
	// unknown and the relay must stop.
	relayCommitFsyncFatal
)

// relayCommitError is why a commit failed.
type relayCommitError struct {
	kind relayCommitErrorKind
	err  error
}

func (e *relayCommitError) Error() string {
	if e.kind == relayCommitFsyncFatal {
		return fmt.Sprintf("relay sync failed: %v", e.err)
	}
	return fmt.Sprintf("relay write rolled back: %v", e.err)
}

func (e *relayCommitError) Unwrap() error { return e.err }

type relayCommitFault int

const (
	relayCommitFaultWrite relayCommitFault = iota
	relayCommitFaultSync
)

// relayDBVerifyCommits makes every commit reload the database and compare it
// with what was committed, as Rust's test builds do. The tests turn it on.
var relayDBVerifyCommits bool

// relayDBCommitError classifies a failure: a failed fsync of the database or
// its directory is fatal, anything else rolled back.
func relayDBCommitError(err error) *relayCommitError {
	var coded interface{ Code() int }
	if errors.As(err, &coded) {
		switch coded.Code() {
		case sqlite3.SQLITE_IOERR_FSYNC, sqlite3.SQLITE_IOERR_DIR_FSYNC:
			return &relayCommitError{kind: relayCommitFsyncFatal, err: err}
		}
	}
	return &relayCommitError{kind: relayCommitWriteRolledBack, err: err}
}

// close releases the connection and with it the database's exclusive lock,
// as dropping Rust's RelayDb does. It is safe to call more than once.
func (d *relayDB) close() {
	if d != nil && d.conn != nil {
		_ = d.conn.Close()
	}
}

func (d *relayDB) committedSnapshot() *core.RelaySnapshot {
	return d.committed
}

func (d *relayDB) rootMissing() *relayCommitError {
	if info, err := os.Stat(d.root); err != nil || !info.IsDir() {
		return &relayCommitError{kind: relayCommitWriteRolledBack, err: fmt.Errorf("worker root %s is missing", d.root)}
	}
	return nil
}

// commitBatch writes working, the events it follows and the pruning of
// acknowledged events in one transaction, and returns the new frontier. A
// failure leaves the committed snapshot as it was.
func (d *relayDB) commitBatch(working *core.RelaySnapshot, events []core.RelayEvent, pruneAcknowledgedThrough *uint64) (uint64, *relayCommitError) {
	if _, commitErr := d.commitBatchInner(working, events, pruneAcknowledgedThrough); commitErr != nil {
		return 0, commitErr
	}
	committed := working.Clone()
	d.committed = &committed
	return working.LatestOrdinal, nil
}

// commitFrontierEvent commits one event of a working snapshot that differs
// from the committed one only in the frontier. When the diff confirms it, the
// committed snapshot takes the new frontier without copying the rest.
func (d *relayDB) commitFrontierEvent(working *core.RelaySnapshot, event *core.RelayEvent, pruneAcknowledgedThrough *uint64) (uint64, *relayCommitError) {
	diff, commitErr := d.commitBatchInner(working, []core.RelayEvent{*event}, pruneAcknowledgedThrough)
	if commitErr != nil {
		return 0, commitErr
	}
	if diff.frontierOnly {
		// A copy of the committed snapshot that shares everything but the
		// frontier: a reader may still hold the previous one, so it is never
		// edited in place (Rust's Arc::make_mut).
		committed := *d.committed
		committed.LatestOrdinal = working.LatestOrdinal
		committed.LatestDigest = working.LatestDigest
		committed.AcknowledgedThrough = working.AcknowledgedThrough
		committed.AcknowledgedDigest = working.AcknowledgedDigest
		if len(diff.deletedCommands) != 0 {
			committed.HandledCommands = maps.Clone(committed.HandledCommands)
			committed.Dispatches = maps.Clone(committed.Dispatches)
			for _, commandID := range diff.deletedCommands {
				delete(committed.HandledCommands, commandID)
				delete(committed.Dispatches, commandID)
			}
		}
		relayDebugAssert(core.ValueEqual(committed, *working), "the frontier commit differs from the working snapshot")
		d.committed = &committed
	} else {
		committed := working.Clone()
		d.committed = &committed
	}
	return working.LatestOrdinal, nil
}

func (d *relayDB) commitBatchInner(working *core.RelaySnapshot, events []core.RelayEvent, pruneAcknowledgedThrough *uint64) (relaySnapshotDiff, *relayCommitError) {
	if missing := d.rootMissing(); missing != nil {
		return relaySnapshotDiff{}, missing
	}
	fault := d.fault
	if fault != nil && d.faultAfter > 0 {
		d.faultAfter--
		fault = nil
	} else {
		d.fault = nil
	}
	tx, err := d.conn.begin(true)
	if err != nil {
		return relaySnapshotDiff{}, relayDBCommitError(err)
	}
	committedTx := false
	defer func() {
		if !committedTx {
			_ = tx.Rollback()
		}
	}()
	snapshotDiff, err := relayDBPersistSnapshotDiff(tx, d.committed, working)
	if err != nil {
		return relaySnapshotDiff{}, relayDBCommitError(err)
	}
	for index := range events {
		event := &events[index]
		payload, err := core.SerdeJSON(event)
		if err != nil {
			return relaySnapshotDiff{}, relayDBCommitError(err)
		}
		if _, err := tx.Exec("INSERT INTO outbox_events(ordinal,format,previous_digest,digest,recorded_at_ms,command_id,payload) VALUES(?1,?2,?3,?4,?5,?6,?7)",
			event.Ordinal, event.Format, event.PreviousDigest, event.Digest, event.RecordedAtMs, event.CommandID, payload); err != nil {
			return relaySnapshotDiff{}, relayDBCommitError(err)
		}
	}
	if pruneAcknowledgedThrough != nil {
		if _, err := tx.Exec("DELETE FROM outbox_events WHERE ordinal <= ?1", *pruneAcknowledgedThrough); err != nil {
			return relaySnapshotDiff{}, relayDBCommitError(err)
		}
	}
	if fault != nil {
		switch *fault {
		case relayCommitFaultWrite:
			return relaySnapshotDiff{}, &relayCommitError{kind: relayCommitWriteRolledBack, err: errors.New("injected write failure")}
		case relayCommitFaultSync:
			return relaySnapshotDiff{}, &relayCommitError{kind: relayCommitFsyncFatal, err: errors.New("injected sync failure")}
		}
	}
	if missing := d.rootMissing(); missing != nil {
		return relaySnapshotDiff{}, missing
	}
	if err := tx.Commit(); err != nil {
		committedTx = true
		return relaySnapshotDiff{}, relayDBCommitError(err)
	}
	committedTx = true
	if relayDBVerifyCommits && !d.skipVerify {
		d.verifyCommittedSnapshot(working)
	}
	return snapshotDiff, nil
}

// verifyCommittedSnapshot checks that the durable state matches the committed state.
func (d *relayDB) verifyCommittedSnapshot(expected *core.RelaySnapshot) {
	reloaded, err := relayDBLoadSnapshot(d.conn)
	if err != nil {
		panic(fmt.Sprintf("reload committed snapshot: %v", err))
	}
	if !core.ValueEqual(reloaded, *expected) {
		panic("the committed snapshot differs from what was committed")
	}
}

// relayOutboxPage is a run of retained events and the cursor it ends at.
type relayOutboxPage struct {
	events         []core.RelayEvent
	throughOrdinal uint64
	throughDigest  string
}

// relayRawOutboxRow is one stored outbox row: the ordinal and digest the row
// carries and the event's payload.
type relayRawOutboxRow struct {
	ordinal uint64
	digest  string
	payload []byte
}

// relayRawOutboxPage is a run of outbox rows as stored. Decoding and
// validating them is left to the caller, off the writer.
type relayRawOutboxPage struct {
	payloads       []relayRawOutboxRow
	throughOrdinal uint64
	throughDigest  string
}

// unreadableRelayOutbox is an outbox that cannot be served as it stands:
// recoverAfter is the ordinal after which a controller can resume past the
// damage (see recoveryCursorAfter). When unreadableOrdinal is set instead,
// the event there unmarshals and matches its row but fails its own digest
// check: unreadableDigest is the row's stored digest, and a controller can
// resume after that ordinal with it (validateCursor reads the same stored
// digest; v1 successors link to it).
type unreadableRelayOutbox struct {
	recoverAfter      uint64
	unreadableOrdinal uint64
	unreadableDigest  string
	detail            string
}

func (e *unreadableRelayOutbox) Error() string { return e.detail }

// skipsSelfInvalidEvent reports whether the damage is one self-invalid
// event a controller can tombstone and resume after.
func (e *unreadableRelayOutbox) skipsSelfInvalidEvent() bool { return e.unreadableOrdinal != 0 }

// decode parses each row and validates it: its own digest, the ordinal and
// digest the row carries, and the link to the event before it, starting from
// the cursor the page was read after. A row that fails is an
// unreadableRelayOutbox that names where to resume; the page returned with
// it is the readable prefix before the damage, ending at the last good
// event (the attach path serves that prefix when the damage is one
// self-invalid event; other callers see only the error).
func (p relayRawOutboxPage) decode(afterOrdinal uint64, afterDigest string) (relayOutboxPage, error) {
	ordinal := afterOrdinal
	digest := afterDigest
	events := make([]core.RelayEvent, 0, len(p.payloads))
	for _, row := range p.payloads {
		var event core.RelayEvent
		err := json.Unmarshal(row.payload, &event)
		// Every check but the event's own digest runs first, and only a
		// digest mismatch (not an unsupported format or other structural
		// error) sets selfInvalid, so it means the row's bytes are damaged
		// and nothing else is wrong with it.
		selfInvalid := false
		if err == nil {
			if event.Ordinal != row.ordinal || event.Digest != row.digest {
				err = errors.New("outbox row metadata mismatch")
			} else if err = core.ValidateRelayEventLink(ordinal, digest, &event); err == nil {
				if err = core.ValidateRelayEventSelf(&event); err != nil {
					var mismatch *core.RelayEventDigestMismatch
					selfInvalid = errors.As(err, &mismatch)
				}
			}
		}
		if err != nil {
			corrupt := &unreadableRelayOutbox{
				recoverAfter: row.ordinal,
				detail:       fmt.Sprintf("unreadable outbox event: %v", err),
			}
			// Only a row that is in place in the chain and fails nothing
			// but its own digest check (the Rust-written float case) can
			// be tombstoned by ordinal and stored digest; other damage
			// keeps the recovery-cursor refusal.
			if selfInvalid {
				corrupt.unreadableOrdinal = row.ordinal
				corrupt.unreadableDigest = row.digest
			}
			prefix := relayOutboxPage{events: events, throughOrdinal: ordinal, throughDigest: digest}
			return prefix, corrupt
		}
		ordinal = event.Ordinal
		digest = event.Digest
		events = append(events, event)
	}
	return relayOutboxPage{events: events, throughOrdinal: p.throughOrdinal, throughDigest: p.throughDigest}, nil
}

// relayInspectImage is the snapshot and the retained events a read-only
// inspection of the database found.
type relayInspectImage struct {
	snapshot core.RelaySnapshot
	events   []core.RelayEvent
}

// relayDBInspectReadOnly inspects an idle worker without creating SQLite
// sidecars in its root. It answers nil when the database does not stand for
// the worker's state: absent, or still being imported from a legacy source.
// A database with a WAL is read from a private copy, because recovering the
// WAL writes; a clean one is opened immutable, which takes no lock and
// writes nothing.
func relayDBInspectReadOnly(root string, includeEvents bool) (*relayInspectImage, error) {
	path := filepath.Join(root, core.RelayDBFile)
	if _, err := os.Stat(path); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	sourceDigest, err := relayDBInspectionSourceDigest(root)
	if err != nil {
		return nil, err
	}
	wal := filepath.Join(root, core.RelayDBWALFile)
	hasWAL := false
	switch info, err := os.Stat(wal); {
	case err == nil:
		hasWAL = info.Size() > 0
	case errors.Is(err, fs.ErrNotExist):
	default:
		return nil, err
	}
	var conn *relayDBConnection
	if hasWAL {
		temp, err := core.CreateOwnerOnlyTempDir("", "relay-inspect-")
		if err != nil {
			return nil, fmt.Errorf("create inspection directory: %w", err)
		}
		// Removed after the connection closes: deferred calls run last in,
		// first out.
		defer core.RemoveAllLeftover(temp, core.LeftoverScratch)
		copied := filepath.Join(temp, core.RelayDBFile)
		if err := relayDBCopyFile(path, copied); err != nil {
			return nil, fmt.Errorf("copy relay database for inspection: %w", err)
		}
		if err := relayDBCopyFile(wal, filepath.Join(temp, core.RelayDBWALFile)); err != nil {
			return nil, fmt.Errorf("copy relay WAL for inspection: %w", err)
		}
		if runtime.GOOS != "windows" {
			if err := os.Chmod(copied, 0o600); err != nil {
				return nil, fmt.Errorf("make inspection copy writable: %w", err)
			}
		}
		conn, err = relayDBOpenInspection(copied, "mode=rwc")
		if err != nil {
			return nil, err
		}
		if _, err := conn.Exec("PRAGMA locking_mode = EXCLUSIVE; PRAGMA query_only = ON; PRAGMA busy_timeout = 0;"); err != nil {
			conn.Close()
			return nil, err
		}
	} else {
		absolute, err := core.Canonicalize(path)
		if err != nil {
			return nil, fmt.Errorf("resolve relay database path: %w", err)
		}
		conn, err = relayDBOpenInspection(absolute, "mode=ro&immutable=1")
		if err != nil {
			return nil, err
		}
		if _, err := conn.Exec("PRAGMA query_only = ON; PRAGMA busy_timeout = 0;"); err != nil {
			conn.Close()
			return nil, err
		}
	}
	defer conn.Close()
	var userVersion uint32
	if err := conn.QueryRow("PRAGMA user_version").Scan(&userVersion); err != nil {
		if sourceDigest != nil && relayDBIsCorrupt(err) {
			return nil, nil
		}
		return nil, err
	}
	if userVersion > 1 {
		return nil, InspectUnsupportedError{Version: userVersion}
	}
	var schemaVersion uint32
	switch err := conn.QueryRow("SELECT schema_version FROM meta WHERE id=1").Scan(&schemaVersion); {
	case err == nil:
	case errors.Is(err, sql.ErrNoRows):
		if sourceDigest != nil {
			return nil, nil
		}
		return nil, errors.New("relay database is incomplete")
	case sourceDigest != nil && strings.Contains(err.Error(), "no such table: meta"):
		return nil, nil
	default:
		return nil, err
	}
	if schemaVersion > 1 {
		return nil, InspectUnsupportedError{Version: schemaVersion}
	}
	var state string
	var storedDigest *string
	if err := conn.QueryRow("SELECT migration_state, import_source_digest FROM meta WHERE id=1").Scan(&state, &storedDigest); err != nil {
		return nil, err
	}
	if state != "complete" || sourceDigest != nil && !relayDBOptionalStringEqual(sourceDigest, storedDigest) {
		if sourceDigest != nil {
			return nil, nil
		}
		return nil, errors.New("relay database migration is incomplete")
	}
	snapshot, err := relayDBLoadSnapshot(conn)
	if err != nil {
		return nil, err
	}
	var events []core.RelayEvent
	if includeEvents {
		events, err = relayDBReadValidatedOutboxEvents(conn, &snapshot)
		if err != nil {
			return nil, err
		}
	}
	return &relayInspectImage{snapshot: snapshot, events: events}, nil
}

// relayDBReadValidatedOutboxEvents reads every retained event of an inspected
// database and checks it: each one's own digest, the ordinal and digest the
// row carries, the snapshot's frontier, and the link to the event before it.
func relayDBReadValidatedOutboxEvents(conn *relayDBConnection, snapshot *core.RelaySnapshot) ([]core.RelayEvent, error) {
	rows, err := conn.Query("SELECT ordinal, digest, payload FROM outbox_events ORDER BY ordinal")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var events []core.RelayEvent
	for rows.Next() {
		var ordinal uint64
		var digest string
		var payload []byte
		if err := rows.Scan(&ordinal, &digest, &payload); err != nil {
			return nil, err
		}
		var event core.RelayEvent
		if err := json.Unmarshal(payload, &event); err != nil {
			return nil, err
		}
		if err := core.ValidateRelayEventSelf(&event); err != nil {
			return nil, relayWithContext(err, "validate exported outbox event")
		}
		if event.Ordinal != ordinal || event.Digest != digest {
			return nil, fmt.Errorf("outbox event metadata mismatch at ordinal %d", ordinal)
		}
		if event.Ordinal == snapshot.LatestOrdinal && event.Digest != snapshot.LatestDigest {
			return nil, fmt.Errorf("outbox event conflicts with snapshot at ordinal %d", event.Ordinal)
		}
		if count := len(events); count > 0 {
			previous := &events[count-1]
			if err := core.ValidateRelayEvent(previous.Ordinal, previous.Digest, &event); err != nil {
				return nil, relayWithContext(err, "validate exported outbox event chain")
			}
		}
		events = append(events, event)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return events, nil
}

// relayDBOptionalStringEqual is Rust's `==` on two Option<String>.
func relayDBOptionalStringEqual(left, right *string) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return *left == *right
}

// relayDBCopyFile is std::fs::copy: the contents of source in a new
// destination file with the source's permissions.
func relayDBCopyFile(source, destination string) error {
	input, err := os.Open(source)
	if err != nil {
		return err
	}
	defer input.Close() //nolint:errcheck // read-only handle
	info, err := input.Stat()
	if err != nil {
		return err
	}
	output, err := os.OpenFile(destination, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, info.Mode().Perm())
	if err != nil {
		return err
	}
	if _, err := io.Copy(output, input); err != nil {
		output.Close() //nolint:errcheck // already failing; the earlier error is reported
		return err
	}
	return output.Close()
}

// digestAt is the digest of the retained event at ordinal, if there is one.
func (d *relayDB) digestAt(ordinal uint64) (string, bool, error) {
	var digest string
	switch err := d.conn.QueryRow("SELECT digest FROM outbox_events WHERE ordinal = ?1", ordinal).Scan(&digest); {
	case err == nil:
		return digest, true, nil
	case errors.Is(err, sql.ErrNoRows):
		return "", false, nil
	default:
		return "", false, err
	}
}

// recentOutboxEvents is the newest limit retained events, oldest first. Each
// is checked: its own digest, the ordinal and digest its row carries, the
// committed frontier, and the link to the event before it.
func (d *relayDB) recentOutboxEvents(limit int) ([]core.RelayEvent, error) {
	rows, err := d.conn.Query("SELECT ordinal, digest, payload FROM outbox_events ORDER BY ordinal DESC LIMIT ?1", int64(limit))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var stored []relayRawOutboxRow
	for rows.Next() {
		var row relayRawOutboxRow
		if err := rows.Scan(&row.ordinal, &row.digest, &row.payload); err != nil {
			return nil, err
		}
		stored = append(stored, row)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	slices.Reverse(stored)
	events := make([]core.RelayEvent, 0, len(stored))
	for _, row := range stored {
		var event core.RelayEvent
		if err := json.Unmarshal(row.payload, &event); err != nil {
			return nil, err
		}
		if err := core.ValidateRelayEventSelf(&event); err != nil {
			return nil, err
		}
		if event.Ordinal != row.ordinal || event.Digest != row.digest {
			return nil, errors.New("outbox row metadata mismatch")
		}
		if row.ordinal == d.committed.LatestOrdinal && row.digest != d.committed.LatestDigest {
			return nil, errors.New("outbox frontier digest mismatch")
		}
		if count := len(events); count > 0 {
			previous := &events[count-1]
			if err := core.ValidateRelayEvent(previous.Ordinal, previous.Digest, &event); err != nil {
				return nil, err
			}
		}
		events = append(events, event)
	}
	if committed := d.committed; limit > 0 && committed.LatestOrdinal > committed.RetainedThrough() {
		if len(events) == 0 {
			return nil, fmt.Errorf("outbox missing committed frontier %d", committed.LatestOrdinal)
		}
		last := &events[len(events)-1]
		if last.Ordinal != committed.LatestOrdinal || last.Digest != committed.LatestDigest {
			return nil, fmt.Errorf("outbox frontier mismatch: expected %d, got %d", committed.LatestOrdinal, last.Ordinal)
		}
	}
	return events, nil
}

// validateCursor checks that (ordinal, digest) names a position the retained
// history can serve from: between the oldest retained cursor and the latest
// one, and with the digest the history has there.
func (d *relayDB) validateCursor(ordinal uint64, digest string, minRetained uint64, minDigest string, latestOrdinal uint64, latestDigest string) error {
	if ordinal < minRetained || ordinal > latestOrdinal {
		return errors.New("outbox cursor outside retained history")
	}
	var actual string
	switch ordinal {
	case minRetained:
		actual = minDigest
	case latestOrdinal:
		actual = latestDigest
	default:
		if err := d.conn.QueryRow("SELECT digest FROM outbox_events WHERE ordinal=?1", ordinal).Scan(&actual); err != nil {
			return relayWithContext(err, "outbox cursor is not retained")
		}
	}
	if actual != digest {
		return errors.New("outbox cursor digest mismatch")
	}
	return nil
}

// eventsAfter is every retained event after the cursor.
func (d *relayDB) eventsAfter(afterOrdinal uint64, afterDigest string, minRetained uint64, minDigest string) ([]core.RelayEvent, error) {
	page, err := d.readOutboxPageFor(afterOrdinal, afterDigest, minRetained, minDigest, math.MaxInt)
	if err != nil {
		return nil, err
	}
	return page.events, nil
}

// readOutboxPageFor reads the retained events after a cursor, up to the byte
// budget (always at least one), validating each against the one before it.
func (d *relayDB) readOutboxPageFor(afterOrdinal uint64, afterDigest string, minRetained uint64, minDigest string, byteBudget int) (relayOutboxPage, error) {
	raw, err := d.readRawOutboxPageFor(afterOrdinal, afterDigest, minRetained, minDigest, byteBudget)
	if err != nil {
		return relayOutboxPage{}, err
	}
	return raw.decode(afterOrdinal, afterDigest)
}

// readRawOutboxPageFor reads the stored rows of the page after a cursor and
// checks that they run on from it, and reach the frontier or fill the page.
// A page that does not is an unreadableRelayOutbox.
func (d *relayDB) readRawOutboxPageFor(afterOrdinal uint64, afterDigest string, minRetained uint64, minDigest string, byteBudget int) (relayRawOutboxPage, error) {
	snapshot := d.committed
	if err := d.validateCursor(afterOrdinal, afterDigest, minRetained, minDigest, snapshot.LatestOrdinal, snapshot.LatestDigest); err != nil {
		return relayRawOutboxPage{}, err
	}
	rows, err := d.conn.Query("SELECT ordinal, digest, payload FROM outbox_events WHERE ordinal > ?1 AND ordinal <= ?2 ORDER BY ordinal", afterOrdinal, snapshot.LatestOrdinal)
	if err != nil {
		return relayRawOutboxPage{}, err
	}
	defer rows.Close()
	var payloads []relayRawOutboxRow
	bytes := 0
	ordinal := afterOrdinal
	digest := afterDigest
	pageFull := false
	for rows.Next() {
		var row relayRawOutboxRow
		if err := rows.Scan(&row.ordinal, &row.digest, &row.payload); err != nil {
			return relayRawOutboxPage{}, err
		}
		if len(payloads) != 0 && core.SaturatingAddInt64(int64(bytes), int64(len(row.payload)+1)) > int64(byteBudget) {
			pageFull = true
			break
		}
		if ordinal == math.MaxUint64 || ordinal+1 != row.ordinal {
			return relayRawOutboxPage{}, &unreadableRelayOutbox{
				recoverAfter: ordinal + 1,
				detail:       fmt.Sprintf("outbox history missing after %d", ordinal),
			}
		}
		bytes += len(row.payload) + 1
		ordinal = row.ordinal
		digest = row.digest
		payloads = append(payloads, row)
	}
	if err := rows.Err(); err != nil {
		return relayRawOutboxPage{}, err
	}
	if ordinal != snapshot.LatestOrdinal && !pageFull {
		return relayRawOutboxPage{}, &unreadableRelayOutbox{
			recoverAfter: ordinal + 1,
			detail:       fmt.Sprintf("outbox history missing after %d", ordinal),
		}
	}
	if ordinal == snapshot.LatestOrdinal && digest != snapshot.LatestDigest {
		return relayRawOutboxPage{}, &unreadableRelayOutbox{
			recoverAfter: ordinal,
			detail:       "outbox frontier digest mismatch",
		}
	}
	return relayRawOutboxPage{payloads: payloads, throughOrdinal: ordinal, throughDigest: digest}, nil
}

// recoveryCursorAfter is a resync cursor the controller can attach at to
// recover history past an unreadable run of the outbox: the first readable,
// self-valid event strictly after corruptOrdinal, whose row names its own
// ordinal and digest. When nothing readable remains it resumes live at the
// frontier.
func (d *relayDB) recoveryCursorAfter(corruptOrdinal uint64) (uint64, string, error) {
	snapshot := d.committed
	rows, err := d.conn.Query("SELECT ordinal, digest, payload FROM outbox_events WHERE ordinal > ?1 AND ordinal <= ?2 ORDER BY ordinal", corruptOrdinal, snapshot.LatestOrdinal)
	if err != nil {
		return 0, "", err
	}
	defer rows.Close()
	for rows.Next() {
		var row relayRawOutboxRow
		if err := rows.Scan(&row.ordinal, &row.digest, &row.payload); err != nil {
			return 0, "", err
		}
		var event core.RelayEvent
		if json.Unmarshal(row.payload, &event) == nil && event.Ordinal == row.ordinal && event.Digest == row.digest &&
			core.ValidateRelayEventSelf(&event) == nil {
			return row.ordinal, row.digest, nil
		}
	}
	if err := rows.Err(); err != nil {
		return 0, "", err
	}
	return snapshot.LatestOrdinal, snapshot.LatestDigest, nil
}
