// Port of mj-daemon/src/daemon/guards.rs.

package daemon

import (
	"context"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// A session has its own lifecycle operation in flight, so a fresh checkpoint
// would fight it. Callers that only need archived state (bundle export) fall
// back to the last durable checkpoint instead of failing (#1010).
//
// It names the operation and how long it has been running, because "something
// is busy" left people retrying an export with nothing to act on (#1010).
type sessionLifecycleBusy struct {
	SessionID  string
	Operation  string
	AgeSeconds uint64
}

// Rust: `Display::fmt`.
func (s *sessionLifecycleBusy) Error() string {
	panic("unported: mj-daemon/src/daemon/guards.rs SessionLifecycleBusy::fmt")
}

// Name a running operation and how long it has been running. A clock that has
// gone backwards must not print a nonsensical age, so it saturates at zero.
func describeLifecycleBusy(sessionID string, active *activeLifecycle) sessionLifecycleBusy {
	panic("unported: mj-daemon/src/daemon/guards.rs describe_lifecycle_busy")
}

func ensureNoActiveLifecycle(state *RuntimeState) error {
	panic("unported: mj-daemon/src/daemon/guards.rs ensure_no_active_lifecycle")
}

func installRenamedController(state *RuntimeState, controllerArg controller.Controller) {
	panic("unported: mj-daemon/src/daemon/guards.rs install_renamed_controller")
}

func (r *RuntimeState) listWorkspaceDrafts(ctx context.Context) ([]client.WorkspaceDrafts, error) {
	panic("unported: mj-daemon/src/daemon/guards.rs RuntimeState::list_workspace_drafts")
}

func draftPreview(draft core.DetachedDraft, sessions *core.SnapshotMap[string, core.SessionRecord]) client.DraftPreview {
	panic("unported: mj-daemon/src/daemon/guards.rs draft_preview")
}
