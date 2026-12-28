package daemon

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

type imdsFixtureExecutor struct {
	detail string
	action string
	core.ProcessExecutor
	ctx       context.Context
	calls     chan string
	responses chan int
}

func (e *imdsFixtureExecutor) Execute(cmd *core.CommandSpec) (core.CommandOutput, error) {
	args := strings.Join(cmd.Args, " ")
	if cmd.Program != "ssh" || !strings.Contains(args, "169.254.169.254") || !strings.Contains(args, "BatchMode=yes") || strings.Count(args, "--noproxy") != 3 || strings.Count(ec2ImdsWatchScript, "--noproxy '*'") != 3 {
		return core.CommandOutput{}, fmt.Errorf("unexpected probe %s %s", cmd.Program, args)
	}
	select {
	case e.calls <- args:
	case <-e.ctx.Done():
		return core.CommandOutput{}, e.ctx.Err()
	}
	select {
	case status := <-e.responses:
		action := e.action
		if action == "" {
			action = "terminate"
		}
		detail := e.detail
		if detail == "" {
			detail = fmt.Sprintf(`{"action":%q}`, action)
		}
		return core.CommandOutput{Status: status, Stdout: []byte(detail), Stderr: []byte("fixture transport failure")}, nil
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
	r := testRuntimeStateFollowingStore(t)
	calls := make(chan string, 10)
	responses := make(chan int, 10)
	flush := make(chan string, 20)
	notices := make(chan string, 10)
	wakes := make(chan bool, 10)
	s := newEc2ReplacementServiceWithConfig(r, t.Context(), ec2ReplacementServiceConfig{imdsRetryDelay: 10 * time.Millisecond, imdsFlushInterval: 20 * time.Millisecond, imdsFallbackWakeDelay: 45 * time.Millisecond, imdsExecutorFactory: func(ctx context.Context) core.CommandExecutor {
		return &imdsFixtureExecutor{ctx: ctx, calls: calls, responses: responses}
	}, triggerLiveSync: func(_ context.Context, id, trigger string) bool { flush <- id + ":" + trigger; return true }, notify: func(msg string) { notices <- msg }})
	s.wakes.stop()
	s.wakes = newEc2ReplacementWakes(s.ctx, time.Hour, func(ctx context.Context, _ string, hint bool) {
		select {
		case wakes <- hint:
		case <-ctx.Done():
		}
	})
	const hook = "ec2_imds_eligibility_error"
	dir := t.TempDir()
	t.Setenv("MJ_TEST_HOOK", hook)
	t.Setenv("MJ_CHAOS_ISOLATED", "1")
	t.Setenv("MJ_TEST_HOOK_DIR", dir)
	core.EnableTestHooks()
	release := filepath.Join(dir, hook+".continue")
	r.setEc2ReplacementService(s)
	defer func() { r.setEc2ReplacementService(nil); s.stop() }()
	defer func() { _ = os.WriteFile(release, nil, 0600) }()
	s.ensureImdsWatcher(op1)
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
	// Hold the watcher at its first failed eligibility check. A fixed sleep
	// can miss the check entirely or let retries race the config restore.
	if err := core.AtomicWrite(core.ConfigPath(), []byte("invalid = [")); err != nil {
		t.Fatal(err)
	}
	responses <- 75
	pollDaemonTest(t, 5*time.Second, "invalid IMDS config", func() bool {
		select {
		case <-calls:
			t.Fatal("probed while config was corrupt")
		default:
		}
		_, err := os.Stat(filepath.Join(dir, hook+".reached"))
		return err == nil
	})
	if err := cfg.Save(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(release, nil, 0600); err != nil {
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
	select {
	case hint := <-wakes:
		if !hint || !s.hasPreprovisionNotice(op1) {
			t.Fatal("terminate did not pre-provision")
		}
	case <-time.After(time.Second):
		t.Fatal("missing notice wake")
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
	s.stopImdsWatcher(op1)
	for len(wakes) > 0 {
		<-wakes
	}
	s.ensureImdsWatcher(op1)
	// Resume the flush loop directly even when SSH no longer responds.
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
	s.stopImdsWatcher(op1)
	s.ensureImdsWatcher(op2)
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
	// A lapsed upgrade drain must leave the read-only IMDS watcher running;
	// actual daemon shutdown cancels it through the service context.
	core.UpgradeGate().BeginDraining()
	core.UpgradeGate().ExpireDrainForTest()
	responses <- 75
	receiveCall()
	s.stop()
	s.mu.Lock()
	remaining := s.imdsWatchers[op2]
	s.mu.Unlock()
	if remaining != nil {
		t.Fatal("watcher remained after service stop")
	}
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
	followActiveTestStore(t, r)
	calls := make(chan string, 3)
	responses := make(chan int)
	s := newEc2ReplacementServiceWithConfig(r, t.Context(), ec2ReplacementServiceConfig{imdsExecutorFactory: func(ctx context.Context) core.CommandExecutor {
		return &imdsFixtureExecutor{ctx: ctx, calls: calls, responses: responses}
	}})
	defer s.stop()
	runAndExit := func() {
		t.Helper()
		s.ensureImdsWatcher(op)
		pollDaemonTest(t, 3*time.Second, "ineligible IMDS watcher exit", func() bool {
			s.mu.Lock()
			defer s.mu.Unlock()
			return s.imdsWatchers[op] == nil
		})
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
	s.ensureImdsWatcher(op)
	select {
	case <-calls:
	case <-time.After(3 * time.Second):
		t.Fatal("non-auto-replace Spot host was not watched")
	}
	s.stopImdsWatcher(op)
	for len(calls) > 0 {
		<-calls
	}
	rec.AutoReplace = true
	if err := rec.Save(root); err != nil {
		t.Fatal(err)
	}
	row := core.Ec2HostReplacementRecord{TargetName: "spot", ReplacementID: "r", OldOperation: op, Phase: core.Ec2ReplacementPhaseFencing, StartedAt: "2026-01-01T00:00:00Z", UpdatedAt: "2026-01-01T00:00:00Z"}
	if _, ok, err := store.ClaimEc2HostReplacement(row); err != nil || !ok {
		t.Fatalf("claim %v", err)
	}
	runAndExit()
	if _, ok, err := store.UpdateEc2HostReplacementCAS("spot", "r", row.Phase, func(r *core.Ec2HostReplacementRecord) error {
		r.Phase = core.Ec2ReplacementPhaseCompleted
		r.OldOperation = strings.Repeat("f", 32)
		return nil
	}); err != nil || !ok {
		t.Fatalf("complete %v", err)
	}
	s.ensureImdsWatcher(op)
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
			followActiveTestStore(t, r)
			calls := make(chan string, 2)
			responses := make(chan int, 2)
			wakes := make(chan bool, 10)
			s := newEc2ReplacementServiceWithConfig(r, t.Context(), ec2ReplacementServiceConfig{imdsRetryDelay: 5 * time.Millisecond, imdsFlushInterval: 15 * time.Millisecond, imdsFallbackWakeDelay: 10 * time.Millisecond, imdsExecutorFactory: func(ctx context.Context) core.CommandExecutor {
				return &imdsFixtureExecutor{ctx: ctx, calls: calls, responses: responses}
			}, triggerLiveSync: func(context.Context, string, string) bool { return true }, notify: func(string) {}})
			s.wakes.stop()
			s.wakes = newEc2ReplacementWakes(s.ctx, time.Hour, func(ctx context.Context, _ string, hint bool) {
				select {
				case wakes <- hint:
				case <-ctx.Done():
				}
			})
			defer s.stop()
			s.ensureImdsWatcher(op)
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
			pollDaemonTest(t, 3*time.Second, "fallback watcher stop", func() bool {
				s.mu.Lock()
				defer s.mu.Unlock()
				return s.imdsWatchers[op] == nil
			})
		})
	}
}

// ec2ParkedConfirmExecutor answers DescribeInstances from an atomic state so
// the test goroutine can flip AWS from running to Spot-terminated without
// racing the httptest handler goroutine that runs it.
type ec2ParkedConfirmExecutor struct {
	terminated atomic.Bool
	describes  atomic.Int32
	core.ProcessExecutor
}

func (e *ec2ParkedConfirmExecutor) Execute(cmd *core.CommandSpec) (core.CommandOutput, error) {
	for _, arg := range cmd.Args {
		if arg != "describe-instances" {
			continue
		}
		e.describes.Add(1)
		if e.terminated.Load() {
			return core.CommandOutput{Stdout: []byte(`{"Reservations":[{"Instances":[{"InstanceId":"i-1","State":{"Name":"terminated"},"StateReason":{"Code":"Server.SpotInstanceTermination"}}]}]}`)}, nil
		}
		return core.CommandOutput{Stdout: []byte(`{"Reservations":[{"Instances":[{"InstanceId":"i-1","State":{"Name":"running"}}]}]}`)}, nil
	}
	return core.CommandOutput{}, fmt.Errorf("unexpected AWS command %v", cmd.Args)
}

func TestEc2ImdsParkedOnlyWatcherEligibilityAndStop(t *testing.T) {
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
	session := runtimeTestSession("session", core.DefaultWorkspaceID, core.SessionStateParked)
	session.Target = core.TargetLocatorSshBare{Host: "example", Workspace: "/work/session"}
	rt := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateLocalBare{})
	rt.Connection = core.TargetConnectionSsh{SSH: ssh}
	session.TargetRuntime = &rt
	if err := store.SaveSession(&session); err != nil {
		t.Fatal(err)
	}
	r := testRuntimeState(t)
	followActiveTestStore(t, r)
	calls := make(chan string, 10)
	responses := make(chan int, 10)
	flushes := make(chan string, 10)
	notices := make(chan string, 10)
	wakes := make(chan bool, 20)
	s := newEc2ReplacementServiceWithConfig(r, t.Context(), ec2ReplacementServiceConfig{imdsRetryDelay: 10 * time.Millisecond, imdsFlushInterval: 15 * time.Millisecond, imdsFallbackWakeDelay: 10 * time.Millisecond, imdsExecutorFactory: func(ctx context.Context) core.CommandExecutor {
		return &imdsFixtureExecutor{ctx: ctx, calls: calls, responses: responses}
	}, triggerLiveSync: func(_ context.Context, id, trigger string) bool { flushes <- id + ":" + trigger; return true }, notify: func(msg string) { notices <- msg }})
	s.wakes.stop()
	s.wakes = newEc2ReplacementWakes(s.ctx, time.Hour, func(ctx context.Context, _ string, hint bool) {
		select {
		case wakes <- hint:
		case <-ctx.Done():
		}
	})
	defer s.stop()
	// Parked-only keeps the watcher eligible but contributes no live session
	// to mirror-flush (its worker tree is stopped; durable state is current).
	if target, ok, err := s.imdsEligible(t.Context(), op); err != nil || !ok || len(target.sessions) != 0 {
		t.Fatalf("parked eligibility: ok=%v sessions=%v err=%v", ok, target.sessions, err)
	}
	receiveCall := func() {
		t.Helper()
		select {
		case <-calls:
		case <-time.After(3 * time.Second):
			t.Fatal("parked-only host was not probed over IMDS")
		}
	}
	s.ensureImdsWatcher(op)
	receiveCall()
	responses <- 75
	receiveCall()
	// A parked-only host has nothing live to flush, so a probe failure stays
	// silent instead of emitting the live-session failure notice, but still
	// wakes replacement with a hint so AWS can confirm an already-reclaimed VM.
	responses <- 76
	select {
	case hint := <-wakes:
		if !hint {
			t.Fatal("parked-only probe failure wake lacked hint")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("parked-only probe failure did not wake replacement")
	}
	receiveCall()
	responses <- 75
	receiveCall()
	select {
	case notice := <-notices:
		t.Fatalf("parked-only probe failure raised a notice: %s", notice)
	case <-time.After(50 * time.Millisecond):
	}
	responses <- 0
	pollDaemonTest(t, 3*time.Second, "parked interruption noticed", func() bool { return s.isInterruptionNoticed(op) })
	for range 2 {
		select {
		case hint := <-wakes:
			if !hint {
				t.Fatal("parked fallback wake lacked hint")
			}
		case <-time.After(3 * time.Second):
			t.Fatal("parked-only fallback stopped waking replacement")
		}
	}
	select {
	case flushed := <-flushes:
		t.Fatalf("parked session was mirror-flushed: %s", flushed)
	default:
	}
	row := core.Ec2HostReplacementRecord{TargetName: "spot", ReplacementID: "r", OldOperation: op, Phase: core.Ec2ReplacementPhaseFencing, StartedAt: "2026-01-01T00:00:00Z", UpdatedAt: "2026-01-01T00:00:00Z"}
	if _, ok, err := store.ClaimEc2HostReplacement(row); err != nil || !ok {
		t.Fatalf("claim %v", err)
	}
	pollDaemonTest(t, 3*time.Second, "parked watcher stop on fencing", func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.imdsWatchers[op] == nil
	})
	select {
	case flushed := <-flushes:
		t.Fatalf("parked session was mirror-flushed: %s", flushed)
	default:
	}
}

func TestEc2ImdsParkedOnlyFallbackConfirmsWithoutPreprovision(t *testing.T) {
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
	rec := controller.Ec2Record{Operation: op, Target: "spot", Region: "region", Account: "123", InstanceID: &id, State: controller.Ec2RecordStateActive, Spot: true, AutoReplace: true, LaunchSpec: &controller.Ec2LaunchSpec{Runtime: "podman", InstanceTypes: []string{"m5"}, Zones: []string{"z1", "z2"}, CreatedZone: "z1"}}
	if err := rec.Save(root); err != nil {
		t.Fatal(err)
	}
	session := runtimeTestSession("session", core.DefaultWorkspaceID, core.SessionStateParked)
	session.Target = core.TargetLocatorSshBare{Host: "example", Workspace: "/work/session"}
	rt := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateLocalBare{})
	rt.Connection = core.TargetConnectionSsh{SSH: ssh}
	session.TargetRuntime = &rt
	if err := store.SaveSession(&session); err != nil {
		t.Fatal(err)
	}
	r := testRuntimeState(t)
	followActiveTestStore(t, r)
	awsExec := &ec2ParkedConfirmExecutor{}
	ec2ReplacementAWSFixture(t, awsExec)
	calls := make(chan string, 10)
	responses := make(chan int, 10)
	flushes := make(chan string, 10)
	wakes := make(chan bool, 20)
	s := newEc2ReplacementServiceWithConfig(r, t.Context(), ec2ReplacementServiceConfig{imdsRetryDelay: 5 * time.Millisecond, imdsFlushInterval: 15 * time.Millisecond, imdsFallbackWakeDelay: 10 * time.Millisecond, imdsExecutorFactory: func(ctx context.Context) core.CommandExecutor {
		return &imdsFixtureExecutor{ctx: ctx, calls: calls, responses: responses}
	}, executorFactory: func(context.Context) core.CommandExecutor { return awsExec }, isAttached: func(context.Context, string) (bool, error) { return false, nil }, triggerLiveSync: func(_ context.Context, id, trigger string) bool { flushes <- id + ":" + trigger; return true }, notify: func(string) {}})
	s.wakes.stop()
	s.wakes = newEc2ReplacementWakes(s.ctx, time.Hour, func(ctx context.Context, _ string, hint bool) {
		select {
		case wakes <- hint:
		case <-ctx.Done():
		}
	})
	defer s.stop()
	s.ensureImdsWatcher(op)
	select {
	case <-calls:
	case <-time.After(3 * time.Second):
		t.Fatal("missing IMDS probe")
	}
	responses <- 0
	pollDaemonTest(t, 3*time.Second, "parked interruption noticed", func() bool {
		return s.isInterruptionNoticed(op) && s.hasPreprovisionNotice(op)
	})
	for range 2 {
		select {
		case hint := <-wakes:
			if !hint {
				t.Fatal("parked wake lacked hint")
			}
		case <-time.After(3 * time.Second):
			t.Fatal("parked-only fallback stopped waking replacement")
		}
	}
	// The hint wake runs AWS confirmation, but a parked-only host must not
	// build a speculative standby: no Preprovisioning row while AWS reports
	// the instance still running, and no claim-side 15s recheck either —
	// polling comes from the IMDS fallback wakes above.
	var scheduled atomic.Int32
	d := s.claimEIPDeps()
	d.scheduleRecheck = func(string, time.Duration) { scheduled.Add(1) }
	got, err := claimEc2HostReplacement(t.Context(), r, op, true, d)
	if err != nil || got.Claimed {
		t.Fatalf("unconfirmed claim: %+v %v", got, err)
	}
	if awsExec.describes.Load() == 0 {
		t.Fatal("hint wake did not run AWS confirmation")
	}
	if scheduled.Load() != 0 {
		t.Fatal("parked-only NotTerminated scheduled a claim-side recheck")
	}
	if row, err := store.LoadEc2HostReplacement("spot"); err != nil || row != nil {
		t.Fatalf("speculative row while unconfirmed: %+v %v", row, err)
	}
	awsExec.terminated.Store(true)
	got, err = claimEc2HostReplacement(t.Context(), r, op, true, d)
	if err != nil || !got.Claimed || got.Row.Phase != core.Ec2ReplacementPhaseFencing {
		t.Fatalf("confirmed claim: %+v %v", got, err)
	}
	if row, err := store.LoadEc2HostReplacement("spot"); err != nil || row == nil || row.Phase != core.Ec2ReplacementPhaseFencing {
		t.Fatalf("stored row: %+v %v", row, err)
	}
	pollDaemonTest(t, 3*time.Second, "parked watcher stop on fencing", func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.imdsWatchers[op] == nil
	})
	select {
	case flushed := <-flushes:
		t.Fatalf("parked session was mirror-flushed: %s", flushed)
	default:
	}
}

type imdsRound2Fixture struct {
	root, oldOp, newOp string
	session            core.SessionRecord
	runtime            *RuntimeState
	calls              chan string
	responses          chan int
}

func newImdsRound2Fixture(t *testing.T) imdsRound2Fixture {
	t.Helper()
	installIsolatedWriter(t)
	t.Setenv("MJ_CONFIG_DIR", t.TempDir())
	root := core.Ec2RecordsDir()
	oldOp, newOp := strings.Repeat("a", 32), strings.Repeat("b", 32)
	id := "i-new"
	key := filepath.Join(root, newOp, "id_ed25519")
	ssh := core.SshConnection{Host: "example", IdentityFile: &key}
	cfg := core.DefaultConfig()
	cfg.Machines["spot"] = core.MachineSsh{SSH: ssh, WorkspacePrefix: "work"}
	cfg.Targets["spot"] = core.TargetTemplateSshPodman{SSH: ssh, ContainerTemplate: core.ContainerTemplate{Image: "image", PullPolicy: core.ImagePullPolicyAuto, WorkspaceStorage: core.PodmanWorkspaceStoragePodmanVolume{}}}
	if err := cfg.Save(); err != nil {
		t.Fatal(err)
	}
	rec := controller.Ec2Record{Operation: newOp, Target: "spot", Region: "region", Account: "123", InstanceID: &id, State: controller.Ec2RecordStateActive, Spot: true, AutoReplace: true, LaunchSpec: &controller.Ec2LaunchSpec{Runtime: "podman"}}
	if err := rec.Save(root); err != nil {
		t.Fatal(err)
	}
	session := runtimeTestSession("session", core.DefaultWorkspaceID, core.SessionStateRunning)
	session.Target = core.TargetLocatorSshBare{Host: "example", Workspace: "/work/session"}
	session.TargetTemplateID = "spot"
	rt := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateLocalBare{})
	rt.Connection = core.TargetConnectionSsh{SSH: ssh}
	session.TargetRuntime = &rt
	runtime := testRuntimeState(t)
	followActiveTestStore(t, runtime)
	return imdsRound2Fixture{root: root, oldOp: oldOp, newOp: newOp, session: session, runtime: runtime, calls: make(chan string, 10), responses: make(chan int, 10)}
}
func (f imdsRound2Fixture) config() ec2ReplacementServiceConfig {
	return ec2ReplacementServiceConfig{imdsRetryDelay: 10 * time.Millisecond, imdsFlushInterval: 20 * time.Millisecond, imdsFallbackWakeDelay: time.Hour, imdsExecutorFactory: func(ctx context.Context) core.CommandExecutor {
		return &imdsFixtureExecutor{ctx: ctx, calls: f.calls, responses: f.responses}
	}}
}
func (f imdsRound2Fixture) waitProbe(t *testing.T) {
	t.Helper()
	select {
	case <-f.calls:
	case <-time.After(5 * time.Second):
		t.Fatal("missing IMDS probe")
	}
}
func TestEc2ImdsNewOperationDuringReplacementAndAfterCleanup(t *testing.T) {
	for _, phase := range []core.Ec2HostReplacementPhase{core.Ec2ReplacementPhaseResumingSessions, core.Ec2ReplacementPhaseCleaningOldHost} {
		t.Run(string(phase), func(t *testing.T) {
			if !inIsolatedParkedTest(t) {
				return
			}
			f := newImdsRound2Fixture(t)
			if err := store.SaveSession(&f.session); err != nil {
				t.Fatal(err)
			}
			row := core.Ec2HostReplacementRecord{TargetName: "spot", ReplacementID: "r", OldOperation: f.oldOp, CompletedNewOperation: &f.newOp, Phase: phase, StartedAt: "2026-01-01T00:00:00Z", UpdatedAt: "2026-01-01T00:00:00Z"}
			if _, ok, err := store.ClaimEc2HostReplacement(row); err != nil || !ok {
				t.Fatalf("claim: %v", err)
			}
			s := newEc2ReplacementServiceWithConfig(f.runtime, t.Context(), f.config())
			defer s.stop()
			s.wakes.stop()
			s.wakes = newEc2ReplacementWakes(s.ctx, time.Hour, func(context.Context, string, bool) {})
			if err := s.runStartupRecovery(t.Context()); err != nil {
				t.Fatal(err)
			}
			f.waitProbe(t)
			s.stopImdsWatcher(f.oldOp)
			s.mu.Lock()
			watcher := s.imdsWatchers[f.newOp]
			s.mu.Unlock()
			if watcher == nil || watcher.operation != f.newOp {
				t.Fatal("old operation cancelled new watcher")
			}
			f.responses <- 75
			f.waitProbe(t)
		})
	}
	t.Run("cleanup rearms", func(t *testing.T) {
		if !inIsolatedParkedTest(t) {
			return
		}
		f := newImdsRound2Fixture(t)
		if err := store.SaveSession(&f.session); err != nil {
			t.Fatal(err)
		}
		row := core.Ec2HostReplacementRecord{TargetName: "spot", ReplacementID: "r", OldOperation: f.oldOp, CompletedNewOperation: &f.newOp, Phase: core.Ec2ReplacementPhaseCleaningOldHost, StartedAt: "2026-01-01T00:00:00Z", UpdatedAt: "2026-01-01T00:00:00Z"}
		if _, ok, err := store.ClaimEc2HostReplacement(row); err != nil || !ok {
			t.Fatalf("claim %v", err)
		}
		c := f.config()
		c.notify = func(string) {}
		s := newEc2ReplacementServiceWithConfig(f.runtime, t.Context(), c)
		defer s.stop()
		s.runOperation(t.Context(), f.oldOp, false)
		saved, err := store.LoadEc2HostReplacement("spot")
		if err != nil || saved == nil || saved.Phase != core.Ec2ReplacementPhaseCompleted {
			t.Fatalf("row %+v %v", saved, err)
		}
		f.waitProbe(t)
	})
}

func TestEc2ImdsFlushFailureNoticeAndRetry(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	f := newImdsRound2Fixture(t)
	if err := store.SaveSession(&f.session); err != nil {
		t.Fatal(err)
	}
	var attempts atomic.Int32
	notices := make(chan string, 10)
	succeeded := make(chan struct{}, 1)
	c := f.config()
	c.notify = func(msg string) { notices <- msg }
	c.triggerLiveSync = func(context.Context, string, string) bool {
		if attempts.Add(1) <= 2 {
			return false
		}
		select {
		case succeeded <- struct{}{}:
		default:
		}
		return true
	}
	s := newEc2ReplacementServiceWithConfig(f.runtime, t.Context(), c)
	defer s.stop()
	s.ensureImdsWatcher(f.newOp)
	f.waitProbe(t)
	f.responses <- 0
	select {
	case <-succeeded:
	case <-time.After(5 * time.Second):
		t.Fatal("flush did not recover")
	}
	s.stopImdsWatcher(f.newOp)
	count := 0
	for len(notices) > 0 {
		notice := <-notices
		if strings.Contains(notice, "Could not queue pre-termination mirror flush") {
			count++
			if !strings.Contains(notice, "session") || !strings.Contains(notice, "spot") {
				t.Fatalf("notice %s", notice)
			}
		}
	}
	if count != 1 || attempts.Load() < 3 {
		t.Fatalf("notices=%d attempts=%d", count, attempts.Load())
	}
}

func TestEc2ImdsReconnectDuringIneligibleExitRechecks(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	f := newImdsRound2Fixture(t)
	hookDir := t.TempDir()
	t.Setenv("MJ_TEST_HOOK", "ec2_imds_ineligible")
	t.Setenv("MJ_CHAOS_ISOLATED", "1")
	t.Setenv("MJ_TEST_HOOK_DIR", hookDir)
	core.EnableTestHooks()
	c := f.config()
	s := newEc2ReplacementServiceWithConfig(f.runtime, t.Context(), c)
	defer s.stop()
	continuePath := filepath.Join(hookDir, "ec2_imds_ineligible.continue")
	defer func() { _ = os.WriteFile(continuePath, []byte("continue"), 0600) }()
	s.ensureImdsWatcher(f.newOp)
	pollDaemonTest(t, 5*time.Second, "ineligible watcher hook", func() bool {
		_, err := os.Stat(filepath.Join(hookDir, "ec2_imds_ineligible.reached"))
		return err == nil
	})
	s.mu.Lock()
	original := s.imdsWatchers[f.newOp]
	s.mu.Unlock()
	if original == nil {
		t.Fatal("watcher absent")
	}
	if err := store.SaveSession(&f.session); err != nil {
		t.Fatal(err)
	}
	s.ensureImdsWatcher(f.newOp)
	if err := os.WriteFile(continuePath, []byte("continue"), 0600); err != nil {
		t.Fatal(err)
	}
	f.waitProbe(t)
	s.mu.Lock()
	current := s.imdsWatchers[f.newOp]
	s.mu.Unlock()
	if current != original {
		t.Fatal("original watcher did not recheck")
	}
}

func TestEc2ImdsWatcherStalledFlushDoesNotBlockOtherSessionsOrFallbackWake(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	f := newImdsRound2Fixture(t)
	for _, id := range []string{"stalled", "healthy"} {
		session := f.session
		session.ID = id
		session.Target = core.TargetLocatorSshBare{Host: "example", Workspace: "/work/" + id}
		if err := store.SaveSession(&session); err != nil {
			t.Fatal(err)
		}
	}
	notices := make(chan string, 20)
	healthy := make(chan bool, 20)
	firstStarted := make(chan struct{})
	firstDone := make(chan struct{})
	thirdStarted := make(chan struct{})
	wakes := make(chan bool, 20)
	var attempts atomic.Int32
	c := f.config()
	c.imdsFlushInterval = 2 * time.Second
	c.imdsFallbackWakeDelay = 500 * time.Millisecond
	c.notify = func(msg string) { notices <- msg }
	c.triggerLiveSync = func(ctx context.Context, id, trigger string) bool {
		if id == "healthy" {
			stalledAlreadyDone := false
			select {
			case <-firstDone:
				stalledAlreadyDone = true
			default:
			}
			select {
			case healthy <- stalledAlreadyDone:
			default:
			}
			return true
		}
		switch attempts.Add(1) {
		case 1:
			close(firstStarted)
			<-ctx.Done()
			close(firstDone)
			return false
		case 2:
			return true
		case 3:
			close(thirdStarted)
			<-ctx.Done()
			return false
		default:
			<-ctx.Done()
			return false
		}
	}
	s := newEc2ReplacementServiceWithConfig(f.runtime, t.Context(), c)
	s.wakes.stop()
	s.wakes = newEc2ReplacementWakes(s.ctx, time.Hour, func(ctx context.Context, _ string, hint bool) {
		select {
		case wakes <- hint:
		case <-ctx.Done():
		}
	})
	defer s.stop()
	s.ensureImdsWatcher(f.newOp)
	f.waitProbe(t)
	f.responses <- 0
	select {
	case <-firstStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("stalled dispatch did not start")
	}
	select {
	case late := <-healthy:
		if late {
			t.Fatal("healthy dispatch waited for stalled dispatch")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("healthy dispatch did not start")
	}
	select {
	case hint := <-wakes:
		if !hint {
			t.Fatal("fallback wake lacked hint")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("stalled dispatch delayed fallback")
	}
	select {
	case <-thirdStarted:
	case <-time.After(6 * time.Second):
		t.Fatal("retry did not reach cancellation round")
	}
	done := make(chan struct{})
	go func() { s.stop(); close(done) }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("watcher did not stop after cancellation")
	}
	stalledNotices := 0
	for len(notices) > 0 {
		notice := <-notices
		if strings.Contains(notice, "Could not queue pre-termination mirror flush") {
			if strings.Contains(notice, "healthy") {
				t.Fatalf("healthy reported failure: %s", notice)
			}
			if strings.Contains(notice, "stalled") {
				stalledNotices++
			}
		}
	}
	if stalledNotices != 1 {
		t.Fatalf("wanted one stalled notice, got %d", stalledNotices)
	}
}

func TestEc2ImdsStaleEnsureDoesNotCancelCurrentWatcher(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	f := newImdsRound2Fixture(t)
	if err := store.SaveSession(&f.session); err != nil {
		t.Fatal(err)
	}
	s := newEc2ReplacementServiceWithConfig(f.runtime, t.Context(), f.config())
	defer s.stop()
	s.ensureImdsWatcher(f.newOp)
	f.waitProbe(t)
	currentKey := f.newOp
	staleKey := f.oldOp
	s.mu.Lock()
	current := s.imdsWatchers[currentKey]
	s.mu.Unlock()
	if current == nil {
		t.Fatal("missing current watcher")
	}
	s.ensureImdsWatcher(f.oldOp)
	pollDaemonTest(t, 3*time.Second, "stale watcher exit", func() bool { s.mu.Lock(); defer s.mu.Unlock(); return s.imdsWatchers[staleKey] == nil })
	s.mu.Lock()
	still := s.imdsWatchers[currentKey]
	s.mu.Unlock()
	if still != current {
		t.Fatal("stale ensure cancelled current watcher")
	}
	f.responses <- 75
	f.waitProbe(t)
	s.mu.Lock()
	still = s.imdsWatchers[currentKey]
	s.mu.Unlock()
	if still != current {
		t.Fatal("current watcher did not continue")
	}
}

func TestEc2ImdsReenableTargetRearmsWatcherWithoutReconnect(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	f := newImdsRound2Fixture(t)
	if err := store.SaveSession(&f.session); err != nil {
		t.Fatal(err)
	}
	r := testRuntimeStateFollowingStore(t)
	s := newEc2ReplacementServiceWithConfig(r, t.Context(), f.config())
	defer s.stop()
	s.ensureImdsWatcher(f.newOp)
	f.waitProbe(t)
	key := f.newOp
	for _, path := range []string{"reload", "install"} {
		t.Run(path, func(t *testing.T) {
			update := func(disabled bool) {
				t.Helper()
				cfg, _, err := core.ConfigUpdate(func(c *core.Config) (struct{}, error) {
					if disabled {
						c.DisabledTargets["spot"] = struct{}{}
					} else {
						delete(c.DisabledTargets, "spot")
					}
					return struct{}{}, nil
				})
				if err != nil {
					t.Fatal(err)
				}
				if path == "reload" {
					if err := r.ReloadController(t.Context()); err != nil {
						t.Fatal(err)
					}
				} else {
					withOwner(r, func(o *runtimeStateOwner) struct{} { o.installConfig(cfg); return struct{}{} })
				}
			}
			update(true)
			f.responses <- 75
			pollDaemonTest(t, 5*time.Second, "disabled watcher exit", func() bool { s.mu.Lock(); defer s.mu.Unlock(); return s.imdsWatchers[key] == nil })
			update(false)
			f.waitProbe(t)
			record, err := store.ReadDurableSessionRecord(f.session.ID)
			if err != nil || record == nil || record.State != core.SessionStateRunning {
				t.Fatalf("session changed: %+v %v", record, err)
			}
		})
	}
}

func TestEc2ImdsWatcherWithoutAutoReplaceFlushesWithoutReplacementWake(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	f := newImdsRound2Fixture(t)
	if err := store.SaveSession(&f.session); err != nil {
		t.Fatal(err)
	}
	record, found, err := controller.LoadEc2Record(f.root, f.newOp)
	if err != nil || !found {
		t.Fatalf("load EC2 record: %v", err)
	}
	record.AutoReplace = false
	if err := record.Save(f.root); err != nil {
		t.Fatal(err)
	}
	r := testRuntimeStateFollowingStore(t)
	flushes := make(chan string, 20)
	wakes := make(chan bool, 20)
	cfg := f.config()
	cfg.imdsFlushInterval = 10 * time.Millisecond
	cfg.imdsFallbackWakeDelay = 30 * time.Millisecond
	cfg.triggerLiveSync = func(_ context.Context, id, trigger string) bool {
		flushes <- id + ":" + trigger
		return true
	}
	s := newEc2ReplacementServiceWithConfig(r, t.Context(), cfg)
	s.wakes.stop()
	s.wakes = newEc2ReplacementWakes(s.ctx, time.Hour, func(ctx context.Context, _ string, hint bool) {
		select {
		case wakes <- hint:
		case <-ctx.Done():
		}
	})
	r.setEc2ReplacementService(s)
	defer func() { r.setEc2ReplacementService(nil); s.stop() }()
	s.ensureImdsWatcher(f.newOp)
	f.waitProbe(t)
	f.responses <- 0
	for range 2 {
		select {
		case got := <-flushes:
			if got != "session:ec2_spot_interruption" {
				t.Fatalf("flush = %s", got)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("non-auto-replace host did not flush")
		}
	}
	r.NotifySessionUnreachable(f.session.ID)
	select {
	case hint := <-wakes:
		t.Fatalf("non-auto-replace host woke replacement: %t", hint)
	case <-time.After(100 * time.Millisecond):
	}
	record.AutoReplace = true
	if err := record.Save(f.root); err != nil {
		t.Fatal(err)
	}
	r.NotifySessionUnreachable(f.session.ID)
	select {
	case hint := <-wakes:
		if !hint {
			t.Fatal("re-enabled replacement wake lacked hint")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("re-enabling auto-replace did not wake replacement")
	}
}

func TestEc2ImdsStartupWithoutAutoReplaceNoticeAndDisconnect(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	f := newImdsRound2Fixture(t)
	if err := store.SaveSession(&f.session); err != nil {
		t.Fatal(err)
	}
	record, found, err := controller.LoadEc2Record(f.root, f.newOp)
	if err != nil || !found {
		t.Fatalf("load record: %v", err)
	}
	record.AutoReplace = false
	if err := record.Save(f.root); err != nil {
		t.Fatal(err)
	}
	notices := make(chan string, 10)
	cfg := f.config()
	cfg.notify = func(msg string) { notices <- msg }
	s := newEc2ReplacementServiceWithConfig(testRuntimeStateFollowingStore(t), t.Context(), cfg)
	defer s.stop()
	if err := s.runStartupRecovery(t.Context()); err != nil {
		t.Fatal(err)
	}
	f.waitProbe(t)
	f.responses <- 76
	select {
	case notice := <-notices:
		if !strings.Contains(notice, "pre-termination mirror and keep flushes may not run") {
			t.Fatalf("failure notice: %s", notice)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("missing failure notice")
	}
	f.waitProbe(t)
	f.responses <- 75
	select {
	case notice := <-notices:
		if !strings.Contains(notice, "monitoring resumed") {
			t.Fatalf("recovery notice: %s", notice)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("missing recovery notice")
	}
	f.waitProbe(t)
	f.session.State = core.SessionStateDisconnected
	if err := store.SaveSession(&f.session); err != nil {
		t.Fatal(err)
	}
	f.responses <- 75
	pollDaemonTest(t, 3*time.Second, "disconnected watcher exit", func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.imdsWatchers[f.newOp] == nil
	})
}

func TestEc2ImdsNitroSpotFlushWithoutReplacement(t *testing.T) {
	for _, mode := range []string{"ensure", "reconcile", "startup"} {
		t.Run(mode, func(t *testing.T) {
			if !inIsolatedParkedTest(t) {
				return
			}
			f := newImdsRound2Fixture(t)
			cfg, err := core.ConfigLoadFrom(core.ConfigPath())
			if err != nil {
				t.Fatal(err)
			}
			podman := cfg.Targets["spot"].(core.TargetTemplateSshPodman)
			cfg.Targets["spot"] = core.TargetTemplateSshNitro{SSH: podman.SSH, ContainerTemplate: podman.ContainerTemplate}
			if err := cfg.Save(); err != nil {
				t.Fatal(err)
			}
			rec, found, err := controller.LoadEc2Record(f.root, f.newOp)
			if err != nil || !found {
				t.Fatal(err)
			}
			rec.LaunchSpec.Runtime = controller.Ec2Runtime("nitro")
			rec.AutoReplace = true
			if err := rec.Save(f.root); err != nil {
				t.Fatal(err)
			}
			if err := store.SaveSession(&f.session); err != nil {
				t.Fatal(err)
			}
			r := testRuntimeStateFollowingStore(t)
			flush := make(chan string, 100)
			wakes := make(chan bool, 10)
			serviceCfg := f.config()
			serviceCfg.imdsFlushInterval = 10 * time.Millisecond
			serviceCfg.imdsFallbackWakeDelay = 20 * time.Millisecond
			serviceCfg.triggerLiveSync = func(_ context.Context, id, trigger string) bool { flush <- id + ":" + trigger; return true }
			s := newEc2ReplacementServiceWithConfig(r, t.Context(), serviceCfg)
			s.wakes.stop()
			s.wakes = newEc2ReplacementWakes(s.ctx, time.Hour, func(ctx context.Context, _ string, hint bool) {
				select {
				case wakes <- hint:
				case <-ctx.Done():
				}
			})
			r.setEc2ReplacementService(s)
			defer func() { r.setEc2ReplacementService(nil); s.stop() }()
			switch mode {
			case "ensure":
				s.ensureImdsWatcher(f.newOp)
			case "reconcile":
				s.reconcileImdsWatchers(t.Context())
			case "startup":
				if err := s.runStartupRecovery(t.Context()); err != nil {
					t.Fatal(err)
				}
			}
			f.waitProbe(t)
			f.responses <- 0
			select {
			case got := <-flush:
				if got != "session:ec2_spot_interruption" {
					t.Fatal(got)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("no keep flush")
			}
			r.NotifySessionUnreachable(f.session.ID)
			s.wakeImdsReplacement(f.newOp)
			select {
			case <-wakes:
				t.Fatal("nitro woke automatic replacement")
			case <-time.After(100 * time.Millisecond):
			}
			f.session.State = core.SessionStateDisconnected
			if err := store.SaveSession(&f.session); err != nil {
				t.Fatal(err)
			}
			pollDaemonTest(t, 3*time.Second, "disconnected nitro watcher exit", func() bool {
				s.mu.Lock()
				defer s.mu.Unlock()
				return s.imdsWatchers[f.newOp] == nil
			})
		})
	}
}

// The watcher talks to the machine that runs the key's runtime, even when a
// machine sorting first holds the same key and runs nothing.
func TestEc2ReplacementImdsMonitorsDifferentlyNamedRuntime(t *testing.T) {
	for _, tc := range []struct {
		name               string
		disable, sharedKey bool
	}{
		{name: "removed", disable: false},
		{name: "disabled", disable: true},
		{name: "removed beside a machine sharing the key", sharedKey: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if !inIsolatedParkedTest(t) {
				return
			}
			f := newImdsRound2Fixture(t)
			cfg, err := core.ConfigLoadFrom(core.ConfigPath())
			if err != nil {
				t.Fatal(err)
			}
			podman := cfg.Targets["spot"].(core.TargetTemplateSshPodman)
			cfg.Targets["spot-alt"] = podman
			if tc.disable {
				if cfg.DisabledTargets == nil {
					cfg.DisabledTargets = map[string]struct{}{}
				}
				cfg.DisabledTargets["spot"] = struct{}{}
			} else {
				delete(cfg.Targets, "spot")
			}
			if tc.sharedKey {
				shared := cfg.Machines["spot"].(core.MachineSsh)
				shared.SSH.Host = "shared.example"
				cfg.Machines["aaa-shared"] = shared
			}
			if err := cfg.Save(); err != nil {
				t.Fatal(err)
			}
			f.session.TargetTemplateID = "spot-alt"
			if err := store.SaveSession(&f.session); err != nil {
				t.Fatal(err)
			}
			r := testRuntimeStateFollowingStore(t)
			flush := make(chan string, 100)
			wakes := make(chan bool, 10)
			serviceCfg := f.config()
			serviceCfg.imdsFlushInterval = 10 * time.Millisecond
			serviceCfg.imdsFallbackWakeDelay = 20 * time.Millisecond
			serviceCfg.triggerLiveSync = func(_ context.Context, id, trigger string) bool { flush <- id + ":" + trigger; return true }
			s := newEc2ReplacementServiceWithConfig(r, t.Context(), serviceCfg)
			s.wakes.stop()
			s.wakes = newEc2ReplacementWakes(s.ctx, time.Hour, func(ctx context.Context, _ string, hint bool) {
				select {
				case wakes <- hint:
				case <-ctx.Done():
				}
			})
			r.setEc2ReplacementService(s)
			defer func() { r.setEc2ReplacementService(nil); s.stop() }()

			s.reconcileImdsWatchers(t.Context())
			f.waitProbe(t)
			f.responses <- 0
			select {
			case got := <-flush:
				if got != "session:ec2_spot_interruption" {
					t.Fatal(got)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("no pre-termination flush for differently named runtime")
			}
			s.wakeImdsReplacement(f.newOp)
			select {
			case <-wakes:
				t.Fatal("woke auto-replacement for disabled/removed same-named target")
			case <-time.After(100 * time.Millisecond):
			}
			f.session.State = core.SessionStateDisconnected
			if err := store.SaveSession(&f.session); err != nil {
				t.Fatal(err)
			}
			pollDaemonTest(t, 3*time.Second, "disconnected alt-runtime watcher exit", func() bool {
				s.mu.Lock()
				defer s.mu.Unlock()
				return s.imdsWatchers[f.newOp] == nil
			})
		})
	}
}

// A key under the records root whose directory is no operation ID names no
// record, so reconciliation starts no watcher for it; one would retry its
// unreadable record forever.
func TestEc2ImdsReconcileSkipsAKeyOutsideAnOperationDirectory(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	f := newImdsRound2Fixture(t)
	cfg, err := core.ConfigLoadFrom(core.ConfigPath())
	if err != nil {
		t.Fatal(err)
	}
	malformedKey := filepath.Join(f.root, "not-an-operation", "id_ed25519")
	malformed := core.SshConnection{Host: "malformed.example", IdentityFile: &malformedKey}
	cfg.Machines["malformed"] = core.MachineSsh{SSH: malformed, WorkspacePrefix: "work"}
	cfg.Targets["malformed"] = core.TargetTemplateSshPodman{SSH: malformed, ContainerTemplate: core.ContainerTemplate{Image: "image", PullPolicy: core.ImagePullPolicyAuto, WorkspaceStorage: core.PodmanWorkspaceStoragePodmanVolume{}}}
	if err := cfg.Save(); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveSession(&f.session); err != nil {
		t.Fatal(err)
	}
	r := testRuntimeStateFollowingStore(t)
	s := newEc2ReplacementServiceWithConfig(r, t.Context(), f.config())
	r.setEc2ReplacementService(s)
	defer func() { r.setEc2ReplacementService(nil); s.stop() }()

	s.reconcileImdsWatchers(t.Context())
	s.mu.Lock()
	_, malformedWatched := s.imdsWatchers["not-an-operation"]
	_, hostWatched := s.imdsWatchers[f.newOp]
	s.mu.Unlock()
	if malformedWatched || !hostWatched {
		t.Fatalf("watchers: malformed %v, managed host %v; want only the managed host", malformedWatched, hostWatched)
	}
}

func TestEc2ImdsOtherActionsOnlyFlush(t *testing.T) {
	for _, action := range []string{"stop", "hibernate"} {
		t.Run(action, func(t *testing.T) {
			if !inIsolatedParkedTest(t) {
				return
			}
			f := newImdsRound2Fixture(t)
			if err := store.SaveSession(&f.session); err != nil {
				t.Fatal(err)
			}
			c := f.config()
			c.imdsExecutorFactory = func(ctx context.Context) core.CommandExecutor {
				return &imdsFixtureExecutor{ctx: ctx, calls: f.calls, responses: f.responses, action: action}
			}
			var flushed atomic.Bool
			c.triggerLiveSync = func(context.Context, string, string) bool { flushed.Store(true); return true }
			s := newEc2ReplacementServiceWithConfig(f.runtime, t.Context(), c)
			defer s.stop()
			s.ensureImdsWatcher(f.newOp)
			f.waitProbe(t)
			f.responses <- 0
			pollDaemonTest(t, 3*time.Second, "flush", flushed.Load)
			if s.hasPreprovisionNotice(f.newOp) {
				t.Fatalf("pre-provisioned on %s", action)
			}
		})
	}
}

func TestEc2ImdsExpiredNoticeDoesNotRelaunch(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	f := newImdsRound2Fixture(t)
	if err := store.SaveSession(&f.session); err != nil {
		t.Fatal(err)
	}
	c := f.config()
	notices := []string{
		`{"action":"terminate","time":"2026-01-01T00:00:00Z"}`,
		`{"time":"2026-01-01T00:00:00Z", "action":"terminate"}`,
		`{"action":"terminate","time":"2026-01-01T01:00:00Z"}`,
	}
	var index atomic.Int32
	c.imdsExecutorFactory = func(ctx context.Context) core.CommandExecutor {
		return &imdsFixtureExecutor{ctx: ctx, calls: f.calls, responses: f.responses, detail: notices[index.Add(1)-1]}
	}
	var flushes atomic.Int32
	c.triggerLiveSync = func(context.Context, string, string) bool { flushes.Add(1); return true }
	s := newEc2ReplacementServiceWithConfig(f.runtime, t.Context(), c)
	s.wakes.stop()
	wakes := make(chan struct{}, 3)
	s.wakes = newEc2ReplacementWakes(s.ctx, time.Hour, func(context.Context, string, bool) { wakes <- struct{}{} })
	defer s.stop()
	s.ensureImdsWatcher(f.newOp)
	expectWake := func() {
		t.Helper()
		select {
		case <-wakes:
		case <-time.After(3 * time.Second):
			t.Fatal("no pre-provision wake")
		}
		if !s.hasPreprovisionNotice(f.newOp) {
			t.Fatal("missing terminate notice")
		}
	}
	f.waitProbe(t)
	f.responses <- 0
	expectWake()
	s.finishPreprovisionNotice(f.newOp, core.Ec2ReplacementPhasePreprovisionAborted)
	flushesBefore := flushes.Load()
	f.waitProbe(t)
	f.responses <- 0
	select {
	case <-wakes:
	case <-time.After(3 * time.Second):
		t.Fatal("aborted notice stopped confirmation wake")
	}
	if s.hasPreprovisionNotice(f.newOp) {
		t.Fatal("replayed expired notice as speculative pre-provision")
	}
	f.waitProbe(t)
	if flushes.Load() <= flushesBefore {
		t.Fatal("aborted notice stopped flushing recovery mirrors")
	}
	f.responses <- 0
	expectWake()
}

func TestEc2ImdsParkedOnlyExpiredNoticeDoesNotSpeculateOnWake(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	t.Setenv("MJ_CONFIG_DIR", t.TempDir())
	root := core.Ec2RecordsDir()
	op := strings.Repeat("c", 32)
	id := "i-1"
	key := filepath.Join(root, op, "id_ed25519")
	ssh := core.SshConnection{Host: "example", IdentityFile: &key}
	cfg := core.DefaultConfig()
	cfg.Machines["spot"] = core.MachineSsh{SSH: ssh, WorkspacePrefix: "work"}
	cfg.Targets["spot"] = core.TargetTemplateSshPodman{SSH: ssh, ContainerTemplate: core.ContainerTemplate{Image: "image", PullPolicy: core.ImagePullPolicyAuto, WorkspaceStorage: core.PodmanWorkspaceStoragePodmanVolume{}}}
	if err := cfg.Save(); err != nil {
		t.Fatal(err)
	}
	rec := controller.Ec2Record{
		Operation: op, Target: "spot", Region: "region", Account: "123", InstanceID: &id,
		State: controller.Ec2RecordStateActive, Spot: true, AutoReplace: true,
		LaunchSpec: &controller.Ec2LaunchSpec{Runtime: "podman", Zones: []string{"region-a", "region-b"}, CreatedZone: "region-a", InstanceTypes: []string{"t3.large"}},
	}
	if err := rec.Save(root); err != nil {
		t.Fatal(err)
	}
	session := runtimeTestSession("parked-expire-session", core.DefaultWorkspaceID, core.SessionStateParked)
	session.Target = core.TargetLocatorSshBare{Host: "example", Workspace: "/work/parked-expire-session"}
	rt := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateLocalBare{})
	rt.Connection = core.TargetConnectionSsh{SSH: ssh}
	session.TargetRuntime = &rt
	if err := store.SaveSession(&session); err != nil {
		t.Fatal(err)
	}
	r := testRuntimeState(t)
	followActiveTestStore(t, r)
	calls := make(chan string, 6)
	responses := make(chan int, 6)
	wakes := make(chan bool, 10)
	awsExec := &ec2ParkedConfirmExecutor{}
	ec2ReplacementAWSFixture(t, awsExec)
	var nowUnix atomic.Int64
	nowUnix.Store(time.Date(2026, 12, 24, 15, 0, 0, 0, time.UTC).UnixNano())
	nowFunc := func() time.Time { return time.Unix(0, nowUnix.Load()).UTC() }
	advance := func(d time.Duration) { nowUnix.Add(int64(d)) }
	notices := []string{
		`{"action":"terminate","time":"2026-12-24T15:02:00Z"}`,
		`{"action":"terminate","time":"2026-12-24T15:02:00Z"}`,
		`{"action":"terminate","time":"2026-12-24T17:02:00Z"}`,
	}
	var noticeIdx atomic.Int32
	s := newEc2ReplacementServiceWithConfig(r, t.Context(), ec2ReplacementServiceConfig{
		imdsRetryDelay:            5 * time.Millisecond,
		imdsFlushInterval:         15 * time.Millisecond,
		imdsFallbackWakeDelay:     10 * time.Millisecond,
		preprovisionNoticeTimeout: 5 * time.Minute,
		nowFunc:                   nowFunc,
		imdsExecutorFactory: func(ctx context.Context) core.CommandExecutor {
			idx := int(noticeIdx.Add(1) - 1)
			detail := notices[len(notices)-1]
			if idx < len(notices) {
				detail = notices[idx]
			}
			return &imdsFixtureExecutor{ctx: ctx, calls: calls, responses: responses, detail: detail}
		},
		triggerLiveSync: func(context.Context, string, string) bool { return true },
		executorFactory: func(context.Context) core.CommandExecutor { return awsExec },
		isAttached:      func(context.Context, string) (bool, error) { return false, nil },
		notify:          func(string) {},
	})
	s.wakes.stop()
	s.wakes = newEc2ReplacementWakes(s.ctx, time.Hour, func(ctx context.Context, _ string, hint bool) {
		select {
		case wakes <- hint:
		case <-ctx.Done():
		}
	})
	defer s.stop()
	s.ensureImdsWatcher(op)
	select {
	case <-calls:
	case <-time.After(3 * time.Second):
		t.Fatal("missing initial IMDS probe")
	}
	responses <- 0
	pollDaemonTest(t, 3*time.Second, "parked notice recorded", func() bool {
		return s.isInterruptionNoticed(op) && s.hasPreprovisionNotice(op)
	})
	// Advance past the notice timeout while AWS keeps the instance running,
	// then wake the session to Running. The stale unclaimed notice must not
	// launch a paid speculative standby, and the watcher must return to IMDS
	// probing so a genuinely new notice is still detected.
	advance(6 * time.Minute)
	if s.hasPreprovisionNotice(op) {
		t.Fatal("expired unclaimed notice still reports preprovision eligibility")
	}
	session.State = core.SessionStateRunning
	if err := store.SaveSession(&session); err != nil {
		t.Fatal(err)
	}
	d := s.claimEIPDeps()
	got, err := claimEc2HostReplacement(t.Context(), r, op, true, d)
	if err != nil || got.Claimed {
		t.Fatalf("stale notice claimed replacement: %+v %v", got, err)
	}
	if row, err := store.LoadEc2HostReplacement("spot"); err != nil || row != nil {
		t.Fatalf("stale notice created speculative row: %+v %v", row, err)
	}
	// The watcher should expire the unclaimed notice and re-probe IMDS.
	select {
	case <-calls:
	case <-time.After(3 * time.Second):
		t.Fatal("watcher did not return to IMDS probing after unclaimed notice expired")
	}
	// Same stale notice stays suppressed for speculation.
	responses <- 0
	select {
	case <-calls:
	case <-time.After(3 * time.Second):
		t.Fatal("watcher did not re-probe after suppressed stale notice")
	}
	if s.hasPreprovisionNotice(op) {
		t.Fatal("replayed stale notice re-enabled speculative pre-provision")
	}
	// A genuinely new notice is accepted again, and real termination still
	// fences directly once no fresh speculative notice is active.
	responses <- 0
	pollDaemonTest(t, 3*time.Second, "new notice accepted", func() bool {
		return s.isInterruptionNoticed(op) && s.hasPreprovisionNotice(op)
	})
	advance(6 * time.Minute)
	if s.hasPreprovisionNotice(op) {
		t.Fatal("second notice did not expire")
	}
	awsExec.terminated.Store(true)
	got, err = claimEc2HostReplacement(t.Context(), r, op, true, d)
	if err != nil || !got.Claimed || got.Row.Phase != core.Ec2ReplacementPhaseFencing {
		t.Fatalf("confirmed termination after expired notice failed to fence: %+v %v", got, err)
	}
}

func TestEc2ImdsPreprovisionClaimUsesNoticeStartTimeAndRechecksExpiry(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	t.Setenv("MJ_CONFIG_DIR", t.TempDir())
	root := core.Ec2RecordsDir()
	op := strings.Repeat("d", 32)
	id := "i-1"
	key := filepath.Join(root, op, "id_ed25519")
	ssh := core.SshConnection{Host: "example", IdentityFile: &key}
	cfg := core.DefaultConfig()
	cfg.Machines["spot"] = core.MachineSsh{SSH: ssh, WorkspacePrefix: "work"}
	cfg.Targets["spot"] = core.TargetTemplateSshPodman{SSH: ssh, ContainerTemplate: core.ContainerTemplate{Image: "image", PullPolicy: core.ImagePullPolicyAuto, WorkspaceStorage: core.PodmanWorkspaceStoragePodmanVolume{}}}
	if err := cfg.Save(); err != nil {
		t.Fatal(err)
	}
	rec := controller.Ec2Record{
		Operation: op, Target: "spot", Region: "region", Account: "123", InstanceID: &id,
		State: controller.Ec2RecordStateActive, Spot: true, AutoReplace: true,
		LaunchSpec: &controller.Ec2LaunchSpec{Runtime: "podman", Zones: []string{"region-a", "region-b"}, CreatedZone: "region-a", InstanceTypes: []string{"t3.large"}},
	}
	if err := rec.Save(root); err != nil {
		t.Fatal(err)
	}
	session := runtimeTestSession("claim-notice-clock", core.DefaultWorkspaceID, core.SessionStateRunning)
	session.Target = core.TargetLocatorSshBare{Host: "example", Workspace: "/work/claim-notice-clock"}
	rt := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateLocalBare{})
	rt.Connection = core.TargetConnectionSsh{SSH: ssh}
	session.TargetRuntime = &rt
	if err := store.SaveSession(&session); err != nil {
		t.Fatal(err)
	}
	r := testRuntimeState(t)
	followActiveTestStore(t, r)
	awsExec := &ec2ParkedConfirmExecutor{}
	ec2ReplacementAWSFixture(t, awsExec)
	noticeAt := time.Date(2026, 12, 24, 15, 0, 0, 0, time.UTC)
	var nowUnix atomic.Int64
	nowUnix.Store(noticeAt.UnixNano())
	nowFunc := func() time.Time { return time.Unix(0, nowUnix.Load()).UTC() }
	s := newEc2ReplacementServiceWithConfig(r, t.Context(), ec2ReplacementServiceConfig{
		preprovisionNoticeTimeout: 5 * time.Minute,
		nowFunc:                   nowFunc,
		executorFactory:           func(context.Context) core.CommandExecutor { return awsExec },
		isAttached:                func(context.Context, string) (bool, error) { return false, nil },
		notify:                    func(string) {},
	})
	defer s.stop()
	s.mu.Lock()
	s.interruptionNoticed[op] = struct{}{}
	s.interruptionAt[op] = noticeAt
	s.preprovisionNoticed[op] = &ec2RetryEpisode{}
	s.mu.Unlock()

	// Case 1: notice expires during claim before the target-lock recheck ->
	// no Preprovisioning row is created and no 15s recheck is scheduled.
	var scheduled atomic.Int32
	var calls atomic.Int32
	d := s.claimEIPDeps()
	d.scheduleRecheck = func(string, time.Duration) { scheduled.Add(1) }
	d.preprovisionNoticeTime = func(checkOp string) (time.Time, *ec2RetryEpisode) {
		if calls.Add(1) == 2 {
			nowUnix.Store(noticeAt.Add(5*time.Minute + time.Second).UnixNano())
		}
		return s.preprovisionNoticeTime(checkOp)
	}
	nowUnix.Store(noticeAt.Add(4*time.Minute + 59*time.Second).UnixNano())
	got, err := claimEc2HostReplacement(t.Context(), r, op, true, d)
	if err != nil || got.Claimed {
		t.Fatalf("expired-during-claim wrote row: %+v %v", got, err)
	}
	if scheduled.Load() != 0 {
		t.Fatalf("expired-during-claim scheduled %d rechecks", scheduled.Load())
	}
	if row, err := store.LoadEc2HostReplacement("spot"); err != nil || row != nil {
		t.Fatalf("unexpected row after expiry during claim: %+v %v", row, err)
	}

	// Case 2: claim succeeds at 4m58s -> StartedAt keeps the original notice
	// receipt timestamp rather than resetting the 5-minute clock to claim time.
	nowUnix.Store(noticeAt.Add(4*time.Minute + 58*time.Second).UnixNano())
	d2 := s.claimEIPDeps()
	got, err = claimEc2HostReplacement(t.Context(), r, op, true, d2)
	if err != nil || !got.Claimed || got.Row.Phase != core.Ec2ReplacementPhasePreprovisioning {
		t.Fatalf("expected preprovisioning claim: %+v %v", got, err)
	}
	if got.Row.StartedAt != noticeAt.Format(time.RFC3339Nano) {
		t.Fatalf("StartedAt = %q, want notice time %q", got.Row.StartedAt, noticeAt.Format(time.RFC3339Nano))
	}
}
