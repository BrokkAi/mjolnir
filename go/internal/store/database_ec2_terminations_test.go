package store

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestEc2Termination(t *testing.T) {
	t.Setenv("MJ_DATA_DIR", t.TempDir())
	record := Ec2TerminatedOperationRecord{Operation: "old"}
	if err := RecordEc2Termination(Ec2TerminatedOperationRecord{}); err == nil {
		t.Fatal("accepted missing operation")
	}
	schemaTestMust(t, RecordEc2Termination(record))
	if found, err := IsEc2OperationTerminated(record.Operation); err != nil || found {
		t.Fatalf("missing store: %v, %v", found, err)
	}
	if _, err := os.Stat(DatabasePath()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unexpected store: %v", err)
	}
	db := schemaTestWriter(t, DatabasePath())
	schemaTestMust(t, db.Close())
	schemaTestMust(t, RecordEc2Termination(record))
	old, found, err := LoadEc2TerminatedOperation(record.Operation)
	schemaTestMust(t, err)
	if !found {
		t.Fatal("missing CLI write")
	}
	_, err = time.Parse(time.RFC3339Nano, old.RecordedAt)
	schemaTestMust(t, err)
	owner := InstallIsolatedTestWriter()
	defer func() { schemaTestMust(t, owner.Shutdown()) }()
	record.InstanceID, record.Region, record.Account, record.TargetName = "i-old", "west", "123", "box"
	schemaTestMust(t, RecordEc2Termination(record))
	schemaTestMust(t, RecordEc2Termination(record))
	for _, bad := range []Ec2TerminatedOperationRecord{{Operation: "old", InstanceID: "other"}, {Operation: "old", Region: "other"}, {Operation: "old", Account: "other"}} {
		if err := RecordEc2Termination(bad); err == nil {
			t.Fatalf("accepted conflict %+v", bad)
		}
	}
	record.RecordedAt = old.RecordedAt
	if got, ok, err := LoadEc2TerminatedOperation(record.Operation); err != nil || !ok || got != record {
		t.Fatalf("got %+v %v %v, want %+v", got, ok, err, record)
	}
	record.Operation = "separate"
	if found, err := IsEc2OperationTerminated(record.Operation); err != nil || found {
		t.Fatalf("unexpected proof %v %v", found, err)
	}
	other, err := open(DatabasePath())
	schemaTestMust(t, err)
	defer other.Close()
	schemaTestMust(t, recordEc2TerminationWith(other, record))
	if got, ok, err := LoadEc2TerminatedOperation(record.Operation); err != nil || !ok || got != record {
		t.Fatalf("cross-connection read %+v %v %v", got, ok, err)
	}
}

func TestEc2BlockingSessionsDatabase(t *testing.T) {
	t.Setenv("MJ_DATA_DIR", t.TempDir())
	if got, err := ListBlockingSessionsForEc2Operation("old", nil); err != nil || len(got) != 0 {
		t.Fatalf("missing database: %v %v", got, err)
	}
	dtOK(t, os.MkdirAll(filepath.Dir(DatabasePath()), 0700))
	dtOK(t, os.WriteFile(DatabasePath(), []byte("not sqlite"), 0600))
	if _, err := ListBlockingSessionsForEc2Operation("old", nil); err == nil {
		t.Fatal("accepted unreadable store")
	}
}

func TestEc2BlockingSessions(t *testing.T) {
	t.Setenv("MJ_DATA_DIR", t.TempDir())
	path := DatabasePath()
	db := schemaTestWriter(t, path)
	identity := filepath.Join(core.Ec2RecordsDir(), "old", "id_ed25519")
	runtime := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateLocalBare{})
	runtime.Kind = "ssh-podman"
	runtime.Connection = core.TargetConnectionSsh{SSH: core.SshConnection{Host: "renamed", IdentityFile: &identity}}
	var want []string
	for _, tc := range []struct {
		state          core.SessionState
		target, blocks bool
	}{
		{"provisioning", false, true},
		{"provisioning", true, true},
		{"running", true, true},
		{"disconnected", true, true},
		{"parked", true, true},
		{"checkpointing", true, true},
		{"closing", true, true},
		{"destroying", true, true},
		{"startup-cleanup", true, true},
		{"error", true, true},
		{"stopped", true, true},
		{"stopped", false, false},
		{"error", false, false},
		{"lost", true, false},
		{"lost", false, false},
		{"destroyed-with-data-loss", false, false},
	} {
		id := string(tc.state)
		if tc.target {
			id += "-target"
		}
		s := session(id, "project")
		s.State = tc.state
		s.TargetTemplateID = "spot"
		s.AdditionalMounts = nil
		s.TargetRuntime = &runtime
		s.Target = nil
		if tc.target {
			s.Target = core.TargetLocatorSshPodman{Host: "renamed", ContainerID: id, WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{}}
		}
		schemaTestSaveSession(t, path, s)
		if tc.blocks {
			want = append(want, id)
		}
	}
	writer := InstallIsolatedTestWriter()
	defer writer.Shutdown()
	for _, id := range []string{"legacy", "worker", "borrower", "orchestrator"} {
		s := session(id, "project")
		s.State = core.SessionStateRunning
		s.AdditionalMounts = nil
		owner := "running-target"
		s.Target = core.TargetLocatorSshPodman{Host: "renamed", ContainerID: owner, WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{}, BorrowedFrom: &owner}
		relation := testSubagent(owner, id)
		if id == "borrower" || id == "orchestrator" {
			s.TargetRuntime = &runtime
		}
		if id == "orchestrator" {
			relation.Orchestrator = true
			s.Target = core.TargetLocatorSshPodman{Host: "renamed", ContainerID: id, WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{}}
		}
		dtOK(t, RegisterSubagentWithStartup(&s, &relation, nil, nil, nil, relation.Orchestrator))
		want = append(want, id)
	}
	_, err := db.Exec(`UPDATE environment_workers SET runtime_json=(SELECT target_runtime_json FROM sessions WHERE session_id='running-target') WHERE worker_session_id='worker'`)
	dtOK(t, err)
	// An outstanding worker lease still identifies the host after unbinding.
	_, err = db.Exec("DELETE FROM environment_bindings WHERE session_id='worker'")
	dtOK(t, err)
	s := session("instance", "project")
	s.State = core.SessionStateRunning
	s.Target = core.TargetLocatorAwsEc2{InstanceID: "i-test"}
	s.AdditionalMounts = nil
	schemaTestSaveSession(t, path, s)
	want = append(want, s.ID)
	slices.Sort(want)
	got, err := ListBlockingSessionsForEc2Operation("old", dtPtr("i-test"))
	dtOK(t, err)
	var ids []string
	for _, s := range got {
		ids = append(ids, s.SessionID)
	}
	if !slices.Equal(ids, want) {
		t.Fatalf("got %v want %v", ids, want)
	}
	if got, err := ListBlockingSessionsForEc2Operation("new", nil); err != nil || len(got) != 0 {
		t.Fatalf("different operation: %v %v", got, err)
	}
}

func TestEc2DestroyClaimLifecycle(t *testing.T) {
	t.Setenv("MJ_DATA_DIR", t.TempDir())
	_, err := ClaimEc2Destroy("old", nil, "spot", false)
	dtOK(t, err)
	if _, err := os.Stat(DatabasePath()); !os.IsNotExist(err) {
		t.Fatalf("fresh store created: %v", err)
	}
	dtOK(t, schemaTestWriter(t, DatabasePath()).Close())
	got, err := ClaimEc2Destroy("old", nil, "spot", false)
	dtOK(t, err)
	if len(got) > 0 {
		t.Fatal(got)
	}
	expectDestroyRefusal(t, Ec2PlacementRefusal("old", ""))
	db := dtMust(openReader(DatabasePath()))
	defer db.Close()
	pending := func() bool {
		return dtQuery[bool](t, db, "SELECT EXISTS(SELECT 1 FROM ec2_destroy_requests WHERE operation='old')")
	}
	if !pending() {
		t.Fatal("destroy did not claim the host")
	}
	dtOK(t, RecordEc2Termination(Ec2TerminatedOperationRecord{Operation: "old"}))
	if pending() {
		t.Fatal("termination retained pending destroy request")
	}
	expectTerminatedRefusal(t, Ec2PlacementRefusal("old", "spot"))
	dtOK(t, RecordEc2DestroyRequested("old", "spot"))
	if pending() {
		t.Fatal("startup resurrected a completed destroy")
	}
	expectTerminatedRefusal(t, Ec2LaunchBlockedRefusal("old", "spot"))
	dtOK(t, Ec2LaunchBlockedRefusal("new", "spot"))
}
