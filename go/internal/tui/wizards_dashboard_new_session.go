// Port of mj-tui/src/wizards/dashboard/new_session.rs.

// The new-session wizard's steps, its prerequisite checks, and the launch
// request it ends in, plus project bundle creation and removal.

package tui

import (
	"errors"
	"slices"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/chat"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

func (d *DashboardState) validateNewProject(wizard *NewWizard) DashboardAction {
	directory := strings.TrimSpace(wizard.projectDirectory.Value())
	if directory == "" {
		message := l10n.T("Project directory cannot be empty.")
		wizard.projectDirectoryError = &message
	} else if err := core.ValidateAbsoluteInput(directory); err != nil {
		message := err.Error()
		wizard.projectDirectoryError = &message
	} else {
		targetTemplateID := wizard.target
		wizard.projectDirectoryError = nil
		d.startWizardPathCheck(wizard, &wizard.projectDirectory)
		return DashboardActionValidateProjectDirectory{
			TargetTemplateID: targetTemplateID,
			Directory:        directory,
		}
	}
	d.mode = ModeNew{wizard}
	return DashboardActionNone{}
}

func (d *DashboardState) advanceNewWizard(wizard *NewWizard) DashboardAction {
	if request := wizard.providerSelectionRequest(d); request != nil {
		if wizard.profileSelectionRequest != nil {
			d.mode = ModeNew{wizard}
			return DashboardActionNone{}
		}
		d.invalidateNewRemotePreflight(wizard)
		generation := d.SessionPreflightGeneration()
		wizard.profileSelectionRequest = &ProviderSelection{Generation: generation, Request: *request}
		d.profileSelection = profileSelectionNotice{generation, d.notices.Set(l10n.T("Selecting profile…"))}
		d.mode = ModeNew{wizard}
		return DashboardActionSelectProviderProfile{
			Request:    *request,
			Generation: generation,
		}
	}
	return d.advanceNewWizardStep(wizard)
}

func (d *DashboardState) advanceNewWizardStep(wizard *NewWizard) DashboardAction {
	config := d.config.Get()
	switch wizard.step {
	case WizardStepProfile:
		wizard.step = WizardStepTarget
		if d.skipTargetStep(wizard) {
			return d.advanceNewWizard(wizard)
		}
		wizard.form.Focus(stepInitial(wizard.step))
		d.initializeWizardResources(wizard)
		d.mode = ModeNew{wizard}
		return DashboardActionNone{}
	case WizardStepBundle:
		wizard.step = WizardStepReview
		wizard.form.Focus(WizardControlSubmit)
		d.mode = ModeNew{wizard}
		return DashboardActionNone{}
	case WizardStepTarget:
		targetTemplateID := wizard.target
		if reason, ok := d.targetUnavailable(targetTemplateID); ok {
			d.notices.Set(reason)
			d.mode = ModeNew{wizard}
			return DashboardActionNone{}
		}
		target, ok := config.Targets[targetTemplateID]
		if !ok {
			panic("selected target is present in config")
		}
		if wizardSizingFailed(wizard, target) {
			d.notices.Set(*wizard.sizingError)
			d.mode = ModeNew{wizard}
			return DashboardActionNone{}
		}
		wizard.goDirectory = ""
		_, localBare := target.(core.TargetTemplateLocalBare)
		if goMode := d.goMode; goMode != nil {
			if !core.IsBareProjectTarget(target) {
				wizard.goDirectory = goMode.Directory
				wizard.bundle = ""
				d.invalidateNewRemotePreflight(wizard)
				wizard.step = WizardStepReview
				wizard.form.Focus(WizardControlSubmit)
				d.mode = ModeNew{wizard}
				return DashboardActionNone{}
			}
			if localBare {
				wizard.projectDirectory = chat.PathInputFromValue(goMode.Directory)
			} else {
				directory := ""
				if recipe := goMode.Recipe; recipe != nil && recipe.TargetID == targetTemplateID && recipe.ProjectDirectory != nil {
					directory = *recipe.ProjectDirectory
				}
				wizard.projectDirectory = chat.PathInputFromValue(directory)
			}
		}
		state := d.state.Get()
		if core.IsBareProjectTarget(target) {
			wizard.projectHistory = nil
			if host, ok := core.ProjectHistoryHost(target); ok {
				wizard.projectHistory = slices.Clone(state.ProjectDirectories(host))
			}
			wizard.projectHistoryIndex = 0
			// A local project starts as the repository `mj` was started in;
			// otherwise the most recent project.
			var launch *string
			if localBare {
				launch = d.launchProjectDirectory
			}
			var recent *string
			if d.recentLaunch != nil && d.recentLaunch.TargetID == targetTemplateID {
				recent = d.recentLaunch.ProjectDirectory
			}
			if d.goMode == nil && wizard.projectDirectory.IsEmpty() {
				directory := launch
				if directory == nil {
					directory = recent
				}
				if directory == nil && len(wizard.projectHistory) > 0 {
					directory = &wizard.projectHistory[0]
				}
				if directory != nil {
					wizard.projectDirectory = chat.PathInputFromValue(*directory)
				}
			}
			wizard.step = WizardStepProjectDirectory
		} else {
			wizard.mounts.historySelected = ""
			wizard.step = WizardStepBundle
		}
		if wizard.step == WizardStepBundle && len(config.Bundles) == 0 {
			wizard.openProjects(d)
		} else {
			wizard.form.Focus(stepInitial(wizard.step))
		}
		d.mode = ModeNew{wizard}
		return DashboardActionNone{}
	case WizardStepReview, WizardStepLaunching:
		panic("review input is handled before picker navigation")
	case WizardStepMounts:
		panic("mount input is handled before picker navigation")
	case WizardStepNewBundle:
		panic("bundle input is handled above")
	default:
		panic("project directory input is handled above")
	}
}

// ApplyProviderProfileSelection: only the current provider request may
// choose a profile or advance its page.
func (d *DashboardState) ApplyProviderProfileSelection(generation uint64, profileID string, err error) (action DashboardAction) {
	if d.profileSelection.generation == generation {
		// The request is over, also when the draft that asked is gone.
		d.notices.Clear(d.profileSelection.notice)
	}
	action = DashboardActionNone{}
	d.underOverlays(func() { action = d.applyProviderProfileSelection(generation, profileID, err) })
	return action
}

func (d *DashboardState) applyProviderProfileSelection(generation uint64, profileID string, err error) DashboardAction {
	if mode, ok := d.mode.(ModeResume); ok && mode.moving {
		wizard, picker := mode.ResumeWizard, &mode.picker
		stamp := picker.profileSelectionRequest
		if stamp == nil || stamp.Generation != generation {
			return DashboardActionNone{}
		}
		picker.profileSelectionRequest = nil

		// Only a draft that still asks the same question takes the answer.
		if !wizard.drawCurrent(d, stamp) {
			return DashboardActionNone{}
		}
		if !picker.providerOffered(d, stamp.Request.Provider) {
			// The provider may disappear while a dialog covers the wizard.
			// Reconcile now so Review cannot keep asking for it.
			wizard.drawRefusal = nil
			d.reconcileResumeDestination()
			return DashboardActionNone{}
		}
		profiles := d.resumeWizardProfiles(wizard)
		index := slices.IndexFunc(profiles, func(p CompatibleProfile) bool { return p.ID == profileID })
		if err == nil && (index < 0 || newWizardProviderForProfile(d, profileID) != stamp.Request.Provider) {
			err = errors.New(l10n.F("Selected profile %s is no longer available. Choose a profile again.", profileID))
		}
		if err != nil {
			message, refused := client.RefusalText(err)
			if !refused {
				message = l10n.F("Could not select profile: %s", err.Error())
			}
			// Advance only when removing directories on Review can resolve the refusal.
			_, fixed, _ := d.reviewAttachments(wizard)
			canRemove := stamp.Request.HasAdditionalMounts && !fixed && client.IsWorkspaceLaunchRefusal(err)
			if wizard.step != WizardStepReview && !canRemove {
				d.notices.Set(message)
				return DashboardActionNone{}
			}
			wizard.drawRefusal = &providerRefusal{providerDraw{stamp.Request, stamp.ConfigRevision}, message}
			if wizard.step != WizardStepReview {
				// Review keeps confirmed accounts across config reloads. A failed
				// destination redraw must leave only the provider selected.
				picker.setProfileChoice(ProfileChoice{})
				picker.focusedProvider = stamp.Request.Provider
				return d.advanceResumeWizard(wizard)
			}
			return DashboardActionNone{}
		}
		picker.setProfileChoice(ProfileChoice{
			ID: profileID, ExpectedProvider: stamp.Request.Provider,
			Settings: drawSettingsOf(&stamp.Request), Target: *stamp.Request.TargetTemplateID, ConfigRevision: stamp.ConfigRevision,
		})
		if wizard.step == WizardStepReview {
			return d.requestMovePreparationForReview(wizard)
		}
		return d.advanceResumeWizard(wizard)
	}
	// The reply to the request in flight settles it, whatever the draft asks
	// now; a reply to any other request is refused.
	wizard, ok := d.mode.(ModeNew)
	stamped := ok && generation == d.SessionPreflightGeneration() &&
		wizard.profileSelectionRequest != nil && wizard.profileSelectionRequest.Generation == generation
	if !stamped {
		return DashboardActionNone{}
	}
	d.mode = ModeDashboard{}
	asked := wizard.profileSelectionRequest.Request
	wizard.profileSelectionRequest = nil
	// Only a draft that still asks the same question may take the answer;
	// its group or choice may have gone while the daemon worked.
	if current := wizard.providerSelectionRequest(d); current == nil || !providerSelectionRequestsEqual(&asked, current) {
		d.mode = wizard
		return DashboardActionNone{}
	}
	if err == nil && !d.profileOffered(profileID) {
		err = errors.New(l10n.F("Selected profile %s is no longer available. Choose a profile again.", profileID))
	}
	if err != nil {
		message, refused := client.RefusalText(err)
		if !refused {
			message = l10n.F("Could not select profile: %s", err.Error())
		}
		if wizard.step == WizardStepReview {
			wizard.setProviderRefusal(&providerRefusal{providerDraw{asked, d.config.Revision()}, message})
		} else {
			d.notices.Set(message)
		}
		d.mode = wizard
		return DashboardActionNone{}
	}
	provider := wizard.selectedProvider(d)
	if provider == nil && wizard.resolvedProfile != nil {
		provider = wizard.resolvedProfile.provider
	}
	wizard.setProfileChoice(profileChoiceProfile(profileID))
	if provider != nil {
		// The next request pins the returned account, even if it replaced the old pin.
		asked.ProfileID = &profileID
		wizard.resolvedProfile = &newWizardResolvedProfile{id: profileID, provider: provider, confirmed: providerDraw{asked, d.config.Revision()}}
	}
	wizard.subagents.refreshCreateFromState(profileID, provider, d.config.Get(), d.state.Get())
	if wizard.step == WizardStepReview {
		d.mode = wizard
		return DashboardActionNone{}
	}
	return d.advanceNewWizardStep(wizard.NewWizard)
}

// reissueStaleProviderSelection asks again for a provider selection whose
// configuration changed under it, when it still asks the same question. A
// choice the reload changed is not asked for: the draft shows the changed
// page instead.
func (d *DashboardState) reissueStaleProviderSelection() (DashboardAction, bool) {
	generation := d.SessionPreflightGeneration()
	mode, ok := d.mode.(ModeNew)
	if !ok {
		return nil, false
	}
	wizard := mode.NewWizard
	stamp := wizard.profileSelectionRequest
	if stamp == nil || stamp.Generation == generation {
		return nil, false
	}
	request := wizard.providerSelectionRequest(d)
	unchanged := request != nil && providerSelectionRequestsEqual(request, &stamp.Request)
	d.mode = ModeDashboard{}
	wizard.profileSelectionRequest = nil
	if unchanged {
		return d.advanceNewWizard(wizard), true
	}
	d.mode = ModeNew{wizard}
	return DashboardActionNone{}, true
}

func (d *DashboardState) createSessionAction(wizard *NewWizard) DashboardAction {
	action := d.createSessionActionWithoutClosing(wizard)
	d.CancelModal()
	return action
}

func (d *DashboardState) cancelNewProfileSelection(wizard *NewWizard) {
	if pending := wizard.profileSelectionRequest; pending != nil && pending.Generation == d.profileSelection.generation {
		d.notices.Clear(d.profileSelection.notice)
	}
	wizard.profileSelectionRequest = nil
}

func (d *DashboardState) invalidateNewRemotePreflight(wizard *NewWizard) {
	d.invalidateSessionPreflight()
	d.cancelNewProfileSelection(wizard)
	wizard.checkedPlan = nil
	wizard.remotePreflightInFlight = false
	wizard.remotePreflightError = nil
}

// preflightCreateSessionAction: Create launches an isolated session only
// from a completed prerequisite check. Retry clears the failure so
// TakePrerequisiteCheck starts the check again. A launch registration refuses
// is never submitted, even when a configuration change made it so after its
// check passed.
func (d *DashboardState) preflightCreateSessionAction(wizard *NewWizard) DashboardAction {
	config := d.config.Get()
	targetTemplateID := wizard.target
	target, present := config.Targets[targetTemplateID]
	if wizard.providerSelectionRequest(d) != nil {
		wizard.setProviderRefusal(nil)
		d.mode = ModeNew{wizard}
		return DashboardActionNone{}
	}
	if !present || len(d.museWorkspaceConflicts(wizard)) != 0 {
		d.mode = ModeNew{wizard}
		return DashboardActionNone{}
	}
	if !core.IsBareProjectTarget(target) {
		if wizard.checkedPlan != nil && wizard.remotePreflightError == nil {
			return d.createSessionAction(wizard)
		}
		wizard.remotePreflightError = nil
		d.mode = ModeNew{wizard}
		return DashboardActionNone{}
	}
	if _, ok := wizard.selectedWorktreeOptions(); !ok {
		wizard.remotePreflightError = nil
		d.mode = ModeNew{wizard}
		return DashboardActionNone{}
	}
	return d.createSessionAction(wizard)
}

// TakePrerequisiteCheck starts the prerequisite check an isolated creation
// review needs before Create is enabled: attached directories first, then
// network sources. The dashboard loop asks after every event and background
// update, so a review never waits on a check that nothing started, whichever
// path opened it.
func (d *DashboardState) TakePrerequisiteCheck() (DashboardAction, bool) {
	if action, ok := d.reissueStaleProviderSelection(); ok && !wizardActionIsNone(action) {
		return action, true
	}
	if action := d.takeProfileHydration(); action != nil {
		return action, true
	}
	if action := d.takeSubagentDiscovery(); action != nil {
		return action, true
	}
	if action := d.takeSetupSubagentChoices(); action != nil {
		return action, true
	}
	// A project being created answers for the choices it was asked for, so no
	// step passes by itself before that.
	if mode, ok := d.mode.(ModeNew); ok && mode.InputLocked() {
		return nil, false
	}
	profileStep := false
	switch mode := d.mode.(type) {
	case ModeNew:
		profileStep = mode.step == WizardStepProfile
	case ModeResume:
		profileStep = mode.step == WizardStepProfile
	default:
	}
	if profileStep {
		if action := d.skipInitialProfile(); !wizardActionIsNone(action) {
			return action, true
		}
	}
	if action, ok := d.takeStaleMovePreparation(); ok {
		return action, true
	}
	// A sole raw target whose readiness just arrived needs no selector. A
	// draft that still asks the daemon for its profile there waits for Next
	// instead, so a failed check or draw is not asked again on every event.
	skipTarget := false
	switch mode := d.mode.(type) {
	case ModeNew:
		_, lone := d.loneTarget(mode.NewWizard)
		skipTarget = mode.step == WizardStepTarget && lone && mode.providerSelectionRequest(d) == nil
	case ModeResume:
		_, lone := d.loneTarget(mode.ResumeWizard)
		skipTarget = mode.step == WizardStepTarget && lone && d.moveDraw(mode.ResumeWizard) == nil
	default:
	}
	if skipTarget {
		var action DashboardAction
		switch mode := d.mode.(type) {
		case ModeNew:
			d.mode = ModeDashboard{}
			d.skipTargetStep(mode.NewWizard)
			action = d.advanceNewWizard(mode.NewWizard)
		case ModeResume:
			d.mode = ModeDashboard{}
			d.skipTargetStep(mode.ResumeWizard)
			action = d.advanceResumeWizard(mode.ResumeWizard)
		default:
		}
		if !wizardActionIsNone(action) {
			return action, true
		}
	}
	config := d.config.Get()
	autoSubmit := false
	switch mode := d.mode.(type) {
	case ModeNew:
		_, options := mode.selectedWorktreeOptions()
		autoSubmit = mode.step == WizardStepLaunching &&
			options &&
			!mode.remotePreflightInFlight &&
			mode.remotePreflightError == nil
	case ModeResume:
		autoSubmit = mode.step == WizardStepLaunching &&
			mode.moving &&
			mode.preparation != nil &&
			!mode.preparing &&
			mode.preparationError == nil &&
			!mode.form.SubmissionPending()
	default:
	}
	if autoSubmit {
		var action DashboardAction
		switch mode := d.mode.(type) {
		case ModeNew:
			d.mode = ModeDashboard{}
			action = d.preflightCreateSessionAction(mode.NewWizard)
		case ModeResume:
			d.mode = ModeDashboard{}
			action = d.preflightResumeSessionAction(mode.ResumeWizard)
		default:
		}
		if wizardActionIsNone(action) {
			return nil, false
		}
		return action, true
	}
	// The project step marks configured projects whose directory is gone.
	// The checks start with the first step, like the target checks.
	if mode, ok := d.mode.(ModeNew); ok &&
		(mode.step == WizardStepProfile || mode.step == WizardStepTarget || mode.step == WizardStepBundle) {
		if check, ok := d.beginProjectDirectoryChecks(); ok {
			return check, true
		}
	}
	mode, ok := d.mode.(ModeNew)
	if !ok {
		return nil, false
	}
	wizard := mode.NewWizard
	// All paths to Review, including project creation and mount edits, must
	// settle the provider before checking the workspace with that profile.
	if wizard.step == WizardStepReview {
		request := wizard.providerSelectionRequest(d)
		resolved := wizard.resolvedProfile
		if resolved != nil && resolved.refused != nil && !resolved.refused.answers(request, d.config.Revision()) {
			wizard.setProviderRefusal(nil)
		}
		if pending := wizard.profileSelectionRequest; pending != nil && (request == nil || !providerSelectionRequestsEqual(request, &pending.Request)) {
			d.cancelNewProfileSelection(wizard)
		}
		if request != nil {
			if wizard.SelectionPending() || wizard.resolvedProfile.refused != nil {
				return nil, false
			}
			return d.advanceNewWizard(wizard), true
		}
	}
	if (wizard.step != WizardStepReview && wizard.step != WizardStepLaunching) ||
		wizard.remotePreflightInFlight ||
		wizard.checkedPlan != nil ||
		wizard.remotePreflightError != nil {
		return nil, false
	}
	targetTemplateID := wizard.target
	target, present := config.Targets[targetTemplateID]
	if !present {
		return nil, false
	}
	if core.IsBareProjectTarget(target) {
		if _, ok := wizard.selectedWorktreeOptions(); ok {
			return nil, false
		}
		directory := strings.TrimSpace(wizard.projectDirectory.Value())
		wizard.remotePreflightInFlight = true
		d.startWizardPathCheck(wizard, &wizard.projectDirectory)
		return DashboardActionValidateProjectDirectory{
			TargetTemplateID: targetTemplateID,
			Directory:        directory,
		}, true
	}
	// A launch registration refuses is not checked: no check or Git repair
	// makes it launch, and the review names the conflict instead.
	if len(d.museWorkspaceConflicts(wizard)) != 0 {
		return nil, false
	}
	launch := d.createSessionActionWithoutClosing(wizard)
	var check DashboardAction
	if mounts, _ := d.launchMounts(wizard); len(mounts) == 0 {
		check = DashboardActionPreflightCreateSession{Launch: launch}
	} else {
		check = DashboardActionValidateSessionMounts{
			TargetTemplateID: targetTemplateID,
			Mounts:           mounts,
			Launch:           launch,
		}
	}
	wizard.remotePreflightInFlight = true
	return check, true
}

// launchMounts is the draft's attached directories that its launch sends, and
// the ones it leaves out. The draft keeps its directories when another target
// is chosen, so going back to the first one finds them again.
//
// A bare target takes none, and the daemon refuses a launch that names any, so
// every wizard leaves them all out there and the review names them. A Nitro
// sandbox takes none either, but an existing session keeps its directories on
// its record for a later Move, so Resume and Move still send them: the daemon
// starts the sandbox without them and says so.
func (d *DashboardState) launchMounts(wizard WizardDraft) (sent, leftOut []core.AdditionalMount) {
	mounts := slices.Clone(wizard.Mounts().mounts)
	target := d.config.Get().Targets[wizard.TargetID(d)]
	if target != nil && !core.OffersAttachedDirectories(target) &&
		(wizard.StartsNewSession() || core.IsBareProjectTarget(target)) {
		return nil, mounts
	}
	return mounts, nil
}

// reviewAttachments says what Review offers for the draft's attached
// directories: it lists the ones the launch sends, and the user can remove
// them, and it adds or edits them only where the target offers attached
// directories. A Resume or Move onto Nitro sends the session's saved
// directories, which stay on its record for a later Move, so Review removes
// them there but adds none.
//
// The directories are fixed, listed but not changed, where the draft must
// send the ones it has: a retry keeps the selection it sealed, and a
// sub-agent's Move stays in place on its parent's target, where preparation
// refuses any change to the environment it keeps (MoveKeepsTarget).
func (d *DashboardState) reviewAttachments(wizard WizardDraft) (listed, fixed, addable bool) {
	target := d.config.Get().Targets[wizard.TargetID(d)]
	if target == nil {
		return false, false, false
	}
	if resume, ok := wizard.(*ResumeWizard); ok {
		fixed = resume.destinationLocked() || (resume.moving && d.state.Get().MoveKeepsTarget(resume.sessionID))
	}
	sent, _ := d.launchMounts(wizard)
	offered := core.OffersAttachedDirectories(target)
	return offered || len(sent) > 0, fixed, offered && !fixed
}

// museWorkspaceConflicts names why registration refuses the draft's profile,
// one sentence for each conflict; none when it accepts it. Muse Code over ACP
// opens one workspace root, so registration refuses it a multi-repository
// project or any attached directory the launch sends (controller.go). A bare
// target opens one directory and sends none. Auto (Primary) and a provider
// not yet drawn choose the profile at launch, so their harness is unknown.
func (d *DashboardState) museWorkspaceConflicts(wizard *NewWizard) []string {
	config := d.config.Get()
	target, ok := config.Targets[wizard.target]
	if !ok || core.IsBareProjectTarget(target) || wizard.providerSelectionRequest(d) != nil {
		return nil
	}
	profileID, _ := wizard.selectedProfileID(d)
	if profile, ok := config.Profiles[profileID]; !ok || profile.Kind != core.HarnessKindMuse {
		return nil
	}
	var conflicts []string
	if bundle, ok := config.Bundles[wizard.bundle]; ok && len(bundle.Repositories) > 1 {
		conflicts = append(conflicts, l10n.T("Muse Code supports one workspace root, so it cannot open a multi-repository project. Go back and choose another profile or a single-repository project."))
	}
	if mounts, _ := d.launchMounts(wizard); len(mounts) != 0 {
		conflicts = append(conflicts, l10n.T("Muse Code supports one workspace root, so it cannot use attached directories. Remove the attached directories or go back and choose another profile."))
	}
	return conflicts
}

// leftOutMountsWarnings names the directories the session starts without, one
// sentence for each thing that happens to them; none when it gets them all.
//
// A Resume or Move onto Nitro sends the directories it keeps, so they stay on
// the session's record for a later Move, but the sandbox starts without them.
//
// A bare target also leaves out what an existing session has saved, whatever
// the draft now lists. A Move removes those from the session. Resume keeps
// them for a later launch, so it only starts without them. The draft's own
// additions were never saved.
func (d *DashboardState) leftOutMountsWarnings(wizard WizardDraft) []string {
	sources := func(mounts []core.AdditionalMount) []string {
		paths := make([]string, len(mounts))
		for index, mount := range mounts {
			paths[index] = mount.Source
		}
		return paths
	}
	sent, leftOut := d.launchMounts(wizard)
	without := sources(leftOut)
	target := d.config.Get().Targets[wizard.TargetID(d)]
	if target != nil && !core.OffersAttachedDirectories(target) {
		without = append(without, sources(sent)...)
	}
	if resume, ok := wizard.(*ResumeWizard); ok && !resume.StartsNewSession() && target != nil && core.IsBareProjectTarget(target) {
		if record := d.SessionRecord(resume.sessionID); record != nil {
			saved := sources(record.AdditionalMounts)
			without = slices.DeleteFunc(without, func(path string) bool { return slices.Contains(saved, path) })
			if !resume.moving {
				without = append(saved, without...)
			}
		}
	}
	var warnings []string
	if len(without) != 0 {
		warnings = append(warnings, l10n.F("This target cannot attach directories. The session starts without these: %s", strings.Join(without, ", ")))
	}
	return warnings
}

func (d *DashboardState) createSessionActionWithoutClosing(wizard *NewWizard) DashboardAction {
	config := d.config.Get()
	targetTemplateID := wizard.target
	rawProject := core.IsBareProjectTarget(config.Targets[targetTemplateID])
	options, hasOptions := wizard.selectedWorktreeOptions()
	createManagedWorktree := rawProject && wizard.createManagedWorktree && hasOptions && options.Available
	// A profile that vanished after the launch was submitted is refused by
	// name by the controller.
	profileID, _ := wizard.selectedProfileID(d)
	var provider *core.QuotaProvider
	if selected := wizard.selectedProvider(d); selected != nil {
		provider = &selected
	} else if resolved := wizard.resolvedProfile; resolved != nil {
		provider = &resolved.provider
	}
	var bundleID string
	var projectDirectory *string
	mounts, _ := d.launchMounts(wizard)
	if rawProject {
		bundleID = core.RawProjectContextID(wizard.projectDirectory.Value())
		directory := strings.TrimSpace(wizard.projectDirectory.Value())
		projectDirectory = &directory
	} else if wizard.goDirectory != "" {
		directory := wizard.goDirectory
		projectDirectory = &directory
	} else {
		bundleID = wizard.bundle
	}
	return DashboardActionCreateSession{
		RememberContainerSize: wizard.rememberContainerSize,
		Subagents:             wizard.subagents.createSelection(),
		OracleChoice:          nil,
		CreateManagedWorktree: &createManagedWorktree,
		WorkspaceID:           wizard.workspaceID,
		ProfileID:             profileID,
		Provider:              provider,
		BundleID:              bundleID,
		ProjectDirectory:      projectDirectory,
		TargetTemplateID:      targetTemplateID,
		AdditionalMounts:      mounts,
		ResourceAllocation:    wizard.resourceAllocation,
		Carried:               wizard.carried,
	}
}

// beginNewSessionLike is "New session with these settings": it starts a
// top-level session with the settings of sourceID, without a dialog.
//
// The request is the CreateSession the wizard ends in, so the host shows the
// launch, registers it and reports a refusal exactly as it does for a wizard
// launch. Everything that belongs to the source itself stays behind: its
// title, conversation, parent link and managed worktree (a new worktree is
// requested when the source had one).
//
// A choice that cannot apply now is replaced and the launch notice says so.
// When the runtime or the project cannot apply, nothing sensible replaces
// it, so the new-session wizard opens instead. That wizard keeps the
// settings it has no step for (CarriedLaunchSettings), and its notices say
// which.
func (d *DashboardState) beginNewSessionLike(sourceID string) DashboardAction {
	record := d.state.Get().Sessions.GetShared(sourceID)
	if record == nil {
		d.notices.Set(l10n.T("This session is no longer available."))
		return DashboardActionNone{}
	}
	source := *record
	d.wantAvailabilityCheck()
	// Like every launch that skips the new-session key, this one waits for
	// the host's Git identity check; the wizard fallback goes through the
	// same gate the new-session key uses.
	action, err := d.newSessionLikeRequest(&source)
	if err == nil {
		return d.GateLaunchOnGitIdentity(action)
	}
	carried := carriedLaunchSettingsOf(&source)
	if kept := carried.keptSentences(); len(kept) > 0 {
		joined := strings.Join(kept, " ")
		carried.Note = &joined
	}
	fallback := GitIdentityResumeNewSessionWizard{Carried: carried, Reason: err.Error()}
	// The check holds this wizard, not a plain new-session one, so what
	// opens after it is the wizard promised here, with the copied settings.
	if held := d.holdForGitIdentity(fallback); held != nil {
		if d.gitIdentityGate.Kind == GitIdentityGateChecking {
			d.SetNotice(l10n.F(
				"%s Checking the Git identity on this host before choosing new settings…",
				fallback.Reason,
			))
		}
		return held
	}
	return d.beginNewSessionWizard(fallback)
}

// beginNewSessionWizard opens the wizard that replaces a copy that could not
// be built, with the copied settings, and says why it opened.
func (d *DashboardState) beginNewSessionWizard(fallback GitIdentityResumeNewSessionWizard) DashboardAction {
	action := d.beginNewWizardCarrying(fallback.Carried)
	// With no profile or runtime to offer, the wizard has already said why
	// in its own notice.
	if _, ok := d.mode.(ModeNew); ok {
		d.notices.Set(fallback.Carried.Annotate(l10n.F("%s Choose the settings for the new session.", fallback.Reason)))
	}
	return action
}

// newSessionLikeRequest is the creation request for beginNewSessionLike, or
// why the source's runtime or project cannot be used (the error's text).
// The daemon owns profile placement and delegation fallback, reporting changes
// as session notices.
func (d *DashboardState) newSessionLikeRequest(source *core.SessionRecord) (DashboardAction, error) {
	config := d.config.Get()
	targetTemplateID := source.TargetTemplateID
	if reason, ok := d.targetUnavailable(targetTemplateID); ok {
		return nil, errors.New(l10n.F("Runtime %s cannot be used: %s", targetTemplateID, reason))
	}
	rawProject := core.IsBareProjectTarget(config.Targets[targetTemplateID])
	// The checkout, not the record's path, names the project: a managed
	// worktree's own path is the source's, and a sub-agent works in its
	// owner's checkout.
	checkout, err := d.state.Get().Checkout(source.ID)
	if err != nil {
		return nil, errors.New(l10n.F("The session's project is unknown: %s", err))
	}
	var directory *string
	sourceHadWorktree := false
	switch effective := checkout.Effective().(type) {
	case core.CheckoutManagedWorktree:
		path := effective.Worktree.SourceProjectDirectory
		directory = &path
		sourceHadWorktree = true
	case core.CheckoutAttached:
		path := effective.Path
		directory = &path
	case core.CheckoutManagedWorkspace, core.CheckoutBorrowed:
	}
	if (directory != nil) != rawProject {
		return nil, errors.New(l10n.F("The session's project does not fit runtime %s.", targetTemplateID))
	}
	var bundleID string
	if directory != nil {
		bundleID = core.RawProjectContextID(*directory)
	} else {
		if _, ok := config.Bundles[source.BundleID]; !ok {
			return nil, errors.New(l10n.F("Project %s is no longer configured.", source.BundleID))
		}
		bundleID = source.BundleID
	}
	var changes []string
	workspaceID := source.WorkspaceID
	if !slices.Contains(d.workspaceIDs(), source.WorkspaceID) {
		active := ""
		if current := d.activeWorkspaceID.Get(); *current != nil {
			active = **current
		}
		changes = append(changes, l10n.F(
			"The session's workspace no longer exists, so this session starts in %s.",
			d.workspaceDisplayName(active),
		))
		workspaceID = active
	}
	// A sub-agent's own delegation, oracle and review are fixed by its
	// parent's launch; the session that owns it holds the real choices.
	chooser := source
	if owner := checkout.Owner(); owner != nil {
		chooser = owner
	}
	var policy core.SubagentPolicy
	if chooser.Subagents != nil {
		policy = *chooser.Subagents
	}
	if policy.Mode == "" {
		policy.Mode = core.SubagentPolicyNative
	}
	var review *core.SessionReview
	if chooser.Review != nil {
		copied := *chooser.Review
		review = &copied
	}
	// Like the wizard, ask for a worktree only where one can exist, and ask
	// for a new one rather than reusing the source's.
	createManagedWorktree := rawProject && sourceHadWorktree
	var mounts []core.AdditionalMount
	if !rawProject {
		mounts = slices.Clone(source.AdditionalMounts)
	}
	carried := carriedLaunchSettingsOf(source)
	if len(changes) > 0 {
		joined := strings.Join(changes, " ")
		carried.Note = &joined
	}
	return DashboardActionCreateSession{
		RememberContainerSize: false,
		Subagents:             &policy,
		OracleChoice:          wizardClonedChoice(chooser.OracleChoice),
		Review:                review,
		CreateManagedWorktree: &createManagedWorktree,
		WorkspaceID:           workspaceID,
		ProviderOfProfile:     source.LastProfile,
		BundleID:              bundleID,
		ProjectDirectory:      directory,
		TargetTemplateID:      targetTemplateID,
		AdditionalMounts:      mounts,
		// A sub-agent runs in its owner's container, whose size lives on the
		// owner's record.
		ResourceAllocation: chooser.ResourceAllocation,
		Carried:            carried,
	}, nil
}

// ApplyCreatedBundle installs the config with the new project and selects it in
// the wizard whose request it answers.
func (d *DashboardState) ApplyCreatedBundle(requestID uint64, config core.Config, bundleID string, notice *string) {
	d.SetConfig(config)
	d.answerProject(requestID, func(wizard *NewWizard) {
		if _, ok := d.config.Get().Bundles[bundleID]; !ok {
			d.notices.Set(l10n.F("Selected project %q was not found.", bundleID))
			return
		}
		d.invalidateNewRemotePreflight(wizard)
		// A saved project belongs to no profile or target.
		wizard.bundle = bundleID
		if wizard.onProjectStep() {
			wizard.step = WizardStepReview
		}
		// A notice from creation, such as removed credentials, says more than
		// the selection does.
		if notice != nil && *notice != "" {
			d.notices.Set(*notice)
			return
		}
		d.notices.Set(l10n.F("Selected project %s.", bundleID))
	})
}

// beginBundleRemoval starts removing the selected saved project, or explains
// why a session still needs it. The config write re-checks against fresh
// state.
func (d *DashboardState) beginBundleRemoval(wizard *NewWizard) DashboardAction {
	wizard.bundleRemovalOutcome = nil
	bundleID := wizard.bundle
	if _, ok := d.config.Get().Bundles[bundleID]; !ok {
		return d.keep(wizard)
	}
	if refusal, ok := d.state.Get().BundleRemovalRefusal(bundleID); ok {
		message := refusal.MessageIn(l10n.Current())
		wizard.bundleRemovalOutcome = &message
		d.notices.Set(message)
		return d.keep(wizard)
	}
	id := d.askProject(wizard, true)
	d.notices.Set(l10n.F("Removing project %s…", bundleID))
	d.mode = ModeNew{wizard}
	return DashboardActionRemoveBundle{BundleID: bundleID, RequestID: id}
}

// ApplyRemovedBundle installs the config without the removed project, which
// moves the selection to a project that still exists (reconcileNewWizard).
func (d *DashboardState) ApplyRemovedBundle(requestID uint64, config core.Config, bundleID string) {
	d.SetConfig(config)
	d.answerProject(requestID, func(wizard *NewWizard) {
		wizard.bundleRemovalOutcome = nil
		d.invalidateNewRemotePreflight(wizard)
		if len(d.config.Get().Bundles) == 0 {
			wizard.form.Focus(WizardControlAdd)
		}
	})
	d.notices.Set(l10n.F("Removed project %s.", bundleID))
}

func (d *DashboardState) FailBundleRemoval(requestID uint64, reason string) {
	outcome := l10n.F("Could not remove project: %s", reason)
	d.answerProject(requestID, func(wizard *NewWizard) { wizard.bundleRemovalOutcome = &outcome })
	d.notices.Set(outcome)
}

// ReleaseProjectRequest unlocks the draft that waits for project request
// requestID and leaves it as it is: the daemon saved the change, but the
// runtime feed has not shown it yet. The change appears when a config from
// the feed reaches SetConfig.
func (d *DashboardState) ReleaseProjectRequest(requestID uint64) {
	d.answerProject(requestID, func(*NewWizard) {})
}

// FailBundleCreation reopens the new-bundle editor after its asynchronous
// create failed. The draft remains untouched so the user can correct and
// retry it.
func (d *DashboardState) FailBundleCreation(requestID uint64, reason string) {
	d.answerProject(requestID, func(wizard *NewWizard) {
		if wizard.onProjectStep() {
			wizard.projectPicker.creationError = &reason
		}
	})
	d.notices.Set(l10n.F("Could not use project: %s", reason))
}
