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
	"sync"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// One session's purge, ready for a later command or HTTP surface to render.
type PurgeSessionOutcome interface{ isPurgeSessionOutcome() }

type PurgeSessionOutcomePurged struct {
	BytesReclaimed      uint64
	StashUntrackedNotes []checkpoint.StashUntrackedNote
	Warnings            []string
}

type PurgeSessionOutcomeDryRunWouldPurge struct {
	BytesReclaimed      uint64
	StashUntrackedNotes []checkpoint.StashUntrackedNote
	Warnings            []string
}

type PurgeSessionOutcomeSkipped struct {
	Reason string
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
	panic("unported: mj-controller/src/controller/checkpoint/purge.rs purge_session_untracked_archive")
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
	panic("unported: mj-controller/src/controller/checkpoint/purge.rs purge_sessions_untracked_archives")
}

func reclaimed(outcome PurgeSessionOutcome) uint64 {
	panic("unported: mj-controller/src/controller/checkpoint/purge.rs reclaimed")
}

func ensureAdmission(admission *core.SessionAdmission, sessionID string) error {
	panic("unported: mj-controller/src/controller/checkpoint/purge.rs ensure_admission")
}

func purgeLoaded(admission *core.SessionAdmission, sessionID string, dryRun bool, state *core.StateState, recovery map[string]struct{}, cancelled checkpoint.ArchivePurgeCancel) (PurgeSessionOutcome, error) {
	panic("unported: mj-controller/src/controller/checkpoint/purge.rs purge_loaded")
}

func alreadyEmptyReason(notes []checkpoint.StashUntrackedNote, warnings []string) string {
	panic("unported: mj-controller/src/controller/checkpoint/purge.rs already_empty_reason")
}

func uniqueManagedArchivePath(sessionID string, frontier uint64, directory string) (string, error) {
	panic("unported: mj-controller/src/controller/checkpoint/purge.rs unique_managed_archive_path")
}

func commitStaged(sessionID string, previous *core.CheckpointMetadata, staged checkpoint.StagedUntrackedPurge, cancelled checkpoint.ArchivePurgeCancel) (PurgeSessionOutcome, error) {
	panic("unported: mj-controller/src/controller/checkpoint/purge.rs commit_staged")
}

func commitReplacement(sessionID string, previous *core.CheckpointMetadata, destination string, archiveSHA256 string, report checkpoint.ArchiveUntrackedPurgeReport) (PurgeSessionOutcome, error) {
	panic("unported: mj-controller/src/controller/checkpoint/purge.rs commit_replacement")
}

func pauseBeforePurgeCommit() {
	panic("unported: mj-controller/src/controller/checkpoint/purge.rs pause_before_purge_commit")
}

func discardUnreferenced(path string, errorArg error) error {
	panic("unported: mj-controller/src/controller/checkpoint/purge.rs discard_unreferenced")
}

// ---- mod commit_pause ----------------------------------------------

type slot struct {
	entered bool
	release bool
}

type state struct {
	slot Mutex[slot]
	wake *sync.Cond
}

// unported value: Mutex::new(None)
var pause Mutex[*state]

// Block the next purge commit until [`PurgeCommitPause::release`].
func Arm() PurgeCommitPause {
	panic("unported: mj-controller/src/controller/checkpoint/purge.rs arm")
}

func WaitIfArmed() {
	panic("unported: mj-controller/src/controller/checkpoint/purge.rs wait_if_armed")
}

// Pauses the purge on the far side of archive rewrite, before the commit
// takes daemon-handoff admission.
type PurgeCommitPause struct {
	state *state
}

func (p *PurgeCommitPause) WaitUntilBlocked(timeout time.Duration) bool {
	panic("unported: mj-controller/src/controller/checkpoint/purge.rs PurgeCommitPause::wait_until_blocked")
}

func (p *PurgeCommitPause) Release() {
	panic("unported: mj-controller/src/controller/checkpoint/purge.rs PurgeCommitPause::release")
}
