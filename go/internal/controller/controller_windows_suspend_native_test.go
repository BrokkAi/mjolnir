//go:build windows

package controller

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
)

// TestWindowsSuspendAdmissionReachesQuiescence checks the controller policy,
// capability read, and real local requestStop delivery in one worker fixture.
func TestWindowsSuspendAdmissionReachesQuiescence(t *testing.T) {
	if !originDeltaChild(t, "MJ_TEST_WINDOWS_SUSPEND_BOUNDARY", []string{"fixture"}, nil) {
		return
	}
	const id = "0123456789abcdef0123456789abcdef"
	root := filepath.Join(t.TempDir(), id)
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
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
	signal, err := worker.InstallSuspendSignal(root)
	if err != nil || signal == nil {
		t.Fatalf("suspend capability: %v", err)
	}
	const operation = "native-quiesce"
	capture := core.SuspendCapture{Operation: operation, Checkout: root}
	if err := core.WorkerSuspendWrite(root, core.WorkerSuspendAccepted, capture); err != nil {
		t.Fatal(err)
	}
	session := store.CheckpointTestSession(id)
	session.Target = core.TargetLocatorLocalBare{WorkerRoot: root}
	state := core.NewStateState()
	state.Sessions.Insert(id, session)
	c := &Controller{Config: core.DefaultConfig(), State: state}
	if err := c.EnsureSupportedOnWindowsTarget(id, nil, "suspend"); err != nil {
		t.Fatal(err)
	}
	o := originDeltaSuspend{sessionID: id, backend: core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: root}, root: root, checkout: root, operation: operation}
	capable, err := o.workerCapable(core.ProcessExecutor{})
	if err != nil || !capable {
		t.Fatalf("capable=%v err=%v", capable, err)
	}
	if err := o.requestStop(core.ProcessExecutor{}); err != nil {
		t.Fatalf("requestStop: %v", err)
	}
	request, found, err := core.WorkerSuspendRead[core.SuspendRequest](root, core.WorkerSuspendRequest)
	if err != nil || !found || request.Operation != operation {
		t.Fatalf("request=%+v found=%v err=%v", request, found, err)
	}
}
