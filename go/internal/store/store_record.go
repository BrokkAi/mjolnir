// What a data directory says about its store.
//
// The records are in PostgreSQL, and the files they name (checkpoints, tool
// details, attachments) are in the data directory. store.json ties the two
// together: it names the store, so a daemon given another database by mistake
// refuses instead of starting with an empty one, and its presence is how a
// program that does not connect knows that there is a store at all.

package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// storeRecord is store.json. It holds no address and no password: those are
// the configuration's.
type storeRecord struct {
	// StoreID is mj_metadata.store_id, and the directory's instance-identity.
	StoreID core.InstanceIdentity `json:"store_id"`
	Schema  string                `json:"schema"`
	// Private is whether the store is in Mjolnir's own server.
	Private bool `json:"private"`
}

// readStoreRecord is the record of a data directory, nil when it has none.
func readStoreRecord(directory string) (*storeRecord, error) {
	path := core.DataLayoutAt(directory).StoreRecord()
	body, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	var record storeRecord
	if err := json.Unmarshal(body, &record); err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	if err := core.ValidateID("store identity", string(record.StoreID)); err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	return &record, nil
}

func writeStoreRecord(directory string, record storeRecord) error {
	path := core.DataLayoutAt(directory).StoreRecord()
	body, err := json.MarshalIndent(record, "", "  ")
	if err == nil {
		err = core.AtomicWrite(path, append(body, '\n'))
	}
	if err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	return nil
}

// Presence is whether a data directory has a store.
type Presence int

const (
	// PresenceNone is a directory no daemon has used.
	PresenceNone Presence = iota
	// PresenceOld is one whose store is still the SQLite file of an earlier
	// release. The next daemon to start converts it.
	PresenceOld
	// PresenceReady is one with a PostgreSQL store.
	PresenceReady
)

// PresenceHere is whether this process's data directory has a store. It
// connects to nothing.
func PresenceHere() (Presence, error) { return PresenceIn(core.CurrentDataLayout().Root()) }

// PresenceIn is PresenceHere for any data directory.
func PresenceIn(directory string) (Presence, error) {
	record, err := readStoreRecord(directory)
	switch {
	case err != nil:
		return PresenceNone, err
	case record != nil:
		return PresenceReady, nil
	}
	switch _, err := os.Stat(core.DataLayoutAt(directory).Database()); {
	case err == nil:
		return PresenceOld, nil
	case errors.Is(err, fs.ErrNotExist):
		return PresenceNone, nil
	default:
		return PresenceNone, err
	}
}

// WrongStore is a database that does not hold the store of this data
// directory. Nothing in it was changed.
type WrongStore struct {
	DataDir string
	// Wanted is the directory's store, and Found the database's. Wanted is
	// empty for a directory whose own records are not in PostgreSQL yet, and
	// Found for a database without a store.
	Wanted, Found core.InstanceIdentity
}

func (e WrongStore) Error() string { return e.Words().English() }

// Words is the refusal for a person, in any language.
func (e WrongStore) Words() l10n.Message {
	switch {
	case e.Found == "":
		return l10n.Msg("The sessions of %s are in another PostgreSQL database: the configured one is empty. "+
			"Set [database] in config.toml, or MJ_DATABASE_URL, back to the database it used before. "+
			"`mj database move` moves them to another one.", e.DataDir)
	case e.Wanted == "":
		return l10n.Msg("The configured PostgreSQL database already holds the sessions of another Mjolnir (%s), "+
			"and %s has sessions of its own. Choose an empty database for it.", string(e.Found), e.DataDir)
	}
	return l10n.Msg("The configured PostgreSQL database holds the sessions of another Mjolnir (%s), not those of %s (%s). "+
		"Set [database] in config.toml, or MJ_DATABASE_URL, back to the database it used before.",
		string(e.Found), e.DataDir, string(e.Wanted))
}

// storedIdentity is the identity of the store in the database and whether it
// still waits for an import, or "" when there is no store.
func (d *Database) storedIdentity(ctx context.Context) (identity core.InstanceIdentity, importing bool, err error) {
	err = d.pool.QueryRowContext(ctx, "SELECT store_id, importing FROM mj_metadata").Scan(&identity, &importing)
	switch {
	case postgresErrorIs(err, "42P01"), errors.Is(err, sql.ErrNoRows):
		// Migrate says what is wrong with a store that has no row.
		return "", false, nil
	case err != nil:
		return "", false, fmt.Errorf("read the store's identity: %w", err)
	}
	return identity, importing, nil
}

// refuseOther refuses a database whose store, if any, is not directory's.
func (r *storeRecord) refuseOther(directory string, found core.InstanceIdentity) error {
	if r == nil || r.StoreID == found {
		return nil
	}
	return WrongStore{DataDir: directory, Wanted: r.StoreID, Found: found}
}

// establish makes the database the store of directory: it creates or migrates
// the store there, and checks first that it is this directory's. A directory
// that has none takes over the one it finds, as a replacement computer or
// container does.
//
// progress hears about the conversion of an earlier release's SQLite file,
// which can take minutes; nil refuses a directory that still has one.
func (d *Database) establish(ctx context.Context, directory string, progress func(l10n.Message)) (core.InstanceIdentity, error) {
	instance, _ := core.InstanceName()
	record, err := readStoreRecord(directory)
	if err != nil {
		return "", err
	}
	found, importing, err := d.storedIdentity(ctx)
	if err != nil {
		return "", err
	}
	if record == nil {
		presence, err := PresenceIn(directory)
		if err != nil {
			return "", err
		}
		if presence == PresenceOld {
			return d.establishConverted(ctx, directory, instance, found, importing, progress)
		}
	}
	var identity core.InstanceIdentity
	switch {
	case record == nil && found == "":
		if identity, err = core.EnsureInstanceIdentityAt(instance, directory); err != nil {
			return "", err
		}
	case record == nil && importing && d.private != nil:
		if identity, err = d.reclaim(ctx, directory, instance); err != nil {
			return "", err
		}
	case record == nil:
		identity = found
		if err := core.AdoptInstanceIdentityAt(directory, found); err != nil {
			return "", err
		}
	default:
		if err := record.refuseOther(directory, found); err != nil {
			return "", err
		}
		identity = found
	}
	if err := d.Migrate(ctx, StoreIdentity{StoreID: identity, Instance: instance}); err != nil {
		return "", err
	}
	return identity, d.record(directory, record, identity)
}

// reclaim makes a new store for directory out of one in its private server that
// waits for records that will not come: a copy into it failed, and left it as
// it was created. On another server that can be somebody else's copy.
func (d *Database) reclaim(ctx context.Context, directory, instance string) (core.InstanceIdentity, error) {
	identity, err := core.EnsureInstanceIdentityAt(instance, directory)
	if err != nil {
		return "", err
	}
	result, err := d.pool.ExecContext(ctx, `UPDATE mj_metadata SET store_id = $1, instance_name = $2, importing = false, updated_at = now()
		WHERE importing AND NOT EXISTS (SELECT 1 FROM sessions)`, string(identity), instance)
	if err != nil {
		return "", err
	}
	if changed, err := result.RowsAffected(); err != nil || changed == 0 {
		return "", errors.Join(err, UnfinishedImport{})
	}
	return identity, nil
}

// establishConverted is establish for a directory with a SQLite store.
func (d *Database) establishConverted(ctx context.Context, directory, instance string, found core.InstanceIdentity, importing bool, progress func(l10n.Message)) (core.InstanceIdentity, error) {
	if progress == nil {
		return "", core.StoreSchemaMismatch{Supported: postgresRevision, Reason: core.StoreSchemaMismatchReasonNeedsMigration{}}
	}
	identity, err := core.EnsureInstanceIdentityAt(instance, directory)
	if err != nil {
		return "", err
	}
	if found != "" && found != identity {
		return "", WrongStore{DataDir: directory, Found: found}
	}
	old := core.DataLayoutAt(directory).Database()
	if found == "" || importing {
		if err := d.importSQLite(ctx, old, StoreIdentity{StoreID: identity, Instance: instance, Importing: true}, progress); err != nil {
			return "", fmt.Errorf("convert the store %s to PostgreSQL: %w", old, err)
		}
	} else if same, err := d.importedFrom(ctx, old); err != nil {
		return "", err
	} else if !same {
		// Two computers can use one instance name, which is the identity.
		return "", WrongStore{DataDir: directory, Found: found}
	}
	// The conversion committed, now or before a crash.
	if err := d.Migrate(ctx, StoreIdentity{StoreID: identity, Instance: instance}); err != nil {
		return "", err
	}
	if err := fenceConvertedSQLite(old); err != nil {
		return "", err
	}
	return identity, d.record(directory, nil, identity)
}

// record writes store.json unless it says the same already.
func (d *Database) record(directory string, existing *storeRecord, identity core.InstanceIdentity) error {
	record := storeRecord{StoreID: identity, Schema: d.schema, Private: d.private != nil}
	if existing != nil && *existing == record {
		return nil
	}
	return writeStoreRecord(directory, record)
}
