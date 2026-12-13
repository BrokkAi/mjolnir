package daemon

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

type imdsFixtureExecutor struct {
	core.ProcessExecutor
	ctx       context.Context
	calls     chan string
	responses chan int
}

func (e *imdsFixtureExecutor) Execute(cmd *core.CommandSpec) (core.CommandOutput, error) {
	args := strings.Join(cmd.Args, " ")
	if cmd.Program != "ssh" || !strings.Contains(args, "169.254.169.254") || !strings.Contains(args, "BatchMode=yes") {
		return core.CommandOutput{}, fmt.Errorf("unexpected probe %s %s", cmd.Program, args)
	}
	select {
	case e.calls <- args:
	case <-e.ctx.Done():
		return core.CommandOutput{}, e.ctx.Err()
	}
	select {
	case status := <-e.responses:
		return core.CommandOutput{Status: status, Stdout: []byte(`{"action":"terminate"}`), Stderr: []byte("fixture transport failure")}, nil
	case <-e.ctx.Done():
		return core.CommandOutput{}, e.ctx.Err()
	}
}
func TestEc2ImdsWatcherFlushWakeAndSwap(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	t.Setenv("MJ_CONFIG_DIR", t.TempDir())
	defer core.UpgradeGate().ExpireDrainForTest()
	root := core.Ec2RecordsDir()
	op1, op2 := strings.Repeat("a", 32), strings.Repeat("b", 32)
	id := "i-old"
	rec := controller.Ec2Record{Operation: op1, Target: "spot", Region: "region", Account: "123", InstanceID: &id, State: controller.Ec2RecordStateActive, Spot: true, AutoReplace: true, LaunchSpec: &controller.Ec2LaunchSpec{Runtime: "podman"}}
	if err := rec.Save(root); err != nil {
		t.Fatal(err)
	}
	cfg := core.DefaultConfig()
	key := filepath.Join(root, op1, "id_ed25519")
	ssh := core.SshConnection{Host: "example", IdentityFile: &key}
	cfg.Machines["spot"] = core.MachineSsh{SSH: ssh, WorkspacePrefix: "work"}
	cfg.Targets["spot"] = core.TargetTemplateSshPodman{SSH: ssh, ContainerTemplate: core.ContainerTemplate{Image: "image", PullPolicy: core.ImagePullPolicyAuto, WorkspaceStorage: core.PodmanWorkspaceStoragePodmanVolume{}}}
	if err := cfg.Save(); err != nil {
		t.Fatal(err)
	}
	session := runtimeTestSession("session", core.DefaultWorkspaceID, core.SessionStateRunning)
	session.TargetTemplateID = "spot"
	session.Target = core.TargetLocatorSshBare{Host: "example", Workspace: "/work/session"}
	rt := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateLocalBare{})
	rt.Connection = core.TargetConnectionSsh{SSH: ssh}
	session.TargetRuntime = &rt
	if err := store.SaveSession(&session); err != nil {
		t.Fatal(err)
	}
	r := testRuntimeStateLoadingTheStore(t)
	calls := make(chan string, 10)
	responses := make(chan int, 10)
	flush := make(chan string, 20)
	notices := make(chan string, 10)
	wakes := make(chan bool, 10)
	s := newEc2ReplacementServiceWithConfig(r, t.Context(), ec2ReplacementServiceConfig{imdsRetryDelay: 10 * time.Millisecond, imdsFlushInterval: 20 * time.Millisecond, imdsFallbackWakeDelay: 45 * time.Millisecond, imdsExecutorFactory: func(ctx context.Context) core.CommandExecutor {
		return &imdsFixtureExecutor{ctx: ctx, calls: calls, responses: responses}
	}, triggerLiveSync: func(_ context.Context, id, trigger string) bool { flush <- id + ":" + trigger; return true }, notify: func(msg string) { notices <- msg }})
	s.wakes.stop()
	s.wakes = newEc2ReplacementWakes(s.ctx, time.Hour, func(_ context.Context, _ string, hint bool) { wakes <- hint })
	r.setEc2ReplacementService(s)
	defer func() { r.setEc2ReplacementService(nil); s.stop() }()
	s.ensureImdsWatcher("spot", op1)
	receiveCall := func() {
		t.Helper()
		select {
		case <-calls:
		case <-time.After(3 * time.Second):
			t.Fatal("missing IMDS probe")
		}
	}
	receiveCall()
	responses <- 75
	receiveCall()
	retryStarted := time.Now()
	responses <- 76
	select {
	case notice := <-notices:
		if !strings.Contains(notice, "monitoring failed for spot") || !strings.Contains(notice, "exit 76: fixture transport failure") {
			t.Fatalf("failure notice %s", notice)
		}
	case <-time.After(time.Second):
		t.Fatal("missing failure notice")
	}
	receiveCall()
	if time.Since(retryStarted) < s.cfg.imdsRetryDelay {
		t.Fatal("IMDS retry ignored its delay")
	}
	responses <- 76
	receiveCall()
	select {
	case notice := <-notices:
		t.Fatalf("duplicate failure: %s", notice)
	default:
	}
	responses <- 75
	select {
	case notice := <-notices:
		if !strings.Contains(notice, "monitoring resumed for spot") {
			t.Fatalf("recovery notice %s", notice)
		}
	case <-time.After(time.Second):
		t.Fatal("missing recovery notice")
	}
	receiveCall()
	configBytes, err := os.ReadFile(core.ConfigPath())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(core.ConfigPath(), []byte("invalid = ["), 0600); err != nil {
		t.Fatal(err)
	}
	responses <- 75
	time.Sleep(50 * time.Millisecond)
	select {
	case <-calls:
		t.Fatal("probed while config was corrupt")
	default:
	}
	if err := os.WriteFile(core.ConfigPath(), configBytes, 0600); err != nil {
		t.Fatal(err)
	}
	receiveCall()
	responses <- 0
	for range 2 {
		select {
		case got := <-flush:
			if got != "session:ec2_spot_interruption" {
				t.Fatalf("flush %s", got)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("missing mirror flush")
		}
	}
	select {
	case notice := <-notices:
		if !strings.Contains(notice, "Spot interruption notice") {
			t.Fatal(notice)
		}
	case <-time.After(time.Second):
		t.Fatal("missing notice")
	}
	r.NotifySessionUnreachable("session")
	select {
	case hint := <-wakes:
		if !hint {
			t.Fatal("unreachable did not bypass debounce")
		}
	case <-time.After(time.Second):
		t.Fatal("missing immediate wake")
	}
	select {
	case hint := <-wakes:
		if !hint {
			t.Fatal("fallback lacked hint")
		}
	case <-time.After(time.Second):
		t.Fatal("missing fallback wake")
	}
	// A restarted watcher for the same operation keeps the original fallback clock.
	s.stopImdsWatcher("spot")
	for len(wakes) > 0 {
		<-wakes
	}
	s.ensureImdsWatcher("spot", op1)
	receiveCall()
	responses <- 0
	select {
	case hint := <-wakes:
		if !hint {
			t.Fatal("restarted watcher lost fallback hint")
		}
	case <-time.After(time.Second):
		t.Fatal("restarted watcher reset fallback clock")
	}
	key2 := filepath.Join(root, op2, "id_ed25519")
	ssh.IdentityFile = &key2
	cfg.Machines["spot"] = core.MachineSsh{SSH: ssh, WorkspacePrefix: "work"}
	target := cfg.Targets["spot"].(core.TargetTemplateSshPodman)
	target.SSH = ssh
	cfg.Targets["spot"] = target
	if err := cfg.Save(); err != nil {
		t.Fatal(err)
	}
	rec.Operation = op2
	if err := rec.Save(root); err != nil {
		t.Fatal(err)
	}
	rt.Connection = core.TargetConnectionSsh{SSH: ssh}
	session.TargetRuntime = &rt
	if err := store.SaveSession(&session); err != nil {
		t.Fatal(err)
	}
	withOwner(r, func(o *runtimeStateOwner) struct{} {
		o.controllerField.Config = cfg
		o.controllerField.State.Sessions.Insert(session.ID, session)
		return struct{}{}
	})
	// Drain previous fallback wake before observing the new operation.
	for len(wakes) > 0 {
		<-wakes
	}
	s.ensureImdsWatcher("spot", op2)
	receiveCall()
	if s.isInterruptionNoticed(op2) {
		t.Fatal("notice leaked to new operation")
	}
	r.NotifySessionUnreachable("session")
	select {
	case <-wakes:
		t.Fatal("new operation bypassed debounce")
	case <-time.After(30 * time.Millisecond):
	}
	core.UpgradeGate().BeginDraining()
	pollDaemonTest(t, 3*time.Second, "IMDS watcher drain", func() bool { s.mu.Lock(); defer s.mu.Unlock(); return s.imdsWatchers["spot"] == nil })
	select {
	case extra := <-notices:
		t.Fatalf("duplicate notice: %s", extra)
	default:
	}
}

func TestEc2ImdsWatcherEligibilityAndStop(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	t.Setenv("MJ_CONFIG_DIR", t.TempDir())
	root := core.Ec2RecordsDir()
	op := strings.Repeat("a", 32)
	id := "i-1"
	key := filepath.Join(root, op, "id_ed25519")
	ssh := core.SshConnection{Host: "example", IdentityFile: &key}
	cfg := core.DefaultConfig()
	cfg.Machines["spot"] = core.MachineSsh{SSH: ssh, WorkspacePrefix: "work"}
	cfg.Targets["spot"] = core.TargetTemplateSshPodman{SSH: ssh, ContainerTemplate: core.ContainerTemplate{Image: "image", PullPolicy: core.ImagePullPolicyAuto, WorkspaceStorage: core.PodmanWorkspaceStoragePodmanVolume{}}}
	if err := cfg.Save(); err != nil {
		t.Fatal(err)
	}
	rec := controller.Ec2Record{Operation: op, Target: "spot", Region: "region", Account: "123", InstanceID: &id, State: controller.Ec2RecordStateActive, Spot: true, AutoReplace: true, LaunchSpec: &controller.Ec2LaunchSpec{Runtime: "podman"}}
	if err := rec.Save(root); err != nil {
		t.Fatal(err)
	}
	r := testRuntimeState(t)
	calls := make(chan string, 3)
	responses := make(chan int)
	s := newEc2ReplacementServiceWithConfig(r, t.Context(), ec2ReplacementServiceConfig{imdsExecutorFactory: func(ctx context.Context) core.CommandExecutor {
		return &imdsFixtureExecutor{ctx: ctx, calls: calls, responses: responses}
	}})
	defer s.stop()
	runAndExit := func() {
		t.Helper()
		s.ensureImdsWatcher("spot", op)
		pollDaemonTest(t, 3*time.Second, "ineligible IMDS watcher exit", func() bool { s.mu.Lock(); defer s.mu.Unlock(); return s.imdsWatchers["spot"] == nil })
		select {
		case <-calls:
			t.Fatal("ineligible watcher ran SSH")
		default:
		}
	}
	runAndExit()
	session := runtimeTestSession("session", core.DefaultWorkspaceID, core.SessionStateRunning)
	session.Target = core.TargetLocatorSshBare{Host: "example", Workspace: "/work/session"}
	rt := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateLocalBare{})
	rt.Connection = core.TargetConnectionSsh{SSH: ssh}
	session.TargetRuntime = &rt
	if err := store.SaveSession(&session); err != nil {
		t.Fatal(err)
	}
	rec.AutoReplace = false
	if err := rec.Save(root); err != nil {
		t.Fatal(err)
	}
	runAndExit()
	rec.AutoReplace = true
	if err := rec.Save(root); err != nil {
		t.Fatal(err)
	}
	row := core.Ec2HostReplacementRecord{TargetName: "spot", ReplacementID: "r", OldOperation: strings.Repeat("f", 32), Phase: core.Ec2ReplacementPhaseFencing, StartedAt: "2026-01-01T00:00:00Z", UpdatedAt: "2026-01-01T00:00:00Z"}
	if _, ok, err := store.ClaimEc2HostReplacement(row); err != nil || !ok {
		t.Fatalf("claim %v", err)
	}
	runAndExit()
	if _, ok, err := store.UpdateEc2HostReplacementCAS("spot", "r", row.Phase, func(r *core.Ec2HostReplacementRecord) error { r.Phase = core.Ec2ReplacementPhaseCompleted; return nil }); err != nil || !ok {
		t.Fatalf("complete %v", err)
	}
	s.ensureImdsWatcher("spot", op)
	select {
	case <-calls:
	case <-time.After(3 * time.Second):
		t.Fatal("eligible watcher did not run")
	}
	done := make(chan struct{})
	go func() { s.stop(); close(done) }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("stop did not cancel SSH watcher")
	}
}

func TestEc2ImdsFallbackRetriesAfterDisconnectUntilClaimOrSuppression(t *testing.T) {
	for _, stopReason := range []string{"suppressed", "claimed"} {
		t.Run(stopReason, func(t *testing.T) {
			if !inIsolatedParkedTest(t) {
				return
			}
			installIsolatedWriter(t)
			t.Setenv("MJ_CONFIG_DIR", t.TempDir())
			root := core.Ec2RecordsDir()
			op := strings.Repeat("a", 32)
			id := "i-1"
			key := filepath.Join(root, op, "id_ed25519")
			ssh := core.SshConnection{Host: "example", IdentityFile: &key}
			cfg := core.DefaultConfig()
			cfg.Machines["spot"] = core.MachineSsh{SSH: ssh, WorkspacePrefix: "work"}
			cfg.Targets["spot"] = core.TargetTemplateSshPodman{SSH: ssh, ContainerTemplate: core.ContainerTemplate{Image: "image", PullPolicy: core.ImagePullPolicyAuto, WorkspaceStorage: core.PodmanWorkspaceStoragePodmanVolume{}}}
			if err := cfg.Save(); err != nil {
				t.Fatal(err)
			}
			rec := controller.Ec2Record{Operation: op, Target: "spot", Region: "region", Account: "123", InstanceID: &id, State: controller.Ec2RecordStateActive, Spot: true, AutoReplace: true, LaunchSpec: &controller.Ec2LaunchSpec{Runtime: "podman"}}
			if err := rec.Save(root); err != nil {
				t.Fatal(err)
			}
			session := runtimeTestSession("session", core.DefaultWorkspaceID, core.SessionStateRunning)
			session.Target = core.TargetLocatorSshBare{Host: "example", Workspace: "/work/session"}
			rt := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateLocalBare{})
			rt.Connection = core.TargetConnectionSsh{SSH: ssh}
			session.TargetRuntime = &rt
			if err := store.SaveSession(&session); err != nil {
				t.Fatal(err)
			}
			r := testRuntimeState(t)
			calls := make(chan string, 2)
			responses := make(chan int, 2)
			wakes := make(chan bool, 10)
			s := newEc2ReplacementServiceWithConfig(r, t.Context(), ec2ReplacementServiceConfig{imdsRetryDelay: 5 * time.Millisecond, imdsFlushInterval: 15 * time.Millisecond, imdsFallbackWakeDelay: 10 * time.Millisecond, imdsExecutorFactory: func(ctx context.Context) core.CommandExecutor {
				return &imdsFixtureExecutor{ctx: ctx, calls: calls, responses: responses}
			}, triggerLiveSync: func(context.Context, string, string) bool { return true }, notify: func(string) {}})
			s.wakes.stop()
			s.wakes = newEc2ReplacementWakes(s.ctx, time.Hour, func(_ context.Context, _ string, hint bool) { wakes <- hint })
			defer s.stop()
			s.ensureImdsWatcher("spot", op)
			select {
			case <-calls:
			case <-time.After(3 * time.Second):
				t.Fatal("missing IMDS probe")
			}
			responses <- 0
			pollDaemonTest(t, 3*time.Second, "interruption noticed", func() bool { return s.isInterruptionNoticed(op) })
			session.State = core.SessionStateDisconnected
			if err := store.SaveSession(&session); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				select {
				case hint := <-wakes:
					if !hint {
						t.Fatal("fallback wake lacked hint")
					}
				case <-time.After(3 * time.Second):
					t.Fatal("fallback stopped after disconnect")
				}
			}
			if stopReason == "suppressed" {
				s.mu.Lock()
				s.suppressed[op] = struct{}{}
				s.mu.Unlock()
			} else {
				row := core.Ec2HostReplacementRecord{TargetName: "spot", ReplacementID: "r", OldOperation: op, Phase: core.Ec2ReplacementPhaseFencing, StartedAt: "2026-01-01T00:00:00Z", UpdatedAt: "2026-01-01T00:00:00Z"}
				if _, ok, err := store.ClaimEc2HostReplacement(row); err != nil || !ok {
					t.Fatalf("claim %v", err)
				}
			}
			pollDaemonTest(t, 3*time.Second, "fallback watcher stop", func() bool { s.mu.Lock(); defer s.mu.Unlock(); return s.imdsWatchers["spot"] == nil })
		})
	}
}
