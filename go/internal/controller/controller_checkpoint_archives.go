// Port of mj-controller/src/controller/checkpoint/archives.rs.

package controller

import (
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// Remove checkpoint archives installed by a process that exited before its
// database transaction committed. Call this only while holding the
// machine-wide controller-store guard and before starting background work.
func ReconcileManagedCheckpointArchives() (int, error) {
	state, err := store.LoadState()
	if err != nil {
		return 0, err
	}
	operations, err := store.LoadMoveOperations()
	if err != nil {
		return 0, err
	}
	// Daemons that shipped before Moves released the archive of an unsealed
	// source left it on the record. The sweep below then deletes the files.
	for i := range operations {
		operation := &operations[i]
		sourceLive := false
		if session := state.Sessions.GetShared(operation.Selection.SessionID); session != nil {
			sourceLive = session.State == core.SessionStateRunning || session.State == core.SessionStateDisconnected
		}
		if _, changed := forgetUnsealedMoveArchives(operation, sourceLive); changed {
			if err := store.SaveMoveOperation(operation); err != nil {
				return 0, err
			}
		}
	}
	if err := releaseInPlaceMoveSources(&state, operations); err != nil {
		return 0, err
	}
	legacyRows, err := store.LoadLegacyMoveOperations()
	if err != nil {
		return 0, err
	}
	legacyOperations := make([]core.LegacyMoveOperation, 0, len(legacyRows))
	for _, row := range legacyRows {
		legacyOperations = append(legacyOperations, row.Operation)
	}
	restarts, err := store.LoadSessionRestarts()
	if err != nil {
		return 0, err
	}
	rows, err := store.LoadSessionCheckpoints()
	if err != nil {
		return 0, err
	}
	checkpoints := make([]*core.CheckpointMetadata, 0, len(rows))
	for i := range rows {
		checkpoints = append(checkpoints, &rows[i].Checkpoint)
	}
	removed, err := reconcileManagedCheckpointArchivesIn(
		core.CurrentDataLayout().SessionsDir(),
		checkpoints,
		operations,
		legacyOperations,
		restarts,
	)
	if err != nil {
		return 0, err
	}
	// An archive a Move refers to can still be missing (removed by hand, or
	// by a daemon that predates this sweep keeping Move handoffs). The Move
	// record owns that fact; record it before anything reads the Move.
	if err := recordMissingMoveArchives(&state, operations); err != nil {
		return 0, err
	}
	// This scan is the last thing that removes an archive nothing references, so
	// it is also where a finished move's row stops being able to act. Sweeping
	// here means the startup load below this call already sees a clean store.
	reapFinishedMoveIntents()
	return removed, nil
}

// Every archive a session record or an unfinished Move or Restart refers to
// is kept. Move references come from [`MoveOperation::retained_archives`], the
// same answer the superseded-checkpoint prune reads.
func reconcileManagedCheckpointArchivesIn(directory string, checkpoints []*core.CheckpointMetadata, operations []core.MoveOperation, legacyOperations []core.LegacyMoveOperation, restarts []store.SessionRestartIntent) (int, error) {
	if _, err := os.Stat(directory); err != nil {
		return 0, nil
	}
	referencedNames := recoveryReferencedArchiveNames(operations, legacyOperations, restarts)
	for _, checkpoint := range checkpoints {
		if name, ok := core.HostPathFileName(checkpoint.ArchivePath); ok {
			referencedNames[name] = struct{}{}
		}
	}
	removed := 0
	entries, err := os.ReadDir(directory)
	if err != nil {
		return 0, fmt.Errorf("scan checkpoint directory %s: %w", directory, err)
	}
	for _, entry := range entries {
		if !entry.Type().IsRegular() || !isManagedCheckpointArchiveName(entry.Name()) {
			continue
		}
		if _, referenced := referencedNames[entry.Name()]; referenced {
			continue
		}
		path := filepath.Join(directory, entry.Name())
		if err := os.Remove(path); err != nil {
			return 0, fmt.Errorf("remove unreferenced managed checkpoint %s: %w", path, err)
		}
		removed++
	}
	return removed, nil
}

// Archive file names a durable Move or Restart still restores from.
//
// A session's own checkpoint row is not in this set. Startup reconciliation
// unions that row in before it deletes anything; purge uses this set alone
// so it can replace the row and only then delete the previous file.
func recoveryReferencedArchiveNames(operations []core.MoveOperation, legacyOperations []core.LegacyMoveOperation, restarts []store.SessionRestartIntent) map[string]struct{} {
	names := map[string]struct{}{}
	add := func(checkpoint *core.CheckpointMetadata) {
		if name, ok := core.HostPathFileName(checkpoint.ArchivePath); ok {
			names[name] = struct{}{}
		}
	}
	for i := range operations {
		for _, checkpoint := range operations[i].RetainedArchives() {
			add(checkpoint)
		}
	}
	for i := range legacyOperations {
		for _, checkpoint := range legacyOperations[i].RetainedArchives() {
			add(checkpoint)
		}
	}
	for i := range restarts {
		if restarts[i].Handoff != nil {
			add(restarts[i].Handoff)
		}
	}
	return names
}

func isManagedCheckpointArchiveName(name string) bool {
	return store.ParseManagedCheckpointArchiveName(name) != nil
}

// Save the last transcript before retiring environments or deleting Keep data.
// The checkpoint itself stays in place until cleanup succeeds.
func retainHistoryBeforeDestroy(sessionID string, current *core.CheckpointMetadata, force bool) error {
	if current == nil {
		return nil
	}
	err := RetainCheckpointHistory(sessionID, current, nil)
	if errors.Is(err, errUnverifiedCheckpoint) {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if force {
			slog.Warn("forced destroy is discarding an unverifiable checkpoint", "session_id", sessionID, "error", err)
			return nil
		}
	}
	if err != nil {
		return fmt.Errorf("retain checkpoint history: %w", err)
	}
	return nil
}

// Remove every checkpoint archive that belongs to a session being destroyed:
// the one its record points at, and any other `<session_id>-<n>-archive-<hex>`
// file in the sessions directory, such as the handoff archive a Move wrote and the record
// no longer references. A file belongs to the session only when its parsed
// session ID equals `session_id`, so a session whose ID is a prefix of this
// one is never touched. Retained Move sources are workspaces and checkouts
// recorded in the database, not archive files, so they are not affected.
func removeSessionCheckpointArchives(sessionID string, current *core.CheckpointMetadata) error {
	directory := core.CurrentDataLayout().SessionsDir()
	if current != nil {
		if err := os.Remove(current.ArchivePath); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("remove session recovery archive %s: %w", current.ArchivePath, err)
		}
	}
	entries, err := os.ReadDir(directory)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("scan checkpoint directory %s: %w", directory, err)
	}
	for _, entry := range entries {
		if !entry.Type().IsRegular() {
			continue
		}
		name := store.ParseManagedCheckpointArchiveName(entry.Name())
		if name == nil || name.SessionID != sessionID {
			continue
		}
		path := filepath.Join(directory, entry.Name())
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("remove session recovery archive %s: %w", path, err)
		}
	}
	return nil
}

var errUnverifiedCheckpoint = errors.New("checkpoint verification failed")

// RetainCheckpointHistory recovers a top-level session whose only surviving
// transcript is in a checkpoint. The writer verifies it is still current.
func RetainCheckpointHistory(id string, current *core.CheckpointMetadata, cancelled checkpoint.ArchivePurgeCancel) error {
	return store.SeedHistoryFromCheckpoint(id, current.Sha256, func() (*core.CanonicalSessionSnapshot, error) {
		verified, err := checkpoint.VerifyArchiveStreamingUnless(current.ArchivePath, cancelled)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", errUnverifiedCheckpoint, err)
		}
		if cancelled != nil && cancelled() {
			return nil, checkpoint.ArchiveReadCancelled{}
		}
		if verified.ArchiveSha256 != current.Sha256 {
			return nil, fmt.Errorf("%w: checkpoint digest differs from the recorded archive", errUnverifiedCheckpoint)
		}
		return &verified.CanonicalSession, nil
	})
}
