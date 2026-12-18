package store

import (
	"database/sql"
	"errors"
	"fmt"
)

type toolDetailKey struct {
	sessionID string
	stableID  string
}

// ToolDetailBackfillCursor carries the next key across empty pages. A nil
// input resumes from durable progress. A nil result ends the one-time scan.
type ToolDetailBackfillCursor struct {
	toolDetailKey
	emptyPages int
}

// IndexToolDetailsPage is called by the daemon's single tool detail task.
// Walk backwards from the old store's last key. Triggers cover both new
// and replaced rows on either side of the cursor.
func IndexToolDetailsPage(after *ToolDetailBackfillCursor) (*ToolDetailBackfillCursor, error) {
	r, err := openReader(DatabasePath())
	if err != nil {
		return nil, err
	}
	keys, next, err := readToolDetailPage(r, after)
	r.Close()
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	// Amortize progress-only commits across a batch of empty pages.
	// On restart at most 32 * 32 unmatched rows need rechecking.
	if len(keys) == 0 && next != nil {
		if after != nil {
			next.emptyPages = after.emptyPages
		}
		next.emptyPages++
		if next.emptyPages < retentionBatchItems {
			return next, nil
		}
		next.emptyPages = 0
	}
	return submitDatabaseWrite("index_tool_details", func(c *Connection) (*ToolDetailBackfillCursor, error) {
		return next, indexToolDetailKeys(c, keys, next)
	})
}

// Limit the source rows, not the matches. The lookahead may be the only
// eligible row in a long stretch of unrelated output.
var toolDetailPageSQL = fmt.Sprintf(`SELECT session_id, stable_id, `+toolDetailEligible+`
 FROM materialized_transcript_items AS i
 WHERE (session_id, stable_id) <= (?1, ?2)
 ORDER BY session_id DESC, stable_id DESC LIMIT ?3`, "i")

func readToolDetailPage(q Queryer, after *ToolDetailBackfillCursor) ([]toolDetailKey, *ToolDetailBackfillCursor, error) {
	if after == nil {
		after = &ToolDetailBackfillCursor{}
		err := q.QueryRow("SELECT session_id,stable_id FROM tool_detail_backfill WHERE singleton=1").Scan(&after.sessionID, &after.stableID)
		if err != nil {
			return nil, nil, err
		}
	}
	rows, err := q.Query(toolDetailPageSQL, after.sessionID, after.stableID, retentionBatchItems+1)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	var keys []toolDetailKey
	for i := 0; rows.Next(); i++ {
		var key toolDetailKey
		var eligible bool
		if err := rows.Scan(&key.sessionID, &key.stableID, &eligible); err != nil {
			return nil, nil, err
		}
		if i == retentionBatchItems {
			return keys, &ToolDetailBackfillCursor{toolDetailKey: key}, nil
		}
		if eligible {
			keys = append(keys, key)
		}
	}
	return keys, nil, rows.Err()
}

// Recheck the current row by key. A concurrent save already has its own
// pending ID, which a reader may be using to prepare a spill.
var indexToolDetailSQL = fmt.Sprintf(`INSERT INTO tool_detail_pending(session_id,stable_id,position,update_ordinal,item_kind)
 SELECT session_id,stable_id,position,update_ordinal,item_kind FROM materialized_transcript_items AS i
 WHERE session_id=?1 AND stable_id=?2 AND `+toolDetailEligible+`
 ON CONFLICT(session_id,stable_id) DO NOTHING`, "i")

func indexToolDetailKeys(c *Connection, keys []toolDetailKey, next *ToolDetailBackfillCursor) error {
	tx, err := c.BeginWith(TransactionImmediate)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, key := range keys {
		if _, err := tx.Exec(indexToolDetailSQL, key.sessionID, key.stableID); err != nil {
			return err
		}
	}
	if next == nil {
		_, err = tx.Exec("DELETE FROM tool_detail_backfill WHERE singleton=1")
	} else {
		_, err = tx.Exec("UPDATE tool_detail_backfill SET session_id=?1,stable_id=?2 WHERE singleton=1", next.sessionID, next.stableID)
	}
	if err != nil {
		return err
	}
	return tx.Commit()
}
