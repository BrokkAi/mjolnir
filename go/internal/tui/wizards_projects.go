// Port of mj-tui/src/wizards/projects.rs.

// Project discovery state and controls. All filesystem and network work is
// requested as dashboard actions; this module only edits the draft.

package tui

import (
	"fmt"
	"slices"
	"strings"
	"sync/atomic"

	uv "github.com/charmbracelet/ultraviolet"

	"github.com/BrokkAi/mjolnir/go/internal/chat"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// ProjectTab is the project picker's source: recent projects, GitHub, a URL or
// path, or a new repository. The zero value is Recent.
type ProjectTab int

const (
	ProjectTabRecent ProjectTab = iota
	ProjectTabGithub
	ProjectTabUrl
	// ProjectTabNew creates a GitHub repository.
	ProjectTabNew
)

// ProjectPicker is the new-session wizard's project discovery state.
type ProjectPicker struct {
	tab           ProjectTab
	query         chat.PathInput
	entries       []core.ProjectEntry
	selected      int
	truncated     bool
	error         *string
	creationError *string
	multiple      bool
	loading       bool
	request       core.ProjectDiscoveryRequest
	pending       bool
	focusResults  bool
	retryCatalog  bool
	id            uint64
	generation    uint64
}

// nextProjectPickerID hands every picker its own id; the first is 1.
var nextProjectPickerID atomic.Uint64

// defaultProjectPicker is ProjectPicker's Default: an empty Recent picker
// with a fresh id.
func defaultProjectPicker() ProjectPicker {
	return ProjectPicker{
		tab:   ProjectTabRecent,
		query: chat.NewPathInput(),
		id:    nextProjectPickerID.Add(1),
	}
}

// equal is Rust's derived PartialEq for ProjectPicker.
func (p *ProjectPicker) equal(other *ProjectPicker) bool {
	return p.tab == other.tab &&
		p.query.Equal(&other.query) &&
		slices.Equal(p.entries, other.entries) &&
		p.selected == other.selected &&
		p.truncated == other.truncated &&
		wizardOptionalStringsEqual(p.error, other.error) &&
		wizardOptionalStringsEqual(p.creationError, other.creationError) &&
		p.multiple == other.multiple &&
		p.loading == other.loading &&
		p.request == other.request &&
		p.pending == other.pending &&
		p.focusResults == other.focusResults &&
		p.retryCatalog == other.retryCatalog &&
		p.id == other.id &&
		p.generation == other.generation
}

// wizardOptionalStringsEqual compares two Rust `Option<String>` values.
func wizardOptionalStringsEqual(left, right *string) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return *left == *right
}

func (p *ProjectPicker) githubQueryNeedsSearch() bool {
	if p.tab != ProjectTabGithub {
		return false
	}
	request, ok := p.request.(core.ProjectDiscoveryRequestGithub)
	return !ok || request.Query != strings.TrimSpace(p.query.Value())
}

func (p *ProjectPicker) githubQueryChanged() {
	if p.tab == ProjectTabGithub {
		p.generation++
		p.entries = nil
		p.selected = 0
		p.loading = false
		p.pending = false
		p.error = nil
		p.creationError = nil
		p.truncated = false
		p.focusResults = false
		p.request = nil
	}
}

func (p *ProjectPicker) context() string {
	return fmt.Sprintf("%d:%d", p.id, p.generation)
}

func (p *ProjectPicker) load(request core.ProjectDiscoveryRequest) {
	p.generation++
	p.request = request
	p.pending = true
	p.focusResults = true
	p.loading = true
	p.error = nil
	p.entries = nil
	p.selected = 0
	p.truncated = false
}

func (w *NewWizard) projectCanUse() bool {
	picker := w.projectPicker
	if picker.tab == ProjectTabNew {
		return strings.TrimSpace(w.newRepository.name.Value()) != ""
	}
	return picker.githubQueryNeedsSearch() ||
		len(w.newBundleRepositories) > 0 ||
		(picker.tab == ProjectTabUrl && strings.TrimSpace(w.newBundleSource.Value()) != "") ||
		(!picker.multiple && len(picker.entries) > 0)
}

func (w *NewWizard) openProjects(dashboard *DashboardState) {
	w.step = WizardStepNewBundle
	w.chooseProjectTab(dashboard, ProjectTabRecent)
}

func (w *NewWizard) chooseProjectTab(dashboard *DashboardState, tab ProjectTab) {
	picker := w.projectPicker
	picker.tab = tab
	picker.generation++
	picker.loading = false
	picker.pending = false
	picker.error = nil
	picker.creationError = nil
	picker.entries = nil
	picker.selected = 0
	picker.truncated = false
	switch tab {
	case ProjectTabRecent:
		picker.entries = dashboard.recentProjectEntries()
		picker.retryCatalog = false
		picker.pending = true
		picker.request = nil
	case ProjectTabGithub:
		picker.load(core.ProjectDiscoveryRequestGithub{Query: strings.TrimSpace(picker.query.Value())})
	case ProjectTabUrl, ProjectTabNew:
	}
	if tab == ProjectTabGithub {
		picker.focusResults = false
	}
	var initial WizardControl
	switch {
	case tab == ProjectTabUrl:
		initial = WizardControlNewBundleSource
	case tab == ProjectTabNew:
		initial = WizardControlNewRepositoryName
	case tab == ProjectTabGithub:
		initial = WizardControlProjectQuery
	case len(picker.entries) > 0:
		initial = WizardControlProjectResults
	default:
		initial = WizardControlProjectGithub
	}
	form := &w.form
	form.BeginUpdate()
	w.declareProjectControls(form)
	form.EndFrame(initial)
	form.Focus(initial)
}

func (w *NewWizard) declareProjectControls(form *chat.Dialog[WizardControl]) {
	picker := w.projectPicker
	ready := !w.creatingProject()
	for _, id := range []WizardControl{WizardControlProjectRecent, WizardControlProjectGithub, WizardControlProjectUrl} {
		form.DeclareWithEnabled(id, chat.ControlKindButton{}, ready)
	}
	// Creating finishes with the one new repository, so it is not offered
	// while several are being collected.
	form.DeclareWithEnabled(WizardControlProjectNew, chat.ControlKindButton{}, ready && !picker.multiple)
	if picker.tab == ProjectTabNew {
		w.newRepository.declare(form, w.offersExisting(), ready)
	}
	if picker.tab == ProjectTabGithub {
		form.DeclareWithEnabled(WizardControlProjectQuery, chat.ControlKindTextField{}, ready)
		form.DeclareWithEnabled(WizardControlProjectSearch, chat.ControlKindButton{}, ready)
	}
	if picker.tab != ProjectTabNew && (picker.error != nil || picker.creationError != nil) {
		form.DeclareWithEnabled(WizardControlProjectRetry, chat.ControlKindButton{}, ready)
	}
	switch picker.tab {
	case ProjectTabNew:
	case ProjectTabUrl:
		form.DeclareWithEnabled(WizardControlNewBundleSource, w.newBundleSource.ControlKind(), ready)
	case ProjectTabRecent, ProjectTabGithub:
		form.DeclareWithEnabled(
			WizardControlProjectResults,
			chat.ControlKindChoiceList{Len: len(picker.entries), Identity: picker.identity(), Selected: picker.selected},
			ready && !picker.loading && len(picker.entries) > 0,
		)
	}
	if picker.tab != ProjectTabNew {
		form.DeclareWithEnabled(WizardControlProjectMultiple, chat.ControlKindCheckbox{}, ready)
	}
	if picker.multiple {
		form.DeclareWithEnabled(
			WizardControlNewBundleRepositories,
			chat.ControlKindChoiceList{Len: len(w.newBundleRepositories), Identity: chat.ListKeys(w.newBundleRepositories...), Selected: w.newBundleSelected},
			ready && len(w.newBundleRepositories) > 0,
		)
		form.DeclareWithEnabled(WizardControlProjectMakePrimary, chat.ControlKindButton{}, ready && len(w.newBundleRepositories) > 1)
		form.DeclareWithEnabled(WizardControlNewBundleRemove, chat.ControlKindButton{}, ready && len(w.newBundleRepositories) > 0)
		if picker.tab == ProjectTabUrl {
			form.DeclareWithEnabled(WizardControlAdd, chat.ControlKindButton{}, ready && strings.TrimSpace(w.newBundleSource.Value()) != "")
		}
	}
	form.DeclareWithEnabled(WizardControlBack, chat.ControlKindButton{}, ready)
	form.DeclareWithEnabled(WizardControlCancel, chat.ControlKindButton{}, ready)
	form.DeclareWithEnabled(WizardControlNext, chat.ControlKindButton{}, ready && w.projectCanUse())
	form.SetDefaultAction(WizardControlNext)
}

// ProjectCatalogContext identifies the open project picker's catalog
// request, when the new-session wizard is open.
func (d *DashboardState) ProjectCatalogContext() (string, bool) {
	if wizard, ok := d.mode.(ModeNew); ok {
		return wizard.projectPicker.context(), true
	}
	return "", false
}

func (d *DashboardState) recentProjectEntries() []core.ProjectEntry {
	var paths []string
	if d.launchProjectDirectory != nil {
		paths = append(paths, *d.launchProjectDirectory)
	}
	paths = append(paths, d.state.Get().ProjectDirectories("local")...)
	var entries []core.ProjectEntry
	for _, path := range paths {
		source := path
		if slices.ContainsFunc(entries, func(entry core.ProjectEntry) bool { return entry.Source == source }) {
			continue
		}
		current := d.launchProjectDirectory != nil && *d.launchProjectDirectory == path
		name, ok := resumePathFileName(path)
		if !ok {
			name = path
		}
		description := source
		if current {
			description = l10n.F("Current project · %s", source)
		}
		entries = append(entries, core.ProjectEntry{
			Name:        name,
			Source:      source,
			Description: description,
			Kind:        core.ProjectEntryKindRepository,
		})
	}
	return entries
}

func (d *DashboardState) ApplyProjectCatalogStatus(status core.ProjectCatalogStatus) {
	d.underConfirmations(func() { d.applyProjectCatalogStatus(status) })
}

func (d *DashboardState) applyProjectCatalogStatus(status core.ProjectCatalogStatus) {
	wizard, ok := d.mode.(ModeNew)
	if !ok {
		return
	}
	if wizard.step != WizardStepNewBundle || wizard.projectPicker.tab != ProjectTabRecent {
		return
	}
	wizard.projectPicker.loading = false
	wizard.projectPicker.error = status.FailureSummary(l10n.Current())
}

// TakeProjectDiscovery is the discovery the open project picker is waiting
// to have sent, if any.
func (d *DashboardState) TakeProjectDiscovery() DashboardAction {
	wizard, ok := d.mode.(ModeNew)
	if !ok {
		return nil
	}
	picker := wizard.projectPicker
	if wizard.step != WizardStepNewBundle || !picker.pending {
		return nil
	}
	picker.pending = false
	switch {
	case picker.request != nil:
		return DashboardActionDiscoverProjects{Context: picker.context(), Request: picker.request}
	case picker.retryCatalog:
		picker.retryCatalog = false
		return DashboardActionRefreshProjects{Retry: true}
	}
	return DashboardActionLoadMountHistory{}
}

// ApplyProjectDiscovery applies a discovery answer (Rust's
// `Result<ProjectDiscovery, String>`: err set for Err) to the picker that
// asked for it.
func (d *DashboardState) ApplyProjectDiscovery(context string, result core.ProjectDiscovery, err error) {
	d.underConfirmations(func() { d.applyProjectDiscovery(context, result, err) })
}

// ProjectDiscoveryContext identifies the discovery whose answer the open
// project picker takes, on screen or under a confirmation; ok is false when
// no picker takes one.
func (d *DashboardState) ProjectDiscoveryContext() (context string, ok bool) {
	d.underConfirmations(func() { context, ok = d.projectDiscoveryContext() })
	return context, ok
}

func (d *DashboardState) projectDiscoveryContext() (string, bool) {
	wizard, ok := d.mode.(ModeNew)
	if !ok || wizard.step != WizardStepNewBundle {
		return "", false
	}
	return wizard.projectPicker.context(), true
}

func (d *DashboardState) applyProjectDiscovery(context string, result core.ProjectDiscovery, err error) {
	if current, ok := d.projectDiscoveryContext(); !ok || current != context {
		return
	}
	wizard := d.mode.(ModeNew)
	picker := wizard.projectPicker
	picker.loading = false
	if err != nil {
		text := client.FailureText(err)
		picker.error = &text
		return
	}
	picker.entries = result.Entries
	picker.truncated = result.Truncated
	picker.selected = 0
	picker.error = nil
	// A late result must not steal focus from an edited search.
	if picker.focusResults && len(picker.entries) > 0 {
		wizard.form.Focus(WizardControlProjectResults)
	}
	picker.focusResults = false
}

func (d *DashboardState) activateProjectControl(wizard *NewWizard, id WizardControl) DashboardAction {
	picker := wizard.projectPicker
	if id == WizardControlNext && picker.githubQueryNeedsSearch() {
		id = WizardControlProjectSearch
	}
	switch id {
	case WizardControlProjectRecent:
		wizard.chooseProjectTab(d, ProjectTabRecent)
	case WizardControlProjectGithub:
		wizard.chooseProjectTab(d, ProjectTabGithub)
	case WizardControlProjectUrl:
		wizard.chooseProjectTab(d, ProjectTabUrl)
	case WizardControlProjectNew:
		wizard.chooseProjectTab(d, ProjectTabNew)
	case WizardControlProjectQuery, WizardControlProjectSearch:
		picker.load(core.ProjectDiscoveryRequestGithub{Query: strings.TrimSpace(picker.query.Value())})
		wizard.form.Focus(WizardControlProjectResults)
	case WizardControlProjectMakePrimary:
		if wizard.newBundleSelected < len(wizard.newBundleRepositories) {
			source := wizard.newBundleRepositories[wizard.newBundleSelected]
			wizard.newBundleRepositories = slices.Delete(wizard.newBundleRepositories, wizard.newBundleSelected, wizard.newBundleSelected+1)
			wizard.newBundleRepositories = slices.Insert(wizard.newBundleRepositories, 0, source)
			wizard.newBundleSelected = 0
		}
	case WizardControlProjectRetry:
		if picker.creationError != nil {
			return d.submitNewBundle(wizard)
		}
		if picker.request != nil {
			picker.load(picker.request)
		} else if picker.tab == ProjectTabRecent {
			picker.generation++
			picker.retryCatalog = true
			picker.pending = true
			picker.loading = true
			picker.error = nil
		}
	case WizardControlProjectResults, WizardControlNext:
		if picker.tab == ProjectTabNew {
			return d.submitNewRepository(wizard, false)
		}
		if id == WizardControlNext && len(wizard.newBundleRepositories) > 0 {
			return d.submitNewBundle(wizard)
		}
		if picker.tab == ProjectTabUrl {
			return d.submitNewBundle(wizard)
		}
		if picker.selected >= 0 && picker.selected < len(picker.entries) {
			entry := picker.entries[picker.selected]
			if picker.multiple {
				if index := slices.Index(wizard.newBundleRepositories, entry.Source); index >= 0 {
					wizard.newBundleRepositories = slices.Delete(wizard.newBundleRepositories, index, index+1)
				} else {
					wizard.newBundleRepositories = append(wizard.newBundleRepositories, entry.Source)
				}
				wizard.newBundleSelected = max(len(wizard.newBundleRepositories)-1, 0)
			} else {
				wizard.newBundleSource.SetValue(entry.Source)
				return d.submitNewBundle(wizard)
			}
		}
	default:
	}
	d.mode = ModeNew{wizard}
	return DashboardActionNone{}
}

func renderProjectPicker(frame *chat.Frame, area uv.Rectangle, wizard *NewWizard, form *chat.Dialog[WizardControl], surfaces *chat.FrameSurfaces) {
	picker := wizard.projectPicker
	popup := wizardModal(frame, surfaces, area)
	layout := wizardLayout(popup, wizardStepRows)
	ready := !wizard.creatingProject()
	title := dismissibleModalTitle(&form.Form, popup, l10n.T("Choose a project"), chat.Title(true), ready)
	var descriptionText string
	switch picker.tab {
	case ProjectTabRecent:
		descriptionText = l10n.T("Pick up a recent project, or find another on GitHub or by URL or path.")
	case ProjectTabGithub:
		descriptionText = l10n.T("Your GitHub repositories. Search by name or owner/repository.")
	case ProjectTabNew:
		descriptionText = l10n.T("Creates a GitHub repository with a README and uses it. Write owner/name for an organization.")
	default:
		descriptionText = l10n.T("Git URL, GitHub owner/repo, or local path. HTTP credentials are removed.")
	}
	description := chat.WrapLines([]chat.Line{chat.StyledLine(descriptionText, chat.Muted())}, layout.Body.Dx())
	inputRow := len(description) + 3
	listRow := inputRow
	switch picker.tab {
	case ProjectTabRecent:
	case ProjectTabGithub:
		listRow = inputRow + 4
	case ProjectTabUrl:
		listRow = inputRow + 2
	case ProjectTabNew:
		listRow = inputRow + newRepositoryRows + 1
	}
	errorText := picker.creationError
	if errorText == nil {
		errorText = picker.error
	}
	var messageLines []chat.Line
	switch {
	case picker.loading:
		messageLines = []chat.Line{chat.RawLine(l10n.T("Loading projects…"))}
	case errorText != nil:
		messageLines = dialogsMessageLines(*errorText, chat.Style{})
	case len(picker.entries) == 0 && picker.tab != ProjectTabUrl && picker.tab != ProjectTabNew:
		empty := l10n.T("No projects found.")
		switch picker.tab {
		case ProjectTabRecent:
			empty = l10n.T("No recent projects yet. Choose GitHub or URL or path above to get started.")
		case ProjectTabGithub:
			empty = l10n.T("No matching repositories. Try another search or paste a repository URL.")
		default:
		}
		messageLines = []chat.Line{chat.RawLine(empty)}
	}
	message := chat.WrapLines(messageLines, layout.Body.Dx())
	listHeight := 0
	switch {
	case len(message) > 0:
		listHeight = len(message)
	case picker.tab == ProjectTabUrl || picker.tab == ProjectTabNew:
		listHeight = 0
	default:
		listHeight = min(max(len(picker.entries), 1), 5)
	}
	boolRows := func(value bool) int {
		if value {
			return 1
		}
		return 0
	}
	retryRow := listRow + listHeight + 1
	var statusLines []chat.Line
	switch {
	case wizard.creatingProject():
		statusLines = []chat.Line{chat.StyledLine(l10n.T("Preparing project…"), chat.Muted())}
	case picker.truncated:
		statusLines = []chat.Line{chat.StyledLine(l10n.T("Showing the first matches. Search or browse further to narrow the list."), chat.Muted())}
	}
	status := chat.WrapLines(statusLines, layout.Body.Dx())
	statusRow := listRow + listHeight + boolRows(listHeight > 0)
	offersExisting := picker.tab == ProjectTabNew && wizard.offersExisting()
	if errorText != nil || offersExisting {
		statusRow = retryRow + 2
	}
	multipleRow := statusRow
	if len(status) > 0 {
		multipleRow += len(status) + 1
	}
	basketRow := multipleRow + 2
	basketHeight := min(len(wizard.newBundleRepositories), 3)
	repoActionsRow := basketRow + basketHeight + boolRows(basketHeight > 0)
	height := multipleRow + 1
	if picker.multiple {
		height = repoActionsRow + 1
	}
	if picker.tab == ProjectTabNew {
		height = multipleRow
	}
	var focusedRow *int
	if focused, ok := form.Focused(); ok {
		row := -1
		switch focused {
		case WizardControlProjectRecent, WizardControlProjectGithub, WizardControlProjectUrl, WizardControlProjectNew:
			row = 0
		case WizardControlProjectQuery, WizardControlNewBundleSource, WizardControlNewRepositoryName:
			row = inputRow
		case WizardControlNewRepositoryPublic:
			row = inputRow + newRepositoryRows - 1
		case WizardControlNewRepositoryUseExisting:
			row = retryRow
		case WizardControlProjectSearch:
			row = inputRow + 2
		case WizardControlProjectResults:
			row = listRow + max(listHeight-1, 0)
		case WizardControlProjectRetry:
			row = retryRow
		case WizardControlProjectMultiple:
			row = multipleRow
		case WizardControlNewBundleRepositories:
			row = basketRow + max(basketHeight-1, 0)
		case WizardControlAdd, WizardControlProjectMakePrimary, WizardControlNewBundleRemove:
			row = repoActionsRow
		default:
		}
		if row >= 0 {
			focusedRow = &row
		}
	}
	var focusedBlock *chat.RowRange
	if focusedRow != nil {
		focusedBlock = &chat.RowRange{Start: *focusedRow, End: *focusedRow + 1}
	}
	viewport := renderScrollingModal(frame, form, popup, chat.Modal().WithTitle(title), layout.Body, height, focusedBlock)
	row := func(start int) uv.Rectangle { return viewport.Row(start, 1) }
	tabs := []struct {
		id    WizardControl
		label string
		tab   ProjectTab
	}{
		{WizardControlProjectRecent, l10n.Tc("project source", "Recent"), ProjectTabRecent},
		{WizardControlProjectGithub, "GitHub", ProjectTabGithub},
		{WizardControlProjectUrl, l10n.T("URL or Path"), ProjectTabUrl},
		{WizardControlProjectNew, l10n.Tc("project source", "New"), ProjectTabNew},
	}
	var actions []chat.ButtonSpec[WizardControl]
	for _, tab := range tabs {
		label := tab.label
		if tab.tab == picker.tab {
			marker := "●"
			if chat.ASCII() {
				marker = "*"
			}
			label = marker + label
		}
		actions = append(actions, chat.ButtonSpec[WizardControl]{ID: tab.id, Label: label, Enabled: ready && (tab.tab != ProjectTabNew || !picker.multiple)})
	}
	form.RenderActions(frame, row(0), actions)
	// Render wrapped text one row at a time so partial viewport clipping
	// keeps the text and control geometry on the same rows.
	for index, line := range description {
		frame.RenderWidget(chat.NewParagraph(chat.TextFrom(line)), row(2+index))
	}
	switch picker.tab {
	case ProjectTabGithub:
		chat.PathFieldRenderWithin(frame, layout.Body, row(inputRow), &picker.query, &form.Form, WizardControlProjectQuery)
		form.RenderActions(frame, row(inputRow+2), []chat.ButtonSpec[WizardControl]{
			{ID: WizardControlProjectSearch, Label: l10n.T("Search"), Enabled: ready},
		})
	case ProjectTabUrl:
		chat.PathFieldRenderWithin(frame, layout.Body, row(inputRow), &wizard.newBundleSource, &form.Form, WizardControlNewBundleSource)
	case ProjectTabNew:
		wizard.newRepository.render(frame, layout.Body, row, inputRow, form, ready)
	case ProjectTabRecent:
	}
	listArea := viewport.Row(listRow, listHeight)
	if len(message) > 0 {
		for index, line := range message {
			frame.RenderWidget(chat.NewParagraph(chat.TextFrom(line)), row(listRow+index))
		}
	} else if picker.tab == ProjectTabRecent || picker.tab == ProjectTabGithub {
		rows := make([]chat.Line, 0, len(picker.entries))
		for _, entry := range picker.entries {
			marker := " "
			switch {
			case entry.Kind == core.ProjectEntryKindDirectory:
				marker = "▸"
				if chat.ASCII() {
					marker = ">"
				}
			case slices.Contains(wizard.newBundleRepositories, entry.Source):
				marker = "✓"
				if chat.ASCII() {
					marker = "+"
				}
			}
			rows = append(rows, chat.LineFrom(
				chat.RawSpan(fmt.Sprintf("%s %s  ", marker, entry.Name)),
				chat.StyledSpan(entry.Description, chat.Muted()),
			))
		}
		chat.ChoiceListRender(frame, listArea, rows, picker.selected, picker.identity(), &form.Form, WizardControlProjectResults)
	}
	if offersExisting {
		form.RenderActions(frame, row(retryRow), useExistingRepositoryAction(ready))
	} else if picker.tab != ProjectTabNew && errorText != nil {
		form.RenderActions(frame, row(retryRow), []chat.ButtonSpec[WizardControl]{
			{ID: WizardControlProjectRetry, Label: l10n.T("Retry"), Enabled: ready},
		})
	}
	for index, line := range status {
		frame.RenderWidget(chat.NewParagraph(chat.TextFrom(line)), row(statusRow+index))
	}
	if picker.tab != ProjectTabNew {
		chat.CheckboxRender(frame, row(multipleRow), l10n.T("Use several repositories together"), picker.multiple, ready, &form.Form, WizardControlProjectMultiple)
	}
	if picker.multiple {
		// Both roles take the wider one's width, so the sources line up.
		mainRole, alsoRole := l10n.Tc("repository role", "Main"), l10n.Tc("repository role", "Also")
		roleWidth := max(chat.RawLine(mainRole).Width(), chat.RawLine(alsoRole).Width())
		rows := make([]chat.Line, 0, len(wizard.newBundleRepositories))
		for index, source := range wizard.newBundleRepositories {
			role := alsoRole
			if index == 0 {
				role = mainRole
			}
			padding := strings.Repeat(" ", max(roleWidth-chat.RawLine(role).Width(), 0))
			rows = append(rows, chat.RawLine(fmt.Sprintf("%s%s  %s", role, padding, source)))
		}
		chat.ChoiceListRender(frame, viewport.Row(basketRow, basketHeight), rows, wizard.newBundleSelected, chat.ListKeys(wizard.newBundleRepositories...), &form.Form, WizardControlNewBundleRepositories)
		form.RenderActions(frame, row(repoActionsRow), []chat.ButtonSpec[WizardControl]{
			{
				ID:      WizardControlAdd,
				Label:   l10n.T("Add repository"),
				Enabled: ready && picker.tab == ProjectTabUrl && strings.TrimSpace(wizard.newBundleSource.Value()) != "",
			},
			{ID: WizardControlProjectMakePrimary, Label: l10n.T("Make main"), Enabled: ready && len(wizard.newBundleRepositories) > 1},
			{ID: WizardControlNewBundleRemove, Label: l10n.T("Remove"), Enabled: ready && len(wizard.newBundleRepositories) > 0},
		})
	}
	useLabel := l10n.T("Use project")
	switch {
	case wizard.creatingProject():
		useLabel = l10n.T("Preparing…")
	case picker.tab == ProjectTabNew:
		useLabel = l10n.T("Create project")
	case picker.multiple && len(wizard.newBundleRepositories) > 0:
		count := len(wizard.newBundleRepositories)
		useLabel = l10n.Count(count, "Use %d repository", "Use %d repositories", count)
	}
	form.RenderActions(frame, layout.Actions, []chat.ButtonSpec[WizardControl]{
		{ID: WizardControlBack, Label: l10n.T("Back"), Enabled: ready},
		{ID: WizardControlCancel, Label: l10n.T("Cancel"), Enabled: ready},
		{ID: WizardControlNext, Label: useLabel, Enabled: ready && wizard.projectCanUse()},
	})
	wizard.declareProjectControls(form)
}

func (p *ProjectPicker) identity() chat.ListIdentity {
	return chat.ListKeysOf(p.entries, func(e core.ProjectEntry) string { return fmt.Sprintf("%d:%s", p.tab, e.Source) })
}
