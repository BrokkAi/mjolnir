// Port of mj-store/src/database/role_changes.rs.

package store

import (
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// SyncRoleAssignmentSnapshot records snapshot as the current role choices in
// the daemon's store, and the change from the previous ones when there was a
// previous snapshot that differs. The write is a job of the daemon's write
// lane, so it waits its turn behind the writes ahead of it instead of
// competing with them for the file's write lock.
func SyncRoleAssignmentSnapshot(snapshot *core.RoleAssignmentSnapshot, nowMs int64) (*core.RoleAssignmentChange, error) {
	return submitDatabaseWrite("sync_role_assignments", func(connection *Connection) (*core.RoleAssignmentChange, error) {
		return syncRoleAssignmentSnapshotOn(connection, snapshot, nowMs)
	})
}

func syncRoleAssignmentSnapshotOn(connection *Connection, snapshot *core.RoleAssignmentSnapshot, nowMs int64) (*core.RoleAssignmentChange, error) {
	tx, err := connection.BeginWith(TransactionImmediate)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var previous *string
	switch err := tx.QueryRow("SELECT snapshot_json FROM role_assignment_state WHERE id=1").Scan(&previous); {
	case errors.Is(err, sql.ErrNoRows):
		previous = nil
	case err != nil:
		return nil, err
	}
	var old *core.RoleAssignmentSnapshot
	if previous != nil {
		var decoded core.RoleAssignmentSnapshot
		if err := json.Unmarshal([]byte(*previous), &decoded); err != nil {
			return nil, err
		}
		old = &decoded
	}
	var summary string
	changed := false
	if old != nil {
		summary, changed = core.DiffRoleAssignments(old, snapshot)
	}
	if old == nil || !old.Equal(*snapshot) {
		encoded, err := core.SerdeJSON(snapshot)
		if err != nil {
			return nil, err
		}
		if _, err := tx.Exec("INSERT INTO role_assignment_state(id, snapshot_json, updated_at_ms) VALUES (1, ?1, ?2) ON CONFLICT(id) DO UPDATE SET snapshot_json=excluded.snapshot_json, updated_at_ms=excluded.updated_at_ms", string(encoded), nowMs); err != nil {
			return nil, err
		}
	}
	var change *core.RoleAssignmentChange
	if changed {
		result, err := tx.Exec("INSERT INTO role_assignment_changes(changed_at_ms, summary) VALUES (?1, ?2)", nowMs, summary)
		if err != nil {
			return nil, err
		}
		id, err := result.LastInsertId()
		if err != nil {
			return nil, err
		}
		change = &core.RoleAssignmentChange{ID: id, ChangedAtMs: nowMs, Summary: summary}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return change, nil
}

// LoadRoleAssignmentChanges is the recorded role changes from sinceMs
// through untilMs, oldest first.
func LoadRoleAssignmentChanges(sinceMs, untilMs int64) ([]core.RoleAssignmentChange, error) {
	return LoadRoleAssignmentChangesAt(DatabasePath(), sinceMs, untilMs)
}

func LoadRoleAssignmentChangesAt(path string, sinceMs, untilMs int64) ([]core.RoleAssignmentChange, error) {
	connection, err := openReader(path)
	if err != nil {
		return nil, err
	}
	defer connection.Close()
	tx, err := connection.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	return loadRoleAssignmentChangesTx(tx, sinceMs, untilMs)
}

func loadRoleAssignmentChangesTx(tx *Transaction, sinceMs, untilMs int64) ([]core.RoleAssignmentChange, error) {
	return valuesQueryMap(tx, "SELECT id, changed_at_ms, summary FROM role_assignment_changes WHERE changed_at_ms BETWEEN ?1 AND ?2 ORDER BY changed_at_ms, id",
		[]any{sinceMs, untilMs}, func(rows *sql.Rows) (core.RoleAssignmentChange, error) {
			var change core.RoleAssignmentChange
			err := rows.Scan(&change.ID, &change.ChangedAtMs, &change.Summary)
			return change, err
		})
}
