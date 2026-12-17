// The store's part of `mj migrate`, which moves a data directory to another
// computer.
//
// The source is stopped and fenced, and its store goes over as one copy
// (store_copy.go), fence included. The destination therefore holds a store
// that no daemon starts on from the moment it is there, while the files it
// names are put in place. One transaction (ApplyStoreMigration) then rewrites
// what names the old computer and removes the fence: it is the moment the
// destination becomes the store.

package store

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"

	"github.com/jackc/pgx/v5"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// WriteConfiguredStoreCopy writes this process's whole store to out.
func WriteConfiguredStoreCopy(ctx context.Context, out io.Writer) error {
	return WriteStoreCopy(ctx, DatabasePath(), out)
}

// WriteStoreCopy writes the whole store at location to out.
func WriteStoreCopy(ctx context.Context, location string, out io.Writer) error {
	database, err := databaseAt(location, false)
	if err != nil {
		return err
	}
	return database.writeCopy(ctx, out)
}

// ConfiguredStoreBytes is how much this process's store takes on its server.
func ConfiguredStoreBytes(ctx context.Context) (int64, error) {
	database, err := databaseAt(DatabasePath(), false)
	if err != nil {
		return 0, err
	}
	return database.bytes(ctx)
}

// ConfiguredStoreIsPrivate is whether this process's store is in Mjolnir's
// own server.
func ConfiguredStoreIsPrivate() (bool, error) {
	database, err := databaseAt(DatabasePath(), false)
	if err != nil {
		return false, err
	}
	return database.private != nil, nil
}

// MigratedStore is what a destination's database holds of a migrated store.
type MigratedStore int

const (
	// MigratedStoreAbsent is none, or a part that is never used.
	MigratedStoreAbsent MigratedStore = iota
	// MigratedStoreWaiting is the whole store, still fenced.
	MigratedStoreWaiting
	// MigratedStoreActive is a store that a daemon starts on.
	MigratedStoreActive
)

// PrepareMigratedStore makes sure that the destination at location has a
// PostgreSQL server with no other store for it. With Mjolnir's own server that
// can take a download, so it comes before the source stops.
func PrepareMigratedStore(ctx context.Context, location string, progress func(l10n.Message)) error {
	database, err := databaseAtReporting(ctx, location, false, progress)
	if err != nil {
		return err
	}
	found, err := database.storedStore(ctx)
	if err != nil || found == nil || found.importing {
		return err
	}
	fence, err := readStoreFenceAt(location)
	if err != nil || fence != nil {
		return err
	}
	// One that this very migration activated is found again by its record.
	presence, err := PresenceIn(dataDirFrom(location))
	if err != nil || presence == PresenceReady {
		return err
	}
	return WrongStore{DataDir: dataDirFrom(location), Found: found.id}
}

// FindMigratedStore is what location holds of the store that was fenced as
// expected. A store with another fence is an error.
func FindMigratedStore(ctx context.Context, location string, expected *StoreFenceRecord) (MigratedStore, error) {
	if exists, err := hasStore(location); err != nil || !exists {
		return MigratedStoreAbsent, err
	}
	database, err := databaseAt(location, false)
	if err != nil {
		return MigratedStoreAbsent, err
	}
	found, err := database.storedStore(ctx)
	if err != nil || found == nil || found.importing {
		return MigratedStoreAbsent, err
	}
	fence, err := readStoreFenceAt(location)
	switch {
	case err != nil:
		return MigratedStoreAbsent, err
	case fence == nil:
		return MigratedStoreActive, nil
	case !fence.MatchesSnapshot(expected):
		return MigratedStoreAbsent, errors.New("the destination store carries a different fence than this migration")
	}
	return MigratedStoreWaiting, nil
}

// LoadMigratedStore fills the database of location with a copy of the store
// that was fenced as expected. The copy arrives whole and fenced, or not at
// all.
func LoadMigratedStore(ctx context.Context, location string, in io.Reader, expected *StoreFenceRecord, progress func(percent int64)) error {
	database, err := databaseAt(location, false)
	if err != nil {
		return err
	}
	leadership, err := database.lead(ctx, nil)
	if err != nil {
		return err
	}
	defer leadership.release()
	copied, err := openCopy(in)
	if err != nil {
		return err
	}
	// What an attempt that failed left may be from another source.
	if _, err := database.pool.ExecContext(ctx,
		"UPDATE mj_metadata SET store_id = $1, owner = $2 WHERE importing", copied.header.StoreID, string(copied.header.Owner)); err != nil && !postgresErrorIs(err, "42P01") {
		return err
	}
	instance, _ := core.InstanceName()
	return database.load(ctx, copied, instance, func(transaction pgx.Tx) error {
		var fence StoreFenceRecord
		var dataDir []byte
		err := transaction.QueryRow(ctx, "SELECT destination, fenced_at, fenced_host, fenced_data_dir FROM store_fence").
			Scan(&fence.Destination, &fence.FencedAt, &fence.FencedHost, &dataDir)
		if err != nil {
			return fmt.Errorf("read the fence of the copied store: %w", err)
		}
		fence.FencedDataDir = blobToPath(dataDir)
		if !fence.MatchesSnapshot(expected) {
			return errors.New("the copied store carries a different fence than this migration")
		}
		return nil
	}, progress)
}

// DiscardMigratedStore forgets the store that an earlier attempt loaded at
// location and never activated. The database holds no store after it.
func DiscardMigratedStore(ctx context.Context, location string, expected *StoreFenceRecord) error {
	found, err := FindMigratedStore(ctx, location, expected)
	if err != nil {
		return err
	}
	switch found {
	case MigratedStoreAbsent:
		return nil
	case MigratedStoreActive:
		return errors.New("the destination store is already active")
	case MigratedStoreWaiting:
	}
	database, err := databaseAt(location, false)
	if err != nil {
		return err
	}
	if err := database.dropStore(ctx); err != nil {
		return fmt.Errorf("remove the store of the earlier migration: %w", err)
	}
	if err := os.Remove(core.DataLayoutAt(dataDirFrom(location)).StoreRecord()); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// dropStore removes everything the store's migrations made. The schema itself
// stays: an administrator may have made it for a role that cannot.
func (d *Database) dropStore(ctx context.Context) error {
	_, err := d.pool.ExecContext(ctx, `DO $$
DECLARE made text;
BEGIN
	FOR made IN SELECT oid::regclass::text FROM pg_class
			WHERE relnamespace = current_schema()::regnamespace AND relkind = 'r' LOOP
		EXECUTE 'DROP TABLE ' || made || ' CASCADE';
	END LOOP;
	FOR made IN SELECT oid::regprocedure::text FROM pg_proc
			WHERE pronamespace = current_schema()::regnamespace LOOP
		EXECUTE 'DROP ROUTINE ' || made || ' CASCADE';
	END LOOP;
END $$`)
	return err
}
