// Port of mj-client/src/daemon.rs: the Windows process liveness probes.

package client

import (
	"errors"
	"fmt"
	"os"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"golang.org/x/sys/windows"
)

// daemonConnectionRefused is io::ErrorKind::ConnectionRefused: nothing
// listens at the address dialed.
func daemonConnectionRefused(err error) bool {
	return errors.Is(err, windows.WSAECONNREFUSED)
}

// daemonExitStatus formats a process exit as Rust's ExitStatus Display does
// on Windows: "exit code: N", in hexadecimal when the code is an NTSTATUS
// with its high bit set.
func daemonExitStatus(state *os.ProcessState) string {
	code := uint32(state.ExitCode())
	if code&0x80000000 != 0 {
		return fmt.Sprintf("exit code: %#x", code)
	}
	return fmt.Sprintf("exit code: %d", code)
}

// DaemonProcessIsAlive reports whether a daemon that Mjolnir launched is
// alive. Windows has no zombies to reap.
func DaemonProcessIsAlive(pid uint32) bool {
	return ProcessIsAlive(pid)
}

// ProcessIsAlive reports whether pid names a running process. A process this
// user may not query still exists.
func ProcessIsAlive(pid uint32) bool {
	return core.ProcessIsAlive(pid)
}
