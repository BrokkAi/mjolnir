package brokksessionwiki

import (
	"fmt"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// ensureMjToolActionsSchema installs Mjolnir-owned durable metadata without
// participating in SessionWiki's cache or durable schema versions.
func ensureMjToolActionsSchema(conn store.Queryer) error {
	_, err := conn.Exec(`CREATE TABLE IF NOT EXISTS mj_tool_actions (
		session_id TEXT NOT NULL,
		msg_index INTEGER NOT NULL,
		stable_id TEXT NOT NULL DEFAULT '',
		tool_name TEXT NOT NULL,
		tool_kind TEXT NOT NULL DEFAULT '',
		preview TEXT NOT NULL DEFAULT '',
		is_error INTEGER,
		exit_code INTEGER,
		signal TEXT,
		started_at_ms INTEGER,
		duration_ms INTEGER,
		output_lines INTEGER,
		error_snippet TEXT,
		PRIMARY KEY (session_id, msg_index)
	);
	CREATE INDEX IF NOT EXISTS idx_mj_tool_actions_started ON mj_tool_actions(started_at_ms);
	CREATE INDEX IF NOT EXISTS idx_mj_tool_actions_session_stable
		ON mj_tool_actions(session_id, stable_id) WHERE stable_id <> '';
	CREATE TABLE IF NOT EXISTS mj_tool_actions_sessions (
		session_id TEXT PRIMARY KEY,
		path TEXT NOT NULL,
		mtime INTEGER NOT NULL,
		size INTEGER NOT NULL,
		msg_count INTEGER NOT NULL,
		archived INTEGER NOT NULL DEFAULT 0,
		refresh_failed INTEGER NOT NULL DEFAULT 0,
		actions_partial INTEGER NOT NULL DEFAULT 0,
		schema_version INTEGER NOT NULL DEFAULT 1
	);`)
	if err != nil {
		return err
	}
	columns, err := MjToolActionStatus(conn)
	if err != nil {
		return err
	}
	if !columns.RefreshFailed {
		if _, err := conn.Exec(`ALTER TABLE mj_tool_actions_sessions ADD COLUMN refresh_failed INTEGER NOT NULL DEFAULT 0`); err != nil {
			return err
		}
	}
	if !columns.ActionsPartial {
		_, err = conn.Exec(`ALTER TABLE mj_tool_actions_sessions ADD COLUMN actions_partial INTEGER NOT NULL DEFAULT 0`)
	}
	return err
}

// HasMjToolActions probes capability without performing DDL, including on a
// read-only connection to an index opened by an older build.
func HasMjToolActions(conn store.Queryer) (bool, error) {
	return queryBool(conn, `SELECT EXISTS(
		SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = 'mj_tool_actions'
	) AND EXISTS(
		SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = 'mj_tool_actions_sessions'
	)`)
}

// MjToolActionStatusColumns describes optional columns on older indexes.
type MjToolActionStatusColumns struct {
	RefreshFailed  bool
	ActionsPartial bool
}

// MjToolActionStatus probes optional action status columns without DDL.
func MjToolActionStatus(conn store.Queryer) (MjToolActionStatusColumns, error) {
	var columns MjToolActionStatusColumns
	err := conn.QueryRow(`SELECT EXISTS(SELECT 1 FROM pragma_table_info('mj_tool_actions_sessions') WHERE name='refresh_failed'), EXISTS(SELECT 1 FROM pragma_table_info('mj_tool_actions_sessions') WHERE name='actions_partial')`).Scan(&columns.RefreshFailed, &columns.ActionsPartial)
	return columns, err
}

// PartialSQL projects whether either available status marks a partial result.
func (c MjToolActionStatusColumns) PartialSQL() string {
	terms := []string{"0"}
	if c.RefreshFailed {
		terms = append(terms, "w.refresh_failed")
	}
	if c.ActionsPartial {
		terms = append(terms, "w.actions_partial")
	}
	return strings.Join(terms, " OR ")
}

func deleteMjToolActions(conn store.Queryer, sessionID string) error {
	for _, table := range []string{"mj_tool_actions", "mj_tool_actions_sessions"} {
		if _, err := conn.Exec("DELETE FROM "+table+" WHERE session_id = ?1", sessionID); err != nil {
			return err
		}
	}
	return nil
}

func syncMjToolActions(tx store.Queryer, session *Session, key string, mtime, size int64) error {
	if session.Subagent {
		return deleteMjToolActions(tx, session.ID)
	}
	if _, err := tx.Exec("DELETE FROM mj_tool_actions WHERE session_id = ?1 AND msg_index >= ?2",
		session.ID, int64(session.KeptMessages)); err != nil {
		return err
	}
	insert, err := tx.Prepare(`INSERT INTO mj_tool_actions (
		session_id, msg_index, stable_id, tool_name, tool_kind, preview, is_error,
		exit_code, signal, started_at_ms, duration_ms, output_lines, error_snippet
	) VALUES (?1,?2,?3,?4,?5,?6,?7,?8,?9,?10,?11,?12,?13)`)
	if err != nil {
		return err
	}
	defer insert.Close()
	for index := range session.Messages {
		event, ok := session.Messages[index].Tool.(*ToolEventSummary)
		if !ok {
			continue
		}
		summary := &event.Summary
		toolName := summary.ActionToolName
		if toolName == "" {
			toolName = summary.Name
		}
		var preview string
		var snippet any
		if !summary.protected() {
			preview = oneLine(core.SanitizeTerminalText(core.RedactSecrets(summary.CommandPreview)), 256)
			if first := summary.failureSnippet(); first != "" {
				snippet = core.SanitizeTerminalText(first)
			}
		}
		if _, err := insert.Exec(
			session.ID, int64(session.KeptMessages+index), summary.StableID, toolName, summary.ToolKind, preview,
			nullableBool(summary.IsError), summary.ExitCode, summary.Signal, summary.StartedAtMs, summary.DurationMs,
			summary.Lines, snippet,
		); err != nil {
			return err
		}
	}
	_, err = tx.Exec(`INSERT INTO mj_tool_actions_sessions (
		session_id, path, mtime, size, msg_count, archived, schema_version, refresh_failed, actions_partial
	) VALUES (?1,?2,?3,?4,?5,0,1,?6,?7)
	ON CONFLICT(session_id) DO UPDATE SET
		path=excluded.path, mtime=excluded.mtime, size=excluded.size,
		msg_count=excluded.msg_count, archived=0, refresh_failed=excluded.refresh_failed, schema_version=1, actions_partial=excluded.actions_partial`,
		session.ID, key, mtime, size, int64(session.KeptMessages+len(session.Messages)), session.MalformedRecords, session.ActionsPartial)
	return err
}

func nullableBool(value *bool) any {
	if value == nil {
		return nil
	}
	return *value
}

// MjToolActionsValidConditionSQL is the witness validity predicate for a
// files row and its action witness. Aliases must be SQL identifiers supplied
// by the caller, not user values.
func MjToolActionsValidConditionSQL(filesAlias, witnessAlias string) string {
	return fmt.Sprintf(`(%[1]s AND ((%[2]s.archived_at IS NULL AND %[3]s.archived = 0)
		OR (%[2]s.archived_at IS NOT NULL AND EXISTS
			(SELECT 1 FROM archive mj_archive WHERE %[4]s))))`,
		mjActionFileMetadataSQL(filesAlias, witnessAlias), filesAlias, witnessAlias,
		mjActionArchiveMetadataSQL("mj_archive", witnessAlias))
}

func mjActionFileMetadataSQL(filesAlias, witnessAlias string) string {
	return fmt.Sprintf(`%[1]s.session_id = %[2]s.session_id AND %[1]s.path = %[2]s.path
		AND %[1]s.msg_count = %[2]s.msg_count AND
		((%[1]s.mtime = %[2]s.mtime AND %[1]s.size = %[2]s.size)
		OR (%[1]s.archived_at IS NOT NULL AND %[2]s.archived = 1 AND %[1]s.mtime = 0 AND %[1]s.size = 0))`, filesAlias, witnessAlias)
}

func mjActionArchiveMetadataSQL(archiveAlias, witnessAlias string) string {
	return fmt.Sprintf(`%[1]s.session_id = %[2]s.session_id AND %[1]s.path = %[2]s.path
		AND %[1]s.mtime = %[2]s.mtime AND %[1]s.size = %[2]s.size
		AND %[1]s.msg_count = %[2]s.msg_count`, archiveAlias, witnessAlias)
}

func liveMjToolActionsWitnessCurrent(conn store.Queryer, key string) (bool, error) {
	return queryBool(conn, `SELECT EXISTS(
		SELECT 1 FROM files f LEFT JOIN mj_tool_actions_sessions w ON w.session_id = f.session_id
		WHERE f.path = ?1 AND f.archived_at IS NULL AND (f.kind = 'sub' OR (w.refresh_failed = 0 AND `+MjToolActionsValidConditionSQL("f", "w")+`))
	)`, key)
}

func archivedMjToolActionsWitnessCurrent(conn store.Queryer, key string) (bool, error) {
	return queryBool(conn, `SELECT EXISTS(
		SELECT 1 FROM files f LEFT JOIN mj_tool_actions_sessions w ON w.session_id = f.session_id
		WHERE f.path = ?1 AND f.archived_at IS NOT NULL AND (f.kind = 'sub' OR (w.refresh_failed = 0 AND `+MjToolActionsValidConditionSQL("f", "w")+`
		  AND w.mtime = f.mtime AND w.size = f.size)))`, key)
}
