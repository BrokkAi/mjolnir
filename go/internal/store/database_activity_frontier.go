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
INSERT OR IGNORE INTO activity_read_frontier VALUES (1,1,0,0,0);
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
	s := &ActivityState{LegacyImportant: map[string]uint64{}, Rows: make(map[string]ActivityRow), Cutoffs: make(map[string]uint64)}
	if err := q.QueryRow("SELECT revision,read_through_seq,high_water_seq,evicted_through_seq FROM activity_read_frontier WHERE id=1").Scan(&s.Revision, &s.ReadThroughSeq, &s.HighWaterSeq, &s.EvictedThroughSeq); err != nil {
		return nil, err
	}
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
		case core.ActivityDecision, core.ActivityForm, core.ActivityFailure, core.ActivityWorkComplete:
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
	result, err := tx.Exec(`UPDATE activity_read_frontier SET revision=revision+1,read_through_seq=?,high_water_seq=?,evicted_through_seq=? WHERE id=1 AND revision=?`, after.ReadThroughSeq, after.HighWaterSeq, after.EvictedThroughSeq, before.Revision)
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
		// Launch alerts live only for this daemon incarnation. Persist the
		// sequence advance, but never restore a reference without its alert.
		if r.Kind == core.ActivityLaunch {
			continue
		}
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
	return tx.Commit()
}
