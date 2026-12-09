// Port of mj-tui/src/conversation_navigation.rs.
//
// One owner for the active conversation and the session in each pane.

package tui

import (
	"maps"
	"math"
	"slices"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// PaneAssignment is the identity of a pane assignment, independent of
// background attachment attempts. Reassigning A to B to A produces a
// different identity even before I/O runs.
type PaneAssignment uint64

// ConversationNavigation owns the conversation's one pane and the session it
// shows.
//
// The layout and sessions fields carry the suffix Field because Go cannot
// give a field and a method the same name.
type ConversationNavigation struct {
	layoutField    TileLayout
	sessionsField  map[PaneId]string
	assignments    map[PaneId]PaneAssignment
	nextAssignment uint64
}

// newConversationNavigation is Rust's ConversationNavigation::default: one
// empty pane.
func newConversationNavigation() ConversationNavigation {
	layout, _ := NewTileLayout()
	return ConversationNavigation{
		layoutField:   layout,
		sessionsField: map[PaneId]string{},
		assignments:   map[PaneId]PaneAssignment{},
	}
}

func (n *ConversationNavigation) layout() *TileLayout {
	return &n.layoutField
}

func (n *ConversationNavigation) sessions() map[PaneId]string {
	return n.sessionsField
}

func (n *ConversationNavigation) selected() (string, bool) {
	session, ok := n.sessionsField[n.layoutField.Focused()]
	return session, ok
}

func (n *ConversationNavigation) assignment(pane PaneId) (PaneAssignment, bool) {
	assignment, ok := n.assignments[pane]
	return assignment, ok
}

// assign shows session in pane, or empties the pane for nil. It reports
// whether anything changed.
func (n *ConversationNavigation) assign(pane PaneId, session *string) bool {
	if !slices.Contains(n.layoutField.PaneIDs(), pane) {
		return false
	}
	if shown, ok := n.sessionsField[pane]; ok == (session != nil) && (!ok || shown == *session) {
		return false
	}
	if n.sessionsField == nil {
		n.sessionsField = map[PaneId]string{}
	}
	if n.assignments == nil {
		n.assignments = map[PaneId]PaneAssignment{}
	}
	if session != nil {
		for id, shown := range n.sessionsField {
			if shown == *session {
				delete(n.sessionsField, id)
			}
		}
		for id := range n.assignments {
			if _, kept := n.sessionsField[id]; !kept {
				delete(n.assignments, id)
			}
		}
		if n.nextAssignment == math.MaxUint64 {
			panic("assignment identity exhausted")
		}
		n.nextAssignment++
		n.sessionsField[pane] = *session
		n.assignments[pane] = PaneAssignment(n.nextAssignment)
	} else {
		delete(n.sessionsField, pane)
		delete(n.assignments, pane)
	}
	return true
}

func (n *ConversationNavigation) retainSessions(keep func(string) bool) bool {
	before := len(n.sessionsField)
	// Panes are visited in order, as Rust's BTreeMap::retain visits them.
	for _, pane := range slices.Sorted(maps.Keys(n.sessionsField)) {
		if !keep(n.sessionsField[pane]) {
			delete(n.sessionsField, pane)
		}
	}
	for pane := range n.assignments {
		if _, shown := n.sessionsField[pane]; !shown {
			delete(n.assignments, pane)
		}
	}
	return len(n.sessionsField) != before
}

func (n *ConversationNavigation) focusPane(pane PaneId) {
	n.layoutField.FocusPane(pane)
}

// restore adopts a stored arrangement as one pane. The main area shows a
// single conversation, so a layout saved with several panes (by a release
// that tiled them) keeps the session the keyboard was in: the focused pane's,
// else the browse pane's, else the lowest-numbered pane that still shows a
// session this surface may keep. Nothing is lost that was on screen alone.
func (n *ConversationNavigation) restore(saved *core.ConversationLayout, keep func(string) bool) {
	layout, sessions := TileLayoutFromConversationLayout(saved)
	candidates := []PaneId{layout.Focused()}
	if saved.Browse != nil {
		candidates = append(candidates, PaneIdFromRaw(*saved.Browse))
	}
	candidates = append(candidates, slices.Sorted(maps.Keys(sessions))...)
	pane := layout.Focused()
	for _, candidate := range candidates {
		if session, shown := sessions[candidate]; shown && keep(session) {
			pane = candidate
			break
		}
	}
	n.layoutField = TileLayoutFromSaved(NodePane{ID: pane}, pane)
	n.sessionsField = map[PaneId]string{}
	n.assignments = map[PaneId]PaneAssignment{}
	if session, shown := sessions[pane]; shown && keep(session) {
		n.assign(pane, &session)
	}
}

func (n *ConversationNavigation) reset() {
	layout, _ := NewTileLayout()
	n.layoutField = layout
	clear(n.sessionsField)
	clear(n.assignments)
}
