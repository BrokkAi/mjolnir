// The Windows forms of the root owner tests' helpers
// (worker_runtime_root_owner_unix_test.go has the Unix forms).

package worker

import (
	"io"
	"os"
	"os/exec"
	"syscall"
	"testing"

	"golang.org/x/sys/windows"
)

// startLockCopyHolder starts a child that holds an inherited handle to
// file until its input ends, as Rust's ForkedPreExecChild holds the forked
// descriptor on Unix. Windows releases a byte-range lock when the last
// handle to the file is closed, so while the child keeps the file open only
// an unlock frees the lock.
func startLockCopyHolder(t *testing.T, file *os.File) (*exec.Cmd, io.WriteCloser) {
	t.Helper()
	process := windows.CurrentProcess()
	var inherited windows.Handle
	if err := windows.DuplicateHandle(process, windows.Handle(file.Fd()), process, &inherited, 0, true, windows.DUPLICATE_SAME_ACCESS); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = windows.CloseHandle(inherited) }()
	child := exec.Command(os.Args[0], "-test.run=^TestWorkerRootProcessChild$")
	child.Env = append(os.Environ(), rootOwnerChildEnv+"="+file.Name(), "MJ_ROOT_OWNER_MODE=hold")
	child.SysProcAttr = &syscall.SysProcAttr{AdditionalInheritedHandles: []syscall.Handle{syscall.Handle(inherited)}}
	input, err := child.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	return child, input
}

// rootOwnerPlatformChild runs the Windows modes of
// TestWorkerRootProcessChild: "hold" keeps the handles it inherited until
// its input ends.
func rootOwnerPlatformChild(t *testing.T, _ string, mode string) {
	switch mode {
	case "hold":
		if _, err := io.Copy(io.Discard, os.Stdin); err != nil {
			t.Fatal(err)
		}
	default:
		t.Fatalf("unknown root owner child mode %s", mode)
	}
}
