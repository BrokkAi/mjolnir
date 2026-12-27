// Port of mj-tui/src/wizards/dashboard.rs.

// The new-session and resume wizards' event handling on the dashboard: one
// persistent component form per wizard, shared step navigation, and the
// attachment editor both wizards use.
//
// Rust's handlers are generic over `W: WizardDraft` and take the wizard by
// value; Go methods cannot be generic, so they take the WizardDraft
// interface, whose implementations are the wizards' pointers.

package tui

import (
	"slices"

	tea "charm.land/bubbletea/v2"

	"github.com/BrokkAi/mjolnir/go/internal/chat"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

func declareWizardControls(dashboard *DashboardState, wizard WizardDraft) {
	form := wizard.Form()
	form.BeginUpdate()
	form.SetActionRole(WizardControlCancel, chat.ActionRoleCancel)
	form.SetActionRole(WizardControlBack, chat.ActionRoleBack)
	initial := stepInitial(wizard.Step())
	switch wizard.Step() {
	case WizardStepProfile:
		form.DeclareWithEnabled(
			WizardControlProfileList,
			chat.ControlKindChoiceList{
				Identity: wizard.ProfileIdentity(dashboard),
				Len:      wizard.ProfileListLen(dashboard),
				Selected: wizard.ProfileListSelected(dashboard),
			},
			true,
		)
		declareWizardButtons(form, false, wizard.ProfileAdvanceEnabled(dashboard))
	case WizardStepTarget:
		enabled := targetAdvanceEnabled(dashboard, wizard)
		offered := dashboard.offeredTargets()
		form.DeclareWithEnabled(
			WizardControlTargetList,
			chat.ControlKindChoiceList{Len: len(offered), Identity: chat.ListKeys(offered...), Selected: dashboard.targetRow(wizard.TargetID(dashboard))},
			true,
		)
		// Indexed by display row, so the table's heading comes first.
		rows := []bool{false}
		for _, id := range offered {
			_, rejected := wizard.TargetRejection(dashboard, id)
			rows = append(rows, !rejected)
		}
		form.SetRowEnabled(WizardControlTargetList, rows)
		declareResourceControls(form, targetResources(dashboard, wizard))
		declareWizardButtons(form, wizard.HasBack(), enabled, WizardControlAddMachine)
	case WizardStepLaunching:
		form.DeclareWithEnabled(WizardControlCancel, chat.ControlKindButton{}, true)
		if _, failed := wizard.LaunchError(); failed {
			form.DeclareWithEnabled(WizardControlSubmit, chat.ControlKindButton{}, true)
		}
	case WizardStepMounts:
		declareMountControls(form, wizard.Mounts(), dashboard.mountHistoryFor(wizard.TargetID(dashboard)))
	case WizardStepReview:
		_, _, canAttach := dashboard.reviewAttachments(wizard)
		submitEnabled := wizard.DeclareReviewExtras(dashboard, form)
		declareReviewControls(form, wizard.HasBack(), canAttach, dashboard.offersAddMachine(wizard), submitEnabled)
	case WizardStepBundle, WizardStepNewBundle, WizardStepProjectDirectory:
		wizard.DeclareExtraStep(dashboard, form)
	}
	form.EndFrame(initial)
}

// invalidateMovePreparation drops the preparation of a changed destination,
// and with it the answers given for that destination.
func invalidateMovePreparation(wizard *ResumeWizard) {
	if wizard.moving {
		wizard.dropMovePreparation()
		wizard.consent = moveConsent{}
	}
}

// declareWizardButtons declares a picker step's action row in the order it
// is drawn, which is the order Tab walks it: Cancel, Back, the step's own
// secondary actions, then Next.
func declareWizardButtons(form *chat.Dialog[WizardControl], hasBack bool, nextEnabled bool, secondary ...WizardControl) {
	form.DeclareWithEnabled(WizardControlCancel, chat.ControlKindButton{}, true)
	if hasBack {
		form.DeclareWithEnabled(WizardControlBack, chat.ControlKindButton{}, true)
	}
	for _, id := range secondary {
		form.DeclareWithEnabled(id, chat.ControlKindButton{}, true)
	}
	form.DeclareActions([]chat.DialogAction[WizardControl]{
		{ID: WizardControlCancel, Label: l10n.T("Cancel"), Role: chat.ActionRoleCancel, Enabled: true},
		{ID: WizardControlNext, Label: l10n.T("Next"), Role: chat.ActionRolePrimary, Enabled: nextEnabled},
	})
}

func openMountAccess(mounts *MountWizard) {
	selected := accessIndex(mounts.accessChoices(), mounts.access)
	mounts.accessCombo.Open(WizardControlMountAccess, selected)
}

func commitMountAccess(mounts *MountWizard, index int) {
	if choices := mounts.accessChoices(); index < len(choices) {
		mounts.access = choices[index]
	}
}

// mountHistoryFor is the recent sources on targetID's host as the dashboard
// holds them now; nil for a target that takes no attached directories.
func (d *DashboardState) mountHistoryFor(targetID string) []string {
	target, ok := d.config.Get().Targets[targetID]
	if !ok {
		return nil
	}
	host, ok := core.MountHistoryHost(target)
	if !ok {
		return nil
	}
	history, _ := d.state.Get().MountHistory.Get(host)
	return history
}

func declareMountControls(form *chat.Dialog[WizardControl], mounts *MountWizard, history []string) {
	form.DeclareWithEnabled(WizardControlMountSource, mounts.source.ControlKind(), true)
	form.DeclareWithEnabled(WizardControlMountDestination, chat.ControlKindTextField{}, true)
	form.DeclareWithEnabled(
		WizardControlMountAccess,
		accessComboKind(&mounts.accessCombo, mounts.accessChoices(), mounts.access, WizardControlMountAccess),
		true,
	)
	if available := mounts.availableHistory(history); len(available) > 0 {
		form.DeclareWithEnabled(
			WizardControlMountHistory,
			chat.ControlKindChoiceList{Len: len(available), Identity: chat.ListKeys(available...), Selected: mounts.historyIndex(available)},
			true,
		)
	}
	form.DeclareWithEnabled(WizardControlCancel, chat.ControlKindButton{}, true)
	form.DeclareWithEnabled(WizardControlBack, chat.ControlKindButton{}, true)
	form.DeclareWithEnabled(WizardControlAdd, chat.ControlKindButton{}, true)
	form.SetDefaultAction(WizardControlAdd)
}

func declareReviewControls(form *chat.Dialog[WizardControl], editable, canAttach, addMachine, submitEnabled bool) {
	form.DeclareWithEnabled(WizardControlCancel, chat.ControlKindButton{}, true)
	if editable {
		form.DeclareWithEnabled(WizardControlBack, chat.ControlKindButton{}, true)
	}
	if editable && canAttach {
		form.DeclareWithEnabled(WizardControlAdd, chat.ControlKindButton{}, true)
	}
	if editable && addMachine {
		form.DeclareWithEnabled(WizardControlAddMachine, chat.ControlKindButton{}, true)
	}
	form.DeclareWithEnabled(WizardControlSubmit, chat.ControlKindButton{}, submitEnabled)
	form.SetDefaultAction(WizardControlSubmit)
}

// handleWizardEvent handles a wizard event through its persistent component
// form.
func (d *DashboardState) handleWizardEvent(event tea.Msg, wizard WizardDraft) DashboardAction {
	if wizard.InputLocked() {
		return d.keep(wizard)
	}
	wizard.ReconcileProfilePicker(d)
	declareWizardControls(d, wizard)
	if _, release := event.(tea.KeyReleaseMsg); release {
		return d.keep(wizard)
	}
	formEvent := event
	if press, ok := event.(tea.KeyPressMsg); ok && press.IsRepeat && press.Code == tea.KeyTab {
		// A held Tab (or Shift-Tab) still walks the form, as a fresh press.
		fresh := press
		fresh.IsRepeat = false
		formEvent = fresh
	}
	result := wizard.Form().HandleAt(formEvent, d.now())
	d.lastEventConsumed = result.Consumed
	action, rest, consumed := routePathCompletion(d, wizard, result.Action)
	if consumed {
		d.mode = wizard.IntoMode()
		return action
	}
	if interaction := wizard.MountsMut().accessCombo.Route(rest); interaction != nil {
		toggleProvider := false
		if release, ok := event.(tea.MouseReleaseMsg); ok && release.Button == tea.MouseLeft {
			if area, ok := wizard.Form().ControlArea(WizardControlProfileList); ok && release.X < area.Min.X+4 {
				toggleProvider = true
			}
		}
		return d.applyWizardInteraction(wizard, interaction, toggleProvider)
	}
	if result.Consumed {
		return d.keep(wizard)
	}
	if press, ok := event.(tea.KeyPressMsg); ok && press.IsRepeat {
		return d.keep(wizard)
	}
	if wizard.HandleStepEvent(d, event) {
		return d.keep(wizard)
	}
	if press, ok := event.(tea.KeyPressMsg); ok {
		return d.handleWizardShortcut(press, wizard)
	}
	return d.keep(wizard)
}

func (d *DashboardState) applyWizardInteraction(wizard WizardDraft, interaction chat.Interaction[WizardControl], isClick bool) DashboardAction {
	switch it := interaction.(type) {
	case chat.InteractionCancel[WizardControl]:
		d.CancelModal()
		return DashboardActionNone{}
	case chat.InteractionActivate[WizardControl]:
		return d.activateWizardControl(wizard, it.ID)
	case chat.InteractionEdit[WizardControl]:
		change := DraftChangeFieldEdit
		if it.ID == WizardControlResourceCpu || it.ID == WizardControlResourceMemory {
			change = DraftChangeResourcesAdjusted
		}
		wizard.NoteDraftChange(d, change)
		d.applyWizardFieldEdit(wizard, it.ID, it.Edit)
		return d.keep(wizard)
	case chat.InteractionComboBoxCommit[WizardControl]:
		if it.ID == WizardControlMountAccess {
			wizard.NoteDraftChange(d, DraftChangeReadOnlyToggled)
			commitMountAccess(wizard.MountsMut(), it.Index)
			wizard.FormMut().Focus(WizardControlMountAccess)
			return d.keep(wizard)
		}
	case chat.InteractionSelect[WizardControl]:
		// The help under a picker is about its selected row. A click that
		// selects another row shows that help from its start, as a key does.
		wizard.FormMut().RevealFocused()
		switch it.ID {
		case WizardControlProfileList:
			wizard.NoteDraftChange(d, DraftChangeProfileSelected)
			wizard.SelectProfileRow(d, it.Index, isClick)
			return d.keep(wizard)
		case WizardControlTargetList:
			if offered := d.offeredTargets(); it.Index >= 0 && it.Index < len(offered) {
				return d.selectWizardTarget(wizard, offered[it.Index])
			}
			return d.keep(wizard)
		case WizardControlMountHistory:
			if available := wizard.Mounts().availableHistory(d.mountHistoryFor(wizard.TargetID(d))); len(available) > 0 {
				wizard.MountsMut().historySelected = available[max(min(it.Index, len(available)-1), 0)]
				wizard.FormMut().Focus(WizardControlMountHistory)
			}
			return d.keep(wizard)
		case WizardControlReviewAttachments:
			next := min(it.Index, max(len(wizard.Mounts().mounts)-1, 0))
			focused, ok := wizard.Form().Focused()
			focusedElsewhere := !ok || focused != WizardControlReviewAttachments
			if wizard.Mounts().selectedMount != next || focusedElsewhere {
				wizard.MountsMut().selectedMount = next
				wizard.FormMut().Focus(WizardControlReviewAttachments)
			}
			return d.keep(wizard)
		default:
		}
	}
	wizard.ApplyExtraInteraction(d, interaction)
	return d.keep(wizard)
}

func (d *DashboardState) applyWizardFieldEdit(wizard WizardDraft, id WizardControl, edit chat.FieldEdit) {
	if id == WizardControlResourceCpu || id == WizardControlResourceMemory {
		editor := wizard.ResourceEditorMut()
		*editor = d.shownResourceEditor(wizard)
		before, chosen := editor.draftValues(), chosenSizeText(wizard)
		input := &editor.memory
		if id == WizardControlResourceCpu {
			input = &editor.cpu
		}
		if chat.TextFieldApply(input, edit) == chat.EditOutcomeChanged {
			// Moving the cursor also counts as a change. Only new text chooses
			// a size and is a draft to lose; a default shown is neither.
			if !slices.Equal(before, editor.draftValues()) {
				editor.edited = true
				wizard.FormMut().TrackDraftPart("resources", chosen)
				wizard.FormMut().TrackDraftPart("resources", chosenSizeText(wizard))
			}
			d.validateWizardResources(wizard)
			d.recordEventHandled()
		}
		return
	}
	if wizard.ApplyExtraFieldEdit(d, id, edit) {
		return
	}
	d.applyMountFieldEdit(wizard.MountsMut(), id, edit)
}

// applyMountFieldEdit edits the attachment editor's two path fields.
func (d *DashboardState) applyMountFieldEdit(mounts *MountWizard, id WizardControl, edit chat.FieldEdit) {
	var input *chat.PathInput
	switch id {
	case WizardControlMountSource:
		input = &mounts.source
	case WizardControlMountDestination:
		input = &mounts.destination
	default:
		return
	}
	if chat.PathFieldApply(input, edit) == chat.EditOutcomeChanged {
		mounts.error = nil
		d.recordEventHandled()
	}
}

func (d *DashboardState) activateWizardControl(wizard WizardDraft, id WizardControl) DashboardAction {
	if id == WizardControlCancel {
		d.CancelModal()
		return DashboardActionNone{}
	}
	if id == WizardControlAddMachine && d.offersAddMachine(wizard) {
		return d.addMachineFromWizard(wizard)
	}

	if wizard.Step() == WizardStepMounts {
		return d.activateWizardMount(id, wizard)
	}
	if wizard.Step() == WizardStepReview || wizard.Step() == WizardStepLaunching {
		return d.activateWizardReview(id, wizard)
	}
	if wizard.Step() == WizardStepProfile && (id == WizardControlProfileList || id == WizardControlNext) && !wizard.ProfileAdvanceEnabled(d) {
		return d.keep(wizard)
	}
	if action, handled := wizard.ActivateExtra(d, id); handled {
		return action
	}
	if id == WizardControlBack {
		if !wizard.HasBack() {
			return d.keep(wizard)
		}
		step := wizard.Step()
		switch step {
		case WizardStepTarget:
			step = WizardStepProfile
		case WizardStepBundle, WizardStepProjectDirectory:
			if wizard.TargetStepSkipped() {
				step = WizardStepProfile
			} else {
				step = WizardStepTarget
			}
		default:
		}
		wizard.SetStep(step)
		wizard.FormMut().Focus(stepInitial(step))
		return d.keep(wizard)
	}
	return wizard.Advance(d)
}

func (d *DashboardState) activateNewBundleControl(wizard *NewWizard, id WizardControl) DashboardAction {
	if wizard.creatingProject() {
		d.mode = ModeNew{wizard}
		return DashboardActionNone{}
	}
	switch id {
	case WizardControlCancel:
		d.CancelModal()
		return DashboardActionNone{}
	case WizardControlBack:
		if len(d.config.Get().Bundles) == 0 {
			wizard.step = WizardStepTarget
		} else {
			wizard.step = WizardStepBundle
		}
		wizard.form.Focus(stepInitial(wizard.step))
		d.mode = ModeNew{wizard}
		return DashboardActionNone{}
	case WizardControlNewBundleRepositories:
		wizard.form.Focus(WizardControlNewBundleRepositories)
		d.mode = ModeNew{wizard}
		return DashboardActionNone{}
	case WizardControlNewBundleSource:
		wizard.form.Focus(WizardControlNewBundleSource)
		if wizard.projectPicker.multiple {
			return d.addOrReportNewBundleRepository(wizard)
		}
		return d.submitNewBundle(wizard)
	case WizardControlAdd:
		wizard.form.Focus(WizardControlAdd)
		return d.addOrReportNewBundleRepository(wizard)
	case WizardControlNewBundleRemove:
		wizard.form.Focus(WizardControlNewBundleRemove)
		wizard.removeSelectedNewBundleRepository()
		d.mode = ModeNew{wizard}
		return DashboardActionNone{}
	case WizardControlNewRepositoryUseExisting:
		return d.submitNewRepository(wizard, true)
	case WizardControlNewRepositoryName:
		return d.submitNewRepository(wizard, false)
	case WizardControlNext:
		wizard.form.Focus(WizardControlNext)
		return d.activateProjectControl(wizard, id)
	case WizardControlProfileList,
		WizardControlBundleList,
		WizardControlTargetList,
		WizardControlProjectDirectory,
		WizardControlMountSource,
		WizardControlMountDestination,
		WizardControlMountAccess,
		WizardControlReviewAttachments,
		WizardControlCreateManagedWorktree,
		WizardControlDiscardQueue,
		WizardControlSubmit:
		d.mode = ModeNew{wizard}
		return DashboardActionNone{}
	default:
		if _, recent := id.RecentProjectIndex(); recent {
			d.mode = ModeNew{wizard}
			return DashboardActionNone{}
		}
		return d.activateProjectControl(wizard, id)
	}
}

func (d *DashboardState) addOrReportNewBundleRepository(wizard *NewWizard) DashboardAction {
	if !wizard.addNewBundleRepository() {
		d.notices.Set(l10n.T("Repository source cannot be empty."))
	}
	d.mode = ModeNew{wizard}
	return DashboardActionNone{}
}

func (d *DashboardState) submitNewBundle(wizard *NewWizard) DashboardAction {
	sources := wizard.newBundleSourcesForSubmit()
	if len(sources) == 0 {
		d.notices.Set(l10n.T("Repository source cannot be empty."))
		d.mode = ModeNew{wizard}
		return DashboardActionNone{}
	}
	id := d.askProject(wizard, false)
	wizard.projectPicker.creationError = nil
	d.notices.Set(l10n.T("Preparing project…"))
	d.mode = ModeNew{wizard}
	return DashboardActionCreateBundle{Sources: sources, RequestID: id}
}

func (d *DashboardState) handleWizardShortcut(key tea.KeyPressMsg, wizard WizardDraft) DashboardAction {
	focused, hasFocus := wizard.Form().Focused()
	if resumeKeyModifiers(key.Mod) != 0 {
		return d.keep(wizard)
	}
	code := chat.KeyPressCode(key)
	pickerFocused := hasFocus && (focused == WizardControlProfileList ||
		focused == WizardControlTargetList || focused == WizardControlBundleList)
	if code == tea.KeyBackspace && pickerFocused {
		return d.activateWizardControl(wizard, WizardControlBack)
	}
	if code == tea.KeyDelete && hasFocus && focused == WizardControlBundleList {
		return d.activateWizardControl(wizard, WizardControlRemoveBundle)
	}
	if code == tea.KeyDelete && hasFocus && focused == WizardControlReviewAttachments {
		wizard.NoteDraftChange(d, DraftChangeAttachmentRemoved)
		removeSelectedMount(wizard.MountsMut())
		if len(wizard.Mounts().mounts) == 0 {
			wizard.FormMut().Focus(WizardControlSubmit)
		}
		// Delete only reaches this control on the review step, so no later
		// arm of this function can apply to it.
		return wizard.ReenterReview(d)
	}
	wizard.HandleExtraShortcut(d, key)
	return d.keep(wizard)
}

func (d *DashboardState) activateWizardReview(id WizardControl, wizard WizardDraft) DashboardAction {
	if action, handled := wizard.ActivateExtra(d, id); handled {
		return action
	}
	_, _, canAttach := d.reviewAttachments(wizard)
	switch id {
	case WizardControlReviewAttachments:
		if canAttach {
			wizard.NoteDraftChange(d, DraftChangeAttachmentOpened)
			editSelectedMount(wizard)
		}
	case WizardControlCancel:
		d.CancelModal()
		return DashboardActionNone{}
	case WizardControlBack:
		wizard.NoteDraftChange(d, DraftChangeReviewLeft)
		step := wizard.ReviewBackStep(d)
		wizard.SetStep(step)
		wizard.FormMut().Focus(stepInitial(step))
	case WizardControlAdd:
		if canAttach {
			wizard.NoteDraftChange(d, DraftChangeAttachmentEditorOpened)
			beginMountEditor(wizard)
		}
	case WizardControlSubmit:
		if wizard.Step() == WizardStepLaunching {
			// The answer to a retry is read from its start.
			wizard.FormMut().RevealTop()
		}
		return wizard.SubmitReview(d)
	default:
		if action, handled := wizard.ActivateExtra(d, id); handled {
			return action
		}
		return d.keep(wizard)
	}
	return d.keep(wizard)
}

func (d *DashboardState) activateWizardMount(id WizardControl, wizard WizardDraft) DashboardAction {
	targets := d.config.Get().Targets
	targetTemplateID := wizard.TargetID(d)
	if _, present := targets[targetTemplateID]; !present {
		return d.keep(wizard)
	}
	switch id {
	case WizardControlMountSource:
		if wizard.Mounts().source.IsEmpty() {
			message := l10n.T("Choose or type a directory on the controller.")
			wizard.MountsMut().error = &message
			return d.keep(wizard)
		}
		if wizard.Mounts().destination.IsEmpty() {
			destination := defaultResourceDestination(
				targets[targetTemplateID],
				wizard.Mounts().source.Value(),
				wizard.Mounts().mounts,
			)
			wizard.MountsMut().destination = chat.PathInputFromValue(destination)
		}
		wizard.FormMut().Focus(WizardControlMountDestination)
		return d.keep(wizard)
	case WizardControlMountAccess:
		openMountAccess(wizard.MountsMut())
		return d.keep(wizard)
	case WizardControlMountHistory:
		if history := wizard.Mounts().availableHistory(d.mountHistoryFor(targetTemplateID)); len(history) > 0 {
			source := history[wizard.Mounts().historyIndex(history)]
			wizard.MountsMut().source = chat.PathInputFromValue(source)
			if wizard.Mounts().destination.IsEmpty() {
				destination := defaultResourceDestination(targets[targetTemplateID], source, wizard.Mounts().mounts)
				wizard.MountsMut().destination = chat.PathInputFromValue(destination)
			}
			return d.activateWizardMount(WizardControlAdd, wizard)
		}
		return d.keep(wizard)
	case WizardControlMountDestination, WizardControlAdd:
		return d.validateWizardMount(wizard, targetTemplateID)
	case WizardControlCancel:
		d.CancelModal()
		return DashboardActionNone{}
	case WizardControlBack:
		closeMountEditor(wizard)
		wizard.SetStep(WizardStepReview)
		wizard.FormMut().Focus(WizardControlAdd)
		return wizard.ReenterReview(d)
	default:
	}
	return d.keep(wizard)
}

func (d *DashboardState) validateWizardMount(wizard WizardDraft, targetTemplateID string) DashboardAction {
	if reason, invalid := validateMountEntry(wizard.Mounts()); invalid {
		wizard.MountsMut().error = &reason
		wizard.FormMut().Focus(WizardControlMountSource)
		return d.keep(wizard)
	}
	source := wizard.Mounts().source.String()
	d.startWizardPathCheck(wizard, &wizard.MountsMut().source)
	return DashboardActionValidateMountSource{
		TargetTemplateID: targetTemplateID,
		Source:           source,
	}
}

// wizardActionIsNone is Rust's `action == DashboardAction::None`; a nil
// action, which a Go handler returns for Rust's absent Option, counts as
// none too.
func wizardActionIsNone(action DashboardAction) bool {
	if action == nil {
		return true
	}
	_, none := action.(DashboardActionNone)
	return none
}
