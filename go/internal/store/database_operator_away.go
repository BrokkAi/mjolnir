// Port of mj-store/src/database/operator_away.rs.

// Away notices share the projection transaction and its replay frontier.

package store

import (
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"time"
	"unicode/utf8"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// operatorAwayRequestLimit is how many characters of a captured request an
// away notice repeats.
const operatorAwayRequestLimit = 4096

func boundedRequest(text string) string {
	if utf8.RuneCountInString(text) <= operatorAwayRequestLimit {
		return text
	}
	return string([]rune(text)[:operatorAwayRequestLimit]) + "\n[request truncated]"
}

// enqueue queues an operator-away mailbox event in the projection
// transaction.
func enqueue(tx *Transaction, session string, key string, atMs int64, body core.MailboxEventBody) error {
	event := core.MailboxEvent{
		Key:         key,
		Source:      "operator_away",
		Wake:        true,
		CreatedAtMs: uint64(max(atMs, 0)),
		Body:        body,
	}
	encoded, err := databaseMarshalJSON(event)
	if err != nil {
		return err
	}
	_, err = EnqueueMailboxEventWith(tx, key, session, string(encoded), true, true)
	return err
}

// projectEvent captures input requests and their away resolutions as the
// projection applies them.
func projectEvent(tx *Transaction, session string, seq uint64, atMs int64, event core.ApiEventData) error {
	var required *core.ElicitationRequest
	var resolved *core.ApiEventDataInputResolved
	switch event := event.(type) {
	case core.ApiEventDataInputRequired:
		if event.Request == nil {
			return nil
		}
		required = event.Request
	case core.ApiEventDataInputResolved:
		resolved = &event
	default:
		return nil
	}
	// A child's questions go to its parent, not operator presence. Its
	// approvals wait for a person, so AFK answers and notices apply to them
	// as to any session's.
	var subagent bool
	if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM subagent_sessions WHERE child_session_id=?1)", session).Scan(&subagent); err != nil {
		return err
	}
	if subagent && required != nil && required.GoesToParent() {
		return nil
	}
	var away bool
	var period int64
	if err := tx.QueryRow("SELECT away,revision FROM operator_away WHERE singleton=1").Scan(&away, &period); err != nil {
		return err
	}
	if required != nil {
		// Captures survive API-event retention and page boundaries.
		_, err := tx.Exec(`INSERT INTO operator_away_requests(session_id,requested_seq,elicitation_id,request,period)
                VALUES (?1,?2,?3,?4,?5)`,
			session, int64(seq), required.ID, boundedRequest(required.QuestionText()), period)
		return err
	}
	// Match the most recent still-open capture, not a runtime-local id alone.
	var requested uint64
	var request string
	found, err := valuesOptional(tx.QueryRow(`SELECT requested_seq,request FROM operator_away_requests WHERE session_id=?1 AND requested_seq < ?2
                AND elicitation_id=?3 AND resolved_seq IS NULL ORDER BY requested_seq DESC LIMIT 1`,
		session, int64(seq), resolved.ElicitationID).Scan(&requested, &request))
	if err != nil {
		return err
	}
	if !found {
		if resolved.Action == core.OperatorAwayAction && !subagent {
			// A child question has no capture: older workers can still
			// answer it while away (#1444).
			return fmt.Errorf("operator away resolution for %s/%s has no captured request", session, resolved.ElicitationID)
		}
		return nil
	}
	if _, err := tx.Exec("UPDATE operator_away_requests SET resolved_seq=?3,action=?4 WHERE session_id=?1 AND requested_seq=?2",
		session, int64(requested), int64(seq), resolved.Action); err != nil {
		return err
	}
	if resolved.Action == core.OperatorAwayAction {
		// Projection owns the decision: a late observation must not tell the
		// agent the operator is still away.
		var body core.MailboxEventBody
		if away {
			if _, err := tx.Exec("UPDATE operator_away_requests SET period=?3 WHERE session_id=?1 AND requested_seq=?2",
				session, int64(requested), period); err != nil {
				return err
			}
			body = core.NewOperatorAwayForm(request)
		} else {
			body = core.MailboxEventBodyOperatorBack{Requests: []string{request}}
		}
		if err := enqueue(tx, session, fmt.Sprintf("operator-away-%s-%d", session, seq), atMs, body); err != nil {
			return err
		}
	}
	if !away && resolved.Action != core.OperatorAwayAction {
		if _, err := tx.Exec("DELETE FROM operator_away_requests WHERE session_id=?1 AND requested_seq=?2",
			session, int64(requested)); err != nil {
			return err
		}
	}
	return nil
}

// pruneCardNotices resolves undelivered rows through the outbox state machine.
func pruneCardNotices(tx *Transaction, pattern, reason string) (map[string]string, error) {
	type candidate struct {
		key, session string
		row          core.OutboxRow
	}
	rows, err := valuesQueryMap(tx, `SELECT o.event_key,o.target_session_id,o.accepted_at IS NOT NULL,o.failure,o.accepted_command_id,o.accepted_ordinal,a.attempt_id,a.command_id,a.uncertain_reason FROM mailbox_outbox o LEFT JOIN mailbox_delivery_attempts a ON a.event_key=o.event_key WHERE o.event_key LIKE ?1 AND o.accepted_at IS NULL AND o.failure IS NULL`, []any{pattern}, func(rows *sql.Rows) (candidate, error) {
		var c candidate
		err := rows.Scan(append([]any{&c.key, &c.session}, outboxRowDests(&c.row)...)...)
		return c, err
	})
	if err != nil {
		return nil, err
	}
	uncertain := make(map[string]string)
	for _, c := range rows {
		decision := core.ApplyRow(&c.row, core.RowEventPrune{Reason: reason})
		if _, ok := decision.(core.RowDecisionUncertain); ok {
			uncertain[c.key] = c.session
		}
		if err = writeRowDecision(tx, c.key, decision); err != nil {
			return nil, err
		}
	}
	return uncertain, nil
}

// The exact key depends on each row's target. Give SQLite a constant prefix
// so it can search the event_key index while the sole writer is held.
const operatorBackCardSessionsSQL = `
    SELECT target_session_id FROM mailbox_outbox
    WHERE event_key GLOB 'operator-away-cards-*'
      AND event_key = 'operator-away-cards-' || target_session_id || '-' || ?1
      AND accepted_at IS NOT NULL AND failure IS NULL
    UNION
    SELECT session_id FROM decision_cards
    WHERE status='open' AND kind != 'review_checkin' AND proposed_away_period=?1`

// setWith records operator presence; false when it did not change.
func setWith(conn *Connection, away bool, autoAfkWindow time.Duration) (bool, error) {
	tx, err := conn.BeginWith(TransactionImmediate)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var previous bool
	var period int64
	var changedAtMs *int64
	if err := tx.QueryRow("SELECT away,revision,changed_at_ms FROM operator_away WHERE singleton=1").
		Scan(&previous, &period, &changedAtMs); err != nil {
		return false, err
	}
	if previous == away {
		return false, nil
	}
	now := core.EpochMillis()
	if period == math.MaxInt64 {
		return false, errors.New("operator presence revision exhausted")
	}
	nextRevision := period + 1
	if away {
		if _, err := pruneCardNotices(tx, "operator-back-cards-%", "operator went away before return notice was delivered"); err != nil {
			return false, err
		}
		if _, err := tx.Exec("UPDATE operator_away SET away=1,revision=?1,changed_at_ms=?2 WHERE singleton=1", nextRevision, now); err != nil {
			return false, err
		}
		recipients, err := valuesQueryMap(tx, `SELECT DISTINCT d.session_id FROM decision_cards d JOIN sessions s ON s.session_id=d.session_id
            WHERE d.status='open' AND d.kind != 'review_checkin' AND s.archived=0 AND s.state IN ('running','disconnected','provisioning','checkpointing','parked')
            AND NOT EXISTS (SELECT 1 FROM subagent_sessions a WHERE a.child_session_id=s.session_id)`, nil, func(rows *sql.Rows) (string, error) {
			var id string
			err := rows.Scan(&id)
			return id, err
		})
		if err != nil {
			return false, err
		}
		for _, session := range recipients {
			headlines, err := valuesQueryMap(tx, `SELECT headline FROM decision_cards WHERE session_id=?1 AND status='open' AND kind != 'review_checkin' ORDER BY created_at_ms DESC,decision_id LIMIT 8`, []any{session}, func(rows *sql.Rows) (string, error) { var h string; err := rows.Scan(&h); return h, err })
			if err != nil {
				return false, err
			}
			event := core.MailboxEvent{Key: fmt.Sprintf("operator-away-cards-%s-%d", session, nextRevision), Source: "operator_away", Wake: true, CreatedAtMs: uint64(max(now, 0)), Body: core.NewOperatorAwayOpenCards(headlines)}
			data, err := databaseMarshalJSON(event)
			if err != nil {
				return false, err
			}
			if _, err = EnqueueMailboxEventWith(tx, event.Key, session, string(data), true, false); err != nil {
				return false, err
			}
		}
		if _, err := tx.Exec("DELETE FROM operator_away_requests WHERE resolved_seq IS NOT NULL"); err != nil {
			return false, err
		}
	} else {
		uncertain, err := pruneCardNotices(tx, "operator-away-cards-%", "operator returned before away notice was delivered")
		if err != nil {
			return false, err
		}
		notified := make(map[string]bool)
		for key, session := range uncertain {
			if key == fmt.Sprintf("operator-away-cards-%s-%d", session, period) {
				notified[session] = true
			}
		}
		sessions, err := valuesQueryMap(tx, operatorBackCardSessionsSQL, []any{period}, func(rows *sql.Rows) (string, error) {
			var id string
			err := rows.Scan(&id)
			return id, err
		})
		if err != nil {
			return false, err
		}
		for _, id := range sessions {
			notified[id] = true
		}
		cardSessions := make(map[string][]string)
		for session := range notified {
			var eligible bool
			if err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM sessions s WHERE s.session_id=?1 AND s.archived=0 AND s.state IN ('running','disconnected','provisioning','checkpointing','parked') AND NOT EXISTS (SELECT 1 FROM subagent_sessions a WHERE a.child_session_id=s.session_id))`, session).Scan(&eligible); err != nil {
				return false, err
			}
			if !eligible {
				continue
			}
			headlines, e := valuesQueryMap(tx, `SELECT headline FROM decision_cards WHERE session_id=?1 AND status='open' AND kind != 'review_checkin' ORDER BY created_at_ms DESC,decision_id LIMIT 8`, []any{session}, func(rows *sql.Rows) (string, error) { var h string; err := rows.Scan(&h); return h, err })
			if e != nil {
				return false, e
			}
			if len(headlines) > 0 {
				cardSessions[session] = headlines
			}
		}
		type recipient struct {
			session  string
			lastAway uint64
		}
		recipients, err := valuesQueryMap(tx, `SELECT r.session_id, max(r.resolved_seq) FROM operator_away_requests r JOIN sessions s ON s.session_id=r.session_id
            WHERE r.period=?1 AND r.action=?2 AND s.state IN ('running','disconnected','provisioning','checkpointing','parked')
            GROUP BY r.session_id`, []any{period, core.OperatorAwayAction}, func(rows *sql.Rows) (recipient, error) {
			var row recipient
			err := rows.Scan(&row.session, &row.lastAway)
			return row, err
		})
		if err != nil {
			return false, err
		}
		// A session the operator answered directly within the auto-AFK
		// window before leaving was attended, and one answered during the
		// away period through a path that does not count as activity got its
		// reply already: neither is told the operator is back, as if its
		// requests went unseen.
		var answeredThreshold *int64
		if changedAtMs != nil {
			window := autoAfkWindow.Milliseconds()
			threshold := *changedAtMs - window
			if window > 0 && *changedAtMs < math.MinInt64+window {
				threshold = math.MinInt64
			}
			answeredThreshold = &threshold
		}
		for _, recipient := range recipients {
			var protocol uint32
			known, err := valuesOptional(tx.QueryRow("SELECT protocol FROM operator_away_workers WHERE session_id=?1", recipient.session).Scan(&protocol))
			if err != nil {
				return false, err
			}
			if known && protocol < core.RelayOperatorAwayProtocol {
				continue
			}
			// A captured away resolution itself proves protocol >=45 when no
			// later connection has published a negotiated version yet.
			var blocked bool
			if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM operator_away_requests WHERE session_id=?1 AND period=?2 AND requested_seq > ?3 AND (action IS NULL OR action != ?4))",
				recipient.session, period, int64(recipient.lastAway), core.OperatorAwayAction).Scan(&blocked); err != nil {
				return false, err
			}
			if blocked {
				continue
			}
			if answeredThreshold != nil {
				var answered bool
				if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM api_events WHERE session_id=?1
                        AND json_extract(body,'$.type')='input_resolved'
                        AND json_extract(body,'$.data.action') != ?2
                        AND recorded_at_ms >= ?3)`,
					recipient.session, core.OperatorAwayAction, *answeredThreshold).Scan(&answered); err != nil {
					return false, err
				}
				if answered {
					continue
				}
			}
			requests, err := valuesQueryMap(tx, "SELECT request FROM operator_away_requests WHERE session_id=?1 AND period=?2 AND action=?3 ORDER BY requested_seq LIMIT 8",
				[]any{recipient.session, period, core.OperatorAwayAction}, func(rows *sql.Rows) (string, error) {
					var request string
					err := rows.Scan(&request)
					return request, err
				})
			if err != nil {
				return false, err
			}
			if requests == nil {
				requests = []string{}
			}
			body := core.MailboxEventBodyOperatorBack{Requests: requests}
			if err := enqueue(tx, recipient.session, fmt.Sprintf("operator-back-%d-%s", period, recipient.session),
				core.EpochMillis(), body); err != nil {
				return false, err
			}
		}
		// Card return notices keep their own key family so the next
		// away transition prunes every undelivered one by prefix, leaving
		// form notices untouched.
		for _, session := range slices.Sorted(maps.Keys(cardSessions)) {
			headlines := cardSessions[session]
			event := core.MailboxEvent{Key: fmt.Sprintf("operator-back-cards-%s-%d", session, period), Source: "operator_away", Wake: false, CreatedAtMs: uint64(max(now, 0)), Body: core.NewOperatorBackOpenCards(headlines)}
			data, e := databaseMarshalJSON(event)
			if e != nil {
				return false, e
			}
			if _, e = EnqueueMailboxEventWith(tx, event.Key, session, string(data), false, false); e != nil {
				return false, e
			}
		}
		if _, err := tx.Exec("UPDATE operator_away SET away=0,revision=?1,changed_at_ms=?2 WHERE singleton=1", nextRevision, now); err != nil {
			return false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}
