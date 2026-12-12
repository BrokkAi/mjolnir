// Port of mj-tui/src/surface_controls.rs.

// Visible entry points for the same commands the keyboard dispatches.

package tui

import (
	"fmt"
	"math"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"
	uv "github.com/charmbracelet/ultraviolet"

	"github.com/BrokkAi/mjolnir/go/internal/chat"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// SurfaceControl is one clickable control of the dashboard's shared
// surface form. Every variant is comparable, so a SurfaceControl is a form
// key.
//
//sumtype:decl
type SurfaceControl interface {
	isSurfaceControl()
}

// SurfaceControlCommand runs a registry command.
type SurfaceControlCommand CommandId

// SurfaceControlNotification is one card's action. Several cards are on
// screen at once, so a control names its card, not just its command.
type SurfaceControlNotification struct {
	Command CommandId
	// SessionID and DecisionID name the card, as [priorityCardKey] does.
	SessionID  string
	DecisionID string
}

// SurfaceControlFooter is a footer hint that runs its command.
type SurfaceControlFooter CommandId

// SurfaceControlSession is a session row's menu, by row index.
type SurfaceControlSession int

// SurfaceControlPaneTitleMenu is a support pane's title, which opens the
// menu that hangs from it.
type SurfaceControlPaneTitleMenu SupportPane

// SurfaceControlClearSessionsFilter is the × after the filter label on the
// Sessions title, which drops the filter as Esc on the pane does.
type SurfaceControlClearSessionsFilter struct{}

// SurfaceControlSessionsFilterInput is the Filter: input on the Sessions
// action row; a click starts typing.
type SurfaceControlSessionsFilterInput struct{}

// SurfaceControlMoreWorkspaceMatches is the "N more" button that opens the
// matches in other workspaces.
type SurfaceControlMoreWorkspaceMatches struct{}

// SurfaceControlWorkspaceMenu is the pinned workspace manager control.
type SurfaceControlWorkspaceMenu struct{}

// SurfaceControlCapacityDisks is the Disks summary on one Targets row, by
// row index; a click opens its filesystem details dropdown.
type SurfaceControlCapacityDisks int

func (SurfaceControlCommand) isSurfaceControl()              {}
func (SurfaceControlNotification) isSurfaceControl()         {}
func (SurfaceControlFooter) isSurfaceControl()               {}
func (SurfaceControlSession) isSurfaceControl()              {}
func (SurfaceControlPaneTitleMenu) isSurfaceControl()        {}
func (SurfaceControlClearSessionsFilter) isSurfaceControl()  {}
func (SurfaceControlSessionsFilterInput) isSurfaceControl()  {}
func (SurfaceControlMoreWorkspaceMatches) isSurfaceControl() {}
func (SurfaceControlWorkspaceMenu) isSurfaceControl()        {}
func (SurfaceControlCapacityDisks) isSurfaceControl()        {}

// sessionAction is one button of the Sessions action row: its command and
// label.
type sessionAction struct {
	id    CommandId
	label l10n.Text
}

var sessionActions = [2]sessionAction{
	{CommandIdNewSessionWizard, "Create"},
	{CommandIdResumeDialog, "Open"},
}

// sessionActionsOf is the action row's buttons. (Rust's session_actions,
// renamed because the constant holds that name.)
func sessionActionsOf(dashboard *DashboardState) [2]sessionAction {
	if dashboard.goMode != nil {
		return [2]sessionAction{
			{CommandIdNewSessionWizard, "New"},
			{CommandIdPalette, "Menu"},
		}
	}
	return sessionActions
}

func sessionActionEnabled(dashboard *DashboardState, id CommandId) bool {
	_, ready := spec(id).available(dashboard).(AvailabilityReady)
	return ready
}

func firstEnabledSessionAction(dashboard *DashboardState) (CommandId, bool) {
	for _, action := range sessionActionsOf(dashboard) {
		if sessionActionEnabled(dashboard, action.id) {
			return action.id, true
		}
	}
	return 0, false
}

func adjacentEnabledSessionAction(dashboard *DashboardState, current CommandId, forward bool) (CommandId, bool) {
	actions := sessionActionsOf(dashboard)
	index := -1
	for i, action := range actions {
		if action.id == current {
			index = i
			break
		}
	}
	if index < 0 {
		return 0, false
	}
	count := len(sessionActions)
	for step := 1; step < count; step++ {
		next := (index + step) % count
		if !forward {
			next = (index + count - step) % count
		}
		if id := actions[next].id; sessionActionEnabled(dashboard, id) {
			return id, true
		}
	}
	return 0, false
}

func (d *DashboardState) beginSurfaceFrame() {
	d.notifications.previewTextCards = nil
	d.notifications.previewOptionAreas = nil
	d.notifications.priorityCardAreas = nil
	sessions := []string{}
	for _, session := range d.orderedSessions() {
		sessions = append(sessions, session.ID)
	}
	if !slices.Equal(d.sessionMenuIDs, sessions) || d.ModalOpen() {
		d.surfaceForm.CancelPointer()
	}
	d.sessionMenuIDs = sessions
	if focus := d.sessionActionFocus; focus != nil && !sessionActionEnabled(d, *focus) {
		d.sessionActionFocus = nil
		if id, ok := firstEnabledSessionAction(d); ok {
			d.sessionActionFocus = &id
		}
	}
	if d.Focus() == FocusSessions && !d.ModalOpen() && !d.ViewingPriority() &&
		len(d.visibleSessionIndices()) == 0 && d.sessionActionFocus == nil {
		if id, ok := firstEnabledSessionAction(d); ok {
			d.sessionActionFocus = &id
		}
	}
	d.surfaceForm.BeginFrame()
	// One frame, one Priority snapshot: every reader this frame shares the
	// candidates, decks and counts built from the state it opened with.
	d.frameSnapshot = &prioritySnapshot{}
	// A Priority tab with no cards has no place to keep, whether it is shown
	// or not: when cards return it opens afresh, on the newest. The tab
	// counts, shared with the labels, say so without building either stream.
	all, decisions := d.priorityCounts()
	if all == 0 {
		d.notifications.priority.tabs[PriorityTabActivity] = priorityTabState{}
	}
	if decisions == 0 {
		d.notifications.priority.tabs[PriorityTabDecisions] = priorityTabState{}
	}
}

func (d *DashboardState) endSurfaceFrame() {
	d.frameSnapshot = nil
	d.surfaceForm.EndFrame(SurfaceControlCommand(CommandIdPalette))
}

// runAvailableCommand runs a command whose eligibility is checked again at
// release, after any background updates.
func (d *DashboardState) runAvailableCommand(id CommandId) DashboardAction {
	switch availability := spec(id).available(d).(type) {
	case AvailabilityReady:
		return d.DispatchCommand(id)
	case AvailabilityBlocked:
		d.SetNotice(availability.Reason)
		return DashboardActionNone{}
	default:
		return DashboardActionNone{}
	}
}

func (d *DashboardState) handleSurfaceMouse(mouse tea.MouseMsg) (DashboardAction, bool) {
	position := mouse.Mouse()
	_, press := mouse.(tea.MouseClickMsg)
	leftPress := press && position.Button == tea.MouseLeft
	workspaceMenuHit := leftPress && d.workspaceHamburgerArea != nil &&
		rectContains(*d.workspaceHamburgerArea, position.X, position.Y)
	result := d.surfaceForm.Handle(mouse)
	d.lastEventConsumed = result.Consumed
	if leftPress {
		d.notifications.gesture = nil
		for _, gesture := range d.notifications.controls {
			if d.surfaceForm.IsArmed(gesture.control()) {
				found := gesture
				d.notifications.gesture = &found
				break
			}
		}
	}
	if workspaceMenuHit && d.surfaceForm.IsFocused(SurfaceControlWorkspaceMenu{}) {
		d.focus = FocusWorkspaces
		d.workspaceControlFocus = WorkspaceControlFocusMenu
		d.setSessionActionFocus(nil)
	}
	if activate, ok := result.Action.(chat.InteractionActivate[SurfaceControl]); ok {
		d.lastRowClick = nil
		if control, ok := activate.ID.(SurfaceControlPriority); ok {
			return d.activatePriorityControl(control), true
		}
		return d.activateSurfaceControl(activate.ID), true
	}
	if result.Consumed {
		return DashboardActionNone{}, true
	}
	return nil, false
}

// activateSurfaceControl runs the control a completed click landed on.
func (d *DashboardState) activateSurfaceControl(control SurfaceControl) DashboardAction {
	switch control := control.(type) {
	case SurfaceControlNotification:
		gesture := d.notifications.gesture
		d.notifications.gesture = nil
		if gesture == nil || gesture.control() != control {
			return DashboardActionNone{}
		}
		return d.activateCardGesture(*gesture)
	case SurfaceControlDecision:
		return d.activateDecisionControl(control)
	case SurfaceControlCommand:
		return d.runAvailableCommand(CommandId(control))
	case SurfaceControlFooter:
		return d.runAvailableCommand(CommandId(control))
	case SurfaceControlSession:
		index := int(control)
		if index >= 0 && index < len(d.sessionMenuIDs) {
			if id := d.sessionMenuIDs[index]; d.state.Get().Sessions.ContainsKey(id) {
				d.beginSessionPaletteFor(id)
			}
		}
		return DashboardActionNone{}
	case SurfaceControlPriority:
		return d.activatePriorityControl(control)
	case SurfaceControlPaneTitleMenu:
		d.beginSupportPaneMenu(SupportPane(control))
		return DashboardActionNone{}
	case SurfaceControlClearSessionsFilter:
		d.clearSessionsFilter()
		return DashboardActionNone{}
	case SurfaceControlMoreWorkspaceMatches:
		if d.sessionsOtherWorkspaceMatches() > 0 {
			filter := *d.sessionsFilter.Get()
			if filter == nil {
				panic("active filter")
			}
			return DashboardActionOpenFilteredResumeDialog{Query: filter.Query.Value(), State: filter.State}
		}
		return DashboardActionNone{}
	case SurfaceControlSessionsFilterInput:
		d.beginSessionsFilter()
		return DashboardActionNone{}
	case SurfaceControlWorkspaceMenu:
		d.focus = FocusWorkspaces
		d.workspaceControlFocus = WorkspaceControlFocusMenu
		d.setSessionActionFocus(nil)
		return d.runAvailableCommand(CommandIdWorkspaces)
	case SurfaceControlCapacityDisks:
		if index := int(control); index < len(d.capacityDetails) {
			d.beginCapacityDisksMenu(index)
		}
		return DashboardActionNone{}
	default:
		return DashboardActionNone{}
	}
}

// paneTitleLabel is the text of a support pane's title: its name, and the
// dropdown mark when the title opens a menu.
func paneTitleLabel(name string, menu bool) string {
	if menu {
		return fmt.Sprintf(" %s %s ", name, chat.ThemeGlyphs().Dropdown)
	}
	return " " + name + " "
}

// registerPaneTitleMenu registers a support pane's title, drawn at area, as
// the button that opens its menu, and says whether the pointer is holding
// it down so the title can be drawn pressed.
func registerPaneTitleMenu(dashboard *DashboardState, pane SupportPane, area uv.Rectangle) bool {
	if area.Dx() == 0 || area.Dy() == 0 {
		return false
	}
	control := SurfaceControlPaneTitleMenu(pane)
	dashboard.surfaceForm.Register(control, chat.ControlKindButton{}, area, true)
	return dashboard.surfaceForm.IsArmed(control)
}

// registerMinimizedTitleMenu registers a minimized support pane's title,
// which the row draws as `─ Name ▾`, as the button that opens its menu. It
// sits where the bordered pane's title does, so the menu hangs from the same
// cell.
func registerMinimizedTitleMenu(dashboard *DashboardState, pane SupportPane, area uv.Rectangle) bool {
	var name string
	switch pane {
	case SupportPaneTargets:
		name = l10n.T("Targets")
	case SupportPaneQuota:
		name = l10n.T("Profiles")
	default:
		return false
	}
	width := chat.RawLine(paneTitleLabel(name, true)).Width()
	budget := paneTitleContentWidth(area.Dx(), dashboard.paneMaximizeEnabled(pane))
	return registerPaneTitleMenu(dashboard, pane, uv.Rect(
		area.Min.X+1,
		area.Min.Y,
		min(width, math.MaxUint16, budget),
		min(area.Dy(), 1)))
}

// renderSessionsFilterClear registers the clear chip that ends a filtered
// Sessions title, drawn at area as part of the title, and draws it pressed
// while the pointer holds it down.
func renderSessionsFilterClear(frame *chat.Frame, area uv.Rectangle, dashboard *DashboardState) {
	if area.Dx() == 0 || area.Dy() == 0 {
		return
	}
	control := SurfaceControlClearSessionsFilter{}
	dashboard.surfaceForm.Register(control, chat.ControlKindButton{}, area, true)
	if dashboard.surfaceForm.IsArmed(control) {
		frame.RenderWidget(chat.NewParagraph(chat.RawText(chat.ThemeGlyphs().Close)).WithStyle(chat.Selection(true)), area)
	}
}

// renderWorkspaceMenu draws the pinned three-cell workspace manager
// control. It is registered in the shared surface form so mouse presses are
// armed and released safely even when the pointer leaves the button between
// events.
func renderWorkspaceMenu(frame *chat.Frame, area uv.Rectangle, dashboard *DashboardState) {
	if area.Dx() == 0 || area.Dy() == 0 {
		return
	}
	control := SurfaceControlWorkspaceMenu{}
	dashboard.surfaceForm.Register(control, chat.ControlKindButton{}, area, true)
	focused := dashboard.Focus() == FocusWorkspaces && dashboard.workspaceControlFocus == WorkspaceControlFocusMenu
	style := chat.Actionable().Patch(chat.Raised())
	if focused || dashboard.surfaceForm.IsArmed(control) {
		style = chat.FocusControl()
	}
	frame.RenderWidget(chat.NewParagraph(chat.RawText(chat.ThemeGlyphs().WorkspaceMenu)).WithStyle(style), area)
}

func renderSessionButtons(frame *chat.Frame, area uv.Rectangle, dashboard *DashboardState) {
	form := &dashboard.surfaceForm
	if area.Dx() == 0 || area.Dy() == 0 {
		return
	}
	count := dashboard.sessionsOtherWorkspaceMatches()
	commands := sessionActionsOf(dashboard)
	more := l10n.F("%d more", count)
	regularWidth := chat.RawLine(more).Width() + 2
	for _, command := range commands {
		regularWidth += chat.RawLine(command.label.T()).Width() + 3
	}
	if !dashboard.SessionsMinimized() {
		regularWidth += filterLabelWidth() + filterFieldMin + 2
	}
	compact := count > 0 && area.Dx() < regularWidth
	padding := " "
	if compact {
		padding = ""
	}
	moreLabel := padding + more + padding
	moreWidth := chat.RawLine(moreLabel).Width()
	var moreArea *uv.Rectangle
	if count > 0 && area.Dx() >= moreWidth {
		rect := uv.Rect(area.Max.X-moreWidth, area.Min.Y, moreWidth, 1)
		moreArea = &rect
	}
	buttonsRight := area.Max.X
	if moreArea != nil {
		buttonsRight = max(moreArea.Min.X-1, 0)
	}
	x := area.Min.X
	for _, command := range commands {
		label := command.label.T()
		if compact && command.id == CommandIdNewSessionWizard {
			label = l10n.T("New")
		}
		label = padding + label + padding
		width := chat.RawLine(label).Width()
		if x+width > buttonsRight {
			break
		}
		rect := uv.Rect(x, area.Min.Y, width, 1)
		control := SurfaceControlCommand(command.id)
		enabled := sessionActionEnabled(dashboard, command.id)
		form.Register(control, chat.ControlKindButton{}, rect, enabled)
		focused := dashboard.Focus() == FocusSessions && dashboard.sessionActionFocus != nil &&
			*dashboard.sessionActionFocus == command.id && !dashboard.ModalOpen()
		var style chat.Style
		switch {
		case enabled && (focused || form.IsArmed(control)):
			style = chat.FocusControl()
		case enabled && command.id == CommandIdNewSessionWizard && !chat.ReverseVideo():
			// Without painted surfaces, bold reverse video is reserved for
			// actual keyboard focus.
			style = chat.ActiveControl()
		case enabled:
			style = chat.Actionable().Patch(chat.Raised())
		default:
			style = chat.Muted().Patch(chat.Raised())
		}
		frame.RenderWidget(chat.NewParagraph(chat.RawText(label)).WithStyle(style), rect)
		x += width + 1
	}
	inputRow := area
	if moreArea != nil {
		control := SurfaceControlMoreWorkspaceMatches{}
		form.Register(control, chat.ControlKindButton{}, *moreArea, true)
		style := chat.Actionable().Patch(chat.Raised())
		if form.IsArmed(control) {
			style = chat.FocusControl()
		}
		frame.RenderWidget(chat.NewParagraph(chat.RawText(moreLabel)).WithStyle(style), *moreArea)
		inputRow = uv.Rect(area.Min.X, area.Min.Y, max(moreArea.Min.X-(area.Min.X+1), 0), area.Dy())
	}
	renderSessionsFilterInput(frame, inputRow, x, dashboard)
}

// filterLabel is the label before the Sessions filter's text field.
const filterLabel l10n.Text = "Filter: "

// filterLabelWidth is the cells the translated filter label takes.
func filterLabelWidth() int {
	return chat.RawLine(filterLabel.T()).Width()
}

// filterFieldMin is the least room the text field is worth drawing in;
// narrower rows leave the input out rather than show a field nobody can
// type a word into.
const filterFieldMin = 4

// filterFieldMax is the widest the text field grows, so a wide pane keeps
// the buttons and the input together instead of spreading them across the
// row.
const filterFieldMax = 24

// filterInputArea is where the Filter: input sits in the Sessions action
// row: the label and field start at start, the first cell after the
// buttons. False when the pane is in its most compact view, or the row has
// no room left.
func filterInputArea(dashboard *DashboardState, row uv.Rectangle, start int) (uv.Rectangle, bool) {
	if dashboard.SessionsMinimized() {
		return uv.Rectangle{}, false
	}
	left := start + 1
	width := max(row.Max.X-left, 0)
	label := filterLabelWidth()
	if width < label+filterFieldMin {
		return uv.Rectangle{}, false
	}
	return uv.Rect(left, row.Min.Y, min(width, label+filterFieldMax), 1), true
}

// renderSessionsFilterInput draws the Filter: ____ input to the right of
// the buttons. It shows and edits the same text the / key does, with the
// readline caret drawn as a reversed cell while it is being edited. The
// clear chip lives on the pane title, not here.
func renderSessionsFilterInput(frame *chat.Frame, row uv.Rectangle, start int, dashboard *DashboardState) {
	area, ok := filterInputArea(dashboard, row, start)
	if !ok {
		return
	}
	form := &dashboard.surfaceForm
	filter := *dashboard.sessionsFilter.Get()
	editing := filter != nil && filter.Editing
	room := max(area.Dx()-filterLabelWidth(), 0)
	form.Register(SurfaceControlSessionsFilterInput{}, chat.ControlKindButton{}, area, true)
	// The label stays put; the field scrolls to keep the cursor in view and
	// pads with underscores so the box shows its extent. Outside editing the
	// caret is not drawn and the end of the text shows, as before.
	value, cursor := "", 0
	if filter != nil {
		value = filter.Query.Value()
		cursor = len(value)
		if editing {
			cursor = filter.Query.Cursor()
		}
	}
	window := room
	if !editing {
		window++
	}
	before, caret, after := chat.TextFieldCaretWindow(value, cursor, window)
	if !editing {
		caret, after = "", ""
	}
	used := chat.RawLine(before + caret + after).Width()
	spans := []chat.Span{
		chat.StyledSpan(filterLabel.T(), chat.Muted()),
		chat.StyledSpan(before, chat.Actionable()),
	}
	if editing {
		spans = append(spans,
			chat.StyledSpan(caret, chat.FocusControl()),
			chat.StyledSpan(after, chat.Actionable()),
		)
	}
	spans = append(spans, chat.StyledSpan(strings.Repeat("_", max(room-used, 0)), chat.Muted()))
	frame.RenderWidget(chat.NewParagraph(chat.TextFrom(chat.LineFrom(spans...))), area)
}

func renderSessionRowActions(frame *chat.Frame, dashboard *DashboardState) {
	form := &dashboard.surfaceForm
	for _, entry := range dashboard.sessionRowAreas {
		index, row := entry.First, entry.Second
		width := row.Dx()
		if width < 5 || row.Dy() == 0 {
			continue
		}
		if width < 24 {
			continue
		}
		area := uv.Rect(max(row.Max.X-3, 0), row.Min.Y, min(3, width), 1)
		id := SurfaceControlSession(index)
		form.Register(id, chat.ControlKindButton{}, area, true)
		style := chat.Actionable()
		if form.IsArmed(id) {
			style = chat.Selection(true)
		}
		frame.RenderWidget(chat.NewParagraph(chat.RawText(chat.ThemeGlyphs().RowMenu)).WithStyle(style), area)
	}
}

// sessionTitleWidth is the cells of a session row's first line left of the
// controls that renderSessionRowActions draws over its right edge. A wide
// row keeps one space between its text and the pin badge.
func sessionTitleWidth(rowWidth int) int {
	if rowWidth < 24 {
		return max(rowWidth, 0)
	}
	return max(rowWidth-4, 0)
}

func renderFooterCommand(frame *chat.Frame, area uv.Rectangle, dashboard *DashboardState, id CommandId, text string) {
	control := SurfaceControlFooter(id)
	dashboard.surfaceForm.Register(control, chat.ControlKindButton{}, area, true)
	line := chat.Hints(text)
	if dashboard.surfaceForm.IsArmed(control) {
		line = chat.StyledLine(text, chat.Selection(true))
	}
	frame.RenderWidget(chat.NewParagraph(chat.TextFrom(line)), area)
}
