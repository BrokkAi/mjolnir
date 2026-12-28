// Port of mj-tui/src/wizards/draft.rs.

// One draft behind the two session wizards.
//
// NewWizard (create a session) and ResumeWizard (resume or move one) share
// a step machine, a control set, a chat.Dialog[WizardControl] form, and an
// attachment editor. WizardDraft names the parts they share plus the hooks
// where they genuinely differ, so wizards_dashboard.go can hold one body per
// behaviour instead of a New copy and a Resume copy.
//
// Both drafts implement WizardDraft through pointer receivers. A Rust method
// that consumes the draft (`self`) takes the pointer here, and so do the
// DashboardState functions it hands the draft to; one that hands the draft
// back (`Err(self)`) reports false instead.
//
// The interface's methods are exported because the drafts have fields of
// the same names (step, profile, form, mounts, ...), which Go does not allow
// beside unexported methods.

package tui

import (
	"fmt"
	"maps"
	"slices"

	tea "charm.land/bubbletea/v2"

	"github.com/BrokkAi/mjolnir/go/internal/chat"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// DraftChange is a draft edit that may invalidate an answer a background
// task already owes the wizard. A new-session draft invalidates its remote
// creation preflight; a move draft invalidates its move preparation. Each
// wizard decides which changes matter to it in NoteDraftChange.
type DraftChange int

const (
	// DraftChangeFieldEdit: a text field in the draft was edited.
	DraftChangeFieldEdit DraftChange = iota
	// DraftChangeProfileSelected: a different profile row was selected.
	DraftChangeProfileSelected
	// DraftChangeBundleSelected: a different bundle row was selected.
	// Resume has no bundle step.
	DraftChangeBundleSelected
	// DraftChangeTargetSelected: a different target row was selected.
	DraftChangeTargetSelected
	// DraftChangeReadOnlyToggled: the attachment editor's access mode was
	// committed.
	DraftChangeReadOnlyToggled
	// DraftChangeResourcesAdjusted: the container or instance size was
	// changed from the target step.
	DraftChangeResourcesAdjusted
	// DraftChangeAttachmentOpened: an already attached directory was opened
	// for editing from the review.
	DraftChangeAttachmentOpened
	// DraftChangeAttachmentEditorOpened: a fresh attachment editor was
	// opened from the review's Add button.
	DraftChangeAttachmentEditorOpened
	// DraftChangeAttachmentRemoved: an attached directory was removed from
	// the review.
	DraftChangeAttachmentRemoved
	// DraftChangeReviewLeft: the review step was left through Back.
	DraftChangeReviewLeft
)

// WizardDraft is the shared shape of the new-session and resume/move
// wizards.
//
//sumtype:decl
type WizardDraft interface {
	CompletesPaths

	Step() WizardStep
	SetStep(step WizardStep)
	// Return names this wizard for TakeWizardReturn: enough to open the
	// same wizard again from the configuration as it then is.
	Return(dashboard *DashboardState) wizardReturn
	// Profile is the profile row the draft has chosen, in the picker's
	// current order.
	Profile(dashboard *DashboardState) int
	SetProfile(dashboard *DashboardState, index int)
	// SelectionPending says a background profile selection holds the page;
	// false for drafts that never make one.
	SelectionPending() bool
	SetTarget(id string)
	// TargetID is the chosen target template's id.
	TargetID(dashboard *DashboardState) string
	LaunchError() (string, bool)
	ProfileStepSkipped() bool
	SetProfileStepSkipped(skipped bool)
	SkipsReview() bool
	HasBack() bool
	TargetStepSkipped() bool
	SetTargetStepSkipped(skipped bool)
	Mounts() *MountWizard
	MountsMut() *MountWizard
	// PathCheck is the PathInputContext of the path check the draft waits for,
	// empty for none.
	PathCheck() *string
	Form() *chat.Dialog[WizardControl]
	FormMut() *chat.Dialog[WizardControl]
	// ResourceAllocation is nil for fixed or default resources.
	ResourceAllocation() core.SessionResourceAllocation
	ResourceEditor() *ResourceEditor
	ResourceEditorMut() *ResourceEditor
	// ProjectDefaultSize returns the project's own default, nil for none.
	// The second result is false until the project is known.
	ProjectDefaultSize(dashboard *DashboardState) (*core.HostContainerSize, bool)
	// StartsNewSession is whether the launch creates a session, which the
	// daemon holds to the minimum size and the RAM left. A restored archive
	// is one; a resumed or moved session is not.
	StartsNewSession() bool
	// RememberContainerSize is the explicit save-as-default checkbox, which
	// only the new-session wizard offers.
	RememberContainerSize() (bool, bool)
	// SizingMut is the allocation and its validation error, which are
	// edited together.
	SizingMut() (*core.SessionResourceAllocation, **string)
	// IntoMode puts the draft back into the mode that owns it.
	IntoMode() Mode
	// PreviousAllocation is the size this draft starts from when a target is
	// selected: the session's stored allocation for a resume, nothing for a
	// new session.
	PreviousAllocation(dashboard *DashboardState) core.SessionResourceAllocation
	// ReenterReview puts the draft back on the review step. A move
	// re-requests its preparation, because the draft it was prepared for has
	// changed.
	ReenterReview(dashboard *DashboardState) DashboardAction
	// ReviewBackStep is the step Back leaves the review for.
	ReviewBackStep(dashboard *DashboardState) WizardStep
	// NoteDraftChange records a draft edit, cancelling whatever background
	// answer it makes stale.
	NoteDraftChange(dashboard *DashboardState, change DraftChange)
	// SubmitReview acts on the review's primary button.
	SubmitReview(dashboard *DashboardState) DashboardAction
	// ActivateExtra handles a control that only one wizard has, before the
	// shared Back and Next arms run. False hands the draft back for those
	// arms.
	ActivateExtra(dashboard *DashboardState, id WizardControl) (DashboardAction, bool)
	// Advance moves the draft to its next step.
	Advance(dashboard *DashboardState) DashboardAction
	// ApplyExtraFieldEdit edits a text field that only one wizard has. False
	// hands the edit on to the shared attachment-editor fields.
	ApplyExtraFieldEdit(dashboard *DashboardState, id WizardControl, edit chat.FieldEdit) bool
	// ApplyExtraInteraction handles an interaction with a control that only
	// one wizard has.
	ApplyExtraInteraction(dashboard *DashboardState, interaction chat.Interaction[WizardControl])
	// HandleExtraShortcut handles a bare key that only one wizard answers.
	HandleExtraShortcut(dashboard *DashboardState, key tea.KeyMsg)
	// ProfileCount is how many rows the profile picker shows.
	ProfileCount(dashboard *DashboardState) int
	ReconcileProfilePicker(dashboard *DashboardState)
	ProfileIdentity(dashboard *DashboardState) chat.ListIdentity
	ProfileListLen(dashboard *DashboardState) int
	ProfileListSelected(dashboard *DashboardState) int
	ProfileAdvanceEnabled(dashboard *DashboardState) bool
	SelectProfileRow(dashboard *DashboardState, row int, toggleProvider bool)
	// TargetRejection is why this draft cannot use targetID, or false when
	// it can.
	TargetRejection(dashboard *DashboardState, targetID string) (string, bool)
	// TargetCompatible reports whether this draft could use targetID once
	// the target is ready. Unlike TargetRejection, this leaves availability
	// out.
	TargetCompatible(dashboard *DashboardState, targetID string) bool
	// DeclareExtraStep declares the controls of a step only one wizard has.
	DeclareExtraStep(dashboard *DashboardState, form *chat.Dialog[WizardControl])
	// DeclareReviewExtras declares the review controls only one wizard has
	// and answers whether its primary button is enabled.
	DeclareReviewExtras(dashboard *DashboardState, form *chat.Dialog[WizardControl]) bool
	// InputLocked reports whether the wizard is refusing input while a
	// background job runs.
	InputLocked() bool
	// HandleStepEvent handles an event on a step only one wizard has. It
	// answers true when the step took responsibility for it.
	HandleStepEvent(dashboard *DashboardState, event tea.Msg) bool
	// DismissUnfocusedExtraCompletions closes the popup of a path field only
	// one wizard has when the keyboard has moved elsewhere. focused is nil
	// when no control has focus.
	DismissUnfocusedExtraCompletions(focused *WizardControl)
	// FocusedExtraPathInput is the focused path field of a step only one
	// wizard has, with the host that owns its path; a nil input means none.
	// The shared mount source is handled for both.
	FocusedExtraPathInput(dashboard *DashboardState) (*chat.PathInput, core.CompletionHost, core.CompletionKind)
}

// draftSkipsReview is WizardDraft's default skips_review.
func draftSkipsReview(wizard WizardDraft) bool {
	return wizard.ProfileStepSkipped() && wizard.TargetStepSkipped() && !draftNeedsReview(wizard)
}

// draftNeedsReview keeps the review of a draft that has attached directories,
// from a `mj go` recipe or the session being resumed, when the other steps are
// skipped. The target step is skipped only for a target that cannot attach
// directories, and the review names the ones left out.
func draftNeedsReview(wizard WizardDraft) bool {
	return len(wizard.Mounts().mounts) != 0
}

// draftHasBack is WizardDraft's default has_back.
func draftHasBack(wizard WizardDraft) bool {
	switch wizard.Step() {
	case WizardStepProfile, WizardStepLaunching:
		return false
	case WizardStepTarget:
		return !wizard.ProfileStepSkipped()
	case WizardStepBundle, WizardStepProjectDirectory:
		return !wizard.ProfileStepSkipped() || !wizard.TargetStepSkipped()
	default:
		return true
	}
}

func declareReviewAttachments(form *chat.Dialog[WizardControl], mounts *MountWizard) {
	if len(mounts.mounts) > 0 {
		form.DeclareWithEnabled(
			WizardControlReviewAttachments,
			chat.ControlKindChoiceList{Len: len(mounts.mounts), Identity: mountIdentity(mounts.mounts), Selected: mounts.selectedMount},
			true,
		)
	}
}

// targetAdvanceEnabled reports whether the target step's Next is enabled:
// the draft must be able to use the selected target, and a sized target
// must not have a size typed that is not valid.
func targetAdvanceEnabled(dashboard *DashboardState, wizard WizardDraft) bool {
	targets := dashboard.config.Get().Targets
	targetID := wizard.TargetID(dashboard)
	if wizard.SelectionPending() {
		return false
	}
	if _, rejected := wizard.TargetRejection(dashboard, targetID); rejected {
		return false
	}
	return !wizardSizingFailed(wizard, targets[targetID])
}

// wizardSizingFailed is whether a sized target's size keeps the draft from
// going on. A draft without a size is fine: the daemon gives it the default.
func wizardSizingFailed(wizard WizardDraft, target core.TargetTemplate) bool {
	_, failure := wizard.SizingMut()
	return *failure != nil && target != nil && targetIsSized(target)
}

func (w *NewWizard) Step() WizardStep { return w.step }
func (w *NewWizard) SetStep(step WizardStep) {
	w.profileSelectionRequest = nil
	w.step = step
}
func (w *NewWizard) Profile(dashboard *DashboardState) int {
	if row, ok := dashboard.newWizardProfileRow(w.profile); ok {
		return row
	}
	return 0
}
func (w *NewWizard) SetProfile(dashboard *DashboardState, index int) {
	if choice, ok := dashboard.newWizardChoiceAt(index); ok {
		w.setProfileChoice(choice)
	}
}
func (w *NewWizard) SelectionPending() bool            { return w.profileSelectionRequest != nil }
func (w *NewWizard) SetTarget(id string)               { w.target = id }
func (w *NewWizard) TargetID(_ *DashboardState) string { return w.target }

// Return: New session has one way to open, and nothing to name.
func (w *NewWizard) Return(*DashboardState) wizardReturn { return wizardReturn{} }

func (w *NewWizard) ProfileStepSkipped() bool           { return w.profileStepSkipped }
func (w *NewWizard) SetProfileStepSkipped(skipped bool) { w.profileStepSkipped = skipped }
func (w *NewWizard) SkipsReview() bool                  { return draftSkipsReview(w) }
func (w *NewWizard) HasBack() bool                      { return draftHasBack(w) }
func (w *NewWizard) TargetStepSkipped() bool            { return w.targetStepSkipped }
func (w *NewWizard) SetTargetStepSkipped(skipped bool)  { w.targetStepSkipped = skipped }
func (w *NewWizard) Mounts() *MountWizard               { return &w.mounts }
func (w *NewWizard) MountsMut() *MountWizard            { return &w.mounts }
func (w *NewWizard) PathCheck() *string                 { return &w.pathCheck }
func (w *NewWizard) Form() *chat.Dialog[WizardControl]  { return &w.form }
func (w *NewWizard) FormMut() *chat.Dialog[WizardControl] {
	return &w.form
}
func (w *NewWizard) ResourceAllocation() core.SessionResourceAllocation {
	return w.resourceAllocation
}
func (w *NewWizard) ResourceEditor() *ResourceEditor    { return &w.resourceEditor }
func (w *NewWizard) ResourceEditorMut() *ResourceEditor { return &w.resourceEditor }

func (w *NewWizard) ProjectDefaultSize(dashboard *DashboardState) (*core.HostContainerSize, bool) {
	config := dashboard.config.Get()
	if w.step != WizardStepReview || core.IsBareProjectTarget(config.Targets[w.target]) {
		return nil, false
	}
	if w.goDirectory != "" {
		if w.checkedPlan == nil {
			return nil, false
		}
		return w.checkedPlan.bundleSize, true
	}
	return config.BundleContainerSize(w.bundle), true
}

func (w *NewWizard) StartsNewSession() bool { return true }

func (w *NewWizard) RememberContainerSize() (bool, bool) {
	return w.rememberContainerSize, true
}

func (w *NewWizard) LaunchError() (string, bool) {
	if w.remotePreflightError != nil {
		return *w.remotePreflightError, true
	}
	return "", false
}

func (w *NewWizard) SizingMut() (*core.SessionResourceAllocation, **string) {
	return &w.resourceAllocation, &w.sizingError
}

func (w *NewWizard) IntoMode() Mode {
	return ModeNew{w}
}

// PreviousAllocation: a new session has no earlier size to restore.
func (w *NewWizard) PreviousAllocation(dashboard *DashboardState) core.SessionResourceAllocation {
	return nil
}

// ReenterReview: creation asks nothing of the daemon before Create, so
// returning to the review only puts the draft back.
func (w *NewWizard) ReenterReview(dashboard *DashboardState) DashboardAction {
	if w.SkipsReview() {
		w.step = WizardStepLaunching
		w.form.RevealTop()
	}
	return dashboard.keep(w)
}

// A fast-start folder skips the project picker.
func (w *NewWizard) ReviewBackStep(dashboard *DashboardState) WizardStep {
	if target, ok := dashboard.config.Get().Targets[w.target]; ok && core.IsBareProjectTarget(target) {
		return WizardStepProjectDirectory
	}
	if w.goDirectory != "" {
		return WizardStepTarget
	}
	return WizardStepBundle
}

// NoteDraftChange: anything that changes what would be created invalidates
// the remote creation preflight. Removing an attachment, opening a fresh
// attachment editor and editing an unrelated field do not, because none of
// them changes the sources the preflight resolved.
func (w *NewWizard) NoteDraftChange(dashboard *DashboardState, change DraftChange) {
	if change == DraftChangeBundleSelected {
		w.bundleRemovalOutcome = nil
	}
	if change == DraftChangeTargetSelected {
		w.clearProjectErrors()
	}
	switch change {
	case DraftChangeBundleSelected, DraftChangeResourcesAdjusted, DraftChangeTargetSelected,
		DraftChangeAttachmentOpened, DraftChangeReviewLeft:
		dashboard.invalidateNewRemotePreflight(w)
	default:
	}
}

func (w *NewWizard) SubmitReview(dashboard *DashboardState) DashboardAction {
	return dashboard.preflightCreateSessionAction(w)
}

// ActivateExtra: the bundle creator and the project directory belong to
// creation alone. Back is handed back so the shared step machine runs it.
func (w *NewWizard) ActivateExtra(dashboard *DashboardState, id WizardControl) (DashboardAction, bool) {
	if w.step == WizardStepNewBundle {
		return dashboard.activateNewBundleControl(w, id), true
	}
	if w.step == WizardStepTarget && id == WizardControlRememberContainerSize {
		w.rememberContainerSize = !w.rememberContainerSize
		return dashboard.keep(w), true
	}
	if w.step == WizardStepBundle && id == WizardControlAdd {
		dashboard.invalidateNewRemotePreflight(w)
		w.openProjects(dashboard)
		return dashboard.keep(w), true
	}
	if w.step == WizardStepBundle && id == WizardControlRemoveBundle {
		return dashboard.beginBundleRemoval(w), true
	}
	if id == WizardControlBack {
		return nil, false
	}
	if w.step == WizardStepProjectDirectory {
		if id == WizardControlNewRepositoryUseExisting {
			return dashboard.submitNewRepository(w, true), true
		}
		if index, ok := id.RecentProjectIndex(); ok {
			if index < len(w.projectHistory) {
				w.projectHistoryIndex = index
				w.projectDirectory = chat.PathInputFromValue(w.projectHistory[index])
				w.clearProjectErrors()
				w.form.Focus(WizardControlProjectDirectory)
			}
			return dashboard.keep(w), true
		}
		if w.newRepository.enabled {
			return dashboard.submitNewRepository(w, false), true
		}
		return dashboard.validateNewProject(w), true
	}
	return nil, false
}

func (w *NewWizard) Advance(dashboard *DashboardState) DashboardAction {
	return dashboard.advanceNewWizard(w)
}

// ApplyExtraFieldEdit: the project directory and the bundle creator's
// source belong to creation alone. Up and Down on the project directory walk
// the host's remembered directories.
func (w *NewWizard) ApplyExtraFieldEdit(dashboard *DashboardState, id WizardControl, edit chat.FieldEdit) bool {
	switch id {
	case WizardControlProjectDirectory:
		if key, ok := edit.(chat.FieldEditKey); ok && len(w.projectHistory) > 0 {
			code := chat.KeyPressCode(key.Key)
			if code == tea.KeyUp || code == tea.KeyDown {
				if code == tea.KeyUp {
					if w.projectHistoryIndex == 0 {
						w.projectHistoryIndex = len(w.projectHistory) - 1
					} else {
						w.projectHistoryIndex--
					}
				} else {
					w.projectHistoryIndex = (w.projectHistoryIndex + 1) % len(w.projectHistory)
				}
				w.projectDirectory = chat.PathInputFromValue(w.projectHistory[w.projectHistoryIndex])
				w.clearProjectErrors()
				return true
			}
		}
		if chat.PathFieldApply(&w.projectDirectory, edit) == chat.EditOutcomeChanged {
			w.clearProjectErrors()
			dashboard.recordEventHandled()
		}
		return true
	case WizardControlProjectQuery:
		if chat.PathFieldApply(&w.projectPicker.query, edit) == chat.EditOutcomeChanged {
			w.projectPicker.githubQueryChanged()
			w.projectPicker.focusResults = false
			dashboard.recordEventHandled()
		}
		return true
	case WizardControlNewRepositoryName:
		if chat.PathFieldApply(&w.newRepository.name, edit) == chat.EditOutcomeChanged {
			w.clearProjectErrors()
			dashboard.recordEventHandled()
		}
		return true
	case WizardControlNewBundleSource:
		if w.creatingProject() {
			return true
		}
		if chat.PathFieldApply(&w.newBundleSource, edit) == chat.EditOutcomeChanged {
			w.projectPicker.creationError = nil
			dashboard.recordEventHandled()
		}
		return true
	default:
	}
	return false
}

func (w *NewWizard) ApplyExtraInteraction(dashboard *DashboardState, interaction chat.Interaction[WizardControl]) {
	if w.step == WizardStepTarget {
		if toggle, ok := interaction.(chat.InteractionToggle[WizardControl]); ok && toggle.ID == WizardControlRememberContainerSize {
			w.rememberContainerSize = !w.rememberContainerSize
			dashboard.recordEventHandled()
			return
		}
	}
	if w.step == WizardStepReview {
		if w.subagents.apply(interaction) {
			dashboard.recordEventHandled()
			return
		}
	}
	switch interaction := interaction.(type) {
	case chat.InteractionToggle[WizardControl]:
		switch interaction.ID {
		case WizardControlProfileList:
			if provider := w.focusedOrCollapsedProvider(dashboard); provider != nil {
				w.toggleProvider(provider)
				dashboard.recordEventHandled()
			}
		case WizardControlProjectMultiple:
			w.projectPicker.multiple = !w.projectPicker.multiple
			if !w.projectPicker.multiple {
				if w.newBundleSelected < len(w.newBundleRepositories) {
					source := w.newBundleRepositories[w.newBundleSelected]
					w.newBundleSource.SetValue(source)
					w.chooseProjectTab(dashboard, ProjectTabUrl)
					w.form.Focus(WizardControlNewBundleSource)
				}
				w.newBundleRepositories = nil
			}
			dashboard.recordEventHandled()
		case WizardControlNewRepository:
			w.newRepository.enabled = !w.newRepository.enabled
			w.clearProjectErrors()
			dashboard.recordEventHandled()
		case WizardControlNewRepositoryPublic:
			w.newRepository.public = !w.newRepository.public
			dashboard.recordEventHandled()
		case WizardControlCreateManagedWorktree:
			if options, ok := w.selectedWorktreeOptions(); ok && options.Available {
				w.createManagedWorktree = !w.createManagedWorktree
				dashboard.recordEventHandled()
			}
		default:
		}
	case chat.InteractionSelect[WizardControl]:
		switch interaction.ID {
		case WizardControlBundleList:
			ids := bundleIDsByRecentCreation(dashboard.config.Get(), dashboard.launchRecency)
			if interaction.Index >= 0 && interaction.Index < len(ids) && w.bundle != ids[interaction.Index] {
				w.NoteDraftChange(dashboard, DraftChangeBundleSelected)
				w.bundle = ids[interaction.Index]
			}
		case WizardControlProjectResults:
			w.projectPicker.selected = interaction.Index
		case WizardControlNewBundleRepositories:
			next := min(interaction.Index, max(len(w.newBundleRepositories)-1, 0))
			focused, ok := w.form.Focused()
			if w.newBundleSelected != next || !ok || focused != WizardControlNewBundleRepositories {
				w.newBundleSelected = next
				w.form.Focus(WizardControlNewBundleRepositories)
			}
		default:
		}
	}
}

func (w *NewWizard) HandleExtraShortcut(dashboard *DashboardState, key tea.KeyMsg) {
	if focused, ok := w.form.Focused(); w.step != WizardStepProfile || !ok || focused != WizardControlProfileList {
		return
	}
	w.handleProviderShortcut(dashboard, key)
}

func (w *profilePicker) handleProviderShortcut(dashboard *DashboardState, key tea.KeyMsg) {
	press, ok := key.(tea.KeyPressMsg)
	if !ok {
		return
	}
	switch chat.KeyPressCode(press) {
	case tea.KeyRight, 'l':
		provider := w.focusedOrCollapsedProvider(dashboard)
		if provider == nil {
			return
		}
		if _, expanded := w.effectiveExpandedProviders(dashboard)[provider]; !expanded {
			if w.expandedProviders == nil {
				w.expandedProviders = map[core.QuotaProvider]struct{}{}
			}
			w.expandedProviders[provider] = struct{}{}
			return
		}
		items := w.items(dashboard, w.effectiveExpandedProviders(dashboard))
		position := slices.IndexFunc(items, func(item ProfilePickerItem) bool {
			header, ok := item.(ProfilePickerItemProvider)
			return ok && header.Provider == provider
		})
		if position >= 0 && position+1 < len(items) {
			if profile, ok := items[position+1].(ProfilePickerItemProfile); ok {
				w.setProfileChoice(profileChoiceProfile(profile.ID))
			}
		}
	case tea.KeyLeft, 'h':
		if provider := w.focusedProvider; provider != nil {
			delete(w.expandedProviders, provider)
		} else if provider := w.providerOfChoice(dashboard); provider != nil {
			delete(w.expandedProviders, provider)
			if w.moveSessionID != "" {
				w.profile = ProfileChoice{}
			}
			w.focusedProvider = provider
		}
	}
}

// focusedOrCollapsedProvider is the focused provider header or, when none
// has focus, the selected profile's provider while its group is collapsed:
// Rust's `focused_provider.clone().or_else(..)` in the toggle and Right
// handlers.
func (w *profilePicker) focusedOrCollapsedProvider(dashboard *DashboardState) core.QuotaProvider {
	if w.focusedProvider != nil {
		return w.focusedProvider
	}
	provider := w.providerOfChoice(dashboard)
	if _, expanded := w.effectiveExpandedProviders(dashboard)[provider]; expanded {
		return nil
	}
	return provider
}

func (w *NewWizard) ProfileCount(dashboard *DashboardState) int {
	return dashboard.newWizardProfileCount()
}

func (w *NewWizard) ReconcileProfilePicker(dashboard *DashboardState) {
	if w.step == WizardStepProfile {
		w.profilePicker.reconcile(dashboard)
	}
}

func (w *profilePicker) reconcile(dashboard *DashboardState) {
	w.focusedProvider = w.effectiveFocusedProvider(dashboard)
	if w.moveSessionID == "" {
		w.expandedProviders = w.effectiveExpandedProviders(dashboard)
	}
}

func (w *profilePicker) ProfileListLen(dashboard *DashboardState) int {
	return len(w.items(dashboard, w.effectiveExpandedProviders(dashboard)))
}

func (w *profilePicker) ProfileListSelected(dashboard *DashboardState) int {
	focused := w.effectiveFocusedProvider(dashboard)
	expanded := w.effectiveExpandedProviders(dashboard)
	items := w.items(dashboard, expanded)
	if focused != nil {
		unavailable := w.moveSessionID != "" && (w.profile.Invalid || !w.providerOffered(dashboard, focused))
		if position := slices.IndexFunc(items, func(item ProfilePickerItem) bool {
			header, ok := item.(ProfilePickerItemProvider)
			return ok && header.Provider == focused && header.Unavailable == unavailable
		}); position >= 0 {
			return position
		}
	}
	var chosen int
	if w.profile.AutoPrimary {
		chosen = slices.IndexFunc(items, func(item ProfilePickerItem) bool {
			_, ok := item.(ProfilePickerItemAuto)
			return ok
		})
	} else {
		unavailable := w.moveSessionID != "" && !w.moveAccountEligible(dashboard)
		chosen = slices.IndexFunc(items, func(item ProfilePickerItem) bool {
			profile, ok := item.(ProfilePickerItemProfile)
			return ok && profile.ID == w.profile.ID && profile.Unavailable == unavailable
		})
	}
	if chosen >= 0 {
		return chosen
	}
	if provider := w.providerOfChoice(dashboard); provider != nil {
		if position := slices.IndexFunc(items, func(item ProfilePickerItem) bool {
			header, ok := item.(ProfilePickerItemProvider)
			return ok && header.Provider == provider
		}); position >= 0 {
			return position
		}
	}
	return 0
}

func (w *profilePicker) ProfileAdvanceEnabled(dashboard *DashboardState) bool {
	provider := w.effectiveFocusedProvider(dashboard)
	if w.profileSelectionRequest != nil {
		return false
	}
	if w.moveSessionID != "" {
		if provider != nil {
			return !w.profile.Invalid && !newWizardIsResolvingProvider(provider) && w.providerOffered(dashboard, provider)
		}
		return w.moveAccountEligible(dashboard)
	}
	return provider == nil || !newWizardIsResolvingProvider(provider)
}

func (w *profilePicker) SelectProfileRow(dashboard *DashboardState, row int, toggleProvider bool) {
	w.profileSelectionRequest = nil
	w.resolvedProfile = nil
	expanded := w.effectiveExpandedProviders(dashboard)
	items := w.items(dashboard, expanded)
	if row < 0 || row >= len(items) {
		return
	}
	switch item := items[row].(type) {
	case ProfilePickerItemAuto:
		w.focusedProvider = nil
		w.profile = profileChoiceAutoPrimary()
	case ProfilePickerItemProfile:
		if item.Unavailable {
			return
		}
		w.focusedProvider = nil
		w.profile = profileChoiceProfile(item.ID)
	case ProfilePickerItemProvider:
		if item.Unavailable {
			return
		}
		w.expandedProviders = expanded
		if w.moveSessionID != "" {
			w.profile = ProfileChoice{}
		}
		w.focusedProvider = item.Provider
		if toggleProvider {
			w.toggleProvider(item.Provider)
		}
	}
}

// TargetRejection: a new session can start on any offered target.
func (w *NewWizard) TargetRejection(dashboard *DashboardState, targetID string) (string, bool) {
	return dashboard.targetUnavailable(targetID)
}

// TargetCompatible: a new session can start on any target.
func (w *NewWizard) TargetCompatible(dashboard *DashboardState, targetID string) bool {
	return true
}

func (w *NewWizard) DismissUnfocusedExtraCompletions(focused *WizardControl) {
	if focused == nil || *focused != WizardControlProjectDirectory {
		w.projectDirectory.DismissCompletion()
	}
	if focused == nil || *focused != WizardControlNewBundleSource {
		w.newBundleSource.DismissCompletion()
	}
}

// FocusedExtraPathInput: the project directory lives on the target's
// machine; a bundle source is a controller path only when it is a path at
// all.
func (w *NewWizard) FocusedExtraPathInput(dashboard *DashboardState) (*chat.PathInput, core.CompletionHost, core.CompletionKind) {
	focused, ok := w.form.Focused()
	if !ok {
		return nil, nil, 0
	}
	switch {
	case focused == WizardControlProjectDirectory:
		host := core.CompletionHostTarget{ID: w.target}
		return &w.projectDirectory, host, core.CompletionKindDirectories
	case focused == WizardControlNewBundleSource && core.LooksLikePath(w.newBundleSource.Value()):
		return &w.newBundleSource, core.CompletionHostLocal{}, core.CompletionKindDirectories
	}
	return nil, nil, 0
}

func (w *NewWizard) DeclareExtraStep(dashboard *DashboardState, form *chat.Dialog[WizardControl]) {
	bundles := dashboard.config.Get().Bundles
	switch w.step {
	case WizardStepBundle:
		form.DeclareWithEnabled(
			WizardControlBundleList,
			chat.ControlKindChoiceList{Len: len(bundles), Identity: chat.ListKeys(bundleIDsByRecentCreation(dashboard.config.Get(), dashboard.launchRecency)...), Selected: w.bundleRow(dashboard)},
			len(bundles) > 0,
		)
		form.DeclareWithEnabled(WizardControlAdd, chat.ControlKindButton{}, true)
		form.DeclareWithEnabled(WizardControlRemoveBundle, chat.ControlKindButton{}, len(bundles) > 0)
		declareWizardButtons(form, w.HasBack(), len(bundles) > 0)
	case WizardStepProjectDirectory:
		form.DeclareWithEnabled(WizardControlProjectDirectory, w.projectDirectory.ControlKind(), true)
		form.SetFieldUsesVerticalKeys(WizardControlProjectDirectory, len(w.projectHistory) > 0)
		form.DeclareWithEnabled(WizardControlNewRepository, chat.ControlKindCheckbox{}, !w.creatingProject())
		if w.newRepository.enabled {
			w.newRepository.declare(form, w.offersExisting(), !w.creatingProject())
		}
		for index := range min(len(w.projectHistory), 5) {
			form.DeclareWithEnabled(WizardControlRecentProject(index), chat.ControlKindButton{Identity: chat.ListKeys(w.projectHistory[index])}, true)
		}
		if dashboard.offersAddMachine(w) {
			declareWizardButtons(form, w.HasBack(), true, WizardControlAddMachine)
		} else {
			declareWizardButtons(form, w.HasBack(), true)
		}
	case WizardStepNewBundle:
		w.declareProjectControls(form)
	default:
		panic(fmt.Sprintf("%v is declared by declareWizardControls", w.step))
	}
}

// InputLocked freezes the form while its projectRequest waits for an answer.
func (w *NewWizard) InputLocked() bool {
	return w.projectRequest.id != 0
}

// askProject makes the draft wait for a new project request and returns its
// id.
func (d *DashboardState) askProject(wizard *NewWizard, removal bool) uint64 {
	d.nextProjectRequestID++
	wizard.projectRequest = projectRequest{id: d.nextProjectRequestID, removal: removal}
	return wizard.projectRequest.id
}

// answerProject unlocks the draft that waits for project request id, on screen
// or under a confirmation, and gives it the answer. It does nothing when that
// wizard has closed: another wizard must not take the answer for its own.
func (d *DashboardState) answerProject(id uint64, answer func(*NewWizard)) {
	d.underOverlays(func() {
		if mode, ok := d.mode.(ModeNew); ok && id != 0 && mode.projectRequest.id == id {
			mode.projectRequest = projectRequest{}
			answer(mode.NewWizard)
		}
	})
}

// onProjectStep says whether the wizard is still on the step that asked for a
// project, so the answer can move it on: the lock keeps it there unless a
// config reload sent it back to choose its profile or target again. What was
// created is the draft's either way.
func (w *NewWizard) onProjectStep() bool {
	return w.step != WizardStepProfile && w.step != WizardStepTarget
}

// HandleStepEvent: the bundle creator and the project directory are all
// text field, so they consume every event the form did not: no shortcut key
// may edit a field while a footer button owns focus.
func (w *NewWizard) HandleStepEvent(dashboard *DashboardState, event tea.Msg) bool {
	if w.step == WizardStepNewBundle {
		if key, ok := event.(tea.KeyMsg); ok && key.Key().Code == tea.KeyDelete {
			if focused, ok := w.form.Focused(); ok && focused == WizardControlNewBundleRepositories {
				w.removeSelectedNewBundleRepository()
			}
		}
		return true
	}
	return w.step == WizardStepProjectDirectory
}

func (w *NewWizard) DeclareReviewExtras(dashboard *DashboardState, form *chat.Dialog[WizardControl]) bool {
	config := dashboard.config.Get()
	target := config.Targets[w.target]
	// Isolated targets have no worktree choice, so the control only exists
	// for a bare project directory.
	if core.IsBareProjectTarget(target) {
		options, ok := w.selectedWorktreeOptions()
		form.DeclareWithEnabled(WizardControlCreateManagedWorktree, chat.ControlKindCheckbox{}, ok && options.Available)
	}
	w.subagents.declare(form)
	if listed, _, _ := dashboard.reviewAttachments(w); listed {
		declareReviewAttachments(form, &w.mounts)
	}
	return w.reviewSubmitEnabled(dashboard, dashboard.museWorkspaceConflicts(w))
}

func (w *NewWizard) reviewError(d *DashboardState) *string {
	request := w.providerSelectionRequest(d)
	if request == nil {
		return w.remotePreflightError
	}
	if refusal := w.resolvedProfile.refused; refusal != nil && refusal.answers(request, d.config.Revision()) {
		return &refusal.message
	}
	return nil
}

func (w *NewWizard) setProviderRefusal(refusal *providerRefusal) {
	resolved := *w.resolvedProfile
	resolved.refused = refusal
	w.resolvedProfile = &resolved
}

func (w *NewWizard) reviewSubmitEnabled(dashboard *DashboardState, conflicts []string) bool {
	target := dashboard.config.Get().Targets[w.target]
	_, checked := w.selectedWorktreeOptions()
	ready := w.reviewError(dashboard) != nil || (w.providerSelectionRequest(dashboard) == nil && (!core.IsBareProjectTarget(target) || checked))
	_, subagentError := w.subagents.error()
	return ready && !w.remotePreflightInFlight && !subagentError && len(conflicts) == 0
}

func (w *ResumeWizard) Step() WizardStep { return w.step }
func (w *ResumeWizard) SetStep(step WizardStep) {
	if w.step != step {
		w.expireMoveHandoff()
		if step == WizardStepTarget || step == WizardStepProfile {
			w.drawRefusal = nil
		}
		// A draw asked for on the step being left must not advance from
		// the step shown now.
		w.picker.profileSelectionRequest = nil
	}
	w.step = step
}
func (w *ResumeWizard) Profile(d *DashboardState) int {
	return slices.IndexFunc(d.resumeWizardProfiles(w), func(p CompatibleProfile) bool { return p.ID == w.picker.profile.ID })
}
func (w *ResumeWizard) SetProfile(d *DashboardState, index int) {
	profiles := d.resumeWizardProfiles(w)
	if index >= 0 && index < len(profiles) {
		w.picker.setProfileChoice(profileChoiceProfile(profiles[index].ID))
	}
}
func (w *ResumeWizard) SelectionPending() bool {
	return w.moving && w.picker.profileSelectionRequest != nil
}
func (w *ResumeWizard) SetTarget(id string) { w.target = id }
func (w *ResumeWizard) TargetID(dashboard *DashboardState) string {
	if w.destinationLocked() {
		return *w.retry.Selection.TargetTemplateID
	}
	if w.moving {
		if id, locked := dashboard.fixedMoveTargetID(w.sessionID); locked {
			return id
		}
	}
	return w.target
}

// Return: which session or archive this wizard resumes, restores or moves,
// with the draft's choices by id.
func (w *ResumeWizard) Return(dashboard *DashboardState) wizardReturn {
	targetID := w.TargetID(dashboard)
	back := wizardReturn{
		resume:      true,
		sessionID:   w.sessionID,
		workspaceID: w.workspaceID,
		source:      w.source,
		title:       w.title,
		moving:      w.moving,
		targetID:    &targetID,
	}
	if w.moving {
		back.moveChoice = w.picker.profile
		back.moveProvider = w.picker.focusedProvider
	}
	if !w.moving && w.picker.profile.ID != "" {
		id := w.picker.profile.ID
		back.profileID = &id
	}
	return back
}
func (w *ResumeWizard) ProfileStepSkipped() bool           { return w.profileStepSkipped }
func (w *ResumeWizard) SetProfileStepSkipped(skipped bool) { w.profileStepSkipped = skipped }
func (w *ResumeWizard) destinationLocked() bool {
	return w.retry != nil && w.retry.HoldsRetryState()
}

// launchSubmitted reports whether the person confirmed the launch and the
// dashboard has not taken it yet. Only a Move waits like that, until
// TakeMovePreparation checks it again and closes the wizard. A Resume in
// Launching has skipped its review and waits on the checks before the launch.
// The directory editor waits for its own check, which is not a launch either.
func (w *ResumeWizard) launchSubmitted() bool {
	return w.moving && w.step != WizardStepMounts && w.form.SubmissionPending()
}

func (w *ResumeWizard) HasBack() bool {
	return !w.destinationLocked() && draftHasBack(w)
}
func (w *ResumeWizard) TargetStepSkipped() bool           { return w.targetStepSkipped }
func (w *ResumeWizard) SetTargetStepSkipped(skipped bool) { w.targetStepSkipped = skipped }
func (w *ResumeWizard) Mounts() *MountWizard              { return &w.mounts }
func (w *ResumeWizard) MountsMut() *MountWizard           { return &w.mounts }
func (w *ResumeWizard) PathCheck() *string                { return &w.pathCheck }
func (w *ResumeWizard) Form() *chat.Dialog[WizardControl] { return &w.form }
func (w *ResumeWizard) FormMut() *chat.Dialog[WizardControl] {
	return &w.form
}
func (w *ResumeWizard) ResourceAllocation() core.SessionResourceAllocation {
	return w.resourceAllocation
}
func (w *ResumeWizard) ResourceEditor() *ResourceEditor    { return &w.resourceEditor }
func (w *ResumeWizard) ResourceEditorMut() *ResourceEditor { return &w.resourceEditor }

func (w *ResumeWizard) ProjectDefaultSize(dashboard *DashboardState) (*core.HostContainerSize, bool) {
	if session := dashboard.SessionRecord(w.sessionID); session != nil {
		return dashboard.config.Get().BundleContainerSize(session.BundleID), true
	}
	return nil, false
}

func (w *ResumeWizard) StartsNewSession() bool { return w.source == ResumeSourceArchive }

// RememberContainerSize: only the new-session wizard offers the
// save-as-default checkbox.
func (w *ResumeWizard) RememberContainerSize() (bool, bool) {
	return false, false
}

func (w *ResumeWizard) LaunchError() (string, bool) {
	if w.preparationError != nil {
		return w.preparationError.Text(), true
	}
	for _, failure := range []*string{w.preflightError, w.mounts.error} {
		if failure != nil {
			return *failure, true
		}
	}
	return "", false
}

func (w *ResumeWizard) SkipsReview() bool {
	return !w.moving && !w.choiceReplaced && draftSkipsReview(w)
}

func (w *ResumeWizard) SizingMut() (*core.SessionResourceAllocation, **string) {
	return &w.resourceAllocation, &w.sizingError
}

func (w *ResumeWizard) IntoMode() Mode {
	return ModeResume{w}
}

// PreviousAllocation: a resume starts from the size the session already ran
// with.
func (w *ResumeWizard) PreviousAllocation(dashboard *DashboardState) core.SessionResourceAllocation {
	if session := dashboard.SessionRecord(w.sessionID); session != nil {
		return session.ResourceAllocation
	}
	return nil
}

func (w *ResumeWizard) ReenterReview(dashboard *DashboardState) DashboardAction {
	if w.SkipsReview() {
		w.step = WizardStepLaunching
		w.form.RevealTop()
		if !w.moving {
			return dashboard.preflightResumeSessionAction(w)
		}
	}
	if !w.moving {
		return dashboard.keep(w)
	}
	return dashboard.requestMovePreparationForReview(w)
}

// ReviewBackStep: resume has no bundle or project step, so Back returns to
// the target picker, or to the profile picker when the target step was
// skipped.
func (w *ResumeWizard) ReviewBackStep(dashboard *DashboardState) WizardStep {
	if w.targetStepSkipped {
		return WizardStepProfile
	}
	return WizardStepTarget
}

// NoteDraftChange: a move preparation describes one exact destination
// draft, so every edit but a bundle choice (which resume has no step for)
// discards it.
func (w *ResumeWizard) NoteDraftChange(dashboard *DashboardState, change DraftChange) {
	switch change {
	case DraftChangeTargetSelected, DraftChangeProfileSelected, DraftChangeResourcesAdjusted:
		w.noteDestinationChange(dashboard)
	case DraftChangeBundleSelected:
	default:
		dashboard.EndResumePreflight()
		invalidateMovePreparation(w)
	}
}

func (w *ResumeWizard) SubmitReview(dashboard *DashboardState) DashboardAction {
	if w.drawRefused(dashboard) {
		return dashboard.drawMoveProfile(w, w.drawRefusal.request)
	}
	return dashboard.preflightResumeSessionAction(w)
}

func (w *ResumeWizard) ActivateExtra(dashboard *DashboardState, id WizardControl) (DashboardAction, bool) {
	return nil, false
}

func (w *ResumeWizard) Advance(dashboard *DashboardState) DashboardAction {
	return dashboard.advanceResumeWizard(w)
}

// ApplyExtraFieldEdit: resume edits only the attachment editor's fields.
func (w *ResumeWizard) ApplyExtraFieldEdit(dashboard *DashboardState, id WizardControl, edit chat.FieldEdit) bool {
	return false
}

func (w *ResumeWizard) ApplyExtraInteraction(dashboard *DashboardState, interaction chat.Interaction[WizardControl]) {
	if w.subagentChoiceApplies(dashboard) {
		if w.subagents.apply(interaction) {
			invalidateMovePreparation(w)
			dashboard.recordEventHandled()
			return
		}
	}
	toggle, ok := interaction.(chat.InteractionToggle[WizardControl])
	if !ok {
		return
	}
	if toggle.ID == WizardControlDiscardQueue {
		w.toggleQueue(dashboard)
	} else {
		w.toggleMoveConsent(toggle.ID)
	}
}

// HandleExtraShortcut: `q` on the review toggles whether queued work is
// discarded, but only when there is queued work to decide about.
func (w *ResumeWizard) HandleExtraShortcut(dashboard *DashboardState, key tea.KeyMsg) {
	if w.moving && w.step == WizardStepProfile {
		if focused, ok := w.form.Focused(); ok && focused == WizardControlProfileList {
			picker := &w.picker
			oldChoice, oldFocus := picker.profile, picker.focusedProvider
			picker.handleProviderShortcut(dashboard, key)
			if oldChoice != picker.profile || oldFocus != picker.focusedProvider {
				w.noteDestinationChange(dashboard)
			}
		}
	}
	press, ok := key.(tea.KeyPressMsg)
	if !ok || w.step != WizardStepReview {
		return
	}
	switch chat.KeyPressCode(press) {
	case 'q':
		if w.form.Shows(WizardControlDiscardQueue) {
			w.toggleQueue(dashboard)
		}
	case 'v':
		w.consent.viewingAll = !w.consent.viewingAll
	}
}

func (w *ResumeWizard) ProfileCount(dashboard *DashboardState) int {
	return len(dashboard.resumeWizardProfiles(w))
}

func (w *ResumeWizard) ReconcileProfilePicker(dashboard *DashboardState) {
	if !w.moving || (w.step != WizardStepProfile && w.step != WizardStepTarget) {
		return
	}
	w.dropStaleDraw(dashboard)
	if w.step == WizardStepProfile {
		w.picker.reconcile(dashboard)
	}
}

// dropStaleDraw drops a Move's draw in flight that no longer answers what
// the draft asks (drawCurrent), so the wizard stops waiting for a reply it
// will refuse.
func (w *ResumeWizard) dropStaleDraw(dashboard *DashboardState) {
	if pending := w.picker.profileSelectionRequest; pending != nil && !w.drawCurrent(dashboard, pending) {
		w.picker.profileSelectionRequest = nil
	}
}

func (w *ResumeWizard) ProfileListLen(dashboard *DashboardState) int {
	if w.moving {
		return w.picker.ProfileListLen(dashboard)
	}
	return w.ProfileCount(dashboard)
}

func (w *ResumeWizard) ProfileListSelected(dashboard *DashboardState) int {
	if w.moving {
		return w.picker.ProfileListSelected(dashboard)
	}
	return w.Profile(dashboard)
}

func (w *ResumeWizard) ProfileAdvanceEnabled(dashboard *DashboardState) bool {
	if w.moving {
		return w.picker.ProfileAdvanceEnabled(dashboard)
	}
	return true
}

func (w *ResumeWizard) SelectProfileRow(dashboard *DashboardState, row int, toggleProvider bool) {
	if w.moving {
		w.picker.SelectProfileRow(dashboard, row, toggleProvider)
		return
	}
	w.SetProfile(dashboard, row)
}

func (w *ResumeWizard) TargetRejection(dashboard *DashboardState, targetID string) (string, bool) {
	return dashboard.resumeTargetRejection(w.sessionID, targetID)
}

func (w *ResumeWizard) TargetCompatible(dashboard *DashboardState, targetID string) bool {
	_, incompatible := dashboard.resumeTargetIncompatibility(w.sessionID, targetID)
	return !incompatible
}

func (w *ResumeWizard) DeclareExtraStep(dashboard *DashboardState, form *chat.Dialog[WizardControl]) {
	panic("invalid resume wizard step")
}

// InputLocked: a resume never waits on a background job before accepting
// input.
func (w *ResumeWizard) InputLocked() bool {
	return false
}

// HandleStepEvent: resume has no step outside the shared ones.
func (w *ResumeWizard) HandleStepEvent(dashboard *DashboardState, event tea.Msg) bool {
	return false
}

func (w *ResumeWizard) DismissUnfocusedExtraCompletions(focused *WizardControl) {}

func (w *ResumeWizard) FocusedExtraPathInput(dashboard *DashboardState) (*chat.PathInput, core.CompletionHost, core.CompletionKind) {
	return nil, nil, 0
}

func (w *ResumeWizard) DeclareReviewExtras(dashboard *DashboardState, form *chat.Dialog[WizardControl]) bool {
	for _, box := range w.consent.boxes() {
		form.DeclareWithEnabled(box.id, chat.ControlKindCheckbox{}, box.enabled)
	}
	if w.subagentChoiceApplies(dashboard) {
		w.subagents.declare(form)
	}
	if listed, fixed, _ := dashboard.reviewAttachments(w); listed && !fixed {
		declareReviewAttachments(form, &w.mounts)
	}
	if queue := w.reviewQueue(dashboard); queue != nil {
		form.DeclareWithEnabled(WizardControlDiscardQueue, chat.ControlKindCheckbox{}, !queue.locked)
	}
	return w.submitEnabled(dashboard)
}

// submitEnabled reports whether the review's Resume, Move or Retry can be
// pressed.
func (w *ResumeWizard) submitEnabled(dashboard *DashboardState) bool {
	if w.drawRefused(dashboard) {
		return true
	}
	if w.invalidDelegation(dashboard) {
		return false
	}
	if !w.moving {
		return true
	}
	ready := w.preparation != nil && !w.consent.missing()
	return w.picker.profileSelectionRequest == nil && dashboard.moveDraw(w) == nil && w.picker.moveAccountEligible(dashboard) &&
		(ready || w.preparationError != nil)
}

// expireMoveHandoff expires a deferred handoff when the draft changes.
func (w *ResumeWizard) expireMoveHandoff() {
	if w.moving {
		w.form.SetSubmissionPending(false)
	}
}

func (w *ResumeWizard) noteDestinationChange(d *DashboardState) {
	// A conversion prompt still holds the old launch after the Resume
	// check has finished. Expire both when the destination changes.
	if !w.moving || d.resumePreflightInFlight() {
		d.invalidateSessionPreflight()
	}
	invalidateMovePreparation(w)
	// A draw in flight was asked for the destination before the change.
	w.picker.profileSelectionRequest = nil
}

// destinationProfile is the profile this resume or move lands on.
func (w *ResumeWizard) destinationProfile() string { return w.picker.profile.ID }

// keep puts a wizard draft back on screen unchanged.
func (d *DashboardState) keep(wizard WizardDraft) DashboardAction {
	d.mode = wizard.IntoMode()
	if mode, ok := d.mode.(ModeNew); ok {
		d.newWizardExpandedProviders = maps.Clone(mode.expandedProviders)
	}
	return DashboardActionNone{}
}

func (w *profilePicker) ProfileIdentity(d *DashboardState) chat.ListIdentity {
	return chat.ListKeysOf(w.items(d, w.effectiveExpandedProviders(d)), func(item ProfilePickerItem) string {
		switch v := item.(type) {
		case ProfilePickerItemAuto:
			return "auto"
		case ProfilePickerItemProvider:
			return fmt.Sprintf("provider:%#v", v.Provider)
		case ProfilePickerItemProfile:
			return "profile:" + v.ID
		}
		panic("unknown profile picker item")
	})
}

func (w *ResumeWizard) ProfileIdentity(d *DashboardState) chat.ListIdentity {
	if w.moving {
		return w.picker.ProfileIdentity(d)
	}
	return chat.ListKeysOf(d.resumeWizardProfiles(w), func(p CompatibleProfile) string { return p.ID })
}

func mountIdentity(mounts []core.AdditionalMount) chat.ListIdentity {
	return chat.ListKeysOf(mounts, func(m core.AdditionalMount) string {
		return string(chat.ListKeys(m.Source, m.Destination, string(m.Access)))
	})
}
