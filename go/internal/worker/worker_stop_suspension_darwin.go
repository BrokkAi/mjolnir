// Port of mj-worker/src/worker_stop/suspension.rs: the macOS parts, and
// has_marker from suspension/darwin_environment.rs.

//go:build darwin

package worker

import (
	"errors"
	"os"
	"os/exec"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func suspendSupported() bool { return true }

func sealSuspendSpawns() {}

func suspendNoChildren() (bool, error) { return true, nil }

// signalVerified signals the process expected describes while it is still
// the same process and stillOwned holds for it, and reports whether it did.
// macOS has no pidfd, so ownership and birth are rechecked immediately
// before kill.
func signalVerified(expected *processEntry, signalNumber syscall.Signal, stillOwned func(*processEntry) bool) (bool, error) {
	entry, found, err := processTableLookup(expected.pid)
	if err != nil {
		return false, err
	}
	if !found || !entry.isLiveInstanceOf(expected) || !stillOwned(&entry) {
		return false, nil
	}
	again, found, err := processTableLookup(expected.pid)
	if err != nil {
		return false, err
	}
	if !found || !again.isLiveInstanceOf(expected) {
		return false, nil
	}
	if err := syscall.Kill(int(expected.pid), signalNumber); err != nil {
		return false, disappeared(err)
	}
	return true, nil
}

func checkoutHolders(checkout string) ([]string, error) {
	checkout, err := core.Canonicalize(checkout)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	output, err := core.RunWithInput(exec.Command("/usr/sbin/lsof", "-nP", "-Fpc", "+D", checkout), nil)
	if err != nil {
		return nil, err
	}
	return classifyDarwinLsofHolders(checkout, output.Status.ExitCode(), output.Stdout, output.Stderr)
}

func markedProcess(process *processEntry, sessionID string) bool {
	return darwinHasMarker(process.pid, []byte("MJ_SESSION_ID="+sessionID))
}

// darwinHasMarker reads the raw Darwin environment for signalling. The
// presentation produced by `ps -E` joins arguments and environment values
// with spaces.
func darwinHasMarker(pid uint32, marker []byte) bool {
	// SysctlRaw sizes the buffer as Rust's KERN_ARGMAX read does.
	arguments, err := unix.SysctlRaw("kern.procargs2", int(pid))
	if err != nil {
		return false
	}
	return containsMarker(arguments, marker)
}
