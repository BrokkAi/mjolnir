// Port of the tests in mj-store/src/database/migrate.rs.

package store

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestPreconditionsAllowWaitingWorkerRestartButBlockTransitionsAndBadRoots(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "store.sqlite3")
	schemaTestSaveSession(t, path, session("one", "project"))
	connection := schemaTestOpen(t, path)
	workerRoot := core.DataLayoutAt(root).WorkerRoot("one")
	schemaTestExec(t, connection, "INSERT OR REPLACE INTO session_targets(session_id,kind,workspace) VALUES ('one','local-bare',?1)", pathToBlob(workerRoot))
	schemaTestExec(t, connection, "INSERT INTO worker_restart_intents(session_id,operation_id,target_json,desired_build,phase) VALUES ('one','restart','{}','build','prepared')")
	schemaTestExec(t, connection, "INSERT INTO environments(environment_id,owner_session_id,phase,placement_json) VALUES ('retired','one','retiring','{}')")
	ready, err := InspectMigrationPreconditions(connection, root)
	schemaTestMust(t, err)
	if len(ready.Blockers) != 0 {
		t.Fatalf("%q", ready.Blockers)
	}
	if ready.WaitingWorkerRestartIntents != 1 {
		t.Fatalf("%d waiting restarts", ready.WaitingWorkerRestartIntents)
	}
	inventory, err := InspectMigrationInventory(connection)
	schemaTestMust(t, err)
	if count, ok := inventory.SessionTargetsByKind["local-bare"]; !ok || count != 1 {
		t.Fatalf("%v", inventory.SessionTargetsByKind)
	}
	if !slices.ContainsFunc(inventory.UnidentifiedPlacements, func(item UnidentifiedPlacement) bool {
		return item.SessionID == "one" && item.Table == "session_targets"
	}) {
		t.Fatalf("%+v", inventory.UnidentifiedPlacements)
	}
	schemaTestExec(t, connection, "UPDATE sessions SET state='checkpointing' WHERE session_id='one'")
	schemaTestExec(t, connection, "UPDATE session_targets SET workspace=?1 WHERE session_id='one'", pathToBlob("/wrong"))
	schemaTestExec(t, connection, "INSERT INTO session_create_intents(session_id,operation_id,remember_launch_choices,created_at) VALUES ('one','create',0,'now')")
	// The current schema cannot store `provisioning`; the precondition query
	// still guards it so a row from an older revision blocks.
	schemaTestExec(t, connection, "PRAGMA ignore_check_constraints=ON")
	schemaTestExec(t, connection, "INSERT INTO environments(environment_id,owner_session_id,phase,placement_json) VALUES ('provisioning','one','provisioning','{}')")
	schemaTestExec(t, connection, "PRAGMA ignore_check_constraints=OFF")
	blocked, err := InspectMigrationPreconditions(connection, root)
	schemaTestMust(t, err)
	if len(blocked.Blockers) != 4 {
		t.Fatalf("%q", blocked.Blockers)
	}
	if !slices.Contains(blocked.Blockers, "environment provisioning is provisioning") {
		t.Fatalf("%q", blocked.Blockers)
	}
	if slices.ContainsFunc(blocked.Blockers, func(blocker string) bool { return strings.Contains(blocker, "retired") }) {
		t.Fatalf("%q", blocked.Blockers)
	}
}
