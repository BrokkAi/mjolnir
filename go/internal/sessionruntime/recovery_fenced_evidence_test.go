//go:build unix

package sessionruntime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

func TestRecoveryFencedExitEvidence(t *testing.T) {
	if !isolatedProjectionChild(t, "MJ_RECOVERY_FENCED_EVIDENCE") {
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
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, core.WorkerLaunchStateFile), []byte(`{"revision":1,"state":"accepted","operation_id":"new"}`), 0600); err != nil {
		t.Fatal(err)
	}
	session.Target = core.TargetLocatorLocalBare{WorkerRoot: root}
	if err := store.SaveSession(session); err != nil {
		t.Fatal(err)
	}
	intent := store.WorkerRestartIntent{OperationID: "new", Target: session.Target}
	_, err = store.WorkerTestRunBlocking(context.Background(), id, "test evidence", core.ProcessExecutor{}, func(ctx context.Context) (struct{}, error) {
		return struct{}{}, store.BeginWorkerRestart(ctx, id, &intent)
	})
	if err != nil {
		t.Fatal(err)
	}
	command := core.NewCommandSpec("fixture", nil).WithPurpose("exit evidence")
	plan := sessiontypes.WorkerRecoveryPlan{SourceTarget: session.Target, Storage: core.SessionStoragePathsOf(session.Target, id, "", nil), LaunchRoot: root, LaunchLocator: core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: root}, ExitRecord: &targets.WorkerExitRecordRead{Command: &command}}
	launchID := "old"
	reason := "crash"
	const startup = `,"harness_startup_failure":{"message":"failed to open"}`
	marker := startup
	executor := &ctExecutor{}
	executor.execute = func(cmd *core.CommandSpec) (core.CommandOutput, error) {
		if cmd.Purpose == "probe installed worker binary" {
			return core.CommandOutput{}, nil
		}
		if cmd.Purpose == "probe worker state" {
			return core.CommandOutput{Stdout: []byte(fmt.Sprintf(`{"pids":[],"exit":{"launch_id":%q,"reason":"failed","harness_startup_failure":{"message":"failed to open"}}}`, launchID))}, nil
		}
		if cmd.Purpose == "exit evidence" {
			return core.CommandOutput{Stdout: []byte(fmt.Sprintf(`{"launch_id":%q,"reason":%q%s}`, launchID, reason, marker))}, nil
		}
		if strings.Contains(strings.Join(cmd.Args, " "), "read-launch") {
			data, _ := json.Marshal(worker.LaunchRecord{Revision: 1, State: worker.LaunchAccepted, OperationID: "new"})
			return core.CommandOutput{Stdout: data}, nil
		}
		return core.CommandOutput{}, fmt.Errorf("unexpected command %s", cmd.Purpose)
	}
	for _, tc := range []struct {
		id   string
		want bool
	}{{"old", false}, {"new", true}, {"", false}} {
		launchID = tc.id
		exit, err := deadWorkerExit(&plan, &id, executor)
		if err != nil {
			t.Fatal(err)
		}
		if failure := exit.HarnessFailedToOpen(); (failure != nil) != tc.want {
			t.Fatalf("launch %q: failure = %v", tc.id, failure)
		}
	}
	for _, tc := range []struct {
		id   string
		want bool
	}{{"old", false}, {"new", true}} {
		launchID = tc.id
		diagnosed := workerstaging.WorkerProbeDiagnosis(executor, &plan.LaunchLocator, root, id, errors.New("handshake"))
		var failure core.WorkerHarnessStartupFailure
		if errors.As(diagnosed, &failure) != tc.want {
			t.Fatalf("diagnosis for %q = %v", tc.id, diagnosed)
		}
	}
	// A prior bridge diagnostic cannot overrule an explicit startup verdict.
	marker = `,"harness_startup_failure":{"message":"failed to open","no_space":false}`
	reason = "failed to open\nACP bridge stderr:\nThe disk is full."
	if _, err := deadWorkerExit(&plan, &id, executor); err != nil {
		t.Fatal(err)
	}
	if _, _, blocked := targets.WorkerRestartProblem(&plan.Storage); blocked {
		t.Fatal("unrelated bridge stderr marked storage full")
	}
	launchID, reason, marker = "old", "no space left on device", ""
	if _, err := deadWorkerExit(&plan, &id, executor); err != nil {
		t.Fatal(err)
	}
	if _, _, blocked := targets.WorkerRestartProblem(&plan.Storage); blocked {
		t.Fatal("stale exit marked storage full")
	}
	_, err = store.WorkerTestRunBlocking(context.Background(), id, "finish evidence", core.ProcessExecutor{}, func(ctx context.Context) (struct{}, error) {
		return struct{}{}, store.FinishWorkerRestart(ctx, id, intent.OperationID)
	})
	if err != nil {
		t.Fatal(err)
	}
	launchID, reason, marker = "new", "crash", startup
	exit, err := deadWorkerExit(&plan, &id, executor)
	if failure := exit.HarnessFailedToOpen(); err != nil || failure == nil {
		t.Fatalf("accepted evidence = %v, %v", failure, err)
	}
	reason, marker = "Espace disque insuffisant", `,"no_space":true`
	if _, err := deadWorkerExit(&plan, &id, executor); err != nil {
		t.Fatal(err)
	}
	if _, _, blocked := targets.WorkerRestartProblem(&plan.Storage); !blocked {
		t.Fatal("matching exit did not mark storage full")
	}

	// Both workers report the full disk to storage. Only the new one
	// knows it caused the startup failure, so it can retry after a reading.
	reason = "ACP bridge exited with status 1\nACP bridge stderr:\nThe disk is full."
	for _, tc := range []struct {
		host, marker string
		retry        bool
	}{
		{"legacy-bridge", `,"harness_startup_failure":{"message":"ACP bridge exited with status 1"}`, false},
		{"current-bridge", `,"harness_startup_failure":{"message":"ACP bridge exited with status 1","no_space":true}`, true},
	} {
		// Each host must enter its own wait.
		plan.Storage.Host, marker = tc.host, tc.marker
		exit, err = deadWorkerExit(&plan, &id, executor)
		if err != nil || exit == nil || !exit.ReportsNoSpace() || (exit.HarnessFailedToOpen() == nil) != tc.retry {
			t.Fatalf("%s startup evidence = %+v, %v", tc.host, exit, err)
		}
		if _, _, blocked := targets.WorkerRestartProblem(&plan.Storage); !blocked {
			t.Fatalf("%s startup stderr did not mark storage full", tc.host)
		}
	}
}

func TestRecoveryLegacyExitEvidence(t *testing.T) {
	root := t.TempDir()
	id := "legacy"
	data := []byte(`{"reason":"crash","harness_startup_failure":{"message":"legacy startup failed"}}`)
	if err := os.WriteFile(filepath.Join(root, core.WorkerExitFile), data, 0600); err != nil {
		t.Fatal(err)
	}
	plan := sessiontypes.WorkerRecoveryPlan{
		SourceTarget:  core.TargetLocatorLocalBare{WorkerRoot: root},
		LaunchRoot:    root,
		LaunchLocator: core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: root},
		ExitRecord:    &targets.WorkerExitRecordRead{LocalRoot: root},
	}
	executor := &ctExecutor{}
	executor.execute = func(cmd *core.CommandSpec) (core.CommandOutput, error) {
		if strings.Contains(strings.Join(cmd.Args, " "), "read-launch") {
			return core.CommandOutput{Stdout: []byte(`{"revision":0}`)}, nil
		}
		return (core.ProcessExecutor{}).Execute(cmd)
	}
	exit, err := deadWorkerExit(&plan, &id, executor)
	if failure := exit.HarnessFailedToOpen(); err != nil || failure == nil || failure.Message != "legacy startup failed" {
		t.Fatalf("failure = %+v, error = %v", failure, err)
	}

	// Without a startup marker an older bridge may be the only source.
	exit, err = workerstaging.ReadWorkerExitRecord([]byte(`{"reason":"bridge stopped\nACP bridge stderr:\nThe disk is full."}`))
	if err != nil || exit == nil || !exit.ReportsNoSpace() {
		t.Fatalf("lost legacy disk-full diagnostic: %+v, %v", exit, err)
	}
}
