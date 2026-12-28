// Port of mj-store/src/database/delegation.rs.

// Durable effect identity is independent of the worker's pending request
// queue.

package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"reflect"
	"slices"
	"time"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

type StoredDelegationResult struct {
	Result core.SubagentToolResult
	// ReportedFinishes decodes result rows persisted by wait-based builds;
	// new results never collect reports. Read but never written (serde
	// default, skip_serializing).
	ReportedFinishes []ReportedFinish
}

func (r StoredDelegationResult) MarshalJSON() ([]byte, error) {
	return databaseMarshalJSON(struct {
		Result core.SubagentToolResult `json:"result"`
	}{r.Result})
}

func (r *StoredDelegationResult) UnmarshalJSON(data []byte) error {
	if err := databaseCheckFields(data, false, nil, []string{"result"}); err != nil {
		return err
	}
	var wire struct {
		Result           core.SubagentToolResult `json:"result"`
		ReportedFinishes []ReportedFinish        `json:"reported_finishes"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	*r = StoredDelegationResult{Result: wire.Result, ReportedFinishes: wire.ReportedFinishes}
	return nil
}

// ReportedFinish is one (child session, finish identity) pair of
// StoredDelegationResult.ReportedFinishes, a JSON array of two.
type ReportedFinish struct {
	Child    string
	Identity core.SubagentFinishIdentity
}

func (f ReportedFinish) MarshalJSON() ([]byte, error) {
	return databaseMarshalJSON([]any{f.Child, f.Identity})
}

func (f *ReportedFinish) UnmarshalJSON(data []byte) error {
	var pair []json.RawMessage
	if err := json.Unmarshal(data, &pair); err != nil {
		return err
	}
	if len(pair) != 2 {
		return fmt.Errorf("invalid length %d, expected a tuple of size 2", len(pair))
	}
	if err := json.Unmarshal(pair[0], &f.Child); err != nil {
		return err
	}
	return json.Unmarshal(pair[1], &f.Identity)
}

func decodeStoredResult(body string) (StoredDelegationResult, error) {
	var value any
	if err := json.Unmarshal([]byte(body), &value); err != nil {
		return StoredDelegationResult{}, err
	}
	if object, ok := value.(map[string]any); ok {
		if _, present := object["result"]; present {
			var stored StoredDelegationResult
			err := json.Unmarshal([]byte(body), &stored)
			return stored, err
		}
	}
	// Results written before report identities were persisted are still
	// replayable; their marker list is empty because the old format did not
	// record which children the answer contained.
	var result core.SubagentToolResult
	if err := json.Unmarshal([]byte(body), &result); err != nil {
		return StoredDelegationResult{}, err
	}
	return StoredDelegationResult{Result: result}, nil
}

type PreparedDelegation struct {
	Request core.SubagentToolRequest `json:"request"`
	// TurnTarget nil is a persisted decision that there was no running turn
	// to target.
	TurnTarget *string        `json:"turn_target"`
	Spawn      *PreparedSpawn `json:"spawn"`
	// ExecutionResumed is whether an earlier execution of this request had
	// already started, so its effect may have happened. DelegationDelivering
	// reports it; it is never stored.
	ExecutionResumed bool `json:"-"`
	// HandbackJournalChecked is local to this execution and never stored.
	HandbackJournalChecked bool `json:"-"`
}

// UnmarshalJSON requires request, as serde does.
func (d *PreparedDelegation) UnmarshalJSON(data []byte) error {
	if err := databaseCheckFields(data, false, nil, []string{"request"}); err != nil {
		return err
	}
	type plain PreparedDelegation
	return json.Unmarshal(data, (*plain)(d))
}

type PreparedSpawn struct {
	ReplacesOracle string            `json:"replaces_oracle,omitempty"`
	Harness        *core.HarnessKind `json:"harness,omitempty"`
	ProfileID      string            `json:"profile_id"`
	Model          string            `json:"model"`
	Effort         *string           `json:"effort"`
	FastMode       bool              `json:"fast_mode"`
	Prompt         string            `json:"prompt"`
}

// UnmarshalJSON requires every member except effort and harness, as serde does.
func (s *PreparedSpawn) UnmarshalJSON(data []byte) error {
	if err := databaseCheckFields(data, false, nil,
		[]string{"profile_id", "model", "fast_mode", "prompt"}); err != nil {
		return err
	}
	type plain PreparedSpawn
	return json.Unmarshal(data, (*plain)(s))
}

func PrepareDelegationSpawn(parent, request string, spawn PreparedSpawn) (PreparedSpawn, error) {
	return submitDatabaseWrite("prepare delegation spawn", func(connection *Connection) (PreparedSpawn, error) {
		var stored string
		if err := connection.QueryRow("SELECT prepared_json FROM delegation_effects WHERE parent_session_id=?1 AND request_id=?2",
			parent, request).Scan(&stored); err != nil {
			return PreparedSpawn{}, err
		}
		var prepared PreparedDelegation
		if err := json.Unmarshal([]byte(stored), &prepared); err != nil {
			return PreparedSpawn{}, err
		}
		if prepared.Spawn != nil {
			return *prepared.Spawn, nil
		}
		chosen := spawn
		prepared.Spawn = &chosen
		encoded, err := databaseMarshalJSON(prepared)
		if err != nil {
			return PreparedSpawn{}, err
		}
		if _, err := connection.Exec("UPDATE delegation_effects SET prepared_json=?3 WHERE parent_session_id=?1 AND request_id=?2",
			parent, request, string(encoded)); err != nil {
			return PreparedSpawn{}, err
		}
		return spawn, nil
	})
}

// LoadDelegation is the prepared effect and its stored result, if any; a nil
// PreparedDelegation means no effect is recorded.
func LoadDelegation(parent, request string) (*PreparedDelegation, *StoredDelegationResult, error) {
	connection, err := openReader(DatabasePath())
	if err != nil {
		return nil, nil, err
	}
	defer connection.Close()
	var preparedText string
	var resultText *string
	err = connection.QueryRow("SELECT prepared_json, result_json FROM delegation_effects WHERE parent_session_id=?1 AND request_id=?2",
		parent, request).Scan(&preparedText, &resultText)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	var prepared PreparedDelegation
	if err := json.Unmarshal([]byte(preparedText), &prepared); err != nil {
		return nil, nil, err
	}
	if resultText == nil {
		return &prepared, nil, nil
	}
	result, err := decodeStoredResult(*resultText)
	if err != nil {
		return nil, nil, err
	}
	return &prepared, &result, nil
}

// HasPendingMutatingDelegations reports whether a parent has an accepted
// child mutation that the daemon has not completed yet. The worker queue
// alone is insufficient: delivery removes a request before its durable effect
// is acknowledged.
func HasPendingMutatingDelegations(parent string) (bool, error) {
	connection, err := openReader(DatabasePath())
	if err != nil {
		return false, err
	}
	defer connection.Close()
	return hasPendingMutatingDelegationsWith(connection, parent)
}

func hasPendingMutatingDelegationsWith(connection Queryer, parent string) (bool, error) {
	rows, err := connection.Query(`SELECT prepared_json FROM delegation_effects
         WHERE parent_session_id=?1 AND result_json IS NULL`, parent)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var body string
		var prepared PreparedDelegation
		if err := rows.Scan(&body); err != nil {
			return false, err
		}
		if err := json.Unmarshal([]byte(body), &prepared); err != nil {
			return false, err
		}
		if prepared.Request.Action.MutatesChildState() {
			return true, nil
		}
	}
	return false, rows.Err()
}

func PrepareDelegation(parent string, prepared PreparedDelegation) (PreparedDelegation, error) {
	return submitDatabaseWrite("prepare delegation", func(connection *Connection) (PreparedDelegation, error) {
		transaction, err := connection.Begin()
		if err != nil {
			return PreparedDelegation{}, err
		}
		defer transaction.Rollback()
		if prepared.Request.Action.MutatesChildState() {
			if err := ensureContainerParentAvailable(transaction, parent); err != nil {
				return PreparedDelegation{}, err
			}
		}
		encoded, err := databaseMarshalJSON(prepared)
		if err != nil {
			return PreparedDelegation{}, err
		}
		if _, err := transaction.Exec("INSERT INTO delegation_effects(parent_session_id,request_id,phase,prepared_json,result_json) VALUES (?1,?2,'prepared',?3,NULL) ON CONFLICT(parent_session_id,request_id) DO NOTHING",
			parent, prepared.Request.RequestID, string(encoded)); err != nil {
			return PreparedDelegation{}, err
		}
		var stored string
		if err := transaction.QueryRow("SELECT prepared_json FROM delegation_effects WHERE parent_session_id=?1 AND request_id=?2",
			parent, prepared.Request.RequestID).Scan(&stored); err != nil {
			return PreparedDelegation{}, err
		}
		if err := transaction.Commit(); err != nil {
			return PreparedDelegation{}, err
		}
		var restored PreparedDelegation
		if err := json.Unmarshal([]byte(stored), &restored); err != nil {
			return PreparedDelegation{}, err
		}
		return restored, nil
	})
}

// DelegationDelivering marks a request as executing and reports whether an
// earlier execution had already marked it, in which case that execution's
// effect may have happened.
func DelegationDelivering(parent, request string) (bool, error) {
	return submitDatabaseWrite("deliver delegation effect", func(connection *Connection) (bool, error) {
		transaction, err := connection.Begin()
		if err != nil {
			return false, err
		}
		defer transaction.Rollback()
		var phase string
		err = transaction.QueryRow("SELECT phase FROM delegation_effects WHERE parent_session_id=?1 AND request_id=?2 AND result_json IS NULL",
			parent, request).Scan(&phase)
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if _, err := transaction.Exec("UPDATE delegation_effects SET phase='delivering' WHERE parent_session_id=?1 AND request_id=?2 AND result_json IS NULL",
			parent, request); err != nil {
			return false, err
		}
		if err := transaction.Commit(); err != nil {
			return false, err
		}
		return phase == "delivering", nil
	})
}

func RecordDelegationResult(parent string, result core.SubagentToolResult) error {
	return RecordStoredDelegationResult(parent, StoredDelegationResult{Result: result})
}

// RecordStoredDelegationResult persists the result before returning it to
// the worker.
func RecordStoredDelegationResult(parent string, storedResult StoredDelegationResult) error {
	_, err := submitDatabaseWrite("record delegation result", func(connection *Connection) (struct{}, error) {
		result := storedResult.Result
		transaction, err := connection.BeginWith(TransactionImmediate)
		if err != nil {
			return struct{}{}, err
		}
		defer transaction.Rollback()
		body, err := databaseMarshalJSON(StoredDelegationResult{
			Result:           result,
			ReportedFinishes: storedResult.ReportedFinishes,
		})
		if err != nil {
			return struct{}{}, err
		}
		updated, err := transaction.Exec("UPDATE delegation_effects SET phase='result', result_json=?3 WHERE parent_session_id=?1 AND request_id=?2 AND result_json IS NULL",
			parent, result.RequestID, string(body))
		if err != nil {
			return struct{}{}, err
		}
		changed, err := updated.RowsAffected()
		if err != nil {
			return struct{}{}, err
		}
		if changed != 1 {
			return struct{}{}, errors.New("delegation result has no pending durable effect")
		}
		return struct{}{}, transaction.Commit()
	})
	if err == nil {
		NotifyReportTargetChanged(parent)
	}
	return err
}

// FailedDeliveryNotice is a notice that one message a parent sent its child
// was not delivered. The notice is not a finish: it never moves the child's
// reported_finish.
type FailedDeliveryNotice struct {
	RequestID string
	Report    core.SubagentFinishedReport
}

// UntoldFailedDeliveries is the notices among notices whose failure the
// parent has not been told of. This read only spares the writer a
// transaction when nothing is new; EnqueueSubagentReports asks the same
// question again where it decides.
func UntoldFailedDeliveries(parent string, notices []FailedDeliveryNotice) ([]FailedDeliveryNotice, error) {
	connection, err := openReader(DatabasePath())
	if err != nil {
		return nil, err
	}
	defer connection.Close()
	return untoldFailedDeliveriesWith(connection, parent, notices)
}

// untoldFailedDeliveriesWith is the notices whose failure the parent has not
// been told of. A parent has nothing to be told of a child that is not its
// own, or of a reviewer, which its review reports.
//
// A failure was told when its notice's outbox row exists, and report rows
// are never pruned while the parent exists. Reports before #1459 told
// failures only inside report rows: they folded the child's newest failure
// into its finish marker and listed all of the child's deliveries, so a
// failure that any of the child's reports listed as failed was told too.
// Every such row is read, not only the latest: the deliveries a reader sees
// can shrink and grow back (a parent queue that could not be read, a bounded
// window that pruning lets older messages back into), so the latest report
// need not list a failure that an earlier one did. The oracle's report path
// never showed delivery lines, so an oracle report told no failure.
func untoldFailedDeliveriesWith(connection Queryer, parent string, notices []FailedDeliveryNotice) ([]FailedDeliveryNotice, error) {
	type listing struct {
		told     bool
		requests map[string]struct{}
	}
	reported := map[string]listing{}
	untold := make([]FailedDeliveryNotice, 0, len(notices))
	for _, notice := range notices {
		child := notice.Report.ChildSessionID
		key, err := failedDeliveryKey(parent, child, notice.RequestID)
		if err != nil {
			return nil, err
		}
		var exists bool
		if err := connection.QueryRow("SELECT EXISTS(SELECT 1 FROM mailbox_outbox WHERE event_key=?1)", key).Scan(&exists); err != nil {
			return nil, err
		}
		if exists {
			continue
		}
		listed, ok := reported[child]
		if !ok {
			requests, applies, err := failuresListedInReports(connection, parent, child)
			if err != nil {
				return nil, err
			}
			listed = listing{told: !applies, requests: requests}
			reported[child] = listed
		}
		if listed.told {
			continue
		}
		if _, ok := listed.requests[notice.RequestID]; ok {
			continue
		}
		untold = append(untold, notice)
	}
	return untold, nil
}

// failuresListedInReports is the failed requests that child's reports to
// parent listed as failed; false when the parent has nothing to be told of
// its messages to child.
func failuresListedInReports(connection Queryer, parent, child string) (map[string]struct{}, bool, error) {
	stored, err := environmentOptionalString(connection,
		"SELECT record_json FROM subagent_sessions WHERE child_session_id=?1 AND parent_session_id=?2", child, parent)
	if err != nil {
		return nil, false, err
	}
	if stored == nil {
		return nil, false, nil
	}
	var relation core.SubagentRecord
	if err := json.Unmarshal([]byte(*stored), &relation); err != nil {
		return nil, false, err
	}
	if relation.Kind == core.SubagentKindReviewer {
		return nil, false, nil
	}
	rows, err := connection.Query(`SELECT DISTINCT json_extract(delivery.value, '$.request_id')
         FROM mailbox_outbox AS report,
              json_each(report.event_json, '$.body.report.message_deliveries') AS delivery
         WHERE report.target_session_id = ?1
           AND report.event_key LIKE 'subagent-finished-%'
           AND json_extract(report.event_json, '$.body.report.child_session_id') = ?2
           AND IFNULL(json_extract(report.event_json, '$.body.report.oracle'), 0) = 0
           AND json_extract(delivery.value, '$.status') = 'failed'`, parent, child)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	listed := map[string]struct{}{}
	for rows.Next() {
		var request *string
		if err := rows.Scan(&request); err != nil {
			return nil, false, err
		}
		if request != nil {
			listed[*request] = struct{}{}
		}
	}
	return listed, true, rows.Err()
}

// failuresToldByAcceptedRows is the requests among failed, the failed
// deliveries a finish report from child is about to list, whose failure the
// parent was already told of: by the failure's own notice, or by an earlier
// finish report that listed it as failed. Only a row the parent accepted
// counts, as the delivery-state owner reads it (mailboxAcceptedKeysWith). A
// pending row may still fail or be discarded, and a failed or discarded row
// told nothing, so none of them counts. A notice this transaction enqueued is
// pending, so its failure is listed in this report once more: a repeat, never
// a loss.
//
// This runs while the writer is held, so it reads only what can matter: the
// notices by their keys first, then only the earlier reports that list a
// failure the notices did not tell, with their states in one read.
func failuresToldByAcceptedRows(connection Queryer, parent, child string, failed []string) (map[string]struct{}, error) {
	told := map[string]struct{}{}
	if len(failed) == 0 {
		return told, nil
	}
	notices := make([]string, 0, len(failed))
	requestOfNotice := make(map[string]string, len(failed))
	for _, request := range failed {
		key, err := failedDeliveryKey(parent, child, request)
		if err != nil {
			return nil, err
		}
		notices = append(notices, key)
		requestOfNotice[key] = request
	}
	acceptedNotices, err := mailboxAcceptedKeysWith(connection, parent, notices)
	if err != nil {
		return nil, err
	}
	for key := range acceptedNotices {
		told[requestOfNotice[key]] = struct{}{}
	}
	var untold []string
	for _, request := range failed {
		if _, ok := told[request]; !ok {
			untold = append(untold, request)
		}
	}
	if len(untold) == 0 {
		return told, nil
	}
	encoded, err := databaseMarshalJSON(untold)
	if err != nil {
		return nil, err
	}
	// The oracle's report path never showed delivery lines, so an oracle
	// report told no failure.
	type listing struct{ key, request string }
	listings, err := valuesQueryMap(connection, `SELECT DISTINCT report.event_key, json_extract(delivery.value, '$.request_id')
         FROM mailbox_outbox AS report,
              json_each(report.event_json, '$.body.report.message_deliveries') AS delivery
         WHERE report.target_session_id = ?1
           AND report.event_key LIKE 'subagent-finished-%'
           AND json_extract(report.event_json, '$.body.report.child_session_id') = ?2
           AND IFNULL(json_extract(report.event_json, '$.body.report.oracle'), 0) = 0
           AND json_extract(delivery.value, '$.status') = 'failed'
           AND json_extract(delivery.value, '$.request_id') IN (SELECT value FROM json_each(?3))`,
		[]any{parent, child, string(encoded)}, func(rows *sql.Rows) (listing, error) {
			var row listing
			err := rows.Scan(&row.key, &row.request)
			return row, err
		})
	if err != nil {
		return nil, err
	}
	reports := make([]string, 0, len(listings))
	for _, row := range listings {
		if !slices.Contains(reports, row.key) {
			reports = append(reports, row.key)
		}
	}
	acceptedReports, err := mailboxAcceptedKeysWith(connection, parent, reports)
	if err != nil {
		return nil, err
	}
	for _, row := range listings {
		if _, ok := acceptedReports[row.key]; ok {
			told[row.request] = struct{}{}
		}
	}
	return told, nil
}

// FoldedMarkerCandidate is one candidate of FinishesToldByFoldedMarkers: a
// child, its stored report marker and its finish now.
type FoldedMarkerCandidate struct {
	Child    string
	Reported core.SubagentFinishIdentity
	Finish   core.SubagentFinishIdentity
}

// FinishesToldByFoldedMarkers is the children among candidates whose finish
// a report before #1459 already told. This read only spares the writer a
// transaction; EnqueueSubagentReports asks the same question again where it
// decides.
func FinishesToldByFoldedMarkers(parent string, candidates []FoldedMarkerCandidate) (map[string]struct{}, error) {
	connection, err := openReader(DatabasePath())
	if err != nil {
		return nil, err
	}
	defer connection.Close()
	told := map[string]struct{}{}
	for _, candidate := range candidates {
		folded, err := toldByFoldedMarker(connection, parent, candidate.Child, &candidate.Reported, &candidate.Finish)
		if err != nil {
			return nil, err
		}
		if folded {
			told[candidate.Child] = struct{}{}
		}
	}
	return told, nil
}

// toldByFoldedMarker reports whether reported, a child's stored report
// marker, is the one a report before #1459 wrote for finish. Those reports
// folded the child's newest failed delivery into the marker of the finish
// they told: a Terminal with the finish's state and last completed turn,
// whose detail is `Message <id>: <error>`. The marker's own report row, which
// listed that delivery as failed, says so; what the parent's queue shows now
// does not.
func toldByFoldedMarker(connection Queryer, parent, child string, reported, finish *core.SubagentFinishIdentity) (bool, error) {
	if reported.Kind != core.SubagentFinishIdentityTerminal || reported.Detail == nil {
		return false, nil
	}
	detail := *reported.Detail
	var completed *uint64
	if ordinal, ok := finish.CompletedOrdinalOf(); ok {
		completed = &ordinal
	}
	if reported.State != finish.State || !committedOptionalEqual(reported.LastCompletedOrdinal, completed) {
		return false, nil
	}
	key := SubagentReportKey(parent, child, reported)
	stored, err := environmentOptionalString(connection, "SELECT event_json FROM mailbox_outbox WHERE event_key=?1", key)
	if err != nil || stored == nil {
		return false, err
	}
	var event core.MailboxEvent
	if err := json.Unmarshal([]byte(*stored), &event); err != nil {
		return false, err
	}
	body, ok := event.Body.(core.MailboxEventBodySubagentFinished)
	if !ok || body.Report == nil {
		return false, nil
	}
	for _, raw := range body.Report.MessageDeliveries {
		delivery, err := jsonvalue.Parse(raw)
		if err != nil {
			return false, err
		}
		status, _ := jsonValueGet(delivery, "status")
		if status != "failed" {
			continue
		}
		requestValue, _ := jsonValueGet(delivery, "request_id")
		request, _ := requestValue.(string)
		errorValue, _ := jsonValueGet(delivery, "error")
		failure, ok := errorValue.(string)
		if !ok {
			failure = "delivery failed"
		}
		if detail == fmt.Sprintf("Message %s: %s", request, failure) {
			return true, nil
		}
	}
	return false, nil
}

func acceptedDescendantInterrupt(tx Queryer, childID, turnID string, completed uint64) (bool, error) {
	var quiet bool
	err := tx.QueryRow(`SELECT EXISTS(
		SELECT 1 FROM descendant_interrupts i JOIN materialized_accepted_commands a
		 ON a.session_id=i.child_id AND a.command_id=i.command_id
		WHERE i.child_id=?1 AND i.turn_id=?2 AND a.discarded=0
		  AND a.accepted_ordinal < ?3)`, childID, turnID, completed).Scan(&quiet)
	return quiet, err
}

// RecordDescendantInterrupt orders an Interrupt All request against the
// transaction that commits the child's report. A caller joining an earlier
// cancellation may arrive too late to change its already issued report.
func RecordDescendantInterrupt(childID, commandID, turnID string) error {
	_, err := submitDatabaseWrite("record descendant interrupt", func(conn *Connection) (unitResult, error) {
		tx, err := conn.BeginWith(TransactionImmediate)
		if err != nil {
			return unitResult{}, err
		}
		defer tx.Rollback()
		inserted, err := changedRows(tx.Exec(`INSERT INTO descendant_interrupts(child_id, turn_id, command_id)
			VALUES (?1, ?2, ?3) ON CONFLICT DO NOTHING`, childID, turnID, commandID))
		if err != nil {
			return unitResult{}, err
		}
		if inserted != 0 {
			if open, err := quietOpenPoolMember(tx, childID, turnID); err != nil {
				return unitResult{}, err
			} else if open {
				return unitResult{}, tx.Commit()
			}
			var reported bool
			if err := tx.QueryRow(`SELECT EXISTS(
				SELECT 1 FROM subagent_sessions s JOIN materialized_sessions m ON m.session_id=s.child_session_id
				WHERE s.child_session_id=?1 AND json_extract(m.last_turn_outcome_json,'$.command_id')=?2
				  AND json_extract(m.last_turn_outcome_json,'$.completed_ordinal') =
				      coalesce(json_extract(s.record_json,'$.reported_finish.completed_ordinal'),
				               json_extract(s.record_json,'$.reported_finish.last_completed_ordinal')))`, childID, turnID).Scan(&reported); err != nil {
				return unitResult{}, err
			}
			if reported {
				return unitResult{}, errors.New("the child already reported that turn to its parent")
			}
		}
		return unitResult{}, tx.Commit()
	})
	return err
}

// SubagentFinishReport is one finished child's report for
// EnqueueSubagentReports, with the finish identity it tells.
type SubagentFinishReport struct {
	CancelledTurn     *core.MaterializedTurnOutcome
	ObservedState     core.SessionState
	ObservedUpdatedAt string
	Identity          core.SubagentFinishIdentity
	Report            core.SubagentFinishedReport
}

// unansweredKeysListedInReports is the keys already named in durable finish
// reports for this parent and child.
func unansweredKeysListedInReports(connection Queryer, parent, child string) (map[string]struct{}, error) {
	// A report only counts as advice if the parent could have read it: a
	// delivery failure (including an unaccepted /clear) or an accepted
	// report the parent later discarded did not tell the parent anything,
	// so a later finish must still name those keys.
	keys, err := valuesQueryMap(connection,
		`SELECT DISTINCT keys.value
         FROM mailbox_outbox AS report
         LEFT JOIN mailbox_delivery_state AS state
           ON state.session_id = report.target_session_id
          AND state.event_key = report.event_key
         CROSS JOIN json_each(report.event_json, '$.body.report.unanswered_event_keys') AS keys
         WHERE report.target_session_id=?1
           AND report.event_key LIKE 'subagent-finished-%'
           AND json_extract(report.event_json, '$.body.report.child_session_id')=?2
           AND report.failure IS NULL
           AND state.discarded_reason IS NULL`,
		[]any{parent, child}, func(rows *sql.Rows) (string, error) {
			var key string
			err := rows.Scan(&key)
			return key, err
		})
	if err != nil {
		return nil, err
	}
	set := make(map[string]struct{}, len(keys))
	for _, key := range keys {
		set[key] = struct{}{}
	}
	return set, nil
}

// subagentFinishedEvent is the mailbox event that carries report under key.
func subagentFinishedEvent(key string, report core.SubagentFinishedReport, wake bool) (string, error) {
	event := core.MailboxEvent{
		Key:         key,
		Source:      "mjolnir",
		Wake:        wake,
		CreatedAtMs: uint64(max(core.EpochMillis(), 0)),
		Body:        core.MailboxEventBodySubagentFinished{Report: &report},
	}
	encoded, err := databaseMarshalJSON(event)
	if err != nil {
		return "", err
	}
	return string(encoded), nil
}

// LocalFinishReconcile is what a reconciliation knows about finishes the
// child's worker delivered straight to its parent, before any outbox row
// exists.
type LocalFinishReconcile struct {
	// Confirmed are children whose worker already journaled a matching
	// LocalFinishReceipt, mapped to the parent's mailbox acceptance ordinal.
	Confirmed map[string]uint64
	// PeerDeliveryPossible are children eligible for local finish delivery
	// whose parent may already have accepted the plain peer report before
	// the daemon observed LocalFinishReceipt.
	PeerDeliveryPossible map[string]struct{}
}

// EnqueueSubagentReports: the outbox rows and the report marker have one
// serialized database owner. A failed delivery is told once by its own
// notice, keyed by its request, so a later delivery cannot hide it and a
// stale or concurrent reconcile cannot tell it twice. Notices go first: a
// finish enqueued here lists the same failures, and the notice's key, not
// that listing, is what records them. A finish leaves out a failure only
// once a notice or an earlier finish that told it was accepted
// (failuresToldByAcceptedRows), so the notice enqueued beside it does not
// hide it.
func EnqueueSubagentReports(parent string, reports []SubagentFinishReport, failures []FailedDeliveryNotice) error {
	return EnqueueSubagentReportsWithLocallyReported(parent, reports, failures, LocalFinishReconcile{})
}

// EnqueueSubagentReportsWithLocallyReported is EnqueueSubagentReports for
// children whose finish the worker already delivered straight to the parent.
//
// A clean confirmed finish is recorded as an already-accepted outbox row
// (nothing pending is added), so the daemon has the parent-side receipt
// without re-sending anything. When such a finish still names unanswered
// messages, its correction needs its own key: reusing the local finish key
// would be deduplicated by the parent's relay and silently drop the
// unanswered-message details.
func EnqueueSubagentReportsWithLocallyReported(parent string, reports []SubagentFinishReport, failures []FailedDeliveryNotice, localFinishes LocalFinishReconcile) error {
	inserted, err := submitDatabaseWrite("enqueue finished child reports", func(connection *Connection) (bool, error) {
		transaction, err := connection.Begin()
		if err != nil {
			return false, err
		}
		defer transaction.Rollback()
		inserted := false
		untold, err := untoldFailedDeliveriesWith(transaction, parent, failures)
		if err != nil {
			return false, err
		}
		for _, notice := range untold {
			var pool bool
			if err := transaction.QueryRow("SELECT EXISTS(SELECT 1 FROM oracle_pool_members WHERE owner_session_id=?1 AND dispatch_key=?2)", parent, notice.RequestID).Scan(&pool); err != nil {
				return false, err
			}
			if pool {
				_, enqueued, err := settleOraclePoolMemberWith(transaction, notice.RequestID, core.OraclePoolOutcome{State: "failed", Failure: "your question was not delivered: " + core.OracleFailureSummary(notice.Report.Failure)}, poolInterrupt{})
				if err != nil {
					return false, err
				}
				inserted = inserted || enqueued
				continue
			}
			child := notice.Report.ChildSessionID
			key, err := failedDeliveryKey(parent, child, notice.RequestID)
			if err != nil {
				return false, err
			}
			event, err := subagentFinishedEvent(key, notice.Report, true)
			if err != nil {
				return false, err
			}
			enqueued, err := EnqueueTurnMailboxEventWith(transaction, key, parent, event, true)
			if err != nil {
				return false, err
			}
			inserted = enqueued.Inserted() || inserted
		}
		for _, finished := range reports {
			identity := finished.Identity
			childID := finished.Report.ChildSessionID
			var stored string
			var parkedSuppressed bool
			if err := transaction.QueryRow("SELECT record_json, parked_host_loss_suppressed FROM subagent_sessions WHERE child_session_id=?1 AND parent_session_id=?2",
				childID, parent).Scan(&stored, &parkedSuppressed); err != nil {
				return false, err
			}
			current, err := loadSessionWith(transaction, childID, configuredSessionsRoot())
			if err != nil {
				return false, err
			}
			if current == nil {
				continue
			}
			observedState, observedVersion := finished.ObservedState, finished.ObservedUpdatedAt
			hasObservation := observedState != "" || observedVersion != ""
			if observedState == "" && observedVersion == "" {
				observedState, observedVersion = current.State, current.UpdatedAt
			}
			needsEc2Gate := (hasObservation && finished.Identity.Kind == core.SubagentFinishIdentityTerminal) || observedState == core.SessionStateError || observedState == core.SessionStateLost || observedState == core.SessionStateStopped || observedState == core.SessionStateDestroyedWithDataLoss
			pending := false
			if needsEc2Gate && current.State == core.SessionStateError {
				pending, err = pendingEc2AutoResume(transaction, childID, current.UpdatedAt)
				if err != nil {
					return false, err
				}
			}
			if needsEc2Gate && !core.Ec2ShouldDeliverChildFinish(core.Ec2ChildFinishDeliveryInput{
				ObservedState: observedState, CurrentState: current.State,
				ObservedVersion: observedVersion, CurrentVersion: current.UpdatedAt,
				ParkedSuppressed: parkedSuppressed && current.State == core.SessionStateLost, PendingAutoResumeMatch: pending,
			}) {
				continue
			}
			var relation core.SubagentRecord
			if err := json.Unmarshal([]byte(stored), &relation); err != nil {
				return false, err
			}
			// Only descendants of the interrupted root have a parent inside
			// the interrupted tree. Their worker journal records the interrupt
			// before the resulting cancellation, even across daemon handoff.
			var quiet bool
			if turn := finished.CancelledTurn; turn != nil {
				quiet, err = acceptedDescendantInterrupt(transaction, childID, turn.CommandID, turn.CompletedOrdinal)
				if err != nil {
					return false, err
				}
			}
			var pool bool
			if err := transaction.QueryRow("SELECT EXISTS(SELECT 1 FROM oracle_pool_members WHERE owner_session_id=?1 AND dispatch_key=?2)", parent, relation.RequestKey).Scan(&pool); err != nil {
				return false, err
			}
			if pool {
				image := core.ChildFinishImage{ReportedFinish: relation.ReportedFinish, Newer: core.NewerFinish(relation.ReportedFinish, &identity)}
				if _, skip := core.SettlementPlanOf(&image, &identity).(core.SettlementPlanSkip); skip {
					continue
				}
				var key string
				err := transaction.QueryRow(`SELECT m.dispatch_key FROM oracle_pool_members m JOIN oracle_pool_rounds r ON r.owner_session_id=m.owner_session_id AND r.request_id=m.request_id WHERE m.owner_session_id=?1 AND r.delivered_event_key IS NULL AND m.outcome_json IS NULL AND (m.child_session_id=?2 OR m.dispatch_key=?3)`, parent, childID, relation.RequestKey).Scan(&key)
				if err != nil && !errors.Is(err, sql.ErrNoRows) {
					return false, err
				}
				if err == nil {
					outcome := core.OraclePoolOutcome{State: finished.Report.State, Truncated: finished.Report.Truncated, ReportDir: finished.Report.ReportDir, Failure: core.OracleFailureSummary(finished.Report.Failure)}
					if finished.Report.Failure == nil {
						outcome.Failure = ""
					}
					if finished.Report.Output != nil {
						outcome.Output, outcome.Truncated = core.BoundedOracleReport(*finished.Report.Output)
						outcome.Truncated = outcome.Truncated || finished.Report.Truncated
					}
					interrupt := poolInterrupt{Quiet: quiet}
					if turn := finished.CancelledTurn; turn != nil {
						interrupt.ChildID, interrupt.TurnID, interrupt.Completed = childID, turn.CommandID, turn.CompletedOrdinal
					}
					_, enqueued, err := settleOraclePoolMemberWith(transaction, key, outcome, interrupt)
					if err != nil {
						return false, err
					}
					inserted = inserted || enqueued
				}
				if err == nil || finished.Report.State != "completed" || finished.Report.Output == nil {
					relation.ReportedFinish = &identity
					encoded, err := databaseMarshalJSON(relation)
					if err != nil {
						return false, err
					}
					if _, err := transaction.Exec("UPDATE subagent_sessions SET record_json=?2 WHERE child_session_id=?1", childID, string(encoded)); err != nil {
						return false, err
					}
					continue
				}
			}
			preliminary := core.ChildFinishImage{
				Reviewer:       relation.Kind == core.SubagentKindReviewer,
				ReportedFinish: relation.ReportedFinish,
			}
			if _, skip := core.SettlementPlanOf(&preliminary, &identity).(core.SettlementPlanSkip); skip {
				continue
			}
			if relation.ReportedFinish != nil {
				told, err := toldByFoldedMarker(transaction, parent, childID, relation.ReportedFinish, &identity)
				if err != nil {
					return false, err
				}
				preliminary.Folded = told
			}
			if _, skip := core.SettlementPlanOf(&preliminary, &identity).(core.SettlementPlanSkip); skip {
				continue
			}
			// A report only counts as advice if the parent could have read
			// it, and this filtering decides whether a locally delivered
			// finish still needs a correction at all, so it runs before the
			// event key is chosen.
			previouslyAdvised, err := unansweredKeysListedInReports(transaction, parent, childID)
			if err != nil {
				return false, err
			}
			report := finished.Report
			// Fresh slices: the caller's report keeps its own.
			report.UnansweredEventKeys = nil
			for _, key := range finished.Report.UnansweredEventKeys {
				if _, advised := previouslyAdvised[key]; !advised {
					report.UnansweredEventKeys = append(report.UnansweredEventKeys, key)
				}
			}
			// A child's delivery list is cumulative, so without this an old
			// failure would be listed again in every later finish (#1924).
			deliveries := make([]map[string]any, len(finished.Report.MessageDeliveries))
			var failed []string
			for i, delivery := range finished.Report.MessageDeliveries {
				_ = json.Unmarshal(delivery, &deliveries[i])
				status, _ := deliveries[i]["status"].(string)
				request, isRequest := deliveries[i]["request_id"].(string)
				if status == "failed" && isRequest && !slices.Contains(failed, request) {
					failed = append(failed, request)
				}
			}
			toldFailures, err := failuresToldByAcceptedRows(transaction, parent, childID, failed)
			if err != nil {
				return false, err
			}
			report.MessageDeliveries = nil
			for i, delivery := range finished.Report.MessageDeliveries {
				object := deliveries[i]
				status, isStatus := object["status"].(string)
				eventKey, isKey := object["event_key"].(string)
				_, advised := previouslyAdvised[eventKey]
				if isStatus && status == "unanswered" && isKey && advised {
					continue
				}
				request, isRequest := object["request_id"].(string)
				if _, told := toldFailures[request]; isStatus && status == "failed" && isRequest && told {
					continue
				}
				report.MessageDeliveries = append(report.MessageDeliveries, delivery)
			}
			plainKey := SubagentReportKey(parent, childID, &identity)
			correctionKey := core.SubagentUnansweredCorrectionKey(parent, childID, &identity)
			var plainExists, correctionExists bool
			if err := transaction.QueryRow("SELECT EXISTS(SELECT 1 FROM mailbox_outbox WHERE event_key=?1), EXISTS(SELECT 1 FROM mailbox_outbox WHERE event_key=?2)",
				plainKey, correctionKey).Scan(&plainExists, &correctionExists); err != nil {
				return false, err
			}
			image := core.ChildFinishImage{
				Newer:            core.NewerFinish(relation.ReportedFinish, &identity),
				PlainExists:      plainExists,
				CorrectionExists: correctionExists,
				Unanswered:       len(report.UnansweredEventKeys) != 0,
				PlainKey:         plainKey,
				CorrectionKey:    correctionKey,
			}
			if ordinal, confirmed := localFinishes.Confirmed[childID]; confirmed {
				image.ConfirmedOrdinal = &ordinal
			}
			_, image.PeerPossible = localFinishes.PeerDeliveryPossible[childID]
			var key string
			switch plan := core.SettlementPlanOf(&image, &identity).(type) {
			case core.SettlementPlanInsertAccepted:
				key = image.PlainKey
				// The peer delivery carried an empty delivery list, so the
				// local report must not claim any message delivery as told
				// to the parent.
				report.MessageDeliveries = []json.RawMessage{}
				event, err := subagentFinishedEvent(key, report, true)
				if err != nil {
					return false, err
				}
				decision := core.ApplyRow(&core.OutboxRow{}, core.RowEventPeerAccepted{
					CommandID: core.MailboxCommandID(key),
					Ordinal:   plan.Ordinal,
				})
				accepted, ok := decision.(core.RowDecisionAccepted)
				if !ok {
					return false, errors.New("peer acceptance was not accepted by the mailbox machine")
				}
				if accepted.Ordinal > math.MaxInt64 {
					return false, errors.New("parent acceptance ordinal exceeds the store's range")
				}
				now := core.FormatChronoRFC3339(time.Now())
				// The parent accepted this event through its peer socket; an
				// already-accepted row gives the daemon the receipt without
				// making anything pending for the outbox drainer.
				if _, err := transaction.Exec(`INSERT INTO mailbox_outbox(
                         event_key, target_session_id, event_json, wake, unpark,
                         created_at, accepted_at, accepted_command_id,
                         accepted_ordinal, failure
                     ) VALUES (?1, ?2, ?3, 1, 0, ?4, ?4, ?5, ?6, NULL)
                     ON CONFLICT(event_key) DO NOTHING`,
					key, parent, event, now, accepted.CommandID, int64(accepted.Ordinal)); err != nil {
					return false, err
				}
				relation.ReportedFinish = &identity
				encoded, err := databaseMarshalJSON(relation)
				if err != nil {
					return false, err
				}
				if _, err := transaction.Exec("UPDATE subagent_sessions SET record_json=?2 WHERE child_session_id=?1",
					relation.ChildSessionID, string(encoded)); err != nil {
					return false, err
				}
				continue
			case core.SettlementPlanInsertPending:
				key = plan.Key
			case core.SettlementPlanSkip:
				continue
			}
			wake := !quiet
			event, err := subagentFinishedEvent(key, report, wake)
			if err != nil {
				return false, err
			}
			if _, err := EnqueueTurnMailboxEventWith(transaction, key, parent, event, wake); err != nil {
				return false, err
			}
			inserted = true
			relation.ReportedFinish = &identity
			encoded, err := databaseMarshalJSON(relation)
			if err != nil {
				return false, err
			}
			if _, err := transaction.Exec("UPDATE subagent_sessions SET record_json=?2 WHERE child_session_id=?1",
				relation.ChildSessionID, string(encoded)); err != nil {
				return false, err
			}
		}
		return inserted, transaction.Commit()
	})
	if err != nil {
		return err
	}
	if inserted {
		NotifyMailboxTargetChanged(parent)
	}
	return nil
}

// ReportMail is where the parent's copy of a child's latest report stands in
// the mailbox outbox: the event key and the journal ordinal at which the
// parent's worker accepted it, once it has.
type ReportMail struct {
	Key             string
	AcceptedOrdinal *uint64
}

// AcceptedReportFacts returns observations already sent to the parent in
// accepted finish reports. Each candidate key names its expected child.
// Oracle answers do not render facts.
func AcceptedReportFacts(parent string, childByKey map[string]string) (map[string][]core.WorkFacts, error) {
	if len(childByKey) == 0 {
		return nil, nil
	}
	keys := slices.Collect(maps.Keys(childByKey))
	encoded, err := databaseMarshalJSON(keys)
	if err != nil {
		return nil, err
	}
	conn, err := openReader(DatabasePath())
	if err != nil {
		return nil, err
	}
	defer conn.Close()

	type report struct{ key, child, facts string }
	reports, err := valuesQueryMap(conn, `SELECT event_key,
           json_extract(event_json, '$.body.report.child_session_id'),
           json_extract(event_json, '$.body.report.facts')
         FROM mailbox_outbox
         WHERE target_session_id = ?1
           AND event_key IN (SELECT value FROM json_each(?2))
           AND json_type(event_json, '$.body.report.child_session_id') = 'text'
           AND json_type(event_json, '$.body.report.facts') = 'object'
           AND IFNULL(json_extract(event_json, '$.body.report.oracle'), 0) = 0`,
		[]any{parent, string(encoded)}, func(rows *sql.Rows) (report, error) {
			var r report
			err := rows.Scan(&r.key, &r.child, &r.facts)
			return r, err
		})
	if err != nil {
		return nil, err
	}
	accepted, err := mailboxAcceptedKeysWith(conn, parent, keys)
	if err != nil {
		return nil, err
	}
	byChild := make(map[string][]core.WorkFacts)
	for _, r := range reports {
		if _, ok := accepted[r.key]; !ok || r.child != childByKey[r.key] {
			continue
		}
		var facts core.WorkFacts
		if err := json.Unmarshal([]byte(r.facts), &facts); err != nil {
			return nil, fmt.Errorf("decode facts in report %s: %w", r.key, err)
		}
		byChild[r.child] = append(byChild[r.child], facts)
	}
	return byChild, nil
}

// LoadReportMail is nil when no report was enqueued for the child's latest
// finish.
func LoadReportMail(parent, child string) (*ReportMail, error) {
	relation, err := LoadSubagent(child)
	if err != nil {
		return nil, err
	}
	if relation == nil || relation.ReportedFinish == nil {
		return nil, nil
	}
	connection, err := openReader(DatabasePath())
	if err != nil {
		return nil, err
	}
	defer connection.Close()
	// A correction takes precedence when both rows somehow exist for this
	// finish; the key is derived, so no extra record state is needed.
	for _, key := range []string{
		core.SubagentUnansweredCorrectionKey(parent, child, relation.ReportedFinish),
		SubagentReportKey(parent, child, relation.ReportedFinish),
	} {
		var accepted *int64
		err := connection.QueryRow("SELECT accepted_ordinal FROM mailbox_outbox WHERE event_key=?1", key).Scan(&accepted)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, err
		}
		mail := &ReportMail{Key: key}
		if accepted != nil && *accepted >= 0 {
			ordinal := uint64(*accepted)
			mail.AcceptedOrdinal = &ordinal
		}
		return mail, nil
	}
	return nil, nil
}

// SubagentReportKey is core.SubagentReportKey, re-exported as Rust's store
// does.
func SubagentReportKey(parent, child string, identity *core.SubagentFinishIdentity) string {
	return core.SubagentReportKey(parent, child, identity)
}

// failedDeliveryKey is one key per failed request (core.FailedDeliveryKey).
func failedDeliveryKey(parent, child, requestID string) (string, error) {
	return core.FailedDeliveryKey(parent, child, requestID)
}

// RetireLegacyWait moves old wait-owned reports to the mailbox and durably
// replaces its answer. The compatibility result remains replayable until
// worker acknowledgement.
func RetireLegacyWait(parent, request string) (*StoredDelegationResult, error) {
	retired, err := submitDatabaseWrite("retire legacy wait", func(connection *Connection) (*StoredDelegationResult, error) {
		transaction, err := connection.Begin()
		if err != nil {
			return nil, err
		}
		defer transaction.Rollback()
		var preparedText string
		var resultText *string
		err = transaction.QueryRow("SELECT prepared_json, result_json FROM delegation_effects WHERE parent_session_id=?1 AND request_id=?2",
			parent, request).Scan(&preparedText, &resultText)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		var prepared PreparedDelegation
		if err := json.Unmarshal([]byte(preparedText), &prepared); err != nil {
			return nil, err
		}
		switch prepared.Request.Action.(type) {
		case core.SubagentToolActionLegacyWaitAgents, core.SubagentToolActionLegacyAwaitChildren:
		default:
			return nil, nil
		}
		if resultText == nil {
			return nil, nil
		}
		stored, err := decodeStoredResult(*resultText)
		if err != nil {
			return nil, err
		}
		if len(stored.ReportedFinishes) > 0 {
			payload, err := jsonvalue.Parse([]byte(stored.Result.Message))
			if err != nil {
				return nil, err
			}
			finishes := stored.ReportedFinishes
			stored.ReportedFinishes = nil
			for _, finished := range finishes {
				child, identity := finished.Child, finished.Identity
				relationText, err := environmentOptionalString(transaction,
					"SELECT record_json FROM subagent_sessions WHERE child_session_id=?1 AND parent_session_id=?2", child, parent)
				if err != nil {
					return nil, err
				}
				if relationText == nil {
					continue
				}
				var relation core.SubagentRecord
				if err := json.Unmarshal([]byte(*relationText), &relation); err != nil {
					return nil, err
				}
				if relation.ReportedFinish == nil || !reflect.DeepEqual(*relation.ReportedFinish, identity) {
					continue
				}
				var entry jsonvalue.Object
				agentsValue, _ := jsonValueGet(payload, "agents")
				if agents, ok := agentsValue.([]any); ok {
					for _, candidate := range agents {
						if id, _ := jsonValueGet(candidate, "child_session_id"); id == child {
							entry = candidate.(jsonvalue.Object).Clone()
							break
						}
					}
				}
				if entry == nil {
					return nil, errors.New("legacy wait is missing its marked child report")
				}
				// Name the child as the session list does now; a child
				// whose record is gone keeps the task name.
				var title string
				var titleOverride, acpTitle *string
				err = transaction.QueryRow(`SELECT title, session_title_override, acp_session_title
                             FROM sessions WHERE session_id=?1`, child).Scan(&title, &titleOverride, &acpTitle)
				switch {
				case err == nil:
					entry.Set("child_name", core.BoundedOneLine(
						core.ListedSessionTitle(child, title, titleOverride, acpTitle), core.MessageNameChars))
				case !errors.Is(err, sql.ErrNoRows):
					return nil, err
				}
				entry.Set("task_name", relation.TaskName)
				var report core.SubagentFinishedReport
				if err := jsonValueDecode(entry, &report); err != nil {
					return nil, err
				}
				key := SubagentReportKey(parent, child, &identity)
				var exists bool
				if err := transaction.QueryRow("SELECT EXISTS(SELECT 1 FROM mailbox_outbox WHERE event_key=?1)", key).Scan(&exists); err != nil {
					return nil, err
				}
				if exists {
					continue
				}
				// The old model may have seen this report before an
				// acknowledgement was lost. Deliver it again rather than
				// risk losing it on upgrade.
				event, err := subagentFinishedEvent(key, report, true)
				if err != nil {
					return nil, err
				}
				if _, err := EnqueueTurnMailboxEventWith(transaction, key, parent, event, true); err != nil {
					return nil, err
				}
			}
		}
		stored.Result.IsError = false
		message, err := databaseMarshalJSON(struct {
			Status     string `json:"status"`
			NextAction string `json:"next_action"`
		}{"reports_arrive_as_messages", core.ReportNotificationNextAction})
		if err != nil {
			return nil, err
		}
		stored.Result.Message = string(message)
		encoded, err := databaseMarshalJSON(stored)
		if err != nil {
			return nil, err
		}
		if _, err := transaction.Exec("UPDATE delegation_effects SET phase='result', result_json=?3 WHERE parent_session_id=?1 AND request_id=?2",
			parent, request, string(encoded)); err != nil {
			return nil, err
		}
		if err := transaction.Commit(); err != nil {
			return nil, err
		}
		return &stored, nil
	})
	if err != nil {
		return nil, err
	}
	if retired != nil {
		NotifyMailboxTargetChanged(parent)
	}
	return retired, nil
}

// AcknowledgeDelegation: the parent has its result, so the record has done
// its one job: making a replayed request return the same outcome instead of
// running again.
func AcknowledgeDelegation(parent, request string) error {
	_, err := submitDatabaseWrite("acknowledge delegation", func(connection *Connection) (struct{}, error) {
		_, err := connection.Exec("DELETE FROM delegation_effects WHERE parent_session_id=?1 AND request_id=?2 AND result_json IS NOT NULL",
			parent, request)
		return struct{}{}, err
	})
	return err
}

// PruneAcknowledgedDelegations removes acknowledged records from builds that
// kept them after the parent had its result. Nothing reads them; run once at
// daemon start.
func PruneAcknowledgedDelegations() error {
	_, err := submitDatabaseWrite("prune acknowledged delegations", func(connection *Connection) (struct{}, error) {
		_, err := connection.Exec("DELETE FROM delegation_effects WHERE phase='acknowledged'")
		return struct{}{}, err
	})
	return err
}
