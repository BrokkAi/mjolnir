package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func migrateActivityFeed(c *Connection) error {
	tx, err := c.BeginWith(TransactionImmediate)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	_, err = tx.Exec(fmt.Sprintf(`
CREATE TABLE IF NOT EXISTS activity_read_frontier (
 id INTEGER PRIMARY KEY CHECK(id=1), revision INTEGER NOT NULL,
 read_through_seq INTEGER NOT NULL, high_water_seq INTEGER NOT NULL, evicted_through_seq INTEGER NOT NULL
) STRICT;
INSERT OR IGNORE INTO activity_read_frontier(id,revision,read_through_seq,high_water_seq,evicted_through_seq) VALUES (1,1,0,0,0);
CREATE TABLE IF NOT EXISTS session_activity_cutoffs (
 session_id TEXT PRIMARY KEY REFERENCES sessions(session_id) ON DELETE CASCADE,
 important_read_through_ordinal INTEGER NOT NULL
) STRICT;
INSERT OR IGNORE INTO session_activity_cutoffs(session_id,important_read_through_ordinal) SELECT session_id,viewed_through_event_ordinal FROM sessions WHERE viewed_through_event_ordinal>0;
CREATE TABLE IF NOT EXISTS activity_feed_entries (
 seq INTEGER PRIMARY KEY, state TEXT NOT NULL, event_key TEXT NOT NULL UNIQUE, entry_json TEXT NOT NULL
) STRICT;
INSERT INTO schema_migrations(version,applied_at) VALUES (%[1]d,strftime('%%Y-%%m-%%dT%%H:%%M:%%fZ','now'));
PRAGMA user_version=%[1]d;`, activityFrontierRevision))
	if err != nil {
		return err
	}
	return tx.Commit()
}

func migrateLegacyActivityReceipts(c *Connection) error {
	tx, err := c.BeginWith(TransactionImmediate)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	present, err := tableHasColumn(tx, "session_activity_cutoffs", "legacy_important_ordinal")
	if err != nil {
		return err
	}
	if !present {
		if _, err = tx.Exec(`ALTER TABLE session_activity_cutoffs ADD COLUMN legacy_important_ordinal INTEGER NOT NULL DEFAULT 0;
 UPDATE session_activity_cutoffs SET legacy_important_ordinal=(SELECT viewed_through_event_ordinal FROM sessions WHERE sessions.session_id=session_activity_cutoffs.session_id),important_read_through_ordinal=0;
 INSERT OR IGNORE INTO session_activity_cutoffs SELECT session_id,0,viewed_through_event_ordinal FROM sessions WHERE viewed_through_event_ordinal>0;`); err != nil {
			return err
		}
	}
	if _, err = tx.Exec(fmt.Sprintf(`INSERT INTO schema_migrations(version,applied_at) VALUES (%[1]d,strftime('%%Y-%%m-%%dT%%H:%%M:%%fZ','now'));
 PRAGMA user_version=%[1]d;`, activityLegacyRevision)); err != nil {
		return err
	}
	return tx.Commit()
}

// Start with responses made after upgrade. A response is immutable, so
// recording the card sequence with the feed avoids replay after eviction.
func migrateActivityResponses(c *Connection) error {
	tx, err := c.BeginWith(TransactionImmediate)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	present, err := tableHasColumn(tx, "decision_cards", "created_seq")
	if err != nil {
		return err
	}
	if !present {
		if _, err = tx.Exec(`ALTER TABLE decision_cards ADD COLUMN created_seq INTEGER NOT NULL DEFAULT 0;
 CREATE INDEX idx_decision_created_seq ON decision_cards(created_seq);`); err != nil {
			return err
		}
	}
	present, err = tableHasColumn(tx, "activity_read_frontier", "decision_seq")
	if err != nil {
		return err
	}
	if !present {
		if _, err = tx.Exec(`ALTER TABLE activity_read_frontier ADD COLUMN decision_seq INTEGER NOT NULL DEFAULT 0;
 UPDATE activity_read_frontier SET decision_seq=(SELECT seq FROM decision_card_sequence WHERE singleton=1);`); err != nil {
			return err
		}
	}
	if _, err = tx.Exec(fmt.Sprintf(`CREATE TABLE IF NOT EXISTS activity_native_arrivals (
 seq INTEGER PRIMARY KEY AUTOINCREMENT, owner TEXT NOT NULL, source TEXT NOT NULL,
 generation INTEGER NOT NULL, request TEXT NOT NULL, raised INTEGER, message TEXT
 ) STRICT;
 INSERT INTO schema_migrations(version,applied_at) VALUES (%[1]d,strftime('%%Y-%%m-%%dT%%H:%%M:%%fZ','now'));
 PRAGMA user_version=%[1]d;`, activityResponsesRevision)); err != nil {
		return err
	}
	return tx.Commit()
}

// The native store publishes complete snapshots, including on unrelated
// changes. Emit each request when its ID first enters the pending set.
// Closing the newest request cannot re-emit another one still pending.
func recordNativeArrivals(tx *Transaction, old, next *core.NativeAgentSummary, through int64) (int64, error) {
	if next == nil || len(next.PendingInputs) == 0 || next.Agent.State != core.NativeAgentStateRunning {
		return through, nil
	}
	held := map[string]bool{}
	if old != nil && old.GenerationOrdinal == next.GenerationOrdinal {
		for _, input := range old.PendingInputs {
			held[input.ID] = true
		}
	}
	for _, input := range next.PendingInputs {
		if held[input.ID] {
			continue
		}
		if err := tx.QueryRow(`INSERT INTO activity_native_arrivals(owner,source,generation,request,raised,message) VALUES(?,?,?,?,?,?) RETURNING seq`,
			next.Agent.OwnerSessionID, next.Agent.ViewID(), next.GenerationOrdinal, input.ID, input.RaisedAtMs, input.Message).Scan(&through); err != nil {
			return through, err
		}
	}
	return through, nil
}

type NativeArrival struct {
	Owner, Source, Request, Message string
	Generation                      uint64
	Raised                          int64
}

func LoadNativeArrivals(after, through int64) ([]NativeArrival, error) {
	c, done, err := openReadSnapshot(DatabasePath())
	if err != nil {
		return nil, err
	}
	defer done()
	return nativeArrivals(c, after, through)
}

func nativeArrivals(q Queryer, after, through int64) ([]NativeArrival, error) {
	rows, err := q.Query(`SELECT owner,source,generation,request,coalesce(raised,0),coalesce(message,'') FROM activity_native_arrivals WHERE seq>? AND seq<=? ORDER BY seq`, after, through)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []NativeArrival
	for rows.Next() {
		var a NativeArrival
		if err := rows.Scan(&a.Owner, &a.Source, &a.Generation, &a.Request, &a.Raised, &a.Message); err != nil {
			return nil, err
		}
		result = append(result, a)
	}
	return result, rows.Err()
}

func LoadDecisionActivity(after, through int64) ([]core.ActivityFeedEntry, error) {
	c, done, err := openReadSnapshot(DatabasePath())
	if err != nil {
		return nil, err
	}
	defer done()
	return decisionActivity(c, after, through)
}

func decisionActivity(q Queryer, after, through int64) ([]core.ActivityFeedEntry, error) {
	// The creation sequence never changes. Read both ends of the card
	// in commit order, including cards already closed at the first capture.
	rows, err := q.Query(`SELECT session_id,decision_id,at_ms,headline,card_kind,response_kind,choice,note,options FROM (
 SELECT session_id,decision_id,created_at_ms AS at_ms,headline,kind AS card_kind,'' AS response_kind,'' AS choice,'' AS note,'[]' AS options,created_seq AS seq
 FROM decision_cards WHERE created_seq>?1 AND created_seq<=?2
 UNION ALL
 SELECT session_id,decision_id,resolved_at_ms,headline,kind,response_kind,chosen_option_id,response_note,options_json,change_seq
 FROM decision_cards WHERE change_seq>?1 AND change_seq<=?2 AND status='answered'
 ) ORDER BY seq`, after, through)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var entries []core.ActivityFeedEntry
	for rows.Next() {
		var response core.ActivityResponseContent
		entry := core.ActivityFeedEntry{Kind: core.ActivityResponse, Response: &response}
		var cardKind core.DecisionCardKind
		var kind core.DecisionResponseKind
		var options string
		if err := rows.Scan(&entry.SessionID, &entry.DecisionID, &entry.CreatedAtMs, &entry.Headline, &cardKind, &kind, &response.Choice, &response.Note, &options); err != nil {
			return nil, err
		}
		entry.ReviewCheckin = cardKind == core.DecisionCardKindReviewCheckin
		if kind == "" {
			entry.Kind = core.ActivityDecision
			entry.Response = nil
		}
		response.Dismissed = kind == core.DecisionResponseKindDismiss
		if response.Choice != "" {
			var choices []core.DecisionOption
			if err := json.Unmarshal([]byte(options), &choices); err != nil {
				return nil, err
			}
			for _, o := range choices {
				if o.ID == response.Choice {
					response.Choice = o.Label
					break
				}
			}
		}
		entries = append(entries, entry)
	}
	return entries, rows.Err()
}

func migrateActivityDismissedReplies(c *Connection) error {
	tx, err := c.BeginWith(TransactionImmediate)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	_, err = tx.Exec(fmt.Sprintf(`CREATE TABLE IF NOT EXISTS activity_dismissed_replies (
 session_id TEXT NOT NULL REFERENCES sessions(session_id) ON DELETE CASCADE,
 reply_id TEXT NOT NULL, PRIMARY KEY(session_id,reply_id)
 ) STRICT;
 INSERT INTO schema_migrations(version,applied_at) VALUES (%[1]d,strftime('%%Y-%%m-%%dT%%H:%%M:%%fZ','now'));
 PRAGMA user_version=%[1]d;`, activityDismissedRepliesRevision))
	if err != nil {
		return err
	}
	return tx.Commit()
}

type ActivityRowState string

const (
	ActivityRetained   ActivityRowState = "retained"
	ActivityEvicted    ActivityRowState = "evicted"
	ActivitySuppressed ActivityRowState = "suppressed"
)

type ActivityRow struct {
	core.ActivityFeedEntry
	State ActivityRowState
}

// ActivityState includes tombstones for live events outside the visible window.
// The daemon publishes only retained rows. Never mutate a committed snapshot.
type ActivityState struct {
	DismissedReplies                                          map[string]map[string]struct{}
	NativeSeq                                                 int64 // in-memory cursor, consumed rows are deleted in the same commit
	DecisionSeq                                               int64
	LegacyImportant                                           map[string]uint64
	Revision, ReadThroughSeq, HighWaterSeq, EvictedThroughSeq uint64
	Rows                                                      map[string]ActivityRow
	Cutoffs                                                   map[string]uint64
}

func LoadActivityState() (*ActivityState, error) {
	path := DatabasePath()
	c, done, err := openReadSnapshot(path)
	if err != nil {
		return nil, err
	}
	defer done()
	return loadActivityState(c)
}

func loadActivityState(q Queryer) (*ActivityState, error) {
	s := &ActivityState{DismissedReplies: map[string]map[string]struct{}{}, LegacyImportant: map[string]uint64{}, Rows: make(map[string]ActivityRow), Cutoffs: make(map[string]uint64)}
	if err := q.QueryRow("SELECT revision,read_through_seq,high_water_seq,evicted_through_seq,decision_seq FROM activity_read_frontier WHERE id=1").Scan(&s.Revision, &s.ReadThroughSeq, &s.HighWaterSeq, &s.EvictedThroughSeq, &s.DecisionSeq); err != nil {
		return nil, err
	}
	dismissed, err := q.Query("SELECT session_id,reply_id FROM activity_dismissed_replies")
	if err != nil {
		return nil, err
	}
	for dismissed.Next() {
		var sid, reply string
		if err := dismissed.Scan(&sid, &reply); err != nil {
			dismissed.Close()
			return nil, err
		}
		if s.DismissedReplies[sid] == nil {
			s.DismissedReplies[sid] = map[string]struct{}{}
		}
		s.DismissedReplies[sid][reply] = struct{}{}
	}
	if err := dismissed.Err(); err != nil {
		dismissed.Close()
		return nil, err
	}
	dismissed.Close()

	cutoffs, err := q.Query("SELECT session_id,important_read_through_ordinal,legacy_important_ordinal FROM session_activity_cutoffs")
	if err != nil {
		return nil, err
	}
	defer cutoffs.Close()
	for cutoffs.Next() {
		var id string
		var ordinal, legacy uint64
		if err := cutoffs.Scan(&id, &ordinal, &legacy); err != nil {
			return nil, err
		}
		if ordinal > 0 {
			s.Cutoffs[id] = ordinal
		}
		if legacy > 0 {
			s.LegacyImportant[id] = legacy
		}
	}
	if err := cutoffs.Err(); err != nil {
		return nil, err
	}
	rows, err := q.Query("SELECT event_key,state,entry_json FROM activity_feed_entries")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var key, data string
		var r ActivityRow
		if err := rows.Scan(&key, &r.State, &data); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(data), &r.ActivityFeedEntry); err != nil {
			return nil, err
		}
		switch r.State {
		case ActivityRetained, ActivityEvicted, ActivitySuppressed:
		default:
			return nil, fmt.Errorf("invalid Activity state %q", r.State)
		}
		switch r.Kind {
		case core.ActivityLaunch, core.ActivityDecision, core.ActivityForm, core.ActivityFailure, core.ActivityWorkComplete:
		case core.ActivityResponse:
			if r.Response == nil {
				return nil, errors.New("missing Activity decision response")
			}
		case core.ActivityCompletion:
			if r.Completion == nil {
				return nil, errors.New("missing Activity completion")
			}
		default:
			return nil, fmt.Errorf("invalid Activity kind %q", r.Kind)
		}
		s.Rows[key] = r
	}
	return s, rows.Err()
}

// CommitActivity writes only changed references. The revision comparison fences
// stale snapshots, including a read racing a newly reconciled batch.
func CommitActivity(before, after *ActivityState) error {
	_, err := submitDatabaseWrite("update Activity", func(c *Connection) (struct{}, error) {
		return struct{}{}, commitActivity(c, before, after)
	})
	return err
}

func commitActivity(c *Connection, before, after *ActivityState) error {
	tx, err := c.BeginWith(TransactionImmediate)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := commitActivityInTx(tx, before, after); err != nil {
		return err
	}
	return tx.Commit()
}

func commitActivityInTx(tx *Transaction, before, after *ActivityState) error {
	result, err := tx.Exec(`UPDATE activity_read_frontier SET revision=revision+1,read_through_seq=?,high_water_seq=?,evicted_through_seq=?,decision_seq=? WHERE id=1 AND revision=?`, after.ReadThroughSeq, after.HighWaterSeq, after.EvictedThroughSeq, after.DecisionSeq, before.Revision)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 || after.Revision != before.Revision+1 {
		return errors.New("stale Activity revision")
	}
	if after.NativeSeq > before.NativeSeq {
		if _, err := tx.Exec("DELETE FROM activity_native_arrivals WHERE seq<=?", after.NativeSeq); err != nil {
			return err
		}
	}
	// A reused slot moves its prior event to a history key at the
	// same sequence. Free all changed slots before inserting either row.
	for k, previous := range before.Rows {
		if next, ok := after.Rows[k]; !ok || next.Seq != previous.Seq {
			if _, err := tx.Exec("DELETE FROM activity_feed_entries WHERE event_key=?", k); err != nil {
				return err
			}
		}
	}
	for k, r := range after.Rows {
		if old, ok := before.Rows[k]; ok && (old == r || reflect.DeepEqual(old, r)) {
			continue
		}
		entry := r.ActivityFeedEntry
		if r.State != ActivityRetained {
			entry.FormMessage = nil
		}
		data, err := json.Marshal(entry)
		if err != nil {
			return err
		}
		if _, err = tx.Exec(`INSERT INTO activity_feed_entries(seq,state,event_key,entry_json) VALUES (?,?,?,?)
 ON CONFLICT(event_key) DO UPDATE SET seq=excluded.seq,state=excluded.state,entry_json=excluded.entry_json`, r.Seq, r.State, k, string(data)); err != nil {
			return err
		}
	}
	for id, ordinal := range after.Cutoffs {
		if ordinal <= before.Cutoffs[id] {
			continue
		}
		// The session may have been removed since the runtime snapshot.
		if _, err := tx.Exec(`INSERT INTO session_activity_cutoffs(session_id,important_read_through_ordinal) SELECT session_id,? FROM sessions WHERE session_id=?
 ON CONFLICT(session_id) DO UPDATE SET important_read_through_ordinal=excluded.important_read_through_ordinal`, ordinal, id); err != nil {
			return err
		}
	}
	for sid, replies := range before.DismissedReplies {
		for reply := range replies {
			if _, ok := after.DismissedReplies[sid][reply]; !ok {
				if _, err := tx.Exec("DELETE FROM activity_dismissed_replies WHERE session_id=? AND reply_id=?", sid, reply); err != nil {
					return err
				}
			}
		}
	}
	for sid, replies := range after.DismissedReplies {
		for reply := range replies {
			if _, ok := before.DismissedReplies[sid][reply]; !ok {
				if _, err := tx.Exec("INSERT OR IGNORE INTO activity_dismissed_replies(session_id,reply_id) SELECT session_id,? FROM sessions WHERE session_id=?", reply, sid); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// DismissPriorityReply commits Activity and matching work under one write lock.
func DismissPriorityReply(before, after *ActivityState, sessionID, replyID string, nowMs int64, publish func(bool)) (bool, error) {
	return submitDatabaseWrite("dismiss priority reply", func(c *Connection) (bool, error) {
		tx, err := c.BeginWith(TransactionImmediate)
		if err != nil {
			return false, err
		}
		defer tx.Rollback()
		if after != nil {
			if err := commitActivityInTx(tx, before, after); err != nil {
				return false, err
			}
		}
		result, err := tx.Exec(`UPDATE session_work_complete SET state='dismissed',updated_at_ms=? WHERE session_id=? AND reply_id=? AND reply_id<>'' AND state='open'`, nowMs, sessionID, replyID)
		if err != nil {
			return false, err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return false, err
		}
		if err = tx.Commit(); err != nil {
			return false, err
		}
		changed := n > 0
		if publish != nil {
			publish(changed)
		} else if changed {
			BumpDecisionCardsWriteRevision()
		}
		return changed, nil
	})
}
