// Port of mj-tui/src/dialogs/container.rs.
//
// Container settings composed from reusable terminal controls.

package tui

import (
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"

	tea "charm.land/bubbletea/v2"
	uv "github.com/charmbracelet/ultraviolet"

	"github.com/BrokkAi/mjolnir/go/internal/chat"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// ContainerEditor edits one session's container size and attached
// directories.
type ContainerEditor struct {
	sessionID string
	// sessionName is what the header calls the session: its title, as the
	// row and the other session dialogs do, not its id.
	sessionName chat.SessionName
	cpus        chat.TextInput
	// limits is the host's CPUs and memory bytes; nil when unknown.
	limits *HostLimits
	// originalAllocation is the allocation the session had when the editor
	// opened; nil for none.
	originalAllocation core.SessionResourceAllocation
	memory             chat.TextInput
	// offersDirectories is whether the session's target attaches host
	// directories (core.OffersAttachedDirectories). A Nitro sandbox does not:
	// the editor then only lists and removes the saved ones.
	offersDirectories bool
	mounts            []core.AdditionalMount
	suggestions       []string
	forgotten         []string
	source            chat.PathInput
	destination       chat.PathInput
	access            core.MountAccess
	accessCombo       chat.ComboBoxState[ContainerEditFocus]
	form              chat.Dialog[ContainerEditFocus]
	mountIndex        int
	suggestionIndex   int
	error             *string
	// pathCheck is the path check the editor waits for, nil for none. The
	// form's pending submission follows it.
	pathCheck *containerPathCheck
	// saving is the id of the save whose answer the editor waits for, 0 for
	// none. Until it comes the editor can be scrolled and closed, not changed.
	saving uint64
	// pendingHistoryHost is the mount history host whose remembered
	// directories the editor has not read yet, nil once they are read or
	// when the target has none. Save waits for this editor's read, because the
	// editor can forget only directories it has listed.
	pendingHistoryHost *string
	// loading is the id of the read the editor waits for, 0 for none. A
	// pending host with no read waiting means the last read failed, and Save
	// reads again.
	loading uint64
	// editingMount is the listed attachment the editor fields are editing,
	// when they were loaded from one. Adding then replaces that entry
	// instead of appending.
	editingMount *int
	// buildCache is the build cache this session was provisioned with, if it
	// got one. Read only: it is fixed when the container's mounts are, so
	// changing it here could not affect the running session.
	buildCache *string
}

// Clone is Rust's derived Clone: the form is copied, not shared.
func (e *ContainerEditor) Clone() ContainerEditor {
	clone := *e
	clone.mounts = append([]core.AdditionalMount(nil), e.mounts...)
	clone.suggestions = append([]string(nil), e.suggestions...)
	clone.forgotten = slices.Clone(e.forgotten)
	clone.form = e.form.Clone()
	return clone
}

// containerPathCheck identifies a path check by its PathInputContext, and
// holds the directory fields it was asked for.
type containerPathCheck struct {
	context   string
	directory string
}

// directoryDraft is the text of the directory fields and the listed
// attachment they replace, for comparing with itself.
func (e *ContainerEditor) directoryDraft() string {
	replaces := "none"
	if e.editingMount != nil {
		replaces = strconv.Itoa(*e.editingMount)
	}
	return fmt.Sprintf("%q:%q:%v:%s", e.source.Value(), e.destination.Value(), e.access, replaces)
}

// waitForPath makes the editor wait for check, or for none.
func (e *ContainerEditor) waitForPath(check *containerPathCheck) {
	e.pathCheck = check
	e.form.SetSubmissionPending(check != nil)
}

// settlePathCheck runs after anything that can change the draft. The editor
// keeps waiting for its path check while the directory it asked about is
// unchanged, and stops once it differs. The form ends its pending submission
// on any edit, but the size does not concern the check.
func (e *ContainerEditor) settlePathCheck() {
	if e.pathCheck == nil {
		return
	}
	if e.pathCheck.directory == e.directoryDraft() {
		e.waitForPath(e.pathCheck)
		return
	}
	e.waitForPath(nil)
	e.prepare()
}

// ContainerEditFocus is a control of the container editor.
type ContainerEditFocus int

const (
	ContainerEditFocusCpus ContainerEditFocus = iota
	ContainerEditFocusMemory
	ContainerEditFocusSource
	ContainerEditFocusDestination
	ContainerEditFocusAccess
	ContainerEditFocusMounts
	ContainerEditFocusSuggestions
	ContainerEditFocusCancel
	ContainerEditFocusSave
)

const containerEditScope l10n.Text = "Size changes can apply live. Changing mounts or removing limits may replace the container. Other changes may wait until recreation."

// containerRow is one drawn row of the container editor (Rust's private
// `Row`, renamed for setup/search.rs's `Row` in the same package).
//
//sumtype:decl
type containerRow interface {
	isContainerRow()
}

type containerRowText struct {
	line chat.Line
}

// paragraph is the row's text, wrapped to the editor's width.
func (row containerRowText) paragraph() chat.Paragraph {
	return dialogsParagraph([]chat.Line{row.line}).WithWrap(chat.Wrap{Trim: false})
}

type containerRowField struct {
	id ContainerEditFocus
	// label is the field's translated label, with its colon.
	label string
	input *chat.TextInput
}

type containerRowAccess struct {
	kind chat.ControlKind
}

type containerRowList struct {
	identity chat.ListIdentity
	id       ContainerEditFocus
	lines    []chat.Line
	selected int
}

func (containerRowText) isContainerRow()   {}
func (containerRowField) isContainerRow()  {}
func (containerRowAccess) isContainerRow() {}
func (containerRowList) isContainerRow()   {}

// containerRowHeight is how many rows of width row takes.
func containerRowHeight(row containerRow, width int) int {
	switch row := row.(type) {
	case containerRowText:
		return max(row.paragraph().LineCount(width), 1)
	case containerRowList:
		return max(len(row.lines), 1)
	case containerRowField, containerRowAccess:
	}
	return 1
}

// containerRowControl is Row::control: the control the row registers, false
// for a text row.
func containerRowControl(row containerRow, editor *ContainerEditor) (ContainerEditFocus, chat.ControlKind, bool) {
	switch row := row.(type) {
	case containerRowField:
		if row.id == ContainerEditFocusSource {
			return ContainerEditFocusSource, editor.source.ControlKind(), true
		}
		return row.id, chat.ControlKindTextField{}, true
	case containerRowAccess:
		return ContainerEditFocusAccess, row.kind, true
	case containerRowList:
		return row.id, chat.ControlKindChoiceList{Len: len(row.lines), Identity: row.identity, Selected: row.selected}, true
	default:
		return 0, nil, false
	}
}

func (e *ContainerEditor) prepareDialogState() {
	values := []string{
		e.cpus.String(),
		e.memory.String(),
		e.source.String(),
		e.destination.String(),
		fmt.Sprintf("%#v", e.mounts),
		fmt.Sprintf("%#v", e.access),
	}
	form := &e.form
	form.TrackDraft(values)
	if e.saving != 0 {
		// The daemon has the edits and may still save them, so closing does
		// not discard them and asks nothing.
		form.SetDirty(false)
	}
	form.SetDismissActions([]ContainerEditFocus{ContainerEditFocusCancel})
	form.SetDefaultAction(ContainerEditFocusSave)
	form.SetSubmit(ContainerEditFocusCpus, ContainerEditFocusSave)
	form.SetSubmit(ContainerEditFocusMemory, ContainerEditFocusSave)
}

func (e *ContainerEditor) focused() ContainerEditFocus {
	if id, ok := e.form.Focused(); ok {
		return id
	}
	return ContainerEditFocusCpus
}

// field is the focused text field; nil when the focus is not on one.
func (e *ContainerEditor) field() *chat.TextInput {
	switch e.focused() {
	case ContainerEditFocusCpus:
		return &e.cpus
	case ContainerEditFocusMemory:
		return &e.memory
	case ContainerEditFocusSource:
		return &e.source.TextInput
	case ContainerEditFocusDestination:
		return &e.destination.TextInput
	default:
		return nil
	}
}

func (e *ContainerEditor) fieldMut(id ContainerEditFocus) *chat.TextInput {
	switch id {
	case ContainerEditFocusCpus:
		return &e.cpus
	case ContainerEditFocusMemory:
		return &e.memory
	case ContainerEditFocusSource:
		return &e.source.TextInput
	case ContainerEditFocusDestination:
		return &e.destination.TextInput
	default:
		return nil
	}
}

func (e *ContainerEditor) rows() []containerRow {
	muted := chat.Style{}.Foreground(chat.ThemePalette().Muted)
	var rows []containerRow
	// A short terminal cuts the body off at the bottom, so the reason an action
	// failed comes first.
	switch {
	case e.loading != 0:
		rows = append(rows, containerRowText{chat.StyledLine(l10n.T("Loading remembered directories…"), dialogsWarningStyle())}, containerRowText{chat.RawLine("")})
	case e.saving != 0:
		rows = append(rows,
			containerRowText{chat.StyledLine(l10n.T("Saving container size and mounts…"), dialogsWarningStyle())},
			containerRowText{chat.RawLine("")},
		)
	case e.pathCheck != nil:
		rows = append(rows,
			containerRowText{chat.StyledLine(l10n.T("Resolving attached directory…"), dialogsWarningStyle())},
			containerRowText{chat.RawLine("")},
		)
	case e.error != nil:
		for _, line := range dialogsMessageLines(*e.error, dialogsWarningStyle()) {
			rows = append(rows, containerRowText{line})
		}
		rows = append(rows, containerRowText{chat.RawLine("")})
	}
	rows = append(rows,
		containerRowText{chat.RawLine(l10n.F("Session: %s", e.sessionName.Fit(58, TruncateSummary)))},
		containerRowText{chat.StyledLine(containerEditScope.T(), muted)},
		containerRowText{chat.RawLine("")},
		containerRowField{ContainerEditFocusCpus, l10n.T("CPUs:"), &e.cpus},
		containerRowField{ContainerEditFocusMemory, l10n.T("Memory (GiB):"), &e.memory},
		containerRowText{chat.StyledLine(l10n.T("Empty keeps the target's value."), muted)},
		containerRowText{chat.RawLine("")},
	)
	if e.offersDirectories || len(e.mounts) > 0 {
		rows = append(rows,
			containerRowText{chat.RawLine(l10n.T("Attached directories"))},
		)
		if len(e.mounts) == 0 {
			rows = append(rows, containerRowText{chat.StyledLine("  "+l10n.Tc("attached directories", "none"), muted)})
		} else {
			lines := make([]chat.Line, 0, len(e.mounts))
			for _, mount := range e.mounts {
				lines = append(lines, chat.RawLine(fmt.Sprintf("%s -> %s%s", mount.Source, mount.Destination, accessMarker(mount.Access))))
			}
			rows = append(rows, containerRowList{mountIdentity(e.mounts), ContainerEditFocusMounts, lines, e.mountIndex})
		}
	}
	if e.offersDirectories {
		rows = append(rows,
			containerRowText{chat.RawLine("")},
			containerRowField{ContainerEditFocusSource, l10n.T("Attach host directory:"), &e.source.TextInput},
			containerRowField{ContainerEditFocusDestination, l10n.T("Container destination:"), &e.destination.TextInput},
			containerRowAccess{accessComboKind(&e.accessCombo, accessChoices(false), e.access, ContainerEditFocusAccess)},
		)
		if len(e.suggestions) > 0 {
			lines := make([]chat.Line, 0, len(e.suggestions))
			for _, path := range e.suggestions {
				lines = append(lines, chat.RawLine(path))
			}
			rows = append(rows,
				containerRowText{chat.RawLine("")},
				containerRowText{chat.RawLine(l10n.T("Remembered directories"))},
				containerRowList{chat.ListKeys(e.suggestions...), ContainerEditFocusSuggestions, lines, e.suggestionIndex},
			)
		}
	} else if len(e.mounts) > 0 {
		sources := make([]string, len(e.mounts))
		for i, mount := range e.mounts {
			sources[i] = mount.Source
		}
		warning := l10n.F("This target cannot attach directories. The session starts without these: %s", strings.Join(sources, ", "))
		rows = append(rows, containerRowText{chat.StyledLine(warning, dialogsWarningStyle())})
	}
	// No reason is recorded, only the outcome. The machine's settings page
	// explains what a host does or does not offer.
	buildCache := "  " + l10n.T("none for this session")
	if e.buildCache != nil {
		buildCache = "  " + *e.buildCache
	}
	return append(rows,
		containerRowText{chat.RawLine("")},
		containerRowText{chat.RawLine(l10n.T("Build cache"))},
		containerRowText{chat.StyledLine(buildCache, muted)},
	)
}

// fail shows why an action was refused, wherever the body is scrolled to.
func (e *ContainerEditor) fail(message string) {
	e.error = &message
	e.form.RevealTop()
}

// prepare refreshes eligibility after a domain change, including before the
// first frame.
func (e *ContainerEditor) prepare() {
	form := &e.form
	form.BeginUpdate()
	for _, row := range e.rows() {
		if id, kind, ok := containerRowControl(row, e); ok {
			form.Declare(id, kind)
		}
	}
	form.Declare(ContainerEditFocusCancel, chat.ControlKindButton{})
	form.Declare(ContainerEditFocusSave, chat.ControlKindButton{})
	form.EndFrame(ContainerEditFocusCpus)
}

// addMount adds the typed mount, filling in a default destination, or
// replaces the listed one the fields were loaded from. It reports whether the
// mount was accepted; the editor shows why one was not.
func (e *ContainerEditor) addMount() bool {
	source := strings.TrimSpace(e.source.Value())
	if source == "" {
		e.fail(l10n.T("Enter a host directory to attach."))
		return false
	}
	destination := strings.TrimSpace(e.destination.Value())
	if destination == "" {
		destination = core.DefaultMountDestination(source, e.mounts)
	}
	mount := core.AdditionalMount{Source: source, Destination: destination, Access: e.access}
	mounts := slices.Clone(e.mounts)
	var index int
	if e.editingMount != nil && *e.editingMount < len(mounts) {
		index = *e.editingMount
		mounts[index] = mount
	} else {
		mounts = append(mounts, mount)
		index = len(mounts) - 1
	}
	if err := core.ValidateAdditionalMounts(mounts); err != nil {
		e.fail(client.FailureText(err))
		return false
	}
	e.error = nil
	e.mounts = mounts
	e.source.Clear()
	e.destination.Clear()
	e.access = core.MountAccessRo
	e.editingMount = nil
	e.mountIndex = index
	return true
}

// editSelectedMount loads the selected attached directory into the editor
// fields, so its source, destination, and access mode are all edited the
// same way a new attachment is entered.
func (e *ContainerEditor) editSelectedMount() {
	if e.mountIndex < 0 || e.mountIndex >= len(e.mounts) {
		return
	}
	mount := e.mounts[e.mountIndex]
	e.source = chat.PathInputFromValue(mount.Source)
	e.destination = chat.PathInputFromValue(mount.Destination)
	e.access = mount.Access
	index := e.mountIndex
	e.editingMount = &index
	e.error = nil
	e.form.Focus(ContainerEditFocusSource)
}

func (e *ContainerEditor) takeSuggestion() {
	if e.suggestionIndex < 0 || e.suggestionIndex >= len(e.suggestions) {
		return
	}
	source := e.suggestions[e.suggestionIndex]
	e.source = chat.PathInputFromValue(source)
	e.destination = chat.PathInputFromValue(core.DefaultMountDestination(source, e.mounts))
	e.form.Focus(ContainerEditFocusSource)
}

func (e *ContainerEditor) removeSelected() {
	switch e.focused() {
	case ContainerEditFocusMounts:
		if len(e.mounts) == 0 {
			return
		}
		e.mounts = slices.Delete(e.mounts, e.mountIndex, e.mountIndex+1)
		// The remembered index no longer names the same entry.
		e.editingMount = nil
		e.mountIndex = min(e.mountIndex, max(len(e.mounts)-1, 0))
		if len(e.mounts) == 0 {
			if e.offersDirectories {
				e.form.Focus(ContainerEditFocusSource)
			} else {
				e.form.Focus(ContainerEditFocusSave)
			}
		}
	case ContainerEditFocusSuggestions:
		if len(e.suggestions) == 0 {
			return
		}
		e.forgotten = append(e.forgotten, e.suggestions[e.suggestionIndex])
		e.suggestions = slices.Delete(e.suggestions, e.suggestionIndex, e.suggestionIndex+1)
		e.suggestionIndex = min(e.suggestionIndex, max(len(e.suggestions)-1, 0))
		if len(e.suggestions) == 0 {
			e.form.Focus(ContainerEditFocusSource)
		}
	default:
	}
}

func (e *ContainerEditor) save() (DashboardActionSaveContainerSettings, error) {
	draft := ResourceEditor{cpu: e.cpus, memory: e.memory}
	var allocation core.SessionResourceAllocation
	if strings.TrimSpace(e.cpus.Value()) != "" || strings.TrimSpace(e.memory.Value()) != "" {
		sized, err := draft.allocation(e.limits, false)
		if err != nil {
			return DashboardActionSaveContainerSettings{}, err
		}
		allocation = sized
	}
	if allocation != nil && !reflect.DeepEqual(allocation, e.originalAllocation) {
		if err := allocation.ValidateMinimumUsefulContainer(); err != nil {
			return DashboardActionSaveContainerSettings{}, err
		}
	}
	return DashboardActionSaveContainerSettings{
		SessionID:             e.sessionID,
		ResourceAllocation:    allocation,
		AdditionalMounts:      slices.Clone(e.mounts),
		ForgottenMountSources: slices.Clone(e.forgotten),
	}, nil
}

func renderContainerEditor(frame *chat.Frame, area uv.Rectangle, editor *ContainerEditor, surfaces *chat.FrameSurfaces) {
	rows := editor.rows()
	width := popupInnerWidth(70, area)
	total := 0
	for _, row := range rows {
		total += containerRowHeight(row, width)
	}
	popup := centeredModal(frame, surfaces, 70, max(total+5, 18), area)
	inner := chat.RectInner(popup, chat.Margin{Horizontal: 1, Vertical: 1})
	body := uv.Rect(inner.Min.X, inner.Min.Y, inner.Dx(), max(inner.Dy()-2, 0))
	focused := editor.focused()
	var focusRow *chat.RowRange
	rowY := 0
	for _, row := range rows {
		// Saving disables Save, which can move the focus to a field. That must
		// not scroll the status away.
		if id, _, ok := containerRowControl(row, editor); ok && id == focused && !editor.waiting() {
			offset := 0
			if list, isList := row.(containerRowList); isList {
				offset = list.selected
			}
			focusRow = &chat.RowRange{Start: rowY + offset, End: rowY + offset + 1}
		}
		rowY += containerRowHeight(row, width)
	}
	form := &editor.form
	form.BeginFrame()
	title := dismissibleModalTitle(&form.Form, popup, l10n.T("Edit container size and mounts"), chat.Title(true), true)
	viewport := renderScrollingModal(frame, form, popup, chat.Modal().WithTitle(title), body, total, focusRow)
	rowY = 0
	choices := accessChoices(false)
	var accessField, sourceField *uv.Rectangle
	for _, row := range rows {
		height := containerRowHeight(row, width)
		rect := viewport.Row(rowY, height)
		switch row := row.(type) {
		case containerRowText:
			renderViewportText(frame, viewport, row.paragraph(), rowY, height)
		case containerRowField:
			label := row.label + " "
			labelWidth := min(chat.RawLine(label).Width(), max(rect.Dx()-1, 0))
			frame.RenderWidget(chat.RawLine(label), uv.Rect(rect.Min.X, rect.Min.Y, labelWidth, rect.Dy()))
			fieldArea := uv.Rect(rect.Min.X+labelWidth, rect.Min.Y, max(rect.Dx()-labelWidth, 0), rect.Dy())
			switch row.id {
			case ContainerEditFocusSource:
				sourceField = &fieldArea
				chat.PathFieldRender(frame, fieldArea, &editor.source, &form.Form, row.id)
			case ContainerEditFocusDestination:
				chat.PathFieldRender(frame, fieldArea, &editor.destination, &form.Form, row.id)
			default:
				chat.TextFieldRender(frame, fieldArea, row.input, &form.Form, row.id)
			}
		case containerRowAccess:
			label := l10n.T("Access:") + " "
			labelWidth := min(chat.RawLine(label).Width(), max(rect.Dx()-1, 0))
			frame.RenderWidget(chat.RawLine(label), uv.Rect(rect.Min.X, rect.Min.Y, labelWidth, rect.Dy()))
			field := uv.Rect(rect.Min.X+labelWidth, rect.Min.Y, max(rect.Dx()-labelWidth, 0), rect.Dy())
			renderAccessCombo(frame, inner, field, editor.access, choices, &editor.accessCombo, false, &form.Form, ContainerEditFocusAccess)
			accessField = &field
		case containerRowList:
			// ChoiceList keeps the selected row visible within the supplied
			// viewport.
			chat.ChoiceListRender(frame, rect, row.lines, row.selected, row.identity, &form.Form, row.id)
		}
		rowY += height
	}
	if inner.Dy() > 1 {
		// A target that cannot attach directories offers only removal of the
		// saved ones.
		hint := l10n.T("Tab moves")
		switch {
		case editor.offersDirectories:
			hint = l10n.T("Enter attaches/accepts · Space edits · d removes · Tab moves")
		case len(editor.mounts) > 0:
			hint = l10n.T("d removes · Tab moves")
		}
		frame.RenderWidget(chat.StyledLine(hint,
			chat.Style{}.Foreground(chat.ThemePalette().Muted),
		),
			uv.Rect(inner.Min.X, inner.Max.Y-2, inner.Dx(), 1),
		)
	}
	footerHeight := 0
	if inner.Dy() > 0 {
		footerHeight = 1
	}
	footer := uv.Rect(inner.Min.X, max(inner.Max.Y-1, 0), inner.Dx(), footerHeight)
	form.RenderActions(frame, footer, []chat.ButtonSpec[ContainerEditFocus]{
		{ID: ContainerEditFocusCancel, Label: l10n.T("Cancel"), Enabled: true},
		{ID: ContainerEditFocusSave, Label: l10n.T("Save"), Enabled: true},
	})
	// The completion popup hangs over the rows below the attached directory,
	// so it is drawn again once those rows are on the screen.
	if sourceField != nil && focused == ContainerEditFocusSource {
		chat.PathFieldRender(frame, *sourceField, &editor.source, &form.Form, ContainerEditFocusSource)
	}
	if accessField != nil && editor.accessCombo.IsOpen(ContainerEditFocusAccess) {
		renderAccessCombo(frame, inner, *accessField, editor.access, choices, &editor.accessCombo, true, &form.Form, ContainerEditFocusAccess)
	}
	form.EndFrame(ContainerEditFocusCpus)
}

func (d *DashboardState) beginContainerEdit() DashboardAction {
	session := d.selectedContainerSession()
	if session == nil {
		d.notices.Set(l10n.T("Container size and mounts apply to container targets only."))
		return DashboardActionNone{}
	}
	var pendingHost *string
	var offersDirectories bool
	if target, ok := d.config.Get().Targets[session.TargetTemplateID]; ok {
		offersDirectories = core.OffersAttachedDirectories(target)
		if host, ok := core.MountHistoryHost(target); ok {
			pendingHost = &host
		}
	}
	var cpus, memory string
	if container, ok := session.ResourceAllocation.(core.SessionResourceAllocationContainer); ok {
		cpus = strconv.FormatUint(container.Cpus, 10)
		memory = memoryGibText(container.MemoryBytes)
	}
	var buildCache *string
	if session.BuildCache != nil {
		directory := session.BuildCache.Directory
		buildCache = &directory
	}
	editor := &ContainerEditor{
		sessionID:          session.ID,
		sessionName:        d.sessionName(session),
		limits:             (*HostLimits)(d.containerLimits(session.TargetTemplateID)),
		originalAllocation: session.ResourceAllocation,
		cpus:               chat.TextInputFromValue(cpus),
		memory:             chat.TextInputFromValue(memory),
		offersDirectories:  offersDirectories,
		mounts:             slices.Clone(session.AdditionalMounts),
		pendingHistoryHost: pendingHost,
		source:             chat.NewPathInput(),
		destination:        chat.NewPathInput(),
		access:             core.MountAccessRo,
		form:               chat.NewDialog[ContainerEditFocus](),
		buildCache:         buildCache,
	}
	editor.prepare()
	d.mode = ModeEditContainer{editor}
	if pendingHost != nil {
		return d.loadContainerHistory(editor)
	}
	return DashboardActionNone{}
}

func (e *ContainerEditor) waiting() bool { return e.saving != 0 || e.loading != 0 }

func (d *DashboardState) loadContainerHistory(editor *ContainerEditor) DashboardAction {
	d.containerLoadID++
	editor.loading = d.containerLoadID
	editor.error = nil
	editor.form.SetSubmissionPending(true)
	editor.form.RevealTop()
	return DashboardActionLoadContainerHistory{LoadID: editor.loading}
}

// ContainerHistoryLoaded takes the answer to the read loadID: the stored
// mount history, or the error that stopped it. Only the open editor that
// waits for loadID takes it, and it fills its suggestions from this answer,
// never from the dashboard's copy, which a failed read can leave stale. On a
// failure the editor stays editable and Save reads again.
func (d *DashboardState) ContainerHistoryLoaded(loadID uint64, history core.SnapshotMap[string, []string], err error) {
	d.underOverlays(func() {
		editor, ok := d.mode.(ModeEditContainer)
		if !ok || loadID == 0 || editor.loading != loadID {
			return
		}
		editor.loading = 0
		editor.form.SetSubmissionPending(false)
		if err != nil {
			editor.fail(l10n.F("Could not load remembered directories: %s. Select Save to try again.", client.FailureText(err)))
			editor.prepare()
			return
		}
		paths, _ := history.Get(*editor.pendingHistoryHost)
		editor.suggestions = slices.Clone(paths)
		editor.pendingHistoryHost = nil
		editor.prepare()
	})
}

// ContainerPathResolved takes the host's resolution of the attached
// directory typed for context: the resolved path, or the error that stopped
// it. Only the check the editor waits for counts. When the session's target
// meanwhile names another machine or is gone, the answer cannot be used, and
// the editor says so.
func (d *DashboardState) ContainerPathResolved(context string, path string, err error) {
	d.underOverlays(func() { d.containerPathResolved(context, path, err) })
}

func (d *DashboardState) containerPathResolved(context string, path string, err error) {
	mode, ok := d.mode.(ModeEditContainer)
	if !ok {
		return
	}
	editor := mode.ContainerEditor
	if editor.pathCheck == nil || editor.pathCheck.context != context {
		return
	}
	editor.waitForPath(nil)
	if d.PathInputContext() != context {
		editor.fail(d.containerTargetChanged(editor.sessionID))
		editor.prepare()
		return
	}
	if err != nil {
		editor.fail(client.FailureText(err))
		return
	}
	draft := editor.source
	editor.source.SetValue(path)
	if editor.addMount() {
		editor.form.RevealFocused()
	} else {
		editor.source = draft
	}
	editor.prepare()
}

// inSavingContainerEditor runs run on the editor that waits for the save with
// saveID, on screen or beneath confirmations. It reports false when the person
// has closed that editor; one opened since waits for another save.
func (d *DashboardState) inSavingContainerEditor(saveID uint64, run func(*ContainerEditor)) bool {
	if saveID == 0 {
		return false
	}
	return d.inMode(func(mode Mode) bool {
		open, ok := mode.(ModeEditContainer)
		return ok && open.saving == saveID
	}, func() { run(d.mode.(ModeEditContainer).ContainerEditor) })
}

// ContainerSettingsSaved closes the editor that waits for the save.
func (d *DashboardState) ContainerSettingsSaved(saveID uint64) {
	d.inSavingContainerEditor(saveID, func(*ContainerEditor) { d.CancelModal() })
}

// ContainerSettingsFailed shows err in the editor that waits for the save,
// which keeps its edits. It reports false when that editor is closed, and the
// caller has to report the failure.
func (d *DashboardState) ContainerSettingsFailed(saveID uint64, err error) bool {
	return d.inSavingContainerEditor(saveID, func(editor *ContainerEditor) {
		editor.saving = 0
		editor.form.SetSubmissionPending(false)
		editor.fail(l10n.F("Could not save: %s", client.FailureText(err)))
		editor.prepare()
	})
}

// ContainerSettingsNeedRecreation puts the question about preview, which holds
// the edits, in the place of the editor that waits for the save. When that
// editor is closed, the question is a late one like any other.
func (d *DashboardState) ContainerSettingsNeedRecreation(saveID uint64, preview core.ContainerUpgradePreview) {
	ask := func() { d.ShowContainerUpgradePreview(preview, true) }
	if !d.inSavingContainerEditor(saveID, func(*ContainerEditor) {
		d.CancelModal()
		ask()
	}) {
		ask()
	}
}

// containerTargetChanged says why a path check for a session's container
// cannot be used any more.
func (d *DashboardState) containerTargetChanged(sessionID string) string {
	session := d.state.Get().Sessions.GetShared(sessionID)
	if session == nil {
		return l10n.T("This session is no longer available.")
	}
	if _, configured := d.config.Get().Targets[session.TargetTemplateID]; !configured {
		return l10n.F("%s is no longer available.", session.TargetTemplateID)
	}
	return l10n.F("The configuration of %s changed. Check your choices before you continue.", session.TargetTemplateID)
}

// handleContainerEditEvent handles event and settles the path check after it.
func (d *DashboardState) handleContainerEditEvent(event tea.Msg, editor ContainerEditor) DashboardAction {
	if editor.waiting() {
		return d.handleWaitingContainerEditEvent(event, editor)
	}
	action := d.applyContainerEditEvent(event, editor)
	if mode, ok := d.mode.(ModeEditContainer); ok {
		mode.settlePathCheck()
	}
	return action
}

// handleWaitingContainerEditEvent lets the person look through the editor or
// close it while loading history or saving settings.
func (d *DashboardState) handleWaitingContainerEditEvent(event tea.Msg, editor ContainerEditor) DashboardAction {
	result := editor.form.HandleAt(event, d.now())
	d.lastEventConsumed = result.Consumed
	closing := false
	switch interaction := result.Action.(type) {
	case chat.InteractionCancel[ContainerEditFocus]:
		closing = true
	case chat.InteractionActivate[ContainerEditFocus]:
		closing = interaction.ID == ContainerEditFocusCancel
	}
	if closing {
		d.CancelModal()
		return DashboardActionNone{}
	}
	// The form takes any edit as the end of the submission.
	editor.form.SetSubmissionPending(true)
	d.mode = ModeEditContainer{&editor}
	return DashboardActionNone{}
}

func (d *DashboardState) applyContainerEditEvent(event tea.Msg, editor ContainerEditor) DashboardAction {
	// Removing a directory is a domain operation on the focused list.
	if !editor.form.ConfirmationOpen() {
		if press, ok := event.(tea.KeyPressMsg); ok && !press.IsRepeat {
			code, modifiers := chat.NormalizeKey(chat.KeyPressCode(press), press.Mod)
			focused := editor.focused()
			if modifiers == 0 && (code == tea.KeyDelete || code == 'd') &&
				(focused == ContainerEditFocusMounts || focused == ContainerEditFocusSuggestions) {
				editor.removeSelected()
				editor.form.RevealFocused()
				editor.prepare()
				d.mode = ModeEditContainer{&editor}
				return DashboardActionNone{}
			}
		}
	}
	result := editor.form.HandleAt(event, d.now())
	d.lastEventConsumed = result.Consumed
	changedStructure := false
	action, routed, consumed := routePathCompletion(d, &editor, result.Action)
	if consumed {
		editor.prepare()
		d.mode = ModeEditContainer{&editor}
		return action
	}
	switch interaction := editor.accessCombo.Route(routed).(type) {
	case chat.InteractionCancel[ContainerEditFocus]:
		d.CancelModal()
		return DashboardActionNone{}
	case chat.InteractionEdit[ContainerEditFocus]:
		// A path field's own apply closes its completion popup when the edit
		// changes the text it was completing.
		changed := false
		switch interaction.ID {
		case ContainerEditFocusSource:
			changed = chat.PathFieldApply(&editor.source, interaction.Edit) == chat.EditOutcomeChanged
		case ContainerEditFocusDestination:
			changed = chat.PathFieldApply(&editor.destination, interaction.Edit) == chat.EditOutcomeChanged
		default:
			if field := editor.fieldMut(interaction.ID); field != nil {
				changed = chat.TextFieldApply(field, interaction.Edit) == chat.EditOutcomeChanged
			}
		}
		if changed {
			editor.error = nil
			changedStructure = true
		}
	case chat.InteractionSelect[ContainerEditFocus]:
		switch interaction.ID {
		case ContainerEditFocusMounts:
			editor.mountIndex = interaction.Index
		case ContainerEditFocusSuggestions:
			editor.suggestionIndex = interaction.Index
		default:
		}
	case chat.InteractionToggle[ContainerEditFocus]:
		if interaction.ID == ContainerEditFocusMounts && editor.offersDirectories {
			editor.editSelectedMount()
			changedStructure = true
		}
	case chat.InteractionComboBoxCommit[ContainerEditFocus]:
		if interaction.ID == ContainerEditFocusAccess {
			if choices := accessChoices(false); interaction.Index >= 0 && interaction.Index < len(choices) {
				editor.access = choices[interaction.Index]
			}
			changedStructure = true
		}
	case chat.InteractionComboBoxDismiss[ContainerEditFocus]:
		if interaction.ID == ContainerEditFocusAccess {
			changedStructure = true
		}
	case chat.InteractionActivate[ContainerEditFocus]:
		switch interaction.ID {
		case ContainerEditFocusCancel:
			d.CancelModal()
			return DashboardActionNone{}
		case ContainerEditFocusAccess:
			selected := accessIndex(accessChoices(false), editor.access)
			editor.accessCombo.Open(ContainerEditFocusAccess, selected)
			changedStructure = true
		case ContainerEditFocusSuggestions:
			editor.takeSuggestion()
			editor.error = nil
		case ContainerEditFocusSource, ContainerEditFocusDestination:
			needsHome, err := core.NeedsHome(strings.TrimSpace(editor.source.Value()))
			if err != nil {
				editor.fail(err.Error())
				d.mode = ModeEditContainer{&editor}
				return DashboardActionNone{}
			}
			if needsHome {
				session := d.state.Get().Sessions.GetShared(editor.sessionID)
				if session == nil {
					editor.fail(d.containerTargetChanged(editor.sessionID))
					d.mode = ModeEditContainer{&editor}
					return DashboardActionNone{}
				}
				action := DashboardActionResolveContainerPath{
					TargetTemplateID: session.TargetTemplateID,
					Source:           editor.source.String(),
				}
				editor.error = nil
				d.startPathCheck(&editor.source)
				d.mode = ModeEditContainer{&editor}
				editor.form.RevealTop()
				editor.waitForPath(&containerPathCheck{context: d.PathInputContext(), directory: editor.directoryDraft()})
				editor.prepare()
				return action
			}
			editor.addMount()
			changedStructure = true
		case ContainerEditFocusCpus, ContainerEditFocusMemory, ContainerEditFocusMounts, ContainerEditFocusSave:
			if editor.pendingHistoryHost != nil {
				d.mode = ModeEditContainer{&editor}
				return d.loadContainerHistory(&editor)
			}
			action, err := editor.save()
			if err == nil {
				d.containerSaveID++
				action.SaveID = d.containerSaveID
				editor.saving = action.SaveID
				editor.error = nil
				editor.form.SetSubmissionPending(true)
				editor.form.RevealTop()
				d.mode = ModeEditContainer{&editor}
				return action
			}
			editor.fail(client.FailureText(err))
		}
	}
	// An open combobox's cursor lives in the declared control kind, so it is
	// refreshed on every event while the list is open.
	if _, open := editor.accessCombo.OpenID(); changedStructure || open {
		editor.prepare()
	}
	d.mode = ModeEditContainer{&editor}
	return DashboardActionNone{}
}

// focusedPathInput is CompletesPaths::focused_path_input. The attached
// directory lives on the session's own target host; the container
// destination does not exist yet, so it does not complete.
func (e *ContainerEditor) focusedPathInput(dashboard *DashboardState) (*chat.PathInput, core.CompletionHost, core.CompletionKind, bool) {
	if e.waiting() || e.focused() != ContainerEditFocusSource {
		return nil, nil, 0, false
	}
	session, ok := dashboard.state.Get().Sessions.Get(e.sessionID)
	if !ok {
		return nil, nil, 0, false
	}
	return &e.source, core.CompletionHostTarget{ID: session.TargetTemplateID}, core.CompletionKindDirectories, true
}

// dismissUnfocusedCompletions is CompletesPaths::dismiss_unfocused_completions.
func (e *ContainerEditor) dismissUnfocusedCompletions() {
	if e.focused() != ContainerEditFocusSource {
		e.source.DismissCompletion()
	}
}
