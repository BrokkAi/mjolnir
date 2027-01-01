// Port of the tests in mj-store/src/database/environments.rs.

package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

func TestHostBareWorkerLeaseRoundTripsThroughLiveStore(t *testing.T) {
	connection, err := openWriter(filepath.Join(t.TempDir(), "store.sqlite3"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = connection.Close() })
	if _, err := connection.Exec("INSERT INTO environments(environment_id,owner_session_id,phase,placement_json) VALUES ('env','worker','active','{}')"); err != nil {
		t.Fatal(err)
	}
	target := core.TargetLocatorSshHostBare{Host: "source", DataRoot: "/remote data"}
	tx, err := connection.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := storeWorker(tx, "env", "worker", "target", nil, core.TargetLocatorSshHostBare{Host: "source", DataRoot: "/"}, nil); err == nil {
		t.Fatal("a host-bare worker rooted at / was stored")
	}
	lease, err := storeWorker(tx, "env", "worker", "target", nil, target, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	workers, err := readEnvironmentWorkers(connection, "env")
	if err != nil {
		t.Fatal(err)
	}
	if len(workers) != 1 {
		t.Fatalf("%d workers", len(workers))
	}
	if workers[0].leaseID != lease {
		t.Fatalf("lease %q, want %q", workers[0].leaseID, lease)
	}
	if got, ok := workers[0].Target.(core.TargetLocatorSshHostBare); !ok || got != target {
		t.Fatalf("target %#v", workers[0].Target)
	}
	var workspace []byte
	if err := connection.QueryRow("SELECT workspace FROM environment_workers WHERE lease_id=?1", lease).Scan(&workspace); err != nil {
		t.Fatal(err)
	}
	if workspace != nil {
		t.Fatalf("workspace %q", workspace)
	}
}

func TestRegistrationAndPlacementKeepOwnedEnvironmentsSeparate(t *testing.T) {
	const child = "MJ_ISOLATED_OWNED_ENVIRONMENT_REGISTRATION"
	if os.Getenv(child) == "" {
		targets.NewIsolatedTest(targets.TestName("database::environments::tests",
			"TestRegistrationAndPlacementKeepOwnedEnvironmentsSeparate")).
			Env(child, "1").
			IsolatedStore(t.TempDir()).
			Run(t)
		return
	}
	writer := InstallIsolatedTestWriter()
	defer writer.Shutdown()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	parent := session("parent", "project")
	owned := session("owned", "other-project")
	borrowed := session("borrowed", "project")
	borrowed.State = core.SessionStateRunning
	target := func(placement, id string) core.TargetLocator {
		return core.TargetLocatorLocalBare{WorkerRoot: core.LocalPathFixture(filepath.Join("/workers", placement, id))}
	}
	parent.State = core.SessionStateRunning
	parent.Target = target("initial", parent.ID)
	must(SaveSession(&parent))
	owned.Target = nil
	relation := testSubagent(parent.ID, owned.ID)
	must(RegisterSubagentWithStartup(&owned, &relation, nil, nil, nil, true))
	borrowedRelation := testSubagent(parent.ID, borrowed.ID)
	must(SaveSubagentSession(&borrowed, &borrowedRelation))
	if owns, err := SessionOwnsEnvironment(owned.ID); err != nil || !owns {
		t.Fatalf("owned child owns its environment: %v, %v", owns, err)
	}
	if owns, err := SessionOwnsEnvironment(borrowed.ID); err != nil || owns {
		t.Fatalf("borrowed child owns no environment: %v, %v", owns, err)
	}
	if owner, err := SessionEnvironmentOwner(borrowed.ID); err != nil || owner == nil || *owner != parent.ID {
		t.Fatalf("borrowed owner = %v, %v", owner, err)
	}
	environmentID := func(id string) string {
		t.Helper()
		environment, err := SessionEnvironment(id)
		if err != nil || environment == nil {
			t.Fatalf("environment of %s: %v, %v", id, environment, err)
		}
		return environment.ID
	}
	ownedEnvironment := environmentID(owned.ID)
	borrowedEnvironment := environmentID(borrowed.ID)

	parent.Target = target("moved", parent.ID)
	must(SaveSession(&parent))
	newParentEnvironment := environmentID(parent.ID)
	if borrowedEnvironment == newParentEnvironment {
		t.Fatal("a moved parent must get a new environment")
	}
	owned.Target = target("initial", owned.ID)
	must(SaveSession(&owned))
	must(SaveSession(&borrowed))
	if got := environmentID(owned.ID); got != ownedEnvironment {
		t.Fatalf("owned environment changed to %s", got)
	}
	if got := environmentID(borrowed.ID); got != newParentEnvironment {
		t.Fatalf("borrowed environment = %s, want the moved parent's", got)
	}

	loaded, err := LoadSubagent(owned.ID)
	if err != nil || loaded == nil {
		t.Fatalf("load owned relation: %v, %v", loaded, err)
	}
	if loaded.ResumeWithParent {
		t.Fatal("a new relation does not resume with its parent")
	}
	must(SetSubagentResumeWithParent(owned.ID, true))
	state, err := LoadState()
	must(err)
	must(SaveState(&state))
	expected := relation
	expected.ResumeWithParent = true
	if loaded, err := LoadSubagent(owned.ID); err != nil || loaded == nil || !reflect.DeepEqual(*loaded, expected) {
		t.Fatalf("relation after resume = %+v, %v", loaded, err)
	}
	must(SetSubagentResumeWithParent(owned.ID, false))
	expected.ResumeWithParent = false
	if loaded, err := LoadSubagent(owned.ID); err != nil || loaded == nil || !reflect.DeepEqual(*loaded, expected) {
		t.Fatalf("relation after clearing resume = %+v, %v", loaded, err)
	}

	for _, closing := range []core.SessionState{core.SessionStateClosing, core.SessionStateStopped} {
		parent.State = closing
		must(SaveSession(&parent))
		refused := session("refused", "other-project")
		relation := testSubagent(parent.ID, refused.ID)
		err := RegisterSubagentWithStartup(&refused, &relation, nil, nil, nil, true)
		if err == nil || !strings.Contains(err.Error(), "parent is no longer accepting child work") {
			t.Fatalf("registration under a %s parent = %v", closing, err)
		}
		if record, err := LoadSessionRecord(refused.ID); err != nil || record != nil {
			t.Fatalf("refused child record = %v, %v", record, err)
		}
		if owner, err := SessionEnvironmentOwner(refused.ID); err != nil || owner != nil {
			t.Fatalf("refused child owner = %v, %v", owner, err)
		}
	}
}

// Hard-won: deleting an unreachable child erased the last evidence of a live shared-workspace writer.
func TestMigrationAndLogicalDeletionPreservePhysicalWorkersIncludingUnknownHarnesses(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "ownership.sqlite3")
	connection, err := openWriter(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if connection != nil {
			connection.Close()
		}
	}()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	parent := CheckpointTestSession("22222222222222222222222222222222")
	parent.Target = core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(directory, parent.ID)}
	if runtime.GOOS != "windows" {
		physical := filepath.Join(directory, "physical-\xff")
		parent.ProjectDirectory = &physical
		parent.Target = core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(physical, parent.ID)}
	}
	child := parent
	child.ID = "33333333333333333333333333333333"
	child.Target = core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(directory, child.ID)}
	transaction, err := connection.Begin()
	must(err)
	must(insertSession(transaction, &parent, configuredSessionsRoot()))
	must(insertSessionWithParent(transaction, &child, &parent.ID, configuredSessionsRoot()))
	_, err = transaction.Exec("INSERT INTO subagent_sessions(child_session_id,parent_session_id,request_key,record_json) VALUES (?1,?2,'fixture','{}')", child.ID, parent.ID)
	must(err)
	must(transaction.Commit())
	source := child
	source.ID = parent.ID
	source.ProjectDirectory = nil
	source.Target = core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(directory, "old-source")}
	encodedSource, err := json.Marshal(&source)
	must(err)
	sourceValue, err := jsonvalue.Parse(encodedSource)
	must(err)
	sourceJSON := sourceValue.(jsonvalue.Object)
	sourceJSON.Set("harness_kind", "removed-harness")
	runtimeSettings := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateLocalBare{})
	runtimeSettings.Kind = "aws-ec2"
	runtimeSettings.Connection = core.TargetConnectionAws{
		Profile: "fixture",
		Region:  "us-east-1",
		SSHUser: "ubuntu",
		SSHArgs: []string{},
	}
	prepared := core.PreparedMoveDestination{
		LaunchArgs: []string{"--client-token", "fixture-token"},
		Runtime:    runtimeSettings,
		State:      core.PreparedDestinationStateCreated{InstanceID: "i-fixture"},
	}
	encodedPrepared, err := json.Marshal(&prepared)
	must(err)
	preparedValue, err := jsonvalue.Parse(encodedPrepared)
	must(err)
	operation := jsonvalue.Object{}
	operation.Set("operation_id", "old-move")
	operation.Set("workspace_transfer", jsonvalue.ObjectOf(map[string]any{"source": sourceJSON}))
	operation.Set("prepared_destination", preparedValue)
	operationText, err := jsonvalue.Marshal(operation)
	must(err)
	sourceText, err := jsonvalue.Marshal(sourceJSON)
	must(err)
	_, err = connection.Exec("INSERT INTO session_moves(session_id,operation_id,operation_json) VALUES (?1,'old-move',?2)", parent.ID, string(operationText))
	must(err)
	_, err = connection.Exec("INSERT INTO retained_move_sources(operation_id,session_id,source_json,exclusions_json,created_at) VALUES ('old-move',?1,?2,'[]','now')", parent.ID, string(sourceText))
	must(err)
	_, err = connection.Exec(`PRAGMA ignore_check_constraints=ON; UPDATE sessions SET harness_kind='removed-harness' WHERE session_id='33333333333333333333333333333333';
            PRAGMA ignore_check_constraints=OFF;`)
	must(err)
	dropEnvironmentSchema(t, connection)
	restoreGithubV166Schema(t, connection)
	restorePre153TranscriptLayout(t, connection)
	restorePre185MaterializedSessions(t, connection)
	_, err = connection.Exec(`DELETE FROM schema_migrations WHERE version>=122;
            UPDATE schema_compatibility SET minimum_compatible_version=121;
            PRAGMA user_version=121;
            CREATE TRIGGER interrupt_ownership_migration BEFORE INSERT ON schema_migrations WHEN NEW.version=122 BEGIN SELECT RAISE(ABORT,'fixture interruption'); END;`)
	must(err)
	if migrateSchema(connection, nil) == nil {
		t.Fatal("the interrupted ownership migration must fail")
	}
	queryInt := func(query string) int64 {
		t.Helper()
		var value int64
		must(connection.QueryRow(query).Scan(&value))
		return value
	}
	if got := queryInt("PRAGMA user_version"); got != 121 {
		t.Fatalf("user_version = %d", got)
	}
	if got := queryInt("SELECT count(*) FROM sqlite_schema WHERE name='environments'"); got != 0 {
		t.Fatalf("environments tables = %d", got)
	}
	if got := queryInt("SELECT minimum_compatible_version FROM schema_compatibility"); got != 121 {
		t.Fatalf("minimum compatible = %d", got)
	}
	_, err = connection.Exec("DROP TRIGGER interrupt_ownership_migration")
	must(err)
	must(migrateSchema(connection, nil))
	queryText := func(query string, args ...any) string {
		t.Helper()
		var value string
		must(connection.QueryRow(query, args...).Scan(&value))
		return value
	}
	environmentID := queryText("SELECT environment_id FROM environment_bindings WHERE session_id=?1", parent.ID)
	sourceEnvironment := queryText("SELECT source_environment_id FROM session_moves WHERE operation_id='old-move'")
	retainedEnvironment := queryText("SELECT environment_id FROM retained_move_sources WHERE operation_id='old-move'")
	if environmentID == sourceEnvironment {
		t.Fatal("the Move source keeps its own environment")
	}
	if sourceEnvironment != retainedEnvironment {
		t.Fatal("the retained source and the Move share one environment")
	}
	sourceRecord, err := readEnvironment(connection, sourceEnvironment)
	must(err)
	if sourceRecord == nil || !reflect.DeepEqual(sourceRecord.Placement.Target, source.Target) {
		t.Fatalf("source placement = %+v", sourceRecord)
	}
	childEnvironment := queryText("SELECT environment_id FROM environment_bindings WHERE session_id=?1", child.ID)
	if environmentID != childEnvironment {
		t.Fatal("the child shares its parent's environment")
	}
	physical, err := readEnvironment(connection, environmentID)
	must(err)
	if physical == nil {
		t.Fatal("the parent environment is missing")
	}
	if !committedOptionalEqual(physical.Placement.ProjectDirectory, parent.ProjectDirectory) {
		t.Fatalf("project directory = %v", physical.Placement.ProjectDirectory)
	}
	if !reflect.DeepEqual(physical.Placement.Target, parent.Target) {
		t.Fatalf("parent target = %+v", physical.Placement.Target)
	}
	workers, err := readEnvironmentWorkers(connection, environmentID)
	must(err)
	if len(workers) != 2 {
		t.Fatalf("workers = %d", len(workers))
	}
	members, err := environmentQuiescenceSessionIDsWith(connection, parent.ID)
	must(err)
	if !slices.Equal(members, []string{child.ID}) {
		t.Fatalf("quiescence members = %q", members)
	}
	_, err = connection.Exec("UPDATE environment_bindings SET environment_id=?2 WHERE session_id=?1", child.ID, sourceEnvironment)
	must(err)
	members, err = environmentQuiescenceSessionIDsWith(connection, parent.ID)
	must(err)
	if len(members) != 0 {
		t.Fatalf("quiescence members after the child moved = %q", members)
	}
	_, err = connection.Exec("DELETE FROM sessions WHERE session_id=?1", child.ID)
	must(err)
	members, err = environmentQuiescenceSessionIDsWith(connection, parent.ID)
	must(err)
	if !slices.Equal(members, []string{child.ID}) {
		t.Fatalf("quiescence members after the child was deleted = %q", members)
	}
	_, err = connection.Exec("DELETE FROM sessions WHERE session_id=?1", parent.ID)
	must(err)
	must(connection.Close())
	connection, err = openWriter(path)
	must(err)
	workers, err = readEnvironmentWorkers(connection, environmentID)
	must(err)
	if len(workers) != 2 {
		t.Fatalf("workers after logical deletion = %d", len(workers))
	}
	retained, err := readEnvironment(connection, environmentID)
	must(err)
	if retained == nil || retained.OwnerSessionID != parent.ID {
		t.Fatalf("retained environment = %+v", retained)
	}
	preparedJSON := queryText("SELECT placement_json FROM environments WHERE json_extract(placement_json,'$.prepared_destination.operation_id')='old-move'")
	var preparedOwner EnvironmentPlacement
	must(json.Unmarshal([]byte(preparedJSON), &preparedOwner))
	if preparedOwner.PreparedDestination == nil {
		t.Fatal("the prepared destination lost its cleanup reservation")
	}
	if instance, ok := preparedOwner.PreparedDestination.Destination.InstanceID(); !ok || instance != "i-fixture" {
		t.Fatalf("prepared instance = %q, %v", instance, ok)
	}
	workers, err = readEnvironmentWorkers(connection, sourceEnvironment)
	must(err)
	if len(workers) != 1 {
		t.Fatalf("source workers = %d", len(workers))
	}
	state, err := readSchemaState(connection)
	must(err)
	if state.ensureSupportedBy(121) == nil {
		t.Fatal("revision 121 must not read the migrated store")
	}
}

func TestMoveRollbackRestoresReportPointerWithoutChangingDestinationLedger(t *testing.T) {
	const child = "MJ_ISOLATED_MOVE_REPORT_ROLLBACK"
	if os.Getenv(child) == "" {
		targets.NewIsolatedTest(targets.TestName("database::environments::tests", t.Name())).Env(child, "1").IsolatedStore(t.TempDir()).Run(t)
		return
	}
	writer := InstallIsolatedTestWriter()
	defer writer.Shutdown()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	parent := session("report-parent", "project")
	parent.State = core.SessionStateRunning
	parent.Target = core.TargetLocatorLocalBare{WorkerRoot: core.LocalPathFixture(filepath.Join("/workers/parent", parent.ID))}
	must(SaveSession(&parent))
	owned := session("report-orchestrator", "project")
	owned.State = core.SessionStateRunning
	owned.Target = core.TargetLocatorLocalBare{WorkerRoot: core.LocalPathFixture(filepath.Join("/workers/source", owned.ID))}
	relation := testSubagent(parent.ID, owned.ID)
	relation.Orchestrator = true
	must(RegisterSubagentWithStartup(&owned, &relation, nil, nil, nil, true))
	source, err := SessionEnvironment(owned.ID)
	must(err)
	if source == nil {
		t.Fatal("source environment missing")
	}
	sourceDir := "/source/report"
	destinationDir := "/destination/report"
	must(RecordSubagentReportDir(owned.ID, sourceDir))
	moving := moveTestOperation(&owned)
	must(AcceptMoveOperation(&moving, true, nil))
	loadedMove, err := LoadMoveOperation(owned.ID)
	must(err)
	if loadedMove == nil || loadedMove.SourceReport == nil || loadedMove.SourceReport.Directory == nil || *loadedMove.SourceReport.Directory != sourceDir {
		t.Fatalf("saved source report = %+v", loadedMove)
	}
	sourceSession := owned
	owned.Target = core.TargetLocatorLocalBare{WorkerRoot: core.LocalPathFixture(filepath.Join("/workers/destination", owned.ID))}
	must(SaveSession(&owned))
	destination, err := SessionEnvironment(owned.ID)
	must(err)
	if destination == nil || destination.ID == source.ID {
		t.Fatalf("destination environment = %+v", destination)
	}
	must(RecordSubagentReportDir(owned.ID, destinationDir))
	check := func(wantEnvironment, wantDir string) {
		t.Helper()
		binding, err := SessionEnvironment(owned.ID)
		must(err)
		if binding == nil || binding.ID != wantEnvironment {
			t.Fatalf("environment = %+v, want %s", binding, wantEnvironment)
		}
		report, err := LoadSubagentReport(owned.ID)
		must(err)
		if report.ReportDir == nil || *report.ReportDir != wantDir {
			t.Fatalf("report = %+v, want %s", report, wantDir)
		}
	}
	// Failed teardown publishes without an environment rebind.
	must(SaveResumedSession(&owned, nil))
	check(destination.ID, destinationDir)
	// Confirmed rollback publishes the binding and report pointer together.
	must(RestoreResumedSession(&sourceSession, source.ID))
	check(source.ID, sourceDir)
	ledger, err := EnvironmentReports(destination.ID)
	must(err)
	if !reflect.DeepEqual(ledger, [][2]string{{owned.ID, destinationDir}}) {
		t.Fatalf("destination ledger = %v", ledger)
	}
	// With several source reports, restore the exact active source pointer.
	_, err = submitDatabaseWrite("test_ambiguous_source_report", func(connection *Connection) (unitResult, error) {
		_, err := connection.Exec("INSERT INTO environment_reports(environment_id, child_session_id, report_dir) VALUES (?1, ?2, ?3)", source.ID, owned.ID, "/source/other")
		return unitResult{}, err
	})
	must(err)
	must(RestoreResumedSession(&sourceSession, source.ID))
	check(source.ID, sourceDir)
	// Restore the exact source pointer even when the current pointer is on the destination.
	must(RestoreResumedSession(&owned, destination.ID))
	must(RecordSubagentReportDir(owned.ID, destinationDir))
	check(destination.ID, destinationDir)
	must(RestoreResumedSession(&sourceSession, source.ID))
	check(source.ID, sourceDir)
	// A saved nil clears the pointer; a legacy missing field leaves it alone.
	moving.SourceReport = &core.MoveSourceReport{}
	must(SaveMoveOperation(&moving))
	must(RestoreResumedSession(&owned, destination.ID))
	must(RecordSubagentReportDir(owned.ID, destinationDir))
	must(RestoreResumedSession(&sourceSession, source.ID))
	report, err := LoadSubagentReport(owned.ID)
	must(err)
	if report.ReportDir != nil {
		t.Fatalf("report directory = %v, want nil", report.ReportDir)
	}
	moving.SourceReport = nil
	must(SaveMoveOperation(&moving))
	must(RestoreResumedSession(&owned, destination.ID))
	must(RecordSubagentReportDir(owned.ID, destinationDir))
	must(RestoreResumedSession(&sourceSession, source.ID))
	check(source.ID, destinationDir)
	ledger, err = EnvironmentReports(destination.ID)
	must(err)
	if !reflect.DeepEqual(ledger, [][2]string{{owned.ID, destinationDir}}) {
		t.Fatalf("destination ledger after ambiguous rollback = %v", ledger)
	}
	_, err = submitDatabaseWrite("clear_source_report", func(connection *Connection) (unitResult, error) {
		_, err := connection.Exec("UPDATE subagent_handbacks SET report_dir=NULL WHERE child_session_id=?1", owned.ID)
		return unitResult{}, err
	})
	must(err)
	moving.SourceReport = nil
	must(AcceptMoveOperation(&moving, true, nil))
	loadedMove, err = LoadMoveOperation(owned.ID)
	must(err)
	if loadedMove.SourceReport == nil || loadedMove.SourceReport.Directory != nil {
		t.Fatalf("saved nil source report = %+v", loadedMove.SourceReport)
	}
	moving.SourceReport = nil // An older retained Move has no saved field.
	must(AcceptMoveOperation(&moving, false, nil))
	loadedMove, err = LoadMoveOperation(owned.ID)
	must(err)
	if loadedMove.SourceReport != nil {
		t.Fatalf("legacy retry recorded a source report: %+v", loadedMove.SourceReport)
	}
}

func TestSupersededMoveRestoresExactSourceReport(t *testing.T) {
	const child = "MJ_TEST_SUPERSEDED_MOVE_REPORT"
	if os.Getenv(child) == "" {
		targets.NewIsolatedTest(targets.TestName("database::environments::tests", t.Name())).Env(child, "1").IsolatedStore(t.TempDir()).Run(t)
		return
	}
	writer := InstallIsolatedTestWriter()
	defer writer.Shutdown()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	parent := session("supersede-parent", "project")
	parent.State = core.SessionStateRunning
	parent.Target = core.TargetLocatorLocalBare{WorkerRoot: core.LocalPathFixture(filepath.Join("/workers/parent", parent.ID))}
	must(SaveSession(&parent))
	owned := session("supersede-orchestrator", "project")
	owned.State = core.SessionStateRunning
	owned.Target = core.TargetLocatorLocalBare{WorkerRoot: core.LocalPathFixture(filepath.Join("/workers/source", owned.ID))}
	relation := testSubagent(parent.ID, owned.ID)
	relation.Orchestrator = true
	must(RegisterSubagentWithStartup(&owned, &relation, nil, nil, nil, true))
	source, err := SessionEnvironment(owned.ID)
	must(err)
	must(RecordSubagentReportDir(owned.ID, "/source/historical"))
	must(RecordSubagentReportDir(owned.ID, "/source/active"))
	move := moveTestOperation(&owned)
	must(AcceptMoveOperation(&move, true, nil))
	sourceRecord := owned
	owned.Target = core.TargetLocatorLocalBare{WorkerRoot: core.LocalPathFixture(filepath.Join("/workers/destination", owned.ID))}
	must(SaveSession(&owned))
	destination, err := SessionEnvironment(owned.ID)
	must(err)
	must(RecordSubagentReportDir(owned.ID, "/destination/report"))
	move.Phase = core.MovePhaseCancelled
	must(SaveMoveOperation(&move))
	check := func(environmentID, directory string) {
		t.Helper()
		binding, err := SessionEnvironment(owned.ID)
		must(err)
		report, err := LoadSubagentReport(owned.ID)
		must(err)
		if binding == nil || binding.ID != environmentID || report.ReportDir == nil || *report.ReportDir != directory {
			t.Fatalf("binding=%+v report=%+v, want %s %s", binding, report, environmentID, directory)
		}
	}
	if err := SettleSupersededMoveSourceWithCloseKind(&sourceRecord, &source.ID, "wrong-operation", false, core.CloseKindClose); err == nil {
		t.Fatal("settlement with wrong operation succeeded")
	}
	check(destination.ID, "/destination/report")
	must(SettleSupersededMoveSourceWithCloseKind(&sourceRecord, &source.ID, move.OperationID, false, core.CloseKindClose))
	check(source.ID, "/source/active")
}

func TestRetirementWorkerOrderFollowsOnlyTheirAncestry(t *testing.T) {
	connection, err := openWriter(filepath.Join(t.TempDir(), "store.sqlite3"))
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close()
	// Historical leases and ancestry may outlive their session records.
	if _, err := connection.Exec("PRAGMA foreign_keys=OFF"); err != nil {
		t.Fatal(err)
	}
	tx, err := connection.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for _, relation := range [][2]string{
		{"parent", "owner"}, {"middle", "parent"}, {"a-child", "middle"},
		{"b-child", "middle"}, {"a-orphan-child", "orphan"},
		{"unrelated-a", "unrelated-b"}, {"unrelated-b", "unrelated-a"},
	} {
		if _, err := tx.Exec(`INSERT INTO subagent_sessions(child_session_id,parent_session_id,request_key,record_json)
			VALUES (?1,?2,?1,'{}')`, relation[0], relation[1]); err != nil {
			t.Fatal(err)
		}
	}
	workers := []EnvironmentWorker{
		{SessionID: "a-child", leaseID: "lease"},
		{SessionID: "parent", leaseID: "z"},
		{SessionID: "owner", leaseID: "lease"},
		{SessionID: "b-child", leaseID: "lease"},
		{SessionID: "a-orphan-child", leaseID: "lease"},
		{SessionID: "orphan", leaseID: "lease"},
		{SessionID: "parent", leaseID: "a"},
	}
	if err := orderRetirementWorkers(tx, "owner", workers); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, worker := range workers {
		got = append(got, worker.SessionID+":"+worker.leaseID)
	}
	want := []string{"owner:lease", "orphan:lease", "parent:a", "parent:z", "a-orphan-child:lease", "a-child:lease", "b-child:lease"}
	if !slices.Equal(got, want) {
		t.Fatalf("retirement order = %v, want %v", got, want)
	}
	err = orderRetirementWorkers(tx, "owner", []EnvironmentWorker{{SessionID: "unrelated-a"}})
	if err == nil || !strings.Contains(err.Error(), "cyclic sub-agent ancestry during environment retirement: unrelated-a") {
		t.Fatalf("retirement cycle error = %v", err)
	}
}

func TestBorrowerSavesAfterParentMove(t *testing.T) {
	if !mailboxIsolatedChild(t, t.Name(), "MJ_TEST_BORROWER_AFTER_MOVE") {
		return
	}
	phases := []EnvironmentPhase{EnvironmentPhaseActive, EnvironmentPhaseRetiring, EnvironmentPhaseReclaimed}
	for _, old := range phases {
		for _, current := range phases {
			prefix := string(old) + "-" + string(current)
			t.Run(prefix, func(t *testing.T) {
				must := func(err error) {
					t.Helper()
					if err != nil {
						t.Fatal(err)
					}
				}
				binding := func(id string) string { t.Helper(); env, err := SessionEnvironment(id); must(err); return env.ID }
				retire := func(id string, phase EnvironmentPhase) {
					if phase == EnvironmentPhaseActive {
						return
					}
					_, _, err := BeginEnvironmentRetirement(id)
					must(err)
					if phase == EnvironmentPhaseReclaimed {
						must(FinishEnvironmentRetirement(id))
					}
				}
				parent := session(prefix, "project")
				parent.State = core.SessionStateRunning
				must(SaveSession(&parent))
				a := binding(parent.ID)
				parked := func(name string) core.SessionRecord {
					child := session(prefix+"-"+name, "project")
					child.State = core.SessionStateParked
					rel := testSubagent(parent.ID, child.ID)
					must(SaveSubagentSession(&child, &rel))
					return child
				}
				child := parked("child")
				suspend := parked("suspend")
				closeChild := parked("close")
				running := parked("running")
				parent.Target = core.TargetLocatorLocalBare{WorkerRoot: core.LocalPathFixture(filepath.Join("/workers", prefix))}
				must(SaveSession(&parent))
				b := binding(parent.ID)
				if a == b {
					t.Fatal("parent did not move")
				}
				retire(a, old)
				retire(b, current)
				for _, state := range []core.SessionState{core.SessionStateClosing, core.SessionStateDestroying, core.SessionStateParked, core.SessionStateStartupCleanup, core.SessionStateStopped, core.SessionStateLost, core.SessionStateError, core.SessionStateDisconnected, core.SessionStateCheckpointing, core.SessionStateDestroyedWithDataLoss} {
					child.State = state
					if err := SaveSession(&child); err != nil {
						t.Fatalf("%s: %v", state, err)
					}
					if binding(child.ID) != a {
						t.Fatalf("%s moved borrower", state)
					}
				}
				if old == EnvironmentPhaseRetiring {
					foreign := child
					foreign.Target = core.TargetLocatorLocalBare{WorkerRoot: core.LocalPathFixture(filepath.Join("/workers", child.ID))}
					if err := SaveSession(&foreign); err == nil || !strings.Contains(err.Error(), "new worker admission is closed") {
						t.Fatalf("foreign resource: %v", err)
					}
				}
				if old == EnvironmentPhaseReclaimed && current == EnvironmentPhaseReclaimed {
					must(SaveSuspensionIntentWithOrigins(&suspend, nil, nil, nil, false, nil, core.CloseKindSuspend))
					must(RecordPermanentChildCloseIntent(closeChild.ID))
					for _, id := range []string{suspend.ID, closeChild.ID} {
						record, err := ReadDurableSessionRecord(id)
						must(err)
						if record.State != core.SessionStateDestroying || binding(id) != a {
							t.Fatalf("unexpected close intent for %s: %+v", id, record)
						}
					}
				}
				for _, state := range []core.SessionState{core.SessionStateProvisioning, core.SessionStateRunning} {
					live := child
					if state == core.SessionStateRunning {
						live = running
					}
					live.State = state
					err := SaveSession(&live)
					if current == EnvironmentPhaseActive {
						must(err)
						if binding(live.ID) != b {
							t.Fatalf("%s did not follow parent", state)
						}
					} else if err == nil || !strings.Contains(err.Error(), "parent environment is retiring; worker admission is closed") || binding(live.ID) != a {
						t.Fatalf("%s admission: %v", state, err)
					}
				}
			})
		}
	}
}

// reopenKeptFixture is a Stopped session whose Podman container Suspend kept
// for want of a recovery copy: its environment is retiring, its stop left a
// close kind and a consent, and a cleanup recorded the kept-checkout failure.
func reopenKeptFixture(t *testing.T, id string) (core.SessionRecord, EnvironmentRecord) {
	t.Helper()
	stopped := session(id, "project")
	stopped.SetLastFailure(core.SessionFailureDeferredCleanupKeptCheckout, "deferred target cleanup failed: kept")
	mailboxTestMust(t, SaveSession(&stopped))
	environment, err := SessionEnvironment(id)
	mailboxTestMust(t, err)
	if environment == nil {
		t.Fatal("saving the session created no environment")
	}
	consent, err := json.Marshal(map[string]any{"consent": core.SuspendConsent{Interrupt: true}})
	mailboxTestMust(t, err)
	connection := mailboxTestOpenDefault(t)
	if _, err := connection.Exec("UPDATE sessions SET close_kind='suspend', closing_consent=?2 WHERE session_id=?1", id, string(consent)); err != nil {
		t.Fatal(err)
	}
	_, _, err = BeginEnvironmentRetirement(environment.ID)
	mailboxTestMust(t, err)
	durable, err := ReadDurableSessionRecord(id)
	mailboxTestMust(t, err)
	return *durable, *environment
}

// reopenKeptRecord is the Error record Resume asks ReopenKeptEnvironment to
// store for a stopped session.
func reopenKeptRecord(stopped core.SessionRecord) core.SessionRecord {
	reopened := stopped
	reopened.State = core.SessionStateError
	reopened.LastError = nil
	reopened.LastFailure = nil
	return reopened
}

// reopenKeptSnapshot is everything ReopenKeptEnvironment may change.
func reopenKeptSnapshot(t *testing.T, id, environmentID string) string {
	t.Helper()
	durable, err := ReadDurableSessionRecord(id)
	mailboxTestMust(t, err)
	record, err := json.Marshal(durable)
	mailboxTestMust(t, err)
	environment, err := readEnvironment(mailboxTestOpenDefault(t), environmentID)
	mailboxTestMust(t, err)
	var closeKind, consent sql.NullString
	mailboxTestMust(t, mailboxTestOpenDefault(t).QueryRow("SELECT close_kind, closing_consent FROM sessions WHERE session_id=?1", id).Scan(&closeKind, &consent))
	return fmt.Sprintf("%s|%s|%v|%v", record, environment.Phase, closeKind, consent)
}

func TestReopenKeptEnvironmentReturnsTheStoppedSessionAndItsEnvironmentToService(t *testing.T) {
	if !mailboxIsolatedChild(t, t.Name(), "MJ_TEST_REOPEN_KEPT_ENVIRONMENT") {
		return
	}
	const id = "reopen-kept"
	stopped, environment := reopenKeptFixture(t, id)
	if err := AdmitEnvironmentWorker(id, stopped.Target); err == nil {
		t.Fatal("a retiring environment admitted a worker")
	}
	var closeKind, consent sql.NullString
	mailboxTestMust(t, mailboxTestOpenDefault(t).QueryRow("SELECT close_kind, closing_consent FROM sessions WHERE session_id=?1", id).Scan(&closeKind, &consent))
	if !closeKind.Valid || !consent.Valid {
		t.Fatalf("the fixture's stop left close_kind = %v, closing_consent = %v", closeKind, consent)
	}
	mailboxTestMust(t, ReopenKeptEnvironment(ptrTo(reopenKeptRecord(stopped)), nil, nil))
	durable, err := ReadDurableSessionRecord(id)
	mailboxTestMust(t, err)
	if durable.State != core.SessionStateError || !reflect.DeepEqual(durable.Target, stopped.Target) || durable.LastError != nil || durable.LastFailure != nil {
		t.Fatalf("durable record = %+v", durable)
	}
	after, err := SessionEnvironment(id)
	mailboxTestMust(t, err)
	if after.ID != environment.ID || after.Phase != EnvironmentPhaseActive {
		t.Fatalf("environment = %+v, want %s active", after, environment.ID)
	}
	admitted, err := AdmitEnvironmentWorkerID(id, stopped.Target)
	mailboxTestMust(t, err)
	if admitted != environment.ID {
		t.Fatalf("admitted environment = %s, want %s", admitted, environment.ID)
	}
	mailboxTestMust(t, mailboxTestOpenDefault(t).QueryRow("SELECT close_kind, closing_consent FROM sessions WHERE session_id=?1", id).Scan(&closeKind, &consent))
	if closeKind.Valid || consent.Valid {
		t.Fatalf("close_kind = %v, closing_consent = %v; want both cleared", closeKind, consent)
	}
}

func TestReopenKeptEnvironmentRefusesWithoutChangeWhenTheStoppedPlacementChanged(t *testing.T) {
	if !mailboxIsolatedChild(t, t.Name(), "MJ_TEST_REOPEN_KEPT_REFUSED") {
		return
	}
	for _, change := range []struct {
		name  string
		apply func(t *testing.T, stopped core.SessionRecord, reopened *core.SessionRecord, environment EnvironmentRecord)
	}{
		{"target cleared", func(t *testing.T, stopped core.SessionRecord, _ *core.SessionRecord, _ EnvironmentRecord) {
			cleared := stopped
			cleared.Target = nil
			mailboxTestMust(t, SaveLifecycleSession(&cleared))
		}},
		{"no longer stopped", func(t *testing.T, stopped core.SessionRecord, _ *core.SessionRecord, _ EnvironmentRecord) {
			if _, err := mailboxTestOpenDefault(t).Exec("UPDATE sessions SET state='lost' WHERE session_id=?1", stopped.ID); err != nil {
				t.Fatal(err)
			}
		}},
		{"environment reclaimed", func(t *testing.T, _ core.SessionRecord, _ *core.SessionRecord, environment EnvironmentRecord) {
			mailboxTestMust(t, FinishEnvironmentRetirement(environment.ID))
		}},
		{"different profile", func(t *testing.T, _ core.SessionRecord, reopened *core.SessionRecord, _ EnvironmentRecord) {
			reopened.LastProfile = "other"
		}},
	} {
		t.Run(change.name, func(t *testing.T) {
			id := "reopen-" + strings.ReplaceAll(change.name, " ", "-")
			stopped, environment := reopenKeptFixture(t, id)
			reopened := reopenKeptRecord(stopped)
			change.apply(t, stopped, &reopened, environment)
			before := reopenKeptSnapshot(t, id, environment.ID)
			if err := ReopenKeptEnvironment(&reopened, nil, nil); err == nil {
				t.Fatal("reopened an environment the stopped session no longer keeps")
			}
			if after := reopenKeptSnapshot(t, id, environment.ID); after != before {
				t.Fatalf("a refused reopen changed the store:\nbefore %s\nafter  %s", before, after)
			}
		})
	}
	stopped, environment := reopenKeptFixture(t, "reopen-not-error")
	before := reopenKeptSnapshot(t, stopped.ID, environment.ID)
	if err := ReopenKeptEnvironment(&stopped, nil, nil); err == nil {
		t.Fatal("stored a reopened session that is not in Error")
	}
	if after := reopenKeptSnapshot(t, stopped.ID, environment.ID); after != before {
		t.Fatalf("a refused reopen changed the store:\nbefore %s\nafter  %s", before, after)
	}
}

// The environment returns to active and the record leaves Stopped in one
// transaction, so a failed lifecycle save leaves the retiring environment.
func TestReopenKeptEnvironmentIsAtomicWhenTheLifecycleSaveFails(t *testing.T) {
	if !mailboxIsolatedChild(t, t.Name(), "MJ_TEST_REOPEN_KEPT_ATOMIC") {
		return
	}
	const id = "reopen-atomic"
	stopped, environment := reopenKeptFixture(t, id)
	before := reopenKeptSnapshot(t, id, environment.ID)
	connection := mailboxTestOpenDefault(t)
	if _, err := connection.Exec("CREATE TRIGGER refuse_reopen BEFORE UPDATE OF state ON sessions WHEN NEW.state='error' BEGIN SELECT RAISE(ABORT, 'forced lifecycle save failure'); END"); err != nil {
		t.Fatal(err)
	}
	err := ReopenKeptEnvironment(ptrTo(reopenKeptRecord(stopped)), nil, nil)
	if err == nil || !strings.Contains(err.Error(), "forced lifecycle save failure") {
		t.Fatalf("reopen = %v, want the forced failure", err)
	}
	if after := reopenKeptSnapshot(t, id, environment.ID); after != before {
		t.Fatalf("a failed reopen changed the store:\nbefore %s\nafter  %s", before, after)
	}
}

// The grant decides inside the transaction, after every write, so a cancel
// that wins the race leaves the stopped record and the retiring environment
// exactly as they were, and a grant that agrees commits them.
func TestReopenKeptEnvironmentRollsBackWhenTheCommitGrantIsRefused(t *testing.T) {
	if !mailboxIsolatedChild(t, t.Name(), "MJ_TEST_REOPEN_KEPT_GRANT") {
		return
	}
	const id = "reopen-grant"
	stopped, environment := reopenKeptFixture(t, id)
	before := reopenKeptSnapshot(t, id, environment.ID)
	asked := 0
	err := ReopenKeptEnvironment(ptrTo(reopenKeptRecord(stopped)), nil, func() bool {
		asked++
		return false
	})
	if !errors.Is(err, core.ErrOperationCancelled) || asked != 1 {
		t.Fatalf("reopen = %v after %d grant questions, want a cancellation after one", err, asked)
	}
	if after := reopenKeptSnapshot(t, id, environment.ID); after != before {
		t.Fatalf("a cancelled reopen changed the store:\nbefore %s\nafter  %s", before, after)
	}
	mailboxTestMust(t, ReopenKeptEnvironment(ptrTo(reopenKeptRecord(stopped)), nil, func() bool { return true }))
	after, err := SessionEnvironment(id)
	mailboxTestMust(t, err)
	if after.Phase != EnvironmentPhaseActive {
		t.Fatalf("environment = %+v after a granted reopen, want active", after)
	}
}
