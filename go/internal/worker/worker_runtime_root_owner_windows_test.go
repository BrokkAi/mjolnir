// The Windows forms of the root owner tests' helpers
// (worker_runtime_root_owner_unix_test.go has the Unix forms).

package worker

import (
	"bytes"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"golang.org/x/sys/windows"
)

func TestDormantWorkerLegacyControlSocketLiveChecksBirthBeforeDial(t *testing.T) {
	root := t.TempDir()
	socket := filepath.Join(root, "control.sock")
	listener := testListenLocal(t, socket)
	defer listener.Close()

	contents, err := os.ReadFile(socket)
	if err != nil {
		t.Fatal(err)
	}
	_, birth, ok := core.DescriptorOwner(socket)
	if !ok {
		t.Fatal("listener has no valid descriptor owner")
	}
	mismatched := bytes.Replace(contents, []byte(birth), []byte("win:1"), 1)
	if bytes.Equal(contents, mismatched) {
		t.Fatal("could not replace descriptor birth")
	}
	if err := os.WriteFile(socket, mismatched, 0600); err != nil {
		t.Fatal(err)
	}

	accepted := make(chan error, 1)
	go func() {
		conn, err := listener.Accept()
		if err == nil {
			_ = conn.Close()
		}
		accepted <- err
	}()
	if live, err := LegacyControlSocketLive(root); err != nil || live {
		t.Fatalf("mismatched birth: LegacyControlSocketLive() = %v, %v; want false, nil", live, err)
	}
	if err := os.WriteFile(socket, contents, 0600); err != nil {
		t.Fatal(err)
	}
	if live, err := LegacyControlSocketLive(root); err != nil || !live {
		t.Fatalf("matching birth: LegacyControlSocketLive() = %v, %v; want true, nil", live, err)
	}
	if err := <-accepted; err != nil {
		t.Fatalf("authenticated listener accept: %v", err)
	}
}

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
