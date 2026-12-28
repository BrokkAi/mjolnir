// Port of mj-daemon/src/daemon/dashboard_reads.rs.

// Store reads that the terminal dashboard used to make itself. The daemon is
// the only process that opens the store, so it can live in a volume that no
// client can reach.

package daemon

import (
	"errors"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// Store-only startup data; the runtime history owns the session snapshot.
type dashboardStored struct {
	Metadata        client.StoredSessionMetadata
	Layouts         client.WorkspaceLayouts
	QueuedPrompts   map[string][]core.QueuedPrompt
	SubagentParents map[string]struct{}
}

func dashboardReadsDashboardStored(workspaceID string) (dashboardStored, error) {
	committed, err := dashboardCommittedState()
	if err != nil {
		return dashboardStored{}, err
	}
	workspaces, err := store.ListWorkspaces()
	if err != nil {
		return dashboardStored{}, err
	}
	workspaceIDs := make([]string, len(workspaces))
	for i, workspace := range workspaces {
		workspaceIDs[i] = workspace.ID
	}
	layouts, err := workspaceLayouts(workspaceIDs)
	if err != nil {
		return dashboardStored{}, err
	}
	// A pinned historical conversation needs its family in the first frame.
	subagentParents := map[string]struct{}{}
	if layout, found := layouts.ConversationLayouts[workspaceID]; found {
		for _, id := range layout.Sessions {
			if child := committed.State.Subagents.GetShared(id); child != nil {
				subagentParents[child.ParentSessionID] = struct{}{}
			}
		}
	}
	queuedPrompts, err := projectedQueuedPrompts(committed.State.Sessions)
	if err != nil {
		return dashboardStored{}, err
	}
	return dashboardStored{
		Metadata:        dashboardMetadata(committed),
		Layouts:         layouts,
		QueuedPrompts:   queuedPrompts,
		SubagentParents: subagentParents,
	}, nil
}

// Only the rows in this client's bootstrap need read frontiers.
func clientReadFrontiers(records core.SnapshotMap[string, core.SessionRecord], clientID string) (core.SnapshotMap[string, core.SessionRecord], error) {
	var active []string
	for session := range records.Values() {
		if session.State.IsActive() {
			active = append(active, session.ID)
		}
	}
	for _, id := range active {
		session := records.GetMut(id)
		if session == nil {
			panic("active session exists")
		}
		frontier, err := store.ClientReadFrontier(clientID, session.WorkspaceID, session.ID)
		if err != nil {
			return core.SnapshotMap[string, core.SessionRecord]{}, err
		}
		session.ViewedThroughEventOrdinal = frontier
	}
	return records, nil
}

func workspaceLayouts(workspaceIDs []string) (client.WorkspaceLayouts, error) {
	layouts := client.WorkspaceLayouts{
		PaneSizes:           map[string]core.PaneSizes{},
		ConversationLayouts: map[string]core.ConversationLayout{},
	}
	for _, workspaceID := range workspaceIDs {
		sizes, err := store.LoadWorkspacePaneSizes(workspaceID)
		if err != nil {
			return client.WorkspaceLayouts{}, err
		}
		layout, err := store.LoadWorkspaceLayout(workspaceID)
		if err != nil {
			return client.WorkspaceLayouts{}, err
		}
		layouts.PaneSizes[workspaceID] = sizes
		layouts.ConversationLayouts[workspaceID] = layout
	}
	return layouts, nil
}

func storedSessionMetadata() (client.StoredSessionMetadata, error) {
	committed, err := dashboardCommittedState()
	if err != nil {
		return client.StoredSessionMetadata{}, err
	}
	return dashboardMetadata(committed), nil
}

func dashboardCommittedState() (*store.CommittedState, error) {
	committed, err := store.WriterCommittedState()
	if err == nil && committed == nil {
		return nil, errors.New("dashboard metadata requires a database writer")
	}
	return committed, err
}

// Startup and reloads take the revision and both maps from one publication.
func dashboardMetadata(committed *store.CommittedState) client.StoredSessionMetadata {
	return client.StoredSessionMetadata{
		Revision:       client.StoreRevision{Generation: committed.Generation, Sequence: committed.Sequence},
		MountHistory:   committed.State.MountHistory,
		ContainerSizes: committed.State.ContainerSizes,
	}
}
