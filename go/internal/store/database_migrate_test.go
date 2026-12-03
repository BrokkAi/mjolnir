// Port of the tests in mj-store/src/database/migrate.rs.

package store

import (
	"path/filepath"
	"slices"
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
	schemaTestExec(t, connection, "INSERT INTO environments(environment_id,owner_session_id,phase,placement_json) VALUES ('retired','one','reclaimed','{}')")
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
	schemaTestExec(t, connection, "UPDATE environments SET phase='retiring' WHERE environment_id='retired'")
	blocked, err := InspectMigrationPreconditions(connection, root)
	schemaTestMust(t, err)
	if len(blocked.Blockers) != 4 {
		t.Fatalf("%q", blocked.Blockers)
	}
}
