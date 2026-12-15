package store

import (
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// SessionTrace is the retained, session-specific data visible in one store snapshot.
type SessionTrace struct {
	Frontier   *core.RelayCursor
	Events     []core.ApiEvent
	Transcript []TraceItem
	Notices    []TraceNotice
	CreatedAt  *time.Time
}

// TraceItem includes the cold frame location, if the transcript body was spilled.
type TraceItem struct {
	core.TranscriptItem
	Detail *ToolDetailFrame
}

// TraceNotice is a notice awaiting delivery to the session.
type TraceNotice struct {
	CreatedAtMs int64         `json:"created_at_ms"`
	CommandID   string        `json:"command_id"`
	Text        string        `json:"text"`
	Words       *l10n.Message `json:"-"`
}

// LoadSessionTrace reads retained events and transcript rows without modifying the store.
func LoadSessionTrace(path, sessionID string) (SessionTrace, error) {
	tx, done, err := openReadSnapshot(path)
	if err != nil {
		return SessionTrace{}, err
	}
	defer done()

	var trace SessionTrace
	trace.Frontier, err = materializedEventFrontier(tx, sessionID)
	if err != nil {
		return SessionTrace{}, err
	}
	var created string
	err = tx.QueryRow(`SELECT created_at FROM session_contexts WHERE session_id = ?1`, sessionID).Scan(&created)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return SessionTrace{}, err
	}
	if err == nil {
		parsed, err := time.Parse(time.RFC3339Nano, created)
		if err != nil {
			return SessionTrace{}, fmt.Errorf("parse session creation time %q: %w", created, err)
		}
		trace.CreatedAt = &parsed
	}

	trace.Events, err = valuesQueryMap(tx, `SELECT seq, session_id, recorded_at_ms, body
		FROM api_events WHERE session_id = ?1 ORDER BY seq`, []any{sessionID}, func(rows *sql.Rows) (core.ApiEvent, error) {
		var event core.ApiEvent
		var body string
		if err := rows.Scan(&event.Seq, &event.SessionID, &event.RecordedAtMs, &body); err != nil {
			return event, err
		}
		decoded, err := core.UnmarshalApiEventData([]byte(body))
		event.Event = decoded
		return event, err
	})
	if err != nil {
		return SessionTrace{}, err
	}

	trace.Transcript, err = valuesQueryMap(tx, `SELECT stable_id, position, latest_content_event_ordinal,
		created_at_ms, last_changed_at_ms, body_json, detail_offset, detail_len
		FROM materialized_transcript_items WHERE session_id = ?1 ORDER BY position, stable_id`, []any{sessionID}, func(rows *sql.Rows) (TraceItem, error) {
		var offset *uint64
		var length *uint32
		item, err := scanStoredTranscriptItem(func(dest ...any) error {
			return rows.Scan(append(dest, &offset, &length)...)
		}, sessionID)
		if err != nil {
			return TraceItem{}, err
		}
		result := TraceItem{TranscriptItem: *item}
		if (offset == nil) != (length == nil) {
			return TraceItem{}, fmt.Errorf("incomplete detail frame for transcript item %s", item.StableID)
		}
		if offset != nil {
			result.Detail = &ToolDetailFrame{Offset: *offset, Len: *length}
		}
		return result, nil
	})
	if err != nil {
		return SessionTrace{}, err
	}

	trace.Notices, err = valuesQueryMap(tx, `SELECT created_at_ms, command_id, text, words
		FROM session_notices WHERE session_id = ?1 ORDER BY created_at_ms, rowid`, []any{sessionID}, func(rows *sql.Rows) (TraceNotice, error) {
		var notice TraceNotice
		var words sql.NullString
		err := rows.Scan(&notice.CreatedAtMs, &notice.CommandID, &notice.Text, &words)
		notice.Words = decodeSessionNoticeWords(words)
		return notice, err
	})
	if err != nil {
		return SessionTrace{}, err
	}
	return trace, nil
}
