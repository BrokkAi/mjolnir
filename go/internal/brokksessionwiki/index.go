// Port of brokk-sessionwiki 0.34.30 src/index.rs (the open half: where the
// index lives, its schema and migrations, the tokenizer and tool-output
// settings, and the fix-ups `open` runs). The sync half is index_sync.go and
// the query half index_query.go.

package brokksessionwiki

import (
	"bufio"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// legacyCandidates is where a legacy index would sit, given where this one is
// going.
//
// Beside the destination, not under `dirs::data_dir()`. The migration used to
// ask the ambient data dir wherever the index was actually headed, and then
// RENAME what it found into that destination - so a run with
// `SESSIONWIKI_DATA` pointed at a temp dir would move the real
// `~/.local/share/sessiondex` into it, and the tags, notes and summaries in
// there are not rebuildable. Eight test files set that variable.
func legacyCandidates(dir string) []string {
	parent, ok := rustParentPath(dir)
	if !ok {
		return nil
	}
	var candidates []string
	for _, name := range []string{"sessiondex", "session-atlas"} {
		candidates = append(candidates, rustJoinPath(parent, name))
	}
	return candidates
}

// indexDir is `$SESSIONWIKI_DATA`, or the `sessionwiki` directory of the
// platform data directory.
func indexDir() (string, bool) {
	if dir, ok := os.LookupEnv("SESSIONWIKI_DATA"); ok {
		return dir, true
	}
	if dir, ok := dataDir(); ok {
		return filepath.Join(dir, "sessionwiki"), true
	}
	return "", false
}

// pathExists is Path::exists: it follows symlinks and treats any error as
// absent.
func pathExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// DBPath is the index path, creating its directory (and migrating a legacy
// one) when needed. The index lives outside the session stores and never
// touches them. Default: ~/.local/share/sessionwiki/index.db (platform
// equivalent), or $SESSIONWIKI_DATA/index.db.
func DBPath() (string, error) {
	dir, ok := indexDir()
	if !ok {
		return "", errors.New("cannot determine a data directory")
	}
	// One-time migration from earlier names, newest first. This carries over
	// the existing index AND the curated tags/notes/summaries, which are not
	// rebuildable. The project was session-atlas, then sessiondex.
	if !pathExists(dir) {
		for _, old := range legacyCandidates(dir) {
			if pathExists(old) {
				// A failed rename must not pass silently: the user would
				// get a fresh empty index while their curation sits
				// stranded in the old directory. Re-check after failure,
				// though - a concurrent first run (hook + CLI) may have
				// migrated it already, which is success, not failure.
				if err := os.Rename(old, dir); err != nil {
					if !pathExists(dir) && pathExists(old) {
						fmt.Fprintf(os.Stderr,
							"warning: could not migrate %s -> %s (%s); starting a fresh index. Move it manually to keep your tags, notes, and archive.\n",
							old, dir, rustIOError(err))
					}
				}
				break
			}
		}
	}
	if err := os.MkdirAll(dir, 0o777); err != nil {
		return "", err
	}
	return filepath.Join(dir, "index.db"), nil
}

// rustIOError is an io::Error's Display text: Go's PathError and LinkError
// wrap the OS error text in the operation and paths, and Rust shows only
// the OS text.
func rustIOError(err error) string {
	var pathError *os.PathError
	var linkError *os.LinkError
	switch {
	case errors.As(err, &pathError):
		return pathError.Err.Error()
	case errors.As(err, &linkError):
		return linkError.Err.Error()
	}
	return err.Error()
}

// ExistingDBPath is the index path IF it already exists - with none of the
// directory creation or legacy migration DBPath performs. For strictly
// read-only callers (`doctor`) that must not mutate the filesystem just to
// check for the index.
func ExistingDBPath() (string, bool) {
	dir, ok := indexDir()
	if !ok {
		return "", false
	}
	db := filepath.Join(dir, "index.db")
	if pathExists(db) {
		return db, true
	}
	return "", false
}

// PortedVersion is the release of the brokk-sessionwiki crate this package is
// a port of. The `sessionwiki` command someone installs beside Mjolnir must
// be the same release, because the two share one index; the documentation
// names it, and a test fails when the two differ.
const PortedVersion = "0.34.30"

// SchemaVersion versions the disposable cache (`user_version`): older
// versions rebuild except v9 to v10, which removes provenance tables in
// place. Rebuilds affect the derived tables (files/messages/msgs). The
// durable tables (summaries, tags, notes, archive) hold what cannot be
// re-derived - LLM output, user curation, and sessions whose originals the
// tool deleted - and are versioned separately by `meta.durable_version` via
// forward, additive-only migrations that never drop, so they survive every
// upgrade. The two counters are independent and must never gate each other.
//
// 10: file provenance (touched, edits) removed.
const SchemaVersion int64 = 10

const (
	defaultFTSTokenizer    = "trigram"
	ftsTokenizerMetaKey    = "fts_tokenizer"
	defaultToolOutputMode  = ToolOutputModeSummary
	toolOutputModeMetaKey  = "tool_output_mode"
	baselineDurableVersion = int64(1)
)

// ToolOutputMode is whether full tool results are retained in the index and
// archive.
type ToolOutputMode string

const (
	// ToolOutputModeFull retains bounded, redacted tool output separately
	// from searchable text.
	ToolOutputModeFull ToolOutputMode = "full"
	// ToolOutputModeSummary keeps compact tool summary lines in the index and
	// archive. Failed calls include the first output line in their summary.
	ToolOutputModeSummary ToolOutputMode = "summary"
)

// AsStr is the mode's stored name.
func (m ToolOutputMode) AsStr() string { return string(m) }

// String is the mode's Display text.
func (m ToolOutputMode) String() string { return string(m) }

// ParseToolOutputMode is ToolOutputMode's FromStr.
func ParseToolOutputMode(value string) (ToolOutputMode, error) {
	switch mode := ToolOutputMode(value); mode {
	case ToolOutputModeFull, ToolOutputModeSummary:
		return mode, nil
	}
	return "", errors.New("tool output mode must be full or summary")
}

// optionalString is `query_row(...).optional()` over one TEXT column: the
// value, or false when no row matched.
func optionalString(conn store.Queryer, query string, args ...any) (string, bool, error) {
	var value string
	err := conn.QueryRow(query, args...).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return value, true, nil
}

// queryBool is a `SELECT EXISTS(...)` row as a bool.
func queryBool(conn store.Queryer, query string, args ...any) (bool, error) {
	var value bool
	if err := conn.QueryRow(query, args...).Scan(&value); err != nil {
		return false, err
	}
	return value, nil
}

// queryInt is a single INTEGER result.
func queryInt(conn store.Queryer, query string, args ...any) (int64, error) {
	var value int64
	if err := conn.QueryRow(query, args...).Scan(&value); err != nil {
		return 0, err
	}
	return value, nil
}

// parseIntOr is `value.parse().unwrap_or(fallback)` for an i64.
func parseIntOr(value string, fallback int64) int64 {
	parsed, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		return fallback
	}
	return parsed
}

// immediateTransaction runs f between `BEGIN IMMEDIATE` and `COMMIT`, rolling
// back when f fails, as the Rust code does with `execute_batch`.
func immediateTransaction[T any](conn store.Queryer, f func() (T, error)) (T, error) {
	var zero T
	if _, err := conn.Exec("BEGIN IMMEDIATE"); err != nil {
		return zero, err
	}
	value, err := f()
	if err != nil {
		// Rust ignores the rollback's own failure and reports the original.
		_, _ = conn.Exec("ROLLBACK")
		return zero, err
	}
	if _, err := conn.Exec("COMMIT"); err != nil {
		return zero, err
	}
	return value, nil
}

// readOrInitDurableVersion reads meta.durable_version, seeding the baseline
// when absent. Absence covers both a fresh DB (durables just created at
// baseline) and an existing pre-feature index (durables already at baseline)
// - both correctly start at BASELINE. The common path is read-only; INSERT OR
// IGNORE handles a concurrent first-open after the initial read.
func readOrInitDurableVersion(conn store.Queryer) (int64, error) {
	read := func() (string, bool, error) {
		return optionalString(conn, "SELECT value FROM meta WHERE key = 'durable_version'")
	}
	value, found, err := read()
	if err != nil {
		return 0, err
	}
	if found {
		return parseIntOr(value, baselineDurableVersion), nil
	}
	if _, err := conn.Exec("INSERT OR IGNORE INTO meta(key, value) VALUES ('durable_version', ?1)",
		strconv.FormatInt(baselineDurableVersion, 10)); err != nil {
		return 0, err
	}
	value, found, err = read()
	if err != nil {
		return 0, err
	}
	if !found {
		return 0, errors.New("durable_version missing after initialization")
	}
	return parseIntOr(value, baselineDurableVersion), nil
}

// migration is one durable migration step: plain DDL (sql), or Go code (fix)
// for transformations SQL cannot express (e.g. unicode normalization). Both
// run inside the same gated transaction and must stay additive-and-repair-only
// - never drop durable data.
type migration struct {
	version int64
	sql     string
	fix     func(conn store.Queryer) error
}

// durableMigrations are the forward-only additive durable migrations; never
// drop durable data.
var durableMigrations = []migration{{version: 2, fix: normalizeStoredTags}}

// normalizeStoredTags is durable migration v2: converge every stored tag on
// `norm_tag` form. An NFC twin that already exists absorbs the row (INSERT OR
// IGNORE + DELETE).
func normalizeStoredTags(conn store.Queryer) error {
	type tagRow struct{ sessionID, tag string }
	rows, err := conn.Query("SELECT session_id, tag FROM tags")
	if err != nil {
		return err
	}
	var stored []tagRow
	for rows.Next() {
		var row tagRow
		if err := rows.Scan(&row.sessionID, &row.tag); err != nil {
			rows.Close()
			return err
		}
		stored = append(stored, row)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	for _, row := range stored {
		norm := normTag(row.tag)
		if norm != row.tag {
			if _, err := conn.Exec("INSERT OR IGNORE INTO tags(session_id, tag) VALUES (?1, ?2)", row.sessionID, norm); err != nil {
				return err
			}
			if _, err := conn.Exec("DELETE FROM tags WHERE session_id = ?1 AND tag = ?2", row.sessionID, row.tag); err != nil {
				return err
			}
		}
	}
	return nil
}

// normTag is one canonical form per tag: trimmed, lowercased, NFC-normalized
// - the same normalization every other indexed string gets, so a tag typed in
// decomposed form (macOS IME, some CJK inputs) matches on add, filter, and
// remove alike.
func normTag(tag string) string {
	return NFC(strToLowercase(strings.TrimSpace(tag)))
}

// runDurableMigrations applies migrations whose version exceeds the stored
// durable_version, in one IMMEDIATE transaction (re-reading the version
// inside it so a concurrent process that already migrated makes this a
// no-op). DDL + version bump are atomic. Version-gating is the only thing
// that makes re-running safe, since SQLite ALTER ADD COLUMN is not
// idempotent.
func runDurableMigrations(conn store.Queryer, migrations []migration) error {
	_, err := immediateTransaction(conn, func() (struct{}, error) {
		value, err := queryString(conn, "SELECT value FROM meta WHERE key = 'durable_version'")
		if err != nil {
			return struct{}{}, err
		}
		current := parseIntOr(value, baselineDurableVersion)
		for _, m := range migrations {
			if m.version <= current {
				continue
			}
			if m.fix != nil {
				if err := m.fix(conn); err != nil {
					return struct{}{}, err
				}
			} else if _, err := conn.Exec(m.sql); err != nil {
				return struct{}{}, err
			}
			if _, err := conn.Exec("UPDATE meta SET value = ?1 WHERE key = 'durable_version'",
				strconv.FormatInt(m.version, 10)); err != nil {
				return struct{}{}, err
			}
		}
		return struct{}{}, nil
	})
	return err
}

// queryString is a single TEXT result.
func queryString(conn store.Queryer, query string, args ...any) (string, error) {
	var value string
	if err := conn.QueryRow(query, args...).Scan(&value); err != nil {
		return "", err
	}
	return value, nil
}

// createMetaSchema ensures durable settings exist before the cache schema
// reads them.
func createMetaSchema(conn store.Queryer) error {
	exists, err := queryBool(conn, "SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = 'meta')")
	if err != nil {
		return err
	}
	if !exists {
		// Durable key/value settings and versioning survive cache rebuilds.
		if _, err := conn.Exec(`CREATE TABLE IF NOT EXISTS meta(
                key   TEXT PRIMARY KEY,
                value TEXT NOT NULL
            );`); err != nil {
			return err
		}
	}
	return nil
}

// TokenizerSpec is the chosen FTS tokenizer, durable configuration. Indexes
// predating this setting use the historical trigram tokenizer until a user
// changes it.
func TokenizerSpec(conn store.Queryer) (string, error) {
	value, found, err := optionalString(conn, "SELECT value FROM meta WHERE key = ?1", ftsTokenizerMetaKey)
	if err != nil {
		return "", err
	}
	if !found {
		return defaultFTSTokenizer, nil
	}
	return value, nil
}

func sqlStringLiteral(value string) string {
	return strings.ReplaceAll(value, "'", "''")
}

func validateTokenizerSpec(conn store.Queryer, spec string) error {
	statements := fmt.Sprintf(
		"CREATE VIRTUAL TABLE temp.sessionwiki_tokenizer_validation USING fts5("+
			"text, tokenize='%s');"+
			"DROP TABLE temp.sessionwiki_tokenizer_validation;",
		sqlStringLiteral(spec))
	if _, err := conn.Exec(statements); err != nil {
		return fmt.Errorf("invalid FTS5 tokenizer specification: %w", err)
	}
	return nil
}

func createMsgsTable(conn store.Queryer, spec string) error {
	_, err := conn.Exec(fmt.Sprintf(
		"CREATE VIRTUAL TABLE IF NOT EXISTS msgs USING fts5("+
			"text, content='messages', content_rowid='id', tokenize='%s');",
		sqlStringLiteral(spec)))
	return err
}

// SetTokenizerSpec stores a tokenizer choice and rebuilds only the FTS index.
// Session files are not parsed; the external-content table rebuilds from
// `messages` in SQLite. It returns whether the setting changed.
func SetTokenizerSpec(conn store.Queryer, spec string) (bool, error) {
	if err := validateTokenizerSpec(conn, spec); err != nil {
		return false, err
	}
	current, err := TokenizerSpec(conn)
	if err != nil {
		return false, err
	}
	if current == spec {
		return false, nil
	}
	return immediateTransaction(conn, func() (bool, error) {
		current, err := TokenizerSpec(conn)
		if err != nil {
			return false, err
		}
		if current == spec {
			return false, nil
		}
		if _, err := conn.Exec("DROP TABLE msgs;"); err != nil {
			return false, err
		}
		if err := createMsgsTable(conn, spec); err != nil {
			return false, err
		}
		if _, err := conn.Exec("INSERT INTO msgs(msgs) VALUES('rebuild');"); err != nil {
			return false, err
		}
		if _, err := conn.Exec(`INSERT INTO meta(key, value) VALUES (?1, ?2)
             ON CONFLICT(key) DO UPDATE SET value = excluded.value`, ftsTokenizerMetaKey, spec); err != nil {
			return false, err
		}
		return true, nil
	})
}

// ReadToolOutputMode is Rust's `tool_output_mode` (renamed because Go cannot
// give the function and the ToolOutputMode type one name): whether full tool
// results are retained. Indexes without an explicit choice use `summary`,
// keeping compact tool lines in the archive.
func ReadToolOutputMode(conn store.Queryer) (ToolOutputMode, error) {
	value, found, err := optionalString(conn, "SELECT value FROM meta WHERE key = ?1", toolOutputModeMetaKey)
	if err != nil {
		return "", err
	}
	if !found {
		return defaultToolOutputMode, nil
	}
	return ParseToolOutputMode(value)
}

// SetToolOutputMode changes tool-output retention for this index. Switching
// to `summary` clears full output from live sessions only; archived sessions
// keep the contents already stored in both `messages` and `archive`.
// Switching back to `full` marks live sessions stale so the next sync
// re-parses their source files. It is false when the index already had that
// mode.
func SetToolOutputMode(conn *store.Connection, mode ToolOutputMode) (bool, error) {
	current, err := ReadToolOutputMode(conn)
	if err != nil {
		return false, err
	}
	if current == mode {
		return false, nil
	}
	return immediateTransaction[bool](conn, func() (bool, error) {
		current, err := ReadToolOutputMode(conn)
		if err != nil {
			return false, err
		}
		if current == mode {
			return false, nil
		}
		// Resume cursors vouch for message rows written under the old mode, and
		// the two branches below change those rows (or the way the next parse
		// writes them) without going through indexOne.
		if _, err := conn.Exec("UPDATE files SET resume = NULL WHERE resume IS NOT NULL"); err != nil {
			return false, err
		}
		switch mode {
		case ToolOutputModeFull:
			// Negative change tokens cannot match filesystem metadata or
			// shared-store tokens, and sync treats them as forced work even
			// for a bounded recent-session refresh.
			if _, err := conn.Exec("UPDATE files SET mtime = -1, size = -1 WHERE archived_at IS NULL"); err != nil {
				return false, err
			}
		case ToolOutputModeSummary:
			// Archived sessions have no source file to recover output from,
			// so preserve their durable copy in both messages and archive.
			if _, err := conn.Exec(`UPDATE messages SET full_text = NULL
                     WHERE session_id IN (
                         SELECT session_id FROM files WHERE archived_at IS NULL
                     )`); err != nil {
				return false, err
			}
		}
		if _, err := conn.Exec(`INSERT INTO meta(key, value) VALUES (?1, ?2)
             ON CONFLICT(key) DO UPDATE SET value = excluded.value`, toolOutputModeMetaKey, mode.AsStr()); err != nil {
			return false, err
		}
		return true, nil
	})
}

// archiveMessage is one message of an archive transcript.
type archiveMessage struct {
	role     string
	text     string
	fullText *string
}

// decodeArchiveTranscript reads both the historical `[role, text]` archive
// rows and the newer `[role, text, full_text]` rows. Legacy sessions
// naturally have no output.
func decodeArchiveTranscript(transcript string) ([]archiveMessage, error) {
	if err := core.SerdeJSONValueError([]byte(transcript)); err != nil {
		return nil, err
	}
	value, ok := jsParse(transcript)
	if !ok {
		return nil, errors.New("archive transcript is not JSON")
	}
	rows, ok := jsArray(value)
	if !ok {
		return nil, fmt.Errorf("invalid type: %s, expected a sequence at line 1 column 1", jsKindName(value))
	}
	messages := make([]archiveMessage, 0, len(rows))
	for _, row := range rows {
		fields, ok := jsArray(row)
		if !ok {
			return nil, errors.New("archive transcript message must be an array")
		}
		if len(fields) != 2 && len(fields) != 3 {
			return nil, errors.New("archive transcript message must have two or three fields")
		}
		role, ok := jsStr(fields[0])
		if !ok {
			return nil, errors.New("archive transcript role must be a string")
		}
		text, ok := jsStr(fields[1])
		if !ok {
			return nil, errors.New("archive transcript text must be a string")
		}
		var fullText *string
		if len(fields) == 3 {
			switch value := fields[2].(type) {
			case nil:
			case string:
				fullText = &value
			default:
				return nil, errors.New("archive full tool output must be a string or null")
			}
		}
		messages = append(messages, archiveMessage{role: role, text: text, fullText: fullText})
	}
	return messages, nil
}

// jsKindName is serde's name for a JSON value in an "invalid type" message.
func jsKindName(v any) string {
	switch value := v.(type) {
	case nil:
		return "null"
	case bool:
		return fmt.Sprintf("boolean `%t`", value)
	case string:
		return fmt.Sprintf("string %q", value)
	case int64, uint64:
		return fmt.Sprintf("integer `%d`", value)
	case float64:
		return fmt.Sprintf("floating point `%v`", value)
	}
	return "map"
}

// createCacheSchema is Rust's `#[cfg(test)]` `create_cache_schema`: the meta
// table and the cache tables, with the index's own tokenizer. Tests and the
// other index files call it where Rust's tests do.
func createCacheSchema(conn store.Queryer) error {
	if err := createMetaSchema(conn); err != nil {
		return err
	}
	spec, err := TokenizerSpec(conn)
	if err != nil {
		return err
	}
	return createCacheSchemaWithTokenizer(conn, spec)
}

func createCacheSchemaWithTokenizer(conn store.Queryer, tokenizer string) error {
	msgsExists, err := queryBool(conn, "SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = 'msgs')")
	if err != nil {
		return err
	}
	if _, err := conn.Exec(`CREATE TABLE IF NOT EXISTS files(
            path       TEXT PRIMARY KEY,
            mtime      INTEGER NOT NULL,
            size       INTEGER NOT NULL,
            session_id TEXT NOT NULL,
            tool       TEXT NOT NULL,
            project    TEXT NOT NULL DEFAULT '',
            title      TEXT NOT NULL DEFAULT '',
            started    TEXT,
            ended      TEXT,
            msg_count  INTEGER NOT NULL DEFAULT 0,
            kind       TEXT NOT NULL DEFAULT 'main',
            -- Set when the tool deleted the original session file but we kept
            -- the indexed copy (archive mode). NULL for live sessions.
            archived_at TEXT,
            -- The ` + "`READER`" + ` that parsed the row; 0 from a binary without it.
            reader     INTEGER NOT NULL DEFAULT 0,
            -- When the indexer last wrote this row; NULL from a binary
            -- without it (or before its first write).
            indexed_at TEXT,
            -- An adapter's opaque cursor for resuming a parse of this session.
            -- It describes the leading message rows written in the same
            -- transaction as this row, and is NULL on every other write path.
            resume     BLOB
        );
        CREATE INDEX IF NOT EXISTS idx_files_session ON files(session_id);
        -- Plain transcript rows + external-content FTS. Deleting a session is
        -- an indexed lookup here; with session_id stored UNINDEXED inside the
        -- FTS table it was a full scan per file, which made re-index runs
        -- quadratic in practice.
        CREATE TABLE IF NOT EXISTS messages(
            id         INTEGER PRIMARY KEY,
            session_id TEXT NOT NULL,
            role       TEXT NOT NULL,
            text       TEXT NOT NULL,
            full_text  TEXT
        );
        CREATE INDEX IF NOT EXISTS idx_messages_session ON messages(session_id);
        CREATE TABLE IF NOT EXISTS summaries(
            session_id TEXT PRIMARY KEY,
            summary    TEXT NOT NULL,
            created    TEXT NOT NULL
        );
        -- Curation layer (the editable 'wiki' part). Like summaries, these
        -- are user-authored and survive index rebuilds: only files/messages/
        -- msgs are dropped on a schema bump, never these.
        CREATE TABLE IF NOT EXISTS tags(
            session_id TEXT NOT NULL,
            tag        TEXT NOT NULL,
            PRIMARY KEY (session_id, tag)
        );
        CREATE INDEX IF NOT EXISTS idx_tags_tag ON tags(tag);
        CREATE TABLE IF NOT EXISTS notes(
            session_id TEXT PRIMARY KEY,
            note       TEXT NOT NULL,
            updated    TEXT NOT NULL
        );
        -- Archive (durable, never dropped on a schema bump). When the tool
        -- deletes a session's original file, we keep a self-contained copy
        -- here - the distilled transcript plus the metadata
        -- needed to reconstruct the files row. This is the only table that is
        -- not re-derivable from disk, so on a schema bump the cache tables are
        -- rehydrated from it. Live sessions are NOT stored here.
        CREATE TABLE IF NOT EXISTS archive(
            session_id  TEXT PRIMARY KEY,
            path        TEXT NOT NULL,
            mtime       INTEGER NOT NULL,
            size        INTEGER NOT NULL,
            tool        TEXT NOT NULL,
            project     TEXT NOT NULL DEFAULT '',
            title       TEXT NOT NULL DEFAULT '',
            started     TEXT,
            ended       TEXT,
            msg_count   INTEGER NOT NULL DEFAULT 0,
            kind        TEXT NOT NULL DEFAULT 'main',
            transcript  TEXT NOT NULL,  -- JSON [[role,text,(full_text)],...] in order
            touched     TEXT NOT NULL, -- Deprecated; frozen durable baseline
            archived_at TEXT NOT NULL
        );
        `); err != nil {
		return err
	}
	hasReader, err := filesHasReader(conn)
	if err != nil {
		return err
	}
	if !hasReader {
		if _, err := conn.Exec("ALTER TABLE files ADD COLUMN reader INTEGER NOT NULL DEFAULT 0"); err != nil {
			return err
		}
	}
	hasIndexedAt, err := filesHasIndexedAt(conn)
	if err != nil {
		return err
	}
	if !hasIndexedAt {
		if _, err := conn.Exec("ALTER TABLE files ADD COLUMN indexed_at TEXT"); err != nil {
			return err
		}
	}
	hasResume, err := filesHasResume(conn)
	if err != nil {
		return err
	}
	if !hasResume {
		if _, err := conn.Exec("ALTER TABLE files ADD COLUMN resume BLOB"); err != nil {
			return err
		}
	}
	if err := createMsgsTable(conn, tokenizer); err != nil {
		return err
	}
	if !msgsExists {
		if _, err := conn.Exec("INSERT INTO msgs(msgs) VALUES('rebuild');"); err != nil {
			return err
		}
	}
	return ensureMjToolActionsSchema(conn)
}

func cacheSchemaNeedsWork(conn store.Queryer) (bool, error) {
	version, err := queryInt(conn, "PRAGMA user_version")
	if err != nil {
		return false, err
	}
	if version != SchemaVersion {
		return true, nil
	}
	for _, table := range []string{"files", "messages", "summaries", "tags", "notes", "archive", "msgs"} {
		exists, err := queryBool(conn, "SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = ?1)", table)
		if err != nil {
			return false, err
		}
		if !exists {
			return true, nil
		}
	}
	hasReader, err := filesHasReader(conn)
	if err != nil {
		return false, err
	}
	if !hasReader {
		return true, nil
	}
	// A missing indexed_at or resume column is repaired in place by
	// createCacheSchemaWithTokenizer's ALTER, never by a rebuild: the
	// index stays at SchemaVersion and no row is dropped.
	hasIndexedAt, err := filesHasIndexedAt(conn)
	if err != nil {
		return false, err
	}
	if !hasIndexedAt {
		return true, nil
	}
	hasResume, err := filesHasResume(conn)
	if err != nil {
		return false, err
	}
	return !hasResume, nil
}

func filesHasResume(conn store.Queryer) (bool, error) {
	return queryBool(conn, "SELECT EXISTS(SELECT 1 FROM pragma_table_info('files') WHERE name = 'resume')")
}

func filesHasReader(conn store.Queryer) (bool, error) {
	return queryBool(conn, "SELECT EXISTS(SELECT 1 FROM pragma_table_info('files') WHERE name = 'reader')")
}

func filesHasIndexedAt(conn store.Queryer) (bool, error) {
	return queryBool(conn, "SELECT EXISTS(SELECT 1 FROM pragma_table_info('files') WHERE name = 'indexed_at')")
}

// FilesHasIndexedAt reports whether the files table carries the indexed_at
// column: false for an index no writer of this build has opened yet, where
// read paths must treat the value as unknown instead of selecting it.
func FilesHasIndexedAt(conn store.Queryer) (bool, error) {
	return filesHasIndexedAt(conn)
}

// busyTimeout is rusqlite's busy_timeout(Duration::from_millis(5000)).
const busyTimeout = "PRAGMA busy_timeout = 5000;"

// OpenReadonly is a read-only handle for serving processes (the MCP server):
// it can never create the schema, migrate, VACUUM, or write durable data.
// Fails if no index exists yet (unlike Open, which creates one).
func OpenReadonly() (*store.Connection, error) {
	path, err := DBPath()
	if err != nil {
		return nil, err
	}
	conn, err := store.OpenConnectionReadOnly(path)
	if err != nil {
		return nil, err
	}
	if _, err := conn.Exec(busyTimeout); err != nil {
		conn.Close()
		return nil, err
	}
	return conn, nil
}

// Open opens the index for writing, creating or rebuilding its cache as
// needed.
func Open() (*store.Connection, error) {
	path, err := DBPath()
	if err != nil {
		return nil, err
	}
	conn, err := store.OpenConnection(path)
	if err != nil {
		return nil, err
	}
	if err := prepareIndex(conn, path); err != nil {
		conn.Close()
		return nil, err
	}
	return conn, nil
}

func prepareIndex(conn *store.Connection, path string) error {
	if _, err := conn.Exec("PRAGMA journal_mode = WAL;"); err != nil {
		return err
	}
	if _, err := conn.Exec("PRAGMA synchronous = NORMAL;"); err != nil {
		return err
	}
	if _, err := conn.Exec(busyTimeout); err != nil {
		return err
	}
	if err := createMetaSchema(conn); err != nil {
		return err
	}
	needsWork, err := cacheSchemaNeedsWork(conn)
	if err != nil {
		return err
	}
	if needsWork {
		if _, err := immediateTransaction(conn, func() (struct{}, error) {
			// Another opener may have repaired the schema while this one
			// waited for the lock, so avoid DDL if the cache is current now.
			needsWork, err := cacheSchemaNeedsWork(conn)
			if err != nil || !needsWork {
				return struct{}{}, err
			}
			tokenizer, err := TokenizerSpec(conn)
			if err != nil {
				return struct{}{}, err
			}
			version, err := queryInt(conn, "PRAGMA user_version")
			if err != nil {
				return struct{}{}, err
			}
			// A newer binary built this cache. Rebuilding it in this
			// binary's format only makes that one rebuild it back - a
			// `sessionwiki mcp` left running across an upgrade did exactly
			// that on every call.
			if version > SchemaVersion {
				return struct{}{}, fmt.Errorf("the index was written by a newer sessionwiki (schema %d, this binary reads %d); restart this process with the installed version",
					version, SchemaVersion)
			}
			if version == 9 {
				if _, err := conn.Exec("DROP TABLE IF EXISTS touched; DROP TABLE IF EXISTS edits;"); err != nil {
					return struct{}{}, err
				}
				if _, err := conn.Exec(fmt.Sprintf("PRAGMA user_version = %d", SchemaVersion)); err != nil {
					return struct{}{}, err
				}
			} else if version < 9 {
				// Drop only the derived cache. The durable tables (summaries,
				// tags, notes, archive) are never dropped: rebuilding the
				// index is cheap, re-running an LLM or recovering a session
				// the tool already deleted is not. Archived sessions are
				// rehydrated into the cache below.
				hasActions, err := HasMjToolActions(conn)
				if err != nil {
					return struct{}{}, err
				}
				hasFiles, err := queryBool(conn, `SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = 'files')`)
				if err != nil {
					return struct{}{}, err
				}
				if hasActions && hasFiles {
					if err := prepareArchivedWitnesses(conn); err != nil {
						return struct{}{}, err
					}
				}
				if _, err := conn.Exec(`DROP TABLE IF EXISTS msgs;
                         DROP TABLE IF EXISTS messages;
                         DROP TABLE IF EXISTS files;
                         -- Provenance tables from schema 9 and earlier.
                         DROP TABLE IF EXISTS touched;
                         DROP TABLE IF EXISTS edits;`); err != nil {
					return struct{}{}, err
				}
				if _, err := conn.Exec(fmt.Sprintf("PRAGMA user_version = %d", SchemaVersion)); err != nil {
					return struct{}{}, err
				}
				// Rebuilt rows restart at rowid 1; the fix-ups start over.
				for _, key := range fixupMarks {
					if _, err := conn.Exec("DELETE FROM meta WHERE key = ?1", key); err != nil {
						return struct{}{}, err
					}
				}
			}
			return struct{}{}, createCacheSchemaWithTokenizer(conn, tokenizer)
		}); err != nil {
			return err
		}
	}
	hasActions, err := HasMjToolActions(conn)
	if err != nil {
		return err
	}
	status, err := MjToolActionStatus(conn)
	if err != nil {
		return err
	}
	if !hasActions || !status.RefreshFailed || !status.ActionsPartial {
		if _, err := immediateTransaction(conn, func() (struct{}, error) {
			return struct{}{}, ensureMjToolActionsSchema(conn)
		}); err != nil {
			return err
		}
	}
	// Durable-table versioning, independent of user_version (the cache).
	// `meta` was opened before any cache schema changes above.
	durable, err := readOrInitDurableVersion(conn)
	if err != nil {
		return err
	}
	latest := baselineDurableVersion
	if len(durableMigrations) > 0 {
		latest = durableMigrations[0].version
		for _, m := range durableMigrations {
			latest = max(latest, m.version)
		}
	}
	if durable < latest {
		// Back up the irreplaceable durable data before the first migration
		// runs.
		backup := strings.TrimSuffix(path, filepath.Ext(path)) + fmt.Sprintf(".db.bak-v%d", durable)
		if err := os.Remove(backup); err != nil && !errors.Is(err, os.ErrNotExist) {
			// `let _ = remove_file`: a stale backup that cannot be removed
			// makes VACUUM INTO fail below, which reports the cause.
			_ = err
		}
		if _, err := conn.Exec("VACUUM INTO ?1", backup); err != nil {
			return err
		}
		if err := runDurableMigrations(conn, durableMigrations); err != nil {
			return err
		}
	}
	// Replay archived sessions into the cache whenever any are missing from
	// it - after a schema bump (which dropped the cache) or if the cache was
	// cleared some other way. Gated on a count so a normal open does nothing.
	archiveTotal, err := queryInt(conn, "SELECT count(*) FROM archive")
	if err != nil {
		return err
	}
	archiveLive, err := queryInt(conn, "SELECT count(*) FROM files WHERE archived_at IS NOT NULL")
	if err != nil {
		return err
	}
	if archiveTotal > archiveLive {
		if err := rehydrateArchive(conn); err != nil {
			return err
		}
	}
	for _, fixup := range []func(store.Queryer) error{
		respellProjects,
		reclassifyCodexSubagents,
		resolveGeminiProjects,
		dropEmptyArchives,
		reparseCodexForMCPErrors,
		reparseEnvelopeErrorSnippets,
		reparseAfterReaderFixes,
		reparseLargeWindowedSessions,
	} {
		if err := fixup(conn); err != nil {
			return err
		}
	}
	return nil
}

// fixupMarks are the meta keys holding how far each index fix-up has checked
// `files`, by rowid. A rebuild of the cache restarts rowids, so `open` clears
// these with it.
var fixupMarks = [...]string{
	"codex_subagent_upto",
	"project_spelling_upto",
	"gemini_project_upto",
	"empty_archive_upto",
	"large_provenance_reparsed",
}

// uncheckedRowids are the `files` rowids a fix-up has not yet checked: above
// its mark, up to the current top. Not a once-only flag: a `sessionwiki mcp`
// started before an upgrade keeps writing rows with the old code for weeks,
// and each such write (INSERT OR REPLACE) lands above the mark, so the next
// open by this version fixes it.
func uncheckedRowids(conn store.Queryer, key string) (mark, top int64, err error) {
	value, found, err := optionalString(conn, "SELECT value FROM meta WHERE key = ?1", key)
	if err != nil {
		return 0, 0, err
	}
	if found {
		if parsed, err := strconv.ParseInt(value, 10, 64); err == nil {
			mark = parsed
		}
	}
	top, err = queryInt(conn, "SELECT coalesce(max(rowid), 0) FROM files")
	if err != nil {
		return 0, 0, err
	}
	return mark, top, nil
}

// fixupUpdate is one statement of a fix-up and its text arguments.
type fixupUpdate struct {
	sql  string
	args []string
}

// applyWithoutWaiting applies a fix-up's writes and advances its mark, but
// only if the write lock is free right now. Opening the index must never wait
// on a writer (a sync can hold it for minutes); a busy index is fixed by a
// later open instead.
func applyWithoutWaiting(conn store.Queryer, key string, top int64, updates []fixupUpdate) error {
	if _, err := conn.Exec("PRAGMA busy_timeout = 0;"); err != nil {
		return err
	}
	_, applied := immediateTransaction(conn, func() (struct{}, error) {
		for _, update := range updates {
			args := make([]any, len(update.args))
			for i, arg := range update.args {
				args[i] = arg
			}
			if _, err := conn.Exec(update.sql, args...); err != nil {
				return struct{}{}, err
			}
		}
		_, err := conn.Exec("INSERT OR REPLACE INTO meta(key, value) VALUES (?1, ?2)", key, strconv.FormatInt(top, 10))
		return struct{}{}, err
	})
	if _, err := conn.Exec(busyTimeout); err != nil {
		return err
	}
	if applied != nil && store.IsBusyError(applied) {
		return nil
	}
	return applied
}

// reclassifyCodexSubagents marks Codex sub-agent rollouts indexed as main -
// by a version that did not read the marker - as `sub`, as a fresh parse now
// does. Only each file's first line is read; a schema bump would re-parse
// every session on disk.
func reclassifyCodexSubagents(conn store.Queryer) error {
	const key = "codex_subagent_upto"
	mark, top, err := uncheckedRowids(conn, key)
	if err != nil {
		return err
	}
	if top <= mark {
		return nil
	}
	type row struct{ sessionID, path string }
	rows, err := conn.Query(`SELECT session_id, path FROM files
             WHERE tool = 'codex' AND kind = 'main' AND rowid > ?1 AND rowid <= ?2`, mark, top)
	if err != nil {
		return err
	}
	var found []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.sessionID, &r.path); err != nil {
			rows.Close()
			return err
		}
		found = append(found, r)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	var updates []fixupUpdate
	for _, r := range found {
		first, ok := firstLineOf(r.path)
		if !ok {
			continue
		}
		value, ok := jsParse(first)
		if !ok {
			continue
		}
		if kind, _ := jsStr(jsIndex(value, "type")); kind == "session_meta" && codexIsSubagentMeta(value) {
			updates = append(updates,
				fixupUpdate{sql: "DELETE FROM mj_tool_actions WHERE session_id = ?1", args: []string{r.sessionID}},
				fixupUpdate{sql: "DELETE FROM mj_tool_actions_sessions WHERE session_id = ?1", args: []string{r.sessionID}},
				fixupUpdate{
					sql:  "UPDATE files SET kind = 'sub' WHERE session_id = ?1 AND tool = 'codex'",
					args: []string{r.sessionID},
				})
		}
	}
	return applyWithoutWaiting(conn, key, top, updates)
}

// firstLineOf is `BufReader::read_line` on the file at path: its first line,
// newline included, or false when the file cannot be opened or the line is
// not UTF-8.
func firstLineOf(path string) (string, bool) {
	file, err := os.Open(path)
	if err != nil {
		return "", false
	}
	defer file.Close() //nolint:errcheck // read-only handle
	line, err := bufio.NewReader(file).ReadBytes('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return "", false
	}
	if !utf8.Valid(line) {
		return "", false
	}
	return string(line), true
}

// dropEmptyArchives drops an archived session with no transcript, as
// `archive_or_prune` now does when one disappears. A version before that
// archived them all, and they stayed: every Claude Code workflow journal it
// took for a subagent, listed with its `wf_*` folder as a project. A session
// the user tagged, noted or summarized is kept.
func dropEmptyArchives(conn store.Queryer) error {
	const key = "empty_archive_upto"
	mark, top, err := uncheckedRowids(conn, key)
	if err != nil {
		return err
	}
	if top <= mark {
		return nil
	}
	sessionIDs, err := emptyArchiveCandidates(conn, mark, top)
	if err != nil {
		return err
	}
	return dropStillEmpty(conn, key, top, sessionIDs)
}

func emptyArchiveCandidates(conn store.Queryer, mark, top int64) ([]string, error) {
	rows, err := conn.Query(`SELECT session_id FROM files f
             WHERE rowid > ?1 AND rowid <= ?2 AND archived_at IS NOT NULL
               AND NOT EXISTS (SELECT 1 FROM messages m WHERE m.session_id = f.session_id)
               AND NOT EXISTS (SELECT 1 FROM tags t WHERE t.session_id = f.session_id)
               AND NOT EXISTS (SELECT 1 FROM notes n WHERE n.session_id = f.session_id)
               AND NOT EXISTS (SELECT 1 FROM summaries s WHERE s.session_id = f.session_id)
             ORDER BY rowid`, mark, top)
	if err != nil {
		return nil, err
	}
	var sessionIDs []string
	for rows.Next() {
		var sessionID string
		if err := rows.Scan(&sessionID); err != nil {
			rows.Close()
			return nil, err
		}
		sessionIDs = append(sessionIDs, sessionID)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	return sessionIDs, nil
}

// dropStillEmpty deletes the candidates, each only if it is still an empty
// archive: the write lock is taken after the scan, and a sync may have
// restored one or the user tagged it since. `files` goes last, as the others
// check it.
func dropStillEmpty(conn store.Queryer, key string, top int64, sessionIDs []string) error {
	const stillEmpty = `EXISTS (SELECT 1 FROM files WHERE session_id = ?1 AND archived_at IS NOT NULL)
         AND NOT EXISTS (SELECT 1 FROM messages WHERE session_id = ?1)
         AND NOT EXISTS (SELECT 1 FROM tags WHERE session_id = ?1)
         AND NOT EXISTS (SELECT 1 FROM notes WHERE session_id = ?1)
         AND NOT EXISTS (SELECT 1 FROM summaries WHERE session_id = ?1)`
	var deletes []string
	for _, table := range []string{"mj_tool_actions", "mj_tool_actions_sessions", "archive", "files"} {
		deletes = append(deletes, fmt.Sprintf("DELETE FROM %s WHERE session_id = ?1 AND %s", table, stillEmpty))
	}
	var updates []fixupUpdate
	for _, sessionID := range sessionIDs {
		for _, statement := range deletes {
			updates = append(updates, fixupUpdate{sql: statement, args: []string{sessionID}})
		}
	}
	return applyWithoutWaiting(conn, key, top, updates)
}

// resolveGeminiProjects replaces the store-dir slug that Gemini rows indexed
// by an older version carry as their project with the directory Gemini
// recorded for it, as a fresh parse now does.
func resolveGeminiProjects(conn store.Queryer) error {
	const key = "gemini_project_upto"
	mark, top, err := uncheckedRowids(conn, key)
	if err != nil {
		return err
	}
	if top <= mark {
		return nil
	}
	type row struct{ path, project string }
	rows, err := conn.Query(`SELECT path, project FROM files
             WHERE tool = 'gemini' AND rowid > ?1 AND rowid <= ?2`, mark, top)
	if err != nil {
		return err
	}
	var found []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.path, &r.project); err != nil {
			rows.Close()
			return err
		}
		found = append(found, r)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	var updates []fixupUpdate
	for _, r := range found {
		root, ok := geminiProjectRoot(r.path)
		if !ok {
			continue
		}
		root = ProjectKey(root)
		if root != r.project {
			updates = append(updates, fixupUpdate{
				sql:  "UPDATE files SET project = ?1 WHERE path = ?2",
				args: []string{root, r.path},
			})
		}
	}
	return applyWithoutWaiting(conn, key, top, updates)
}

// reparseCodexForMCPErrors marks Codex rows parsed by an older Codex reader,
// which stay as it left them, since a rollout that never changes is never
// parsed again. Mark the live ones for one re-parse whenever the reader has
// changed since; the key is not a fix-up mark, so a cache rebuild - which
// re-parses everything anyway - does not repeat it. 1: failed MCP calls
// (0.34.3). 2: MCP calls recorded only as events.
func reparseCodexForMCPErrors(conn store.Queryer) error {
	const key = "codex_mcp_reparsed"
	const reader int64 = 2
	value, found, err := optionalString(conn, "SELECT value FROM meta WHERE key = ?1", key)
	if err != nil {
		return err
	}
	done := int64(0)
	if found {
		if parsed, err := strconv.ParseInt(value, 10, 64); err == nil {
			done = parsed
		}
	}
	if done >= reader {
		return nil
	}
	return applyWithoutWaiting(conn, key, reader, []fixupUpdate{{
		sql: "UPDATE files SET mtime = -1, size = -1 WHERE tool = 'codex' AND archived_at IS NULL",
	}})
}

// reparseEnvelopeErrorSnippets marks live rows whose stored compact
// error line kept only the first line of a pretty-printed JSON
// envelope ("— {" or "— ["), so the unwrapped message/error becomes
// searchable when they re-parse. Scanning stored messages on every
// open would re-read each old session's rows forever, so this runs
// once; the key is not a fix-up mark, so a cache rebuild - which
// re-parses everything anyway - does not repeat it. 1: envelope
// first lines.
func reparseEnvelopeErrorSnippets(conn store.Queryer) error {
	const key = "error_snippet_reparsed"
	const revision int64 = 1
	value, found, err := optionalString(conn, "SELECT value FROM meta WHERE key = ?1", key)
	if err != nil {
		return err
	}
	done := int64(0)
	if found {
		if parsed, err := strconv.ParseInt(value, 10, 64); err == nil {
			done = parsed
		}
	}
	if done >= revision {
		return nil
	}
	return applyWithoutWaiting(conn, key, revision, []fixupUpdate{{
		sql: `UPDATE files SET mtime = -1, size = -1
             WHERE archived_at IS NULL AND EXISTS (
               SELECT 1 FROM messages
               WHERE session_id = files.session_id
                 AND (text LIKE '%⇒ error · % — {%' OR text LIKE '%⇒ error · % — [%'))`,
	}})
}

// Reader is stamped on every `files` row this version parses (Rust's
// `READER`). Raise it with each reader fix listed in
// reparseAfterReaderFixes.
const Reader int64 = 4

// reparseAfterReaderFixes marks the live rows a fixed reader produces for a
// re-parse, so the fix reaches sessions that never change again. Each fix
// names its rows and the `READER` that introduced it; a row parsed by an
// older reader - including one an older `sessionwiki mcp` rewrites after this
// ran - is marked again.
func reparseAfterReaderFixes(conn store.Queryer) error {
	// Codex history threads: their keys carry the store's \x1f separator.
	const history = "(tool = 'codex' AND instr(path, char(31)) > 0)"
	fixes := []struct {
		reader int
		rows   string
	}{
		// 1: a history call declined at approval is a failure; Gemini
		// `/rewind` is applied.
		{1, "(tool = 'gemini' OR " + history + ")"},
		// 2: an edit that was rejected or failed is not a file the session
		// edited.
		{2, "(tool = 'claude-code' OR " + history + ")"},
		// 3: a rollout's patch that did not apply is not a file it edited.
		{3, "(tool = 'codex' AND instr(path, char(31)) = 0)"},
		// 4: an OpenCode, Continue or gajae-code edit that failed is not a
		// file the session edited.
		{4, "tool IN ('opencode', 'continue', 'gajae-code')"},
	}
	stale := make([]string, len(fixes))
	for i, fix := range fixes {
		stale[i] = fmt.Sprintf("(reader < %d AND %s)", fix.reader, fix.rows)
	}
	filter := "archived_at IS NULL AND mtime != -1 AND (" + strings.Join(stale, " OR ") + ")"
	anyStale, err := queryBool(conn, "SELECT EXISTS(SELECT 1 FROM files WHERE "+filter+")")
	if err != nil {
		return err
	}
	if !anyStale {
		return nil
	}
	mark := "UPDATE files SET mtime = -1, size = -1 WHERE " + filter
	return applyWithoutWaiting(conn, "reader_fixes_marked", Reader, []fixupUpdate{{sql: mark}})
}

// reparseLargeWindowedSessions recovers middle conversation turns omitted by
// older windowed readers. Keep the historical key and revision: revision 2
// retained middle dialogue, and revision 3 prevented Codex compaction records
// from consuming its budget. Completed repairs must not force unchanged large
// sessions through parsing again.
func reparseLargeWindowedSessions(conn store.Queryer) error {
	const key = "large_provenance_reparsed"
	const reader int64 = 3
	value, found, err := optionalString(conn, "SELECT value FROM meta WHERE key = ?1", key)
	if err != nil {
		return err
	}
	done := int64(0)
	if found {
		if parsed, err := strconv.ParseInt(value, 10, 64); err == nil {
			done = parsed
		}
	}
	if done >= reader {
		return nil
	}
	return applyWithoutWaiting(conn, key, reader, []fixupUpdate{{
		sql: `UPDATE files SET mtime = -1, size = -1
             WHERE tool IN ('claude-code', 'codex') AND title LIKE '[large]%'
               AND archived_at IS NULL`,
	}})
}

// respellProjects respells stored project paths as on disk, so case variants
// written by a version without `project_key` merge into one project. Only the
// paths in rows not yet checked are looked at; a schema bump would re-parse
// every session on disk to fix a handful of strings.
//
// The mark was `project_case_upto` while Windows paths were left as
// recorded. Its new name has every row checked once more, so the drive-letter,
// separator and case variants a Windows index already holds merge too.
func respellProjects(conn store.Queryer) error {
	const key = "project_spelling_upto"
	mark, top, err := uncheckedRowids(conn, key)
	if err != nil {
		return err
	}
	if top <= mark {
		return nil
	}
	rows, err := conn.Query(`SELECT DISTINCT project FROM files
             WHERE project != '' AND rowid > ?1 AND rowid <= ?2`, mark, top)
	if err != nil {
		return err
	}
	var projects []string
	for rows.Next() {
		var project string
		if err := rows.Scan(&project); err != nil {
			rows.Close()
			return err
		}
		projects = append(projects, project)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	var updates []fixupUpdate
	for _, project := range projects {
		if respelled := ProjectKey(project); respelled != project {
			updates = append(updates, fixupUpdate{
				sql:  "UPDATE files SET project = ?1 WHERE project = ?2",
				args: []string{respelled, project},
			})
		}
	}
	return applyWithoutWaiting(conn, key, top, updates)
}

// archiveRow is one row of the durable `archive` table, as rehydration reads
// it and archive_session writes it.
type archiveRow struct {
	SessionID  string
	Path       string
	Tool       string
	Project    string
	Title      string
	Started    *string
	Ended      *string
	Kind       string
	Transcript string
	ArchivedAt string
}

// rehydrateArchive replays archived sessions back into the cache tables from
// the durable `archive` table after a schema bump drops them, so search and
// reading keep working for sessions whose originals the tool deleted. This is
// what makes archive survive a rebuild; without it a version bump would
// silently lose exactly the data that cannot be re-derived from disk.
func rehydrateArchive(conn store.Queryer) error {
	if err := prepareArchivedWitnesses(conn); err != nil {
		return err
	}
	rows, err := conn.Query(`SELECT session_id, path, tool, project, title, started, ended,
                kind, transcript, archived_at FROM archive`)
	if err != nil {
		return err
	}
	var archived []archiveRow
	for rows.Next() {
		var a archiveRow
		if err := rows.Scan(&a.SessionID, &a.Path, &a.Tool, &a.Project, &a.Title, &a.Started, &a.Ended,
			&a.Kind, &a.Transcript, &a.ArchivedAt); err != nil {
			rows.Close()
			return err
		}
		archived = append(archived, a)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	for _, a := range archived {
		// The transcript is the durable backup; if it will not deserialize,
		// skip the session rather than rehydrate an empty shell that claims to
		// have content - that would be silent data loss disguised as success.
		messages, err := decodeArchiveTranscript(a.Transcript)
		if err != nil {
			fmt.Fprintf(os.Stderr, "archive: skipping %s - unreadable transcript (%s)\n", a.SessionID, err)
			continue
		}
		// Retain only a promoted witness matching the durable transcript's
		// metadata and its decoded message count.
		validActions, err := queryBool(conn, `SELECT EXISTS (
			SELECT 1 FROM archive mj_archive JOIN mj_tool_actions_sessions w ON w.session_id = mj_archive.session_id
			WHERE mj_archive.session_id = ?1 AND mj_archive.msg_count = ?2 AND w.archived = 1 AND `+mjActionArchiveMetadataSQL("mj_archive", "w")+`
		)`, a.SessionID, int64(len(messages)))
		if err != nil {
			return err
		}
		if !validActions {
			if err := deleteMjToolActions(conn, a.SessionID); err != nil {
				return err
			}
		}
		// Idempotent: clear any existing cache rows for this session first,
		// so re-running rehydrate never duplicates messages/FTS rows.
		if err := deleteSessionMsgs(conn, a.SessionID); err != nil {
			return err
		}
		if _, err := conn.Exec("DELETE FROM files WHERE session_id = ?1", a.SessionID); err != nil {
			return err
		}
		// mtime/size are forced to 0 so that if this file ever reappears on
		// disk, the next sync always sees a mismatch and re-parses it,
		// clearing archived_at. msg_count comes from the actual transcript,
		// never the stored count, so the displayed count can never outrun the
		// content.
		if _, err := conn.Exec(`INSERT INTO files
             (path, mtime, size, session_id, tool, project, title, started, ended,
              msg_count, kind, archived_at, indexed_at)
             VALUES (?1,0,0,?2,?3,?4,?5,?6,?7,?8,?9,?10,?11)`,
			a.Path, a.SessionID, a.Tool, ProjectKey(a.Project), a.Title, a.Started, a.Ended,
			int64(len(messages)), a.Kind, a.ArchivedAt, indexRFC3339(time.Now())); err != nil {
			return err
		}
		insertRow, err := conn.Prepare(`INSERT INTO messages(session_id, role, text, full_text)
                     VALUES (?1,?2,?3,?4)`)
		if err != nil {
			return err
		}
		insertFTS, err := conn.Prepare("INSERT INTO msgs(rowid, text) VALUES (?1,?2)")
		if err != nil {
			insertRow.Close()
			return err
		}
		err = func() error {
			for _, message := range messages {
				// Re-normalize on rehydrate: pre-fix archives hold raw/NFD
				// JSON, so this is where archived Korean sessions become NFC
				// again. Also redact - a pre-redaction archive holds raw
				// secrets.
				text := Redact(NFC(message.text))
				var fullText *string
				if message.fullText != nil {
					redacted := Redact(NFC(*message.fullText))
					fullText = &redacted
				}
				// External-content FTS requires byte-identical message text.
				result, err := insertRow.Exec(a.SessionID, message.role, text, fullText)
				if err != nil {
					return err
				}
				rowid, err := result.LastInsertId()
				if err != nil {
					return err
				}
				if _, err := insertFTS.Exec(rowid, text); err != nil {
					return err
				}
			}
			return nil
		}()
		if closeErr := errors.Join(insertRow.Close(), insertFTS.Close()); err == nil {
			err = closeErr
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// prepareArchivedWitnesses runs before cache rows are discarded. Existing
// cache metadata can disprove a witness even when it was promoted earlier.
func prepareArchivedWitnesses(conn store.Queryer) error {
	_, err := conn.Exec(`UPDATE mj_tool_actions_sessions SET archived = EXISTS (
		SELECT 1 FROM files f WHERE f.session_id = mj_tool_actions_sessions.session_id
		AND f.archived_at IS NOT NULL AND ` + MjToolActionsValidConditionSQL("f", "mj_tool_actions_sessions") + `)
		WHERE EXISTS (SELECT 1 FROM archive a WHERE a.session_id = mj_tool_actions_sessions.session_id)
		AND EXISTS (SELECT 1 FROM files f WHERE f.session_id = mj_tool_actions_sessions.session_id)`)
	return err
}
