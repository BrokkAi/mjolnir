// Port of mj-store/src/database/mailbox.rs (MailboxSubmissionState,
// ActorSubmissionSnapshot and actor_submission_check).

package store

import (
	"database/sql"
	"errors"
	"fmt"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// MailboxSubmissionState is one outbox row's durable status as the session
// actor's submission check reads it.
//
//sumtype:decl
type MailboxSubmissionState interface {
	isMailboxSubmissionState()
}

type MailboxSubmissionStatePending struct{}

type MailboxSubmissionStateAccepted struct{ Value uint64 }

type MailboxSubmissionStateDiscarded struct{}

type MailboxSubmissionStateFailed struct{ Value string }

type MailboxSubmissionStateUncertain struct{ Value string }

func (MailboxSubmissionStatePending) isMailboxSubmissionState()   {}
func (MailboxSubmissionStateAccepted) isMailboxSubmissionState()  {}
func (MailboxSubmissionStateDiscarded) isMailboxSubmissionState() {}
func (MailboxSubmissionStateFailed) isMailboxSubmissionState()    {}
func (MailboxSubmissionStateUncertain) isMailboxSubmissionState() {}

// ActorSubmissionSnapshot is what the session actor decides a submission on,
// read in one transaction. State is nil when the session has none; Mailbox is
// nil when no mailbox event key was asked about.
type ActorSubmissionSnapshot struct {
	State            *core.SessionState
	CloseKind        *core.CloseKind
	Archived         bool
	IsSubagent       bool
	ResumeWithParent bool
	Mailbox          MailboxSubmissionState
}

// ActorSubmissionCheck reads the session's lifecycle facts, and the status of
// one mailbox event when mailboxEventKey is given, from one snapshot.
func ActorSubmissionCheck(sessionID string, mailboxEventKey *string) (ActorSubmissionSnapshot, error) {
	reader, err := openReader(DatabasePath())
	if err != nil {
		return ActorSubmissionSnapshot{}, err
	}
	defer reader.Close()
	tx, err := reader.Begin()
	if err != nil {
		return ActorSubmissionSnapshot{}, err
	}
	defer tx.Rollback()

	var snapshot ActorSubmissionSnapshot
	var state string
	var closeKind *string
	err = tx.QueryRow("SELECT state, close_kind, archived FROM sessions WHERE session_id=?1", sessionID).
		Scan(&state, &closeKind, &snapshot.Archived)
	switch {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return ActorSubmissionSnapshot{}, err
	default:
		parsed, ok := core.SessionStateFromStored(state)
		if !ok {
			return ActorSubmissionSnapshot{}, errors.New("invalid session state")
		}
		snapshot.State = &parsed
		if closeKind != nil {
			kind, ok := core.CloseKindFromStored(*closeKind)
			if !ok {
				return ActorSubmissionSnapshot{}, errors.New("invalid close kind")
			}
			snapshot.CloseKind = &kind
		}
	}

	var resume bool
	err = tx.QueryRow("SELECT COALESCE(json_extract(record_json, '$.resume_with_parent'), 0) FROM subagent_sessions WHERE child_session_id=?1", sessionID).
		Scan(&resume)
	switch {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return ActorSubmissionSnapshot{}, err
	default:
		snapshot.IsSubagent = true
		snapshot.ResumeWithParent = resume
	}

	if mailboxEventKey != nil {
		key := *mailboxEventKey
		var accepted bool
		var ordinal *uint64
		var failure, uncertainty *string
		err := tx.QueryRow(`SELECT o.accepted_at IS NOT NULL, o.accepted_ordinal, COALESCE(o.failure, s.discarded_reason), a.uncertain_reason
         FROM mailbox_outbox o LEFT JOIN mailbox_delivery_state s ON s.session_id=o.target_session_id AND s.event_key=o.event_key
         LEFT JOIN mailbox_delivery_attempts a ON a.event_key=o.event_key
         WHERE o.event_key=?1 AND o.target_session_id=?2`, key, sessionID).Scan(&accepted, &ordinal, &failure, &uncertainty)
		if err != nil {
			return ActorSubmissionSnapshot{}, fmt.Errorf("read mailbox delivery %s for session %s: %w", key, sessionID, err)
		}
		switch {
		case failure != nil && *failure == MailboxClearedReason:
			snapshot.Mailbox = MailboxSubmissionStateDiscarded{}
		case failure != nil:
			snapshot.Mailbox = MailboxSubmissionStateFailed{Value: *failure}
		case uncertainty != nil:
			snapshot.Mailbox = MailboxSubmissionStateUncertain{Value: *uncertainty}
		case accepted:
			if ordinal == nil {
				return ActorSubmissionSnapshot{}, errors.New("accepted mailbox event has no relay ordinal")
			}
			snapshot.Mailbox = MailboxSubmissionStateAccepted{Value: *ordinal}
		default:
			snapshot.Mailbox = MailboxSubmissionStatePending{}
		}
	}
	return snapshot, nil
}
