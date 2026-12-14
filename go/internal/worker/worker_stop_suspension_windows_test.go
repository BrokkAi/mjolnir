package worker

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"golang.org/x/sys/windows"
)

func waitSuspendTestFile(path string) ([]byte, error) {
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		body, err := os.ReadFile(path)
		if err == nil {
			return body, nil
		}
		if !os.IsNotExist(err) {
			return nil, err
		}
		time.Sleep(10 * time.Millisecond)
	}
	return nil, fmt.Errorf("timed out waiting for %s", path)
}

func startSuspendTestChild(exe, root, role string, detached bool) (*exec.Cmd, error) {
	command := exec.Command(exe, "-test.run=^TestWindowsSuspendJobProcesses$")
	command.Env = append(os.Environ(), "MJ_SUSPEND_JOB_ROLE="+role, "MJ_SUSPEND_JOB_ROOT="+root)
	if detached {
		command.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.DETACHED_PROCESS | windows.CREATE_NEW_PROCESS_GROUP}
	}
	if err := command.Start(); err != nil {
		return nil, err
	}
	return command, nil
}

func TestWindowsSuspendJobProcesses(t *testing.T) {
	role, root := os.Getenv("MJ_SUSPEND_JOB_ROLE"), os.Getenv("MJ_SUSPEND_JOB_ROOT")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	switch role {
	case "detached":
		time.Sleep(time.Minute)
		return
	case "launcher":
		child, err := startSuspendTestChild(exe, root, "detached", true)
		if err != nil {
			t.Fatal(err)
		}
		if err := core.AtomicWrite(filepath.Join(root, "first"), []byte(strconv.Itoa(child.Process.Pid))); err != nil {
			t.Fatal(err)
		}
		if _, err := waitSuspendTestFile(filepath.Join(root, "trigger")); err != nil {
			t.Fatal(err)
		}
		second, err := startSuspendTestChild(exe, root, "detached", true)
		if err != nil {
			t.Fatal(err)
		}
		if err := core.AtomicWrite(filepath.Join(root, "second"), []byte(strconv.Itoa(second.Process.Pid))); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Minute)
		return
	case "worker":
		testWindowsSuspendJobWorker(t, exe, root)
		return
	}
	root = t.TempDir()
	cmd := exec.Command(exe, "-test.run=^TestWindowsSuspendJobProcesses$", "-test.v")
	cmd.Env = append(os.Environ(), "MJ_SUSPEND_JOB_ROLE=worker", "MJ_SUSPEND_JOB_ROOT="+root)
	output, err := core.RunWithInput(cmd, nil)
	if err != nil || !output.Status.Success() {
		t.Fatalf("worker fixture: %v\n%s\n%s", err, output.Stdout, output.Stderr)
	}
}

func testWindowsSuspendJobWorker(t *testing.T, exe, root string) {
	t.Helper()
	identity, err := core.CurrentWorkerIdentity()
	if err != nil {
		t.Fatal(err)
	}
	job, err := core.OwnedJobAssignCurrentProcessNamed(core.WorkerJobName(identity.Pid, fmt.Sprintf("win:%d", identity.Start)))
	if err != nil {
		t.Fatal(err)
	}
	// The job owns this process; the OS closes its handle on process exit.
	_ = job
	core.EnableWindowsWorkerSpawnGate()
	owner, err := WorkerRootOwnerAcquire(root)
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Release()
	if err := owner.WriteControlIdentity(); err != nil {
		t.Fatal(err)
	}
	signal, err := InstallSuspendSignal(root)
	if err != nil || signal == nil {
		t.Fatalf("install capability: %v", err)
	}
	capture := core.SuspendCapture{Operation: "native-op", Checkout: root}
	if err := core.WorkerSuspendWrite(root, core.WorkerSuspendAccepted, capture); err != nil {
		t.Fatal(err)
	}
	launcher, err := startSuspendTestChild(exe, root, "launcher", false)
	if err != nil {
		t.Fatal(err)
	}
	body, err := waitSuspendTestFile(filepath.Join(root, "first"))
	if err != nil {
		t.Fatal(err)
	}
	firstPID, err := strconv.ParseUint(strings.TrimSpace(string(body)), 10, 32)
	if err != nil {
		t.Fatal(err)
	}
	handle, found, err := core.OpenWorkerJob(identity)
	if err != nil || !found {
		t.Fatalf("open job: %v", err)
	}
	defer handle.Close()
	lookup := func(pid uint32) (core.WorkerIdentity, error) {
		members, err := handle.WorkerMembers()
		if err != nil {
			return core.WorkerIdentity{}, err
		}
		for _, member := range members {
			if member.Pid == pid {
				return member, nil
			}
		}
		return core.WorkerIdentity{}, fmt.Errorf("job is missing pid %d: %+v", pid, members)
	}

	first, err := lookup(uint32(firstPID))
	if err != nil {
		t.Fatal(err)
	}
	reused := first
	reused.Start++
	if err := handle.TerminateWorkerMember(reused); err != nil {
		t.Fatal(err)
	}
	if alive, err := first.IsAlive(); err != nil || !alive {
		t.Fatalf("mismatched birth killed member: %v %v", alive, err)
	}
	var second core.WorkerIdentity
	windowsSuspendAfterListing = func() error {
		windowsSuspendAfterListing = nil
		if err := os.WriteFile(filepath.Join(root, "trigger"), nil, 0600); err != nil {
			return err
		}
		body, err := waitSuspendTestFile(filepath.Join(root, "second"))
		if err != nil {
			return err
		}
		pid, err := strconv.ParseUint(strings.TrimSpace(string(body)), 10, 32)
		if err != nil {
			return err
		}
		second, err = lookup(uint32(pid))
		return err
	}
	if err := RequestSuspend(root, capture.Operation, capture.Checkout, nil); err != nil {
		t.Fatalf("legacy request: %v", err)
	}
	legacy, present, err := core.WorkerSuspendRead[core.SuspendRequest](root, core.WorkerSuspendRequest)
	if err != nil || !present || legacy.Worker != identity {
		t.Fatalf("legacy record: %+v %v", legacy, err)
	}
	if err := os.Remove(filepath.Join(root, core.WorkerSuspendRequest)); err != nil {
		t.Fatal(err)
	}
	fenced := false
	request, err := requestQuiescenceOnHost(root, capture.Operation, capture.Checkout, nil, func(value bool) { fenced = value })
	if err != nil || request == nil || !fenced {
		t.Fatalf("request: %+v fenced %v: %v", request, fenced, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	received, err := waitForSuspend(ctx, signal)
	if err != nil || !suspendRequestEqual(received, *request) {
		t.Fatalf("receive: %+v %v", received, err)
	}
	if err := finishSuspend(context.Background(), root, "test-session", received, nil); err != nil {
		t.Fatal(err)
	}
	_ = launcher.Wait()
	if err := core.SpawnChild(exec.Command(exe, "-test.run=^$")); err == nil {
		t.Fatal("worker spawned a new process after quiescence")
	}
	for _, child := range []core.WorkerIdentity{first, second} {
		if child.Pid == 0 {
			t.Fatal("second member was not started between listings")
		}
		if alive, err := child.IsAlive(); err != nil || alive {
			t.Fatalf("member %+v alive=%v: %v", child, alive, err)
		}
	}
	if alive, err := identity.IsAlive(); err != nil || !alive {
		t.Fatalf("worker did not survive drain: %v %v", alive, err)
	}
	receipt, found, err := core.WorkerSuspendRead[core.SuspendReceipt](root, core.WorkerSuspendReceipt)
	if err != nil || !found || receipt.Operation != capture.Operation || receipt.Error != nil {
		t.Fatalf("receipt %+v: %v", receipt, err)
	}
	progress, found, err := core.WorkerSuspendRead[core.SuspendProgress](root, core.WorkerSuspendProgress)
	if err != nil || !found || progress.Operation != capture.Operation {
		t.Fatalf("progress %+v: %v", progress, err)
	}
}

func TestWindowsCheckpointQuiescenceNative(t *testing.T) {
	root := os.Getenv("MJ_CHECKPOINT_JOB_ROOT")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if root == "" {
		root = t.TempDir()
		cmd := exec.Command(exe, "-test.run=^TestWindowsCheckpointQuiescenceNative$", "-test.v")
		cmd.Env = append(os.Environ(), "MJ_CHECKPOINT_JOB_ROOT="+root)
		out, err := core.RunWithInput(cmd, nil)
		if err != nil || !out.Status.Success() {
			t.Fatalf("checkpoint fixture: %v\n%s\n%s", err, out.Stdout, out.Stderr)
		}
		return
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
	capture := core.SuspendCapture{Operation: "checkpoint-op", Checkout: root}
	if err := core.WorkerSuspendWrite(root, core.WorkerSuspendAccepted, capture); err != nil {
		t.Fatal(err)
	}
	child, err := startSuspendTestChild(exe, root, "detached", true)
	if err != nil {
		t.Fatal(err)
	}
	opened, found, err := core.OpenWorkerJob(identity)
	if err != nil || !found {
		t.Fatalf("open job: %v", err)
	}
	defer opened.Close()
	members, err := opened.WorkerMembers()
	if err != nil {
		t.Fatal(err)
	}
	var member core.WorkerIdentity
	for _, candidate := range members {
		if candidate.Pid == uint32(child.Process.Pid) {
			member = candidate
		}
	}
	if member.Pid == 0 {
		t.Fatal("detached member not in checkpoint job")
	}
	wrong := capture
	wrong.Operation = "wrong-op"
	if err := quiesceCheckpointCheckout(root, "test-session", &wrong); err == nil {
		t.Fatal("accepted a mismatched capture")
	}
	if alive, err := member.IsAlive(); err != nil || !alive {
		t.Fatalf("refusal stopped member: %v %v", alive, err)
	}
	if err := quiesceCheckpointCheckout(root, "test-session", &capture); err != nil {
		t.Fatal(err)
	}
	_ = child.Wait()
	if alive, err := member.IsAlive(); err != nil || alive {
		t.Fatalf("member survived: %v %v", alive, err)
	}
	if alive, err := identity.IsAlive(); err != nil || !alive {
		t.Fatalf("capture worker did not survive: %v %v", alive, err)
	}
}
