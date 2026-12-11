// Port of mj-checkpoint/src/native/opencode.rs.
//
// The source key and private database layout used by OpenCode imports.

package checkpoint

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"unicode/utf8"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"modernc.org/libc"
	sqlite3 "modernc.org/sqlite/lib"
)

// OpencodeDatabase is OpenCode's database within a session home (Rust's
// `DATABASE`, which native_scan re-exports as `OPENCODE_DATABASE`).
const OpencodeDatabase = ".data/opencode/opencode.db"

// OpencodeDatabaseKey splits SessionWiki's shared SQLite key into its
// physical file and literal ID; false when path is not such a key.
func OpencodeDatabaseKey(path string) (database string, id string, ok bool) {
	// Rust's `path.to_str()?`.
	if !utf8.ValidString(path) {
		return "", "", false
	}
	database, id, found := strings.Cut(path, "\u001f")
	if !found || database == "" || id == "" {
		return "", "", false
	}
	return database, id, true
}

// sqliteQuerier is a connection or transaction a query can run on.
type sqliteQuerier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// opencodeHasResumableSession: the pinned ACP loader only sees v2 rows. Its
// v1 migration runs in the background and can finish after the first
// session/load.
func opencodeHasResumableSession(conn sqliteQuerier, id string) (bool, error) {
	exists, err := opencodeTableExists(conn, "session_v2")
	if err != nil || !exists {
		return false, err
	}
	var resumable bool
	if err := conn.QueryRowContext(context.Background(),
		"SELECT EXISTS (SELECT 1 FROM session_v2 WHERE id = ?1)", id).Scan(&resumable); err != nil {
		return false, err
	}
	return resumable, nil
}

func opencodeTableExists(conn sqliteQuerier, table string) (bool, error) {
	var exists bool
	err := conn.QueryRowContext(context.Background(),
		"SELECT EXISTS (SELECT 1 FROM sqlite_schema WHERE type='table' AND name = ?1)", table).Scan(&exists)
	return exists, err
}

// opencodeRetainSession strips other sessions and profile data from the
// private copy of a shared store. It preserves the schema and migration
// state so the pinned CLI can open it normally and recognizes which schema
// changes have already run.
func opencodeRetainSession(copy *sql.Conn, id string) error {
	ctx := context.Background()
	if _, err := copy.ExecContext(ctx, "PRAGMA foreign_keys = 0"); err != nil {
		return err
	}
	if err := sqliteEnableTriggers(copy, false); err != nil {
		return err
	}
	tx, err := copy.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	tables, err := sqliteTextColumn(tx, "SELECT name FROM sqlite_schema WHERE type='table' AND name NOT LIKE 'sqlite_%'")
	if err != nil {
		return err
	}
	hasTable := func(table string) bool {
		for _, name := range tables {
			if name == table {
				return true
			}
		}
		return false
	}

	resumable, err := opencodeHasResumableSession(tx, id)
	if err != nil {
		return err
	}
	if !resumable {
		return fmt.Errorf("OpenCode session %s is absent from the v2 store. Open OpenCode and let it finish migrating its session database, then retry.", id)
	}
	for _, table := range []string{"session", "session_v2"} {
		if hasTable(table) {
			if _, err := tx.ExecContext(ctx, fmt.Sprintf("DELETE FROM %s WHERE id IS NOT ?1", table), id); err != nil {
				return err
			}
		}
	}
	referencedIDs := func(column string) ([]string, error) {
		ids := []string{}
		for _, table := range []string{"session", "session_v2"} {
			if !hasTable(table) {
				continue
			}
			var exists bool
			if err := tx.QueryRowContext(ctx,
				"SELECT EXISTS (SELECT 1 FROM pragma_table_info(?1) WHERE name = ?2)", table, column).Scan(&exists); err != nil {
				return nil, err
			}
			if exists {
				values, err := sqliteTextColumn(tx, fmt.Sprintf("SELECT %s FROM %s WHERE %s IS NOT NULL", column, table, column))
				if err != nil {
					return nil, err
				}
				ids = append(ids, values...)
			}
		}
		return ids, nil
	}
	projectIDs, err := referencedIDs("project_id")
	if err != nil {
		return err
	}
	workspaceIDs, err := referencedIDs("workspace_id")
	if err != nil {
		return err
	}
	projects, err := json.Marshal(projectIDs)
	if err != nil {
		return err
	}
	workspaces, err := json.Marshal(workspaceIDs)
	if err != nil {
		return err
	}
	// Data is allowlisted per table. In particular permissions, logins,
	// share secrets and arbitrary key-value records are profile data.
	tablesHaveBlobRefs := hasTable("blob_ref")
	tablesHaveInstructionState := hasTable("instruction_state")
	for _, table := range tables {
		name := strings.ReplaceAll(table, `"`, `""`)
		deleteAll := fmt.Sprintf(`DELETE FROM "%s"`, name)
		var statement string
		var args []any
		switch {
		case table == "session" || table == "session_v2" || table == "migration" || table == "__drizzle_migrations":
			continue
		case table == "message" || table == "part" || table == "todo" || table == "session_message" ||
			table == "session_pending" || table == "session_part" || table == "session_inbox" ||
			table == "blob_ref" || table == "session_context_epoch" || table == "session_input" ||
			table == "instruction_entry" || table == "instruction_state":
			statement, args = deleteAll+" WHERE session_id IS NOT ?1", []any{id}
		case table == "event" || table == "event_sequence":
			statement, args = deleteAll+" WHERE aggregate_id IS NOT ?1", []any{id}
		case table == "blob" && tablesHaveBlobRefs:
			statement, args = deleteAll+" WHERE hash NOT IN (SELECT hash FROM blob_ref WHERE session_id = ?1 AND hash IS NOT NULL)", []any{id}
		case table == "instruction_blob" && tablesHaveInstructionState:
			statement, args = deleteAll+` WHERE hash NOT IN (
                    SELECT value FROM instruction_state, json_each(initial_values) WHERE session_id = ?1 AND value IS NOT NULL
                    UNION
                    SELECT value FROM instruction_state, json_each(current_values) WHERE session_id = ?1 AND value IS NOT NULL
                )`, []any{id}
		case table == "project":
			statement, args = deleteAll+" WHERE id NOT IN (SELECT value FROM json_each(?1) WHERE value IS NOT NULL)", []any{string(projects)}
		case table == "workspace":
			statement, args = deleteAll+" WHERE id NOT IN (SELECT value FROM json_each(?1) WHERE value IS NOT NULL)", []any{string(workspaces)}
		case table == "kv":
			statement = deleteAll + " WHERE key IS NOT 'migration.v1-v2'"
		default:
			statement = deleteAll
		}
		if _, err := tx.ExecContext(ctx, statement, args...); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	// Free pages in a SQLite backup can retain removed records.
	_, err = copy.ExecContext(ctx, "VACUUM")
	return err
}

// sqliteTextColumn is the first column of every row query returns, each a
// TEXT value as rusqlite's `row.get::<_, String>` requires.
func sqliteTextColumn(tx *sql.Tx, query string) ([]string, error) {
	rows, err := tx.QueryContext(context.Background(), query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var values []string
	for rows.Next() {
		var value any
		if err := rows.Scan(&value); err != nil {
			return nil, err
		}
		text, ok := value.(string)
		if !ok {
			return nil, fmt.Errorf("Invalid column type %s at index: 0, name: %s", sqliteValueType(value), sqliteFirstColumnName(rows))
		}
		values = append(values, text)
	}
	return values, rows.Err()
}

func sqliteFirstColumnName(rows *sql.Rows) string {
	columns, err := rows.Columns()
	if err != nil || len(columns) == 0 {
		return ""
	}
	return columns[0]
}

// sqliteEnableTriggers is rusqlite's
// `set_db_config(SQLITE_DBCONFIG_ENABLE_TRIGGER, enabled)` on conn. The
// modernc driver keeps its sqlite3_db_config wrapper to itself, so this reads
// the connection's SQLite handle and thread state out of the driver
// connection and calls sqlite3_db_config directly. It fails, rather than
// leaving triggers on, when the driver's connection no longer has them.
func sqliteEnableTriggers(conn *sql.Conn, enabled bool) error {
	return conn.Raw(func(driverConn any) error {
		value := reflect.ValueOf(driverConn)
		if value.Kind() != reflect.Pointer || value.Elem().Kind() != reflect.Struct {
			return fmt.Errorf("the SQLite driver connection %T has no SQLite handle", driverConn)
		}
		handle := value.Elem().FieldByName("db")
		state := value.Elem().FieldByName("tls")
		if handle.Kind() != reflect.Uintptr || state.Kind() != reflect.Pointer ||
			state.Type() != reflect.TypeFor[*libc.TLS]() {
			return fmt.Errorf("the SQLite driver connection %T has no SQLite handle", driverConn)
		}
		db := uintptr(handle.Uint())
		tls := (*libc.TLS)(state.UnsafePointer())
		var onoff int32
		if enabled {
			onoff = 1
		}
		// sqlite3_db_config's (int onoff, int *pRes) varargs: libc.VaList
		// packs each argument into an 8-byte slot.
		const vaSlot = 8
		varargs := tls.Alloc(2 * vaSlot)
		defer tls.Free(2 * vaSlot)
		if rc := sqlite3.Xsqlite3_db_config(tls, db, sqlite3.SQLITE_DBCONFIG_ENABLE_TRIGGER,
			libc.VaList(varargs, onoff, uintptr(0))); rc != sqlite3.SQLITE_OK {
			return fmt.Errorf("sqlite3_db_config(SQLITE_DBCONFIG_ENABLE_TRIGGER) returned %d", rc)
		}
		return nil
	})
}

// opencodeRelocate: OpenCode's ACP loader requires the saved directory to
// match the cwd in session/load. The session ID selects the row even in
// older shared copies.
func opencodeRelocate(data []byte, id string, targetCwd string) ([]byte, error) {
	if !utf8.ValidString(targetCwd) {
		return nil, errors.New("OpenCode working directory is not UTF-8")
	}
	cwd := targetCwd
	scratch, err := os.MkdirTemp("", ".tmp*")
	if err != nil {
		return nil, err
	}
	defer core.RemoveAllLeftover(scratch, core.LeftoverScratch)
	path := filepath.Join(scratch, "opencode.db")
	if err := os.WriteFile(path, data, 0o666); err != nil {
		return nil, err
	}
	if err := opencodeRelocateFile(path, id, cwd); err != nil {
		return nil, err
	}
	return os.ReadFile(path)
}

// opencodeRelocateFile updates the session row of the database at path in
// place and checkpoints the update into the file; the connection is closed
// before it returns, as Rust drops it before reading the file back.
func opencodeRelocateFile(path, id, cwd string) error {
	ctx := context.Background()
	// Foreign keys are enforced, as Rust's bundled SQLite does.
	db, err := sql.Open("sqlite", core.SQLiteFileURI(path, "_pragma=foreign_keys(1)"))
	if err != nil {
		return err
	}
	defer db.Close()
	copy, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer copy.Close()
	tx, err := copy.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, table := range []string{"session", "session_v2"} {
		exists, err := opencodeTableExists(tx, table)
		if err != nil {
			return err
		}
		if exists {
			if _, err := tx.ExecContext(ctx, fmt.Sprintf(
				"UPDATE %s SET directory = ?1 WHERE id = ?2 AND directory IS NOT ?1", table), cwd, id); err != nil {
				return err
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if _, err := copy.ExecContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
		return err
	}
	if err := copy.Close(); err != nil {
		return err
	}
	return db.Close()
}
