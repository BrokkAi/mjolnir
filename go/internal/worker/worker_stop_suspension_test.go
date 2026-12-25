// Port of the tests of mj-worker/src/worker_stop/suspension.rs
// (publication_tests and accepted_scope_tests).
//
// Linux and macOS only: a Windows worker does not suspend (#1795).

//go:build linux || darwin

package worker

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestQuiescenceFencesAVisibleRequestEvenWhenPublicationFails(t *testing.T) {
	for _, visible := range []bool{false, true} {
		root := t.TempDir()
		sender, receiver := newRuntimeEventChannel(1)
		gate := receiver.gate
		request := core.SuspendRequest{
			Operation:     "operation",
			Worker:        core.WorkerIdentity{Pid: 42, Start: 1},
			Checkout:      root,
			ChildSessions: []string{},
		}
		woke := false
		gate.mu.Lock()
		err := publishAndWake(root, &request,
			func(closed bool) { gate.quiesced = closed },
			func(root string, request *core.SuspendRequest) error {
				if visible {
					if err := core.WorkerSuspendWrite(root, core.WorkerSuspendRequest, *request); err != nil {
						return err
					}
				}
				return errors.New("injected publication failure")
			},
			func() { woke = true })
		quiesced := gate.quiesced
		gate.mu.Unlock()
		if err == nil {
			t.Fatalf("visible=%v: the publication failure was swallowed", visible)
		}
		if quiesced != visible {
			t.Fatalf("visible=%v: quiesced = %v", visible, quiesced)
		}
		if woke != visible {
			t.Fatalf("visible=%v: woke = %v", visible, woke)
		}
		sendErr := sender.Send(context.Background(), core.RuntimeEventWarning{Message: "event"})
		if (sendErr != nil) != visible {
			t.Fatalf("visible=%v: send error = %v", visible, sendErr)
		}
	}
}

func TestQuiescencePublicationErrorUsesOnlyTheReadableDurableRequest(t *testing.T) {
	for _, scenario := range []string{"attempted", "different", "checkout", "children", "unreadable", "absent"} {
		root := t.TempDir()
		request := core.SuspendRequest{
			Operation:     "attempted",
			Worker:        core.WorkerIdentity{Pid: 42, Start: 1},
			Checkout:      root,
			ChildSessions: []string{},
		}
		fenced, woke := false, false
		err := publishAndWake(root, &request,
			func(value bool) { fenced = value },
			func(root string, request *core.SuspendRequest) error {
				switch scenario {
				case "attempted":
					if err := core.WorkerSuspendWrite(root, core.WorkerSuspendRequest, *request); err != nil {
						return err
					}
				case "different":
					other := *request
					other.Operation = "other"
					if err := core.WorkerSuspendWrite(root, core.WorkerSuspendRequest, other); err != nil {
						return err
					}
				case "checkout":
					other := *request
					other.Checkout = filepath.Join(root, "different")
					if err := core.WorkerSuspendWrite(root, core.WorkerSuspendRequest, other); err != nil {
						return err
					}
				case "children":
					other := *request
					other.ChildSessions = append(slices.Clone(other.ChildSessions), "different")
					if err := core.WorkerSuspendWrite(root, core.WorkerSuspendRequest, other); err != nil {
						return err
					}
				case "unreadable":
					if err := os.WriteFile(filepath.Join(root, core.WorkerSuspendRequest), []byte("not json"), 0o666); err != nil {
						return err
					}
				case "absent":
				default:
					panic("unknown scenario")
				}
				return errors.New("injected write error")
			},
			func() { woke = true })
		if err == nil {
			t.Fatalf("%s: the write error was swallowed", scenario)
		}
		if fenced != (scenario != "absent") {
			t.Fatalf("%s: fenced = %v", scenario, fenced)
		}
		if woke != fenced {
			t.Fatalf("%s: woke = %v, fenced = %v", scenario, woke, fenced)
		}
		var durable *FencedSuspendRequest
		found := errors.As(err, &durable)
		if found != (scenario == "attempted") {
			t.Fatalf("%s: carries a durable request = %v", scenario, found)
		}
		if found && durable.Request.Operation != "attempted" {
			t.Fatalf("%s: durable operation = %q", scenario, durable.Request.Operation)
		}
	}
}

func TestSuspensionCompletedReceiptRequiresTheAcceptedScope(t *testing.T) {
	root := t.TempDir()
	scope := core.SuspendCapture{Operation: "op", Checkout: root, ChildSessions: []string{"child"}}
	if err := core.WorkerSuspendWrite(root, core.WorkerSuspendReceipt, core.SuspendReceipt{Operation: "op"}); err != nil {
		t.Fatal(err)
	}
	call := func(checkout string, children []string, required bool) (*core.SuspendRequest, error) {
		delivery := hostSuspend
		if required {
			delivery = checkedMove
		}
		return requestWithGate(root, "op", checkout, children, delivery, func(bool) {
			t.Error("receipt must not fence")
		})
	}
	if err := core.WorkerSuspendWrite(root, core.WorkerSuspendAccepted, scope); err != nil {
		t.Fatal(err)
	}
	if request, err := call(root, []string{"child"}, true); err != nil || request != nil {
		t.Fatalf("a matching scope: request = %v, err = %v", request, err)
	}
	if _, err := call(filepath.Join(root, "wrong"), []string{"child"}, true); err == nil {
		t.Fatal("a wrong checkout was accepted")
	}
	if _, err := call(root, []string{"wrong"}, true); err == nil {
		t.Fatal("wrong child sessions were accepted")
	}
	if err := os.Remove(filepath.Join(root, core.WorkerSuspendAccepted)); err != nil {
		t.Fatal(err)
	}
	if _, err := call(root, []string{}, true); err == nil {
		t.Fatal("a missing acceptance was accepted")
	}
	if _, err := call(root, []string{}, false); err == nil {
		t.Fatal("a missing acceptance was accepted without the scope requirement")
	}
	if err := core.WorkerSuspendWrite(root, core.WorkerSuspendAccepted, "op"); err != nil {
		t.Fatal(err)
	}
	if _, err := call(root, []string{}, true); err == nil {
		t.Fatal("a legacy acceptance satisfied the scope requirement")
	}
	if request, err := call(root, []string{}, false); err != nil || request != nil {
		t.Fatalf("a legacy acceptance: request = %v, err = %v", request, err)
	}
}

func TestQuiescencePreconditionFailureDoesNotFenceEvents(t *testing.T) {
	root := t.TempDir()
	_, receiver := newRuntimeEventChannel(1)
	gate := receiver.gate
	gate.mu.Lock()
	defer gate.mu.Unlock()
	if _, err := requestWithGate(root, "operation", root, []string{}, hostSuspend, func(closed bool) {
		gate.quiesced = closed
	}); err == nil {
		t.Fatal("a request without an acceptance succeeded")
	}
	if gate.quiesced {
		t.Fatal("a failed precondition fenced the events")
	}
}

func TestSuspendSignalWaitIgnoresMismatchedRequestUntilScopeMatches(t *testing.T) {
	root := t.TempDir()
	worker := core.WorkerIdentity{Pid: 4242, Start: 7}
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGUSR1)
	defer signal.Stop(signals)
	suspendSignal := &SuspendSignal{root: root, worker: worker, signals: signals}
	base := core.SuspendRequest{
		Operation:     "op",
		Worker:        worker,
		Checkout:      root,
		ChildSessions: []string{"child-b", "child-a"},
	}
	waitFor := func() (core.SuspendRequest, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		return suspendSignal.wait(ctx)
	}
	// Missing acceptance must never wake cooperative shutdown.
	if err := core.WorkerSuspendWrite(root, core.WorkerSuspendRequest, base); err != nil {
		t.Fatal(err)
	}
	if _, err := waitFor(); err == nil {
		t.Fatal("missing acceptance must not wake shutdown")
	}
	accepted := core.SuspendCapture{Operation: "op", Checkout: root, ChildSessions: []string{"child-a", "child-b"}}
	if err := core.WorkerSuspendWrite(root, core.WorkerSuspendAccepted, accepted); err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"operation", "checkout", "children"} {
		bad := base
		switch field {
		case "operation":
			bad.Operation = "other"
		case "checkout":
			bad.Checkout = filepath.Join(root, "other")
		default:
			bad.ChildSessions = []string{"child-a"}
		}
		if err := core.WorkerSuspendWrite(root, core.WorkerSuspendRequest, bad); err != nil {
			t.Fatal(err)
		}
		if _, err := waitFor(); err == nil {
			t.Fatalf("mismatched %s must not wake shutdown", field)
		}
	}
	// Scoped acceptance matches unordered child_sessions and wakes shutdown.
	if err := core.WorkerSuspendWrite(root, core.WorkerSuspendRequest, base); err != nil {
		t.Fatal(err)
	}
	matched, err := waitFor()
	if err != nil {
		t.Fatalf("matching scoped request must wake shutdown: %v", err)
	}
	if !suspendRequestEqual(matched, base) {
		t.Fatalf("matched %+v, want %+v", matched, base)
	}
	// Legacy string acceptance remains readable at the worker boundary.
	if err := core.WorkerSuspendWrite(root, core.WorkerSuspendAccepted, "op"); err != nil {
		t.Fatal(err)
	}
	legacy, err := waitFor()
	if err != nil {
		t.Fatalf("legacy string acceptance must remain compatible: %v", err)
	}
	if !suspendRequestEqual(legacy, base) {
		t.Fatalf("legacy %+v, want %+v", legacy, base)
	}
}

func TestRequestRefusesMismatchedPersistedRequestForLiveWorker(t *testing.T) {
	root := t.TempDir()
	owner, err := WorkerRootOwnerAcquire(root)
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Release()
	RecordStartupStep(root, "ready")
	pid := uint32(os.Getpid())
	entry, found, err := processTableLookup(pid)
	if err != nil || !found {
		t.Fatalf("this process is not in the process table: %v", err)
	}
	worker := core.WorkerIdentity{Pid: pid, Start: entry.start}
	if err := core.WorkerSuspendWrite(root, core.WorkerSuspendCapability, worker); err != nil {
		t.Fatal(err)
	}
	accepted := core.SuspendCapture{Operation: "op", Checkout: root, ChildSessions: []string{"child-a", "child-b"}}
	if err := core.WorkerSuspendWrite(root, core.WorkerSuspendAccepted, accepted); err != nil {
		t.Fatal(err)
	}
	mismatched := core.SuspendRequest{Operation: "op", Worker: worker, Checkout: root, ChildSessions: []string{"child-a"}}
	if err := core.WorkerSuspendWrite(root, core.WorkerSuspendRequest, mismatched); err != nil {
		t.Fatal(err)
	}
	err = RequestSuspend(root, "op", root, []string{"child-a", "child-b"})
	if err == nil || !strings.Contains(err.Error(), "persisted suspend request scope does not match accepted suspend") {
		t.Fatalf("error = %v", err)
	}
	stored, found, err := core.WorkerSuspendRead[core.SuspendRequest](root, core.WorkerSuspendRequest)
	if err != nil || !found || !suspendRequestEqual(stored, mismatched) {
		t.Fatalf("the persisted request changed: %+v, found = %v, err = %v", stored, found, err)
	}
}

func TestRequestChecksScopeBeforeReusingAReceipt(t *testing.T) {
	root := t.TempDir()
	if err := core.WorkerSuspendWrite(root, core.WorkerSuspendReceipt, core.SuspendReceipt{Operation: "op"}); err != nil {
		t.Fatal(err)
	}
	if err := RequestSuspend(root, "op", root, []string{"child"}); err == nil {
		t.Fatal("a receipt without an acceptance was reused")
	}
	accepted := core.SuspendCapture{Operation: "op", Checkout: root, ChildSessions: []string{"child"}}
	if err := core.WorkerSuspendWrite(root, core.WorkerSuspendAccepted, accepted); err != nil {
		t.Fatal(err)
	}
	if err := RequestSuspend(root, "op", filepath.Join(root, "wrong"), []string{"child"}); err == nil {
		t.Fatal("a wrong checkout reused the receipt")
	}
	if err := RequestSuspend(root, "op", root, []string{"other"}); err == nil {
		t.Fatal("wrong child sessions reused the receipt")
	}
	if err := RequestSuspend(root, "op", root, []string{"child"}); err != nil {
		t.Fatal(err)
	}
}

// Darwin can hide the environment of /bin/sh from KERN_PROCARGS2.
// Use the test binary's fake harness so the marker is observable.
func spawnMarkedChild(t *testing.T, sessionID string) *exec.Cmd {
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ready := filepath.Join(t.TempDir(), "harness.pid")
	child := exec.Command(executable)
	child.Env = append(os.Environ(), fakeHarnessPidFile+"="+ready, "MJ_SESSION_ID="+sessionID)
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = child.Process.Kill()
		_ = child.Wait()
	})
	testSupportWaitFor("the marked harness to start", func() struct{} {
		for {
			if _, err := os.Stat(ready); err == nil {
				return struct{}{}
			}
			time.Sleep(10 * time.Millisecond)
		}
	})
	if !markedProcess(uint32(child.Process.Pid), sessionID) {
		t.Fatal("test child must carry its session marker")
	}
	return child
}

func processAlive(child *exec.Cmd) bool {
	return child.Process.Signal(syscall.Signal(0)) == nil
}

func TestMismatchedCaptureRefusalKeepsUnrelatedMarkedProcessAlive(t *testing.T) {
	root := t.TempDir()
	unrelated, err := core.NewSessionID()
	if err != nil {
		t.Fatal(err)
	}
	accepted := core.SuspendCapture{Operation: "op", Checkout: root, ChildSessions: []string{"accepted-child"}}
	if err := core.WorkerSuspendWrite(root, core.WorkerSuspendAccepted, accepted); err != nil {
		t.Fatal(err)
	}
	child := spawnMarkedChild(t, unrelated)
	wrong := accepted
	wrong.ChildSessions = []string{unrelated}
	result := terminateSessionProcesses(root, "test-parent", &wrong, drainCheckpoint)
	alive := processAlive(child)
	if result == nil {
		t.Fatal("a mismatched capture was not refused")
	}
	if !alive {
		t.Fatal("mismatched capture must not kill the unrelated process")
	}
}

// TestFinishRefusesMismatchedScopeAndPreservesChild runs in a child process
// of the test binary, as the Rust test does: finish stops processes the
// worker owns.
func TestFinishRefusesMismatchedScopeAndPreservesChild(t *testing.T) {
	const marker = "MJ_TEST_ACCEPTED_SCOPE_FINISH"
	if os.Getenv(marker) == "" {
		executable, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		command := exec.Command(executable, "-test.run=^TestFinishRefusesMismatchedScopeAndPreservesChild$", "-test.v")
		command.Env = append(os.Environ(), marker+"=1")
		output, err := command.CombinedOutput()
		if err != nil {
			t.Fatalf("%v\n%s", err, output)
		}
		return
	}
	root := t.TempDir()
	unrelated, err := core.NewSessionID()
	if err != nil {
		t.Fatal(err)
	}
	accepted := core.SuspendCapture{Operation: "operation", Checkout: root, ChildSessions: []string{"accepted-child"}}
	if err := core.WorkerSuspendWrite(root, core.WorkerSuspendAccepted, accepted); err != nil {
		t.Fatal(err)
	}
	child := spawnMarkedChild(t, unrelated)
	request := core.SuspendRequest{
		Operation:     "operation",
		Worker:        core.WorkerIdentity{Pid: uint32(os.Getpid()), Start: 1},
		Checkout:      root,
		ChildSessions: []string{unrelated},
	}
	flushFailed := "flush failed"
	if err := finishSuspend(context.Background(), root, "test-parent", request, &flushFailed); err != nil {
		t.Fatal(err)
	}
	alive := processAlive(child)
	receipt, found, err := core.WorkerSuspendRead[core.SuspendReceipt](root, core.WorkerSuspendReceipt)
	if err != nil || !found {
		t.Fatalf("no receipt: %v", err)
	}
	if receipt.Error == nil {
		t.Fatal("the receipt carries no error")
	}
	message := *receipt.Error
	if !alive {
		t.Fatal("scope refusal must preserve the marked child")
	}
	if !strings.Contains(message, "flush failed") || !strings.Contains(message, "suspend scope does not match acceptance") {
		t.Fatalf("receipt error = %s", message)
	}
}

func TestSuspendAttachedCheckpointDrainsOnlyMarkedWriters(t *testing.T) {
	root := t.TempDir()
	id, err := core.NewSessionID()
	if err != nil {
		t.Fatal(err)
	}
	capture := core.SuspendCapture{Operation: "op", Checkout: root, SkipCheckoutHolders: true}
	if err := core.WorkerSuspendWrite(root, core.WorkerSuspendAccepted, capture); err != nil {
		t.Fatal(err)
	}
	t.Chdir(root) // The checkpoint launcher's own cwd would block a strict capture.
	child := spawnMarkedChild(t, id)
	if err := quiesceCheckpointCheckout(root, id, &capture); err != nil {
		t.Fatal(err)
	}
	if entry, found, err := processTableLookup(uint32(child.Process.Pid)); err != nil || found && !entry.zombie {
		t.Fatal("marked writer survived checkpoint capture")
	}
}

// The borrowed worker is a sibling of the parent worker. Stopping the
// parent must leave it for the daemon, and the checkpoint worker must
// still drain it and refuse an unrelated holder of the managed checkout.
func TestIdleSuspendDrainsBorrowersOnlyAtCheckpoint(t *testing.T) {
	const marker = "MJ_TEST_IDLE_SUSPEND_PARENT_ROOT"
	if root := os.Getenv(marker); root != "" {
		relayTestsOwnOrphans(t)
		request, found, err := core.WorkerSuspendRead[core.SuspendRequest](root, core.WorkerSuspendRequest)
		if err != nil || !found {
			t.Fatalf("read idle request: %v", err)
		}
		if err := finishSuspend(t.Context(), root, "test-parent", request, nil); err != nil {
			t.Fatal(err)
		}
		return
	}
	root := t.TempDir()
	checkout := t.TempDir()
	t.Chdir(checkout)
	id, err := core.NewSessionID()
	if err != nil {
		t.Fatal(err)
	}
	borrower := spawnMarkedChild(t, id)
	capture := core.SuspendCapture{Operation: "op", Checkout: checkout, ChildSessions: []string{id}}
	request := core.SuspendRequest{Operation: capture.Operation, Checkout: checkout, ChildSessions: capture.ChildSessions, ParentFirst: true}
	if err := core.WorkerSuspendWrite(root, core.WorkerSuspendAccepted, capture); err != nil {
		t.Fatal(err)
	}
	if err := core.WorkerSuspendWrite(root, core.WorkerSuspendRequest, request); err != nil {
		t.Fatal(err)
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	parent := exec.Command(executable, "-test.run=^"+t.Name()+"$")
	parent.Env = append(os.Environ(), marker+"="+root)
	if output, err := parent.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, output)
	}
	receipt, found, err := core.WorkerSuspendRead[core.SuspendReceipt](root, core.WorkerSuspendReceipt)
	if err != nil || !found {
		t.Fatalf("missing parent receipt: %v", err)
	}
	if receipt.Error != nil {
		t.Fatal(*receipt.Error)
	}
	alive := func() bool {
		entry, found, err := processTableLookup(uint32(borrower.Process.Pid))
		if err != nil {
			t.Fatal(err)
		}
		return found && !entry.zombie
	}
	if !alive() {
		t.Fatal("parent stopped the borrower")
	}
	if err := quiesceCheckpointCheckout(root, "test-parent", &capture); err == nil || !strings.Contains(err.Error(), "cannot prove") {
		t.Fatalf("checkpoint ignored outside holder: %v", err)
	}
	if alive() {
		t.Fatal("checkpoint did not drain the borrower")
	}
}

// A process that lost its parent in the worker's shutdown and shows no session
// marker is still ended when it was recorded before, and a process that has
// taken the ID of a recorded one is not. Both are children of this test here,
// so the worker of the fixture cannot find either by itself on any system.
func TestAParkEndsRecordedProcessesThatOnlyTheRecordStillNames(t *testing.T) {
	const marker = "MJ_TEST_PARK_RECORDED_PIDS"
	if pids := strings.Fields(os.Getenv(marker)); len(pids) == 2 {
		relayTestsOwnOrphans(t)
		detached := exec.Command("sleep", "600")
		detached.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		if err := detached.Start(); err != nil {
			t.Fatal(err)
		}
		table, err := processTableList()
		if err != nil {
			t.Fatal(err)
		}
		known := stopTreeOfThisProcess(table)
		if !slices.ContainsFunc(known.members, func(member processEntry) bool { return member.pid == uint32(detached.Process.Pid) }) {
			t.Fatal("the record lacks a child that leads a session of its own")
		}
		if err := detached.Process.Kill(); err != nil {
			t.Fatal(err)
		}
		_ = detached.Wait()
		for index, text := range pids {
			pid, err := strconv.ParseUint(text, 10, 32)
			if err != nil {
				t.Fatal(err)
			}
			entry, found, err := processTableLookup(uint32(pid))
			if err != nil || !found {
				t.Fatalf("look up process %d: %v", pid, err)
			}
			if index == 1 {
				entry.start-- // The record's process ended and its ID was used again.
			}
			known.members = append(known.members, entry)
		}
		root := t.TempDir()
		if err := drainSessionProcesses(root, "00000000000000000000000000000000", &core.SuspendCapture{}, drainLiveParent, known); err != nil {
			t.Fatal(err)
		}
		if entries, err := os.ReadDir(root); err != nil || len(entries) != 0 {
			t.Fatalf("the drain left %v in the root: %v", entries, err)
		}
		return
	}
	var pids []string
	var processes []*exec.Cmd
	for range 2 {
		process := exec.Command("sleep", "600")
		if err := process.Start(); err != nil {
			t.Fatal(err)
		}
		processes = append(processes, process)
		pids = append(pids, strconv.Itoa(process.Process.Pid))
	}
	recorded := make(chan struct{})
	go func() {
		defer close(recorded)
		_ = processes[0].Wait() // It is killed, so it reports a failure.
	}()
	t.Cleanup(func() {
		_ = processes[0].Process.Kill()
		<-recorded
		_ = processes[1].Process.Kill()
		_ = processes[1].Wait()
	})
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	fixture := exec.Command(executable, "-test.run=^"+t.Name()+"$")
	fixture.Env = append(os.Environ(), marker+"="+strings.Join(pids, " "))
	if output, err := fixture.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, output)
	}
	select {
	case <-recorded:
	case <-time.After(20 * time.Second):
		t.Fatal("the recorded process survived")
	}
	if entry, found, err := processTableLookup(uint32(processes[1].Process.Pid)); err != nil || !found || entry.zombie {
		t.Fatalf("a process that reused a recorded ID was ended: found %v, %v", found, err)
	}
}
