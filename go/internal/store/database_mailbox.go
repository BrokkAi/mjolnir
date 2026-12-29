// Port of mj-store/src/database/mailbox.rs.

// Durable mailbox event outbox. Delivery is owned by the controller service.

package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// MailboxSubmissionState is a mailbox event's delivery status as an actor's
// submission check reports it.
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

// CommandSubmissionState describes durable evidence of a command's acceptance.
//
//sumtype:decl
type CommandSubmissionState interface{ isCommandSubmissionState() }

type CommandSubmissionStateUnverifiable struct{}

type CommandSubmissionStateConflict struct{}

type CommandSubmissionStatePending struct{}
type CommandSubmissionStateAccepted struct{ Value uint64 }
type CommandSubmissionStateDeliveredWithoutOrdinal struct{}

func (CommandSubmissionStateUnverifiable) isCommandSubmissionState()            {}
func (CommandSubmissionStateConflict) isCommandSubmissionState()                {}
func (CommandSubmissionStatePending) isCommandSubmissionState()                 {}
func (CommandSubmissionStateAccepted) isCommandSubmissionState()                {}
func (CommandSubmissionStateDeliveredWithoutOrdinal) isCommandSubmissionState() {}

const UnverifiableLegacyCommandMessage = "command ID was already recorded without verifiable payload; refusing to send it twice"

const CommandIDConflictMessage = "command ID was already used for a different command"

const DeliveredWithoutOrdinalMessage = "input was delivered but its acceptance ordinal is unavailable; refusing to send it twice"

// ActorSubmissionSnapshot is what one read transaction saw of a session and,
// optionally, one of its mailbox events.
type ActorSubmissionSnapshot struct {
	State            *core.SessionState
	CloseKind        *core.CloseKind
	Archived         bool
	IsSubagent       bool
	ResumeWithParent bool
	AutoSuspended    bool
	Mailbox          MailboxSubmissionState
	Command          CommandSubmissionState
}

// ActorSubmissionCheck reads the session and the optional mailbox event in
// one transaction.
func ActorSubmissionCheck(sessionID string, mailboxEventKey *string) (ActorSubmissionSnapshot, error) {
	return ActorSubmissionCheckForCommand(sessionID, mailboxEventKey, "", nil)
}

// ActorSubmissionCheckForCommand reads lifecycle and durable acceptance in one snapshot.
func ActorSubmissionCheckForCommand(sessionID string, mailboxEventKey *string, commandID string, command core.RelayCommand) (ActorSubmissionSnapshot, error) {
	var snapshot ActorSubmissionSnapshot
	connection, err := openReader(DatabasePath())
	if err != nil {
		return snapshot, err
	}
	defer connection.Close()
	tx, err := connection.Begin()
	if err != nil {
		return snapshot, err
	}
	defer tx.Rollback()
	var storedState string
	var storedKind *string
	found, err := valuesOptional(tx.QueryRow("SELECT state, close_kind, archived FROM sessions WHERE session_id=?1", sessionID).
		Scan(&storedState, &storedKind, &snapshot.Archived))
	if err != nil {
		return snapshot, err
	}
	if found {
		state, ok := core.SessionStateFromStored(storedState)
		if !ok {
			return snapshot, errors.New("invalid session state")
		}
		snapshot.State = &state
		if storedKind != nil {
			kind, ok := core.CloseKindFromStored(*storedKind)
			if !ok {
				return snapshot, errors.New("invalid close kind")
			}
			snapshot.CloseKind = &kind
		}
	}
	var resume bool
	isSubagent, err := valuesOptional(tx.QueryRow("SELECT COALESCE(json_extract(record_json, '$.resume_with_parent'), 0), COALESCE(json_extract(record_json, '$.auto_suspended'), 0) FROM subagent_sessions WHERE child_session_id=?1", sessionID).Scan(&resume, &snapshot.AutoSuspended))
	if err != nil {
		return snapshot, err
	}
	if mailboxEventKey != nil {
		key := *mailboxEventKey
		row, err := mailboxDeliveryRowWith(tx, sessionID, key)
		if err != nil {
			return snapshot, err
		}
		if row == nil {
			return snapshot, fmt.Errorf("read mailbox delivery %s for session %s: %w", key,
				sessionID, sql.ErrNoRows)
		}
		switch {
		case row.failure != nil && *row.failure == MailboxClearedReason:
			snapshot.Mailbox = MailboxSubmissionStateDiscarded{}
		case row.failure != nil:
			snapshot.Mailbox = MailboxSubmissionStateFailed{Value: *row.failure}
		case row.uncertainty != nil:
			snapshot.Mailbox = MailboxSubmissionStateUncertain{Value: *row.uncertainty}
		case row.accepted:
			if row.ordinal == nil {
				return snapshot, errors.New("accepted mailbox event has no relay ordinal")
			}
			snapshot.Mailbox = MailboxSubmissionStateAccepted{Value: *row.ordinal}
		default:
			snapshot.Mailbox = MailboxSubmissionStatePending{}
		}
	}
	snapshot.Command, err = loadCommandAcceptanceStateWith(tx, sessionID, commandID, command)
	if err != nil {
		return snapshot, err
	}
	snapshot.IsSubagent = isSubagent
	snapshot.ResumeWithParent = isSubagent && resume
	return snapshot, nil
}

// SessionHasUndeliveredMailboxEvents is whether an event still needs
// delivery or its acceptance is uncertain.
func SessionHasUndeliveredMailboxEvents(sessionID string) (bool, error) {
	connection, err := openReader(DatabasePath())
	if err != nil {
		return false, err
	}
	defer connection.Close()
	return sessionHasUndeliveredMailboxEventsWith(connection, sessionID)
}

func sessionHasUndeliveredMailboxEventsWith(conn Queryer, sessionID string) (bool, error) {
	var undelivered bool
	err := conn.QueryRow("SELECT EXISTS(SELECT 1 FROM mailbox_outbox o WHERE o.target_session_id = ?1 AND o.failure IS NULL AND (o.accepted_at IS NULL OR EXISTS (SELECT 1 FROM mailbox_delivery_attempts a WHERE a.event_key = o.event_key AND a.uncertain_reason IS NOT NULL)))",
		sessionID).Scan(&undelivered)
	return undelivered, err
}

// SessionHasUndeliveredWakingMail reports whether a message that calls for a
// turn still waits for the session. Such a session has not finished and is not
// parked. It ignores the unpark flag, because older daemons queued such
// messages without it: a session parked over one would not start for it.
func SessionHasUndeliveredWakingMail(sessionID string) (bool, error) {
	connection, err := openReader(DatabasePath())
	if err != nil {
		return false, err
	}
	defer connection.Close()
	return sessionHasUndeliveredWakingMailWith(connection, sessionID)
}

func sessionHasUndeliveredWakingMailWith(conn Queryer, sessionID string) (bool, error) {
	var waiting bool
	err := conn.QueryRow("SELECT EXISTS(SELECT 1 FROM mailbox_outbox WHERE target_session_id=?1 AND accepted_at IS NULL AND wake=1)", sessionID).Scan(&waiting)
	return waiting, err
}

// SessionHasTurnToCome reports whether a turn is running or will start
// without anyone doing more: a message that calls for a turn has yet to reach
// one, or a prompt is queued. One statement reads every place such input can
// be, because it moves between them: the outbox, the worker's mailbox (its
// acceptance may not be projected yet), the worker's queue, the running turn.
func SessionHasTurnToCome(sessionID string) (bool, error) {
	connection, err := openReader(DatabasePath())
	if err != nil {
		return false, err
	}
	defer connection.Close()
	var coming bool
	// A pinned report was handed over, even where no carrier is recorded: a
	// session adopted from its worker has only the pin.
	err = connection.QueryRow(`SELECT EXISTS(SELECT 1 FROM materialized_sessions WHERE session_id=?1 AND active_turn_json IS NOT NULL)
         OR EXISTS(SELECT 1 FROM materialized_queued_prompts WHERE session_id=?1)
         OR EXISTS(SELECT 1 FROM mailbox_outbox o
             LEFT JOIN mailbox_delivery_state d ON d.session_id=o.target_session_id AND d.event_key=o.event_key
             WHERE o.target_session_id=?1 AND o.wake=1 AND o.failure IS NULL AND CASE
                 WHEN o.accepted_at IS NULL THEN 1
                 WHEN d.event_key IS NULL THEN o.accepted_ordinal >
                     COALESCE((SELECT applied_event_ordinal FROM materialized_sessions WHERE session_id=?1), 0)
                 ELSE d.carrier_command_id IS NULL AND d.explicitly_acknowledged=0
                     AND d.discarded_reason IS NULL AND d.pin_id IS NULL
             END)`, sessionID).Scan(&coming)
	return coming, err
}

const MailboxClearedReason = core.ClearedReason

// MailboxDeliveryState is one outbox row's durable delivery status.
//
//sumtype:decl
type MailboxDeliveryState interface {
	isMailboxDeliveryState()
}

type MailboxDeliveryStatePending struct{}

type MailboxDeliveryStateAccepted struct{ Value uint64 }

type MailboxDeliveryStateDiscarded struct{}

type MailboxDeliveryStateFailed struct{ Value string }

func (MailboxDeliveryStatePending) isMailboxDeliveryState()   {}
func (MailboxDeliveryStateAccepted) isMailboxDeliveryState()  {}
func (MailboxDeliveryStateDiscarded) isMailboxDeliveryState() {}
func (MailboxDeliveryStateFailed) isMailboxDeliveryState()    {}

// MailboxDeliveryStateOf reads a delivery's status. Durable status is
// authoritative even for delivery batches fetched earlier (Rust's
// mailbox_delivery_state, named apart from the type).
func MailboxDeliveryStateOf(sessionID, eventKey string) (MailboxDeliveryState, error) {
	connection, err := openReader(DatabasePath())
	if err != nil {
		return nil, err
	}
	defer connection.Close()
	return mailboxDeliveryStateWith(connection, sessionID, eventKey)
}

func mailboxDeliveryStateWith(conn Queryer, sessionID, eventKey string) (MailboxDeliveryState, error) {
	state, _, err := mailboxDeliveryStateAndUncertaintyWith(conn, sessionID, eventKey)
	return state, err
}

// MailboxDeliveryStateAndUncertainty is MailboxDeliveryStateOf with the
// reason the delivery's acceptance is uncertain, if it is.
func MailboxDeliveryStateAndUncertainty(sessionID, eventKey string) (MailboxDeliveryState, *string, error) {
	connection, err := openReader(DatabasePath())
	if err != nil {
		return nil, nil, err
	}
	defer connection.Close()
	return mailboxDeliveryStateAndUncertaintyWith(connection, sessionID, eventKey)
}

// mailboxDeliveryRow is MailboxDeliveryRow: accepted, accepted ordinal,
// failure (or discarded reason) and uncertain reason.
type mailboxDeliveryRow struct {
	accepted    bool
	ordinal     *uint64
	failure     *string
	uncertainty *string
}

// mailboxDeliveryRowColumns selects a mailboxDeliveryRow's columns, in its
// order, from outbox row o.
const mailboxDeliveryRowColumns = `o.accepted_at IS NOT NULL, o.accepted_ordinal, COALESCE(o.failure, s.discarded_reason), a.uncertain_reason
         FROM mailbox_outbox o LEFT JOIN mailbox_delivery_state s ON s.session_id=o.target_session_id AND s.event_key=o.event_key
         LEFT JOIN mailbox_delivery_attempts a ON a.event_key=o.event_key`

func mailboxDeliveryRowWith(conn Queryer, sessionID, eventKey string) (*mailboxDeliveryRow, error) {
	var row mailboxDeliveryRow
	found, err := valuesOptional(conn.QueryRow(`SELECT `+mailboxDeliveryRowColumns+`
         WHERE o.event_key=?1 AND o.target_session_id=?2`, eventKey, sessionID).Scan(&row.accepted, &row.ordinal, &row.failure, &row.uncertainty))
	if err != nil {
		return nil, fmt.Errorf("read mailbox delivery %s for session %s: %w", eventKey, sessionID, err)
	}
	if !found {
		return nil, nil
	}
	return &row, nil
}

// mailboxAcceptedKeysWith is the keys among keys whose delivery to sessionID
// was accepted with no uncertainty, as mailboxDeliveryStateAndUncertaintyWith
// reads each one, in one query for all of them. A key with no row for
// sessionID was not accepted by it.
func mailboxAcceptedKeysWith(conn Queryer, sessionID string, keys []string) (map[string]struct{}, error) {
	accepted := map[string]struct{}{}
	if len(keys) == 0 {
		return accepted, nil
	}
	encoded, err := databaseMarshalJSON(keys)
	if err != nil {
		return nil, err
	}
	type keyedRow struct {
		key string
		row mailboxDeliveryRow
	}
	// Unary + keeps SQLite from scanning the whole target for a few unique keys.
	rows, err := valuesQueryMap(conn, `SELECT o.event_key, `+mailboxDeliveryRowColumns+`
         WHERE +o.target_session_id=?1 AND o.event_key IN (SELECT value FROM json_each(?2))`,
		[]any{sessionID, string(encoded)}, func(rows *sql.Rows) (keyedRow, error) {
			var keyed keyedRow
			err := rows.Scan(&keyed.key, &keyed.row.accepted, &keyed.row.ordinal, &keyed.row.failure, &keyed.row.uncertainty)
			return keyed, err
		})
	if err != nil {
		return nil, fmt.Errorf("read mailbox deliveries for session %s: %w", sessionID, err)
	}
	for _, keyed := range rows {
		state, uncertainty, err := keyed.row.state()
		if err != nil {
			return nil, fmt.Errorf("read mailbox delivery %s for session %s: %w", keyed.key, sessionID, err)
		}
		if _, ok := state.(MailboxDeliveryStateAccepted); ok && uncertainty == nil {
			accepted[keyed.key] = struct{}{}
		}
	}
	return accepted, nil
}

func mailboxDeliveryStateAndUncertaintyWith(conn Queryer, sessionID, eventKey string) (MailboxDeliveryState, *string, error) {
	row, err := mailboxDeliveryRowWith(conn, sessionID, eventKey)
	if err != nil {
		return nil, nil, err
	}
	if row == nil {
		_, state, _, err := recipientDispositionWith(conn, sessionID)
		if err != nil {
			return nil, nil, err
		}
		if state == nil || *state == core.SessionStateDestroyedWithDataLoss {
			reason := core.DestroyedDeliveryUncertainty
			return MailboxDeliveryStatePending{}, &reason, nil
		}
		return nil, nil, fmt.Errorf("read mailbox delivery %s for session %s: %w", eventKey, sessionID, sql.ErrNoRows)
	}
	return row.state()
}

// state is the row's delivery status and the reason its acceptance is
// uncertain, if it is.
func (row *mailboxDeliveryRow) state() (MailboxDeliveryState, *string, error) {
	accepted, ordinal, failure, uncertainty := row.accepted, row.ordinal, row.failure, row.uncertainty
	uncertainty = core.SettledUncertainty(accepted, uncertainty)
	switch {
	case failure != nil && *failure == MailboxClearedReason:
		return MailboxDeliveryStateDiscarded{}, uncertainty, nil
	case failure != nil:
		return MailboxDeliveryStateFailed{Value: *failure}, uncertainty, nil
	case uncertainty != nil:
		return MailboxDeliveryStatePending{}, uncertainty, nil
	case accepted:
		if ordinal == nil {
			return nil, nil, errors.New("accepted mailbox event has no relay ordinal")
		}
		return MailboxDeliveryStateAccepted{Value: *ordinal}, uncertainty, nil
	}
	return MailboxDeliveryStatePending{}, uncertainty, nil
}

// clearMailboxWith records a /clear receipt. The receipt survives projection
// rebuilds. Cleanup and its completion frontier commit together, so
// historical replay cannot discard newer mail or GitHub subscriptions.
func clearMailboxWith(conn Queryer, sessionID string, ordinal uint64) error {
	var frontier *uint64
	err := conn.QueryRow("SELECT through_ordinal FROM mailbox_reset_frontiers WHERE session_id=?1", sessionID).Scan(&frontier)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if !core.AdvanceClearFrontier(frontier, ordinal) {
		return nil
	}
	if _, err := conn.Exec(`INSERT INTO mailbox_reset_frontiers(session_id, through_ordinal) VALUES (?1, ?2)
         ON CONFLICT(session_id) DO UPDATE SET through_ordinal=excluded.through_ordinal`, sessionID, int64(ordinal)); err != nil {
		return err
	}
	if err := clearGithubSubscriptionsWith(conn, sessionID, ordinal); err != nil {
		return err
	}
	type projectionRow struct {
		key                   string
		carrier, acknowledged bool
	}
	projection, err := valuesQueryMap(conn, "SELECT event_key, carrier_command_id IS NOT NULL, explicitly_acknowledged FROM mailbox_delivery_state WHERE session_id=?1 AND discarded_reason IS NULL",
		[]any{sessionID}, func(rows *sql.Rows) (projectionRow, error) {
			var row projectionRow
			err := rows.Scan(&row.key, &row.carrier, &row.acknowledged)
			return row, err
		})
	if err != nil {
		return err
	}
	discardKeys := []string{}
	for _, row := range projection {
		if core.ClearDiscards(row.carrier, row.acknowledged) {
			discardKeys = append(discardKeys, row.key)
		}
	}
	if len(discardKeys) != 0 {
		encoded, err := databaseMarshalJSON(discardKeys)
		if err != nil {
			return err
		}
		if _, err := conn.Exec("UPDATE mailbox_delivery_state SET discarded_reason=?2 WHERE session_id=?1 AND event_key IN (SELECT value FROM json_each(?3))",
			sessionID, MailboxClearedReason, string(encoded)); err != nil {
			return err
		}
	}
	type candidate struct {
		key                    string
		row                    core.OutboxRow
		carrierPresent         bool
		explicitlyAcknowledged bool
	}
	candidates, err := valuesQueryMap(conn, "SELECT o.event_key, o.accepted_at IS NOT NULL, o.failure, o.accepted_command_id, o.accepted_ordinal, a.attempt_id, a.command_id, a.uncertain_reason, d.carrier_command_id IS NOT NULL, COALESCE(d.explicitly_acknowledged,0) FROM mailbox_outbox o LEFT JOIN mailbox_delivery_attempts a ON a.event_key=o.event_key LEFT JOIN mailbox_delivery_state d ON d.session_id=o.target_session_id AND d.event_key=o.event_key WHERE o.target_session_id=?1 AND o.accepted_at IS NULL UNION ALL SELECT o.event_key, 1, o.failure, o.accepted_command_id, o.accepted_ordinal, a.attempt_id, a.command_id, a.uncertain_reason, d.carrier_command_id IS NOT NULL, COALESCE(d.explicitly_acknowledged,0) FROM mailbox_delivery_attempts a JOIN mailbox_outbox o ON o.event_key=a.event_key LEFT JOIN mailbox_delivery_state d ON d.session_id=o.target_session_id AND d.event_key=o.event_key WHERE o.target_session_id=?1 AND a.uncertain_reason IS NOT NULL AND o.accepted_at IS NOT NULL",
		[]any{sessionID}, func(rows *sql.Rows) (candidate, error) {
			var row candidate
			dests := append([]any{&row.key}, outboxRowDests(&row.row)...)
			dests = append(dests, &row.carrierPresent, &row.explicitlyAcknowledged)
			err := rows.Scan(dests...)
			return row, err
		})
	if err != nil {
		return err
	}
	for _, row := range candidates {
		row := row
		decision := core.ApplyRow(&row.row, core.RowEventClear{
			CarrierPresent:         row.carrierPresent,
			ExplicitlyAcknowledged: row.explicitlyAcknowledged,
		})
		if err := writeRowDecision(conn, row.key, decision); err != nil {
			return err
		}
		if _, discarded := decision.(core.RowDecisionDiscarded); discarded {
			// Record the clear ordinal when no earlier acceptance ordinal exists
			// so restoring to a mirror cut S < clearOrdinal can distinguish and
			// re-offer post-S cleared mail while preserving pre-S /clear discards.
			if _, err := conn.Exec(`INSERT INTO mailbox_delivery_state(session_id, event_key, accepted_ordinal, updated_at_ms, discarded_reason)
 VALUES (?1, ?2, ?3, ?4, ?5)
 ON CONFLICT(session_id, event_key) DO UPDATE SET
  discarded_reason = excluded.discarded_reason,
  accepted_ordinal = COALESCE(mailbox_delivery_state.accepted_ordinal, excluded.accepted_ordinal),
  updated_at_ms = excluded.updated_at_ms`,
				sessionID, row.key, int64(min(ordinal, math.MaxInt64)), time.Now().UnixMilli(), MailboxClearedReason); err != nil {
				return err
			}
		}
	}
	return nil
}

// outboxRowDests are the scan destinations of the seven columns outboxRow
// reads: accepted, failure, accepted_command_id, accepted_ordinal,
// attempt_id, the attempt's command_id and uncertain_reason.
func outboxRowDests(row *core.OutboxRow) []any {
	return []any{&row.Accepted, &row.Failure, &row.AcceptedCommandID, &row.AcceptedOrdinal,
		&row.AttemptID, &row.AttemptCommandID, &row.UncertainReason}
}

type MailboxOutboxEntry struct {
	EventKey        string
	TargetSessionID string
	EventJSON       string
	Unpark          bool
}

type SubagentMailboxMessage struct {
	EventKey          string
	TargetSessionID   string
	EventJSON         string
	Accepted          bool
	Failure           *string
	AcceptedCommandID *string
	AcceptedOrdinal   *uint64
}

// Enqueued is what an enqueue did. The store ignores an event for a session
// that is gone (schema revision 121), so the caller learns there is no one to
// deliver to and decides whether that is an error for its sender.
//
//sumtype:decl
type Enqueued interface {
	isEnqueued()
	// Inserted is whether this enqueue inserted the event.
	Inserted() bool
}

type EnqueuedInserted struct{}

type EnqueuedAlreadyQueued struct{}

type EnqueuedTargetGone struct{}

// EnqueuedFailed is recorded in the same transaction, but permanently
// undeliverable.
type EnqueuedFailed struct{ Value string }

func (EnqueuedInserted) isEnqueued()      {}
func (EnqueuedAlreadyQueued) isEnqueued() {}
func (EnqueuedTargetGone) isEnqueued()    {}
func (EnqueuedFailed) isEnqueued()        {}

func (EnqueuedInserted) Inserted() bool      { return true }
func (EnqueuedAlreadyQueued) Inserted() bool { return false }
func (EnqueuedTargetGone) Inserted() bool    { return false }
func (EnqueuedFailed) Inserted() bool        { return false }

type IdleAutoSuspendNoticeResult int

const (
	IdleAutoSuspendNoticeEnqueued IdleAutoSuspendNoticeResult = iota
	IdleAutoSuspendNoticeAlreadyNotified
	IdleAutoSuspendNoticeStale
	IdleAutoSuspendNoticeParentSuspended
	IdleAutoSuspendNoticeParentClosed
)

func EnqueueIdleAutoSuspendBlockedNotice(childSessionID, parentSessionID, episode, eventKey, eventJSON string) (IdleAutoSuspendNoticeResult, error) {
	return submitDatabaseWrite("enqueue idle auto-suspend notice", func(conn *Connection) (IdleAutoSuspendNoticeResult, error) {
		tx, err := conn.BeginWith(TransactionImmediate)
		if err != nil {
			return IdleAutoSuspendNoticeStale, err
		}
		defer tx.Rollback()
		committed := false
		defer trackTxMailboxTargets(tx)(&committed)
		eligible, err := verifyIdleParkedEpisodeWith(tx, childSessionID, episode, &parentSessionID)
		if err != nil {
			return IdleAutoSuspendNoticeStale, err
		}
		if !eligible {
			return IdleAutoSuspendNoticeStale, nil
		}
		var exists bool
		if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM mailbox_outbox WHERE event_key=?1)", eventKey).Scan(&exists); err != nil {
			return IdleAutoSuspendNoticeStale, err
		}
		if exists {
			return IdleAutoSuspendNoticeAlreadyNotified, nil
		}
		disposition, _, _, err := recipientDispositionWith(tx, parentSessionID)
		if err != nil {
			return IdleAutoSuspendNoticeStale, err
		}
		switch disposition {
		case core.RecipientDispositionLive:
		case core.RecipientDispositionResumable:
			return IdleAutoSuspendNoticeParentSuspended, nil
		case core.RecipientDispositionClosedForGood:
			return IdleAutoSuspendNoticeParentClosed, nil
		}
		result, err := EnqueueTurnMailboxEventWith(tx, eventKey, parentSessionID, eventJSON, true)
		if err != nil {
			return IdleAutoSuspendNoticeStale, err
		}
		if err := tx.Commit(); err != nil {
			return IdleAutoSuspendNoticeStale, err
		}
		committed = true
		switch v := result.(type) {
		case EnqueuedInserted:
			return IdleAutoSuspendNoticeEnqueued, nil
		case EnqueuedAlreadyQueued:
			return IdleAutoSuspendNoticeAlreadyNotified, nil
		case EnqueuedTargetGone:
			return IdleAutoSuspendNoticeParentClosed, nil
		case EnqueuedFailed:
			return IdleAutoSuspendNoticeStale, core.RefusalPrecondition(v.Value)
		}
		return IdleAutoSuspendNoticeStale, fmt.Errorf("unknown enqueue result %T", result)
	})
}

// EnqueueMailboxEvent inserts one event once. Reusing a key for a different
// target or payload is a producer error; silently treating it as the
// original event could deliver the wrong message to the wrong session.
func EnqueueMailboxEvent(eventKey, targetSessionID, eventJSON string, wake, unpark bool) (Enqueued, error) {
	return submitMailboxEvent(targetSessionID, func(tx Queryer) (Enqueued, error) {
		return EnqueueMailboxEventWith(tx, eventKey, targetSessionID, eventJSON, wake, unpark)
	})
}

// EnqueueTurnMailboxEvent is EnqueueMailboxEvent for a message that calls for
// a turn when wake is set (EnqueueTurnMailboxEventWith).
func EnqueueTurnMailboxEvent(eventKey, targetSessionID, eventJSON string, wake bool) (Enqueued, error) {
	return submitMailboxEvent(targetSessionID, func(tx Queryer) (Enqueued, error) {
		return EnqueueTurnMailboxEventWith(tx, eventKey, targetSessionID, eventJSON, wake)
	})
}

// EnqueuePeerMailboxEvent is EnqueueMailboxEvent for a peer request: the
// request's attempt starts with the row.
func EnqueuePeerMailboxEvent(eventKey, targetSessionID, eventJSON string, wake, unpark bool, requestID string) (Enqueued, error) {
	return submitMailboxEvent(targetSessionID, func(tx Queryer) (Enqueued, error) {
		return enqueueMailboxEventWithAttempt(tx, eventKey, targetSessionID, eventJSON, wake, unpark, &requestID)
	})
}

func submitMailboxEvent(targetSessionID string, enqueue func(Queryer) (Enqueued, error)) (Enqueued, error) {
	inserted, err := submitDatabaseWrite("enqueue_mailbox_event", func(connection *Connection) (Enqueued, error) {
		tx, err := connection.BeginWith(TransactionImmediate)
		if err != nil {
			return nil, err
		}
		defer tx.Rollback()
		result, err := enqueue(tx)
		if err != nil {
			return nil, err
		}
		if err := tx.Commit(); err != nil {
			return nil, err
		}
		return result, nil
	})
	if err != nil {
		return nil, err
	}
	if _, ok := inserted.(EnqueuedInserted); ok {
		NotifyMailboxTargetChanged(targetSessionID)
	}
	// The transaction must commit its failure receipt before returning the
	// known failure to the sender. Returning an error inside it would roll it
	// back.
	if failed, ok := inserted.(EnqueuedFailed); ok {
		return nil, core.RefusalPrecondition(failed.Value)
	}
	return inserted, nil
}

func EnqueueMailboxEventWith(conn Queryer, eventKey, targetSessionID, eventJSON string, wake, unpark bool) (Enqueued, error) {
	return enqueueMailboxEventWithAttempt(conn, eventKey, targetSessionID, eventJSON, wake, unpark, nil)
}

// EnqueueTurnMailboxEventWith queues a message that calls for a turn when wake
// is set. A parked session has no worker to take that turn, so such a message
// also starts it, whether it is a top-level session or a sub-agent. A quiet
// message waits until something else starts the session.
func EnqueueTurnMailboxEventWith(conn Queryer, eventKey, targetSessionID, eventJSON string, wake bool) (Enqueued, error) {
	return EnqueueMailboxEventWith(conn, eventKey, targetSessionID, eventJSON, wake, wake)
}

func isSubagentWith(conn Queryer, sessionID string) (bool, error) {
	var isSubagent bool
	err := conn.QueryRow("SELECT EXISTS(SELECT 1 FROM subagent_sessions WHERE child_session_id=?1)", sessionID).Scan(&isSubagent)
	return isSubagent, err
}

func enqueueMailboxEventWithAttempt(conn Queryer, eventKey, targetSessionID, eventJSON string, wake, unpark bool, peerRequestID *string) (Enqueued, error) {
	var event core.MailboxEvent
	if err := json.Unmarshal([]byte(eventJSON), &event); err != nil {
		return nil, err
	}
	if event.Key != eventKey || event.Wake != wake {
		return nil, errors.New("mailbox event JSON does not match its outbox key and wake value")
	}
	var exists bool
	if err := conn.QueryRow("SELECT EXISTS(SELECT 1 FROM mailbox_outbox WHERE event_key=?1)", eventKey).Scan(&exists); err != nil {
		return nil, err
	}
	if peerRequestID == nil && !exists && isSessionOrParentMessage(event.Body) {
		_, state, _, err := recipientDispositionWith(conn, targetSessionID)
		if err != nil {
			return nil, err
		}
		operation, err := loadMoveOperationWith(conn, targetSessionID)
		if err != nil {
			return nil, err
		}
		moving := operation != nil && operation.IsActive()
		if !moving {
			var reason string
			_, isSession := event.Body.(core.MailboxEventBodySessionMessage)
			if state != nil {
				switch *state {
				case core.SessionStateClosing:
					if isSession {
						reason = "target session is Closing and cannot receive messages. Wait for cleanup to finish (check list_agents with child_session_id) before replacing it."
					} else {
						reason = "child session is closing or stopped; queued message was not delivered"
					}
				case core.SessionStateStopped:
					if isSession {
						reason = "target session is stopped (suspended); resume it before sending a message"
					} else {
						reason = "child session is closing or stopped; queued message was not delivered"
					}
				case core.SessionStateDestroying, core.SessionStateDestroyedWithDataLoss, core.SessionStateLost:
					reason = "target session cannot receive messages"
				case core.SessionStateError, core.SessionStateStartupCleanup:
					if isSession {
						reason = "target session is unavailable and cannot receive messages"
					}
				case core.SessionStateProvisioning, core.SessionStateRunning, core.SessionStateDisconnected,
					core.SessionStateCheckpointing, core.SessionStateParked:
				}
			}
			if reason != "" && unpark && state != nil && (!isSession || strings.HasPrefix(eventKey, "subagent-question-")) {
				var kind *string
				var auto bool
				err := conn.QueryRow(`SELECT s.close_kind, `+safeAutoSuspendedSQL+` FROM sessions s LEFT JOIN subagent_sessions a ON a.child_session_id=s.session_id WHERE s.session_id=?1`, targetSessionID).Scan(&kind, &auto)
				if err != nil {
					return nil, err
				}
				if auto && canReceiveChildWork(*state, kind, auto) {
					reason = ""
				}
			}
			if reason != "" {
				return nil, core.RefusalPrecondition(reason)
			}
		}
	}
	// The producer holds the writer transaction: a sender with an older
	// runtime view cannot enqueue pending work after the durable failure.
	var failure *string
	if _, parentMessage := event.Body.(core.MailboxEventBodyParentMessage); peerRequestID == nil && parentMessage {
		var state string
		var lastError *string
		var archived bool
		found, err := valuesOptional(conn.QueryRow("SELECT state, last_error, archived FROM sessions WHERE session_id=?1", targetSessionID).
			Scan(&state, &lastError, &archived))
		if err != nil {
			return nil, err
		}
		if found {
			if state, ok := core.SessionStateFromStored(state); ok {
				failure = terminalParentMessageFailure(state, lastError, archived)
			}
		}
	}
	now := core.FormatChronoRFC3339(time.Now())
	var acceptedAt *string
	if failure != nil {
		acceptedAt = &now
	}
	result, err := conn.Exec(`INSERT INTO mailbox_outbox(event_key, target_session_id, event_json, wake, unpark, created_at, accepted_at, failure)
         VALUES (?1, ?2, ?3, ?4, ?5, ?6, ?7, ?8)
         ON CONFLICT(event_key) DO NOTHING`,
		eventKey, targetSessionID, eventJSON, wake, unpark, now, acceptedAt, failure)
	if err != nil {
		return nil, err
	}
	changes, err := result.RowsAffected()
	if err != nil {
		return nil, err
	}
	inserted := changes == 1
	if inserted {
		recordTxMailboxTarget(conn, targetSessionID)
	}
	var existingTarget, existingJSON string
	var existingWake bool
	var existingFailure *string
	found, err := valuesOptional(conn.QueryRow("SELECT target_session_id, event_json, wake, failure FROM mailbox_outbox WHERE event_key=?1", eventKey).
		Scan(&existingTarget, &existingJSON, &existingWake, &existingFailure))
	if err != nil {
		return nil, err
	}
	if !found {
		return EnqueuedTargetGone{}, nil
	}
	var original core.MailboxEvent
	if err := json.Unmarshal([]byte(existingJSON), &original); err != nil {
		return nil, err
	}
	if !core.SameIdentity(existingTarget, &original, existingWake, targetSessionID, &event, wake) {
		return nil, core.RefusalPreconditionf(
			"mailbox event key %s already names a different session, body, or wake value", core.RustDebugString(eventKey))
	}
	existingFail := existingFailure
	if peerRequestID != nil || core.IsSubagentFinishedKey(eventKey) {
		reconciled, err := reconcileProjectedReceiptWith(conn, targetSessionID, eventKey)
		if err != nil {
			return nil, err
		}
		if reconciled {
			row, err := readOutboxRow(conn, eventKey)
			if err != nil {
				return nil, err
			}
			existingFail = nil
			if row != nil {
				existingFail = row.Failure
			}
		} else if peerRequestID != nil {
			row, err := readOutboxRow(conn, eventKey)
			if err != nil {
				return nil, err
			}
			if row != nil {
				legacyFailed := row.Failure != nil && *row.Failure != MailboxClearedReason &&
					row.AcceptedOrdinal == nil && row.AcceptedCommandID == nil && row.AttemptID == nil
				if legacyFailed {
					if _, err := conn.Exec("UPDATE mailbox_outbox SET accepted_at=NULL, failure=NULL WHERE event_key=?1", eventKey); err != nil {
						return nil, err
					}
					existingFail = nil
				}
				if legacyFailed || (!row.Accepted && row.Failure == nil && row.AttemptID == nil) {
					if _, err := beginMailboxAttemptWith(conn, eventKey, core.MailboxCommandID(eventKey), *peerRequestID); err != nil {
						return nil, err
					}
				}
			}
			if _, err := settleRecipientMailboxWith(conn, targetSessionID, "recipient closed before delivery was confirmed", core.UnattemptedDispositionKeep); err != nil {
				return nil, err
			}
		}
	}
	if existingFail != nil && *existingFail != MailboxClearedReason {
		return EnqueuedFailed{Value: *existingFail}, nil
	}
	// The durable row is authoritative on a retry. Timestamp, source, and
	// unpark metadata from a later request do not rewrite the first event.
	if inserted {
		return EnqueuedInserted{}, nil
	}
	return EnqueuedAlreadyQueued{}, nil
}

// isSessionOrParentMessage is whether a body is one of the two variants a
// closing or stopped target refuses.
func isSessionOrParentMessage(body core.MailboxEventBody) bool {
	switch body.(type) {
	case core.MailboxEventBodySessionMessage, core.MailboxEventBodyParentMessage:
		return true
	default:
		return false
	}
}

// MailboxSessionsWithPendingEvents reports which of sessionIDs still have an
// unaccepted outbox row. Unlike a delivery batch, it includes rows held back
// from delivery and does not apply the per-target batch limit.
func MailboxSessionsWithPendingEvents(sessionIDs []string) (map[string]struct{}, error) {
	pending := make(map[string]struct{}, len(sessionIDs))
	if len(sessionIDs) == 0 {
		return pending, nil
	}
	connection, err := openReader(DatabasePath())
	if err != nil {
		return nil, err
	}
	defer connection.Close()
	encoded, err := json.Marshal(sessionIDs)
	if err != nil {
		return nil, err
	}
	found, err := valuesQueryMap(connection, `SELECT DISTINCT target_session_id
         FROM mailbox_outbox
         WHERE accepted_at IS NULL
           AND target_session_id IN (SELECT value FROM json_each(?1))`, []any{string(encoded)},
		func(rows *sql.Rows) (string, error) {
			var sessionID string
			err := rows.Scan(&sessionID)
			return sessionID, err
		})
	if err != nil {
		return nil, err
	}
	for _, sessionID := range found {
		pending[sessionID] = struct{}{}
	}
	return pending, nil
}

// PendingMailboxEvents selects a bounded batch for each target so blocked
// targets cannot starve others.
func PendingMailboxEvents(limit int) ([]MailboxOutboxEntry, error) {
	connection, err := openReader(DatabasePath())
	if err != nil {
		return nil, err
	}
	defer connection.Close()
	return valuesQueryMap(connection, `SELECT event_key, target_session_id, event_json, unpark
         FROM (
             SELECT event_key, target_session_id, event_json, unpark, created_at,
                    ROW_NUMBER() OVER (PARTITION BY target_session_id ORDER BY created_at, event_key) AS position
             FROM mailbox_outbox WHERE accepted_at IS NULL
         ) WHERE position <= ?1
         ORDER BY target_session_id, created_at, event_key`, []any{int64(min(uint64(limit), math.MaxInt64))},
		func(rows *sql.Rows) (MailboxOutboxEntry, error) {
			var entry MailboxOutboxEntry
			err := rows.Scan(&entry.EventKey, &entry.TargetSessionID, &entry.EventJSON, &entry.Unpark)
			return entry, err
		})
}

const (
	safeOutboxBodyTypeSQL   = `CASE WHEN typeof(o.event_json)='text' AND json_valid(o.event_json) AND json_type(o.event_json, '$.body.type')='text' THEN json_extract(o.event_json, '$.body.type') END`
	safeAutoSuspendedSQL    = `CASE WHEN typeof(a.record_json)='text' AND json_valid(a.record_json) AND json_type(a.record_json, '$.auto_suspended') IN ('true', 'integer') THEN json_extract(a.record_json, '$.auto_suspended') <> 0 ELSE 0 END`
	safeResumeWithParentSQL = `CASE WHEN typeof(a.record_json)='text' AND json_valid(a.record_json) AND json_type(a.record_json, '$.resume_with_parent') IN ('true', 'integer') THEN json_extract(a.record_json, '$.resume_with_parent') <> 0 ELSE 0 END`
	// core.RecipientDispositionClosedForGood in SQL.
	recipientClosedForGoodSQL = `COALESCE(
		s.state IS NULL
		OR s.close_kind='close'
		OR s.state IN ('destroyed-with-data-loss', 'lost')
		OR (s.state IN ('error', 'startup-cleanup') AND COALESCE(s.archived, 0) <> 0)
		OR (s.state='stopped' AND s.close_kind IS NULL AND a.child_session_id IS NOT NULL AND ` + safeResumeWithParentSQL + `=0)
		OR (s.state='destroying' AND COALESCE(s.close_kind, '') <> 'suspend')
	, 0)`
	// A recipient closed for good refuses messages by their body type, and a
	// sub-agent also refuses every unpark row. Only extract body.type where it
	// decides; live and resumable rows ignore it, and CASE guards malformed JSON.
	closedCandidateOutboxBodyTypeSQL = `CASE WHEN (o.unpark=0 OR a.child_session_id IS NULL) AND ` + recipientClosedForGoodSQL + ` THEN ` + safeOutboxBodyTypeSQL + ` END`
	safeSubagentFromIDSQL            = `CASE WHEN typeof(mailbox_outbox.event_json)='text' AND json_valid(mailbox_outbox.event_json) THEN json_extract(mailbox_outbox.event_json, '$.body.from.id') END`
)

// DeliverableMailboxEvents omits held recipients while retaining up to limit
// rows per target that can be delivered or settled by the recipient state machine.
func DeliverableMailboxEvents(limit int) ([]MailboxOutboxEntry, error) {
	return deliverableMailboxEvents(nil, limit)
}

// DeliverableMailboxEventsForTargets bounds DeliverableMailboxEvents to the
// listed target sessions using mailbox_outbox_pending_target.
func DeliverableMailboxEventsForTargets(targets []string, limit int) ([]MailboxOutboxEntry, error) {
	if len(targets) == 0 || limit <= 0 {
		return nil, nil
	}
	return deliverableMailboxEvents(targets, limit)
}

func deliverableMailboxEvents(targets []string, limit int) ([]MailboxOutboxEntry, error) {
	if limit <= 0 || (targets != nil && len(targets) == 0) {
		return nil, nil
	}
	connection, err := openReader(DatabasePath())
	if err != nil {
		return nil, err
	}
	defer connection.Close()
	return deliverableMailboxEventsWith(connection, targets, limit)
}

func deliverableMailboxEventsWith(connection Queryer, targets []string, limit int) ([]MailboxOutboxEntry, error) {
	if limit <= 0 || (targets != nil && len(targets) == 0) {
		return nil, nil
	}
	args := []any{int64(min(uint64(limit), math.MaxInt64))}
	targetFilter := ""
	if targets != nil {
		encoded, err := json.Marshal(targets)
		if err != nil {
			return nil, err
		}
		targetFilter = "AND o.target_session_id IN (SELECT value FROM json_each(?2))"
		args = append(args, string(encoded))
	}
	// Pre-filter non-actionable rows and enforce the per-target limit in SQL so
	// held buckets and deep per-target backlogs stay out of Go and cannot crowd
	// out refusable rows, then keep core.RecipientDispositionOf and
	// SessionState.HasLiveWorker as the authoritative check in Go.
	rows, err := connection.Query(`SELECT event_key, target_session_id, event_json, unpark,
            state, close_kind, archived, is_subagent, resume_with_parent, auto_suspended, body_type
        FROM (
            SELECT o.event_key, o.target_session_id, o.event_json, o.unpark, o.created_at,
                s.state, s.close_kind, COALESCE(s.archived, 0) AS archived,
                a.child_session_id IS NOT NULL AS is_subagent,
                `+safeResumeWithParentSQL+` AS resume_with_parent,
                `+safeAutoSuspendedSQL+` AS auto_suspended,
                `+closedCandidateOutboxBodyTypeSQL+` AS body_type,
                ROW_NUMBER() OVER (PARTITION BY o.target_session_id ORDER BY o.created_at, o.event_key) AS position
            FROM mailbox_outbox o
            LEFT JOIN sessions s ON s.session_id=o.target_session_id
            LEFT JOIN subagent_sessions a ON a.child_session_id=s.session_id
            WHERE o.accepted_at IS NULL
              `+targetFilter+`
              AND (
                (((o.unpark <> 0 AND (a.child_session_id IS NOT NULL OR NOT `+recipientClosedForGoodSQL+`))
                  OR `+closedCandidateOutboxBodyTypeSQL+` IN ('parent_message', 'session_message'))
                 AND (s.state IS NULL OR NOT (
                   (s.state='error' AND COALESCE(s.archived, 0)=0 AND (s.close_kind IS NULL OR s.close_kind='suspend'))
                   OR (s.state='parked' AND o.unpark=0 AND (s.close_kind IS NULL OR s.close_kind='suspend'))
                   OR (s.state='stopped' AND (s.close_kind IS NULL OR s.close_kind='suspend')
                       AND NOT (s.close_kind IS NULL AND a.child_session_id IS NOT NULL AND `+safeResumeWithParentSQL+`=0)
                       AND NOT (o.unpark <> 0 AND s.close_kind='suspend' AND `+safeAutoSuspendedSQL+`=1))
                   OR (s.state IN ('closing', 'destroying') AND COALESCE(s.close_kind, '') <> 'close' AND `+safeAutoSuspendedSQL+`=1)
                 )))
                OR (
                  o.unpark = 0
                  AND COALESCE(`+closedCandidateOutboxBodyTypeSQL+`, '') NOT IN ('parent_message', 'session_message')
                  AND s.state IS NOT NULL
                  AND NOT (s.state IN ('closing','destroying') AND COALESCE(s.close_kind,'') <> 'close' AND `+safeAutoSuspendedSQL+`=1)
                  AND COALESCE(s.close_kind, '') <> 'close'
                  AND s.state NOT IN ('stopped', 'parked', 'error', 'destroyed-with-data-loss', 'lost')
                  AND NOT (s.state='destroying' AND COALESCE(s.close_kind, '') <> 'suspend')
                  AND NOT (s.state='startup-cleanup' AND COALESCE(s.archived, 0) <> 0)
                )
              )
        ) WHERE position <= ?1
        ORDER BY target_session_id, created_at, event_key`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var entries []MailboxOutboxEntry
	for rows.Next() {
		var entry MailboxOutboxEntry
		var storedState, storedKind, bodyType *string
		var archived, isSubagent, resumeWithParent, autoSuspended bool
		if err := rows.Scan(&entry.EventKey, &entry.TargetSessionID, &entry.EventJSON, &entry.Unpark,
			&storedState, &storedKind, &archived, &isSubagent, &resumeWithParent, &autoSuspended, &bodyType); err != nil {
			return nil, err
		}
		var statePtr *core.SessionState
		if storedState != nil {
			parsed, ok := core.SessionStateFromStored(*storedState)
			if !ok {
				return nil, errors.New("invalid session state")
			}
			statePtr = &parsed
		}
		var kindPtr *core.CloseKind
		if storedKind != nil {
			parsed, ok := core.CloseKindFromStored(*storedKind)
			if !ok {
				return nil, errors.New("invalid close kind")
			}
			kindPtr = &parsed
		}
		disposition := core.RecipientDispositionOf(statePtr, kindPtr, nil, archived, isSubagent, resumeWithParent)
		// A top-level session closed for good can still be resumed, so its other
		// mail waits for that.
		refuseClosed := (entry.Unpark && isSubagent) || (bodyType != nil && (*bodyType == "parent_message" || *bodyType == "session_message"))
		actionable := false
		if disposition == core.RecipientDispositionClosedForGood {
			actionable = refuseClosed
		} else if statePtr != nil {
			record := &core.SessionRecord{State: *statePtr}
			if core.IsAutoSuspendingChild(record, kindPtr, autoSuspended) {
				actionable = false
			} else if core.IsAutoSuspendedChild(record, kindPtr, autoSuspended) {
				actionable = entry.Unpark
			} else {
				actionable = statePtr.HasLiveWorker() || (*statePtr == core.SessionStateParked && entry.Unpark)
			}
		}
		if !actionable {
			continue
		}
		entries = append(entries, entry)
	}
	return entries, rows.Err()
}

const archivedPrimaryGithubNoticeTargetFilter = `
    AND CASE WHEN typeof(o.event_json)='text' AND json_valid(o.event_json) THEN json_extract(o.event_json, '$.body.type') END IN ('new_github_item','github_comment','github_review','github_review_comment','github_pull_request_lifecycle','github_query_match')
    AND o.target_session_id IN (SELECT s.session_id FROM sessions s
        WHERE s.archived=1 AND NOT EXISTS (SELECT 1 FROM subagent_sessions a WHERE a.child_session_id=s.session_id))`

func prunePendingGithubNoticesForArchivedPrimariesWith(tx Queryer, sessionID *string) (int, error) {
	sessionFilter := ""
	var args []any
	if sessionID != nil {
		sessionFilter = ` AND o.target_session_id=?1`
		args = append(args, *sessionID)
	}
	// Union the partial pending index with uncertain delivery attempts so
	// startup cleanup avoids scanning accepted history while matching
	// sessionHasUndeliveredMailboxEventsWith.
	keys, err := valuesQueryMap(tx,
		`SELECT o.event_key FROM mailbox_outbox o
         WHERE o.accepted_at IS NULL`+sessionFilter+archivedPrimaryGithubNoticeTargetFilter+`
         UNION ALL
         SELECT o.event_key FROM mailbox_delivery_attempts a
         JOIN mailbox_outbox o ON o.event_key = a.event_key
         WHERE a.uncertain_reason IS NOT NULL AND o.accepted_at IS NOT NULL AND o.failure IS NULL`+sessionFilter+archivedPrimaryGithubNoticeTargetFilter,
		args,
		func(rows *sql.Rows) (string, error) {
			var key string
			return key, rows.Scan(&key)
		})
	if err != nil {
		return 0, err
	}
	// Mark notices cleared through writeRowDecision rather than deleting them
	// so they leave the pending index and uncertain attempts while preserving
	// event_key deduplication across overlapping GitHub feed reads after unarchive.
	for _, key := range keys {
		if err := writeRowDecision(tx, key, core.RowDecisionDiscarded{}); err != nil {
			return 0, err
		}
	}
	return len(keys), nil
}

// PrunePendingGithubNoticesForArchivedPrimaries removes legacy queued notices.
func PrunePendingGithubNoticesForArchivedPrimaries() (int, error) {
	return submitDatabaseWrite("prune archived primary github notices", func(conn *Connection) (int, error) {
		tx, err := conn.BeginWith(TransactionImmediate)
		if err != nil {
			return 0, err
		}
		defer tx.Rollback()
		count, err := prunePendingGithubNoticesForArchivedPrimariesWith(tx, nil)
		if err != nil {
			return 0, err
		}
		return count, tx.Commit()
	})
}

// ReofferMirrorMailboxEvents re-offers post-cut receipts absent from the
// mailbox captured in the seed. NULL ordinals predate mirrors; terminal
// failures must remain terminal.
func ReofferMirrorMailboxEvents(sessionID string, mailbox *core.CanonicalMailbox, fieldsOrdinal uint64) error {
	cut, err := buildMirrorMailboxCut(mailbox, fieldsOrdinal)
	if err != nil {
		return err
	}
	_, err = submitDatabaseWrite("re-offer mirror mailbox", func(connection *Connection) (struct{}, error) {
		tx, err := connection.BeginWith(TransactionImmediate)
		if err != nil {
			return struct{}{}, err
		}
		defer tx.Rollback()
		if err := reofferMirrorMailboxEventsInTx(tx, sessionID, &cut, true); err != nil {
			return struct{}{}, err
		}
		return struct{}{}, tx.Commit()
	})
	return err
}

// mirrorMailboxCut is the mailbox a mirror seed captured, as a re-offer
// reads it.
type mirrorMailboxCut struct {
	retained      map[string]struct{}
	pending       []string
	delivered     map[string]uint64
	fieldsOrdinal int64
	pins          map[string]string
}

func buildMirrorMailboxCut(mailbox *core.CanonicalMailbox, fieldsOrdinal uint64) (mirrorMailboxCut, error) {
	if fieldsOrdinal > math.MaxInt64 {
		return mirrorMailboxCut{}, fmt.Errorf("mirror fields ordinal exceeds SQLite range: %w", errors.New("out of range integral type conversion attempted"))
	}
	retained := map[string]struct{}{}
	pending := make([]string, 0, len(mailbox.PendingEvents))
	for index := range mailbox.PendingEvents {
		key := mailbox.PendingEvents[index].Key
		retained[key] = struct{}{}
		pending = append(pending, key)
	}
	delivered := map[string]uint64{}
	for key, ordinal := range mailbox.DeliveredEventKeys {
		retained[key] = struct{}{}
		delivered[key] = ordinal
	}
	return mirrorMailboxCut{retained: retained, pending: pending, delivered: delivered, fieldsOrdinal: int64(fieldsOrdinal), pins: mailbox.FinishedKeyPins}, nil
}

func reofferMirrorMailboxEventsInTx(tx *Transaction, sessionID string, cut *mirrorMailboxCut, advanceGeneration bool) error {
	fieldsOrdinal := cut.fieldsOrdinal
	if _, err := tx.Exec("UPDATE mailbox_delivery_state SET pin_id=NULL WHERE session_id=?1 AND pin_id IS NOT NULL", sessionID); err != nil {
		return err
	}
	for key, pin := range cut.pins {
		ordinal, delivered := cut.delivered[key]
		if pin == "" || !delivered || ordinal > math.MaxInt64 {
			continue
		}
		if _, err := tx.Exec(`INSERT INTO mailbox_delivery_state(session_id,event_key,accepted_ordinal,updated_at_ms,pin_id) VALUES (?1,?2,?3,0,?4)
 ON CONFLICT(session_id,event_key) DO UPDATE SET pin_id=excluded.pin_id, accepted_ordinal=excluded.accepted_ordinal`, sessionID, key, int64(ordinal), pin); err != nil {
			return err
		}
	}

	retained := cut.retained
	if advanceGeneration {
		if _, err := tx.Exec(`INSERT INTO materialized_sessions(session_id, projection_generation) VALUES (?1, 1)
             ON CONFLICT(session_id) DO UPDATE SET projection_generation = projection_generation + 1`, sessionID); err != nil {
			return err
		}
	}
	type candidate struct {
		key       string
		row       core.OutboxRow
		discarded *string
	}
	keys, err := valuesQueryMap(tx, `SELECT o.event_key, o.accepted_at IS NOT NULL, o.failure, o.accepted_command_id, o.accepted_ordinal, a.attempt_id, a.command_id, a.uncertain_reason, d.discarded_reason
             FROM mailbox_outbox AS o JOIN mailbox_delivery_attempts AS a ON a.event_key=o.event_key
             LEFT JOIN mailbox_delivery_state AS d ON d.session_id=o.target_session_id AND d.event_key=o.event_key
             WHERE o.target_session_id=?1 AND o.failure IS NULL AND o.accepted_at IS NULL
             UNION ALL
             SELECT o.event_key, 1, o.failure, o.accepted_command_id, o.accepted_ordinal, a.attempt_id, a.command_id, a.uncertain_reason, d.discarded_reason
             FROM mailbox_delivery_attempts AS a JOIN mailbox_outbox AS o ON o.event_key=a.event_key
             LEFT JOIN mailbox_delivery_state AS d ON d.session_id=o.target_session_id AND d.event_key=o.event_key
             WHERE o.target_session_id=?1 AND o.failure IS NULL AND o.accepted_at IS NOT NULL AND a.uncertain_reason IS NOT NULL
             UNION ALL
             SELECT o.event_key, 1, o.failure, o.accepted_command_id, COALESCE(o.accepted_ordinal, d.accepted_ordinal), a.attempt_id, a.command_id, a.uncertain_reason, d.discarded_reason
             FROM mailbox_outbox AS o LEFT JOIN mailbox_delivery_attempts AS a ON a.event_key=o.event_key
             LEFT JOIN mailbox_delivery_state AS d ON d.session_id=o.target_session_id AND d.event_key=o.event_key
             WHERE o.target_session_id=?1 AND (o.failure IS NULL OR o.failure=?3) AND o.accepted_at IS NOT NULL AND COALESCE(o.accepted_ordinal, d.accepted_ordinal)>?2 AND a.uncertain_reason IS NULL`,
		[]any{sessionID, fieldsOrdinal, MailboxClearedReason}, func(rows *sql.Rows) (candidate, error) {
			var row candidate
			dests := append([]any{&row.key}, outboxRowDests(&row.row)...)
			dests = append(dests, &row.discarded)
			err := rows.Scan(dests...)
			return row, err
		})
	if err != nil {
		return err
	}
	var rolledBack []string
	for _, row := range keys {
		row := row
		_, isRetained := retained[row.key]
		var delivered *core.RowDelivered
		if ordinal, ok := cut.delivered[row.key]; ok {
			commandID, quota := core.QuotaPromptID(sessionID, row.key)
			if !quota {
				commandID = core.MailboxCommandID(row.key)
			}
			delivered = &core.RowDelivered{CommandID: commandID, Ordinal: ordinal}
		}
		// A /clear discard on a message accepted after the restore point S
		// happened after S as well; restoring to S must re-offer post-S mail
		// while still preserving pre-S /clear discards.
		postCutClear := !isRetained &&
			row.row.Accepted && row.row.AcceptedOrdinal != nil && *row.row.AcceptedOrdinal > uint64(fieldsOrdinal) &&
			((row.discarded != nil && *row.discarded == MailboxClearedReason) ||
				(row.row.Failure != nil && *row.row.Failure == MailboxClearedReason))
		restoreRow := row.row
		if postCutClear && restoreRow.Failure != nil && *restoreRow.Failure == MailboxClearedReason {
			restoreRow.Failure = nil
		}
		decision := core.ApplyRow(&restoreRow, core.RowEventRestore{
			CutOrdinal: uint64(fieldsOrdinal),
			Retained:   isRetained,
			Delivered:  delivered,
			Discarded:  row.discarded != nil && !postCutClear,
		})
		if err := writeRowDecision(tx, row.key, decision); err != nil {
			return err
		}
		if postCutClear {
			if _, reoffered := decision.(core.RowDecisionReoffer); reoffered {
				rolledBack = append(rolledBack, row.key)
			}
		}
	}
	rolledBackKeys, err := valuesQueryMap(tx, "SELECT event_key FROM mailbox_delivery_state WHERE session_id=?1 AND (discarded_reason IS NULL OR discarded_reason=?3) AND accepted_ordinal>?2",
		[]any{sessionID, fieldsOrdinal, MailboxClearedReason}, func(rows *sql.Rows) (string, error) {
			var key string
			err := rows.Scan(&key)
			return key, err
		})
	if err != nil {
		return err
	}
	for _, key := range rolledBackKeys {
		if _, kept := retained[key]; !kept {
			rolledBack = append(rolledBack, key)
		}
	}
	if len(rolledBack) > 0 {
		encoded, err := json.Marshal(rolledBack)
		if err != nil {
			return err
		}
		if _, err := tx.Exec("DELETE FROM mailbox_delivery_state WHERE session_id=?1 AND event_key IN (SELECT value FROM json_each(?2))", sessionID, string(encoded)); err != nil {
			return err
		}
	}
	if len(cut.pending) > 0 {
		// Events still pending in the mirror at S had not been claimed,
		// acknowledged, or cleared at S; roll back any post-S claim/ack or
		// /clear discard recorded in SQLite so delivery state agrees with the
		// restored worker's live pending queue.
		encoded, err := json.Marshal(cut.pending)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE mailbox_delivery_state
 SET delivery_path=NULL,
     carrier_command_id=NULL,
     explicitly_acknowledged=0,
     claimed_ordinal=NULL,
     discarded_reason=CASE WHEN discarded_reason=?2 THEN NULL ELSE discarded_reason END
 WHERE session_id=?1 AND event_key IN (SELECT value FROM json_each(?3))`,
			sessionID, MailboxClearedReason, string(encoded)); err != nil {
			return err
		}
		if _, err := tx.Exec("UPDATE mailbox_outbox SET failure=NULL WHERE target_session_id=?1 AND failure=?2 AND accepted_at IS NOT NULL AND event_key IN (SELECT value FROM json_each(?3))",
			sessionID, MailboxClearedReason, string(encoded)); err != nil {
			return err
		}
	}
	for key, pin := range cut.pins {
		if pin == "" {
			continue
		}
		if _, err := reconcileProjectedReceiptWith(tx, sessionID, key); err != nil {
			return err
		}
	}

	return nil
}

func MailboxEventExists(eventKey string) (bool, error) {
	connection, err := openReader(DatabasePath())
	if err != nil {
		return false, err
	}
	defer connection.Close()
	var exists bool
	err = connection.QueryRow("SELECT EXISTS(SELECT 1 FROM mailbox_outbox WHERE event_key=?1)", eventKey).Scan(&exists)
	return exists, err
}

// PendingSubagentFinishedChildren is the child session IDs that have an
// undelivered SubagentFinished mailbox row pending for parentSessionID, as a
// set.
func PendingSubagentFinishedChildren(parentSessionID string) (map[string]struct{}, error) {
	connection, err := openReader(DatabasePath())
	if err != nil {
		return nil, err
	}
	defer connection.Close()
	events, err := valuesQueryMap(connection, `SELECT event_json
         FROM mailbox_outbox
         WHERE target_session_id = ?1
           AND accepted_at IS NULL
           AND failure IS NULL`, []any{parentSessionID}, func(rows *sql.Rows) (string, error) {
		var event string
		err := rows.Scan(&event)
		return event, err
	})
	if err != nil {
		return nil, err
	}
	pending := map[string]struct{}{}
	for _, encoded := range events {
		var event core.MailboxEvent
		if json.Unmarshal([]byte(encoded), &event) != nil {
			continue
		}
		if finished, ok := event.Body.(core.MailboxEventBodySubagentFinished); ok && finished.Report != nil {
			pending[finished.Report.ChildSessionID] = struct{}{}
		}
	}
	return pending, nil
}

// SubagentMailboxMessages is the recent parent messages addressed to this
// session's children, including whether the child's relay has accepted each
// waking event.
func SubagentMailboxMessages(parentSessionID string) ([]SubagentMailboxMessage, error) {
	connection, err := openReader(DatabasePath())
	if err != nil {
		return nil, err
	}
	defer connection.Close()
	messages, err := valuesQueryMap(connection, `SELECT mailbox_outbox.event_key, mailbox_outbox.target_session_id,
                mailbox_outbox.event_json,
                mailbox_outbox.accepted_at IS NOT NULL AND mailbox_outbox.failure IS NULL,
                mailbox_outbox.failure,
                mailbox_outbox.accepted_command_id, mailbox_outbox.accepted_ordinal
         FROM mailbox_outbox
         JOIN subagent_sessions
           ON subagent_sessions.child_session_id = mailbox_outbox.target_session_id
         WHERE subagent_sessions.parent_session_id = ?1
           AND mailbox_outbox.event_key LIKE 'subagent-message-%'
         ORDER BY mailbox_outbox.created_at DESC, mailbox_outbox.event_key DESC
         LIMIT 64`, []any{parentSessionID}, func(rows *sql.Rows) (SubagentMailboxMessage, error) {
		var message SubagentMailboxMessage
		err := rows.Scan(&message.EventKey, &message.TargetSessionID, &message.EventJSON, &message.Accepted,
			&message.Failure, &message.AcceptedCommandID, &message.AcceptedOrdinal)
		return message, err
	})
	if err != nil {
		return nil, err
	}
	if messages == nil {
		messages = []SubagentMailboxMessage{}
	}
	return messages, nil
}

func terminalParentMessageFailure(state core.SessionState, err *string, archived bool) *string {
	if !archived || (state != core.SessionStateError && state != core.SessionStateStartupCleanup) {
		return nil
	}
	var reason string
	if err != nil {
		reason = "child startup failed: " + *err
	} else {
		reason = "child startup failed and was archived; queued parent message was not delivered"
	}
	return &reason
}

// recipientDispositionWith reads whether a message recipient can still
// receive, with its state and last error. A missing session is closed for
// good, with no state.
func recipientDispositionWith(conn Queryer, sessionID string) (core.RecipientDisposition, *core.SessionState, *string, error) {
	var state string
	var kind, lastError *string
	var archived, child, resume bool
	found, err := valuesOptional(conn.QueryRow("SELECT state,close_kind,archived,last_error,EXISTS(SELECT 1 FROM subagent_sessions WHERE child_session_id=sessions.session_id),COALESCE((SELECT json_extract(record_json,'$.resume_with_parent') FROM subagent_sessions WHERE child_session_id=sessions.session_id),0) FROM sessions WHERE session_id=?1", sessionID).
		Scan(&state, &kind, &archived, &lastError, &child, &resume))
	if err != nil {
		return 0, nil, nil, err
	}
	if !found {
		return core.RecipientDispositionOf(nil, nil, nil, false, false, false), nil, nil, nil
	}
	parsed, ok := core.SessionStateFromStored(state)
	if !ok {
		return 0, nil, nil, errors.New("invalid recipient state")
	}
	var closeKind *core.CloseKind
	if kind != nil {
		value, ok := core.CloseKindFromStored(*kind)
		if !ok {
			return 0, nil, nil, errors.New("invalid stored close kind")
		}
		closeKind = &value
	}
	return core.RecipientDispositionOf(&parsed, closeKind, nil, archived, child, resume), &parsed, lastError, nil
}

// settleRecipientMailboxWith settles the recipient's undelivered rows when
// it is closed for good. It returns how many rows were pruned.
func settleRecipientMailboxWith(conn Queryer, sessionID, reason string, unattempted core.UnattemptedDisposition) (int, error) {
	disposition, state, lastError, err := recipientDispositionWith(conn, sessionID)
	if err != nil {
		return 0, err
	}
	if disposition != core.RecipientDispositionClosedForGood {
		return 0, nil
	}
	type candidate struct {
		key string
		row core.OutboxRow
	}
	flag := func(want core.UnattemptedDisposition) int {
		if unattempted == want {
			return 1
		}
		return 0
	}
	rows, err := valuesQueryMap(conn, "SELECT o.event_key,o.accepted_at IS NOT NULL,o.failure,o.accepted_command_id,o.accepted_ordinal,a.attempt_id,a.command_id,a.uncertain_reason FROM mailbox_outbox o LEFT JOIN mailbox_delivery_attempts a ON a.event_key=o.event_key WHERE o.target_session_id=?1 AND o.accepted_at IS NULL AND o.failure IS NULL AND o.accepted_command_id IS NULL AND o.accepted_ordinal IS NULL AND a.uncertain_reason IS NULL AND (?4=0 OR a.attempt_id IS NOT NULL) AND (?2=0 OR a.attempt_id IS NOT NULL OR (o.unpark=1 AND o.event_key LIKE 'subagent-message-%')) AND (?3=0 OR a.attempt_id IS NOT NULL OR CASE WHEN json_valid(o.event_json) THEN COALESCE(json_extract(o.event_json,'$.body.type') IN ('parent_message','session_message'),0) ELSE 0 END)",
		[]any{sessionID, flag(core.UnattemptedDispositionPrune), flag(core.UnattemptedDispositionFail), flag(core.UnattemptedDispositionKeep)},
		func(rows *sql.Rows) (candidate, error) {
			var row candidate
			err := rows.Scan(append([]any{&row.key}, outboxRowDests(&row.row)...)...)
			return row, err
		})
	if err != nil {
		return 0, err
	}
	removed := 0
	for _, row := range rows {
		row := row
		reconciled, err := reconcileProjectedReceiptWith(conn, sessionID, row.key)
		if err != nil {
			return 0, err
		}
		if reconciled {
			continue
		}
		decision := settleRecipientRow(&row.row, disposition, state, lastError, unattempted, reason)
		if _, pruned := decision.(core.RowDecisionPruned); pruned {
			removed++
		}
		if err := writeRowDecision(conn, row.key, decision); err != nil {
			return 0, err
		}
	}
	return removed, nil
}

func settleRecipientRow(row *core.OutboxRow, disposition core.RecipientDisposition, state *core.SessionState, lastError *string, unattempted core.UnattemptedDisposition, reason string) core.RowDecision {
	if row.AttemptID != nil {
		reason = "recipient closed before delivery was confirmed"
		if state != nil && (*state == core.SessionStateError || *state == core.SessionStateStartupCleanup) && lastError != nil {
			reason = "child startup failed: " + *lastError
		}
	}
	return core.SettleForRecipient(row, disposition, unattempted, reason)
}

// SettleMailboxEventIfClosed settles one sweep refusal only if the recipient
// is still permanently closed.
func SettleMailboxEventIfClosed(sessionID, eventKey, reason string) (bool, error) {
	return submitDatabaseWrite("settle mailbox event if closed", func(connection *Connection) (bool, error) {
		tx, err := connection.BeginWith(TransactionImmediate)
		if err != nil {
			return false, err
		}
		defer tx.Rollback()
		disposition, state, lastError, err := recipientDispositionWith(tx, sessionID)
		if err != nil {
			return false, err
		}
		if disposition != core.RecipientDispositionClosedForGood {
			return false, tx.Commit()
		}
		reconciled, err := reconcileProjectedReceiptWith(tx, sessionID, eventKey)
		if err != nil {
			return false, err
		}
		if !reconciled {
			var row core.OutboxRow
			found, err := valuesOptional(tx.QueryRow("SELECT o.accepted_at IS NOT NULL,o.failure,o.accepted_command_id,o.accepted_ordinal,a.attempt_id,a.command_id,a.uncertain_reason FROM mailbox_outbox o LEFT JOIN mailbox_delivery_attempts a ON a.event_key=o.event_key WHERE o.event_key=?1 AND o.target_session_id=?2", eventKey, sessionID).
				Scan(outboxRowDests(&row)...))
			if err != nil {
				return false, err
			}
			if found {
				decision := settleRecipientRow(&row, disposition, state, lastError, core.UnattemptedDispositionFail, reason)
				if err := writeRowDecision(tx, eventKey, decision); err != nil {
					return false, err
				}
			}
		}
		if err := tx.Commit(); err != nil {
			return false, err
		}
		NotifyMailboxTargetChanged(sessionID)
		return true, nil
	})
}

// MarkMailboxEventFailed permanently stops retrying a mailbox event that the
// published worker protocol cannot represent. accepted_at also makes
// protocol-75 daemons skip the row; newer readers distinguish this marker
// through failure.
func MarkMailboxEventFailed(eventKey, failure string) error {
	_, err := submitDatabaseWrite("mark_mailbox_event_failed", func(connection *Connection) (struct{}, error) {
		tx, err := connection.BeginWith(TransactionImmediate)
		if err != nil {
			return struct{}{}, err
		}
		defer tx.Rollback()
		if err := applyRowEvent(tx, eventKey, core.RowEventFailed{Reason: failure}); err != nil {
			return struct{}{}, err
		}
		var target string
		found, err := valuesOptional(tx.QueryRow("SELECT target_session_id FROM mailbox_outbox WHERE event_key=?1", eventKey).Scan(&target))
		if err != nil {
			return struct{}{}, err
		}
		if err := tx.Commit(); err != nil {
			return struct{}{}, err
		}
		if found {
			NotifyMailboxTargetChanged(target)
		}
		return struct{}{}, nil
	})
	return err
}

// MarkMailboxEventFailedForAttempt records a worker's final refusal of the
// delivery attempt attemptID.
func MarkMailboxEventFailedForAttempt(eventKey, failure, attemptID string) error {
	_, err := submitDatabaseWrite("mark_mailbox_event_failed_for_attempt", func(connection *Connection) (struct{}, error) {
		tx, err := connection.BeginWith(TransactionImmediate)
		if err != nil {
			return struct{}{}, err
		}
		defer tx.Rollback()
		if err := applyRowEvent(tx, eventKey, core.RowEventFailed{Reason: failure, AttemptID: &attemptID}); err != nil {
			return struct{}{}, err
		}
		var target string
		found, err := valuesOptional(tx.QueryRow("SELECT target_session_id FROM mailbox_outbox WHERE event_key=?1", eventKey).Scan(&target))
		if err != nil {
			return struct{}{}, err
		}
		if err := tx.Commit(); err != nil {
			return struct{}{}, err
		}
		if found {
			NotifyMailboxTargetChanged(target)
		}
		return struct{}{}, nil
	})
	return err
}

// BeginMailboxAttempt records a delivery attempt before its submission. It
// is whether the attempt began.
func BeginMailboxAttempt(eventKey, commandID, attemptID string) (bool, error) {
	return submitDatabaseWrite("begin_mailbox_attempt", func(connection *Connection) (bool, error) {
		tx, err := connection.BeginWith(TransactionImmediate)
		if err != nil {
			return false, err
		}
		defer tx.Rollback()
		var target string
		found, err := valuesOptional(tx.QueryRow("SELECT target_session_id FROM mailbox_outbox WHERE event_key=?1", eventKey).Scan(&target))
		if err != nil {
			return false, err
		}
		if !found {
			return false, nil
		}
		disposition, _, _, err := recipientDispositionWith(tx, target)
		if err != nil {
			return false, err
		}
		if disposition == core.RecipientDispositionClosedForGood {
			if _, err := settleRecipientMailboxWith(tx, target, "recipient closed before delivery was confirmed", core.UnattemptedDispositionFail); err != nil {
				return false, err
			}
			return false, tx.Commit()
		}
		started, err := beginMailboxAttemptWith(tx, eventKey, commandID, attemptID)
		if err != nil {
			return false, err
		}
		return started, tx.Commit()
	})
}

func beginMailboxAttemptWith(conn Queryer, eventKey, commandID, attemptID string) (bool, error) {
	row, err := readOutboxRow(conn, eventKey)
	if err != nil || row == nil {
		return false, err
	}
	decision := core.ApplyRow(row, core.RowEventBeginAttempt{AttemptID: attemptID, CommandID: commandID})
	_, started := decision.(core.RowDecisionBeginAttempt)
	if err := writeRowDecision(conn, eventKey, decision); err != nil {
		return false, err
	}
	return started, nil
}

// MarkMailboxEventAcceptedForAttempt records the relay's receipt for the
// delivery attempt attemptID.
func MarkMailboxEventAcceptedForAttempt(eventKey, commandID string, ordinal uint64, attemptID string) error {
	_, err := submitDatabaseWrite("mark_mailbox_event_accepted_for_attempt", func(connection *Connection) (struct{}, error) {
		tx, err := connection.BeginWith(TransactionImmediate)
		if err != nil {
			return struct{}{}, err
		}
		defer tx.Rollback()
		if err := applyRowEvent(tx, eventKey, core.RowEventAccepted{CommandID: commandID, Ordinal: ordinal, AttemptID: attemptID}); err != nil {
			return struct{}{}, err
		}
		var target string
		found, err := valuesOptional(tx.QueryRow("SELECT target_session_id FROM mailbox_outbox WHERE event_key=?1", eventKey).Scan(&target))
		if err != nil {
			return struct{}{}, err
		}
		if err := tx.Commit(); err != nil {
			return struct{}{}, err
		}
		if found {
			NotifyMailboxTargetChanged(target)
		}
		return struct{}{}, nil
	})
	return err
}

func applyRowEvent(conn Queryer, key string, event core.RowEvent) error {
	row, err := readOutboxRow(conn, key)
	if err != nil || row == nil {
		return err
	}
	return writeRowDecision(conn, key, core.ApplyRow(row, event))
}

// readOutboxRow is the columns that decide an outbox row's disposition; nil
// when the row is gone.
func readOutboxRow(conn Queryer, key string) (*core.OutboxRow, error) {
	var row core.OutboxRow
	err := conn.QueryRow("SELECT o.accepted_at IS NOT NULL, o.failure, o.accepted_command_id, o.accepted_ordinal, a.attempt_id, a.command_id, a.uncertain_reason FROM mailbox_outbox o LEFT JOIN mailbox_delivery_attempts a ON a.event_key=o.event_key WHERE o.event_key=?1", key).
		Scan(outboxRowDests(&row)...)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &row, nil
}

// reconcileProjectedReceiptWith applies a mirror projection's receipt for
// one event to its outbox row. It is whether the projection holds one.
func reconcileProjectedReceiptWith(conn Queryer, sessionID, eventKey string) (bool, error) {
	var accepted *int64
	var discarded *string
	found, err := valuesOptional(conn.QueryRow("SELECT accepted_ordinal,discarded_reason FROM mailbox_delivery_state WHERE session_id=?1 AND event_key=?2", sessionID, eventKey).Scan(&accepted, &discarded))
	if err != nil || !found {
		return false, err
	}
	var row core.OutboxRow
	found, err = valuesOptional(conn.QueryRow("SELECT o.accepted_at IS NOT NULL,o.failure,o.accepted_command_id,o.accepted_ordinal,a.attempt_id,a.command_id,a.uncertain_reason FROM mailbox_outbox o LEFT JOIN mailbox_delivery_attempts a ON a.event_key=o.event_key WHERE o.event_key=?1 AND o.target_session_id=?2", eventKey, sessionID).
		Scan(outboxRowDests(&row)...))
	if err != nil || !found {
		return false, err
	}
	if discarded != nil {
		if !row.Accepted || row.UncertainReason != nil ||
			(row.Failure != nil && *row.Failure != MailboxClearedReason &&
				row.AcceptedOrdinal == nil && row.AcceptedCommandID == nil) {
			if err := writeRowDecision(conn, eventKey, core.RowDecisionDiscarded{}); err != nil {
				return false, err
			}
		}
		return true, nil
	}
	if accepted != nil && *accepted >= 0 {
		if row.AcceptedOrdinal == nil && row.AcceptedCommandID == nil &&
			(row.Failure == nil || *row.Failure != MailboxClearedReason) {
			var commandID string
			if row.AttemptCommandID != nil {
				commandID = *row.AttemptCommandID
			} else if quota, ok := core.QuotaPromptID(sessionID, eventKey); ok {
				commandID = quota
			} else {
				commandID = core.MailboxCommandID(eventKey)
			}
			if err := writeRowDecision(conn, eventKey, core.RowDecisionAccepted{CommandID: commandID, Ordinal: uint64(*accepted)}); err != nil {
				return false, err
			}
		}
		return true, nil
	}
	return false, nil
}

func writeRowDecision(conn Queryer, key string, decision core.RowDecision) error {
	switch decision := decision.(type) {
	case core.RowDecisionUnchanged:
	case core.RowDecisionPruned:
		if _, err := conn.Exec("DELETE FROM mailbox_outbox WHERE event_key=?1", key); err != nil {
			return err
		}
	case core.RowDecisionAccepted:
		if _, err := conn.Exec("UPDATE mailbox_outbox SET accepted_at=?2, accepted_command_id=?3, accepted_ordinal=?4, failure=NULL WHERE event_key=?1",
			key, core.FormatChronoRFC3339(time.Now()), decision.CommandID, int64(min(decision.Ordinal, math.MaxInt64))); err != nil {
			return err
		}
		if _, err := conn.Exec("DELETE FROM mailbox_delivery_attempts WHERE event_key=?1", key); err != nil {
			return err
		}
	case core.RowDecisionFailed:
		if _, err := conn.Exec("UPDATE mailbox_outbox SET accepted_at=?2, failure=?3 WHERE event_key=?1",
			key, core.FormatChronoRFC3339(time.Now()), decision.Reason); err != nil {
			return err
		}
	case core.RowDecisionDiscarded:
		if _, err := conn.Exec("UPDATE mailbox_outbox SET accepted_at=?2, failure=?3 WHERE event_key=?1",
			key, core.FormatChronoRFC3339(time.Now()), MailboxClearedReason); err != nil {
			return err
		}
		if _, err := conn.Exec("DELETE FROM mailbox_delivery_attempts WHERE event_key=?1", key); err != nil {
			return err
		}
	case core.RowDecisionReoffer:
		if _, err := conn.Exec("UPDATE mailbox_outbox SET accepted_at=NULL, accepted_command_id=NULL, accepted_ordinal=NULL, failure=NULL WHERE event_key=?1", key); err != nil {
			return err
		}
		if _, err := conn.Exec("DELETE FROM mailbox_delivery_attempts WHERE event_key=?1", key); err != nil {
			return err
		}
	case core.RowDecisionBeginAttempt:
		if _, err := conn.Exec("INSERT INTO mailbox_delivery_attempts(event_key,attempt_id,command_id,uncertain_reason) VALUES (?1,?2,?3,NULL) ON CONFLICT(event_key) DO UPDATE SET attempt_id=excluded.attempt_id,command_id=excluded.command_id,uncertain_reason=NULL",
			key, decision.AttemptID, decision.CommandID); err != nil {
			return err
		}
	case core.RowDecisionUncertain:
		if _, err := conn.Exec("UPDATE mailbox_outbox SET accepted_at=?2 WHERE event_key=?1", key, core.FormatChronoRFC3339(time.Now())); err != nil {
			return err
		}
		if _, err := conn.Exec("UPDATE mailbox_delivery_attempts SET uncertain_reason=?2 WHERE event_key=?1", key, decision.Reason); err != nil {
			return err
		}
	default:
		panic(fmt.Sprintf("unknown outbox row decision %T", decision))
	}
	return nil
}

// PrunePendingMessagesForStoppedChildren removes only unaccepted
// parent-message rows for stopped children, which cannot receive parent
// messages and cannot be resumed by send_message; it keeps accepted delivery
// history and events addressed to stopped primary sessions.
func PrunePendingMessagesForStoppedChildren() (int, error) {
	return submitDatabaseWrite("prune pending messages for stopped children", func(connection *Connection) (int, error) {
		tx, err := connection.BeginWith(TransactionImmediate)
		if err != nil {
			return 0, err
		}
		defer tx.Rollback()
		removed, err := pruneStoppedChildrenWith(tx)
		if err != nil {
			return 0, err
		}
		return removed, tx.Commit()
	})
}

// stoppedChildrenWithPendingMessagesSQL drives from the pending rows and looks
// each target up by primary key, so it costs the pending rows, not the stopped
// sessions ever created. The inner query reads only the pending index; unpark
// is outside it, and reading that column of every pending row is slow when
// event_json spills to overflow pages, so it is checked only for stopped
// targets. INDEXED BY keeps both reads off the larger subagent-message index,
// which also holds accepted history.
const stoppedChildrenWithPendingMessagesSQL = `SELECT p.target_session_id
FROM (SELECT DISTINCT target_session_id FROM mailbox_outbox INDEXED BY mailbox_outbox_pending_target
      WHERE accepted_at IS NULL AND event_key LIKE 'subagent-message-%') AS p
WHERE (SELECT s.state FROM sessions AS s WHERE s.session_id=p.target_session_id)='stopped'
  AND EXISTS (SELECT 1 FROM mailbox_outbox AS o INDEXED BY mailbox_outbox_pending_target
              WHERE o.target_session_id=p.target_session_id AND o.accepted_at IS NULL
                AND o.unpark=1 AND o.event_key LIKE 'subagent-message-%')`

func pruneStoppedChildrenWith(tx Queryer) (int, error) {
	ids, err := queryTextColumn(tx, stoppedChildrenWithPendingMessagesSQL)
	if err != nil {
		return 0, err
	}
	removed := 0
	for _, id := range ids {
		count, err := settleRecipientMailboxWith(tx, id, "recipient stopped before delivery was confirmed", core.UnattemptedDispositionPrune)
		if err != nil {
			return 0, err
		}
		removed += count
	}
	return removed, nil
}

func sessionCanReceiveChildWorkWith(conn Queryer, sessionID string, state core.SessionState) (bool, error) {
	var stored *string
	var auto bool
	if err := conn.QueryRow(`SELECT s.close_kind, `+safeAutoSuspendedSQL+` FROM sessions s LEFT JOIN subagent_sessions a ON a.child_session_id=s.session_id WHERE s.session_id=?1`, sessionID).Scan(&stored, &auto); err != nil {
		return false, err
	}
	return canReceiveChildWork(state, stored, auto), nil
}

func canReceiveChildWork(state core.SessionState, stored *string, auto bool) bool {
	var kind *core.CloseKind
	if stored != nil {
		if parsed, ok := core.CloseKindFromStored(*stored); ok {
			kind = &parsed
		}
	}
	return core.CanReceiveChildWorkWithAutoSuspend(&core.SessionRecord{State: state}, kind, auto)
}

// pruneChildMailboxAfterStateWith runs in the state transition transaction.
func pruneChildMailboxAfterStateWith(tx Queryer, session *core.SessionRecord) error {
	if session.State == core.SessionStateLost || session.State == core.SessionStateError || session.State == core.SessionStateDestroyedWithDataLoss {
		if _, err := oraclePoolLossWith(tx, session.ID); err != nil {
			return err
		}
	}
	var parentID string
	found, err := valuesOptional(tx.QueryRow("SELECT parent_session_id FROM subagent_sessions WHERE child_session_id=?1", session.ID).Scan(&parentID))
	if err != nil {
		return err
	}
	if !found {
		return nil
	}
	receivable, err := sessionCanReceiveChildWorkWith(tx, session.ID, session.State)
	if err != nil {
		return err
	}
	if session.State == core.SessionStateStopped && !receivable {
		var closeKind *string
		if err := tx.QueryRow("SELECT close_kind FROM sessions WHERE session_id=?1", session.ID).Scan(&closeKind); err != nil {
			return err
		}
		if closeKind == nil || *closeKind != string(core.CloseKindSuspend) {
			if _, err := oraclePoolLossWith(tx, session.ID); err != nil {
				return err
			}
		}
		if _, err := settleRecipientMailboxWith(tx, session.ID, "recipient stopped before delivery was confirmed", core.UnattemptedDispositionPrune); err != nil {
			return err
		}
	}
	if !receivable {
		if _, err := pruneStaleSubagentQuestionsForChildWith(tx, &session.ID, &parentID); err != nil {
			return err
		}
	}
	return nil
}

func PruneStaleSubagentQuestions() (int, error) {
	return submitDatabaseWrite("prune stale subagent questions", func(connection *Connection) (int, error) {
		tx, err := connection.BeginWith(TransactionImmediate)
		if err != nil {
			return 0, err
		}
		defer tx.Rollback()
		removed, err := pruneStaleSubagentQuestionsWith(tx)
		if err != nil {
			return 0, err
		}
		return removed, tx.Commit()
	})
}

func pruneStaleSubagentQuestionsWith(conn Queryer) (int, error) {
	return pruneStaleSubagentQuestionsForChildWith(conn, nil, nil)
}

func pruneStaleSubagentQuestionsForChildWith(conn Queryer, child, parent *string) (int, error) {
	type question struct {
		key   string
		state *string
		kind  *string
		auto  bool
		row   core.OutboxRow
	}
	query := `SELECT mailbox_outbox.event_key, sessions.state, sessions.close_kind, COALESCE(CASE WHEN json_valid(sa.record_json) THEN json_extract(sa.record_json, '$.auto_suspended') END, 0), mailbox_outbox.accepted_at IS NOT NULL, mailbox_outbox.failure, mailbox_outbox.accepted_command_id, mailbox_outbox.accepted_ordinal, a.attempt_id, a.command_id, a.uncertain_reason
                 FROM mailbox_outbox
                 LEFT JOIN mailbox_delivery_attempts a ON a.event_key=mailbox_outbox.event_key
                 LEFT JOIN sessions
                   ON sessions.session_id = ` + safeSubagentFromIDSQL + `
                 LEFT JOIN subagent_sessions sa ON sa.child_session_id=sessions.session_id
                 WHERE mailbox_outbox.accepted_at IS NULL
                   AND mailbox_outbox.event_key LIKE 'subagent-question-%'
`
	args := []any{}
	if parent != nil {
		query += " AND mailbox_outbox.target_session_id=?1"
		args = append(args, *parent)
	}
	if child != nil {
		query += fmt.Sprintf(" AND %s=?%d", safeSubagentFromIDSQL, len(args)+1)
		args = append(args, *child)
	}
	questions, err := valuesQueryMap(conn, query, args,
		func(rows *sql.Rows) (question, error) {
			var row question
			err := rows.Scan(append([]any{&row.key, &row.state, &row.kind, &row.auto}, outboxRowDests(&row.row)...)...)
			return row, err
		})
	if err != nil {
		return 0, err
	}
	removed := 0
	for _, row := range questions {
		// A child row that is gone entirely can receive nothing either.
		receivable := false
		if row.state != nil {
			if state, ok := core.SessionStateFromStored(*row.state); ok {
				receivable = canReceiveChildWork(state, row.kind, row.auto)
			}
		}
		if receivable {
			continue
		}
		row := row
		decision := core.ApplyRow(&row.row, core.RowEventPrune{Reason: "question recipient can no longer receive a reply"})
		if _, pruned := decision.(core.RowDecisionPruned); pruned {
			removed++
		}
		if err := writeRowDecision(conn, row.key, decision); err != nil {
			return 0, err
		}
	}
	return removed, nil
}

// SettledFinishedKeys returns offered finish keys whose projected receipt is
// durable and whose outbox cannot be resubmitted.
func SettledFinishedKeys(parentSessionID string, pins []core.FinishedKeyPin) ([]core.FinishedKeyPin, error) {
	filtered := make([]core.FinishedKeyPin, 0, len(pins))
	for _, pin := range pins {
		if core.IsSubagentFinishedKey(pin.EventKey) && pin.PinID != "" {
			filtered = append(filtered, pin)
		}
	}
	if len(filtered) == 0 {
		return nil, nil
	}
	encoded, err := json.Marshal(filtered)
	if err != nil {
		return nil, err
	}
	conn, err := openReader(DatabasePath())
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	rows, err := conn.Query(`SELECT d.event_key, d.pin_id FROM json_each(?2) k JOIN mailbox_delivery_state d ON d.session_id=?1 AND d.event_key=json_extract(k.value, '$.event_key') AND d.pin_id=json_extract(k.value, '$.pin_id')
 WHERE d.pin_id IS NOT NULL AND d.pin_id<>'' AND d.accepted_ordinal IS NOT NULL AND d.accepted_ordinal>=0 AND NOT EXISTS (
 SELECT 1 FROM mailbox_outbox o LEFT JOIN mailbox_delivery_attempts a ON a.event_key=o.event_key
 WHERE o.target_session_id=?1 AND o.event_key=d.event_key AND ((o.failure IS NULL AND o.accepted_at IS NULL) OR a.uncertain_reason IS NOT NULL))`, parentSessionID, string(encoded))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []core.FinishedKeyPin
	for rows.Next() {
		var pin core.FinishedKeyPin
		if err := rows.Scan(&pin.EventKey, &pin.PinID); err != nil {
			return nil, err
		}
		result = append(result, pin)
	}
	return result, rows.Err()
}
