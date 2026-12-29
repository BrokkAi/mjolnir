// Port of the tests in mj-worker/src/worker_runtime/root_owner.rs.

package worker

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// The worker root holds the session transcript and harness homes; it must
// never be traversable by other local users (#1409).
func TestAcquiredWorkerRootIsOwnerOnly(t *testing.T) {
	parent := t.TempDir()
	root := filepath.Join(parent, "worker-root")
	owner, err := WorkerRootOwnerAcquire(root)
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Release()
	if err := core.CheckOwnerOnlyPath(root, 0o700); err != nil {
		t.Fatal(err)
	}
}

// Hard-won: #1257: a forked pre-exec child keeps the flock after the Rust owner drops.
func TestRootIsExclusiveBeforeAControlSocketExistsAndReleasedOnDrop(t *testing.T) {
	root := t.TempDir()
	owner, err := WorkerRootOwnerAcquire(root)
	if err != nil {
		t.Fatal(err)
	}
	if contender, err := WorkerRootOwnerAcquire(root); err == nil {
		contender.Release()
		t.Fatal("a second owner must be refused")
	}
	other := t.TempDir()
	independent, err := WorkerRootOwnerAcquire(other)
	if err != nil {
		t.Fatal(err)
	}
	defer independent.Release()
	// Another process holds a copy of the lock's open file description, as
	// a child forked before exec does.
	release := holdForkedLockCopy(t, owner)
	owner.Release()
	acquired, err := WorkerRootOwnerAcquire(root)
	release()
	if err != nil {
		t.Fatal(err)
	}
	acquired.Release()
}

func TestARefusedOwnerCannotModifyTheIncumbentsFiles(t *testing.T) {
	root := t.TempDir()
	owner, err := WorkerRootOwnerAcquire(root)
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Release()
	names := []string{"worker.log", "worker-startup.json", "worker-exit.json", "worker.pid"}
	for _, name := range names {
		if err := os.WriteFile(filepath.Join(root, name), []byte("incumbent"), 0o666); err != nil {
			t.Fatal(err)
		}
	}
	if contender, err := WorkerRootOwnerAcquire(root); err == nil {
		contender.Release()
		t.Fatal("a second owner must be refused")
	}
	for _, name := range names {
		body, err := os.ReadFile(filepath.Join(root, name))
		if err != nil {
			t.Fatal(err)
		}
		if string(body) != "incumbent" {
			t.Fatalf("%s = %q", name, body)
		}
	}
}

// holdForkedLockCopy starts a process that holds a copy of the owner's lock
// file (startLockCopyHolder); the returned function ends it.
func holdForkedLockCopy(t *testing.T, owner *WorkerRootOwner) func() {
	t.Helper()
	child, input := startLockCopyHolder(t, owner.file.File())
	return func() {
		_ = input.Close()
		if err := child.Wait(); err != nil {
			t.Errorf("the child holding the lock file failed: %v", err)
		}
	}
}

const rootOwnerChildEnv = "MJ_ROOT_OWNER_CHILD"

// TestWorkerRootProcessChild is the child process the process tests run;
// without the child variable it does nothing.
func TestWorkerRootProcessChild(t *testing.T) {
	root, ok := os.LookupEnv(rootOwnerChildEnv)
	if !ok {
		return
	}
	switch mode := os.Getenv("MJ_ROOT_OWNER_MODE"); mode {
	case "contender":
		if owner, err := WorkerRootOwnerAcquire(root); err == nil {
			owner.Release()
			t.Fatal("the contender must be refused")
		}
	case "exit-without-drop":
		owner, err := WorkerRootOwnerAcquire(root)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(owner.Root(), "unclean-exit"), []byte("owned"), 0o666); err != nil {
			t.Fatal(err)
		}
		os.Exit(0)
	default:
		rootOwnerPlatformChild(t, root, mode)
	}
}

func rootOwnerChild(t *testing.T, root, mode string) {
	t.Helper()
	command := exec.Command(os.Args[0], "-test.run=^TestWorkerRootProcessChild$")
	command.Env = append(os.Environ(), rootOwnerChildEnv+"="+root, "MJ_ROOT_OWNER_MODE="+mode)
	output, err := core.RunCapturingStdout(command)
	if err != nil {
		t.Fatal(err)
	}
	if !output.Status.Success() {
		t.Fatalf("child %s failed: %s", mode, output.Stdout)
	}
}

func TestASeparateProcessCannotTouchTheIncumbentBeforeSocketBind(t *testing.T) {
	root := t.TempDir()
	owner, err := WorkerRootOwnerAcquire(root)
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Release()
	journal := filepath.Join(root, "relay-events.jsonl")
	if err := os.WriteFile(journal, []byte("incumbent journal"), 0o666); err != nil {
		t.Fatal(err)
	}
	rootOwnerChild(t, root, "contender")
	body, err := os.ReadFile(journal)
	if err != nil {
		t.Fatal(err)
	}
	if string(body) != "incumbent journal" {
		t.Fatalf("journal = %q", body)
	}
}

func TestProcessExitReleasesOwnershipWithoutRustCleanup(t *testing.T) {
	root := t.TempDir()
	rootOwnerChild(t, root, "exit-without-drop")
	if _, err := os.Stat(filepath.Join(root, "unclean-exit")); err != nil {
		t.Fatal(err)
	}
	owner, err := WorkerRootOwnerAcquire(root)
	if err != nil {
		t.Fatal(err)
	}
	owner.Release()
}

func TestExitRecordGateSerializesOrdinaryAndPanicWriters(t *testing.T) {
	gate := NewExitRecordGate()
	var writes []string
	if !gate.RecordOnce(func() {
		writes = append(writes, "ordinary")
		// A panic while the gate is held must neither deadlock nor overlap.
		if gate.RecordOnceNonblocking(func() { writes = append(writes, "reentrant-panic") }) {
			t.Fatal("a re-entrant panic write ran")
		}
	}) {
		t.Fatal("the first writer did not run")
	}
	if gate.RecordOnceNonblocking(func() { writes = append(writes, "later-panic") }) {
		t.Fatal("a panic write ran after the record")
	}
	if gate.RecordOnce(func() { writes = append(writes, "later-ordinary") }) {
		t.Fatal("a second ordinary write ran")
	}
	if len(writes) != 1 || writes[0] != "ordinary" {
		t.Fatalf("writes = %v", writes)
	}

	// A recovered task panic writes if nothing final has been recorded yet,
	// but does not block the worker's actual exit record from superseding it.
	panicFirst := NewExitRecordGate()
	var order []string
	if !panicFirst.RecordOnceNonblocking(func() { order = append(order, "panic") }) {
		t.Fatal("the recovered panic did not write")
	}
	if !panicFirst.RecordOnce(func() { order = append(order, "ordinary") }) {
		t.Fatal("the exit record did not supersede the panic")
	}
	if panicFirst.RecordOnceNonblocking(func() { order = append(order, "post-exit-panic") }) {
		t.Fatal("a panic write ran after the exit record")
	}
	if len(order) != 2 || order[0] != "panic" || order[1] != "ordinary" {
		t.Fatalf("order = %v", order)
	}
}
