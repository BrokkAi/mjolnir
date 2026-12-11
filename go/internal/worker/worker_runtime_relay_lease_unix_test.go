// Port of the managed Node.js lease test in
// mj-worker/src/worker_runtime/relay_tests.rs.
//
// Unix only: the supervisor holds the managed harness and Node.js leases,
// and a Windows worker installs no managed harness and holds no lease
// (#1792).

//go:build unix

package worker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// runtimeRelayDescriptorsOf duplicates every descriptor of this process
// that refers to path, as files a child can inherit.
func runtimeRelayDescriptorsOf(t *testing.T, path string) []*os.File {
	t.Helper()
	target, err := os.Stat(path)
	runtimeRelayMust(t, err)
	wanted, ok := target.Sys().(*syscall.Stat_t)
	if !ok {
		t.Fatalf("no file identity for %s", path)
	}
	entries, err := os.ReadDir("/dev/fd")
	runtimeRelayMust(t, err)
	var files []*os.File
	for _, entry := range entries {
		var fd int
		if _, err := fmt.Sscanf(entry.Name(), "%d", &fd); err != nil {
			continue
		}
		// fstat of the descriptor itself: stat of its /dev/fd entry
		// describes the entry on macOS, not the file it is open on.
		var info syscall.Stat_t
		if err := syscall.Fstat(fd, &info); err != nil || uint64(info.Dev) != uint64(wanted.Dev) || info.Ino != wanted.Ino {
			continue
		}
		duplicate, err := syscall.Dup(fd)
		runtimeRelayMust(t, err)
		files = append(files, os.NewFile(uintptr(duplicate), path))
	}
	return files
}

// Hard-won: 68ad78d60: an unrelated fork kept the supervisor lease locked until exec.
//
// Rust holds an unrelated child between fork and exec, where it still has
// the supervisor's lease descriptor. Go cannot run code in that window, so
// the unrelated child here inherits a duplicate of the same descriptor
// outright and keeps it until the test releases it: the same open lock
// description outliving the supervisor.
func TestAcpSupervisorHoldsTheManagedNodeLeaseForTheProcessTree(t *testing.T) {
	temp := t.TempDir()
	leasePath := filepath.Join(temp, "node/.lease")
	runtimeRelayMkdirAll(t, filepath.Dir(leasePath))
	ready := filepath.Join(temp, "ready")
	script := fmt.Sprintf("touch %s; read line", core.PosixQuote(ready))
	spec := AcpSupervisorSpec{
		Command:             "/bin/sh",
		Args:                []string{"-c", script},
		Environment:         map[string]string{},
		ExcludedEnvironment: []string{},
		Cwd:                 temp,
		HarnessLease:        nil,
		NodeLease:           &leasePath,
	}
	supervisorStdin, heldStdin := runtimeRelayHeldStdin(t)
	task := core.Spawn(func() error {
		return runACPSupervisorWithStreams(context.Background(), spec, supervisorStdin, io.Discard)
	})

	started := testSupportWaitFor("the supervised child to start", func() bool {
		for !runtimeRelayExists(ready) {
			select {
			case <-task.Done():
				return false
			default:
			}
			time.Sleep(10 * time.Millisecond)
		}
		return true
	})
	if !started {
		t.Fatalf("the supervisor stopped before its child started: %s", runtimeRelayTaskEnding(task))
	}
	contender, err := os.OpenFile(leasePath, os.O_RDWR, 0)
	runtimeRelayMust(t, err)
	if err := syscall.Flock(int(contender.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); !errors.Is(err, syscall.EWOULDBLOCK) {
		contender.Close()
		t.Fatalf("the supervisor must hold the managed Node.js lease while the child runs: %v", err)
	}
	contender.Close()

	// Keep an unrelated child holding an inherited copy of the supervisor's
	// lease descriptor.
	inherited := runtimeRelayDescriptorsOf(t, leasePath)
	if len(inherited) == 0 {
		t.Fatal("the supervisor holds no lease descriptor")
	}
	unrelated := exec.Command("/bin/sh", "-c", "cat >/dev/null")
	unrelated.ExtraFiles = inherited
	unrelatedInput, err := unrelated.StdinPipe()
	runtimeRelayMust(t, err)
	runtimeRelayMust(t, unrelated.Start())
	for _, file := range inherited {
		file.Close()
	}

	heldStdin.Close()
	stopCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	stopped, joinErr := task.Join(stopCtx)
	if joinErr != nil {
		unrelatedInput.Close()
		if err := unrelated.Wait(); err != nil {
			t.Errorf("the unrelated child failed: %v", err)
		}
		t.Fatalf("supervisor did not stop after its input closed: %v", joinErr)
	}
	if stopped != nil {
		unrelatedInput.Close()
		if err := unrelated.Wait(); err != nil {
			t.Errorf("the unrelated child failed: %v", err)
		}
		t.Fatal(stopped)
	}

	released, err := os.OpenFile(leasePath, os.O_RDWR, 0)
	runtimeRelayMust(t, err)
	lockErr := syscall.Flock(int(released.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	released.Close()
	// Probe while the inherited descriptor is still held, then release and
	// reap the fixture even when the assertion is going to fail.
	unrelatedInput.Close()
	if err := unrelated.Wait(); err != nil {
		t.Fatalf("the unrelated child failed: %v", err)
	}
	if lockErr != nil {
		t.Fatalf("the supervisor released the Node.js lease: %v", lockErr)
	}
}
