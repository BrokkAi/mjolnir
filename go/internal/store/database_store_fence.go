// Port of mj-store/src/database/store_fence.rs.
//
// The store fence: one row that stops every daemon from starting on a store
// that was moved to another machine, and on every copy of it, until
// `mj daemon unfence`.
//
// The fence is read before the schema is verified or migrated
// (openWritable), so a newer build refuses a fenced store without first
// advancing it. Readers stay allowed so an offline copy can be edited.

package store

import (
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// StoreFenceRecord is where and why a store was fenced. The host and data
// directory say where the row was written, so a copy can tell it is not the
// original.
type StoreFenceRecord struct {
	Destination   string  `json:"destination"`
	FencedAt      string  `json:"fenced_at"`
	FencedHost    string  `json:"fenced_host"`
	FencedDataDir string  `json:"fenced_data_dir"`
	Note          *string `json:"note"`
}

// UnmarshalJSON decodes as serde's derive does: every field but the note is
// required.
func (r *StoreFenceRecord) UnmarshalJSON(data []byte) error {
	type plain StoreFenceRecord
	var decoded plain
	if err := core.SerdeDecodeStruct(data, &decoded, false); err != nil {
		return err
	}
	*r = StoreFenceRecord(decoded)
	return nil
}

// MatchesSnapshot matches the source snapshot identity; the optional note is
// informational.
func (r *StoreFenceRecord) MatchesSnapshot(other *StoreFenceRecord) bool {
	return r.Destination == other.Destination && r.FencedAt == other.FencedAt &&
		r.FencedHost == other.FencedHost && core.PathEqual(r.FencedDataDir, other.FencedDataDir)
}

// Refusal is the refusal a daemon or client at currentDataDir on this host
// gets.
func (r *StoreFenceRecord) Refusal(currentDataDir string) core.StoreFenced {
	return core.NewStoreFenced(r.Destination, r.FencedAt, r.FencedHost, r.FencedDataDir, r.Note,
		core.LocalHostName(), currentDataDir)
}

func (r *StoreFenceRecord) validate() error {
	switch {
	case strings.TrimSpace(r.Destination) == "":
		return errors.New("fence destination must not be empty")
	case strings.TrimSpace(r.FencedAt) == "":
		return errors.New("fence time must not be empty")
	case strings.TrimSpace(r.FencedHost) == "":
		return errors.New("fence host must not be empty")
	case r.FencedDataDir == "":
		return errors.New("fence data directory must not be empty")
	}
	return nil
}

// ReadStoreFence is the fence row read through connection (Rust
// read_store_fence), or nil when the store is not fenced.
func ReadStoreFence(connection Queryer) (*StoreFenceRecord, error) {
	return readStoreFence(connection)
}

// readStoreFence is the fence row, or nil when the store is not fenced or
// predates the store_fence table (a store without the table is unfenced).
func readStoreFence(connection Queryer) (*StoreFenceRecord, error) {
	var tableExists bool
	if err := connection.QueryRow("SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = 'store_fence')").
		Scan(&tableExists); err != nil {
		return nil, err
	}
	if !tableExists {
		return nil, nil
	}
	var record StoreFenceRecord
	var dataDir []byte
	err := connection.QueryRow(`SELECT destination, fenced_at, fenced_host, fenced_data_dir, note
             FROM store_fence WHERE singleton = 1`).
		Scan(&record.Destination, &record.FencedAt, &record.FencedHost, &dataDir, &record.Note)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read store fence: %w", err)
	}
	record.FencedDataDir = blobToPath(dataDir)
	return &record, nil
}

// SetStoreFence writes the fence row through connection, replacing an earlier
// one (Rust set_store_fence).
func SetStoreFence(connection Queryer, record *StoreFenceRecord) error {
	return setStoreFence(connection, record)
}

// setStoreFence writes the fence row, replacing an earlier one.
func setStoreFence(connection Queryer, record *StoreFenceRecord) error {
	if err := record.validate(); err != nil {
		return err
	}
	if _, err := connection.Exec(`INSERT INTO store_fence
                 (singleton, destination, fenced_at, fenced_host, fenced_data_dir, note)
             VALUES (1, ?1, ?2, ?3, ?4, ?5)
             ON CONFLICT(singleton) DO UPDATE SET
                 destination = excluded.destination,
                 fenced_at = excluded.fenced_at,
                 fenced_host = excluded.fenced_host,
                 fenced_data_dir = excluded.fenced_data_dir,
                 note = excluded.note`,
		record.Destination, record.FencedAt, record.FencedHost, pathToBlob(record.FencedDataDir), record.Note); err != nil {
		return fmt.Errorf("write store fence: %w", err)
	}
	return nil
}

// clearStoreFence removes the fence row. It reports whether one existed.
func clearStoreFence(connection Queryer) (bool, error) {
	result, err := connection.Exec("DELETE FROM store_fence WHERE singleton = 1")
	if err != nil {
		return false, fmt.Errorf("clear store fence: %w", err)
	}
	removed, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("clear store fence: %w", err)
	}
	return removed > 0, nil
}

// ReadConfiguredStoreFence is the fence of the store at the configured path,
// read without creating, migrating, or writing it. A missing database is
// unfenced.
func ReadConfiguredStoreFence() (*StoreFenceRecord, error) {
	return readStoreFenceAt(DatabasePath())
}

// FenceConfiguredStore fences the configured store: the caller holds the
// controller lock, so no daemon writes it. It opens the store writable
// without the fence check, which migrates it to the revision that has the
// fence table, and returns the fence it wrote and the one it replaced, if
// any.
func FenceConfiguredStore(destination string, note *string) (StoreFenceRecord, *StoreFenceRecord, error) {
	connection, err := openWritableIgnoringFence(DatabasePath())
	if err != nil {
		return StoreFenceRecord{}, nil, err
	}
	defer connection.Close()
	previous, err := readStoreFence(connection)
	if err != nil {
		return StoreFenceRecord{}, nil, err
	}
	record := StoreFenceRecord{
		Destination:   destination,
		FencedAt:      core.FormatChronoRFC3339(time.Now()),
		FencedHost:    core.LocalHostName(),
		FencedDataDir: core.CurrentDataLayout().Root(),
		Note:          note,
	}
	if err := setStoreFence(connection, &record); err != nil {
		return StoreFenceRecord{}, nil, err
	}
	return record, previous, nil
}

// ReadStoreFenceFile is the fence of the store file at path, read without
// creating, migrating, or writing it. A missing database is unfenced.
func ReadStoreFenceFile(path string) (*StoreFenceRecord, error) {
	return readStoreFenceAt(path)
}

// SetStoreFenceFile writes record as the fence of the store file at path.
// The caller holds that store's controller lock, so no daemon writes it.
func SetStoreFenceFile(path string, record *StoreFenceRecord) error {
	connection, err := openWritableIgnoringFence(path)
	if err != nil {
		return err
	}
	defer connection.Close()
	return setStoreFence(connection, record)
}

// ClearStoreFenceFile removes the fence from the store file at path in one
// SQLite commit, only if it is exactly expected, then folds and truncates
// the WAL (best effort). The commit is a migration's activation: once this
// returns nil or the commit returns, the store is unfenced.
func ClearStoreFenceFile(path string, expected *StoreFenceRecord) error {
	connection, err := openWritableIgnoringFence(path)
	if err != nil {
		return err
	}
	defer connection.Close()
	transaction, err := connection.BeginWith(TransactionImmediate)
	if err != nil {
		return err
	}
	defer transaction.Rollback()
	fence, err := readStoreFence(transaction)
	if err != nil {
		return err
	}
	if fence == nil {
		return errors.New("store is not fenced")
	}
	if !fence.MatchesSnapshot(expected) {
		return errors.New("store fence does not match the migration being activated")
	}
	if _, err := clearStoreFence(transaction); err != nil {
		return err
	}
	if err := transaction.Commit(); err != nil {
		return fmt.Errorf("commit store unfence: %w", err)
	}
	// The unfence is durable. Folding the WAL only tidies the file, so a
	// failure must not look like a failed activation.
	var busy int64
	if err := connection.QueryRow("PRAGMA wal_checkpoint(TRUNCATE)").Scan(&busy, new(int64), new(int64)); err != nil {
		slog.Warn("could not truncate store WAL after unfence", "error", err)
	}
	return nil
}

// UnfenceConfiguredStore removes the fence from the configured store. A store
// with no fence is left untouched, not even migrated. It returns the fence
// that was removed.
func UnfenceConfiguredStore() (*StoreFenceRecord, error) {
	fence, err := ReadConfiguredStoreFence()
	if err != nil || fence == nil {
		return nil, err
	}
	connection, err := openWritableIgnoringFence(DatabasePath())
	if err != nil {
		return nil, err
	}
	defer connection.Close()
	previous, err := readStoreFence(connection)
	if err != nil {
		return nil, err
	}
	if _, err := clearStoreFence(connection); err != nil {
		return nil, err
	}
	return previous, nil
}
