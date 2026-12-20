package store

import (
	"encoding/json"
	"fmt"
	"log/slog"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// migrateMessageWatermark is revision messageWatermarkRevision. The column
// materialized_sessions.last_agent_text_at_ms now holds the newest agent or
// user text time (core.MaterializedSession.LastMessageAtMs). The migration
// raises it for existing sessions from stored user prompts, Decision Card
// responses and queued prompts, and fills it for sessions that never had one
// from agent text too.
//
// Classification: compatible. The column and its meaning (a monotonic text
// watermark) are unchanged, and an older build that advances it only with
// agent text still writes a valid value. The scan touches only user,
// decision-response and (for sessions without a watermark) agent rows newer
// than the watermark, so a session that already has an exact agent watermark
// never has it replaced by a later stream close or image append.
func migrateMessageWatermark(c *Connection) error {
	tx, err := c.BeginWith(TransactionImmediate)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	latest := map[string]int64{}
	unreadable := 0
	fold := func(sessionID string, atMs int64) {
		if current, ok := latest[sessionID]; !ok || atMs > current {
			latest[sessionID] = atMs
		}
	}
	// Rows are read and closed before any write on tx.
	if err := func() error {
		rows, err := tx.Query(`SELECT i.session_id, i.stable_id, i.last_changed_at_ms, i.body_json
             FROM materialized_transcript_items AS i
             JOIN materialized_sessions AS s ON s.session_id = i.session_id
             WHERE (
                 i.item_kind = 'user'
                 OR (i.item_kind = 'message' AND i.stable_id GLOB 'message:decision-response:*')
                 OR (i.item_kind = 'agent' AND s.last_agent_text_at_ms IS NULL)
             )
               AND (s.last_agent_text_at_ms IS NULL OR i.last_changed_at_ms > s.last_agent_text_at_ms)`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var sessionID, stableID, bodyJSON string
			var changedAtMs int64
			if err := rows.Scan(&sessionID, &stableID, &changedAtMs, &bodyJSON); err != nil {
				return err
			}
			body, err := decodeTranscriptBody(bodyJSON, sessionID)
			if err != nil {
				// The watermark is derived data: one unreadable row must not
				// stop the upgrade. The session reports the row when loaded.
				unreadable++
				continue
			}
			item := core.TranscriptItem{StableID: stableID, Body: body}
			if item.HasMessageText() {
				fold(sessionID, changedAtMs)
			}
		}
		return rows.Err()
	}(); err != nil {
		return err
	}
	if err := func() error {
		rows, err := tx.Query(`SELECT q.session_id, q.command_id, q.queued_at_ms, q.content_json
             FROM materialized_queued_prompts AS q
             JOIN materialized_sessions AS s ON s.session_id = q.session_id
             WHERE q.kind_json = '"prompt"'
               AND (s.last_agent_text_at_ms IS NULL OR q.queued_at_ms > s.last_agent_text_at_ms)`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var sessionID, commandID, contentJSON string
			var queuedAtMs int64
			if err := rows.Scan(&sessionID, &commandID, &queuedAtMs, &contentJSON); err != nil {
				return err
			}
			var content []json.RawMessage
			if err := json.Unmarshal([]byte(contentJSON), &content); err != nil {
				unreadable++
				continue
			}
			item := core.TranscriptItem{StableID: "user:" + commandID, Body: core.TranscriptBodyUser{Content: content}}
			if item.HasUserText() {
				fold(sessionID, queuedAtMs)
			}
		}
		return rows.Err()
	}(); err != nil {
		return err
	}
	for sessionID, atMs := range latest {
		if _, err := tx.Exec(`UPDATE materialized_sessions
             SET last_agent_text_at_ms = CASE
                 WHEN last_agent_text_at_ms IS NULL OR last_agent_text_at_ms < ?2 THEN ?2
                 ELSE last_agent_text_at_ms
             END
             WHERE session_id = ?1`, sessionID, atMs); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(fmt.Sprintf(`INSERT INTO schema_migrations(version, applied_at) VALUES (%[1]d, strftime('%%Y-%%m-%%dT%%H:%%M:%%fZ', 'now'));
PRAGMA user_version=%[1]d;`, messageWatermarkRevision)); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if unreadable > 0 {
		slog.Warn("message watermark migration skipped transcript rows it could not decode", "rows", unreadable)
	}
	return nil
}
