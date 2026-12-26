// Port of brokk-sessionwiki 0.34.30 src/adapters/opencode.rs.

package nativeparser

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	_ "modernc.org/sqlite"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

const ocV2TokenTag int64 = 3 << 61

// ocV2Token is the change token of a v2 session.
func ocV2Token(created, updated, messageUpdated *int64) int64 {
	// FNV-1a over explicitly encoded optional timestamps keeps the persisted
	// token stable. Changes to either watermark matter even below their max.
	hash := uint64(0xcbf29ce484222325)
	for _, time := range []*int64{created, updated, messageUpdated} {
		present := byte(0)
		var value int64
		if time != nil {
			present = 1
			value = *time
		}
		hash ^= uint64(present)
		hash *= 0x100000001b3
		for i := 0; i < 8; i++ {
			hash ^= uint64(byte(uint64(value) >> (8 * i)))
			hash *= 0x100000001b3
		}
	}
	// Reserve the high bits to distinguish this token from v1 timestamps and
	// from the earlier v2 timestamp-based token.
	return (int64(hash) & ((1 << 61) - 1)) | ocV2TokenTag
}

// OpenCode (sst/opencode) keeps its data under `$XDG_DATA_HOME/opencode`
// (default `~/.local/share/opencode`, the same on macOS - it uses
// xdg-basedir, not the platform data dir). The supported storage layouts are:
//
//   - v1 SQLite (v1.2.0+): `opencode.db` (and `opencode-<channel>.db`) with
//     `session` / `message` / `part` tables. This is the source of truth on
//     any recent install, so when a db is present we index it as a shared
//     Store and ignore the JSON below.
//   - v2 SQLite: `session_v2` / `session_message` in the same databases.
//     Mixed stores retain both generations and preserve the same session IDs.
//   - Legacy JSON: `storage/session|message|part/**.json`, one file each.
//     Still read on pre-1.2.0 installs that never migrated.
type OpenCode struct {
	AdapterDefaults
	// activity is replaced after every inventory, so time queries for that
	// batch need no further database opens. Keeping it on the reader bounds
	// its lifetime.
	mu       sync.Mutex
	activity map[string]ocActivity
}

// ocActivity is one inventory entry's activity time (Option<DateTime<Utc>>).
type ocActivity struct {
	time time.Time
	ok   bool
}

// OpenCodeDefault is `OpenCode::default()`: the database at its stock
// location.
func OpenCodeDefault() *OpenCode { return &OpenCode{} }

func (a *OpenCode) NativeID(key string) (string, bool) {
	id, ok, _ := a.NativeIDDefinitive(key)
	return id, ok
}
func (a *OpenCode) NativeIDDefinitive(key string) (string, bool, bool) {
	if _, id, found := strings.Cut(key, ocKeySep); found {
		return id, id != "", true
	}
	return jsonFileIDDefinitive(key)
}

func (a *OpenCode) Name() string { return "opencode" }

func (a *OpenCode) Root() (string, bool) {
	// The opencode data dir - exists for both the SQLite and JSON layouts, so
	// `scan` presence and deletion reconciliation work either way.
	return ocDataDir()
}

func (a *OpenCode) Discover() Discovered {
	// Legacy JSON only. When a db exists, Store() is non-nil and the indexer
	// never calls this (the JSON files are stale post-migration leftovers).
	dir, ok := ocDataDir()
	if !ok {
		return Discovered{}
	}
	sessions := filepath.Join(dir, "storage", "session")
	if _, err := os.Stat(sessions); err != nil {
		return Discovered{} // no legacy layout - normal
	}
	hadError := false
	var files []string
	// Exactly two levels below the sessions directory: <project>/<file>.
	projects, err := os.ReadDir(sessions)
	if err != nil {
		return Discovered{HadError: true}
	}
	for _, project := range projects {
		if !project.IsDir() {
			continue
		}
		entries, err := os.ReadDir(filepath.Join(sessions, project.Name()))
		if err != nil {
			hadError = true
			continue
		}
		for _, entry := range entries {
			if !entry.Type().IsRegular() {
				continue
			}
			if extension, ok := fileExtensionOf(entry.Name()); ok && extension == "json" {
				files = append(files, filepath.Join(sessions, project.Name(), entry.Name()))
			}
		}
	}
	return Discovered{Files: files, HadError: hadError}
}

func (a *OpenCode) Store() *Store { return a.storeIn(ocDBPaths()) }

func (a *OpenCode) ParseKey(key string) (*Session, error) {
	db, sid, found := strings.Cut(key, ocKeySep)
	if !found {
		return nil, errors.New("malformed opencode key")
	}
	conn, err := ocOpenRO(db)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", db, err)
	}
	defer conn.close()
	// Schema selection and decoding must see the same source snapshot.
	if err := conn.begin(); err != nil {
		return nil, err
	}
	defer conn.rollback()
	inV2, err := ocUsesV2(conn, sid)
	if err != nil {
		return nil, fmt.Errorf("check OpenCode schema in %s: %w", db, err)
	}
	// Only absence permits v1 fallback. An existing v2 record's SQL/JSON
	// errors must remain visible, even when a legacy copy also exists.
	var session *Session
	if inV2 {
		session, err = ocParseV2(a.Name(), conn, sid, key)
	} else {
		session, err = ocParseV1SQL(a.Name(), conn, sid, key)
	}
	if err != nil {
		return nil, err
	}
	if err := conn.commit(); err != nil {
		return nil, err
	}
	return session, nil
}

func (a *OpenCode) ModifiedAt(key string) (time.Time, bool) {
	a.mu.Lock()
	if activity, found := a.activity[key]; found {
		a.mu.Unlock()
		return activity.time, activity.ok
	}
	a.mu.Unlock()
	// A direct key query outside the current inventory reads only metadata.
	// The normal sync/scan path uses the snapshot cached above.
	db, sid, found := strings.Cut(key, ocKeySep)
	if !found {
		return time.Time{}, false
	}
	conn, err := ocOpenRO(db)
	if err != nil {
		return time.Time{}, false
	}
	defer conn.close()
	if err := conn.begin(); err != nil {
		return time.Time{}, false
	}
	defer conn.rollback()
	inV2, err := ocUsesV2(conn, sid)
	if err != nil {
		return time.Time{}, false
	}
	query := "SELECT time_updated, time_created FROM session WHERE id=?1"
	if inV2 {
		query = "SELECT time_updated, time_created FROM session_v2 WHERE id=?1"
	}
	row, err := conn.queryRow(query, sid)
	if err != nil {
		return time.Time{}, false
	}
	updated, err := row.optInt(0)
	if err != nil {
		return time.Time{}, false
	}
	created, err := row.optInt(1)
	if err != nil {
		return time.Time{}, false
	}
	var messageUpdated *int64
	if inV2 {
		messageUpdated, err = ocLatestMessageUpdate(conn, sid)
		if err != nil {
			return time.Time{}, false
		}
	}
	return ocActivityTime(created, updated, messageUpdated)
}

func (a *OpenCode) Parse(path string) (*Session, error) {
	return ocParseJSON(a.Name(), path)
}

// ocActivityTime is an activity time in ms as a date, absent when unknown or
// not positive.
func ocActivityTime(created, updated, messageUpdated *int64) (time.Time, bool) {
	millis := ocActivityMillis(created, updated, messageUpdated)
	if millis == nil || *millis <= 0 {
		return time.Time{}, false
	}
	return ocFromMillis(*millis)
}

// storeIn is the inventory of the given databases.
//
// A partial SQL scan must never authorize deletion reconciliation. Keep row
// errors as well as preparation/query errors, and prefer v2 for duplicate
// native IDs while retaining unmigrated v1-only sessions in a mixed database.
func (a *OpenCode) storeIn(paths []string) *Store {
	var dbs []string
	for _, path := range paths {
		if info, err := os.Stat(path); err == nil && info.Mode().IsRegular() {
			dbs = append(dbs, path)
		}
	}
	if len(dbs) == 0 {
		a.mu.Lock()
		a.activity = nil
		a.mu.Unlock()
		return nil
	}
	activity := map[string]ocActivity{}
	keys := []StoreKey{}
	hadError := false
	for _, db := range dbs {
		if ocInventoryOne(db, activity, &keys) {
			hadError = true
		}
	}
	a.mu.Lock()
	a.activity = activity
	a.mu.Unlock()
	return &Store{Keys: keys, Files: dbs, HadError: hadError}
}

// ocInventoryOne adds one database's sessions to activity and keys and
// reports whether the scan was partial.
func ocInventoryOne(db string, activity map[string]ocActivity, keys *[]StoreKey) (hadError bool) {
	conn, err := ocOpenRO(db)
	if err != nil {
		return true
	}
	defer conn.close()
	// One read transaction per physical database prevents an inventory
	// assembled across different stages of a concurrent schema migration.
	if err := conn.begin(); err != nil {
		return true
	}
	defer conn.rollback()
	if ocIsNextPrerelease(db, conn) {
		return false
	}
	legacy, err := ocReadLegacyPolicy(conn)
	if err != nil {
		hadError = true
		legacy = ocLegacyPolicy{kind: ocLegacyNone}
	}
	seen := map[string]bool{}
	hasSchema := false
	for _, table := range []string{"session_v2", "session"} {
		exists, err := ocTableExists(conn, table)
		if err != nil {
			hadError = true
			continue
		}
		if !exists {
			continue
		}
		hasSchema = true
		inV2 := table == "session_v2"
		var query string
		if inV2 {
			query, err = ocInventorySQL(conn)
			if err != nil {
				hadError = true
				continue
			}
		} else {
			query = "SELECT id, time_updated, time_created, NULL FROM session"
		}
		rows, err := conn.queryRows(query)
		if err != nil {
			hadError = true
			continue
		}
		for {
			row, ok := rows.next()
			if !ok {
				break
			}
			id, time, token, keep, err := ocInventoryRow(row, inV2, legacy, seen)
			if err != nil {
				hadError = true
				continue
			}
			if !keep {
				continue
			}
			key := ocMakeKey(db, id)
			var value ocActivity
			if time != nil && *time > 0 {
				value.time, value.ok = ocFromMillis(*time)
			}
			activity[key] = value
			*keys = append(*keys, StoreKey{Key: key, Token: token})
		}
		if rows.err != nil {
			hadError = true
		}
		rows.close()
	}
	if !hasSchema {
		hadError = true
	}
	if err := conn.commit(); err != nil {
		hadError = true
	}
	return hadError
}

// ocInventoryRow is the inventory query's row closure: the session id, its
// activity time and token, and whether the row is a session to keep.
func ocInventoryRow(row ocRow, inV2 bool, legacy ocLegacyPolicy, seen map[string]bool) (id string, time *int64, token int64, keep bool, err error) {
	id, err = row.text(0)
	if err != nil {
		return "", nil, 0, false, err
	}
	// A v2 row owns its ID even when its timestamps are unreadable.
	if inV2 {
		if seen[id] {
			return id, nil, 0, false, nil
		}
		seen[id] = true
	}
	updated, err := row.optInt(1)
	if err != nil {
		return "", nil, 0, false, err
	}
	created, err := row.optInt(2)
	if err != nil {
		return "", nil, 0, false, err
	}
	messageUpdated, err := row.optInt(3)
	if err != nil {
		return "", nil, 0, false, err
	}
	if !inV2 {
		if !legacy.allows(id) || seen[id] {
			return id, nil, 0, false, nil
		}
		seen[id] = true
	}
	time = ocActivityMillis(created, updated, messageUpdated)
	if inV2 {
		token = ocV2Token(created, updated, messageUpdated)
	} else if time != nil {
		token = *time
	}
	return id, time, token, true, nil
}

// ocLegacyPolicy says which v1 rows are still live. OpenCode migrates in
// descending ID order and advances its cursor in the same transaction as each
// copy. Processed legacy rows remain in the source table, including after a
// user deletes their corresponding v2 sessions.
type ocLegacyPolicy struct {
	kind   ocLegacyKind
	cursor string
}

type ocLegacyKind int

const (
	// ocLegacyAll: every v1 row is live.
	ocLegacyAll ocLegacyKind = iota
	// ocLegacyBefore: rows with an ID before the cursor are live.
	ocLegacyBefore
	// ocLegacyNone: no v1 row is live.
	ocLegacyNone
)

func (p ocLegacyPolicy) allows(id string) bool {
	switch p.kind {
	case ocLegacyAll:
		return true
	case ocLegacyBefore:
		return id < p.cursor
	case ocLegacyNone:
		return false
	}
	panic(fmt.Sprintf("unclassified OpenCode legacy policy %d", p.kind))
}

func ocReadLegacyPolicy(conn *ocDB) (ocLegacyPolicy, error) {
	exists, err := ocTableExists(conn, "kv")
	if err != nil {
		return ocLegacyPolicy{}, err
	}
	if !exists {
		return ocLegacyPolicy{kind: ocLegacyAll}, nil
	}
	row, err := conn.queryOptional("SELECT value FROM kv WHERE key='migration.v1-v2'")
	if err != nil {
		return ocLegacyPolicy{}, err
	}
	if row == nil {
		return ocLegacyPolicy{kind: ocLegacyAll}, nil
	}
	value, err := row.text(0)
	if err != nil {
		return ocLegacyPolicy{}, err
	}
	state, ok := jsParse(value)
	if !ok {
		return ocLegacyPolicy{}, fmt.Errorf("read OpenCode migration state: %w", core.SerdeJSONValueError([]byte(value)))
	}
	hasV2, err := ocTableExists(conn, "session_v2")
	if err != nil {
		return ocLegacyPolicy{}, err
	}
	if !hasV2 {
		return ocLegacyPolicy{}, errors.New("OpenCode migration state without session_v2")
	}
	phase, _ := jsStr(jsIndex(state, "phase"))
	switch phase {
	case "completed":
		return ocLegacyPolicy{kind: ocLegacyNone}, nil
	case "sessions":
		cursor, present := jsGet(state, "cursor")
		if !present {
			return ocLegacyPolicy{kind: ocLegacyAll}, nil
		}
		if text, ok := cursor.(string); ok {
			return ocLegacyPolicy{kind: ocLegacyBefore, cursor: text}, nil
		}
		return ocLegacyPolicy{}, errors.New("invalid OpenCode migration cursor")
	}
	return ocLegacyPolicy{}, errors.New("unknown OpenCode migration phase")
}

func ocUsesV2(conn *ocDB, sid string) (bool, error) {
	inV2, err := ocTableExists(conn, "session_v2")
	if err != nil {
		return false, err
	}
	if inV2 {
		row, err := conn.queryOptional("SELECT 1 FROM session_v2 WHERE id=?1", sid)
		if err != nil {
			return false, fmt.Errorf("check session_v2: %w", err)
		}
		inV2 = row != nil
	}
	if !inV2 {
		policy, err := ocReadLegacyPolicy(conn)
		if err != nil {
			return false, err
		}
		if !policy.allows(sid) {
			return false, fmt.Errorf("OpenCode session %s is absent from v2 after migration; refusing its stale v1 copy", sid)
		}
	}
	return inV2, nil
}

func ocTableExists(conn *ocDB, table string) (bool, error) {
	row, err := conn.queryOptional("SELECT 1 FROM sqlite_master WHERE type='table' AND name=?1", table)
	if err != nil {
		return false, err
	}
	return row != nil, nil
}

// ocKeySep is the unit separator of a shared-store key: `<db path><US><session
// id>`. It never appears in a path or a uuid.
const ocKeySep = "\x1f"

func ocMakeKey(db, sessionID string) string { return db + ocKeySep + sessionID }

// ocDisplayPath is a human-facing form of a shared-store key for
// `Session.path` (shown in `show`/`brief`/web). The raw key carries a U+001F
// separator that must not leak into output or an LLM briefing; render it as
// `<db>#<id>`.
func ocDisplayPath(key string) string {
	return strings.ReplaceAll(key, ocKeySep, "#")
}

// ocDataDir is `$XDG_DATA_HOME/opencode`, or `~/.local/share/opencode`.
// OpenCode takes a relative XDG_DATA_HOME as it is; a `..` after a link is
// resolved as the system resolves it, because filepath.Join removes it as text.
func ocDataDir() (string, bool) {
	base := core.ResolveParentSteps(os.Getenv("XDG_DATA_HOME"))
	if base == "" {
		home, ok := core.UserHome()
		if !ok {
			return "", false
		}
		base = filepath.Join(home, ".local", "share")
	}
	return filepath.Join(base, "opencode"), true
}

// ocDBPaths are the session databases: `opencode.db` plus any
// `opencode-<channel>.db`, or a single path from `$OPENCODE_DB` (absolute, or
// relative to the data dir).
func ocDBPaths() []string {
	if over, ok := os.LookupEnv("OPENCODE_DB"); ok && over != "" && over != ":memory:" {
		if filepath.IsAbs(over) {
			return []string{over}
		}
		if dir, ok := ocDataDir(); ok {
			return []string{filepath.Join(dir, over)}
		}
		return []string{over}
	}
	dir, ok := ocDataDir()
	if !ok {
		return nil
	}
	out := []string{filepath.Join(dir, "opencode.db")}
	if entries, err := os.ReadDir(dir); err == nil {
		for _, entry := range entries {
			name := entry.Name()
			if utf8.ValidString(name) && strings.HasPrefix(name, "opencode-") && strings.HasSuffix(name, ".db") {
				out = append(out, filepath.Join(dir, name))
			}
		}
	}
	return out
}

// ocIsNextPrerelease is whether db is `opencode-next.db` in the v2 pre-release
// layout. OpenCode 2.1.1 imports it into `opencode.db` during its v1-to-v2
// migration and leaves the file behind, so it is not a v1 channel database.
// The layout test is OpenCode's own (`isNextDatabase`); a v1 database under
// this name is still read.
func ocIsNextPrerelease(db string, conn *ocDB) bool {
	has := func(table string) bool {
		row, err := conn.queryOptional("SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = ?1", table)
		return err == nil && row != nil
	}
	return filepath.Base(db) == "opencode-next.db" && has("project") && has("session") && has("session_message")
}

// ocDB is one read-only connection to another tool's database. The
// connection is pinned, so a BEGIN on it covers every later statement, as a
// rusqlite transaction does.
type ocDB struct {
	db   *sql.DB
	conn *sql.Conn
	open bool
}

func ocOpenOne(uri string) (*ocDB, error) {
	db, err := sql.Open("sqlite", uri)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	conn, err := db.Conn(context.Background())
	if err != nil {
		db.Close()
		return nil, err
	}
	return &ocDB{db: db, conn: conn}, nil
}

// ocOpenRO opens another tool's database strictly read-only - never creating,
// writing, checkpointing, or recovering it. A plain read-only handle can fail
// on a WAL db when the shared-memory file is missing/locked; the fallback
// retries with an `immutable=1` URI, which tells SQLite to assume the file
// cannot change and skip all locking and shared-memory, so it still cannot
// write. (Trade-off: changes a running OpenCode makes mid-read may be missed -
// fine for indexing.)
func ocOpenRO(db string) (*ocDB, error) {
	conn, err := ocOpenOne(core.SQLiteFileURI(db, "mode=ro"))
	if err != nil {
		conn, err = ocOpenOne(core.SQLiteFileURI(db, "mode=ro&immutable=1"))
	}
	return conn, err
}

func (d *ocDB) close() {
	d.conn.Close()
	d.db.Close()
}

// begin is rusqlite's unchecked_transaction: a deferred transaction.
func (d *ocDB) begin() error {
	if _, err := d.conn.ExecContext(context.Background(), "BEGIN"); err != nil {
		return err
	}
	d.open = true
	return nil
}

func (d *ocDB) commit() error {
	_, err := d.conn.ExecContext(context.Background(), "COMMIT")
	d.open = false
	return err
}

// rollback ends a transaction that is still open; dropping a rusqlite
// transaction does the same.
func (d *ocDB) rollback() {
	if d.open {
		_, _ = d.conn.ExecContext(context.Background(), "ROLLBACK")
		d.open = false
	}
}

// ocRow is one result row, decoded as rusqlite decodes columns.
type ocRow struct {
	names  []string
	values []any
}

// errOpencodeNoRows is rusqlite's QueryReturnedNoRows.
var errOpencodeNoRows = errors.New("Query returned no rows")

func ocSQLiteType(v any) string {
	switch v.(type) {
	case nil:
		return "Null"
	case int64:
		return "Integer"
	case float64:
		return "Real"
	case string:
		return "Text"
	}
	return "Blob"
}

func (r ocRow) invalid(i int) error {
	return fmt.Errorf("Invalid column type %s at index: %d, name: %s", ocSQLiteType(r.values[i]), i, r.names[i])
}

// optInt is `row.get::<_, Option<i64>>(i)`.
func (r ocRow) optInt(i int) (*int64, error) {
	switch v := r.values[i].(type) {
	case nil:
		return nil, nil
	case int64:
		return &v, nil
	}
	return nil, r.invalid(i)
}

// text is `row.get::<_, String>(i)`.
func (r ocRow) text(i int) (string, error) {
	v, ok := r.values[i].(string)
	if !ok {
		return "", r.invalid(i)
	}
	if !utf8.ValidString(v) {
		return "", fmt.Errorf("Invalid UTF-8 in column %d, name: %s", i, r.names[i])
	}
	return v, nil
}

// optText is `row.get::<_, Option<String>>(i)`.
func (r ocRow) optText(i int) (*string, error) {
	if r.values[i] == nil {
		return nil, nil
	}
	text, err := r.text(i)
	if err != nil {
		return nil, err
	}
	return &text, nil
}

// ocRows iterates a query's rows. A step error ends the iteration and is left
// in err.
type ocRows struct {
	rows  *sql.Rows
	names []string
	err   error
}

func (d *ocDB) queryRows(query string, args ...any) (*ocRows, error) {
	rows, err := d.conn.QueryContext(context.Background(), query, args...)
	if err != nil {
		return nil, err
	}
	names, err := rows.Columns()
	if err != nil {
		rows.Close()
		return nil, err
	}
	return &ocRows{rows: rows, names: names}, nil
}

func (r *ocRows) next() (ocRow, bool) {
	if !r.rows.Next() {
		r.err = r.rows.Err()
		return ocRow{}, false
	}
	values := make([]any, len(r.names))
	pointers := make([]any, len(values))
	for i := range values {
		pointers[i] = &values[i]
	}
	if err := r.rows.Scan(pointers...); err != nil {
		r.err = err
		return ocRow{}, false
	}
	return ocRow{names: r.names, values: values}, true
}

func (r *ocRows) close() { r.rows.Close() }

// queryOptional is `query_row(...).optional()`: nil when there is no row.
func (d *ocDB) queryOptional(query string, args ...any) (*ocRow, error) {
	rows, err := d.queryRows(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.close()
	row, ok := rows.next()
	if !ok {
		return nil, rows.err
	}
	return &row, nil
}

// queryRow is `query_row(...)`: the first row, or an error when there is none.
func (d *ocDB) queryRow(query string, args ...any) (*ocRow, error) {
	row, err := d.queryOptional(query, args...)
	if err != nil {
		return nil, err
	}
	if row == nil {
		return nil, errOpencodeNoRows
	}
	return row, nil
}

// ocFromMillis is DateTime::from_timestamp_millis: absent outside chrono's
// range of years -262143 to 262142.
func ocFromMillis(millis int64) (time.Time, bool) {
	const minMillis, maxMillis = -8334601315200000, 8210266876799999
	if millis < minMillis || millis > maxMillis {
		return time.Time{}, false
	}
	return time.UnixMilli(millis).UTC(), true
}

func ocRedactJSONStrings(value any) any { return museRedactJSONStrings(value) }

func ocPush(messages *[]Message, role Role, text string, ts *time.Time) {
	text = strings.TrimSpace(text)
	if text != "" {
		*messages = append(*messages, Message{Role: role, Text: text, Ts: ts})
	}
}
