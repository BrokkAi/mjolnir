package store

import (
	"errors"
	"os"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

type WorkCompleteState string

const (
	WorkCompleteStateArmed     WorkCompleteState = "armed"
	WorkCompleteStateOpen      WorkCompleteState = "open"
	WorkCompleteStateDismissed WorkCompleteState = "dismissed"
)

type WorkCompleteRow struct {
	ReplyID          string
	SessionID        string
	State            WorkCompleteState
	EpisodeID        string
	CompletedOrdinal uint64
	CompletedAtMs    int64
	IdleSinceMs      int64
	ArmedAtMs        int64
	UpdatedAtMs      int64
}

// WorkCompleteSessionFact is read under the same write lock as transitions.
type WorkCompleteSessionFact struct {
	State             core.SessionState
	Archived          bool
	FailureGeneration uint64
	DecisionsEpoch    uint64
}

func loadWorkCompleteSessionFactsWith(tx *Transaction) (map[string]WorkCompleteSessionFact, error) {
	rows, err := tx.Query(`SELECT s.session_id,s.state,s.archived,s.failure_generation,s.decisions_epoch FROM sessions s`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	facts := make(map[string]WorkCompleteSessionFact)
	for rows.Next() {
		var id, state string
		var fact WorkCompleteSessionFact
		if err = rows.Scan(&id, &state, &fact.Archived, &fact.FailureGeneration, &fact.DecisionsEpoch); err != nil {
			return nil, err
		}
		fact.State = storedSessionState(state)
		facts[id] = fact
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	return facts, nil
}

type WorkCompleteMutation struct {
	Delete    bool
	SessionID string
	Row       WorkCompleteRow
}

func LoadWorkCompleteStates() (map[string]WorkCompleteRow, error) {
	result := make(map[string]WorkCompleteRow)
	path := DatabasePath()
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return result, nil
	}
	conn, err := openReader(path)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	return loadWorkCompleteStatesWith(conn)
}

func loadWorkCompleteStatesWith(q Queryer) (map[string]WorkCompleteRow, error) {
	result := make(map[string]WorkCompleteRow)
	rows, err := q.Query(`SELECT session_id,state,episode_id,completed_ordinal,completed_at_ms,idle_since_ms,armed_at_ms,updated_at_ms,reply_id FROM session_work_complete`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var row WorkCompleteRow
		if err := rows.Scan(&row.SessionID, &row.State, &row.EpisodeID, &row.CompletedOrdinal, &row.CompletedAtMs, &row.IdleSinceMs, &row.ArmedAtMs, &row.UpdatedAtMs, &row.ReplyID); err != nil {
			return nil, err
		}
		result[row.SessionID] = row
	}
	return result, rows.Err()
}

func LoadOpenWorkCompleteNotices() (map[string]core.WorkCompleteNotice, error) {
	rows, err := LoadWorkCompleteStates()
	if err != nil {
		return nil, err
	}
	notices := make(map[string]core.WorkCompleteNotice)
	for id, row := range rows {
		if row.State == WorkCompleteStateOpen {
			notices[id] = core.WorkCompleteNotice{ReplyID: row.ReplyID, EpisodeID: row.EpisodeID, CompletedOrdinal: row.CompletedOrdinal, CompletedAtMs: row.CompletedAtMs, IdleSinceMs: row.IdleSinceMs}
		}
	}
	return notices, nil
}

func ApplyWorkCompleteTransitions(mutations []WorkCompleteMutation) (bool, error) {
	return ReconcileWorkComplete(func(_ map[string]WorkCompleteRow, _ map[string]WorkCompleteSessionFact) ([]WorkCompleteMutation, error) {
		return mutations, nil
	})
}

// ReconcileWorkComplete reads and applies transitions under the same write lock
// as dismissal, so no decision can overwrite a dismissal from an older read.
func ReconcileWorkComplete(reconcile func(map[string]WorkCompleteRow, map[string]WorkCompleteSessionFact) ([]WorkCompleteMutation, error)) (bool, error) {
	return submitDatabaseWrite("work-complete transitions", func(conn *Connection) (bool, error) {
		tx, err := conn.BeginWith(TransactionImmediate)
		if err != nil {
			return false, err
		}
		defer tx.Rollback()
		current, err := loadWorkCompleteStatesWith(tx)
		if err != nil {
			return false, err
		}
		facts, err := loadWorkCompleteSessionFactsWith(tx)
		if err != nil {
			return false, err
		}
		mutations, err := reconcile(current, facts)
		if err != nil {
			return false, err
		}
		changed := false
		for _, m := range mutations {
			var resultResult interface{ RowsAffected() (int64, error) }
			if m.Delete {
				resultResult, err = tx.Exec(`DELETE FROM session_work_complete WHERE session_id=?`, m.SessionID)
			} else {
				r := m.Row
				resultResult, err = tx.Exec(`INSERT INTO session_work_complete(session_id,state,episode_id,completed_ordinal,completed_at_ms,idle_since_ms,armed_at_ms,updated_at_ms,reply_id) VALUES (?,?,?,?,?,?,?,?,?) ON CONFLICT(session_id) DO UPDATE SET state=excluded.state,episode_id=excluded.episode_id,completed_ordinal=excluded.completed_ordinal,completed_at_ms=excluded.completed_at_ms,idle_since_ms=excluded.idle_since_ms,armed_at_ms=excluded.armed_at_ms,updated_at_ms=excluded.updated_at_ms,reply_id=excluded.reply_id WHERE (state,episode_id,completed_ordinal,completed_at_ms,idle_since_ms,armed_at_ms,updated_at_ms,reply_id) IS NOT (excluded.state,excluded.episode_id,excluded.completed_ordinal,excluded.completed_at_ms,excluded.idle_since_ms,excluded.armed_at_ms,excluded.updated_at_ms,excluded.reply_id)`, r.SessionID, r.State, r.EpisodeID, r.CompletedOrdinal, r.CompletedAtMs, r.IdleSinceMs, r.ArmedAtMs, r.UpdatedAtMs, r.ReplyID)
			}
			if err != nil {
				return false, err
			}
			n, err := resultResult.RowsAffected()
			if err != nil {
				return false, err
			}
			changed = changed || n > 0
		}
		if err = tx.Commit(); err != nil {
			return false, err
		}
		if changed {
			decisionCardsWriteRevision.Add(1)
		}
		return changed, nil
	})
}

func DismissWorkComplete(sessionID, episodeID string, nowMs int64) (bool, error) {
	return submitDatabaseWrite("dismiss work-complete", func(conn *Connection) (bool, error) {
		result, err := conn.Exec(`UPDATE session_work_complete SET state='dismissed',updated_at_ms=? WHERE session_id=? AND episode_id=? AND state='open'`, nowMs, sessionID, episodeID)
		if err != nil {
			return false, err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return false, err
		}
		if n > 0 {
			decisionCardsWriteRevision.Add(1)
		}
		return n > 0, nil
	})
}

// DismissWorkCompleteByReply clears only the open episode pinned to replyID.
func DismissWorkCompleteByReply(sessionID, replyID string, nowMs int64) (bool, error) {
	return submitDatabaseWrite("dismiss work-complete by reply", func(conn *Connection) (bool, error) {
		result, err := conn.Exec(`UPDATE session_work_complete SET state='dismissed',updated_at_ms=? WHERE session_id=? AND reply_id=? AND reply_id<>'' AND state='open'`, nowMs, sessionID, replyID)
		if err != nil {
			return false, err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return false, err
		}
		if n > 0 {
			decisionCardsWriteRevision.Add(1)
		}
		return n > 0, nil
	})
}
