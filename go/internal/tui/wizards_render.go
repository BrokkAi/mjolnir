// Port of mj-tui/src/wizards/render.rs.
//
// Drawing for the new-session and resume/move wizards: their picker steps,
// project and mount steps, and the review step both share.

package tui

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	uv "github.com/charmbracelet/ultraviolet"

	"github.com/BrokkAi/mjolnir/go/internal/chat"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// targetIsSized says whether the target step sets a size for target:
// containers get CPU and memory, EC2 an instance type. Other targets run with
// what the host has.
func targetIsSized(target core.TargetTemplate) bool {
	if core.IsContainerTarget(target) {
		return true
	}
	_, ec2 := target.(core.TargetTemplateAwsEc2)
	return ec2
}

// targetStepChoices is the target step's table and the help lines under it,
// shared by New session and Resume/Move so their rows match, with the
// selected row. A row carries a short status; the full reason a target is
// unavailable goes under the table, where it wraps instead of being cut off.
// sizingError is nil when sizing succeeded.
func targetStepChoices[W WizardDraft](dashboard *DashboardState, wizard W, sizingError *string) ([]PickerChoice, []chat.Line, int) {
	warning := chat.Style{}.Foreground(chat.ThemePalette().Warning)
	var help []chat.Line
	// Only what is there is listed; what is not is named under the table.
	targetID := wizard.TargetID(dashboard)
	selectedRow := dashboard.targetRow(targetID)
	config := dashboard.config.Get()
	size := dashboard.wizardSize(wizard)
	var rows []PickerChoice
	for _, id := range dashboard.offeredTargets() {
		target := config.Targets[id]
		selected := id == targetID
		rejection, rejected := wizard.TargetRejection(dashboard, id)
		cpu, memory := "—", "—"
		if size != nil && selected && targetIsSized(target) {
			cpu = strconv.FormatUint(core.AllocationCpus(size), 10)
			memory = memoryGibText(core.AllocationMemory(size))
		}
		status := pickerCellBlank()
		switch {
		case rejected:
			status = pickerCellStyled(l10n.T("unavailable"), warning)
		case selected && sizingError != nil:
			status = pickerCellStyled(l10n.T("sizing failed"), warning)
		}
		// A row this draft cannot use cannot be selected, so each one's
		// reason is listed under the table rather than only the selected
		// row's.
		if rejected {
			help = append(help, dialogsMessageLines(l10n.F("%s: %s", id, rejection), warning)...)
		}
		if selected {
			if core.IsContainerTarget(target) {
				if capacity := dashboard.hostContainerCapacity(id); capacity != nil {
					remaining := l10n.T("RAM left unavailable (live container sizing unknown)")
					if capacity.Complete {
						remaining = l10n.Count(
							capacity.Remaining.Cpus,
							"%d CPU · %s GiB RAM left",
							"%d CPUs · %s GiB RAM left",
							capacity.Remaining.Cpus,
							capacityGibText(capacity.Remaining.MemoryBytes),
						)
					}
					help = append(help, chat.StyledLine(
						l10n.Count(
							capacity.Total.Cpus,
							"Host: %d CPU · %s GiB RAM · committed; %s",
							"Host: %d CPUs · %s GiB RAM · committed; %s",
							capacity.Total.Cpus,
							capacityGibText(capacity.Total.MemoryBytes),
							remaining,
						),
						chat.Muted(),
					))
				} else if dashboard.hostLimits(id) == nil {
					help = append(help, chat.StyledLine(
						l10n.T("Host totals unavailable; resource limits cannot be checked."),
						warning,
					))
				}
				if message := dashboard.wizardSizeWarning(wizard, size); message != "" && !rejected {
					help = append(help, chat.StyledLine(message, warning))
				}
			}
			if core.IsContainerTarget(target) && !rejected && !wizard.ResourceEditor().edited && dashboard.projectMayChangeSize(wizard) {
				help = append(help, chat.StyledLine(projectSizeNote(), chat.Muted()))
			}
			if sizingError != nil && !rejected {
				help = append(help, dialogsMessageLines(l10n.F("Sizing: %s", *sizingError), warning)...)
			}
		}
		row := pickerChoiceTable([]PickerCell{
			pickerCellBlank(),
			pickerCellText(id),
			pickerCellText(targetLabel(target)),
			pickerCellText(cpu),
			pickerCellText(memory),
			status,
		})
		if rejected {
			row = row.intoDisabled()
		}
		rows = append(rows, row)
	}
	// What is not there has no row, so it is named here with the reason,
	// rather than missing from the list without a word.
	for _, line := range dashboard.missingTargetLines() {
		style := warning
		if line.Routine {
			style = chat.Muted()
		}
		help = append(help, chat.StyledLine(line.Text, style))
	}
	// A standard runtime whose engine was never installed is left out
	// without a line of its own, which is right for one of two engines and
	// wrong for all of them: then nothing here says a container is possible.
	if dashboard.noContainerEngineHere() {
		help = append(help, chat.StyledLine(
			// Mjolnir adds a container runtime itself once an engine is
			// there.
			l10n.T("No container engine was found on this computer. Install Podman or Docker to run sessions in a container here; its runtime is then listed."),
			chat.Muted(),
		))
	}
	return targetTable(rows), help, selectedRow
}

// targetStepActions is the actions before Next on the target step, in New
// session and in Resume and Move alike, and on the step that stands in for
// a skipped one (addMachineNote). The table lists only where a session can
// run today; Add machine… is how another computer gets onto it.
func targetStepActions() []chat.ButtonSpec[WizardControl] {
	return []chat.ButtonSpec[WizardControl]{
		{ID: WizardControlAddMachine, Label: l10n.T("Add machine…"), Enabled: true},
	}
}

// missingProfileHelp is the lines under a profile list naming each enabled
// profile it leaves out and why.
func missingProfileHelp(dashboard *DashboardState) []chat.Line {
	warning := chat.Style{}.Foreground(chat.ThemePalette().Warning)
	missing := dashboard.missingProfileLines()
	lines := make([]chat.Line, 0, len(missing))
	for _, line := range missing {
		lines = append(lines, dialogsMessageLines(line, warning)...)
	}
	return lines
}

func newWizardProfileRows(dashboard *DashboardState, wizard *profilePicker, sessionHarness ...core.HarnessKind) []PickerChoice {
	expandedProviders := wizard.effectiveExpandedProviders(dashboard)
	items := wizard.items(dashboard, expandedProviders)
	predictedCells := func(id string, predicted bool) (PickerCell, PickerCell, PickerCell) {
		if !predicted {
			return pickerCellStyled(chat.ThemeGlyphs().None, chat.Muted()), pickerCellBlank(), pickerCellBlank()
		}
		weekly, fiveHour := dashboard.profileQuotaCells(id)
		return pickerCellText(id), weekly, fiveHour
	}
	var rows []PickerChoice
	for _, item := range items {
		switch item := item.(type) {
		case ProfilePickerItemAuto:
			profileCell, weekly, fiveHour := predictedCells(dashboard.predictedAutoPrimaryProfile())
			rows = append(rows, pickerChoiceTable([]PickerCell{
				pickerCellBlank(),
				pickerCellText(l10n.T("Auto")),
				profileCell,
				weekly,
				fiveHour,
			}))
		case ProfilePickerItemProvider:
			_, expanded := expandedProviders[item.Provider]
			arrow := "▸"
			switch {
			case expanded:
				arrow = chat.ThemeGlyphs().Dropdown
			case chat.ASCII():
				arrow = ">"
			}
			headingStyle := chat.Style{}.Foreground(providerAccent(item.Provider)).Bold()
			var profileID string
			var predicted bool
			if !expanded && wizard.effectiveFocusedProvider(dashboard) == nil &&
				wizard.providerOfChoice(dashboard) == item.Provider {
				profileID, predicted = wizard.profile.ID, !wizard.profile.AutoPrimary
			} else if wizard.moveSessionID != "" {
				profileID, predicted = dashboard.predictedProfileForCandidates(item.Candidates)
			} else {
				profileID, predicted = dashboard.predictedProviderProfile(item.Provider)
			}
			profileCell, weekly, fiveHour := predictedCells(profileID, predicted)
			choice := pickerChoiceTable([]PickerCell{pickerCellBlank(), pickerCellStyled(arrow+" "+strings.ToUpper(item.Provider.DisplayName()), headingStyle), profileCell, weekly, fiveHour})
			if wizard.moveSessionID != "" && (item.Unavailable || len(item.Candidates) == 0) {
				choice = choice.withNote(l10n.T("(unavailable)"))
			}
			rows = append(rows, choice)
		case ProfilePickerItemProfile:
			choice := dashboard.newWizardProfileChoice(item.ID)
			if item.Unavailable {
				choice = choice.withNote(l10n.T("(unavailable)"))
			}
			if profile, ok := dashboard.config.Get().Profiles[item.ID]; ok && len(sessionHarness) > 0 && profile.Kind != sessionHarness[0] {
				choice = choice.withNote(l10n.T("(lossy: text-only transcript)"))
			}
			rows = append(rows, choice)
		}
	}
	return newWizardProfileTable(rows)
}

func stepInitial(step WizardStep) WizardControl {
	switch step {
	case WizardStepProfile:
		return WizardControlProfileList
	case WizardStepTarget:
		return WizardControlTargetList
	case WizardStepBundle:
		return WizardControlBundleList
	case WizardStepProjectDirectory:
		return WizardControlProjectDirectory
	case WizardStepNewBundle:
		return WizardControlProjectResults
	case WizardStepMounts:
		return WizardControlMountSource
	default:
		// Review and Launching.
		return WizardControlSubmit
	}
}

// launchDirectoryChosen says whether the wizard's project is the repository
// `mj` was started in, which the project step fills in without being asked.
func launchDirectoryChosen(dashboard *DashboardState, wizard *NewWizard) bool {
	launch := dashboard.launchProjectDirectory
	if launch == nil {
		return false
	}
	// Rust compares Paths, component by component.
	return filepath.Clean(strings.TrimSpace(wizard.projectDirectory.Value())) == filepath.Clean(*launch)
}

// targetStepHidden says whether the wizard's title leaves the target step out
// of its step numbers. On the profile step this is a forecast of whether
// Next there would pass the target step.
func targetStepHidden[W WizardDraft](dashboard *DashboardState, wizard W) bool {
	if wizard.Step() == WizardStepProfile {
		_, lone := dashboard.loneTarget(wizard)
		return lone
	}
	return wizard.TargetStepSkipped()
}

// stepCounter is a step's place in its wizard's title, such as `2/4`.
// position and total count every step, with the target step second; a
// hidden target step is taken out of both, and so is a review the wizard
// skips.
func stepCounter[W WizardDraft](position int, total int, targetHidden bool, wizard W) string {
	// count is Rust's usize::from(bool).
	count := func(value bool) int {
		if value {
			return 1
		}
		return 0
	}
	profileHidden := wizard.ProfileStepSkipped()
	reviewHidden := wizard.SkipsReview()
	skipped := count(profileHidden) + count(targetHidden) + count(reviewHidden)
	before := count(profileHidden && position > 1) + count(targetHidden && position > 2)
	return fmt.Sprintf("%d/%d", position-before, total-skipped)
}

// A step needs room for a control, a gap (or size option) and text.
// Below that, trade both blank margins for scrolling space.
const wizardStepRows = 3

func wizardLayout(popup uv.Rectangle, minRows int) chat.DialogLayout {
	layout := chat.DialogShellLayout(chat.DialogShellPaddedInner(popup), 1)
	if layout.Body.Dy() < minRows {
		return chat.DialogShellLayout(chat.RectInner(popup, chat.Margin{Horizontal: 2, Vertical: 1}), 0)
	}
	return layout
}

// renderLaunching draws the step a submitted wizard waits on; err is the
// failure that stopped the launch, nil while prerequisites are checked.
func renderLaunching(frame *chat.Frame, area uv.Rectangle, form *chat.Dialog[WizardControl], surfaces *chat.FrameSurfaces, title string, err *string) {
	popup := wizardModal(frame, surfaces, area)
	lines := []chat.Line{chat.RawLine(l10n.T("Checking prerequisites…"))}
	if err != nil {
		lines = dialogsMessageLines(*err, chat.Style{})
	}
	text := dialogsParagraph(lines).WithWrap(chat.Wrap{Trim: false})
	rows := text.LineCount(max(chat.DialogShellPaddedInner(popup).Dx(), 1))
	layout := wizardLayout(popup, rows)
	titleLine := dismissibleModalTitle(&form.Form, popup, title, chat.Title(true), true)
	viewport := renderScrollingModal(frame, form, popup, chat.Modal().WithTitle(titleLine), layout.Body, rows, nil)
	renderViewportText(frame, viewport, text, 0, rows)
	buttons := []chat.ButtonSpec[WizardControl]{{ID: WizardControlCancel, Label: l10n.T("Cancel"), Enabled: true}}
	if err != nil {
		buttons = append(buttons, chat.ButtonSpec[WizardControl]{ID: WizardControlSubmit, Label: l10n.T("Retry"), Enabled: true})
	}
	form.RenderActions(frame, layout.Actions, buttons)
}

func beginFormFrame(form *chat.Dialog[WizardControl], initial WizardControl) {
	form.BeginFrame()
}

// wizardsLaunchError is a wizard's launch error as an optional string.
func wizardsLaunchError(message string, ok bool) *string {
	if !ok {
		return nil
	}
	return &message
}

// wizardsRecentProjectRow is one recent directory drawn on the project step: its
// index in the history, its first content row and how many rows it wraps to.
type wizardsRecentProjectRow struct {
	index, start, height int
}

func renderNewWizard(frame *chat.Frame, area uv.Rectangle, dashboard *DashboardState, wizard *NewWizard, surfaces *chat.FrameSurfaces) {
	form := &wizard.form
	// Read focus before the frame starts: BeginFrame hides last frame's
	// registrations, so IsFocused is false for a control drawn before it
	// registers again, as the recent-directory rows are.
	focusedBeforeFrame, hasFocusBeforeFrame := form.Focused()
	initial := stepInitial(wizard.step)
	beginFormFrame(form, initial)
	targetHidden := targetStepHidden(dashboard, wizard)
	config := dashboard.config.Get()
	if wizard.step == WizardStepLaunching {
		renderLaunching(frame, area, form, surfaces, l10n.T("Creating session"), wizardsLaunchError(wizard.LaunchError()))
		form.EndFrame(initial)
		return
	}
	if wizard.step == WizardStepReview {
		targetID := wizard.target
		rawProject := core.IsBareProjectTarget(config.Targets[targetID])
		title := l10n.F(" New session · %s review ", stepCounter(4, 4, targetHidden, wizard))
		bundleID := ""
		if !rawProject {
			bundleID = wizard.bundle
		}
		options, hasOptions := wizard.selectedWorktreeOptions()
		// Isolated targets always provide the workspace, so the choice only
		// exists for a bare project directory.
		var worktree *reviewWizardWorktree
		if rawProject {
			worktree = &reviewWizardWorktree{
				create:    wizard.createManagedWorktree,
				available: hasOptions && options.Available,
			}
		}
		projectLabel, project, projectNote := l10n.T("Project:"), bundleID, ""
		if !rawProject && wizard.goDirectory != "" {
			project = wizard.goDirectory
		}
		if rawProject {
			projectLabel = l10n.T("Project directory:")
			project = strings.TrimSpace(wizard.projectDirectory.Value())
			if launchDirectoryChosen(dashboard, wizard) {
				projectNote = "  " + l10n.T("(the repository mj was started in)")
			}
		}
		conflicts := dashboard.museWorkspaceConflicts(wizard)
		submitLabel := l10n.T("Create")
		reviewError := wizard.reviewError(dashboard)
		if reviewError != nil && len(conflicts) == 0 {
			submitLabel = l10n.T("Retry")
		}
		size := dashboard.wizardSize(wizard)
		var reviewNotice *string
		if rawProject {
			reviewNotice = wizard.selectedReviewNotice()
		}
		listed, fixed, addable := dashboard.reviewAttachments(wizard)
		renderReviewWizard(
			frame,
			area,
			dashboard,
			ReviewWizardView{
				worktree:                worktree,
				profileID:               wizard.selectedProfileLabel(dashboard),
				projectLabel:            projectLabel,
				project:                 project,
				projectNote:             projectNote,
				targetID:                targetID,
				allocation:              size,
				sizeNote:                dashboard.defaultSizeNote(wizard),
				sizeWarning:             dashboard.wizardSizeWarning(wizard, size),
				mountsWarnings:          dashboard.leftOutMountsWarnings(wizard),
				mounts:                  &wizard.mounts,
				attachmentsListed:       listed,
				attachmentsFixed:        fixed,
				attachmentsAddable:      addable,
				title:                   title,
				submitLabel:             submitLabel,
				conflicts:               conflicts,
				submitEnabled:           wizard.reviewSubmitEnabled(dashboard, conflicts),
				subagents:               wizard.subagents,
				checkedPlan:             wizard.checkedPlan,
				remotePreflightInFlight: wizard.remotePreflightInFlight,
				remotePreflightError:    reviewError,
				localChangesExcluded:    !rawProject,
				reviewNotice:            reviewNotice,
			},
			form,
			surfaces,
		)
		form.EndFrame(initial)
		return
	}
	if wizard.step == WizardStepProjectDirectory {
		renderNewWizardProjectDirectory(frame, area, dashboard, wizard, surfaces, focusedBeforeFrame, hasFocusBeforeFrame, targetHidden)
		form.EndFrame(initial)
		return
	}
	if wizard.step == WizardStepMounts {
		renderMountWizard(frame, area, dashboard, wizard.TargetID(dashboard), &wizard.mounts, form, l10n.T("Add attached directory"), surfaces)
		form.EndFrame(initial)
		return
	}
	if wizard.step == WizardStepNewBundle {
		renderProjectPicker(frame, area, wizard, form, surfaces)
		form.EndFrame(initial)
		return
	}
	var stepHelp []chat.Line
	var title string
	var identity chat.ListIdentity
	var choices []PickerChoice
	var selected int
	var control WizardControl
	switch wizard.step {
	case WizardStepProfile:
		title = l10n.F(" New session · %s profile ", stepCounter(1, 4, targetHidden, wizard))
		choices = newWizardProfileRows(dashboard, &wizard.profilePicker)
		selected = wizard.ProfileListSelected(dashboard)
		control = WizardControlProfileList
		identity = wizard.ProfileIdentity(dashboard)
	case WizardStepBundle:
		title = l10n.F(" New session · %s choose a project ", stepCounter(3, 4, targetHidden, wizard))
		ids := bundleIDsByRecentCreation(config, dashboard.launchRecency)
		if bundle, ok := config.Bundles[wizard.bundle]; ok {
			stepHelp = bundleDetails(wizard.bundle, &bundle, dashboard.missingProjectDirectories(&bundle))
		}
		for _, id := range ids {
			bundle := config.Bundles[id]
			summary := ""
			if len(bundle.Repositories) > 0 {
				summary = compactPath(repositorySource(&bundle.Repositories[0]))
			}
			if len(bundle.Repositories) > 1 {
				summary += "  " + l10n.F("+%d more", len(bundle.Repositories)-1)
			}
			if len(dashboard.missingProjectDirectories(&bundle)) > 0 {
				summary += "  " + l10n.T("(unavailable)")
			}
			choices = append(choices, pickerChoiceTable([]PickerCell{
				pickerCellText(id),
				pickerCellStyled(summary, chat.Muted()),
			}))
		}
		selected = wizard.bundleRow(dashboard)
		control = WizardControlBundleList
		identity = chat.ListKeys(ids...)
	case WizardStepTarget:
		var rows []PickerChoice
		rows, stepHelp, selected = targetStepChoices(dashboard, wizard, wizard.sizingError)
		title = l10n.F(" New session · %s target ", stepCounter(2, 4, targetHidden, wizard))
		choices = rows
		control = WizardControlTargetList
		identity = chat.ListKeys(dashboard.offeredTargets()...)
	default:
		panic("the review, mount, bundle and project directory steps were rendered above")
	}
	var help []chat.Line
	if wizard.step == WizardStepTarget || wizard.step == WizardStepBundle {
		help = stepHelp
	}
	if wizard.step == WizardStepBundle {
		var feedback *string
		if wizard.removingProject() {
			removing := l10n.T("Removing project…")
			feedback = &removing
		} else {
			feedback = wizard.bundleRemovalOutcome
		}
		if feedback != nil {
			// Put the outcome before repository details so a long project
			// cannot push the reason for a refused removal out of view.
			help = append(append(dialogsMessageLines(*feedback, dialogsWarningStyle()), chat.RawLine("")), help...)
		}
	}
	if wizard.step == WizardStepProfile {
		help = append(help, missingProfileHelp(dashboard)...)
	}
	nextEnabled := true
	var sideActions, moreActions []chat.ButtonSpec[WizardControl]
	var emptyHint *string
	switch wizard.step {
	case WizardStepProfile:
		nextEnabled = wizard.ProfileAdvanceEnabled(dashboard)
	case WizardStepTarget:
		nextEnabled = targetAdvanceEnabled(dashboard, wizard)
		moreActions = targetStepActions()
	case WizardStepBundle:
		// Without a bundle there is nothing to review; the pinned action is
		// the only way forward.
		nextEnabled = len(config.Bundles) > 0
		sideActions = []chat.ButtonSpec[WizardControl]{
			{ID: WizardControlAdd, Label: l10n.T("Add…"), Enabled: true},
			{ID: WizardControlRemoveBundle, Label: l10n.T("Remove"), Enabled: len(config.Bundles) > 0},
		}
		if len(config.Bundles) == 0 {
			hint := l10n.T("Choose a project to get started.")
			emptyHint = &hint
		}
	default:
	}
	renderPicker(
		frame,
		area,
		title,
		choices,
		help,
		PickerNavigation{
			identity:    identity,
			resources:   targetResources(dashboard, wizard),
			hasBack:     wizard.HasBack(),
			selected:    selected,
			control:     control,
			nextEnabled: nextEnabled,
			sideActions: sideActions,
			moreActions: moreActions,
			emptyHint:   emptyHint,
		},
		form,
		surfaces,
	)
	form.EndFrame(control)
}

// renderNewWizardProjectDirectory draws the new-session wizard's project
// directory step (the ProjectDirectory arm of Rust's render_new_wizard).
func renderNewWizardProjectDirectory(
	frame *chat.Frame,
	area uv.Rectangle,
	dashboard *DashboardState,
	wizard *NewWizard,
	surfaces *chat.FrameSurfaces,
	focusedBeforeFrame WizardControl,
	hasFocusBeforeFrame bool,
	targetHidden bool,
) {
	form := &wizard.form
	config := dashboard.config.Get()
	targetID := wizard.target
	_, local := config.Targets[targetID].(core.TargetTemplateLocalBare)
	popup := wizardModal(frame, surfaces, area)
	width := max(popup.Dx()-4, 0)
	layout := wizardLayout(popup, wizardStepRows)
	introText := l10n.T("Absolute project directory on the remote machine:")
	if local {
		introText = l10n.T("Absolute project directory on this machine:")
	}
	intro := chat.WrapLines([]chat.Line{chat.RawLine(introText)}, width)
	fieldRow := len(intro) + 1
	// The new-repository choice sits between the folder and what is said
	// about it: a checkbox, and the repository's own rows while it is ticked.
	ready := !wizard.creatingProject()
	choiceRow := fieldRow + 2
	// Avoid scrolling from one blank screen to another around an empty field.
	if layout.Body.Dy() < wizardStepRows {
		choiceRow = fieldRow + 1
	}
	nameRow := choiceRow + 3
	existingRow := nameRow + newRepositoryRows + 1
	detailsRow := choiceRow + 1
	if wizard.newRepository.enabled {
		detailsRow = nameRow + newRepositoryRows
		if wizard.offersExisting() {
			detailsRow = existingRow + 1
		}
	}
	details := []chat.Line{chat.RawLine("")}

	if wizard.creatingProject() {
		details = append(details, chat.StyledLine(l10n.T("Creating project…"), chat.Muted()), chat.RawLine(""))
	}
	if wizard.projectDirectoryError != nil {
		details = append(details, chat.WrapLines(dialogsMessageLines(
			l10n.F("Error: %s", *wizard.projectDirectoryError),
			chat.Style{}.Foreground(chat.ThemePalette().Error),
		), width)...)
		details = append(details, chat.RawLine(""))
	}
	if local && launchDirectoryChosen(dashboard, wizard) {
		details = append(details, chat.WrapLines([]chat.Line{chat.StyledLine(
			l10n.T("Filled in with the repository mj was started in."),
			chat.Style{}.Foreground(chat.ThemePalette().Warning),
		)}, width)...)
		details = append(details, chat.RawLine(""))
	}
	var recentRows []wizardsRecentProjectRow
	if len(wizard.projectHistory) > 0 {
		details = append(details, chat.StyledLine(l10n.T("Recent on this host:"), chat.Muted()), chat.RawLine(""))
		for index, directory := range wizard.projectHistory[:min(len(wizard.projectHistory), 5)] {
			start := detailsRow + len(details)
			marker := " "
			if index == wizard.projectHistoryIndex {
				marker = "›"
			}
			style := chat.Muted()
			switch {
			case hasFocusBeforeFrame && focusedBeforeFrame == WizardControlRecentProject(index):
				style = chat.Selection(true)
			case index == wizard.projectHistoryIndex:
				style = chat.Style{}.Foreground(chat.ThemePalette().Text)
			}
			rows := chat.WrapLines([]chat.Line{chat.StyledLine(marker+" "+directory, style)}, width)
			recentRows = append(recentRows, wizardsRecentProjectRow{index: index, start: start, height: len(rows)})
			details = append(details, rows...)
		}
	}
	// The target step was skipped, so this is where the draft says where it
	// runs and that it could run somewhere else.
	addMachineNote, addMachine := dashboard.addMachineNote(wizard)
	if addMachine {
		if len(details) > 0 && details[len(details)-1].Width() != 0 {
			details = append(details, chat.RawLine(""))
		}
		details = append(details, chat.WrapLines([]chat.Line{chat.StyledLine(addMachineNote, chat.Muted())}, width)...)
	}
	for len(details) > 0 && details[len(details)-1].Width() == 0 {
		details = details[:len(details)-1]
	}
	height := max(detailsRow+len(details), fieldRow+1+chat.PathFieldPopupRows(&wizard.projectDirectory))
	focusedRow := &chat.RowRange{Start: fieldRow, End: fieldRow + 1}
	if hasFocusBeforeFrame {
		focusRow := func(row int) { focusedRow = &chat.RowRange{Start: row, End: row + 1} }
		switch focusedBeforeFrame {
		case WizardControlNewRepository:
			focusRow(choiceRow)
		case WizardControlNewRepositoryName:
			focusRow(nameRow)
		case WizardControlNewRepositoryPublic:
			focusRow(nameRow + newRepositoryRows - 1)
		case WizardControlNewRepositoryUseExisting:
			focusRow(existingRow)
		default:
		}
		if index, recent := focusedBeforeFrame.RecentProjectIndex(); recent {
			focusedRow = nil
			for _, row := range recentRows {
				if row.index == index {
					focusedRow = &chat.RowRange{Start: row.start, End: row.start + row.height}
					break
				}
			}
		}
	}
	titleText := l10n.F("New session · %s remote project", stepCounter(3, 4, targetHidden, wizard))
	if local {
		titleText = l10n.F("New session · %s local project", stepCounter(3, 4, targetHidden, wizard))
	}
	title := dismissibleModalTitle(
		&form.Form,
		popup,
		titleText,
		chat.Title(true),
		true,
	)
	viewport := renderScrollingModal(frame, form, popup, chat.Modal().WithTitle(title), layout.Body, height, focusedRow)
	for index, line := range intro {
		frame.RenderWidget(dialogsParagraph([]chat.Line{line}), viewport.Row(index, 1))
	}
	for index, line := range details {
		frame.RenderWidget(dialogsParagraph([]chat.Line{line}), viewport.Row(detailsRow+index, 1))
	}
	for _, row := range recentRows {
		form.Register(WizardControlRecentProject(row.index), chat.ControlKindButton{Identity: chat.ListKeys(wizard.projectHistory[row.index])}, viewport.Row(row.start, row.height), true)
	}
	row := func(start int) uv.Rectangle { return viewport.Row(start, 1) }
	chat.CheckboxRender(frame, row(choiceRow), l10n.T("Create a new GitHub repository here"), wizard.newRepository.enabled, ready, &form.Form, WizardControlNewRepository)
	if wizard.newRepository.enabled {
		frame.RenderWidget(dialogsParagraph([]chat.Line{chat.StyledLine(
			l10n.T("Repository name or owner/name; empty uses the folder's name:"), chat.Muted(),
		)}), row(nameRow-1))
		wizard.newRepository.render(frame, layout.Body, row, nameRow, form, ready)
		if wizard.offersExisting() {
			form.RenderActions(frame, row(existingRow), useExistingRepositoryAction(ready))
		}
	}
	chat.PathFieldRenderWithin(
		frame,
		layout.Body,
		viewport.Row(fieldRow, 1),
		&wizard.projectDirectory,
		&form.Form,
		WizardControlProjectDirectory,
	)
	form.SetFieldUsesVerticalKeys(WizardControlProjectDirectory, len(wizard.projectHistory) > 0)
	buttons := []chat.ButtonSpec[WizardControl]{{ID: WizardControlCancel, Label: l10n.T("Cancel"), Enabled: true}}
	if wizard.HasBack() {
		buttons = append(buttons, chat.ButtonSpec[WizardControl]{ID: WizardControlBack, Label: l10n.T("Back"), Enabled: true})
	}
	if addMachine {
		buttons = append(buttons, targetStepActions()...)
	}
	next := l10n.T("Next")
	if wizard.SkipsReview() {
		next = l10n.T("Create")
	}
	if wizard.newRepository.enabled {
		next = l10n.T("Create project")
	}
	buttons = append(buttons, chat.ButtonSpec[WizardControl]{ID: WizardControlNext, Label: next, Enabled: true})
	form.RenderActions(frame, layout.Actions, buttons)
}

// repositorySource is where a project repository comes from, as the user
// gave it: the GitHub name, else the local path with the home directory
// written as `~`.
func repositorySource(repository *core.ProjectRepository) string {
	if source := repository.DisplayGithub(); source != nil {
		return *source
	}
	if repository.Local == nil {
		return repository.ID
	}
	path := *repository.Local
	if home, ok := core.UserHome(); ok {
		if rest, ok := wizardsStripPathPrefix(path, home); ok {
			if rest == "" {
				return "~"
			}
			return "~/" + rest
		}
	}
	return path
}

// wizardsPathComponents is path split into its components the way Rust's
// Path::components reads it: a leading separator is the root, repeated
// separators and `.` parts after the first are dropped.
func wizardsPathComponents(path string) []string {
	var components []string
	if strings.HasPrefix(path, "/") || strings.HasPrefix(path, string(filepath.Separator)) {
		components = append(components, "/")
	}
	parts := strings.FieldsFunc(path, func(character rune) bool {
		return character == '/' || character == filepath.Separator
	})
	for index, part := range parts {
		if part == "." && (index > 0 || len(components) > 0) {
			continue
		}
		components = append(components, part)
	}
	return components
}

// wizardsStripPathPrefix is Rust's Path::strip_prefix: the rest of path after
// the components of base, false when base is not a component prefix of path.
func wizardsStripPathPrefix(path, base string) (string, bool) {
	pathComponents, baseComponents := wizardsPathComponents(path), wizardsPathComponents(base)
	if len(baseComponents) > len(pathComponents) {
		return "", false
	}
	for index, component := range baseComponents {
		if pathComponents[index] != component {
			return "", false
		}
	}
	return filepath.Join(pathComponents[len(baseComponents):]...), true
}

// projectSourceChars is the longest source a project row shows before it
// cuts the middle out.
const projectSourceChars = 40

// compactPath shortens a long source by cutting its middle: the start says
// where it lives and the end says which one it is. The details under the
// list show it whole.
func compactPath(source string) string {
	chars := []rune(source)
	if len(chars) <= projectSourceChars {
		return source
	}
	head := projectSourceChars / 3
	tail := projectSourceChars - head - 1
	return string(chars[:head]) + "…" + string(chars[len(chars)-tail:])
}

// bundleDetails is the selected project's full sources, drawn under the
// project list so a long path or a second repository is never cut off.
// missing lists the project's local directories that do not exist.
func bundleDetails(id string, bundle *core.ProjectBundle, missing []string) []chat.Line {
	count := len(bundle.Repositories)
	lines := []chat.Line{chat.StyledLine(
		l10n.Count(count, "%s · %d repository", "%s · %d repositories", id, count),
		chat.Muted(),
	)}
	multiple := len(bundle.Repositories) > 1
	for index := range bundle.Repositories {
		repository := &bundle.Repositories[index]
		lines = append(lines, chat.RawLine(""))
		primary := ""
		if multiple && repository.ID == bundle.PrimaryRepo {
			primary = "  " + l10n.T("(primary)")
		}
		lines = append(lines, chat.RawLine("  "+repositorySource(repository)+primary))
		if repository.Local != nil && slices.Contains(missing, *repository.Local) {
			lines = append(lines, chat.StyledLine(
				"  "+l10n.F("Unavailable: the directory %s does not exist.", *repository.Local),
				chat.Style{}.Foreground(chat.ThemePalette().Error),
			))
		}
	}
	return lines
}

// reviewWizardWorktree is Rust's `(bool, bool)` worktree choice of the review
// step: whether an isolated checkout is chosen, and whether one can be made.
type reviewWizardWorktree struct {
	create    bool
	available bool
}

// reviewWizardQueue is Rust's `(usize, bool)` queue line of the review step:
// how many commands are queued, and whether they are discarded.
type reviewWizardQueue struct {
	locked  bool
	count   int
	discard bool
}

// ReviewWizardView is what the review step shows, shared by New session and
// Resume/Move. Rust's borrowed Option fields are nil pointers here.
type ReviewWizardView struct {
	// worktree is the isolated-checkout choice; nil when the target always
	// provides the workspace.
	worktree  *reviewWizardWorktree
	profileID string
	// projectLabel names the project row, with its colon.
	projectLabel string
	project      string
	projectNote  string
	targetID     string
	// allocation is the chosen size; nil for none.
	allocation core.SessionResourceAllocation
	// sizeNote says where a default allocation comes from, and sizeWarning
	// that the host has no room for it; empty when there is nothing to say.
	sizeNote    string
	sizeWarning string
	// mountsWarnings name the attached directories this launch leaves out.
	mountsWarnings []string
	mounts         *MountWizard
	// attachmentsListed, attachmentsFixed and attachmentsAddable are
	// reviewAttachments.
	attachmentsListed  bool
	attachmentsFixed   bool
	attachmentsAddable bool
	title              string
	submitLabel        string
	moving             bool
	destinationLocked  bool
	preparing          bool
	preparationError   PreparationIssue
	consent            *moveConsent
	submitEnabled      bool
	activeInterruption bool
	crossHarness       bool
	// inPlaceMove is true when the prepared move keeps the environment and
	// replaces only the harness and profile, so the review must not promise a
	// fresh environment.
	inPlaceMove              bool
	containerResize          bool
	destinationChecksPending bool
	sourceUnavailable        bool
	inventoryWarning         *core.SuspendPreflightFailure
	sourceRecovery           *core.MoveRecoveryNotice
	// stoppedSubagents warns of the working sub-agents the Move stops; empty
	// when it stops none (core.MovePreparation.StoppedSubagentsWarning).
	stoppedSubagents string
	subagents        *SubagentDraft
	queue            *reviewWizardQueue
	queuedEntries    []core.QueuedPrompt
	carriedEntries   []core.MaterializedQueuedPrompt
	preparedEntries  []core.MaterializedQueuedPrompt
	// checkedPlan is the resolved network plan; nil until resolved.
	checkedPlan             *checkedRemotePlan
	remotePreflightInFlight bool
	remotePreflightError    *string
	localChangesExcluded    bool
	// conflicts is why registration would refuse the launch; while there are
	// any, they replace the prerequisite check and Create stays disabled.
	conflicts []string
	// reviewNotice is why creating this session turns its review off, when
	// it will.
	reviewNotice *string
	// addMachineNote is addMachineNote's note for this review, empty for
	// none; with it the review offers Add machine….
	addMachineNote string
	// conversion is present only when a move converts a local checkout into
	// an isolated workspace, so the review can say what travels before the
	// confirmation.
	conversion *core.RawConversionPreview
}

// wizardsContentRaw is a materialized entry's content as the raw JSON values
// core.MaterializedContentText reads.
func wizardsContentRaw(content []any) []json.RawMessage {
	raw := make([]json.RawMessage, 0, len(content))
	for _, value := range content {
		encoded, err := json.Marshal(value)
		if err != nil {
			encoded = []byte("null")
		}
		raw = append(raw, encoded)
	}
	return raw
}

func renderReviewWizard(frame *chat.Frame, area uv.Rectangle, dashboard *DashboardState, view ReviewWizardView, form *chat.Dialog[WizardControl], surfaces *chat.FrameSurfaces) {
	config := dashboard.config.Get()
	target := config.Targets[view.targetID]
	muted := chat.Muted()
	warning := chat.Style{}.Foreground(chat.ThemePalette().Warning)
	errorStyle := chat.Style{}.Foreground(chat.ThemePalette().Error)
	mutedForeground := chat.Style{}.Foreground(chat.ThemePalette().Muted)
	mounts := view.mounts
	moving := view.moving
	blank := chat.RawLine("")
	lines := []chat.Line{
		chat.LineFrom(
			chat.StyledSpan(l10n.T("Profile:")+" ", muted),
			chat.StyledSpan(view.profileID, chat.Style{}.Foreground(chat.ThemePalette().Secondary).Bold()),
		),
		chat.LineFrom(
			chat.StyledSpan(view.projectLabel+" ", muted),
			chat.StyledSpan(view.project, chat.Style{}.Foreground(chat.ThemePalette().Text).Bold()),
			chat.StyledSpan(view.projectNote, muted),
		),
		chat.LineFrom(
			chat.StyledSpan(l10n.T("Target:")+" ", muted),
			chat.StyledSpan(view.targetID, chat.Style{}.Foreground(chat.ThemePalette().Accent)),
			chat.StyledSpan(reviewTargetLabel(target), muted),
		),
		chat.LineFrom(
			chat.StyledSpan(l10n.T("Compute:")+" ", muted),
			chat.RawSpan(resourceAllocationDescription(view.allocation)),
			chat.StyledSpan(view.sizeNote, muted),
		),
	}
	if view.sizeWarning != "" {
		lines = append(lines, blank, chat.StyledLine(view.sizeWarning, warning))
	}
	for _, mountsWarning := range view.mountsWarnings {
		lines = append(lines, blank, chat.StyledLine(core.SanitizeTerminalLine(mountsWarning), warning))
	}
	if moving && view.crossHarness {
		lines = append(lines, blank, chat.StyledLine(l10n.T("Lossy: text only; tool calls + reasoning dropped."), warning))
	}
	if view.addMachineNote != "" {
		lines = append(lines, blank, chat.StyledLine(view.addMachineNote, muted))
	}
	if moving && view.sourceRecovery != nil {
		notice := l10n.F("Source host is gone. Restore from the checkpoint archive taken at %s; later work is not included.", view.sourceRecovery.CreatedAt)
		if view.sourceRecovery.LiveCheckpoint {
			notice = l10n.F("Source host is gone. Restore from the live checkpoint taken at %s; later work is not included.", view.sourceRecovery.CreatedAt)
		}
		lines = append(lines, blank, chat.StyledLine(notice, warning))
	} else if moving && view.sourceUnavailable {
		lines = append(lines, blank, chat.StyledLine(
			l10n.T("Source is unavailable; Move will recover its saved data without starting its old harness."),
			warning,
		))
	}
	if view.inventoryWarning != nil {
		lines = append(lines, blank, chat.StyledLine(view.inventoryWarning.DisplayNotice(), warning))
	}
	if moving && view.destinationChecksPending {
		lines = append(lines, blank, chat.StyledLine(core.EC2MovePreparationNotice.T(), muted))
	}
	if moving && view.containerResize {
		lines = append(lines, blank, chat.StyledLine(l10n.T("Resize the container without restarting the session."), muted))
	} else if moving && view.inPlaceMove {
		lines = append(lines, blank, chat.StyledLine(
			l10n.T("Only the harness and profile are replaced; the environment and workspace are kept."),
			muted,
		))
	}
	if moving && view.stoppedSubagents != "" {
		lines = append(lines, blank, chat.StyledLine(view.stoppedSubagents, warning))
	}
	if moving && view.activeInterruption && view.preparationError == nil {
		interruption := l10n.T("Active work will be interrupted; the session is restored into a fresh environment.")
		if view.inPlaceMove {
			interruption = l10n.T("Active work will be interrupted; the session keeps its environment.")
		}
		lines = append(lines, blank, chat.StyledLine(interruption, warning))
	}
	if conversion := view.conversion; conversion != nil && moving {
		lines = append(lines, blank, chat.RawLine(conversion.SummaryLine()), blank)
		for _, line := range conversion.WarningLines() {
			lines = append(lines, chat.StyledLine(line, warning))
		}
	}
	if moving {
		if view.preparing {
			lines = append(lines, blank, chat.StyledLine(l10n.T("Checking move destination…"), mutedForeground))
		} else if view.preparationError != nil {
			lines = append(lines, blank)
			switch issue := view.preparationError.(type) {
			case PreparationIssueFailed, PreparationIssueRecoveryHint, PreparationIssueInventory:
				lines = append(lines, dialogsMessageLines(issue.Text(), errorStyle)...)
			case PreparationIssueBlocked:
				lines = append(lines, chat.StyledLine(l10n.T("Blockers:"), errorStyle))
				lines = append(lines, suspendBlockerLines(issue.preflight.Blockers, view.consent.viewingAll)...)
			}
			if _, failedInventory := view.preparationError.(PreparationIssueInventory); !failedInventory {
				lines = append(lines,
					blank,
					chat.StyledLine(l10n.T("Press Retry to check the destination again."), mutedForeground),
				)
			}
		}
	}
	popup := wizardModal(frame, surfaces, area)
	width := max(popup.Dx()-4, 0)
	// Every checkbox in the summary, the row it is drawn on and how many rows
	// its label takes.
	var boxes []delegationCheckbox
	var rows, heights []int
	lastConsentRow := 0
	if consent := view.consent; consent != nil {
		if consent.found != nil {
			if notice, ok := consent.found.DisplayOperationsLeftBehind(); ok {
				lines = append(lines, blank, chat.StyledLine(notice, warning))
			}
		}
		for _, box := range consent.boxes() {
			lines = append(append(lines, blank), consent.lossLines(box.id)...)
			// The checkbox draws the first row of its label.
			prefixWidth := chat.RawLine(chat.CheckboxMarker(box.checked) + " ").Width()
			label := chat.WrapLines([]chat.Line{chat.RawLine(box.label)}, max(width-prefixWidth, 1))
			box.label = label[0].String()
			boxes, rows, heights = append(boxes, box), append(rows, len(lines)), append(heights, len(label))
			lines = append(lines, blank)
			for _, rest := range label[1:] {
				lines = append(lines, chat.RawLine(strings.Repeat(" ", prefixWidth)+rest.String()))
			}
			lastConsentRow = len(lines)
		}
	}
	switch {
	case len(view.conflicts) != 0:
		for _, conflict := range view.conflicts {
			lines = append(lines, blank)
			lines = append(lines, dialogsMessageLines(conflict, errorStyle)...)
		}
	case view.remotePreflightInFlight:
		lines = append(lines, blank, chat.StyledLine(l10n.T("Checking prerequisites…"), mutedForeground))
	case view.remotePreflightError != nil:
		lines = append(lines, blank)
		lines = append(lines, dialogsMessageLines(*view.remotePreflightError, errorStyle)...)
	case view.checkedPlan != nil:
		plan := l10n.T("Network clone plan:")
		if view.localChangesExcluded {
			plan = l10n.T("Network clone plan (local commits and dirty files excluded):")
		}
		lines = append(lines, blank, chat.StyledLine(plan, muted))
		for _, repository := range view.checkedPlan.repositories {
			pushes := l10n.Tc("push destinations", "none")
			if len(repository.PushURLs) > 0 {
				pushes = strings.Join(repository.PushURLs, ", ")
			}
			lines = append(lines, chat.RawLine(l10n.F(
				"  %s: fetch %s @ %s; push %s",
				repository.RepositoryID, repository.FetchURL, repository.DefaultBranch, pushes,
			)))
		}
	}
	// Rows of the controls drawn over the summary; -1 is none.
	worktreeRow := -1
	if worktree := view.worktree; worktree != nil {
		lines = append(lines, blank)
		worktreeRow = len(lines)
		lines = append(lines, blank)
		explanation := l10n.T("Use the selected directory directly.")
		if worktree.create && worktree.available {
			explanation = l10n.T("Create a separate session-owned clone on the selected or default branch.")
		}
		lines = append(lines, chat.StyledLine(explanation, muted))
	}
	if view.reviewNotice != nil {
		lines = append(lines, blank, chat.StyledLine(*view.reviewNotice, warning))
	}
	preparedLine := func(row int, entry core.MaterializedQueuedPrompt, maxWidth int) chat.Line {
		config, text := false, ""
		if k := core.CanonicalQueueKind(entry.Kind); !k.IsPrompt() {
			config, text = true, k.ConfigText()
		} else {
			text = core.SanitizeTerminalText(core.MaterializedContentText(wizardsContentRaw(entry.Content)))
		}
		flattened := strings.ReplaceAll(text, "\n", " ")
		switch {
		case strings.TrimSpace(text) == "" && config:
			text = l10n.T("[config]")
		case strings.TrimSpace(text) == "":
			text = l10n.T("[prompt]")
		case config:
			text = l10n.F("config: %s", flattened)
		default:
			text = l10n.F("prompt: %s", flattened)
		}
		text = truncateToCells(text, maxWidth, TruncateSummary)
		return chat.StyledLine(fmt.Sprintf("  %d. %s", row+1, text), mutedForeground)
	}
	if n := len(view.carriedEntries); n > 0 {
		lines = append(lines, blank, chat.RawLine(l10n.Count(n, "Always sent after the move (%d command):", "Always sent after the move (%d commands):", n)))
		for index, entry := range view.carriedEntries {
			lines = append(lines, preparedLine(index, entry, max(width-4, 0)))
		}
	}
	if view.queue != nil {
		lines = append(lines, blank, chat.RawLine(l10n.F("Queued prompts: %d", view.queue.count)))
	}
	lines = append(lines, blank)
	if view.attachmentsListed {
		lines = append(lines, chat.LineFrom(
			chat.StyledSpan(l10n.T("Attached directories:")+" ", muted),
			chat.StyledSpan(strconv.Itoa(len(mounts.mounts)), chat.Title(false)),
		), blank)
	}

	lastControlRow := max(lastConsentRow, worktreeRow+1)
	if subagents := view.subagents; subagents != nil {
		lines = append(lines, chat.StyledLine(l10n.T("Sub-agents"), muted))
		for _, box := range subagents.boxes() {
			boxes, rows, heights = append(boxes, box), append(rows, len(lines)), append(heights, 1)
			lines = append(lines, blank)
		}
		lastControlRow = len(lines)
		if reason, ok := subagents.unavailableReason(); ok && !subagents.locked {
			lines = append(lines, chat.RawLine(reason))
		}
	}
	if len(mounts.mounts) == 0 || !view.attachmentsListed {
		for len(lines) > lastControlRow && lines[len(lines)-1].Width() == 0 {
			lines = lines[:len(lines)-1]
		}
	}
	var wrapped []chat.Line
	offsets := make([]int, 0, len(lines))
	for _, line := range lines {
		offsets = append(offsets, len(wrapped))
		wrapped = append(wrapped, chat.WrapLines([]chat.Line{line}, width)...)
	}
	mapRow := func(row int) int {
		if row < 0 {
			return -1
		}
		return offsets[row]
	}
	worktreeRow = mapRow(worktreeRow)
	for i := range rows {
		rows[i] = mapRow(rows[i])
	}
	summaryHeight := min(len(wrapped), dialogsMaxU16)
	listHeight := 0
	if view.attachmentsListed {
		listHeight = len(mounts.mounts)
	}
	queueHeight := 0
	if view.queue != nil {
		queueHeight = 1 + len(view.queuedEntries) + len(view.preparedEntries)
	}
	totalHeight := summaryHeight + listHeight + queueHeight
	layout := wizardLayout(popup, wizardStepRows)
	titleLine := dismissibleModalTitle(&form.Form, popup, strings.TrimSpace(view.title), chat.Title(true), true)
	body := layout.Body
	focusedRow, focusedHeight := -1, 1
	if focused, ok := form.Focused(); ok {
		switch focused {
		case WizardControlCreateManagedWorktree:
			focusedRow = worktreeRow
		case WizardControlReviewAttachments:
			focusedRow = summaryHeight + min(mounts.selectedMount, max(len(mounts.mounts)-1, 0))
		case WizardControlDiscardQueue:
			focusedRow = summaryHeight + listHeight
		default:
			for i, box := range boxes {
				if box.id == focused {
					focusedRow, focusedHeight = rows[i], heights[i]
				}
			}
		}
	}
	var focusedBlock *chat.RowRange
	if focusedRow >= 0 {
		focusedBlock = &chat.RowRange{Start: focusedRow, End: focusedRow + focusedHeight}
	}
	viewport := renderScrollingModal(frame, form, popup, chat.Modal().WithTitle(titleLine), body, totalHeight, focusedBlock)
	for index, line := range wrapped {
		frame.RenderWidget(dialogsParagraph([]chat.Line{line}), viewport.Row(min(index, dialogsMaxU16), 1))
	}
	if worktree := view.worktree; worktree != nil && worktreeRow >= 0 {
		chat.CheckboxRender(
			frame,
			viewport.Row(worktreeRow, 1),
			l10n.T("Create isolated checkout"),
			worktree.create && worktree.available,
			worktree.available,
			&form.Form,
			WizardControlCreateManagedWorktree,
		)
	}
	for i, box := range boxes {
		chat.CheckboxRender(frame, viewport.Row(rows[i], 1), box.label, box.checked, box.enabled, &form.Form, box.id)
	}
	if view.attachmentsListed && len(mounts.mounts) > 0 {
		listArea := viewport.Row(summaryHeight, listHeight)
		rows := make([]chat.Line, 0, len(mounts.mounts))
		for _, mount := range mounts.mounts {
			rows = append(rows, chat.RawLine(fmt.Sprintf("%s → %s%s", mount.Source, mount.Destination, accessMarker(mount.Access))))
		}
		if view.attachmentsFixed {
			frame.RenderWidget(dialogsParagraph(rows), listArea)
		} else {
			chat.ChoiceListRender(frame, listArea, rows, mounts.selectedMount, mountIdentity(mounts.mounts), &form.Form, WizardControlReviewAttachments)
		}
	}
	if queue := view.queue; queue != nil {
		queueArea := viewport.Row(summaryHeight+listHeight, 1)
		var label string
		switch {
		case queue.discard && moving:
			label = l10n.Count(queue.count, "Discard %d queued command after move", "Discard %d queued commands after move", queue.count)
		case queue.discard:
			label = l10n.Count(queue.count, "Discard %d queued command on resume", "Discard %d queued commands on resume", queue.count)
		case moving:
			label = l10n.Count(queue.count, "Start %d queued command after move", "Start %d queued commands after move", queue.count)
		default:
			label = l10n.Count(queue.count, "Start %d queued command on resume", "Start %d queued commands on resume", queue.count)
		}
		chat.CheckboxRender(
			frame,
			queueArea,
			label,
			queue.discard,
			!queue.locked,
			&form.Form,
			WizardControlDiscardQueue,
		)
		entryWidth := max(body.Dx()-4, 0)
		for index, entry := range view.queuedEntries {
			text := l10n.T("[empty command]")
			if visible := core.SanitizeTerminalText(entry.Text); strings.TrimSpace(visible) != "" {
				text = strings.ReplaceAll(visible, "\n", " ")
			}
			attachmentNote := ""
			if count := len(entry.Attachments); count > 0 {
				attachmentNote = l10n.Count(count, " · %d attachment", " · %d attachments", count)
			}
			text = truncateToCells(text, entryWidth, TruncateSummary)
			frame.RenderWidget(
				dialogsParagraph([]chat.Line{chat.StyledLine(
					fmt.Sprintf("  %d. %s%s", index+1, text, attachmentNote),
					mutedForeground,
				)}),
				viewport.Row(summaryHeight+listHeight+1+index, 1),
			)
		}
		for index, entry := range view.preparedEntries {
			row := len(view.queuedEntries) + index
			frame.RenderWidget(dialogsParagraph([]chat.Line{preparedLine(row, entry, entryWidth)}),
				viewport.Row(summaryHeight+listHeight+1+row, 1),
			)
		}
	}
	_, ec2 := target.(core.TargetTemplateAwsEc2)
	buttons := []chat.ButtonSpec[WizardControl]{
		{ID: WizardControlCancel, Label: l10n.T("Cancel"), Enabled: true},
	}
	if !view.destinationLocked {
		buttons = append(buttons, chat.ButtonSpec[WizardControl]{ID: WizardControlBack, Label: l10n.T("Back"), Enabled: true})
	}
	if view.attachmentsAddable {
		buttons = append(buttons, chat.ButtonSpec[WizardControl]{ID: WizardControlAdd, Label: l10n.T("Add directory…"), Enabled: true})
	}
	if view.addMachineNote != "" {
		buttons = append(buttons, targetStepActions()...)
	}
	buttons = append(buttons, chat.ButtonSpec[WizardControl]{
		ID:    WizardControlSubmit,
		Label: view.submitLabel,
		Enabled: view.submitEnabled &&
			!view.remotePreflightInFlight &&
			(view.checkedPlan != nil || !view.localChangesExcluded || view.remotePreflightError != nil) &&
			(view.allocation != nil || !ec2),
	})
	form.RenderActions(frame, layout.Actions, buttons)
}

// accessMarker is the suffix that shows an attached directory's access mode
// in a list row.
func accessMarker(access core.MountAccess) string {
	return " · " + access.Label()
}

// accessChoices is the access modes offered for an attachment, as the shared
// rule in core.MountAccessOffered defines them.
func accessChoices(overlayUnavailable bool) []core.MountAccess {
	return core.MountAccessOffered(!overlayUnavailable)
}

func accessDescription(access core.MountAccess) string {
	switch access {
	case core.MountAccessCow:
		return l10n.T("cow · container-private copy-on-write")
	case core.MountAccessRw:
		return l10n.T("rw · writes reach the host directory")
	default:
		return l10n.T("ro · read-only")
	}
}

// accessComboKind is the form control kind for an access-mode combobox.
func accessComboKind[K comparable](combo *chat.ComboBoxState[K], choices []core.MountAccess, access core.MountAccess, id K) chat.ControlKind {
	return chat.ControlKindComboBox{
		Identity: accessIdentity(choices),
		Len:      len(choices),
		Selected: combo.Selection(id, accessIndex(choices, access)),
		Expanded: combo.IsOpen(id),
	}
}

func accessIndex(choices []core.MountAccess, access core.MountAccess) int {
	for index, choice := range choices {
		if choice == access {
			return index
		}
	}
	return 0
}

// renderAccessCombo draws the access-mode combobox for an attachment under
// edit. Screens call this once in place and, while it is open, again after
// everything else so the popup stays on top.
func renderAccessCombo[K comparable](frame *chat.Frame, bounds uv.Rectangle, field uv.Rectangle, access core.MountAccess, choices []core.MountAccess, combo *chat.ComboBoxState[K], expanded bool, form *chat.Form[K], id K) {
	selected := combo.Selection(id, accessIndex(choices, access))
	// ComboBoxRender adds the dropdown glyph itself.
	value := ""
	if selected >= 0 && selected < len(choices) {
		value = accessDescription(choices[selected])
	}
	options := make([]chat.Line, 0, len(choices))
	for _, choice := range choices {
		options = append(options, chat.RawLine(accessDescription(choice)))
	}
	chat.ComboBoxRender(frame, bounds, field, value, options, selected, accessIdentity(choices), expanded, true, l10n.T(" Access "),
		chat.PopupSideBelow, chat.ComboBoxDefaultMaxVisibleRows, form, id)
}

// renderMountWizard draws the attached-directories step. Domain mount data,
// navigation, and the shared form are separate inputs.
func renderMountWizard(frame *chat.Frame, area uv.Rectangle, dashboard *DashboardState, targetID string, mounts *MountWizard, form *chat.Dialog[WizardControl], title string, surfaces *chat.FrameSurfaces) {
	config := dashboard.config.Get()
	target, ok := config.Targets[targetID]
	if !ok {
		panic("selected target is present in config")
	}
	var protection string
	switch target.(type) {
	case core.TargetTemplateAppleContainer, core.TargetTemplateSshAppleContainer:
		protection = l10n.T("Apple container mounts copy-on-write attachments read-only. Read-write is available.")
	case core.TargetTemplateLocalPodman, core.TargetTemplateSshPodman:
		protection = l10n.T("Podman uses :O copy-on-write overlays; read-only skips the overlay.")
	case core.TargetTemplateLocalDocker, core.TargetTemplateSshDocker:
		protection = l10n.T("Docker uses session-owned OverlayFS volumes on the Docker host; read-only skips the overlay.")
	case core.TargetTemplateAwsEc2:
		protection = l10n.T("EC2 directories stream as tar.gz through one SSH connection into the destination.")
	case core.TargetTemplateSshNitro:
		// Reachable when a wizard that already holds attachments moves to a
		// sandbox: the launch drops them and says so.
		protection = l10n.T("Nitro sandboxes cannot attach host directories; these are dropped when the session starts.")
	case core.TargetTemplateLocalBare, core.TargetTemplateSshBare:
		panic("bare targets do not attach resources")
	}
	if reason, ok := mounts.overlayUnavailable(); ok {
		protection = reason
	}
	lines := []chat.Line{
		chat.RawLine(l10n.F("Target: %s (%s)", targetID, targetLabel(target))),
		chat.RawLine(""),
		chat.StyledLine(protection, chat.Style{}.Foreground(chat.ThemePalette().Warning)),
	}
	if len(mounts.mounts) > 0 {
		lines = append(lines, chat.RawLine(""), chat.RawLine(l10n.T("Already attached:")))
		for _, mount := range mounts.mounts {
			lines = append(lines, chat.RawLine(fmt.Sprintf(
				"  %s → %s%s",
				mount.Source,
				mount.Destination,
				accessMarker(mount.Access),
			)))
		}
	}
	if mounts.error != nil {
		lines = append(lines, chat.RawLine(""))
		lines = append(lines, dialogsMessageLines(*mounts.error, chat.Style{}.Foreground(chat.ThemePalette().Error))...)
	}

	lines = append(lines, chat.RawLine(""))
	popup := wizardModal(frame, surfaces, area)
	lines = chat.WrapLines(lines, max(popup.Dx()-4, 0))
	infoHeight := min(len(lines), dialogsMaxU16)
	history := mounts.availableHistory(dashboard.mountHistoryFor(targetID))
	historyHeight := 0
	if len(history) > 0 {
		historyHeight = 2 + min(len(history), 5)
	}
	totalHeight := infoHeight + 5 + historyHeight
	layout := wizardLayout(popup, wizardStepRows)
	titleLine := dismissibleModalTitle(&form.Form, popup, strings.TrimSpace(title), chat.Title(true), true)
	body := layout.Body
	var focusedRow *chat.RowRange
	if focused, ok := form.Focused(); ok {
		row := -1
		switch focused {
		case WizardControlMountSource:
			row = infoHeight
		case WizardControlMountDestination:
			row = infoHeight + 2
		case WizardControlMountAccess:
			row = infoHeight + 4
		case WizardControlMountHistory:
			row = infoHeight + 7 + min(mounts.historyIndex(history), 4)
		default:
		}
		if row >= 0 {
			focusedRow = &chat.RowRange{Start: row, End: row + 1}
		}
	}
	viewport := renderScrollingModal(frame, form, popup, chat.Modal().WithTitle(titleLine), body, totalHeight, focusedRow)
	for index, line := range lines {
		frame.RenderWidget(dialogsParagraph([]chat.Line{line}), viewport.Row(min(index, dialogsMaxU16), 1))
	}
	// A completion popup may cover the rows below its field, but not the
	// button row and not the dialog's frame.
	inner := body.Union(layout.Actions)
	// The label column fits the widest label and a space, so no label is
	// cut and every field starts in the same column.
	sourceLabel, destinationLabel, accessLabel := l10n.Tc("attached directory", "Source:"), l10n.T("Destination:"), l10n.T("Access:")
	labelWidth := 1 + max(
		chat.RawLine(sourceLabel).Width(),
		chat.RawLine(destinationLabel).Width(),
		chat.RawLine(accessLabel).Width(),
	)
	fieldWidth := max(body.Dx()-labelWidth-2, 0)
	sourceRow := viewport.Row(infoHeight, 1)
	frame.RenderWidget(dialogsTextParagraph(sourceLabel), uv.Rect(sourceRow.Min.X, sourceRow.Min.Y, min(labelWidth, sourceRow.Dx()), sourceRow.Dy()))
	sourceField := uv.Rect(sourceRow.Min.X+labelWidth, sourceRow.Min.Y, fieldWidth, sourceRow.Dy())
	chat.PathFieldRenderWithin(frame, body, sourceField, &mounts.source, &form.Form, WizardControlMountSource)
	destinationRow := viewport.Row(infoHeight+2, 1)
	frame.RenderWidget(
		dialogsTextParagraph(destinationLabel),
		uv.Rect(destinationRow.Min.X, destinationRow.Min.Y, min(labelWidth, destinationRow.Dx()), destinationRow.Dy()),
	)
	chat.PathFieldRenderWithin(
		frame,
		body,
		uv.Rect(destinationRow.Min.X+labelWidth, destinationRow.Min.Y, fieldWidth, destinationRow.Dy()),
		&mounts.destination,
		&form.Form,
		WizardControlMountDestination,
	)
	accessRow := viewport.Row(infoHeight+4, 1)
	frame.RenderWidget(dialogsTextParagraph(accessLabel), uv.Rect(accessRow.Min.X, accessRow.Min.Y, min(labelWidth, accessRow.Dx()), accessRow.Dy()))
	accessField := uv.Rect(accessRow.Min.X+labelWidth, accessRow.Min.Y, fieldWidth, accessRow.Dy())
	choices := mounts.accessChoices()
	renderAccessCombo(frame, inner, accessField, mounts.access, choices, &mounts.accessCombo, false, &form.Form, WizardControlMountAccess)
	if len(history) > 0 {
		label := viewport.Row(infoHeight+6, 1)
		frame.RenderWidget(dialogsParagraph([]chat.Line{chat.StyledLine(l10n.T("Recent on this host:"), chat.Muted())}), label)
		rows := make([]chat.Line, 0, len(history))
		for _, path := range history {
			rows = append(rows, chat.RawLine(path))
		}
		list := viewport.Row(infoHeight+7, min(len(rows), 5))
		chat.ChoiceListRender(frame, list, rows, mounts.historyIndex(history), chat.ListKeys(history...), &form.Form, WizardControlMountHistory)
	}
	form.RenderActions(frame, layout.Actions, []chat.ButtonSpec[WizardControl]{
		{ID: WizardControlCancel, Label: l10n.T("Cancel"), Enabled: true},
		{ID: WizardControlBack, Label: l10n.T("Back"), Enabled: true},
		{ID: WizardControlAdd, Label: l10n.T("Add directory"), Enabled: true},
	})
	// The completion popup hangs over the rows below the source, so it is
	// drawn again once those rows are on the screen.
	if focused, ok := form.Focused(); ok && focused == WizardControlMountSource {
		chat.PathFieldRenderWithin(frame, body, sourceField, &mounts.source, &form.Form, WizardControlMountSource)
	}
	if mounts.accessCombo.IsOpen(WizardControlMountAccess) {
		renderAccessCombo(frame, inner, accessField, mounts.access, choices, &mounts.accessCombo, true, &form.Form, WizardControlMountAccess)
	}
}

// resumeWizardTitle is the title bar of one step of the resume wizard.
//
// The same three steps start a resumed session, a moved one, and a session
// restored from an archived transcript, so the first word says which.
func resumeWizardTitle(wizard *ResumeWizard, step string, movingStep string) string {
	switch {
	case wizard.moving:
		return l10n.F(" Move · %s ", movingStep)
	case wizard.source == ResumeSourceArchive:
		return l10n.F(" Restore · %s ", step)
	default:
		return l10n.F(" Resume · %s ", step)
	}
}

func renderResumeWizard(frame *chat.Frame, area uv.Rectangle, dashboard *DashboardState, wizard *ResumeWizard, surfaces *chat.FrameSurfaces) {
	form := &wizard.form
	initial := stepInitial(wizard.step)
	beginFormFrame(form, initial)
	if wizard.step == WizardStepLaunching {
		title := l10n.T("Opening session")
		if wizard.moving {
			title = l10n.T("Moving session")
		}
		renderLaunching(frame, area, form, surfaces, title, wizardsLaunchError(wizard.LaunchError()))
		form.EndFrame(initial)
		return
	}
	if wizard.step == WizardStepReview {
		renderResumeWizardReview(frame, area, dashboard, wizard, surfaces)
		form.EndFrame(initial)
		return
	}
	if wizard.step == WizardStepMounts {
		renderMountWizard(frame, area, dashboard, wizard.TargetID(dashboard), &wizard.mounts, form, l10n.T("Add attached directory"), surfaces)
		form.EndFrame(initial)
		return
	}
	targetHidden := targetStepHidden(dashboard, wizard)
	var title string
	var identity chat.ListIdentity
	var choices []PickerChoice
	var selected int
	var help []chat.Line
	var control WizardControl
	switch wizard.step {
	case WizardStepProfile:
		profiles := dashboard.resumeWizardProfiles(wizard)
		var sessionHarness *core.HarnessKind
		if session := dashboard.SessionRecord(wizard.sessionID); session != nil {
			harness := session.HarnessKind
			sessionHarness = &harness
		}
		rows := make([]PickerChoice, 0, len(profiles))
		for _, profile := range profiles {
			choice := dashboard.profileChoice(profile.ID, profile.Kind)
			if sessionHarness != nil && *sessionHarness != profile.Kind {
				choice = choice.withNote(l10n.T("(lossy: text-only transcript)"))
			}
			rows = append(rows, choice)
		}
		// Only a change of harness hands over a text transcript. The
		// footnote describes the selected profile, so a same-harness resume
		// is not warned about a loss it does not have.
		profileIndex := wizard.Profile(dashboard)
		selectedIsLossy := profileIndex >= 0 && profileIndex < len(profiles) &&
			sessionHarness != nil && *sessionHarness != profiles[profileIndex].Kind
		providerFocused := wizard.moving && wizard.picker.effectiveFocusedProvider(dashboard) != nil
		unavailable := wizard.moving && ((providerFocused && (wizard.picker.profile.Invalid || !wizard.picker.providerOffered(dashboard, wizard.picker.focusedProvider))) || (!providerFocused && !wizard.picker.moveAccountEligible(dashboard)))
		if unavailable {
			help = append(help, pickerHelp(l10n.T("Choose an available profile or provider.")))
		} else if selectedIsLossy && !providerFocused {
			help = append(help, pickerHelp(l10n.T("Lossy: text only; tool calls + reasoning dropped.")))
		} else if sessionHarness != nil && !providerFocused {
			help = append(help, pickerHelp(l10n.T("Same agent: the conversation continues natively.")))
		}
		help = append(help, missingProfileHelp(dashboard)...)
		step := l10n.F("%s profile (cross-harness supported)", stepCounter(1, 3, targetHidden, wizard))
		title = resumeWizardTitle(wizard, step, step)
		choices = profileTable(rows)
		selected = profileIndex
		if wizard.moving {
			if sessionHarness != nil {
				choices = newWizardProfileRows(dashboard, &wizard.picker, *sessionHarness)
			} else {
				choices = newWizardProfileRows(dashboard, &wizard.picker)
			}
			selected = wizard.ProfileListSelected(dashboard)
		}
		control = WizardControlProfileList
		identity = wizard.ProfileIdentity(dashboard)
	case WizardStepTarget:
		choices, help, selected = targetStepChoices(dashboard, wizard, wizard.sizingError)
		step := l10n.F("%s new target", stepCounter(2, 3, targetHidden, wizard))
		title = resumeWizardTitle(wizard, step, step)
		control = WizardControlTargetList
		identity = chat.ListKeys(dashboard.offeredTargets()...)
	default:
		panic("resume picker step has a list control")
	}
	if wizard.source == ResumeSourceArchive {
		// An archived session has no record to read a name from, so the
		// title the index kept is shown beside the choices.
		help = append([]chat.Line{pickerHelp(l10n.F("Restoring: %s", wizard.title))}, help...)
	}
	var moreActions []chat.ButtonSpec[WizardControl]
	nextEnabled := wizard.ProfileAdvanceEnabled(dashboard)
	if wizard.step == WizardStepTarget {
		moreActions = targetStepActions()
		nextEnabled = targetAdvanceEnabled(dashboard, wizard)
	}
	renderPicker(
		frame,
		area,
		title,
		choices,
		help,
		PickerNavigation{
			identity:    identity,
			resources:   targetResources(dashboard, wizard),
			hasBack:     wizard.HasBack(),
			selected:    selected,
			control:     control,
			nextEnabled: nextEnabled,
			moreActions: moreActions,
		},
		form,
		surfaces,
	)
	form.EndFrame(control)
}

// renderResumeWizardReview draws the resume wizard's review step (the Review
// arm of Rust's render_resume_wizard).
func renderResumeWizardReview(frame *chat.Frame, area uv.Rectangle, dashboard *DashboardState, wizard *ResumeWizard, surfaces *chat.FrameSurfaces) {
	config := dashboard.config.Get()
	profileID := l10n.T("unknown")
	if wizard.destinationProfile() != "" {
		profileID = wizard.destinationProfile()
	}
	session := dashboard.SessionRecord(wizard.sessionID)
	bundleID := l10n.T("unknown")
	if session != nil {
		bundleID = session.BundleID
	}
	targetID := wizard.TargetID(dashboard)
	var reusedProjectDirectory *string
	if session != nil {
		checkout, err := dashboard.state.Get().Checkout(session.ID)
		if err != nil {
			checkout = session.RecordCheckout()
		}
		if plan, err := client.ResumeCompatibilityWithCheckout(session, checkout, config, targetID); err == nil && plan == client.ResumePlanInPlace {
			if directory, ok := checkout.ProjectDirectory(); ok {
				reusedProjectDirectory = &directory
			}
		}
	}
	// An archived session has no record here, so its own title is what
	// identifies it; a plain resume names the project it reopens.
	projectLabel, project, projectNote := l10n.T("Project:"), bundleID, ""
	switch {
	case wizard.source == ResumeSourceArchive:
		projectLabel, project = l10n.T("Archived session:"), wizard.title
	case reusedProjectDirectory != nil:
		projectLabel, project, projectNote = l10n.T("Project directory:"), *reusedProjectDirectory, " "+l10n.T("(reused)")
	}
	counter := stepCounter(3, 3, targetStepHidden(dashboard, wizard), wizard)
	reviewTitle := resumeWizardTitle(wizard, l10n.F("%s review", counter), l10n.F("%s confirm", counter))
	var refusal *string
	if wizard.drawRefused(dashboard) {
		refusal = &wizard.drawRefusal.message
	}
	submitLabel := l10n.T("Resume")
	switch {
	case refusal != nil || (wizard.moving && wizard.preparationError != nil):
		submitLabel = l10n.T("Retry")
	case wizard.moving:
		submitLabel = l10n.T("Move")
	case wizard.source == ResumeSourceArchive:
		submitLabel = l10n.T("Restore")
	}
	preparation := wizard.preparation
	var subagents *SubagentDraft
	if wizard.subagentChoiceApplies(dashboard) {
		subagents = wizard.subagents
	}
	var stoppedSubagents string
	if wizard.moving && preparation != nil {
		stoppedSubagents, _ = preparation.StoppedSubagentsWarning(dashboard.verdict(wizard.sessionID).UnfinishedChildren)
	}
	activeInterruption := wizard.moving
	if preparation != nil {
		activeInterruption = preparation.Active
	}
	// A checked Move shows the size the daemon settled on.
	size, sizeNote := dashboard.wizardSize(wizard), dashboard.defaultSizeNote(wizard)
	mountsWarnings := dashboard.leftOutMountsWarnings(wizard)
	if preparation != nil {
		size, sizeNote = preparation.Selection.ResourceAllocation, ""
		if preparation.DroppedSettings != "" {
			mountsWarnings = append(mountsWarnings, preparation.DroppedSettings)
		}
	}
	queue := wizard.reviewQueue(dashboard)
	var queuedEntries []core.QueuedPrompt
	var carriedEntries, preparedEntries []core.MaterializedQueuedPrompt
	var conversion *core.RawConversionPreview
	var inventoryWarning *core.SuspendPreflightFailure
	if preparation != nil {
		inventoryWarning = preparation.SuspendPreflightFailure
		carriedEntries = preparation.CarriedCommands
		preparedEntries = preparation.QueuedCommands
		conversion = preparation.Conversion
	} else if detail := (*dashboard.sessionDetails.Get())[wizard.sessionID]; detail != nil {
		queuedEntries = detail.queuedPrompts
	}
	addMachineNote, _ := dashboard.addMachineNote(wizard)
	listed, fixed, addable := dashboard.reviewAttachments(wizard)
	renderReviewWizard(
		frame,
		area,
		dashboard,
		ReviewWizardView{
			profileID:          profileID,
			projectLabel:       projectLabel,
			project:            project,
			projectNote:        projectNote,
			targetID:           targetID,
			addMachineNote:     addMachineNote,
			allocation:         size,
			sizeNote:           sizeNote,
			mountsWarnings:     mountsWarnings,
			mounts:             &wizard.mounts,
			attachmentsListed:  listed,
			attachmentsFixed:   fixed,
			attachmentsAddable: addable,
			title:              reviewTitle,
			submitLabel:        submitLabel,
			moving:             wizard.moving,
			destinationLocked:  wizard.destinationLocked(),
			preparing:          wizard.preparing,
			preparationError:   wizard.preparationError,
			submitEnabled:      wizard.submitEnabled(dashboard),
			consent:            &wizard.consent,
			sourceUnavailable:  preparation != nil && preparation.SourceUnavailable,
			sourceRecovery:     sourceRecoveryOf(preparation),
			inventoryWarning:   inventoryWarning,
			subagents:          subagents,
			stoppedSubagents:   stoppedSubagents,
			activeInterruption: activeInterruption,
			crossHarness:       preparation != nil && preparation.CrossHarness,
			destinationChecksPending: preparation != nil &&
				preparation.DestinationChecks == core.DestinationChecksAfterProvisioning,
			inPlaceMove:     preparation != nil && preparation.InPlace,
			containerResize: preparation != nil && preparation.ContainerResize,
			queue:           queue,
			queuedEntries:   queuedEntries,
			preparedEntries: preparedEntries,
			carriedEntries:  carriedEntries,
			conversion:      conversion,

			remotePreflightError: refusal,
		},
		&wizard.form,
		surfaces,
	)
}

// reviewTargetLabel is the review's " (label)" after the target id, empty
// when the target left the configuration.
func reviewTargetLabel(target core.TargetTemplate) string {
	if target == nil {
		return ""
	}
	return fmt.Sprintf(" (%s)", targetLabel(target))
}

// sourceRecoveryOf is the recovery copy a prepared Move restores from, nil
// without a preparation or a lost source.
func sourceRecoveryOf(preparation *core.MovePreparation) *core.MoveRecoveryNotice {
	if preparation == nil {
		return nil
	}
	return preparation.SourceRecovery
}

func accessIdentity(choices []core.MountAccess) chat.ListIdentity {
	return chat.ListKeysOf(choices, func(mode core.MountAccess) string { return string(mode) })
}
