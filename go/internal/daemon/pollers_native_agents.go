// Port of mj-daemon/src/pollers/native_agents.rs.

package daemon

import (
	"context"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
)

// RuntimeFeedHealth is what failed in the last runtime feed refresh and
// native agent load.
type RuntimeFeedHealth struct {
	RefreshError *string
	NativeError  *string
}

// Error is the refresh error, else the native agent error.
func (h RuntimeFeedHealth) Error() *string {
	if h.RefreshError != nil {
		return h.RefreshError
	}
	return h.NativeError
}

// Rust derives: Default
type nativeAgentLoader struct {
	desired  core.SnapshotMap[string, core.NativeAgentSummary]
	views    core.SnapshotMap[string, core.NativeAgentView]
	failures map[string]struct {
		V0 core.NativeAgentSummary
		V1 string
	}
	retry        map[string]struct{}
	active       map[string]struct{}
	pendingField map[string]struct{}
	tasks        *sessionruntime.JoinSet[struct {
		V0 string
		V1 core.NativeAgentSummary
		V2 sessionruntime.Result[core.NativeAgentView]
	}]
}

func (n *nativeAgentLoader) UpdateSnapshot(summaries core.SnapshotMap[string, core.NativeAgentSummary]) {
	panic("unported: mj-daemon/src/pollers/native_agents.rs NativeAgentLoader::update_snapshot")
}

func (n *nativeAgentLoader) ViewsSnapshot() core.SnapshotMap[string, core.NativeAgentView] {
	panic("unported: mj-daemon/src/pollers/native_agents.rs NativeAgentLoader::views_snapshot")
}

func (n *nativeAgentLoader) Error() (string, bool) {
	panic("unported: mj-daemon/src/pollers/native_agents.rs NativeAgentLoader::error")
}

func (n *nativeAgentLoader) pending() (string, core.NativeAgentSummary, bool) {
	panic("unported: mj-daemon/src/pollers/native_agents.rs NativeAgentLoader::pending")
}

func (n *nativeAgentLoader) HasWork() bool {
	panic("unported: mj-daemon/src/pollers/native_agents.rs NativeAgentLoader::has_work")
}

func (n *nativeAgentLoader) Next(ctx context.Context) {
	panic("unported: mj-daemon/src/pollers/native_agents.rs NativeAgentLoader::next")
}

func (n *nativeAgentLoader) nextWith(ctx context.Context, load func(context.Context, core.NativeAgentSummary) (core.NativeAgentView, error)) {
	panic("unported: mj-daemon/src/pollers/native_agents.rs NativeAgentLoader::next_with")
}

func loadNativeProjection(ctx context.Context, summary core.NativeAgentSummary) (core.NativeAgentView, error) {
	panic("unported: mj-daemon/src/pollers/native_agents.rs load_native_projection")
}

func convergeNativeProjection(ctx context.Context, summary *core.NativeAgentSummary, read func(context.Context) (core.NativeAgentView, bool, error)) (core.NativeAgentView, error) {
	panic("unported: mj-daemon/src/pollers/native_agents.rs converge_native_projection")
}

func nativeRead[T any](ctx context.Context, read func() (T, error)) (T, error) {
	panic("unported: mj-daemon/src/pollers/native_agents.rs native_read")
}

func LoadNativeAgentHistory(ctx context.Context, owner string, child string, before *struct {
	V0 uint64
	V1 string
}) (core.NativeAgentHistoryPage, error) {
	panic("unported: mj-daemon/src/pollers/native_agents.rs load_native_agent_history")
}
