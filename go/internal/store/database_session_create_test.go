// Port of the tests in mj-store/src/database/session_create.rs.

package store

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// Hard-won: #1675: interrupted Create reused its retired worker projection
func TestCreateRetryResetsOnlyTheRetiredWorkerProjection(t *testing.T) {
	const child = "MJ_TEST_CREATE_PROJECTION_RESET"
	if _, ok := os.LookupEnv(child); !ok {
		targets.NewIsolatedTest(targets.TestName("database::session_create::tests",
			"TestCreateRetryResetsOnlyTheRetiredWorkerProjection")).
			Env(child, "1").
			Env("MJ_INSTANCE", "create-projection-reset").
			IsolatedStore(t.TempDir()).
			Run(t)
		return
	}

	writer := InstallIsolatedTestWriter()
	record := session("retry", "project")
	record.State = core.SessionStateDisconnected
	retiredTitle, retiredNative := "Retired title", "retired-native"
	record.ACPSessionTitle = &retiredTitle
	record.NativeSessionID = &retiredNative
	if err := SaveNewSession(&record, nil, nil, false); err != nil {
		t.Fatal(err)
	}
	intents, err := LoadSessionCreateIntents()
	if err != nil {
		t.Fatal(err)
	}
	if len(intents) != 1 {
		t.Fatalf("intents = %#v", intents)
	}

	if _, err := submitDatabaseWrite("seed legacy Create projection", func(connection *Connection) (struct{}, error) {
		_, err := connection.Exec(`UPDATE materialized_sessions SET applied_event_ordinal=42,
                    applied_event_digest=replace(applied_event_digest,'0','a'),
                    session_title='Retired title', last_activity_at_ms=7,
                    input_required_event_frontier=42, operator_away_event_frontier=41
                    WHERE session_id='retry';
                 INSERT INTO materialized_transcript_items(session_id,stable_id,position,
                    created_at_ms,last_changed_at_ms,body_json)
                    VALUES ('retry','first',1,1,1,'{}');
                 INSERT INTO materialized_queued_prompts(session_id,ordinal,command_id,
                    content_json,queued_at_ms) VALUES ('retry',0,'queued','[]',1);
                 INSERT INTO api_config_results(session_id,command_id,error) VALUES ('retry','config',NULL);
                 INSERT INTO worker_restart_intents(session_id,operation_id,target_json,desired_build,phase)
                    VALUES ('retry','worker-start','{}','old','prepared');
                 INSERT INTO startup_steps(session_id,command_id,step_json)
                    VALUES ('retry','startup','{}');
                 INSERT INTO mailbox_outbox(event_key,target_session_id,event_json,wake,created_at)
                    VALUES ('mail','retry','{}',0,'now');
                 INSERT INTO detached_drafts(draft_id,workspace_id,session_id,source,saved_at,text)
                    SELECT 'draft',workspace_id,'retry','terminal','now','unsent'
                    FROM session_contexts WHERE session_id='retry';
                 INSERT INTO session_turn_usage VALUES ('retry','usage',2,1,'{}');
                 INSERT INTO session_provider_cost VALUES ('retry','{}');
                 INSERT INTO mailbox_delivery_state(session_id,event_key,sender_session_id,from_parent,delivery_path,carrier_command_id,accepted_ordinal,claimed_ordinal,updated_at_ms)
                    VALUES ('retry','mail','sender',0,'wake','old-wake',40,41,7);`)
		return struct{}{}, err
	}); err != nil {
		t.Fatal(err)
	}

	record.State = core.SessionStateProvisioning
	if err := ResetSessionForCreateRetry(&record); err != nil {
		t.Fatal(err)
	}

	ordinal, digest, found, err := MaterializedEventFrontier("retry")
	if err != nil {
		t.Fatal(err)
	}
	if !found || ordinal != 0 || digest != core.RelayEventGenesisDigest {
		t.Fatalf("frontier = %d %q (found %t)", ordinal, digest, found)
	}
	connection, err := openReader(DatabasePath())
	if err != nil {
		t.Fatal(err)
	}
	var cleared bool
	if err := connection.QueryRow(`SELECT session_title IS NULL AND last_activity_at_ms IS NULL
                    AND input_required_event_frontier=0 AND operator_away_event_frontier=0
             FROM materialized_sessions WHERE session_id='retry'`).Scan(&cleared); err != nil {
		t.Fatal(err)
	}
	if !cleared {
		t.Fatal("the retired projection's session fields survived")
	}
	for _, table := range []struct {
		name     string
		expected int64
	}{
		{"materialized_transcript_items", 0},
		{"materialized_queued_prompts", 0},
		{"api_config_results", 0},
		{"worker_restart_intents", 0},
		{"startup_steps", 1},
		{"mailbox_outbox", 1},
		{"mailbox_delivery_state", 1},
		{"detached_drafts", 1},
		{"session_turn_usage", 1},
		{"session_provider_cost", 1},
	} {
		var count int64
		if err := connection.QueryRow("SELECT count(*) FROM " + table.name).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count != table.expected {
			t.Fatalf("%s: %d rows, want %d", table.name, count, table.expected)
		}
	}
	connection.Close()
	claim := core.MaterializedSessionMutation{
		Transcript: []core.TranscriptMutation{core.TranscriptMutationUpsert{Item: core.TranscriptItem{
			StableID:        "new-item",
			Position:        1,
			CreatedAtMs:     1,
			LastChangedAtMs: 1,
			Body:            core.TranscriptBodySystem{Text: "new"},
		}}},
		MailboxDeliveries: []core.MaterializedMailboxDeliveryEvent{
			core.MaterializedMailboxDeliveryEventClaimedByCommand{
				EventKeys:        []string{"mail"},
				CarrierCommandID: "new-wake",
				Path:             core.ProjectedMailboxPathWake,
				Ordinal:          1,
			},
		},
	}
	if generation, err := ReadProjectionGeneration("retry"); err != nil || generation != 1 {
		t.Fatalf("generation = %d, %v", generation, err)
	}
	_, err = ApplyProjectionEvent("retry", 0, 1, core.RelayEventGenesisDigest, EventDigest(1), &claim)
	var superseded *ProjectionSupersededError
	if !errors.As(err, &superseded) {
		t.Fatalf("stale apply = %v, want a superseded projection", err)
	}
	if ordinal, _, _, err := MaterializedEventFrontier("retry"); err != nil || ordinal != 0 {
		t.Fatalf("frontier = %d, %v", ordinal, err)
	}
	if generation, err := ReadProjectionGeneration("retry"); err != nil || generation != 1 {
		t.Fatalf("generation = %d, %v", generation, err)
	}
	connection, err = openReader(DatabasePath())
	if err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"materialized_transcript_items", "session_steering", "materialized_queued_prompts"} {
		var count uint64
		if err := connection.QueryRow("SELECT count(*) FROM " + table).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count != 0 {
			t.Fatalf("%s: %d rows, want 0", table, count)
		}
	}
	var staleCarrier string
	if err := connection.QueryRow("SELECT carrier_command_id FROM mailbox_delivery_state WHERE session_id='retry' AND event_key='mail'").Scan(&staleCarrier); err != nil {
		t.Fatal(err)
	}
	if staleCarrier != "old-wake" {
		t.Fatalf("carrier = %q", staleCarrier)
	}
	connection.Close()
	generation, err := ReadProjectionGeneration("retry")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ApplyProjectionEvent("retry", generation, 1, core.RelayEventGenesisDigest, EventDigest(1), &claim); err != nil {
		t.Fatal(err)
	}
	connection, err = openReader(DatabasePath())
	if err != nil {
		t.Fatal(err)
	}
	var carrier string
	if err := connection.QueryRow("SELECT carrier_command_id FROM mailbox_delivery_state WHERE session_id='retry' AND event_key='mail'").Scan(&carrier); err != nil {
		t.Fatal(err)
	}
	if carrier != "new-wake" {
		t.Fatalf("carrier = %q", carrier)
	}
	connection.Close()
	reset, err := LoadSessionRecord("retry")
	if err != nil {
		t.Fatal(err)
	}
	if reset == nil {
		t.Fatal("the reset session is missing")
	}
	if reset.State != core.SessionStateProvisioning {
		t.Fatalf("state = %v", reset.State)
	}
	if reset.ACPSessionTitle != nil {
		t.Fatalf("acp session title = %q", *reset.ACPSessionTitle)
	}
	if reset.NativeSessionID != nil {
		t.Fatalf("native session id = %q", *reset.NativeSessionID)
	}
	unchanged, err := LoadSessionCreateIntents()
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(unchanged, intents) {
		t.Fatalf("intents = %#v, want %#v", unchanged, intents)
	}

	if err := DiscardSessionCreateIntent("retry", intents[0].OperationID); err != nil {
		t.Fatal(err)
	}
	if err := ResetSessionForCreateRetry(&record); err == nil {
		t.Fatal("a settled Create was reset")
	}
	running := *reset
	running.State = core.SessionStateRunning
	newNative := "new-native"
	running.NativeSessionID = &newNative
	if err := SaveSession(&running); err != nil {
		t.Fatal(err)
	}
	if err := ResetSessionForCreateRetry(&record); err == nil {
		t.Fatal("a running session was reset for Create")
	}
	committed, err := LoadSessionRecord("retry")
	if err != nil {
		t.Fatal(err)
	}
	if committed == nil || committed.State != core.SessionStateRunning ||
		committed.NativeSessionID == nil || *committed.NativeSessionID != "new-native" {
		t.Fatalf("committed = %#v", committed)
	}
	if err := writer.Shutdown(); err != nil {
		t.Fatal(err)
	}
}

// Hard-won: 4e82c9302e: session_create_end mixed an SQL intent check with a stale cached session record
func TestSessionCreateEndReadsFailureBeforeCachePublication(t *testing.T) {
	const child = "MJ_TEST_CREATE_END_SNAPSHOT"
	if _, ok := os.LookupEnv(child); !ok {
		targets.NewIsolatedTest(targets.TestName("database::session_create::tests",
			"TestSessionCreateEndReadsFailureBeforeCachePublication")).
			Env(child, "1").
			Env("MJ_INSTANCE", "create-end-snapshot").
			IsolatedStore(t.TempDir()).
			Run(t)
		return
	}

	owner := InstallIsolatedTestWriter()
	record := session("cancelled-create", "project")
	record.State = core.SessionStateProvisioning
	if err := SaveNewSession(&record, nil, nil, false); err != nil {
		t.Fatal(err)
	}

	id := record.ID
	record.State = core.SessionStateStartupCleanup
	lastError := "creation cancelled"
	record.LastError = &lastError
	committed := make(chan struct{}, 1)
	publish := make(chan struct{}, 1)
	write := make(chan error, 1)
	go func() {
		_, err := submitDatabaseWrite("settle cancelled create", func(connection *Connection) (struct{}, error) {
			tx, err := connection.Begin()
			if err != nil {
				return struct{}{}, err
			}
			defer tx.Rollback()
			if err := updateLifecycleFields(tx, &record); err != nil {
				return struct{}{}, err
			}
			if err := tx.Commit(); err != nil {
				return struct{}{}, err
			}
			committed <- struct{}{}
			<-publish
			return struct{}{}, nil
		})
		write <- err
	}()
	select {
	case <-committed:
	case err := <-write:
		t.Fatalf("the write ended before it committed: %v", err)
	}
	cached, cachedErr := LoadSessionRecord(id)
	outcome, outcomeErr := SessionCreateEnd(id)
	publish <- struct{}{}
	if err := <-write; err != nil {
		t.Fatal(err)
	}

	if cachedErr != nil {
		t.Fatal(cachedErr)
	}
	if cached == nil {
		t.Fatal("the cached record is missing")
	}
	if cached.State != core.SessionStateProvisioning {
		t.Fatalf("cached state = %v", cached.State)
	}
	if outcomeErr != nil {
		t.Fatal(outcomeErr)
	}
	if failed, ok := outcome.(CreateEndFailed); !ok || failed.Message != "creation cancelled" {
		t.Fatalf("outcome = %#v", outcome)
	}
	if err := owner.Shutdown(); err != nil {
		t.Fatal(err)
	}
}

func TestEc2ReplacementOnlyRefusesNewCreateIntents(t *testing.T) {
	if !delegationIsolated(t, "MJ_TEST_EC2_INTENTS", "ec2-intents", t.Name()) {
		return
	}
	writer := InstallIsolatedTestWriter()
	defer writer.Shutdown()
	op := strings.Repeat("a", 32)
	identity := filepath.Join(core.Ec2RecordsDir(), op, "id_ed25519")
	runtime := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "host", IdentityFile: &identity}})
	parent := session("parent", "project")
	parent.State = core.SessionStateRunning
	parent.TargetRuntime = &runtime
	parent.Target = core.TargetLocatorSshPodman{Host: "host", ContainerID: "owner", WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{}}
	runtime.Kind = core.LocatorKindName(parent.Target)
	delegationMust(t, SaveSession(&parent))
	create := func(id string) core.SessionRecord {
		s := session(id, "project")
		s.State = core.SessionStateProvisioning
		s.Target, s.NativeSessionID, s.Checkpoint = nil, nil, nil
		s.TargetTemplateID, s.TargetRuntime = "spot", &runtime
		return s
	}
	retry := create("retry")
	retry.State, retry.TargetRuntime = core.SessionStateError, nil
	delegationMust(t, SaveSession(&retry))
	delivery := startupTestDelivery("retry-start", new("retry-group"))
	delivery.SessionID = retry.ID
	_, err := EnqueueStartupDeliveries([]StartupDelivery{delivery})
	delegationMust(t, err)
	delegationMust(t, SetStartupDeliveryPhase(delivery.CommandID, "failed", new("launch failed")))
	register := func(id, key string, own bool) (core.SubagentRecord, bool, error) {
		child := create(id)
		if !own {
			child.TargetRuntime = nil
		}
		relation := testSubagent(parent.ID, id)
		relation.RequestKey = key
		return RegisterSubagentWithStartupAdmitted(&child, &relation, nil, nil, nil, own, nil, "")
	}
	_, _, err = register("accepted", "existing", false)
	delegationMust(t, err)
	before, err := LoadSessionCreateIntents()
	delegationMust(t, err)
	row := core.Ec2HostReplacementRecord{TargetName: "spot", ReplacementID: "r", OldOperation: op, Phase: core.Ec2ReplacementPhasePreprovisioning, StartedAt: parent.CreatedAt, UpdatedAt: parent.UpdatedAt}
	if _, ok, err := ClaimEc2HostReplacement(row); err != nil || !ok {
		t.Fatalf("claim %v %v", ok, err)
	}
	refused := func(err error) {
		t.Helper()
		r, ok := core.RefusalOf(err)
		if !ok || r.Kind() != core.RefusalKindPrecondition || r.IsFinal() || !strings.Contains(r.Message(), "EC2 host replacement for target spot is in progress") {
			t.Fatalf("unexpected refusal %v", err)
		}
	}
	top := create("top")
	_, err = SaveNewSessionWithPreferences(&top, nil, NewSessionPreferences{})
	refused(err)
	_, _, err = register("child", "new", false)
	refused(err)
	_, _, err = register("standalone", "own", true)
	refused(err)
	_, err = BeginFailedLaunchRetry(retry, op, "")
	refused(err)
	if step, err := LoadStartupDelivery(delivery.CommandID); err != nil || step == nil || step.Phase != "failed" {
		t.Fatalf("retry group changed %v %v", step, err)
	}
	if failed, err := ReadFailedLaunchRecord(retry.ID); err != nil || failed == nil {
		t.Fatalf("retry changed %v %v", failed, err)
	}
	if replay, created, err := register("duplicate", "existing", false); err != nil || created || replay.ChildSessionID != "accepted" {
		t.Fatalf("replay %+v %v %v", replay, created, err)
	}
	for _, id := range []string{"top", "child", "standalone", "duplicate"} {
		if child, err := LoadSubagent(id); err != nil || child != nil {
			t.Fatalf("unexpected relation %v %v", child, err)
		}
		if rec, err := ReadDurableSessionRecord(id); err != nil || rec != nil {
			t.Fatalf("unexpected %s: %v %v", id, rec, err)
		}
	}
	if after, err := LoadSessionCreateIntents(); err != nil || len(before) != 1 || !reflect.DeepEqual(before, after) {
		t.Fatalf("intents %v -> %v %v", before, after, err)
	}
	if _, ok, err := UpdateEc2HostReplacementCAS("spot", "r", row.Phase, func(row *core.Ec2HostReplacementRecord) error {
		row.Phase = core.Ec2ReplacementPhasePreprovisionAborted
		return nil
	}); err != nil || !ok {
		t.Fatalf("abort %v %v", ok, err)
	}
	delegationMust(t, SaveNewSession(&top, nil, nil, false))
}

func failedRemoteLaunch(id string) core.SessionRecord {
	record := session(id, "project")
	record.State = core.SessionStateError
	record.Target, record.NativeSessionID, record.Checkpoint = nil, nil, nil
	record.TargetTemplateID = "remote"
	runtime := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateSshPodman{SSH: core.SshConnection{Host: "builder"}})
	runtime.MachineFingerprint = "old-machine"
	record.TargetRuntime = &runtime
	return record
}

func TestFailedLaunchRetryRequiresSettledCleanup(t *testing.T) {
	if !delegationIsolated(t, "MJ_TEST_RETRY_CLEANUP", "retry-cleanup", t.Name()) {
		return
	}
	writer := InstallIsolatedTestWriter()
	defer writer.Shutdown()
	for id, fingerprint := range map[string]string{"published": "new-machine", "reserved": ""} {
		t.Run(id, func(t *testing.T) {
			record := failedRemoteLaunch(id)
			record.State = core.SessionStateStartupCleanup
			if id == "published" {
				record.Target = core.TargetLocatorSshPodman{Host: "builder", ContainerID: "old-container", WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{}}
			}
			delegationMust(t, SaveSession(&record))
			before, err := ReadFailedLaunchRecord(id)
			delegationMust(t, err)
			if before == nil || before.State != core.SessionStateStartupCleanup || !reflect.DeepEqual(before.Target, record.Target) || before.TargetRuntime == nil || before.TargetRuntime.MachineFingerprint != "old-machine" {
				t.Fatalf("pending cleanup must be eligible for preflight: %+v", before)
			}
			env, err := SessionEnvironment(id)
			delegationMust(t, err)
			if env == nil || env.Phase != EnvironmentPhaseActive || env.Placement.Runtime == nil || env.Placement.Runtime.MachineFingerprint != "old-machine" {
				t.Fatalf("missing old reservation: %+v", env)
			}

			// The writer must check durable state even if the caller saw settled cleanup.
			expected := *before
			expected.State, expected.Target = core.SessionStateError, nil
			for _, snapshot := range []core.SessionRecord{*before, expected} {
				op, err := BeginFailedLaunchRetry(snapshot, "", fingerprint)
				delegationMust(t, err)
				if op != nil {
					t.Errorf("accepted retry during cleanup with caller state %v: %s", snapshot.State, *op)
					break
				}
			}
			after, err := ReadDurableSessionRecord(id)
			delegationMust(t, err)
			if !reflect.DeepEqual(before, after) {
				t.Errorf("retry changed pending cleanup: %+v", after)
			}
			retained, err := SessionEnvironment(id)
			delegationMust(t, err)
			if !reflect.DeepEqual(env, retained) {
				t.Errorf("retry changed old environment: %+v", retained)
			}
			intents, err := LoadSessionCreateIntents()
			delegationMust(t, err)
			if len(intents) != 0 {
				t.Errorf("unexpected create intents: %+v", intents)
			}
		})
	}
}

func TestFailedLaunchRetryReplacesAdmittedMachine(t *testing.T) {
	if !delegationIsolated(t, "MJ_TEST_RETRY_MACHINE", "retry-machine", t.Name()) {
		return
	}
	writer := InstallIsolatedTestWriter()
	defer writer.Shutdown()
	for id, fingerprint := range map[string]string{"changed": "new-machine", "unknown": ""} {
		record := failedRemoteLaunch(id)
		delegationMust(t, SaveSession(&record))
		failed, err := ReadFailedLaunchRecord(id)
		delegationMust(t, err)
		if failed == nil || failed.State != core.SessionStateError || failed.Target != nil || failed.TargetRuntime == nil {
			t.Fatalf("%s missing settled launch", id)
		}
		op, err := BeginFailedLaunchRetry(*failed, "", fingerprint)
		delegationMust(t, err)
		if op == nil {
			t.Fatal("retry was not accepted")
		}
		saved, err := ReadDurableSessionRecord(id)
		delegationMust(t, err)
		if saved == nil || saved.State != core.SessionStateProvisioning || saved.Target != nil || saved.TargetRuntime == nil || saved.TargetRuntime.MachineFingerprint != fingerprint {
			t.Fatalf("retry %s did not persist fingerprint %q", id, fingerprint)
		}
		intents, err := LoadSessionCreateIntents()
		delegationMust(t, err)
		if !slices.Contains(intents, SessionCreateIntent{SessionID: id, OperationID: *op}) {
			t.Fatalf("missing retry intent for %s in %+v", id, intents)
		}
		if failed.TargetRuntime.MachineFingerprint != "old-machine" {
			t.Fatal("retry modified the original settings")
		}
	}
}

func expectDestroyRefusal(t *testing.T, err error) {
	t.Helper()
	r, ok := core.RefusalOf(err)
	if !ok || !r.IsFinal() || !strings.Contains(r.Message(), "being destroyed") {
		t.Fatalf("expected destroy refusal, got %v", err)
	}
}

func expectTerminatedRefusal(t *testing.T, err error) {
	t.Helper()
	if r, ok := core.RefusalOf(err); !ok || !r.IsFinal() || !strings.Contains(r.Message(), "terminated or replaced") {
		t.Fatalf("expected termination refusal, got %v", err)
	}
}

func ec2ProvisioningSession(id string) core.SessionRecord {
	identity := filepath.Join(core.Ec2RecordsDir(), id, "id_ed25519")
	runtime := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "host", IdentityFile: &identity}})
	s := session(id, "project")
	s.State = core.SessionStateProvisioning
	s.Target, s.NativeSessionID, s.Checkpoint = nil, nil, nil
	s.TargetTemplateID, s.TargetRuntime = "spot", &runtime
	s.AdditionalMounts = nil
	return s
}

func TestEc2DestroyAdmission(t *testing.T) {
	if !delegationIsolated(t, "MJ_TEST_EC2_DESTROY", "ec2-destroy", t.Name()) {
		return
	}
	writer := InstallIsolatedTestWriter()
	defer writer.Shutdown()
	for _, kind := range []string{"create", "resume", "retry"} {
		t.Run(kind, func(t *testing.T) {
			s := ec2ProvisioningSession(kind)
			prepare := func(id string) core.SessionRecord {
				rec := s
				rec.ID = id
				if kind == "create" {
					return rec
				}
				old := rec
				old.TargetRuntime = nil
				old.State = core.SessionStateStopped
				if kind == "retry" {
					old.State = core.SessionStateError
				}
				dtOK(t, SaveSession(&old))
				if kind == "retry" {
					delivery := startupTestDelivery(id+"-start", new(id+"-group"))
					delivery.SessionID = id
					_, err := EnqueueStartupDeliveries([]StartupDelivery{delivery})
					dtOK(t, err)
					dtOK(t, SetStartupDeliveryPhase(delivery.CommandID, "failed", new("launch failed")))
				}
				return rec
			}
			launch := func(rec core.SessionRecord) error {
				switch kind {
				case "resume":
					return AcceptResumedSession(&rec, &SessionResumeOptions{})
				case "retry":
					_, err := BeginFailedLaunchRetry(rec, core.Ec2RuntimeOperation(rec.TargetRuntime), "")
					return err
				default:
					_, err := SaveNewSessionWithPreferences(&rec, nil, NewSessionPreferences{})
					return err
				}
			}
			dtOK(t, launch(prepare(s.ID)))
			got, err := ClaimEc2Destroy(kind, nil, "spot", false)
			dtOK(t, err)
			if len(got) != 1 || got[0].SessionID != s.ID || got[0].State != core.SessionStateProvisioning {
				t.Fatalf("blockers %+v", got)
			}
			dtOK(t, Ec2LaunchBlockedRefusal(kind, "spot"))
			_, err = ClaimEc2Destroy(kind, nil, "spot", true)
			dtOK(t, err)
			blocked := prepare(kind + "-blocked")
			expectDestroyRefusal(t, launch(blocked))
			for _, operation := range []string{kind, kind + "-direct"} {
				dtOK(t, RecordEc2Termination(Ec2TerminatedOperationRecord{Operation: operation, TargetName: "spot"}))
				blocked.TargetRuntime = ec2ProvisioningSession(operation).TargetRuntime
				expectTerminatedRefusal(t, Ec2PlacementRefusal(operation, "spot"))
				expectTerminatedRefusal(t, launch(blocked))
			}
			blocked.TargetRuntime = ec2ProvisioningSession(kind + "-new").TargetRuntime
			dtOK(t, launch(blocked))
		})
	}
	parent := ec2ProvisioningSession("parent")
	parent.Target = core.TargetLocatorSshBare{Host: "host", Workspace: "/srv/parent"}
	parent.State = core.SessionStateRunning
	dtOK(t, SaveSession(&parent))
	_, err := ClaimEc2Destroy(parent.ID, nil, "spot", true)
	dtOK(t, err)
	child := ec2ProvisioningSession("child")
	child.TargetRuntime = nil
	relation := testSubagent(parent.ID, child.ID)
	expectDestroyRefusal(t, SaveSubagentSession(&child, &relation))
	adopted := parent
	adopted.ID = "adopted"
	adopted.State = core.SessionStateDisconnected
	adopted.Target = core.TargetLocatorSshBare{Host: "host", Workspace: "/srv/adopted"}
	adopt := func() error {
		accepted := dtMust(EnqueueAdoptedSession(t.Context(), adopted, nil, nil, adopted.UpdatedAt, struct{}{}))
		return dtMust(accepted.Finish()).Err
	}
	expectDestroyRefusal(t, adopt())
	for _, operation := range []string{parent.ID, "adopt-direct"} {
		dtOK(t, RecordEc2Termination(Ec2TerminatedOperationRecord{Operation: operation, TargetName: "spot"}))
		adopted.TargetRuntime = ec2ProvisioningSession(operation).TargetRuntime
		expectTerminatedRefusal(t, adopt())
	}
	adopted.TargetRuntime = ec2ProvisioningSession("adopt-new").TargetRuntime
	dtOK(t, adopt())
	env := dtMust(SessionEnvironment(parent.ID))
	parent.State, parent.Target = core.SessionStateProvisioning, nil
	dtOK(t, RestoreResumedSession(&parent, env.ID))
	move := moveTestOperation(&parent)
	move.Phase = core.MovePhaseCancelled
	dtOK(t, SaveMoveOperation(&move))
	dtOK(t, SettleSupersededMoveSource(&parent, nil, move.OperationID, false))
}

// Independent connections model the CLI and daemon racing at BEGIN IMMEDIATE.
func TestEc2DestroyConcurrentResume(t *testing.T) {
	t.Setenv("MJ_DATA_DIR", t.TempDir())
	s := ec2ProvisioningSession("resume")
	old := s
	old.State = core.SessionStateStopped
	old.TargetRuntime = nil
	writer := InstallIsolatedTestWriter()
	defer writer.Shutdown()
	dtOK(t, SaveSession(&old))
	cli := dtMust(open(DatabasePath()))
	defer cli.Close()
	resumed := make(chan error, 1)
	go func() { resumed <- AcceptResumedSession(&s, &SessionResumeOptions{}) }()
	blocking, err := claimEc2DestroyWith(cli, s.ID, nil, "spot", false)
	resumeErr := <-resumed
	dtOK(t, err)
	if len(blocking) == 0 {
		expectDestroyRefusal(t, resumeErr)
		return
	}
	dtOK(t, resumeErr)
	if len(blocking) != 1 || blocking[0].SessionID != s.ID {
		t.Fatalf("blockers %+v", blocking)
	}
	dtOK(t, Ec2LaunchBlockedRefusal(s.ID, "spot"))
}

func TestConcurrentCreateCommandHasOneDurableOwner(t *testing.T) {
	path := dtDatabase(t, "store.sqlite3")
	dtOK(t, schemaTestWriter(t, path).Close())
	stampSchemaVersion(t, path, createCommandRevision-1)
	db := schemaTestWriter(t, path)
	defer db.Close()
	prefs := NewSessionPreferences{CreateCommand: &CreateCommand{ID: "retry", Digest: "same"}}
	result := make(chan error, 2)
	for _, id := range []string{"a", "b"} {
		go func() {
			record := session(id, "project")
			record.State = core.SessionStateProvisioning
			_, err := saveNewSessionWithPreferencesTo(path, &record, nil, prefs)
			result <- err
		}()
	}
	a, b := <-result, <-result
	if (a == nil) == (b == nil) {
		t.Fatalf("write results: %v, %v", a, b)
	}
	var count, joined int
	schemaTestRow(t, db, "SELECT count(*),count(c.command_id) FROM sessions s LEFT JOIN session_create_commands c ON c.session_id=s.session_id", nil, &count, &joined)
	if count != 1 || joined != 1 {
		t.Fatalf("sessions=%d with receipts=%d", count, joined)
	}
}

// A registration that loses its command ID to a cancellation fails with
// ErrCreateCommandTaken before its project registration or any session write.
func TestRegistrationLosingToCancelledCommandWritesNothing(t *testing.T) {
	t.Setenv("MJ_DATA_DIR", t.TempDir())
	writer := InstallIsolatedTestWriter()
	defer writer.Shutdown()
	receipt, err := CancelCreateCommand("cancelled")
	dtOK(t, err)
	dtEqual(t, *receipt, CreateReceipt{Status: CreateStatusCancelled})

	record := session("late", "project")
	record.State = core.SessionStateProvisioning
	registered := false
	_, err = SaveNewSessionWithPreferences(&record, nil, NewSessionPreferences{
		CreateCommand:   &CreateCommand{ID: "cancelled", Digest: "d"},
		RegisterProject: func(*Transaction, *core.SessionRecord) error { registered = true; return nil },
	})
	if _, refused := core.RefusalOf(err); !refused || !errors.Is(err, ErrCreateCommandTaken) || registered {
		t.Fatalf("registration error = %v, project registered = %v", err, registered)
	}
	if ok, err := HasSessionCreateIntent(record.ID); err != nil || ok {
		t.Fatalf("create intent %v (%v) after a losing registration", ok, err)
	}
}
