// Port of mj-daemon/src/daemon/feed.rs.

// Bounded cursor history over immutable owner snapshots.

package daemon

import (
	"context"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/server"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

type nativeOwners = core.SnapshotMap[string, core.SnapshotMap[string, core.NativeAgentSummary]]

// Bounded immutable source snapshots. Each terminal projects its opened
// families from these same roots, so scope changes can include old history.
//
// Rust derives: Default
type runtimeHistory struct {
	capacity         containerCapacityProjection
	hostCapacity     *hostCapacityProjection
	installedEngines installedEngines
	incarnation      string
	sequence         uint64
	snapshots        []runtimeCapture
	viewer           viewerPublication
	latestView       *struct {
		V0 uint64
		V1 *server.ViewerSnapshot
	}
	browserWatch    *sessionruntime.WatchSender[server.ViewerSnapshot]
	bytes           int
	nativeOwners    nativeOwners
	full            client.RuntimeProjection
	attentionSource client.RuntimeProjection
	committed       *store.CommittedState
	// Family-scoped views recently served, oldest first. A terminal's next
	// poll finds its base here and scopes only the changes since.
	scopedField []struct {
		V0 uint64
		V1 *client.ScopedProjection
	}
}

type runtimeCapture struct {
	sequence   uint64
	runtime    client.RuntimeProjection
	browser    browserInputs
	capturedAt uint64
	bytes      int
}

func (r *runtimeCapture) browserView(cache *viewerPublication) server.ViewerSnapshot {
	panic("unported: mj-daemon/src/daemon/feed.rs RuntimeCapture::browser_view")
}

// Scoped views kept for reuse; one per terminal scope covers the usual case.
const scopedViews int = 32

func (r *runtimeHistory) cursor() client.RuntimeCursor {
	panic("unported: mj-daemon/src/daemon/feed.rs RuntimeHistory::cursor")
}

func (r *runtimeHistory) retain(next client.RuntimeProjection, browser browserInputs) error {
	panic("unported: mj-daemon/src/daemon/feed.rs RuntimeHistory::retain")
}

// A session's tail as it was at `cursor`. Answering from the retained
// version rather than the newest one is what makes every delta after
// `cursor` apply to it.
func (r *runtimeHistory) sessionTail(cursor *client.RuntimeCursor, sessionID string) client.SessionTailReply {
	panic("unported: mj-daemon/src/daemon/feed.rs RuntimeHistory::session_tail")
}

func (r *runtimeHistory) index(sequence uint64) (int, bool) {
	panic("unported: mj-daemon/src/daemon/feed.rs RuntimeHistory::index")
}

func (r *runtimeHistory) snapshot(sequence uint64) *client.RuntimeProjection {
	panic("unported: mj-daemon/src/daemon/feed.rs RuntimeHistory::snapshot")
}

func (r *runtimeHistory) latestBrowserView() *server.ViewerSnapshot {
	panic("unported: mj-daemon/src/daemon/feed.rs RuntimeHistory::latest_browser_view")
}

func (r *runtimeHistory) browserViews(requested *client.RuntimeCursor) server.BrowserViews {
	panic("unported: mj-daemon/src/daemon/feed.rs RuntimeHistory::browser_views")
}

// The retained publication at `sequence` scoped to `parents`. A view
// served earlier is reused; otherwise the newest earlier view for the same
// parents is advanced, and only a scope never served is filtered whole.
func (r *runtimeHistory) scoped(sequence uint64, parents map[string]struct{}) *client.ScopedProjection {
	panic("unported: mj-daemon/src/daemon/feed.rs RuntimeHistory::scoped")
}

func (r *runtimeHistory) frameForSubagentParents(requested *client.RuntimeCursor, parents map[string]struct{}) client.RuntimeFrame {
	panic("unported: mj-daemon/src/daemon/feed.rs RuntimeHistory::frame_for_subagent_parents")
}

// Whether a record was added, removed, or changed in what
// [`mj_client::runtime_feed::launch_recency`] reads. Most publications change
// neither, and the summary reads every record.
func launchInputsChanged(before *client.RuntimeProjection, after *client.RuntimeProjection) bool {
	panic("unported: mj-daemon/src/daemon/feed.rs launch_inputs_changed")
}

// Every session, stopped ones included, for the in-process web server.
// Terminal clients receive a scoped projection through
// [`Self::runtime_changes_for_subagent_parents`].
func (r *RuntimeState) runtimePublication() (client.RuntimeProjection, error) {
	panic("unported: mj-daemon/src/daemon/feed.rs RuntimeState::runtime_publication")
}

func (r *RuntimeState) browserViews(requested *client.RuntimeCursor) (server.BrowserViews, error) {
	panic("unported: mj-daemon/src/daemon/feed.rs RuntimeState::browser_views")
}

func (r *RuntimeState) subscribeBrowserViews() (*sessionruntime.WatchReceiver[server.ViewerSnapshot], error) {
	panic("unported: mj-daemon/src/daemon/feed.rs RuntimeState::subscribe_browser_views")
}

func (r *RuntimeState) followBrowserViews(ctx context.Context, revisions *sessionruntime.WatchReceiver[uint64]) error {
	panic("unported: mj-daemon/src/daemon/feed.rs RuntimeState::follow_browser_views")
}

func (r *RuntimeState) captureRuntime() (client.RuntimeCursor, error) {
	panic("unported: mj-daemon/src/daemon/feed.rs RuntimeState::capture_runtime")
}

func (r *RuntimeState) sessionTail(sessionID string, cursor *client.RuntimeCursor) client.SessionTailReply {
	panic("unported: mj-daemon/src/daemon/feed.rs RuntimeState::session_tail")
}

func (r *RuntimeState) runtimeChangesForSubagentParents(ctx context.Context, cursor *client.RuntimeCursor, wait bool, subagentParents map[string]struct{}) (client.RuntimeFrame, error) {
	panic("unported: mj-daemon/src/daemon/feed.rs RuntimeState::runtime_changes_for_subagent_parents")
}
