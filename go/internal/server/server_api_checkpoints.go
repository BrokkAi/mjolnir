// Port of mj-server/src/server/api/checkpoints.rs.
//
// `POST /api/v1/checkpoints/purge-untracked`.
//
// The daemon rewrites each selected archive under that session's lifecycle
// admission. This handler only checks the request and waits for that work.

package server

import (
	"context"
	"net/http"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// PurgeUntrackedRequest removes legacy untracked payloads from one stopped
// session, or from every session the daemon holds. Rust:
// deny_unknown_fields.
type PurgeUntrackedRequest struct {
	SessionID *string `json:"session_id" serde:"default"`
	All       bool    `json:"all" serde:"default"`
	DryRun    bool    `json:"dry_run" serde:"default"`
}

// PurgeUntrackedStatus is how one session's archive was treated
// (snake_case).
type PurgeUntrackedStatus string

const (
	PurgeUntrackedStatusPurged  PurgeUntrackedStatus = "purged"
	PurgeUntrackedStatusDryRun  PurgeUntrackedStatus = "dry_run"
	PurgeUntrackedStatusSkipped PurgeUntrackedStatus = "skipped"
	// PurgeUntrackedStatusFailed: this session's archive could not be read.
	// A batch keeps going.
	PurgeUntrackedStatusFailed PurgeUntrackedStatus = "failed"
)

// PurgeUntrackedStashNote is a stash commit that still names untracked
// files. Purge leaves the bundle alone and reports the commit so those files
// are not a surprise on resume. Rust: deny_unknown_fields.
type PurgeUntrackedStashNote struct {
	RepositoryID string `json:"repository_id"`
	Commit       string `json:"commit"`
	Message      string `json:"message"`
}

// PurgeUntrackedSession is one session in a purge report. Rust:
// deny_unknown_fields.
type PurgeUntrackedSession struct {
	SessionID           string                    `json:"session_id"`
	Status              PurgeUntrackedStatus      `json:"status"`
	BytesReclaimed      uint64                    `json:"bytes_reclaimed"`
	Reason              *string                   `json:"reason" serde:"default"`
	StashUntrackedNotes []PurgeUntrackedStashNote `json:"stash_untracked_notes" serde:"default"`
	Warnings            []string                  `json:"warnings" serde:"default"`
	// ReasonWords is Reason in pieces, when the daemon made it in pieces:
	// purgeUntracked words it in the language of the request it answers.
	ReasonWords *l10n.Message `json:"-"`
	// WarningWords is Warnings as the daemon made them: purgeUntracked words
	// them in the language of a loopback request and counts them for any
	// other caller.
	WarningWords []l10n.Message `json:"-"`
}

// PurgeUntrackedResponse is the purge the daemon finished, including a dry
// run. Rust: deny_unknown_fields.
type PurgeUntrackedResponse struct {
	Sessions            []PurgeUntrackedSession `json:"sessions"`
	TotalBytesReclaimed uint64                  `json:"total_bytes_reclaimed"`
	DryRun              bool                    `json:"dry_run"`
}

// PurgeUntrackedFailure is why a purge did not produce a report. A failure
// the caller reads keeps its sentence in pieces, which ErrorResponse words in
// the request's language; an internal failure's detail is for a terminal
// (purgeUntracked).
//
//sumtype:decl
type PurgeUntrackedFailure interface{ isPurgeUntrackedFailure() }

type PurgeUntrackedFailureNotFound struct{ Words l10n.Message }
type PurgeUntrackedFailureConflict struct{ Words l10n.Message }
type PurgeUntrackedFailureUnavailable struct {
	Words   l10n.Message
	Handoff bool
}
type PurgeUntrackedFailureInternal struct{ Message string }

func (PurgeUntrackedFailureNotFound) isPurgeUntrackedFailure()    {}
func (PurgeUntrackedFailureConflict) isPurgeUntrackedFailure()    {}
func (PurgeUntrackedFailureUnavailable) isPurgeUntrackedFailure() {}
func (PurgeUntrackedFailureInternal) isPurgeUntrackedFailure()    {}

// ApiFailureFromPurgeUntracked is `From<PurgeUntrackedFailure> for ApiFailure`.
func ApiFailureFromPurgeUntracked(failure PurgeUntrackedFailure) *ApiFailure {
	switch failure := failure.(type) {
	case PurgeUntrackedFailureNotFound:
		return NewApiFailureMsg(http.StatusNotFound, failure.Words)
	case PurgeUntrackedFailureConflict:
		return NewApiFailureMsg(http.StatusConflict, failure.Words)
	case PurgeUntrackedFailureUnavailable:
		if failure.Handoff {
			return ApiFailureHandoff()
		}
		return NewApiFailureMsg(http.StatusServiceUnavailable, failure.Words)
	case PurgeUntrackedFailureInternal:
		return NewApiFailure(http.StatusInternalServerError, failure.Message)
	}
	return NewApiFailure(http.StatusInternalServerError, "unknown purge failure") //l10n:ignore internal invariant: a failure kind this daemon does not produce
}

// validatePurgeUntrackedRequest: `session_id` and `all` are alternatives. An
// empty id is not a session. The daemon's purge takes the selector as this
// check leaves it.
func validatePurgeUntrackedRequest(request *PurgeUntrackedRequest) error {
	switch {
	case request.SessionID != nil && !request.All && *request.SessionID != "":
		if err := core.ValidateSessionID(*request.SessionID); err != nil {
			return ApiFailureBadRequestf("%s", err)
		}
		return nil
	case request.SessionID == nil && request.All:
		return nil
	}
	return ApiFailureBadRequestf("name exactly one of session_id or all")
}

// purgeUntracked is `POST /api/v1/checkpoints/purge-untracked`. Extractors:
// Json<PurgeUntrackedRequest> (deny_unknown_fields).
func purgeUntracked(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	request, err := ExtractJSON[PurgeUntrackedRequest](r, true)
	if err != nil {
		return nil, err
	}
	if err := validatePurgeUntrackedRequest(&request); err != nil {
		return nil, err
	}
	if request.SessionID != nil {
		recordRequestSession(ctx, *request.SessionID)
	}
	if state.subagent == nil {
		return nil, ApiFailureUnavailablef("the controller is unavailable")
	}
	report, err := state.subagent.PurgeUntracked(ctx, request)
	if err != nil {
		return nil, ApiFailureFromError(ctx, err)
	}
	// An internal failure's detail (host paths, Git output) is for a
	// terminal, which authenticates over loopback; the daemon logged it, for
	// a batch row as for the whole purge.
	direct := loopbackAuthenticated(state, r.Header)
	if report.Failed {
		if _, internal := report.Err.(PurgeUntrackedFailureInternal); internal && !direct {
			return nil, ApiFailureUnavailablef("the controller could not purge untracked payloads")
		}
		return nil, ApiFailureFromPurgeUntracked(report.Err)
	}
	localizer := requestLocalizer(ctx)
	for index := range report.Value.Sessions {
		row := &report.Value.Sessions[index]
		// A warning's detail (host paths, Git and I/O errors) is for a
		// terminal as well; the daemon logged each one at WARN, so any other
		// caller reads how many there were.
		count := len(row.WarningWords)
		if count == 0 {
			count = len(row.Warnings)
		}
		switch {
		case count > 0 && !direct:
			row.Warnings = []string{localizer.Count(int64(count),
				"Purge reported %d warning. See daemon logs for details.",
				"Purge reported %d warnings. See daemon logs for details.", count)}
		case row.WarningWords != nil:
			row.Warnings = make([]string, len(row.WarningWords))
			for warningIndex, warning := range row.WarningWords {
				row.Warnings[warningIndex] = warning.In(localizer)
			}
		}
		switch {
		case row.Status == PurgeUntrackedStatusFailed && !direct:
			reason := localizer.T("the controller could not purge untracked payloads")
			row.Reason = &reason
		case row.ReasonWords != nil:
			reason := row.ReasonWords.In(localizer)
			row.Reason = &reason
		}
	}
	return JSONResponse(http.StatusOK, report.Value), nil
}
