// Port of mj-daemon/src/daemon/close_workspace.rs.

package daemon

import (
	"context"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

type workspaceCloseGuard struct {
	state       *RuntimeState
	workspaceID string
}

// Rust: `Drop::drop`.
func (w *workspaceCloseGuard) Drop() {
	panic("unported: mj-daemon/src/daemon/close_workspace.rs WorkspaceCloseGuard::drop")
}

// Only roots are submitted: normal close already stops their active children.
func closeRoots(state *core.StateState, workspaceID string) []string {
	panic("unported: mj-daemon/src/daemon/close_workspace.rs close_roots")
}

func pmapSessions(ctx context.Context, ids []string, operation func(context.Context, string) error, dispatched func(), whileWaiting func(ctx context.Context) struct{}) []string {
	panic("unported: mj-daemon/src/daemon/close_workspace.rs pmap_sessions")
}

func (r *RuntimeState) workspaceResumeGate(workspaceID string) *controller.RwLock[struct{}] {
	panic("unported: mj-daemon/src/daemon/close_workspace.rs RuntimeState::workspace_resume_gate")
}

func (r *RuntimeState) cancelWorkspaceClose(workspaceID string) error {
	panic("unported: mj-daemon/src/daemon/close_workspace.rs RuntimeState::cancel_workspace_close")
}

func (r *RuntimeState) CloseWorkspace(ctx context.Context, workspaceID string) error {
	panic("unported: mj-daemon/src/daemon/close_workspace.rs RuntimeState::close_workspace")
}

func (r *RuntimeState) CloseWorkspaceWithAdmission(ctx context.Context, workspaceID string, upgradeWork *core.UpgradeWork) error {
	panic("unported: mj-daemon/src/daemon/close_workspace.rs RuntimeState::close_workspace_with_admission")
}
