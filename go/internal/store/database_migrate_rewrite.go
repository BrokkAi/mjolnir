// Port of mj-store/src/database/migrate/rewrite.rs.
//
// Rewrite a fenced staged store as one SQLite transaction.

package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// SourceTemplateMap is old template ID -> recorded local kind -> new SSH
// template ID.
type SourceTemplateMap = map[string]map[string]string

// MigrationRewriteSpec says how a fenced staged store is rewritten for its
// new controller host. Serialized between hosts as serde writes it.
type MigrationRewriteSpec struct {
	SharedSourceRoot bool             `json:"shared_source_root,omitempty" serde:"default"`
	ExpectedFence    StoreFenceRecord `json:"expected_fence"`
	OldDataRoot      string           `json:"old_data_root"`
	NewDataRoot      string           `json:"new_data_root"`
	OldConfigRoot    string           `json:"old_config_root"`
	NewConfigRoot    string           `json:"new_config_root"`
	OldHome          string           `json:"old_home"`
	NewHome          string           `json:"new_home"`
	// RemoteTemplateIDs is a set (Rust's BTreeSet): sorted and unique when
	// serialized.
	RemoteTemplateIDs []string           `json:"remote_template_ids"`
	SourceSSH         core.SshConnection `json:"source_ssh"`
	SourceMachineID   core.MachineID     `json:"source_machine_id"`
	// SourceTemplates is old template ID -> recorded local kind -> new SSH
	// template ID.
	SourceTemplates   SourceTemplateMap `json:"source_templates"`
	PinnedMemoryKeys  map[string]string `json:"pinned_memory_keys"`
	StagedSessionsDir string            `json:"staged_sessions_dir"`
}

// ConfigAlias is the other spelling of the configuration root on the source.
func (s *MigrationRewriteSpec) ConfigAlias() string {
	if s.SharedSourceRoot {
		return s.OldDataRoot
	}
	return ""
}

func (s *MigrationRewriteSpec) migrationPaths() core.MigrationPaths {
	return core.MigrationPaths{
		OldConfig: s.OldConfigRoot, ConfigAlias: s.ConfigAlias(), NewConfig: s.NewConfigRoot,
		OldHome: s.OldHome, NewHome: s.NewHome,
	}
}

// MarshalJSON writes the maps as serde writes a BTreeMap: sorted, and {}
// when empty.
func (s MigrationRewriteSpec) MarshalJSON() ([]byte, error) {
	type plain MigrationRewriteSpec
	s.RemoteTemplateIDs = slices.Compact(slices.Sorted(slices.Values(s.RemoteTemplateIDs)))
	return core.SerdeJSON(plain(s))
}

// remoteTemplate is whether the spec knows id to name a remote target.
func (s *MigrationRewriteSpec) remoteTemplate(id string) bool {
	return slices.Contains(s.RemoteTemplateIDs, id)
}

// UnmarshalJSON defaults the optional shared-root flag and refuses a
// null map value where serde wants a string or a map.
func (s *MigrationRewriteSpec) UnmarshalJSON(data []byte) error {
	type plain MigrationRewriteSpec
	var decoded plain
	if err := core.SerdeDecodeStruct(data, &decoded, false); err != nil {
		return err
	}
	var values struct {
		SourceTemplates  map[string]*map[string]*string `json:"source_templates"`
		PinnedMemoryKeys map[string]*string             `json:"pinned_memory_keys"`
	}
	if err := json.Unmarshal(data, &values); err != nil {
		return err
	}
	for _, kinds := range values.SourceTemplates {
		if kinds == nil {
			return errors.New("invalid type: null, expected a map")
		}
		for _, template := range *kinds {
			if template == nil {
				return errors.New("invalid type: null, expected a string")
			}
		}
	}
	for _, key := range values.PinnedMemoryKeys {
		if key == nil {
			return errors.New("invalid type: null, expected a string")
		}
	}
	*s = MigrationRewriteSpec(decoded)
	return nil
}

// StoreRewriteSummary counts the rows a store rewrite changed.
type StoreRewriteSummary struct {
	SessionTargets     uint64 `json:"session_targets"`
	EnvironmentWorkers uint64 `json:"environment_workers"`
	Sessions           uint64 `json:"sessions"`
	Environments       uint64 `json:"environments"`
	Moves              uint64 `json:"moves"`
	PinnedMemoryKeys   uint64 `json:"pinned_memory_keys"`
}

// UnmarshalJSON requires every field, as serde's derive does.
func (s *StoreRewriteSummary) UnmarshalJSON(data []byte) error {
	type plain StoreRewriteSummary
	var decoded plain
	if err := core.SerdeDecodeStruct(data, &decoded, false); err != nil {
		return err
	}
	*s = StoreRewriteSummary(decoded)
	return nil
}

func rewrittenKind(kind string) (string, bool) {
	switch kind {
	case "local-bare":
		return "ssh-host-bare", true
	case "local-podman":
		return "ssh-podman", true
	case "local-docker":
		return "ssh-docker", true
	case "apple-container":
		return "ssh-apple-container", true
	}
	return "", false
}

func rewriteTemplate(id *string, kind string, spec *MigrationRewriteSpec) error {
	replacement, ok := spec.SourceTemplates[*id][kind]
	if !ok {
		return fmt.Errorf("no migrated template for %s with kind %s", core.RustDebugString(*id), core.RustDebugString(kind))
	}
	*id = replacement
	return nil
}

func rewriteUnambiguousTemplate(id *string, spec *MigrationRewriteSpec, kinds map[string]map[string]struct{}, resolved bool) error {
	allKinds := maps.Clone(kinds[*id])
	if allKinds == nil {
		allKinds = map[string]struct{}{}
	}
	for kind := range spec.SourceTemplates[*id] {
		allKinds[kind] = struct{}{}
	}
	if mixedTemplateKinds(len(allKinds), spec.remoteTemplate(*id)) {
		if !resolved {
			return fmt.Errorf("historical template %s is ambiguous without a recorded locator", core.RustDebugString(*id))
		}
	} else if len(allKinds) > 0 {
		return rewriteTemplate(id, slices.Sorted(maps.Keys(allKinds))[0], spec)
	}
	return nil
}

// localLocatorKind is the recorded kind of a locator on the controller's own
// machine; false for any other.
func localLocatorKind(target core.TargetLocator) (string, bool) {
	switch target.(type) {
	case core.TargetLocatorLocalBare:
		return "local-bare", true
	case core.TargetLocatorLocalPodman:
		return "local-podman", true
	case core.TargetLocatorLocalDocker:
		return "local-docker", true
	case core.TargetLocatorAppleContainer:
		return "apple-container", true
	default:
		return "", false
	}
}

func rewriteLocator(locator *core.TargetLocator, spec *MigrationRewriteSpec) bool {
	host := spec.SourceSSH.Host
	switch target := (*locator).(type) {
	case core.TargetLocatorLocalBare:
		*locator = core.TargetLocatorSshHostBare{Host: host, DataRoot: spec.OldDataRoot}
	case core.TargetLocatorLocalPodman:
		*locator = core.TargetLocatorSshPodman{
			Host:             host,
			ContainerID:      target.ContainerID,
			WorkspaceStorage: target.WorkspaceStorage,
			BorrowedFrom:     target.BorrowedFrom,
		}
	case core.TargetLocatorLocalDocker:
		*locator = core.TargetLocatorSshDocker{Host: host, ContainerID: target.ContainerID, BorrowedFrom: target.BorrowedFrom}
	case core.TargetLocatorAppleContainer:
		*locator = core.TargetLocatorSshAppleContainer{Host: host, ContainerID: target.ContainerID, BorrowedFrom: target.BorrowedFrom}
	default:
		return false
	}
	return true
}

func checkLocatorRoot(locator core.TargetLocator, sessionID string, spec *MigrationRewriteSpec) error {
	if bare, ok := locator.(core.TargetLocatorLocalBare); ok &&
		!core.PathEqual(bare.WorkerRoot, core.DataLayoutAt(spec.OldDataRoot).WorkerRoot(sessionID)) {
		return fmt.Errorf("local worker root for %s does not match the source layout", sessionID)
	}
	return nil
}

func cloneSSHConnection(ssh core.SshConnection) core.SshConnection {
	cloned := ssh
	if ssh.User != nil {
		user := *ssh.User
		cloned.User = &user
	}
	if ssh.IdentityFile != nil {
		identity := *ssh.IdentityFile
		cloned.IdentityFile = &identity
	}
	cloned.ExtraArgs = slices.Clone(ssh.ExtraArgs)
	return cloned
}

func rewriteRuntime(runtime *core.TargetRuntimeSettings, localKind string, hasLocalKind bool, spec *MigrationRewriteSpec) {
	if hasLocalKind {
		kind, ok := rewrittenKind(localKind)
		if !ok {
			panic("local locator kind")
		}
		runtime.Kind = kind
		runtime.Connection = core.TargetConnectionSsh{SSH: cloneSSHConnection(spec.SourceSSH)}
	}
	switch connection := runtime.Connection.(type) {
	case core.TargetConnectionSsh:
		ssh := cloneSSHConnection(connection.SSH)
		if hasLocalKind {
			if ssh.IdentityFile != nil {
				spec.migrationPaths().RelocateEc2Path(ssh.IdentityFile)
			}
			spec.migrationPaths().RelocateEc2SSHArgs(ssh.ExtraArgs)
		} else {
			if ssh.IdentityFile != nil {
				spec.migrationPaths().RelocateSSHIdentityPath(ssh.IdentityFile)
			}
			spec.migrationPaths().RelocateSSHArgs(ssh.ExtraArgs)
		}
		connection.SSH = ssh
		runtime.Connection = connection
	case core.TargetConnectionAws:
		if connection.IdentityFile != nil {
			identity := *connection.IdentityFile
			spec.migrationPaths().RelocateSSHIdentityPath(&identity)
			connection.IdentityFile = &identity
		}
		connection.SSHArgs = slices.Clone(connection.SSHArgs)
		spec.migrationPaths().RelocateSSHArgs(connection.SSHArgs)
		runtime.Connection = connection
	case core.TargetConnectionLocal:
	}
}

func rewriteOptionalRuntime(runtime **core.TargetRuntimeSettings, kind string, hasKind bool, spec *MigrationRewriteSpec) {
	if *runtime == nil && hasKind && kind == "local-bare" {
		synthesized := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateLocalBare{})
		*runtime = &synthesized
	}
	if *runtime != nil {
		rewriteRuntime(*runtime, kind, hasKind, spec)
	}
}

func rewriteWorktree(worktree *core.ManagedWorktree, spec *MigrationRewriteSpec) bool {
	switch target := worktree.Target.(type) {
	case core.ManagedWorktreeTargetLocal:
		ssh := core.SshTargetFromSshConnection(&spec.SourceSSH)
		ssh.SSHArgs = slices.Clone(ssh.SSHArgs)
		spec.migrationPaths().RelocateEc2SSHArgs(ssh.SSHArgs)
		worktree.Target = core.ManagedWorktreeTargetSsh{Destination: ssh.Destination, SSHArgs: ssh.SSHArgs, Os: ssh.Os}
		return true
	case core.ManagedWorktreeTargetSsh:
		target.SSHArgs = slices.Clone(target.SSHArgs)
		spec.migrationPaths().RelocateSSHArgs(target.SSHArgs)
		worktree.Target = target
	}
	return false
}

func rewriteArchive(path *string, spec *MigrationRewriteSpec) {
	old := core.PathPush(spec.OldDataRoot, "sessions")
	parent, hasParent := core.HostPathParent(*path)
	if !hasParent || !core.PathEqual(parent, old) {
		return
	}
	if name, ok := core.HostPathFileName(*path); ok {
		*path = core.PathPush(core.PathPush(spec.NewDataRoot, "sessions"), name)
	}
}

func rewriteSession(session *core.SessionRecord, spec *MigrationRewriteSpec) error {
	if session.Target != nil {
		if err := checkLocatorRoot(session.Target, session.ID, spec); err != nil {
			return err
		}
	}
	kind, hasKind := "", false
	if session.Target != nil {
		kind, hasKind = localLocatorKind(session.Target)
	} else if runtime := session.TargetRuntime; runtime != nil {
		if _, local := runtime.Connection.(core.TargetConnectionLocal); local && migrateLocalRuntimeKind(runtime.Kind) {
			kind, hasKind = runtime.Kind, true
		}
	}
	if session.Target != nil {
		rewriteLocator(&session.Target, spec)
	}
	if hasKind {
		if err := rewriteTemplate(&session.TargetTemplateID, kind, spec); err != nil {
			return err
		}
	}
	var runtime *core.TargetRuntimeSettings
	if session.TargetRuntime != nil {
		cloned := *session.TargetRuntime
		runtime = &cloned
	}
	rewriteOptionalRuntime(&runtime, kind, hasKind, spec)
	session.TargetRuntime = runtime
	if session.ManagedWorktree != nil {
		rewriteWorktree(session.ManagedWorktree, spec)
	}
	if session.Checkpoint != nil {
		rewriteArchive(&session.Checkpoint.ArchivePath, spec)
	}
	return nil
}

// preparedKind is the recorded local kind of a prepared Move destination.
func preparedKind(prepared *core.PreparedMoveDestination) (string, bool) {
	if target := prepared.Target(); target != nil {
		return localLocatorKind(target)
	}
	if _, local := prepared.Runtime.Connection.(core.TargetConnectionLocal); local && migrateLocalRuntimeKind(prepared.Runtime.Kind) {
		return prepared.Runtime.Kind, true
	}
	return "", false
}

func rewritePrepared(prepared *core.PreparedMoveDestination, spec *MigrationRewriteSpec) (string, bool) {
	kind, hasKind := preparedKind(prepared)
	switch state := prepared.State.(type) {
	case core.PreparedDestinationStateChecked:
		rewriteLocator(&state.Target, spec)
		prepared.State = state
	case core.PreparedDestinationStateAdopted:
		rewriteLocator(&state.Target, spec)
		prepared.State = state
	default:
	}
	rewriteRuntime(&prepared.Runtime, kind, hasKind, spec)
	return kind, hasKind
}

func rewriteMove(op *core.MoveOperation, spec *MigrationRewriteSpec, kinds map[string]map[string]struct{}) error {
	resolved := op.IsResolved()
	for _, target := range []core.TargetLocator{op.SourceTarget, op.DestinationTarget} {
		if target != nil {
			if err := checkLocatorRoot(target, op.Selection.SessionID, spec); err != nil {
				return err
			}
		}
	}
	if prepared := op.PreparedDestination; prepared != nil {
		if target := prepared.Target(); target != nil {
			if err := checkLocatorRoot(target, op.Selection.SessionID, spec); err != nil {
				return err
			}
		}
	}
	sourceKind, hasSourceKind := "", false
	if op.SourceTarget != nil {
		sourceKind, hasSourceKind = localLocatorKind(op.SourceTarget)
	}
	destinationKind, hasDestinationKind := "", false
	if op.DestinationTarget != nil {
		destinationKind, hasDestinationKind = localLocatorKind(op.DestinationTarget)
	}
	if op.SourceTarget != nil {
		rewriteLocator(&op.SourceTarget, spec)
	}
	if op.DestinationTarget != nil {
		rewriteLocator(&op.DestinationTarget, spec)
	}
	if hasSourceKind {
		if err := rewriteTemplate(&op.SourceTargetTemplateID, sourceKind, spec); err != nil {
			return err
		}
	} else if op.SourceTarget == nil {
		if err := rewriteUnambiguousTemplate(&op.SourceTargetTemplateID, spec, kinds, resolved); err != nil {
			return err
		}
	}
	if op.PreparedDestination != nil {
		preparedKind, hasPreparedKind := rewritePrepared(op.PreparedDestination, spec)
		if !hasDestinationKind {
			destinationKind, hasDestinationKind = preparedKind, hasPreparedKind
		}
	}
	if id := op.Selection.TargetTemplateID; id != nil {
		if hasDestinationKind {
			if err := rewriteTemplate(id, destinationKind, spec); err != nil {
				return err
			}
		} else if op.DestinationTarget == nil && op.PreparedDestination == nil {
			if err := rewriteUnambiguousTemplate(id, spec, kinds, resolved); err != nil {
				return err
			}
		}
	}
	if preparation := op.AcceptedPreparation; preparation != nil {
		if hasSourceKind {
			if err := rewriteTemplate(&preparation.SourceTargetTemplateID, sourceKind, spec); err != nil {
				return err
			}
		} else if op.SourceTarget == nil {
			if err := rewriteUnambiguousTemplate(&preparation.SourceTargetTemplateID, spec, kinds, resolved); err != nil {
				return err
			}
		}
		if id := preparation.Selection.TargetTemplateID; id != nil {
			if hasDestinationKind {
				if err := rewriteTemplate(id, destinationKind, spec); err != nil {
					return err
				}
			} else if op.DestinationTarget == nil && op.PreparedDestination == nil {
				if err := rewriteUnambiguousTemplate(id, spec, kinds, resolved); err != nil {
					return err
				}
			}
		}
	}
	if op.Checkpoint != nil {
		rewriteArchive(&op.Checkpoint.ArchivePath, spec)
	}
	if op.RecoverySession != nil {
		if err := rewriteSession(op.RecoverySession, spec); err != nil {
			return err
		}
	}
	for index := range op.GrantedKeys {
		grant := &op.GrantedKeys[index]
		// `private_key_path` and `known_hosts_path` live on the move peer
		// host where deferred cleanup runs `rm -f`; only the controller-side
		// SSH arguments used to reach that peer move with the daemon.
		if grant.SSHTarget != nil {
			grant.SSHTarget.SSHArgs = slices.Clone(grant.SSHTarget.SSHArgs)
			spec.migrationPaths().RelocateSSHArgs(grant.SSHTarget.SSHArgs)
		}
	}
	return nil
}

func rewriteLegacyMove(op *core.LegacyMoveOperation, sessionID string, spec *MigrationRewriteSpec, kinds map[string]map[string]struct{}) error {
	resolved := op.IsResolved()
	for _, target := range []core.TargetLocator{op.SourceTarget, op.DestinationTarget} {
		if target != nil {
			if err := checkLocatorRoot(target, sessionID, spec); err != nil {
				return err
			}
		}
	}
	if prepared := op.PreparedDestination; prepared != nil {
		if target := prepared.Target(); target != nil {
			if err := checkLocatorRoot(target, sessionID, spec); err != nil {
				return err
			}
		}
	}
	sourceKind, hasSourceKind := "", false
	if op.SourceTarget != nil {
		sourceKind, hasSourceKind = localLocatorKind(op.SourceTarget)
	}
	destinationKind, hasDestinationKind := "", false
	if op.DestinationTarget != nil {
		destinationKind, hasDestinationKind = localLocatorKind(op.DestinationTarget)
	}
	if op.SourceTarget != nil {
		rewriteLocator(&op.SourceTarget, spec)
	}
	if op.DestinationTarget != nil {
		rewriteLocator(&op.DestinationTarget, spec)
	}
	if hasSourceKind {
		if err := rewriteTemplate(&op.SourceTargetTemplateID, sourceKind, spec); err != nil {
			return err
		}
	} else if op.SourceTarget == nil {
		if err := rewriteUnambiguousTemplate(&op.SourceTargetTemplateID, spec, kinds, resolved); err != nil {
			return err
		}
	}
	if op.PreparedDestination != nil {
		preparedKind, hasPreparedKind := rewritePrepared(op.PreparedDestination, spec)
		if !hasDestinationKind {
			destinationKind, hasDestinationKind = preparedKind, hasPreparedKind
		}
	}
	if selection := op.Selection; selection != nil && selection.TargetTemplateID != nil {
		id := selection.TargetTemplateID
		if hasDestinationKind {
			if err := rewriteTemplate(id, destinationKind, spec); err != nil {
				return err
			}
		} else if op.DestinationTarget == nil && op.PreparedDestination == nil {
			if err := rewriteUnambiguousTemplate(id, spec, kinds, resolved); err != nil {
				return err
			}
		}
	}
	if op.Checkpoint != nil {
		rewriteArchive(&op.Checkpoint.ArchivePath, spec)
	}
	if op.Handoff != nil {
		rewriteArchive(&op.Handoff.ArchivePath, spec)
	}
	if op.RecoverySession != nil {
		if err := rewriteSession(op.RecoverySession, spec); err != nil {
			return err
		}
	}
	return nil
}

// migrateJSONText is serde_json::to_string of an optional value: nil for
// None.
func migrateJSONText[T any](value *T) (*string, error) {
	if value == nil {
		return nil, nil
	}
	encoded, err := core.SerdeJSON(value)
	if err != nil {
		return nil, err
	}
	text := string(encoded)
	return &text, nil
}

// ApplyStoreMigration rewrites the fenced destination copy. The source
// fence is never cleared here.
func ApplyStoreMigration(path string, spec *MigrationRewriteSpec) (StoreRewriteSummary, error) {
	var summary StoreRewriteSummary
	if spec.SourceSSH.Host == "local" {
		return summary, errors.New("source host alias 'local' is reserved; choose another --source-host alias for host A")
	}
	connection, err := openWritableIgnoringFence(path)
	if err != nil {
		return summary, err
	}
	defer connection.Close()
	tx, err := connection.BeginWith(TransactionImmediate)
	if err != nil {
		return summary, err
	}
	defer tx.Rollback()
	fence, err := readStoreFence(tx)
	if err != nil {
		return summary, err
	}
	if fence == nil {
		return summary, errors.New("staged store is not fenced")
	}
	if !fence.MatchesSnapshot(&spec.ExpectedFence) {
		return summary, errors.New("staged store fence does not match migration source")
	}
	configuredKinds := map[string]map[string]struct{}{}
	for id, kinds := range spec.SourceTemplates {
		configured := map[string]struct{}{}
		for kind := range kinds {
			configured[kind] = struct{}{}
		}
		configuredKinds[id] = configured
	}
	remoteTemplates := map[string]struct{}{}
	for _, id := range spec.RemoteTemplateIDs {
		remoteTemplates[id] = struct{}{}
	}
	preconditions, err := InspectMigrationPreconditionsWithTemplates(tx, spec.OldDataRoot, configuredKinds, remoteTemplates)
	if err != nil {
		return summary, err
	}
	if len(preconditions.Blockers) > 0 {
		return summary, fmt.Errorf("migration blocked: %s", strings.Join(preconditions.Blockers, "; "))
	}
	inventory, err := InspectMigrationInventory(tx)
	if err != nil {
		return summary, err
	}
	templateKinds := inventory.LocalTemplateKinds
	effectiveSpec := *spec
	effectiveSpec.RemoteTemplateIDs = slices.Clone(spec.RemoteTemplateIDs)
	for id := range inventory.RemoteTemplateIDs {
		if !effectiveSpec.remoteTemplate(id) {
			effectiveSpec.RemoteTemplateIDs = append(effectiveSpec.RemoteTemplateIDs, id)
		}
	}
	spec = &effectiveSpec
	var maxDiscoverySeq int64
	if err := tx.QueryRow("SELECT COALESCE(MAX(sequence),0) FROM project_discovery_changes").Scan(&maxDiscoverySeq); err != nil {
		return summary, err
	}

	targets, err := readTargets(tx, nil)
	if err != nil {
		return summary, err
	}
	localSessions := map[string]string{}
	for id, target := range targets {
		if kind, ok := localLocatorKind(target); ok {
			localSessions[id] = kind
		}
	}

	type sessionRow struct {
		id, template      string
		runtime, worktree *string
	}
	var sessions []sessionRow
	if err := migrateQueryRows(tx, "SELECT session_id,target_template_id,target_runtime_json,managed_worktree FROM sessions", nil, func(scan func(...any) error) error {
		var row sessionRow
		if err := scan(&row.id, &row.template, &row.runtime, &row.worktree); err != nil {
			return err
		}
		sessions = append(sessions, row)
		return nil
	}); err != nil {
		return summary, err
	}
	type originalSession struct {
		template string
		kind     string
		hasKind  bool
	}
	originalSessions := map[string]originalSession{}
	for _, row := range sessions {
		template := row.template
		var runtime *core.TargetRuntimeSettings
		if row.runtime != nil {
			var decoded core.TargetRuntimeSettings
			if err := json.Unmarshal([]byte(*row.runtime), &decoded); err != nil {
				return summary, fmt.Errorf("decode runtime for %s: %w", row.id, err)
			}
			runtime = &decoded
		}
		kind, hasKind := localSessions[row.id]
		if !hasKind {
			if _, placed := targets[row.id]; !placed && runtime != nil {
				if _, local := runtime.Connection.(core.TargetConnectionLocal); local && migrateLocalRuntimeKind(runtime.Kind) {
					kind, hasKind = runtime.Kind, true
				}
			}
		}
		recorded, hasRecorded := "", false
		if target, placed := targets[row.id]; placed {
			recorded, hasRecorded = core.LocatorKindName(target), true
		} else if runtime != nil {
			recorded, hasRecorded = runtime.Kind, true
		}
		originalSessions[row.id] = originalSession{template: template, kind: recorded, hasKind: hasRecorded}
		if hasKind {
			if err := rewriteTemplate(&template, kind, spec); err != nil {
				return summary, err
			}
		}
		rewriteOptionalRuntime(&runtime, kind, hasKind, spec)
		var worktree *core.ManagedWorktree
		if row.worktree != nil {
			var decoded core.ManagedWorktree
			if err := json.Unmarshal([]byte(*row.worktree), &decoded); err != nil {
				return summary, fmt.Errorf("decode worktree for %s: %w", row.id, err)
			}
			worktree = &decoded
			rewriteWorktree(worktree, spec)
		}
		runtimeText, err := migrateJSONText(runtime)
		if err != nil {
			return summary, err
		}
		worktreeText, err := migrateJSONText(worktree)
		if err != nil {
			return summary, err
		}
		if _, err := tx.Exec("UPDATE sessions SET target_template_id=?2,target_runtime_json=?3,managed_worktree=?4 WHERE session_id=?1",
			row.id, template, runtimeText, worktreeText); err != nil {
			return summary, err
		}
		summary.Sessions++
	}

	for _, id := range slices.Sorted(maps.Keys(localSessions)) {
		migrated := targets[id]
		rewriteLocator(&migrated, spec)
		if err := validateTargetForStore(migrated, id); err != nil {
			return summary, err
		}
		fields, err := storedTargetValues(migrated)
		if err != nil {
			return summary, err
		}
		if _, err := tx.Exec("UPDATE session_targets SET kind=?2,host=?3,resource_id=?4,address=?5,workspace=?6,worker_id=?7,workspace_storage=?8,borrowed_from=?9,data_root=?10,machine_id=?11 WHERE session_id=?1",
			id, fields.Kind, fields.Host, fields.Resource, fields.Address, blobColumn(fields.Workspace), fields.WorkerID,
			fields.WorkspaceStorage, fields.BorrowedFrom, blobColumn(fields.DataRoot), spec.SourceMachineID.String()); err != nil {
			return summary, err
		}
		summary.SessionTargets++
	}

	type leaseRow struct {
		lease, kind, template string
		runtime               *string
	}
	var leases []leaseRow
	if err := migrateQueryRows(tx, "SELECT lease_id,kind,target_template_id,runtime_json FROM environment_workers", nil, func(scan func(...any) error) error {
		var row leaseRow
		if err := scan(&row.lease, &row.kind, &row.template, &row.runtime); err != nil {
			return err
		}
		leases = append(leases, row)
		return nil
	}); err != nil {
		return summary, err
	}
	localLeases := map[string]string{}
	for _, row := range leases {
		if migrateLocalRuntimeKind(row.kind) {
			localLeases[row.lease] = row.kind
		}
	}
	for _, row := range leases {
		template := row.template
		local := migrateLocalRuntimeKind(row.kind)
		if local {
			if err := rewriteTemplate(&template, row.kind, spec); err != nil {
				return summary, err
			}
		}
		var runtime *core.TargetRuntimeSettings
		if row.runtime != nil {
			var decoded core.TargetRuntimeSettings
			if err := json.Unmarshal([]byte(*row.runtime), &decoded); err != nil {
				return summary, fmt.Errorf("decode runtime for lease %s: %w", row.lease, err)
			}
			runtime = &decoded
		}
		rewriteOptionalRuntime(&runtime, row.kind, local, spec)
		runtimeText, err := migrateJSONText(runtime)
		if err != nil {
			return summary, err
		}
		if kind, ok := rewrittenKind(row.kind); ok {
			if _, err := tx.Exec("UPDATE environment_workers SET kind=?2,host=?3,workspace=CASE WHEN ?2='ssh-host-bare' THEN NULL ELSE workspace END,data_root=CASE WHEN ?2='ssh-host-bare' THEN ?4 ELSE data_root END,machine_id=?5,target_template_id=?6,runtime_json=?7 WHERE lease_id=?1",
				row.lease, kind, spec.SourceSSH.Host, pathToBlob(spec.OldDataRoot), spec.SourceMachineID.String(), template, runtimeText); err != nil {
				return summary, err
			}
		} else if _, err := tx.Exec("UPDATE environment_workers SET runtime_json=?2 WHERE lease_id=?1", row.lease, runtimeText); err != nil {
			return summary, err
		}
		summary.EnvironmentWorkers++
	}

	type environmentRow struct {
		id, text, owner string
		lease           *string
	}
	var environments []environmentRow
	if err := migrateQueryRows(tx, "SELECT e.environment_id,e.placement_json,e.target_lease_id,e.owner_session_id FROM environments e", nil, func(scan func(...any) error) error {
		var row environmentRow
		if err := scan(&row.id, &row.text, &row.lease, &row.owner); err != nil {
			return err
		}
		environments = append(environments, row)
		return nil
	}); err != nil {
		return summary, err
	}
	for _, row := range environments {
		var placement EnvironmentPlacement
		if err := json.Unmarshal([]byte(row.text), &placement); err != nil {
			return summary, fmt.Errorf("decode environment %s: %w", row.id, err)
		}
		kind, hasKind := "", false
		if row.lease != nil {
			kind, hasKind = localLeases[*row.lease]
		} else if runtime := placement.Runtime; runtime != nil {
			if _, local := runtime.Connection.(core.TargetConnectionLocal); local && migrateLocalRuntimeKind(runtime.Kind) {
				kind, hasKind = runtime.Kind, true
			}
		}
		if hasKind {
			if err := rewriteTemplate(&placement.TargetTemplateID, kind, spec); err != nil {
				return summary, err
			}
		}
		rewriteOptionalRuntime(&placement.Runtime, kind, hasKind, spec)
		if placement.ManagedWorktree != nil {
			rewriteWorktree(placement.ManagedWorktree, spec)
		}
		if prepared := placement.PreparedDestination; prepared != nil {
			if target := prepared.Destination.Target(); target != nil {
				if err := checkLocatorRoot(target, row.owner, spec); err != nil {
					return summary, err
				}
			}
			rewritePrepared(&prepared.Destination, spec)
		}
		encoded, err := core.SerdeJSON(placement)
		if err != nil {
			return summary, err
		}
		if _, err := tx.Exec("UPDATE environments SET placement_json=?2 WHERE environment_id=?1", row.id, string(encoded)); err != nil {
			return summary, err
		}
		summary.Environments++
	}

	type textRow struct{ id, text string }
	readTextRows := func(query string) ([]textRow, error) {
		var rows []textRow
		err := migrateQueryRows(tx, query, nil, func(scan func(...any) error) error {
			var row textRow
			if err := scan(&row.id, &row.text); err != nil {
				return err
			}
			rows = append(rows, row)
			return nil
		})
		return rows, err
	}
	moves, err := readTextRows("SELECT session_id,operation_json FROM session_moves")
	if err != nil {
		return summary, err
	}
	for _, row := range moves {
		normalized, err := normalizeStoredMove(tx, row.id, row.text)
		if err != nil {
			return summary, err
		}
		stored, err := core.DecodeStoredMoveOperationJSON(normalized)
		if err != nil {
			return summary, fmt.Errorf("decode Move for %s: %w", row.id, err)
		}
		var encoded []byte
		if op := stored.Current; op != nil {
			if err := rewriteMove(op, spec, templateKinds); err != nil {
				return summary, err
			}
			encoded, err = core.SerdeJSON(op)
		} else {
			if err := rewriteLegacyMove(stored.Legacy, row.id, spec, templateKinds); err != nil {
				return summary, err
			}
			encoded, err = core.SerdeJSON(stored.Legacy)
		}
		if err != nil {
			return summary, err
		}
		if _, err := tx.Exec("UPDATE session_moves SET operation_json=?2 WHERE session_id=?1", row.id, string(encoded)); err != nil {
			return summary, err
		}
		summary.Moves++
	}

	restarts, err := readTextRows("SELECT session_id,target_json FROM worker_restart_intents")
	if err != nil {
		return summary, err
	}
	for _, row := range restarts {
		target, err := core.UnmarshalTargetLocator([]byte(row.text))
		if err != nil {
			return summary, fmt.Errorf("decode worker restart target for %s: %w", row.id, err)
		}
		if bare, ok := target.(core.TargetLocatorLocalBare); ok &&
			!core.PathEqual(bare.WorkerRoot, core.DataLayoutAt(spec.OldDataRoot).WorkerRoot(row.id)) {
			return summary, fmt.Errorf("worker restart for %s has a nonconforming local worker root", row.id)
		}
		rewriteLocator(&target, spec)
		encoded, err := core.SerdeJSON(target)
		if err != nil {
			return summary, err
		}
		if _, err := tx.Exec("UPDATE worker_restart_intents SET target_json=?2 WHERE session_id=?1", row.id, string(encoded)); err != nil {
			return summary, err
		}
	}

	retained, err := readTextRows("SELECT operation_id,source_json FROM retained_move_sources")
	if err != nil {
		return summary, err
	}
	for _, row := range retained {
		var session core.SessionRecord
		if err := json.Unmarshal([]byte(row.text), &session); err != nil {
			return summary, fmt.Errorf("decode retained source %s: %w", row.id, err)
		}
		if err := rewriteSession(&session, spec); err != nil {
			return summary, err
		}
		encoded, err := core.SerdeJSON(session)
		if err != nil {
			return summary, err
		}
		if _, err := tx.Exec("UPDATE retained_move_sources SET source_json=?2 WHERE operation_id=?1", row.id, string(encoded)); err != nil {
			return summary, err
		}
	}

	if _, err := tx.Exec("DELETE FROM host_snapshot_cache WHERE host='local'"); err != nil {
		return summary, err
	}
	type cacheRow struct {
		id   int64
		host string
	}
	var caches []cacheRow
	if err := migrateQueryRows(tx, "SELECT id,host FROM host_snapshot_cache WHERE host LIKE 'ssh:%'", nil, func(scan func(...any) error) error {
		var row cacheRow
		if err := scan(&row.id, &row.host); err != nil {
			return err
		}
		caches = append(caches, row)
		return nil
	}); err != nil {
		return summary, err
	}
	for _, row := range caches {
		encodedKey, ok := strings.CutPrefix(row.host, "ssh:")
		if !ok {
			return summary, fmt.Errorf("invalid SSH snapshot cache key %d", row.id)
		}
		var ssh core.SshTarget
		if err := json.Unmarshal([]byte(encodedKey), &ssh); err != nil {
			return summary, fmt.Errorf("decode SSH snapshot cache key %d: %w", row.id, err)
		}
		spec.migrationPaths().RelocateSSHArgs(ssh.SSHArgs)
		encoded, err := core.SerdeJSON(ssh)
		if err != nil {
			return summary, err
		}
		if _, err := tx.Exec("UPDATE host_snapshot_cache SET host=?2 WHERE id=?1", row.id, "ssh:"+string(encoded)); err != nil {
			return summary, err
		}
	}
	for _, table := range []string{"host_container_sizes", "project_locations"} {
		if _, err := tx.Exec(fmt.Sprintf("UPDATE OR IGNORE %s SET host=?1 WHERE host='local'", table), spec.SourceSSH.Host); err != nil {
			return summary, err
		}
		// A colliding destination row already owns this key. Keep it and
		// remove the old alias, which would otherwise name host B after
		// cutover.
		if _, err := tx.Exec(fmt.Sprintf("DELETE FROM %s WHERE host='local'", table)); err != nil {
			return summary, err
		}
	}
	for _, hosts := range [][2]string{
		{"local", spec.SourceSSH.Host},
		{"project:local", "project:" + spec.SourceSSH.Host},
	} {
		oldHost, newHost := hosts[0], hosts[1]
		if _, err := tx.Exec("UPDATE OR IGNORE mount_history SET host=?2 WHERE host=?1", oldHost, newHost); err != nil {
			return summary, err
		}
		var remaining [][]byte
		if err := migrateQueryRows(tx, "SELECT source FROM mount_history WHERE host=?1 ORDER BY ordinal", []any{oldHost}, func(scan func(...any) error) error {
			var source []byte
			if err := scan(&source); err != nil {
				return err
			}
			remaining = append(remaining, source)
			return nil
		}); err != nil {
			return summary, err
		}
		for _, source := range remaining {
			if _, err := tx.Exec("INSERT OR IGNORE INTO mount_history(host,source,ordinal) VALUES (?1,?2,(SELECT COALESCE(MAX(ordinal)+1,0) FROM mount_history WHERE host=?1))", newHost, source); err != nil {
				return summary, err
			}
		}
		if _, err := tx.Exec("DELETE FROM mount_history WHERE host=?1", oldHost); err != nil {
			return summary, err
		}
	}
	type changeRow struct {
		sequence     int64
		id, template string
		worktree     *string
		processed    bool
	}
	var changes []changeRow
	if err := migrateQueryRows(tx, "SELECT d.sequence,d.session_id,d.target_template_id,d.managed_worktree, d.sequence <= (SELECT sequence FROM project_discovery_progress WHERE singleton=1) AND NOT EXISTS(SELECT 1 FROM project_discovery_failures f WHERE f.sequence=d.sequence) FROM project_discovery_changes d WHERE d.sequence<=?1", []any{maxDiscoverySeq}, func(scan func(...any) error) error {
		var row changeRow
		if err := scan(&row.sequence, &row.id, &row.template, &row.worktree, &row.processed); err != nil {
			return err
		}
		changes = append(changes, row)
		return nil
	}); err != nil {
		return summary, err
	}
	for _, row := range changes {
		template := row.template
		var worktree *core.ManagedWorktree
		if row.worktree != nil {
			var decoded core.ManagedWorktree
			if err := json.Unmarshal([]byte(*row.worktree), &decoded); err != nil {
				return summary, err
			}
			worktree = &decoded
			rewriteWorktree(worktree, spec)
		}
		if kinds, ok := spec.SourceTemplates[template]; ok {
			ambiguous := func() error {
				return fmt.Errorf("project discovery change %d has ambiguous historical template %s", row.sequence, core.RustDebugString(template))
			}
			if !mixedTemplateKinds(len(kinds), spec.remoteTemplate(template)) {
				if len(kinds) > 0 {
					if err := rewriteTemplate(&template, slices.Sorted(maps.Keys(kinds))[0], spec); err != nil {
						return summary, err
					}
				}
			} else if !row.processed {
				original, ok := originalSessions[row.id]
				if !ok || original.template != template || !original.hasKind {
					return summary, ambiguous()
				}
				if migrateLocalRuntimeKind(original.kind) {
					if _, known := kinds[original.kind]; !known {
						return summary, ambiguous()
					}
					if err := rewriteTemplate(&template, original.kind, spec); err != nil {
						return summary, err
					}
				}
			}
		}
		worktreeText, err := migrateJSONText(worktree)
		if err != nil {
			return summary, err
		}
		if _, err := tx.Exec("UPDATE project_discovery_changes SET target_template_id=?2,managed_worktree=?3 WHERE sequence=?1", row.sequence, template, worktreeText); err != nil {
			return summary, err
		}
	}
	if _, err := tx.Exec("DELETE FROM project_discovery_changes WHERE sequence>?1", maxDiscoverySeq); err != nil {
		return summary, err
	}
	for _, table := range []string{"project_seed_homes", "project_seed_failures"} {
		var homes [][]byte
		if err := migrateQueryRows(tx, fmt.Sprintf("SELECT DISTINCT home FROM %s", table), nil, func(scan func(...any) error) error {
			var home []byte
			if err := scan(&home); err != nil {
				return err
			}
			homes = append(homes, home)
			return nil
		}); err != nil {
			return summary, err
		}
		for _, home := range homes {
			path := blobToPath(home)
			if core.PathStartsWith(path, spec.OldHome) || core.PathStartsWith(path, spec.OldConfigRoot) {
				if _, err := tx.Exec(fmt.Sprintf("DELETE FROM %s WHERE home=?1", table), home); err != nil {
					return summary, err
				}
			}
		}
	}
	if _, err := tx.Exec("UPDATE detached_drafts SET owner_pid=NULL"); err != nil {
		return summary, err
	}
	for _, id := range slices.Sorted(maps.Keys(spec.PinnedMemoryKeys)) {
		if err := pinSessionMemoryKeyWith(tx, id, spec.PinnedMemoryKeys[id]); err != nil {
			return summary, err
		}
		summary.PinnedMemoryKeys++
	}
	type archiveRow struct {
		id      string
		archive []byte
	}
	var archives []archiveRow
	if err := migrateQueryRows(tx, "SELECT session_id,archive_path FROM session_checkpoints", nil, func(scan func(...any) error) error {
		var row archiveRow
		if err := scan(&row.id, &row.archive); err != nil {
			return err
		}
		archives = append(archives, row)
		return nil
	}); err != nil {
		return summary, err
	}
	for _, row := range archives {
		path := blobToPath(row.archive)
		if components := core.PathComponents(path); len(components) == 1 && migrateIsSingleNormalComponent(path) {
			staged := core.PathPush(spec.StagedSessionsDir, components[0])
			if info, err := os.Stat(staged); err != nil || !info.Mode().IsRegular() {
				return summary, fmt.Errorf("managed checkpoint for %s is missing: %s", row.id, staged)
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return summary, err
	}
	connection.Close()
	// The rewrite is committed; a crash or failure here leaves it durable,
	// so the caller can repeat this function or only the truncation.
	if err := CheckpointTruncateFencedStore(path); err != nil {
		return summary, err
	}
	return summary, nil
}

// CheckpointTruncateFencedStore folds the staged store's WAL into its main
// file and truncates it, so the file can be moved alone. The store stays
// fenced. Safe to repeat.
func CheckpointTruncateFencedStore(path string) error {
	connection, err := openWritableIgnoringFence(path)
	if err != nil {
		return err
	}
	defer connection.Close()
	fence, err := readStoreFence(connection)
	if err != nil {
		return err
	}
	if fence == nil {
		return errors.New("staged store is not fenced")
	}
	return truncateStoreWAL(connection)
}

func CheckpointTruncateStore(path string) (err error) {
	c, err := OpenConnectionReadWrite(path)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, c.Close()) }()
	return truncateStoreWAL(c)
}

func truncateStoreWAL(connection *Connection) error {
	var busy, logFrames, checkpointed int64
	if err := connection.QueryRow("PRAGMA wal_checkpoint(TRUNCATE)").Scan(&busy, &logFrames, &checkpointed); err != nil {
		return err
	}
	if busy != 0 {
		return errors.New("could not truncate staged store WAL: another connection holds it")
	}
	return nil
}
