// Package storetest gives a test its own store on a real PostgreSQL server.
//
// It is a package of its own because the tests of several packages need it
// and a _test.go file cannot be imported.
package storetest

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"os"
	"testing"

	// Registers the "pgx" driver.
	_ "github.com/jackc/pgx/v5/stdlib"

	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// URLVariable names the server tests use. Each test works in a schema of its
// own there and drops it at the end, so tests may run at the same time, also
// from different packages.
const URLVariable = "MJ_TEST_DATABASE_URL"

// Config names a schema nothing uses yet and drops it when the test ends.
// Without a server the test fails: a skipped store test would look like one
// that passed.
func Config(t testing.TB) store.PostgresConfig {
	t.Helper()
	url := os.Getenv(URLVariable)
	if url == "" {
		t.Fatalf("%s is not set. Store tests need a PostgreSQL server: run the tests through "+
			"go/scripts/with-test-postgres.sh, or set the variable to a database whose role may create schemas.", URLVariable)
	}
	var random [8]byte
	if _, err := rand.Read(random[:]); err != nil {
		t.Fatal(err)
	}
	schema := "mj_test_" + hex.EncodeToString(random[:])
	t.Cleanup(func() {
		admin, err := sql.Open("pgx", url)
		if err != nil {
			t.Errorf("drop test schema: %v", err)
			return
		}
		defer admin.Close()
		if _, err := admin.ExecContext(context.Background(), "DROP SCHEMA IF EXISTS "+schema+" CASCADE"); err != nil {
			t.Errorf("drop test schema: %v", err)
		}
	})
	return store.PostgresConfig{URL: url, Schema: schema}
}

// Connect opens the store config names and closes it when the test ends.
func Connect(t testing.TB, config store.PostgresConfig) *store.Database {
	t.Helper()
	database, err := store.OpenDatabase(context.Background(), config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := database.Close(); err != nil {
			t.Errorf("close test store: %v", err)
		}
	})
	return database
}

// Open is a new, migrated store.
func Open(t testing.TB) *store.Database {
	t.Helper()
	database := Connect(t, Config(t))
	if err := database.Migrate(context.Background(), store.StoreIdentity{StoreID: "test-store"}); err != nil {
		t.Fatal(err)
	}
	return database
}

// Refuse makes the store reject a change, the way a failing server would, and
// returns what lifts it. change is the trigger's event, such as "UPDATE OF
// state ON sessions"; when is the condition on OLD and NEW, empty for every
// row.
func Refuse(t testing.TB, db interface {
	Exec(string, ...any) (sql.Result, error)
}, change, when, message string) (allow func()) {
	t.Helper()
	var random [4]byte
	if _, err := rand.Read(random[:]); err != nil {
		t.Fatal(err)
	}
	name := "test_refuse_" + hex.EncodeToString(random[:])
	if when != "" {
		when = " WHEN (" + when + ")"
	}
	if _, err := db.Exec("CREATE FUNCTION " + name + "() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION '" + message + "'; END $$;" +
		"CREATE TRIGGER " + name + " BEFORE " + change + " FOR EACH ROW" + when + " EXECUTE FUNCTION " + name + "()"); err != nil {
		t.Fatal(err)
	}
	return func() {
		t.Helper()
		if _, err := db.Exec("DROP FUNCTION " + name + " CASCADE"); err != nil {
			t.Fatal(err)
		}
	}
}
