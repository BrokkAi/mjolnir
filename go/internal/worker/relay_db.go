// Port of mj-worker/src/relay/db/mod.rs.
//
// SQLite persistence-image building blocks for the relay writer: an
// exclusive WAL database that holds the relay snapshot as parts and keyed
// rows, and the retained event outbox beside it.

package worker

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"

	sqlite3 "modernc.org/sqlite/lib"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// relayDBApplyOpWithRollback restores just the failed operation, preserving
// earlier operations in a batch.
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

// relayDB is the relay database a writer owns: the connection with its
// exclusive lock, and the snapshot last committed to it.
type relayDB struct {
	root      string
	conn      *relayDBConnection
	committed *core.RelaySnapshot
	// fault is the failure a test injects into the next commit.
	fault *relayCommitFault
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
	if missing := d.rootMissing(); missing != nil {
		return 0, missing
	}
	fault := d.fault
	d.fault = nil
	tx, err := d.conn.begin(true)
	if err != nil {
		return 0, relayDBCommitError(err)
	}
	committedTx := false
	defer func() {
		if !committedTx {
			_ = tx.Rollback()
		}
	}()
	if err := relayDBPersistSnapshotDiff(tx, d.committed, working); err != nil {
		return 0, relayDBCommitError(err)
	}
	for index := range events {
		event := &events[index]
		payload, err := core.SerdeJSON(event)
		if err != nil {
			return 0, relayDBCommitError(err)
		}
		if _, err := tx.Exec("INSERT INTO outbox_events(ordinal,format,previous_digest,digest,recorded_at_ms,command_id,payload) VALUES(?1,?2,?3,?4,?5,?6,?7)",
			event.Ordinal, event.Format, event.PreviousDigest, event.Digest, event.RecordedAtMs, event.CommandID, payload); err != nil {
			return 0, relayDBCommitError(err)
		}
	}
	if pruneAcknowledgedThrough != nil {
		if _, err := tx.Exec("DELETE FROM outbox_events WHERE ordinal <= ?1", *pruneAcknowledgedThrough); err != nil {
			return 0, relayDBCommitError(err)
		}
	}
	if fault != nil {
		switch *fault {
		case relayCommitFaultWrite:
			return 0, &relayCommitError{kind: relayCommitWriteRolledBack, err: errors.New("injected write failure")}
		case relayCommitFaultSync:
			return 0, &relayCommitError{kind: relayCommitFsyncFatal, err: errors.New("injected sync failure")}
		}
	}
	if missing := d.rootMissing(); missing != nil {
		return 0, missing
	}
	if err := tx.Commit(); err != nil {
		committedTx = true
		return 0, relayDBCommitError(err)
	}
	committedTx = true
	if relayDBVerifyCommits {
		reloaded, err := relayDBLoadSnapshot(d.conn)
		if err != nil {
			panic(fmt.Sprintf("reload committed snapshot: %v", err))
		}
		if !core.ValueEqual(reloaded, *working) {
			panic("the committed snapshot differs from what was committed")
		}
	}
	committed := working.Clone()
	d.committed = &committed
	return working.LatestOrdinal, nil
}

// relayOutboxPage is a run of retained events and the cursor it ends at.
type relayOutboxPage struct {
	events         []core.RelayEvent
	throughOrdinal uint64
	throughDigest  string
}

// readOutboxPage reads the retained events after a cursor, up to the byte
// budget (always at least one), validating each against the one before it.
func (d *relayDB) readOutboxPage(afterOrdinal uint64, afterDigest string, byteBudget int) (relayOutboxPage, error) {
	snapshot := d.committed
	if afterOrdinal < snapshot.RecoveryFloorOrdinal || afterOrdinal > snapshot.LatestOrdinal {
		return relayOutboxPage{}, errors.New("outbox cursor outside retained history")
	}
	var actual string
	switch afterOrdinal {
	case snapshot.RecoveryFloorOrdinal:
		actual = snapshot.RecoveryFloorDigest
	case snapshot.AcknowledgedThrough:
		actual = snapshot.AcknowledgedDigest
	case snapshot.LatestOrdinal:
		actual = snapshot.LatestDigest
	default:
		if err := d.conn.QueryRow("SELECT digest FROM outbox_events WHERE ordinal=?1", afterOrdinal).Scan(&actual); err != nil {
			return relayOutboxPage{}, fmt.Errorf("outbox cursor is not retained: %w", err)
		}
	}
	if actual != afterDigest {
		return relayOutboxPage{}, errors.New("outbox cursor digest mismatch")
	}
	rows, err := d.conn.Query("SELECT payload FROM outbox_events WHERE ordinal > ?1 AND ordinal <= ?2 ORDER BY ordinal", afterOrdinal, snapshot.LatestOrdinal)
	if err != nil {
		return relayOutboxPage{}, err
	}
	defer rows.Close()
	var events []core.RelayEvent
	bytes := 0
	ordinal := afterOrdinal
	digest := afterDigest
	pageFull := false
	for rows.Next() {
		var payload []byte
		if err := rows.Scan(&payload); err != nil {
			return relayOutboxPage{}, err
		}
		var event core.RelayEvent
		if err := json.Unmarshal(payload, &event); err != nil {
			return relayOutboxPage{}, err
		}
		if len(events) != 0 && core.SaturatingAddInt64(int64(bytes), int64(len(payload)+1)) > int64(byteBudget) {
			pageFull = true
			break
		}
		if err := core.ValidateRelayEvent(ordinal, digest, &event); err != nil {
			return relayOutboxPage{}, fmt.Errorf("validate outbox event: %w", err)
		}
		bytes += len(payload) + 1
		ordinal = event.Ordinal
		digest = event.Digest
		events = append(events, event)
	}
	if err := rows.Err(); err != nil {
		return relayOutboxPage{}, err
	}
	if ordinal != snapshot.LatestOrdinal && !pageFull {
		return relayOutboxPage{}, fmt.Errorf("outbox history missing after %d", ordinal)
	}
	if ordinal == snapshot.LatestOrdinal && digest != snapshot.LatestDigest {
		return relayOutboxPage{}, errors.New("outbox frontier digest mismatch")
	}
	return relayOutboxPage{events: events, throughOrdinal: ordinal, throughDigest: digest}, nil
}
