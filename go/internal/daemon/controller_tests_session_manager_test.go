//go:build unix

// Rust gates this module with #[cfg(unix)]: it starts a Unix stand-in relay or shell fixture.

package daemon

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// Hard-won: ec2-m8id16-b move stall: slow durable replies must finish once without a delivery deadline.
func TestDelegationCompletesWithWebDisabledAndDashboardUnconsumed(t *testing.T) {
	if !controllerTestsIsolatedStore(t, "mj_daemon::controller_tests::session_manager", "MJ_GO_DELEGATION_NO_DASHBOARD") {
		return
	}
	ctx := context.Background()
	sessionruntime.RegisterLeasedRelaySession()
	root := t.TempDir()
	loaded, err := store.LoadState()
	requireNoError(t, err)
	parent := loaded.Sessions.Index(core.LeasedRelaySession)
	parent.Target = core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(root, core.LeasedRelaySession)}
	requireNoError(t, store.SaveSession(parent))
	feed, observations := sessionruntime.DelegationChannel()
	manager, err := sessionruntime.SpawnSessionManagerObserved(ctx, &feed, nil)
	requireNoError(t, err)
	defer manager.Shutdown.Close()
	manager.Targets.SendReplace([]sessiontypes.RelaySessionTarget{sessionruntime.LeasedRelayTarget(root)})
	recovery := manager.Control.SessionGate
	upgrades := WorkerUpgradeCoordinatorSpawn(manager.Control, recovery)
	ctl, err := controller.ControllerLoad()
	requireNoError(t, err)
	ctl.Config.Phone.Enabled = false
	clear(ctl.Config.Profiles)
	state := runtimeStateNewWithControllerLoader(manager.Control, ctl, recovery, upgrades.Observer(), nil, controller.ControllerLoad)
	stop, cancel := context.WithCancel(ctx)
	defer cancel()
	_, task := delegationSpawn(state, manager.Control, *observations, stop)
	handle, err := manager.Control.WaitForSession(ctx, core.LeasedRelaySession, 10*time.Second)
	requireNoError(t, err)
	waitFor := func(duration time.Duration, description string, f func() bool) {
		t.Helper()
		deadline := time.Now().Add(duration)
		for !f() {
			if time.Now().After(deadline) {
				t.Fatalf("timed out: %s", description)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	waitFor(10*time.Second, "initial snapshot", func() bool { return handle.CurrentView().Snapshot != nil })
	before := handle.CurrentView().Snapshot.Materialized.AppliedEventOrdinal
	requireNoError(t, os.WriteFile(filepath.Join(root, "slow-delegation-delivery"), nil, 0600))
	request := core.SubagentToolRequest{RequestID: "list-without-dashboard", CreatedAtMs: core.EpochMillis(), Action: core.SubagentToolActionListAgents{}}
	writeRequest := func() {
		t.Helper()
		encoded, err := json.Marshal(request)
		requireNoError(t, err)
		// Publish the request whole: the live stand-in reads it as soon as the
		// name exists.
		staged := filepath.Join(root, "subagent-request.json.tmp")
		requireNoError(t, os.WriteFile(staged, encoded, 0600))
		requireNoError(t, os.Rename(staged, filepath.Join(root, "subagent-request.json")))
	}
	writeRequest()
	resultPath := filepath.Join(root, "subagent-result.json")
	// The stand-in writes the result in place, so wait until it decodes whole
	// rather than until the name exists.
	waitFor(10*time.Second, "delegation completes without a dashboard consumer", func() bool {
		data, err := os.ReadFile(resultPath)
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		return err == nil && json.Valid(data)
	})
	readResult := func() core.SubagentToolResult {
		t.Helper()
		data, err := os.ReadFile(resultPath)
		requireNoError(t, err)
		var result core.SubagentToolResult
		requireNoError(t, json.Unmarshal(data, &result))
		return result
	}
	result := readResult()
	if result.RequestID != request.RequestID || result.IsError {
		t.Fatalf("result: %+v", result)
	}
	if got := handle.CurrentView().Snapshot.Materialized.AppliedEventOrdinal; got != before {
		t.Fatalf("ordinal: %d, want %d", got, before)
	}
	waitFor(10*time.Second, "delivery acknowledges durable result", func() bool {
		prepared, _, err := store.LoadDelegation(core.LeasedRelaySession, request.RequestID)
		requireNoError(t, err)
		return prepared == nil
	})
	logPath := filepath.Join(root, core.RelayRequestLog)
	count := func() int {
		t.Helper()
		data, err := os.ReadFile(logPath)
		requireNoError(t, err)
		n := 0
		for _, line := range strings.Split(string(data), "\n") {
			if line == "complete_subagent_request" {
				n++
			}
		}
		return n
	}
	if n := count(); n != 1 {
		t.Fatalf("delivery attempts: %d", n)
	}
	// Hard-won: 549a6571e4: oversized list answers could never leave the retry queue.
	admissionCtx, admissionCancel := context.WithTimeout(ctx, 10*time.Second)
	admission := admitDelivery(admissionCtx, recovery, core.LeasedRelaySession, new(atomic.Bool))
	admissionCancel()
	if admission == nil {
		t.Fatal("previous delivery did not release admission")
	}
	err = delegationDeliver(ctx, handle, admission, delegationResult{result: core.SubagentToolResult{RequestID: "oversized-answer", Message: strings.Repeat("\"", core.MaxFrameBytes)}}, func(context.Context) {})
	admission.Release()
	requireNoError(t, err)
	oversized := readResult()
	if oversized.RequestID != "oversized-answer" || !oversized.IsError || !strings.Contains(oversized.Message, "frame limit") {
		t.Fatalf("oversized: %+v", oversized)
	}
	request.RequestID = "slow-reply-at-handoff"
	request.Action = core.SubagentToolActionListProfiles{}
	writeRequest()
	waitFor(10*time.Second, "second reply reaches slow exchange", func() bool { return count() == 3 })
	prepared, _, err := store.LoadDelegation(core.LeasedRelaySession, request.RequestID)
	requireNoError(t, err)
	if prepared == nil {
		t.Fatal("second reply is not durable")
	}
	waitFor(5*time.Second, "handoff closes", func() bool {
		for {
			_, ok := manager.Updates.TryRecv()
			if !ok {
				break
			}
		}
		return core.UpgradeGate().TryClose()
	})
	cancel()
	joinCtx, joinCancel := context.WithTimeout(ctx, 2*time.Second)
	defer joinCancel()
	joined, err := task.Join(joinCtx)
	requireNoError(t, err)
	requireNoError(t, joined.Err)
	_, stored, err := store.LoadDelegation(core.LeasedRelaySession, request.RequestID)
	requireNoError(t, err)
	if stored == nil {
		t.Fatal("durable result lost during handoff")
	}
	requireNoError(t, manager.Shutdown.Shutdown(ctx))
}
