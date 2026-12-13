//go:build unix

package sessionruntime

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func TestLegacyRecoveryWait(t *testing.T) {
	if !isolatedProjectionChild(t, "MJ_LEGACY_RECOVERY_WAIT") {
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	RegisterLeasedRelaySession()
	id := core.LeasedRelaySession
	session, err := store.ReadDurableSessionRecord(id)
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(t.TempDir(), id)
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	script := `#!/bin/sh
root=$(dirname "$0")
case "$2" in
read-launch) echo 'unknown command' >&2; exit 2;;
holder) exit 0;;
proxy)
  : > "$root/proxy-started"
  while [ ! -f "$root/ready" ]; do sleep 0.05; done
  IFS= read -r hello
  request=$(printf '%s' "$hello" | sed -n 's/.*"request_id":"\([^"]*\)".*/\1/p')
  printf '{"request_id":"%s","protocol_version":1,"result":"ok","payload":{"type":"hello","data":{"negotiated":1,"relay_version":"legacy-fixture","session_id":"SESSION_ID"}}}\n' "$request"
  while IFS= read -r request; do :; done;;
esac
`
	script = strings.ReplaceAll(script, "SESSION_ID", id)
	if err := os.WriteFile(filepath.Join(root, "hel"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	session.Target = core.TargetLocatorLocalBare{WorkerRoot: root}
	if err := store.SaveSession(session); err != nil {
		t.Fatal(err)
	}
	plan := sessiontypes.WorkerRecoveryPlan{SourceTarget: session.Target, LaunchRoot: root, LaunchLocator: core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: root}}
	run := func(f func(context.Context) error) {
		t.Helper()
		_, err := store.WorkerTestRunBlocking(context.Background(), id, "legacy wait", core.ProcessExecutor{}, func(ctx context.Context) (struct{}, error) { return struct{}{}, f(ctx) })
		if err != nil {
			t.Fatal(err)
		}
	}
	begin := func(build string) store.WorkerRestartIntent {
		intent := store.WorkerRestartIntent{OperationID: "legacy-op", Target: session.Target, DesiredBuild: build}
		run(func(ctx context.Context) error {
			if err := store.BeginWorkerRestart(ctx, id, &intent); err != nil {
				return err
			}
			if err := store.AdvanceWorkerRestart(ctx, id, intent.OperationID, store.WorkerRestartPhaseSwapping); err != nil {
				return err
			}
			return store.AdvanceWorkerRestart(ctx, id, intent.OperationID, store.WorkerRestartPhaseAwaitingReadiness)
		})
		return intent
	}
	finish := func(intent store.WorkerRestartIntent) {
		run(func(ctx context.Context) error { return store.FinishWorkerRestart(ctx, id, intent.OperationID) })
	}
	t.Run("no intent does not wait", func(t *testing.T) {
		run(func(ctx context.Context) error {
			waited, ready, err := waitForLegacyRecoveryLaunch(ctx, &plan, id, core.ProcessExecutor{})
			if err != nil || waited || ready {
				t.Fatalf("waited=%v ready=%v err=%v", waited, ready, err)
			}
			return nil
		})
	})
	t.Run("current build does not wait", func(t *testing.T) {
		intent := begin(core.WorkerBuildID())
		run(func(ctx context.Context) error {
			waited, ready, err := waitForLegacyRecoveryLaunch(ctx, &plan, id, core.ProcessExecutor{})
			if err != nil || waited || ready {
				t.Fatalf("waited=%v ready=%v err=%v", waited, ready, err)
			}
			return nil
		})
		finish(intent)
	})
	for _, tc := range []struct {
		name   string
		result string
	}{{"ready", "ready"}, {"exit evidence", "exit"}, {"handoff cancellation", "cancel"}} {
		t.Run(tc.name, func(t *testing.T) {
			_ = os.Remove(filepath.Join(root, "proxy-started"))
			_ = os.Remove(filepath.Join(root, core.WorkerExitFile))
			_ = os.Remove(filepath.Join(root, "ready"))
			intent := begin("")
			waitCtx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan error, 1)
			go func() {
				_, err := store.WorkerTestRunBlocking(context.Background(), id, "legacy wait", core.ProcessExecutor{}, func(ctx context.Context) (struct{}, error) {
					ctx = context.WithValue(ctx, legacyRecoveryContextKey{}, waitCtx)
					waited, ready, err := waitForLegacyRecoveryLaunch(ctx, &plan, id, core.ProcessExecutor{})
					if tc.result == "exit" && (err != nil || !waited || ready) {
						return struct{}{}, errors.New("legacy exit did not complete the wait")
					}
					if tc.result == "ready" && (err != nil || !waited || !ready) {
						return struct{}{}, errors.New("legacy ready did not complete the wait")
					}
					if tc.result == "cancel" && !errors.Is(err, context.Canceled) {
						return struct{}{}, errors.New("legacy wait did not cancel")
					}
					return struct{}{}, nil
				})
				done <- err
			}()
			deadline := time.After(10 * time.Second)
			for {
				if _, err := os.Stat(filepath.Join(root, "proxy-started")); err == nil {
					break
				}
				select {
				case err := <-done:
					t.Fatalf("wait finished before proxy started: %v", err)
				case <-deadline:
					t.Fatal("proxy did not start")
				case <-time.After(10 * time.Millisecond):
				}
			}
			select {
			case err := <-done:
				t.Fatalf("wait ended before legacy launch: %v", err)
			default:
			}
			if tc.result == "exit" {
				if err := os.WriteFile(filepath.Join(root, core.WorkerExitFile), []byte(`{"reason":"legacy exit","harness_startup_failure":{"message":"failed to open"}}`), 0600); err != nil {
					t.Fatal(err)
				}
			} else if tc.result == "ready" {
				if err := os.WriteFile(filepath.Join(root, "ready"), nil, 0600); err != nil {
					t.Fatal(err)
				}
			} else {
				if !core.UpgradeGate().TryClose() {
					t.Fatal("legacy wait blocked daemon handoff")
				}
				cancel()
			}
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("legacy wait did not finish")
			}
			if tc.result == "exit" {
				failure, err := legacyDeadWorkerStartupFailure(&plan, id, core.ProcessExecutor{})
				if err != nil || failure == nil || failure.Message != "failed to open" {
					t.Fatalf("legacy exit failure = %+v, %v", failure, err)
				}
			}
			stored, err := store.LoadWorkerRestart(id)
			if err != nil || stored == nil || stored.OperationID != intent.OperationID {
				t.Fatalf("intent settled: %+v, %v", stored, err)
			}
			finish(intent)
		})
	}
}
