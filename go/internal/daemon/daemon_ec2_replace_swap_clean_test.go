package daemon

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

type swapCleanupExecutor struct {
	core.ProcessExecutor
	fail bool
}

func (e swapCleanupExecutor) Execute(cmd *core.CommandSpec) (core.CommandOutput, error) {
	for _, arg := range cmd.Args {
		switch arg {
		case "get-caller-identity":
			if e.fail {
				return core.CommandOutput{}, errors.New("credentials expired")
			}
			return core.CommandOutput{Stdout: []byte(`{"Account":"123"}`)}, nil
		case "describe-instances":
			return core.CommandOutput{Stdout: []byte(`{"Reservations":[]}`)}, nil
		case "describe-addresses":
			return core.CommandOutput{Stdout: []byte(`{"Addresses":[]}`)}, nil
		case "describe-security-groups":
			return core.CommandOutput{Stdout: []byte(`{"SecurityGroups":[]}`)}, nil
		case "describe-key-pairs":
			return core.CommandOutput{Stdout: []byte(`{"KeyPairs":[]}`)}, nil
		}
	}
	return core.CommandOutput{}, fmt.Errorf("unexpected command: %v", cmd.Args)
}

func TestEc2ReplacementManualDestroyLineageAndSwapGuard(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	r := testRuntimeState(t)
	for _, tc := range []struct {
		name                                                           string
		oldDestroyed, newExists, removeConfig, wrongType, removeTarget bool
		want                                                           core.Ec2HostReplacementPhase
	}{
		{"disarmed old", true, true, false, false, false, core.Ec2ReplacementPhasePaused},
		{"destroyed new", false, false, false, false, false, core.Ec2ReplacementPhaseCancelled},
		{"ambiguous", false, true, true, false, false, core.Ec2ReplacementPhasePaused},
		{"wrong type", false, true, false, true, false, core.Ec2ReplacementPhasePaused},
		{"missing target", false, true, false, false, true, core.Ec2ReplacementPhasePaused},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			config := filepath.Join(root, "config.toml")
			oldOp := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
			newOp := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
			target := strings.ReplaceAll(tc.name, " ", "-")
			key := filepath.Join(root, oldOp, "id_ed25519")
			ssh := core.SshConnection{Host: "old", IdentityFile: &key}
			_, _, err := core.ConfigUpdateTo(config, func(c *core.Config) (struct{}, error) {
				if !tc.removeConfig {
					c.Machines[core.MachineID(target)] = core.MachineSsh{SSH: ssh, WorkspacePrefix: "work"}
					c.Targets[target] = core.TargetTemplateSshPodman{SSH: ssh, ContainerTemplate: core.ContainerTemplate{Image: "image", PullPolicy: core.ImagePullPolicyAuto, WorkspaceStorage: core.PodmanWorkspaceStoragePodmanVolume{}}}
				}
				if tc.wrongType {
					c.Targets[target] = core.TargetTemplateLocalBare{}
				}
				if tc.removeTarget {
					delete(c.Targets, target)
				}
				return struct{}{}, nil
			})
			if err != nil {
				t.Fatal(err)
			}
			old := controller.Ec2Record{Operation: oldOp, Target: target, DestroyRequested: tc.oldDestroyed, State: controller.Ec2RecordStateActive}
			if err := old.Save(root); err != nil {
				t.Fatal(err)
			}
			if tc.newExists {
				rec := controller.Ec2Record{Operation: newOp, Target: target, HostReady: true, State: controller.Ec2RecordStateActive}
				if err := rec.Save(root); err != nil {
					t.Fatal(err)
				}
			}
			row := core.Ec2HostReplacementRecord{TargetName: target, ReplacementID: "rep", OldOperation: oldOp, CompletedNewOperation: &newOp, Phase: core.Ec2ReplacementPhaseSwappingTarget, Account: "123", Region: "us-east-1", StartedAt: "2026-01-01T00:00:00Z", UpdatedAt: "2026-01-01T00:00:00Z"}
			if _, ok, err := store.ClaimEc2HostReplacement(row); err != nil || !ok {
				t.Fatalf("claim %v %v", ok, err)
			}
			got, cont, err := runEc2ReplacementSwapPhase(t.Context(), r, row, ec2SwapCleanDeps{recordsRoot: root, configPath: config})
			if err != nil || cont || got.Phase != tc.want {
				t.Fatalf("result %+v %v %v", got, cont, err)
			}
			if tc.want == core.Ec2ReplacementPhasePaused && (got.LastError == nil || !strings.Contains(*got.LastError, "mj ec2 destroy "+newOp+" --region us-east-1")) {
				t.Fatalf("warning %v", got.LastError)
			}
		})
	}

	for _, tc := range []struct {
		name                     string
		swapped, disarmed, ready bool
		pause                    bool
	}{
		{"normal swap", false, false, true, false}, {"swapped replay", true, false, true, false},
		{"swapped disarmed", true, true, true, true}, {"swapped unready", true, false, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := core.Ec2RecordsDir()
			oldOp := strings.Repeat("a", 32)
			newOp := strings.Repeat("b", 32)
			oldDir := filepath.Join(root, oldOp)
			newDir := filepath.Join(root, newOp)
			t.Cleanup(func() { _ = os.RemoveAll(oldDir); _ = os.RemoveAll(newDir) })
			path := filepath.Join(t.TempDir(), "config.toml")
			oldKey := filepath.Join(oldDir, "id_ed25519")
			newKey := filepath.Join(newDir, "id_ed25519")
			key := oldKey
			if tc.swapped {
				key = newKey
			}
			ssh := core.SshConnection{Host: "old", IdentityFile: &key}
			name := strings.ReplaceAll(tc.name, " ", "-")
			_, _, err := core.ConfigUpdateTo(path, func(c *core.Config) (struct{}, error) {
				c.Machines[core.MachineID(name)] = core.MachineSsh{SSH: ssh, WorkspacePrefix: "custom-work"}
				c.Targets[name] = core.TargetTemplateSshPodman{SSH: ssh, ContainerTemplate: core.ContainerTemplate{Image: "custom/image", PullPolicy: core.ImagePullPolicyAuto, WorkspaceStorage: core.PodmanWorkspaceStoragePodmanVolume{}}}
				return struct{}{}, nil
			})
			if err != nil {
				t.Fatal(err)
			}
			old := controller.Ec2Record{Operation: oldOp, Target: name, DestroyRequested: tc.swapped, State: controller.Ec2RecordStateActive}
			if err := old.Save(root); err != nil {
				t.Fatal(err)
			}
			ip, platform := "203.0.113.1", "linux/amd64"
			newRec := controller.Ec2Record{Operation: newOp, Target: name, HostReady: tc.ready, DestroyRequested: tc.disarmed, PublicIP: &ip, Platform: &platform, State: controller.Ec2RecordStateActive}
			if err := newRec.Save(root); err != nil {
				t.Fatal(err)
			}
			row := core.Ec2HostReplacementRecord{TargetName: name, ReplacementID: "rep", OldOperation: oldOp, CompletedNewOperation: &newOp, Phase: core.Ec2ReplacementPhaseSwappingTarget, Account: "123", Region: "us-east-1", StartedAt: "2026-01-01T00:00:00Z", UpdatedAt: "2026-01-01T00:00:00Z"}
			if _, ok, err := store.ClaimEc2HostReplacement(row); err != nil || !ok {
				t.Fatalf("claim %v %v", ok, err)
			}
			r.markEc2OperationDead(oldKey, name, oldOp, "test")
			calls := 0
			fail := true
			prestaged := false
			previous := r.controllerLoader
			defer func() { r.controllerLoader = previous }()
			r.controllerLoader = func() (controller.Controller, error) {
				calls++
				dead := withOwner(r, func(o *runtimeStateOwner) bool { _, ok := o.deadConfiguredEc2Operations[oldKey]; return ok })
				if !dead {
					t.Error("old identity cleared before reload")
				}
				if fail {
					return controller.Controller{}, errors.New("reload failed")
				}
				cfg, e := core.ConfigLoadFrom(path)
				return controller.Controller{Config: cfg, State: core.NewStateState()}, e
			}
			deps := ec2SwapCleanDeps{recordsRoot: root, configPath: path, prestageFunc: func(context.Context, core.Ec2HostReplacementRecord) { prestaged = true }}
			if !tc.pause {
				_, _, err = runEc2ReplacementSwapPhase(t.Context(), r, row, deps)
				if err == nil || prestaged {
					t.Fatalf("failed reload: %v prestaged=%v", err, prestaged)
				}
				dead := withOwner(r, func(o *runtimeStateOwner) bool { _, ok := o.deadConfiguredEc2Operations[oldKey]; return ok })
				if !dead {
					t.Fatal("failed reload cleared dead identity")
				}
				fail = false
			}
			got, cont, err := runEc2ReplacementSwapPhase(t.Context(), r, row, deps)
			if err != nil {
				t.Fatal(err)
			}
			if tc.pause {
				if cont || got.Phase != core.Ec2ReplacementPhasePaused || got.LastError == nil || !strings.Contains(*got.LastError, "mj ec2 destroy "+newOp+" --region us-east-1") {
					t.Fatalf("pause %+v %v", got, cont)
				}
				return
			}
			if !cont || got.Phase != core.Ec2ReplacementPhaseResumingSessions || !prestaged || calls != 2 {
				t.Fatalf("result %+v cont=%v prestaged=%v reloads=%d", got, cont, prestaged, calls)
			}
			dead := withOwner(r, func(o *runtimeStateOwner) bool { _, ok := o.deadConfiguredEc2Operations[oldKey]; return ok })
			if dead {
				t.Fatal("dead identity survived reload")
			}
			cfg, err := core.ConfigLoadFrom(path)
			if err != nil {
				t.Fatal(err)
			}
			machine := cfg.Machines[core.MachineID(name)].(core.MachineSsh)
			pod := cfg.Targets[name].(core.TargetTemplateSshPodman)
			if *machine.SSH.IdentityFile != newKey || *pod.SSH.IdentityFile != newKey || machine.WorkspacePrefix != "custom-work" || pod.ContainerTemplate.Image != "custom/image" {
				t.Fatalf("config %+v %+v", machine, pod)
			}
		})
	}

	for _, tc := range []struct {
		name           string
		fail, reserved bool
	}{{"cleanup auth failure", true, false}, {"cleanup reserved tombstone", false, true}, {"cleanup removes tombstone", false, false}} {
		t.Run(tc.name, func(t *testing.T) {
			root := core.Ec2RecordsDir()
			oldOp := strings.Repeat("c", 32)
			newOp := strings.Repeat("d", 32)
			dir := filepath.Join(root, oldOp)
			identity := filepath.Join(dir, "id_ed25519")
			t.Cleanup(func() { _ = os.RemoveAll(dir) })
			target := strings.ReplaceAll(tc.name, " ", "-")
			old := controller.Ec2Record{Operation: oldOp, Target: target, Region: "us-east-1", Account: "123", State: controller.Ec2RecordStateActive, ReplacementTombstone: true, InstanceTerminated: true}
			if err := old.Save(root); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(identity, []byte("key"), 0o600); err != nil {
				t.Fatal(err)
			}
			config := filepath.Join(t.TempDir(), "config.toml")
			if err := os.WriteFile(config, []byte("version = 1\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			row := core.Ec2HostReplacementRecord{TargetName: target, ReplacementID: "rep", OldOperation: oldOp, CompletedNewOperation: &newOp, Phase: core.Ec2ReplacementPhaseCleaningOldHost, Account: "123", Region: "us-east-1", StartedAt: "2026-01-01T00:00:00Z", UpdatedAt: "2026-01-01T00:00:00Z"}
			if _, ok, err := store.ClaimEc2HostReplacement(row); err != nil || !ok {
				t.Fatalf("claim %v %v", ok, err)
			}
			timestamps := []string{"2026-01-01T00:00:00Z"}
			updated, ok, err := store.UpdateEc2HostReplacementCAS(target, "rep", row.Phase, func(v *core.Ec2HostReplacementRecord) error { v.ReapTimestamps = timestamps; return nil })
			if err != nil || !ok {
				t.Fatalf("seed %v %v", ok, err)
			}
			row = updated
			if tc.reserved {
				withOwner(r, func(o *runtimeStateOwner) struct{} {
					if o.preSwapAdmissions == nil {
						o.preSwapAdmissions = map[string]int{}
					}
					o.preSwapAdmissions[identity]++
					return struct{}{}
				})
				t.Cleanup(func() {
					withOwner(r, func(o *runtimeStateOwner) struct{} { delete(o.preSwapAdmissions, identity); return struct{}{} })
				})
			}
			var notice string
			ec2ReplacementAWSFixture(t, swapCleanupExecutor{fail: tc.fail})
			deps := ec2SwapCleanDeps{recordsRoot: root, configPath: config, executorFactory: func(context.Context) core.CommandExecutor { return swapCleanupExecutor{fail: tc.fail} }, notify: func(s string) { notice = s }}
			got, err := runEc2ReplacementCleanOldHostPhase(t.Context(), r, row, deps)
			if err != nil || got.Phase != core.Ec2ReplacementPhaseCompleted {
				t.Fatalf("cleanup %+v %v", got, err)
			}
			rec, found, err := controller.LoadEc2Record(root, oldOp)
			if err != nil {
				t.Fatal(err)
			}
			if tc.fail {
				if !found || rec.State != controller.Ec2RecordStateActive || got.LastError == nil || !strings.Contains(*got.LastError, "mj ec2 destroy "+oldOp+" --region us-east-1") {
					t.Fatalf("failure record %+v row %+v", rec, got)
				}
				next := row
				next.OldOperation = newOp
				next.ReplacementID = "next"
				next.Phase = core.Ec2ReplacementPhaseFencing
				next.CompletedNewOperation = nil
				claim, ok, err := store.ClaimEc2HostReplacement(next)
				if err != nil || !ok || !reflect.DeepEqual(claim.ReapTimestamps, timestamps) {
					t.Fatalf("lineage %+v %v %v", claim, ok, err)
				}
				return
			}
			if !strings.Contains(notice, "Replaced Spot host") {
				t.Fatalf("summary %q", notice)
			}
			if !tc.reserved {
				if found {
					t.Fatalf("old directory retained %+v", rec)
				}
				if _, err := os.Stat(dir); !os.IsNotExist(err) {
					t.Fatalf("old directory still exists: %v", err)
				}
				return
			}
			if !found || rec.State != controller.Ec2RecordStateCleanedUp || !rec.ReplacementTombstone {
				t.Fatalf("retained record %+v", rec)
			}
			if _, err := os.Stat(identity); !os.IsNotExist(err) {
				t.Fatalf("key survived: %v", err)
			}
			if err := sweepUnreferencedEc2ReplacementTombstones(r, root); err != nil {
				t.Fatal(err)
			}
			if _, found, err := controller.LoadEc2Record(root, oldOp); err != nil || !found {
				t.Fatalf("reserved record disappeared %v %v", found, err)
			}
			withOwner(r, func(o *runtimeStateOwner) struct{} { delete(o.preSwapAdmissions, identity); return struct{}{} })
			if err := sweepUnreferencedEc2ReplacementTombstones(r, root); err != nil {
				t.Fatal(err)
			}
			if _, found, err := controller.LoadEc2Record(root, oldOp); err != nil || found {
				t.Fatalf("record not swept %v %v", found, err)
			}
		})
	}

	t.Run("old record removed before cleanup", func(t *testing.T) {
		root := t.TempDir()
		op := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
		row := core.Ec2HostReplacementRecord{TargetName: "missing-old", ReplacementID: "rep", OldOperation: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", CompletedNewOperation: &op, Phase: core.Ec2ReplacementPhaseCleaningOldHost, Region: "us-east-1", StartedAt: "2026-01-01T00:00:00Z", UpdatedAt: "2026-01-01T00:00:00Z"}
		if _, ok, err := store.ClaimEc2HostReplacement(row); err != nil || !ok {
			t.Fatalf("claim %v %v", ok, err)
		}
		got, err := runEc2ReplacementCleanOldHostPhase(t.Context(), r, row, ec2SwapCleanDeps{recordsRoot: root, cloudFactory: func(context.Context, core.Ec2HostReplacementRecord) *controller.Ec2Cloud {
			t.Fatal("cloud called for missing old record")
			return nil
		}})
		if err != nil || got.Phase != core.Ec2ReplacementPhaseCompleted {
			t.Fatalf("cleanup %+v %v", got, err)
		}
	})

}

func TestEc2ReplacementUpgradeHandoffDuringCleanAndLock(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	r := testRuntimeState(t)
	root := t.TempDir()
	oldOp := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	newOp := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	row := core.Ec2HostReplacementRecord{TargetName: "box", ReplacementID: "rep", OldOperation: oldOp, CompletedNewOperation: &newOp, Phase: core.Ec2ReplacementPhaseCleaningOldHost, Account: "123", Region: "us-east-1", StartedAt: "2026-01-01T00:00:00Z", UpdatedAt: "2026-01-01T00:00:00Z"}
	rec := controller.Ec2Record{Operation: oldOp, Target: "box", State: controller.Ec2RecordStateActive}
	if err := rec.Save(root); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := store.ClaimEc2HostReplacement(row); err != nil || !ok {
		t.Fatalf("claim %v %v", ok, err)
	}

	started := make(chan struct{})
	var startOnce sync.Once
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, req *http.Request) {
		_, _ = io.Copy(io.Discard, req.Body)
		startOnce.Do(func() { close(started) })
		select {
		case <-req.Context().Done():
		case <-t.Context().Done():
		}
	}))
	ec2ReplacementAWSEndpoint(t, server)
	doneCleanup := make(chan error, 1)
	go func() {
		got, err := runEc2ReplacementCleanOldHostPhase(context.Background(), r, row, ec2SwapCleanDeps{recordsRoot: root})
		if err == nil && got.Phase != core.Ec2ReplacementPhaseCleaningOldHost {
			err = fmt.Errorf("unexpected phase %s", got.Phase)
		}
		doneCleanup <- err
	}()
	select {
	case <-started:
	case err := <-doneCleanup:
		t.Fatalf("cleanup returned before AWS request started: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("AWS request did not start")
	}
	core.UpgradeGate().BeginDraining()
	select {
	case err := <-doneCleanup:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("drain did not cancel running AWS request")
	}
	saved, err := store.LoadEc2HostReplacement("box")
	if err != nil || saved == nil || saved.Phase != core.Ec2ReplacementPhaseCleaningOldHost {
		t.Fatalf("saved cleanup %+v %v", saved, err)
	}
	core.UpgradeGate().ExpireDrainForTest()

	lock, err := controller.Ec2LockTargetContext(t.Context(), root, "box")
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Drop()
	done := make(chan error, 1)
	go func() {
		_, _, err := runEc2ReplacementSwapPhase(context.Background(), r, row, ec2SwapCleanDeps{recordsRoot: root})
		done <- err
	}()
	time.Sleep(100 * time.Millisecond)
	core.UpgradeGate().BeginDraining()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("lock wait did not cancel on drain")
	}
}

func TestEc2ReplacementUpgradeHandoffDuringConfigLock(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	defer core.UpgradeGate().ExpireDrainForTest()
	r := testRuntimeState(t)
	root := t.TempDir()
	config := filepath.Join(root, "config.toml")
	oldOp, newOp := strings.Repeat("a", 32), strings.Repeat("b", 32)
	oldKey := filepath.Join(root, oldOp, "id_ed25519")
	ssh := core.SshConnection{Host: "old", IdentityFile: &oldKey}
	_, _, err := core.ConfigUpdateTo(config, func(c *core.Config) (struct{}, error) {
		c.Machines["box"] = core.MachineSsh{SSH: ssh, WorkspacePrefix: "work"}
		c.Targets["box"] = core.TargetTemplateSshPodman{SSH: ssh, ContainerTemplate: core.ContainerTemplate{Image: "image", PullPolicy: core.ImagePullPolicyAuto, WorkspaceStorage: core.PodmanWorkspaceStoragePodmanVolume{}}}
		return struct{}{}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(config)
	if err != nil {
		t.Fatal(err)
	}
	old := controller.Ec2Record{Operation: oldOp, Target: "box", State: controller.Ec2RecordStateActive}
	if err := old.Save(root); err != nil {
		t.Fatal(err)
	}
	ip, platform := "203.0.113.1", "linux/amd64"
	next := controller.Ec2Record{Operation: newOp, Target: "box", State: controller.Ec2RecordStateActive, HostReady: true, PublicIP: &ip, Platform: &platform}
	if err := next.Save(root); err != nil {
		t.Fatal(err)
	}
	row := core.Ec2HostReplacementRecord{TargetName: "box", ReplacementID: "rep", OldOperation: oldOp, CompletedNewOperation: &newOp, Phase: core.Ec2ReplacementPhaseSwappingTarget, Account: "123", Region: "region", StartedAt: "2026-01-01T00:00:00Z", UpdatedAt: "2026-01-01T00:00:00Z"}
	if _, ok, err := store.ClaimEc2HostReplacement(row); err != nil || !ok {
		t.Fatalf("claim: %v", err)
	}
	lock, err := core.AcquireFileLockBlocking(config + ".lock")
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Drop()
	done := make(chan error, 1)
	go func() {
		got, cont, err := runEc2ReplacementSwapPhase(context.Background(), r, row, ec2SwapCleanDeps{recordsRoot: root, configPath: config})
		if err == nil && (cont || got.Phase != row.Phase) {
			err = fmt.Errorf("unexpected result %+v cont=%v", got, cont)
		}
		done <- err
	}()
	time.Sleep(100 * time.Millisecond)
	for _, label := range core.UpgradeGate().ActiveLabels() {
		if strings.Contains(label, "ec2 spot target swap") {
			t.Fatalf("config lock wait held admission: %v", label)
		}
	}
	core.UpgradeGate().BeginDraining()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("config lock blocked handoff")
	}
	after, err := os.ReadFile(config)
	if err != nil || !reflect.DeepEqual(before, after) {
		t.Fatalf("config changed: %v", err)
	}
	saved, err := store.LoadEc2HostReplacement("box")
	if err != nil || saved == nil || saved.Phase != row.Phase {
		t.Fatalf("row %+v %v", saved, err)
	}
}

func TestEc2ReplacementSwapAndCleanupContinuesPastUnrelatedTombstoneFailure(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	r := testRuntimeState(t)
	root := t.TempDir()
	config := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(config, []byte("version = 1\n"), 0600); err != nil {
		t.Fatal(err)
	}
	oldOp, newOp, badOp, goodOp := strings.Repeat("a", 32), strings.Repeat("b", 32), strings.Repeat("c", 32), strings.Repeat("d", 32)
	old := controller.Ec2Record{Operation: oldOp, Target: "box", Region: "region", Account: "123", State: controller.Ec2RecordStateActive, ReplacementTombstone: true, InstanceTerminated: true}
	if err := old.Save(root); err != nil {
		t.Fatal(err)
	}
	bad := controller.Ec2Record{Operation: badOp, Target: "../bad", State: controller.Ec2RecordStateCleanedUp, ReplacementTombstone: true}
	if err := bad.Save(root); err != nil {
		t.Fatal(err)
	}
	good := controller.Ec2Record{Operation: goodOp, Target: "healthy", State: controller.Ec2RecordStateCleanedUp, ReplacementTombstone: true}
	if err := good.Save(root); err != nil {
		t.Fatal(err)
	}
	row := core.Ec2HostReplacementRecord{TargetName: "box", ReplacementID: "rep", OldOperation: oldOp, CompletedNewOperation: &newOp, Phase: core.Ec2ReplacementPhaseCleaningOldHost, Account: "123", Region: "region", StartedAt: "2026-01-01T00:00:00Z", UpdatedAt: "2026-01-01T00:00:00Z"}
	if _, ok, err := store.ClaimEc2HostReplacement(row); err != nil || !ok {
		t.Fatalf("claim: %v", err)
	}
	notice := ""
	ec2ReplacementAWSFixture(t, swapCleanupExecutor{})
	d := ec2SwapCleanDeps{recordsRoot: root, configPath: config, executorFactory: func(context.Context) core.CommandExecutor { return swapCleanupExecutor{} }, notify: func(msg string) { notice = msg }}
	got, err := runEc2ReplacementCleanOldHostPhase(t.Context(), r, row, d)
	if err != nil || got.Phase != core.Ec2ReplacementPhaseCompleted || !strings.Contains(notice, "Replaced Spot host") {
		t.Fatalf("row %+v notice %q error %v", got, notice, err)
	}
	for _, op := range []string{oldOp, goodOp} {
		if _, err := os.Stat(filepath.Join(root, op)); !os.IsNotExist(err) {
			t.Fatalf("operation %s still exists: %v", op, err)
		}
	}
	next := row
	next.OldOperation = newOp
	next.CompletedNewOperation = nil
	next.ReplacementID = "next"
	next.Phase = core.Ec2ReplacementPhaseFencing
	if _, ok, err := store.ClaimEc2HostReplacement(next); err != nil || !ok {
		t.Fatalf("next claim %v %v", ok, err)
	}
	another := controller.Ec2Record{Operation: strings.Repeat("e", 32), Target: "healthy2", State: controller.Ec2RecordStateCleanedUp, ReplacementTombstone: true}
	if err := another.Save(root); err != nil {
		t.Fatal(err)
	}
	err = sweepUnreferencedEc2ReplacementTombstones(r, root)
	if err == nil || !strings.Contains(err.Error(), badOp) || !strings.Contains(err.Error(), bad.Target) {
		t.Fatalf("sweep error %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, another.Operation)); !os.IsNotExist(err) {
		t.Fatalf("healthy sibling remains: %v", err)
	}
}

func TestEc2LostSessionOnReusedHost(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	root := core.Ec2RecordsDir()
	old, legacy, next := strings.Repeat("a", 32), strings.Repeat("b", 32), strings.Repeat("c", 32)
	newKey := filepath.Join(root, next, "id_ed25519")
	machine := core.MachineID("box")
	ssh := core.SshConnection{Host: "203.0.113.1", IdentityFile: &newKey}
	cfg := core.DefaultConfig()
	cfg.Machines[machine] = core.MachineSsh{SSH: ssh, WorkspacePrefix: "work"}
	cfg.Targets["box"] = core.TargetTemplateSshBare{SSH: ssh, WorkspacePrefix: "work", Permissions: core.PermissionModeGuardian}
	resumeMust(t, cfg.Save())
	record := controller.Ec2Record{Operation: old, Target: "box", Region: "region", Account: "123", State: controller.Ec2RecordStateCleanedUp, InstanceTerminated: true, ReplacementTombstone: true}
	resumeMust(t, record.Save(root))
	bad := filepath.Join(root, strings.Repeat("d", 32))
	resumeMust(t, os.MkdirAll(bad, 0700))
	resumeMust(t, os.WriteFile(filepath.Join(bad, "resources.json"), []byte("bad json"), 0600))
	var ids []string
	for i, op := range []string{old, old, legacy} {
		id := fmt.Sprintf("%032d", i+1)
		session := runtimeTestSession(id, core.DefaultWorkspaceID, core.SessionStateLost)
		session.TargetTemplateID = "box"
		session.MachineID = &machine
		session.SetLastFailure(core.SessionFailureTargetMissing, "missing")
		session.Target = core.TargetLocatorSshBare{Host: ssh.Host, Workspace: "work/" + id}
		key := filepath.Join(root, op, "id_ed25519")
		original := ssh
		original.IdentityFile = &key
		settings := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateSshBare{SSH: original, WorkspacePrefix: "work", Permissions: core.PermissionModeGuardian})
		session.TargetRuntime = &settings
		if i != 0 {
			path := "/work/" + id
			session.ProjectDirectory = &path
		}
		resumeSaveSession(t, &session)
		ids = append(ids, id)
	}
	state, _ := resumeStoreRuntimeWithManager(t, ids...)
	resumeMust(t, state.hydrateDeadConfiguredEc2Operations(t.Context()))
	if term, ok, err := store.LoadEc2TerminatedOperation(old); err != nil || !ok || term.TargetName != "box" {
		t.Fatalf("import: %+v %v", term, err)
	}
	resumeMust(t, os.Remove(filepath.Join(root, old, "resources.json")))
	bin := t.TempDir()
	marker := filepath.Join(bin, "calls")
	t.Setenv("MJ_EC2_UNEXPECTED_CALLS", marker)
	for _, name := range []string{"ssh", "aws"} {
		resumeMust(t, os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\necho \"$*\" >> \"$MJ_EC2_UNEXPECTED_CALLS\"\nexit 1\n"), 0700))
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	for i, id := range ids {
		state.discardLostSession(t.Context(), id)
		got, err := store.ReadDurableSessionRecord(id)
		resumeMust(t, err)
		if (got != nil) != (i == 2) {
			t.Fatalf("wrong discard decision for %s: %v", id, resumeNoticeTexts(state))
		}
	}
	if calls, err := os.ReadFile(marker); !os.IsNotExist(err) {
		t.Fatalf("automatic cleanup contacted host: %s %v", calls, err)
	}
	id := ids[2]
	if !strings.Contains(strings.Join(resumeNoticeTexts(state), " "), "mj destroy --session "+id) {
		t.Fatalf("missing recovery guidance: %v", resumeNoticeTexts(state))
	}
	loaded, err := controller.ControllerLoad()
	resumeMust(t, err)
	resumeMust(t, store.WorkerTestScope(t.Context(), id, func(ctx context.Context) error {
		outcome, err := loaded.ForceDestroySession(ctx, id, core.ProcessExecutor{}, controller.BranchDispositionKeep)
		if len(outcome.Warnings) == 0 {
			t.Error("missing best-effort cleanup warning")
		}
		return err
	}))
	if got, err := store.ReadDurableSessionRecord(id); err != nil || got != nil {
		t.Fatalf("legacy session remains: %v", err)
	}
	if calls, err := os.ReadFile(marker); !os.IsNotExist(err) {
		t.Fatalf("explicit destroy contacted replacement host: %s %v", calls, err)
	}

	// Reusing the same IP with a hand-added non-EC2 key must also refuse contact
	// during both automatic discard and explicit legacy destroy.
	manualKey := filepath.Join(t.TempDir(), "manual_id_ed25519")
	manualSSH := core.SshConnection{Host: ssh.Host, IdentityFile: &manualKey}
	cfg.Machines[machine] = core.MachineSsh{SSH: manualSSH, WorkspacePrefix: "work"}
	cfg.Targets["box"] = core.TargetTemplateSshBare{SSH: manualSSH, WorkspacePrefix: "work", Permissions: core.PermissionModeGuardian}
	resumeMust(t, cfg.Save())
	manualLegacyID := fmt.Sprintf("%032d", 99)
	manualLegacy := runtimeTestSession(manualLegacyID, core.DefaultWorkspaceID, core.SessionStateLost)
	manualLegacy.TargetTemplateID = "box"
	manualLegacy.MachineID = &machine
	manualLegacy.SetLastFailure(core.SessionFailureTargetMissing, "missing")
	manualLegacy.Target = core.TargetLocatorSshBare{Host: ssh.Host, Workspace: "work/" + manualLegacyID}
	legacyKey := filepath.Join(root, legacy, "id_ed25519")
	legacySSH := ssh
	legacySSH.IdentityFile = &legacyKey
	legacySettings := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateSshBare{SSH: legacySSH, WorkspacePrefix: "work", Permissions: core.PermissionModeGuardian})
	manualLegacy.TargetRuntime = &legacySettings
	legacyProject := "/work/" + manualLegacyID
	manualLegacy.ProjectDirectory = &legacyProject
	resumeSaveSession(t, &manualLegacy)
	loaded, err = controller.ControllerLoad()
	resumeMust(t, err)
	resumeMust(t, store.WorkerTestScope(t.Context(), manualLegacyID, func(ctx context.Context) error {
		outcome, err := loaded.ForceDestroySession(ctx, manualLegacyID, core.ProcessExecutor{}, controller.BranchDispositionKeep)
		if len(outcome.Warnings) == 0 {
			t.Error("missing best-effort cleanup warning for non-EC2 reused host")
		}
		return err
	}))
	if got, err := store.ReadDurableSessionRecord(manualLegacyID); err != nil || got != nil {
		t.Fatalf("legacy session on non-EC2 reused host remains: %v", err)
	}
	if calls, err := os.ReadFile(marker); !os.IsNotExist(err) {
		t.Fatalf("explicit destroy contacted non-EC2 replacement host: %s %v", calls, err)
	}
}
