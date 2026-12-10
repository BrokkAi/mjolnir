//go:build unix

// Port of the tests in mj-core/src/file_lock.rs.

package core

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// A fork keeps the same open file description alive after its owner exits.
func TestDropUnlocksEvenWhenAnInheritedDescriptorRemainsOpen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lock")
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	locked, err := TryLockFile(file, false)
	if err != nil || !locked {
		t.Fatalf("lock = %v, %v", locked, err)
	}
	inherited, err := syscall.Dup(int(file.Fd()))
	if err != nil {
		t.Fatal(err)
	}
	defer syscall.Close(inherited)
	lock := NewFileLock(file)
	lock.Drop()
	other, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	locked, err = TryLockFile(other, false)
	if err != nil || !locked {
		t.Fatalf("the lock is still held through the inherited descriptor: %v, %v", locked, err)
	}
	if err := fileUnlock(other); err != nil {
		t.Fatal(err)
	}
}

// A daemon crash cannot release a workspace edit lock while its child writes.
func TestInheritedEditLockSurvivesDaemonDeath(t *testing.T) {
	const childEnv = "MJ_TEST_INHERITED_EDIT_LOCK"
	if root := os.Getenv(childEnv); root != "" {
		lock, err := AcquireFileLockBlocking(filepath.Join(root, "lock"))
		if err != nil {
			t.Fatal(err)
		}
		defer lock.Drop()
		command := NewCommandSpec("sh", []string{"-c", `echo $$ > "$1"; exec sleep 30`, "sh", filepath.Join(root, "pid")})
		_, err = NewCancellableProcessExecutor(new(atomic.Bool)).WithInheritedFiles(lock.File()).Execute(&command)
		if err != nil {
			t.Fatal(err)
		}
		return
	}
	root := t.TempDir()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	daemon := exec.Command(executable, "-test.run=^TestInheritedEditLockSurvivesDaemonDeath$")
	daemon.Env = append(os.Environ(), childEnv+"="+root)
	if err := daemon.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = daemon.Process.Kill(); _, _ = daemon.Process.Wait() })
	deadline := time.After(5 * time.Second)
	pid := 0
	for pid == 0 {
		data, err := os.ReadFile(filepath.Join(root, "pid"))
		if err == nil {
			pid, err = strconv.Atoi(strings.TrimSpace(string(data)))
			if err != nil {
				t.Fatal(err)
			}
			break
		}
		select {
		case <-deadline:
			t.Fatal("edit child did not start")
		case <-time.After(10 * time.Millisecond):
		}
	}
	t.Cleanup(func() {
		if pid != 0 {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	})
	if err := daemon.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	if err := daemon.Wait(); err == nil {
		t.Fatal("daemon was not killed")
	}
	path := filepath.Join(root, "lock")
	lock, ok, err := TryAcquireFileLock(path)
	if err != nil {
		t.Fatal(err)
	}
	if ok {
		lock.Drop()
		t.Fatal("lock released while edit child was alive")
	}
	if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	pid = 0
	deadline = time.After(5 * time.Second)
	for {
		lock, ok, err = TryAcquireFileLock(path)
		if err != nil {
			t.Fatal(err)
		}
		if ok {
			lock.Drop()
			break
		}
		select {
		case <-deadline:
			t.Fatal("lock remained after child exited")
		case <-time.After(10 * time.Millisecond):
		}
	}
}
