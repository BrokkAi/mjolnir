// Port of mj-controller/src/controller/checkpoint/purge.rs.

// Remove legacy untracked-file payloads from stopped sessions' checkpoints.
//
// The daemon admits the session and calls in. This module does not take the
// recovery gate itself, and it does not touch Move source environments.
// Verification and rewriting do not hold daemon-handoff admission. Only the
// commit — installing the new archive, swapping the checkpoint row, and
// unlinking the old archive — takes that admission, and only for those calls.
// Reported bytes are the archive file's on-disk delta, or for a dry run the
// compressed size of the removed untracked ZIP entries.

package controller

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// One session's purge, ready for a later command or HTTP surface to render.
//
//sumtype:decl
type PurgeSessionOutcome interface{ isPurgeSessionOutcome() }

type PurgeSessionOutcomePurged struct {
	BytesReclaimed      uint64
	StashUntrackedNotes []checkpoint.StashUntrackedNote
	Warnings            []l10n.Message
}

type PurgeSessionOutcomeDryRunWouldPurge struct {
	BytesReclaimed      uint64
	StashUntrackedNotes []checkpoint.StashUntrackedNote
	Warnings            []l10n.Message
}

type PurgeSessionOutcomeSkipped struct {
	// Reason is worded in the language of whoever reads the report.
	Reason   l10n.Message
	Warnings []l10n.Message
}

// Verification or rewriting stopped before the archive was replaced.
//
// The caller decides whether that was a client disconnect or a daemon
// handoff. No destination was installed.
type PurgeSessionOutcomeAborted struct{}

func (PurgeSessionOutcomePurged) isPurgeSessionOutcome()           {}
func (PurgeSessionOutcomeDryRunWouldPurge) isPurgeSessionOutcome() {}
func (PurgeSessionOutcomeSkipped) isPurgeSessionOutcome()          {}
func (PurgeSessionOutcomeAborted) isPurgeSessionOutcome()          {}

// One row of a batch purge.
type PurgeSessionResult struct {
	SessionID string
	Outcome   PurgeSessionOutcome
}

// Every selected session, plus the bytes a live or dry run would reclaim.
type PurgeUntrackedReport struct {
	Sessions            []PurgeSessionResult
	TotalBytesReclaimed uint64
}

// Purge one stopped session's legacy untracked files.
//
// `admission` must name `session_id`. A running or otherwise active session,
// a session with no checkpoint, a checkpoint an unfinished Move or Restart
// still names, an origin-delta archive, and an archive whose untracked
// payloads are already empty are all [`PurgeSessionOutcome::Skipped`].
func PurgeSessionUntrackedArchive(admission *core.SessionAdmission, sessionID string, dryRun bool, cancelled checkpoint.ArchivePurgeCancel) (PurgeSessionOutcome, error) {
	// Reject a mismatched admission before opening the store. A development
	// build must not write the default instance, and this check needs no row.
	if err := ensureAdmission(admission, sessionID); err != nil {
		return nil, err
	}
	state, recovery, err := loadPurgeInputs()
	if err != nil {
		return nil, err
	}
	return purgeLoaded(admission, sessionID, dryRun, &state, recovery, cancelled)
}

// The durable state a purge reads once: every session record, and the archive
// names a Move or Restart still restores from.
func loadPurgeInputs() (core.StateState, map[string]struct{}, error) {
	loaded, err := store.LoadState()
	if err != nil {
		return core.StateState{}, nil, err
	}
	operations, err := store.LoadMoveOperations()
	if err != nil {
		return core.StateState{}, nil, err
	}
	legacyRows, err := store.LoadLegacyMoveOperations()
	if err != nil {
		return core.StateState{}, nil, err
	}
	legacyOperations := make([]core.LegacyMoveOperation, 0, len(legacyRows))
	for _, row := range legacyRows {
		legacyOperations = append(legacyOperations, row.Operation)
	}
	restarts, err := store.LoadSessionRestarts()
	if err != nil {
		return core.StateState{}, nil, err
	}
	return loaded, recoveryReferencedArchiveNames(operations, legacyOperations, restarts), nil
}

// Purge each selected session. State, Moves, and Restarts are loaded once.
//
// An admission that names a different session, an unknown session, a missing
// archive, or a checkpoint row that changes during the write fails the
// batch. A session that is simply not eligible is a skip and the rest of
// the batch still runs.
func PurgeSessionsUntrackedArchives(sessions []struct {
	V0 *core.SessionAdmission
	V1 string
}, dryRun bool) (PurgeUntrackedReport, error) {
	for _, selected := range sessions {
		if err := ensureAdmission(selected.V0, selected.V1); err != nil {
			return PurgeUntrackedReport{}, err
		}
	}
	loaded, recovery, err := loadPurgeInputs()
	if err != nil {
		return PurgeUntrackedReport{}, err
	}
	report := PurgeUntrackedReport{Sessions: make([]PurgeSessionResult, 0, len(sessions))}
	for _, selected := range sessions {
		outcome, err := purgeLoaded(selected.V0, selected.V1, dryRun, &loaded, recovery, checkpoint.ArchivePurgeNotCancelled())
		if err != nil {
			return PurgeUntrackedReport{}, err
		}
		report.TotalBytesReclaimed += reclaimed(outcome)
		report.Sessions = append(report.Sessions, PurgeSessionResult{SessionID: selected.V1, Outcome: outcome})
	}
	return report, nil
}

func reclaimed(outcome PurgeSessionOutcome) uint64 {
	switch outcome := outcome.(type) {
	case PurgeSessionOutcomePurged:
		return outcome.BytesReclaimed
	case PurgeSessionOutcomeDryRunWouldPurge:
		return outcome.BytesReclaimed
	case PurgeSessionOutcomeSkipped, PurgeSessionOutcomeAborted:
		return 0
	}
	panic(fmt.Sprintf("unclassified purge outcome %T", outcome))
}

func ensureAdmission(admission *core.SessionAdmission, sessionID string) error {
	if admission.SessionID() != sessionID {
		return fmt.Errorf("session admission is for %s, not %s", admission.SessionID(), sessionID)
	}
	return nil
}

func purgeLoaded(admission *core.SessionAdmission, sessionID string, dryRun bool, loaded *core.StateState, recovery map[string]struct{}, cancelled checkpoint.ArchivePurgeCancel) (outcome PurgeSessionOutcome, err error) {
	// Every warning is logged here, once, with the session it belongs to: a
	// caller that is not a terminal reads only how many there were.
	defer func() {
		if err != nil {
			return
		}
		for _, warning := range outcomeWarnings(outcome) {
			slog.Warn("purge untracked reported a warning", "session_id", sessionID, "warning", warning.English())
		}
	}()
	if err := ensureAdmission(admission, sessionID); err != nil {
		return nil, err
	}
	session := loaded.Sessions.GetShared(sessionID)
	if session == nil {
		return nil, fmt.Errorf("unknown session %s", sessionID)
	}
	if session.State != core.SessionStateStopped {
		return PurgeSessionOutcomeSkipped{Reason: l10n.Msg("session is %s", session.State.Words())}, nil
	}
	if session.Checkpoint == nil {
		return PurgeSessionOutcomeSkipped{Reason: l10n.Msg("session has no checkpoint")}, nil
	}
	recorded := *session.Checkpoint
	fileName, ok := core.HostPathFileName(recorded.ArchivePath)
	if !ok {
		return nil, fmt.Errorf("checkpoint archive %s has no file name", recorded.ArchivePath)
	}
	if _, referenced := recovery[fileName]; referenced {
		return PurgeSessionOutcomeSkipped{Reason: l10n.Msg("referenced by durable recovery state")}, nil
	}
	if info, err := os.Stat(recorded.ArchivePath); err != nil || !info.Mode().IsRegular() {
		return nil, fmt.Errorf("checkpoint archive %s is missing", recorded.ArchivePath)
	}
	// Compare the file that is on disk with the digest the checkpoint row
	// recorded before any rewrite. A mismatch, for a live purge or a dry run,
	// leaves that file and the row alone.
	if cancelled() {
		return PurgeSessionOutcomeAborted{}, nil
	}
	verified, err := checkpoint.VerifyArchiveStreamingUnless(recorded.ArchivePath, cancelled)
	if err != nil {
		if cancelled() {
			return PurgeSessionOutcomeAborted{}, nil
		}
		return nil, fmt.Errorf("verify checkpoint archive %s before purging untracked files: %w", recorded.ArchivePath, err)
	}
	archiveSHA256 := verified.ArchiveSha256
	if archiveSHA256 != recorded.Sha256 {
		return nil, fmt.Errorf("checkpoint archive %s sha256 is %s, not the recorded %s", recorded.ArchivePath, archiveSHA256, recorded.Sha256)
	}
	directory, ok := core.HostPathParent(recorded.ArchivePath)
	if !ok || directory == "" {
		return nil, errors.New("checkpoint archive has no directory")
	}
	var destination string
	if dryRun {
		destination = filepath.Join(directory, fmt.Sprintf("%s-purge-dry-run.hel.zip", sessionID))
	} else {
		destination, err = uniqueManagedArchivePath(sessionID, recorded.EventFrontier, directory)
		if err != nil {
			return nil, err
		}
	}
	prepared, err := checkpoint.PrepareUntrackedPurge(recorded.ArchivePath, destination, dryRun, cancelled)
	if err != nil {
		if cancelled() {
			return PurgeSessionOutcomeAborted{}, nil
		}
		return nil, err
	}
	switch prepared := prepared.(type) {
	case checkpoint.PreparedUntrackedPurgeCancelled:
		return PurgeSessionOutcomeAborted{}, nil
	case checkpoint.PreparedUntrackedPurgeFinished:
		report := prepared.Report
		switch report.Kind.(type) {
		case checkpoint.ArchiveUntrackedPurgeKindAlreadyNewFormat:
			return PurgeSessionOutcomeSkipped{Reason: l10n.Msg("archive is already origin-delta format")}, nil
		case checkpoint.ArchiveUntrackedPurgeKindAlreadyClean:
			return PurgeSessionOutcomeSkipped{Reason: alreadyEmptyReason(report.StashUntrackedNotes), Warnings: report.Warnings}, nil
		case checkpoint.ArchiveUntrackedPurgeKindDryRun:
			if !dryRun {
				return nil, errors.New("archive purge reported a dry run for a live purge")
			}
			return PurgeSessionOutcomeDryRunWouldPurge{
				BytesReclaimed:      report.BytesReclaimed,
				StashUntrackedNotes: report.StashUntrackedNotes,
				Warnings:            report.Warnings,
			}, nil
		case checkpoint.ArchiveUntrackedPurgeKindRewritten:
			return nil, errors.New("archive purge installed a file before the commit step")
		}
		panic(fmt.Sprintf("unknown archive purge kind %T", report.Kind))
	case checkpoint.PreparedUntrackedPurgeStaged:
		if dryRun {
			prepared.Staged.Discard()
			return nil, errors.New("archive purge staged a file during a dry run")
		}
		return commitStaged(sessionID, &recorded, prepared.Staged, cancelled)
	}
	panic(fmt.Sprintf("unknown prepared purge %T", prepared))
}

func outcomeWarnings(outcome PurgeSessionOutcome) []l10n.Message {
	switch outcome := outcome.(type) {
	case PurgeSessionOutcomePurged:
		return outcome.Warnings
	case PurgeSessionOutcomeDryRunWouldPurge:
		return outcome.Warnings
	case PurgeSessionOutcomeSkipped:
		return outcome.Warnings
	case PurgeSessionOutcomeAborted:
		return nil
	}
	panic(fmt.Sprintf("unclassified purge outcome %T", outcome))
}

func alreadyEmptyReason(notes []checkpoint.StashUntrackedNote) l10n.Message {
	reason := l10n.Msg("untracked payloads are already empty")
	if len(notes) > 0 {
		var listed strings.Builder
		for _, note := range notes {
			fmt.Fprintf(&listed, " %s %s (%s);", note.RepositoryID, note.Commit, note.Message)
		}
		reason = l10n.Msg("%s; stash entries still hold untracked files:%s", reason, listed.String())
	}
	return reason
}

func uniqueManagedArchivePath(sessionID string, frontier uint64, directory string) (string, error) {
	for attempt := 0; attempt < 8; attempt++ {
		archiveID, err := core.NewCommandID("archive")
		if err != nil {
			return "", err
		}
		path := filepath.Join(directory, fmt.Sprintf("%s-%d-%s.hel.zip", sessionID, frontier, archiveID))
		if _, err := os.Stat(path); err == nil {
			continue
		}
		name, ok := core.HostPathFileName(path)
		if !ok {
			return "", errors.New("allocated checkpoint archive has no file name")
		}
		if !isManagedCheckpointArchiveName(name) {
			return "", fmt.Errorf("purge allocated %s, which startup reconciliation would ignore", path)
		}
		return path, nil
	}
	return "", fmt.Errorf("could not allocate a unique checkpoint archive for %s", sessionID)
}

// Installs the staged archive and swaps the checkpoint row. Every return that
// has not installed the file discards it, as Rust drops the staged value.
func commitStaged(sessionID string, previous *core.CheckpointMetadata, staged *checkpoint.StagedUntrackedPurge, cancelled checkpoint.ArchivePurgeCancel) (PurgeSessionOutcome, error) {
	defer staged.Discard()
	// A test can stop here, before handoff admission, and close the upgrade
	// gate. The staged file is still temporary; returning drops it.
	pauseBeforePurgeCommit()
	if cancelled() {
		return PurgeSessionOutcomeAborted{}, nil
	}
	hold, err := core.UpgradeActivityUnlessDraining("purge untracked commit")
	if err != nil {
		slog.Debug("purge untracked commit deferred for daemon handoff",
			"session_id", sessionID,
			"error", alternateErrorText(err))
		return PurgeSessionOutcomeAborted{}, nil
	}
	defer hold.Release()
	if cancelled() {
		return PurgeSessionOutcomeAborted{}, nil
	}
	destination := staged.Destination()
	report, err := staged.Install()
	if err != nil {
		return nil, err
	}
	rewritten, ok := report.Kind.(checkpoint.ArchiveUntrackedPurgeKindRewritten)
	if !ok {
		return nil, discardUnreferenced(destination, errors.New("purged archive install did not report a rewritten archive"))
	}
	return commitReplacement(sessionID, previous, destination, rewritten.ArchiveSha256, report)
}

func commitReplacement(sessionID string, previous *core.CheckpointMetadata, destination string, archiveSHA256 string, report checkpoint.ArchiveUntrackedPurgeReport) (PurgeSessionOutcome, error) {
	replacement := core.CheckpointMetadata{
		ArchivePath:   destination,
		Sha256:        archiveSHA256,
		CreatedAt:     previous.CreatedAt,
		EventFrontier: previous.EventFrontier,
	}
	committed, err := store.ReplaceCheckpointArchiveIfCurrent(sessionID, previous.ArchivePath, previous.Sha256, &replacement)
	if err != nil {
		return nil, discardUnreferenced(destination, err)
	}
	if !committed {
		return nil, discardUnreferenced(destination,
			fmt.Errorf("checkpoint for %s changed while its untracked files were purged", sessionID))
	}
	warnings := report.Warnings
	if err := os.Remove(previous.ArchivePath); err != nil {
		warnings = append(warnings, l10n.Msg("purged archive committed, but old archive %s could not be deleted (%s); space will not be reclaimed until it is removed",
			previous.ArchivePath, core.IOErrorDisplay(err)))
	}
	return PurgeSessionOutcomePurged{
		BytesReclaimed:      report.BytesReclaimed,
		StashUntrackedNotes: report.StashUntrackedNotes,
		Warnings:            warnings,
	}, nil
}

func pauseBeforePurgeCommit() {
	if testing.Testing() || core.TestFixturesEnabled() {
		WaitIfArmed()
	}
}

func discardUnreferenced(path string, errorArg error) error {
	if removeErr := os.Remove(path); removeErr != nil {
		return fmt.Errorf("failed to remove unreferenced purged archive %s: %s: %w", path, core.IOErrorDisplay(removeErr), errorArg)
	}
	return errorArg
}

// ---- mod commit_pause ----------------------------------------------

type slot struct {
	entered bool
	release bool
}

type state struct {
	slot async.Mutex[slot]
	wake *sync.Cond
}

// slotLocker is the lock a purge pause's condition variable waits on: the
// pause's slot mutex.
type slotLocker struct{ guarded *async.Mutex[slot] }

func (l slotLocker) Lock()   { l.guarded.Lock() }
func (l slotLocker) Unlock() { l.guarded.Unlock() }

var pause async.Mutex[*state]

// Block the next purge commit until [`PurgeCommitPause::release`].
func Arm() PurgeCommitPause {
	armed := &state{}
	armed.wake = sync.NewCond(slotLocker{guarded: &armed.slot})
	current := pause.Lock()
	*current = armed
	pause.Unlock()
	return PurgeCommitPause{state: armed}
}

func WaitIfArmed() {
	current := pause.Lock()
	armed := *current
	pause.Unlock()
	if armed == nil {
		return
	}
	pending := armed.slot.Lock()
	defer armed.slot.Unlock()
	if pending.release {
		return
	}
	pending.entered = true
	armed.wake.Broadcast()
	for !pending.release {
		armed.wake.Wait()
	}
}

// Pauses the purge on the far side of archive rewrite, before the commit
// takes daemon-handoff admission.
type PurgeCommitPause struct {
	state *state
}

func (p *PurgeCommitPause) WaitUntilBlocked(timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	// A condition variable has no timed wait: a timer wakes this waiter, under
	// the lock so its wake-up cannot fall between the check and the wait.
	timer := time.AfterFunc(timeout, func() {
		p.state.slot.Lock()
		p.state.wake.Broadcast()
		p.state.slot.Unlock()
	})
	defer timer.Stop()
	pending := p.state.slot.Lock()
	defer p.state.slot.Unlock()
	for !pending.entered {
		if !time.Now().Before(deadline) {
			return false
		}
		p.state.wake.Wait()
	}
	return true
}

func (p *PurgeCommitPause) Release() {
	pending := p.state.slot.Lock()
	pending.release = true
	p.state.wake.Broadcast()
	p.state.slot.Unlock()
}
