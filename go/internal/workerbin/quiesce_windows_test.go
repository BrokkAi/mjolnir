package workerbin

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
)

func waitQuiesceTestFile(path string) error {
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		_, err := os.Stat(path)
		if err == nil {
			return nil
		}
		if !os.IsNotExist(err) {
			return err
		}
		time.Sleep(10 * time.Millisecond)
	}
	return fmt.Errorf("timed out waiting for %s", path)
}

func TestWindowsQuiesceCommandNative(t *testing.T) {
	root := os.Getenv("MJ_QUIESCE_CLI_TEST_ROOT")
	if root != "" {
		identity, err := core.CurrentWorkerIdentity()
		if err != nil {
			t.Fatal(err)
		}
		job, err := core.OwnedJobAssignCurrentProcessNamed(core.WorkerJobName(identity.Pid, fmt.Sprintf("win:%d", identity.Start)))
		if err != nil {
			t.Fatal(err)
		}
		_ = job
		core.EnableWindowsWorkerSpawnGate()
		owner, err := worker.WorkerRootOwnerAcquire(root)
		if err != nil {
			t.Fatal(err)
		}
		defer owner.Release()
		if err := owner.WriteControlIdentity(); err != nil {
			t.Fatal(err)
		}
		if signal, err := worker.InstallSuspendSignal(root); err != nil || signal == nil {
			t.Fatalf("capability: %v", err)
		}
		capture := core.SuspendCapture{Operation: "cli-op", Checkout: root}
		if err := core.WorkerSuspendWrite(root, core.WorkerSuspendAccepted, capture); err != nil {
			t.Fatal(err)
		}
		if err := core.AtomicWrite(filepath.Join(root, "ready"), nil); err != nil {
			t.Fatal(err)
		}
		if err := waitQuiesceTestFile(filepath.Join(root, "stop")); err != nil {
			t.Fatal(err)
		}
		return
	}
	root = t.TempDir()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	helper := exec.Command(exe, "-test.run=^TestWindowsQuiesceCommandNative$")
	helper.Env = append(os.Environ(), "MJ_QUIESCE_CLI_TEST_ROOT="+root)
	if err := helper.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.WriteFile(filepath.Join(root, "stop"), nil, 0600); _ = helper.Wait() }()
	if err := waitQuiesceTestFile(filepath.Join(root, "ready")); err != nil {
		t.Fatal(err)
	}
	result, err := core.RunWithInput(exec.Command(exe, "worker", "quiesce", "--root", root, "--operation", "cli-op", "--checkout", root), nil)
	if err != nil || !result.Status.Success() {
		t.Fatalf("quiesce: %v %s", err, result.Stderr)
	}
	request, found, err := core.WorkerSuspendRead[core.SuspendRequest](root, core.WorkerSuspendRequest)
	if err != nil || !found || request.Operation != "cli-op" {
		t.Fatalf("request: %+v found %v: %v", request, found, err)
	}
}
