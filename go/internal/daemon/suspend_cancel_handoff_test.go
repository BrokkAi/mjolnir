//go:build unix

package daemon

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func TestSuspendCancelBeforeShutdown(t *testing.T)       { suspendHandoff(t, "phone") }
func TestSuspendShutdownOnly(t *testing.T)               { suspendHandoff(t, "shutdown") }
func TestSuspendShutdownDuringRestartWrite(t *testing.T) { suspendHandoff(t, "marker") }

func suspendHandoff(t *testing.T, scenario string) {
	if scenario == "shutdown" {
		// The latch relay cannot serve prepare_sync. Use the real checkpoint
		// worker to exercise the same wait through forward recovery.
		withOwningChild(t, nil, false, func(state *RuntimeState, id string) {
			runSuspendHandoff(t, state, id, scenario, "")
		})
		return
	}

	if !inIsolatedLiveParentTest(t, "suspend_handoff") {
		return
	}
	installIsolatedWriter(t)
	parent := liveParentWithAWorkingSubAgent(t, parentRecoveryMissing)

	id := core.LatchRelaySession
	state := parent.state
	marker := filepath.Join(parent.directory, "stop")
	script := filepath.Join(parent.directory, id, "hel.script")
	body, err := os.ReadFile(script)
	liveMust(t, err)
	liveMust(t, os.WriteFile(script, append([]byte("[ \"$2\" = stop ] && touch '"+marker+"'\n"), body...), 0666))
	runSuspendHandoff(t, state, id, scenario, marker)
}

func runSuspendHandoff(t *testing.T, state *RuntimeState, id, scenario, marker string) {
	ctx := liveTimeout(t, 45*time.Second)
	cancel := scenario != "shutdown"
	if got := liveDurableSession(t, id).State; got != core.SessionStateRunning {
		t.Fatalf("initial state %v", got)
	}
	if scenario == "marker" {
		interruptRestartWrite(t, ctx, state, id)
	} else {
		guard, turn, ok := state.sessionManager.SessionGate.ProjectMemorySyncSlot(id).StartTurn()
		if !ok {
			t.Fatal("busy slot")
		}
		control := NewLifecycleControl()
		started, err := state.startSuspendSessionControlled(ctx, id, core.SuspendConsent{Interrupt: true}, control)
		liveMust(t, err)
		select {
		case <-turn.Done():
		case <-time.After(8 * time.Second):
			guard.Release()
			_, err := waitStartedLifecycle(ctx, started)
			t.Fatalf("no sync wait: %v", err)
		}
		if cancel && !control.RequestCancel("user") {
			t.Fatal("cancel refused")
		}
		if !withOwner(state, func(o *runtimeStateOwner) bool { return o.lifecycle[id].interruptForShutdown() }) {
			t.Fatal("shutdown refused")
		}
		guard.Release()
		_, err = waitStartedLifecycle(ctx, started)
		if err == nil {
			t.Fatal("suspend completed despite shutdown")
		}
	}
	if got := liveDurableSession(t, id).State; got != core.SessionStateClosing {
		t.Fatalf("handoff state %v", got)
	}
	checkClosingCancel(t, id, cancel)
	_, err := state.recoverSuspension(ctx, id, nil)
	got := liveDurableSession(t, id)
	t.Logf("recovery %v, state %v", err, got.State)
	if cancel {
		if got.State != core.SessionStateRunning || got.Target == nil || err == nil || !strings.Contains(errorChainText(err), "operation was cancelled") {
			t.Fatalf("rollback state %v, err %v", got.State, err)
		}
		if _, err := os.Stat(marker); !os.IsNotExist(err) {
			t.Fatalf("worker stopped: %v", err)
		}
	} else {
		liveMust(t, err)
		if got.State != core.SessionStateStopped {
			t.Fatal("not stopped")
		}
	}
}

func checkClosingCancel(t *testing.T, id string, want bool) {
	t.Helper()
	got, err := store.LoadClosingCancelRequested(id)
	liveMust(t, err)
	if got != want {
		t.Fatalf("closing cancel = %v, want %v", got, want)
	}
}

func interruptRestartWrite(t *testing.T, ctx context.Context, state *RuntimeState, id string) {
	path := filepath.Join(t.TempDir(), core.WorkerSuspendRestart)
	ready := make(chan struct{})
	release := make(chan struct{})
	result, err := state.startOrJoinLifecycle(ctx, id, lifecycleKindSuspend, func(ctx context.Context, state *RuntimeState, id string, control LifecycleControl, _ core.SessionAdmission) (daemonLifecycleResult, error) {
		_, err := state.persistSuspensionIntent(ctx, id, &core.SuspendConsent{Interrupt: true}, nil, false, nil, core.CloseKindSuspend, &control)
		if err != nil {
			return nil, err
		}
		close(ready)
		select {
		case <-release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		// Model the remote WriteSuspendRecord shell command stalled before rename.
		spec := core.NewCommandSpec("sh", []string{"-c", `cat > "$1.tmp" && sleep 30 && mv "$1.tmp" "$1"`, "sh", path}).WithPurpose("write suspend restart marker").WithSensitiveStdin([]byte(`{"operation":"test","error":"operation was cancelled"}`))
		_, err = core.NewShutdownOnly(control.executor()).Execute(&spec)
		return nil, err
	})
	liveMust(t, err)
	defer result.Close()
	select {
	case <-ready:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	accepted, err := state.CancelLifecycleIfActive(ctx, id)
	liveMust(t, err)
	if !accepted {
		t.Fatal("cancel refused")
	}
	checkClosingCancel(t, id, true)
	close(release)
	pollDaemonTest(t, 10*time.Second, "pending restart marker", func() bool { b, err := os.ReadFile(path + ".tmp"); return err == nil && len(b) > 0 })
	if !withOwner(state, func(o *runtimeStateOwner) bool { return o.lifecycle[id].interruptForShutdown() }) {
		t.Fatal("shutdown refused")
	}
	_, err = waitLifecycleOutcome(ctx, result)
	if err == nil || !strings.Contains(err.Error(), "operation cancelled") {
		t.Fatalf("marker interruption: %v", err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("marker published: %v", err)
	}
	checkClosingCancel(t, id, true)
}
