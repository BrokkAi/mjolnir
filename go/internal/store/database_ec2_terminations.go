package store

import (
	"cmp"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// ErrEc2TerminationConflict reports conflicting instance metadata for an
// already recorded terminated EC2 operation.
var ErrEc2TerminationConflict = errors.New("conflicting EC2 instance, region or account for terminated operation")

// Ec2TerminatedOperationRecord survives removal of the provisioning directory.
type Ec2TerminatedOperationRecord struct {
	Operation, InstanceID, Region, Account, TargetName, RecordedAt string
	ReplacementFenced                                              bool
}

func RecordEc2Termination(record Ec2TerminatedOperationRecord) error {
	if record.Operation == "" {
		return errors.New("EC2 termination requires an operation")
	}
	if record.RecordedAt == "" {
		record.RecordedAt = time.Now().UTC().Format(time.RFC3339Nano)
	}
	slot := databaseWriterSlot()
	slot.mu.Lock()
	writer := slot.writer
	slot.mu.Unlock()
	if writer != nil {
		_, err := DatabaseWriterExecute(writer, "record ec2 termination", func(c *Connection) (struct{}, error) {
			return struct{}{}, recordEc2TerminationWith(c, record)
		})
		return err
	}
	// Local mj ec2 destroy can also run before the first daemon startup.
	// One EC2 records root pairs with one store (see #2515 for shared MJ_CONFIG_DIR),
	// so when this store has no database yet, no sessions here reference the operation.
	path := DatabasePath()
	if _, err := os.Stat(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	c, err := open(path)
	if err != nil {
		return err
	}
	defer c.Close()
	return recordEc2TerminationWith(c, record)
}

func recordEc2TerminationWith(c *Connection, record Ec2TerminatedOperationRecord) error {
	// Serialize the identity check and enrichment across CLI and daemon writers.
	tx, err := c.BeginWith(TransactionImmediate)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	old, found, err := loadEc2TerminatedOperationWith(tx, record.Operation)
	if err != nil {
		return err
	}
	// Cancellation can release a replacement before termination is recorded.
	if !old.ReplacementFenced && !record.ReplacementFenced {
		live, err := liveReleasedEc2Operations(tx, record.Operation)
		if err != nil {
			return err
		}
		record.ReplacementFenced = len(live) > 0
	}
	if !found {
		_, err = tx.Exec(`INSERT INTO ec2_terminated_operations(operation,instance_id,region,account,target_name,recorded_at,replacement_fenced) VALUES (?,?,?,?,?,?,?)`, record.Operation, record.InstanceID, record.Region, record.Account, record.TargetName, record.RecordedAt, record.ReplacementFenced)
	} else {
		conflicts := func(a, b string) bool { return a != "" && b != "" && a != b }
		if conflicts(old.InstanceID, record.InstanceID) || conflicts(old.Region, record.Region) || conflicts(old.Account, record.Account) {
			return fmt.Errorf("%w %s", ErrEc2TerminationConflict, record.Operation)
		}
		enriched := old
		enriched.ReplacementFenced = old.ReplacementFenced || record.ReplacementFenced
		enriched.InstanceID = cmp.Or(old.InstanceID, record.InstanceID)
		enriched.Region = cmp.Or(old.Region, record.Region)
		enriched.Account = cmp.Or(old.Account, record.Account)
		enriched.TargetName = cmp.Or(old.TargetName, record.TargetName)
		if enriched != old {
			_, err = tx.Exec(`UPDATE ec2_terminated_operations SET instance_id=?, region=?, account=?, target_name=?, replacement_fenced=? WHERE operation=?`, enriched.InstanceID, enriched.Region, enriched.Account, enriched.TargetName, enriched.ReplacementFenced, record.Operation)
		}
	}
	if err != nil {
		return err
	}
	return tx.Commit()
}

func loadEc2TerminatedOperationWith(c Queryer, operation string) (Ec2TerminatedOperationRecord, bool, error) {
	var record Ec2TerminatedOperationRecord
	err := c.QueryRow(`SELECT operation,instance_id,region,account,target_name,recorded_at,replacement_fenced FROM ec2_terminated_operations WHERE operation=?`, operation).Scan(&record.Operation, &record.InstanceID, &record.Region, &record.Account, &record.TargetName, &record.RecordedAt, &record.ReplacementFenced)
	if errors.Is(err, sql.ErrNoRows) {
		return Ec2TerminatedOperationRecord{}, false, nil
	}
	return record, err == nil, err
}

func LoadEc2TerminatedOperation(operation string) (Ec2TerminatedOperationRecord, bool, error) {
	var zero Ec2TerminatedOperationRecord
	if operation == "" {
		return zero, false, nil
	}
	path := DatabasePath()
	// A snapshot reader can bootstrap a missing database in test fixtures.
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return zero, false, nil
	}
	tx, done, err := openReadSnapshot(path)
	if errors.Is(err, os.ErrNotExist) {
		return zero, false, nil
	}
	if err != nil {
		return zero, false, err
	}
	defer done()
	return loadEc2TerminatedOperationWith(tx, operation)
}

func IsEc2OperationTerminated(operation string) (bool, error) {
	_, found, err := LoadEc2TerminatedOperation(operation)
	return found, err
}

type Ec2BlockingSession struct {
	SessionID string
	Title     string
	State     core.SessionState
}

// ListBlockingSessionsForEc2Operation checks recorded placements, since a
// replacement can share the target name while using a different managed key.
func ListBlockingSessionsForEc2Operation(operation string, instanceID *string) ([]Ec2BlockingSession, error) {
	if operation == "" && (instanceID == nil || *instanceID == "") {
		return nil, nil
	}
	path := DatabasePath()
	if _, err := os.Stat(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	c, err := openReader(path)
	if err != nil {
		return nil, err
	}
	defer c.Close()
	// Provisioning can precede a target row. Older borrowers inherit the
	// environment runtime. Check outstanding worker leases independently.
	rows, err := c.Query(`SELECT s.session_id, s.title, s.state, t.session_id IS NOT NULL,
        coalesce(s.target_runtime_json, json_extract(e.placement_json, '$.runtime')),
        coalesce(w.runtime_json, json_extract(we.placement_json, '$.runtime')), (t.kind='aws-ec2' AND t.resource_id=?1) OR (w.kind='aws-ec2' AND w.resource_id=?1)
    FROM sessions s
    LEFT JOIN session_targets t USING(session_id)
    LEFT JOIN environment_bindings b USING(session_id)
    LEFT JOIN environments e ON e.environment_id=b.environment_id AND e.phase!='reclaimed'
    LEFT JOIN (environment_workers w JOIN environments we
        ON we.environment_id=w.environment_id AND we.phase!='reclaimed')
        ON w.worker_session_id=s.session_id
    ORDER BY s.session_id`, instanceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []Ec2BlockingSession
	for rows.Next() {
		var session Ec2BlockingSession
		var hasTarget bool
		var matchesInstance sql.NullBool
		var placement, worker *string
		if err := rows.Scan(&session.SessionID, &session.Title, &session.State, &hasTarget, &placement, &worker, &matchesInstance); err != nil {
			return nil, err
		}
		if len(result) > 0 && result[len(result)-1].SessionID == session.SessionID {
			continue
		}
		blocks := session.State.IsActive()
		if session.State == core.SessionStateStopped || session.State == core.SessionStateError {
			blocks = hasTarget
		}
		if !blocks {
			continue
		}
		if instanceID != nil && *instanceID != "" && matchesInstance.Bool {
			result = append(result, session)
			continue
		}
		for _, raw := range []*string{placement, worker} {
			if raw == nil || operation == "" {
				continue
			}
			var runtime core.TargetRuntimeSettings
			if err := json.Unmarshal([]byte(*raw), &runtime); err != nil {
				return nil, err
			}
			if core.Ec2RuntimeOperation(&runtime) == operation {
				result = append(result, session)
				break
			}
		}
	}
	return result, rows.Err()
}
