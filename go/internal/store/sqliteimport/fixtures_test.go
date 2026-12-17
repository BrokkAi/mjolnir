package sqliteimport

import (
	"fmt"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sqlitedb"
)

// The ladder's tests write the rows they migrate themselves; the store that
// once wrote them is gone.

func OpenConnection(path string) (*Connection, error) { return sqlitedb.Open(path) }

func openWriter(path string) (*Connection, error) { return Open(path) }

func session(id, bundle string) core.SessionRecord {
	return core.SessionRecord{
		WorkspaceID: core.DefaultWorkspaceID, ID: id, Title: "test session",
		HarnessKind: core.HarnessKindCodex, LastProfile: "codex", BundleID: bundle,
		TargetTemplateID: "local", State: core.SessionStateStopped,
		CreatedAt: "2026-08-12T00:00:00Z", UpdatedAt: "2026-08-12T01:00:00Z",
	}
}

// schemaTestSaveSession writes the rows of a session that has only the facts
// session gives it.
func schemaTestSaveSession(t testing.TB, path string, record core.SessionRecord) {
	t.Helper()
	connection, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close()
	schemaTestExec(t, connection, `INSERT OR IGNORE INTO session_contexts(session_id,bundle_id,created_at,workspace_id) VALUES(?1,?2,?3,?4)`,
		record.ID, record.BundleID, record.CreatedAt, record.WorkspaceID)
	schemaTestExec(t, connection, `INSERT OR IGNORE INTO sessions(session_id,title,harness_kind,last_profile,target_template_id,state,updated_at,native_session_id,acp_session_title)
		VALUES(?1,?2,?3,?4,?5,?6,?7,?8,?9)`,
		record.ID, record.Title, record.HarnessKind.ID(), record.LastProfile, record.TargetTemplateID,
		string(record.State), record.UpdatedAt, record.NativeSessionID, record.ACPSessionTitle)
	schemaTestExec(t, connection, `INSERT OR IGNORE INTO materialized_sessions(session_id) VALUES(?1)`, record.ID)
	if checkpoint := record.Checkpoint; checkpoint != nil {
		schemaTestExec(t, connection, `INSERT OR IGNORE INTO session_checkpoints VALUES(?1,?2,?3,?4,?5)`,
			record.ID, pathToBlob(checkpoint.ArchivePath), checkpoint.Sha256, checkpoint.CreatedAt, checkpoint.EventFrontier)
	}
}

const pruneLegacyStartupStepsSQL = `DELETE FROM startup_steps INDEXED BY startup_steps_session_sequence
WHERE (phase='dismissed' OR (group_id IS NULL AND phase IN ('done','failed')))
  AND json_type(step_json, '$.Prompt.prompt') IS NOT 'array'
  AND NOT (group_id IS NULL AND phase='failed' AND json_type(step_json, '$.SessionMessage') IS 'object')`

const pruneSupersededStartupStepsSQL = `DELETE FROM startup_steps AS old INDEXED BY startup_steps_session_sequence
WHERE old.group_id IS NOT NULL AND old.phase IN ('done','failed')
  AND old.group_id <> (
      SELECT latest.group_id FROM startup_steps AS latest
       WHERE latest.session_id = old.session_id
         AND latest.group_id IS NOT NULL
       ORDER BY latest.sequence DESC LIMIT 1)`

func insertTarget(tx *Transaction, sessionID string, target core.TargetLocator, machineID *core.MachineID) error {
	if err := validateTargetForStore(target, sessionID); err != nil {
		return err
	}
	values, err := storedTargetValues(target)
	if err != nil {
		return err
	}
	var machine any
	if machineID != nil {
		machine = machineID.String()
	}
	_, err = tx.Exec(`INSERT INTO session_targets(session_id, kind, host, resource_id, address, workspace, worker_id, workspace_storage, borrowed_from, machine_id, data_root)
         VALUES (?1,?2,?3,?4,?5,?6,?7,?8,?9,?10,?11)`,
		sessionID, values.Kind, values.Host, values.Resource, values.Address, blobColumn(values.Workspace), values.WorkerID,
		values.WorkspaceStorage, values.BorrowedFrom, machine, blobColumn(values.DataRoot))
	return err
}

// subagentReportMarkTriggerNames is every trigger subagentReportMarksSQL
// creates, for tests that rewind the revision.
func subagentReportMarkTriggerNames() []string {
	names := []string{
		"subagent_report_marks_subagent_sessions_insert",
		"subagent_report_marks_subagent_sessions_update",
		"subagent_report_marks_sessions_update",
	}
	for _, source := range subagentReportMarkSources {
		for _, event := range []string{"insert", "update", "delete"} {
			names = append(names, fmt.Sprintf("subagent_report_marks_%s_%s", source.table, event))
		}
	}
	return names
}
