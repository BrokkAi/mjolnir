package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

type OraclePoolMember struct {
	Ordinal        int
	Choice         core.SubagentChoice
	DispatchKey    string
	ChildSessionID *string
	OutcomeJSON    *string
}

type OraclePoolRound struct {
	OwnerSessionID    string
	RequestID         string
	DeliveredEventKey *string
	Members           []OraclePoolMember
}

type OraclePoolMemberSettled struct{}

func (OraclePoolMemberSettled) Error() string { return "oracle pool member has already settled" }

type OraclePoolRoundOpen struct{ RequestID string }

func (e OraclePoolRoundOpen) Error() string {
	return "The oracles are still answering your previous question. Their combined answer arrives as a Mjolnir message; ask again after it arrives."
}

func readOraclePoolRound(tx Queryer, owner, request string) (OraclePoolRound, bool, error) {
	round := OraclePoolRound{OwnerSessionID: owner, RequestID: request}
	err := tx.QueryRow("SELECT delivered_event_key FROM oracle_pool_rounds WHERE owner_session_id=?1 AND request_id=?2", owner, request).Scan(&round.DeliveredEventKey)
	if errors.Is(err, sql.ErrNoRows) {
		return round, false, nil
	}
	if err != nil {
		return round, false, err
	}
	rows, err := tx.Query("SELECT ordinal, choice_json, dispatch_key, child_session_id, outcome_json FROM oracle_pool_members WHERE owner_session_id=?1 AND request_id=?2 ORDER BY ordinal", owner, request)
	if err != nil {
		return round, false, err
	}
	defer rows.Close()
	for rows.Next() {
		var member OraclePoolMember
		var choice string
		if err := rows.Scan(&member.Ordinal, &choice, &member.DispatchKey, &member.ChildSessionID, &member.OutcomeJSON); err != nil {
			return round, false, err
		}
		if err := json.Unmarshal([]byte(choice), &member.Choice); err != nil {
			return round, false, err
		}
		round.Members = append(round.Members, member)
	}
	return round, true, rows.Err()
}

type openedOraclePoolRound struct {
	round   OraclePoolRound
	created bool
}

func OpenOraclePoolRound(owner, request string, choices []core.SubagentChoice) (OraclePoolRound, bool, error) {
	result, err := submitDatabaseWrite("open oracle pool round", func(connection *Connection) (openedOraclePoolRound, error) {
		tx, err := connection.BeginWith(TransactionImmediate)
		if err != nil {
			return openedOraclePoolRound{}, err
		}
		defer tx.Rollback()
		existing, found, err := readOraclePoolRound(tx, owner, request)
		if err != nil {
			return openedOraclePoolRound{}, err
		}
		if found {
			return openedOraclePoolRound{round: existing}, nil
		}
		var open string
		err = tx.QueryRow("SELECT request_id FROM oracle_pool_rounds WHERE owner_session_id=?1 AND delivered_event_key IS NULL", owner).Scan(&open)
		if err == nil {
			return openedOraclePoolRound{}, OraclePoolRoundOpen{RequestID: open}
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return openedOraclePoolRound{}, err
		}
		if _, err := tx.Exec("INSERT INTO oracle_pool_rounds(owner_session_id, request_id, created_at_ms) VALUES (?1, ?2, ?3)", owner, request, core.EpochMillis()); err != nil {
			return openedOraclePoolRound{}, err
		}
		for i, choice := range choices {
			encoded, err := json.Marshal(choice)
			if err != nil {
				return openedOraclePoolRound{}, err
			}
			if _, err := tx.Exec("INSERT INTO oracle_pool_members(owner_session_id, request_id, ordinal, choice_json, dispatch_key) VALUES (?1, ?2, ?3, ?4, ?5)", owner, request, i+1, string(encoded), core.OraclePoolDispatchKey(owner, request, i+1)); err != nil {
				return openedOraclePoolRound{}, err
			}
		}
		round, _, err := readOraclePoolRound(tx, owner, request)
		if err != nil {
			return openedOraclePoolRound{}, err
		}
		if err := tx.Commit(); err != nil {
			return openedOraclePoolRound{}, err
		}
		return openedOraclePoolRound{round: round, created: true}, nil
	})
	return result.round, result.created, err
}

func BindOraclePoolMember(dispatchKey, childID string) error {
	_, err := submitDatabaseWrite("bind oracle pool member", func(connection *Connection) (unitResult, error) {
		result, err := connection.Exec("UPDATE oracle_pool_members SET child_session_id=?2 WHERE dispatch_key=?1 AND outcome_json IS NULL AND (child_session_id IS NULL OR child_session_id=?2) AND EXISTS (SELECT 1 FROM oracle_pool_rounds r WHERE r.owner_session_id=oracle_pool_members.owner_session_id AND r.request_id=oracle_pool_members.request_id AND r.delivered_event_key IS NULL)", dispatchKey, childID)
		if err != nil {
			return unitResult{}, err
		}
		count, err := result.RowsAffected()
		if err != nil {
			return unitResult{}, err
		}
		if count != 1 {
			var settled bool
			if err := connection.QueryRow("SELECT outcome_json IS NOT NULL FROM oracle_pool_members WHERE dispatch_key=?1", dispatchKey).Scan(&settled); err != nil {
				return unitResult{}, err
			}
			if settled {
				return unitResult{}, OraclePoolMemberSettled{}
			}
			return unitResult{}, fmt.Errorf("oracle pool member %s is already bound to a different child", dispatchKey)
		}
		return unitResult{}, nil
	})
	return err
}

// settleOraclePoolMemberWith stores the first outcome and delivers the combined
// event atomically with the final settlement.
func settleOraclePoolMemberWith(tx Queryer, key string, outcome core.OraclePoolOutcome) (string, bool, error) {
	encoded, err := json.Marshal(outcome)
	if err != nil {
		return "", false, err
	}
	var owner, request string
	err = tx.QueryRow("SELECT owner_session_id, request_id FROM oracle_pool_members WHERE dispatch_key=?1", key).Scan(&owner, &request)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	if _, err := tx.Exec("UPDATE oracle_pool_members SET outcome_json=?2 WHERE dispatch_key=?1 AND outcome_json IS NULL", key, string(encoded)); err != nil {
		return "", false, err
	}
	round, found, err := readOraclePoolRound(tx, owner, request)
	if err != nil || !found {
		return "", false, err
	}
	if round.DeliveredEventKey != nil {
		return owner, false, nil
	}
	var outcomes []core.OraclePoolOutcome
	for _, member := range round.Members {
		if member.OutcomeJSON == nil {
			return owner, false, nil
		}
		var item core.OraclePoolOutcome
		if err := json.Unmarshal([]byte(*member.OutcomeJSON), &item); err != nil {
			return "", false, err
		}
		item.Choice = member.Choice
		outcomes = append(outcomes, item)
	}
	if len(round.Members) == 0 {
		return "", false, errors.New("oracle pool round has no members")
	}
	eventKey := "oracle-pool-" + round.Members[0].DispatchKey
	event := core.MailboxEvent{Key: eventKey, Source: "mjolnir", Wake: true, CreatedAtMs: uint64(max(core.EpochMillis(), 0)), Body: core.MailboxEventBodyPlainText{Text: core.DescribeOraclePoolAnswers(outcomes)}}
	data, err := databaseMarshalJSON(event)
	if err != nil {
		return "", false, err
	}
	result, err := EnqueueMailboxEventWith(tx, eventKey, owner, string(data), true, false)
	if err != nil {
		return "", false, err
	}
	switch result.(type) {
	case EnqueuedInserted, EnqueuedAlreadyQueued:
	default:
		return "", false, fmt.Errorf("could not enqueue oracle pool answer: %T", result)
	}
	if _, err := tx.Exec("UPDATE oracle_pool_rounds SET delivered_event_key=?3 WHERE owner_session_id=?1 AND request_id=?2 AND delivered_event_key IS NULL", owner, request, eventKey); err != nil {
		return "", false, err
	}
	return owner, result.Inserted(), nil
}

func SettleOraclePoolMember(key string, outcome core.OraclePoolOutcome) error {
	type settlement struct {
		owner    string
		inserted bool
	}
	result, err := submitDatabaseWrite("settle oracle pool member", func(connection *Connection) (settlement, error) {
		tx, err := connection.BeginWith(TransactionImmediate)
		if err != nil {
			return settlement{}, err
		}
		defer tx.Rollback()
		owner, inserted, err := settleOraclePoolMemberWith(tx, key, outcome)
		if err != nil {
			return settlement{}, err
		}
		return settlement{owner, inserted}, tx.Commit()
	})
	if err == nil && result.inserted {
		NotifyMailboxTargetChanged(result.owner)
	}
	return err
}

func LoadOraclePoolRound(owner, request string) (OraclePoolRound, bool, error) {
	connection, done, err := openReadSnapshot(DatabasePath())
	if err != nil {
		return OraclePoolRound{}, false, err
	}
	defer done()
	return readOraclePoolRound(connection, owner, request)
}

// OraclePoolChildren returns the owner's pooled relations and marks those
// retired by an earlier non-answer. Choices are their configured choices.
type OraclePoolChild struct {
	Relation core.SubagentRecord
	Choice   core.SubagentChoice
	Retired  bool
}

func OraclePoolChildren(owner string) ([]OraclePoolChild, error) {
	connection, done, err := openReadSnapshot(DatabasePath())
	if err != nil {
		return nil, err
	}
	defer done()
	rows, err := connection.Query(`SELECT s.record_json, m.choice_json,
 EXISTS(SELECT 1 FROM oracle_pool_members prior
        WHERE prior.owner_session_id=m.owner_session_id
          AND (prior.child_session_id=s.child_session_id OR prior.dispatch_key=m.dispatch_key)
          AND prior.outcome_json IS NOT NULL
          AND json_extract(prior.outcome_json, '$.state') <> 'completed')
 FROM subagent_sessions s JOIN oracle_pool_members m
 ON m.owner_session_id=s.parent_session_id AND s.request_key='oracle:' || m.dispatch_key
 WHERE s.parent_session_id=?1 ORDER BY m.rowid`, owner)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var children []OraclePoolChild
	for rows.Next() {
		var child OraclePoolChild
		var record, choice string
		if err := rows.Scan(&record, &choice, &child.Retired); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(record), &child.Relation); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(choice), &child.Choice); err != nil {
			return nil, err
		}
		children = append(children, child)
	}
	return children, rows.Err()
}

// oraclePoolLossWith runs inside the child's state or deletion transaction.
// Deletion preserves an identifiable handback before its rows disappear.
func oraclePoolLossWith(tx Queryer, childID string, deleting bool) error {
	var key string
	err := tx.QueryRow(`SELECT m.dispatch_key FROM oracle_pool_members m
JOIN oracle_pool_rounds r ON r.owner_session_id=m.owner_session_id AND r.request_id=m.request_id
JOIN subagent_sessions s ON s.parent_session_id=m.owner_session_id AND s.child_session_id=?1
WHERE r.delivered_event_key IS NULL AND m.outcome_json IS NULL
AND (m.child_session_id=?1 OR s.request_key='oracle:' || m.dispatch_key)`, childID).Scan(&key)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	var command, message, reportDir *string
	err = tx.QueryRow("SELECT handback_command_id, handback_message, report_dir FROM subagent_handbacks WHERE child_session_id=?1", childID).Scan(&command, &message, &reportDir)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	current := false
	if command != nil && message != nil {
		current = core.ReportAnswers(*command, core.GeneratedPromptSubagentInputID(key))
		if !current {
			var carrier *string
			err := tx.QueryRow("SELECT carrier_command_id FROM mailbox_delivery_state WHERE session_id=?1 AND event_key=?2", childID, core.ParentMessageEventKey(key)).Scan(&carrier)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			current = carrier != nil && core.ReportAnswers(*command, *carrier)
		}
		if !current {
			var earlier bool
			if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM oracle_pool_members WHERE (child_session_id=?1 OR EXISTS (SELECT 1 FROM subagent_sessions s WHERE s.child_session_id=?1 AND s.parent_session_id=oracle_pool_members.owner_session_id AND s.request_key='oracle:' || oracle_pool_members.dispatch_key)) AND dispatch_key<>?2 AND outcome_json IS NOT NULL)`, childID, key).Scan(&earlier); err != nil {
				return err
			}
			current = !earlier
		}
	}
	if current && !deleting {
		return nil
	}
	outcome := core.OraclePoolOutcome{State: "failed", Failure: "the oracle stopped"}
	if current {
		outcome.State = "completed"
		outcome.Output, outcome.Truncated = core.BoundedOracleReport(*message)
		outcome.ReportDir = reportDir
		outcome.Failure = ""
	}
	_, _, err = settleOraclePoolMemberWith(tx, key, outcome)
	return err
}

func OpenOraclePoolRounds() ([]OraclePoolRound, error) {
	connection, done, err := openReadSnapshot(DatabasePath())
	if err != nil {
		return nil, err
	}
	defer done()
	type identity struct{ owner, request string }
	rows, err := connection.Query("SELECT owner_session_id, request_id FROM oracle_pool_rounds WHERE delivered_event_key IS NULL ORDER BY created_at_ms")
	if err != nil {
		return nil, err
	}
	var ids []identity
	for rows.Next() {
		var id identity
		if err := rows.Scan(&id.owner, &id.request); err != nil {
			rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	var rounds []OraclePoolRound
	for _, id := range ids {
		round, found, err := readOraclePoolRound(connection, id.owner, id.request)
		if err != nil {
			return nil, err
		}
		if found {
			rounds = append(rounds, round)
		}
	}
	return rounds, nil
}

func SettleOraclePoolLoss(childID string) error {
	_, err := submitDatabaseWrite("settle stopped oracle pool member", func(connection *Connection) (unitResult, error) {
		tx, err := connection.BeginWith(TransactionImmediate)
		if err != nil {
			return unitResult{}, err
		}
		defer tx.Rollback()
		if err := oraclePoolLossWith(tx, childID, false); err != nil {
			return unitResult{}, err
		}
		return unitResult{}, tx.Commit()
	})
	return err
}

// balanceOraclePredicate uses s as the subagent relation alias.
const balanceOraclePredicate = `s.request_key LIKE 'oracle:%' AND NOT EXISTS
(SELECT 1 FROM oracle_pool_members m WHERE m.owner_session_id=s.parent_session_id AND s.request_key='oracle:' || m.dispatch_key)`

// HasBalanceOracle checks membership and the relation in one snapshot.
func HasBalanceOracle(owner string) (bool, error) {
	connection, err := openReader(DatabasePath())
	if err != nil {
		return false, err
	}
	defer connection.Close()
	var found bool
	err = connection.QueryRow(`SELECT EXISTS(SELECT 1 FROM subagent_sessions s WHERE s.parent_session_id=?1 AND `+balanceOraclePredicate+`)`, owner).Scan(&found)
	return found, err
}
