package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// NextAgentTextBackfillSession returns one session whose historical transcript
// has not yet been examined, including sessions with no agent text.
func NextAgentTextBackfillSession(ctx context.Context, after string) (string, bool, error) {
	connection, err := openReader(DatabasePath())
	if err != nil {
		return "", false, err
	}
	defer connection.Close()
	var id string
	err = connection.conn.QueryRowContext(ctx, `SELECT session_id FROM materialized_sessions AS s
		WHERE session_id > ?1 AND NOT EXISTS (SELECT 1 FROM agent_text_backfill_done AS d WHERE d.session_id = s.session_id)
		ORDER BY session_id LIMIT 1`, after).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return id, err == nil, err
}

// BackfillAgentText reads only agent items. The durable marker and max merge
// commit together, so cancellation and concurrent live writes are safe.
func BackfillAgentText(ctx context.Context, sessionID string) (*int64, error) {
	connection, err := openReader(DatabasePath())
	if err != nil {
		return nil, err
	}
	defer connection.Close()
	// Sort only the keys: sorting whole rows would copy every agent body into
	// SQLite's sorter before the first row, and usually only the newest body
	// needs decoding.
	rows, err := connection.conn.QueryContext(ctx, `SELECT stable_id
		FROM materialized_transcript_items WHERE session_id = ?1 AND item_kind = 'agent'
		ORDER BY last_changed_at_ms DESC`, sessionID)
	if err != nil {
		return nil, err
	}
	var stableIDs []string
	for rows.Next() {
		var stableID string
		if err := rows.Scan(&stableID); err != nil {
			rows.Close()
			return nil, err
		}
		stableIDs = append(stableIDs, stableID)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	var latest *int64
	for _, stableID := range stableIDs {
		item, err := scanStoredTranscriptItem(connection.conn.QueryRowContext(ctx, `SELECT stable_id, position, latest_content_event_ordinal, created_at_ms, last_changed_at_ms, body_json
			FROM materialized_transcript_items WHERE session_id = ?1 AND stable_id = ?2`, sessionID, stableID).Scan, sessionID)
		if errors.Is(err, sql.ErrNoRows) {
			continue // removed since the key scan
		}
		if err != nil {
			return nil, err
		}
		if item.HasAgentText() {
			latest = &item.LastChangedAtMs
			break
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	accepted, err := enqueueDatabaseWrite(ctx, "backfill_agent_text", struct{}{}, func(connection *Connection) (*int64, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		tx, err := connection.BeginWith(TransactionImmediate)
		if err != nil {
			return nil, err
		}
		defer tx.Rollback()
		_, err = tx.Exec(`UPDATE materialized_sessions SET last_agent_text_at_ms = CASE
			WHEN ?2 IS NULL THEN last_agent_text_at_ms
			WHEN last_agent_text_at_ms IS NULL OR last_agent_text_at_ms < ?2 THEN ?2
			ELSE last_agent_text_at_ms END WHERE session_id = ?1`, sessionID, latest)
		if err != nil {
			return nil, err
		}
		_, err = tx.Exec(`INSERT OR IGNORE INTO agent_text_backfill_done(session_id)
			SELECT session_id FROM materialized_sessions WHERE session_id = ?1`, sessionID)
		if err != nil {
			return nil, err
		}
		var result *int64
		err = tx.QueryRow("SELECT last_agent_text_at_ms FROM materialized_sessions WHERE session_id = ?1", sessionID).Scan(&result)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		if err != nil {
			return nil, fmt.Errorf("read backfilled agent text: %w", err)
		}
		if err = tx.Commit(); err != nil {
			return nil, err
		}
		return result, nil
	})
	if err != nil {
		return nil, err
	}
	reply, err := accepted.Finish()
	if err != nil {
		return nil, err
	}
	return reply.Value, reply.Err
}
