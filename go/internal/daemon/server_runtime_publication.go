// Port of mj-daemon/src/server_runtime/publication.rs.

// Incremental public rows; raw daemon configuration never crosses the web API.

package daemon

import (
	"iter"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/server"
)

// Rust derives: Clone, Default
type viewerPublication struct {
	records           core.SnapshotMap[string, core.SessionRecord]
	browser           browserInputs
	nativeAgents      map[string][]core.NativeAgent
	moveRecoveries    viewerMoveRecoveries
	subagents         core.SnapshotMap[string, core.SubagentMetadata]
	children          server.ViewerChildren
	config            *core.Config
	rows              server.ViewerSessions
	operations        map[string]server.ViewerOperation
	reviews           map[string][]client.RuntimeReviewView
	runtime           client.RuntimeProjection
	dirty             map[string]struct{}
	projectDirty      map[string]struct{}
	workspaceCount    int
	capabilities      core.SharedSnapshot[core.ProfileCapabilitiesSnapshot]
	capabilitiesDirty bool
}

func (v *viewerPublication) project(runtimeArg *client.RuntimeProjection, browser *browserInputs, sequence uint64, capturedAt uint64) server.ViewerSnapshot {
	panic("unported: mj-daemon/src/server_runtime/publication.rs ViewerPublication::project")
}

// Update only metadata named by the daemon's persistent-map differences.
func (v *viewerPublication) observeRuntime(next *client.RuntimeProjection, native map[string][]core.NativeAgent, moves viewerMoveRecoveries) {
	panic("unported: mj-daemon/src/server_runtime/publication.rs ViewerPublication::observe_runtime")
}

func (v *viewerPublication) snapshotAt(controllerArg *controller.Controller, workspaces []core.WorkspaceRecord, quotas map[string]client.ProfileQuota, views *phoneSessionViews, stamp struct {
	V0 uint64
	V1 uint64
}) server.ViewerSnapshot {
	panic("unported: mj-daemon/src/server_runtime/publication.rs ViewerPublication::snapshot_at")
}

func storageProblemInputs(views []core.TargetStorageView) iter.Seq[any] {
	panic("unported: mj-daemon/src/server_runtime/publication.rs storage_problem_inputs")
}
