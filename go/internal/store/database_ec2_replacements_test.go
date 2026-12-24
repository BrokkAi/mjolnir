package store

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

func TestMigration197AddsEc2HostReplacementsCompatible(t *testing.T) {
	c, err := openWriter(filepath.Join(t.TempDir(), "store.sqlite3"))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	var floor int
	if err := c.QueryRow("SELECT minimum_compatible_version FROM schema_compatibility").Scan(&floor); err != nil {
		t.Fatal(err)
	}
	_, err = c.Exec(`DROP TABLE ec2_host_replacements; DROP TRIGGER clear_parked_host_loss_suppression; ALTER TABLE subagent_sessions DROP COLUMN parked_host_loss_suppressed; DROP TABLE oracle_pool_members; DROP TABLE oracle_pool_rounds; ALTER TABLE session_turn_selections DROP COLUMN harness_kind; ALTER TABLE session_turn_selections DROP COLUMN model_identity; UPDATE schema_compatibility SET minimum_compatible_version=193 WHERE singleton=1; DELETE FROM schema_migrations WHERE version>=197; PRAGMA user_version=196;`)
	if err != nil {
		t.Fatal(err)
	}
	if err = migrateSchema(c, nil); err != nil {
		t.Fatal(err)
	}
	var version, after int
	if err = c.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		t.Fatal(err)
	}
	if err = c.QueryRow("SELECT minimum_compatible_version FROM schema_compatibility").Scan(&after); err != nil {
		t.Fatal(err)
	}
	if version != int(schemaVersion) || floor != after {
		t.Fatalf("version %d, compatibility floor %d -> %d", version, floor, after)
	}
	present, err := tableHasColumn(c, "subagent_sessions", "parked_host_loss_suppressed")
	if err != nil || !present {
		t.Fatalf("suppression marker: %v, %v", present, err)
	}
	if _, err = c.Exec("SELECT " + ec2ReplacementColumns + " FROM ec2_host_replacements"); err != nil {
		t.Fatal(err)
	}
	fresh, err := openWriter(filepath.Join(t.TempDir(), "fresh.sqlite3"))
	if err != nil {
		t.Fatal(err)
	}
	defer fresh.Close()
	if a, b := schemaTestObjects(t, c), schemaTestObjects(t, fresh); !reflect.DeepEqual(a, b) {
		t.Fatalf("fresh and migrated schemas differ: migrated=%v fresh=%v", a, b)
	}
}

func TestEc2HostReplacementClaimLineageAndCAS(t *testing.T) {
	const child = "MJ_EC2_REPLACEMENT_STORE_TEST"
	if os.Getenv(child) == "" {
		targets.NewIsolatedTest(targets.TestName("store", "TestEc2HostReplacementClaimLineageAndCAS")).Env(child, "1").IsolatedStore(t.TempDir()).Run(t)
		return
	}
	writer := InstallIsolatedTestWriter()
	defer writer.Shutdown()
	r := core.Ec2HostReplacementRecord{TargetName: "host", ReplacementID: "r1", OldOperation: "old", Phase: core.Ec2ReplacementPhaseFencing, StartedAt: "2026-01-01T00:00:00Z", UpdatedAt: "2026-01-01T00:00:00Z"}
	if _, ok, err := ClaimEc2HostReplacement(r); err != nil || !ok {
		t.Fatalf("claim: %v %v", ok, err)
	}
	if _, ok, err := ClaimEc2HostReplacement(r); err != nil || ok {
		t.Fatalf("duplicate: %v %v", ok, err)
	}
	next := "new"
	if _, ok, err := UpdateEc2HostReplacementCAS("host", "r1", core.Ec2ReplacementPhaseFencing, func(v *core.Ec2HostReplacementRecord) error {
		v.Phase = core.Ec2ReplacementPhaseCompleted
		v.CompletedNewOperation = &next
		v.ReapTimestamps = []string{"2026-01-01T00:00:00Z"}
		return nil
	}); err != nil || !ok {
		t.Fatalf("complete: %v %v", ok, err)
	}
	r.ReplacementID = "r2"
	r.OldOperation = next
	r.Phase = core.Ec2ReplacementPhasePreprovisioning
	deferred := core.Ec2AttemptDispositionEipDeferred
	r.CurrentAttemptDisposition = &deferred
	r.SessionsToResume = []core.Ec2ResumeCandidate{{SessionID: "s", ExpectedUpdatedAt: "v"}}
	if _, ok, err := ClaimEc2HostReplacement(r); err != nil || !ok {
		t.Fatal(err)
	}
	for _, phase := range []core.Ec2HostReplacementPhase{core.Ec2ReplacementPhasePreprovisioning, core.Ec2ReplacementPhasePreprovisionAborted} {
		if phase.IsTerminal() {
			if _, ok, err := UpdateEc2HostReplacementCAS("host", "r2", core.Ec2ReplacementPhasePreprovisioning, func(v *core.Ec2HostReplacementRecord) error { v.Phase = phase; return nil }); err != nil || !ok {
				t.Fatal(err)
			}
		}
		rows, err := ListInFlightEc2HostReplacements()
		if err != nil || (phase.IsInFlight() && (len(rows) != 1 || *rows[0].CurrentAttemptDisposition != deferred)) || phase.IsTerminal() && len(rows) != 0 {
			t.Fatalf("in flight: %+v %v", rows, err)
		}
		if attention, err := ListAttentionEc2HostReplacements(); err != nil || len(attention) != 0 {
			t.Fatalf("attention: %+v %v", attention, err)
		}
		q, done, err := openReadSnapshot(DatabasePath())
		if err != nil {
			t.Fatal(err)
		}
		pending, err := pendingEc2AutoResume(q, "s", "v")
		done()
		if pending != (phase == core.Ec2ReplacementPhasePreprovisioning) || err != nil {
			t.Fatalf("pending: %v %v", pending, err)
		}
	}
	r.Phase = core.Ec2ReplacementPhaseFencing
	r.CurrentAttemptDisposition = nil
	r.SessionsToResume = nil
	got, ok, err := ClaimEc2HostReplacement(r)
	if err != nil || !ok || len(got.ReapTimestamps) != 1 {
		t.Fatalf("lineage: %#v %v %v", got, ok, err)
	}
	if _, ok, err = UpdateEc2HostReplacementCAS("host", "r1", core.Ec2ReplacementPhaseFencing, func(*core.Ec2HostReplacementRecord) error { t.Fatal("stale CAS ran"); return nil }); err != nil || ok {
		t.Fatalf("stale CAS: %v %v", ok, err)
	}
	warning := "cleanup warning"
	if _, ok, err := UpdateEc2HostReplacementCAS("host", "r2", core.Ec2ReplacementPhaseFencing, func(v *core.Ec2HostReplacementRecord) error {
		v.Phase = core.Ec2ReplacementPhaseCompleted
		v.CompletedNewOperation = &next
		v.LastError = &warning
		return nil
	}); err != nil || !ok {
		t.Fatalf("warning completion: %v %v", ok, err)
	}
	attention, err := ListAttentionEc2HostReplacements()
	if err != nil || len(attention) != 1 {
		t.Fatalf("warning attention: %#v %v", attention, err)
	}
	r.ReplacementID = "r3"
	r.OldOperation = "manual"
	got, ok, err = ClaimEc2HostReplacement(r)
	if err != nil || !ok || len(got.ReapTimestamps) != 0 {
		t.Fatalf("unrelated lineage: %#v %v %v", got, ok, err)
	}
	for i, phase := range []core.Ec2HostReplacementPhase{core.Ec2ReplacementPhaseFailed, core.Ec2ReplacementPhasePaused, core.Ec2ReplacementPhaseCancelled} {
		terminal := r
		terminal.TargetName = fmt.Sprintf("terminal-%d", i)
		terminal.ReplacementID = "first"
		terminal.OldOperation = "same"
		terminal.Phase = phase
		if _, ok, err := ClaimEc2HostReplacement(terminal); err != nil || !ok {
			t.Fatalf("setup: %v %v", ok, err)
		}
		terminal.ReplacementID = "second"
		if _, ok, err := ClaimEc2HostReplacement(terminal); err != nil || ok {
			t.Fatalf("terminal retry %s: %v %v", phase, ok, err)
		}
	}
	attention, err = ListAttentionEc2HostReplacements()
	if err != nil || len(attention) != 2 {
		t.Fatalf("attention: %#v %v", attention, err)
	}
}

func TestCommitEc2HostFenceGroupAtomicityReplayAndLeaseRecheck(t *testing.T) {
	const child = "MJ_EC2_FENCE_STORE_TEST"
	if os.Getenv(child) == "" {
		targets.NewIsolatedTest(targets.TestName("store", "TestCommitEc2HostFenceGroupAtomicityReplayAndLeaseRecheck")).Env(child, "1").IsolatedStore(t.TempDir()).Run(t)
		return
	}
	writer := InstallIsolatedTestWriter()
	defer writer.Shutdown()
	id := "/ec2/old/id_ed25519"
	r := core.Ec2HostReplacementRecord{TargetName: "host", ReplacementID: "r", OldOperation: "old", Phase: core.Ec2ReplacementPhaseFencing, StartedAt: "2026-01-01T00:00:00Z", UpdatedAt: "2026-01-01T00:00:00Z"}
	if _, _, err := ClaimEc2HostReplacement(r); err != nil {
		t.Fatal(err)
	}
	s := session("s", "project")
	s.State = core.SessionStateRunning
	s.AdditionalMounts = nil
	s.Target = core.TargetLocatorSshBare{Host: "host", Workspace: "/work/s"}
	runtime := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateLocalBare{})
	runtime.Kind = core.LocatorKindName(s.Target)
	runtime.Connection = core.TargetConnectionSsh{SSH: core.SshConnection{Host: "host", IdentityFile: &id}}
	s.TargetRuntime = &runtime
	if err := SaveSession(&s); err != nil {
		t.Fatal(err)
	}
	_, err := submitDatabaseWrite("test publish mirror", func(c *Connection) (struct{}, error) {
		_, err := c.Exec(`INSERT INTO session_mirrors(session_id,generation,capture_ordinal,published_at,build_dir,manifest_json) VALUES (?,1,1,'2026-08-12T01:00:00Z','build','{}')`, s.ID)
		return struct{}{}, err
	})
	if err != nil {
		t.Fatal(err)
	}
	env, err := SessionEnvironment(s.ID)
	if err != nil || env == nil {
		t.Fatalf("environment %v %v", env, err)
	}
	workers, err := EnvironmentWorkers(env.ID)
	if err != nil {
		t.Fatal(err)
	}
	input := Ec2HostFenceGroupCommit{TargetName: "host", ReplacementID: "r", IdentityPath: id, EnvironmentID: env.ID, Members: []core.SessionRecord{s}, FailureWords: l10n.Msg("Host terminated")}
	skipped, err := CommitEc2HostFenceGroup(input)
	if err != nil || !skipped.Skipped {
		t.Fatalf("lease mismatch: %#v %v", skipped, err)
	}
	input.Workers = workers
	stale := input
	stale.ExpectedPhase = core.Ec2ReplacementPhaseSwappingTarget
	if result, err := CommitEc2HostFenceGroup(stale); err != nil || !result.Skipped {
		t.Fatalf("premature swap fence: %#v %v", result, err)
	}
	late := r
	late.TargetName = "resuming"
	late.Phase = core.Ec2ReplacementPhaseResumingSessions
	if _, ok, err := ClaimEc2HostReplacement(late); err != nil || !ok {
		t.Fatalf("claim resuming replacement: %v %v", ok, err)
	}
	stale.TargetName, stale.ExpectedPhase = late.TargetName, late.Phase
	if result, err := CommitEc2HostFenceGroup(stale); err != nil || !result.Skipped {
		t.Fatalf("fence during resume: %#v %v", result, err)
	}
	result, err := CommitEc2HostFenceGroup(input)
	if err != nil || result.Skipped || len(result.Sessions) != 1 {
		t.Fatalf("fence: %#v %v", result, err)
	}
	if result.Sessions[0].State != core.SessionStateError || result.Sessions[0].Target != nil {
		t.Fatalf("fenced session: %#v", result.Sessions[0])
	}
	stored, err := LoadEc2HostReplacement("host")
	if err != nil || stored == nil || len(stored.SessionsToResume) != 1 || stored.SessionsToResume[0].ExpectedUpdatedAt != result.Sessions[0].UpdatedAt {
		t.Fatalf("resume candidate: %#v %v", stored, err)
	}
	version := stored.SessionsToResume[0].ExpectedUpdatedAt
	replay, err := CommitEc2HostFenceGroup(input)
	if err != nil || !replay.Skipped {
		t.Fatalf("replay: %#v %v", replay, err)
	}
	stored, err = LoadEc2HostReplacement("host")
	if err != nil || len(stored.SessionsToResume) != 1 || stored.SessionsToResume[0].ExpectedUpdatedAt != version {
		t.Fatalf("replay changed candidate: %#v %v", stored, err)
	}
	parent := session("parent", "project")
	parent.Target = nil
	if err := SaveSession(&parent); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		id                                                            string
		state                                                         core.SessionState
		noCopy, parked, mount, reviewer, borrowed, mirror, autoResume bool
		mail, quietMail, startup, closed                              bool
		want                                                          core.SessionState
	}{
		{id: "unmirrored", state: core.SessionStateRunning, noCopy: true, want: core.SessionStateLost},
		{id: "manual", state: core.SessionStateError, want: core.SessionStateError},
		{id: "mounted", state: core.SessionStateRunning, mount: true, want: core.SessionStateError},
		{id: "parked-unmirrored", state: core.SessionStateParked, parked: true, noCopy: true, want: core.SessionStateLost},
		{id: "parked-borrowed", state: core.SessionStateParked, parked: true, borrowed: true, mirror: true, want: core.SessionStateLost},
		{id: "parked-subagent-mirrored", state: core.SessionStateParked, parked: true, mirror: true, want: core.SessionStateStopped},
		{id: "parked-mail", state: core.SessionStateParked, parked: true, mirror: true, mail: true, autoResume: true, want: core.SessionStateError},
		{id: "parked-quiet-mail", state: core.SessionStateParked, parked: true, mirror: true, quietMail: true, want: core.SessionStateStopped},
		{id: "parked-startup", state: core.SessionStateParked, parked: true, mirror: true, startup: true, autoResume: true, want: core.SessionStateError},
		{id: "parked-close", state: core.SessionStateParked, parked: true, mirror: true, closed: true, want: core.SessionStateStopped},
		{id: "parked-subagent-manual", state: core.SessionStateParked, parked: true, want: core.SessionStateError},
		{id: "parked-subagent-mounted", state: core.SessionStateParked, parked: true, mount: true, mirror: true, want: core.SessionStateError},
		{id: "parked-top-level", state: core.SessionStateParked, mirror: true, autoResume: true, want: core.SessionStateError},
		{id: "reviewer", state: core.SessionStateRunning, reviewer: true, want: core.SessionStateLost},
		{id: "borrowed", state: core.SessionStateRunning, borrowed: true, want: core.SessionStateLost},
	} {
		member := session(tc.id, "project")
		member.State = tc.state
		member.Target = core.TargetLocatorSshBare{Host: "host", Workspace: "/work/" + tc.id}
		member.TargetRuntime = &runtime
		if tc.borrowed {
			member.Target = core.TargetLocatorSshPodman{Host: "host", ContainerID: "container", WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{}, BorrowedFrom: &parent.ID}
			borrowedRuntime := runtime
			borrowedRuntime.Kind = core.LocatorKindName(member.Target)
			member.TargetRuntime = &borrowedRuntime
		}
		if !tc.mount {
			member.AdditionalMounts = nil
		}
		if tc.noCopy || tc.mirror {
			member.Checkpoint = nil
		}
		if err := SaveSession(&member); err != nil {
			t.Fatal(err)
		}
		if tc.mirror {
			dtMust(PublishGeneration(member.ID, 1, 1, "build", MirrorManifestSHA256([]byte("{}")), false))
		}
		if tc.parked || tc.reviewer {
			relation := testSubagent(parent.ID, member.ID)
			if tc.want == core.SessionStateStopped {
				relation.ResumeWithParent = true
				relation.ParkedAt = &r.StartedAt
			}
			if tc.reviewer {
				relation.Kind = core.SubagentKindReviewer
			}
			data, err := json.Marshal(relation)
			if err != nil {
				t.Fatal(err)
			}
			_, err = submitDatabaseWrite("test parked relation", func(c *Connection) (struct{}, error) {
				if tc.closed {
					if _, err := c.Exec("UPDATE sessions SET close_kind='close' WHERE session_id=?", member.ID); err != nil {
						return struct{}{}, err
					}
				}
				_, err := c.Exec("INSERT INTO subagent_sessions(child_session_id,parent_session_id,request_key,record_json) VALUES (?,?,?,?)", member.ID, parent.ID, member.ID, string(data))
				return struct{}{}, err
			})
			if err != nil {
				t.Fatal(err)
			}
		}
		if tc.mail {
			mailboxTestEnqueueDefault(t, mailboxTestParentEvent("pending"), member.ID, true)
		}
		if tc.quietMail {
			quiet := mailboxTestParentEvent("quiet")
			quiet.Wake = false
			_, err := EnqueueMailboxEvent(quiet.Key, member.ID, mailboxTestEventJSON(t, quiet), false, false)
			dtOK(t, err)
		}
		if tc.startup {
			dtMust(EnqueueStartupDeliveries([]StartupDelivery{{SessionID: member.ID, CommandID: "start", StepJSON: string(dtMust(json.Marshal(StartupStepPrompt{Text: "continue"})))}}))
		}
		e, err := SessionEnvironment(member.ID)
		if err != nil || e == nil {
			t.Fatalf("%s environment: %v", tc.id, err)
		}
		leases, err := EnvironmentWorkers(e.ID)
		if err != nil {
			t.Fatal(err)
		}
		group := Ec2HostFenceGroupCommit{TargetName: "host", ReplacementID: "r", IdentityPath: id, EnvironmentID: e.ID, Members: []core.SessionRecord{member}, Workers: leases, FailureWords: l10n.Msg("Host terminated"), MountSkipWords: l10n.Msg("Host mounts must be replaced")}
		if tc.mount {
			_, err := submitDatabaseWrite("inject fence failure", func(c *Connection) (struct{}, error) {
				_, err := c.Exec(`CREATE TEMP TRIGGER test_fence_abort BEFORE INSERT ON session_notices BEGIN SELECT RAISE(ABORT,'notice failed'); END`)
				return struct{}{}, err
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := CommitEc2HostFenceGroup(group); err == nil {
				t.Fatal("injected notice failure did not abort fencing")
			}
			still, err := SessionEnvironment(member.ID)
			if err != nil || still == nil || still.Phase == EnvironmentPhaseReclaimed {
				t.Fatalf("failed fence reclaimed environment: %#v %v", still, err)
			}
			current, err := ReadDurableSessionRecord(member.ID)
			if err != nil || current == nil || current.Target == nil || current.State != member.State {
				t.Fatalf("failed fence changed session: %#v %v", current, err)
			}
			_, err = submitDatabaseWrite("remove fence failure", func(c *Connection) (struct{}, error) {
				_, err := c.Exec("DROP TRIGGER test_fence_abort")
				return struct{}{}, err
			})
			if err != nil {
				t.Fatal(err)
			}
		}
		out, err := CommitEc2HostFenceGroup(group)
		if err != nil || out.Skipped || len(out.Sessions) != 1 || out.Sessions[0].State != tc.want {
			t.Fatalf("%s fence: %#v %v", tc.id, out, err)
		}
		replacement := dtMust(LoadEc2HostReplacement("host"))
		found := slices.ContainsFunc(replacement.SessionsToResume, func(candidate core.Ec2ResumeCandidate) bool {
			return candidate.SessionID == member.ID && candidate.ExpectedUpdatedAt == out.Sessions[0].UpdatedAt
		})
		if found != tc.autoResume {
			t.Fatalf("%s auto-resume = %t, candidates: %#v", tc.id, found, replacement.SessionsToResume)
		}
		if tc.want == core.SessionStateStopped {
			snapshot := dtMust(ActorSubmissionCheck(member.ID, nil))
			relation := dtMust(LoadSubagent(member.ID))
			wantKind := core.CloseKindSuspend
			if tc.closed {
				wantKind = core.CloseKindClose
			}
			if snapshot.CloseKind == nil || *snapshot.CloseKind != wantKind || relation.ResumeWithParent || relation.AutoSuspended == tc.closed || out.Sessions[0].LastError != nil || out.Sessions[0].Target != nil {
				t.Fatalf("%s fenced snapshot=%+v relation=%+v session=%+v", tc.id, snapshot, relation, out.Sessions[0])
			}
			if !tc.closed && (relation.ParkedAt == nil || *relation.ParkedAt != r.StartedAt) {
				t.Fatalf("lost parked timestamp: %+v", relation)
			}
		}
		if tc.autoResume && !tc.parked {
			c, err := openReader(DatabasePath())
			if err != nil {
				t.Fatal(err)
			}
			var childRow bool
			err = c.QueryRow("SELECT EXISTS(SELECT 1 FROM subagent_sessions WHERE child_session_id=?)", member.ID).Scan(&childRow)
			c.Close()
			if err != nil || childRow {
				t.Fatalf("parked top-level fencing touched child metadata: %v, %v", childRow, err)
			}
		}
		if tc.mount {
			notices, err := LoadSessionNotices(member.ID)
			if err != nil || len(notices) != 1 {
				t.Fatalf("mount notice: %#v %v", notices, err)
			}
			again, err := CommitEc2HostFenceGroup(group)
			if err != nil || !again.Skipped {
				t.Fatalf("mount replay: %#v %v", again, err)
			}
			notices, err = LoadSessionNotices(member.ID)
			if err != nil || len(notices) != 1 {
				t.Fatalf("duplicate notice: %#v %v", notices, err)
			}
		}
		if tc.parked {
			c, err := openReader(DatabasePath())
			if err != nil {
				t.Fatal(err)
			}
			var suppressed bool
			err = c.QueryRow("SELECT parked_host_loss_suppressed FROM subagent_sessions WHERE child_session_id=?", member.ID).Scan(&suppressed)
			c.Close()
			if err != nil || suppressed != (tc.want == core.SessionStateLost) {
				t.Fatalf("%s parked marker: %v %v", tc.id, suppressed, err)
			}
		}
	}
	owner := session("group-owner", "project")
	owner.State = core.SessionStateRunning
	owner.AdditionalMounts = nil
	owner.Target = core.TargetLocatorSshPodman{Host: "host", ContainerID: "group-container", WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{}}
	groupRuntime := runtime
	groupRuntime.Kind = core.LocatorKindName(owner.Target)
	owner.TargetRuntime = &groupRuntime
	if err := SaveSession(&owner); err != nil {
		t.Fatal(err)
	}
	groupChild := session("group-child", "project")
	groupChild.State = core.SessionStateRunning
	groupChild.AdditionalMounts = nil
	groupChild.Target = core.TargetLocatorSshPodman{Host: "host", ContainerID: "group-container", WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{}, BorrowedFrom: &owner.ID}
	groupChild.TargetRuntime = &groupRuntime
	relation := testSubagent(owner.ID, groupChild.ID)
	if err := SaveSubagentSession(&groupChild, &relation); err != nil {
		t.Fatal(err)
	}
	env, err = SessionEnvironment(owner.ID)
	if err != nil {
		t.Fatal(err)
	}
	leases, err := EnvironmentWorkers(env.ID)
	if err != nil {
		t.Fatal(err)
	}
	group := Ec2HostFenceGroupCommit{TargetName: "host", ReplacementID: "r", IdentityPath: id, EnvironmentID: env.ID, Members: []core.SessionRecord{owner, groupChild}, Workers: leases, FailureWords: l10n.Msg("Host terminated")}
	group.Members[1].UpdatedAt = "stale"
	out, err := CommitEc2HostFenceGroup(group)
	if err != nil || !out.Skipped {
		t.Fatalf("stale group: %#v %v", out, err)
	}
	group.Members[1] = groupChild
	out, err = CommitEc2HostFenceGroup(group)
	if err != nil || out.Skipped || len(out.Sessions) != 2 {
		t.Fatalf("shared group: %#v %v", out, err)
	}
	for _, member := range out.Sessions {
		if member.ID == groupChild.ID && member.State != core.SessionStateLost {
			t.Fatalf("borrowed child: %#v", member)
		}
	}

}

func TestHasActionableReferencesToEc2Identity(t *testing.T) {
	const child = "MJ_EC2_REFERENCES_STORE_TEST"
	if os.Getenv(child) == "" {
		targets.NewIsolatedTest(targets.TestName("store", "TestHasActionableReferencesToEc2Identity")).Env(child, "1").IsolatedStore(t.TempDir()).Run(t)
		return
	}
	writer := InstallIsolatedTestWriter()
	defer writer.Shutdown()
	id := "/ec2/old/id_ed25519"
	s := session("s", "project")
	s.State = core.SessionStateStopped
	s.Target = core.TargetLocatorSshBare{Host: "host", Workspace: "/work/s"}
	runtime := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateLocalBare{})
	runtime.Kind = core.LocatorKindName(s.Target)
	runtime.Connection = core.TargetConnectionSsh{SSH: core.SshConnection{Host: "host", IdentityFile: &id}}
	s.TargetRuntime = &runtime
	if err := SaveSession(&s); err != nil {
		t.Fatal(err)
	}
	if got, err := HasActionableReferencesToEc2Identity(id); err != nil || !got {
		t.Fatalf("stopped target: %v %v", got, err)
	}
	env, err := SessionEnvironment(s.ID)
	if err != nil {
		t.Fatal(err)
	}
	snapshot := s
	s.Target = nil
	s.State = core.SessionStateError
	if err := SaveSession(&s); err != nil {
		t.Fatal(err)
	}
	if got, err := HasActionableReferencesToEc2Identity(id); err != nil || !got {
		t.Fatalf("active environment: %v %v", got, err)
	}
	_, err = submitDatabaseWrite("test reclaim", func(c *Connection) (struct{}, error) {
		_, err := c.Exec("UPDATE environments SET phase='reclaimed' WHERE environment_id=?", env.ID)
		return struct{}{}, err
	})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := HasActionableReferencesToEc2Identity(id); err != nil || got {
		t.Fatalf("reclaimed nil target: %v %v", got, err)
	}
	move := moveTestOperation(&snapshot)
	_, err = submitDatabaseWrite("test unresolved move", func(c *Connection) (struct{}, error) { return struct{}{}, saveMoveOperationWith(c, &move) })
	if err != nil {
		t.Fatal(err)
	}
	if got, err := HasActionableReferencesToEc2Identity(id); err != nil || !got {
		t.Fatalf("unresolved move: %v %v", got, err)
	}
	_, err = submitDatabaseWrite("test remove move", func(c *Connection) (struct{}, error) {
		_, err := c.Exec("DELETE FROM session_moves WHERE session_id=?", s.ID)
		return struct{}{}, err
	})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := HasActionableReferencesToEc2Identity(id); err != nil || got {
		t.Fatalf("resolved move reference: %v %v", got, err)
	}
}

func TestEc2DelegationFinishSuppressionAndStaleVersionRejection(t *testing.T) {
	const childEnv = "MJ_EC2_FINISH_STORE_TEST"
	if os.Getenv(childEnv) == "" {
		targets.NewIsolatedTest(targets.TestName("store", "TestEc2DelegationFinishSuppressionAndStaleVersionRejection")).Env(childEnv, "1").IsolatedStore(t.TempDir()).Run(t)
		return
	}
	writer := InstallIsolatedTestWriter()
	defer writer.Shutdown()
	parent := session("parent", "project")
	parent.State = core.SessionStateRunning
	if err := SaveSession(&parent); err != nil {
		t.Fatal(err)
	}
	child := session("child", "project")
	child.State = core.SessionStateRunning
	child.Target = nil
	relation := testSubagent(parent.ID, child.ID)
	if err := SaveSubagentSession(&child, &relation); err != nil {
		t.Fatal(err)
	}
	report := SubagentFinishReport{ObservedState: core.SessionStateError, ObservedUpdatedAt: child.UpdatedAt, Identity: core.SubagentFinishIdentity{Kind: core.SubagentFinishIdentityTerminal, State: "error"}, Report: core.SubagentFinishedReport{ChildSessionID: child.ID, TaskName: "task", State: "error", Finished: true}}
	count := func() int {
		t.Helper()
		c, err := openReader(DatabasePath())
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		var n int
		if err := c.QueryRow("SELECT count(*) FROM mailbox_outbox").Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if err := EnqueueSubagentReports(parent.ID, []SubagentFinishReport{report}, nil); err != nil {
		t.Fatal(err)
	}
	if count() != 0 {
		t.Fatal("stale report was enqueued")
	}
	child.State = core.SessionStateError
	if err := SaveSession(&child); err != nil {
		t.Fatal(err)
	}
	r := core.Ec2HostReplacementRecord{TargetName: "host", ReplacementID: "r", OldOperation: "old", Phase: core.Ec2ReplacementPhaseFencing, StartedAt: "2026-01-01T00:00:00Z", UpdatedAt: "2026-01-01T00:00:00Z", SessionsToResume: []core.Ec2ResumeCandidate{{SessionID: child.ID, ExpectedUpdatedAt: child.UpdatedAt}}}
	if _, ok, err := ClaimEc2HostReplacement(r); err != nil || !ok {
		t.Fatalf("claim: %v %v", ok, err)
	}
	if err := EnqueueSubagentReports(parent.ID, []SubagentFinishReport{report}, nil); err != nil {
		t.Fatal(err)
	}
	if count() != 0 {
		t.Fatal("pending resume was enqueued")
	}
	turn := report
	turn.Identity = core.SubagentFinishIdentity{Kind: core.SubagentFinishIdentityTurn, StartPosition: 1, CompletedOrdinal: 2, State: "completed"}
	if err := EnqueueSubagentReports(parent.ID, []SubagentFinishReport{turn}, nil); err != nil {
		t.Fatal(err)
	}
	if count() != 0 {
		t.Fatal("turn report bypassed pending resume")
	}
	if _, ok, err := UpdateEc2HostReplacementCAS("host", "r", core.Ec2ReplacementPhaseFencing, func(r *core.Ec2HostReplacementRecord) error {
		r.ResumedSessions = map[string]string{child.ID: "skipped"}
		return nil
	}); err != nil || !ok {
		t.Fatalf("skip: %v %v", ok, err)
	}
	if err := EnqueueSubagentReports(parent.ID, []SubagentFinishReport{report}, nil); err != nil {
		t.Fatal(err)
	}
	if count() != 1 {
		t.Fatal("skipped resume was not reported")
	}
	parked := session("parked", "project")
	parked.State = core.SessionStateLost
	parked.Target = nil
	parkedRelation := testSubagent(parent.ID, parked.ID)
	if err := SaveSubagentSession(&parked, &parkedRelation); err != nil {
		t.Fatal(err)
	}
	_, err := submitDatabaseWrite("mark parked host loss", func(c *Connection) (struct{}, error) {
		_, err := c.Exec("UPDATE subagent_sessions SET parked_host_loss_suppressed=1 WHERE child_session_id=?", parked.ID)
		return struct{}{}, err
	})
	if err != nil {
		t.Fatal(err)
	}
	report.Report.ChildSessionID = parked.ID
	report.ObservedState = core.SessionStateLost
	report.ObservedUpdatedAt = parked.UpdatedAt
	if err := EnqueueSubagentReports(parent.ID, []SubagentFinishReport{report}, nil); err != nil {
		t.Fatal(err)
	}
	if count() != 1 {
		t.Fatal("parked loss was reported twice")
	}
	turn.Report.ChildSessionID = parked.ID
	turn.ObservedState = core.SessionStateLost
	turn.ObservedUpdatedAt = parked.UpdatedAt
	if err := EnqueueSubagentReports(parent.ID, []SubagentFinishReport{turn}, nil); err != nil {
		t.Fatal(err)
	}
	if count() != 1 {
		t.Fatal("turn report bypassed parked loss suppression")
	}
	parked.State = core.SessionStateRunning
	if err := SaveSession(&parked); err != nil {
		t.Fatal(err)
	}
	c, err := openReader(DatabasePath())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	var suppressed bool
	if err := c.QueryRow("SELECT parked_host_loss_suppressed FROM subagent_sessions WHERE child_session_id=?", parked.ID).Scan(&suppressed); err != nil {
		t.Fatal(err)
	}
	if suppressed {
		t.Fatal("resuming did not clear parked suppression")
	}
	for i, tc := range []struct {
		phase  core.Ec2HostReplacementPhase
		status string
	}{
		{phase: core.Ec2ReplacementPhaseFencing, status: "failed"},
		{phase: core.Ec2ReplacementPhasePaused},
		{phase: core.Ec2ReplacementPhaseFailed},
	} {
		id := fmt.Sprintf("finish-%d", i)
		child := session(id, "project")
		child.State = core.SessionStateError
		child.Target = nil
		relation := testSubagent(parent.ID, id)
		if err := SaveSubagentSession(&child, &relation); err != nil {
			t.Fatal(err)
		}
		r := core.Ec2HostReplacementRecord{TargetName: id, ReplacementID: "r", OldOperation: id, Phase: tc.phase, StartedAt: child.UpdatedAt, UpdatedAt: child.UpdatedAt, SessionsToResume: []core.Ec2ResumeCandidate{{SessionID: id, ExpectedUpdatedAt: child.UpdatedAt}}, ResumedSessions: map[string]string{id: tc.status}}
		if _, ok, err := ClaimEc2HostReplacement(r); err != nil || !ok {
			t.Fatalf("%s claim: %v %v", id, ok, err)
		}
		report.ObservedState = core.SessionStateError
		report.ObservedUpdatedAt = child.UpdatedAt
		report.Report.ChildSessionID = id
		if err := EnqueueSubagentReports(parent.ID, []SubagentFinishReport{report}, nil); err != nil {
			t.Fatal(err)
		}
		if got := count(); got != i+2 {
			t.Fatalf("%s not reported: %d", id, got)
		}
	}
	before := count()
	for _, tc := range []struct {
		name  string
		state core.SessionState
	}{{"parked-failure", core.SessionStateParked}, {"running-start-failed", core.SessionStateRunning}} {
		child := session(tc.name, "project")
		child.State = tc.state
		child.Target = nil
		relation := testSubagent(parent.ID, child.ID)
		if err := SaveSubagentSession(&child, &relation); err != nil {
			t.Fatal(err)
		}
		report := SubagentFinishReport{ObservedState: tc.state, ObservedUpdatedAt: child.UpdatedAt, Identity: core.SubagentFinishIdentity{Kind: core.SubagentFinishIdentityTerminal, State: "failed"}, Report: core.SubagentFinishedReport{ChildSessionID: child.ID, TaskName: "task", State: "failed", Finished: true}}
		if err := EnqueueSubagentReports(parent.ID, []SubagentFinishReport{report}, nil); err != nil {
			t.Fatal(err)
		}
		before++
		if got := count(); got != before {
			t.Fatalf("%s not delivered: %d", tc.name, got)
		}
	}

}

func TestCommitEc2HostFenceGroupBorrowedStartupAndDetachedBindings(t *testing.T) {
	const isolated = "MJ_EC2_BORROWER_STORE_TEST"
	if os.Getenv(isolated) == "" {
		targets.NewIsolatedTest(targets.TestName("store", t.Name())).Env(isolated, "1").IsolatedStore(t.TempDir()).Run(t)
		return
	}
	writer := InstallIsolatedTestWriter()
	defer writer.Shutdown()
	identity := "/ec2/old/id_ed25519"
	for _, tc := range []struct {
		name         string
		child, owner core.SessionState
	}{
		{"legacy", core.SessionStateRunning, core.SessionStateRunning},
		{"different", core.SessionStateRunning, core.SessionStateRunning},
		{"closed", core.SessionStateStopped, core.SessionStateRunning},
		{"cleanup", core.SessionStateStartupCleanup, core.SessionStateRunning},
		{"creating", core.SessionStateProvisioning, core.SessionStateRunning},
		{"owner-cleanup", core.SessionStateProvisioning, core.SessionStateStartupCleanup},
	} {
		t.Run(tc.name, func(t *testing.T) {
			row := core.Ec2HostReplacementRecord{TargetName: tc.name, ReplacementID: tc.name, OldOperation: "old", Phase: core.Ec2ReplacementPhaseFencing, StartedAt: "2026-01-01T00:00:00Z", UpdatedAt: "2026-01-01T00:00:00Z"}
			_, _, err := ClaimEc2HostReplacement(row)
			dtOK(t, err)
			owner := session(tc.name, "project")
			owner.State = core.SessionStateRunning
			owner.AdditionalMounts = nil
			target := core.TargetLocatorSshPodman{Host: "host", ContainerID: tc.name, WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{}}
			runtime := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateLocalBare{})
			runtime.Kind = core.LocatorKindName(target)
			runtime.Connection = core.TargetConnectionSsh{SSH: core.SshConnection{Host: "host", IdentityFile: &identity}}
			owner.Target, owner.TargetRuntime = target, &runtime
			dtOK(t, SaveSession(&owner))
			_, err = PublishGeneration(owner.ID, 1, 1, "build", MirrorManifestSHA256([]byte("{}")), false)
			dtOK(t, err)
			child := session(tc.name+"-child", "project")
			child.State = core.SessionStateProvisioning
			target.BorrowedFrom = &owner.ID
			child.Target, child.TargetRuntime = target, &runtime
			if tc.name == "legacy" || tc.name == "different" {
				child.TargetRuntime = nil
				if tc.name == "different" {
					other := target
					other.Host = "other"
					child.Target = other
				}
			}
			relation := testSubagent(owner.ID, child.ID)
			dtOK(t, SaveSubagentSession(&child, &relation))
			if tc.child != child.State {
				child.State = tc.child
				if tc.child == core.SessionStateStopped {
					child.Target = nil
				}
				dtOK(t, SaveLifecycleSession(&child))
			}
			if tc.owner != owner.State {
				owner.State = tc.owner
				dtOK(t, SaveLifecycleSession(&owner))
			}
			env, err := SessionEnvironment(owner.ID)
			dtOK(t, err)
			bound, err := SessionEnvironment(child.ID)
			dtOK(t, err)
			if bound == nil || bound.ID != env.ID {
				t.Fatal("child not bound to owner")
			}
			workers, err := EnvironmentWorkers(env.ID)
			dtOK(t, err)
			members := []core.SessionRecord{owner}
			if child.Target != nil {
				members = append(members, child)
			}
			if exists, err := HasSessionCreateIntent(child.ID); err != nil || (tc.child == core.SessionStateProvisioning && !exists) {
				t.Fatalf("initial create intent %v: %v", exists, err)
			}
			result, err := CommitEc2HostFenceGroup(Ec2HostFenceGroupCommit{TargetName: tc.name, ReplacementID: tc.name, IdentityPath: identity, EnvironmentID: env.ID, Members: members, Workers: workers, FailureWords: l10n.Msg("Host terminated")})
			dtOK(t, err)
			if result.Skipped != (tc.owner == core.SessionStateStartupCleanup || tc.name == "different") {
				t.Fatalf("fence: %#v", result)
			}
			if result.Skipped {
				return
			}
			replacement, err := LoadEc2HostReplacement(tc.name)
			dtOK(t, err)
			if len(replacement.SessionsToResume) != 1 || replacement.SessionsToResume[0].SessionID != owner.ID {
				t.Fatalf("resume: %#v", replacement)
			}
			want := core.SessionStateLost
			if child.Target == nil {
				want = core.SessionStateStopped
			}
			for id, state := range map[string]core.SessionState{owner.ID: core.SessionStateError, child.ID: want} {
				current, err := ReadDurableSessionRecord(id)
				dtOK(t, err)
				if current.State != state || current.Target != nil {
					t.Fatalf("%s: %#v", id, current)
				}
			}
			if exists, err := HasSessionCreateIntent(child.ID); err != nil || exists {
				t.Fatalf("remaining intent %v: %v", exists, err)
			}
		})
	}
}

func TestPendingEc2AutoResume(t *testing.T) {
	const childEnv = "MJ_EC2_PENDING_RESUME_STORE_TEST"
	if os.Getenv(childEnv) == "" {
		targets.NewIsolatedTest(targets.TestName("store", t.Name())).Env(childEnv, "1").IsolatedStore(t.TempDir()).Run(t)
		return
	}
	writer := InstallIsolatedTestWriter()
	defer writer.Shutdown()
	const version = "2026-01-01T00:00:00Z"
	versions := map[string]string{}
	for _, phase := range []core.Ec2HostReplacementPhase{core.Ec2ReplacementPhaseResumingSessions, core.Ec2ReplacementPhasePaused, core.Ec2ReplacementPhaseCompleted} {
		id := string(phase)
		versions[id] = version
		r := core.Ec2HostReplacementRecord{
			TargetName: id, ReplacementID: id, OldOperation: "old", Phase: phase,
			StartedAt: version, UpdatedAt: version,
			SessionsToResume: []core.Ec2ResumeCandidate{{SessionID: id, ExpectedUpdatedAt: version}},
		}
		if phase == core.Ec2ReplacementPhaseResumingSessions {
			for _, child := range []string{"failed", "skipped", "stale"} {
				r.SessionsToResume = append(r.SessionsToResume, core.Ec2ResumeCandidate{SessionID: child, ExpectedUpdatedAt: version})
				versions[child] = version
			}
			versions["stale"] = "2026-01-01T00:00:01Z"
			r.ResumedSessions = map[string]string{"failed": "failed", "skipped": "skipped"}
		}
		if _, ok, err := ClaimEc2HostReplacement(r); err != nil || !ok {
			t.Fatalf("claim %s: %v %v", phase, ok, err)
		}
	}
	want := map[string]bool{string(core.Ec2ReplacementPhaseResumingSessions): true}
	for id, v := range versions {
		if got, err := PendingEc2AutoResume(id, v); err != nil || got != want[id] {
			t.Errorf("pending %s = %t, %v, want %t", id, got, err, want[id])
		}
	}
	if got, err := PendingEc2AutoResumeSessions(versions); err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("pending sessions = %v, %v, want %v", got, err, want)
	}
	if got, err := PendingEc2AutoResumeSessions(nil); err != nil || got == nil || len(got) != 0 {
		t.Errorf("empty lookup = %#v, %v", got, err)
	}
}

func TestEc2RetireGroupOnTerminatedHost(t *testing.T) {
	const isolated = "MJ_EC2_RETIRE_STORE_TEST"
	if os.Getenv(isolated) == "" {
		targets.NewIsolatedTest(targets.TestName("store", t.Name())).Env(isolated, "1").IsolatedStore(t.TempDir()).Run(t)
		return
	}
	writer := InstallIsolatedTestWriter()
	defer writer.Shutdown()
	identity := filepath.Join(core.Ec2RecordsDir(), "old", "id_ed25519")
	owner := session("owner", "project")
	owner.State = core.SessionStateRunning
	owner.Checkpoint = nil
	target := core.TargetLocatorSshPodman{Host: "host", ContainerID: "shared", WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{}}
	runtime := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateLocalBare{})
	runtime.Kind = core.LocatorKindName(target)
	runtime.Connection = core.TargetConnectionSsh{SSH: core.SshConnection{Host: "host", IdentityFile: &identity}}
	owner.Target, owner.TargetRuntime = target, &runtime
	dtOK(t, SaveSession(&owner))
	_, err := PublishGeneration(owner.ID, 1, 1, "build", MirrorManifestSHA256([]byte("{}")), false)
	dtOK(t, err)
	child := session("child", "project")
	child.State = core.SessionStateParked
	child.Checkpoint = nil
	target.BorrowedFrom = &owner.ID
	child.Target, child.TargetRuntime = target, nil // Legacy borrower inherits its owner's runtime.
	relation := testSubagent(owner.ID, child.ID)
	dtOK(t, SaveSubagentSession(&child, &relation))

	env := dtMust(SessionEnvironment(owner.ID))
	group := Ec2HostFenceGroupCommit{IdentityPath: identity, EnvironmentID: env.ID, Workers: dtMust(EnvironmentWorkers(env.ID)), Members: []core.SessionRecord{owner, child}, FailureWords: l10n.Msg("Host terminated"), MountSkipWords: l10n.Msg("Replace mounts")}
	skip := func() {
		t.Helper()
		if out := dtMust(RetireGroupOnTerminatedEc2Host(group)); !out.Skipped {
			t.Fatalf("premature retirement: %#v", out)
		}
	}
	skip()
	dtOK(t, RecordEc2Termination(Ec2TerminatedOperationRecord{Operation: "old"}))
	skip() // Termination is durable before a Spot claim exists.
	paused := core.Ec2AttemptDispositionPreprovisionPaused
	row := core.Ec2HostReplacementRecord{TargetName: "spot", ReplacementID: "replacement", OldOperation: "old", Phase: core.Ec2ReplacementPhasePaused, CurrentAttemptDisposition: &paused, StartedAt: "2026-01-01T00:00:00Z", UpdatedAt: "2026-01-01T00:00:00Z"}
	_, _, err = ClaimEc2HostReplacement(row)
	dtOK(t, err)
	skip()
	if ops := dtMust(ListReleasedEc2ReplacementOldOperations()); len(ops) != 0 {
		t.Fatalf("premature recovery: %v", ops)
	}
	advance := func(phase core.Ec2HostReplacementPhase) {
		t.Helper()
		var changed bool
		row, changed, err = UpdateEc2HostReplacementCAS(row.TargetName, row.ReplacementID, row.Phase, func(r *core.Ec2HostReplacementRecord) error {
			r.Phase = phase
			r.CurrentAttemptDisposition = nil
			return nil
		})
		if err != nil || !changed {
			t.Fatalf("advance to %s: %v", phase, err)
		}
	}
	for _, phase := range []core.Ec2HostReplacementPhase{core.Ec2ReplacementPhasePreprovisioning, core.Ec2ReplacementPhaseFencing, core.Ec2ReplacementPhaseReleasingOldEIP, core.Ec2ReplacementPhaseProvisioning, core.Ec2ReplacementPhaseSwappingTarget, core.Ec2ReplacementPhaseResumingSessions} {
		skip()
		advance(phase)
	}
	if ops := dtMust(ListReleasedEc2ReplacementOldOperations()); !slices.Equal(ops, []string{"old"}) {
		t.Fatalf("released operations: %v", ops)
	}
	group.Members[1].UpdatedAt = "stale"
	skip()
	group.Members = group.Members[:1]
	skip()
	group.Members = append(group.Members, child)
	workers := group.Workers
	group.Workers = nil
	skip()
	group.Workers = workers

	if out := dtMust(RetireGroupOnTerminatedEc2Host(group)); out.Skipped || len(out.Sessions) != 2 {
		t.Fatalf("group after swap: %#v", out)
	}
	if replacement := dtMust(LoadEc2HostReplacement(row.TargetName)); len(replacement.SessionsToResume) != 0 {
		t.Fatalf("queued late resume: %+v", replacement)
	}
	current, err := ReadDurableSessionRecord(owner.ID)
	dtOK(t, err)
	if current.State != core.SessionStateError || current.Target != nil || current.LastError == nil || *current.LastError != group.MountSkipWords.English() {
		t.Fatalf("retired owner: %#v", current)
	}
	current, err = ReadDurableSessionRecord(child.ID)
	dtOK(t, err)
	if current.State != core.SessionStateLost || current.Target != nil {
		t.Fatalf("retired borrower: %#v", current)
	}
	final, err := SessionEnvironment(child.ID)
	dtOK(t, err)
	if final == nil || final.ID != env.ID || final.Phase != EnvironmentPhaseReclaimed {
		t.Fatalf("environment after last retirement: %#v", final)
	}
	c, err := openReader(DatabasePath())
	dtOK(t, err)
	defer c.Close()
	var suppressed bool
	dtOK(t, c.QueryRow("SELECT parked_host_loss_suppressed FROM subagent_sessions WHERE child_session_id=?", child.ID).Scan(&suppressed))
	if !suppressed {
		t.Fatal("parked host loss was not suppressed")
	}

	// Standalone children own their environments. A quiet parked child
	// remains wakeable even when no replacement can queue a resume.
	for _, phase := range []core.Ec2HostReplacementPhase{core.Ec2ReplacementPhaseCleaningOldHost, core.Ec2ReplacementPhaseFailed, core.Ec2ReplacementPhaseCancelled, core.Ec2ReplacementPhasePaused, core.Ec2ReplacementPhaseCompleted} {
		advance(phase)
		parked := owner
		parked.AdditionalMounts = nil
		parked.ID = string(phase)
		parked.State = core.SessionStateParked
		target.BorrowedFrom = nil
		target.ContainerID = parked.ID
		parked.Target = target
		dtOK(t, SaveSession(&parked))
		dtMust(PublishGeneration(parked.ID, 1, 1, "build", MirrorManifestSHA256([]byte("{}")), false))
		data := dtMust(json.Marshal(testSubagent(owner.ID, parked.ID)))
		_, err = submitDatabaseWrite("test standalone child", func(c *Connection) (struct{}, error) {
			_, err := c.Exec("INSERT INTO subagent_sessions(child_session_id,parent_session_id,request_key,record_json) VALUES (?,?,?,?)", parked.ID, owner.ID, parked.ID, string(data))
			return struct{}{}, err
		})
		dtOK(t, err)
		group.EnvironmentID = dtMust(SessionEnvironment(parked.ID)).ID
		group.Workers = dtMust(EnvironmentWorkers(group.EnvironmentID))
		group.Members = []core.SessionRecord{parked}
		out := dtMust(RetireGroupOnTerminatedEc2Host(group))
		snapshot := dtMust(ActorSubmissionCheck(parked.ID, nil))
		rel := dtMust(LoadSubagent(parked.ID))
		if out.Skipped || len(out.Sessions) != 1 || out.Sessions[0].State != core.SessionStateStopped || out.Sessions[0].LastError != nil || out.Sessions[0].Target != nil || !rel.AutoSuspended || snapshot.CloseKind == nil || *snapshot.CloseKind != core.CloseKindSuspend {
			t.Fatalf("%s: outcome=%+v snapshot=%+v relation=%+v", phase, out, snapshot, rel)
		}
	}
}
