// Port of mj-store/src/database/delegation.rs.

// Durable effect identity is independent of the worker's pending request
// queue.

package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"reflect"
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
	ProfileID string  `json:"profile_id"`
	Model     string  `json:"model"`
	Effort    *string `json:"effort"`
	FastMode  bool    `json:"fast_mode"`
	Prompt    string  `json:"prompt"`
}

// UnmarshalJSON requires every member but effort, as serde does.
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

func DelegationDelivering(parent, request string) error {
	_, err := submitDatabaseWrite("deliver delegation effect", func(connection *Connection) (struct{}, error) {
		_, err := connection.Exec("UPDATE delegation_effects SET phase='delivering' WHERE parent_session_id=?1 AND request_id=?2 AND result_json IS NULL",
			parent, request)
		return struct{}{}, err
	})
	return err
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
	listedByChild := map[string]failedDeliveryListing{}
	untold := make([]FailedDeliveryNotice, 0, len(notices))
	for _, notice := range notices {
		child := notice.Report.ChildSessionID
		listing, ok := listedByChild[child]
		if !ok {
			var err error
			listing, err = loadFailedDeliveryListing(connection, parent, child, false)
			if err != nil {
				return nil, err
			}
			listedByChild[child] = listing
		}
		told, err := failedDeliveryTold(connection, parent, child, notice.RequestID, listing, false)
		if err != nil {
			return nil, err
		}
		if !told {
			untold = append(untold, notice)
		}
	}
	return untold, nil
}

// failedDeliveryListing is one child's cached failuresListedInReports
// result: told when that listing does not apply at all, otherwise the
// failed requests the child's reports listed.
type failedDeliveryListing struct {
	told     bool
	requests map[string]struct{}
}

func loadFailedDeliveryListing(connection Queryer, parent, child string, readableOnly bool) (failedDeliveryListing, error) {
	requests, applies, err := failuresListedInReports(connection, parent, child, readableOnly)
	if err != nil {
		return failedDeliveryListing{}, err
	}
	return failedDeliveryListing{told: !applies, requests: requests}, nil
}

// failedDeliveryTold reports whether the parent has already been told of
// child's failed requestID: its notice row tells it, the listing does not
// apply, or a report listed the request as failed. This is the one owner
// of that rule, for failed-delivery notices and for finish reports alike.
//
// readableOnly splits the two callers. False is the notice path: a row in
// any state counts, because EnqueueMailboxEventWith under the same key is
// a no-op on a failed or discarded row (and refuses a rebuilt body that
// differs), so a failed or discarded notice is never resent that way.
// True is the finish-report filter: only a row the parent could have read
// counts — eligible the same way unansweredKeysListedInReports decides
// (failure IS NULL and not discarded) — for both the notice row and the
// listing, so a report never strips a failure the parent never saw.
func failedDeliveryTold(connection Queryer, parent, child, requestID string, listing failedDeliveryListing, readableOnly bool) (bool, error) {
	key, err := failedDeliveryKey(parent, child, requestID)
	if err != nil {
		return false, err
	}
	query := "SELECT EXISTS(SELECT 1 FROM mailbox_outbox WHERE event_key=?1)"
	if readableOnly {
		query = `SELECT EXISTS(SELECT 1 FROM mailbox_outbox AS existing
         LEFT JOIN mailbox_delivery_state AS state
           ON state.session_id = existing.target_session_id
          AND state.event_key = existing.event_key
         WHERE existing.event_key=?1
           AND existing.failure IS NULL
           AND state.discarded_reason IS NULL)`
	}
	var exists bool
	if err := connection.QueryRow(query, key).Scan(&exists); err != nil {
		return false, err
	}
	if exists || listing.told {
		return true, nil
	}
	_, listed := listing.requests[requestID]
	return listed, nil
}

// failuresListedInReports is the failed requests that child's reports to
// parent listed as failed; false when the parent has nothing to be told of
// its messages to child. readableOnly counts only reports the parent could
// have read (see failedDeliveryTold).
func failuresListedInReports(connection Queryer, parent, child string, readableOnly bool) (map[string]struct{}, bool, error) {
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
	from := `mailbox_outbox AS report,
              json_each(report.event_json, '$.body.report.message_deliveries') AS delivery`
	eligible := ""
	if readableOnly {
		from = `mailbox_outbox AS report
         LEFT JOIN mailbox_delivery_state AS state
           ON state.session_id = report.target_session_id
          AND state.event_key = report.event_key,
              json_each(report.event_json, '$.body.report.message_deliveries') AS delivery`
		eligible = `
           AND report.failure IS NULL
           AND state.discarded_reason IS NULL`
	}
	rows, err := connection.Query(`SELECT DISTINCT json_extract(delivery.value, '$.request_id')
         FROM `+from+`
         WHERE report.target_session_id = ?1
           AND report.event_key LIKE 'subagent-finished-%'
           AND json_extract(report.event_json, '$.body.report.child_session_id') = ?2
           AND IFNULL(json_extract(report.event_json, '$.body.report.oracle'), 0) = 0`+eligible+`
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

// SubagentFinishReport is one finished child's report for
// EnqueueSubagentReports, with the finish identity it tells.
type SubagentFinishReport struct {
	Identity core.SubagentFinishIdentity
	Report   core.SubagentFinishedReport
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
func subagentFinishedEvent(key string, report core.SubagentFinishedReport) (string, error) {
	event := core.MailboxEvent{
		Key:         key,
		Source:      "mjolnir",
		Wake:        true,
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
// stale or concurrent reconcile cannot tell it twice. Notices go first, so
// a failure told by its notice in this transaction is not listed again in
// the finish report either; the notice's key, not that listing, records it.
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
			child := notice.Report.ChildSessionID
			key, err := failedDeliveryKey(parent, child, notice.RequestID)
			if err != nil {
				return false, err
			}
			event, err := subagentFinishedEvent(key, notice.Report)
			if err != nil {
				return false, err
			}
			enqueued, err := EnqueueMailboxEventWith(transaction, key, parent, event, true, false)
			if err != nil {
				return false, err
			}
			inserted = enqueued.Inserted() || inserted
		}
		for _, finished := range reports {
			identity := finished.Identity
			childID := finished.Report.ChildSessionID
			var stored string
			if err := transaction.QueryRow("SELECT record_json FROM subagent_sessions WHERE child_session_id=?1 AND parent_session_id=?2",
				childID, parent).Scan(&stored); err != nil {
				return false, err
			}
			var relation core.SubagentRecord
			if err := json.Unmarshal([]byte(stored), &relation); err != nil {
				return false, err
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
			report.MessageDeliveries = nil
			// Drop failures the parent was already told of, so a child's
			// cumulative delivery list cannot replay an old failure in
			// every later finish. Only a row the parent could have read
			// counts (readableOnly, as for unanswered keys above): a
			// failed or discarded telling row leaves the failure listed
			// here. The listing is loaded lazily, once per report, so a
			// failure an earlier report in this transaction listed is
			// told here too, as is one whose notice row the notices
			// above enqueued in this transaction: that notice event
			// still reaches the parent, so listing the failure in this
			// report as well would only repeat it.
			var listing failedDeliveryListing
			listingLoaded := false
			for _, delivery := range finished.Report.MessageDeliveries {
				var object map[string]any
				_ = json.Unmarshal(delivery, &object)
				status, isStatus := object["status"].(string)
				eventKey, isKey := object["event_key"].(string)
				_, advised := previouslyAdvised[eventKey]
				if isStatus && status == "failed" {
					if requestID, isRequest := object["request_id"].(string); isRequest {
						if !listingLoaded {
							var err error
							listing, err = loadFailedDeliveryListing(transaction, parent, childID, true)
							if err != nil {
								return false, err
							}
							listingLoaded = true
						}
						told, err := failedDeliveryTold(transaction, parent, childID, requestID, listing, true)
						if err != nil {
							return false, err
						}
						if told {
							continue
						}
					}
				}
				if !(isStatus && status == "unanswered") || !isKey || !advised {
					report.MessageDeliveries = append(report.MessageDeliveries, delivery)
				}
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
				event, err := subagentFinishedEvent(key, report)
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
			event, err := subagentFinishedEvent(key, report)
			if err != nil {
				return false, err
			}
			if _, err := EnqueueMailboxEventWith(transaction, key, parent, event, true, false); err != nil {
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
		NotifyMailboxOutboxChanged()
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

// ChildHasUndeliveredMail reports whether the parent has put a message
// (subagent-message-<request>) into the child's mailbox that the child's
// worker has not accepted yet. A park that stopped the worker under it would
// drop the child's next task.
func ChildHasUndeliveredMail(child string) (bool, error) {
	connection, err := openReader(DatabasePath())
	if err != nil {
		return false, err
	}
	defer connection.Close()
	var undelivered bool
	err = connection.QueryRow(`SELECT EXISTS(SELECT 1 FROM mailbox_outbox
         WHERE target_session_id=?1 AND accepted_at IS NULL
           AND event_key LIKE 'subagent-message-%')`, child).Scan(&undelivered)
	return undelivered, err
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
				event, err := subagentFinishedEvent(key, report)
				if err != nil {
					return nil, err
				}
				if _, err := EnqueueMailboxEventWith(transaction, key, parent, event, true, false); err != nil {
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
		NotifyMailboxOutboxChanged()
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
