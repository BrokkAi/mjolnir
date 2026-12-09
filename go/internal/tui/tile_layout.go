// Port of mj-tui/src/tile_layout.rs, reduced to what a single conversation
// needs.
//
// The main area shows one conversation, so nothing here splits, closes,
// swaps or resizes panes. What stays is the stored form: a layout saved by a
// release that tiled conversations is a binary tree of panes, and
// [TileLayoutFromConversationLayout] still reads one (restoring it collapses
// it, see [ConversationNavigation.restore]).

package tui

import (
	"slices"

	uv "github.com/charmbracelet/ultraviolet"

	"github.com/BrokkAi/mjolnir/go/internal/chat"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// PaneId identifies one pane within a single [TileLayout]. Ids are
// allocated by that layout and are not reused while the pane exists.
type PaneId uint32

// Raw is the id's raw value, for saving a layout.
func (p PaneId) Raw() uint32 {
	return uint32(p)
}

// PaneIdFromRaw rebuilds a PaneId from a value a layout previously saved.
func PaneIdFromRaw(id uint32) PaneId {
	return PaneId(id)
}

// Node is one node of a saved layout tree: a [NodePane] leaf or a
// [NodeSplit].
//
//sumtype:decl
type Node interface {
	isNode()
}

// NodePane is a leaf holding one pane.
type NodePane struct {
	ID PaneId
}

// NodeSplit is an inner node of a layout saved with several panes.
type NodeSplit struct {
	Direction chat.Direction
	// Ratio is the share of the split's area given to First.
	Ratio  float32
	First  Node
	Second Node
}

func (NodePane) isNode()  {}
func (NodeSplit) isNode() {}

// PaneInfo is a pane's rectangle and focus state, as computed for one area.
type PaneInfo struct {
	ID        PaneId
	Rect      uv.Rectangle
	IsFocused bool
}

// TileLayout is the conversation's layout: one pane, focused. A layout read
// from a store may hold a tree of panes until it is collapsed.
type TileLayout struct {
	root  Node
	focus PaneId
}

// NewTileLayout starts a layout with a single pane, id 1. It returns the
// layout and that pane's id so the caller can set up what it shows.
func NewTileLayout() (TileLayout, PaneId) {
	rootID := PaneId(1)
	return TileLayout{root: NodePane{ID: rootID}, focus: rootID}, rootID
}

func (l TileLayout) Focused() PaneId {
	return l.focus
}

func (l TileLayout) PaneCount() int {
	return len(l.PaneIDs())
}

// Panes computes every pane's rectangle within area: the one pane fills it.
func (l TileLayout) Panes(area uv.Rectangle) []PaneInfo {
	return []PaneInfo{{ID: l.focus, Rect: area, IsFocused: true}}
}

// FocusPane makes id the focused pane when the layout has it.
func (l *TileLayout) FocusPane(id PaneId) {
	if slices.Contains(l.PaneIDs(), id) {
		l.focus = id
	}
}

func (l TileLayout) PaneIDs() []PaneId {
	var ids []PaneId
	collectIDs(l.root, &ids)
	return ids
}

// TileLayoutFromSaved rebuilds a layout from a saved tree.
func TileLayoutFromSaved(root Node, focus PaneId) TileLayout {
	return TileLayout{root: root, focus: focus}
}

// ToConversationLayout exports the tree, its focus, and the session each
// pane shows in the form the workspace store keeps.
func (l TileLayout) ToConversationLayout(sessions map[PaneId]string) core.ConversationLayout {
	saved := make(map[uint32]string, len(sessions))
	for pane, session := range sessions {
		saved[pane.Raw()] = session
	}
	return core.ConversationLayout{
		Browse:   nil,
		Pins:     map[string]uint32{},
		Root:     savedNode(l.root),
		Focus:    l.focus.Raw(),
		Sessions: saved,
	}
}

// TileLayoutFromConversationLayout rebuilds a layout and its pane sessions
// from a stored arrangement. A stored focus that is not in the tree falls
// back to the first pane, so a damaged record still opens.
func TileLayoutFromConversationLayout(layout *core.ConversationLayout) (TileLayout, map[PaneId]string) {
	root := liveNode(layout.Root)
	var ids []PaneId
	collectIDs(root, &ids)
	focus := PaneId(layout.Focus)
	if !slices.Contains(ids, focus) {
		if len(ids) == 0 {
			panic("a saved layout has at least one pane")
		}
		focus = ids[0]
	}
	sessions := map[PaneId]string{}
	for pane, session := range layout.Sessions {
		if slices.Contains(ids, PaneId(pane)) {
			sessions[PaneId(pane)] = session
		}
	}
	return TileLayoutFromSaved(root, focus), sessions
}

func savedNode(node Node) core.LayoutNode {
	switch node := node.(type) {
	case NodeSplit:
		axis := core.SplitAxisVertical
		if node.Direction == chat.DirectionHorizontal {
			axis = core.SplitAxisHorizontal
		}
		return core.LayoutNodeSplit{
			Axis:   axis,
			Ratio:  node.Ratio,
			First:  savedNode(node.First),
			Second: savedNode(node.Second),
		}
	case NodePane:
		return core.LayoutNodePane{ID: node.ID.Raw()}
	}
	panic("tile layout node is a pane or a split")
}

func liveNode(node core.LayoutNode) Node {
	switch node := node.(type) {
	case core.LayoutNodeSplit:
		direction := chat.DirectionVertical
		if node.Axis == core.SplitAxisHorizontal {
			direction = chat.DirectionHorizontal
		}
		return NodeSplit{
			Direction: direction,
			Ratio:     node.Ratio,
			First:     liveNode(node.First),
			Second:    liveNode(node.Second),
		}
	case core.LayoutNodePane:
		return NodePane{ID: PaneId(node.ID)}
	}
	panic("saved layout node is a pane or a split")
}

func collectIDs(node Node, ids *[]PaneId) {
	switch node := node.(type) {
	case NodePane:
		*ids = append(*ids, node.ID)
	case NodeSplit:
		collectIDs(node.First, ids)
		collectIDs(node.Second, ids)
	}
}
