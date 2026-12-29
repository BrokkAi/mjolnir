package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"sync"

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

// WorkEndedAtMs is when the daemon saw the work up to CompletedOrdinal end, on
// the daemon's clock, unlike CompletedAtMs, which is the worker's. It is never
// before the end. It means nothing for an armed row, whose work goes on.
func (r *WorkCompleteRow) WorkEndedAtMs() int64 {
	if r.IdleSinceMs != 0 {
		return r.IdleSinceMs
	}
	// A completion that opened no episode has only the time it was decided.
	return r.UpdatedAtMs
}

// WorkCompleteSessionFact is read under the same write lock as transitions.
type WorkCompleteSessionFact struct {
	State             core.SessionState
	Archived          bool
	FailureGeneration uint64
	DecisionsEpoch    uint64
}

func loadWorkCompleteSessionFactsWith(tx *Transaction) (map[string]WorkCompleteSessionFact, error) {
	return scanWorkCompleteSessionFacts(tx.Query(`SELECT s.session_id,s.state,s.archived,s.failure_generation,s.decisions_epoch FROM sessions s`))
}

// loadWorkCompleteSessionFactsFor reads the facts of the named sessions by
// primary key. A session that does not exist has no entry.
func loadWorkCompleteSessionFactsFor(tx *Transaction, encodedIDs string) (map[string]WorkCompleteSessionFact, error) {
	return scanWorkCompleteSessionFacts(tx.Query(`SELECT session_id,state,archived,failure_generation,decisions_epoch FROM sessions WHERE session_id IN (SELECT value FROM json_each(?1))`, encodedIDs))
}

func scanWorkCompleteSessionFacts(rows *sql.Rows, err error) (map[string]WorkCompleteSessionFact, error) {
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
	return scanWorkCompleteStates(q.Query(`SELECT session_id,state,episode_id,completed_ordinal,completed_at_ms,idle_since_ms,armed_at_ms,updated_at_ms,reply_id FROM session_work_complete`))
}

// loadWorkCompleteStatesFor reads the rows of the named sessions by primary key.
func loadWorkCompleteStatesFor(q Queryer, encodedIDs string) (map[string]WorkCompleteRow, error) {
	return scanWorkCompleteStates(q.Query(`SELECT session_id,state,episode_id,completed_ordinal,completed_at_ms,idle_since_ms,armed_at_ms,updated_at_ms,reply_id FROM session_work_complete WHERE session_id IN (SELECT value FROM json_each(?1))`, encodedIDs))
}

func scanWorkCompleteStates(rows *sql.Rows, err error) (map[string]WorkCompleteRow, error) {
	if err != nil {
		return nil, err
	}
	result := make(map[string]WorkCompleteRow)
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
	return reconcileWorkComplete(nil, reconcile, loadAllWorkComplete)
}

// ReconcileWorkCompleteForSessions is ReconcileWorkComplete for the named
// sessions: it reads only their rows and facts, by primary key, under the same
// write lock. A session with no row or no session record has no entry.
func ReconcileWorkCompleteForSessions(sessionIDs []string, reconcile func(map[string]WorkCompleteRow, map[string]WorkCompleteSessionFact) ([]WorkCompleteMutation, error)) (bool, error) {
	return reconcileWorkCompleteSessions(nil, sessionIDs, reconcile)
}

// Reconcile is ReconcileWorkComplete for a caller that keeps its own copy of
// the rows: it does not mark w for the changes it makes, only other watchers.
func (w *WorkCompleteWatcher) Reconcile(reconcile func(map[string]WorkCompleteRow, map[string]WorkCompleteSessionFact) ([]WorkCompleteMutation, error)) (bool, error) {
	return reconcileWorkComplete(w, reconcile, loadAllWorkComplete)
}

// ReconcileForSessions is ReconcileWorkCompleteForSessions that does not mark w.
func (w *WorkCompleteWatcher) ReconcileForSessions(sessionIDs []string, reconcile func(map[string]WorkCompleteRow, map[string]WorkCompleteSessionFact) ([]WorkCompleteMutation, error)) (bool, error) {
	return reconcileWorkCompleteSessions(w, sessionIDs, reconcile)
}

func loadAllWorkComplete(tx *Transaction) (map[string]WorkCompleteRow, map[string]WorkCompleteSessionFact, error) {
	current, err := loadWorkCompleteStatesWith(tx)
	if err != nil {
		return nil, nil, err
	}
	facts, err := loadWorkCompleteSessionFactsWith(tx)
	return current, facts, err
}

func reconcileWorkCompleteSessions(exclude *WorkCompleteWatcher, sessionIDs []string, reconcile func(map[string]WorkCompleteRow, map[string]WorkCompleteSessionFact) ([]WorkCompleteMutation, error)) (bool, error) {
	encoded, err := json.Marshal(sessionIDs)
	if err != nil {
		return false, err
	}
	return reconcileWorkComplete(exclude, reconcile, func(tx *Transaction) (map[string]WorkCompleteRow, map[string]WorkCompleteSessionFact, error) {
		current, err := loadWorkCompleteStatesFor(tx, string(encoded))
		if err != nil {
			return nil, nil, err
		}
		facts, err := loadWorkCompleteSessionFactsFor(tx, string(encoded))
		return current, facts, err
	})
}

func reconcileWorkComplete(exclude *WorkCompleteWatcher, reconcile func(map[string]WorkCompleteRow, map[string]WorkCompleteSessionFact) ([]WorkCompleteMutation, error), load func(*Transaction) (map[string]WorkCompleteRow, map[string]WorkCompleteSessionFact, error)) (bool, error) {
	return submitDatabaseWrite("work-complete transitions", func(conn *Connection) (bool, error) {
		tx, err := conn.BeginWith(TransactionImmediate)
		if err != nil {
			return false, err
		}
		defer tx.Rollback()
		current, facts, err := load(tx)
		if err != nil {
			return false, err
		}
		mutations, err := reconcile(current, facts)
		if err != nil {
			return false, err
		}
		var changedIDs []string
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
			if n > 0 {
				// An upsert names its session in the row.
				id := m.SessionID
				if !m.Delete {
					id = m.Row.SessionID
				}
				changedIDs = append(changedIDs, id)
			}
		}
		if err = tx.Commit(); err != nil {
			return false, err
		}
		if len(changedIDs) > 0 {
			decisionCardsWriteRevision.Add(1)
			markWorkCompleteChangedExcept(exclude, changedIDs...)
		}
		return len(changedIDs) > 0, nil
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
			markWorkCompleteChanged(sessionID)
		}
		return n > 0, nil
	})
}

// WorkCompleteWatcher collects the sessions whose session_work_complete row a
// store write changed since the last Take, so a reader that keeps a copy of the
// rows revisits only those. Every write path to the table marks the sessions it
// changed: ReconcileWorkComplete, DismissWorkComplete and the baseline reset a
// discard or a temporary stop makes. A session's registration or deletion
// shows in the committed sessions instead.
type WorkCompleteWatcher struct {
	mu      sync.Mutex
	changed map[string]struct{}
}

var workCompleteWatchers struct {
	mu  sync.Mutex
	set map[*WorkCompleteWatcher]struct{}
}

// NewWorkCompleteWatcher starts collecting from now. Close it when done.
func NewWorkCompleteWatcher() *WorkCompleteWatcher {
	w := &WorkCompleteWatcher{changed: map[string]struct{}{}}
	workCompleteWatchers.mu.Lock()
	defer workCompleteWatchers.mu.Unlock()
	if workCompleteWatchers.set == nil {
		workCompleteWatchers.set = map[*WorkCompleteWatcher]struct{}{}
	}
	workCompleteWatchers.set[w] = struct{}{}
	return w
}

// Close stops the collection.
func (w *WorkCompleteWatcher) Close() {
	workCompleteWatchers.mu.Lock()
	defer workCompleteWatchers.mu.Unlock()
	delete(workCompleteWatchers.set, w)
}

// Take returns the sessions marked since the last call and forgets them.
func (w *WorkCompleteWatcher) Take() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	ids := make([]string, 0, len(w.changed))
	for id := range w.changed {
		ids = append(ids, id)
	}
	clear(w.changed)
	return ids
}

// markWorkCompleteChanged runs on the writer goroutine. A mark made before
// its transaction commits is harmless: a reader that acts on it queues behind
// that transaction on the same writer and reads the committed outcome.
func markWorkCompleteChanged(sessionIDs ...string) {
	markWorkCompleteChangedExcept(nil, sessionIDs...)
}

// markWorkCompleteChangedExcept marks every watcher but exclude, the one whose
// owner made the change and already has its result.
func markWorkCompleteChangedExcept(exclude *WorkCompleteWatcher, sessionIDs ...string) {
	workCompleteWatchers.mu.Lock()
	defer workCompleteWatchers.mu.Unlock()
	for w := range workCompleteWatchers.set {
		if w == exclude {
			continue
		}
		w.mu.Lock()
		for _, id := range sessionIDs {
			w.changed[id] = struct{}{}
		}
		w.mu.Unlock()
	}
}
