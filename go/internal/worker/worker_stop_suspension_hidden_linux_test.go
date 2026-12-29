package worker

import (
	"fmt"
	"os"
	"testing"

	"golang.org/x/sys/unix"
)

// Linux hides /proc/<pid>/environ from the same user once a process is not
// dumpable, as ssh-agent and gpg-agent make themselves.
func hideOwnEnvironment(t *testing.T) {
	if err := unix.Prctl(unix.PR_SET_DUMPABLE, 0, 0, 0, 0); err != nil {
		t.Fatal(err)
	}
}

// The writer is this test binary, which hides its own environment.
func hiddenWriterCommand(t *testing.T) (string, []string) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return executable, []string{"-test.run=^TestSuspensionHiddenWriterHelper$"}
}

// hiddenWriterReady waits until the writer has hidden its environment.
func hiddenWriterReady(pid uint32) bool {
	_, err := os.ReadFile(fmt.Sprintf("/proc/%d/environ", pid))
	return os.IsPermission(err)
}
