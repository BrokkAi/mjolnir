// Port of mj-daemon/src/daemon/purge.rs.

// Purge legacy untracked checkpoint payloads.
//
// Each selected session takes its own lifecycle admission, and only for the
// rewrite of that one archive. The admission moves into the blocking task
// that rewrites the archive, so it is released when that task returns,
// panics, or is dropped. That admission is the recovery gate. It does not
// hold daemon-handoff admission. The blocking task's cancellation probe
// stops verification and rewriting when the client disconnects or the
// upgrade gate closes, and the commit step takes handoff admission only
// for the install, the checkpoint swap, and the removal of the old archive.
// A session another lifecycle operation already owns is skipped (`--all`)
// or refused (`--session`) without waiting. Reported bytes are the archive
// file's on-disk delta, or for a dry run the compressed size of the removed
// untracked ZIP entries.

package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync/atomic"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/server"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

var lifecycleBusy = l10n.Msg("lifecycle operation in progress")

var shuttingDown = l10n.Msg("daemon is shutting down")

// PurgeUntrackedError is a server.PurgeUntrackedFailure travelling as an
// error: Rust's `Result<_, PurgeUntrackedFailure>` has no other Go form.
// errors.As finds the failure; a handler that converts with
// server.ApiFailureFromError gets the same *ApiFailure as
// `From<PurgeUntrackedFailure> for ApiFailure`.
type PurgeUntrackedError struct {
	Failure server.PurgeUntrackedFailure
}

func (e *PurgeUntrackedError) Error() string {
	switch failure := e.Failure.(type) {
	case server.PurgeUntrackedFailureNotFound:
		return failure.Words.English()
	case server.PurgeUntrackedFailureConflict:
		return failure.Words.English()
	case server.PurgeUntrackedFailureUnavailable:
		return failure.Words.English()
	case server.PurgeUntrackedFailureInternal:
		return failure.Message
	}
	return "unknown purge failure"
}

// As lets errors.As reach the *ApiFailure the failure converts to.
func (e *PurgeUntrackedError) As(target any) bool {
	if failure, ok := target.(**server.ApiFailure); ok {
		*failure = server.ApiFailureFromPurgeUntracked(e.Failure)
		return true
	}
	return false
}

// purgeInternalMessage is the message of an internal purge failure, and false
// for every other error. An error that is not a PurgeUntrackedError is the
// internal failure ApiBackend.PurgeUntracked makes of it.
func purgeInternalMessage(err error) (string, bool) {
	var typed *PurgeUntrackedError
	if errors.As(err, &typed) {
		internal, ok := typed.Failure.(server.PurgeUntrackedFailureInternal)
		return internal.Message, ok
	}
	return alternateText(err), true
}

func purgeFailure(failure server.PurgeUntrackedFailure) error {
	return &PurgeUntrackedError{Failure: failure}
}

func (r *RuntimeState) purgeUntracked(ctx context.Context, request server.PurgeUntrackedRequest, cancel *atomic.Bool) (server.PurgeUntrackedResponse, error) {
	dryRun := request.DryRun
	single := !request.All
	ids, err := purgeSessionIDs(ctx, &request)
	if err != nil {
		return server.PurgeUntrackedResponse{}, err
	}
	sessions := make([]server.PurgeUntrackedSession, 0, len(ids))
	for index, sessionID := range ids {
		if cancel.Load() {
			return cancelledReport(sessions, dryRun)
		}
		// Observe a handoff without taking admission. A hold here would
		// cover the rewrite and stop the daemon from closing the gate.
		if core.UpgradeIsDraining() {
			slog.Debug("purge untracked deferred for daemon handoff")
			return handoffReport(sessions, ids[index:], dryRun)
		}
		if _, busy := r.sessionLifecycleBusy(sessionID); busy {
			row, err := busyRow(single, sessionID)
			if err != nil {
				return server.PurgeUntrackedResponse{}, err
			}
			sessions = append(sessions, row)
			continue
		}
		admission, refusal := r.sessionGate().TryEnterForeground(sessionID, "purge untracked", core.LifecycleOriginPerson)
		if refusal != nil {
			if refusal.Cause == core.RefusalCauseClosed || refusal.Cause == core.RefusalCauseDaemonDraining {
				slog.Debug("purge untracked stopped because the daemon is shutting down",
					"session_id", sessionID, "holders", refusal.Holders)
				return handoffReport(sessions, ids[index:], dryRun)
			}
			slog.Debug("purge untracked admission refused", "session_id", sessionID, "holders", refusal.Holders)
			row, err := busyRow(single, sessionID)
			if err != nil {
				return server.PurgeUntrackedResponse{}, err
			}
			sessions = append(sessions, row)
			continue
		}
		type purged struct {
			outcome controller.PurgeSessionOutcome
			err     error
		}
		// The admission moves into the blocking task, so it is released when
		// the task returns, panics, or is dropped.
		joined, joinErr := core.SpawnBlocking(func() purged {
			defer admission.Release()
			admitted := admission.Admission()
			defer admitted.Release()
			stopped := checkpoint.ArchivePurgeCancel(func() bool {
				return cancel.Load() || !core.UpgradeGate().IsOpen()
			})
			outcome, err := controller.PurgeSessionUntrackedArchive(&admitted, sessionID, dryRun, stopped)
			return purged{outcome: outcome, err: err}
		}).Join(ctx)
		if joinErr != nil {
			return server.PurgeUntrackedResponse{}, purgeFailure(server.PurgeUntrackedFailureInternal{
				Message: fmt.Sprintf("purge untracked task failed: %v", joinErr),
			})
		}
		if joined.err != nil {
			reason := errorChainText(joined.err)
			if single {
				return server.PurgeUntrackedResponse{}, purgeFailure(server.PurgeUntrackedFailureInternal{Message: reason})
			}
			// Batch failures become report rows; the spawned purge task logs single failures.
			slog.Warn("purge untracked failed", "session_id", sessionID, "error", reason)
			sessions = append(sessions, failed(sessionID, reason))
			continue
		}
		if _, aborted := joined.outcome.(controller.PurgeSessionOutcomeAborted); aborted {
			if cancel.Load() {
				return cancelledReport(sessions, dryRun)
			}
			return handoffReport(sessions, ids[index:], dryRun)
		}
		sessions = append(sessions, sessionRow(sessionID, joined.outcome))
	}
	return purgeReport(sessions, dryRun), nil
}

// purgeSessionIDs is every session, or the one the request names. The
// handler has checked the selector (server.validatePurgeUntrackedRequest).
func purgeSessionIDs(ctx context.Context, request *server.PurgeUntrackedRequest) ([]string, error) {
	if !request.All && (request.SessionID == nil || *request.SessionID == "") {
		return nil, purgeFailure(server.PurgeUntrackedFailureInternal{Message: "purge request missing session_id"})
	}
	type loaded struct {
		state core.StateState
		err   error
	}
	state, joinErr := core.SpawnBlocking(func() loaded {
		state, err := store.LoadState()
		return loaded{state: state, err: err}
	}).Join(ctx)
	if joinErr != nil {
		return nil, purgeFailure(server.PurgeUntrackedFailureInternal{Message: fmt.Sprintf("purge untracked task failed: %v", joinErr)})
	}
	if state.err != nil {
		return nil, purgeFailure(server.PurgeUntrackedFailureInternal{Message: errorChainText(state.err)})
	}
	if !request.All {
		selected := *request.SessionID
		if !state.state.Sessions.ContainsKey(selected) {
			return nil, purgeFailure(server.PurgeUntrackedFailureNotFound{Words: l10n.Msg("unknown session %s", selected)})
		}
		return []string{selected}, nil
	}
	ids := []string{}
	for id := range state.state.Sessions.Keys() {
		ids = append(ids, id)
	}
	return ids, nil
}

func busyRow(single bool, sessionID string) (server.PurgeUntrackedSession, error) {
	if single {
		return server.PurgeUntrackedSession{}, purgeFailure(server.PurgeUntrackedFailureConflict{
			Words: l10n.Msg("lifecycle operation in progress for session %s", sessionID),
		})
	}
	return skipped(sessionID, lifecycleBusy), nil
}

func cancelledReport(sessions []server.PurgeUntrackedSession, dryRun bool) (server.PurgeUntrackedResponse, error) {
	if len(sessions) == 0 {
		return server.PurgeUntrackedResponse{}, purgeFailure(server.PurgeUntrackedFailureUnavailable{Words: l10n.Msg("purge untracked was cancelled")})
	}
	return purgeReport(append([]server.PurgeUntrackedSession(nil), sessions...), dryRun), nil
}

func handoffReport(sessions []server.PurgeUntrackedSession, remaining []string, dryRun bool) (server.PurgeUntrackedResponse, error) {
	if len(sessions) == 0 {
		return server.PurgeUntrackedResponse{}, purgeFailure(server.PurgeUntrackedFailureUnavailable{
			Words:   l10n.Msg("the Mjolnir daemon is being replaced by an upgrade; ask again"),
			Handoff: true,
		})
	}
	sessions = append([]server.PurgeUntrackedSession(nil), sessions...)
	for _, sessionID := range remaining {
		sessions = append(sessions, skipped(sessionID, shuttingDown))
	}
	return purgeReport(sessions, dryRun), nil
}

func purgeReport(sessions []server.PurgeUntrackedSession, dryRun bool) server.PurgeUntrackedResponse {
	var total uint64
	for _, session := range sessions {
		total += session.BytesReclaimed
	}
	return server.PurgeUntrackedResponse{Sessions: sessions, TotalBytesReclaimed: total, DryRun: dryRun}
}

func skipped(sessionID string, reason l10n.Message, warnings ...l10n.Message) server.PurgeUntrackedSession {
	english := reason.English()
	return withWarnings(server.PurgeUntrackedSession{
		SessionID:           sessionID,
		Status:              server.PurgeUntrackedStatusSkipped,
		BytesReclaimed:      0,
		Reason:              &english,
		ReasonWords:         &reason,
		StashUntrackedNotes: []server.PurgeUntrackedStashNote{},
	}, warnings)
}

func failed(sessionID string, reason string) server.PurgeUntrackedSession {
	return server.PurgeUntrackedSession{
		SessionID:           sessionID,
		Status:              server.PurgeUntrackedStatusFailed,
		BytesReclaimed:      0,
		Reason:              &reason,
		StashUntrackedNotes: []server.PurgeUntrackedStashNote{},
		Warnings:            []string{},
	}
}

func sessionRow(sessionID string, outcome controller.PurgeSessionOutcome) server.PurgeUntrackedSession {
	switch outcome := outcome.(type) {
	case controller.PurgeSessionOutcomePurged:
		return withWarnings(server.PurgeUntrackedSession{
			SessionID:           sessionID,
			Status:              server.PurgeUntrackedStatusPurged,
			BytesReclaimed:      outcome.BytesReclaimed,
			Reason:              nil,
			StashUntrackedNotes: wireNotes(outcome.StashUntrackedNotes),
		}, outcome.Warnings)
	case controller.PurgeSessionOutcomeDryRunWouldPurge:
		return withWarnings(server.PurgeUntrackedSession{
			SessionID:           sessionID,
			Status:              server.PurgeUntrackedStatusDryRun,
			BytesReclaimed:      outcome.BytesReclaimed,
			Reason:              nil,
			StashUntrackedNotes: wireNotes(outcome.StashUntrackedNotes),
		}, outcome.Warnings)
	case controller.PurgeSessionOutcomeSkipped:
		return skipped(sessionID, outcome.Reason, outcome.Warnings...)
	case controller.PurgeSessionOutcomeAborted:
		// The loop returns a handoff or cancel report before rendering a row.
		return skipped(sessionID, shuttingDown)
	}
	panic(fmt.Sprintf("unknown purge outcome %T", outcome))
}

// withWarnings sets a row's warnings and their English text together. The
// English list serializes as `[]` when empty.
func withWarnings(row server.PurgeUntrackedSession, warnings []l10n.Message) server.PurgeUntrackedSession {
	row.WarningWords = warnings
	row.Warnings = make([]string, len(warnings))
	for index, warning := range warnings {
		row.Warnings[index] = warning.English()
	}
	return row
}

func wireNotes(notes []checkpoint.StashUntrackedNote) []server.PurgeUntrackedStashNote {
	wire := make([]server.PurgeUntrackedStashNote, 0, len(notes))
	for _, note := range notes {
		wire = append(wire, server.PurgeUntrackedStashNote{
			RepositoryID: note.RepositoryID,
			Commit:       note.Commit,
			Message:      note.Message,
		})
	}
	return wire
}
