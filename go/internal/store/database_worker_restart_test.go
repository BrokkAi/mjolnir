// Port of the tests in mj-store/src/database/worker_restart.rs.

package store

import (
	"context"
	"os"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

func TestWorkerRestartBuildRequiresCurrentIntent(t *testing.T) {
	const child = "MJ_TEST_RESTART_BUILD"
	if _, ok := os.LookupEnv(child); !ok {
		targets.NewIsolatedTest(targets.TestName("mj_store::database::worker_restart::tests", "TestWorkerRestartBuildRequiresCurrentIntent")).
			Env(child, "1").IsolatedStore(t.TempDir()).Run(t)
		return
	}
	writer := InstallIsolatedTestWriter()
	defer writer.Shutdown()
	record := session("build-session", "project")
	record.State = core.SessionStateRunning
	if err := SaveSession(&record); err != nil {
		t.Fatal(err)
	}
	gate := core.NewRecoveryGate()
	attempt, refusal := gate.TryStart(record.ID, core.BackgroundWorkWorkerReplacement)
	if refusal != nil {
		t.Fatal(refusal)
	}
	defer attempt.Release()
	permit, err := WorkerPermitAcquire(context.Background(), record.ID, attempt)
	if err != nil {
		t.Fatal(err)
	}
	defer permit.Release()
	ctx := permit.ScopeBlocking(context.Background())
	intent := WorkerRestartIntent{OperationID: permit.OperationID(), Target: record.Target}
	if err := BeginWorkerRestart(ctx, record.ID, &intent); err != nil {
		t.Fatal(err)
	}
	other, err := WorkerPermitAcquire(context.Background(), record.ID, attempt)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Release()
	if err := RecordWorkerRestartBuild(other.ScopeBlocking(context.Background()), record.ID, intent.OperationID, "old"); err == nil {
		t.Fatal("a different permit claimed the current intent")
	}
	if err := RecordWorkerRestartBuild(ctx, record.ID, "stale", "old"); err == nil {
		t.Fatal("stale intent changed the build")
	}
	if err := RecordWorkerRestartBuild(ctx, record.ID, intent.OperationID, "build-a"); err != nil {
		t.Fatal(err)
	}
	if err := RecordWorkerRestartBuild(ctx, record.ID, intent.OperationID, "build-a"); err != nil {
		t.Fatal(err)
	}
	if err := RecordWorkerRestartBuild(ctx, record.ID, intent.OperationID, "build-b"); err == nil {
		t.Fatal("changed build on an existing intent")
	}
	stored, err := LoadWorkerRestart(record.ID)
	if err != nil || stored == nil || stored.DesiredBuild != "build-a" {
		t.Fatalf("intent = %#v, %v", stored, err)
	}
}

func TestWorkerRestartAndSessionRestartGateOnlySameEnvironmentPeers(t *testing.T) {
	const child = "MJ_ISOLATED_ENVIRONMENT_PEER_GATES"
	if _, ok := os.LookupEnv(child); !ok {
		root := t.TempDir()
		targets.NewIsolatedTest(targets.TestName(
			"mj_store::database::worker_restart::tests",
			"TestWorkerRestartAndSessionRestartGateOnlySameEnvironmentPeers",
		)).
			Env(child, "1").
			IsolatedStore(root).
			Run(t)
		return
	}

	writer := InstallIsolatedTestWriter()
	defer writer.Shutdown()
	gate := core.NewRecoveryGate()
	parent := session("parent-session", "project")
	parent.State = core.SessionStateRunning
	if err := SaveSession(&parent); err != nil {
		t.Fatal(err)
	}
	owned := session("owned-session", "project")
	owned.State = core.SessionStateParked
	ownedRelation := testSubagent(parent.ID, owned.ID)
	ownedRelation.Orchestrator = true
	if err := RegisterSubagentWithStartup(&owned, &ownedRelation, []StartupDelivery{}, nil, nil, true); err != nil {
		t.Fatal(err)
	}
	borrowed := session("borrowed", "project")
	borrowed.State = core.SessionStateParked
	borrowedRelation := testSubagent(parent.ID, borrowed.ID)
	if err := SaveSubagentSession(&borrowed, &borrowedRelation); err != nil {
		t.Fatal(err)
	}
	nested := session("nested", "project")
	nested.State = core.SessionStateParked
	// The owned session has a separate set of borrowers.
	nestedRelation := testSubagent(owned.ID, nested.ID)
	if err := SaveSubagentSession(&nested, &nestedRelation); err != nil {
		t.Fatal(err)
	}

	beginUpgrade := func(record *core.SessionRecord) {
		t.Helper()
		plan := targets.ContainerUpgradeTestPlan(record.ID)
		if _, err := BeginContainerUpgrade(record.ID, "upgrade-test", new(atomic.Bool), plan, nil); err != nil {
			t.Fatal(err)
		}
	}
	commitUpgrade := func(record *core.SessionRecord) bool {
		t.Helper()
		commit, err := TryCommitContainerUpgrade(record.ID, "upgrade-test", nil)
		if err != nil {
			t.Fatal(err)
		}
		return commit.IsCommitted()
	}
	restart := func(record *core.SessionRecord, unpark bool) error {
		t.Helper()
		attempt, refusal := gate.TryStart(record.ID, core.BackgroundWorkWorkerReplacement)
		if refusal != nil {
			t.Fatalf("worker replacement refused for %s: %+v", record.ID, refusal)
		}
		defer attempt.Release()
		permit, err := WorkerPermitAcquire(context.Background(), record.ID, attempt)
		if err != nil {
			t.Fatal(err)
		}
		defer permit.Release()
		intent := WorkerRestartIntent{
			OperationID:  "test-restart",
			Target:       record.Target,
			DesiredBuild: "fixture",
		}
		ctx := permit.ScopeBlocking(context.Background())
		if unpark {
			team := "team"
			staged := &team
			if err := BeginSessionUnpark(ctx, record.ID, &intent, nil, &staged); err != nil {
				return err
			}
		} else if err := BeginWorkerRestart(ctx, record.ID, &intent); err != nil {
			return err
		}
		_, err = ActivateWorkerRestart(ctx, record.ID, intent.OperationID, &core.RelayOperationalState{NativeSessionID: new("destination-thread")}, nil)
		return err
	}
	mustRestart := func(record *core.SessionRecord, unpark bool) {
		t.Helper()
		if err := restart(record, unpark); err != nil {
			t.Fatalf("restart %s (unpark %v): %v", record.ID, unpark, err)
		}
	}
	refusedRestart := func(record *core.SessionRecord, unpark bool) {
		t.Helper()
		if err := restart(record, unpark); err == nil || !strings.Contains(err.Error(), "being upgraded") {
			t.Fatalf("restart %s (unpark %v) must wait for the upgrade: %v", record.ID, unpark, err)
		}
	}
	ownership := func(record *core.SessionRecord) (recorded, committed bool) {
		t.Helper()
		recorded, err := ContainerUpgradeRecorded(record.ID)
		if err != nil {
			t.Fatal(err)
		}
		committed, err = ContainerReplacementCommitted(record.ID)
		if err != nil {
			t.Fatal(err)
		}
		return recorded, committed
	}

	beginUpgrade(&parent)
	if recorded, committed := ownership(&borrowed); !recorded || committed {
		t.Fatalf("borrowed child under the parent's pending upgrade: recorded %v, committed %v; want true, false", recorded, committed)
	}
	if recorded, _ := ownership(&owned); recorded {
		t.Fatal("the parent's upgrade must not reach the owned environment")
	}
	// Until the upgrade commits it has not touched the container, so a peer's
	// worker may start: an upgrade waiting for that peer must not also stop
	// it from restarting.
	mustRestart(&borrowed, false)
	// A parked worker may wake before commit. The resulting running peer
	// prevents the upgrade from crossing into recreation.
	mustRestart(&borrowed, true)
	state, err := LoadState()
	if err != nil {
		t.Fatal(err)
	}
	if staged := state.Sessions.Index(borrowed.ID).StagedAwsProfile; staged == nil || *staged != "team" {
		t.Fatalf("staged AWS profile = %v, want Some(team)", staged)
	}
	if commitUpgrade(&parent) {
		t.Fatal("a running peer must hold the upgrade back")
	}
	if err := SaveSession(&borrowed); err != nil {
		t.Fatal(err)
	}
	if !commitUpgrade(&parent) {
		t.Fatal("the upgrade must commit once its peers are parked")
	}
	if _, committed := ownership(&borrowed); !committed {
		t.Fatal("the parent's committed upgrade must own the borrowed child's target")
	}
	mustRestart(&parent, false)
	refusedRestart(&borrowed, true)
	refusedRestart(&borrowed, false)
	mustRestart(&owned, false)
	mustRestart(&owned, true)
	newChild := session("new-child", "project")
	newChild.Target = nil
	relation := testSubagent(parent.ID, newChild.ID)
	if err := SaveSubagentSession(&newChild, &relation); err == nil || !strings.Contains(err.Error(), "being upgraded") {
		t.Fatalf("a new borrower must wait for the upgrade: %v", err)
	}
	if err := RegisterSubagentWithStartup(&newChild, &relation, []StartupDelivery{}, nil, nil, true); err != nil {
		t.Fatal(err)
	}
	if err := FinishSessionRestart(parent.ID, "upgrade-test"); err != nil {
		t.Fatal(err)
	}

	beginUpgrade(&owned)
	if !commitUpgrade(&owned) {
		t.Fatal("the owned environment's upgrade must commit")
	}
	refusedRestart(&nested, true)
	mustRestart(&parent, false)
	mustRestart(&borrowed, true)
	newBorrower := session("new-borrower", "project")
	newBorrower.Target = nil
	newBorrowerRelation := testSubagent(parent.ID, newBorrower.ID)
	if err := SaveSubagentSession(&newBorrower, &newBorrowerRelation); err != nil {
		t.Fatal(err)
	}
}

func TestWorkerRestartUnavailableDirectorySettlesOnlyUnrecoverableMail(t *testing.T) {
	const child = "MJ_TEST_UNPARK_UNAVAILABLE_MAIL"
	if _, ok := os.LookupEnv(child); !ok {
		targets.NewIsolatedTest(targets.TestName(
			"mj_store::database::worker_restart::tests",
			"TestWorkerRestartUnavailableDirectorySettlesOnlyUnrecoverableMail",
		)).
			Env(child, "1").
			IsolatedStore(t.TempDir()).
			Run(t)
		return
	}
	writer := InstallIsolatedTestWriter()
	defer writer.Shutdown()
	parent := session("parent", "project")
	parent.State = core.SessionStateRunning
	if err := SaveSession(&parent); err != nil {
		t.Fatal(err)
	}
	gate := core.NewRecoveryGate()
	for _, checkpoint := range []bool{false, true} {
		id := "unrecoverable"
		if checkpoint {
			id = "recoverable"
		}
		record := session(id, "project")
		record.State = core.SessionStateParked
		record.Checkpoint = nil
		relation := testSubagent(parent.ID, id)
		if err := SaveSubagentSession(&record, &relation); err != nil {
			t.Fatal(err)
		}
		if checkpoint {
			if _, err := PublishGeneration(id, 1, 1, "fixture", MirrorManifestSHA256([]byte("{}")), false); err != nil {
				t.Fatal(err)
			}
		}
		attempt, refusal := gate.TryStart(id, core.BackgroundWorkWorkerReplacement)
		if refusal != nil {
			t.Fatalf("worker replacement refused for %s: %+v", id, refusal)
		}
		permit, err := WorkerPermitAcquire(context.Background(), id, attempt)
		if err != nil {
			t.Fatal(err)
		}
		intent := WorkerRestartIntent{OperationID: permit.OperationID(), Target: record.Target, DesiredBuild: "fixture"}
		ctx := permit.ScopeBlocking(context.Background())
		if err := BeginSessionUnpark(ctx, id, &intent, nil, nil); err != nil {
			t.Fatal(err)
		}
		event := func(suffix string) core.MailboxEvent {
			return mailboxTestParentEvent("subagent-message-" + id + "-" + suffix)
		}
		unattempted, attempted := event("unattempted"), event("attempted")
		if _, err := EnqueueMailboxEvent(unattempted.Key, id, mailboxTestEventJSON(t, unattempted), true, true); err != nil {
			t.Fatal(err)
		}
		if _, err := EnqueuePeerMailboxEvent(attempted.Key, id, mailboxTestEventJSON(t, attempted), true, true, "peer"); err != nil {
			t.Fatal(err)
		}
		if err := FailSessionUnpark(ctx, id, intent.OperationID, SessionUnparkFailureWorkingDirectoryUnavailable{Value: "checkout disappeared"}); err != nil {
			t.Fatal(err)
		}
		stored, err := LoadSessionRecord(id)
		if err != nil || stored == nil {
			t.Fatalf("load %s: %v, %v", id, stored, err)
		}
		if stored.State != core.SessionStateError || stored.Archived == checkpoint {
			t.Fatalf("%s: state %s archived %v", id, stored.State, stored.Archived)
		}
		state, uncertain, err := MailboxDeliveryStateAndUncertainty(id, attempted.Key)
		if err != nil || state != (MailboxDeliveryStatePending{}) || (uncertain != nil) == checkpoint {
			t.Fatalf("%s: attempted %#v %v, %v", id, state, uncertain, err)
		}
		state, uncertain, err = MailboxDeliveryStateAndUncertainty(id, unattempted.Key)
		if err != nil || uncertain != nil {
			t.Fatalf("%s: unattempted %#v %v, %v", id, state, uncertain, err)
		}
		if checkpoint {
			if state != (MailboxDeliveryStatePending{}) {
				t.Fatalf("%s: unattempted %#v", id, state)
			}
		} else {
			failed, ok := state.(MailboxDeliveryStateFailed)
			if !ok || !strings.Contains(failed.Value, core.FailedChildCloseGuidance) {
				t.Fatalf("%s: expected failed unattempted mail: %#v", id, state)
			}
		}
		permit.Release()
		attempt.Release()
	}
}

func TestSessionUnparkAndItsRollbackAreAtomicForEitherRole(t *testing.T) {
	const childEnv = "MJ_TEST_SESSION_UNPARK"
	if _, ok := os.LookupEnv(childEnv); !ok {
		targets.NewIsolatedTest(targets.TestName(
			"mj_store::database::worker_restart::tests",
			"TestSessionUnparkAndItsRollbackAreAtomicForEitherRole",
		)).
			Env(childEnv, "1").
			IsolatedStore(t.TempDir()).
			Run(t)
		return
	}
	writer := InstallIsolatedTestWriter()
	defer writer.Shutdown()
	connection := mailboxTestOpenDefault(t)
	gate := core.NewRecoveryGate()
	parent := session("parent", "project")
	parent.State = core.SessionStateRunning
	if err := SaveSession(&parent); err != nil {
		t.Fatal(err)
	}
	for _, subagent := range []bool{false, true} {
		name := "top-level"
		if subagent {
			name = "subagent"
		}
		t.Run(name, func(t *testing.T) {
			record := session(name, "project")
			record.State = core.SessionStateParked
			thread, effort := "source-thread", "high"
			record.LastProfile, record.TargetTemplateID = "source-"+name, "source-target-"+name
			record.NativeSessionID = &thread
			record.OracleChoice = &core.SubagentChoice{Model: "source-oracle", Effort: &effort}
			moved := record
			moved.LastProfile, moved.HarnessKind, moved.TargetTemplateID = "destination", core.HarnessKindClaude, "destination-target"
			moved.NativeSessionID, moved.OracleChoice = nil, nil
			moved.Subagents = &core.SubagentPolicy{Mode: core.SubagentPolicyNone}
			if record.HarnessKind == moved.HarnessKind || reflect.DeepEqual(record.Subagents, moved.Subagents) {
				t.Fatal("the fixture must change every setting a Move changes")
			}
			if subagent {
				relation := testSubagent(parent.ID, record.ID)
				relation.AutoSuspended = true
				parkedAt := record.UpdatedAt
				relation.ParkedAt = &parkedAt
				if err := SaveSubagentSession(&record, &relation); err != nil {
					t.Fatal(err)
				}
			} else if err := SaveSession(&record); err != nil {
				t.Fatal(err)
			}
			attempt, refusal := gate.TryStart(record.ID, core.BackgroundWorkWorkerReplacement)
			if refusal != nil {
				t.Fatal(refusal)
			}
			permit, err := WorkerPermitAcquire(context.Background(), record.ID, attempt)
			if err != nil {
				t.Fatal(err)
			}
			intent := WorkerRestartIntent{OperationID: permit.OperationID(), Target: record.Target, DesiredBuild: "fixture"}
			ctx := permit.ScopeBlocking(context.Background())
			requireState := func(want core.SessionState, settings *core.SessionRecord, wantIntent bool) {
				t.Helper()
				stored, err := LoadSessionRecord(record.ID)
				if err != nil || stored == nil || stored.State != want {
					t.Fatalf("session: %#v, %v, want %s", stored, err, want)
				}
				if got, want := parkedSourceOf(stored), parkedSourceOf(settings); !reflect.DeepEqual(got, want) {
					t.Fatalf("settings: %+v, want %+v", got, want)
				}
				if restart, err := LoadWorkerRestart(record.ID); err != nil || (restart != nil) != wantIntent || (wantIntent && !restart.HasParkedSource) {
					t.Fatalf("restart intent: %#v, %v, want one %v", restart, err, wantIntent)
				}
			}
			// The state and the boot intent change together or not at all.
			mailboxTestExec(t, connection, "CREATE TRIGGER fail_wake BEFORE UPDATE OF state ON sessions BEGIN SELECT RAISE(ABORT,'injected'); END")
			if err := BeginSessionUnpark(ctx, record.ID, &intent, &moved, nil); err == nil {
				t.Fatal("a failed state change woke the session")
			}
			requireState(core.SessionStateParked, &record, false)
			mailboxTestExec(t, connection, "DROP TRIGGER fail_wake")
			if err := BeginSessionUnpark(ctx, record.ID, &intent, &moved, nil); err != nil {
				t.Fatal(err)
			}
			requireState(core.SessionStateRunning, &moved, true)
			stored, err := LoadSessionRecord(record.ID)
			if err != nil || stored == nil || stored.State != core.SessionStateRunning || stored.UpdatedAt == record.UpdatedAt {
				t.Fatalf("woken session: %#v, %v", stored, err)
			}
			relation, err := LoadSubagent(record.ID)
			if err != nil {
				t.Fatal(err)
			}
			if subagent {
				if relation == nil || relation.AutoSuspended || relation.ParkedAt != nil {
					t.Fatalf("child park metadata was not cleared: %#v", relation)
				}
			} else if relation != nil {
				t.Fatalf("top-level session gained child metadata: %#v", relation)
			}
			event := mailboxTestParentEvent("subagent-message-" + record.ID)
			if _, err := EnqueueMailboxEvent(event.Key, record.ID, mailboxTestEventJSON(t, event), true, true); err != nil {
				t.Fatal(err)
			}
			// The settings to go back to follow a rename made meanwhile.
			renamed := record
			renamed.LastProfile, renamed.TargetTemplateID = "renamed-"+name, "renamed-target-"+name
			if _, err := RenameProfileReferences(record.LastProfile, renamed.LastProfile); err != nil {
				t.Fatal(err)
			}
			if _, err := RenameTargetReferences(record.TargetTemplateID, renamed.TargetTemplateID); err != nil {
				t.Fatal(err)
			}
			var failure SessionUnparkFailure = SessionUnparkFailureRetryable{Detail: "worker did not start"}
			if !subagent {
				// Only a child ends in Error over this; its parent replaces it.
				failure = SessionUnparkFailureWorkingDirectoryUnavailable{Value: "worker did not start"}
			}
			mailboxTestExec(t, connection, "CREATE TRIGGER fail_settle BEFORE DELETE ON worker_restart_intents BEGIN SELECT RAISE(ABORT,'injected'); END")
			if err := FailSessionUnpark(ctx, record.ID, intent.OperationID, failure); err == nil {
				t.Fatal("a wake settled without retiring its boot intent")
			}
			requireState(core.SessionStateRunning, &moved, true)
			mailboxTestExec(t, connection, "DROP TRIGGER fail_settle")
			if err := FailSessionUnpark(ctx, record.ID, intent.OperationID, failure); err != nil {
				t.Fatal(err)
			}
			stored, err = LoadSessionRecord(record.ID)
			if err != nil || stored == nil || stored.State != core.SessionStateParked || stored.Archived || stored.LastError == nil || !strings.Contains(*stored.LastError, "worker did not start") {
				t.Fatalf("rolled back session: %#v, %v", stored, err)
			}
			requireState(core.SessionStateParked, &renamed, false)
			delivery, _, err := MailboxDeliveryStateAndUncertainty(record.ID, event.Key)
			if err != nil || delivery != (MailboxDeliveryStatePending{}) {
				t.Fatalf("wake mail was settled: %#v, %v", delivery, err)
			}
			entries, err := DeliverableMailboxEventsForTargets([]string{record.ID}, 10)
			if err != nil || len(entries) != 1 || entries[0].EventKey != event.Key || !entries[0].Unpark {
				t.Fatalf("wake mail is not deliverable: %#v, %v", entries, err)
			}
			permit.Release()
			attempt.Release()
		})
	}
}

// The reports a session actor makes about a worker that is connected or dead
// race with the recovery of the Move that started it. They leave the start
// alone while that Move is active, and settle it once the Move is over.
//
// Hard-won: #2280: a failed worker preparation retired the start of a parked Move with its source.
func TestParkedMoveStartIgnoresActorReportsWhileTheMoveIsActive(t *testing.T) {
	const childEnv = "MJ_TEST_PARKED_MOVE_START_OWNER"
	if _, ok := os.LookupEnv(childEnv); !ok {
		targets.NewIsolatedTest(targets.TestName(
			"mj_store::database::worker_restart::tests",
			"TestParkedMoveStartIgnoresActorReportsWhileTheMoveIsActive",
		)).
			Env(childEnv, "1").
			IsolatedStore(t.TempDir()).
			Run(t)
		return
	}
	writer := InstallIsolatedTestWriter()
	defer writer.Shutdown()
	thread := "native"
	ready := core.RelayOperationalState{NativeSessionID: &thread}
	failed := core.RelayOperationalState{HarnessPreparation: core.HarnessPreparationFailed{Step: "login", Error: "refused"}}
	for _, report := range []struct {
		name string
		make func(owner *WorkerPermit, record *core.SessionRecord) error
	}{
		{"ready", func(owner *WorkerPermit, record *core.SessionRecord) error {
			_, err := ObserveWorkerRestartOutcome(owner, record.Target, &core.ManagedSessionSnapshot{Operational: core.NewSharedSnapshot(ready)}, nil)
			return err
		}},
		{"preparation-failed", func(owner *WorkerPermit, record *core.SessionRecord) error {
			_, err := ObserveWorkerRestartOutcome(owner, record.Target, &core.ManagedSessionSnapshot{Operational: core.NewSharedSnapshot(failed)}, nil)
			return err
		}},
		{"startup-failed", func(_ *WorkerPermit, record *core.SessionRecord) error {
			_, err := FailUnreadySession(record.ID, "worker failed", record.State, record.UpdatedAt)
			return err
		}},
	} {
		t.Run(report.name, func(t *testing.T) {
			record := session(report.name, "project")
			owner, operation, woken, started := startParkedMoveForTest(t, record)
			if err := report.make(owner, woken); err != nil {
				t.Fatal(err)
			}
			after, err := LoadWorkerRestart(record.ID)
			if err != nil || !reflect.DeepEqual(after, started) {
				t.Fatalf("start = %+v, %v, want %+v", after, err, started)
			}
			if stored, err := LoadSessionRecord(record.ID); err != nil || stored.State != core.SessionStateRunning || !reflect.DeepEqual(stored.NativeSessionID, woken.NativeSessionID) {
				t.Fatalf("session = %+v, %v", stored, err)
			}

			operation.Phase = core.MovePhaseFailed
			if err := SaveMoveOperation(&operation); err != nil {
				t.Fatal(err)
			}
			if err := report.make(owner, woken); err != nil {
				t.Fatal(err)
			}
			after, err = LoadWorkerRestart(record.ID)
			if err != nil {
				t.Fatal(err)
			}
			stored, err := LoadSessionRecord(record.ID)
			if err != nil {
				t.Fatal(err)
			}
			if after != nil && stored.State != core.SessionStateError {
				t.Fatalf("a start without a Move kept its owner: %+v on a %s session", after, stored.State)
			}
		})
	}
}

// A Move that a daemon of the previous revision left mid-boot has no stored
// source, so the upgraded store must say so and settling must keep its settings.
func TestParkedSourceMigrationKeepsAnInFlightWakeWithoutASource(t *testing.T) {
	const child = "MJ_TEST_PARKED_SOURCE_MIGRATION"
	if _, ok := os.LookupEnv(child); !ok {
		targets.NewIsolatedTest(targets.TestName("mj_store::database::worker_restart::tests", "TestParkedSourceMigrationKeepsAnInFlightWakeWithoutASource")).
			Env(child, "1").IsolatedStore(t.TempDir()).Run(t)
		return
	}
	record := session("in-flight", "project")
	record.State = core.SessionStateParked
	schemaTestMust(t, SaveSessionTo(DatabasePath(), &record))
	previous := schemaTestOpen(t, DatabasePath())
	schemaTestExec(t, previous, "ALTER TABLE worker_restart_intents DROP COLUMN parked_source_json")
	rewindSchemaMetadata(t, previous, parkedSourceRevision-1)
	target, err := core.SerdeJSON(record.Target)
	schemaTestMust(t, err)
	schemaTestExec(t, previous, "UPDATE sessions SET state='running', last_profile='destination' WHERE session_id=?1", record.ID)
	schemaTestExec(t, previous, "INSERT INTO worker_restart_intents(session_id,operation_id,target_json,desired_build,phase) VALUES (?1,'earlier-boot',?2,'','awaiting_readiness')", record.ID, string(target))
	schemaTestMust(t, previous.Close())

	writer := InstallIsolatedTestWriter()
	defer writer.Shutdown()
	intent, err := LoadWorkerRestart(record.ID)
	if err != nil || intent == nil || intent.OperationID != "earlier-boot" || intent.HasParkedSource {
		t.Fatalf("in-flight wake after the upgrade: %+v, %v", intent, err)
	}
	permit, err := WorkerTestPermit(context.Background(), record.ID, "recover an earlier wake")
	schemaTestMust(t, err)
	defer permit.Release()
	schemaTestMust(t, FailSessionUnpark(permit.ScopeBlocking(context.Background()), record.ID, "earlier-boot", SessionUnparkFailureRetryable{Detail: "worker exited"}))
	stored, err := LoadSessionRecord(record.ID)
	if err != nil || stored == nil || stored.State != core.SessionStateParked || stored.LastProfile != "destination" {
		t.Fatalf("settled session: %+v, %v", stored, err)
	}
}

func TestParkedTopLevelSessionCommitsWithItsNativeSession(t *testing.T) {
	const child = "MJ_TEST_PARK_TOP_LEVEL"
	if _, ok := os.LookupEnv(child); !ok {
		targets.NewIsolatedTest(targets.TestName("mj_store::database::worker_restart::tests", "TestParkedTopLevelSessionCommitsWithItsNativeSession")).
			Env(child, "1").IsolatedStore(t.TempDir()).Run(t)
		return
	}
	writer := InstallIsolatedTestWriter()
	defer writer.Shutdown()
	record := session("lead", "project")
	record.State = core.SessionStateRunning
	mailboxTestMust(t, SaveSession(&record))
	connection := mailboxTestOpenDefault(t)
	parked, native := record, "after-clear"
	parked.State, parked.NativeSessionID = core.SessionStateParked, &native
	mailboxTestExec(t, connection, "CREATE TRIGGER fail_native BEFORE UPDATE OF native_session_id ON sessions BEGIN SELECT RAISE(ABORT,'injected'); END")
	if err := SaveParkedTopLevelSession(&parked); err == nil {
		t.Fatal("parked without its native session")
	}
	stored, err := LoadSessionRecord(record.ID)
	if err != nil || stored == nil || stored.State != core.SessionStateRunning {
		t.Fatalf("failed park: %#v, %v, want Running", stored, err)
	}
	mailboxTestExec(t, connection, "DROP TRIGGER fail_native")
	mailboxTestMust(t, SaveParkedTopLevelSession(&parked))
	stored, err = LoadSessionRecord(record.ID)
	if err != nil || stored == nil || stored.State != core.SessionStateParked || stored.NativeSessionID == nil || *stored.NativeSessionID != native {
		t.Fatalf("parked: %#v, %v", stored, err)
	}
	// A sub-agent's park must also record when it was parked.
	relation := testSubagent(record.ID, "child")
	subagent := session("child", "project")
	subagent.State = core.SessionStateRunning
	mailboxTestMust(t, SaveSubagentSession(&subagent, &relation))
	subagent.State = core.SessionStateParked
	if err := SaveParkedTopLevelSession(&subagent); err == nil {
		t.Fatal("parked a sub-agent without its park time")
	}
}

// Hard-won: #2353: a wake kept the capture a failed Move held, so the retry restored it over newer work
func TestAWakeReleasesOnlyAFinishedMovesHeldSource(t *testing.T) {
	const childEnv = "MJ_TEST_WAKE_RELEASES_MOVE_SOURCE"
	if _, ok := os.LookupEnv(childEnv); !ok {
		targets.NewIsolatedTest(targets.TestName(
			"mj_store::database::worker_restart::tests",
			"TestAWakeReleasesOnlyAFinishedMovesHeldSource",
		)).
			Env(childEnv, "1").
			IsolatedStore(t.TempDir()).
			Run(t)
		return
	}
	writer := InstallIsolatedTestWriter()
	defer writer.Shutdown()
	connection := mailboxTestOpenDefault(t)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, mode := range []struct {
		name     string
		phase    core.MovePhase
		queue    bool
		inPlace  bool
		released bool
	}{
		{name: "failed", phase: core.MovePhaseFailed, released: true},
		{name: "cancelled", phase: core.MovePhaseCancelled, released: true},
		{name: "running", phase: core.MovePhaseTransferring},
		{name: "destination-admitting-queue", phase: core.MovePhaseFailed, queue: true},
		{name: "in-place", phase: core.MovePhaseDestinationStarting, inPlace: true},
	} {
		t.Run(mode.name, func(t *testing.T) {
			record := session(mode.name, "project")
			record.State = core.SessionStateClosing
			must(SaveSession(&record))
			_, err := PublishTestGeneration(record.ID, 1, 0, "capture", "{}", false)
			must(err)
			must(RecordSuspendGeneration(record.ID, 1, false))
			operation := moveTestOperation(&record)
			operation.OperationID, operation.Checkpoint = "move-"+mode.name, nil
			operation.Phase, operation.QueueAdmissionStarted, operation.InPlace = mode.phase, mode.queue, mode.inPlace
			must(SaveMoveOperation(&operation))
			record.State = core.SessionStateParked
			must(SaveLifecycleSession(&record))
			requireHeld := func(want core.SessionState, held bool) {
				t.Helper()
				stored, err := LoadSessionRecord(record.ID)
				must(err)
				saved, err := LoadMoveOperation(record.ID)
				must(err)
				generation, err := LoadSuspendGeneration(record.ID)
				must(err)
				if stored.State != want || (saved.RecoverySession != nil) != held || (generation != nil) != held {
					t.Fatalf("session %s, source held %v, generation %v; want %s, %v", stored.State, saved.RecoverySession != nil, generation, want, held)
				}
				if saved.Phase != mode.phase || saved.IsResolved() != (!held && mode.phase == core.MovePhaseCancelled) {
					t.Fatalf("Move: phase %v, resolved %v", saved.Phase, saved.IsResolved())
				}
			}
			owner, err := WorkerTestPermit(context.Background(), record.ID, "wake the session")
			must(err)
			defer owner.Release()
			ctx := owner.ScopeBlocking(context.Background())
			intent := WorkerRestartIntent{OperationID: owner.OperationID(), Target: record.Target}
			var destination *core.SessionRecord
			if mode.inPlace {
				moved := record
				moved.LastProfile = "destination"
				destination = &moved
			}
			if mode.released {
				// The release and the wake commit together or not at all.
				mailboxTestExec(t, connection, "CREATE TRIGGER fail_release BEFORE DELETE ON session_suspend_generations BEGIN SELECT RAISE(ABORT,'injected'); END")
				if err := BeginSessionUnpark(ctx, record.ID, &intent, destination, nil); err == nil {
					t.Fatal("the session woke while its Move still held it")
				}
				mailboxTestExec(t, connection, "DROP TRIGGER fail_release")
				requireHeld(core.SessionStateParked, true)
			}
			must(BeginSessionUnpark(ctx, record.ID, &intent, destination, nil))
			requireHeld(core.SessionStateRunning, !mode.released)
			// The worker may have run before the wake failed.
			must(FailSessionUnpark(ctx, record.ID, intent.OperationID, SessionUnparkFailureRetryable{Detail: "worker did not start"}))
			requireHeld(core.SessionStateParked, !mode.released)
			live, err := PublishTestGeneration(record.ID, 2, 1, "after-wake", "{}", false)
			must(err)
			if _, published := live.(PublishOutcomePublished); published != mode.released {
				t.Fatalf("recovery copy after the wake: %T", live)
			}
		})
	}
}

func TestWorkerRestartAWSActivation(t *testing.T) {
	const child = "MJ_TEST_RESTART_AWS"
	if _, ok := os.LookupEnv(child); !ok {
		targets.NewIsolatedTest(targets.TestName("mj_store::database::worker_restart::tests", "TestWorkerRestartAWSActivation")).
			Env(child, "1").IsolatedStore(t.TempDir()).Run(t)
		return
	}
	writer := InstallIsolatedTestWriter()
	defer writer.Shutdown()
	record := session("aws-session", "project")
	record.State = core.SessionStateRunning
	invalid := "unknown"
	record.LaunchedAwsProvider = &invalid
	if err := SaveSession(&record); err == nil {
		t.Fatal("accepted invalid session provider")
	}
	record.LaunchedAwsProvider = nil
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(SaveSession(&record))
	attempt, refusal := core.NewRecoveryGate().TryStart(record.ID, core.BackgroundWorkWorkerReplacement)
	if refusal != nil {
		t.Fatal(refusal)
	}
	defer attempt.Release()
	permit, err := WorkerPermitAcquire(context.Background(), record.ID, attempt)
	must(err)
	defer permit.Release()
	ctx := permit.ScopeBlocking(context.Background())
	id, op := record.ID, permit.OperationID()
	begin := func() {
		t.Helper()
		must(BeginWorkerRestart(ctx, id, &WorkerRestartIntent{OperationID: op, Target: record.Target}))
		must(AdvanceWorkerRestart(ctx, id, op, WorkerRestartPhaseSwapping))
	}
	check := func(want core.WorkerAWS) {
		t.Helper()
		current, err := LoadSessionRecord(id)
		must(err)
		got := current.WorkerAWS()
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("persisted AWS settings = %+v, want %+v", got, want)
		}
	}
	activate := func(want core.WorkerAWS) {
		t.Helper()
		got, err := ActivateWorkerRestart(ctx, id, op, &core.RelayOperationalState{NativeSessionID: new("destination-thread")}, nil)
		must(err)
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("activation = %+v, want %+v", got, want)
		}
		check(want)
	}
	begin()
	if err := RecordWorkerRestartAWS(ctx, id, op, nil, invalid); err == nil {
		t.Fatal("accepted invalid provider")
	}
	team, bedrock := "team", "CLAUDE_CODE_USE_BEDROCK"
	pinned := core.WorkerAWS{StagedAwsProfile: &team, LaunchedAwsProvider: &bedrock}
	must(RecordWorkerRestartAWS(ctx, id, op, &pinned.StagedAwsProfile, bedrock))
	must(RecordWorkerRestartAWS(ctx, id, op, nil, bedrock))
	check(core.WorkerAWS{})
	activate(pinned)
	begin()
	activate(pinned)
	// A settings-only reboot changes login custody without restaging AWS.
	for _, env := range []map[string]string{nil, {"CLAUDE_CODE_USE_VERTEX": "1"}} {
		launch := core.WorkerLaunchConfig{Harness: core.HarnessKindClaude, HarnessHome: "profile", Environment: env}
		choice := launch.LaunchCredentials(core.SshHostOsPosix)
		begin()
		must(RecordWorkerRestartAWS(ctx, id, op, nil, choice))
		check(pinned)
		pinned.LaunchedAwsProvider = &choice
		activate(pinned)
	}
	var clear *string
	begin()
	must(RecordWorkerRestartAWS(ctx, id, op, &clear, ""))
	must(FinishWorkerRestart(ctx, id, op))
	check(pinned)
	begin()
	must(RecordWorkerRestartAWS(ctx, id, op, &clear, ""))
	got, err := MarkSessionWorkerConnectedInWorkspace(ctx, id, nil, record.UpdatedAt, nil, nil)
	must(err)
	unpinned := core.WorkerAWS{LaunchedAwsProvider: new(string)}
	if !reflect.DeepEqual(got, unpinned) {
		t.Fatalf("connected AWS settings = %+v", got)
	}
	check(unpinned)
	activate(unpinned)

	// Direct activation above leaves native identity to its caller. Observed
	// activation must commit the identity and AWS settings together.
	checkObserved := func(want WorkerActivation, pending bool) {
		t.Helper()
		stored, err := LoadSessionRecord(id)
		must(err)
		if !reflect.DeepEqual(WorkerActivationOf(stored), want) {
			t.Fatalf("stored identity or AWS differs from %+v: %+v", want, stored)
		}
		intent, err := LoadWorkerRestart(id)
		must(err)
		if (intent != nil) != pending {
			t.Fatalf("restart = %+v, want pending %v", intent, pending)
		}
	}
	before := WorkerActivation{WorkerAWS: unpinned, NativeSessionID: record.NativeSessionID}
	checkObserved(before, false)
	ready := core.ManagedSessionSnapshot{Operational: core.NewSharedSnapshot(core.RelayOperationalState{NativeSessionID: new("replacement")}), WorkerBuild: new("old")}
	observe := func() (*WorkerActivation, error) {
		return ObserveWorkerRestartOutcome(permit, record.Target, &ready, nil)
	}
	stage := func() {
		t.Helper()
		begin()
		must(RecordWorkerRestartBuild(ctx, id, op, "new"))
		must(RecordWorkerRestartAWS(ctx, id, op, &pinned.StagedAwsProfile, *pinned.LaunchedAwsProvider))
	}
	stage()
	if got, err := observe(); err != nil || got != nil {
		t.Fatalf("wrong build activated: %+v, %v", got, err)
	}
	checkObserved(before, false)
	stage()
	ready.WorkerBuild = new("new")
	connection := mailboxTestOpenDefault(t)
	mailboxTestExec(t, connection, "CREATE TRIGGER fail_activation BEFORE DELETE ON worker_restart_intents BEGIN SELECT RAISE(ABORT,'injected'); END")
	if got, err := observe(); err == nil || !strings.Contains(err.Error(), "injected") || got != nil {
		t.Fatalf("failed activation: %+v, %v", got, err)
	}
	checkObserved(before, true)
	mailboxTestExec(t, connection, "DROP TRIGGER fail_activation")
	checkActivation := func(want WorkerActivation) {
		t.Helper()
		got, err := observe()
		must(err)
		if !reflect.DeepEqual(got, &want) {
			t.Fatalf("activation = %+v, want %+v", got, want)
		}
		checkObserved(want, false)
		got.Apply(&record)
		must(SaveSession(&record))
		checkObserved(want, false)
	}
	replacement := WorkerActivation{WorkerAWS: pinned, NativeSessionID: new("replacement")}
	checkActivation(replacement)
	ready.Operational = core.NewSharedSnapshot(core.RelayOperationalState{CheckpointOnly: true})
	begin()
	checkActivation(replacement)
	begin()
	must(RecordWorkerRestartAWS(ctx, id, op, &clear, ""))
	checkActivation(WorkerActivation{WorkerAWS: unpinned, NativeSessionID: replacement.NativeSessionID})
}

// A pending upgrade still needs its source. Only a committed replacement
// can explain the container's disappearance.
func TestMissingContainerFailsOnlyCurrentParkedMove(t *testing.T) {
	const childEnv = "MJ_TEST_MOVE_CONTAINER_GONE"
	if _, ok := os.LookupEnv(childEnv); !ok {
		targets.NewIsolatedTest(targets.TestName(
			"mj_store::database::worker_restart::tests",
			"TestMissingContainerFailsOnlyCurrentParkedMove",
		)).
			Env(childEnv, "1").
			IsolatedStore(t.TempDir()).
			Run(t)
		return
	}
	writer := InstallIsolatedTestWriter()
	defer writer.Shutdown()

	for _, name := range []string{"current", "pending", "committed"} {
		t.Run(name, func(t *testing.T) {
			record := session(name+"-session", "project")
			record.Checkpoint = nil
			owner, operation, woken, boot := startParkedMoveForTest(t, record)
			ctx := owner.ScopeBlocking(context.Background())
			check := func(target core.TargetLocator, revision string, want bool) {
				t.Helper()
				changed, err := FailParkedMoveForMissingContainer(ctx, record.ID, target, revision)
				if err != nil || changed != want {
					t.Fatalf("changed = %t, %v, want %t", changed, err, want)
				}
			}
			check(record.Target, "stale", false)
			wrong := record.Target.(core.TargetLocatorLocalPodman)
			wrong.ContainerID = "other"
			check(wrong, woken.UpdatedAt, false)
			if owned, err := ParkedMoveOwnsBoot(record.ID); err != nil || !owned {
				t.Fatalf("ownership = %t, %v", owned, err)
			}
			if name != "current" {
				dtMust(BeginContainerUpgrade(record.ID, "upgrade", new(atomic.Bool), targets.ContainerUpgradeTestPlan(record.ID), nil))
			}
			if name == "committed" {
				// Replacement waits for the Move to settle before it can commit.
				if dtMust(TryCommitContainerUpgrade(record.ID, "upgrade", nil)).IsCommitted() {
					t.Fatal("upgrade committed across the pending Move")
				}
				ready := core.RelayOperationalState{NativeSessionID: new("destination-thread")}
				receipt := ParkedMoveReceipt{MoveID: operation.OperationID, BootID: boot.OperationID, State: ParkedMoveApplied}
				dtMust(ActivateWorkerRestart(ctx, record.ID, boot.OperationID, &ready, &receipt))
				if !dtMust(TryCommitContainerUpgrade(record.ID, "upgrade", nil)).IsCommitted() {
					t.Fatal("upgrade did not commit after Move completion")
				}
				current := dtMust(LoadSessionRecord(record.ID))
				check(current.Target, current.UpdatedAt, false)
				// The general loss writer must also ignore this observation.
				if _, changed, err := MarkSessionTargetMissingIfCurrent(record.ID, "missing", "later", current.UpdatedAt); err != nil || changed {
					t.Fatalf("missing container during replacement: changed=%t, %v", changed, err)
				}
				return
			}
			check(record.Target, woken.UpdatedAt, true)
			stored, err := LoadSessionRecord(record.ID)
			if err != nil || stored.State != core.SessionStateError || stored.LastProfile != "destination" || stored.LastError == nil {
				t.Fatalf("session = %+v, %v", stored, err)
			}
			check(record.Target, stored.UpdatedAt, false)
			if !stored.HasResumeSource(nil) {
				t.Fatal("the retained destination no longer offers Resume")
			}
			if notices, err := LoadSessionNotices(record.ID); err != nil || len(notices) != 1 || notices[0].CommandID != operation.NoticeCommandID() {
				t.Fatalf("failure notices = %+v, %v", notices, err)
			}
			if boot, err := LoadWorkerRestart(record.ID); err != nil || boot != nil {
				t.Fatalf("boot = %+v, %v", boot, err)
			}
			if move, err := LoadMoveOperation(record.ID); err != nil || move.Phase != core.MovePhaseFailed {
				t.Fatalf("move = %+v, %v", move, err)
			}
		})
	}
}

func startParkedMoveForTest(t *testing.T, record core.SessionRecord) (*WorkerPermit, core.MoveOperation, *core.SessionRecord, *WorkerRestartIntent) {
	t.Helper()
	record.State = core.SessionStateParked
	if err := SaveSession(&record); err != nil {
		t.Fatal(err)
	}
	operation := core.MoveOperation{
		OperationID:     "move-" + record.ID,
		Selection:       core.MoveSelection{SessionID: record.ID, ProfileID: new("destination")},
		SourceProfileID: record.LastProfile,
		Phase:           core.MovePhaseDestinationStarting,
		InPlace:         true,
		Queue:           core.ResumeQueueDispositionStart,
	}
	if err := SaveMoveOperation(&operation); err != nil {
		t.Fatal(err)
	}
	owner, err := WorkerTestPermit(context.Background(), record.ID, "wake the session")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(owner.Release)
	ctx := owner.ScopeBlocking(context.Background())
	destination := record
	destination.LastProfile = *operation.Selection.ProfileID
	intent := WorkerRestartIntent{OperationID: owner.OperationID(), Target: record.Target}
	if err := BeginSessionUnpark(ctx, record.ID, &intent, &destination, nil); err != nil {
		t.Fatal(err)
	}
	woken, err := LoadSessionRecord(record.ID)
	if err != nil {
		t.Fatal(err)
	}
	started, err := LoadWorkerRestart(record.ID)
	if err != nil || started == nil || !started.HasParkedSource {
		t.Fatalf("start = %+v, %v", started, err)
	}
	return owner, operation, woken, started
}

func TestSwapMoveSourceForCheckpointCommitsPhaseAndMarkerTogether(t *testing.T) {
	const child = "MJ_TEST_SWAP_MOVE_SOURCE"
	if _, ok := os.LookupEnv(child); !ok {
		targets.NewIsolatedTest(targets.TestName("mj_store::database::worker_restart::tests", "TestSwapMoveSourceForCheckpointCommitsPhaseAndMarkerTogether")).
			Env(child, "1").IsolatedStore(t.TempDir()).Run(t)
		return
	}
	writer := InstallIsolatedTestWriter()
	defer writer.Shutdown()
	record := session("swap-session", "project")
	record.State = core.SessionStateRunning
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(SaveSession(&record))
	permit, err := WorkerTestPermit(t.Context(), record.ID, "swap Move source")
	must(err)
	defer permit.Release()
	ctx := permit.ScopeBlocking(t.Context())
	id := record.ID
	move := core.MoveOperation{
		OperationID:     "move-" + id,
		Selection:       core.MoveSelection{SessionID: id, ProfileID: new("destination")},
		SourceProfileID: record.LastProfile,
		Phase:           core.MovePhaseCapturing,
		Queue:           core.ResumeQueueDispositionStart,
	}
	must(SaveMoveOperation(&move))
	must(permit.BeginRestart(ctx, record.Target, ""))
	op := permit.BootID()

	check := func(phase WorkerRestartPhase, marker bool, when string) {
		t.Helper()
		got, err := WorkerRestartPhaseOf(id)
		if err != nil || got == nil || *got != phase {
			t.Fatalf("%s: restart phase = %v, %v; want %v", when, got, err, phase)
		}
		if move.SourceCheckpointOnly != marker {
			t.Fatalf("%s: in-memory marker = %v, want %v", when, move.SourceCheckpointOnly, marker)
		}
		stored, err := LoadMoveOperation(id)
		if err != nil || stored == nil || stored.SourceCheckpointOnly != marker {
			t.Fatalf("%s: stored Move = %+v, %v; want marker %v", when, stored, err, marker)
		}
	}
	check(WorkerRestartPhasePrepared, false, "before")

	connection := mailboxTestOpenDefault(t)
	mailboxTestExec(t, connection, "CREATE TRIGGER fail_move_write BEFORE UPDATE ON session_moves BEGIN SELECT RAISE(ABORT,'injected'); END")
	if err := SwapMoveSourceForCheckpoint(ctx, id, op, &move); err == nil || !strings.Contains(err.Error(), "injected") {
		t.Fatalf("failed Move write = %v", err)
	}
	check(WorkerRestartPhasePrepared, false, "after failed Move write")
	mailboxTestExec(t, connection, "DROP TRIGGER fail_move_write")

	must(SwapMoveSourceForCheckpoint(ctx, id, op, &move))
	check(WorkerRestartPhaseSwapping, true, "after success")
}
