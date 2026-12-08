// Port of mj-store/src/database/mailbox.rs.

// Durable mailbox event outbox. Delivery is owned by the controller service.

package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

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

func mailboxDeliveryStateAndUncertaintyWith(conn Queryer, sessionID, eventKey string) (MailboxDeliveryState, *string, error) {
	var accepted bool
	var ordinal *uint64
	var failure, uncertainty *string
	if err := conn.QueryRow(`SELECT o.accepted_at IS NOT NULL, o.accepted_ordinal,
                    COALESCE(o.failure, s.discarded_reason), a.uncertain_reason
             FROM mailbox_outbox AS o
             LEFT JOIN mailbox_delivery_state AS s
               ON s.session_id=o.target_session_id AND s.event_key=o.event_key
             LEFT JOIN mailbox_delivery_attempts AS a ON a.event_key=o.event_key
             WHERE o.event_key=?1 AND o.target_session_id=?2`, eventKey, sessionID).Scan(&accepted, &ordinal, &failure, &uncertainty); err != nil {
		return nil, nil, fmt.Errorf("read mailbox delivery %s for session %s: %w", eventKey, sessionID, err)
	}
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
		if err := writeRowDecision(conn, row.key, core.ApplyRow(&row.row, core.RowEventClear{
			CarrierPresent:         row.carrierPresent,
			ExplicitlyAcknowledged: row.explicitlyAcknowledged,
		})); err != nil {
			return err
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

// EnqueueMailboxEvent inserts one event once. Reusing a key for a different
// target or payload is a producer error; silently treating it as the
// original event could deliver the wrong message to the wrong session.
func EnqueueMailboxEvent(eventKey, targetSessionID, eventJSON string, wake, unpark bool) (Enqueued, error) {
	inserted, err := submitDatabaseWrite("enqueue_mailbox_event", func(connection *Connection) (Enqueued, error) {
		tx, err := connection.BeginWith(TransactionImmediate)
		if err != nil {
			return nil, err
		}
		defer tx.Rollback()
		result, err := EnqueueMailboxEventWith(tx, eventKey, targetSessionID, eventJSON, wake, unpark)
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
		NotifyMailboxOutboxChanged()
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
	if !exists && isSessionOrParentMessage(event.Body) {
		var storedState string
		stateFound, err := valuesOptional(conn.QueryRow("SELECT state FROM sessions WHERE session_id=?1", targetSessionID).Scan(&storedState))
		if err != nil {
			return nil, err
		}
		operation, err := loadMoveOperationWith(conn, targetSessionID)
		if err != nil {
			return nil, err
		}
		moving := operation != nil && operation.IsActive()
		if !moving {
			var state *core.SessionState
			if stateFound {
				if parsed, ok := core.SessionStateFromStored(storedState); ok {
					state = &parsed
				}
			}
			var reason string
			switch event.Body.(type) {
			case core.MailboxEventBodySessionMessage:
				if state != nil && *state == core.SessionStateClosing {
					reason = "target session is Closing and cannot receive messages. Wait for cleanup to finish (check list_agents) before replacing it."
				} else if state != nil && *state == core.SessionStateStopped {
					reason = "target session is stopped (suspended); resume it before sending a message"
				}
			case core.MailboxEventBodyParentMessage:
				if state != nil && *state == core.SessionStateClosing {
					reason = "child session is closing; queued message was not delivered"
				}
			default:
			}
			if reason != "" {
				return nil, core.RefusalPrecondition(reason)
			}
		}
	}
	// The producer holds the writer transaction: a sender with an older
	// runtime view cannot enqueue pending work after the durable failure.
	var failure *string
	if _, parentMessage := event.Body.(core.MailboxEventBodyParentMessage); parentMessage {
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
		return nil, core.RefusalPrecondition(fmt.Sprintf(
			"mailbox event key %s already names a different session, body, or wake value", core.RustDebugString(eventKey)))
	}
	if existingFailure != nil && *existingFailure != MailboxClearedReason {
		return EnqueuedFailed{Value: *existingFailure}, nil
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

// ReofferMirrorMailboxEvents re-offers post-cut receipts absent from the
// mailbox captured in the seed. NULL ordinals predate mirrors; terminal
// failures must remain terminal.
func ReofferMirrorMailboxEvents(sessionID string, mailbox *core.CanonicalMailbox, fieldsOrdinal uint64) error {
	if fieldsOrdinal > math.MaxInt64 {
		return fmt.Errorf("mirror fields ordinal exceeds SQLite range: %w", errors.New("out of range integral type conversion attempted"))
	}
	retained := map[string]struct{}{}
	for index := range mailbox.PendingEvents {
		retained[mailbox.PendingEvents[index].Key] = struct{}{}
	}
	for key := range mailbox.DeliveredEventKeys {
		retained[key] = struct{}{}
	}
	_, err := submitDatabaseWrite("re-offer mirror mailbox", func(connection *Connection) (struct{}, error) {
		return struct{}{}, reofferMirrorMailboxEventsWith(connection, sessionID, retained, int64(fieldsOrdinal))
	})
	return err
}

func reofferMirrorMailboxEventsWith(connection *Connection, sessionID string, retained map[string]struct{}, fieldsOrdinal int64) error {
	tx, err := connection.BeginWith(TransactionImmediate)
	if err != nil {
		return err
	}
	defer tx.Rollback()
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
             SELECT o.event_key, 1, o.failure, o.accepted_command_id, o.accepted_ordinal, a.attempt_id, a.command_id, a.uncertain_reason, d.discarded_reason
             FROM mailbox_outbox AS o LEFT JOIN mailbox_delivery_attempts AS a ON a.event_key=o.event_key
             LEFT JOIN mailbox_delivery_state AS d ON d.session_id=o.target_session_id AND d.event_key=o.event_key
             WHERE o.target_session_id=?1 AND o.failure IS NULL AND o.accepted_at IS NOT NULL AND o.accepted_ordinal>?2 AND a.uncertain_reason IS NULL`,
		[]any{sessionID, fieldsOrdinal}, func(rows *sql.Rows) (candidate, error) {
			var row candidate
			dests := append([]any{&row.key}, outboxRowDests(&row.row)...)
			dests = append(dests, &row.discarded)
			err := rows.Scan(dests...)
			return row, err
		})
	if err != nil {
		return err
	}
	for _, row := range keys {
		row := row
		_, retained := retained[row.key]
		if err := writeRowDecision(tx, row.key, core.ApplyRow(&row.row, core.RowEventRestore{
			CutOrdinal: uint64(fieldsOrdinal),
			Retained:   retained,
			Discarded:  row.discarded != nil,
		})); err != nil {
			return err
		}
	}
	return tx.Commit()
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

// settleFailedParentMessagesWith reads finality from the committed columns in
// this owner's transaction.
func settleFailedParentMessagesWith(conn Queryer, session *core.SessionRecord) error {
	var state string
	var lastError *string
	var archived bool
	if err := conn.QueryRow("SELECT state,last_error,archived FROM sessions WHERE session_id=?1", session.ID).
		Scan(&state, &lastError, &archived); err != nil {
		return err
	}
	stored, ok := core.SessionStateFromStored(state)
	if !ok {
		return nil
	}
	if reason := terminalParentMessageFailure(stored, lastError, archived); reason != nil {
		type candidate struct {
			key string
			row core.OutboxRow
		}
		candidates, err := valuesQueryMap(conn, "SELECT o.event_key, o.accepted_at IS NOT NULL, o.failure, o.accepted_command_id, o.accepted_ordinal, a.attempt_id, a.command_id, a.uncertain_reason FROM mailbox_outbox o LEFT JOIN mailbox_delivery_attempts a ON a.event_key=o.event_key WHERE o.target_session_id=?1 AND o.accepted_at IS NULL AND o.failure IS NULL AND o.accepted_command_id IS NULL AND o.accepted_ordinal IS NULL AND CASE WHEN json_valid(o.event_json) THEN COALESCE(json_extract(o.event_json,'$.body.type')='parent_message', 0) ELSE 0 END",
			[]any{session.ID}, func(rows *sql.Rows) (candidate, error) {
				var row candidate
				err := rows.Scan(append([]any{&row.key}, outboxRowDests(&row.row)...)...)
				return row, err
			})
		if err != nil {
			return err
		}
		for _, row := range candidates {
			row := row
			if err := writeRowDecision(conn, row.key, core.ApplyRow(&row.row, core.RowEventStartupCleanup{
				Reason:        *reason,
				ParentMessage: true,
			})); err != nil {
				return err
			}
		}
	}
	return nil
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
		return struct{}{}, tx.Commit()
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
		return struct{}{}, tx.Commit()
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
		return struct{}{}, tx.Commit()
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
		if _, err := conn.Exec("UPDATE mailbox_outbox SET accepted_at=NULL, accepted_command_id=NULL, accepted_ordinal=NULL WHERE event_key=?1", key); err != nil {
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

func pruneStoppedChildrenWith(tx Queryer) (int, error) {
	type candidate struct {
		key string
		row core.OutboxRow
	}
	rows, err := valuesQueryMap(tx, "SELECT o.event_key,o.accepted_at IS NOT NULL,o.failure,o.accepted_command_id,o.accepted_ordinal,a.attempt_id,a.command_id,a.uncertain_reason FROM mailbox_outbox o LEFT JOIN mailbox_delivery_attempts a ON a.event_key=o.event_key WHERE o.accepted_at IS NULL AND o.unpark=1 AND o.event_key LIKE 'subagent-message-%' AND o.target_session_id IN (SELECT session_id FROM sessions WHERE state='stopped')",
		nil, func(rows *sql.Rows) (candidate, error) {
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
		decision := core.ApplyRow(&row.row, core.RowEventPrune{Reason: "recipient stopped before delivery was confirmed"})
		if _, pruned := decision.(core.RowDecisionPruned); pruned {
			removed++
		}
		if err := writeRowDecision(tx, row.key, decision); err != nil {
			return 0, err
		}
	}
	return removed, nil
}

// PruneStaleSubagentQuestions removes forwarded questions whose asking child
// can no longer receive a send_message answer; the pending invitation can
// only fail. Accepted history stays.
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
	type question struct {
		key   string
		state *string
		row   core.OutboxRow
	}
	questions, err := valuesQueryMap(conn, `SELECT mailbox_outbox.event_key, sessions.state, mailbox_outbox.accepted_at IS NOT NULL, mailbox_outbox.failure, mailbox_outbox.accepted_command_id, mailbox_outbox.accepted_ordinal, a.attempt_id, a.command_id, a.uncertain_reason
                 FROM mailbox_outbox
                 LEFT JOIN mailbox_delivery_attempts a ON a.event_key=mailbox_outbox.event_key
                 LEFT JOIN sessions
                   ON sessions.session_id = json_extract(mailbox_outbox.event_json, '$.body.from.id')
                 WHERE mailbox_outbox.accepted_at IS NULL
                   AND mailbox_outbox.event_key LIKE 'subagent-question-%'`, nil,
		func(rows *sql.Rows) (question, error) {
			var row question
			err := rows.Scan(append([]any{&row.key, &row.state}, outboxRowDests(&row.row)...)...)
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
				receivable = state.CanReceiveChildWork()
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
