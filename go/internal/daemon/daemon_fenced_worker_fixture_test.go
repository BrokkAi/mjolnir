package daemon

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
	"github.com/BrokkAi/mjolnir/go/internal/workerbin"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

// TestFencedWorkerFixture runs real fence control commands in the test worker.
func TestFencedWorkerFixture(t *testing.T) {
	if os.Getenv("MJ_TEST_FENCE_COMMAND") != "1" {
		return
	}
	args := os.Args
	for len(args) > 0 && args[0] != "--" {
		args = args[1:]
	}
	if len(args) < 4 {
		os.Exit(2)
	}
	args = args[1:]
	if args[1] != "run" {
		os.Args = append([]string{"hel"}, args...)
		os.Exit(workerbin.Main())
	}
	values := map[string]string{}
	for i := 2; i+1 < len(args); i += 2 {
		values[args[i]] = args[i+1]
	}
	revision, err := strconv.ParseUint(values["--launch-revision"], 10, 64)
	if err == nil {
		var owner *worker.WorkerRootOwner
		owner, err = worker.WorkerRootOwnerAcquire(values["--root"])
		if err == nil {
			var result worker.LaunchResult
			result, err = owner.AcceptLaunch(revision, values["--launch-id"], core.WorkerBuildID(), values["--config"])
			owner.Release()
			if err == nil && result != worker.LaunchDidAccept {
				err = fmt.Errorf("accept launch: %s", result)
			}
		}
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(0)
}

func TestPermitPublishesDistinctBoots(t *testing.T) {
	skipLocalBareOnWindows(t)
	const marker = "MJ_TWO_FENCED_BOOTS"
	if os.Getenv(marker) == "" {
		targets.NewIsolatedTest(targets.TestName("daemon::tests", t.Name())).Env(marker, "1").IsolatedStore(t.TempDir()).Run(t)
		return
	}
	installIsolatedWriter(t)
	enableFencedWorkerFixture(t)
	id := core.LatchRelaySession
	root := filepath.Join(t.TempDir(), id)
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	core.InstallFakeWorker(root, "hel", "exit 0\n")
	session := store.CheckpointTestSession(id)
	session.Target = core.TargetLocatorLocalBare{WorkerRoot: root}
	if err := store.SaveSession(&session); err != nil {
		t.Fatal(err)
	}
	permit, err := store.WorkerTestPermit(context.Background(), id, "two boots")
	if err != nil || permit == nil {
		t.Fatalf("permit: %v", err)
	}
	defer permit.Release()
	clone := permit.Clone()
	defer clone.Release()
	ctx := permit.ScopeBlocking(context.Background())
	locator := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: root}
	settings := []byte(`{"session_id":"` + id + `","harness":"codex","bridge_command":"codex-acp","bridge_args":[],"environment":{},"cwd":"/workspace","execution_policy":"configured_approvals"}`)
	var previous worker.LaunchRecord
	for n := 1; n <= 2; n++ {
		if err := permit.BeginRestart(ctx, session.Target, ""); err != nil {
			t.Fatal(err)
		}
		boot := permit.BootID()
		want := permit.OperationID()
		if n == 2 {
			want += ".2"
		}
		if boot != want || clone.BootID() != want || !clone.OwnsBoot(boot) {
			t.Fatalf("boot = %q, want %q", boot, want)
		}
		result, err := workerstaging.PublishLaunchFence(ctx, permit, core.ProcessExecutor{}, &locator, root, filepath.Join(root, "hel"), previous, boot, core.WorkerBuildID(), settings)
		if err != nil || result != worker.LaunchPublished {
			t.Fatalf("publish %s: %s %v", boot, result, err)
		}
		record, err := worker.ReadLaunchRecord(root)
		if err != nil || record.OperationID != boot {
			t.Fatalf("record = %+v, %v", record, err)
		}
		owner, err := worker.WorkerRootOwnerAcquire(root)
		if err != nil {
			t.Fatal(err)
		}
		result, err = owner.AcceptLaunch(record.Revision, boot, record.BuildID, record.BootInputs)
		owner.Release()
		if err != nil || result != worker.LaunchDidAccept {
			t.Fatalf("accept %s: %s %v", boot, result, err)
		}
		previous, err = worker.ReadLaunchRecord(root)
		if err != nil {
			t.Fatal(err)
		}
		if err := store.FinishWorkerRestart(ctx, id, boot); err != nil {
			t.Fatal(err)
		}
	}
	if permit.OwnsBoot(permit.OperationID()+".3") || permit.OwnsBoot(permit.OperationID()+".02") {
		t.Fatal("permit claimed an unallocated boot")
	}
}

func enableFencedWorkerFixture(t *testing.T) {
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("MJ_TEST_FENCE_WORKER", executable)
}
