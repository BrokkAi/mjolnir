// Which database a data directory's store is in.
//
// A store belongs to one data directory: its checkpoints, attachments and
// tool details are files there. The store's functions therefore name a store
// by its location, the data directory's database path, and the registry here
// is the one owner of what that path means. Nothing is read from or written
// to a file of that name.

package store

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/pglocal"
)

// Where the daemon and its clients find the PostgreSQL server: a connection
// URL, or a file holding one. A test process uses testDatabaseURLEnv alone,
// so a shell that names a real server cannot send tests to it.
const (
	databaseURLEnv          = "MJ_DATABASE_URL"
	DatabaseURLFileVariable = "MJ_DATABASE_URL_FILE"
	// databaseSchemaEnv goes with either.
	databaseSchemaEnv  = "MJ_DATABASE_SCHEMA"
	testDatabaseURLEnv = "MJ_TEST_DATABASE_URL"
)

// DatabaseVariables are the variables that choose the server, which a daemon
// has to see as the client that starts it does.
var DatabaseVariables = []string{databaseURLEnv, DatabaseURLFileVariable, databaseSchemaEnv}

// hiddenServerAddress is what MJ_DATABASE_URL held before HideServerAddress.
var hiddenServerAddress string

// HideServerAddress takes MJ_DATABASE_URL, which can hold a password, out of
// this process's environment and remembers it. The daemon calls it before
// anything else: the workers, harnesses and tools it starts on this computer
// inherit its environment.
func HideServerAddress() error {
	if address := os.Getenv(databaseURLEnv); address != "" {
		hiddenServerAddress = address
	}
	return os.Unsetenv(databaseURLEnv)
}

// serverAddress is MJ_DATABASE_URL.
func serverAddress() string {
	return strings.TrimSpace(cmp.Or(os.Getenv(databaseURLEnv), hiddenServerAddress))
}

// inTestProcess reports a test binary or a process that tests started and
// told so.
func inTestProcess() bool { return testing.Testing() || core.TestFixturesEnabled() }

// server is the PostgreSQL server a data directory's store is on.
type server struct {
	// url is how to connect to a server that someone else runs, and empty for
	// Mjolnir's private one.
	url string
	// schema is the PostgreSQL schema it was given too, or empty.
	schema string
	// setting names where url was read, for a person.
	setting string
}

// AddressUnknown is a store on a PostgreSQL server that this process was not
// told of: the daemon that made it was given the address in its environment.
type AddressUnknown struct{ DataDir string }

func (e AddressUnknown) Error() string { return e.Words().English() }

// Words is the failure for a person, in any language.
func (e AddressUnknown) Words() l10n.Message {
	return l10n.Msg("The sessions of %s are on a PostgreSQL server whose address is not configured here. "+
		"Set [database] in config.toml, or MJ_DATABASE_URL, to the database it used before.", e.DataDir)
}

// serverFor decides which server the store of a data directory is on: the one
// this process was given, or else the private one.
func serverFor(directory string) (server, error) {
	if inTestProcess() {
		if url := os.Getenv(testDatabaseURLEnv); url != "" {
			return server{url: url, setting: testDatabaseURLEnv}, nil
		}
		return server{}, fmt.Errorf("%s is not set; run store tests through go/scripts/with-test-postgres.sh", testDatabaseURLEnv)
	}
	if url := serverAddress(); url != "" {
		return server{url: url, schema: os.Getenv(databaseSchemaEnv), setting: databaseURLEnv}, nil
	}
	if path := os.Getenv(DatabaseURLFileVariable); path != "" {
		contents, err := os.ReadFile(path)
		if err != nil {
			return server{}, fmt.Errorf("read the PostgreSQL connection named by %s: %w", DatabaseURLFileVariable, err)
		}
		url := strings.TrimSpace(string(contents))
		if url == "" {
			return server{}, fmt.Errorf("the file named by %s is empty: %s", DatabaseURLFileVariable, path)
		}
		return server{url: url, schema: os.Getenv(databaseSchemaEnv), setting: DatabaseURLFileVariable}, nil
	}
	config, err := core.DatabaseConfigLoad(core.ConfigPath())
	if err != nil {
		return server{}, err
	}
	if !config.IsDefault() {
		url, err := config.ConnectionURL(core.ConfigPath())
		return server{url: url, schema: config.Schema, setting: "[database]"}, err
	}
	record, err := readStoreRecord(directory)
	if err != nil {
		return server{}, err
	}
	if record != nil && !record.Private {
		return server{}, AddressUnknown{DataDir: directory}
	}
	return server{}, nil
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
	// A test's home directory is the test's own, and its server is not.
	if !inTestProcess() && key == locationKey(core.DataLayoutAt(core.UsualDataDir()).Database()) {
		return PostgresSchemaFor(instance)
	}
	digest := sha256.Sum256([]byte(key))
	return "mj_dir_" + hex.EncodeToString(digest[:8])
}

// usualSchema is the schema, on a server that someone else runs, of the store
// at location when nobody chose one: the one the store is in, because a data
// directory may have been renamed since, and schemaAt for a new store.
func usualSchema(location string) (string, error) {
	record, err := readStoreRecord(dataDirFrom(location))
	if err != nil {
		return "", err
	}
	if record != nil && !record.Private {
		return record.Schema, nil
	}
	return schemaAt(locationKey(location)), nil
}

// privateSchema is the schema in a private server. The server goes where its
// data directory goes, so the name does not come from where that is.
func privateSchema() string { return PostgresSchemaFor("") }

// TestSchema is the schema of a test's store in the data directory, for the
// programs the test starts.
func TestSchema(directory string) string {
	return schemaAt(locationKey(core.DataLayoutAt(directory).Database()))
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
	return databaseAtReporting(context.Background(), location, migrate, nil)
}

// databaseAtReporting is databaseAt that tells progress, which may be nil,
// what takes long.
func databaseAtReporting(ctx context.Context, location string, migrate bool, progress func(l10n.Message)) (*Database, error) {
	key := locationKey(location)
	if inSynctestBubble() {
		// A pool's goroutines belong to the bubble that started them.
		database, err := connectTo(ctx, location, progress)
		if err != nil {
			return nil, err
		}
		database.single = true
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
		database, err := connectTo(ctx, location, progress)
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

func connectTo(ctx context.Context, location string, progress func(l10n.Message)) (_ *Database, err error) {
	directory := dataDirFrom(location)
	chosen, err := serverFor(directory)
	if err != nil {
		return nil, err
	}
	var private *pglocal.Server
	if chosen.url == "" {
		if err := core.EnsureMayControlStore(directory, "run the private database server"); err != nil {
			return nil, err
		}
		if private, err = pglocal.Open(ctx, directory, progress); err != nil {
			return nil, err
		}
		defer func() {
			if err != nil {
				err = errors.Join(err, private.Close())
			}
		}()
		if chosen.url, err = private.URL(); err != nil {
			return nil, err
		}
		chosen.schema = privateSchema()
	}
	schema := chosen.schema
	if schema == "" {
		if schema, err = usualSchema(location); err != nil {
			return nil, err
		}
	}
	database, err := OpenDatabase(ctx, PostgresConfig{URL: chosen.url, Schema: schema})
	if err != nil {
		return nil, err
	}
	database.location, database.private = location, private
	return database, nil
}

// CloseAll closes every store this process has open, and stops a private
// server that nothing else uses. A process calls it last. With wait, the
// server's files are at rest when it returns.
func CloseAll(wait bool) error {
	registry.Lock()
	entries := registry.byKey
	registry.byKey = nil
	registry.Unlock()
	var failures []error
	for _, entry := range entries {
		entry.opening.Lock()
		if entry.database != nil {
			failures = append(failures, entry.database.close(wait))
			entry.database = nil
		}
		entry.opening.Unlock()
	}
	return errors.Join(failures...)
}

// forget closes the store at location, which database is, so that the next
// use of it connects again.
func forget(location string, database *Database) error {
	registry.Lock()
	entry := registry.byKey[locationKey(location)]
	registry.Unlock()
	if entry != nil {
		entry.opening.Lock()
		defer entry.opening.Unlock()
		if entry.database == database {
			entry.database, entry.migrated = nil, false
		}
	}
	return database.Close()
}

// hasStore reports whether the store at location may exist, so that merely
// looking for one does not create a private server.
func hasStore(location string) (bool, error) {
	if inTestProcess() {
		return true, nil
	}
	directory := dataDirFrom(location)
	chosen, err := serverFor(directory)
	if err != nil || chosen.url != "" {
		return true, err
	}
	return pglocal.Exists(directory)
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
	_, err := d.establish(context.Background(), directory, nil)
	return err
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
//
// A client that does not know the server's address leaves the check to the
// daemon, which has it.
func CheckReadCompatibility() error {
	if !inTestProcess() {
		presence, err := PresenceHere()
		if err != nil {
			return err
		}
		if presence != PresenceReady {
			return core.StoreSchemaMismatch{Supported: postgresRevision, Reason: core.StoreSchemaMismatchReasonNeedsMigration{}}
		}
		if _, err := serverFor(core.CurrentDataLayout().Root()); errors.As(err, new(AddressUnknown)) {
			return nil
		}
	}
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
// `unfence`, which write the fence itself and so must open a fenced store. No
// daemon may be running the store, here or on another computer.
func openWritableIgnoringFence(location string) (*Connection, error) {
	connection, err := openWritableCheckingFence(location, false)
	if err != nil || connection.database.leader != nil {
		return connection, err
	}
	if connection.held, err = connection.database.lead(context.Background(), nil); err != nil {
		return nil, errors.Join(err, connection.Close())
	}
	return connection, nil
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
	} else if database.single {
		_ = database.Close()
	}
	return nil, err
}

// openReader is a connection that can only read the store at location. Each
// time, it makes sure another build has not migrated the store past this one.
func openReader(location string) (*reader, error) {
	if exists, err := hasStore(location); err != nil || !exists {
		return nil, errors.Join(err, fmt.Errorf("open the store of %s to read it: %w", dataDirFrom(location), fs.ErrNotExist))
	}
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
	if exists, err := hasStore(location); err != nil || !exists {
		return nil, err
	}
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
