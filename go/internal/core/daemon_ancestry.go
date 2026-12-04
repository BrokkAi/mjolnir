// Port of mj-core/src/daemon_ancestry.rs.

// Linux worker ancestry used by daemon launch and diagnostics.

package core

import "fmt"

// WorkerAncestor is the nearest worker which can adopt this process's
// descendants.
type WorkerAncestor struct {
	PID  uint32
	Root string
}

// DaemonAncestryWarning describes the operational risk to a user.
func DaemonAncestryWarning(worker *WorkerAncestor) string {
	session, ok := pathFileName(worker.Root)
	if !ok {
		session = worker.Root
	}
	return fmt.Sprintf("the daemon is a descendant of session %s's worker; stopping that session can stop the daemon. Restart the daemon from a terminal outside any session.",
		lossyUTF8([]byte(session)))
}
