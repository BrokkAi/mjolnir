// Port of mj-daemon/src/daemon/dashboard_reads.rs.

// Store reads that the terminal dashboard used to make itself. The daemon is
// the only process that opens the store, so it can live in a volume that no
// client can reach.

package daemon

import (
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// Store-only startup data; the runtime history owns the session snapshot.
type dashboardStored struct {
	Metadata        client.StoredSessionMetadata
	Layouts         client.WorkspaceLayouts
	QueuedPrompts   map[string][]core.QueuedPrompt
	SubagentParents map[string]struct{}
}

func dashboardReadsDashboardStored(workspaceID string) (dashboardStored, error) {
	panic("unported: mj-daemon/src/daemon/dashboard_reads.rs dashboard_stored")
}

// Only the rows in this client's bootstrap need read frontiers.
func clientReadFrontiers(records core.SnapshotMap[string, core.SessionRecord], clientID string) (core.SnapshotMap[string, core.SessionRecord], error) {
	panic("unported: mj-daemon/src/daemon/dashboard_reads.rs client_read_frontiers")
}

func workspaceLayouts(workspaceIDs []string) (client.WorkspaceLayouts, error) {
	panic("unported: mj-daemon/src/daemon/dashboard_reads.rs workspace_layouts")
}

func storedSessionMetadata() (client.StoredSessionMetadata, error) {
	panic("unported: mj-daemon/src/daemon/dashboard_reads.rs stored_session_metadata")
}
