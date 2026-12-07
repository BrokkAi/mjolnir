// Port of mj-daemon/src/server_runtime/project_sources.rs.

package daemon

import (
	"sync/atomic"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
)

// Inputs that can change a session's source without changing its ID.
type projectSourceKey struct {
	directory *string
	worktree  *core.ManagedWorktree
	target    core.TargetTemplate
	fallback  core.ProjectSourceIdentity
}

func (p *projectSourceKey) matches(id string, controllerArg *controller.Controller) bool {
	panic("unported: mj-daemon/src/server_runtime/project_sources.rs ProjectSourceKey::matches")
}

// Rust: `ProjectSourceKey::of`.
func projectSourceKeyOf(session *core.SessionRecord, checkout core.Checkout, config *core.Config) projectSourceKey {
	panic("unported: mj-daemon/src/server_runtime/project_sources.rs ProjectSourceKey::of")
}

type projectSourceEntry struct {
	key     projectSourceKey
	source  *core.ProjectSourceIdentity
	retryAt *time.Time
	// The error the last attempt failed with, so a retry that fails the same
	// way is not reported again.
	lastError *string
	cancelled *atomic.Bool
}

type projectSourceResolved struct {
	cancelled *atomic.Bool
	sessionID string
	key       projectSourceKey
	result    sessionruntime.Result[core.ProjectSourceIdentity]
}

// Git/SSH probes run independently of snapshot publication and are bounded
// and cancelled when their inputs disappear or the server shuts down.
//
// Entries are kept per project identity session
// ([`State::project_identity_session`]). Borrowers share the environment
// owner's entry, so they do not probe a copied checkout path after suspend.
//
// Rust derives: Default
type phoneProjectSources struct {
	entries           map[string]projectSourceEntry
	jobs              *sessionruntime.JoinSet[projectSourceResolved]
	records           core.SnapshotMap[string, core.SessionRecord]
	environmentOwners core.SnapshotMap[string, string]
	config            *core.Config
	pending           map[string]struct{}
	retries           map[struct {
		V0 time.Time
		V1 string
	}]struct{}
}

func (p *phoneProjectSources) synchronize(controllerArg *controller.Controller) {
	panic("unported: mj-daemon/src/server_runtime/project_sources.rs PhoneProjectSources::synchronize")
}

func (p *phoneProjectSources) complete(resolved projectSourceResolved) (string, resolvedProjectSource, bool) {
	panic("unported: mj-daemon/src/server_runtime/project_sources.rs PhoneProjectSources::complete")
}

// Rust: `Drop::drop`.
func (p *phoneProjectSources) Drop() {
	panic("unported: mj-daemon/src/server_runtime/project_sources.rs PhoneProjectSources::drop")
}
