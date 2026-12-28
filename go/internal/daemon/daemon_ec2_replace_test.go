package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func TestEc2ReplacementUnreachableActorAndSpotHintTrigger(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	t.Setenv("MJ_CONFIG_DIR", t.TempDir())
	r := testRuntimeState(t)
	operation := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	record := controller.Ec2Record{Operation: operation, Target: "spot", Spot: true, AutoReplace: true, State: controller.Ec2RecordStateActive, LaunchSpec: &controller.Ec2LaunchSpec{Runtime: "podman"}}
	if err := record.Save(core.Ec2RecordsDir()); err != nil {
		t.Fatal(err)
	}
	key := filepath.Join(core.Ec2RecordsDir(), operation, "id_ed25519")
	withOwner(r, func(o *runtimeStateOwner) struct{} {
		c := o.controller()
		ssh := core.SshConnection{IdentityFile: &key}
		c.Config.Machines["spot"] = core.MachineSsh{SSH: ssh}
		c.Config.Targets["spot"] = core.TargetTemplateSshPodman{SSH: ssh}
		session := runtimeTestSession("session", "workspace", core.SessionStateRunning)
		session.TargetTemplateID = "spot"
		rt := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateLocalBare{})
		rt.Connection = core.TargetConnectionSsh{SSH: ssh}
		session.TargetRuntime = &rt
		c.State.Sessions.Insert(session.ID, session)
		return struct{}{}
	})
	s := newEc2ReplacementServiceWithConfig(r, t.Context(), ec2ReplacementServiceConfig{debounce: 80 * time.Millisecond})
	s.wakes.stop()
	ch := make(chan bool, 2)
	s.wakes = newEc2ReplacementWakes(s.ctx, 80*time.Millisecond, func(_ context.Context, _ string, hint bool) { ch <- hint })
	r.setEc2ReplacementService(s)
	defer func() { r.setEc2ReplacementService(nil); s.stop() }()
	r.NotifySessionUnreachable("session")
	time.Sleep(20 * time.Millisecond)
	r.NotifySessionReconnected("session")
	select {
	case <-ch:
		t.Fatal("reconnected session woke replacement")
	case <-time.After(120 * time.Millisecond):
	}
	r.NotifySessionUnreachable("session")
	select {
	case hint := <-ch:
		if hint {
			t.Fatal("unexpected hint")
		}
	case <-time.After(time.Second):
		t.Fatal("missing unreachable wake")
	}
	r.NotifySessionUnreachable("session")
	s.wakeImdsReplacement(operation)
	select {
	case hint := <-ch:
		if !hint {
			t.Fatal("missing hint")
		}
	case <-time.After(60 * time.Millisecond):
		t.Fatal("hint did not bypass debounce")
	}
}

// A session whose recorded placement is an ordinary SSH machine stays off
// the EC2 host its template now resolves to: its reconnect must not cancel
// the EC2 host's pending unreachable check.
func TestEc2ReplacementReconnectOnAnOrdinaryPlacementKeepsTheEc2Check(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	t.Setenv("MJ_CONFIG_DIR", t.TempDir())
	r := testRuntimeState(t)
	operation := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	record := controller.Ec2Record{Operation: operation, Target: "spot", Spot: true, AutoReplace: true, State: controller.Ec2RecordStateActive, LaunchSpec: &controller.Ec2LaunchSpec{Runtime: "podman"}}
	if err := record.Save(core.Ec2RecordsDir()); err != nil {
		t.Fatal(err)
	}
	key := filepath.Join(core.Ec2RecordsDir(), operation, "id_ed25519")
	plainKey := filepath.Join(t.TempDir(), "id_ed25519")
	withOwner(r, func(o *runtimeStateOwner) struct{} {
		c := o.controller()
		ssh := core.SshConnection{Host: "ec2.example", IdentityFile: &key}
		plain := core.SshConnection{Host: "plain.example", IdentityFile: &plainKey}
		c.Config.Machines["spot"] = core.MachineSsh{SSH: ssh}
		c.Config.Machines["plain"] = core.MachineSsh{SSH: plain}
		c.Config.Targets["spot"] = core.TargetTemplateSshPodman{SSH: ssh}
		for id, connection := range map[string]core.SshConnection{"ec2-session": ssh, "plain-session": plain} {
			session := runtimeTestSession(id, "workspace", core.SessionStateRunning)
			session.TargetTemplateID = "spot"
			rt := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateLocalBare{})
			rt.Connection = core.TargetConnectionSsh{SSH: connection}
			session.TargetRuntime = &rt
			c.State.Sessions.Insert(session.ID, session)
		}
		return struct{}{}
	})
	s := newEc2ReplacementServiceWithConfig(r, t.Context(), ec2ReplacementServiceConfig{debounce: 80 * time.Millisecond})
	s.wakes.stop()
	ch := make(chan string, 2)
	s.wakes = newEc2ReplacementWakes(s.ctx, 80*time.Millisecond, func(_ context.Context, op string, _ bool) { ch <- op })
	r.setEc2ReplacementService(s)
	defer func() { r.setEc2ReplacementService(nil); s.stop() }()
	r.NotifySessionUnreachable("ec2-session")
	time.Sleep(20 * time.Millisecond)
	r.NotifySessionReconnected("plain-session")
	select {
	case op := <-ch:
		if op != operation {
			t.Fatalf("woke %s, want %s", op, operation)
		}
	case <-time.After(time.Second):
		t.Fatal("a reconnect on the ordinary machine cancelled the EC2 host's unreachable check")
	}
}

// A key under the records root whose directory is no operation ID names no
// record, so a session on it, recorded or through its template's machine,
// schedules no replacement: the runner would retry the unreadable record
// forever.
func TestEc2ReplacementSessionOnAKeyOutsideAnOperationDirectoryWakesNothing(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	t.Setenv("MJ_CONFIG_DIR", t.TempDir())
	r := testRuntimeState(t)
	key := filepath.Join(core.Ec2RecordsDir(), "not-an-operation", "id_ed25519")
	withOwner(r, func(o *runtimeStateOwner) struct{} {
		c := o.controller()
		ssh := core.SshConnection{Host: "malformed.example", IdentityFile: &key}
		c.Config.Machines["malformed"] = core.MachineSsh{SSH: ssh}
		c.Config.Targets["malformed"] = core.TargetTemplateSshPodman{SSH: ssh}
		recorded := runtimeTestSession("recorded", "workspace", core.SessionStateRunning)
		rt := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateLocalBare{})
		rt.Connection = core.TargetConnectionSsh{SSH: ssh}
		recorded.TargetRuntime = &rt
		c.State.Sessions.Insert(recorded.ID, recorded)
		templated := runtimeTestSession("templated", "workspace", core.SessionStateRunning)
		templated.TargetTemplateID = "malformed"
		c.State.Sessions.Insert(templated.ID, templated)
		return struct{}{}
	})
	s := newEc2ReplacementServiceWithConfig(r, t.Context(), ec2ReplacementServiceConfig{debounce: 10 * time.Millisecond})
	s.wakes.stop()
	s.wakes = newEc2ReplacementWakes(s.ctx, 10*time.Millisecond, func(_ context.Context, op string, _ bool) { t.Errorf("woke replacement of %s", op) })
	r.setEc2ReplacementService(s)
	defer func() { r.setEc2ReplacementService(nil); s.stop() }()
	for _, id := range []string{"recorded", "templated"} {
		r.NotifySessionUnreachable(id)
		r.NotifySessionReconnected(id)
		r.NotifySessionUnreachable(id)
	}
	s.wakes.mu.Lock()
	scheduled := len(s.wakes.operations)
	s.wakes.mu.Unlock()
	if scheduled != 0 {
		t.Fatalf("%d operations scheduled, want none", scheduled)
	}
	s.mu.Lock()
	watchers := len(s.imdsWatchers)
	s.mu.Unlock()
	if watchers != 0 {
		t.Fatalf("%d IMDS watchers started, want none", watchers)
	}
}

func TestEc2ReplacementStartupRecoveryScan(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	t.Setenv("MJ_CONFIG_DIR", t.TempDir())
	root := core.Ec2RecordsDir()
	config := core.DefaultConfig()
	r := testRuntimeState(t)
	configuredOp := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	attemptOp := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	orphanOp := "cccccccccccccccccccccccccccccccc"
	oldOp := "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"
	identity := filepath.Join(root, configuredOp, "id_ed25519")
	ssh := core.SshConnection{Host: "example", IdentityFile: &identity}
	config.Machines["spot"] = core.MachineSsh{SSH: ssh, WorkspacePrefix: ".local/share/mjolnir/workspaces"}
	config.Targets["spot"] = core.TargetTemplateSshPodman{SSH: ssh, ContainerTemplate: core.ContainerTemplate{Image: "example/image", PullPolicy: core.ImagePullPolicyAuto, WorkspaceStorage: core.PodmanWorkspaceStoragePodmanVolume{}}}
	attentionOp := "ffffffffffffffffffffffffffffffff"
	attentionKey := filepath.Join(root, attentionOp, "id_ed25519")
	attentionSSH := core.SshConnection{Host: "attention.example", IdentityFile: &attentionKey}
	config.Machines["attention"] = core.MachineSsh{SSH: attentionSSH, WorkspacePrefix: ".local/share/mjolnir/workspaces"}
	config.Targets["attention"] = core.TargetTemplateSshPodman{SSH: attentionSSH, ContainerTemplate: core.ContainerTemplate{Image: "example/image", PullPolicy: core.ImagePullPolicyAuto, WorkspaceStorage: core.PodmanWorkspaceStoragePodmanVolume{}}}
	// A failed replacement whose template the operator disabled still
	// surfaces its saved error: the machine still holds the key.
	disabledOp := "77777777777777777777777777777777"
	disabledKey := filepath.Join(root, disabledOp, "id_ed25519")
	disabledSSH := core.SshConnection{Host: "disabled.example", IdentityFile: &disabledKey}
	config.Machines["disabled"] = core.MachineSsh{SSH: disabledSSH, WorkspacePrefix: ".local/share/mjolnir/workspaces"}
	config.Targets["disabled"] = core.TargetTemplateSshPodman{SSH: disabledSSH, ContainerTemplate: core.ContainerTemplate{Image: "example/image", PullPolicy: core.ImagePullPolicyAuto, WorkspaceStorage: core.PodmanWorkspaceStoragePodmanVolume{}}}
	config.DisabledTargets = map[string]struct{}{"disabled": {}}
	staleKey := filepath.Join(root, "22222222222222222222222222222222", "id_ed25519")
	config.Machines["stale"] = core.MachineSsh{SSH: core.SshConnection{Host: "example", IdentityFile: &staleKey}, WorkspacePrefix: ".local/share/mjolnir/workspaces"}
	for name, op := range map[string]string{"destroyed": strings.Repeat("5", 32), "missing": strings.Repeat("6", 32)} {
		key := filepath.Join(root, op, "id_ed25519")
		config.Machines[core.MachineID(name)] = core.MachineSsh{SSH: core.SshConnection{Host: "example", IdentityFile: &key}, WorkspacePrefix: ".local/share/mjolnir/workspaces"}
		resumeMust(t, store.RecordEc2Termination(store.Ec2TerminatedOperationRecord{Operation: op, TargetName: name, Region: "region"}))
		if name == "destroyed" {
			rec := controller.Ec2Record{Operation: op, Target: name, Region: "region", State: controller.Ec2RecordStateActive, DestroyRequested: true}
			resumeMust(t, rec.Save(root))
		}
	}
	configPath := filepath.Join(t.TempDir(), "config.toml")
	if err := config.SaveTo(configPath); err != nil {
		t.Fatal(err)
	}
	resumeMust(t, store.RecordEc2Termination(store.Ec2TerminatedOperationRecord{Operation: configuredOp, TargetName: "spot", Region: "region"}))
	for _, rec := range []controller.Ec2Record{{Operation: configuredOp, Target: "spot", Region: "region", State: controller.Ec2RecordStateActive, AutoReplace: true, Spot: true, LaunchSpec: &controller.Ec2LaunchSpec{Runtime: "podman"}}, {Operation: attemptOp, Target: "other", Region: "region", State: controller.Ec2RecordStateActive}, {Operation: orphanOp, Target: "orphan", Region: "region", State: controller.Ec2RecordStateActive}} {
		if err := os.MkdirAll(filepath.Join(root, rec.Operation), 0700); err != nil {
			t.Fatal(err)
		}
		if err := rec.Save(root); err != nil {
			t.Fatal(err)
		}
	}
	corrupt := filepath.Join(root, strings.Repeat("9", 32))
	if err := os.MkdirAll(corrupt, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(corrupt, "resources.json"), []byte("broken"), 0600); err != nil {
		t.Fatal(err)
	}
	row := core.Ec2HostReplacementRecord{TargetName: "other", ReplacementID: "replacement", OldOperation: oldOp, Phase: core.Ec2ReplacementPhaseFencing, StartedAt: "2026-01-01T00:00:00Z", UpdatedAt: "2026-01-01T00:00:00Z"}
	if _, ok, err := store.ClaimEc2HostReplacement(row); err != nil || !ok {
		t.Fatalf("claim: %v", err)
	}
	if _, ok, err := store.UpdateEc2HostReplacementCAS("other", "replacement", row.Phase, func(r *core.Ec2HostReplacementRecord) error { r.CurrentAttemptOperation = &attemptOp; return nil }); err != nil || !ok {
		t.Fatalf("attempt: %v", err)
	}
	for _, a := range []struct{ target, op, message string }{{"attention", attentionOp, "visible attention"}, {"disabled", disabledOp, "disabled template attention"}, {"stale", "11111111111111111111111111111111", "stale attention"}} {
		row := core.Ec2HostReplacementRecord{TargetName: a.target, ReplacementID: "r", OldOperation: a.op, Phase: core.Ec2ReplacementPhaseFencing, StartedAt: "2026-01-01T00:00:00Z", UpdatedAt: "2026-01-01T00:00:00Z"}
		if _, ok, err := store.ClaimEc2HostReplacement(row); err != nil || !ok {
			t.Fatalf("attention claim: %v", err)
		}
		if _, ok, err := store.UpdateEc2HostReplacementCAS(a.target, "r", row.Phase, func(row *core.Ec2HostReplacementRecord) error {
			row.Phase = core.Ec2ReplacementPhasePaused
			row.LastError = &a.message
			return nil
		}); err != nil || !ok {
			t.Fatalf("attention pause: %v", err)
		}
	}
	completedOld := "33333333333333333333333333333333"
	completedNew := "44444444444444444444444444444444"
	completedKey := filepath.Join(root, completedNew, "id_ed25519")
	completedSSH := core.SshConnection{Host: "completed.example", IdentityFile: &completedKey}
	config.Machines["completed"] = core.MachineSsh{SSH: completedSSH, WorkspacePrefix: ".local/share/mjolnir/workspaces"}
	config.Targets["completed"] = core.TargetTemplateSshPodman{SSH: completedSSH, ContainerTemplate: core.ContainerTemplate{Image: "example/image", PullPolicy: core.ImagePullPolicyAuto, WorkspaceStorage: core.PodmanWorkspaceStoragePodmanVolume{}}}
	if err := config.SaveTo(configPath); err != nil {
		t.Fatal(err)
	}
	oldRecord := controller.Ec2Record{Operation: completedOld, Target: "completed", Region: "region", State: controller.Ec2RecordStateActive}
	if err := oldRecord.Save(root); err != nil {
		t.Fatal(err)
	}
	warning := "old host cleanup failed"
	completed := core.Ec2HostReplacementRecord{TargetName: "completed", ReplacementID: "completed-id", OldOperation: completedOld, Phase: core.Ec2ReplacementPhaseFencing, StartedAt: "2026-01-01T00:00:00Z", UpdatedAt: "2026-01-01T00:00:00Z"}
	if _, ok, err := store.ClaimEc2HostReplacement(completed); err != nil || !ok {
		t.Fatalf("completed claim: %v", err)
	}
	if _, ok, err := store.UpdateEc2HostReplacementCAS("completed", "completed-id", completed.Phase, func(row *core.Ec2HostReplacementRecord) error {
		row.Phase = core.Ec2ReplacementPhaseCompleted
		row.CompletedNewOperation = &completedNew
		row.LastError = &warning
		return nil
	}); err != nil || !ok {
		t.Fatalf("complete: %v", err)
	}

	var notices []string
	s := newEc2ReplacementServiceWithConfig(r, t.Context(), ec2ReplacementServiceConfig{recordsRoot: root, configPath: configPath, notify: func(msg string) { notices = append(notices, msg) }})
	s.wakes.stop()
	woken := make(chan string, 4)
	s.wakes = newEc2ReplacementWakes(s.ctx, time.Second, func(_ context.Context, name string, _ bool) { woken <- name })
	defer s.stop()
	if err := s.runStartupRecovery(t.Context()); err != nil {
		t.Fatal(err)
	}
	s.wakes.wg.Wait()
	got := map[string]bool{}
	for len(woken) > 0 {
		got[<-woken] = true
	}
	if len(got) != 2 || !got[configuredOp] || !got[oldOp] {
		t.Fatalf("wakes: %v", got)
	}
	joined := strings.Join(notices, "\n")
	if len(notices) != 4 || !strings.Contains(joined, warning) || strings.Contains(joined, "mj ec2 destroy "+completedOld) || !strings.Contains(joined, "mj ec2 destroy "+orphanOp+" --region region") || !strings.Contains(joined, "visible attention") || !strings.Contains(joined, "disabled template attention") || strings.Contains(joined, "stale attention") {
		t.Fatalf("notices: %v", notices)
	}
	notices = nil
	oldRecord.State = controller.Ec2RecordStateCleanedUp
	if err := oldRecord.Save(root); err != nil {
		t.Fatal(err)
	}
	if err := s.runStartupRecovery(t.Context()); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.Join(notices, "\n"), warning) {
		t.Fatalf("resolved warning remains: %v", notices)
	}

	// Drain the wakes emitted by the second successful scan before checking the error path.
	for range 2 {
		select {
		case <-woken:
		case <-time.After(time.Second):
			t.Fatal("missing second wake")
		}
	}
	if err := os.WriteFile(configPath, []byte("invalid = ["), 0600); err != nil {
		t.Fatal(err)
	}
	if err := s.runStartupRecovery(t.Context()); err == nil {
		t.Fatal("invalid config accepted")
	}
	select {
	case name := <-woken:
		if name != oldOp {
			t.Fatalf("unexpected error-path wake %s", name)
		}
	case <-time.After(time.Second):
		t.Fatal("in-flight row was not woken on config error")
	}

}

type ec2FiveEIPExecutor struct {
	reclaimed bool
	verdict   string
	running   bool
	core.ProcessExecutor
	mu                                                        sync.Mutex
	oldOp                                                     string
	allocated, peak                                           int
	released, allocatedAfterRelease, deletedGroup, deletedKey bool
	transientConfirm                                          bool
	confirmAttempts                                           int
}

func (e *ec2FiveEIPExecutor) Execute(cmd *core.CommandSpec) (core.CommandOutput, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	args := strings.Join(cmd.Args, " ")
	output := func(s string) (core.CommandOutput, error) { return core.CommandOutput{Stdout: []byte(s)}, nil }
	switch {
	case strings.Contains(args, "get-caller-identity"):
		return output(`{"Account":"123"}`)
	case strings.Contains(args, "describe-instances"):
		if strings.Contains(args, "InstanceId.1=i-new-1") {
			state := "running"
			if e.reclaimed {
				state = "terminated"
			}
			return output(fmt.Sprintf(`{"Reservations":[{"Instances":[{"InstanceId":"i-new-1","State":{"Name":%q}}]}]}`, state))
		}
		if !e.released {
			e.confirmAttempts++
			switch e.verdict {
			case "auth":
				return core.CommandOutput{Status: 1, Stderr: []byte("An error occurred (ExpiredToken) when calling DescribeInstances")}, nil
			case "manual":
				return output(`{"Reservations":[{"Instances":[{"InstanceId":"i-old","State":{"Name":"terminated"},"StateReason":{"Code":"Client.UserInitiatedShutdown"}}]}]}`)
			case "shutting":
				return output(`{"Reservations":[{"Instances":[{"InstanceId":"i-old","State":{"Name":"shutting-down"}}]}]}`)
			}
			if e.running {
				return output(`{"Reservations":[{"Instances":[{"InstanceId":"i-old","State":{"Name":"running"}}]}]}`)
			}
			if e.transientConfirm && e.confirmAttempts == 1 {
				return core.CommandOutput{Status: 1, Stderr: []byte("An error occurred (RequestLimitExceeded) when calling Test: retry")}, nil
			}
		}
		if !e.released {
			return output(`{"Reservations":[{"Instances":[{"InstanceId":"i-old","State":{"Name":"terminated"},"StateReason":{"Code":"Server.SpotInstanceTermination"}}]}]}`)
		}
		return output(`{"Reservations":[]}`)
	case strings.Contains(args, "describe-spot-instance-requests"):
		return output(`{"SpotInstanceRequests":[]}`)
	case strings.Contains(args, "describe-addresses"):
		if strings.Contains(args, e.oldOp) && !e.released {
			return output(fmt.Sprintf(`{"Addresses":[{"AllocationId":"eipalloc-old","AssociationId":"eipassoc-old","InstanceId":"i-old","Tags":[{"Key":"mj:managed-by","Value":"mj-ec2"},{"Key":"mj:operation","Value":%q}]}]}`, e.oldOp))
		}
		return output(`{"Addresses":[]}`)
	case strings.Contains(args, "disassociate-address"):
		return output(`{}`)
	case strings.Contains(args, "release-address"):
		e.released = true
		e.allocated--
		return output(`{}`)
	case strings.Contains(args, "allocate-address"):
		if e.allocated >= 5 {
			return core.CommandOutput{Status: 1, Stderr: []byte("An error occurred (AddressLimitExceeded) when calling AllocateAddress: limit")}, nil
		}
		e.allocated++
		if e.allocated > e.peak {
			e.peak = e.allocated
		}
		e.allocatedAfterRelease = e.released
		return output(`{"AllocationId":"eipalloc-new","PublicIp":"203.0.113.10"}`)
	case strings.Contains(args, "describe-security-groups"):
		return output(`{"SecurityGroups":[{"GroupId":"sg-old"}]}`)
	case strings.Contains(args, "delete-security-group"):
		e.deletedGroup = true
		return output(`{}`)
	case strings.Contains(args, "describe-key-pairs"):
		return output(`{"KeyPairs":[{"KeyPairId":"key-old"}]}`)
	case strings.Contains(args, "delete-key-pair"):
		e.deletedKey = true
		return output(`{}`)
	}
	return core.CommandOutput{}, fmt.Errorf("unexpected AWS command %v", cmd.Args)
}

func TestEc2ReplacementEndToEndAndFiveEipLimit(t *testing.T) {
	testEc2ReplacementEndToEnd(t, false, "", "spot")
}
func TestEc2ReplacementRetriesRecoverablePhaseErrorAfterFencing(t *testing.T) {
	testEc2ReplacementEndToEnd(t, true, "", "spot")
}
func TestEc2ReplacementServiceRetriesTransientClaim(t *testing.T) {
	for _, mode := range []string{"unreachable", "hint"} {
		t.Run(mode, func(t *testing.T) { testEc2ReplacementEndToEnd(t, false, mode, "spot") })
	}
}

// The configured machine was renamed after the host was created: the record,
// the replacement row and the template keep the lineage name "spot", and the
// replacement still claims, provisions and swaps the host.
func TestEc2ReplacementCompletesForAHostWhoseMachineWasRenamed(t *testing.T) {
	testEc2ReplacementEndToEnd(t, false, "unreachable", "renamed")
}
func testEc2ReplacementEndToEnd(t *testing.T, failSwap bool, claimMode, machineName string) {
	if !inIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	t.Setenv("MJ_CONFIG_DIR", t.TempDir())
	root := core.Ec2RecordsDir()
	oldOp := strings.Repeat("a", 32)
	newOp := strings.Repeat("b", 32)
	replacementID := strings.Repeat("c", 32)
	key := filepath.Join(root, oldOp, "id_ed25519")
	id := "i-old"
	ssh := core.SshConnection{Host: "old.example", IdentityFile: &key}
	cfg := core.DefaultConfig()
	cfg.Machines[core.MachineID(machineName)] = core.MachineSsh{SSH: ssh, WorkspacePrefix: ".local/share/mjolnir/workspaces"}
	cfg.Targets["spot"] = core.TargetTemplateSshPodman{SSH: ssh, ContainerTemplate: core.ContainerTemplate{Image: "custom/my-image:v2", PullPolicy: core.ImagePullPolicyAuto, WorkspaceStorage: core.PodmanWorkspaceStoragePodmanVolume{}}}
	cfg.Targets["spot-bare"] = core.TargetTemplateSshBare{SSH: ssh, Permissions: core.PermissionModeYolo, WorkspacePrefix: "bare-work"}
	if err := cfg.Save(); err != nil {
		t.Fatal(err)
	}
	rec := controller.Ec2Record{Operation: oldOp, Target: "spot", Region: "us-east-1", Account: "123", InstanceID: &id, Spot: true, AutoReplace: true, State: controller.Ec2RecordStateActive, LaunchSpec: &controller.Ec2LaunchSpec{Runtime: "podman", CreatedZone: "us-east-1a", Zones: []string{"us-east-1a", "us-east-1b"}, InstanceTypes: []string{"c8id.xlarge"}, CPUs: 2, MemoryGiB: 4, DiskGiB: 40}}
	if err := rec.Save(root); err != nil {
		t.Fatal(err)
	}
	sessions := []struct {
		id     string
		state  core.SessionState
		mirror bool
	}{{"mirrored", core.SessionStateRunning, true}, {"unmirrored", core.SessionStateRunning, false}, {"stopped", core.SessionStateStopped, false}}
	if claimMode == "hint" {
		sessions = nil
	}
	for _, v := range sessions {
		session := runtimeTestSession(v.id, core.DefaultWorkspaceID, v.state)
		session.TargetTemplateID = "spot"
		session.Target = core.TargetLocatorSshBare{Host: "old.example", Workspace: "/work/" + v.id}
		rt := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateLocalBare{})
		rt.Kind = core.LocatorKindName(session.Target)
		rt.Connection = core.TargetConnectionSsh{SSH: ssh}
		session.TargetRuntime = &rt
		if v.state == core.SessionStateStopped {
			session.Target = nil
			session.TargetRuntime = nil
		}
		if v.mirror {
			m := int64(1)
			session.PublishedMirrorAtMs = &m
		}
		if err := store.SaveSession(&session); err != nil {
			t.Fatal(err)
		}
	}
	if len(sessions) > 0 {
		if _, err := store.PublishGeneration("mirrored", 1, 1, "build", store.MirrorManifestSHA256([]byte("{}")), false); err != nil {
			t.Fatal(err)
		}
	}
	r := testRuntimeStateLoadingTheStore(t)
	fake := &ec2FiveEIPExecutor{oldOp: oldOp, allocated: 5, peak: 5, transientConfirm: claimMode != ""}
	ec2ReplacementAWSFixture(t, fake)
	limitResult, err := fake.Execute(&core.CommandSpec{Args: []string{"allocate-address"}})
	if err != nil || limitResult.Status == 0 || !strings.Contains(string(limitResult.Stderr), "AddressLimitExceeded") {
		t.Fatalf("EIP ceiling not enforced: %+v %v", limitResult, err)
	}
	var ids atomic.Int32
	var resumeCh = make(chan core.Ec2ResumeCandidate, 1)
	prestage := make(chan struct{}, 1)
	notices := make(chan string, 10)
	s := newEc2ReplacementServiceWithConfig(r, t.Context(), ec2ReplacementServiceConfig{retryBaseBackoff: 200 * time.Millisecond, retryMaxBackoff: 200 * time.Millisecond, debounce: 10 * time.Millisecond, executorFactory: func(context.Context) core.CommandExecutor { return fake }, isAttached: func(context.Context, string) (bool, error) { return false, nil }, newID: func() (string, error) {
		if ids.Add(1) == 1 {
			return replacementID, nil
		}
		return newOp, nil
	}, notify: func(msg string) { notices <- msg }, prestageFunc: func(context.Context, core.Ec2HostReplacementRecord) { prestage <- struct{}{} }, resumeFunc: func(_ context.Context, c core.Ec2ResumeCandidate, target, rep, op string) (ec2HostResumeOutcome, error) {
		if target != "spot" || rep != replacementID || op != newOp {
			return "", fmt.Errorf("unexpected resume origin %s %s %s", target, rep, op)
		}
		resumeCh <- c
		return "resumed", nil
	}, provisionLocked: func(_ context.Context, root string, cloud *controller.Ec2Cloud, _ core.CommandExecutor, opts controller.Ec2ProvisionPlacementOptions) (controller.Ec2Record, error) {
		if opts.Zone != "us-east-1b" || opts.OperationID != newOp {
			return controller.Ec2Record{}, fmt.Errorf("unexpected placement %+v", opts)
		}
		rec, found, err := controller.LoadEc2Record(root, opts.OperationID)
		if err != nil || !found {
			return controller.Ec2Record{}, fmt.Errorf("load attempt: %v", err)
		}
		if _, _, err = controller.Ec2AllocateAddressLocked(cloud, rec, root); err != nil {
			return *rec, err
		}
		newID, platform := "i-new", "linux/amd64"
		rec.InstanceID = &newID
		rec.Platform = &platform
		rec.HostReady = true
		rec.State = controller.Ec2RecordStateActive
		if err := rec.Save(root); err != nil {
			return *rec, err
		}
		if failSwap {
			configBytes, err := os.ReadFile(core.ConfigPath())
			if err != nil {
				return *rec, err
			}
			if err := os.WriteFile(core.ConfigPath(), []byte("invalid = ["), 0600); err != nil {
				return *rec, err
			}
			go func() {
				for {
					sReady := r.ec2Replacement.Load()
					if sReady != nil {
						sReady.wakes.mu.Lock()
						target := sReady.wakes.operations[oldOp]
						scheduled := target != nil && target.retryTimer != nil
						sReady.wakes.mu.Unlock()
						if scheduled {
							if err := os.WriteFile(core.ConfigPath(), configBytes, 0600); err != nil {
								t.Errorf("restore config: %v", err)
							}
							r.NotifySessionReconnected("mirrored")
							sReady.wakes.reconnected(oldOp)
							return
						}
					}
					select {
					case <-t.Context().Done():
						return
					case <-time.After(time.Millisecond):
					}
				}
			}()
		}
		return *rec, nil
	}})
	r.setEc2ReplacementService(s)
	defer func() { r.setEc2ReplacementService(nil); s.stop() }()
	if claimMode == "unreachable" {
		r.NotifySessionUnreachable("mirrored")
	} else {
		r.ec2Replacement.Load().wakeImdsReplacement(oldOp)
	}
	var row *core.Ec2HostReplacementRecord
	pollDaemonTest(t, 10*time.Second, "replacement completion", func() bool {
		var err error
		row, err = store.LoadEc2HostReplacement("spot")
		return err == nil && row != nil && row.Phase == core.Ec2ReplacementPhaseCompleted
	})
	s.stop()
	r.setEc2ReplacementService(nil)
	fake.mu.Lock()
	if claimMode != "" && fake.confirmAttempts < 2 {
		t.Errorf("transient confirmation was not retried: %d", fake.confirmAttempts)
	}
	if fake.peak != 5 || !fake.allocatedAfterRelease || !fake.deletedGroup || !fake.deletedKey {
		t.Errorf("AWS state: %+v", fake)
	}
	fake.mu.Unlock()
	updated, err := core.ConfigLoad()
	if err != nil {
		t.Fatal(err)
	}
	machine := updated.Machines[core.MachineID(machineName)].(core.MachineSsh)
	target := updated.Targets["spot"].(core.TargetTemplateSshPodman)
	bare := updated.Targets["spot-bare"].(core.TargetTemplateSshBare)
	newKey := filepath.Join(root, newOp, "id_ed25519")
	if machine.SSH.IdentityFile == nil || *machine.SSH.IdentityFile != newKey || machine.SSH.Host != "203.0.113.10" || target.ContainerTemplate.Image != "custom/my-image:v2" || *target.SSH.IdentityFile != newKey || *bare.SSH.IdentityFile != newKey {
		t.Fatalf("swap: %+v %+v %+v", machine, target, bare)
	}
	if _, ok := updated.Machines["spot"]; machineName != "spot" && ok {
		t.Fatal("the swap added a machine under the lineage name")
	}
	if row.TargetName != "spot" {
		t.Fatalf("replacement row names %q, want the lineage spot", row.TargetName)
	}
	withOwner(r, func(o *runtimeStateOwner) struct{} {
		if _, ok := o.deadConfiguredEc2Operations[canonicalEc2Identity(key)]; ok {
			t.Error("old identity remains blocked")
		}
		return struct{}{}
	})
	release, err := r.acquireEc2AdmissionGuard(&updated, "spot")
	if err != nil {
		t.Fatal(err)
	}
	release()
	if len(sessions) > 0 {
		select {
		case c := <-resumeCh:
			mirrored, err := store.ReadDurableSessionRecord("mirrored")
			if err != nil || mirrored == nil || c.SessionID != "mirrored" || c.ExpectedUpdatedAt != mirrored.UpdatedAt || row.ResumedSessions[c.SessionID] != "resumed" {
				t.Fatalf("candidate %+v row %+v", c, row)
			}
		default:
			t.Fatal("resume missing")
		}
		for _, v := range []struct {
			id    string
			state core.SessionState
		}{{"unmirrored", core.SessionStateLost}, {"stopped", core.SessionStateStopped}} {
			record, err := store.ReadDurableSessionRecord(v.id)
			if err != nil || record == nil || record.State != v.state || (v.id == "unmirrored" && record.Target != nil) {
				t.Fatalf("session %s: %+v %v", v.id, record, err)
			}
		}
	}
	if _, err := os.Stat(filepath.Join(root, oldOp)); !os.IsNotExist(err) {
		for _, id := range []string{"mirrored", "unmirrored", "stopped"} {
			session, _ := store.ReadDurableSessionRecord(id)
			env, _ := store.SessionEnvironment(id)
			t.Logf("session %s: %+v env=%+v", id, session, env)
		}
		t.Fatalf("old dir: %v row=%+v", err, row)
	}
	select {
	case <-prestage:
	default:
		t.Fatal("prestage missing")
	}
	found := false
	close(notices)
	for n := range notices {
		if strings.Contains(n, "Replaced Spot host") {
			found = true
		}
	}
	if !found {
		t.Fatal("summary missing")
	}
}

type ec2RetryVerdictExecutor struct {
	core.ProcessExecutor
	attempts atomic.Int32
}

func (e *ec2RetryVerdictExecutor) Execute(cmd *core.CommandSpec) (core.CommandOutput, error) {
	if strings.Contains(strings.Join(cmd.Args, " "), "describe-instances") {
		if e.attempts.Add(1) == 1 {
			return core.CommandOutput{Status: 1, Stderr: []byte("An error occurred (InternalError) when calling Test: retry")}, nil
		}
		return core.CommandOutput{Stdout: []byte(`{"Reservations":[{"Instances":[{"InstanceId":"i-old","State":{"Name":"running"}}]}]}`)}, nil
	}
	return core.CommandOutput{}, fmt.Errorf("unexpected AWS command %v", cmd.Args)
}
func TestEc2ReplacementServiceStopsRetryAfterHealthyVerdict(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	t.Setenv("MJ_CONFIG_DIR", t.TempDir())
	root := core.Ec2RecordsDir()
	op := strings.Repeat("a", 32)
	key := filepath.Join(root, op, "id_ed25519")
	id := "i-old"
	ssh := core.SshConnection{Host: "old", IdentityFile: &key}
	cfg := core.DefaultConfig()
	cfg.Machines["spot"] = core.MachineSsh{SSH: ssh, WorkspacePrefix: "work"}
	cfg.Targets["spot"] = core.TargetTemplateSshPodman{SSH: ssh, ContainerTemplate: core.ContainerTemplate{Image: "example/image", PullPolicy: core.ImagePullPolicyAuto, WorkspaceStorage: core.PodmanWorkspaceStoragePodmanVolume{}}}
	if err := cfg.Save(); err != nil {
		t.Fatal(err)
	}
	rec := controller.Ec2Record{Operation: op, Target: "spot", Region: "region", Account: "123", InstanceID: &id, Spot: true, AutoReplace: true, State: controller.Ec2RecordStateActive, LaunchSpec: &controller.Ec2LaunchSpec{Runtime: "podman", InstanceTypes: []string{"m5"}, Zones: []string{"z"}}}
	if err := rec.Save(root); err != nil {
		t.Fatal(err)
	}
	r := testRuntimeStateWith(t, controller.Controller{Config: cfg, State: core.NewStateState()})
	fake := &ec2RetryVerdictExecutor{}
	ec2ReplacementAWSFixture(t, fake)
	s := newEc2ReplacementServiceWithConfig(r, t.Context(), ec2ReplacementServiceConfig{retryBaseBackoff: 20 * time.Millisecond, retryMaxBackoff: 20 * time.Millisecond, executorFactory: func(context.Context) core.CommandExecutor { return fake }, isAttached: func(context.Context, string) (bool, error) { return false, nil }})
	defer s.stop()
	s.wakeImdsReplacement(op)
	pollDaemonTest(t, 5*time.Second, "healthy verdict after retry", func() bool {
		if fake.attempts.Load() != 2 {
			return false
		}
		s.wakes.mu.Lock()
		target := s.wakes.operations[op]
		idle := target != nil && !target.running && target.retryTimer == nil
		s.wakes.mu.Unlock()
		return idle
	})
	s.mu.Lock()
	attempts := s.retries["spot"].attempts
	s.mu.Unlock()
	if attempts != 0 {
		t.Fatalf("retry attempts not reset: %d", attempts)
	}
	time.Sleep(100 * time.Millisecond)
	if got := fake.attempts.Load(); got != 2 {
		t.Fatalf("continued retrying healthy host: %d", got)
	}
	row, err := store.LoadEc2HostReplacement("spot")
	if err != nil || row != nil {
		t.Fatalf("unexpected row %+v %v", row, err)
	}
}

// A retried replacement that keeps failing the same way logs its failure and
// its retry once per episode; each new error, and each new episode after the
// operation's retry state resets, is reported again.
func TestEc2ReplacementRetryLogsUnchangedFailureOnce(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	t.Setenv("MJ_CONFIG_DIR", t.TempDir())
	var logs lockedBuffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	root := core.Ec2RecordsDir()
	cfg := core.DefaultConfig()
	records := map[string]controller.Ec2Record{}
	ops := map[string]string{}
	for i, name := range []string{"spot", "other"} {
		op := strings.Repeat(string(rune('a'+i)), 32)
		ops[name] = op
		key := filepath.Join(root, op, "id_ed25519")
		id := "i-" + name
		ssh := core.SshConnection{Host: name, IdentityFile: &key}
		cfg.Machines[core.MachineID(name)] = core.MachineSsh{SSH: ssh, WorkspacePrefix: "work"}
		cfg.Targets[name] = core.TargetTemplateSshPodman{SSH: ssh, ContainerTemplate: core.ContainerTemplate{Image: "example/image", PullPolicy: core.ImagePullPolicyAuto, WorkspaceStorage: core.PodmanWorkspaceStoragePodmanVolume{}}}
		// Automatic replacement is off, so a readable record ends the claim
		// without AWS.
		records[name] = controller.Ec2Record{Operation: op, Target: name, Region: "region", Account: "123", InstanceID: &id, Spot: true, State: controller.Ec2RecordStateActive}
	}
	if err := cfg.Save(); err != nil {
		t.Fatal(err)
	}
	save := func(name string) {
		rec := records[name]
		if err := rec.Save(root); err != nil {
			t.Fatal(err)
		}
	}
	corruptWith := func(path, body string) {
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	corruptRecord := func(name, body string) {
		save(name)
		corruptWith(filepath.Join(root, records[name].Operation, "resources.json"), body)
	}
	corruptRecord("spot", "{not valid")
	save("other")
	r := testRuntimeStateWith(t, controller.Controller{Config: cfg, State: core.NewStateState()})
	s := newEc2ReplacementServiceWithConfig(r, t.Context(), ec2ReplacementServiceConfig{retryBaseBackoff: time.Hour, retryMaxBackoff: time.Hour, isAttached: func(context.Context, string) (bool, error) { return false, nil }})
	defer s.stop()
	line := regexp.MustCompile(`level=(\w+) msg="EC2 replacement (failed|retry scheduled)" operation=(\w+)`)
	run := func(ctx context.Context, name string) string {
		start := len(logs.String())
		s.runOperation(ctx, ops[name], false)
		var got []string
		for _, m := range line.FindAllStringSubmatch(logs.String()[start:], -1) {
			if m[3] == ops[name] {
				got = append(got, m[1]+" "+m[2])
			}
		}
		return strings.Join(got, ", ")
	}
	const loud, quiet = "WARN failed, INFO retry scheduled", "DEBUG failed, DEBUG retry scheduled"
	step := func(what string, ctx context.Context, name, want string) {
		t.Helper()
		if got := run(ctx, name); got != want {
			t.Fatalf("%s: logged %q, want %q\n%s", what, got, want, logs.String())
		}
	}
	step("first failure", t.Context(), "spot", loud)
	step("same failure", t.Context(), "spot", quiet)
	corruptRecord("spot", "[1]")
	step("changed failure", t.Context(), "spot", loud)
	corruptRecord("other", "[1]")
	step("same failure on another target", t.Context(), "other", loud)
	step("changed failure repeated", t.Context(), "spot", quiet)
	corruptRecord("spot", "{not valid")
	step("earlier failure again", t.Context(), "spot", loud)
	save("spot")
	step("claim settles", t.Context(), "spot", "")
	corruptRecord("spot", "{not valid")
	step("failure after the retry state reset", t.Context(), "spot", loud)
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	step("cancelled", cancelled, "spot", "")
}

// The Spot interruption probe that runs beside standby provisioning logs a
// repeated AWS failure once even though each response has its own request
// ID, warns again for a different failure and after a healthy probe, and
// keeps its failure memory apart from the replacement runner's.
func TestEc2ReplacementSpotProbeLogsEachOutageOnce(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	var logs lockedBuffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	failure := func(code, id string) string {
		return fmt.Sprintf("400 <Response><Errors><Error><Code>%s</Code><Message>%s happened</Message></Error></Errors><RequestID>%s</RequestID></Response>", code, code, id)
	}
	healthy := "200 <DescribeInstancesResponse><reservationSet><item><instancesSet><item><instanceId>i-old</instanceId><instanceState><code>16</code><name>running</name></instanceState></item></instancesSet></item></reservationSet></DescribeInstancesResponse>"
	responses := []string{failure("RequestLimitExceeded", "req-1"), failure("RequestLimitExceeded", "req-2"), failure("InternalError", "req-3"), healthy, failure("RequestLimitExceeded", "req-4")}
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		response := healthy
		if n := int(calls.Add(1)); n <= len(responses) {
			response = responses[n-1]
		}
		status, body, _ := strings.Cut(response, " ")
		w.Header().Set("Content-Type", "text/xml")
		w.WriteHeader(map[string]int{"200": http.StatusOK, "400": http.StatusBadRequest}[status])
		_, _ = fmt.Fprint(w, body)
	}))
	ec2ReplacementAWSEndpoint(t, server)
	s := &ec2ReplacementService{retries: map[string]ec2RetryEpisode{}, probeFailures: map[string]string{}, cfg: ec2ReplacementServiceConfig{
		preprovisionConfirmPollInterval: time.Hour,
		cloudFactory: func(_ context.Context, region string, profile *string) *controller.Ec2Cloud {
			return controller.NewEc2Cloud(&region, profile, nil)
		},
	}}
	const probeOp = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	runnerFailure := errors.New("runner step failed")
	s.logError(t.Context(), probeOp, runnerFailure)
	id := "i-old"
	ctx, cancel := context.WithCancel(t.Context())
	signals := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.monitorSpotLoss(ctx, core.Ec2HostReplacementRecord{TargetName: "spot", OldOperation: probeOp, Region: "us-east-1"}, controller.Ec2Record{InstanceID: &id}, signals, new(atomic.Bool))
	}()
	// The channel is unbuffered, so each send after the first returns only
	// once the previous probe has been logged.
	for range len(responses) + 1 {
		signals <- struct{}{}
	}
	cancel()
	<-done
	s.logError(t.Context(), probeOp, runnerFailure)
	line := regexp.MustCompile(`level=(\w+) msg="EC2 replacement failed" operation=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa error="([^"\\]|\\.)*?(req-\d|runner step failed)`)
	var got []string
	for _, m := range line.FindAllStringSubmatch(logs.String(), -1) {
		got = append(got, m[1]+" "+m[3])
	}
	want := "WARN runner step failed, WARN req-1, DEBUG req-2, WARN req-3, WARN req-4, DEBUG runner step failed"
	if strings.Join(got, ", ") != want {
		t.Fatalf("logged %q, want %q\n%s", strings.Join(got, ", "), want, logs.String())
	}
}

func TestEc2PreprovisionClaimLogsRepeatedPlacementFailureOnce(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	f := newImdsRound2Fixture(t)
	resumeMust(t, store.SaveSession(&f.session))
	rec, found, err := controller.LoadEc2Record(f.root, f.newOp)
	if err != nil || !found {
		t.Fatalf("load active record: found=%v err=%v", found, err)
	}
	rec.LaunchSpec.InstanceTypes = []string{"t3.large"}
	resumeMust(t, rec.Save(f.root))

	var placements, probes atomic.Int32
	ec2ReplacementAWSEndpoint(t, httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/xml")
		switch action := r.FormValue("Action"); action {
		case "DescribeAvailabilityZones":
			n := placements.Add(1)
			code := "RequestLimitExceeded"
			if n == 3 {
				code = "InternalError"
			}
			w.WriteHeader(http.StatusBadRequest)
			_, _ = fmt.Fprintf(w, "<Response><Errors><Error><Code>%s</Code><Message>failed</Message></Error></Errors><RequestID>req-%d</RequestID></Response>", code, n)
		case "DescribeInstances":
			probes.Add(1)
			_, _ = fmt.Fprint(w, "<DescribeInstancesResponse><reservationSet><item><instancesSet><item><instanceId>i-new</instanceId><instanceState><code>16</code><name>running</name></instanceState></item></instancesSet></item></reservationSet></DescribeInstancesResponse>")
		default:
			t.Errorf("unexpected AWS action %q", action)
		}
	})))

	var logs lockedBuffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	s := newEc2ReplacementServiceWithConfig(f.runtime, t.Context(), f.config())
	defer s.stop()
	s.preprovisionNoticed[f.newOp] = &ec2RetryEpisode{}
	for range 3 {
		s.runOperation(t.Context(), f.newOp, true)
	}
	var got []string
	line := regexp.MustCompile(`level=(\w+) msg="EC2 pre-provision claim failed.*?(req-\d)`)
	for _, m := range line.FindAllStringSubmatch(logs.String(), -1) {
		got = append(got, m[1]+" "+m[2])
	}
	if probes.Load() != 3 || strings.Join(got, ", ") != "WARN req-1, DEBUG req-2, WARN req-3" {
		t.Fatalf("Spot probes=%d, logged %v\n%s", probes.Load(), got, logs.String())
	}
}
