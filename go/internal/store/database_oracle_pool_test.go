package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

func TestOraclePoolRoundRetryAndAtomicSettlement(t *testing.T) {
	const child = "MJ_TEST_ORACLE_POOL_ROUND"
	if _, ok := os.LookupEnv(child); !ok {
		targets.NewIsolatedTest(targets.TestName("database::oracle_pool", "TestOraclePoolRoundRetryAndAtomicSettlement")).Env(child, "1").Env("MJ_INSTANCE", "oracle-pool-round").IsolatedStore(t.TempDir()).Run()
		return
	}
	_ = InstallIsolatedTestWriter()
	owner := session("pool-parent", "project")
	if err := SaveSession(&owner); err != nil {
		t.Fatal(err)
	}
	choices := []core.SubagentChoice{{Model: "first"}, {Model: "second"}}
	round, created, err := OpenOraclePoolRound(owner.ID, "request-one", choices)
	if err != nil || !created || len(round.Members) != 2 {
		t.Fatalf("open: %+v %v %v", round, created, err)
	}
	for _, member := range round.Members {
		if !core.ValidCommandID(member.DispatchKey) {
			t.Fatalf("invalid command ID %q", member.DispatchKey)
		}
	}
	retry, created, err := OpenOraclePoolRound(owner.ID, "request-one", choices)
	if err != nil || created || !reflect.DeepEqual(retry.Members, round.Members) {
		t.Fatalf("retry: %+v %v %v", retry, created, err)
	}
	_, _, err = OpenOraclePoolRound(owner.ID, "request-two", choices)
	var open OraclePoolRoundOpen
	if !errors.As(err, &open) || open.RequestID != "request-one" {
		t.Fatalf("open round refusal: %v", err)
	}
	if err := SettleOraclePoolMember(round.Members[0].DispatchKey, core.OraclePoolOutcome{State: "completed", Output: "answer"}); err != nil {
		t.Fatal(err)
	}
	connection, err := openReader(DatabasePath())
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close()
	var count int
	if err := connection.QueryRow("SELECT count(*) FROM mailbox_outbox WHERE target_session_id=?1", owner.ID).Scan(&count); err != nil || count != 0 {
		t.Fatalf("partial delivery: %d %v", count, err)
	}
	if err := SettleOraclePoolMember(round.Members[1].DispatchKey, core.OraclePoolOutcome{State: "failed", Failure: "stopped"}); err != nil {
		t.Fatal(err)
	}
	if err := SettleOraclePoolMember(round.Members[1].DispatchKey, core.OraclePoolOutcome{State: "completed", Output: "late"}); err != nil {
		t.Fatal(err)
	}
	var settled OraclePoolMemberSettled
	if err := BindOraclePoolMember(round.Members[1].DispatchKey, "late-child"); !errors.As(err, &settled) {
		t.Fatalf("settled member was bound: %v", err)
	}
	var event string
	if err := connection.QueryRow("SELECT count(*), max(event_json) FROM mailbox_outbox WHERE target_session_id=?1", owner.ID).Scan(&count, &event); err != nil || count != 1 || !strings.Contains(event, "stopped") || strings.Contains(event, "late") {
		t.Fatalf("final delivery: %d %q %v", count, event, err)
	}
}

func TestOraclePoolQuietSettlementPersistsAcrossMembers(t *testing.T) {
	if !delegationIsolated(t, "MJ_TEST_POOL_QUIET", "pool-quiet", "TestOraclePoolQuietSettlementPersistsAcrossMembers") {
		return
	}
	writer := InstallIsolatedTestWriter()
	defer writer.Shutdown()
	owner := session("pool-parent", "project")
	delegationMust(t, SaveSession(&owner))
	for _, tc := range []struct {
		name                  string
		firstQuiet, lastQuiet bool
		wantWake              bool
	}{
		{"first quiet", true, false, true},
		{"last quiet", false, true, true},
		{"both quiet", true, true, false},
		{"neither quiet", false, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			round, created, err := OpenOraclePoolRound(owner.ID, tc.name, []core.SubagentChoice{{Model: "first"}, {Model: "second"}})
			if err != nil || !created {
				t.Fatalf("open = %#v, %v, %v", round, created, err)
			}
			settle := func(index int, quiet bool) {
				t.Helper()
				_, err := submitDatabaseWrite("test oracle pool settlement", func(connection *Connection) (unitResult, error) {
					tx, err := connection.BeginWith(TransactionImmediate)
					if err != nil {
						return unitResult{}, err
					}
					defer tx.Rollback()
					if _, _, err := settleOraclePoolMemberWith(tx, round.Members[index].DispatchKey, core.OraclePoolOutcome{State: "completed", Output: "answer"}, poolInterrupt{Quiet: quiet}); err != nil {
						return unitResult{}, err
					}
					return unitResult{}, tx.Commit()
				})
				delegationMust(t, err)
			}
			settle(0, tc.firstQuiet)
			// Reload from the store between settlements, as a restarted daemon does.
			loaded, found, err := LoadOraclePoolRound(owner.ID, tc.name)
			if err != nil || !found || loaded.Members[0].OutcomeJSON == nil || loaded.Members[1].OutcomeJSON != nil {
				t.Fatalf("partial round = %#v, %v, %v", loaded, found, err)
			}
			settle(1, tc.lastQuiet)
			loaded, found, err = LoadOraclePoolRound(owner.ID, tc.name)
			if err != nil || !found || loaded.DeliveredEventKey == nil {
				t.Fatalf("settled round = %#v, %v, %v", loaded, found, err)
			}
			connection, err := openReader(DatabasePath())
			delegationMust(t, err)
			defer connection.Close()
			var encoded string
			var wake bool
			if err := connection.QueryRow("SELECT event_json, wake FROM mailbox_outbox WHERE event_key=?1", *loaded.DeliveredEventKey).Scan(&encoded, &wake); err != nil {
				t.Fatal(err)
			}
			var event core.MailboxEvent
			if err := json.Unmarshal([]byte(encoded), &event); err != nil {
				t.Fatal(err)
			}
			if wake != tc.wantWake || event.Wake != tc.wantWake {
				t.Fatalf("outbox wake = %v, event wake = %v; want %v", wake, event.Wake, tc.wantWake)
			}
		})
	}
}

func TestOraclePoolLateInterruptAllJoinBeforeAggregate(t *testing.T) {
	if !delegationIsolated(t, "MJ_TEST_POOL_LATE_INTERRUPT", "pool-late-interrupt", "TestOraclePoolLateInterruptAllJoinBeforeAggregate") {
		return
	}
	writer := InstallIsolatedTestWriter()
	defer writer.Shutdown()
	for _, tc := range []struct {
		name, join string
		wantWake   bool
	}{
		{"joined", "accepted", false},
		{"no-join", "", true},
		{"unaccepted-join", "unaccepted", true},
		{"after-aggregate", "after", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parent := CheckpointTestSession("parent-" + tc.name)
			delegationMust(t, SaveSession(&parent))
			round, _, err := OpenOraclePoolRound(parent.ID, "pool-request", []core.SubagentChoice{{Model: "first"}, {Model: "second"}})
			delegationMust(t, err)
			childID := "child-" + tc.name
			child := CheckpointTestSession(childID)
			relation := testSubagent(parent.ID, childID)
			relation.Kind = core.SubagentKindOracle
			relation.RequestKey = round.Members[0].DispatchKey
			delegationMust(t, SaveSubagentSession(&child, &relation))
			cancelID, err := core.NewCommandID("interrupt-turn")
			delegationMust(t, err)
			conn, err := OpenConnection(DatabasePath())
			delegationMust(t, err)
			_, err = conn.Exec(`INSERT INTO materialized_accepted_commands(session_id,command_id,accepted_ordinal,command_digest) VALUES (?1,?2,8,'digest')`, childID, cancelID)
			delegationMust(t, err)
			delegationMust(t, conn.Close())
			start, accepted := uint64(3), uint64(2)
			turn := core.MaterializedTurnOutcome{CommandID: "task-1", AcceptedOrdinal: &accepted, TurnStartPosition: &start, CompletedOrdinal: 9, Outcome: core.TurnOutcomeKindCompleted{StopReason: "Cancelled"}}
			conversation := core.MaterializedSessionEmpty(childID)
			conversation.AppliedEventOrdinal = 9
			conversation.AppliedEventDigest = strings.Repeat("0", 63) + "9"
			conversation.LastTurnOutcome = &turn
			delegationMust(t, SaveMaterializedSession(&conversation))
			identity := core.SubagentFinishIdentity{Kind: core.SubagentFinishIdentityTurn, StartPosition: start, CompletedOrdinal: 9, State: "interrupted"}
			report := core.SubagentFinishedReport{Oracle: true, ChildSessionID: childID, State: "interrupted", Finished: true}
			delegationMust(t, EnqueueSubagentReports(parent.ID, []SubagentFinishReport{{Identity: identity, Report: report, CancelledTurn: &turn}}, nil))
			join := func(id string) error { return RecordDescendantInterrupt(childID, id, turn.CommandID) }
			switch tc.join {
			case "accepted":
				delegationMust(t, join(cancelID))
			case "unaccepted":
				delegationMust(t, join("interrupt-turn-unaccepted"))
			}
			if tc.join != "after" {
				delegationMust(t, DeleteSession(childID))
			}
			_, err = submitDatabaseWrite("test quiet pool settlement", func(connection *Connection) (unitResult, error) {
				tx, err := connection.BeginWith(TransactionImmediate)
				if err != nil {
					return unitResult{}, err
				}
				defer tx.Rollback()
				_, _, err = settleOraclePoolMemberWith(tx, round.Members[1].DispatchKey, core.OraclePoolOutcome{State: "interrupted"}, poolInterrupt{Quiet: true})
				if err != nil {
					return unitResult{}, err
				}
				return unitResult{}, tx.Commit()
			})
			delegationMust(t, err)
			if tc.join == "after" {
				if err := join(cancelID); err == nil {
					t.Fatal("interrupt after aggregate unexpectedly accepted")
				}
				delegationMust(t, DeleteSession(childID))
			}
			entries, err := PendingMailboxEvents(100)
			delegationMust(t, err)
			var matches []core.MailboxEvent
			for _, entry := range entries {
				if entry.TargetSessionID == parent.ID {
					var event core.MailboxEvent
					delegationMust(t, json.Unmarshal([]byte(entry.EventJSON), &event))
					matches = append(matches, event)
				}
			}
			if len(matches) != 1 || matches[0].Wake != tc.wantWake {
				t.Fatalf("aggregate = %#v; want one event with wake %v", matches, tc.wantWake)
			}
		})
	}
}

func TestOraclePoolFinishBeforeBindingAndDeletion(t *testing.T) {
	if !delegationIsolated(t, "MJ_TEST_POOL_FINISH_DELETE", "pool-finish-delete", "TestOraclePoolFinishBeforeBindingAndDeletion") {
		return
	}
	writer := InstallIsolatedTestWriter()
	defer writer.Shutdown()
	parent := CheckpointTestSession("pool-parent")
	delegationMust(t, SaveSession(&parent))
	round, _, err := OpenOraclePoolRound(parent.ID, "pool-request", []core.SubagentChoice{{Model: "first"}, {Model: "second"}})
	delegationMust(t, err)
	for i, id := range []string{"pool-one", "pool-two"} {
		child := CheckpointTestSession(id)
		relation := testSubagent(parent.ID, id)
		relation.Kind = core.SubagentKindOracle
		relation.RequestKey = round.Members[i].DispatchKey
		delegationMust(t, SaveSubagentSession(&child, &relation))
	}
	output := "first answer"
	identity := delegationDecode[core.SubagentFinishIdentity](t, `{"kind":"terminal","state":"completed","detail":"answer","last_completed_ordinal":9}`)
	report := core.SubagentFinishedReport{Oracle: true, ChildSessionID: "pool-one", State: "completed", Finished: true, Output: &output}
	delegationMust(t, EnqueueSubagentReports(parent.ID, []SubagentFinishReport{{Identity: identity, Report: report}}, nil))
	entries, err := PendingMailboxEvents(10)
	delegationMust(t, err)
	if len(entries) != 0 {
		t.Fatalf("answer escaped before other member settled: %+v", entries)
	}
	delegationMust(t, DeleteSession("pool-two"))
	entries, err = PendingMailboxEvents(10)
	delegationMust(t, err)
	if len(entries) != 1 {
		t.Fatalf("expected one combined event, got %+v", entries)
	}
	var combined core.MailboxEvent
	if err := json.Unmarshal([]byte(entries[0].EventJSON), &combined); err != nil {
		t.Fatal(err)
	}
	body, ok := combined.Body.(core.MailboxEventBodyPlainText)
	if !ok || !combined.Wake || !strings.Contains(body.Text, fmt.Sprintf("Oracle 1 (%s)", round.Members[0].Choice.Model)) || !strings.Contains(body.Text, fmt.Sprintf("Oracle 2 (%s): could not answer", round.Members[1].Choice.Model)) || !strings.Contains(body.Text, "> first answer") {
		t.Fatalf("combined event = %+v", combined)
	}
	second, _, err := OpenOraclePoolRound(parent.ID, "pool-next", []core.SubagentChoice{{Model: "first"}})
	delegationMust(t, err)
	delegationMust(t, BindOraclePoolMember(second.Members[0].DispatchKey, "pool-one"))
	notice := FailedDeliveryNotice{RequestID: round.Members[0].DispatchKey, Report: core.SubagentFinishedReport{ChildSessionID: "pool-one", Failure: []byte(`{"message":"late failure"}`)}}
	delegationMust(t, EnqueueSubagentReports(parent.ID, nil, []FailedDeliveryNotice{notice}))
	loaded, found, err := LoadOraclePoolRound(parent.ID, "pool-next")
	delegationMust(t, err)
	if !found || loaded.Members[0].OutcomeJSON != nil {
		t.Fatalf("stale failure settled the next round: %+v", loaded)
	}
}

func TestOraclePoolDeletionPreservesUnreconciledHandback(t *testing.T) {
	if !delegationIsolated(t, "MJ_TEST_POOL_DELETE_HANDBACK", "pool-delete-handback", "TestOraclePoolDeletionPreservesUnreconciledHandback") {
		return
	}
	writer := InstallIsolatedTestWriter()
	defer writer.Shutdown()
	parent := CheckpointTestSession("pool-parent")
	delegationMust(t, SaveSession(&parent))
	round, _, err := OpenOraclePoolRound(parent.ID, "question", []core.SubagentChoice{{Model: "first"}})
	delegationMust(t, err)
	child := CheckpointTestSession("pool-child")
	relation := testSubagent(parent.ID, child.ID)
	relation.Kind = core.SubagentKindOracle
	relation.RequestKey = round.Members[0].DispatchKey
	delegationMust(t, SaveSubagentSession(&child, &relation))
	_, err = RecordSubagentHandback(child.ID, &core.SubagentHandback{CommandID: core.GeneratedPromptSubagentInputID(round.Members[0].DispatchKey), Message: "saved advice", RecordedAtMs: 1})
	delegationMust(t, err)
	delegationMust(t, DeleteSession(child.ID))
	entries, err := PendingMailboxEvents(10)
	delegationMust(t, err)
	if len(entries) != 1 || !strings.Contains(entries[0].EventJSON, "saved advice") || strings.Contains(entries[0].EventJSON, "could not answer") {
		t.Fatalf("deleted child's handback: %+v", entries)
	}
}

func TestOraclePoolLossTransitionSettlesOutstandingMember(t *testing.T) {
	if !delegationIsolated(t, "MJ_TEST_POOL_LOSS_STATE", "pool-loss-state", "TestOraclePoolLossTransitionSettlesOutstandingMember") {
		return
	}
	writer := InstallIsolatedTestWriter()
	defer writer.Shutdown()
	parent := CheckpointTestSession("pool-parent")
	delegationMust(t, SaveSession(&parent))
	round, _, err := OpenOraclePoolRound(parent.ID, "question", []core.SubagentChoice{{Model: "first"}})
	delegationMust(t, err)
	child := CheckpointTestSession("pool-child")
	child.State = core.SessionStateRunning
	relation := testSubagent(parent.ID, child.ID)
	relation.Kind = core.SubagentKindOracle
	relation.RequestKey = round.Members[0].DispatchKey
	delegationMust(t, SaveSubagentSession(&child, &relation))
	child.State = core.SessionStateError
	delegationMust(t, SaveSession(&child))
	entries, err := PendingMailboxEvents(10)
	delegationMust(t, err)
	if len(entries) != 1 || !strings.Contains(entries[0].EventJSON, "the oracle stopped") {
		t.Fatalf("lost child result: %+v", entries)
	}
}

func TestOraclePoolNextQuestionReconcilesMissedChildLoss(t *testing.T) {
	if !delegationIsolated(t, "MJ_TEST_POOL_MISSED_LOSS", "pool-missed-loss", "TestOraclePoolNextQuestionReconcilesMissedChildLoss") {
		return
	}
	writer := InstallIsolatedTestWriter()
	defer writer.Shutdown()
	parent := CheckpointTestSession("pool-parent")
	delegationMust(t, SaveSession(&parent))
	round, _, err := OpenOraclePoolRound(parent.ID, "question", []core.SubagentChoice{{Model: "first"}, {Model: "second"}})
	delegationMust(t, err)
	child := CheckpointTestSession("pool-child")
	child.State = core.SessionStateRunning
	relation := testSubagent(parent.ID, child.ID)
	relation.Kind = core.SubagentKindOracle
	relation.RequestKey = round.Members[0].DispatchKey
	delegationMust(t, SaveSubagentSession(&child, &relation))
	// A direct fault-state writer (EC2 fencing, environment recovery, and
	// others) can skip pruneChildMailboxAfterStateWith.
	_, err = submitDatabaseWrite("simulate direct child loss", func(connection *Connection) (struct{}, error) {
		_, err := connection.Exec("UPDATE sessions SET state=?2, close_kind=NULL WHERE session_id=?1", child.ID, core.SessionStateLost.AsStr())
		return struct{}{}, err
	})
	delegationMust(t, err)
	entries, err := PendingMailboxEvents(10)
	delegationMust(t, err)
	if len(entries) != 0 {
		t.Fatalf("combined answer escaped without reconciliation: %+v", entries)
	}
	_, _, err = OpenOraclePoolRound(parent.ID, "blocked-question", []core.SubagentChoice{{Model: "first"}})
	var open OraclePoolRoundOpen
	if !errors.As(err, &open) || open.RequestID != "question" {
		t.Fatalf("open round refusal: %v", err)
	}
	loaded, found, err := LoadOraclePoolRound(parent.ID, "question")
	delegationMust(t, err)
	if !found || loaded.Members[0].OutcomeJSON == nil || loaded.Members[1].OutcomeJSON != nil {
		t.Fatalf("partial reconciliation was not kept: %+v", loaded)
	}
	delegationMust(t, SettleOraclePoolMember(round.Members[1].DispatchKey, core.OraclePoolOutcome{State: "completed", Output: "second answer"}))
	entries, err = PendingMailboxEvents(10)
	delegationMust(t, err)
	if len(entries) != 1 || !strings.Contains(entries[0].EventJSON, "the oracle stopped") || !strings.Contains(entries[0].EventJSON, "second answer") {
		t.Fatalf("reconciled round result: %+v", entries)
	}
	next, created, err := OpenOraclePoolRound(parent.ID, "next-question", []core.SubagentChoice{{Model: "first"}})
	delegationMust(t, err)
	if !created || next.RequestID != "next-question" {
		t.Fatalf("next question: created=%v round=%+v", created, next)
	}
}

func TestOraclePoolReconciliationClosesRoundWithHandbackAndMissingRelation(t *testing.T) {
	if !delegationIsolated(t, "MJ_TEST_POOL_RECONCILE_CLOSE", "pool-reconcile-close", "TestOraclePoolReconciliationClosesRoundWithHandbackAndMissingRelation") {
		return
	}
	writer := InstallIsolatedTestWriter()
	defer writer.Shutdown()
	parent := CheckpointTestSession("pool-parent")
	delegationMust(t, SaveSession(&parent))
	round, _, err := OpenOraclePoolRound(parent.ID, "question", []core.SubagentChoice{{Model: "first"}, {Model: "second"}})
	delegationMust(t, err)
	for i, id := range []string{"pool-advice", "pool-orphan"} {
		child := CheckpointTestSession(id)
		child.State = core.SessionStateRunning
		relation := testSubagent(parent.ID, id)
		relation.Kind = core.SubagentKindOracle
		relation.RequestKey = round.Members[i].DispatchKey
		delegationMust(t, SaveSubagentSession(&child, &relation))
		delegationMust(t, BindOraclePoolMember(round.Members[i].DispatchKey, id))
	}
	_, err = RecordSubagentHandback("pool-advice", &core.SubagentHandback{CommandID: core.GeneratedPromptSubagentInputID(round.Members[0].DispatchKey), Message: "saved advice", RecordedAtMs: 1})
	delegationMust(t, err)
	_, err = submitDatabaseWrite("simulate direct child losses", func(connection *Connection) (struct{}, error) {
		if _, err := connection.Exec("UPDATE sessions SET state=?3, close_kind=NULL WHERE session_id IN (?1, ?2)", "pool-advice", "pool-orphan", core.SessionStateLost.AsStr()); err != nil {
			return struct{}{}, err
		}
		_, err := connection.Exec("DELETE FROM subagent_sessions WHERE child_session_id=?1", "pool-orphan")
		return struct{}{}, err
	})
	delegationMust(t, err)
	next, created, err := OpenOraclePoolRound(parent.ID, "next-question", []core.SubagentChoice{{Model: "first"}})
	delegationMust(t, err)
	if !created || next.RequestID != "next-question" {
		t.Fatalf("next question: created=%v round=%+v", created, next)
	}
	entries, err := PendingMailboxEvents(10)
	delegationMust(t, err)
	if len(entries) != 1 || !strings.Contains(entries[0].EventJSON, "saved advice") || !strings.Contains(entries[0].EventJSON, "could not answer") {
		t.Fatalf("reconciled combined result: %+v", entries)
	}
	delivered, found, err := LoadOraclePoolRound(parent.ID, "question")
	delegationMust(t, err)
	if !found || delivered.DeliveredEventKey == nil {
		t.Fatalf("previous round was not settled: %+v", delivered)
	}
}

func TestOraclePoolLateAnswerAfterFailureUsesOrdinaryDelivery(t *testing.T) {
	if !delegationIsolated(t, "MJ_TEST_POOL_LATE_ANSWER", "pool-late-answer", "TestOraclePoolLateAnswerAfterFailureUsesOrdinaryDelivery") {
		return
	}
	writer := InstallIsolatedTestWriter()
	defer writer.Shutdown()
	parent := CheckpointTestSession("pool-parent")
	delegationMust(t, SaveSession(&parent))
	round, _, err := OpenOraclePoolRound(parent.ID, "question", []core.SubagentChoice{{Model: "first"}})
	delegationMust(t, err)
	child := CheckpointTestSession("pool-child")
	relation := testSubagent(parent.ID, child.ID)
	relation.Kind = core.SubagentKindOracle
	relation.RequestKey = round.Members[0].DispatchKey
	delegationMust(t, SaveSubagentSession(&child, &relation))
	notice := FailedDeliveryNotice{RequestID: round.Members[0].DispatchKey, Report: core.SubagentFinishedReport{ChildSessionID: child.ID, Failure: []byte(`{"message":"not sent"}`)}}
	output := "late but useful"
	identity := delegationDecode[core.SubagentFinishIdentity](t, `{"kind":"terminal","state":"completed","detail":"answer","last_completed_ordinal":9}`)
	report := core.SubagentFinishedReport{Oracle: true, ChildSessionID: child.ID, State: "completed", Finished: true, Output: &output}
	delegationMust(t, EnqueueSubagentReports(parent.ID, []SubagentFinishReport{{Identity: identity, Report: report}}, []FailedDeliveryNotice{notice}))
	entries, err := PendingMailboxEvents(10)
	delegationMust(t, err)
	if len(entries) != 2 {
		t.Fatalf("expected combined failure and late singular answer: %+v", entries)
	}
}

func TestOraclePoolMigrationFromRevision197(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.sqlite")
	db, err := open(path)
	schemaTestMust(t, err)
	schemaTestExec(t, db, "DROP TABLE oracle_pool_members; DROP TABLE oracle_pool_rounds; ALTER TABLE session_turn_selections DROP COLUMN harness_kind; ALTER TABLE session_turn_selections DROP COLUMN model_identity; UPDATE schema_compatibility SET minimum_compatible_version=193 WHERE singleton=1; DELETE FROM schema_migrations WHERE version>=198; PRAGMA user_version=197;")
	schemaTestMust(t, db.Close())
	forgetVerifiedSchema(path)
	db, err = open(path)
	schemaTestMust(t, err)
	defer db.Close()
	state := schemaTestState(t, db)
	schemaTestExpectState(t, state, schemaVersion, minimumCompatibleVersion)
	schemaTestIncompatible(t, state.ensureSupportedBy(ec2HostReplacementsRevision), minimumCompatibleVersion)
}

func TestOraclePoolStoppedAfterHandbackDeliversAndAllowsNextQuestion(t *testing.T) {
	if !delegationIsolated(t, "MJ_TEST_POOL_STOP_HANDBACK", "pool-stop-handback", "TestOraclePoolStoppedAfterHandbackDeliversAndAllowsNextQuestion") {
		return
	}
	writer := InstallIsolatedTestWriter()
	defer writer.Shutdown()
	parent := CheckpointTestSession("pool-parent")
	delegationMust(t, SaveSession(&parent))
	round, _, err := OpenOraclePoolRound(parent.ID, "question", []core.SubagentChoice{{Model: "first"}})
	delegationMust(t, err)
	child := CheckpointTestSession("pool-child")
	child.State = core.SessionStateRunning
	relation := testSubagent(parent.ID, child.ID)
	relation.Kind = core.SubagentKindOracle
	relation.RequestKey = round.Members[0].DispatchKey
	delegationMust(t, SaveSubagentSession(&child, &relation))
	_, err = RecordSubagentHandback(child.ID, &core.SubagentHandback{CommandID: core.GeneratedPromptSubagentInputID(round.Members[0].DispatchKey), Message: "saved advice", RecordedAtMs: 1})
	delegationMust(t, err)
	child.State = core.SessionStateStopped
	delegationMust(t, SaveSession(&child))
	entries, err := PendingMailboxEvents(10)
	delegationMust(t, err)
	if len(entries) != 1 || !strings.Contains(entries[0].EventJSON, "saved advice") || strings.Contains(entries[0].EventJSON, "could not answer") {
		t.Fatalf("stopped child's handback: %+v", entries)
	}
	_, created, err := OpenOraclePoolRound(parent.ID, "next-question", []core.SubagentChoice{{Model: "first"}})
	if err != nil || !created {
		t.Fatalf("next pool question: created=%v err=%v", created, err)
	}
}

func TestOraclePoolLostFinishDoesNotDuplicateCombinedFailure(t *testing.T) {
	if !delegationIsolated(t, "MJ_TEST_POOL_LOSS_NO_DUP", "pool-loss-no-dup", "TestOraclePoolLostFinishDoesNotDuplicateCombinedFailure") {
		return
	}
	writer := InstallIsolatedTestWriter()
	defer writer.Shutdown()
	parent := CheckpointTestSession("pool-parent")
	delegationMust(t, SaveSession(&parent))
	round, _, err := OpenOraclePoolRound(parent.ID, "question", []core.SubagentChoice{{Model: "first"}, {Model: "second"}})
	delegationMust(t, err)
	child := CheckpointTestSession("pool-child")
	child.State = core.SessionStateRunning
	relation := testSubagent(parent.ID, child.ID)
	relation.Kind = core.SubagentKindOracle
	relation.RequestKey = round.Members[0].DispatchKey
	delegationMust(t, SaveSubagentSession(&child, &relation))
	child.State = core.SessionStateLost
	delegationMust(t, SaveSession(&child))
	identity := delegationDecode[core.SubagentFinishIdentity](t, `{"kind":"terminal","state":"lost","detail":"lost","last_completed_ordinal":9}`)
	report := core.SubagentFinishedReport{Oracle: true, ChildSessionID: child.ID, State: "lost", Finished: true}
	delegationMust(t, EnqueueSubagentReports(parent.ID, []SubagentFinishReport{{Identity: identity, Report: report}}, nil))
	stored, err := LoadSubagent(child.ID)
	delegationMust(t, err)
	if stored == nil || stored.ReportedFinish == nil || !stored.ReportedFinish.Covers(9) {
		t.Fatalf("lost finish not marked reported: %+v", stored)
	}
	entries, err := PendingMailboxEvents(10)
	delegationMust(t, err)
	if len(entries) != 0 {
		t.Fatalf("premature singular failure: %+v", entries)
	}
	delegationMust(t, SettleOraclePoolMember(round.Members[1].DispatchKey, core.OraclePoolOutcome{State: "completed", Output: "other answer"}))
	entries, err = PendingMailboxEvents(10)
	delegationMust(t, err)
	if len(entries) != 1 || !strings.Contains(entries[0].EventJSON, "the oracle stopped") || !strings.Contains(entries[0].EventJSON, "other answer") {
		t.Fatalf("expected one combined wake: %+v", entries)
	}
}

func TestOraclePoolLossCorrelatesQuotaRetryHandbacks(t *testing.T) {
	if !delegationIsolated(t, "MJ_TEST_POOL_QUOTA_RETRY_LOSS", "pool-quota-retry-loss", "TestOraclePoolLossCorrelatesQuotaRetryHandbacks") {
		return
	}
	writer := InstallIsolatedTestWriter()
	defer writer.Shutdown()
	for _, mode := range []string{"ordinal-chain", "mailbox-carrier"} {
		t.Run(mode, func(t *testing.T) {
			parent := CheckpointTestSession("pool-parent-" + mode)
			delegationMust(t, SaveSession(&parent))
			first, _, err := OpenOraclePoolRound(parent.ID, "question-one", []core.SubagentChoice{{Model: "first"}})
			delegationMust(t, err)
			child := CheckpointTestSession("pool-child-" + mode)
			child.State = core.SessionStateRunning
			relation := testSubagent(parent.ID, child.ID)
			relation.Kind = core.SubagentKindOracle
			relation.RequestKey = first.Members[0].DispatchKey
			delegationMust(t, SaveSubagentSession(&child, &relation))
			_, err = RecordSubagentHandback(child.ID, &core.SubagentHandback{
				CommandID: core.GeneratedPromptSubagentInputID(first.Members[0].DispatchKey), Message: "round one answer", RecordedAtMs: 1,
			})
			delegationMust(t, err)
			delegationMust(t, SettleOraclePoolMember(first.Members[0].DispatchKey, core.OraclePoolOutcome{State: "completed", Output: "round one answer"}))
			second, _, err := OpenOraclePoolRound(parent.ID, "question-two", []core.SubagentChoice{{Model: "first"}})
			delegationMust(t, err)
			delegationMust(t, BindOraclePoolMember(second.Members[0].DispatchKey, child.ID))
			expected := core.GeneratedPromptSubagentInputID(second.Members[0].DispatchKey)
			recordTurn := func(commandID string, ordinal uint64) {
				t.Helper()
				_, err := submitDatabaseWrite("record pooled oracle turn", func(connection *Connection) (struct{}, error) {
					_, err := connection.Exec("INSERT INTO session_turn_usage(session_id,command_id,completed_ordinal,body) VALUES (?1,?2,?3,'{}')", child.ID, commandID, ordinal)
					return struct{}{}, err
				})
				delegationMust(t, err)
			}
			var handbackCommand string
			switch mode {
			case "ordinal-chain":
				firstRetry := core.GeneratedPromptQuotaRetry.CommandID(uint64(100))
				secondRetry := core.GeneratedPromptQuotaRetry.CommandID(uint64(101))
				thirdRetry := core.GeneratedPromptQuotaRetry.CommandID(uint64(102))
				recordTurn(expected, 100)
				recordTurn(firstRetry, 101)
				recordTurn(secondRetry, 102)
				handbackCommand = core.RestartContinuationID(thirdRetry)
			case "mailbox-carrier":
				carrier := "mailbox-wake-round-two-" + mode
				retry := core.GeneratedPromptQuotaRetry.CommandID(uint64(100))
				recordTurn(carrier, 100)
				_, err := submitDatabaseWrite("record pooled oracle mailbox carrier", func(connection *Connection) (struct{}, error) {
					_, err := connection.Exec("INSERT INTO mailbox_delivery_state(session_id,event_key,carrier_command_id,updated_at_ms) VALUES (?1,?2,?3,1)", child.ID, core.ParentMessageEventKey(second.Members[0].DispatchKey), carrier)
					return struct{}{}, err
				})
				delegationMust(t, err)
				handbackCommand = core.RestartContinuationID(retry)
			}
			_, err = RecordSubagentHandback(child.ID, &core.SubagentHandback{CommandID: handbackCommand, Message: "round two answer", RecordedAtMs: 2})
			delegationMust(t, err)
			child.State = core.SessionStateLost
			delegationMust(t, SaveSession(&child))
			loaded, found, err := LoadOraclePoolRound(parent.ID, second.RequestID)
			delegationMust(t, err)
			if !found || len(loaded.Members) != 1 || loaded.Members[0].OutcomeJSON == nil {
				t.Fatalf("round was not settled: %+v", loaded)
			}
			var outcome core.OraclePoolOutcome
			delegationMust(t, json.Unmarshal([]byte(*loaded.Members[0].OutcomeJSON), &outcome))
			if outcome.State != "completed" || outcome.Output != "round two answer" || outcome.Failure != "" {
				t.Fatalf("outcome = %+v", outcome)
			}
		})
	}
}

func TestOraclePoolLossDoesNotAcceptStaleFirstRoundHandback(t *testing.T) {
	if !delegationIsolated(t, "MJ_TEST_POOL_STALE_HANDBACK", "pool-stale-handback", "TestOraclePoolLossDoesNotAcceptStaleFirstRoundHandback") {
		return
	}
	writer := InstallIsolatedTestWriter()
	defer writer.Shutdown()
	parent := CheckpointTestSession("pool-parent-stale")
	delegationMust(t, SaveSession(&parent))
	first, _, err := OpenOraclePoolRound(parent.ID, "question-one", []core.SubagentChoice{{Model: "first"}})
	delegationMust(t, err)
	child := CheckpointTestSession("pool-child-stale")
	child.State = core.SessionStateRunning
	relation := testSubagent(parent.ID, child.ID)
	relation.Kind = core.SubagentKindOracle
	relation.RequestKey = first.Members[0].DispatchKey
	delegationMust(t, SaveSubagentSession(&child, &relation))
	_, err = RecordSubagentHandback(child.ID, &core.SubagentHandback{
		CommandID: core.GeneratedPromptSubagentInputID(first.Members[0].DispatchKey), Message: "round one answer", RecordedAtMs: 1,
	})
	delegationMust(t, err)
	delegationMust(t, SettleOraclePoolMember(first.Members[0].DispatchKey, core.OraclePoolOutcome{State: "completed", Output: "round one answer"}))
	second, _, err := OpenOraclePoolRound(parent.ID, "question-two", []core.SubagentChoice{{Model: "first"}})
	delegationMust(t, err)
	delegationMust(t, BindOraclePoolMember(second.Members[0].DispatchKey, child.ID))
	child.State = core.SessionStateError
	delegationMust(t, SaveSession(&child))
	loaded, found, err := LoadOraclePoolRound(parent.ID, second.RequestID)
	delegationMust(t, err)
	if !found || loaded.Members[0].OutcomeJSON == nil {
		t.Fatalf("round was not settled: %+v", loaded)
	}
	var outcome core.OraclePoolOutcome
	delegationMust(t, json.Unmarshal([]byte(*loaded.Members[0].OutcomeJSON), &outcome))
	if outcome.State != "failed" || outcome.Failure != "the oracle stopped" || outcome.Output != "" {
		t.Fatalf("stale handback settled the second round: %+v", outcome)
	}
}

func TestOraclePoolOrderIsRandomAndStable(t *testing.T) {
	if !delegationIsolated(t, "MJ_TEST_POOL_ORDER", "pool-order", "TestOraclePoolOrderIsRandomAndStable") {
		return
	}
	writer := InstallIsolatedTestWriter()
	defer writer.Shutdown()
	choices := []core.SubagentChoice{{Model: "first"}, {Model: "second"}}
	original := append([]core.SubagentChoice(nil), choices...)
	seen := map[string]bool{}
	for i := range 64 {
		owner := session(fmt.Sprintf("pool-order-%d", i), "project")
		delegationMust(t, SaveSession(&owner))
		round, created, err := OpenOraclePoolRound(owner.ID, "question", choices)
		if err != nil || !created {
			t.Fatalf("open: %v %v", created, err)
		}
		if !reflect.DeepEqual(choices, original) {
			t.Fatalf("mutated choices: %#v", choices)
		}
		seen[round.Members[0].Choice.Model] = true
		replay, created, err := OpenOraclePoolRound(owner.ID, "question", []core.SubagentChoice{{Model: "different"}})
		if err != nil || created || !reflect.DeepEqual(round.Members, replay.Members) {
			t.Fatalf("replay: %#v %v %v", replay, created, err)
		}
	}
	if len(seen) != 2 {
		t.Fatalf("orderings seen: %v", seen)
	}
}

func TestOracleInstructionsDigestRegistration(t *testing.T) {
	if !delegationIsolated(t, "MJ_TEST_ORACLE_DIGEST", "oracle-digest", "TestOracleInstructionsDigestRegistration") {
		return
	}
	writer := InstallIsolatedTestWriter()
	defer writer.Shutdown()
	parent := CheckpointTestSession("digest-parent")
	delegationMust(t, SaveSession(&parent))
	for _, tc := range []struct {
		id   string
		kind core.SubagentKind
		want string
	}{
		{"oracle-child", core.SubagentKindOracle, core.OracleInstructionsDigest()},
		{"worker-child", core.SubagentKindWorker, ""},
	} {
		child := CheckpointTestSession(tc.id)
		relation := testSubagent(parent.ID, child.ID)
		relation.Kind = tc.kind
		delegationMust(t, SaveSubagentSession(&child, &relation))
		got, err := SubagentOracleInstructionsDigest(child.ID)
		if err != nil || got != tc.want {
			t.Fatalf("%s digest = %q, %v", tc.id, got, err)
		}
	}
}
