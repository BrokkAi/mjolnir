// Port of mj-store/src/database/environments.rs.

// Physical ownership outlives logical sessions and their parent
// relationships.

package store

import (
	"cmp"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

type EnvironmentPhase string

const (
	EnvironmentPhaseActive    EnvironmentPhase = "active"
	EnvironmentPhaseRetiring  EnvironmentPhase = "retiring"
	EnvironmentPhaseReclaimed EnvironmentPhase = "reclaimed"
)

func environmentPhaseFromStored(value string) (EnvironmentPhase, error) {
	switch phase := EnvironmentPhase(value); phase {
	case EnvironmentPhaseActive, EnvironmentPhaseRetiring, EnvironmentPhaseReclaimed:
		return phase, nil
	}
	return "", fmt.Errorf("unknown environment phase %q", value)
}

// EnvironmentPlacement is resource metadata only: no prompt history, agent
// state or logical lifecycle.
//
// Its JSON denies unknown members and never carries Target (serde skip).
// ProjectDirectory and ContainerWorkspace keep the database path encoding
// (optional_path): a JSON array of the path's stored bytes, or null, and both
// members are required.
type EnvironmentPlacement struct {
	Target core.TargetLocator
	// MachineID is the machine recorded on the lease row of Target. Stored
	// in the column, never in the placement JSON.
	MachineID          *core.MachineID
	TargetTemplateID   string
	Runtime            *core.TargetRuntimeSettings
	ManagedWorktree    *core.ManagedWorktree
	ProjectDirectory   *string
	ContainerWorkspace *string
	BuildCache         *core.SessionBuildCache
	// Repositories is nil when unknown; a non-nil empty slice is a project
	// with no repositories.
	Repositories        *[]string
	BundleID            string
	PreparedDestination *EnvironmentPreparedDestination
}

// environmentPlacementJSON is EnvironmentPlacement's serialized form, in
// field order.
type environmentPlacementJSON struct {
	TargetTemplateID    string                          `json:"target_template_id"`
	Runtime             *core.TargetRuntimeSettings     `json:"runtime"`
	ManagedWorktree     *core.ManagedWorktree           `json:"managed_worktree"`
	ProjectDirectory    any                             `json:"project_directory"`
	ContainerWorkspace  any                             `json:"container_workspace"`
	BuildCache          *core.SessionBuildCache         `json:"build_cache"`
	Repositories        *[]string                       `json:"repositories"`
	BundleID            string                          `json:"bundle_id"`
	PreparedDestination *EnvironmentPreparedDestination `json:"prepared_destination,omitempty"`
}

func (p EnvironmentPlacement) MarshalJSON() ([]byte, error) {
	return databaseMarshalJSON(environmentPlacementJSON{
		TargetTemplateID:    p.TargetTemplateID,
		Runtime:             p.Runtime,
		ManagedWorktree:     p.ManagedWorktree,
		ProjectDirectory:    optionalPathSerialize(p.ProjectDirectory),
		ContainerWorkspace:  optionalPathSerialize(p.ContainerWorkspace),
		BuildCache:          p.BuildCache,
		Repositories:        p.Repositories,
		BundleID:            p.BundleID,
		PreparedDestination: p.PreparedDestination,
	})
}

func (p *EnvironmentPlacement) UnmarshalJSON(data []byte) error {
	if err := databaseCheckFields(data, true,
		[]string{"target_template_id", "runtime", "managed_worktree", "project_directory",
			"container_workspace", "build_cache", "repositories", "bundle_id", "prepared_destination"},
		[]string{"target_template_id", "project_directory", "container_workspace", "bundle_id"}); err != nil {
		return err
	}
	var wire struct {
		environmentPlacementJSON
		ProjectDirectory   *[]uint8 `json:"project_directory"`
		ContainerWorkspace *[]uint8 `json:"container_workspace"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	*p = EnvironmentPlacement{
		TargetTemplateID:    wire.TargetTemplateID,
		Runtime:             wire.Runtime,
		ManagedWorktree:     wire.ManagedWorktree,
		ProjectDirectory:    optionalPathDeserialize(wire.ProjectDirectory),
		ContainerWorkspace:  optionalPathDeserialize(wire.ContainerWorkspace),
		BuildCache:          wire.BuildCache,
		Repositories:        wire.Repositories,
		BundleID:            wire.BundleID,
		PreparedDestination: wire.PreparedDestination,
	}
	return nil
}

type EnvironmentPreparedDestination struct {
	OperationID string                       `json:"operation_id"`
	Destination core.PreparedMoveDestination `json:"destination"`
}

// UnmarshalJSON requires both members and denies unknown ones, as serde does.
func (d *EnvironmentPreparedDestination) UnmarshalJSON(data []byte) error {
	fields := []string{"operation_id", "destination"}
	if err := databaseCheckFields(data, true, fields, fields); err != nil {
		return err
	}
	type plain EnvironmentPreparedDestination
	return json.Unmarshal(data, (*plain)(d))
}

func EnvironmentPlacementFromSession(session *core.SessionRecord) EnvironmentPlacement {
	placement := EnvironmentPlacement{
		Target:           session.Target,
		MachineID:        session.MachineID,
		TargetTemplateID: session.TargetTemplateID,
		// A managed checkout's path derives from its descriptor; keeping a
		// second copy here would let the two disagree.
		ContainerWorkspace: session.ContainerWorkspace,
		BundleID:           session.BundleID,
	}
	if session.BuildCache != nil {
		cache := *session.BuildCache
		placement.BuildCache = &cache
	}
	if session.TargetRuntime != nil {
		runtime := *session.TargetRuntime
		placement.Runtime = &runtime
	}
	if session.ManagedWorktree != nil {
		worktree := *session.ManagedWorktree
		placement.ManagedWorktree = &worktree
	} else {
		placement.ProjectDirectory = session.ProjectDirectory
	}
	if session.Project != nil {
		repositories := make([]string, 0, len(session.Project.Bundle.Repositories))
		for _, repository := range session.Project.Bundle.Repositories {
			repositories = append(repositories, repository.Destination)
		}
		placement.Repositories = &repositories
	}
	return placement
}

type EnvironmentRecord struct {
	ID             string
	OwnerSessionID string
	Phase          EnvironmentPhase
	Placement      EnvironmentPlacement
}

type EnvironmentWorker struct {
	leaseID          string
	SessionID        string
	Target           core.TargetLocator
	TargetTemplateID string
	Runtime          *core.TargetRuntimeSettings
	// MachineID is the machine recorded on this lease; nil when unknown.
	MachineID *core.MachineID
}

// environmentRowValues scans one row's first n columns as rusqlite's Row
// holds them: a NULL column is nil.
func environmentRowValues(scan func(dest ...any) error, n int) ([]any, error) {
	values := make([]any, n)
	pointers := make([]any, n)
	for i := range values {
		pointers[i] = &values[i]
	}
	if err := scan(pointers...); err != nil {
		return nil, err
	}
	return values, nil
}

func readEnvironment(connection Queryer, id string) (*EnvironmentRecord, error) {
	var owner, phase, text string
	var lease *string
	err := connection.QueryRow("SELECT owner_session_id,phase,placement_json,target_lease_id FROM environments WHERE environment_id=$1", id).
		Scan(&owner, &phase, &text, &lease)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var placement EnvironmentPlacement
	if err := json.Unmarshal([]byte(text), &placement); err != nil {
		return nil, fmt.Errorf("read environment placement: %w", err)
	}
	if lease != nil {
		row, err := environmentRowValues(connection.QueryRow("SELECT worker_session_id,kind,host,resource_id,address,workspace,worker_id,workspace_storage,borrowed_from,data_root,machine_id FROM environment_workers WHERE lease_id=$1", *lease).Scan, 11)
		if err != nil {
			return nil, err
		}
		workerSessionID, err := sqlRowText(row, 0)
		if err != nil {
			return nil, err
		}
		if placement.Target, err = decodeTarget(row, 1, workerSessionID); err != nil {
			return nil, err
		}
		if placement.MachineID, err = decodeMachine(row, 10); err != nil {
			return nil, err
		}
	}
	stored, err := environmentPhaseFromStored(phase)
	if err != nil {
		return nil, err
	}
	return &EnvironmentRecord{ID: id, OwnerSessionID: owner, Phase: stored, Placement: placement}, nil
}

// environmentByID reads the environment id names, nil when id is nil
// (Rust's id.map(read_environment).transpose().map(Option::flatten)).
func environmentByID(connection Queryer, id *string) (*EnvironmentRecord, error) {
	if id == nil {
		return nil, nil
	}
	return readEnvironment(connection, *id)
}

// environmentOptionalString is a query_row(...).optional() of one nullable
// text column: nil for no row or NULL.
func environmentOptionalString(connection Queryer, query string, args ...any) (*string, error) {
	var value *string
	err := connection.QueryRow(query, args...).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return value, err
}

func environmentParent(connection Queryer, sessionID string) (*string, error) {
	return environmentOptionalString(connection,
		"SELECT parent_session_id FROM subagent_sessions WHERE child_session_id=$1", sessionID)
}

func SessionEnvironment(sessionID string) (*EnvironmentRecord, error) {
	connection, err := openReader(DatabasePath())
	if err != nil {
		return nil, err
	}
	defer connection.Close()
	id, err := environmentOptionalString(connection,
		"SELECT environment_id FROM environment_bindings WHERE session_id=$1", sessionID)
	if err != nil {
		return nil, err
	}
	return environmentByID(connection, id)
}

const environmentOwnerQuery = `SELECT b.session_id, e.owner_session_id FROM environment_bindings b
     JOIN environments e ON e.environment_id = b.environment_id`

func SessionEnvironmentOwner(sessionID string) (*string, error) {
	connection, err := openReader(DatabasePath())
	if err != nil {
		return nil, err
	}
	defer connection.Close()
	return sessionEnvironmentOwnerWith(connection, sessionID)
}

func sessionEnvironmentOwnerWith(connection Queryer, sessionID string) (*string, error) {
	var owner string
	err := connection.QueryRow(environmentOwnerQuery+" WHERE b.session_id = $1", sessionID).Scan(new(string), &owner)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &owner, nil
}

func SessionOwnsEnvironment(sessionID string) (bool, error) {
	owner, err := SessionEnvironmentOwner(sessionID)
	if err != nil {
		return false, err
	}
	return owner != nil && *owner == sessionID, nil
}

// EnvironmentQuiescenceSessionIDs is the other session IDs to drain when
// capturing the owner's environment.
func EnvironmentQuiescenceSessionIDs(ownerSessionID string) ([]string, error) {
	connection, err := openReader(DatabasePath())
	if err != nil {
		return nil, err
	}
	defer connection.Close()
	return environmentQuiescenceSessionIDsWith(connection, ownerSessionID)
}

func environmentQuiescenceSessionIDsWith(connection Queryer, ownerSessionID string) ([]string, error) {
	// StopSubagent can delete a borrower's binding while its physical worker
	// lease remains in the environment's cleanup inventory.
	rows, err := connection.Query(`WITH owned_environment AS (
             SELECT b.environment_id FROM environment_bindings b
             JOIN environments e USING (environment_id)
             WHERE b.session_id = $1 AND e.owner_session_id = $1
         ),
         members AS (
             SELECT b.session_id FROM environment_bindings b
             JOIN owned_environment e USING (environment_id)
             UNION
             SELECT w.worker_session_id FROM environment_workers w
             JOIN owned_environment e USING (environment_id)
             LEFT JOIN environment_bindings b ON b.session_id = w.worker_session_id
             WHERE b.environment_id IS NULL OR b.environment_id = e.environment_id
         )
         SELECT session_id FROM members WHERE session_id <> $1 ORDER BY session_id`, ownerSessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	ids := []string{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func EnvironmentWorkers(environmentID string) ([]EnvironmentWorker, error) {
	connection, err := openReader(DatabasePath())
	if err != nil {
		return nil, err
	}
	defer connection.Close()
	return readEnvironmentWorkers(connection, environmentID)
}

// environmentColumnText is a TEXT column of a row scanned by
// environmentRowValues.
func environmentColumnText(row []any, index int, name string) (string, error) {
	text, ok := row[index].(string)
	if !ok {
		return "", fmt.Errorf("Invalid column type %T at index: %d, name: %s", row[index], index, name)
	}
	return text, nil
}

func readEnvironmentWorkers(connection Queryer, environmentID string) ([]EnvironmentWorker, error) {
	rows, err := connection.Query("SELECT worker_session_id,kind,host,resource_id,address,workspace,worker_id,workspace_storage,borrowed_from,data_root,target_template_id,runtime_json,lease_id,machine_id FROM environment_workers WHERE environment_id=$1 ORDER BY worker_session_id,lease_id", environmentID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	workers := []EnvironmentWorker{}
	for rows.Next() {
		row, err := environmentRowValues(rows.Scan, 14)
		if err != nil {
			return nil, err
		}
		sessionID, err := environmentColumnText(row, 0, "worker_session_id")
		if err != nil {
			return nil, err
		}
		target, err := decodeTarget(row, 1, sessionID)
		if err != nil {
			return nil, err
		}
		templateID, err := environmentColumnText(row, 10, "target_template_id")
		if err != nil {
			return nil, err
		}
		leaseID, err := environmentColumnText(row, 12, "lease_id")
		if err != nil {
			return nil, err
		}
		machineID, err := decodeMachine(row, 13)
		if err != nil {
			return nil, err
		}
		worker := EnvironmentWorker{
			leaseID:          leaseID,
			SessionID:        sessionID,
			Target:           target,
			TargetTemplateID: templateID,
			MachineID:        machineID,
		}
		if row[11] != nil {
			runtime, err := environmentColumnText(row, 11, "runtime_json")
			if err != nil {
				return nil, err
			}
			var settings core.TargetRuntimeSettings
			if err := json.Unmarshal([]byte(runtime), &settings); err != nil {
				return nil, fmt.Errorf("read environment worker access: %w", err)
			}
			worker.Runtime = &settings
		}
		workers = append(workers, worker)
	}
	return workers, rows.Err()
}

// workerLease is the lease an existing worker row already holds for target,
// or a new id.
func workerLease(transaction *Transaction, environmentID, sessionID string, target core.TargetLocator) (string, error) {
	// Also run by the revision-122 backfill, before `machine_id` exists.
	workers, err := readEnvironmentWorkers(transaction, environmentID)
	if err != nil {
		return "", err
	}
	for _, worker := range workers {
		if worker.SessionID == sessionID && worker.Target.SameResource(target) {
			return worker.leaseID, nil
		}
	}
	return core.NewSessionID()
}

// pointEnvironmentAtLease publishes the environment's lease for target, when
// this transaction owns it.
func pointEnvironmentAtLease(transaction *Transaction, environmentID, sessionID, lease string) error {
	owner, err := environmentOptionalString(transaction, "SELECT owner_session_id FROM environments WHERE environment_id=$1", environmentID)
	if err != nil {
		return err
	}
	if owner != nil && *owner == sessionID {
		if _, err := transaction.Exec("UPDATE environments SET target_lease_id=$2 WHERE environment_id=$1", environmentID, lease); err != nil {
			return err
		}
	}
	return nil
}

func workerRuntimeJSON(runtime *core.TargetRuntimeSettings) (*string, error) {
	if runtime == nil {
		return nil, nil
	}
	encoded, err := databaseMarshalJSON(runtime)
	if err != nil {
		return nil, err
	}
	text := string(encoded)
	return &text, nil
}

// storeWorker writes a worker row. machineID is the configured machine the
// placement runs on; nil records "unknown", which the daemon fills at load
// from the template when it still exists. A row that already has a machine
// keeps it (the lease names one physical resource, which stays on one
// machine).
func storeWorker(
	transaction *Transaction,
	environmentID, sessionID, targetTemplateID string,
	runtime *core.TargetRuntimeSettings,
	target core.TargetLocator,
	machineID *core.MachineID,
) (string, error) {
	if err := validateTargetForStore(target, sessionID); err != nil {
		return "", err
	}
	lease, err := workerLease(transaction, environmentID, sessionID, target)
	if err != nil {
		return "", err
	}
	fields, err := storedTargetValues(target)
	if err != nil {
		return "", err
	}
	runtimeJSON, err := workerRuntimeJSON(runtime)
	if err != nil {
		return "", err
	}
	var machine *string
	if machineID != nil {
		text := machineID.String()
		machine = &text
	}
	if _, err := transaction.Exec("INSERT INTO environment_workers(lease_id,environment_id,worker_session_id,target_template_id,runtime_json,kind,host,resource_id,address,workspace,worker_id,workspace_storage,borrowed_from,machine_id,data_root) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15) ON CONFLICT(lease_id) DO UPDATE SET address=excluded.address,workspace_storage=excluded.workspace_storage,runtime_json=coalesce(environment_workers.runtime_json,excluded.runtime_json),machine_id=coalesce(environment_workers.machine_id,excluded.machine_id)",
		lease, environmentID, sessionID, targetTemplateID, runtimeJSON, fields.Kind, fields.Host, fields.Resource,
		fields.Address, blobColumn(fields.Workspace), fields.WorkerID, fields.WorkspaceStorage, fields.BorrowedFrom, machine,
		blobColumn(fields.DataRoot)); err != nil {
		return "", err
	}
	if err := pointEnvironmentAtLease(transaction, environmentID, sessionID, lease); err != nil {
		return "", err
	}
	return lease, nil
}

// insertEnvironment records a new active environment owned by owner.
func insertEnvironment(connection Queryer, id, owner string, placement *EnvironmentPlacement) error {
	encoded, err := databaseMarshalJSON(placement)
	if err != nil {
		return err
	}
	_, err = connection.Exec("INSERT INTO environments(environment_id,owner_session_id,phase,placement_json) VALUES ($1,$2,'active',$3)",
		id, owner, string(encoded))
	return err
}

// managedWorktreeEqual is ManagedWorktree's derived equality. A kind left
// empty is a worktree, as Rust's default.
func managedWorktreeEqual(a, b *core.ManagedWorktree) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	left, right := *a, *b
	if left.Kind == "" {
		left.Kind = core.ManagedCheckoutKindWorktree
	}
	if right.Kind == "" {
		right.Kind = core.ManagedCheckoutKindWorktree
	}
	return reflect.DeepEqual(left, right)
}

// captureSessionEnvironment is called in the same transaction that publishes
// a placement. A binding is presentation; the environment and its worker
// leases never cascade with it.
func captureSessionEnvironment(transaction *Transaction, session *core.SessionRecord, parent *string) error {
	var boundID, boundOwner string
	err := transaction.QueryRow(`SELECT b.environment_id, e.owner_session_id
             FROM environment_bindings b JOIN environments e USING (environment_id)
             WHERE b.session_id=$1`, session.ID).Scan(&boundID, &boundOwner)
	bound := err == nil
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	var id string
	if bound {
		if boundOwner == session.ID || session.Target == nil {
			id = boundID
		} else if id, err = rebindBorrower(transaction, session.ID, boundID); err != nil {
			return err
		}
	} else {
		if parent == nil {
			if parent, err = environmentParent(transaction, session.ID); err != nil {
				return err
			}
		}
		var inherited *string
		if parent != nil {
			if inherited, err = environmentOptionalString(transaction,
				"SELECT environment_id FROM environment_bindings WHERE session_id=$1", *parent); err != nil {
				return err
			}
		}
		if inherited != nil {
			id = *inherited
		} else {
			if parent != nil {
				return errors.New("parent environment must be registered before its worker")
			}
			if id, err = core.NewSessionID(); err != nil {
				return err
			}
			placement := EnvironmentPlacementFromSession(session)
			if err := insertEnvironment(transaction, id, session.ID, &placement); err != nil {
				return err
			}
		}
		environment, err := readEnvironment(transaction, id)
		if err != nil {
			return err
		}
		if environment == nil || environment.Phase != EnvironmentPhaseActive {
			return errors.New("environment is retiring; child registration is closed")
		}
		if _, err := transaction.Exec("INSERT INTO environment_bindings(session_id,environment_id) VALUES ($1,$2)", session.ID, id); err != nil {
			return err
		}
	}
	environment, err := readEnvironment(transaction, id)
	if err != nil {
		return err
	}
	if environment == nil {
		return errors.New("session environment disappeared")
	}
	next := EnvironmentPlacementFromSession(session)
	var storageChanges bool
	before, after := environment.Placement.ManagedWorktree, next.ManagedWorktree
	switch {
	case before != nil && after != nil:
		storageChanges = before.WorktreeRoot != after.WorktreeRoot || !before.Target.SameLocation(after.Target)
	case before != nil:
		storageChanges = true
	case after != nil:
		storageChanges = environment.Placement.Target != nil
	}
	newTarget := session.Target != nil && environment.Placement.Target != nil &&
		!environment.Placement.Target.SameResource(session.Target)
	resumeReclaimed := environment.Phase == EnvironmentPhaseReclaimed && session.State == core.SessionStateProvisioning
	if environment.OwnerSessionID == session.ID && (resumeReclaimed || storageChanges || newTarget) {
		// This transaction publishes a new physical placement. Keep the old
		// owner and leases for Move retirement and interrupted cleanup.
		if id, err = core.NewSessionID(); err != nil {
			return err
		}
		placement := EnvironmentPlacementFromSession(session)
		if err := insertEnvironment(transaction, id, session.ID, &placement); err != nil {
			return err
		}
		if _, err := transaction.Exec("UPDATE environment_bindings SET environment_id=$2 WHERE session_id=$1", session.ID, id); err != nil {
			return err
		}
		if environment, err = readEnvironment(transaction, id); err != nil {
			return err
		}
		if environment == nil {
			return errors.New("new environment disappeared")
		}
	}
	if environment.Phase == EnvironmentPhaseReclaimed {
		return nil
	}
	if environment.OwnerSessionID == session.ID && (session.Target != nil || environment.Placement.Target == nil) {
		placement := EnvironmentPlacementFromSession(session)
		encoded, err := databaseMarshalJSON(&placement)
		if err != nil {
			return err
		}
		if _, err := transaction.Exec("UPDATE environments SET placement_json=$2 WHERE environment_id=$1", id, string(encoded)); err != nil {
			return err
		}
	}
	if session.Target != nil {
		workers, err := readEnvironmentWorkers(transaction, id)
		if err != nil {
			return err
		}
		existing := false
		for _, worker := range workers {
			if worker.SessionID == session.ID && worker.Target.SameResource(session.Target) {
				existing = true
				break
			}
		}
		if !existing && environment.Phase != EnvironmentPhaseActive {
			return errors.New("environment is retiring; new worker admission is closed")
		}
		if _, err := storeWorker(transaction, id, session.ID, session.TargetTemplateID, session.TargetRuntime, session.Target, session.MachineID); err != nil {
			return err
		}
	}
	return nil
}

func rebindBorrower(transaction *Transaction, sessionID, boundID string) (string, error) {
	parent, err := environmentParent(transaction, sessionID)
	if err != nil {
		return "", err
	}
	if parent == nil {
		return boundID, nil
	}
	var current string
	if err := transaction.QueryRow("SELECT environment_id FROM environment_bindings WHERE session_id=$1", *parent).Scan(&current); err != nil {
		return "", err
	}
	if current != boundID {
		environment, err := readEnvironment(transaction, current)
		if err != nil {
			return "", err
		}
		if environment == nil {
			return "", errors.New("parent environment disappeared")
		}
		if environment.Phase != EnvironmentPhaseActive {
			return "", errors.New("parent environment is retiring; worker admission is closed")
		}
		if _, err := transaction.Exec("UPDATE environment_bindings SET environment_id=$2 WHERE session_id=$1", sessionID, current); err != nil {
			return "", err
		}
	}
	return current, nil
}

// BeginEnvironmentRetirement closes admission and selects the writers in one
// serialized decision.
func BeginEnvironmentRetirement(environmentID string) (EnvironmentRecord, []EnvironmentWorker, error) {
	type retirement struct {
		environment EnvironmentRecord
		workers     []EnvironmentWorker
	}
	result, err := submitDatabaseWrite("retire environment", func(connection *Connection) (retirement, error) {
		transaction, err := connection.Begin()
		if err != nil {
			return retirement{}, err
		}
		defer transaction.Rollback()
		environment, err := readEnvironment(transaction, environmentID)
		if err != nil {
			return retirement{}, err
		}
		if environment == nil {
			return retirement{}, errors.New("unknown environment")
		}
		if environment.Phase == EnvironmentPhaseReclaimed {
			return retirement{environment: *environment, workers: []EnvironmentWorker{}}, nil
		}
		if _, err := transaction.Exec("UPDATE environments SET phase='retiring' WHERE environment_id=$1", environmentID); err != nil {
			return retirement{}, err
		}
		workers, err := readEnvironmentWorkers(transaction, environmentID)
		if err != nil {
			return retirement{}, err
		}
		if err := orderRetirementWorkers(transaction, environment.OwnerSessionID, workers); err != nil {
			return retirement{}, err
		}
		if err := transaction.Commit(); err != nil {
			return retirement{}, err
		}
		environment.Phase = EnvironmentPhaseRetiring
		return retirement{environment: *environment, workers: workers}, nil
	})
	return result.environment, result.workers, err
}

func orderRetirementWorkers(connection Queryer, ownerID string, workers []EnvironmentWorker) error {
	depths := map[string]int{ownerID: 0}
	for _, worker := range workers {
		current := worker.SessionID
		var path []string
		depth := 0
		for {
			if known, ok := depths[current]; ok {
				if known < 0 {
					return fmt.Errorf("cyclic sub-agent ancestry during environment retirement: %s", worker.SessionID)
				}
				depth = known
				break
			}
			depths[current] = -1
			path = append(path, current)
			parent, err := environmentParent(connection, current)
			if err != nil {
				return err
			}
			if parent == nil {
				// Historical rows outlive relations. Attach an orphan
				// directly under this root, keeping known descendants
				// below it.
				break
			}
			current = *parent
		}
		for i := len(path) - 1; i >= 0; i-- {
			depth++
			depths[path[i]] = depth
		}
	}
	// Reviewers can nest under workers; Suspend/ForceDestroy acquire
	// parent then child. Taking a lower-ID descendant first could
	// deadlock against its parent's close.
	slices.SortStableFunc(workers, func(a, b EnvironmentWorker) int {
		if order := cmp.Compare(depths[a.SessionID], depths[b.SessionID]); order != 0 {
			return order
		}
		if order := strings.Compare(a.SessionID, b.SessionID); order != 0 {
			return order
		}
		return strings.Compare(a.leaseID, b.leaseID)
	})
	return nil
}

func FinishEnvironmentRetirement(environmentID string) error {
	_, err := submitDatabaseWrite("finish environment retirement", func(connection *Connection) (struct{}, error) {
		transaction, err := connection.Begin()
		if err != nil {
			return struct{}{}, err
		}
		defer transaction.Rollback()
		result, err := transaction.Exec("UPDATE environments SET phase='reclaimed' WHERE environment_id=$1 AND phase='retiring'", environmentID)
		if err != nil {
			return struct{}{}, err
		}
		changed, err := result.RowsAffected()
		if err != nil {
			return struct{}{}, err
		}
		if changed != 1 {
			return struct{}{}, errors.New("environment retirement no longer owns this environment")
		}
		// Keep reclaimed descriptors as tombstones while a logical record
		// can still retry settlement. They are not admitted worker leases.
		if _, err := transaction.Exec("DELETE FROM environment_reports WHERE environment_id=$1", environmentID); err != nil {
			return struct{}{}, err
		}
		return struct{}{}, transaction.Commit()
	})
	return err
}

// FinishEnvironmentRuntimeRemoval: a runtime can be replaced while its
// workspace remains owned by this same environment. Only the owner, after
// draining every writer and removing the old runtime, may release those
// leases and reopen launch admission.
func FinishEnvironmentRuntimeRemoval(environmentID string) error {
	_, err := submitDatabaseWrite("finish environment runtime removal", func(connection *Connection) (struct{}, error) {
		transaction, err := connection.Begin()
		if err != nil {
			return struct{}{}, err
		}
		defer transaction.Rollback()
		environment, err := readEnvironment(transaction, environmentID)
		if err != nil {
			return struct{}{}, err
		}
		if environment == nil {
			return struct{}{}, errors.New("environment disappeared")
		}
		if environment.Phase != EnvironmentPhaseRetiring {
			return struct{}{}, errors.New("environment no longer owns runtime removal")
		}
		environment.Placement.Target = nil
		if _, err := transaction.Exec("DELETE FROM environment_workers WHERE environment_id=$1", environmentID); err != nil {
			return struct{}{}, err
		}
		encoded, err := databaseMarshalJSON(&environment.Placement)
		if err != nil {
			return struct{}{}, err
		}
		if _, err := transaction.Exec("UPDATE environments SET phase='active',placement_json=$2 WHERE environment_id=$1", environmentID, string(encoded)); err != nil {
			return struct{}{}, err
		}
		archivedRecipients, err := committedStrings(transaction, "SELECT session_id FROM sessions WHERE session_id IN (SELECT session_id FROM environment_bindings WHERE environment_id=$1) AND session_id<>$2 AND state IN ('running','disconnected') AND archived=1",
			environmentID, environment.OwnerSessionID)
		if err != nil {
			return struct{}{}, err
		}
		if _, err := transaction.Exec("UPDATE sessions SET state='error',last_error='The shared environment was stopped for recovery.' WHERE session_id IN (SELECT session_id FROM environment_bindings WHERE environment_id=$1) AND session_id<>$2 AND state IN ('running','disconnected')",
			environmentID, environment.OwnerSessionID); err != nil {
			return struct{}{}, err
		}
		for _, sessionID := range archivedRecipients {
			if err := settleRecipientKeep(transaction, sessionID); err != nil {
				return struct{}{}, err
			}
		}
		return struct{}{}, transaction.Commit()
	})
	return err
}

// environmentRecordsByID reads every environment ids names, in order; each
// must exist.
func environmentRecordsByID(connection Queryer, ids []string) ([]EnvironmentRecord, error) {
	environments := make([]EnvironmentRecord, 0, len(ids))
	for _, id := range ids {
		environment, err := readEnvironment(connection, id)
		if err != nil {
			return nil, err
		}
		if environment == nil {
			return nil, errors.New("environment disappeared")
		}
		environments = append(environments, *environment)
	}
	return environments, nil
}

// WorkerEnvironments is all physical obligations for a worker, even after its
// session was deleted.
func WorkerEnvironments(sessionID string) ([]EnvironmentRecord, error) {
	connection, err := openReader(DatabasePath())
	if err != nil {
		return nil, err
	}
	defer connection.Close()
	ids, err := committedStrings(connection, "SELECT environment_id FROM environments WHERE owner_session_id=$1 OR environment_id IN (SELECT environment_id FROM environment_workers WHERE worker_session_id=$1) ORDER BY row_seq", sessionID)
	if err != nil {
		return nil, err
	}
	return environmentRecordsByID(connection, ids)
}

// AdmitEnvironmentWorker: launch admission and retirement use the same
// serialized writer. The caller retains its owner admission until launch
// finishes; retirement drains it.
func AdmitEnvironmentWorker(sessionID string, target core.TargetLocator) error {
	_, err := submitDatabaseWrite("admit environment worker", func(connection *Connection) (struct{}, error) {
		id, err := environmentOptionalString(connection, "SELECT b.environment_id FROM environment_bindings b JOIN environments e USING(environment_id) WHERE b.session_id=$1 AND e.phase='active'", sessionID)
		if err != nil {
			return struct{}{}, err
		}
		if id == nil {
			return struct{}{}, errors.New("environment is retiring or worker has no committed placement; worker launch refused")
		}
		workers, err := readEnvironmentWorkers(connection, *id)
		if err != nil {
			return struct{}{}, err
		}
		for _, worker := range workers {
			if worker.SessionID == sessionID && reflect.DeepEqual(worker.Target, target) {
				return struct{}{}, nil
			}
		}
		return struct{}{}, errors.New("worker has no admitted environment placement")
	})
	return err
}

func CheckoutEnvironments(worktree *core.ManagedWorktree) ([]EnvironmentRecord, error) {
	connection, err := openReader(DatabasePath())
	if err != nil {
		return nil, err
	}
	defer connection.Close()
	ids, err := committedStrings(connection, "SELECT environment_id FROM environments ORDER BY row_seq")
	if err != nil {
		return nil, err
	}
	environments := []EnvironmentRecord{}
	for _, id := range ids {
		environment, err := readEnvironment(connection, id)
		if err != nil {
			return nil, err
		}
		if environment == nil {
			return nil, errors.New("environment disappeared")
		}
		if environment.Placement.ManagedWorktree != nil && managedWorktreeEqual(environment.Placement.ManagedWorktree, worktree) {
			environments = append(environments, *environment)
		}
	}
	return environments, nil
}

// EnvironmentReports is each (child session, report directory) the
// environment retains.
func EnvironmentReports(environmentID string) ([][2]string, error) {
	connection, err := openReader(DatabasePath())
	if err != nil {
		return nil, err
	}
	defer connection.Close()
	rows, err := connection.Query("SELECT child_session_id,report_dir FROM environment_reports WHERE environment_id=$1 ORDER BY child_session_id,report_dir", environmentID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	reports := [][2]string{}
	for rows.Next() {
		var report [2]string
		if err := rows.Scan(&report[0], &report[1]); err != nil {
			return nil, err
		}
		reports = append(reports, report)
	}
	return reports, rows.Err()
}

// optionalPathSerialize keeps the existing database path encoding instead of
// forcing user paths into JSON strings. On Unix this preserves arbitrary
// bytes; Windows uses UTF-16. The bytes are a JSON array of numbers, as serde
// writes a Vec<u8>.
func optionalPathSerialize(path *string) any {
	if path == nil {
		return nil
	}
	blob := pathToBlob(*path)
	numbers := make([]uint16, len(blob))
	for i, b := range blob {
		numbers[i] = uint16(b)
	}
	return numbers
}

// optionalPathDeserialize reads optionalPathSerialize's form.
func optionalPathDeserialize(blob *[]uint8) *string {
	if blob == nil {
		return nil
	}
	path := blobToPath(*blob)
	return &path
}

// BeginSessionDestroy closes registration and selects the logical children
// in one writer decision. Physical evidence is untouched; a crash still
// leaves a retryable record.
func BeginSessionDestroy(sessionID string) ([]string, error) {
	return submitDatabaseWrite("begin session destroy", func(connection *Connection) ([]string, error) {
		transaction, err := connection.Begin()
		if err != nil {
			return nil, err
		}
		defer transaction.Rollback()
		if _, err := transaction.Exec("UPDATE sessions SET state='destroying', close_kind='close' WHERE session_id=$1", sessionID); err != nil {
			return nil, err
		}
		if _, err := settleRecipientMailboxWith(transaction, sessionID, "recipient destroyed before delivery was confirmed", core.UnattemptedDispositionKeep); err != nil {
			return nil, err
		}
		if _, err := transaction.Exec("UPDATE environments SET phase='retiring' WHERE owner_session_id=$1 AND phase='active'", sessionID); err != nil {
			return nil, err
		}
		children, err := committedStrings(transaction, "SELECT child_session_id FROM subagent_sessions WHERE parent_session_id=$1 ORDER BY child_session_id", sessionID)
		if err != nil {
			return nil, err
		}
		if children == nil {
			children = []string{}
		}
		return children, transaction.Commit()
	})
}

// jsonValueGet is serde_json's Value::get with a key: a member of an object,
// absent for anything else.
func jsonValueGet(value any, key string) (any, bool) {
	object, ok := value.(jsonvalue.Object)
	if !ok {
		return nil, false
	}
	return object.Get(key)
}

// jsonValueDecode is serde_json::from_value into target.
func jsonValueDecode(value any, target any) error {
	encoded, err := jsonvalue.Marshal(value)
	if err != nil {
		return err
	}
	return json.Unmarshal(encoded, target)
}

// jsonValueKind is serde's description of a JSON value in an invalid-type
// error.
func jsonValueKind(value any) string {
	switch value := value.(type) {
	case nil:
		return "null"
	case bool:
		return fmt.Sprintf("boolean `%t`", value)
	case int64:
		return fmt.Sprintf("integer `%d`", value)
	case uint64:
		return fmt.Sprintf("integer `%d`", value)
	case float64:
		return fmt.Sprintf("floating point `%v`", value)
	case string:
		return fmt.Sprintf("string %q", value)
	case []any:
		return "sequence"
	}
	return "map"
}

// environmentTextRows collects rows of text columns, as Rust collects a
// query_map before reading anything else on the connection.
func environmentTextRows(connection Queryer, columns int, query string, args ...any) ([][]string, error) {
	rows, err := connection.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var collected [][]string
	for rows.Next() {
		values := make([]string, columns)
		pointers := make([]any, columns)
		for i := range values {
			pointers[i] = &values[i]
		}
		if err := rows.Scan(pointers...); err != nil {
			return nil, err
		}
		collected = append(collected, values)
	}
	return collected, rows.Err()
}

// ReserveOwnedCheckout: a stopped owned checkout is reserved before Resume
// materializes or mutates it. Its old reclaimed environment stays a
// tombstone; the new reservation owns construction and can be reclaimed even
// if no worker ever starts.
func ReserveOwnedCheckout(session *core.SessionRecord) (EnvironmentRecord, error) {
	return submitDatabaseWrite("reserve resumed checkout", func(connection *Connection) (EnvironmentRecord, error) {
		transaction, err := connection.Begin()
		if err != nil {
			return EnvironmentRecord{}, err
		}
		defer transaction.Rollback()
		var currentID string
		if err := transaction.QueryRow("SELECT environment_id FROM environment_bindings WHERE session_id=$1", session.ID).Scan(&currentID); err != nil {
			return EnvironmentRecord{}, err
		}
		current, err := readEnvironment(transaction, currentID)
		if err != nil {
			return EnvironmentRecord{}, err
		}
		if current == nil {
			return EnvironmentRecord{}, errors.New("checkout owner disappeared")
		}
		if current.OwnerSessionID != session.ID {
			return EnvironmentRecord{}, errors.New("cannot reserve a borrowed checkout")
		}
		if current.Phase == EnvironmentPhaseRetiring {
			return EnvironmentRecord{}, errors.New("shared workspace cleanup is incomplete; retry its cleanup before reusing it")
		}
		id := currentID
		if current.Phase == EnvironmentPhaseReclaimed {
			if id, err = core.NewSessionID(); err != nil {
				return EnvironmentRecord{}, err
			}
			placement := EnvironmentPlacementFromSession(session)
			placement.Target = nil
			if err := insertEnvironment(transaction, id, session.ID, &placement); err != nil {
				return EnvironmentRecord{}, err
			}
			if _, err := transaction.Exec("UPDATE environment_bindings SET environment_id=$2 WHERE session_id=$1", session.ID, id); err != nil {
				return EnvironmentRecord{}, err
			}
		}
		environment, err := readEnvironment(transaction, id)
		if err != nil {
			return EnvironmentRecord{}, err
		}
		if environment == nil {
			return EnvironmentRecord{}, errors.New("checkout reservation disappeared")
		}
		return *environment, transaction.Commit()
	})
}

func PreparedMoveEnvironment(operationID string) (*EnvironmentRecord, error) {
	connection, err := openReader(DatabasePath())
	if err != nil {
		return nil, err
	}
	defer connection.Close()
	id, err := environmentOptionalString(connection, "SELECT environment_id FROM environments WHERE (mj_json(placement_json)#>>'{prepared_destination,operation_id}')=$1", operationID)
	if err != nil {
		return nil, err
	}
	return environmentByID(connection, id)
}

// recordPreparedMoveEnvironment: legacy prepared destinations reserve
// cleanup independently of the Move row. Initialize once; only the physical
// owner advances its cleanup identity.
func recordPreparedMoveEnvironment(connection Queryer, operation *core.MoveOperation) error {
	destination := operation.PreparedDestination
	if destination != nil {
		if adopted, ok := destination.State.(core.PreparedDestinationStateAdopted); ok {
			var id string
			if err := connection.QueryRow("SELECT environment_id FROM environment_bindings WHERE session_id=$1", operation.Selection.SessionID).Scan(&id); err != nil {
				return err
			}
			owner, err := readEnvironment(connection, id)
			if err != nil {
				return err
			}
			if owner == nil {
				return errors.New("adopted destination owner disappeared")
			}
			if owner.Placement.Target == nil || !owner.Placement.Target.SameResource(adopted.Target) {
				return errors.New("adopted destination has no committed worker placement")
			}
			// Adoption transfers cleanup to the worker environment in this
			// same publication transaction; the preparation must never
			// terminate it.
			_, err = connection.Exec("UPDATE environments SET phase='reclaimed' WHERE (mj_json(placement_json)#>>'{prepared_destination,operation_id}')=$1", operation.OperationID)
			return err
		}
	}
	if destination == nil || !destination.OwnsResource() {
		return nil
	}
	var exists bool
	if err := connection.QueryRow("SELECT EXISTS(SELECT 1 FROM environments WHERE (mj_json(placement_json)#>>'{prepared_destination,operation_id}')=$1)", operation.OperationID).Scan(&exists); err != nil {
		return err
	}
	if !exists {
		id, err := core.NewSessionID()
		if err != nil {
			return err
		}
		placement := EnvironmentPlacement{PreparedDestination: &EnvironmentPreparedDestination{
			OperationID: operation.OperationID,
			Destination: *destination,
		}}
		if err := insertEnvironment(connection, id, operation.Selection.SessionID, &placement); err != nil {
			return err
		}
	}
	return nil
}

func RecordPreparedEnvironmentInstance(environmentID, instanceID string) error {
	_, err := submitDatabaseWrite("record prepared environment instance", func(connection *Connection) (struct{}, error) {
		transaction, err := connection.Begin()
		if err != nil {
			return struct{}{}, err
		}
		defer transaction.Rollback()
		environment, err := readEnvironment(transaction, environmentID)
		if err != nil {
			return struct{}{}, err
		}
		if environment == nil {
			return struct{}{}, errors.New("prepared environment disappeared")
		}
		if environment.Phase != EnvironmentPhaseRetiring {
			return struct{}{}, errors.New("prepared environment is no longer retiring")
		}
		prepared := environment.Placement.PreparedDestination
		if prepared == nil {
			return struct{}{}, errors.New("environment is not a prepared destination")
		}
		instance := instanceID
		prepared.Destination.State = core.PreparedDestinationStateCleanupPending{InstanceID: &instance}
		encoded, err := databaseMarshalJSON(&environment.Placement)
		if err != nil {
			return struct{}{}, err
		}
		if _, err := transaction.Exec("UPDATE environments SET placement_json=$2 WHERE environment_id=$1", environmentID, string(encoded)); err != nil {
			return struct{}{}, err
		}
		return struct{}{}, transaction.Commit()
	})
	return err
}
