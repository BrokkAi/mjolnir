// The lock that fences a daemon's workspace edit against the worker it
// borrowed an idle barrier from (#1813).

package core

import "path/filepath"

// WorkspaceEditLockName is the file in a worker root whose exclusive lock the
// daemon holds while it edits that worker's checkout under an idle workspace
// lease, when the daemon and the worker share the host. A worker whose
// connection drops takes the same lock before it cancels the connection's
// checkpoint barriers, so queued work cannot start until the daemon's edit
// has stopped. The kernel releases the lock when its holder exits, so a dead
// holder never wedges the worker.
const WorkspaceEditLockName = "workspace-edit.lock"

// WorkspaceEditLockPath is the edit lock of the worker rooted at workerRoot.
func WorkspaceEditLockPath(workerRoot string) string {
	return filepath.Join(workerRoot, WorkspaceEditLockName)
}
