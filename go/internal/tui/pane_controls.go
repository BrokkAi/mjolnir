// Port of mj-tui/src/pane_controls.rs.

// Pin placement and pane menus share the dashboard's component event model.

package tui

import (
	"maps"
	"math"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"
	uv "github.com/charmbracelet/ultraviolet"

	"github.com/BrokkAi/mjolnir/go/internal/chat"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// PaneOperation is what one pane-menu row does. Every variant is
// comparable.
//
//sumtype:decl
type PaneOperation interface {
	isPaneOperation()
}

// PaneOperationCommand runs one registry command, exactly as its key or
// palette row does.
type PaneOperationCommand CommandId

// PaneOperationInformation is an informational row in the read-only
// capacity dropdown.
type PaneOperationInformation struct{}

type PaneOperationWorkspace string

// PaneOperationRefreshProfile probes this profile's quota now.
type PaneOperationRefreshProfile string

// PaneOperationProfileUsage opens Usage Dashboard filtered to this
// profile.
type PaneOperationProfileUsage string

// PaneOperationSetPreferredProfile pins (Preferred) or unpins a profile for
// load balancing.
type PaneOperationSetPreferredProfile struct {
	ProfileID string
	Preferred bool
}

// PaneOperationSessionCommand runs a session command for the session whose
// row was right-clicked, through the same entry point its menu row uses.
type PaneOperationSessionCommand struct {
	SessionID string
	ID        CommandId
}

// PaneOperationNewSessionLike creates a top-level session with this
// session's settings.
type PaneOperationNewSessionLike string

type PaneOperationClearWorkspaceNotifications string

func (PaneOperationCommand) isPaneOperation()                     {}
func (PaneOperationInformation) isPaneOperation()                 {}
func (PaneOperationWorkspace) isPaneOperation()                   {}
func (PaneOperationRefreshProfile) isPaneOperation()              {}
func (PaneOperationProfileUsage) isPaneOperation()                {}
func (PaneOperationSetPreferredProfile) isPaneOperation()         {}
func (PaneOperationSessionCommand) isPaneOperation()              {}
func (PaneOperationNewSessionLike) isPaneOperation()              {}
func (PaneOperationClearWorkspaceNotifications) isPaneOperation() {}

// paneMenuEntry is one row of a pane menu: its label and what it does.
type paneMenuEntry struct {
	label     string
	operation PaneOperation
}

// PaneMenu is the open pane, title, row or dropdown menu.
type PaneMenu struct {
	title   string
	entries []paneMenuEntry
	form    chat.Dialog[int]
	// popup is where the menu was last drawn.
	popup uv.Rectangle
	// anchor is the title a dropdown hangs from. Nil centres the menu.
	anchor *uv.Rectangle
	// displayRows are styled, non-command rows used by the capacity details
	// dropdown; nil when the menu shows its entries.
	displayRows []chat.Line
	// capacityTarget is the target whose Disks cell opened this menu, if
	// any.
	capacityTarget *string
}

func (d *DashboardState) showPaneMenu(title string, entries []paneMenuEntry) {
	form := chat.NewDialog[int]()
	form.Register(0, chat.ControlKindChoiceList{Len: len(entries), Selected: 0}, uv.Rectangle{}, true)
	form.SetMenu(true)
	form.SetListActivation(0, chat.ListActivationSingleClick)
	form.EndFrame(0)
	d.CancelComponentPointer()
	d.paneMenu = &PaneMenu{
		title:   title,
		entries: entries,
		form:    form,
	}
}

func (d *DashboardState) beginWorkspaceDropdown() {
	if d.workspaceDropdownArea == nil {
		return
	}
	anchor := *d.workspaceDropdownArea
	ids := d.workspaceIDs()
	active, hasActive := d.ActiveWorkspaceID()
	selected := 0
	if hasActive {
		selected = max(slices.Index(ids, active), 0)
	}
	entries := make([]paneMenuEntry, 0, len(ids))
	for _, id := range ids {
		label := d.workspaceDisplayName(id)
		if hasActive && id == active {
			label = l10n.Fc("workspace", "%s (current)", label)
		}
		entries = append(entries, paneMenuEntry{label: label, operation: PaneOperationWorkspace(id)})
	}
	if len(entries) == 0 {
		return
	}
	d.showPaneMenu(l10n.T("Workspaces"), entries)
	if menu := d.paneMenu; menu != nil {
		menu.anchor = &anchor
		menu.form.SetSelected(0, selected)
	}
	d.focus = FocusWorkspaces
	d.workspaceControlFocus = WorkspaceControlFocusTabs
	d.setSessionActionFocus(nil)
}

// beginCapacityDisksMenu opens the selected capacity row's filesystem
// details beneath its Disks cell, using the rendered button geometry as the
// anchor.
func (d *DashboardState) beginCapacityDisksMenu(index int) {
	if index < 0 || index >= len(d.capacityDisksAreas) || d.capacityDisksAreas[index] == nil {
		return
	}
	anchor := *d.capacityDisksAreas[index]
	ids := slices.Sorted(maps.Keys(d.capacityDetails))
	if index >= len(ids) {
		return
	}
	detail := d.capacityDetails[ids[index]]
	targetID := detail.Reading.ID
	rows := capacityDisksMenuLines(&detail)
	if len(rows) == 0 {
		return
	}
	entries := make([]paneMenuEntry, 0, len(rows))
	for _, line := range rows {
		entries = append(entries, paneMenuEntry{label: line.String(), operation: PaneOperationInformation{}})
	}
	d.showPaneMenu(l10n.T("Disks"), entries)
	if menu := d.paneMenu; menu != nil {
		menu.anchor = &anchor
		menu.displayRows = rows
		menu.capacityTarget = &targetID
	}
	d.focus = FocusTargets
	d.setSessionActionFocus(nil)
	d.capacityIndex = index
}

func (d *DashboardState) capacityDisksMenuOpen(targetID string) bool {
	return d.paneMenu != nil && d.paneMenu.capacityTarget != nil && *d.paneMenu.capacityTarget == targetID
}

// beginSupportPaneMenu opens the small menu that hangs from a support
// pane's title: Refresh, then the Setup pages for what the pane lists.
// Targets has Add machine…, Runtimes… and Machines…; Profiles has
// Settings…, the Agent Profiles page. Clicking the title opens it, and so
// does . while the pane has the keyboard. Sessions has its own buttons, so
// it has no title menu.
func (d *DashboardState) beginSupportPaneMenu(pane SupportPane) {
	type setting struct {
		label   l10n.Text
		command CommandId
	}
	var index int
	var title string
	var settings []setting
	switch pane {
	case SupportPaneTargets:
		index, title = 1, l10n.T("Targets")
		settings = []setting{
			{"Add machine…", CommandIdAddMachine},
			{"Runtimes…", CommandIdManageTargets},
			{"Machines…", CommandIdManageMachines},
			{"CPU by session…", CommandIdSessionCpuReport},
		}
	case SupportPaneQuota:
		index, title = 2, l10n.T("Profiles")
		settings = []setting{
			{"Settings…", CommandIdManageProfiles},
			{"Usage Dashboard…", CommandIdSessionUsageReport},
		}
	default:
		return
	}
	entries := []paneMenuEntry{{label: l10n.T("Refresh"), operation: PaneOperationCommand(CommandIdRefresh)}}
	for _, entry := range settings {
		entries = append(entries, paneMenuEntry{label: entry.label.T(), operation: PaneOperationCommand(entry.command)})
	}
	d.showPaneMenu(title, entries)
	// The title's first cell: one in from the pane's left edge, after the
	// border's corner or the minimized row's rule.
	var anchor *uv.Rectangle
	if d.paneAreas != nil {
		if area := d.paneAreas[index]; area.Dx() > 1 && area.Dy() > 0 {
			cell := uv.Rect(area.Min.X+1, area.Min.Y, 1, 1)
			anchor = &cell
		}
	}
	if menu := d.paneMenu; menu != nil {
		menu.anchor = anchor
	}
}

// beginQuotaRowMenu is the right-click menu on a Quota profile row.
func (d *DashboardState) beginQuotaRowMenu(profileID string, at uv.Position) {
	entries := []paneMenuEntry{
		{l10n.T("Refresh"), PaneOperationRefreshProfile(profileID)},
		{l10n.T("Usage…"), PaneOperationProfileUsage(profileID)},
	}
	if _, preferred := d.QuotaPreferred[profileID]; preferred {
		entries = append(entries, paneMenuEntry{l10n.T("Unpin preferred"), PaneOperationSetPreferredProfile{ProfileID: profileID, Preferred: false}})
	} else if d.canPreferQuotaProfile(profileID) {
		entries = append(entries, paneMenuEntry{l10n.T("Pin as preferred"), PaneOperationSetPreferredProfile{ProfileID: profileID, Preferred: true}})
	}
	d.showPaneMenu(profileID, entries)
	if d.paneMenu != nil {
		anchor := uv.Rect(at.X, at.Y, 1, 1)
		d.paneMenu.anchor = &anchor
	}
}

func (d *DashboardState) canPreferQuotaProfile(profileID string) bool {
	profile, ok := d.config.Get().Profiles[profileID]
	if !ok {
		return false
	}
	var quota *wiretypes.ProfileQuota
	if report, ok := d.quotas[profileID]; ok {
		quota = &report
	}
	if !profile.Enabled || wiretypes.ProfileQuotaBillingFor(profile.Kind, quota) == wiretypes.QuotaBillingUsage {
		return false
	}
	now := int64(min(core.EpochSeconds(), math.MaxInt64))
	if quota != nil && quota.Error == nil && quota.PrimaryWeeklyAtFloor(now) {
		return false
	}
	return true
}

// beginSessionRowMenu is the right-click menu on a session row. Its entries
// act on that row's session, never on the selected one. A harness-native
// child has no row and no record of its own, so it gets no menu.
func (d *DashboardState) beginSessionRowMenu(sessionID string, at uv.Position) {
	if d.IsNativeAgent(sessionID) || !d.state.Get().Sessions.ContainsKey(sessionID) {
		return
	}
	label, command := l10n.T("Dismiss notification"), CommandIdDismissNotification
	if _, waiting := d.waitingChildOf(sessionID); waiting {
		label, command = l10n.T("Open sub-agent question"), CommandIdOpenWaitingQuestion
	}
	entries := []paneMenuEntry{
		{label, PaneOperationSessionCommand{SessionID: sessionID, ID: command}},
		{l10n.T("Copy session ID"), PaneOperationSessionCommand{SessionID: sessionID, ID: CommandIdCopySessionId}},
		{l10n.T("New session with these settings"), PaneOperationNewSessionLike(sessionID)},
	}
	firstEnabled := max(slices.IndexFunc(entries, func(entry paneMenuEntry) bool {
		return d.paneOperationEnabled(entry.operation)
	}), 0)
	d.showPaneMenu(l10n.T("Session"), entries)
	if menu := d.paneMenu; menu != nil {
		anchor := uv.Rect(at.X, at.Y, 1, 1)
		menu.anchor = &anchor
		menu.form.SetSelected(0, firstEnabled)
	}
}

// dismissibleSessionsIn is the sessions in workspaceID whose notification
// "Dismiss notification" could dismiss now. The workspace menu draws its row
// and runs it from this one answer.
func (d *DashboardState) dismissibleSessionsIn(workspaceID string) []string {
	ids := []string{}
	for _, session := range d.state.Get().Sessions.All() {
		if session.WorkspaceID != workspaceID {
			continue
		}
		if _, ready := dismissNotificationAvailableFor(d, session.ID).(AvailabilityReady); ready {
			ids = append(ids, session.ID)
		}
	}
	return ids
}

func (d *DashboardState) beginWorkspaceRowMenu(workspaceID string, at uv.Position) {
	entries := []paneMenuEntry{{l10n.T("Clear notifications"), PaneOperationClearWorkspaceNotifications(workspaceID)}}
	d.showPaneMenu(l10n.T("Workspace"), entries)
	if d.paneMenu != nil {
		anchor := uv.Rect(at.X, at.Y, 1, 1)
		d.paneMenu.anchor = &anchor
	}
}

// paneOperationEnabled says whether a pane-menu row can run now. Both the
// drawing and the activation ask here, so a row that looks disabled cannot
// be run from the keyboard, a digit or the mouse.
func (d *DashboardState) paneOperationEnabled(operation PaneOperation) bool {
	switch operation := operation.(type) {
	case PaneOperationSessionCommand:
		switch operation.ID {
		case CommandIdDismissNotification:
			_, ready := dismissNotificationAvailableFor(d, operation.SessionID).(AvailabilityReady)
			return ready
		case CommandIdOpenWaitingQuestion:
			_, waiting := d.waitingChildOf(operation.SessionID)
			return waiting
		default:
			return d.state.Get().Sessions.ContainsKey(operation.SessionID)
		}
	case PaneOperationNewSessionLike:
		return d.state.Get().Sessions.ContainsKey(string(operation))
	case PaneOperationClearWorkspaceNotifications:
		return len(d.dismissibleSessionsIn(string(operation))) > 0
	default:
		return true
	}
}

// runSessionCommand runs id for sessionID as its own menu row would: the
// command acts on the named session for exactly this call.
func (d *DashboardState) runSessionCommand(sessionID string, id CommandId) DashboardAction {
	if !d.state.Get().Sessions.ContainsKey(sessionID) {
		d.SetNotice(l10n.T("This session is no longer available."))
		return DashboardActionNone{}
	}
	saved := d.commandSessionOverride
	d.commandSessionOverride = &sessionID
	action := d.runAvailableCommand(id)
	d.commandSessionOverride = saved
	return action
}

func (d *DashboardState) handlePaneMenuEvent(event tea.Msg) DashboardAction {
	d.lastEventConsumed = true
	if menu := d.paneMenu; menu != nil && menu.capacityTarget != nil {
		closes := false
		switch event := event.(type) {
		case tea.KeyPressMsg:
			closes = chat.KeyPressCode(event) == 'd'
		case tea.MouseClickMsg:
			mouse := event.Mouse()
			closes = mouse.Button == tea.MouseLeft && menu.anchor != nil && rectContains(*menu.anchor, mouse.X, mouse.Y)
		}
		if closes {
			d.paneMenu = nil
			return DashboardActionNone{}
		}
	}
	menu := d.paneMenu
	if menu == nil {
		return DashboardActionNone{}
	}
	direct := -1
	if key, ok := event.(tea.KeyPressMsg); ok {
		if code := chat.KeyPressCode(key); code >= '1' && code <= '9' {
			direct = int(code - '1')
		}
	}
	var interaction chat.Interaction[int]
	if direct < 0 {
		interaction = menu.form.Handle(event).Action
	}
	if _, cancel := interaction.(chat.InteractionCancel[int]); cancel {
		d.paneMenu = nil
		return DashboardActionNone{}
	}
	selected := direct
	if selected < 0 {
		if activate, ok := interaction.(chat.InteractionActivate[int]); ok && activate.ID == 0 {
			selected, _ = menu.form.Selected(0)
		}
	}
	if selected < 0 || selected >= len(menu.entries) {
		return DashboardActionNone{}
	}
	operation := menu.entries[selected].operation
	if !d.paneOperationEnabled(operation) {
		return DashboardActionNone{}
	}
	d.paneMenu = nil
	d.lastRowClick = nil
	switch operation := operation.(type) {
	case PaneOperationCommand:
		return d.runAvailableCommand(CommandId(operation))
	case PaneOperationInformation:
		return DashboardActionNone{}
	case PaneOperationRefreshProfile:
		return DashboardActionProbeQuotaProfile{ProfileID: string(operation)}
	case PaneOperationSetPreferredProfile:
		return DashboardActionSetQuotaPreferredProfile{ProfileID: operation.ProfileID, Preferred: operation.Preferred}
	case PaneOperationProfileUsage:
		profile := string(operation)
		d.beginSessionUsageReport(&profile)
		return DashboardActionNone{}
	case PaneOperationSessionCommand:
		return d.runSessionCommand(operation.SessionID, operation.ID)
	case PaneOperationNewSessionLike:
		return d.beginNewSessionLike(string(operation))
	case PaneOperationClearWorkspaceNotifications:
		dismissals := []wiretypes.DaemonPair[string, core.NotificationDismissal]{}
		for _, sessionID := range d.dismissibleSessionsIn(string(operation)) {
			if target, ok := d.submitNotificationDismissal(sessionID); ok {
				dismissals = append(dismissals, wiretypes.DaemonPair[string, core.NotificationDismissal]{First: sessionID, Second: target})
			}
		}
		if len(dismissals) == 0 {
			return DashboardActionNone{}
		}
		return DashboardActionDismissNotifications{Dismissals: dismissals}
	case PaneOperationWorkspace:
		if slices.Contains(d.workspaceIDs(), string(operation)) {
			return DashboardActionSelectWorkspace{WorkspaceID: string(operation)}
		}
		return DashboardActionNone{}
	default:
		return DashboardActionNone{}
	}
}

// childPaneTitle is the title of a pane that shows a child's conversation
// read-only in place of a chat (a native child, a stopped sub-agent): the
// child's name first, then as many of its status words as fit, dropped from
// the end. A name too long for the row alone ends in an ellipsis.
//
// Like the chat title, it stops short of the chips at the right of the title
// row (the `N waiting` chip).
func childPaneTitle(dashboard *DashboardState, pane PaneId, width int, name string, status []string) chat.Line {
	room := max(max(width-2, 0)-paneTitleReserve(dashboard, width, 0), 0)
	var fitted *chat.Line
	for shown := len(status); shown >= 0; shown-- {
		var title strings.Builder
		title.WriteString(" " + name)
		for _, word := range status[:shown] {
			title.WriteString(" · ")
			title.WriteString(word)
		}
		title.WriteString(" ")
		line := chat.RawLine(title.String())
		if line.Width() <= room {
			fitted = &line
			break
		}
	}
	if fitted == nil {
		line := chat.TruncateLineToWidth(chat.RawLine(" "+name+" "), room)
		fitted = &line
	}
	return *fitted
}

// paneTitleReserve is the columns a conversation's own title must leave clear
// at the right for the chips drawn over it: the `N waiting` chip, and
// whatever else the host reserved.
func paneTitleReserve(dashboard *DashboardState, width int, reserve int) int {
	return max(reserve, waitingChipReserve(dashboard))
}

// dropdownPopup is where a dropdown sits: under the title it hangs from, as
// wide as its longest line needs. It opens upward when there is no room
// below, as for a minimized pane, whose one row sits just above the footer.
func dropdownPopup(area uv.Rectangle, anchor uv.Rectangle, title string, items []chat.Line) uv.Rectangle {
	// The title sits on the top border between the two corners.
	content := chat.RawLine(title).Width() + 2
	for _, item := range items {
		content = max(content, item.Width())
	}
	width := min(max(content+4, 16), area.Dx())
	wantedHeight := min(len(items)+2, area.Dy())
	below := max(area.Max.Y-anchor.Max.Y, 0)
	above := max(anchor.Min.Y-area.Min.Y, 0)
	openBelow := below >= wantedHeight || below >= above
	room := above
	if openBelow {
		room = below
	}
	height := max(min(wantedHeight, room), 1)
	x := max(min(anchor.Min.X, max(area.Max.X-width, 0)), area.Min.X)
	y := max(anchor.Min.Y-height, 0)
	if openBelow {
		y = anchor.Max.Y
	}
	return uv.Rect(x, y, width, height)
}

func renderPaneMenu(frame *chat.Frame, area uv.Rectangle, dashboard *DashboardState) {
	menu := dashboard.paneMenu
	if menu == nil {
		return
	}
	var items []chat.Line
	if menu.displayRows != nil {
		items = slices.Clone(menu.displayRows)
	} else {
		items = make([]chat.Line, 0, len(menu.entries))
		for _, entry := range menu.entries {
			if workspace, ok := entry.operation.(PaneOperationWorkspace); ok {
				if badge := attentionBadge(dashboard.workspaceAttentionSummary(string(workspace))); badge != nil {
					// Keep attention ahead of names so clipping cannot hide it.
					items = append(items, chat.LineFrom(*badge, chat.RawSpan(" "+entry.label)))
					continue
				}
			}
			items = append(items, chat.RawLine(entry.label))
		}
	}
	var popup uv.Rectangle
	switch {
	case menu.anchor != nil:
		popup = dropdownPopup(area, *menu.anchor, menu.title, items)
	default:
		width := min(area.Dx(), 44)
		height := min(area.Dy(), len(menu.entries)+2)
		popup = uv.Rect(area.Min.X+(area.Dx()-width)/2, area.Min.Y+(area.Dy()-height)/2, width, height)
	}
	menu.popup = popup
	form := &menu.form
	selected, _ := form.Selected(0)
	form.BeginFrame()
	form.SetBounds(popup)
	block := chat.Modal().WithTitle(chat.RawLine(menu.title))
	inner := block.Inner(popup)
	frame.RenderWidget(chat.Clear{}, popup)
	frame.RenderWidget(block, popup)
	rowMap := make([]*int, len(items))
	for index := range rowMap {
		row := index
		rowMap[index] = &row
	}
	if menu.displayRows != nil {
		selected = min(selected, max(len(items)-1, 0))
		enabled := make([]bool, len(items))
		for index := range enabled {
			enabled[index] = true
		}
		chat.ChoiceListRenderWithRows(frame, inner, items, selected, rowMap, enabled, &form.Form, 0)
		form.SetMenu(true)
		form.SetListActivation(0, chat.ListActivationDoubleClick)
		offset := form.ListOffset(0)
		rows := make([]chat.Line, 0, len(items))
		for index, line := range items {
			if index == selected {
				highlight := chat.Style{}.Background(chat.ThemePalette().Selection).Add(chat.ModifierBold)
				if chat.ReverseVideo() {
					highlight = chat.Style{}.Add(chat.ModifierReversed | chat.ModifierBold)
				}
				line = line.PatchStyle(highlight)
			}
			rows = append(rows, line)
		}
		frame.RenderWidget(chat.NewParagraph(chat.TextFrom(rows...)).WithScroll(offset, 0), inner)
	} else {
		enabled := make([]bool, 0, len(menu.entries))
		for _, entry := range menu.entries {
			enabled = append(enabled, dashboard.paneOperationEnabled(entry.operation))
		}
		chat.ChoiceListRenderWithRows(frame, inner, items, selected, rowMap, enabled, &form.Form, 0)
		form.SetMenu(true)
		form.SetListActivation(0, chat.ListActivationSingleClick)
	}
	form.EndFrame(0)
}
