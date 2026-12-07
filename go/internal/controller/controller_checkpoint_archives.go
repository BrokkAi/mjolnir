// Port of mj-controller/src/controller/checkpoint/archives.rs.

package controller

import (
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// Remove checkpoint archives installed by a process that exited before its
// database transaction committed. Call this only while holding the
// machine-wide controller-store guard and before starting background work.
func ReconcileManagedCheckpointArchives() (int, error) {
	panic("unported: mj-controller/src/controller/checkpoint/archives.rs reconcile_managed_checkpoint_archives")
}

// Every archive a session record or an unfinished Move or Restart refers to
// is kept. Move references come from [`MoveOperation::retained_archives`], the
// same answer the superseded-checkpoint prune reads.
func reconcileManagedCheckpointArchivesIn(directory string, checkpoints []*core.CheckpointMetadata, operations []core.MoveOperation, legacyOperations []core.LegacyMoveOperation, restarts []store.SessionRestartIntent) (int, error) {
	panic("unported: mj-controller/src/controller/checkpoint/archives.rs reconcile_managed_checkpoint_archives_in")
}

// Archive file names a durable Move or Restart still restores from.
//
// A session's own checkpoint row is not in this set. Startup reconciliation
// unions that row in before it deletes anything; purge uses this set alone
// so it can replace the row and only then delete the previous file.
func recoveryReferencedArchiveNames(operations []core.MoveOperation, legacyOperations []core.LegacyMoveOperation, restarts []store.SessionRestartIntent) map[string]struct{} {
	panic("unported: mj-controller/src/controller/checkpoint/archives.rs recovery_referenced_archive_names")
}

func isManagedCheckpointArchiveName(name string) bool {
	panic("unported: mj-controller/src/controller/checkpoint/archives.rs is_managed_checkpoint_archive_name")
}

// Remove every checkpoint archive that belongs to a session being destroyed:
// the one its record points at, and any other `<session_id>-<n>-archive-<hex>`
// file in `directory`, such as the handoff archive a Move wrote and the record
// no longer references. A file belongs to the session only when its parsed
// session ID equals `session_id`, so a session whose ID is a prefix of this
// one is never touched. Retained Move sources are workspaces and checkouts
// recorded in the database, not archive files, so they are not affected.
func removeSessionCheckpointArchives(directory string, sessionID string, current *core.CheckpointMetadata) error {
	panic("unported: mj-controller/src/controller/checkpoint/archives.rs remove_session_checkpoint_archives")
}
