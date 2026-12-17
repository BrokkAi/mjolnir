package pglocal

import (
	"os"
	"testing"

	"golang.org/x/sys/unix"
)

// The kernel hides a process that starts a program as another user, and a
// daemon that others cannot recognize is neither stopped nor replaced.
func TestStartingTheServerAsAnotherUserKeepsThisProcessReadable(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("only root runs the server as another user")
	}
	openForTest(t, t.TempDir())
	if got, err := unix.PrctlRetInt(unix.PR_GET_DUMPABLE, 0, 0, 0, 0); err != nil || got != 1 {
		t.Fatalf("dumpable = %d, %v", got, err)
	}
}
