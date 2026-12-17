package store_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/sqlitedb"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/store/sqliteimport"
)

// seedSQLiteStore makes the store of an earlier release, with the kinds of
// record whose conversion is more than a copy.
func seedSQLiteStore(t *testing.T, path string) {
	t.Helper()
	old, err := sqliteimport.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := old.Exec(query, args...); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
	}
	for _, id := range []string{"first", "second"} {
		exec("INSERT INTO session_contexts(session_id,bundle_id,created_at,workspace_id) VALUES(?,'bundle','2026-08-12T00:00:00Z','default')", id)
		exec(`INSERT INTO sessions(session_id,title,harness_kind,last_profile,target_template_id,state,updated_at)
			VALUES(?,'Zürich 🚲','codex','codex','local','stopped','2026-08-12T01:00:00Z')`, id)
		exec("INSERT INTO materialized_sessions(session_id) VALUES(?)", id)
		exec("INSERT INTO session_notices(command_id,session_id,text,created_at_ms) VALUES(?,?,'same time',5)", "notice-"+id, id)
	}
	exec("INSERT INTO prompt_history(history_id,session_id,event_ordinal,submitted_at,text) VALUES(7,'first',1,'2026-08-12T00:00:00Z','Straße SEARCH')")
	// What a harness printed: a NUL, and bytes that are not UTF-8.
	exec("INSERT INTO history_sessions(session_id,source,harness,tool,title) VALUES('first','mjolnir','codex','codex','t')")
	exec("INSERT INTO history_messages(id,session_id,item_key,sort_pos,role,text) VALUES(40,'first','1',1,'user',CAST(x'6869006a756d70696e6720ff' AS TEXT))")
	// Numbers given out and deleted again are not given out twice.
	exec("INSERT INTO api_events(seq,session_id,recorded_at_ms,body) VALUES(3,'first',1,'{}'),(90,'first',1,'{}')")
	exec("DELETE FROM api_events WHERE seq=90")
	// A row that an old release wrote without checking its owner.
	exec("PRAGMA foreign_keys=OFF")
	exec("INSERT INTO session_notices(command_id,session_id,text,created_at_ms) VALUES('lost','nobody','orphan',1)")
}

func convert(t *testing.T, ctx context.Context, path string) (*store.Owned, error) {
	t.Helper()
	return store.TakeStoreAt(ctx, path, func(l10n.Message) {})
}

func TestASQLiteStoreConvertsWholeOrNotAtAll(t *testing.T) {
	directory := t.TempDir()
	path := core.DataLayoutAt(directory).Database()
	seedSQLiteStore(t, path)

	// Stopped halfway, it has changed nothing that the next try minds.
	ctx, cancel := context.WithCancel(context.Background())
	if owned, err := store.TakeStoreAt(ctx, path, func(words l10n.Message) {
		if strings.Contains(words.English(), "%") {
			cancel()
		}
	}); err == nil {
		owned.Release()
		t.Fatal("a cancelled conversion reported success")
	}
	if _, err := os.Stat(core.DataLayoutAt(directory).StoreRecord()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the stopped conversion left a store record: %v", err)
	}
	if _, err := store.OpenConnection(path); err == nil {
		t.Fatal("a half-converted store opened")
	}

	owned, err := convert(t, context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	owned.Release()
	database, err := store.OpenConnection(path)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	var got bytes.Buffer
	for _, query := range []string{
		"SELECT session_id||' '||title FROM sessions ORDER BY session_id",
		"SELECT command_id FROM session_notices ORDER BY row_seq",
		"SELECT history_id||' '||text||' '||folded_text FROM prompt_history",
		"SELECT id||' '||text FROM history_messages",
		"SELECT words::text FROM history_message_words",
		"INSERT INTO api_events(session_id,recorded_at_ms,body) VALUES('first',2,'{}') RETURNING 'next event '||seq",
		"INSERT INTO prompt_history(session_id,event_ordinal,submitted_at,text,folded_text) VALUES('first',2,'x','y','y') RETURNING 'next prompt '||history_id",
	} {
		rows, err := database.Query(query)
		if err != nil {
			t.Fatalf("%s: %v", query, err)
		}
		for rows.Next() {
			var text string
			if err := rows.Scan(&text); err != nil {
				t.Fatal(err)
			}
			fmt.Fprintln(&got, text)
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
	}
	const want = `first Zürich 🚲
second Zürich 🚲
notice-first
notice-second
7 Straße SEARCH straße search
40 hi�jumping �
'hi':1 'jump':2
next event 91
next prompt 8
`
	if got.String() != want {
		t.Fatalf("converted store:\n%s\nwant:\n%s", got.String(), want)
	}

	// The old file is kept, and an old release refuses it.
	old, err := sqlitedb.OpenReadOnly(path)
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	fence, err := store.ReadStoreFence(old)
	if err != nil || fence == nil {
		t.Fatalf("fence of the converted file = %v, %v", fence, err)
	}
	var sessions int
	if err := old.QueryRow("SELECT count(*) FROM sessions").Scan(&sessions); err != nil || sessions != 2 {
		t.Fatalf("the kept file has %d sessions, %v", sessions, err)
	}
}

// A database is not mistaken for a data directory's own store.
func TestADataDirectoryRefusesAnotherStoresDatabase(t *testing.T) {
	first := filepath.Join(t.TempDir(), "data")
	path := core.DataLayoutAt(first).Database()
	owned, err := convert(t, context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	identity := owned.Identity()

	// A second daemon may wait for the first, but not write beside it.
	_, err = store.TakeStoreAt(context.Background(), path, nil)
	var elsewhere store.StoreLedElsewhere
	if !errors.As(err, &elsewhere) || elsewhere.Holder == "" {
		t.Fatalf("taking a store that is in use: %v", err)
	}
	owned.Release()

	// A replacement machine has no files and takes the store's identity.
	layout := core.DataLayoutAt(first)
	for _, file := range []string{layout.StoreRecord(), layout.InstanceIdentity()} {
		if err := os.Remove(file); err != nil {
			t.Fatal(err)
		}
	}
	owned, err = convert(t, context.Background(), path)
	if err != nil || owned.Identity() != identity {
		t.Fatalf("identity on a new disk = %v, %v; want %s", owned, err, identity)
	}
	owned.Release()

	// Files of one store with the database of another do not start.
	record := core.DataLayoutAt(first).StoreRecord()
	if err := os.WriteFile(record, []byte(`{"store_id":"somebody-else","schema":"mj","private":false}`), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = convert(t, context.Background(), path)
	var wrong store.WrongStore
	if !errors.As(err, &wrong) {
		t.Fatalf("another store's files started: %v", err)
	}
}
