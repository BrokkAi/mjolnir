// Port of mj-store/src/database/retired_harnesses.rs.
//
// Read and remove sessions whose stored harness no longer has a runtime.

package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

type RetiredHarnessSession struct {
	SessionID          string
	HarnessKind        string
	Title              string
	State              core.SessionState
	TargetTemplateID   string
	ResourceAllocation core.SessionResourceAllocation
	// OwnedEnvironment prefers an outstanding environment over a reclaimed
	// one. An interrupted Move can leave multiple placements; teardown checks
	// them all.
	OwnedEnvironment *EnvironmentRecord
}

const retiredSessionFields = `SELECT session_id, harness_kind, title, state, target_template_id, resource_allocation
     FROM sessions`

func retiredReadSessions(connection Queryer, id *string) ([]RetiredHarnessSession, error) {
	suffix := "ORDER BY session_id"
	var arguments []any
	if id != nil {
		suffix = "WHERE session_id=?1"
		arguments = append(arguments, *id)
	}
	rows, err := connection.Query(retiredSessionFields+" "+suffix, arguments...)
	if err != nil {
		return nil, err
	}
	type stored struct {
		sessionID, harnessKind, title, state, targetTemplateID string
		resourceAllocation                                     *string
	}
	var candidates []stored
	for rows.Next() {
		var row stored
		if err := rows.Scan(&row.sessionID, &row.harnessKind, &row.title, &row.state, &row.targetTemplateID, &row.resourceAllocation); err != nil {
			rows.Close()
			return nil, err
		}
		if _, err := core.ParseHarnessKind(row.harnessKind); err == nil {
			continue
		}
		candidates = append(candidates, row)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	var retired []RetiredHarnessSession
	for _, row := range candidates {
		var ownedID string
		err := connection.QueryRow(`SELECT environment_id FROM environments WHERE owner_session_id=?1
                 ORDER BY phase='reclaimed', rowid DESC LIMIT 1`, row.sessionID).Scan(&ownedID)
		var ownedEnvironment *EnvironmentRecord
		switch {
		case errors.Is(err, sql.ErrNoRows):
		case err != nil:
			return nil, err
		default:
			if ownedEnvironment, err = readEnvironment(connection, ownedID); err != nil {
				return nil, err
			}
		}
		retired = append(retired, RetiredHarnessSession{
			SessionID:          row.sessionID,
			HarnessKind:        row.harnessKind,
			Title:              row.title,
			State:              storedSessionState(row.state),
			TargetTemplateID:   row.targetTemplateID,
			ResourceAllocation: retiredResourceAllocation(row.sessionID, row.resourceAllocation),
			OwnedEnvironment:   ownedEnvironment,
		})
	}
	return retired, nil
}

func retiredResourceAllocation(sessionID string, stored *string) core.SessionResourceAllocation {
	if stored == nil {
		return nil
	}
	allocation, err := core.UnmarshalSessionResourceAllocationJSON([]byte(*stored))
	if err != nil {
		slog.Warn("retired-harness resource allocation is unreadable", "session_id", sessionID, "error", err.Error())
		return nil
	}
	return allocation
}

func LoadRetiredHarnessSessions() ([]RetiredHarnessSession, error) {
	reader, err := openReader(DatabasePath())
	if err != nil {
		return nil, err
	}
	defer reader.Close()
	snapshot, err := reader.Begin()
	if err != nil {
		return nil, err
	}
	defer snapshot.Rollback()
	return retiredReadSessions(snapshot, nil)
}

func LoadRetiredHarnessSession(sessionID string) (*RetiredHarnessSession, error) {
	reader, err := openReader(DatabasePath())
	if err != nil {
		return nil, err
	}
	defer reader.Close()
	snapshot, err := reader.Begin()
	if err != nil {
		return nil, err
	}
	defer snapshot.Rollback()
	retired, err := retiredReadSessions(snapshot, &sessionID)
	if err != nil || len(retired) == 0 {
		return nil, err
	}
	return &retired[len(retired)-1], nil
}

func retiredHarnessIsRetired(connection Queryer, id string) (bool, error) {
	var harness string
	err := connection.QueryRow("SELECT harness_kind FROM sessions WHERE session_id=?1", id).Scan(&harness)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	_, err = core.ParseHarnessKind(harness)
	return err != nil, nil
}

func retiredChildren(connection Queryer, id string) ([]string, error) {
	return committedStrings(connection, "SELECT child_session_id FROM subagent_sessions WHERE parent_session_id=?1 ORDER BY child_session_id", id)
}

// RetiredHarnessDestroyOrder checks the entire subtree before any teardown.
// Old relations may be absent from the controller's typed snapshot, so it
// reads the durable ancestry.
func RetiredHarnessDestroyOrder(sessionID string) ([]string, error) {
	reader, err := openReader(DatabasePath())
	if err != nil {
		return nil, err
	}
	defer reader.Close()
	snapshot, err := reader.Begin()
	if err != nil {
		return nil, err
	}
	defer snapshot.Rollback()
	return retiredDestroyOrderWith(snapshot, sessionID)
}

func retiredDestroyOrderWith(connection Queryer, sessionID string) ([]string, error) {
	pending := []string{sessionID}
	seen := map[string]struct{}{}
	var order []string
	for len(pending) > 0 {
		id := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		if _, ok := seen[id]; ok {
			return nil, fmt.Errorf("cyclic sub-agent ancestry at %s", id)
		}
		seen[id] = struct{}{}
		retired, err := retiredHarnessIsRetired(connection, id)
		if err != nil {
			return nil, err
		}
		if !retired {
			return nil, core.RefusalPreconditionf(
				"Cannot destroy retired-harness session %s while supported-harness child %s depends on it.", sessionID, id)
		}
		children, err := retiredChildren(connection, id)
		if err != nil {
			return nil, err
		}
		pending = append(pending, children...)
		order = append(order, id)
	}
	for i, j := 0, len(order)-1; i < j; i, j = i+1, j-1 {
		order[i], order[j] = order[j], order[i]
	}
	return order, nil
}

func retiredOwnsUnreclaimedEnvironment(connection Queryer, id string) (bool, error) {
	var owns bool
	err := connection.QueryRow(
		"SELECT EXISTS(SELECT 1 FROM environments WHERE owner_session_id=?1 AND phase<>'reclaimed')", id,
	).Scan(&owns)
	return owns, err
}

// RetainStoppedRetiredBorrower retains a stopped retired borrower when its
// row still owns resources or is needed by an independent child. It unbinds
// the borrower without removing worker leases, which remain the shared
// environment owner's cleanup responsibility.
func RetainStoppedRetiredBorrower(sessionID string) (bool, error) {
	return submitDatabaseWrite("settle stopped retired borrower", func(connection *Connection) (bool, error) {
		transaction, err := connection.Begin()
		if err != nil {
			return false, err
		}
		defer transaction.Rollback()
		retired, err := retiredHarnessIsRetired(transaction, sessionID)
		if err != nil {
			return false, err
		}
		if !retired {
			return false, fmt.Errorf("session %s is not retired", sessionID)
		}
		children, err := retiredChildren(transaction, sessionID)
		if err != nil {
			return false, err
		}
		retain := len(children) != 0
		if !retain {
			if retain, err = retiredOwnsUnreclaimedEnvironment(transaction, sessionID); err != nil {
				return false, err
			}
		}
		if retain {
			if _, err := transaction.Exec(`DELETE FROM environment_bindings WHERE session_id=?1 AND environment_id IN
                 (SELECT environment_id FROM environments WHERE owner_session_id<>?1)`, sessionID); err != nil {
				return false, err
			}
		}
		if err := transaction.Commit(); err != nil {
			return false, err
		}
		return retain, nil
	})
}

func DeleteRetiredHarnessSession(sessionID string) (bool, error) {
	return submitDatabaseWrite("delete retired-harness session", func(connection *Connection) (bool, error) {
		return retiredRemoveSessionWith(connection, DatabasePath(), sessionID)
	})
}

func retiredRemoveSessionWith(connection *Connection, path string, id string) (bool, error) {
	if err := core.ValidateID("session", id); err != nil {
		return false, err
	}
	transaction, err := connection.BeginWith(TransactionImmediate)
	if err != nil {
		return false, err
	}
	defer transaction.Rollback()
	retired, err := retiredHarnessIsRetired(transaction, id)
	if err != nil || !retired {
		return false, err
	}
	children, err := retiredChildren(transaction, id)
	if err != nil {
		return false, err
	}
	if len(children) != 0 {
		return false, fmt.Errorf("cannot delete retired-harness session %s while it has child sessions: %s",
			id, strings.Join(children, ", "))
	}
	ownsEnvironment, err := retiredOwnsUnreclaimedEnvironment(transaction, id)
	if err != nil {
		return false, err
	}
	if ownsEnvironment {
		return false, fmt.Errorf("retired-harness session %s still owns an unreclaimed environment", id)
	}
	if err := deleteSessionRowsInTx(transaction, id); err != nil {
		return false, err
	}
	if err := transaction.Commit(); err != nil {
		return false, err
	}
	removeDeletedSessionToolDetails(path, id)
	return true, nil
}

// retiredContainerAllocations is Rust's ContainerAllocations: each
// unreclaimed container environment's placement, charged at its own applied
// and pending limits.
type retiredContainerAllocations = []core.ContainerCharge

// RetiredContainerAllocations holds every retired session, including those
// with no remaining container allocations.
type RetiredContainerAllocations = core.SnapshotMap[string, retiredContainerAllocations]

// retiredContainerAllocationsWith is nil (Rust's None) for a session that is
// not retired.
func retiredContainerAllocationsWith(connection Queryer, sessionID string) (*retiredContainerAllocations, error) {
	retired, err := retiredHarnessIsRetired(connection, sessionID)
	if err != nil || !retired {
		return nil, err
	}
	var stored *string
	if err := connection.QueryRow("SELECT resource_allocation FROM sessions WHERE session_id=?1", sessionID).Scan(&stored); err != nil {
		return nil, err
	}
	allocation := retiredResourceAllocation(sessionID, stored)
	extra, err := environmentWorkersDataRoot(connection, "w.data_root")
	if err != nil {
		return nil, err
	}
	rows, err := connection.Query(`SELECT w.worker_session_id, w.kind, w.host, w.resource_id, w.address, w.workspace,
                w.worker_id, w.workspace_storage, w.borrowed_from, `+extra+`, e.placement_json
         FROM environments e JOIN environment_workers w ON w.lease_id=e.target_lease_id
         WHERE e.owner_session_id=?1 AND e.phase<>'reclaimed' ORDER BY e.environment_id`, sessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	containers := retiredContainerAllocations{}
	for rows.Next() {
		row, err := scanSQLRow(rows, 11)
		if err != nil {
			return nil, err
		}
		workerSessionID, err := sqlRowText(row, 0)
		if err != nil {
			return nil, err
		}
		target, err := decodeTarget(row, 1, workerSessionID)
		if err != nil {
			return nil, err
		}
		if placement, held := core.ContainerPlacementOf(target); held && target.OwnsContainer() {
			// The placement tracks resizes. The worker lease retains its initial runtime.
			raw, err := sqlRowText(row, 10)
			if err != nil {
				return nil, err
			}
			var environment EnvironmentPlacement
			if err := json.Unmarshal([]byte(raw), &environment); err != nil {
				slog.Warn("retired container placement is unreadable, counting size as unknown", "session_id", sessionID, "error", err)
				containers = append(containers, core.ContainerCharge{ContainerPlacement: placement})
				continue
			}
			// Leave ID empty so each unreclaimed environment counts independently.
			containers = append(containers, core.ContainerChargeForSession(placement, &core.SessionRecord{
				Target: target, TargetRuntime: environment.Runtime, ResourceAllocation: allocation,
			}))
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return &containers, nil
}

func loadRetiredContainerAllocationsWith(connection Queryer) (RetiredContainerAllocations, error) {
	capacity := core.NewSnapshotMap[string, retiredContainerAllocations]()
	rows, err := connection.Query("SELECT session_id, harness_kind FROM sessions")
	if err != nil {
		return capacity, err
	}
	var retired []string
	for rows.Next() {
		var id, harness string
		if err := rows.Scan(&id, &harness); err != nil {
			rows.Close()
			return capacity, err
		}
		if _, err := core.ParseHarnessKind(harness); err == nil {
			continue
		}
		retired = append(retired, id)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return capacity, err
	}
	rows.Close()
	for _, id := range retired {
		allocations, err := retiredContainerAllocationsWith(connection, id)
		if err != nil {
			return capacity, err
		}
		if allocations != nil {
			capacity.Insert(id, *allocations)
		}
	}
	return capacity, nil
}

func LoadRetiredContainerAllocations() (RetiredContainerAllocations, error) {
	committed, err := WriterCommittedState()
	if err != nil {
		return RetiredContainerAllocations{}, err
	}
	if committed != nil {
		return committed.RetiredContainerAllocations, nil
	}
	reader, err := openReader(DatabasePath())
	if err != nil {
		return RetiredContainerAllocations{}, err
	}
	defer reader.Close()
	snapshot, err := reader.Begin()
	if err != nil {
		return RetiredContainerAllocations{}, err
	}
	defer snapshot.Rollback()
	return loadRetiredContainerAllocationsWith(snapshot)
}
