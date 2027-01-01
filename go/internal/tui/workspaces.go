// Port of mj-tui/src/workspaces.rs.
//
// Workspace tabs and the non-blocking workspace manager.
//
// Rust's `Option<DashboardAction>` results are a DashboardAction here, nil
// being "not handled": DashboardActionNone is a handled event that asks for
// nothing, as in Rust.
package tui

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	uv "github.com/charmbracelet/ultraviolet"

	"github.com/BrokkAi/mjolnir/go/internal/chat"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// WorkspaceDraftEntry is a detached composer draft shown by the workspace
// manager.
type WorkspaceDraftEntry struct {
	ID string
	// SessionID is nil for a draft that belonged to no session.
	SessionID *string
	// SessionTitle is nil when the session has no title or is gone.
	SessionTitle *string
	Preview      string
	Source       string
	SavedAt      string
	// OwnerPID is nil when no process owns the draft.
	OwnerPID *uint32
}

// Equal compares two drafts field by field (Rust's derived PartialEq).
func (e *WorkspaceDraftEntry) Equal(other *WorkspaceDraftEntry) bool {
	sameString := func(a, b *string) bool { return (a == nil) == (b == nil) && (a == nil || *a == *b) }
	sameOwner := (e.OwnerPID == nil) == (other.OwnerPID == nil) &&
		(e.OwnerPID == nil || *e.OwnerPID == *other.OwnerPID)
	return e.ID == other.ID && sameString(e.SessionID, other.SessionID) &&
		sameString(e.SessionTitle, other.SessionTitle) && e.Preview == other.Preview &&
		e.Source == other.Source && e.SavedAt == other.SavedAt && sameOwner
}

func (e *WorkspaceDraftEntry) sessionLabel() chat.SessionName {
	switch {
	case e.SessionTitle != nil && e.SessionID != nil:
		return chat.SessionDisplayLabel(*e.SessionTitle, *e.SessionID)
	case e.SessionTitle != nil:
		return chat.SessionName{Title: *e.SessionTitle}
	case e.SessionID != nil:
		return chat.SessionName{Title: *e.SessionID}
	}
	return chat.SessionName{Title: l10n.Tc("draft with no session", "unattached")}
}

// compactTime is the save time in local time (Rust's chrono::Local, even
// under test), or the stored text when it is not RFC 3339.
func (e *WorkspaceDraftEntry) compactTime() string {
	saved, err := time.Parse(time.RFC3339, e.SavedAt)
	if err != nil {
		return e.SavedAt
	}
	return core.FormatDisplayTime(saved.In(time.Local), "Jan 2 15:04")
}

// WorkspaceManagementEntry is the workspace and its detached drafts returned
// by the controller's background management query.
type WorkspaceManagementEntry struct {
	Workspace core.WorkspaceRecord
	Drafts    []WorkspaceDraftEntry
}

// Equal compares two entries field by field (Rust's derived PartialEq).
func (e *WorkspaceManagementEntry) Equal(other *WorkspaceManagementEntry) bool {
	return e.Workspace == other.Workspace &&
		slices.EqualFunc(e.Drafts, other.Drafts, func(a, b WorkspaceDraftEntry) bool { return a.Equal(&b) })
}

// Clone copies the entry and its drafts (Rust's derived Clone).
func (e *WorkspaceManagementEntry) Clone() WorkspaceManagementEntry {
	return WorkspaceManagementEntry{Workspace: e.Workspace, Drafts: slices.Clone(e.Drafts)}
}

// WorkspaceControlFocus is the transient focus inside the workspace pane:
// its tabs or the pinned manager button.
type WorkspaceControlFocus int

const (
	WorkspaceControlFocusTabs WorkspaceControlFocus = iota
	WorkspaceControlFocusMenu
)

// WorkspaceManagerView is the page the workspace manager shows. The
// variants are comparable, so == is Rust's derived PartialEq; GoString is
// Rust's Debug, which the draft list uses as its identity.
//
//sumtype:decl
type WorkspaceManagerView interface {
	isWorkspaceManagerView()
	GoString() string
}

// WorkspaceManagerViewList is the list of workspaces.
type WorkspaceManagerViewList struct{}

// WorkspaceManagerViewCreate names a new workspace.
type WorkspaceManagerViewCreate struct{}

// WorkspaceManagerViewRename renames a workspace.
type WorkspaceManagerViewRename struct {
	WorkspaceID string
}

// WorkspaceManagerViewClose confirms deleting a workspace.
type WorkspaceManagerViewClose struct {
	WorkspaceID   string
	WorkspaceName string
	SessionCount  uint64
	DraftCount    int
}

// WorkspaceManagerViewDrafts lists a workspace's detached drafts.
type WorkspaceManagerViewDrafts struct {
	WorkspaceID string
}

func (WorkspaceManagerViewList) isWorkspaceManagerView()   {}
func (WorkspaceManagerViewCreate) isWorkspaceManagerView() {}
func (WorkspaceManagerViewRename) isWorkspaceManagerView() {}
func (WorkspaceManagerViewClose) isWorkspaceManagerView()  {}
func (WorkspaceManagerViewDrafts) isWorkspaceManagerView() {}

func (WorkspaceManagerViewList) GoString() string   { return "List" }
func (WorkspaceManagerViewCreate) GoString() string { return "Create" }

func (v WorkspaceManagerViewRename) GoString() string {
	return fmt.Sprintf("Rename { workspace_id: %s }", core.RustDebugString(v.WorkspaceID))
}

func (v WorkspaceManagerViewClose) GoString() string {
	return fmt.Sprintf(
		"Close { workspace_id: %s, workspace_name: %s, session_count: %d, draft_count: %d }",
		core.RustDebugString(v.WorkspaceID), core.RustDebugString(v.WorkspaceName), v.SessionCount, v.DraftCount,
	)
}

func (v WorkspaceManagerViewDrafts) GoString() string {
	return fmt.Sprintf("Drafts { workspace_id: %s }", core.RustDebugString(v.WorkspaceID))
}

// WorkspaceControl identifies the workspace manager's controls.
type WorkspaceControl int

const (
	WorkspaceControlList WorkspaceControl = iota
	WorkspaceControlDraftList
	WorkspaceControlNew
	WorkspaceControlOpen
	WorkspaceControlRename
	WorkspaceControlSave
	WorkspaceControlDelete
	WorkspaceControlConfirmClose
	WorkspaceControlDrafts
	WorkspaceControlName
	WorkspaceControlCreate
	WorkspaceControlRecover
	WorkspaceControlDiscard
	WorkspaceControlDiscardAll
	WorkspaceControlCancel
	WorkspaceControlBack
)

// WorkspaceMutation is the background operation the manager is waiting on.
// The values are the Rust variant names.
type WorkspaceMutation string

const (
	WorkspaceMutationClose      WorkspaceMutation = "Close"
	WorkspaceMutationLoad       WorkspaceMutation = "Load"
	WorkspaceMutationCreate     WorkspaceMutation = "Create"
	WorkspaceMutationRename     WorkspaceMutation = "Rename"
	WorkspaceMutationRecover    WorkspaceMutation = "Recover"
	WorkspaceMutationDiscard    WorkspaceMutation = "Discard"
	WorkspaceMutationDiscardAll WorkspaceMutation = "DiscardAll"
)

// progress is what the manager's busy row says while m runs. The English
// names the operation as Rust's Debug printed it.
func (m WorkspaceMutation) progress() string {
	switch m {
	case WorkspaceMutationClose:
		return ""
	case WorkspaceMutationLoad:
		return l10n.T("Working: Load")
	case WorkspaceMutationCreate:
		return l10n.T("Working: Create")
	case WorkspaceMutationRename:
		return l10n.T("Working: Rename")
	case WorkspaceMutationRecover:
		return l10n.T("Working: Recover")
	case WorkspaceMutationDiscard:
		return l10n.T("Working: Discard")
	default:
		return l10n.T("Working: DiscardAll")
	}
}

// WorkspaceManager is the state for the workspace manager. It only stores a
// snapshot and drafts; all filesystem/database work is requested through
// [DashboardAction].
//
// Rust's RefCell form is a plain field mutated through the manager's
// pointer.
type WorkspaceManager struct {
	generation        uint64
	activeWorkspaceID *string
	entries           []WorkspaceManagementEntry
	selected          int
	selectedDraft     int
	view              WorkspaceManagerView
	// pendingCommand is the rename or delete the shortcut asked for before
	// the first snapshot arrived; nil when there is none.
	pendingCommand *pendingWorkspaceCommand
	// openedByShortcut says the Rename or Close view was opened by its
	// shortcut from the dashboard, not from the list, so leaving it returns
	// to the dashboard.
	openedByShortcut bool
	name             chat.TextInput
	form             chat.Dialog[WorkspaceControl]
	loading          bool
	// busy is the mutation in flight; nil when there is none.
	busy    *WorkspaceMutation
	error   *string
	success *string
}

// pendingWorkspaceCommand is Rust's `(workspace_id, close)` pair.
type pendingWorkspaceCommand struct {
	workspaceID string
	close       bool
}

func managerForm() chat.Dialog[WorkspaceControl] {
	return chat.NewDialog[WorkspaceControl]()
}

func (m *WorkspaceManager) prepareDialogState() {
	m.syncForm()
	form := &m.form
	form.SetDismissalEnabled(m.busy == nil || *m.busy == WorkspaceMutationLoad ||
		*m.busy == WorkspaceMutationRecover)
	form.SetActionRole(WorkspaceControlCancel, chat.ActionRoleCancel)
	form.SetActionRole(WorkspaceControlBack, chat.ActionRoleBack)
	switch m.view.(type) {
	case WorkspaceManagerViewCreate, WorkspaceManagerViewRename:
		form.TrackDraft([]string{m.name.String()})
		form.SetDismissActions([]WorkspaceControl{WorkspaceControlCancel, WorkspaceControlBack})
		primary := WorkspaceControlSave
		if _, create := m.view.(WorkspaceManagerViewCreate); create {
			primary = WorkspaceControlCreate
		}
		form.SetDefaultAction(primary)
		form.SetSubmit(WorkspaceControlName, primary)
	default:
		form.ResetDraft()
		form.SetDismissActions([]WorkspaceControl{WorkspaceControlCancel})
	}
}

// workspaceManagerLoading is Rust's `WorkspaceManager::loading`: a manager
// waiting for its first snapshot.
func workspaceManagerLoading(generation uint64, activeWorkspaceID *string) WorkspaceManager {
	busy := WorkspaceMutationLoad
	return WorkspaceManager{
		generation:        generation,
		activeWorkspaceID: activeWorkspaceID,
		view:              WorkspaceManagerViewList{},
		name:              chat.NewTextInput(),
		form:              managerForm(),
		loading:           true,
		busy:              &busy,
	}
}

func (m *WorkspaceManager) selectedEntry() *WorkspaceManagementEntry {
	if m.selected < 0 || m.selected >= len(m.entries) {
		return nil
	}
	return &m.entries[m.selected]
}

// selectIndex is Rust's `WorkspaceManager::select`, renamed because select
// is a Go keyword.
func (m *WorkspaceManager) selectIndex(index int) {
	m.selected = min(index, max(len(m.entries)-1, 0))
	m.selectedDraft = 0
	if _, list := m.view.(WorkspaceManagerViewList); list {
		if entry := m.selectedEntry(); entry != nil {
			m.name = chat.TextInputFromValue(entry.Workspace.Name).WithMaxChars(64)
		}
	}
}

func (m *WorkspaceManager) viewWorkspaceID() (string, bool) {
	switch view := m.view.(type) {
	case WorkspaceManagerViewRename:
		return view.WorkspaceID, true
	case WorkspaceManagerViewClose:
		return view.WorkspaceID, true
	case WorkspaceManagerViewDrafts:
		return view.WorkspaceID, true
	default:
		return "", false
	}
}

func (m *WorkspaceManager) viewedEntry() *WorkspaceManagementEntry {
	workspaceID, ok := m.viewWorkspaceID()
	if !ok {
		return nil
	}
	for index := range m.entries {
		if m.entries[index].Workspace.ID == workspaceID {
			return &m.entries[index]
		}
	}
	return nil
}

func (m *WorkspaceManager) openSelectedCommand(close bool) {
	entry := m.selectedEntry()
	if entry == nil {
		return
	}
	m.openedByShortcut = false
	m.name = chat.TextInputFromValue(entry.Workspace.Name).WithMaxChars(64)
	if close {
		m.view = WorkspaceManagerViewClose{
			WorkspaceID:   entry.Workspace.ID,
			WorkspaceName: entry.Workspace.Name,
			SessionCount:  entry.Workspace.SessionCount,
			DraftCount:    len(entry.Drafts),
		}
	} else {
		m.view = WorkspaceManagerViewRename{WorkspaceID: entry.Workspace.ID}
	}
	m.error = nil
	m.success = nil
	if close {
		m.form.Focus(WorkspaceControlCancel)
	} else {
		m.form.Focus(WorkspaceControlName)
	}
}

func (m *WorkspaceManager) setError(message string) {
	m.loading = false
	m.busy = nil
	m.error = &message
	m.success = nil
	m.form.RevealTop()
}

func (m *WorkspaceManager) canMutate() bool {
	return !m.loading && m.busy == nil
}

// leavesToDashboard reports whether leaving the current view should close
// the manager: the view was opened by its shortcut, so the list is not
// where the user was.
func (m *WorkspaceManager) leavesToDashboard() bool {
	switch m.view.(type) {
	case WorkspaceManagerViewRename, WorkspaceManagerViewClose:
		return m.openedByShortcut
	default:
		return false
	}
}

func (m *WorkspaceManager) resetToList() {
	m.openedByShortcut = false
	m.view = WorkspaceManagerViewList{}
	m.selectedDraft = 0
	m.error = nil
	m.success = nil
	if entry := m.selectedEntry(); entry != nil {
		m.name = chat.TextInputFromValue(entry.Workspace.Name).WithMaxChars(64)
	}
	m.form.Focus(WorkspaceControlList)
}

func (m *WorkspaceManager) actions() []chat.ButtonSpec[WorkspaceControl] {
	ready := m.canMutate()
	dismiss := m.busy == nil
	button := func(id WorkspaceControl, label string, enabled bool) chat.ButtonSpec[WorkspaceControl] {
		return chat.ButtonSpec[WorkspaceControl]{ID: id, Label: label, Enabled: enabled}
	}
	switch m.view.(type) {
	case WorkspaceManagerViewList:
		selected := m.selectedEntry()
		actions := []chat.ButtonSpec[WorkspaceControl]{
			button(WorkspaceControlNew, l10n.T("New workspace"), ready),
			button(WorkspaceControlRename, l10n.T("Rename"), ready && selected != nil),
			button(WorkspaceControlDelete, l10n.T("Delete…"), ready && selected != nil),
		}
		if selected != nil && len(selected.Drafts) > 0 {
			actions = append(actions, button(WorkspaceControlDrafts, l10n.T("Drafts"), ready))
		}
		// Opening a workspace needs no details: it stays available while
		// the details load runs or failed, but not while a mutation is in
		// flight.
		openable := selected != nil && (m.busy == nil || *m.busy == WorkspaceMutationLoad)
		return append(actions, button(WorkspaceControlOpen, l10n.T("Open"), openable))
	case WorkspaceManagerViewCreate:
		return []chat.ButtonSpec[WorkspaceControl]{
			button(WorkspaceControlCancel, l10n.T("Cancel"), dismiss),
			button(WorkspaceControlBack, l10n.T("Back"), dismiss),
			button(WorkspaceControlCreate, l10n.T("Create"), ready),
		}
	case WorkspaceManagerViewRename:
		return []chat.ButtonSpec[WorkspaceControl]{
			button(WorkspaceControlCancel, l10n.T("Cancel"), dismiss),
			button(WorkspaceControlBack, l10n.T("Back"), dismiss),
			button(WorkspaceControlSave, l10n.T("Save"), ready),
		}
	case WorkspaceManagerViewClose:
		return []chat.ButtonSpec[WorkspaceControl]{
			button(WorkspaceControlCancel, l10n.T("Cancel"), dismiss),
			button(WorkspaceControlConfirmClose, l10n.T("Delete workspace"), ready),
		}
	default:
		var drafts []WorkspaceDraftEntry
		if viewed := m.viewedEntry(); viewed != nil {
			drafts = viewed.Drafts
		}
		recovering := m.busy != nil && *m.busy == WorkspaceMutationRecover
		recoverable := m.selectedDraft >= 0 && m.selectedDraft < len(drafts) && drafts[m.selectedDraft].SessionID != nil
		actions := []chat.ButtonSpec[WorkspaceControl]{
			button(WorkspaceControlBack, l10n.T("Back"), dismiss || recovering),
			button(WorkspaceControlRecover, l10n.T("Recover"), ready && recoverable),
			button(WorkspaceControlDiscard, l10n.T("Discard"), ready && len(drafts) > 0),
		}
		if len(drafts) > 1 {
			actions = append(actions, button(WorkspaceControlDiscardAll, l10n.T("Discard all"), ready))
		}
		return actions
	}
}

func (m *WorkspaceManager) syncForm() {
	actions := m.actions()
	draftLen := 0
	if entry := m.viewedEntry(); entry != nil {
		draftLen = len(entry.Drafts)
	}
	form := &m.form
	form.BeginUpdate()
	var initial WorkspaceControl
	switch m.view.(type) {
	case WorkspaceManagerViewList:
		form.DeclareWithEnabled(
			WorkspaceControlList,
			chat.ControlKindChoiceList{Len: len(m.entries), Identity: m.workspaceIdentity(), Selected: m.selected},
			len(m.entries) > 0,
		)
		if len(m.entries) == 0 {
			initial = WorkspaceControlNew
		} else {
			initial = WorkspaceControlList
		}
	case WorkspaceManagerViewCreate, WorkspaceManagerViewRename:
		form.Declare(WorkspaceControlName, chat.ControlKindTextField{})
		initial = WorkspaceControlName
	case WorkspaceManagerViewClose:
		initial = WorkspaceControlCancel
	default:
		form.DeclareWithEnabled(
			WorkspaceControlDraftList,
			chat.ControlKindChoiceList{Len: draftLen, Identity: m.draftIdentity(), Selected: m.selectedDraft},
			draftLen > 0,
		)
		initial = WorkspaceControlDraftList
	}
	declared := make([]chat.DialogAction[WorkspaceControl], 0, len(actions))
	for _, action := range actions {
		var role chat.ActionRole
		switch action.ID {
		case WorkspaceControlCancel:
			role = chat.ActionRoleCancel
		case WorkspaceControlBack:
			role = chat.ActionRoleBack
		case WorkspaceControlOpen, WorkspaceControlCreate, WorkspaceControlSave,
			WorkspaceControlConfirmClose, WorkspaceControlRecover:
			role = chat.ActionRolePrimary
		default:
			role = chat.ActionRoleSecondary
		}
		declared = append(declared, chat.DialogAction[WorkspaceControl]{
			ID:      action.ID,
			Label:   action.Label,
			Enabled: action.Enabled,
			Role:    role,
		})
	}
	form.DeclareActions(declared)
	form.EndFrame(initial)
}

// Clone copies the manager, its entries and its form (Rust's derived
// Clone).
func (m *WorkspaceManager) Clone() WorkspaceManager {
	clone := *m
	clone.activeWorkspaceID = workspacesCloneString(m.activeWorkspaceID)
	clone.entries = make([]WorkspaceManagementEntry, len(m.entries))
	for index := range m.entries {
		clone.entries[index] = m.entries[index].Clone()
	}
	if m.pendingCommand != nil {
		pending := *m.pendingCommand
		clone.pendingCommand = &pending
	}
	clone.form = m.form.Clone()
	if m.busy != nil {
		busy := *m.busy
		clone.busy = &busy
	}
	clone.error = workspacesCloneString(m.error)
	clone.success = workspacesCloneString(m.success)
	return clone
}

// Equal compares two managers field by field (Rust's derived PartialEq).
func (m *WorkspaceManager) Equal(other *WorkspaceManager) bool {
	samePending := (m.pendingCommand == nil) == (other.pendingCommand == nil) &&
		(m.pendingCommand == nil || *m.pendingCommand == *other.pendingCommand)
	sameBusy := (m.busy == nil) == (other.busy == nil) && (m.busy == nil || *m.busy == *other.busy)
	return m.generation == other.generation &&
		workspacesStringsEqual(m.activeWorkspaceID, other.activeWorkspaceID) &&
		slices.EqualFunc(m.entries, other.entries, func(a, b WorkspaceManagementEntry) bool { return a.Equal(&b) }) &&
		m.selected == other.selected &&
		m.selectedDraft == other.selectedDraft &&
		m.view == other.view &&
		samePending &&
		m.openedByShortcut == other.openedByShortcut &&
		m.name.Equal(&other.name) &&
		m.form.Equal(&other.form) &&
		m.loading == other.loading &&
		sameBusy &&
		workspacesStringsEqual(m.error, other.error) &&
		workspacesStringsEqual(m.success, other.success)
}

// workspacesCloneString copies an optional string.
func workspacesCloneString(value *string) *string {
	if value == nil {
		return nil
	}
	clone := *value
	return &clone
}

// workspacesStringsEqual compares two optional strings as Rust compares
// `Option<String>`.
func workspacesStringsEqual(a, b *string) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

func workspaceManagerRef(mode Mode) *WorkspaceManager {
	if manager, ok := mode.(ModeWorkspaceManager); ok {
		return manager.WorkspaceManager
	}
	return nil
}

// workspaceManagerForResults is the manager that owns the current
// workspace-management generation, whether it is on screen or displaced by a
// modal dialog.
func (d *DashboardState) workspaceManagerForResults() *WorkspaceManager {
	if manager := workspaceManagerRef(d.mode); manager != nil {
		if manager.generation == d.workspaceManagementGeneration {
			return manager
		}
		return nil
	}
	if d.workspaceManager != nil && d.workspaceManager.generation == d.workspaceManagementGeneration {
		return d.workspaceManager
	}
	return nil
}

// sortWorkspaceEntries lists workspaces by name, whatever order the daemon
// keeps.
func sortWorkspaceEntries(entries []WorkspaceManagementEntry) {
	slices.SortStableFunc(entries, func(a, b WorkspaceManagementEntry) int {
		return cmp.Or(
			strings.Compare(strings.ToLower(a.Workspace.Name), strings.ToLower(b.Workspace.Name)),
			strings.Compare(a.Workspace.Name, b.Workspace.Name),
			strings.Compare(a.Workspace.ID, b.Workspace.ID),
		)
	})
}

// handleWorkspacePaneKey handles the two keyboard stops inside the
// workspace pane. Tabs own left/right selection (with up/down as vertical
// mirrors of the same moves); the pinned menu is a second local stop before
// the ordinary dashboard Tab ring continues to Sessions. It returns nil when
// the key is not the pane's.
func (d *DashboardState) handleWorkspacePaneKey(key tea.KeyMsg) DashboardAction {
	press := tea.KeyPressMsg(key.Key())
	if d.focus != FocusWorkspaces || press.Mod&(tea.ModCtrl|tea.ModAlt|tea.ModSuper) != 0 {
		return nil
	}
	code := chat.KeyPressCode(press)
	if _, ok := d.SubagentParentID(); ok && (code == tea.KeyEnter || code == ' ' || code == tea.KeyEscape) {
		d.recordEventHandled()
		return DashboardActionExitSubagentWorkspace{}
	}
	if d.workspaceDropdownArea != nil &&
		d.workspaceControlFocus == WorkspaceControlFocusTabs &&
		(code == tea.KeyEnter || code == ' ') {
		d.beginWorkspaceDropdown()
		d.recordEventHandled()
		return DashboardActionNone{}
	}
	// The tab row is horizontal, so Up/Down carry the same meaning as
	// Left/Right everywhere in this pane.
	switch code {
	case tea.KeyUp:
		code = tea.KeyLeft
	case tea.KeyDown:
		code = tea.KeyRight
	}
	// Bubble Tea reports crossterm's BackTab as Tab with Shift.
	backTab := code == tea.KeyTab && press.Mod.Contains(tea.ModShift)
	tabs := d.workspaceControlFocus == WorkspaceControlFocusTabs
	menu := d.workspaceControlFocus == WorkspaceControlFocusMenu
	switch {
	case tabs && code == tea.KeyTab && !backTab:
		d.workspaceControlFocus = WorkspaceControlFocusMenu
		d.surfaceForm.Focus(SurfaceControlWorkspaceMenu{})
		d.recordEventHandled()
		return DashboardActionNone{}
	case menu && code == tea.KeyTab && !backTab:
		d.CycleFocus(false)
		d.recordEventHandled()
		return DashboardActionNone{}
	case menu && backTab:
		d.workspaceControlFocus = WorkspaceControlFocusTabs
		d.recordEventHandled()
		return DashboardActionNone{}
	case tabs && backTab:
		d.CycleFocus(true)
		d.recordEventHandled()
		return DashboardActionNone{}
	case menu && code == tea.KeyLeft:
		d.workspaceControlFocus = WorkspaceControlFocusTabs
		d.recordEventHandled()
		return DashboardActionNone{}
	case menu && (code == tea.KeyEnter || code == ' '):
		d.recordEventHandled()
		return d.DispatchCommand(CommandIdWorkspaces)
	case tabs && code == tea.KeyRight:
		ids := d.workspaceIDs()
		atEnd := false
		if active, ok := d.ActiveWorkspaceID(); ok {
			if index := slices.Index(ids, active); index >= 0 {
				atEnd = index+1 >= len(ids)
			}
		}
		if atEnd {
			d.workspaceControlFocus = WorkspaceControlFocusMenu
			d.surfaceForm.Focus(SurfaceControlWorkspaceMenu{})
			d.recordEventHandled()
			return DashboardActionNone{}
		}
		d.recordEventHandled()
		return d.selectAdjacentWorkspace(1)
	case tabs && code == tea.KeyLeft:
		d.recordEventHandled()
		return d.selectAdjacentWorkspace(-1)
	default:
		return nil
	}
}

func (d *DashboardState) scrollWorkspaces(delta int) {
	if geometry := d.workspaceScrollGeometry; geometry != nil {
		rows, visible := geometry.First, geometry.Second
		d.workspaceScroll = min(max(d.workspaceScroll+delta, 0), max(rows-visible, 0))
	}
}

func (d *DashboardState) selectAdjacentWorkspace(delta int) DashboardAction {
	ids := d.workspaceIDs()
	active, ok := d.ActiveWorkspaceID()
	if !ok {
		return DashboardActionNone{}
	}
	index := slices.Index(ids, active)
	if index < 0 {
		return DashboardActionNone{}
	}
	next := index + delta
	if next < 0 || next >= len(ids) {
		return DashboardActionNone{}
	}
	return DashboardActionSelectWorkspace{WorkspaceID: ids[next]}
}

// SelectWorkspaceIndex selects the workspace in slot index, counting from
// zero, or does nothing when there is no tab there. This is the
// numbered-key sibling of [DashboardState.selectAdjacentWorkspace].
func (d *DashboardState) SelectWorkspaceIndex(index int) DashboardAction {
	ids := d.workspaceIDs()
	if index < 0 || index >= len(ids) {
		return DashboardActionNone{}
	}
	return DashboardActionSelectWorkspace{WorkspaceID: ids[index]}
}

// beginWorkspaceCommand opens the manager and requests its first snapshot
// off the UI loop.
func (d *DashboardState) beginWorkspaceCommand(close bool) DashboardAction {
	active := *d.activeWorkspaceID.Get()
	if active == nil {
		d.SetNotice(l10n.T("No active workspace"))
		return DashboardActionNone{}
	}
	workspaceID := *active
	action := d.BeginWorkspaceManager()
	if manager := workspaceManagerRef(d.mode); manager != nil {
		manager.pendingCommand = &pendingWorkspaceCommand{workspaceID: workspaceID, close: close}
	}
	return action
}

// BeginWorkspaceManager opens the workspace manager and asks for its first
// snapshot.
func (d *DashboardState) BeginWorkspaceManager() DashboardAction {
	// A mutation still in flight owns this manager: reopening while it runs
	// shows that same manager so its result and refresh still land, instead
	// of starting a new generation whose earlier list load can race the
	// commit.
	if manager := d.workspaceManagerForResults(); manager != nil && manager.busy != nil && *manager.busy != WorkspaceMutationLoad {
		d.mode = ModeWorkspaceManager{manager}
		return DashboardActionNone{}
	}
	d.workspaceManagementGeneration++
	generation := d.workspaceManagementGeneration
	manager := workspaceManagerLoading(generation, workspacesCloneString(*d.activeWorkspaceID.Get()))
	d.workspaceManager = &manager
	d.mode = ModeWorkspaceManager{&manager}
	return DashboardActionLoadWorkspaceManagement{Generation: generation}
}

// WorkspaceMutationResult is the daemon-confirmed effect of a workspace
// manager mutation, applied to the local snapshot before a refresh arrives.
type WorkspaceMutationResult struct {
	Kind WorkspaceMutation
	// Created is the workspace returned by Create.
	Created *core.WorkspaceRecord
	// WorkspaceID names the workspace a Create, Rename, Close or Discard
	// operation affected.
	WorkspaceID string
	// Name is the confirmed new name of a renamed workspace.
	Name string
	// DraftID is the discarded draft for Discard; nil with DiscardAll means
	// every draft in the workspace.
	DraftID *string
}

// FinishWorkspaceMutation applies a confirmed mutation to the manager's local
// snapshot and unlocks it before the read-only refresh finishes.
func (d *DashboardState) FinishWorkspaceMutation(generation uint64, result WorkspaceMutationResult) WorkspaceManagementOutcome {
	if !d.WorkspaceManagementIsCurrent(generation) {
		return workspaceManagementOutcomeIgnored()
	}
	manager := d.workspaceManagerForResults()
	if manager == nil {
		return workspaceManagementOutcomeIgnored()
	}
	entries := make([]WorkspaceManagementEntry, len(manager.entries))
	for index := range manager.entries {
		entries[index] = manager.entries[index].Clone()
	}
	switch result.Kind {
	case WorkspaceMutationCreate:
		if result.Created != nil {
			index := slices.IndexFunc(entries, func(entry WorkspaceManagementEntry) bool {
				return entry.Workspace.ID == result.Created.ID
			})
			if index >= 0 {
				entries[index].Workspace = *result.Created
			} else {
				entries = append(entries, WorkspaceManagementEntry{Workspace: *result.Created})
			}
		}
	case WorkspaceMutationRename:
		index := slices.IndexFunc(entries, func(entry WorkspaceManagementEntry) bool {
			return entry.Workspace.ID == result.WorkspaceID
		})
		if index >= 0 {
			entries[index].Workspace.Name = result.Name
		}
	case WorkspaceMutationClose:
		entries = slices.DeleteFunc(entries, func(entry WorkspaceManagementEntry) bool {
			return entry.Workspace.ID == result.WorkspaceID
		})
	case WorkspaceMutationDiscard, WorkspaceMutationDiscardAll:
		index := slices.IndexFunc(entries, func(entry WorkspaceManagementEntry) bool {
			return entry.Workspace.ID == result.WorkspaceID
		})
		if index >= 0 {
			if result.Kind == WorkspaceMutationDiscardAll {
				entries[index].Drafts = nil
			} else if result.DraftID != nil {
				entries[index].Drafts = slices.DeleteFunc(entries[index].Drafts, func(draft WorkspaceDraftEntry) bool {
					return draft.ID == *result.DraftID
				})
			}
		}
	case WorkspaceMutationLoad, WorkspaceMutationRecover:
		// Load installs a snapshot; recovery refreshes after its composer save.
	}
	return d.FinishWorkspaceManagement(generation, entries, nil, false)
}

// WorkspaceManagementRevision identifies the snapshot a background refresh
// follows.
func (d *DashboardState) WorkspaceManagementRevision() uint64 {
	return d.workspaceManagementRevision
}

// WorkspaceManagementAcceptsRefresh refuses a refresh superseded by later
// work or while another mutation owns the manager.
func (d *DashboardState) WorkspaceManagementAcceptsRefresh(generation, revision uint64) bool {
	manager := d.workspaceManagerForResults()
	if manager == nil {
		return false
	}
	return d.WorkspaceManagementIsCurrent(generation) &&
		d.workspaceManagementRevision == revision && manager.busy == nil
}

// WorkspaceManagementIsCurrent reports whether a background workspace query
// or mutation still belongs to the current manager, visible or displaced by a
// modal. This has the same generation guard as
// [DashboardState.FinishWorkspaceManagement].
func (d *DashboardState) WorkspaceManagementIsCurrent(generation uint64) bool {
	if generation != d.workspaceManagementGeneration {
		return false
	}
	manager := d.workspaceManagerForResults()
	return manager != nil && manager.generation == generation
}

// FinishWorkspaceManagement installs a manager snapshot, ignoring replies
// from an older modal or mutation. Rust's `Result<Vec<_>, String>` is
// entries and err: a non-nil err is the failure, whose text the responsive
// modal shows. A detailsPending answer carries the workspace list ahead of
// the details query: the list shows at once, while loading stays on so
// mutations (and the shortcut's pending command) wait for the complete
// answer — closing from a list that has not seen its drafts could otherwise
// skip the confirmation that names them.
func (d *DashboardState) FinishWorkspaceManagement(generation uint64, entries []WorkspaceManagementEntry, err error, detailsPending bool) WorkspaceManagementOutcome {
	if !d.WorkspaceManagementIsCurrent(generation) {
		return workspaceManagementOutcomeIgnored()
	}
	d.workspaceManagementRevision++
	activeWorkspaceID := workspacesCloneString(*d.activeWorkspaceID.Get())
	_, foreground := d.mode.(ModeWorkspaceManager)
	manager := d.workspaceManagerForResults()
	if manager == nil {
		return workspaceManagementOutcomeIgnored()
	}
	// position is the index of the entry for workspaceID, if listed.
	position := func(workspaceID *string) (int, bool) {
		if workspaceID == nil {
			return 0, false
		}
		index := slices.IndexFunc(manager.entries, func(entry WorkspaceManagementEntry) bool {
			return entry.Workspace.ID == *workspaceID
		})
		return index, index >= 0
	}
	clampedSelection := func() int {
		return min(manager.selected, max(len(manager.entries)-1, 0))
	}
	if err != nil {
		// A details answer that failed after the list arrived keeps the list
		// read-only: its drafts are unknown, so no mutation may run on it.
		// Reopening the manager retries the load.
		detailsUnknown := manager.busy != nil && *manager.busy == WorkspaceMutationLoad && len(manager.entries) > 0
		manager.setError(client.FailureText(err))
		if detailsUnknown {
			busy := WorkspaceMutationLoad
			manager.busy = &busy
		}
		return WorkspaceManagementOutcome{Foreground: foreground, Action: DashboardActionNone{}}
	}
	closeWithoutConfirmation := false
	sortWorkspaceEntries(entries)
	if detailsPending {
		var previousSelectedID *string
		if entry := manager.selectedEntry(); entry != nil {
			id := entry.Workspace.ID
			previousSelectedID = &id
		}
		manager.entries = entries
		// The first answer has no previous selection: offer the active
		// workspace, as the complete answer does.
		wanted := previousSelectedID
		if wanted == nil {
			wanted = activeWorkspaceID
		}
		if index, ok := position(wanted); ok {
			manager.selected = index
		} else {
			manager.selected = clampedSelection()
		}
		manager.syncForm()
		return WorkspaceManagementOutcome{Foreground: foreground, Action: DashboardActionNone{}}
	}
	previousBusy := manager.busy
	// A rename or close started from its shortcut ends where the shortcut
	// was pressed, as leaving it with Esc does (B-11). Read before the new
	// entries can reset the view.
	returnToDashboard := manager.leavesToDashboard() && previousBusy != nil &&
		(*previousBusy == WorkspaceMutationRename || *previousBusy == WorkspaceMutationClose)
	var workspaceID *string
	if id, ok := manager.viewWorkspaceID(); ok {
		workspaceID = &id
	} else if entry := manager.selectedEntry(); entry != nil {
		id := entry.Workspace.ID
		workspaceID = &id
	} else {
		workspaceID = activeWorkspaceID
	}
	previousEntries := manager.entries
	manager.entries = entries
	selected, ok := position(workspaceID)
	if !ok {
		selected = clampedSelection()
	}
	var previousDraftID *string
	if manager.selected >= 0 && manager.selected < len(previousEntries) {
		drafts := previousEntries[manager.selected].Drafts
		if manager.selectedDraft >= 0 && manager.selectedDraft < len(drafts) {
			id := drafts[manager.selectedDraft].ID
			previousDraftID = &id
		}
	}
	manager.selected = selected
	draftIndex := -1
	if previousDraftID != nil {
		if entry := manager.selectedEntry(); entry != nil {
			draftIndex = slices.IndexFunc(entry.Drafts, func(draft WorkspaceDraftEntry) bool {
				return draft.ID == *previousDraftID
			})
		}
	}
	if draftIndex < 0 {
		count := 0
		if entry := manager.selectedEntry(); entry != nil {
			count = len(entry.Drafts)
		}
		draftIndex = min(manager.selectedDraft, max(count-1, 0))
	}
	manager.selectedDraft = draftIndex
	if id, ok := manager.viewWorkspaceID(); ok {
		if _, listed := position(&id); !listed {
			manager.view = WorkspaceManagerViewList{}
		}
	}
	if previousBusy != nil && (*previousBusy == WorkspaceMutationCreate ||
		*previousBusy == WorkspaceMutationRename ||
		*previousBusy == WorkspaceMutationClose) {
		manager.view = WorkspaceManagerViewList{}
	}
	manager.loading = false
	manager.busy = nil
	manager.error = nil
	if _, list := manager.view.(WorkspaceManagerViewList); list {
		if entry := manager.selectedEntry(); entry != nil {
			manager.name = chat.TextInputFromValue(entry.Workspace.Name).WithMaxChars(64)
		} else {
			manager.name = chat.NewTextInput().WithMaxChars(64)
		}
	}
	if pending := manager.pendingCommand; pending != nil {
		manager.pendingCommand = nil
		if index, ok := position(&pending.workspaceID); ok {
			manager.selectIndex(index)
			closeWithoutConfirmation = pending.close && !closeNeedsConfirmation(&manager.entries[index])
			manager.openSelectedCommand(pending.close)
			manager.openedByShortcut = true
		} else {
			manager.setError(l10n.T("The workspace no longer exists."))
		}
	}
	manager.syncForm()
	var action DashboardAction = DashboardActionNone{}
	if closeWithoutConfirmation {
		action = d.workspaceManagerMutation(WorkspaceMutationClose)
	}
	if returnToDashboard {
		d.inMode(isMode[ModeWorkspaceManager], d.CancelModal)
	}
	return WorkspaceManagementOutcome{Foreground: foreground, Action: action}
}

// WorkspaceDraftNotice shows message in the manager that asked for the
// draft operation, or on the dashboard's notice bar once it has closed.
func (d *DashboardState) WorkspaceDraftNotice(generation uint64, message string, names ...chat.SessionName) {
	if manager := d.workspaceManagerForResults(); manager != nil && manager.generation == generation {
		manager.success = &message
	} else {
		d.SetNotice(message, names...)
	}
}

func (d *DashboardState) handleWorkspaceManagerEvent(event tea.Msg) DashboardAction {
	manager := workspaceManagerRef(d.mode)
	if manager == nil {
		return DashboardActionNone{}
	}
	result := manager.form.HandleAt(event, d.now())
	d.lastEventConsumed = result.Consumed
	switch interaction := result.Action.(type) {
	case chat.InteractionCancel[WorkspaceControl]:
		if manager.busy != nil && *manager.busy == WorkspaceMutationRecover {
			d.CancelModal()
			break
		}
		locked := manager.busy != nil && *manager.busy != WorkspaceMutationLoad
		if !locked {
			if _, list := manager.view.(WorkspaceManagerViewList); list || manager.leavesToDashboard() {
				d.CancelModal()
			} else {
				manager.resetToList()
			}
		}
	case chat.InteractionEdit[WorkspaceControl]:
		if interaction.ID == WorkspaceControlName &&
			chat.TextFieldApply(&manager.name, interaction.Edit) == chat.EditOutcomeChanged {
			manager.error = nil
			manager.success = nil
		}
	case chat.InteractionSelect[WorkspaceControl]:
		switch interaction.ID {
		case WorkspaceControlList:
			previous := manager.selected
			manager.selectIndex(interaction.Index)
			if manager.selected != previous {
				// An error from the details load belongs to the list, not the
				// selection; it stays until a reload retries it.
				if manager.busy == nil || *manager.busy != WorkspaceMutationLoad {
					manager.error = nil
				}
				manager.success = nil
			}
		case WorkspaceControlDraftList:
			if manager.selectedDraft != interaction.Index {
				manager.selectedDraft = interaction.Index
			}
		default:
		}
	case chat.InteractionActivate[WorkspaceControl]:
		switch control := interaction.ID; {
		case control == WorkspaceControlList || control == WorkspaceControlOpen:
			// Opening needs no details: it is allowed while the details load
			// runs or failed, not during a mutation.
			if manager.busy == nil || *manager.busy == WorkspaceMutationLoad {
				if entry := manager.selectedEntry(); entry != nil {
					workspaceID := entry.Workspace.ID
					d.CancelModal()
					return DashboardActionSelectWorkspace{WorkspaceID: workspaceID}
				}
			}
		case control == WorkspaceControlNew && manager.canMutate():
			manager.view = WorkspaceManagerViewCreate{}
			manager.name = chat.NewTextInput().WithMaxChars(64)
			manager.error = nil
			manager.success = nil
			manager.form.Focus(WorkspaceControlName)
		case control == WorkspaceControlRename && manager.canMutate():
			manager.openSelectedCommand(false)
		case control == WorkspaceControlConfirmClose:
			return d.workspaceManagerMutation(WorkspaceMutationClose)
		case control == WorkspaceControlDelete && manager.canMutate():
			selected := manager.selectedEntry()
			immediate := selected != nil && !closeNeedsConfirmation(selected)
			manager.openSelectedCommand(true)
			if immediate {
				return d.workspaceManagerMutation(WorkspaceMutationClose)
			}
		case control == WorkspaceControlDrafts && manager.canMutate():
			if entry := manager.selectedEntry(); entry != nil {
				manager.view = WorkspaceManagerViewDrafts{WorkspaceID: entry.Workspace.ID}
				manager.selectedDraft = 0
				manager.error = nil
				manager.success = nil
				manager.form.Focus(WorkspaceControlDraftList)
			}
		case control == WorkspaceControlBack:
			if _, list := manager.view.(WorkspaceManagerViewList); list || manager.leavesToDashboard() {
				d.CancelModal()
			} else {
				manager.resetToList()
			}
		case control == WorkspaceControlName:
			next := WorkspaceControlCancel
			switch manager.view.(type) {
			case WorkspaceManagerViewCreate:
				next = WorkspaceControlCreate
			case WorkspaceManagerViewRename:
				next = WorkspaceControlSave
			default:
			}
			manager.form.Focus(next)
		case control == WorkspaceControlCreate:
			return d.workspaceManagerMutation(WorkspaceMutationCreate)
		case control == WorkspaceControlSave:
			return d.workspaceManagerMutation(WorkspaceMutationRename)
		case control == WorkspaceControlDraftList || control == WorkspaceControlRecover:
			return d.workspaceManagerMutation(WorkspaceMutationRecover)
		case control == WorkspaceControlDiscard:
			return d.workspaceManagerMutation(WorkspaceMutationDiscard)
		case control == WorkspaceControlDiscardAll:
			return d.workspaceManagerMutation(WorkspaceMutationDiscardAll)
		case control == WorkspaceControlCancel:
			if _, closing := manager.view.(WorkspaceManagerViewClose); !manager.leavesToDashboard() && closing {
				manager.resetToList()
			} else {
				d.CancelModal()
			}
		}
	}
	return DashboardActionNone{}
}

func (d *DashboardState) workspaceManagerMutation(mutation WorkspaceMutation) DashboardAction {
	manager, open := openMode[ModeWorkspaceManager](d.mode)
	if !open || !manager.canMutate() {
		return DashboardActionNone{}
	}
	generation := manager.generation
	var action DashboardAction
	switch mutation {
	case WorkspaceMutationCreate:
		name := strings.TrimSpace(manager.name.Value())
		if name == "" {
			manager.setError(l10n.T("Workspace name cannot be empty."))
			return DashboardActionNone{}
		}
		action = DashboardActionCreateWorkspace{Generation: generation, Name: name}
	case WorkspaceMutationRename:
		view, ok := manager.view.(WorkspaceManagerViewRename)
		if !ok {
			return DashboardActionNone{}
		}
		name := strings.TrimSpace(manager.name.Value())
		if name == "" {
			manager.setError(l10n.T("Workspace name cannot be empty."))
			return DashboardActionNone{}
		}
		action = DashboardActionRenameWorkspace{Generation: generation, WorkspaceID: view.WorkspaceID, Name: name}
	case WorkspaceMutationClose:
		view, ok := manager.view.(WorkspaceManagerViewClose)
		if !ok {
			return DashboardActionNone{}
		}
		action = DashboardActionCloseWorkspace{Generation: generation, WorkspaceID: view.WorkspaceID}
	case WorkspaceMutationRecover:
		entry := manager.viewedEntry()
		if entry == nil || manager.selectedDraft < 0 || manager.selectedDraft >= len(entry.Drafts) {
			manager.setError(l10n.T("This workspace has no detached drafts."))
			return DashboardActionNone{}
		}
		draft := entry.Drafts[manager.selectedDraft]
		if draft.SessionID == nil {
			manager.setError(l10n.T("This draft has no associated session."))
			return DashboardActionNone{}
		}
		action = DashboardActionRecoverWorkspaceDraft{Generation: generation, DraftID: draft.ID, SessionID: draft.SessionID}
	case WorkspaceMutationDiscard, WorkspaceMutationDiscardAll:
		entry := manager.viewedEntry()
		if entry == nil {
			return DashboardActionNone{}
		}
		var draftID *string
		if mutation == WorkspaceMutationDiscard {
			if manager.selectedDraft < 0 || manager.selectedDraft >= len(entry.Drafts) {
				return DashboardActionNone{}
			}
			id := entry.Drafts[manager.selectedDraft].ID
			draftID = &id
		}
		action = DashboardActionDiscardWorkspaceDrafts{Generation: generation, WorkspaceID: entry.Workspace.ID, DraftID: draftID}
	default:
		return DashboardActionNone{}
	}
	d.workspaceManagementRevision++
	busy := mutation
	manager.busy = &busy
	manager.error = nil
	manager.success = nil
	return action
}

// closeNeedsConfirmation reports whether deleting this workspace discards
// something the user cannot get back. SessionCount is the daemon's own count
// of the active sessions it refuses to delete under; detached drafts are
// discarded by a delete.
func closeNeedsConfirmation(entry *WorkspaceManagementEntry) bool {
	return entry.Workspace.SessionCount > 0 || len(entry.Drafts) > 0
}

// WorkspaceManagementOutcome is what a workspace-management result asks of
// the caller.
type WorkspaceManagementOutcome struct {
	// Foreground says whether the result belongs to the visible manager.
	Foreground bool
	// Action is follow-up work the result started, such as deleting an
	// empty workspace the user asked to delete before the manager had
	// loaded.
	Action DashboardAction
}

func workspaceManagementOutcomeIgnored() WorkspaceManagementOutcome {
	return WorkspaceManagementOutcome{Foreground: false, Action: DashboardActionNone{}}
}

// workspaceTabClick handles clicks on the workspace pane before row and
// pane hitboxes. It returns nil when the click is not the pane's.
func workspaceTabClick(dashboard *DashboardState, column, row int) DashboardAction {
	at := uv.Pos(column, row)
	if area := dashboard.workspaceDropdownArea; area != nil && at.In(*area) {
		dashboard.beginWorkspaceDropdown()
		dashboard.recordEventHandled()
		return DashboardActionNone{}
	}
	if area := dashboard.subagentWorkspaceCloseArea; area != nil && at.In(*area) {
		return DashboardActionExitSubagentWorkspace{}
	}
	var workspaceID *string
	for _, tab := range dashboard.workspaceTabAreas {
		if at.In(tab.Second) {
			id := tab.First
			workspaceID = &id
			break
		}
	}
	if area := dashboard.workspacePaneArea; area != nil && at.In(*area) && dashboard.focus != FocusWorkspaces {
		dashboard.focus = FocusWorkspaces
		dashboard.setSessionActionFocus(nil)
	}
	if workspaceID == nil {
		return nil
	}
	if dashboard.focus != FocusWorkspaces {
		dashboard.focus = FocusWorkspaces
	}
	if dashboard.workspaceControlFocus != WorkspaceControlFocusTabs {
		dashboard.workspaceControlFocus = WorkspaceControlFocusTabs
	}
	if active, ok := dashboard.ActiveWorkspaceID(); ok && active == *workspaceID {
		return nil
	}
	return DashboardActionSelectWorkspace{WorkspaceID: *workspaceID}
}

const workspacesTitle l10n.Text = "Workspaces"

// borderCornerCells is the two rounded corners a bordered title row cannot
// draw into.
const borderCornerCells = 2

const (
	workspaceMaxRows   = 7
	workspaceMenuWidth = 3
)

// WorkspaceTabs is the measured layout of the workspace tab rows.
type WorkspaceTabs struct {
	ids    []string
	labels []string
	// badges holds each workspace's attention badge; nil when it has none.
	badges []*chat.Span
	cells  []workspaceTabCell
	rows   int
}

// workspaceTabCell is one Rust `(workspace index, content row, column, cell
// width)` tuple.
type workspaceTabCell struct {
	index int
	row   int
	x     int
	width int
}

func newWorkspaceTabs(dashboard *DashboardState, width int) WorkspaceTabs {
	ids := dashboard.workspaceIDs()
	labels := make([]string, len(ids))
	badges := make([]*chat.Span, len(ids))
	for index, id := range ids {
		labels[index] = dashboard.workspaceDisplayName(id)
		badges[index] = attentionBadge(dashboard.workspaceAttentionSummary(id))
	}
	var cells []workspaceTabCell
	row, x := 0, 0
	if width > 0 {
		for index, label := range labels {
			desired := chat.RawLine(" " + label + " ").Width()
			if badge := badges[index]; badge != nil {
				desired += badge.Width()
			}
			cellWidth := min(desired, width)
			if x > 0 && cellWidth > max(width-x, 0) {
				row++
				x = 0
			}
			cells = append(cells, workspaceTabCell{index: index, row: row, x: x, width: cellWidth})
			x += cellWidth
		}
	}
	rows := row + 1
	if len(cells) == 0 {
		rows = 1
	}
	return WorkspaceTabs{ids: ids, labels: labels, badges: badges, cells: cells, rows: rows}
}

func workspaceTabsFitting(dashboard *DashboardState, width int, visible int) WorkspaceTabs {
	tabs := newWorkspaceTabs(dashboard, width)
	if tabs.rows > visible {
		return newWorkspaceTabs(dashboard, max(width-1, 0))
	}
	return tabs
}

func workspacePaneHeight(dashboard *DashboardState, width int) int {
	if _, child := dashboard.SubagentParentID(); dashboard.PaneSize(SupportPaneSessions) == core.PaneSizeMinimized || child {
		return 3
	}
	tabs := workspaceTabsFitting(dashboard, max(width-(2+workspaceMenuWidth), 0), workspaceMaxRows)
	return min(tabs.rows, workspaceMaxRows) + 2
}

// renderWorkspaceTabs draws the workspace rows using the same cell layout
// used to measure them.
func renderWorkspaceTabs(frame *chat.Frame, area uv.Rectangle, dashboard *DashboardState) {
	dashboard.clearWorkspaceTabAreas()
	if area.Dy() <= 0 || area.Dx() <= 0 {
		dashboard.workspacePaneArea = nil
		dashboard.workspaceScrollbar.Clear()
		return
	}
	paneArea := area
	dashboard.workspacePaneArea = &paneArea
	focused := dashboard.Focus() == FocusWorkspaces
	title := chat.LineFrom(chat.StyledSpan(" "+workspacesTitle.T()+" ", chat.Title(focused)))
	// The product mark and name sit beside the build number on the right;
	// the version keeps its muted, non-bold stamp style.
	stamp := chat.LineFrom(
		chat.StyledSpan(" "+chat.ThemeGlyphs().Spark+" MJOLNIR", chat.Title(true)),
		chat.StyledSpan(" "+dashboard.versionLabel+" ", chat.Muted().Remove(chat.ModifierBold)),
	).RightAligned()
	stampWidth := stamp.Width()
	titleWidth := title.Width()
	block := chat.Panel(focused).WithTitle(title)
	// The pane sits at the top of every dashboard, so its border is where
	// the product name and build number cost nothing and are always in
	// view. A sidebar too narrow to hold both drops them as a whole rather
	// than overlap the pane's own title.
	if area.Dx() >= titleWidth+stampWidth+borderCornerCells {
		block = block.WithTitle(stamp)
	}
	// The top border names this client's build; the bottom one names the
	// daemon it is using, which can be the other build or another release.
	// The longest form that fits is drawn, so a narrow sidebar still says
	// whether the daemon is the Rust or the Go build.
	for _, text := range dashboard.daemonStamps {
		daemon := chat.LineFrom(chat.StyledSpan(" "+text+" ", chat.Muted().Remove(chat.ModifierBold)))
		if area.Dx() >= daemon.Width()+borderCornerCells {
			block = block.WithTitleBottom(daemon.RightAligned())
			break
		}
	}
	inner := block.Inner(area)
	frame.RenderWidget(block, area)
	if inner.Dx() <= 0 || inner.Dy() <= 0 {
		dashboard.workspaceScrollbar.Clear()
		return
	}
	if _, child := dashboard.SubagentParentID(); child {
		dashboard.workspaceScrollbar.Clear()
		chain := dashboard.subagentWorkspaceChain()
		segments := make([]string, 0, len(chain))
		// deepestTitle is the deepest parent's title without the reviewers
		// prefix, which a sidebar too narrow for the prefix shows instead.
		var deepestTitle chat.SessionName
		for _, workspace := range chain {
			name := chat.SessionName{Title: workspace.ParentID}
			if session := dashboard.state.Get().Sessions.GetShared(workspace.ParentID); session != nil {
				name = dashboard.sessionName(session)
			}
			name.Title = strings.Join(strings.Fields(name.Title), " ")
			deepestTitle = name
			title := name.String()
			if workspace.Kind == core.SubagentKindReviewer {
				title = l10n.F("Reviewers · %s", title)
			}
			segments = append(segments, title)
		}
		closeWidth := min(3, inner.Dx())
		closeArea := uv.Rect(max(inner.Max.X-closeWidth, 0), inner.Min.Y, closeWidth, 1)
		dashboard.subagentWorkspaceCloseArea = &closeArea
		labelArea := uv.Rect(inner.Min.X, inner.Min.Y, max(inner.Dx()-closeWidth, 0), 1)
		frame.RenderWidget(
			chat.NewParagraph(chat.RawText(workspaceBreadcrumb(
				segments,
				deepestTitle,
				labelArea.Dx(),
			))).WithStyle(chat.Selection(true)),
			labelArea,
		)
		closeLabel := "X"
		if closeWidth == 3 {
			closeLabel = "[X]"
		}
		frame.RenderWidget(chat.NewParagraph(chat.RawText(closeLabel)).WithStyle(chat.ActionableChip()), closeArea)
		return
	}
	menuWidth := min(3, inner.Dx())
	menuArea := uv.Rect(max(inner.Max.X-menuWidth, 0), inner.Min.Y, menuWidth, 1)
	if menuWidth == 3 {
		dashboard.workspaceHamburgerArea = &menuArea
		renderWorkspaceMenu(frame, menuArea, dashboard)
	}
	tabsWidth := max(inner.Dx()-menuWidth, 0)
	active, hasActive := dashboard.ActiveWorkspaceID()
	if dashboard.PaneSize(SupportPaneSessions) == core.PaneSizeMinimized {
		ids := dashboard.workspaceIDs()
		index := -1
		if hasActive {
			index = slices.Index(ids, active)
		}
		if index < 0 && len(ids) > 0 {
			index = 0
		}
		if index >= 0 {
			id := ids[index]
			tabsArea := uv.Rect(inner.Min.X, inner.Min.Y, tabsWidth, 1)
			dashboard.workspaceDropdownArea = &tabsArea
			labelWidth := max(tabsWidth-2, 0)
			line := workspaceTabLine(
				dashboard.workspaceDisplayName(id),
				attentionBadge(dashboard.workspaceAttentionSummary(id)),
				labelWidth,
				chat.ActiveControl(),
			)
			line.Spans = append(line.Spans, chat.StyledSpan(chat.ThemeGlyphs().Dropdown+" ", chat.Actionable()))
			frame.RenderWidget(chat.NewParagraph(chat.TextFrom(line)), tabsArea)
		}
		dashboard.workspaceScrollbar.Clear()
		return
	}
	visible := inner.Dy()
	tabs := workspaceTabsFitting(dashboard, tabsWidth, visible)
	selected := 0
	if hasActive {
		if index := slices.Index(tabs.ids, active); index >= 0 {
			selected = index
		}
	}
	selectedRow := 0
	for _, cell := range tabs.cells {
		if cell.index == selected {
			selectedRow = cell.row
			break
		}
	}
	var selectionLayout *workspaceScrollSelection
	if selected < len(tabs.ids) {
		selectionLayout = &workspaceScrollSelection{
			workspaceID: tabs.ids[selected],
			row:         selectedRow,
			tabsWidth:   tabsWidth,
			height:      inner.Dy(),
		}
	}
	first := min(dashboard.workspaceScroll, max(tabs.rows-visible, 0))
	// Scrolling may intentionally hide the active workspace. Reveal it only
	// when selection or layout changes, not on every redraw after the wheel.
	previous := dashboard.workspaceScrollSelected
	if (previous == nil) != (selectionLayout == nil) || (previous != nil && *previous != *selectionLayout) {
		if selectedRow < first {
			first = selectedRow
		}
		if selectedRow >= first+visible {
			first = selectedRow + 1 - visible
		}
	}
	dashboard.workspaceScrollSelected = selectionLayout
	dashboard.workspaceScroll = first
	dashboard.workspaceScrollGeometry = &wiretypes.DaemonPair[int, int]{First: tabs.rows, Second: visible}
	for _, cell := range tabs.cells {
		if cell.row < first || cell.row >= first+visible {
			continue
		}
		tabArea := uv.Rect(inner.Min.X+cell.x, inner.Min.Y+(cell.row-first), cell.width, 1)
		dashboard.registerWorkspaceTabArea(tabs.ids[cell.index], tabArea)
		style := chat.Actionable()
		if cell.index == selected {
			style = chat.ActiveControl()
		}
		line := workspaceTabLine(tabs.labels[cell.index], tabs.badges[cell.index], cell.width, style)
		frame.RenderWidget(chat.NewParagraph(chat.TextFrom(line)), tabArea)
	}
	var geometry chat.ScrollbarGeometry
	hasGeometry := false
	if tabs.rows > visible {
		geometry, hasGeometry = chat.NewScrollbarGeometry(
			uv.Rect(inner.Min.X+max(tabsWidth-1, 0), inner.Min.Y, 1, inner.Dy()),
			tabs.rows,
			first,
			visible,
		)
	}
	dashboard.workspaceScrollbar.SetGeometry(geometry, hasGeometry)
	if hasGeometry {
		chat.RenderScrollbar(frame, geometry)
	}
}

// workspaceTabLine is one tab: the name, then the attention badge when there
// is one and the tab has room for the name (or at least three cells of a
// longer name). The badge keeps its own colour on an unselected tab; a
// selected tab is already the highlight colour, and the counts stay legible
// in it.
func workspaceTabLine(name string, badge *chat.Span, width int, style chat.Style) chat.Line {
	minimumNameWidth := min(chat.RawLine(name).Width(), 3) + 2
	if badge == nil || width < badge.Width()+minimumNameWidth {
		return chat.StyledLine(workspaceLabel(name, width), style)
	}
	nameWidth := max(width-badge.Width(), 0)
	content := truncateToCells(name, max(nameWidth-2, 0), TruncatePlain)
	pad := strings.Repeat(" ", max(nameWidth-(chat.RawLine(content).Width()+2), 0))
	background := style.Bg
	if !background.IsSet() {
		// Rust's `Color::default()`.
		background = chat.ColorReset
	}
	return chat.LineFrom(
		chat.StyledSpan(" "+content, style),
		chat.StyledSpan(badge.Content, badge.Style.Background(background)),
		chat.StyledSpan(pad+" ", style),
	)
}

// workspaceBreadcrumb is the path of parents down to the deepest, elided from
// the top to fit width; deepestTitle is the deepest segment as it reads when
// even it alone does not fit.
func workspaceBreadcrumb(segments []string, deepestTitle chat.SessionName, width int) string {
	const separator = " › "
	const elided = "… › "
	if len(segments) == 0 {
		return ""
	}
	deepest := segments[len(segments)-1]
	padding := ""
	if width >= 3 {
		padding = " "
	}
	available := width - 2*len(padding)
	for index := range segments {
		prefix := ""
		if index > 0 {
			prefix = elided
		}
		path := prefix + strings.Join(segments[index:], separator)
		if chat.RawLine(path).Width() <= available {
			return padding + path + padding
		}
	}
	title := deepest
	if chat.RawLine(deepest).Width() > available {
		title = deepestTitle.Fit(available, TruncatePlain)
	}
	return padding + title + padding
}

func workspaceLabel(name string, width int) string {
	if width <= 2 {
		return strings.Repeat(" ", max(width, 0))
	}
	content := truncateToCells(name, width-2, TruncatePlain)
	return " " + content + " "
}

// renderWorkspaceManager is the standard Dialog modal renderer used by the
// parent combined renderer.
func renderWorkspaceManager(frame *chat.Frame, area uv.Rectangle, dialog *WorkspaceManager, surfaces *chat.FrameSurfaces) {
	popup := centeredModal(frame, surfaces, 72, min(area.Dy(), 24), area)
	var title string
	switch dialog.view.(type) {
	case WorkspaceManagerViewList:
		title = workspacesTitle.T()
	case WorkspaceManagerViewCreate:
		title = l10n.T("Workspaces · New")
	case WorkspaceManagerViewRename:
		title = l10n.T("Workspaces · Rename")
	case WorkspaceManagerViewClose:
		title = l10n.T("Workspaces · Delete")
	default:
		title = l10n.T("Workspaces · Drafts")
	}
	inner := chat.RectInner(popup, chat.Margin{Horizontal: 1, Vertical: 1})
	// The buttons need a row, and so does the page they act on.
	if inner.Dy() < 2 {
		dialog.form.ResetGeometry()
		return
	}
	busyIs := func(mutation WorkspaceMutation) bool {
		return dialog.busy != nil && *dialog.busy == mutation
	}
	var message string
	// A hint says what the keys do. Everything else is news.
	hint := false
	switch {
	case dialog.loading && len(dialog.entries) == 0:
		message = l10n.T("Loading workspaces") + chat.ThemeGlyphs().Ellipsis
	case dialog.loading:
		message = l10n.T("Loading details") + chat.ThemeGlyphs().Ellipsis
	case dialog.error != nil:
		if _, closeView := dialog.view.(WorkspaceManagerViewClose); closeView {
			message = l10n.T("PgUp/PgDn scroll the full details. Esc dismisses.")
		} else {
			message = *dialog.error
		}
	case dialog.success != nil:
		message = *dialog.success
	default:
		hint = dialog.busy == nil
		switch dialog.view.(type) {
		case WorkspaceManagerViewList:
			message = l10n.T("Enter opens the selected workspace · Tab moves between controls")
		// Esc from a page leaves it for the list, unless the page was opened
		// by its shortcut, which never showed the list (B-11).
		case WorkspaceManagerViewCreate:
			message = l10n.T("Enter creates the workspace · Esc returns to the list")
		case WorkspaceManagerViewRename:
			if dialog.leavesToDashboard() {
				message = l10n.T("Enter saves the new name · Esc cancels")
			} else {
				message = l10n.T("Enter saves the new name · Esc returns to the list")
			}
		case WorkspaceManagerViewClose:
			if busyIs(WorkspaceMutationClose) {
				message = l10n.T("Deleting workspace…")
			} else {
				message = l10n.T("Confirm deleting the workspace · Esc cancels")
			}
		default:
			if busyIs(WorkspaceMutationRecover) {
				message = l10n.T("Recovering draft · Esc closes this dialog")
			} else {
				message = l10n.T("Select a draft to recover or discard · Esc returns to the list")
			}
		}
	}
	messageColor := chat.ThemePalette().Muted
	if dialog.error != nil {
		messageColor = chat.ThemePalette().Error
	} else if dialog.success != nil {
		messageColor = chat.ThemePalette().Success
	}
	busy := ""
	if dialog.busy != nil {
		busy = dialog.busy.progress()
	}
	actions := dialog.actions()
	form := &dialog.form
	// The actions form a column beside the page body rather than a footer row,
	// so the body gives up exactly the width that column needs. Without rows
	// for every button they share the last row, which scrolls to the focused
	// one, and the progress takes the place of the message.
	least := max(len(actions), 3)
	stacked := inner.Dy() >= least+2
	columns := chat.ColumnSplit{Body: inner}
	if stacked {
		columns = form.SplitActions(inner, actions)
	} else {
		least = 1
		if busy != "" && dialog.error == nil && !dialog.loading {
			message = busy
		}
	}
	paragraph := chat.NewParagraph(chat.RawText(message)).
		WithWrap(chat.Wrap{Trim: false}).
		WithStyle(chat.Style{}.Foreground(messageColor))
	// content is the rows the page body has to show, and details the text of
	// the Delete page.
	content := 1
	var details chat.Paragraph
	switch view := dialog.view.(type) {
	case WorkspaceManagerViewList:
		content = len(dialog.entries)
	case WorkspaceManagerViewCreate, WorkspaceManagerViewRename:
	case WorkspaceManagerViewClose:
		discard := l10n.Count(view.DraftCount,
			"Discard %d saved draft and any unsent composer text.",
			"Discard %d saved drafts and any unsent composer text.",
			view.DraftCount)
		text := l10n.F(
			"Delete %s?\n\nSuspend or close open sessions first.\nResumable histories are preserved.\n%s",
			core.RustDebugString(view.WorkspaceName), discard,
		)
		if dialog.error != nil {
			// The message row says how to read it.
			text, hint = *dialog.error, true
		}
		details = chat.NewParagraph(chat.RawText(text)).WithWrap(chat.Wrap{Trim: false})
		content = details.LineCount(max(columns.Body.Dx(), 1))
	default:
		if entry := dialog.viewedEntry(); entry != nil {
			content = len(entry.Drafts)
		}
		content = max(content, draftPreviewBodyRows-draftPreviewRows) + draftPreviewRows
	}
	// A message takes the rows that the body leaves, and up to half of them
	// from a longer body. A hint takes none from the body.
	shared := inner.Dy() - 1
	messageRows := max(shared-max(content, least), 0)
	if !hint {
		messageRows = max(messageRows, min(shared-least, shared/2))
	}
	if stacked {
		messageRows = max(messageRows, 1)
	}
	messageHeight := paragraph.LineCount(inner.Dx())
	messageRows = min(messageRows, messageHeight)
	top := uv.Rect(inner.Min.X, inner.Min.Y, inner.Dx(), messageRows)
	body := uv.Rect(columns.Body.Min.X, top.Max.Y, columns.Body.Dx(), shared-messageRows)
	last := uv.Rect(inner.Min.X, inner.Max.Y-1, inner.Dx(), 1)

	form.BeginFrame()
	dismissEnabled := dialog.busy == nil || busyIs(WorkspaceMutationLoad) ||
		busyIs(WorkspaceMutationRecover)
	titleLine := dismissibleModalTitle(&form.Form, popup, title, chat.Title(true), dismissEnabled)
	modal := chat.Modal().WithTitle(titleLine)
	if _, closeView := dialog.view.(WorkspaceManagerViewClose); closeView {
		viewport := renderScrollingModal(frame, form, popup, modal, body, content, nil)
		renderViewportText(frame, viewport, details, 0, content)
		frame.RenderWidget(paragraph, top)
	} else {
		if hint {
			messageHeight = messageRows
		}
		viewport := renderScrollingModal(frame, form, popup, modal, top, messageHeight, nil)
		renderViewportText(frame, viewport, paragraph, 0, messageHeight)
	}
	switch dialog.view.(type) {
	case WorkspaceManagerViewList:
		renderManagerList(frame, body, dialog, form)
	case WorkspaceManagerViewCreate:
		renderManagerNameView(frame, body, dialog, form, l10n.T("New workspace name:"))
	case WorkspaceManagerViewRename:
		renderManagerNameView(frame, body, dialog, form, l10n.T("Workspace name:"))
	case WorkspaceManagerViewClose:
	default:
		renderManagerDrafts(frame, body, dialog, form)
	}
	if stacked {
		column := uv.Rect(columns.Actions.Min.X, body.Min.Y, columns.Actions.Dx(), body.Dy())
		form.RenderActionsStacked(frame, column, actions, chat.ColumnAlignRight)
		frame.RenderWidget(chat.NewParagraph(chat.RawText(busy)).WithStyle(chat.Style{}.Foreground(chat.ThemePalette().Muted)), last)
	} else {
		form.RenderActions(frame, last, actions)
	}
	var initial WorkspaceControl
	switch dialog.view.(type) {
	case WorkspaceManagerViewList:
		if len(dialog.entries) == 0 {
			initial = WorkspaceControlNew
		} else {
			initial = WorkspaceControlList
		}
	case WorkspaceManagerViewCreate, WorkspaceManagerViewRename:
		initial = WorkspaceControlName
	case WorkspaceManagerViewClose:
		initial = WorkspaceControlCancel
	default:
		initial = WorkspaceControlDraftList
	}
	form.EndFrame(initial)
}

func renderManagerList(frame *chat.Frame, body uv.Rectangle, dialog *WorkspaceManager, form *chat.Dialog[WorkspaceControl]) {
	items := make([]chat.Line, 0, len(dialog.entries))
	for _, entry := range dialog.entries {
		current := ""
		if dialog.activeWorkspaceID != nil && *dialog.activeWorkspaceID == entry.Workspace.ID {
			current = "  " + l10n.Tc("current workspace", "Current")
		}
		sessions := l10n.Count(entry.Workspace.SessionCount, "%d session", "%d sessions", entry.Workspace.SessionCount)
		drafts := ""
		if len(entry.Drafts) > 0 {
			drafts = "  " + l10n.Count(len(entry.Drafts), "%d draft", "%d drafts", len(entry.Drafts))
		}
		items = append(items, chat.RawLine(entry.Workspace.Name+current+"  "+sessions+drafts))
	}
	if len(items) == 0 {
		frame.RenderWidget(chat.NewParagraph(chat.RawText(l10n.T("No workspaces."))), body)
		form.Register(WorkspaceControlList, chat.ControlKindChoiceList{Len: 0, Selected: 0}, body, false)
	} else {
		chat.ChoiceListRender(frame, body, items, dialog.selected, dialog.workspaceIdentity(), &form.Form, WorkspaceControlList)
	}
}

func renderManagerNameView(frame *chat.Frame, body uv.Rectangle, dialog *WorkspaceManager, form *chat.Dialog[WorkspaceControl], label string) {
	field := uv.Rect(body.Min.X, body.Min.Y, body.Dx(), min(body.Dy(), 1))
	labelWidth := chat.RawLine(label).Width() + 1
	frame.RenderWidget(
		chat.NewParagraph(chat.TextFrom(chat.LineFrom(chat.StyledSpan(label, chat.Style{}.Bold())))),
		uv.Rect(field.Min.X, field.Min.Y, min(labelWidth, field.Dx()), field.Dy()),
	)
	chat.TextFieldRender(
		frame,
		uv.Rect(field.Min.X+labelWidth, field.Min.Y, max(field.Dx()-labelWidth, 0), field.Dy()),
		&dialog.name,
		&form.Form,
		WorkspaceControlName,
	)
}

// A drafts page of draftPreviewBodyRows rows or more shows the selected draft
// in its last draftPreviewRows.
const (
	draftPreviewRows     = 4
	draftPreviewBodyRows = 7
)

func renderManagerDrafts(frame *chat.Frame, body uv.Rectangle, dialog *WorkspaceManager, form *chat.Dialog[WorkspaceControl]) {
	var entries []WorkspaceDraftEntry
	if entry := dialog.viewedEntry(); entry != nil {
		entries = entry.Drafts
	}
	preview := 0
	if body.Dy() >= draftPreviewBodyRows {
		preview = draftPreviewRows
	}
	list := uv.Rect(body.Min.X, body.Min.Y, body.Dx(), body.Dy()-preview)
	room := max(list.Dx()-2, 0)
	drafts := make([]chat.Line, 0, len(entries))
	for i := range entries {
		draft := &entries[i]
		name := draft.sessionLabel()
		row := name.FitDisambiguated(room, TruncatePlain)
		if name.Suffix == "" {
			row = truncateToCells(fmt.Sprintf("%s · %s · %s", row, draft.compactTime(), draft.Preview), room, TruncatePlain)
		} else if left := room - cellWidth(row); left > 0 {
			row += truncateToCells(fmt.Sprintf(" · %s · %s", draft.compactTime(), draft.Preview), left, TruncatePlain)
		}
		drafts = append(drafts, chat.RawLine(row))
	}
	if len(drafts) == 0 {
		frame.RenderWidget(chat.NewParagraph(chat.RawText(l10n.T("No detached drafts."))), body)
		form.Register(WorkspaceControlDraftList, chat.ControlKindChoiceList{Len: 0, Selected: 0}, body, false)
	} else {
		chat.ChoiceListRender(frame, list, drafts, dialog.selectedDraft, dialog.draftIdentity(), &form.Form, WorkspaceControlDraftList)
	}
	if preview > 0 && dialog.selectedDraft >= 0 && dialog.selectedDraft < len(entries) {
		draft := &entries[dialog.selectedDraft]
		area := uv.Rect(body.Min.X, body.Min.Y+list.Dy(), body.Dx(), preview)
		source := draft.Source
		if draft.OwnerPID != nil {
			source = fmt.Sprintf("%s (PID %d)", draft.Source, *draft.OwnerPID)
		}
		label := draft.sessionLabel().FitDisambiguated(area.Dx(), TruncatePlain)
		frame.RenderWidget(
			chat.NewParagraph(chat.TextFrom(
				chat.RawLine(label+" · "+source),
				chat.RawLine(draft.Preview),
			)).WithWrap(chat.Wrap{Trim: true}),
			area,
		)
	}
}

func (m *WorkspaceManager) workspaceIdentity() chat.ListIdentity {
	return chat.ListKeysOf(m.entries, func(e WorkspaceManagementEntry) string { return e.Workspace.ID })
}

func (m *WorkspaceManager) draftIdentity() chat.ListIdentity {
	e := m.viewedEntry()
	if e == nil || len(e.Drafts) == 0 {
		return ""
	}
	return chat.ListKeys(e.Workspace.ID, string(chat.ListKeysOf(e.Drafts, func(d WorkspaceDraftEntry) string { return d.ID })))
}
