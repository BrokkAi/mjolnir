// Port of mj-controller/src/controller/checkpoint.rs.

// Checkpoint export, latching, verification, and archive bookkeeping.

package controller

import (
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// Where one session's work lives on its target.
//
// Produced by [`Controller::session_export_layout`] and used both to build a
// checkpoint export specification and to run the worker's export commands
// against the right repository.
type SessionExportLayout struct {
	// The provisioned target the session's commands run on.
	Backend core.TargetsTargetLocator
	// The directory on the target that every repository is relative to.
	WorkspaceRoot string
	// The id, within `repositories`, of the repository a caller means when it
	// names no repository.
	PrimaryRepository string
	Repositories      []checkpoint.CheckpointRepositorySpec
	// The directory holding the report directories of the session's
	// sub-agents, as the target resolves it from the login directory. It
	// need not exist yet.
	ReportRoot string
	// The managed worktree or clone this session owns. Nil for borrowers.
	ManagedWorktree *core.ManagedWorktree
	// The managed worktree or clone this session works in, its own or its
	// workspace owner's. It records the branch and base commit for exports.
	BaseWorktree *core.ManagedWorktree
	// Set when the session works in the user's own checkout: the session whose
	// launch record there names the base an export compares against. For a
	// sub-agent that is the session that owns its workspace.
	LaunchRecordSession string
}

// The id a host checkout's layout gives its one repository, whatever the
// session's bundle calls that repository.
const HostCheckoutRepository = "project"

// How long an idle relay may fail to admit a barrier before its worker is
// treated as wedged. Busy recovery checkpoints defer immediately. A close
// sends a non-steering turn cancellation and gives the worker this same
// bounded interval to settle before recovery restarts it.
const checkpointBarrierTimeout time.Duration = 30 * time.Second

// A close gets a fresh cancellation grace period once the worker accepts the
// request. This keeps an expensive status sync from consuming the whole
// cancellation budget before the worker has had a chance to settle.
const checkpointCancelTimeout time.Duration = 30 * time.Second

// checkpointBarrierCancelTimeout is overridden only inside an isolated test child.
var checkpointBarrierCancelTimeout = checkpointCancelTimeout

// After a wedged ACP forces a worker restart, wait as long as native-session
// startup: session/load of a long kimi transcript can outlast 30s.
const checkpointBarrierTimeoutAfterRestart time.Duration = 300 * time.Second
