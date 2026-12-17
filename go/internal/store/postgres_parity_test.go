package store_test

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// The importer copies the SQLite store's last revision into PostgreSQL's
// first. Until it replaces the SQLite store, a table, column or key added
// there must be added here too, or the import would lose it.
func TestPostgresSchemaHoldsEverythingTheSQLiteStoreHolds(t *testing.T) {
	sqlite, err := store.OpenSQLiteStoreForTest(filepath.Join(t.TempDir(), "mj.sqlite3"))
	if err != nil {
		t.Fatal(err)
	}
	defer sqlite.Close()
	var old []string
	rows, err := sqlite.Query(`
		WITH tables AS (
			SELECT name FROM main.sqlite_schema WHERE type = 'table' AND name NOT LIKE 'sqlite_%'
				AND sql NOT LIKE 'CREATE VIRTUAL%'
				AND name NOT LIKE 'prompt_history_text_%' AND name NOT LIKE 'history_messages_fts_%'
				AND name NOT IN ('schema_migrations', 'schema_compatibility'))
		SELECT 'column ' || t.name || '.' || c.name || ' ' || c.type
				|| CASE WHEN c."notnull" OR c.pk > 0 THEN ' required' ELSE '' END
			FROM tables t JOIN pragma_table_info(t.name) c
		UNION ALL SELECT 'key ' || t.name || '(' || (SELECT group_concat(name, ',') FROM
				(SELECT name FROM pragma_table_info(t.name) WHERE pk > 0 ORDER BY pk)) || ')' FROM tables t
		UNION ALL SELECT 'reference ' || t.name || ' -> ' || f."table" || ' ' || f.on_delete || ' ' || count(*)
			FROM tables t JOIN pragma_foreign_key_list(t.name) f WHERE f.seq = 0
			GROUP BY t.name, f."table", f.on_delete
		UNION ALL SELECT 'index ' || i.name FROM main.sqlite_schema i
			WHERE i.type = 'index' AND i.sql IS NOT NULL`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			t.Fatal(err)
		}
		old = append(old, line)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if len(old) < 900 {
		t.Fatalf("read only %d facts about the SQLite schema", len(old))
	}

	_, raw := migratedStore(t)
	current := queryStrings(t, raw, `
		WITH tables AS (
			SELECT c.oid, c.relname::text AS name FROM pg_class c
			WHERE c.relkind = 'r' AND c.relnamespace = current_schema()::regnamespace)
		SELECT 'column ' || t.name || '.' || a.attname || ' '
				|| CASE a.atttypid::regtype::text WHEN 'bigint' THEN 'INTEGER' WHEN 'text' THEN 'TEXT'
					WHEN 'bytea' THEN 'BLOB' ELSE a.atttypid::regtype::text END
				|| CASE WHEN a.attnotnull THEN ' required' ELSE '' END
			FROM tables t JOIN pg_attribute a ON a.attrelid = t.oid AND a.attnum > 0
		UNION ALL SELECT 'key ' || t.name || '(' || (
				SELECT string_agg(a.attname, ',' ORDER BY k.place) FROM unnest(c.conkey) WITH ORDINALITY k(attnum, place)
				JOIN pg_attribute a ON a.attrelid = t.oid AND a.attnum = k.attnum) || ')'
			FROM tables t JOIN pg_constraint c ON c.conrelid = t.oid AND c.contype = 'p'
		UNION ALL SELECT 'reference ' || t.name || ' -> ' || r.relname || ' '
				|| CASE c.confdeltype WHEN 'c' THEN 'CASCADE' WHEN 'n' THEN 'SET NULL' ELSE 'NO ACTION' END || ' ' || count(*)
			FROM tables t JOIN pg_constraint c ON c.conrelid = t.oid AND c.contype = 'f' JOIN pg_class r ON r.oid = c.confrelid
			GROUP BY t.name, r.relname, c.confdeltype
		UNION ALL SELECT 'index ' || indexname FROM pg_indexes WHERE schemaname = current_schema()`)
	var missing []string
	for _, line := range old {
		if !slices.Contains(current, line) {
			missing = append(missing, line)
		}
	}
	if len(missing) > 0 {
		t.Errorf("data/postgres lacks %d of the SQLite store's parts:\n%s", len(missing), strings.Join(missing, "\n"))
	}
	t.Logf("%d parts compared", len(old))
}
