package store_test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// storeContents is every row of the store in schema, and where its numbering
// is. What belongs to the database and not to the store is left out.
func storeContents(t *testing.T, schema string) string {
	t.Helper()
	database := rawStore(t, store.PostgresConfig{URL: os.Getenv("MJ_TEST_DATABASE_URL"), Schema: schema})
	var contents strings.Builder
	for _, table := range queryStrings(t, database, `SELECT tablename FROM pg_tables WHERE schemaname = $1::text
		AND tablename NOT IN ('mj_metadata', 'mj_schema_migrations', 'mj_leases', 'mj_change_outbox') ORDER BY 1`, schema) {
		for _, row := range queryStrings(t, database, "SELECT t::text FROM "+table+" t ORDER BY 1") {
			contents.WriteString(table + " " + row + "\n")
		}
	}
	for _, sequence := range queryStrings(t, database,
		"SELECT sequencename || ' ' || coalesce(last_value, 0) FROM pg_sequences WHERE schemaname = $1 ORDER BY 1", schema) {
		contents.WriteString(sequence + "\n")
	}
	for _, object := range queryStrings(t, database, `
		SELECT conrelid::regclass || ' ' || conname || ' ' || pg_get_constraintdef(oid) || convalidated
			FROM pg_constraint WHERE connamespace = to_regnamespace($1::text)
		UNION ALL SELECT replace(indexdef, $1::text || '.', '') FROM pg_indexes WHERE schemaname = $1::text
		UNION ALL SELECT tgrelid::regclass || ' ' || tgname || ' ' || tgenabled::text FROM pg_trigger
			WHERE NOT tgisinternal AND tgrelid IN (SELECT oid FROM pg_class WHERE relnamespace = to_regnamespace($1::text))
		ORDER BY 1`, schema) {
		contents.WriteString(object + "\n")
	}
	return contents.String()
}

func TestAStoreMovesWholeAndLeavesNoSecondOneRunning(t *testing.T) {
	here, there := t.TempDir(), t.TempDir()
	path := core.DataLayoutAt(here).Database()
	seedSQLiteStore(t, path)
	owned, err := convert(t, context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	// More than any buffer on the way, and what COPY gives a meaning.
	source := rawStore(t, store.PostgresConfig{URL: os.Getenv("MJ_TEST_DATABASE_URL"), Schema: store.TestSchema(here)})
	mustExec(t, source, `INSERT INTO prompt_history(session_id,event_ordinal,submitted_at,text,folded_text)
		VALUES('first',9,'x',$1,'')`, strings.Repeat("a\tb\\c\r\n\\.\n\\N🚲", 100_000))
	before := storeContents(t, store.TestSchema(here))

	target := store.MoveTarget{URL: os.Getenv("MJ_TEST_DATABASE_URL"), Schema: store.TestSchema(there)}
	quiet := func(l10n.Message) {}

	// Cut short, it is not a store, and it is in nobody's way.
	ctx, cancel := context.WithCancel(context.Background())
	if _, err := owned.CopyTo(ctx, target, func(words l10n.Message) {
		if strings.Contains(words.English(), "%") {
			cancel()
		}
	}); err == nil {
		t.Fatal("a cancelled copy reported success")
	}
	other := core.DataLayoutAt(there).Database()
	if taken, err := store.TakeStoreAt(context.Background(), other, quiet); err == nil {
		taken.Release()
		t.Fatal("half a copy ran as a store")
	}

	move, err := owned.CopyTo(context.Background(), target, quiet)
	if err != nil {
		t.Fatal(err)
	}
	if after := storeContents(t, store.TestSchema(there)); after != before {
		t.Fatalf("the copy differs from the store:\n%s\nwant:\n%s", after, before)
	}
	// The same database is known for it by whichever address.
	if again, err := owned.CopyTo(context.Background(), store.MoveTarget{URL: target.URL + "&application_name=other", Schema: store.TestSchema(here)}, quiet); err != nil || !again.Already {
		t.Fatalf("moving a store to where it is: %+v, %v", again, err)
	} else {
		again.Release()
	}
	if err := move.Finish(func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	move.Release()
	owned.Release()
	var fenced core.StoreFenced
	if _, err := store.TakeStoreAt(context.Background(), path, quiet); !errors.As(err, &fenced) {
		t.Fatalf("the store that moved away still runs: %v", err)
	}

	// It runs in its new place, and can go back to the old one, where nothing
	// is lost. The place it has been used in since is not overwritten.
	moved, err := store.TakeStoreAt(context.Background(), other, quiet)
	if err != nil {
		t.Fatal(err)
	}
	if moved.Identity() != owned.Identity() {
		t.Fatalf("the moved store is %s, want %s", moved.Identity(), owned.Identity())
	}
	// A move that ended before the configuration named the new place is
	// simply made again.
	for range 2 {
		back, err := moved.CopyTo(context.Background(), store.MoveTarget{URL: target.URL, Schema: store.TestSchema(here)}, quiet)
		if err != nil {
			t.Fatal(err)
		}
		back.Release()
	}
	moved.Release()
	owned, err = store.TakeStoreAt(context.Background(), path, quiet)
	if err != nil {
		t.Fatal(err)
	}
	defer owned.Release()
	var inUse store.CopyInUse
	if _, err := owned.CopyTo(context.Background(), target, quiet); !errors.As(err, &inUse) {
		t.Fatalf("a copy that a daemon has used was overwritten: %v", err)
	}
}

func TestAnAbandonedMigrationLeavesTheDestinationUsable(t *testing.T) {
	ctx := context.Background()
	source, destination := core.DataLayoutAt(t.TempDir()).Database(), core.DataLayoutAt(t.TempDir()).Database()
	seedSQLiteStore(t, source)
	owned, err := convert(t, ctx, source)
	if err != nil {
		t.Fatal(err)
	}
	owned.Release()
	fence := &store.StoreFenceRecord{Destination: "elsewhere", FencedAt: "2026-12-17T00:00:00Z", FencedHost: "here", FencedDataDir: filepath.Dir(source)}
	if err := store.SetStoreFenceFile(source, fence); err != nil {
		t.Fatal(err)
	}
	var copied bytes.Buffer
	if err := store.WriteStoreCopy(ctx, source, &copied); err != nil {
		t.Fatal(err)
	}
	// Twice: what the first attempt left does not stop the second.
	for range 2 {
		if err := store.LoadMigratedStore(ctx, destination, bytes.NewReader(copied.Bytes()), fence, func(int64) {}); err != nil {
			t.Fatal(err)
		}
		if found, err := store.FindMigratedStore(ctx, destination, fence); err != nil || found != store.MigratedStoreWaiting {
			t.Fatalf("after loading: %v, %v", found, err)
		}
		if err := store.DiscardMigratedStore(ctx, destination, fence); err != nil {
			t.Fatal(err)
		}
	}
	fresh, err := store.TakeStoreAt(ctx, destination, nil)
	if err != nil {
		t.Fatalf("the destination does not start after its migration was given up: %v", err)
	}
	fresh.Release()
}
