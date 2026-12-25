package worker

import (
	"context"
	"errors"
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
		body, err := core.ReadSharedFile(path)
		if err == nil {
			return body, nil
		}
		// Windows briefly reports a sharing violation as the marker is published.
		if !os.IsNotExist(err) && !errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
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
	case "abandoned park":
		testWindowsAbandonedPark(t, exe, root)
		return
	}
	for _, role := range []string{"worker", "abandoned park"} {
		cmd := exec.Command(exe, "-test.run=^TestWindowsSuspendJobProcesses$", "-test.v")
		cmd.Env = append(os.Environ(), "MJ_SUSPEND_JOB_ROLE="+role, "MJ_SUSPEND_JOB_ROOT="+t.TempDir())
		output, err := core.RunWithInput(cmd, nil)
		if err != nil || !output.Status.Success() {
			t.Fatalf("%s fixture: %v\n%s\n%s", role, err, output.Stdout, output.Stderr)
		}
	}
}

// A worker that ends itself after it agreed to a park ends the detached
// processes of its job first and records no suspend.
func testWindowsAbandonedPark(t *testing.T, exe, root string) {
	t.Helper()
	identity, err := core.CurrentWorkerIdentity()
	if err != nil {
		t.Fatal(err)
	}
	job, err := core.OwnedJobAssignCurrentProcessNamed(core.WorkerJobName(identity.Pid, fmt.Sprintf("win:%d", identity.Start)))
	if err != nil {
		t.Fatal(err)
	}
	core.EnableWindowsWorkerSpawnGate()
	child, err := startSuspendTestChild(exe, root, "detached", true)
	if err != nil {
		t.Fatal(err)
	}
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		_ = child.Wait() // It is killed, so it reports a failure.
	}()
	if err := planParkEnd(root, "test-session")(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-ended:
	case <-time.After(20 * time.Second):
		t.Fatal("the detached process outlived the drain")
	}
	if ids, err := job.WorkerProcessIDs(); err != nil || len(ids) != 1 || ids[0] != identity.Pid {
		t.Fatalf("the job still holds %v: %v", ids, err)
	}
	if entries, err := os.ReadDir(root); err != nil || len(entries) != 0 {
		t.Fatalf("the drain left %v in the root: %v", entries, err)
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
		ids, err := handle.WorkerProcessIDs()
		if err != nil {
			return core.WorkerIdentity{}, err
		}
		members, err := handle.WorkerMembers(ids)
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
	request, err := requestQuiescenceOnHost(root, core.RelayRequestRequestQuiesce{Operation: capture.Operation, Checkout: capture.Checkout}, func(value bool) { fenced = value })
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
	core.EnableWindowsWorkerSpawnGate()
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
	ids, err := opened.WorkerProcessIDs()
	if err != nil {
		t.Fatal(err)
	}
	members, err := opened.WorkerMembers(ids)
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

// The only non-worker member exits after spawning a detached child, after the
// raw list but before the drain opens the listed PID.
func TestWindowsSuspendSnapshotRaceNative(t *testing.T) {
	role, root := os.Getenv("MJ_SNAPSHOT_ROLE"), os.Getenv("MJ_SNAPSHOT_ROOT")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	start := func(role string, detached bool) (*exec.Cmd, error) {
		cmd := exec.Command(exe, "-test.run=^TestWindowsSuspendSnapshotRaceNative$")
		cmd.Env = append(os.Environ(), "MJ_SNAPSHOT_ROLE="+role, "MJ_SNAPSHOT_ROOT="+root)
		if detached {
			cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.DETACHED_PROCESS | windows.CREATE_NEW_PROCESS_GROUP}
		}
		return cmd, cmd.Start()
	}
	switch role {
	case "descendant":
		time.Sleep(time.Minute)
		return
	case "racer":
		if err := core.AtomicWrite(filepath.Join(root, "ready"), nil); err != nil {
			t.Fatal(err)
		}
		if _, err := waitSuspendTestFile(filepath.Join(root, "trigger")); err != nil {
			t.Fatal(err)
		}
		child, err := start("descendant", true)
		if err != nil {
			t.Fatal(err)
		}
		if err := core.AtomicWrite(filepath.Join(root, "late"), []byte(strconv.Itoa(child.Process.Pid))); err != nil {
			t.Fatal(err)
		}
		return
	case "worker":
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
		capture := core.SuspendCapture{Operation: "snapshot-op", Checkout: root}
		if err := core.WorkerSuspendWrite(root, core.WorkerSuspendAccepted, capture); err != nil {
			t.Fatal(err)
		}
		racer, err := start("racer", false)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := waitSuspendTestFile(filepath.Join(root, "ready")); err != nil {
			t.Fatal(err)
		}
		var late core.WorkerIdentity
		windowsSuspendAfterListing = func() error {
			windowsSuspendAfterListing = nil
			if err := os.WriteFile(filepath.Join(root, "trigger"), nil, 0600); err != nil {
				return err
			}
			body, err := waitSuspendTestFile(filepath.Join(root, "late"))
			if err != nil {
				return err
			}
			if err := racer.Wait(); err != nil {
				return err
			}
			pid, err := strconv.ParseUint(strings.TrimSpace(string(body)), 10, 32)
			if err != nil {
				return err
			}
			handle, found, err := core.OpenWorkerJob(identity)
			if err != nil {
				return err
			}
			if !found {
				return fmt.Errorf("owner job missing")
			}
			defer handle.Close()
			ids, err := handle.WorkerProcessIDs()
			if err != nil {
				return err
			}
			members, err := handle.WorkerMembers(ids)
			if err != nil {
				return err
			}
			for _, member := range members {
				if member.Pid == uint32(pid) {
					late = member
					return nil
				}
			}
			return fmt.Errorf("late child %d missing", pid)
		}
		request := core.SuspendRequest{Operation: capture.Operation, Worker: identity, Checkout: root}
		if err := finishSuspend(context.Background(), root, "test-session", request, nil); err != nil {
			t.Fatal(err)
		}
		if late.Pid == 0 {
			t.Fatal("late member was not observed")
		}
		if alive, err := late.IsAlive(); err != nil || alive {
			t.Fatalf("late member alive=%v: %v", alive, err)
		}
		return
	default:
		root = t.TempDir()
		cmd, err := start("worker", false)
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Wait(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestWindowsSuspendBorrowedJobsNative(t *testing.T) {
	role, base := os.Getenv("MJ_BORROW_JOB_ROLE"), os.Getenv("MJ_BORROW_JOB_BASE")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	start := func(role string) (*exec.Cmd, error) {
		cmd := exec.Command(exe, "-test.run=^TestWindowsSuspendBorrowedJobsNative$")
		cmd.Env = append(os.Environ(), "MJ_BORROW_JOB_ROLE="+role, "MJ_BORROW_JOB_BASE="+base)
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		return cmd, cmd.Start()
	}
	const liveID = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const deadID = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	const joblessID = "cccccccccccccccccccccccccccccccc"
	const removedID = "dddddddddddddddddddddddddddddddd"
	switch role {
	case "grandchild":
		time.Sleep(time.Minute)
		return
	case "borrowed", "dead", "jobless":
		id := liveID
		if role == "dead" {
			id = deadID
		}
		if role == "jobless" {
			id = joblessID
		}
		root := filepath.Join(base, id)
		identity, err := core.CurrentWorkerIdentity()
		if err != nil {
			t.Fatal(err)
		}
		if role != "jobless" {
			job, err := core.OwnedJobAssignCurrentProcessNamed(core.WorkerJobName(identity.Pid, fmt.Sprintf("win:%d", identity.Start)))
			if err != nil {
				t.Fatal(err)
			}
			_ = job
		}
		owner, err := WorkerRootOwnerAcquire(root)
		if err != nil {
			t.Fatal(err)
		}
		defer owner.Release()
		if err := owner.WriteControlIdentity(); err != nil {
			t.Fatal(err)
		}
		if role == "borrowed" {
			child, err := start("grandchild")
			if err != nil {
				t.Fatal(err)
			}
			if err := core.AtomicWrite(filepath.Join(root, "child"), []byte(strconv.Itoa(child.Process.Pid))); err != nil {
				t.Fatal(err)
			}
		}
		if err := core.AtomicWrite(filepath.Join(root, "ready"), nil); err != nil {
			t.Fatal(err)
		}
		if _, err := waitSuspendTestFile(filepath.Join(root, "stop")); err != nil {
			t.Fatal(err)
		}
		return
	case "owner":
		root := filepath.Join(base, "owner")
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
		borrowed, err := borrowedWindowsIdentity(root, liveID)
		if err != nil || borrowed == nil {
			t.Fatalf("borrowed identity: %v", err)
		}
		ownerIDs, err := job.WorkerProcessIDs()
		if err != nil {
			t.Fatal(err)
		}
		for _, pid := range ownerIDs {
			if pid == borrowed.Pid {
				t.Fatal("borrowed worker unexpectedly belongs to the owner job")
			}
		}
		body, err := waitSuspendTestFile(filepath.Join(base, liveID, "child"))
		if err != nil {
			t.Fatal(err)
		}
		pid, err := strconv.ParseUint(strings.TrimSpace(string(body)), 10, 32)
		if err != nil {
			t.Fatal(err)
		}
		handle, found, err := core.OpenWorkerJob(*borrowed)
		if err != nil || !found {
			t.Fatalf("borrowed job: %v", err)
		}
		ids, err := handle.WorkerProcessIDs()
		if err != nil {
			t.Fatal(err)
		}
		members, err := handle.WorkerMembers(ids)
		if err != nil {
			t.Fatal(err)
		}
		var grandchild core.WorkerIdentity
		for _, member := range members {
			if member.Pid == uint32(pid) {
				grandchild = member
			}
		}
		handle.Close()
		if grandchild.Pid == 0 {
			t.Fatal("borrowed child not in job")
		}
		deadIdentity, err := borrowedWindowsIdentity(root, deadID)
		if err != nil || deadIdentity == nil {
			t.Fatalf("dead identity: %v", err)
		}
		if alive, err := deadIdentity.IsAlive(); err != nil || alive {
			t.Fatalf("dead worker alive=%v: %v", alive, err)
		}
		jobless, err := start("jobless")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := waitSuspendTestFile(filepath.Join(base, joblessID, "ready")); err != nil {
			t.Fatal(err)
		}
		wrong := core.SuspendCapture{Operation: "borrow-op", Checkout: root, ChildSessions: []string{joblessID}}
		if err := terminateSessionProcesses(root, "owner", &wrong, drainLiveCheckout); err == nil {
			t.Fatal("accepted a live borrower without its named job")
		}
		if err := os.WriteFile(filepath.Join(base, joblessID, "stop"), nil, 0600); err != nil {
			t.Fatal(err)
		}
		if err := jobless.Wait(); err != nil {
			t.Fatal(err)
		}
		capture := core.SuspendCapture{Operation: "borrow-op", Checkout: root, ChildSessions: []string{liveID, deadID, removedID}}
		if err := core.WorkerSuspendWrite(root, core.WorkerSuspendAccepted, capture); err != nil {
			t.Fatal(err)
		}
		request := core.SuspendRequest{Operation: capture.Operation, Worker: identity, Checkout: root, ChildSessions: capture.ChildSessions}
		if err := finishSuspend(context.Background(), root, "owner", request, nil); err != nil {
			t.Fatal(err)
		}
		for _, member := range []core.WorkerIdentity{*borrowed, grandchild} {
			if alive, err := member.IsAlive(); err != nil || alive {
				t.Fatalf("borrowed member %+v alive=%v: %v", member, alive, err)
			}
		}
		receipt, found, err := core.WorkerSuspendRead[core.SuspendReceipt](root, core.WorkerSuspendReceipt)
		if err != nil || !found || receipt.Error != nil {
			t.Fatalf("receipt %+v: %v", receipt, err)
		}
		return
	default:
		base = t.TempDir()
		live, err := start("borrowed")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = os.WriteFile(filepath.Join(base, liveID, "stop"), nil, 0600); _ = live.Wait() }()
		if _, err := waitSuspendTestFile(filepath.Join(base, liveID, "ready")); err != nil {
			t.Fatal(err)
		}
		dead, err := start("dead")
		if err != nil {
			t.Fatal(err)
		}
		deadWaited := false
		defer func() {
			if !deadWaited {
				_ = os.WriteFile(filepath.Join(base, deadID, "stop"), nil, 0600)
				_ = dead.Wait()
			}
		}()
		if _, err := waitSuspendTestFile(filepath.Join(base, deadID, "ready")); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(base, deadID, "stop"), nil, 0600); err != nil {
			t.Fatal(err)
		}
		if err := dead.Wait(); err != nil {
			t.Fatal(err)
		}
		deadWaited = true
		cmd := exec.Command(exe, "-test.run=^TestWindowsSuspendBorrowedJobsNative$", "-test.v")
		cmd.Env = append(os.Environ(), "MJ_BORROW_JOB_ROLE=owner", "MJ_BORROW_JOB_BASE="+base)
		out, err := core.RunWithInput(cmd, nil)
		if err != nil || !out.Status.Success() {
			t.Fatalf("owner fixture: %v\n%s\n%s", err, out.Stdout, out.Stderr)
		}
	}
}
