// Which database a data directory's store is in.
//
// A store belongs to one data directory: its checkpoints, attachments and
// tool details are files there. The store's functions therefore name a store
// by its location, the data directory's database path, and the registry here
// is the one owner of what that path means. Nothing is read from or written
// to a file of that name.

package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// Where the daemon and its clients find the PostgreSQL server: a connection
// URL, or a file holding one. A test process uses testDatabaseURLEnv alone,
// so a shell that names a real server cannot send tests to it.
const (
	databaseURLEnv     = "MJ_DATABASE_URL"
	databaseURLFileEnv = "MJ_DATABASE_URL_FILE"
	testDatabaseURLEnv = "MJ_TEST_DATABASE_URL"
)

// inTestProcess reports a test binary or a process that tests started and
// told so.
func inTestProcess() bool { return testing.Testing() || core.TestFixturesEnabled() }

// configuredDatabaseURL is the connection this process was given.
func configuredDatabaseURL() (string, error) {
	if inTestProcess() {
		if url := os.Getenv(testDatabaseURLEnv); url != "" {
			return url, nil
		}
		return "", fmt.Errorf("%s is not set; run store tests through go/scripts/with-test-postgres.sh", testDatabaseURLEnv)
	}
	if url := strings.TrimSpace(os.Getenv(databaseURLEnv)); url != "" {
		return url, nil
	}
	if path := os.Getenv(databaseURLFileEnv); path != "" {
		url, err := os.ReadFile(path)
		if err != nil {
			return "", fmt.Errorf("read the PostgreSQL connection named by %s: %w", databaseURLFileEnv, err)
		}
		return strings.TrimSpace(string(url)), nil
	}
	return "", fmt.Errorf("no PostgreSQL connection is configured; set %s or %s", databaseURLEnv, databaseURLFileEnv)
}

// DatabasePath is the location of this process's own store.
func DatabasePath() string {
	return core.CurrentDataLayout().Database()
}

// schemaAt is the PostgreSQL schema of the store at location: the instance's
// for its usual data directory, and one named for the directory otherwise, so
// a process given another MJ_DATA_DIR gets another store.
func schemaAt(key string) string {
	instance, _ := core.InstanceName()
	if key == locationKey(core.DataLayoutAt(core.UsualDataDir()).Database()) {
		return PostgresSchemaFor(instance)
	}
	digest := sha256.Sum256([]byte(key))
	return "mj_dir_" + hex.EncodeToString(digest[:8])
}

// registered is the open store of one location.
type registered struct {
	// opening covers connecting and migrating, so first users of a store
	// wait for one of them and no other store's users wait at all.
	opening  sync.Mutex
	database *Database
	migrated bool
}

// registry is the stores this process has open, by locationKey.
var registry struct {
	sync.Mutex
	byKey map[string]*registered
}

// databaseAt is the open store at location, migrated when migrate is set. The
// registry owns it.
func databaseAt(location string, migrate bool) (*Database, error) {
	key := locationKey(location)
	if inSynctestBubble() {
		// A pool's goroutines belong to the bubble that started them.
		database, err := connectTo(location, key)
		if err != nil {
			return nil, err
		}
		database.private = true
		if migrate {
			if err := database.migrateAt(location); err != nil {
				return nil, errors.Join(err, database.Close())
			}
		}
		return database, nil
	}
	dropAbandonedTestStores()
	registry.Lock()
	entry := registry.byKey[key]
	if entry == nil {
		entry = &registered{}
		if registry.byKey == nil {
			registry.byKey = map[string]*registered{}
		}
		registry.byKey[key] = entry
	}
	registry.Unlock()

	entry.opening.Lock()
	defer entry.opening.Unlock()
	if entry.database == nil {
		database, err := connectTo(location, key)
		if err != nil {
			return nil, err
		}
		entry.database = database
	}
	if migrate && !entry.migrated {
		if err := entry.database.migrateAt(location); err != nil {
			return nil, err
		}
		entry.migrated = true
	}
	return entry.database, nil
}

func connectTo(location, key string) (*Database, error) {
	url, err := configuredDatabaseURL()
	if err != nil {
		return nil, err
	}
	database, err := OpenDatabase(context.Background(), PostgresConfig{URL: url, Schema: schemaAt(key)})
	if err != nil {
		return nil, err
	}
	database.location = location
	return database, nil
}

// migrateAt migrates the store at location under the identity its data
// directory holds.
func (d *Database) migrateAt(location string) error {
	directory := dataDirFrom(location)
	if err := core.EnsureMayControlStore(directory, "open this database for writing"); err != nil {
		return err
	}
	if err := os.MkdirAll(directory, 0o777); err != nil {
		return fmt.Errorf("create Mjolnir data directory %s: %w", directory, err)
	}
	instance, _ := core.InstanceName()
	identity, err := core.EnsureInstanceIdentityAt(instance, directory)
	if err != nil {
		return err
	}
	return d.Migrate(context.Background(), StoreIdentity{StoreID: identity, Instance: instance})
}

// closeIdleConnections lets go of the connections to the store at location
// that nothing is using.
func closeIdleConnections(location string) {
	registry.Lock()
	entry := registry.byKey[locationKey(location)]
	registry.Unlock()
	if entry == nil {
		return
	}
	entry.opening.Lock()
	defer entry.opening.Unlock()
	if entry.database == nil {
		return
	}
	entry.database.pool.SetMaxIdleConns(0)
	entry.database.writers.SetMaxIdleConns(0)
	entry.database.readers.SetMaxIdleConns(0)
	entry.database.readers.SetMaxIdleConns(idleReadersPerStore)
}

// CheckReadCompatibility verifies that this client can read the daemon's
// store without creating or migrating it. Startup must pass this gate before
// handing out a connection, even when an older daemon happens to speak the
// same wire protocol.
func CheckReadCompatibility() error {
	database, err := databaseAt(DatabasePath(), false)
	if err != nil {
		return err
	}
	return database.CheckSchema(context.Background())
}

// OpenConnection is a connection that may write the store at location, which
// is created or migrated as needed.
func OpenConnection(location string) (*Connection, error) {
	return openWritableCheckingFence(location, true)
}

// OpenConnectionReadOnly is a connection that may only read the store at
// location, which must exist.
func OpenConnectionReadOnly(location string) (*Connection, error) {
	reader, err := openReader(location)
	if err != nil {
		return nil, err
	}
	return reader.Connection, nil
}

func openWritable(location string) (*Connection, error) {
	return openWritableCheckingFence(location, true)
}

// openWritableIgnoringFence is openWritable for `mj daemon fence` and
// `unfence`, which write the fence itself and so must open a fenced store.
func openWritableIgnoringFence(location string) (*Connection, error) {
	return openWritableCheckingFence(location, false)
}

func openWritableCheckingFence(location string, refuseFenced bool) (*Connection, error) {
	if refuseFenced {
		// A newer build refuses a fenced store before it migrates it.
		fence, err := readStoreFenceAt(location)
		if err != nil {
			return nil, err
		}
		if fence != nil {
			return nil, fence.Refusal(dataDirFrom(location))
		}
	}
	database, err := databaseAt(location, true)
	if err != nil {
		return nil, err
	}
	connection, err := database.newWriter()
	if err == nil {
		if err = database.checkRevision(context.Background(), connection.pinned); err == nil {
			return connection, nil
		}
		_ = connection.Close()
	} else if database.private {
		_ = database.Close()
	}
	return nil, err
}

// openReader is a connection that can only read the store at location. Each
// time, it makes sure another build has not migrated the store past this one.
func openReader(location string) (*reader, error) {
	// Tests read stores that nothing has created yet.
	database, err := databaseAt(location, inTestProcess())
	if err != nil {
		return nil, err
	}
	opened := database.newReader()
	if err := database.checkRevision(context.Background(), database.readers); err != nil {
		opened.Close()
		return nil, err
	}
	return opened, nil
}

// readStoreFenceAt is the fence recorded in the store at location, read
// without creating, migrating, or writing anything. A missing store is
// unfenced. There is no schema check, so any build can see a fence.
func readStoreFenceAt(location string) (*StoreFenceRecord, error) {
	database, err := databaseAt(location, false)
	if err != nil {
		return nil, err
	}
	opened := database.newReader()
	defer opened.Close()
	fence, err := readStoreFence(opened)
	if postgresErrorIs(err, "42P01") {
		return nil, nil
	}
	return fence, err
}

// inSynctestBubble reports whether the caller runs inside a testing/synctest
// bubble, whose fake clock starts in the year 2000.
func inSynctestBubble() bool {
	return inTestProcess() && time.Now().Year() < 2020
}

// dropAbandonedTestStores drops the stores of test data directories that are
// gone. A test removes its directory; nothing else says the test is over.
func dropAbandonedTestStores() {
	if !inTestProcess() {
		return
	}
	var abandoned []*registered
	registry.Lock()
	for key, entry := range registry.byKey {
		if _, err := os.Stat(filepath.Dir(key)); errors.Is(err, os.ErrNotExist) && entry.opening.TryLock() {
			if entry.migrated {
				delete(registry.byKey, key)
				abandoned = append(abandoned, entry)
			}
			entry.opening.Unlock()
		}
	}
	registry.Unlock()
	for _, entry := range abandoned {
		// A leftover schema in a test database hurts nobody.
		_, _ = entry.database.pool.Exec("DROP SCHEMA IF EXISTS " + entry.database.schema + " CASCADE")
		_ = entry.database.Close()
	}
}

// locationKey is one name for a location however it is spelled. The data
// directory may not exist yet, so its nearest existing ancestor is resolved
// and the missing rest added back; a symlinked temporary directory then has
// the same key before and after the data directory is made.
func locationKey(location string) string {
	absolute, err := filepath.Abs(location)
	if err != nil {
		return location
	}
	directory, missing := filepath.Dir(absolute), []string{filepath.Base(absolute)}
	for {
		if canonical, err := core.Canonicalize(directory); err == nil {
			return filepath.Join(append([]string{canonical}, missing...)...)
		}
		parent := filepath.Dir(directory)
		if parent == directory {
			return absolute
		}
		missing = append([]string{filepath.Base(directory)}, missing...)
		directory = parent
	}
}
