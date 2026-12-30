// Port of mj-store/src/database/migrate.rs.
//
// Inspection of durable state before a controller host migration.

package store

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// MigrationPreconditions is what blocks a host migration, and what it
// carries.
type MigrationPreconditions struct {
	LocalBareWorkerIDs          map[string]struct{}
	Blockers                    []string
	CarriedMoves                int
	WaitingWorkerRestartIntents int
}

// UnidentifiedPlacement is a stored placement that names no machine.
type UnidentifiedPlacement struct {
	Table             string
	SessionID         string
	Kind              string
	ReferencesEc2Path bool
}

// EnvironmentWorkerKey is a lease's kind, its environment's phase, and
// whether it is the environment's current lease.
type EnvironmentWorkerKey struct {
	Kind    string
	Phase   string
	Current bool
}

// StoreMigrationInventory counts what a host migration rewrites or carries.
type StoreMigrationInventory struct {
	SessionTargetsByKind         map[string]int
	SessionTargetsByKindAndState map[[2]string]int
	// LocalTemplateKinds is the recorded local runtime kinds, including
	// leases from removed templates.
	LocalTemplateKinds               map[string]map[string]struct{}
	RemoteTemplateIDs                map[string]struct{}
	EnvironmentWorkersByKindAndPhase map[EnvironmentWorkerKey]int
	UnidentifiedPlacements           []UnidentifiedPlacement
	RetainedMoveSources              int
	HostSnapshotCache                int
	HostContainerSizes               int
	MountHistory                     int
	ProjectLocations                 int
	DetachedDrafts                   int
	ManagedCheckpoints               int
	ExternalCheckpoints              int
}

// migrateLocalRuntimeKind is whether a recorded runtime kind runs on the
// controller's own machine.
func migrateLocalRuntimeKind(kind string) bool {
	switch kind {
	case "local-bare", "local-podman", "local-docker", "apple-container":
		return true
	}
	return false
}

func insertTemplateKind(templates map[string]map[string]struct{}, id, kind string) {
	kinds, ok := templates[id]
	if !ok {
		kinds = map[string]struct{}{}
		templates[id] = kinds
	}
	kinds[kind] = struct{}{}
}

// migrateQueryRows runs query and scans each row with scan.
func migrateQueryRows(connection Queryer, query string, args []any, scan func(scan func(...any) error) error) error {
	rows, err := connection.Query(query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err := scan(rows.Scan); err != nil {
			return err
		}
	}
	return rows.Err()
}

// InspectMigrationInventory counts the durable state a host migration
// rewrites or carries.
func InspectMigrationInventory(connection Queryer) (StoreMigrationInventory, error) {
	inventory := StoreMigrationInventory{
		SessionTargetsByKind:             map[string]int{},
		SessionTargetsByKindAndState:     map[[2]string]int{},
		LocalTemplateKinds:               map[string]map[string]struct{}{},
		RemoteTemplateIDs:                map[string]struct{}{},
		EnvironmentWorkersByKindAndPhase: map[EnvironmentWorkerKey]int{},
	}
	if err := migrateQueryRows(connection, "SELECT kind,count(*) FROM session_targets GROUP BY kind", nil, func(scan func(...any) error) error {
		var kind string
		var count int
		if err := scan(&kind, &count); err != nil {
			return err
		}
		inventory.SessionTargetsByKind[kind] = count
		return nil
	}); err != nil {
		return inventory, err
	}
	if err := migrateQueryRows(connection, "SELECT t.kind,s.state,count(*) FROM session_targets t JOIN sessions s ON s.session_id=t.session_id GROUP BY t.kind,s.state", nil, func(scan func(...any) error) error {
		var kind, state string
		var count int
		if err := scan(&kind, &state, &count); err != nil {
			return err
		}
		inventory.SessionTargetsByKindAndState[[2]string{kind, state}] = count
		return nil
	}); err != nil {
		return inventory, err
	}
	if err := migrateQueryRows(connection, "SELECT s.target_template_id,t.kind FROM sessions s JOIN session_targets t USING(session_id) UNION SELECT target_template_id,kind FROM environment_workers", nil, func(scan func(...any) error) error {
		var id, kind string
		if err := scan(&id, &kind); err != nil {
			return err
		}
		recordTemplateKind(&inventory, id, kind)
		return nil
	}); err != nil {
		return inventory, err
	}
	if err := migrateQueryRows(connection, "SELECT s.target_template_id,s.target_runtime_json FROM sessions s LEFT JOIN session_targets t ON t.session_id=s.session_id WHERE t.session_id IS NULL AND s.target_runtime_json IS NOT NULL", nil, func(scan func(...any) error) error {
		var id, text string
		if err := scan(&id, &text); err != nil {
			return err
		}
		var runtime core.TargetRuntimeSettings
		if err := json.Unmarshal([]byte(text), &runtime); err != nil {
			return err
		}
		recordTemplateKind(&inventory, id, runtime.Kind)
		return nil
	}); err != nil {
		return inventory, err
	}
	type storedMove struct{ sessionID, text string }
	var moves []storedMove
	if err := migrateQueryRows(connection, "SELECT session_id,operation_json FROM session_moves", nil, func(scan func(...any) error) error {
		var row storedMove
		if err := scan(&row.sessionID, &row.text); err != nil {
			return err
		}
		moves = append(moves, row)
		return nil
	}); err != nil {
		return inventory, err
	}
	for _, row := range moves {
		normalized, err := normalizeStoredMove(connection, row.sessionID, row.text)
		if err != nil {
			return inventory, err
		}
		stored, err := core.DecodeStoredMoveOperationJSON(normalized)
		if err != nil {
			return inventory, err
		}
		var sourceID string
		var sourceTarget, destinationTarget core.TargetLocator
		var destinationID *string
		var prepared *core.PreparedMoveDestination
		var recovery *core.SessionRecord
		var accepted *core.MovePreparation
		if op := stored.Current; op != nil {
			sourceID, sourceTarget = op.SourceTargetTemplateID, op.SourceTarget
			destinationID, destinationTarget = op.Selection.TargetTemplateID, op.DestinationTarget
			prepared, recovery, accepted = op.PreparedDestination, op.RecoverySession, op.AcceptedPreparation
		} else {
			op := stored.Legacy
			sourceID, sourceTarget = op.SourceTargetTemplateID, op.SourceTarget
			if op.Selection != nil {
				destinationID = op.Selection.TargetTemplateID
			}
			destinationTarget = op.DestinationTarget
			prepared, recovery = op.PreparedDestination, op.RecoverySession
		}
		sourceKind, hasSourceKind := "", false
		if sourceTarget != nil {
			sourceKind, hasSourceKind = core.LocatorKindName(sourceTarget), true
		}
		if hasSourceKind {
			recordTemplateKind(&inventory, sourceID, sourceKind)
		}
		destinationKinds := map[string]struct{}{}
		if destinationTarget != nil {
			destinationKinds[core.LocatorKindName(destinationTarget)] = struct{}{}
		}
		if prepared != nil {
			destinationKinds[prepared.Runtime.Kind] = struct{}{}
			if target := prepared.Target(); target != nil {
				destinationKinds[core.LocatorKindName(target)] = struct{}{}
			}
		}
		if destinationID != nil {
			for _, kind := range slices.Sorted(maps.Keys(destinationKinds)) {
				recordTemplateKind(&inventory, *destinationID, kind)
			}
		}
		if accepted != nil {
			if hasSourceKind {
				recordTemplateKind(&inventory, accepted.SourceTargetTemplateID, sourceKind)
			}
			if id := accepted.Selection.TargetTemplateID; id != nil {
				for _, kind := range slices.Sorted(maps.Keys(destinationKinds)) {
					recordTemplateKind(&inventory, *id, kind)
				}
			}
		}
		if recovery != nil {
			recordSessionTemplate(&inventory, recovery)
		}
	}
	if err := migrateQueryRows(connection, "SELECT source_json FROM retained_move_sources", nil, func(scan func(...any) error) error {
		var text string
		if err := scan(&text); err != nil {
			return err
		}
		var session core.SessionRecord
		if err := json.Unmarshal([]byte(text), &session); err != nil {
			return err
		}
		recordSessionTemplate(&inventory, &session)
		return nil
	}); err != nil {
		return inventory, err
	}
	if err := migrateQueryRows(connection, "SELECT placement_json FROM environments WHERE target_lease_id IS NULL", nil, func(scan func(...any) error) error {
		var text string
		if err := scan(&text); err != nil {
			return err
		}
		var placement map[string]json.RawMessage
		if err := json.Unmarshal([]byte(text), &placement); err != nil {
			return err
		}
		isNull := func(raw json.RawMessage) bool { return raw == nil || strings.TrimSpace(string(raw)) == "null" }
		var kinds []string
		if raw := placement["runtime"]; !isNull(raw) {
			var runtime core.TargetRuntimeSettings
			if err := json.Unmarshal(raw, &runtime); err != nil {
				return err
			}
			kinds = append(kinds, runtime.Kind)
		}
		var preparedDestination map[string]json.RawMessage
		if raw := placement["prepared_destination"]; !isNull(raw) {
			// serde_json's Value::get on a value that is not an object is
			// None.
			_ = json.Unmarshal(raw, &preparedDestination)
		}
		if raw := preparedDestination["destination"]; !isNull(raw) {
			var prepared core.PreparedMoveDestination
			if err := json.Unmarshal(raw, &prepared); err != nil {
				return err
			}
			if target := prepared.Target(); target != nil {
				kinds = append(kinds, core.LocatorKindName(target))
			} else {
				kinds = append(kinds, prepared.Runtime.Kind)
			}
		}
		if len(kinds) > 0 {
			var id string
			raw := placement["target_template_id"]
			if isNull(raw) || json.Unmarshal(raw, &id) != nil {
				return fmt.Errorf("environment placement with runtime has no template ID")
			}
			for _, kind := range kinds {
				recordTemplateKind(&inventory, id, kind)
			}
		}
		return nil
	}); err != nil {
		return inventory, err
	}
	if err := migrateQueryRows(connection, "SELECT w.kind,e.phase,coalesce(e.target_lease_id=w.lease_id,0),count(*) FROM environment_workers w JOIN environments e ON e.environment_id=w.environment_id GROUP BY w.kind,e.phase,3", nil, func(scan func(...any) error) error {
		var key EnvironmentWorkerKey
		var count int
		if err := scan(&key.Kind, &key.Phase, &key.Current, &count); err != nil {
			return err
		}
		inventory.EnvironmentWorkersByKindAndPhase[key] = count
		return nil
	}); err != nil {
		return inventory, err
	}
	for _, entry := range [][2]string{
		{"session_targets", "SELECT t.session_id,t.kind,s.target_runtime_json FROM session_targets t LEFT JOIN sessions s ON s.session_id=t.session_id WHERE t.machine_id IS NULL"},
		{"environment_workers", "SELECT worker_session_id,kind,runtime_json FROM environment_workers WHERE machine_id IS NULL"},
	} {
		table := entry[0]
		if err := migrateQueryRows(connection, entry[1], nil, func(scan func(...any) error) error {
			var sessionID, kind string
			var runtime *string
			if err := scan(&sessionID, &kind, &runtime); err != nil {
				return err
			}
			references := false
			if runtime != nil {
				var err error
				if references, err = runtimeReferencesEc2Path(*runtime); err != nil {
					return err
				}
			}
			inventory.UnidentifiedPlacements = append(inventory.UnidentifiedPlacements, UnidentifiedPlacement{
				Table:             table,
				SessionID:         sessionID,
				Kind:              kind,
				ReferencesEc2Path: references,
			})
			return nil
		}); err != nil {
			return inventory, err
		}
	}
	for _, entry := range []struct {
		table string
		count *int
	}{
		{"retained_move_sources", &inventory.RetainedMoveSources},
		{"host_snapshot_cache", &inventory.HostSnapshotCache},
		{"host_container_sizes", &inventory.HostContainerSizes},
		{"mount_history", &inventory.MountHistory},
		{"project_locations", &inventory.ProjectLocations},
		{"detached_drafts", &inventory.DetachedDrafts},
	} {
		if err := connection.QueryRow(fmt.Sprintf("SELECT count(*) FROM %s", entry.table)).Scan(entry.count); err != nil {
			return inventory, err
		}
	}
	if err := migrateQueryRows(connection, "SELECT archive_path FROM session_checkpoints", nil, func(scan func(...any) error) error {
		var archive []byte
		if err := scan(&archive); err != nil {
			return err
		}
		if migrateIsSingleNormalComponent(blobToPath(archive)) {
			inventory.ManagedCheckpoints++
		} else {
			inventory.ExternalCheckpoints++
		}
		return nil
	}); err != nil {
		return inventory, err
	}
	return inventory, nil
}

// migrateIsSingleNormalComponent is whether a path's components are exactly
// one normal name, as a managed checkpoint's archive path is.
func migrateIsSingleNormalComponent(path string) bool {
	_, ok := core.HostPathSingleNormal(path)
	return ok
}

func recordTemplateKind(inventory *StoreMigrationInventory, id, kind string) {
	if migrateLocalRuntimeKind(kind) {
		insertTemplateKind(inventory.LocalTemplateKinds, id, kind)
	} else {
		inventory.RemoteTemplateIDs[id] = struct{}{}
	}
}

func recordSessionTemplate(inventory *StoreMigrationInventory, session *core.SessionRecord) {
	if session.Target != nil {
		recordTemplateKind(inventory, session.TargetTemplateID, core.LocatorKindName(session.Target))
	} else if runtime := session.TargetRuntime; runtime != nil {
		recordTemplateKind(inventory, session.TargetTemplateID, runtime.Kind)
	}
}

func mixedTemplateKinds(localCount int, remote bool) bool {
	return localCount > 1 || (localCount > 0 && remote)
}

func mixedTemplate(id string, local map[string]map[string]struct{}, remote map[string]struct{}) bool {
	kinds, ok := local[id]
	if !ok {
		return false
	}
	_, isRemote := remote[id]
	return mixedTemplateKinds(len(kinds), isRemote)
}

func runtimeReferencesEc2Path(text string) (bool, error) {
	var runtime core.TargetRuntimeSettings
	if err := json.Unmarshal([]byte(text), &runtime); err != nil {
		return false, err
	}
	hasEc2 := func(path string) bool { return slices.Contains(core.PathComponents(path), "ec2") }
	argsHaveEc2 := func(args []string) bool {
		for _, arg := range args {
			value := arg
			if rest, ok := strings.CutPrefix(arg, "UserKnownHostsFile="); ok {
				value = rest
			} else if rest, ok := strings.CutPrefix(arg, "-oUserKnownHostsFile="); ok {
				value = rest
			} else if rest, ok := strings.CutPrefix(arg, "-i"); ok {
				value = rest
			}
			if hasEc2(value) {
				return true
			}
		}
		return false
	}
	switch connection := runtime.Connection.(type) {
	case core.TargetConnectionSsh:
		return (connection.SSH.IdentityFile != nil && hasEc2(*connection.SSH.IdentityFile)) || argsHaveEc2(connection.SSH.ExtraArgs), nil
	case core.TargetConnectionAws:
		return (connection.IdentityFile != nil && hasEc2(*connection.IdentityFile)) || argsHaveEc2(connection.SSHArgs), nil
	case core.TargetConnectionLocal:
		return false, nil
	}
	panic(fmt.Sprintf("unclassified target connection %T", runtime.Connection))
}

func unresolvedMoveTemplateIDs(operation core.StoredMoveOperation) []string {
	var ids []string
	if op := operation.Current; op != nil {
		if op.IsResolved() {
			return nil
		}
		if op.SourceTarget == nil {
			ids = append(ids, op.SourceTargetTemplateID)
			if preparation := op.AcceptedPreparation; preparation != nil {
				ids = append(ids, preparation.SourceTargetTemplateID)
			}
		}
		if op.DestinationTarget == nil && op.PreparedDestination == nil {
			if id := op.Selection.TargetTemplateID; id != nil {
				ids = append(ids, *id)
			}
			if preparation := op.AcceptedPreparation; preparation != nil && preparation.Selection.TargetTemplateID != nil {
				ids = append(ids, *preparation.Selection.TargetTemplateID)
			}
		}
		return ids
	}
	op := operation.Legacy
	if op.IsResolved() {
		return nil
	}
	if op.SourceTarget == nil {
		ids = append(ids, op.SourceTargetTemplateID)
	}
	if op.DestinationTarget == nil && op.PreparedDestination == nil && op.Selection != nil && op.Selection.TargetTemplateID != nil {
		ids = append(ids, *op.Selection.TargetTemplateID)
	}
	return ids
}

// InspectMigrationPreconditions inspects semantic ownership, rather than
// treating every durable intent as active.
func InspectMigrationPreconditions(connection Queryer, oldDataRoot string) (MigrationPreconditions, error) {
	return InspectMigrationPreconditionsWithRemoteTemplates(connection, oldDataRoot, map[string]struct{}{})
}

// InspectMigrationPreconditionsWithRemoteTemplates is
// InspectMigrationPreconditions with more template IDs known to name a
// remote target.
func InspectMigrationPreconditionsWithRemoteTemplates(connection Queryer, oldDataRoot string, extraRemoteTemplates map[string]struct{}) (MigrationPreconditions, error) {
	return InspectMigrationPreconditionsWithTemplates(connection, oldDataRoot, map[string]map[string]struct{}{}, extraRemoteTemplates)
}

// InspectMigrationPreconditionsWithTemplates is
// InspectMigrationPreconditions with more local template kinds and remote
// template IDs than the store records.
func InspectMigrationPreconditionsWithTemplates(connection Queryer, oldDataRoot string, extraLocalTemplates map[string]map[string]struct{}, extraRemoteTemplates map[string]struct{}) (MigrationPreconditions, error) {
	// Inventory and ownership must describe the same snapshot. A caller may
	// already hold the cutover transaction, in which case it owns that
	// snapshot.
	if plain, ok := connection.(*Connection); ok && plain.isAutocommit() {
		snapshot, err := plain.BeginWith(TransactionDeferred)
		if err != nil {
			return MigrationPreconditions{}, err
		}
		defer snapshot.Rollback()
		result, err := inspectMigrationPreconditionsIn(snapshot, oldDataRoot, extraLocalTemplates, extraRemoteTemplates)
		if err != nil {
			return MigrationPreconditions{}, err
		}
		return result, snapshot.Commit()
	}
	return inspectMigrationPreconditionsIn(connection, oldDataRoot, extraLocalTemplates, extraRemoteTemplates)
}

func inspectMigrationPreconditionsIn(connection Queryer, oldDataRoot string, extraLocalTemplates map[string]map[string]struct{}, extraRemoteTemplates map[string]struct{}) (MigrationPreconditions, error) {
	var result MigrationPreconditions
	inventory, err := InspectMigrationInventory(connection)
	if err != nil {
		return result, err
	}
	templateKinds := inventory.LocalTemplateKinds
	for _, id := range slices.Sorted(maps.Keys(extraLocalTemplates)) {
		for kind := range extraLocalTemplates[id] {
			insertTemplateKind(templateKinds, id, kind)
		}
	}
	remoteTemplates := inventory.RemoteTemplateIDs
	for id := range extraRemoteTemplates {
		remoteTemplates[id] = struct{}{}
	}
	ambiguousTemplate := func(id string) bool { return mixedTemplate(id, templateKinds, remoteTemplates) }
	type moveRow struct {
		session, rowID, text string
		closeID, state       *string
	}
	var moves []moveRow
	if err := migrateQueryRows(connection, `SELECT m.session_id,m.operation_id,m.operation_json,m.close_requested_operation_id,s.state
         FROM session_moves m LEFT JOIN sessions s ON s.session_id=m.session_id ORDER BY m.session_id`, nil, func(scan func(...any) error) error {
		var row moveRow
		if err := scan(&row.session, &row.rowID, &row.text, &row.closeID, &row.state); err != nil {
			return err
		}
		moves = append(moves, row)
		return nil
	}); err != nil {
		return result, err
	}
	for _, row := range moves {
		normalized, err := normalizeStoredMove(connection, row.session, row.text)
		if err != nil {
			return result, err
		}
		op, err := core.DecodeStoredMoveOperationJSON(normalized)
		if err != nil {
			return result, fmt.Errorf("decode Move for %s: %w", row.session, err)
		}
		var state *core.SessionState
		if row.state != nil {
			switch *row.state {
			case "closing":
				closing := core.SessionStateClosing
				state = &closing
			case "destroying":
				destroying := core.SessionStateDestroying
				state = &destroying
			}
		}
		exactClose := exactMoveCloseIntent(op.OperationID(), row.rowID, row.closeID)
		_, owned := MoveRecoveryOwnerFor(state, exactClose)
		var active bool
		if current := op.Current; current != nil {
			active = current.IsActive() || current.AwaitsWorkerReload() || current.HoldsSourceEnvironment()
		} else {
			active = op.Legacy.NeedsRecovery()
		}
		ambiguous := map[string]struct{}{}
		for _, id := range unresolvedMoveTemplateIDs(op) {
			if ambiguousTemplate(id) {
				ambiguous[id] = struct{}{}
			}
		}
		if active || owned {
			result.Blockers = append(result.Blockers, fmt.Sprintf("Move %s for session %s is active or owned by recovery", row.rowID, row.session))
		}
		for _, id := range slices.Sorted(maps.Keys(ambiguous)) {
			result.Blockers = append(result.Blockers, fmt.Sprintf("Move %s for session %s has ambiguous historical template %s without a recorded locator", row.rowID, row.session, core.RustDebugString(id)))
		}
		if !active && !owned && len(ambiguous) == 0 {
			result.CarriedMoves++
		}
	}
	if err := migrateQueryRows(connection, "SELECT d.sequence,d.target_template_id,s.target_template_id,t.kind,s.target_runtime_json FROM project_discovery_changes d LEFT JOIN sessions s ON s.session_id=d.session_id LEFT JOIN session_targets t ON t.session_id=d.session_id WHERE d.sequence > (SELECT sequence FROM project_discovery_progress WHERE singleton=1) OR EXISTS(SELECT 1 FROM project_discovery_failures f WHERE f.sequence=d.sequence) ORDER BY d.sequence", nil, func(scan func(...any) error) error {
		var sequence int64
		var id string
		var current, targetKind, runtimeText *string
		if err := scan(&sequence, &id, &current, &targetKind, &runtimeText); err != nil {
			return err
		}
		if !ambiguousTemplate(id) {
			return nil
		}
		kinds := templateKinds[id]
		kind := targetKind
		if kind == nil && runtimeText != nil {
			var runtime core.TargetRuntimeSettings
			if err := json.Unmarshal([]byte(*runtimeText), &runtime); err != nil {
				return err
			}
			kind = &runtime.Kind
		}
		matches := false
		if kind != nil {
			_, known := kinds[*kind]
			matches = !migrateLocalRuntimeKind(*kind) || known
		}
		if current == nil || *current != id || !matches {
			result.Blockers = append(result.Blockers, fmt.Sprintf("project discovery change %d has ambiguous historical template %s without a matching current placement", sequence, core.RustDebugString(id)))
		}
		return nil
	}); err != nil {
		return result, err
	}
	if err := connection.QueryRow("SELECT count(*) FROM worker_restart_intents").Scan(&result.WaitingWorkerRestartIntents); err != nil {
		return result, err
	}
	for _, table := range []string{"session_restart_intents", "session_create_intents", "session_resume_intents", "checkpoint_operations"} {
		if err := migrateQueryRows(connection, fmt.Sprintf("SELECT session_id FROM %s ORDER BY session_id", table), nil, func(scan func(...any) error) error {
			var id string
			if err := scan(&id); err != nil {
				return err
			}
			result.Blockers = append(result.Blockers, fmt.Sprintf("%s: %s", table, id))
			return nil
		}); err != nil {
			return result, err
		}
	}
	if err := migrateQueryRows(connection, "SELECT session_id,state FROM sessions WHERE state IN ('provisioning','startup-cleanup','checkpointing','closing','destroying') ORDER BY session_id", nil, func(scan func(...any) error) error {
		var id, state string
		if err := scan(&id, &state); err != nil {
			return err
		}
		result.Blockers = append(result.Blockers, fmt.Sprintf("session %s is %s", id, state))
		return nil
	}); err != nil {
		return result, err
	}
	if err := migrateQueryRows(connection, "SELECT environment_id,phase FROM environments WHERE phase NOT IN ('active','reclaimed','retiring') ORDER BY environment_id", nil, func(scan func(...any) error) error {
		var id, phase string
		if err := scan(&id, &phase); err != nil {
			return err
		}
		result.Blockers = append(result.Blockers, fmt.Sprintf("environment %s is %s", id, phase))
		return nil
	}); err != nil {
		return result, err
	}
	layout := core.DataLayoutAt(oldDataRoot)
	result.LocalBareWorkerIDs = make(map[string]struct{})
	for _, entry := range [][2]string{{"session_targets", "session_id"}, {"environment_workers", "worker_session_id"}} {
		table, idColumn := entry[0], entry[1]
		if err := migrateQueryRows(connection, fmt.Sprintf("SELECT %s,workspace FROM %s WHERE kind='local-bare'", idColumn, table), nil, func(scan func(...any) error) error {
			var id string
			var workspace []byte
			if err := scan(&id, &workspace); err != nil {
				return err
			}
			if workspace == nil || !core.PathEqual(blobToPath(workspace), layout.WorkerRoot(id)) {
				result.Blockers = append(result.Blockers, fmt.Sprintf("%s local-bare worker root for %s does not match the source layout", table, id))
			} else {
				result.LocalBareWorkerIDs[id] = struct{}{}
			}
			return nil
		}); err != nil {
			return result, err
		}
	}
	return result, nil
}
