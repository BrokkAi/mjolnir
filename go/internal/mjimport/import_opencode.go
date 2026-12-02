// Port of mj-import/src/import/opencode.rs.

package mjimport

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// opencodeLegacy is why a session OpenCode has not migrated to its v2
// store cannot be imported yet.
const opencodeLegacy = "Open this session in OpenCode and let it finish migrating its session database before importing."

// opencodeImportIssue is why the session a key names cannot be imported;
// nil when it can.
func opencodeImportIssue(path string) (*string, error) {
	legacy := func() (*string, error) {
		reason := opencodeLegacy
		return &reason, nil
	}
	database, id, ok := checkpoint.OpencodeDatabaseKey(path)
	if !ok {
		return legacy()
	}
	conn, err := sql.Open("sqlite", importSQLiteReadOnlyURI(database))
	if err != nil {
		return nil, fmt.Errorf("open OpenCode session database %s: %w", database, err)
	}
	defer conn.Close()
	if err := conn.Ping(); err != nil {
		return nil, fmt.Errorf("open OpenCode session database %s: %w", database, err)
	}
	resumable, err := checkpoint.OpencodeHasResumableSession(conn, id)
	if err != nil {
		return nil, err
	}
	if !resumable {
		return legacy()
	}
	return nil, nil
}

// opencodeCandidates lists the OpenCode sessions of home: the sessions of
// its databases, or, when it has none, its legacy JSON records.
func opencodeCandidates(home string, adapter sessionwikiAdapter, cache *NativeScanCache) ([]nativeCandidate, error) {
	root, ok := core.HarnessKindOpenCode.NestedDataDir(home)
	if !ok {
		return nil, errors.New("OpenCode data directory is unavailable")
	}
	var databases []string
	if override := os.Getenv("OPENCODE_DB"); override != "" && core.HarnessKindOpenCode.IsOwnNestedHome(home) {
		if override == ":memory:" {
			return nil, nil
		}
		databases = append(databases, importJoin(root, override))
	} else {
		entries, err := optionalEntries(root)
		if err != nil {
			return nil, err
		}
		for _, entry := range entries {
			name := entry.Name()
			if utf8.ValidString(name) && (name == "opencode.db" || (strings.HasPrefix(name, "opencode-") && strings.HasSuffix(name, ".db"))) &&
				entry.Type().IsRegular() {
				databases = append(databases, importJoin(root, name))
			}
		}
	}
	var candidates []nativeCandidate
	var present []string
	for _, database := range databases {
		if importIsFile(database) {
			present = append(present, database)
		}
	}
	for _, database := range present {
		if err := opencodeScanDatabase(adapter, database, &candidates); err != nil {
			return nil, fmt.Errorf("list OpenCode sessions in %s: %w", database, err)
		}
	}
	if len(present) == 0 {
		sessions := importJoin(root, "storage/session")
		projects, err := optionalEntries(sessions)
		if err != nil {
			return nil, err
		}
		for _, project := range projects {
			if !project.IsDir() {
				continue
			}
			projectPath := importJoin(sessions, project.Name())
			entries, err := optionalEntries(projectPath)
			if err != nil {
				return nil, err
			}
			for _, entry := range entries {
				path := importJoin(projectPath, entry.Name())
				if extension, ok := importPathExtension(path); !entry.Type().IsRegular() || !ok || extension != "json" {
					continue
				}
				metadata, err := cache.nativeMetadata(path, func() (*NativeMetadata, error) { return opencodeLegacyMetadata(path) })
				if err != nil {
					return nil, err
				}
				if metadata == nil {
					continue
				}
				reason := opencodeLegacy
				candidate, err := nativeCandidateFromMetadata(adapter, path, path, *metadata, &reason)
				if err != nil {
					return nil, err
				}
				if candidate != nil {
					candidates = append(candidates, *candidate)
				}
			}
		}
	}
	return candidates, nil
}

// opencodeScanDatabase lists the sessions of one OpenCode database: its v2
// sessions, and the v1 sessions its migration has not reached yet.
func opencodeScanDatabase(adapter sessionwikiAdapter, database string, candidates *[]nativeCandidate) error {
	ctx := context.Background()
	db, err := sql.Open("sqlite", importSQLiteReadOnlyURI(database))
	if err != nil {
		return err
	}
	defer db.Close()
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	tables := map[string]bool{}
	rows, err := tx.QueryContext(ctx, "SELECT name FROM sqlite_schema WHERE type = 'table'")
	if err != nil {
		return err
	}
	for rows.Next() {
		var name any
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			return err
		}
		text, err := codexColumnText(name, 0)
		if err != nil {
			rows.Close()
			return err
		}
		tables[text] = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	var migration any
	if tables["kv"] {
		var value any
		err := tx.QueryRowContext(ctx, "SELECT value FROM kv WHERE key = 'migration.v1-v2'").Scan(&value)
		switch {
		case errors.Is(err, sql.ErrNoRows):
		case err != nil:
			return err
		default:
			text, err := codexColumnText(value, 0)
			if err != nil {
				return err
			}
			if migration, err = jsonvalue.Parse([]byte(text)); err != nil {
				return err
			}
		}
	}
	cursor, hasCursor := importJSONIndex(migration, "cursor").(string)
	phase, _ := importJSONIndex(migration, "phase").(string)
	if !utf8.ValidString(database) {
		return errors.New("OpenCode database path is not UTF-8")
	}
	if strings.ContainsRune(database, '\x1f') {
		return errors.New("OpenCode database path contains its key separator")
	}
	seen := map[string]bool{}
	for _, table := range []string{"session_v2", "session"} {
		if !tables[table] || (table == "session" && phase == "completed") {
			continue
		}
		if err := opencodeScanTable(ctx, tx, table, func(id string, metadata NativeMetadata) error {
			if (table == "session" && hasCursor && id >= cursor) || seen[id] {
				return nil
			}
			seen[id] = true
			var issue *string
			if table == "session" {
				reason := opencodeLegacy
				issue = &reason
			}
			candidate, err := nativeCandidateFromMetadata(adapter, database+"\x1f"+id, database, metadata, issue)
			if err != nil {
				return err
			}
			if candidate != nil {
				*candidates = append(*candidates, *candidate)
			}
			return nil
		}); err != nil {
			return err
		}
	}
	return nil
}

// opencodeScanTable calls visit with every session row of table.
func opencodeScanTable(ctx context.Context, tx *sql.Tx, table string, visit func(string, NativeMetadata) error) error {
	rows, err := tx.QueryContext(ctx, fmt.Sprintf(
		"SELECT id, title, directory, time_updated, time_created, parent_id FROM %s", table))
	if err != nil {
		return err
	}
	defer rows.Close()
	type row struct {
		id       string
		metadata NativeMetadata
	}
	var read []row
	for rows.Next() {
		var id, title, directory, updated, created, parent any
		if err := rows.Scan(&id, &title, &directory, &updated, &created, &parent); err != nil {
			return err
		}
		text, err := codexColumnText(id, 0)
		if err != nil {
			return err
		}
		metadata := NativeMetadata{}
		if metadata.Title, err = importColumnOptionalText(title, 1); err != nil {
			return err
		}
		if metadata.Cwd, err = importColumnOptionalText(directory, 2); err != nil {
			return err
		}
		var times [2]*int64
		for index, value := range []any{updated, created} {
			if value == nil {
				continue
			}
			millis, err := codexColumnInteger(value, 3+index)
			if err != nil {
				return err
			}
			times[index] = &millis
		}
		if metadata.ParentSessionID, err = importColumnOptionalText(parent, 5); err != nil {
			return err
		}
		millis := times[0]
		if millis == nil {
			millis = times[1]
		}
		if millis != nil && *millis > 0 {
			metadata.UpdatedAt = opencodeTimestampMillis(*millis)
		}
		read = append(read, row{id: text, metadata: metadata})
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, row := range read {
		if err := visit(row.id, row.metadata); err != nil {
			return err
		}
	}
	return nil
}

// opencodeTimestampMillis is chrono's DateTime::from_timestamp_millis: nil
// outside the range chrono represents.
func opencodeTimestampMillis(millis int64) *time.Time {
	// chrono's DateTime<Utc> spans the years -262143 to 262142.
	const minMillis, maxMillis = -8_334_601_228_800_000, 8_210_266_876_799_999
	if millis < minMillis || millis > maxMillis {
		return nil
	}
	at := time.UnixMilli(millis).UTC()
	return &at
}

// opencodeLegacyMetadata is the metadata of a legacy JSON session record.
func opencodeLegacyMetadata(path string) (*NativeMetadata, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, importIOError(err)
	}
	row, err := jsonvalue.Parse(data)
	if err != nil {
		return nil, err
	}
	text := func(value any) *string {
		if text, ok := value.(string); ok {
			return &text
		}
		return nil
	}
	metadata := &NativeMetadata{
		Title:           text(importJSONIndex(row, "title")),
		Cwd:             text(importJSONIndex(row, "directory")),
		ParentSessionID: text(importJSONIndex(row, "parentID")),
	}
	switch updated := importJSONIndex(importJSONIndex(row, "time"), "updated").(type) {
	case int64:
		metadata.UpdatedAt = opencodeTimestampMillis(updated)
	case uint64:
		if updated <= 1<<63-1 {
			metadata.UpdatedAt = opencodeTimestampMillis(int64(updated))
		}
	}
	return metadata, nil
}

// opencodeParseDatabase parses the session a database key names. The
// pinned release can store an assistant message's parts in separate rows,
// and SessionWiki 0.34.28 reads inline parts, so this builds its expected
// shape for projection only, leaving the original database layout for
// resume.
func opencodeParseDatabase(adapter sessionwikiAdapter, key string) (sessionwikiSession, error) {
	database, id, ok := checkpoint.OpencodeDatabaseKey(key)
	if !ok {
		return sessionwikiSession{}, errors.New("invalid OpenCode session key")
	}
	database, err := filepath.Abs(database)
	if err != nil {
		return sessionwikiSession{}, err
	}
	hasParts, err := opencodeHasParts(database, id)
	if err != nil {
		return sessionwikiSession{}, err
	}
	if !hasParts {
		return adapter.ParseKey(key)
	}
	scratch, err := os.MkdirTemp("", ".tmp*")
	if err != nil {
		return sessionwikiSession{}, err
	}
	defer os.RemoveAll(scratch)
	scratchPath := filepath.Join(scratch, "opencode.db")
	if err := opencodeBuildInlineParts(scratchPath, database, id); err != nil {
		return sessionwikiSession{}, err
	}
	if !utf8.ValidString(scratchPath) {
		return sessionwikiSession{}, errors.New("scratch path is not UTF-8")
	}
	return adapter.ParseKey(scratchPath + "\x1f" + id)
}

// opencodeHasParts is whether the session keeps message parts in rows of
// their own.
func opencodeHasParts(database, id string) (bool, error) {
	source, err := sql.Open("sqlite", importSQLiteReadOnlyURI(database))
	if err != nil {
		return false, err
	}
	defer source.Close()
	var hasParts bool
	if err := source.QueryRow(
		"SELECT EXISTS (SELECT 1 FROM sqlite_schema WHERE type = 'table' AND name = 'session_part')").Scan(&hasParts); err != nil {
		return false, err
	}
	if !hasParts {
		return false, nil
	}
	var sessionHasParts bool
	if err := source.QueryRow("SELECT EXISTS (SELECT 1 FROM session_part WHERE session_id = ?1)", id).Scan(&sessionHasParts); err != nil {
		return false, err
	}
	return sessionHasParts, nil
}

// opencodeBuildInlineParts writes the session's row and messages, with
// separately stored parts inlined, into the scratch database at path.
func opencodeBuildInlineParts(path, database, id string) error {
	ctx := context.Background()
	db, err := sql.Open("sqlite", importSQLiteURI(path, "_pragma=busy_timeout(5000)"))
	if err != nil {
		return err
	}
	defer db.Close()
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "ATTACH DATABASE ?1 AS native", importSQLiteURI(database, "mode=ro")); err != nil {
		return err
	}
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, "CREATE TABLE session_v2 AS SELECT * FROM native.session_v2 WHERE id = ?1", id); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "CREATE TABLE session_message AS SELECT * FROM native.session_message WHERE session_id = ?1", id); err != nil {
		return err
	}
	// During a format transition the database may contain both a stored
	// prefix and inline trailing parts. Match OpenCode's replay order.
	if _, err := tx.ExecContext(ctx, `
            UPDATE session_message AS m SET data = json_set(m.data, '$.content', json((
                SELECT json_group_array(json(content)) FROM (
                    SELECT content FROM (
                        SELECT json_set(p.data, '$.type', p.type) AS content
                        FROM native.session_part AS p
                        WHERE p.message_id = m.id AND p.session_id = m.session_id ORDER BY p.ordinal
                    )
                    UNION ALL
                    SELECT value AS content FROM json_each(m.data, '$.content')
                    WHERE json_type(m.data, '$.content') = 'array'
                )
            ))) WHERE m.type = 'assistant' AND EXISTS (
                SELECT 1 FROM native.session_part AS p WHERE p.message_id = m.id AND p.session_id = m.session_id
            )
        `); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if err := conn.Close(); err != nil {
		return err
	}
	return db.Close()
}
