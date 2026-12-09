// Port of mj-tui/src/dashboard_conversation.rs.

// The conversation band's one pane: the session it shows and the stored
// arrangement. The main area is a single viewport (Priority or a session), so
// there is nothing to split, pin, swap, zoom or resize; a layout saved with
// several panes is collapsed to the session the keyboard was in.

package tui

import (
	"maps"
	"slices"

	uv "github.com/charmbracelet/ultraviolet"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// FocusedPane is the pane the keyboard belongs to.
func (d *DashboardState) FocusedPane() PaneId {
	return d.navigation.layout().Focused()
}

// PaneSession is the session a pane shows, if it is not empty.
func (d *DashboardState) PaneSession(pane PaneId) (string, bool) {
	session, ok := d.navigation.sessions()[pane]
	return session, ok
}

// PaneAssignment is the identity captured by background work for the
// session assigned to a pane.
func (d *DashboardState) PaneAssignment(pane PaneId) (PaneAssignment, bool) {
	return d.navigation.assignment(pane)
}

// PaneForSession is the pane showing sessionID. A session is in at most one
// pane.
func (d *DashboardState) PaneForSession(sessionID string) (PaneId, bool) {
	for pane, session := range d.navigation.sessions() {
		if session == sessionID {
			return pane, true
		}
	}
	return 0, false
}

// PaneSessionEntry is one pane that shows a session, with the session.
type PaneSessionEntry struct {
	Pane      PaneId
	SessionID string
}

// PaneSessions is each pane that shows a session, with the session it
// shows, in pane order.
func (d *DashboardState) PaneSessions() []PaneSessionEntry {
	sessions := d.navigation.sessions()
	panes := slices.Sorted(maps.Keys(sessions))
	entries := make([]PaneSessionEntry, 0, len(panes))
	for _, pane := range panes {
		entries = append(entries, PaneSessionEntry{Pane: pane, SessionID: sessions[pane]})
	}
	return entries
}

// PaneSessionIDs is every session the layout currently shows.
func (d *DashboardState) PaneSessionIDs() map[string]struct{} {
	ids := make(map[string]struct{})
	for _, session := range d.navigation.sessions() {
		ids[session] = struct{}{}
	}
	return ids
}

// FocusPane activates a conversation; the Sessions marker derives from this
// pane.
func (d *DashboardState) FocusPane(pane PaneId) {
	if d.navigation.layout().Focused() == pane {
		return
	}
	d.navigation.focusPane(pane)
	if d.navigation.layout().Focused() != pane {
		return
	}
	d.attentionNavigation = nil
	d.markLayoutModified()
	d.clampSelections()
}

// ConversationPanes are the panes to draw and hit-test this frame: the one
// conversation, filling area.
func (d *DashboardState) ConversationPanes(area uv.Rectangle) []PaneInfo {
	return d.navigation.layout().Panes(area)
}

func (d *DashboardState) HasConversationPane(pane PaneId) bool {
	return slices.Contains(d.navigation.layout().PaneIDs(), pane)
}

// ConversationPane is the one pane the main area's conversation lives in.
func (d *DashboardState) ConversationPane() PaneId {
	return d.navigation.layout().PaneIDs()[0]
}

// TakeSessionToOpen is the session a finished workspace switch should open,
// if the move that asked for the switch wanted it opened rather than only
// selected.
func (d *DashboardState) TakeSessionToOpen() (string, bool) {
	navigation := d.pendingNavigation
	d.pendingNavigation = nil
	if navigation == nil || !navigation.open {
		return "", false
	}
	return navigation.sessionID, true
}

// unmeasuredConversationArea is the conversation band used before the first
// frame has measured one.
var unmeasuredConversationArea = uv.Rect(0, 0, 120, 30)

// conversationArea is the band the panes are laid out in. Before the first
// frame, and while the surface is too small to draw a conversation, the
// layout still has to answer questions about pane sizes, so a nominal band
// stands in.
//
// DashboardState's measured band must not be named conversationArea in Go:
// the method has the name.
func (d *DashboardState) conversationArea() uv.Rectangle {
	if d.conversationAreaField != nil {
		return *d.conversationAreaField
	}
	if d.paneAreas != nil {
		sessions, targets := d.paneAreas[0], d.paneAreas[1]
		return uv.Rect(
			sessions.Max.X,
			sessions.Min.Y,
			max(targets.Max.X-sessions.Max.X, 0),
			sessions.Dy(),
		)
	}
	return unmeasuredConversationArea
}

// ExportConversationLayout is the live arrangement in the form the
// workspace store keeps.
func (d *DashboardState) ExportConversationLayout() core.ConversationLayout {
	layout := d.navigation.layout().ToConversationLayout(d.navigation.sessions())
	browse := d.ConversationPane().Raw()
	layout.Browse = &browse
	return layout
}

// ConversationLayoutFor is the arrangement saved for one workspace: the
// live tree when it is the active workspace, and the cached copy otherwise.
func (d *DashboardState) ConversationLayoutFor(workspaceID string) core.ConversationLayout {
	if active := *d.activeWorkspaceID.Get(); active != nil && *active == workspaceID {
		return d.ExportConversationLayout()
	}
	if view, ok := d.workspaceViews[workspaceID]; ok {
		return view.conversationLayout
	}
	return core.NewConversationLayout()
}

// CacheWorkspaceLayout applies a controller-provided layout unless this
// client has already changed that workspace's arrangement.
func (d *DashboardState) CacheWorkspaceLayout(workspaceID string, layout core.ConversationLayout) {
	if layout.Validate() != nil {
		return
	}
	if _, modified := d.workspaceLayoutsModified[workspaceID]; modified {
		return
	}
	if active := *d.activeWorkspaceID.Get(); active != nil && *active == workspaceID {
		d.restoreConversationLayout(&layout)
		d.clampSelections()
	}
	if d.workspaceViews == nil {
		d.workspaceViews = map[string]WorkspaceViewState{}
	}
	view, ok := d.workspaceViews[workspaceID]
	if !ok {
		view = WorkspaceViewState{
			paneSizes:            core.NewPaneSizes(),
			conversationLayout:   core.NewConversationLayout(),
			collapsedProjectKeys: map[string]struct{}{},
			focus:                FocusSessions,
		}
	}
	view.conversationLayout = layout
	d.workspaceViews[workspaceID] = view
}

// WorkspaceLayoutModified reports whether the local client has changed this
// workspace's arrangement.
func (d *DashboardState) WorkspaceLayoutModified(workspaceID string) bool {
	_, modified := d.workspaceLayoutsModified[workspaceID]
	return modified
}

// restoreConversationLayout adopts a stored arrangement. A pane whose
// recorded session is no longer one this surface knows about becomes an
// empty pane rather than a failure: sessions are closed and removed outside
// this client.
func (d *DashboardState) restoreConversationLayout(layout *core.ConversationLayout) {
	state := d.state.Get()
	nativeAgents := *d.nativeAgents.Get()
	activeWorkspaceID := *d.activeWorkspaceID.Get()
	d.navigation.restore(layout, func(id string) bool {
		return sessionBelongsInLayout(state, nativeAgents, activeWorkspaceID, id)
	})
}

// resetConversationLayout starts over with one empty pane, for a workspace
// with nothing stored.
func (d *DashboardState) resetConversationLayout() {
	d.navigation.reset()
	d.paneMenu = nil
}

func (d *DashboardState) markLayoutModified() {
	if workspaceID := *d.activeWorkspaceID.Get(); workspaceID != nil {
		if d.workspaceLayoutsModified == nil {
			d.workspaceLayoutsModified = map[string]struct{}{}
		}
		d.workspaceLayoutsModified[*workspaceID] = struct{}{}
	}
}

// sessionBelongsInLayout reports whether a conversation pane of the active
// workspace may keep showing this session. The session record owns which
// workspace a session is in; a pane, and the selection that follows it,
// leaves with the record when the record moves to another workspace. Native
// agent views have no record of their own and stay with the pane that
// opened them.
func sessionBelongsInLayout[V any](state *core.StateState, nativeAgents map[string]V, activeWorkspaceID *string, sessionID string) bool {
	record, ok := state.Sessions.Get(sessionID)
	if !ok {
		if child, isChild := state.Subagents.Get(sessionID); isChild {
			record, ok = state.Sessions.Get(child.ParentSessionID)
		}
	}
	if !ok {
		return false
	}
	_, native := nativeAgents[sessionID]
	return native || activeWorkspaceID == nil || record.WorkspaceID == *activeWorkspaceID
}
