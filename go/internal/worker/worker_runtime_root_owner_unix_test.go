// Port of the Unix tests in mj-worker/src/worker_runtime/root_owner.rs:
// ForkedPreExecChild, acquired_worker_root_is_owner_only and the re-exec
// process test. Unix only for what Windows lacks: exec(2), which replaces a
// process and keeps its descriptors (Windows has no such call), owner-only
// file modes (an owner-only ACL on Windows is #1788), and PrepareStartup,
// which moves stderr into worker.log with dup2 (a Windows worker writes a
// new worker-launch-<id>.log that its launch attaches). The Windows forms of
// the shared helpers are in worker_runtime_root_owner_windows_test.go.

//go:build unix

package worker

import (
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// startLockCopyHolder starts a child that holds an inherited copy of file's
// descriptor until its input ends, as Rust's ForkedPreExecChild holds the
// forked copy until it execs. Go cannot run code between fork and exec, so
// the copy is passed to a child that keeps it.
func startLockCopyHolder(t *testing.T, file *os.File) (*exec.Cmd, io.WriteCloser) {
	t.Helper()
	child := exec.Command("/bin/sh", "-c", "cat >/dev/null")
	child.ExtraFiles = []*os.File{file}
	input, err := child.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	return child, input
}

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
	info, err := os.Stat(root)
	if err != nil {
		t.Fatal(err)
	}
	if mode := info.Mode().Perm(); mode != 0o700 {
		t.Fatalf("mode = %o", mode)
	}
}

// rootOwnerPlatformChild runs the re-exec modes of TestWorkerRootProcessChild.
func rootOwnerPlatformChild(t *testing.T, root, mode string) {
	switch mode {
	case "prepare-startup":
		owner, err := WorkerRootOwnerAcquire(root)
		if err != nil {
			t.Fatal(err)
		}
		defer owner.Release()
		if err := owner.PrepareStartup(false); err != nil {
			t.Fatal(err)
		}
		_, _ = os.Stderr.WriteString("new run\n")

	case "reexec":
		owner, err := WorkerRootOwnerAcquire(root)
		if err != nil {
			t.Fatal(err)
		}
		if err := owner.PrepareStartup(false); err != nil {
			t.Fatal(err)
		}
		owner.PrepareCrashOutput("", "")
		if owner.Attempt() == "" {
			t.Fatal("attempt missing")
		}
		fd, err := owner.SetReexecInheritance(true)
		if err != nil {
			t.Fatal(err)
		}
		// exec(2) takes the environment as written: the first of two
		// entries with one name would win, so the mode is replaced.
		var environment []string
		for _, entry := range os.Environ() {
			if !strings.HasPrefix(entry, "MJ_ROOT_OWNER_MODE=") && !strings.HasPrefix(entry, "MJ_ROOT_OWNER_FD=") {
				environment = append(environment, entry)
			}
		}
		environment = append(environment, "MJ_ROOT_OWNER_MODE=inherited", "MJ_ROOT_OWNER_FD="+strconv.Itoa(fd), "MJ_ROOT_OWNER_ATTEMPT="+owner.Attempt())
		err = syscall.Exec(os.Args[0], []string{os.Args[0], "-test.run=^TestWorkerRootProcessChild$"}, environment)
		t.Fatalf("re-exec failed: %v", err)
	case "inherited":
		fd, err := strconv.Atoi(os.Getenv("MJ_ROOT_OWNER_FD"))
		if err != nil {
			t.Fatal(err)
		}
		expectedAttempt := os.Getenv("MJ_ROOT_OWNER_ATTEMPT")
		owner, err := WorkerRootOwnerFromReexec(root, fd, expectedAttempt)
		if err != nil {
			t.Fatal(err)
		}
		if err := owner.PrepareStartup(true); err != nil {
			t.Fatal(err)
		}
		owner.PrepareCrashOutput("", "")
		if owner.Attempt() != expectedAttempt || expectedAttempt == "" {
			t.Fatal("attempt lost during re-exec")
		}
		if contender, err := WorkerRootOwnerAcquire(root); err == nil {
			contender.Release()
			t.Fatal("the inherited owner must keep the root")
		}
		// Harness subprocesses must not retain ownership after the worker
		// exits. The adopted descriptor is close-on-exec.
		flags, err := unix.FcntlInt(uintptr(fd), unix.F_GETFD, 0)
		if err != nil {
			t.Fatal(err)
		}
		if flags&unix.FD_CLOEXEC != unix.FD_CLOEXEC {
			t.Fatalf("flags = %#x", flags)
		}
		if err := os.WriteFile(filepath.Join(owner.Root(), "inherited"), []byte("owned"), 0o666); err != nil {
			t.Fatal(err)
		}
	default:
		t.Fatalf("unknown root owner child mode %s", mode)
	}
}

func TestRootOwnershipSurvivesReexecAndIsReleasedWhenTheProcessExits(t *testing.T) {
	root := t.TempDir()
	rootOwnerChild(t, root, "reexec")
	body, err := os.ReadFile(filepath.Join(root, "inherited"))
	if err != nil {
		t.Fatal(err)
	}
	if string(body) != "owned" {
		t.Fatalf("inherited = %q", body)
	}
	owner, err := WorkerRootOwnerAcquire(root)
	if err != nil {
		t.Fatal(err)
	}
	owner.Release()
}

func TestFreshStartPreservesPreviousWorkerLog(t *testing.T) {
	root := t.TempDir()
	for name, body := range map[string]string{"worker.log": "panic trace\n", "worker.previous.log": "older run\n"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	rootOwnerChild(t, root, "prepare-startup")
	for name, want := range map[string]string{"worker.log": "new run\n", "worker.previous.log": "panic trace\n"} {
		got, err := os.ReadFile(filepath.Join(root, name))
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != want {
			t.Fatalf("%s = %q, want %q", name, got, want)
		}
	}

	// When the copy cannot be made, the new run appends rather than erasing
	// the previous run's output.
	blocked := t.TempDir()
	if err := os.WriteFile(filepath.Join(blocked, "worker.log"), []byte("panic trace\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(blocked, "worker.previous.log"), 0700); err != nil {
		t.Fatal(err)
	}
	rootOwnerChild(t, blocked, "prepare-startup")
	got, err := os.ReadFile(filepath.Join(blocked, "worker.log"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "panic trace\nnew run\n" {
		t.Fatalf("worker.log after a failed copy = %q", got)
	}
}

func TestDormantWorkerLegacyControlSocketLiveWithoutWorkingDirectory(t *testing.T) {
	root := filepath.Join(t.TempDir(), strings.Repeat("x", max(115, core.UnixSocketPathLimit())))
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "control.sock")
	staged := filepath.Join(root, "staged.sock")
	listener, err := core.BindUnixListener(staged)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()

	// A probe that saves and restores the cwd would pass an inode check
	// alone. Unlink it so even saving its path fails.
	cwd := t.TempDir()
	t.Chdir(cwd)
	if err := os.Remove(cwd); err != nil {
		t.Fatal(err)
	}
	if wd, err := os.Getwd(); err == nil {
		t.Fatalf("removed working directory still resolves to %q", wd)
	}
	before, err := os.Stat(".")
	if err != nil {
		t.Fatal(err)
	}
	check := func(state string, wantLive, wantErr bool) {
		t.Helper()
		live, err := LegacyControlSocketLive(root)
		if live != wantLive || (err != nil) != wantErr {
			t.Errorf("%s: live = %t, err = %v, want live = %t, error = %t", state, live, err, wantLive, wantErr)
		}
		if after, err := os.Stat("."); err != nil || !os.SameFile(before, after) {
			t.Fatalf("%s: working directory changed (stat error = %v)", state, err)
		}
	}

	check("absent", false, false)
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	check("regular file", false, true)
	if err := os.Rename(staged, path); err != nil {
		t.Fatal(err)
	}
	check("live", true, false)
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	check("stale", false, false)
}
