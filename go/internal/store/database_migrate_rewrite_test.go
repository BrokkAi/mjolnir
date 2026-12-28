// Port of the tests in mj-store/src/database/migrate/rewrite.rs.

package store

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func rewriteTestText(t *testing.T, connection Queryer, query string, args ...any) string {
	t.Helper()
	var text string
	schemaTestRow(t, connection, query, args, &text)
	return text
}

func rewriteTestJSON(t *testing.T, value any) string {
	t.Helper()
	encoded, err := core.SerdeJSON(value)
	schemaTestMust(t, err)
	return string(encoded)
}

func assertRecordedTarget(t *testing.T, connection Queryer, id, expectedKind string) {
	t.Helper()
	targets, err := readTargets(connection, &id)
	schemaTestMust(t, err)
	target, ok := targets[id]
	if !ok {
		t.Fatalf("no target for %s", id)
	}
	var runtime core.TargetRuntimeSettings
	schemaTestMust(t, json.Unmarshal([]byte(rewriteTestText(t, connection, "SELECT target_runtime_json FROM sessions WHERE session_id=?1", id)), &runtime))
	if runtime.Kind != expectedKind {
		t.Fatalf("runtime kind %q, want %q", runtime.Kind, expectedKind)
	}
	if _, err := core.TargetsTargetLocatorFromRecordedTarget(core.RecordedTarget{Locator: target, Runtime: &runtime, SessionID: id}); err != nil {
		t.Fatal(err)
	}
}

func rewriteFixture(t *testing.T) (string, string, MigrationRewriteSpec) {
	t.Helper()
	root := t.TempDir()
	old := "/old-data"
	oldConfig := filepath.Join(root, "old-home/config")
	newConfig := filepath.Join(root, "new-home/config")
	staged := filepath.Join(root, "staged")
	schemaTestMust(t, os.MkdirAll(filepath.Join(staged, "sessions"), 0o777))
	path := filepath.Join(staged, "mj.sqlite3")
	fence := StoreFenceRecord{
		Destination:   "b",
		FencedAt:      "now",
		FencedHost:    "a",
		FencedDataDir: old,
		Note:          nil,
	}
	user := "alice"
	identity := filepath.Join(oldConfig, "ec2/source/key")
	machine, err := core.NewMachineID("source")
	schemaTestMust(t, err)
	spec := MigrationRewriteSpec{
		ExpectedFence:     fence,
		OldDataRoot:       old,
		NewDataRoot:       filepath.Join(root, "new-data"),
		OldConfigRoot:     oldConfig,
		NewConfigRoot:     newConfig,
		OldHome:           filepath.Join(root, "old-home"),
		NewHome:           filepath.Join(root, "new-home"),
		RemoteTemplateIDs: []string{},
		SourceSSH: core.SshConnection{
			Host:         "source",
			User:         &user,
			IdentityFile: &identity,
			ExtraArgs:    []string{},
		},
		SourceMachineID: machine,
		SourceTemplates: SourceTemplateMap{
			"local": {"local-bare": "source-bare"},
		},
		PinnedMemoryKeys:  map[string]string{"one": strings.Repeat("a", 64)},
		StagedSessionsDir: filepath.Join(staged, "sessions"),
	}
	return root, path, spec
}

func rewriteTestLocalBare(spec *MigrationRewriteSpec, id string) core.TargetLocator {
	return core.TargetLocatorLocalBare{WorkerRoot: core.DataLayoutAt(spec.OldDataRoot).WorkerRoot(id)}
}

// rewriteSaveSourceSession records record in the staged store as the source
// machine wrote it. The source is another machine, whose local bare worker
// root lies under its own data root (spec.OldDataRoot); the rewrite is what
// turns that root into a host-bare target. This machine's store accepts a
// local bare root only as a path on this machine (a drive path on Windows),
// so the record is saved with its root spelled for this machine, and the
// copies the save made of that root (the target, its environment worker and
// the environment's placement) are then set back to the source's text. A root
// that is already a path here, as on Unix, is saved as it is.
func rewriteSaveSourceSession(t *testing.T, path string, record core.SessionRecord) {
	t.Helper()
	bare, ok := record.Target.(core.TargetLocatorLocalBare)
	if !ok {
		schemaTestSaveSession(t, path, record)
		return
	}
	here := record
	here.Target = core.TargetLocatorLocalBare{WorkerRoot: core.LocalPathFixture(filepath.ToSlash(bare.WorkerRoot))}
	schemaTestSaveSession(t, path, here)
	connection := schemaTestOpen(t, path)
	schemaTestExec(t, connection, "UPDATE session_targets SET workspace=?2 WHERE session_id=?1 AND kind='local-bare'", record.ID, pathToBlob(bare.WorkerRoot))
	schemaTestExec(t, connection, "UPDATE environment_workers SET workspace=?2 WHERE worker_session_id=?1 AND kind='local-bare'", record.ID, pathToBlob(bare.WorkerRoot))
	rows, err := connection.Query("SELECT environment_id,placement_json FROM environments WHERE owner_session_id=?1", record.ID)
	schemaTestMust(t, err)
	placements := map[string]EnvironmentPlacement{}
	for rows.Next() {
		var id, encoded string
		schemaTestMust(t, rows.Scan(&id, &encoded))
		var placement EnvironmentPlacement
		schemaTestMust(t, json.Unmarshal([]byte(encoded), &placement))
		placements[id] = placement
	}
	schemaTestMust(t, rows.Err())
	schemaTestMust(t, rows.Close())
	for id, placement := range placements {
		placement.Target = record.Target
		schemaTestExec(t, connection, "UPDATE environments SET placement_json=?2 WHERE environment_id=?1", id, rewriteTestJSON(t, placement))
	}
	schemaTestMust(t, connection.Close())
}

func TestMigrationRewriteIsFencedAndRollsBackMissingManagedCheckpoint(t *testing.T) {
	_, path, spec := rewriteFixture(t)
	encoded, err := json.Marshal(spec)
	schemaTestMust(t, err)
	var transferred MigrationRewriteSpec
	schemaTestMust(t, json.Unmarshal(encoded, &transferred))
	if !reflect.DeepEqual(transferred.ExpectedFence, spec.ExpectedFence) {
		t.Fatalf("fence %+v, want %+v", transferred.ExpectedFence, spec.ExpectedFence)
	}
	if !reflect.DeepEqual(transferred.SourceTemplates, spec.SourceTemplates) {
		t.Fatalf("templates %v, want %v", transferred.SourceTemplates, spec.SourceTemplates)
	}
	record := session("one", "project")
	record.Checkpoint = nil
	record.Target = rewriteTestLocalBare(&spec, "one")
	runtime := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateLocalBare{})
	record.TargetRuntime = &runtime
	projectDirectory := core.LocalPathFixture("/work/project")
	record.ProjectDirectory = &projectDirectory
	rewriteSaveSourceSession(t, path, record)
	connection := schemaTestOpen(t, path)
	readKind := func() string {
		t.Helper()
		return rewriteTestText(t, connection, "SELECT kind FROM session_targets WHERE session_id='one'")
	}
	if _, err := ApplyStoreMigration(path, &spec); err == nil {
		t.Fatal("an unfenced store was rewritten")
	}
	if kind := readKind(); kind != "local-bare" {
		t.Fatal(kind)
	}
	schemaTestMust(t, setStoreFence(connection, &spec.ExpectedFence))
	wrong := spec
	wrong.ExpectedFence.Destination = "wrong"
	if _, err := ApplyStoreMigration(path, &wrong); err == nil {
		t.Fatal("a store with another fence was rewritten")
	}
	if kind := readKind(); kind != "local-bare" {
		t.Fatal(kind)
	}
	schemaTestExec(t, connection, "INSERT INTO session_checkpoints(session_id,archive_path,sha256,created_at,event_frontier) VALUES ('one',?1,?2,'now',0)",
		pathToBlob("archive.hel.zip"), strings.Repeat("a", 64))
	if _, err := ApplyStoreMigration(path, &spec); err == nil {
		t.Fatal("a store missing its managed checkpoint was rewritten")
	}
	if kind := readKind(); kind != "local-bare" {
		t.Fatal(kind)
	}
	if key, err := readPinnedMemoryKeyWith(connection, "one"); err != nil || key != nil {
		t.Fatalf("pinned key %v, %v", key, err)
	}
	schemaTestMust(t, os.WriteFile(filepath.Join(spec.StagedSessionsDir, "archive.hel.zip"), []byte("archive"), 0o666))
	schemaTestMust(t, connection.Close())
	summary, err := ApplyStoreMigration(path, &spec)
	schemaTestMust(t, err)
	if summary.SessionTargets != 1 {
		t.Fatalf("%+v", summary)
	}
	connection = schemaTestOpen(t, path)
	var kind, host, machine string
	var workspace, dataRoot []byte
	schemaTestRow(t, connection, "SELECT kind,host,workspace,data_root,machine_id FROM session_targets WHERE session_id='one'", nil,
		&kind, &host, &workspace, &dataRoot, &machine)
	if kind != "ssh-host-bare" || host != "source" || machine != "source" {
		t.Fatalf("(%q, %q, %q)", kind, host, machine)
	}
	if workspace != nil {
		t.Fatalf("workspace %q", workspace)
	}
	if got := blobToPath(dataRoot); !core.PathEqual(got, spec.OldDataRoot) {
		t.Fatalf("data root %q", got)
	}
	assertRecordedTarget(t, connection, "one", "ssh-host-bare")
	if key, err := readPinnedMemoryKeyWith(connection, "one"); err != nil || key == nil || *key != strings.Repeat("a", 64) {
		t.Fatalf("pinned key %v, %v", key, err)
	}
	if fence, err := readStoreFence(connection); err != nil || fence == nil {
		t.Fatalf("fence %v, %v", fence, err)
	}
	var discovery int64
	schemaTestRow(t, connection, "SELECT count(*) FROM project_discovery_changes", nil, &discovery)
	if discovery != 1 {
		t.Fatalf("session UPDATE must not create discovery work: %d", discovery)
	}
}

func TestMigrationRewriteIsIdempotentWhenRetriedAfterCommit(t *testing.T) {
	_, path, spec := rewriteFixture(t)
	record := session("one", "project")
	record.Checkpoint = nil
	record.Target = rewriteTestLocalBare(&spec, "one")
	runtime := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateLocalBare{})
	record.TargetRuntime = &runtime
	projectDirectory := core.LocalPathFixture("/work/project")
	record.ProjectDirectory = &projectDirectory
	rewriteSaveSourceSession(t, path, record)
	connection := schemaTestOpen(t, path)
	schemaTestMust(t, setStoreFence(connection, &spec.ExpectedFence))
	schemaTestMust(t, connection.Close())
	snapshot := func() []string {
		t.Helper()
		connection := schemaTestOpen(t, path)
		defer connection.Close()
		var rows []string
		for _, query := range []string{
			"SELECT kind||host||machine_id||hex(data_root) FROM session_targets",
			"SELECT target_template_id||coalesce(target_runtime_json,'') FROM sessions",
			"SELECT session_id||memory_key FROM session_memory_keys",
			"SELECT sequence||target_template_id FROM project_discovery_changes",
			"SELECT destination||fenced_host FROM store_fence",
		} {
			result, err := connection.Query(query)
			schemaTestMust(t, err)
			for result.Next() {
				var row string
				schemaTestMust(t, result.Scan(&row))
				rows = append(rows, row)
			}
			schemaTestMust(t, result.Err())
			schemaTestMust(t, result.Close())
		}
		return rows
	}
	first, err := ApplyStoreMigration(path, &spec)
	schemaTestMust(t, err)
	afterFirst := snapshot()
	// A crash after the commit but before the rename leaves this state
	// behind.
	second, err := ApplyStoreMigration(path, &spec)
	schemaTestMust(t, err)
	if first.SessionTargets != 1 {
		t.Fatalf("%+v", first)
	}
	if second.PinnedMemoryKeys != first.PinnedMemoryKeys {
		t.Fatalf("%+v, then %+v", first, second)
	}
	if got := snapshot(); !slices.Equal(got, afterFirst) {
		t.Fatalf("%q, then %q", afterFirst, got)
	}
	// Truncation alone is repeatable and leaves an empty WAL.
	schemaTestMust(t, CheckpointTruncateFencedStore(path))
	schemaTestMust(t, CheckpointTruncateFencedStore(path))
	wal := filepath.Join(filepath.Dir(path), "mj.sqlite3-wal")
	if info, err := os.Stat(wal); err == nil && info.Size() != 0 {
		t.Fatalf("the WAL holds %d bytes", info.Size())
	} else if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
}

func TestMigrationPreconditionsDistinguishResolvedAndPendingAmbiguousTemplates(t *testing.T) {
	_, path, spec := rewriteFixture(t)
	spec.SourceTemplates["local"]["local-docker"] = "source-docker"
	record := session("one", "project")
	record.Checkpoint = nil
	record.Target = rewriteTestLocalBare(&spec, "one")
	rewriteSaveSourceSession(t, path, record)
	legacySession := session("legacy", "project")
	legacySession.Checkpoint = nil
	legacySession.Target = rewriteTestLocalBare(&spec, "legacy")
	rewriteSaveSourceSession(t, path, legacySession)
	connection := schemaTestOpen(t, path)
	placement := EnvironmentPlacementFromSession(&record)
	schemaTestExec(t, connection, "INSERT INTO environments(environment_id,owner_session_id,phase,placement_json) VALUES ('env','one','reclaimed',?1)", rewriteTestJSON(t, placement))
	schemaTestExec(t, connection, "INSERT INTO environment_workers(lease_id,environment_id,worker_session_id,kind,resource_id,target_template_id) VALUES ('old','env','one','local-docker','old-container','local')")
	op := moveTestOperation(&record)
	op.SourceTarget = nil
	op.DestinationTarget = nil
	op.RecoverySession = nil
	op.Phase = core.MovePhaseCompleted
	schemaTestExec(t, connection, "INSERT INTO session_moves(session_id,operation_id,operation_json) VALUES ('one','move-one',?1)", rewriteTestJSON(t, op))
	var legacy map[string]any
	schemaTestMust(t, json.Unmarshal([]byte(rewriteTestJSON(t, moveTestOperation(&legacySession))), &legacy))
	legacy["operation_id"] = "legacy-move"
	legacy["phase"] = "completed"
	legacy["source_target"] = nil
	legacy["selection"] = nil
	schemaTestExec(t, connection, "INSERT INTO session_moves(session_id,operation_id,operation_json) VALUES ('legacy','legacy-move',?1)", rewriteTestJSON(t, legacy))
	result, err := connection.Exec("INSERT INTO project_discovery_changes(session_id,target_template_id) VALUES ('gone','local')")
	schemaTestMust(t, err)
	first, err := result.LastInsertId()
	schemaTestMust(t, err)
	schemaTestExec(t, connection, "UPDATE project_discovery_progress SET sequence=?1 WHERE singleton=1", first)
	inspect := func() MigrationPreconditions {
		t.Helper()
		result, err := InspectMigrationPreconditions(connection, spec.OldDataRoot)
		schemaTestMust(t, err)
		return result
	}
	ready := inspect()
	if len(ready.Blockers) != 0 {
		t.Fatalf("%q", ready.Blockers)
	}
	if ready.CarriedMoves != 2 {
		t.Fatalf("%d carried", ready.CarriedMoves)
	}
	schemaTestMust(t, setStoreFence(connection, &spec.ExpectedFence))
	op.Phase = core.MovePhaseFailed
	schemaTestExec(t, connection, "UPDATE session_moves SET operation_json=?1 WHERE session_id='one'", rewriteTestJSON(t, op))
	if blockers := inspect().Blockers; !slices.ContainsFunc(blockers, func(blocker string) bool {
		return strings.Contains(blocker, "Move move-one") && strings.Contains(blocker, "ambiguous")
	}) {
		t.Fatalf("%q", blockers)
	}
	if _, err := ApplyStoreMigration(path, &spec); err == nil || !strings.Contains(err.Error(), "ambiguous") {
		t.Fatalf("%v", err)
	}
	if kind := rewriteTestText(t, connection, "SELECT kind FROM session_targets WHERE session_id='one'"); kind != "local-bare" {
		t.Fatal(kind)
	}
	op.Phase = core.MovePhaseCompleted
	schemaTestExec(t, connection, "UPDATE session_moves SET operation_json=?1 WHERE session_id='one'", rewriteTestJSON(t, op))
	result, err = connection.Exec("INSERT INTO project_discovery_changes(session_id,target_template_id) VALUES ('gone-again','local')")
	schemaTestMust(t, err)
	second, err := result.LastInsertId()
	schemaTestMust(t, err)
	pendingBlocked := func() bool {
		return slices.ContainsFunc(inspect().Blockers, func(blocker string) bool {
			return strings.Contains(blocker, fmt.Sprintf("change %d", second)) && strings.Contains(blocker, "ambiguous")
		})
	}
	if !pendingBlocked() {
		t.Fatal("an unprocessed change with an ambiguous template is not blocked")
	}
	schemaTestExec(t, connection, "UPDATE project_discovery_progress SET sequence=?1 WHERE singleton=1", second)
	schemaTestExec(t, connection, "INSERT INTO project_discovery_failures(sequence,error) VALUES (?1,'retry')", second)
	if !pendingBlocked() {
		t.Fatal("a failed change with an ambiguous template is not blocked")
	}
	schemaTestExec(t, connection, "DELETE FROM project_discovery_failures WHERE sequence=?1", second)
	if blockers := inspect().Blockers; len(blockers) != 0 {
		t.Fatalf("%q", blockers)
	}
	schemaTestMust(t, connection.Close())
	_, err = ApplyStoreMigration(path, &spec)
	schemaTestMust(t, err)
	connection = schemaTestOpen(t, path)
	var rewritten core.MoveOperation
	schemaTestMust(t, json.Unmarshal([]byte(rewriteTestText(t, connection, "SELECT operation_json FROM session_moves WHERE session_id='one'")), &rewritten))
	if rewritten.SourceTargetTemplateID != "local" {
		t.Fatal(rewritten.SourceTargetTemplateID)
	}
	if id := rewritten.Selection.TargetTemplateID; id == nil || *id != "local" {
		t.Fatalf("%v", id)
	}
	var legacyRewritten core.LegacyMoveOperation
	schemaTestMust(t, json.Unmarshal([]byte(rewriteTestText(t, connection, "SELECT operation_json FROM session_moves WHERE session_id='legacy'")), &legacyRewritten))
	if legacyRewritten.SourceTargetTemplateID != "local" {
		t.Fatal(legacyRewritten.SourceTargetTemplateID)
	}
	rows, err := connection.Query("SELECT target_template_id FROM project_discovery_changes ORDER BY sequence")
	schemaTestMust(t, err)
	var ids []string
	for rows.Next() {
		var id string
		schemaTestMust(t, rows.Scan(&id))
		ids = append(ids, id)
	}
	schemaTestMust(t, rows.Err())
	schemaTestMust(t, rows.Close())
	if !slices.Equal(ids, []string{"local", "local"}) {
		t.Fatalf("%q", ids)
	}
}

func TestMigrationRewriteDiscoveryPreservesHistoricalKindsAndRefusesAmbiguity(t *testing.T) {
	_, path, spec := rewriteFixture(t)
	clear(spec.PinnedMemoryKeys)
	spec.SourceTemplates["localhost"] = map[string]string{"local-bare": "source-bare"}
	spec.SourceTemplates["podman"] = map[string]string{"local-podman": "source-podman"}
	spec.SourceTemplates["local"]["local-docker"] = "source-docker"
	current := session("one", "project")
	current.Checkpoint = nil
	current.TargetTemplateID = "podman"
	rewriteSaveSourceSession(t, path, current)
	other := session("other", "project")
	other.Checkpoint = nil
	other.Target = rewriteTestLocalBare(&spec, "other")
	rewriteSaveSourceSession(t, path, other)
	connection := schemaTestOpen(t, path)
	schemaTestExec(t, connection, "INSERT INTO environments(environment_id,owner_session_id,phase,placement_json) VALUES ('old-env','other','reclaimed',?1)", rewriteTestJSON(t, EnvironmentPlacementFromSession(&other)))
	schemaTestExec(t, connection, "INSERT INTO environment_workers(lease_id,environment_id,worker_session_id,kind,resource_id,target_template_id) VALUES ('old-lease','old-env','other','local-docker','old','local')")
	schemaTestExec(t, connection, "DELETE FROM project_discovery_changes")
	insertChange := func(session, template string) int64 {
		t.Helper()
		result, err := connection.Exec("INSERT INTO project_discovery_changes(session_id,target_template_id) VALUES (?1,?2)", session, template)
		schemaTestMust(t, err)
		id, err := result.LastInsertId()
		schemaTestMust(t, err)
		return id
	}
	var progress int64
	for _, template := range []string{"localhost", "podman", "remote-ssh", "local"} {
		progress = insertChange("one", template)
	}
	schemaTestExec(t, connection, "UPDATE project_discovery_progress SET sequence=?1 WHERE singleton=1", progress)
	for _, template := range []string{"localhost", "podman", "remote-ssh"} {
		insertChange("one", template)
	}
	insertChange("other", "local")
	bad := insertChange("one", "local")
	schemaTestMust(t, setStoreFence(connection, &spec.ExpectedFence))
	inspect := func() []string {
		t.Helper()
		result, err := InspectMigrationPreconditions(connection, spec.OldDataRoot)
		schemaTestMust(t, err)
		return result.Blockers
	}
	if blockers := inspect(); !slices.ContainsFunc(blockers, func(blocker string) bool {
		return strings.Contains(blocker, fmt.Sprintf("change %d", bad)) && strings.Contains(blocker, "ambiguous")
	}) {
		t.Fatalf("%q", blockers)
	}
	if _, err := ApplyStoreMigration(path, &spec); err == nil || !strings.Contains(err.Error(), "ambiguous") {
		t.Fatalf("%v", err)
	}
	schemaTestExec(t, connection, "DELETE FROM project_discovery_changes WHERE sequence=?1", bad)
	if blockers := inspect(); len(blockers) != 0 {
		t.Fatalf("%q", blockers)
	}
	schemaTestMust(t, connection.Close())
	_, err := ApplyStoreMigration(path, &spec)
	schemaTestMust(t, err)
	connection = schemaTestOpen(t, path)
	rows, err := connection.Query("SELECT target_template_id FROM project_discovery_changes ORDER BY sequence")
	schemaTestMust(t, err)
	var actual []string
	for rows.Next() {
		var id string
		schemaTestMust(t, rows.Scan(&id))
		actual = append(actual, id)
	}
	schemaTestMust(t, rows.Err())
	schemaTestMust(t, rows.Close())
	want := []string{"source-bare", "source-podman", "remote-ssh", "local", "source-bare", "source-podman", "remote-ssh", "source-bare"}
	if !slices.Equal(actual, want) {
		t.Fatalf("%q, want %q", actual, want)
	}
}

func TestMigrationRewritePreservesMixedRemoteDiscoveryHistory(t *testing.T) {
	_, path, spec := rewriteFixture(t)
	clear(spec.PinnedMemoryKeys)
	spec.SourceTemplates["mixed-ssh"] = map[string]string{"local-bare": "source-bare"}
	local := session("local", "project")
	local.Checkpoint = nil
	local.TargetTemplateID = "mixed-ssh"
	local.Target = rewriteTestLocalBare(&spec, "local")
	rewriteSaveSourceSession(t, path, local)
	remote := local
	remote.ID = "remote"
	remote.Target = core.TargetLocatorSshBare{Host: "remote", Workspace: "/work/remote"}
	schemaTestSaveSession(t, path, remote)
	connection := schemaTestOpen(t, path)
	preparedPlacement := EnvironmentPlacementFromSession(&local)
	preparedPlacement.TargetTemplateID = "prepared-remote"
	preparedPlacement.Runtime = nil
	remoteRuntime := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateLocalBare{})
	remoteRuntime.Kind = "ssh-bare"
	remoteRuntime.Connection = core.TargetConnectionSsh{SSH: cloneSSHConnection(spec.SourceSSH)}
	preparedPlacement.PreparedDestination = &EnvironmentPreparedDestination{
		OperationID: "prepared",
		Destination: core.PreparedMoveDestination{
			LaunchArgs: []string{},
			Runtime:    remoteRuntime,
			State:      core.PreparedDestinationStateLaunchPending{},
		},
	}
	schemaTestExec(t, connection, "INSERT INTO environments(environment_id,owner_session_id,phase,placement_json) VALUES ('prepared-env','local','reclaimed',?1)", rewriteTestJSON(t, preparedPlacement))
	remoteIDs := func() map[string]struct{} {
		t.Helper()
		inventory, err := InspectMigrationInventory(connection)
		schemaTestMust(t, err)
		return inventory.RemoteTemplateIDs
	}
	if _, ok := remoteIDs()["prepared-remote"]; !ok {
		t.Fatalf("%v", remoteIDs())
	}
	schemaTestExec(t, connection, "INSERT INTO retained_move_sources(operation_id,session_id,source_json,exclusions_json,created_at) VALUES ('old','remote',?1,'[]','now')", rewriteTestJSON(t, remote))
	schemaTestExec(t, connection, "DELETE FROM project_discovery_changes")
	insertChange := func(session string) int64 {
		t.Helper()
		result, err := connection.Exec("INSERT INTO project_discovery_changes(session_id,target_template_id) VALUES (?1,'mixed-ssh')", session)
		schemaTestMust(t, err)
		id, err := result.LastInsertId()
		schemaTestMust(t, err)
		return id
	}
	processed := insertChange("deleted")
	schemaTestExec(t, connection, "UPDATE project_discovery_progress SET sequence=?1 WHERE singleton=1", processed)
	pending := insertChange("deleted")
	inspect := func() []string {
		t.Helper()
		result, err := InspectMigrationPreconditions(connection, spec.OldDataRoot)
		schemaTestMust(t, err)
		return result.Blockers
	}
	if _, ok := remoteIDs()["mixed-ssh"]; !ok {
		t.Fatalf("%v", remoteIDs())
	}
	if blockers := inspect(); !slices.ContainsFunc(blockers, func(blocker string) bool {
		return strings.Contains(blocker, fmt.Sprintf("change %d", pending)) && strings.Contains(blocker, "ambiguous")
	}) {
		t.Fatalf("%q", blockers)
	}
	schemaTestMust(t, setStoreFence(connection, &spec.ExpectedFence))
	if _, err := ApplyStoreMigration(path, &spec); err == nil || !strings.Contains(err.Error(), "ambiguous") {
		t.Fatalf("%v", err)
	}
	schemaTestExec(t, connection, "DELETE FROM project_discovery_changes WHERE sequence=?1", pending)
	op := moveTestOperation(&local)
	op.Phase = core.MovePhaseFailed
	op.SourceTarget = nil
	op.DestinationTarget = nil
	op.PreparedDestination = nil
	op.RecoverySession = nil
	op.Selection.TargetTemplateID = nil
	schemaTestExec(t, connection, "INSERT INTO session_moves(session_id,operation_id,operation_json) VALUES ('local','move-mixed',?1)", rewriteTestJSON(t, op))
	if blockers := inspect(); !slices.ContainsFunc(blockers, func(blocker string) bool {
		return strings.Contains(blocker, "move-mixed") && strings.Contains(blocker, "ambiguous")
	}) {
		t.Fatalf("%q", blockers)
	}
	op.Phase = core.MovePhaseCompleted
	schemaTestExec(t, connection, "UPDATE session_moves SET operation_json=?1 WHERE session_id='local'", rewriteTestJSON(t, op))
	schemaTestExec(t, connection, "INSERT INTO project_discovery_changes(session_id,target_template_id) VALUES ('remote','mixed-ssh'),('local','mixed-ssh')")
	if blockers := inspect(); len(blockers) != 0 {
		t.Fatalf("%q", blockers)
	}
	schemaTestMust(t, connection.Close())
	_, err := ApplyStoreMigration(path, &spec)
	schemaTestMust(t, err)
	connection = schemaTestOpen(t, path)
	rows, err := connection.Query("SELECT target_template_id FROM project_discovery_changes ORDER BY sequence")
	schemaTestMust(t, err)
	var values []string
	for rows.Next() {
		var id string
		schemaTestMust(t, rows.Scan(&id))
		values = append(values, id)
	}
	schemaTestMust(t, rows.Err())
	schemaTestMust(t, rows.Close())
	if want := []string{"mixed-ssh", "mixed-ssh", "source-bare"}; !slices.Equal(values, want) {
		t.Fatalf("%q, want %q", values, want)
	}
}

func TestMigrationRewritesRetainedMovesLeasesAndHostHistory(t *testing.T) {
	_, path, spec := rewriteFixture(t)
	sourceKey := filepath.Join(spec.OldHome, ".ssh/source-key")
	spec.SourceSSH.IdentityFile = &sourceKey
	spec.SourceSSH.ExtraArgs = []string{"-i", filepath.Join(spec.OldHome, ".ssh/source-extra")}
	spec.SourceTemplates["local"]["local-docker"] = "source-docker"
	spec.SourceTemplates["podman"] = map[string]string{"local-podman": "source-podman"}
	record := session("one", "project")
	record.Target = rewriteTestLocalBare(&spec, "one")
	localRuntime := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateLocalBare{})
	record.TargetRuntime = &localRuntime
	rewriteProject := core.LocalPathFixture("/work/project")
	record.ManagedWorktree = &core.ManagedWorktree{
		Kind:                   core.ManagedCheckoutKindClone,
		SourceProjectDirectory: rewriteProject,
		SourceRepository:       rewriteProject,
		WorktreeRoot:           core.Join(rewriteProject, ".mj/clones/one"),
		Branch:                 "mj/one",
		Target:                 core.ManagedWorktreeTargetLocal{},
		BaseCommit:             nil,
	}
	archive := filepath.Join(spec.OldDataRoot, "sessions/archive.hel.zip")
	record.Checkpoint.ArchivePath = archive
	rewriteSaveSourceSession(t, path, record)
	remote := session("remote", "project")
	remote.Checkpoint = nil
	remote.TargetTemplateID = "remote-b"
	remote.Target = core.TargetLocatorSshBare{Host: "destination-b", Workspace: "/home/b/work/remote"}
	remoteRuntime := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateLocalBare{})
	remoteRuntime.Kind = "ssh-bare"
	remoteIdentity := filepath.Join(spec.OldHome, ".ssh/remote-key")
	remoteRuntime.Connection = core.TargetConnectionSsh{SSH: core.SshConnection{
		Host:         "destination-b",
		User:         nil,
		IdentityFile: &remoteIdentity,
		ExtraArgs: []string{
			"UserKnownHostsFile=" + filepath.Join(spec.OldConfigRoot, "ec2/id/known_hosts"),
			"-i",
			filepath.Join(spec.OldHome, ".ssh/remote-extra"),
		},
	}}
	remote.TargetRuntime = &remoteRuntime
	schemaTestSaveSession(t, path, remote)
	legacySession := session("legacy", "project")
	legacySession.Target = rewriteTestLocalBare(&spec, "legacy")
	legacySession.Checkpoint = nil
	rewriteSaveSourceSession(t, path, legacySession)
	podman := session("podman", "project")
	podman.Checkpoint = nil
	podman.TargetTemplateID = "podman"
	podman.TargetRuntime = nil
	schemaTestSaveSession(t, path, podman)
	connection := schemaTestOpen(t, path)
	inventory, err := InspectMigrationInventory(connection)
	schemaTestMust(t, err)
	if !slices.ContainsFunc(inventory.UnidentifiedPlacements, func(placement UnidentifiedPlacement) bool {
		return placement.SessionID == "remote" && placement.ReferencesEc2Path
	}) {
		t.Fatalf("%+v", inventory.UnidentifiedPlacements)
	}
	schemaTestExec(t, connection, "INSERT INTO environments(environment_id,owner_session_id,phase,placement_json) VALUES ('podman-env','podman','reclaimed',?1)", rewriteTestJSON(t, EnvironmentPlacementFromSession(&podman)))
	schemaTestExec(t, connection, "INSERT INTO environment_workers(lease_id,environment_id,worker_session_id,kind,resource_id,target_template_id,runtime_json) VALUES ('podman-lease','podman-env','podman','local-podman','podman-old','podman',NULL)")
	placement := EnvironmentPlacementFromSession(&record)
	schemaTestExec(t, connection, "INSERT INTO environments(environment_id,owner_session_id,phase,placement_json) VALUES ('env','one','active',?1)", rewriteTestJSON(t, placement))
	schemaTestExec(t, connection, "INSERT INTO environment_workers(lease_id,environment_id,worker_session_id,kind,workspace,target_template_id,runtime_json) VALUES ('lease','env','one','local-bare',?1,'local',?2)",
		pathToBlob(core.DataLayoutAt(spec.OldDataRoot).WorkerRoot("one")), rewriteTestJSON(t, record.TargetRuntime))
	historicalRuntime := *record.TargetRuntime
	historicalRuntime.Kind = "local-docker"
	schemaTestExec(t, connection, "INSERT INTO environment_workers(lease_id,environment_id,worker_session_id,kind,resource_id,target_template_id,runtime_json) VALUES ('historical','env','one','local-docker','container-old','local',?1)", rewriteTestJSON(t, historicalRuntime))
	reclaimedPlacement := placement
	reclaimedPlacement.Runtime = nil
	schemaTestExec(t, connection, "INSERT INTO environments(environment_id,owner_session_id,phase,placement_json) VALUES ('reclaimed','one','reclaimed',?1)", rewriteTestJSON(t, reclaimedPlacement))
	schemaTestExec(t, connection, "INSERT INTO environment_workers(lease_id,environment_id,worker_session_id,kind,workspace,target_template_id,runtime_json) VALUES ('reclaimed-lease','reclaimed','one','local-bare',?1,'local',NULL)",
		pathToBlob(core.DataLayoutAt(spec.OldDataRoot).WorkerRoot("one")))
	schemaTestExec(t, connection, "UPDATE environments SET target_lease_id='reclaimed-lease' WHERE environment_id='reclaimed'")
	remotePlacement := EnvironmentPlacementFromSession(&remote)
	remotePlacementRuntime := *remote.TargetRuntime
	remotePlacement.Runtime = &remotePlacementRuntime
	schemaTestExec(t, connection, "INSERT INTO environments(environment_id,owner_session_id,phase,placement_json) VALUES ('remote-env','remote','active',?1)", rewriteTestJSON(t, remotePlacement))
	schemaTestExec(t, connection, "INSERT INTO environment_workers(lease_id,environment_id,worker_session_id,kind,host,workspace,target_template_id,runtime_json) VALUES ('remote-lease','remote-env','remote','ssh-bare','destination-b',?1,'remote-b',?2)",
		pathToBlob("/home/b/work/remote"), rewriteTestJSON(t, remote.TargetRuntime))
	schemaTestExec(t, connection, "UPDATE environments SET target_lease_id='remote-lease' WHERE environment_id='remote-env'")
	schemaTestExec(t, connection, "UPDATE environments SET target_lease_id='lease' WHERE environment_id='env'")
	op := moveTestOperation(&record)
	op.Phase = core.MovePhaseCompleted
	grantKey := filepath.Join(spec.OldHome, ".ssh/grant")
	op.GrantedKeys = append(op.GrantedKeys, core.GrantedMoveKey{
		Host:               "remote",
		Comment:            "key",
		PrivateKeyPath:     &grantKey,
		KnownHostsPath:     nil,
		AuthorizedKeysPath: nil,
		WorkerBin:          nil,
		SSHTarget: &core.SshTarget{
			Destination: "remote",
			SSHArgs:     []string{"-i" + filepath.Join(spec.OldHome, ".ssh/grant-extra")},
		},
	})
	op.DestinationTarget = record.Target
	op.SourceSnapshot = &core.MoveSourceSnapshot{
		ArchivePath:       archive,
		Sha256:            strings.Repeat("b", 64),
		Manifest:          nil,
		QueuedPrompts:     []core.CanonicalQueuedPrompt{},
		Mailbox:           nil,
		UncertainSteering: nil,
	}
	schemaTestExec(t, connection, "INSERT INTO session_moves(session_id,operation_id,operation_json) VALUES ('one','move-one',?1)", rewriteTestJSON(t, op))
	var legacyOp map[string]any
	schemaTestMust(t, json.Unmarshal([]byte(rewriteTestJSON(t, moveTestOperation(&legacySession))), &legacyOp))
	legacyOp["operation_id"] = "legacy-move"
	legacyOp["phase"] = "completed"
	legacyOp["selection"] = nil
	decoded, err := core.DecodeStoredMoveOperationJSON(rewriteTestJSON(t, legacyOp))
	schemaTestMust(t, err)
	if decoded.Legacy == nil {
		t.Fatal("the edited intent does not decode as a legacy Move")
	}
	schemaTestExec(t, connection, "INSERT INTO session_moves(session_id,operation_id,operation_json) VALUES ('legacy','legacy-move',?1)", rewriteTestJSON(t, legacyOp))
	schemaTestExec(t, connection, "INSERT INTO worker_restart_intents(session_id,operation_id,target_json,desired_build,phase) VALUES ('one','restart',?1,'build','prepared')", rewriteTestJSON(t, record.Target))
	schemaTestExec(t, connection, `INSERT INTO retained_move_sources(operation_id,session_id,source_json,exclusions_json,created_at) VALUES ('retained','one',?1,'["cache"]','now')`, rewriteTestJSON(t, record))
	oldKey := filepath.Join(spec.OldHome, ".ssh/cache-key")
	ssh := core.SshTarget{Destination: "ec2", SSHArgs: []string{"-i", oldKey}}
	schemaTestExec(t, connection, "INSERT INTO host_snapshot_cache(session_id,host,sha256,path,written_at) VALUES ('one','local','a','/a','now'),('one',?1,'b','/b','now')", "ssh:"+rewriteTestJSON(t, ssh))
	schemaTestExec(t, connection, "INSERT INTO host_container_sizes(host,cpus,memory_bytes) VALUES ('local',1,1),('source',2,2)")
	schemaTestExec(t, connection, "INSERT INTO mount_history(host,source,ordinal) VALUES ('local',X'2F61',0),('source',X'2F62',0),('project:local',X'2F63',0)")
	schemaTestExec(t, connection, "INSERT INTO project_locations(host,directory,checkout_root,repository_root,identity_json,seen_at) VALUES ('local',X'2F61',X'2F61',X'2F61','{}','old'),('source',X'2F61',X'2F61',X'2F61','{}','existing')")
	schemaTestExec(t, connection, "INSERT INTO project_seed_homes(harness,home) VALUES ('codex',?1)", pathToBlob(filepath.Join(spec.OldHome, ".codex")))
	schemaTestExec(t, connection, "INSERT INTO project_seed_failures(harness,home,directory,error,source_file) VALUES ('codex',?1,X'2F61','error',0)", pathToBlob(filepath.Join(spec.OldHome, ".codex")))
	schemaTestExec(t, connection, "INSERT INTO detached_drafts(draft_id,workspace_id,session_id,source,owner_pid,saved_at,text,revision) VALUES ('draft','default','one','terminal',123,'now','draft',1)")
	inventory, err = InspectMigrationInventory(connection)
	schemaTestMust(t, err)
	if kinds := inventory.LocalTemplateKinds["local"]; !reflect.DeepEqual(kinds, map[string]struct{}{"local-bare": {}, "local-docker": {}}) {
		t.Fatalf("%v", kinds)
	}
	schemaTestMust(t, setStoreFence(connection, &spec.ExpectedFence))
	schemaTestMust(t, connection.Close())
	_, err = ApplyStoreMigration(path, &spec)
	schemaTestMust(t, err)
	connection = schemaTestOpen(t, path)
	assertRecordedTarget(t, connection, "one", "ssh-host-bare")
	assertRecordedTarget(t, connection, "legacy", "ssh-host-bare")
	var podmanTemplate string
	var podmanRuntime *string
	schemaTestRow(t, connection, "SELECT target_template_id,target_runtime_json FROM sessions WHERE session_id='podman'", nil, &podmanTemplate, &podmanRuntime)
	if podmanTemplate != "source-podman" || podmanRuntime != nil {
		t.Fatalf("(%q, %v)", podmanTemplate, podmanRuntime)
	}
	var leaseTemplate string
	var leaseRuntime *string
	schemaTestRow(t, connection, "SELECT target_template_id,runtime_json FROM environment_workers WHERE lease_id='podman-lease'", nil, &leaseTemplate, &leaseRuntime)
	if leaseTemplate != "source-podman" || leaseRuntime != nil {
		t.Fatalf("(%q, %v)", leaseTemplate, leaseRuntime)
	}
	var container core.ContainerTemplate
	schemaTestMust(t, json.Unmarshal([]byte("{}"), &container))
	container.Environment = core.EnvironmentFromSources(map[string]core.EnvironmentValue{
		"LITERAL": core.EnvironmentValueLiteral{Value: "kept"},
		"SECRET":  core.EnvironmentValueFromSecret{Value: "key"},
	})
	config := core.DefaultConfig()
	config.Targets["source-podman"] = core.TargetTemplateSshPodman{SSH: spec.SourceSSH, ContainerTemplate: container}
	allTargets, err := readTargets(connection, nil)
	schemaTestMust(t, err)
	locator := allTargets["podman"]
	settings, err := core.TargetRuntimeSettingsFor("podman", podmanTemplate, &spec.SourceMachineID, locator, nil, &config)
	schemaTestMust(t, err)
	if settings.Environment["LITERAL"] != "kept" {
		t.Fatalf("%v", settings.Environment)
	}
	if !reflect.DeepEqual(settings.EnvironmentReferences["SECRET"], core.EnvironmentValue(core.EnvironmentValueFromSecret{Value: "key"})) {
		t.Fatalf("%v", settings.EnvironmentReferences)
	}
	if _, err := core.TargetsTargetLocatorFromRecordedTarget(core.RecordedTarget{Locator: locator, Runtime: settings, SessionID: "podman"}); err != nil {
		t.Fatal(err)
	}
	var reclaimedRuntime core.TargetRuntimeSettings
	schemaTestMust(t, json.Unmarshal([]byte(rewriteTestText(t, connection, "SELECT runtime_json FROM environment_workers WHERE lease_id='reclaimed-lease'")), &reclaimedRuntime))
	if ssh, ok := reclaimedRuntime.Connection.(core.TargetConnectionSsh); !ok || ssh.SSH.IdentityFile == nil ||
		!core.PathEqual(*ssh.SSH.IdentityFile, filepath.Join(spec.OldHome, ".ssh/source-key")) {
		t.Fatalf("%#v", reclaimedRuntime.Connection)
	}
	reclaimedTarget := core.TargetLocatorSshHostBare{Host: spec.SourceSSH.Host, DataRoot: spec.OldDataRoot}
	if _, err := core.TargetsTargetLocatorFromRecordedTarget(core.RecordedTarget{Locator: reclaimedTarget, Runtime: &reclaimedRuntime, SessionID: "one"}); err != nil {
		t.Fatal(err)
	}
	var reclaimed EnvironmentPlacement
	schemaTestMust(t, json.Unmarshal([]byte(rewriteTestText(t, connection, "SELECT placement_json FROM environments WHERE environment_id='reclaimed'")), &reclaimed))
	if reclaimed.Runtime == nil || reclaimed.Runtime.Kind != "ssh-host-bare" {
		t.Fatalf("%+v", reclaimed.Runtime)
	}
	var kind, machine, template string
	schemaTestRow(t, connection, "SELECT kind,machine_id,target_template_id FROM environment_workers WHERE lease_id='lease'", nil, &kind, &machine, &template)
	if kind != "ssh-host-bare" || machine != "source" || template != "source-bare" {
		t.Fatalf("(%q, %q, %q)", kind, machine, template)
	}
	var rewrittenPlacement EnvironmentPlacement
	schemaTestMust(t, json.Unmarshal([]byte(rewriteTestText(t, connection, "SELECT placement_json FROM environments WHERE environment_id='env'")), &rewrittenPlacement))
	if rewrittenPlacement.TargetTemplateID != "source-bare" {
		t.Fatal(rewrittenPlacement.TargetTemplateID)
	}
	if target, ok := rewrittenPlacement.ManagedWorktree.Target.(core.ManagedWorktreeTargetSsh); !ok || target.Destination != "alice@source" {
		t.Fatalf("%#v", rewrittenPlacement.ManagedWorktree.Target)
	}
	var worktree core.ManagedWorktree
	schemaTestMust(t, json.Unmarshal([]byte(rewriteTestText(t, connection, "SELECT managed_worktree FROM sessions WHERE session_id='one'")), &worktree))
	if target, ok := worktree.Target.(core.ManagedWorktreeTargetSsh); !ok || target.Destination != "alice@source" {
		t.Fatalf("%#v", worktree.Target)
	}
	if !core.PathEqual(worktree.WorktreeRoot, core.Join(core.LocalPathFixture("/work/project"), ".mj/clones/one")) {
		t.Fatal(worktree.WorktreeRoot)
	}
	var discoveryCount int64
	var discoveryTemplate string
	schemaTestRow(t, connection, "SELECT count(*),max(target_template_id) FROM project_discovery_changes WHERE session_id='one'", nil, &discoveryCount, &discoveryTemplate)
	if discoveryCount != 1 || discoveryTemplate != "source-bare" {
		t.Fatalf("(%d, %q)", discoveryCount, discoveryTemplate)
	}
	var historical, host string
	schemaTestRow(t, connection, "SELECT kind,host,target_template_id FROM environment_workers WHERE lease_id='historical'", nil, &historical, &host, &template)
	if historical != "ssh-docker" || host != "source" || template != "source-docker" {
		t.Fatalf("(%q, %q, %q)", historical, host, template)
	}
	if kind := rewriteTestText(t, connection, "SELECT kind FROM environment_workers WHERE lease_id='reclaimed-lease'"); kind != "ssh-host-bare" {
		t.Fatal(kind)
	}
	var runtime core.TargetRuntimeSettings
	schemaTestMust(t, json.Unmarshal([]byte(rewriteTestText(t, connection, "SELECT runtime_json FROM environment_workers WHERE lease_id='historical'")), &runtime))
	if runtime.Kind != "ssh-docker" {
		t.Fatal(runtime.Kind)
	}
	if _, ok := runtime.Connection.(core.TargetConnectionSsh); !ok {
		t.Fatalf("%#v", runtime.Connection)
	}
	var remoteKind, remoteHost string
	schemaTestRow(t, connection, "SELECT kind,host FROM session_targets WHERE session_id='remote'", nil, &remoteKind, &remoteHost)
	if remoteKind != "ssh-bare" || remoteHost != "destination-b" {
		t.Fatalf("(%q, %q)", remoteKind, remoteHost)
	}
	var rewrittenRemote EnvironmentPlacement
	schemaTestMust(t, json.Unmarshal([]byte(rewriteTestText(t, connection, "SELECT placement_json FROM environments WHERE environment_id='remote-env'")), &rewrittenRemote))
	if rewrittenRemote.TargetTemplateID != "remote-b" {
		t.Fatal(rewrittenRemote.TargetTemplateID)
	}
	expectRemoteSSH := func(what string, connection core.TargetConnection) {
		t.Helper()
		ssh, ok := connection.(core.TargetConnectionSsh)
		if !ok {
			t.Fatalf("SSH %s expected: %#v", what, connection)
		}
		if ssh.SSH.IdentityFile == nil || !core.PathEqual(*ssh.SSH.IdentityFile, filepath.Join(spec.NewHome, ".ssh/remote-key")) {
			t.Fatalf("%s identity %v", what, ssh.SSH.IdentityFile)
		}
		if ssh.SSH.ExtraArgs[2] != filepath.Join(spec.NewHome, ".ssh", "remote-extra") {
			t.Fatalf("%s args %q", what, ssh.SSH.ExtraArgs)
		}
	}
	expectRemoteSSH("placement", rewrittenRemote.Runtime.Connection)
	var remoteLease core.TargetRuntimeSettings
	schemaTestMust(t, json.Unmarshal([]byte(rewriteTestText(t, connection, "SELECT runtime_json FROM environment_workers WHERE lease_id='remote-lease'")), &remoteLease))
	expectRemoteSSH("lease", remoteLease.Connection)
	var remoteSessionRuntime core.TargetRuntimeSettings
	schemaTestMust(t, json.Unmarshal([]byte(rewriteTestText(t, connection, "SELECT target_runtime_json FROM sessions WHERE session_id='remote'")), &remoteSessionRuntime))
	remoteSSH, ok := remoteSessionRuntime.Connection.(core.TargetConnectionSsh)
	if !ok {
		t.Fatal("SSH runtime expected")
	}
	if remoteSSH.SSH.IdentityFile == nil || !core.PathEqual(*remoteSSH.SSH.IdentityFile, filepath.Join(spec.NewHome, ".ssh/remote-key")) {
		t.Fatalf("%v", remoteSSH.SSH.IdentityFile)
	}
	if !strings.Contains(remoteSSH.SSH.ExtraArgs[0], spec.NewConfigRoot) {
		t.Fatal(remoteSSH.SSH.ExtraArgs[0])
	}
	if remoteSSH.SSH.ExtraArgs[2] != filepath.Join(spec.NewHome, ".ssh", "remote-extra") {
		t.Fatal(remoteSSH.SSH.ExtraArgs[2])
	}
	var ownerPid *int64
	schemaTestRow(t, connection, "SELECT owner_pid FROM detached_drafts WHERE draft_id='draft'", nil, &ownerPid)
	if ownerPid != nil {
		t.Fatalf("owner pid %d", *ownerPid)
	}
	if exclusions := rewriteTestText(t, connection, "SELECT exclusions_json FROM retained_move_sources"); exclusions != `["cache"]` {
		t.Fatal(exclusions)
	}
	var rewrittenOp core.MoveOperation
	schemaTestMust(t, json.Unmarshal([]byte(rewriteTestText(t, connection, "SELECT operation_json FROM session_moves WHERE session_id='one'")), &rewrittenOp))
	if key := rewrittenOp.GrantedKeys[0].PrivateKeyPath; key == nil || !core.PathEqual(*key, filepath.Join(spec.OldHome, ".ssh/grant")) {
		t.Fatalf("%v", key)
	}
	if arg := rewrittenOp.GrantedKeys[0].SSHTarget.SSHArgs[0]; arg != "-i"+filepath.Join(spec.NewHome, ".ssh", "grant-extra") {
		t.Fatal(arg)
	}
	newArchive := filepath.Join(spec.NewDataRoot, "sessions/archive.hel.zip")
	if !core.PathEqual(rewrittenOp.Checkpoint.ArchivePath, newArchive) {
		t.Fatal(rewrittenOp.Checkpoint.ArchivePath)
	}
	if !core.PathEqual(rewrittenOp.SourceSnapshot.ArchivePath, archive) {
		t.Fatal(rewrittenOp.SourceSnapshot.ArchivePath)
	}
	var legacy core.LegacyMoveOperation
	schemaTestMust(t, json.Unmarshal([]byte(rewriteTestText(t, connection, "SELECT operation_json FROM session_moves WHERE session_id='legacy'")), &legacy))
	embedded := legacy.RecoverySession
	if embedded == nil {
		t.Fatal("the legacy Move has no recovery session")
	}
	if _, err := core.TargetsTargetLocatorFromRecordedTarget(core.RecordedTarget{Locator: embedded.Target, Runtime: embedded.TargetRuntime, SessionID: embedded.ID}); err != nil {
		t.Fatal(err)
	}
	if _, ok := legacy.SourceTarget.(core.TargetLocatorSshHostBare); !ok {
		t.Fatalf("%#v", legacy.SourceTarget)
	}
	if legacy.SourceTargetTemplateID != "source-bare" {
		t.Fatal(legacy.SourceTargetTemplateID)
	}
	if !core.PathEqual(rewrittenOp.RecoverySession.Checkpoint.ArchivePath, newArchive) {
		t.Fatal(rewrittenOp.RecoverySession.Checkpoint.ArchivePath)
	}
	restart, err := core.UnmarshalTargetLocator([]byte(rewriteTestText(t, connection, "SELECT target_json FROM worker_restart_intents")))
	schemaTestMust(t, err)
	if _, ok := restart.(core.TargetLocatorSshHostBare); !ok {
		t.Fatalf("%#v", restart)
	}
	var retained core.SessionRecord
	schemaTestMust(t, json.Unmarshal([]byte(rewriteTestText(t, connection, "SELECT source_json FROM retained_move_sources")), &retained))
	if !core.PathEqual(retained.Checkpoint.ArchivePath, newArchive) {
		t.Fatal(retained.Checkpoint.ArchivePath)
	}
	// The key is JSON, which escapes a Windows path's separators, so the
	// argument is compared after decoding rather than searched as text.
	cache := rewriteTestText(t, connection, "SELECT host FROM host_snapshot_cache")
	encodedTarget, ok := strings.CutPrefix(cache, "ssh:")
	if !ok {
		t.Fatal(cache)
	}
	var cached core.SshTarget
	schemaTestMust(t, json.Unmarshal([]byte(encodedTarget), &cached))
	if cached.SSHArgs[1] != filepath.Join(spec.NewHome, ".ssh", "cache-key") {
		t.Fatal(cache)
	}
	rows, err := connection.Query("SELECT host,cpus FROM host_container_sizes ORDER BY host")
	schemaTestMust(t, err)
	type size struct {
		host string
		cpus int64
	}
	var sizes []size
	for rows.Next() {
		var entry size
		schemaTestMust(t, rows.Scan(&entry.host, &entry.cpus))
		sizes = append(sizes, entry)
	}
	schemaTestMust(t, rows.Err())
	schemaTestMust(t, rows.Close())
	if !slices.Equal(sizes, []size{{"source", 2}}) {
		t.Fatalf("%v", sizes)
	}
	count := func(query string) int64 {
		t.Helper()
		var value int64
		schemaTestRow(t, connection, query, nil, &value)
		return value
	}
	for _, expected := range []struct {
		query string
		want  int64
	}{
		{"SELECT count(*) FROM mount_history", 3},
		{"SELECT count(*) FROM mount_history WHERE host='source'", 2},
		{"SELECT count(*) FROM mount_history WHERE host='project:source'", 1},
		{"SELECT count(*) FROM project_locations", 1},
		{"SELECT count(*) FROM project_seed_homes", 0},
		{"SELECT count(*) FROM project_seed_failures", 0},
	} {
		if got := count(expected.query); got != expected.want {
			t.Fatalf("%s: %d, want %d", expected.query, got, expected.want)
		}
	}
	if seen := rewriteTestText(t, connection, "SELECT seen_at FROM project_locations WHERE host='source'"); seen != "existing" {
		t.Fatal(seen)
	}
}

func TestMigrationRewriteSharedSourceSSH(t *testing.T) {
	_, _, spec := rewriteFixture(t)
	spec.OldDataRoot = filepath.Join(spec.OldHome, "data")
	for _, shared := range []bool{false, true} {
		spec.SharedSourceRoot = shared
		wire := rewriteTestJSON(t, spec)
		if strings.Contains(wire, "shared_source_root") != shared {
			t.Fatalf("unexpected source flag in %s", wire)
		}
		var decoded MigrationRewriteSpec
		schemaTestMust(t, json.Unmarshal([]byte(wire), &decoded))
		key := filepath.Join(spec.OldDataRoot, "id")
		runtime := core.TargetRuntimeSettings{Connection: core.TargetConnectionSsh{SSH: core.SshConnection{Host: "remote", IdentityFile: &key, ExtraArgs: []string{"-i", "~/data/extra"}}}}
		rewriteRuntime(&runtime, "", false, &decoded)
		ssh := runtime.Connection.(core.TargetConnectionSsh).SSH
		wantKey, wantArg := filepath.Join(spec.NewHome, "data/id"), "~/data/extra"
		if shared {
			wantKey, wantArg = filepath.Join(spec.NewConfigRoot, "id"), filepath.Join(spec.NewConfigRoot, "extra")
		}
		if *ssh.IdentityFile != wantKey || ssh.ExtraArgs[1] != wantArg {
			t.Fatalf("shared=%v: got %q, %q; want %q, %q", shared, *ssh.IdentityFile, ssh.ExtraArgs, wantKey, wantArg)
		}
	}
}
