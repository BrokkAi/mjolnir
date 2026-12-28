// Port of mj-tui/src/wizards/dashboard/resume.rs.

// The resume wizard's steps, Move preparation, archive restores and the
// prerequisite checks a resume runs before it launches.

package tui

import (
	"slices"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// archiveRestoreInFlight is the answer to a second restore of an archive
// whose first has not reported back.
const archiveRestoreInFlight l10n.Text = "Restore already started."

// resumeInFlight is the answer to a second Resume press while the first
// press's check is still running.
const resumeInFlight l10n.Text = "Resume already started."

const subagentMoveTargetMissing l10n.Text = "The sub-agent's current target is no longer configured."

func (d *DashboardState) advanceResumeWizard(wizard *ResumeWizard) DashboardAction {
	targets := d.config.Get().Targets
	switch wizard.step {
	case WizardStepProfile:
		targetID, locked := d.fixedMoveTargetID(wizard.sessionID)
		if wizard.moving && locked {
			if _, configured := targets[targetID]; !configured {
				d.notices.Set(subagentMoveTargetMissing.T())
				d.mode = ModeResume{wizard}
				return DashboardActionNone{}
			}
		}
		if wizard.moving {
			if !wizard.ProfileAdvanceEnabled(d) {
				d.mode = ModeResume{wizard}
				return DashboardActionNone{}
			}
			if request := d.moveDraw(wizard); request != nil && !wizard.drawRefused(d) {
				return d.drawMoveProfile(wizard, *request)
			}
		}
		if wizard.moving && locked {
			wizard.target = targetID
			wizard.targetStepSkipped = true
			wizard.step = WizardStepReview
			wizard.form.Focus(WizardControlSubmit)
			return d.requestMovePreparationForReview(wizard)
		}
		wizard.step = WizardStepTarget
		if d.skipTargetStep(wizard) {
			return d.advanceResumeWizard(wizard)
		}
		wizard.form.Focus(stepInitial(wizard.step))
		d.initializeWizardResources(wizard)
		d.mode = ModeResume{wizard}
		return DashboardActionNone{}
	case WizardStepTarget:
		targetID := wizard.target
		if reason, ok := d.resumeTargetRejection(wizard.sessionID, targetID); ok {
			d.notices.Set(reason)
			d.mode = ModeResume{wizard}
			return DashboardActionNone{}
		}
		if wizardSizingFailed(wizard, targets[targetID]) {
			d.notices.Set(*wizard.sizingError)
			d.mode = ModeResume{wizard}
			return DashboardActionNone{}
		}
		if request := d.moveDraw(wizard); request != nil && !wizard.drawRefused(d) {
			return d.drawMoveProfile(wizard, *request)
		}
		wizard.mounts.historySelected = ""
		wizard.mounts.selectedMount = 0
		if wizard.SkipsReview() {
			wizard.step = WizardStepLaunching
			wizard.form.RevealTop()
		} else {
			wizard.step = WizardStepReview
		}
		wizard.form.Focus(WizardControlSubmit)
		if wizard.moving {
			return d.requestMovePreparationForReview(wizard)
		}
		if wizard.SkipsReview() {
			return d.preflightResumeSessionAction(wizard)
		}
		d.mode = ModeResume{wizard}
		return DashboardActionNone{}
	case WizardStepBundle:
		panic("resume does not select a bundle")
	case WizardStepReview, WizardStepLaunching:
		panic("review input is handled before picker navigation")
	case WizardStepMounts:
		panic("mount input is handled before picker navigation")
	case WizardStepNewBundle:
		panic("resume does not create bundles")
	default:
		panic("resume does not select a project directory")
	}
}

// moveDraw is the account draw this Move still needs for its destination
// target: of the chosen provider before its draw, or of the provider of an
// account drawn for another target. Nil once the account is chosen, for a
// retry, which keeps the account it retries with, and on the profile step
// while the target is still to be chosen. The profile step knows the target
// only when it is fixed, as a sub-agent's is, or the only one the target step
// would offer. The one question every draw, its reply and the review ask.
func (d *DashboardState) moveDraw(wizard *ResumeWizard) *client.ProviderProfileSelectionRequest {
	if !wizard.moving || wizard.destinationLocked() {
		return nil
	}
	targetID := wizard.TargetID(d)
	if wizard.step == WizardStepProfile {
		fixed, locked := d.fixedMoveTargetID(wizard.sessionID)
		if !locked {
			fixed, locked = d.loneTarget(wizard)
		}
		if !locked {
			return nil
		}
		targetID = fixed
	}
	size, mounts, clearSize := wizard.moveContainerSettings(d, targetID)
	// The directories the session will run with, which a sub-agent's Move
	// does not name.
	sent, _ := d.launchMounts(wizard)
	request := client.ProviderProfileSelectionRequest{
		TargetTemplateID: &targetID, MoveSessionID: &wizard.sessionID,
		HasAdditionalMounts: len(sent) > 0,
		AdditionalMounts:    mounts, ResourceAllocation: size, ClearResourceAllocation: clearSize,
	}
	settings := drawSettingsOf(&request)
	picker := &wizard.picker
	provider := picker.effectiveFocusedProvider(d)
	// A reload alone preserves a reviewed account. A change to the
	// workspace can make that account unusable even on the same target.
	destinationStep := wizard.step == WizardStepProfile || wizard.step == WizardStepTarget
	if provider == nil && picker.profile.ExpectedProvider != nil &&
		(picker.profile.Target != targetID ||
			(destinationStep && picker.profile.ConfigRevision != d.config.Revision()) ||
			((destinationStep || wizard.step == WizardStepReview) && !picker.profile.Settings.equal(settings))) {
		provider = picker.profile.ExpectedProvider
	}
	if provider == nil {
		return nil
	}
	request.Provider = provider
	return &request
}

func (w *ResumeWizard) drawRefused(d *DashboardState) bool {
	return w.drawRefusal != nil && w.drawRefusal.answers(d.moveDraw(w), d.config.Revision())
}

// drawMoveProfile asks the daemon, in the background, for the account
// request (the current moveDraw) describes, unless that draw is already in
// flight. A different draw in flight is superseded: the new generation drops
// its reply. Only the reply to the current draw may choose the account
// (applyProviderProfileSelection).
func (d *DashboardState) drawMoveProfile(wizard *ResumeWizard, request client.ProviderProfileSelectionRequest) DashboardAction {
	d.mode = ModeResume{wizard}
	if wizard.drawCurrent(d, wizard.picker.profileSelectionRequest) {
		return DashboardActionNone{}
	}
	wizard.drawRefusal = nil
	if wizard.step == WizardStepReview {
		invalidateMovePreparation(wizard)
	}
	d.invalidateSessionPreflight()
	generation := d.SessionPreflightGeneration()
	wizard.picker.profileSelectionRequest = &ProviderSelection{Generation: generation, Request: request, ConfigRevision: d.config.Revision()}
	d.profileSelection = profileSelectionNotice{generation, d.notices.Set(l10n.T("Selecting profile…"))}
	return DashboardActionSelectProviderProfile{Request: request, Generation: generation}
}

// drawCurrent is the one answer to whether pending, a Move's draw in flight,
// still answers what the draft asks: asked under the current check and
// configuration, for the draw moveDraw names now. Its reply may choose the
// account only then, and a draw that is not current is dropped at once.
func (w *ResumeWizard) drawCurrent(d *DashboardState, pending *ProviderSelection) bool {
	if pending == nil || pending.Generation != d.SessionPreflightGeneration() || pending.ConfigRevision != d.config.Revision() {
		return false
	}
	current := d.moveDraw(w)
	return current != nil && providerSelectionRequestsEqual(&pending.Request, current)
}

// ensureMoveAccount is shared by preparation, preparation replies and
// confirmation so a changed provider cannot reuse an earlier decision.
func (d *DashboardState) ensureMoveAccount(wizard *ResumeWizard) bool {
	if wizard.destinationLocked() {
		profile, target := wizard.destinationProfile(), wizard.TargetID(d)
		_, configured := d.config.Get().Targets[target]
		eligible := wizard.picker.moveAccountEligible(d)
		if !configured || !eligible {
			d.closeWizardWithoutChoices(&profile, target, !eligible)
			return false
		}
		return true
	}
	if targetID, locked := d.fixedMoveTargetID(wizard.sessionID); locked {
		wizard.target = targetID
		if _, configured := d.config.Get().Targets[targetID]; !configured {
			invalidateMovePreparation(wizard)
			wizard.step = WizardStepProfile
			wizard.profileStepSkipped = false
			wizard.form.Focus(WizardControlProfileList)
			d.notices.Set(subagentMoveTargetMissing.T())
			d.mode = ModeResume{wizard}
			return false
		}
	}
	wizard.picker.observeMoveAccount(d)
	request := d.moveDraw(wizard)
	// An edited review waits in place. A submitted handoff must still
	// reset the destination if the fixed target changed underneath it.
	if wizard.step == WizardStepReview && !wizard.form.SubmissionPending() && (request != nil || wizard.SelectionPending()) {
		d.mode = ModeResume{wizard}
		return false
	}
	if request == nil && wizard.picker.moveAccountEligible(d) {
		return true
	}
	invalidateMovePreparation(wizard)
	wizard.step = WizardStepProfile
	wizard.profileStepSkipped = false
	wizard.form.Focus(WizardControlProfileList)
	d.mode = ModeResume{wizard}
	return false
}

func (d *DashboardState) startMovePreparation(wizard *ResumeWizard) DashboardAction {
	if !d.ensureMoveAccount(wizard) {
		return DashboardActionNone{}
	}
	d.updateMoveChoices(wizard)
	if wizard.invalidDelegation(d) {
		d.mode = ModeResume{wizard}
		return DashboardActionNone{}
	}
	d.nextMovePreparationRequestID++
	requestID := d.nextMovePreparationRequestID
	pending := requestID
	wizard.preparationRequestID = &pending
	wizard.preparing = true
	wizard.preparationError = nil
	queue, _ := wizard.queueChoice()
	action := DashboardActionMoveSession{
		MoveSelection:        wizard.moveSelection(d),
		ExpectedProvider:     wizard.picker.profile.ExpectedProvider,
		PreparationRequestID: &requestID,
		Queue:                &queue,
	}
	d.mode = ModeResume{wizard}
	return action
}

func (w *ResumeWizard) moveSelection(d *DashboardState) core.MoveSelection {
	if w.destinationLocked() {
		selection := w.retry.Selection
		if change := w.subagentChange(d); change != nil {
			selection.Subagents = change
		}
		if w.consent.found != nil {
			selection.Consent = w.consent.given
		}
		return selection
	}
	profile, target := w.destinationProfile(), w.TargetID(d)
	size, mounts, clearSize := w.moveContainerSettings(d, target)
	return core.MoveSelection{
		Consent:                 w.consent.given,
		SkipKeepPaths:           w.consent.skippedPaths(),
		SessionID:               w.sessionID,
		ProfileID:               &profile,
		TargetTemplateID:        &target,
		Subagents:               w.subagentChange(d),
		AdditionalMounts:        mounts,
		ResourceAllocation:      size,
		ClearResourceAllocation: clearSize,
	}
}

// moveContainerSettings is the size and attached directories this draft's Move
// to target names, and whether it clears the session's size. The one place that
// says it: the Move's selection and the draw of its account both read it, so
// the daemon draws for the Move it will prepare. A session that keeps its
// target names none: the daemon keeps the environment it runs in
// (StateState.MoveInheritedSettings) and leaves the settings saved for a later
// container alone.
func (w *ResumeWizard) moveContainerSettings(d *DashboardState, target string) (core.SessionResourceAllocation, *[]core.AdditionalMount, bool) {
	if d.state.Get().MoveKeepsTarget(w.sessionID) {
		return nil, nil, false
	}
	size, mounts := core.RequestedContainerSettings(d.config.Get().Targets[target], w.resourceAllocation, w.mounts.mounts)
	switch d.config.Get().Targets[target].(type) {
	case core.TargetTemplateLocalBare, core.TargetTemplateSshBare:
		return size, mounts, true
	default:
		return size, mounts, false
	}
}

// takeStaleMovePreparation prepares a Move again once an edit on its review
// discarded the old preparation, such as a new delegation choice. A failed
// preparation waits for the explicit retry instead.
func (d *DashboardState) takeStaleMovePreparation() (DashboardAction, bool) {
	mode, ok := d.mode.(ModeResume)
	if !ok {
		return nil, false
	}
	wizard := mode.ResumeWizard
	if wizard.moving && wizard.step == WizardStepReview && !wizard.form.SubmissionPending() {
		wizard.dropStaleDraw(d)
		if wizard.drawRefused(d) || wizard.SelectionPending() {
			return nil, false
		}
		wizard.drawRefusal = nil
		if request := d.moveDraw(wizard); request != nil {
			return d.drawMoveProfile(wizard, *request), true
		}
	}
	if !wizard.moving ||
		(wizard.step != WizardStepReview && wizard.step != WizardStepLaunching) ||
		wizard.invalidDelegation(d) ||
		wizard.preparing ||
		wizard.preparation != nil ||
		wizard.preparationError != nil {
		return nil, false
	}
	d.mode = ModeDashboard{}
	return d.startMovePreparation(wizard), true
}

func (d *DashboardState) requestMovePreparationForReview(wizard *ResumeWizard) DashboardAction {
	if !wizard.moving || wizard.preparing || wizard.preparation != nil {
		d.mode = ModeResume{wizard}
		return DashboardActionNone{}
	}
	return d.startMovePreparation(wizard)
}

// submitPreparedMove hands the exact reviewed selection to the CLI lifecycle.
func (d *DashboardState) submitPreparedMove(wizard *ResumeWizard) DashboardAction {
	prepared := *wizard.preparation
	wizard.preparation = &prepared
	queue, _ := wizard.queueChoice()
	action := DashboardActionMoveSession{
		MoveSelection:    prepared.Selection,
		Queue:            &queue,
		PreparedMove:     wizard.preparation,
		ExpectedProvider: wizard.picker.profile.ExpectedProvider,
	}
	wizard.form.SetSubmissionPending(true)
	d.mode = ModeResume{wizard}
	return action
}

func (d *DashboardState) preflightResumeSessionAction(wizard *ResumeWizard) DashboardAction {
	profileID := wizard.destinationProfile()
	targetTemplateID := wizard.TargetID(d)
	mounts, _ := d.launchMounts(wizard)
	if wizard.moving {
		if !d.ensureMoveAccount(wizard) {
			return DashboardActionNone{}
		}
		if wizard.preparing {
			d.mode = ModeResume{wizard}
			return DashboardActionNone{}
		}
		if wizard.preparation == nil {
			return d.startMovePreparation(wizard)
		}
		selection := &wizard.preparation.Selection
		if drafted := wizard.subagentSelection(d); drafted != nil {
			var prepared core.SubagentPolicy
			if selection.Subagents != nil {
				prepared = *selection.Subagents
			} else if record := d.SessionRecord(wizard.sessionID); record != nil && record.Subagents != nil {
				prepared = *record.Subagents
			}
			if !prepared.Equal(*drafted) {
				wizard.preparation = nil
				return d.startMovePreparation(wizard)
			}
		}
		if wizard.consent.missing() {
			d.mode = ModeResume{wizard}
			return DashboardActionNone{}
		}
		return d.submitPreparedMove(wizard)
	}
	if wizard.source == ResumeSourceArchive {
		if d.archiveRestoreInFlight(wizard.sessionID) || d.resumePreflightInFlight() {
			d.notices.Set(archiveRestoreInFlight.T())
			d.mode = ModeResume{wizard}
			return DashboardActionNone{}
		}
		restore := DashboardActionRestoreArchivedSession{
			WorkspaceID:        wizard.workspaceID,
			WikiID:             wizard.sessionID,
			ProfileID:          profileID,
			TargetTemplateID:   targetTemplateID,
			AdditionalMounts:   mounts,
			ResourceAllocation: wizard.resourceAllocation,
		}
		// A restored archive has no checkpoint and no repositories to
		// preflight: it starts as a new session and the summary follows.
		// Only attached directories are checked, because the target may have
		// changed since they were added.
		if len(mounts) == 0 {
			d.CancelModal()
			d.claimArchiveRestore(restore.WikiID)
			return restore
		}
		d.beginResumePreflight(wizard)
		return DashboardActionValidateSessionMounts{
			TargetTemplateID: targetTemplateID,
			Mounts:           slices.Clone(mounts),
			Launch:           restore,
		}
	}
	// The wizard stays open while the attached directories and the
	// checkpoint's repositories are checked, so Resume can be pressed again
	// before the check reports back. A second check would race the first to
	// open the same dialog or start the same launch.
	if d.resumePreflightInFlight() {
		d.notices.Set(resumeInFlight.T())
		d.mode = ModeResume{wizard}
		return DashboardActionNone{}
	}
	d.beginResumePreflight(wizard)
	requestedSize, requestedMounts := core.RequestedContainerSettings(d.config.Get().Targets[targetTemplateID], wizard.resourceAllocation, wizard.mounts.mounts)
	launch := DashboardActionResumeSession{
		WorkspaceID:        wizard.workspaceID,
		SessionID:          wizard.sessionID,
		ProfileID:          profileID,
		TargetTemplateID:   targetTemplateID,
		AdditionalMounts:   requestedMounts,
		ResourceAllocation: requestedSize,
		DiscardQueue:       wizard.discardQueue,
	}
	preflight := DashboardActionPreflightResumeRepositories{Launch: launch}
	if len(mounts) == 0 {
		return preflight
	}
	return DashboardActionValidateSessionMounts{
		TargetTemplateID: targetTemplateID,
		Mounts:           mounts,
		Launch:           preflight,
	}
}

// beginResumePreflight keeps the wizard open while a check of its launch
// runs.
func (d *DashboardState) beginResumePreflight(wizard *ResumeWizard) {
	wizard.preflightError = nil
	generation := d.SessionPreflightGeneration()
	d.resumePreflightGeneration = &generation
	d.mode = ModeResume{wizard}
}

// StartArchiveRestore closes the wizard and claims the archive for a restore
// whose directories passed their check. Answers false when a restore of it
// already started. The dashboard loop shows "Launching …" when the session
// registers. A failure opens the launch-failure dialog, whose Retry sends this
// restore again.
func (d *DashboardState) StartArchiveRestore(restore DashboardActionRestoreArchivedSession) bool {
	d.FinishLaunchCheck()
	return d.claimArchiveRestore(restore.WikiID)
}

// claimArchiveRestore marks the restore of the archived transcript wikiID as
// started. Answers false, with a notice, when one already is: each restore
// makes a new session, so a second one would be a duplicate.
func (d *DashboardState) claimArchiveRestore(wikiID string) bool {
	if _, inFlight := d.archiveRestoresInFlight[wikiID]; !inFlight {
		if d.archiveRestoresInFlight == nil {
			d.archiveRestoresInFlight = make(map[string]struct{})
		}
		d.archiveRestoresInFlight[wikiID] = struct{}{}
		return true
	}
	d.notices.Set(archiveRestoreInFlight.T())
	return false
}

// archiveRestoreInFlight reports whether a restore of wikiID has been sent
// and not reported back.
func (d *DashboardState) archiveRestoreInFlight(wikiID string) bool {
	_, inFlight := d.archiveRestoresInFlight[wikiID]
	return inFlight
}

// FinishArchiveRestore ends the restore that launch sent, once the daemon
// has registered its session or refused it. Any other launch is left alone.
func (d *DashboardState) FinishArchiveRestore(launch DashboardAction) {
	if restore, ok := launch.(DashboardActionRestoreArchivedSession); ok {
		delete(d.archiveRestoresInFlight, restore.WikiID)
	}
}

// resumePreflightInFlight reports whether a live resume's check has been
// sent and has not reported back.
func (d *DashboardState) resumePreflightInFlight() bool {
	return d.resumePreflightGeneration != nil && *d.resumePreflightGeneration == d.SessionPreflightGeneration()
}

// FailResumePreflight keeps a failed check visible until the user explicitly
// retries it.
func (d *DashboardState) FailResumePreflight(message string) {
	d.underOverlays(func() {
		if mode, ok := d.mode.(ModeResume); ok {
			mode.preflightError = &message
			mode.form.Focus(WizardControlSubmit)
			mode.form.SetSubmissionPending(false)
		}
	})
	d.notices.Set(message)
	d.EndResumePreflight()
}

// EndResumePreflight ends a live resume's check that has failed, so Resume
// can start another, and moves the generation on so that any other result
// sent under the same generation is dropped. The other results end the check
// the same way: Ready closes the wizard, and the conversion and origin
// dialogs move the generation on when they open. Does nothing when no resume
// check is in flight, so a new-session check that shares the failure path is
// left alone.
func (d *DashboardState) EndResumePreflight() {
	if d.resumePreflightInFlight() {
		d.invalidateSessionPreflight()
	}
}

// ApplyMovePreparation gives a finished preparation to the Move that asked for
// it, on screen or under a confirmation, and reports whether one still waits.
func (d *DashboardState) ApplyMovePreparation(requestID uint64, preparation core.MovePreparation) (applied bool) {
	d.underOverlays(func() { applied = d.applyMovePreparation(requestID, preparation) })
	return applied
}

func (d *DashboardState) applyMovePreparation(requestID uint64, preparation core.MovePreparation) bool {
	sessionID := preparation.Selection.SessionID
	mode, ok := d.mode.(ModeResume)
	if !ok {
		return false
	}
	wizard := mode.ResumeWizard
	if !wizard.moving ||
		wizard.sessionID != sessionID ||
		(wizard.step != WizardStepReview && wizard.step != WizardStepLaunching) ||
		!wizard.preparing ||
		wizard.preparationRequestID == nil || *wizard.preparationRequestID != requestID {
		return false
	}
	if !d.ensureMoveAccount(wizard) {
		return false
	}
	if hint, ok := preparation.RecoveryHint(); ok {
		wizard.preparing = false
		wizard.preparation = nil
		wizard.preparationError = PreparationIssueRecoveryHint(hint)
		return true
	}
	if preview := preparation.ContainerUpgrade; preview != nil && preview.Available {
		// The upgrade is what this Move came to, so its question takes the
		// wizard's place.
		d.mode = ModeDashboard{}
		d.ShowContainerUpgradePreview(*preview, true)
		return true
	}
	wizard.preparing = false
	wizard.preparationError = nil
	if failure := preparation.SuspendPreflightFailure; failure != nil && !preparation.SourceUnavailable {
		wizard.preparation = nil
		wizard.preparationError = PreparationIssueInventory{failure}
	} else if preflight := preparation.SuspendPreflight; preflight != nil && preflight.HasBlockers() && !preparation.SourceUnavailable {
		wizard.preparation = nil
		wizard.preparationError = PreparationIssueBlocked{preflight}
	} else {
		wizard.preparation = &preparation
	}
	wizard.reviewMoveConsent(d, &preparation)
	return true
}

// SetMovePreparationFailed is ApplyMovePreparation for a failure.
func (d *DashboardState) SetMovePreparationFailed(sessionID string, requestID uint64, err error) (applied bool) {
	d.underOverlays(func() { applied = d.setMovePreparationFailed(sessionID, requestID, err) })
	return applied
}

func (d *DashboardState) setMovePreparationFailed(sessionID string, requestID uint64, err error) bool {
	mode, ok := d.mode.(ModeResume)
	if !ok {
		return false
	}
	wizard := mode.ResumeWizard
	if !wizard.moving ||
		wizard.sessionID != sessionID ||
		(wizard.step != WizardStepReview && wizard.step != WizardStepLaunching) ||
		!wizard.preparing ||
		wizard.preparationRequestID == nil || *wizard.preparationRequestID != requestID {
		return false
	}
	wizard.preparing = false
	wizard.preparation = nil
	wizard.preparationRequestID = nil
	message, refused := client.RefusalText(err)
	if !refused {
		message = l10n.F("Move preparation failed: %s", err.Error())
	}
	wizard.preparationError = PreparationIssueFailed(message)
	wizard.form.Focus(WizardControlSubmit)
	return true
}

// TakeMovePreparation validates the exact pending review again at the
// synchronous boundary before the CLI begins its lifecycle operation.
func (d *DashboardState) TakeMovePreparation(sessionID string, expected *core.MovePreparation) *core.MovePreparation {
	mode, ok := d.mode.(ModeResume)
	if !ok || !mode.moving || mode.sessionID != sessionID || expected == nil || mode.preparation != expected || !mode.form.SubmissionPending() {
		return nil
	}
	wizard := mode.ResumeWizard
	if !d.ensureMoveAccount(wizard) {
		return nil
	}
	selection := &expected.Selection
	if selection.SessionID != sessionID || selection.ProfileID == nil || *selection.ProfileID != wizard.destinationProfile() {
		invalidateMovePreparation(wizard)
		wizard.step = WizardStepProfile
		wizard.profileStepSkipped = false
		wizard.form.Focus(WizardControlProfileList)
		return nil
	}
	oldTarget := ""
	if selection.TargetTemplateID != nil {
		oldTarget = *selection.TargetTemplateID
	}
	_, locked := d.fixedMoveTargetID(sessionID)
	locked = locked || wizard.destinationLocked()
	currentTarget := wizard.TargetID(d)
	_, validTarget := d.config.Get().Targets[currentTarget]
	validTarget = validTarget && oldTarget == currentTarget
	if !locked && validTarget {
		_, rejected := d.resumeTargetRejection(sessionID, currentTarget)
		validTarget = !rejected
	}
	if !validTarget {
		invalidateMovePreparation(wizard)
		if locked {
			wizard.step = WizardStepProfile
			wizard.profileStepSkipped = false
			wizard.form.Focus(WizardControlProfileList)
		} else {
			wizard.step = WizardStepTarget
			wizard.targetStepSkipped = false
			wizard.form.Focus(WizardControlTargetList)
			d.reconcileResumeDestination()
		}
		return nil
	}
	preparation := wizard.preparation
	wizard.preparation = nil
	d.CancelModal()
	return preparation
}

// ApplySessionMountPreflightFailure opens the attached directory that failed
// the check before a launch, in the wizard that asked.
func (d *DashboardState) ApplySessionMountPreflightFailure(source string, message string) {
	d.underOverlays(func() { d.applySessionMountPreflightFailure(source, message) })
	d.EndResumePreflight()
}

func (d *DashboardState) applySessionMountPreflightFailure(source string, message string) {
	sameSource := func(mount core.AdditionalMount) bool {
		return slices.Equal(resumePathComponents(mount.Source), resumePathComponents(source))
	}
	switch mode := d.mode.(type) {
	case ModeNew:
		wizard := mode.NewWizard
		if index := slices.IndexFunc(wizard.mounts.mounts, sameSource); index >= 0 {
			wizard.mounts.selectedMount = index
			if prepareSelectedMountEditor(&wizard.mounts) {
				wizard.step = WizardStepMounts
			}
		}
		// The check has ended. Keeping its failure on the review means
		// leaving the editor does not start the same failing check again.
		wizard.remotePreflightInFlight = false
		preflightFailure := message
		wizard.remotePreflightError = &preflightFailure
		mountFailure := message
		wizard.mounts.error = &mountFailure
	case ModeResume:
		wizard := mode.ResumeWizard
		if index := slices.IndexFunc(wizard.mounts.mounts, sameSource); index >= 0 {
			wizard.mounts.selectedMount = index
			if prepareSelectedMountEditor(&wizard.mounts) {
				wizard.step = WizardStepMounts
			}
		}
		mountFailure := message
		wizard.mounts.error = &mountFailure
	default:
	}
}

// RetireWizardLaunchChecks keeps the draft when Settings may have changed
// the launch configuration. Advancing the generation under the overlays also
// removes prompts holding a launch, even after its check has finished.
func (d *DashboardState) RetireWizardLaunchChecks() {
	d.underOverlays(func() {
		wizard := d.openWizard()
		switch w := wizard.(type) {
		case *NewWizard:
			d.invalidateNewRemotePreflight(w)
		case *ResumeWizard:
			if w.moving {
				return // Move owns its preparation and deferred handoff.
			}
			d.invalidateSessionPreflight()
			w.preflightError = nil
		default:
			return
		}
		d.settlePathCheck()
		wizard.FormMut().SetSubmissionPending(false)
		if wizard.Step() == WizardStepLaunching {
			// Require explicit submission even if the original review was skipped.
			wizard.SetTargetStepSkipped(false)
			wizard.SetStep(WizardStepReview)
			wizard.FormMut().Focus(WizardControlSubmit)
		}
	})
}

// LaunchCheckCurrent reports whether the wizard that requested this check
// is still waiting for it, on screen or under overlays.
func (d *DashboardState) LaunchCheckCurrent(generation uint64) (current bool) {
	if generation == d.sessionPreflightGeneration {
		d.underOverlays(func() { current = d.openWizard() != nil })
	}
	return current
}

// FinishLaunchCheck closes what waited for a launch check that passed. A
// covering dialog stays on screen.
func (d *DashboardState) FinishLaunchCheck() {
	d.underOverlays(d.CancelModal)
}

// BeginRemoteSessionPreflight marks the new-session review as waiting for
// its network clone plan. The modal stays open so the result can be reviewed
// before creation.
func (d *DashboardState) BeginRemoteSessionPreflight(generation uint64) {
	if generation != d.SessionPreflightGeneration() {
		return
	}
	d.underOverlays(func() {
		if mode, ok := d.mode.(ModeNew); ok {
			mode.remotePreflightInFlight = true
			mode.remotePreflightError = nil
			mode.checkedPlan = nil
		}
	})
}

// ApplyRemoteSessionPreflight applies a completed network clone plan, or the
// sentence failure says about a check that did not pass, retaining it in the
// modal when the configured bundle cannot be used as an isolated source.
func (d *DashboardState) ApplyRemoteSessionPreflight(generation uint64, repositories []RemoteRepositoryPreview, bundleSize *core.HostContainerSize, failure *string) {
	if generation != d.SessionPreflightGeneration() {
		return
	}
	d.underOverlays(func() {
		if mode, ok := d.mode.(ModeNew); ok {
			mode.applyRemotePreflight(repositories, bundleSize, failure)
		}
	})
}

func (wizard *NewWizard) applyRemotePreflight(repositories []RemoteRepositoryPreview, bundleSize *core.HostContainerSize, failure *string) {
	wizard.remotePreflightInFlight = false
	if failure != nil {
		wizard.checkedPlan = nil
		wizard.remotePreflightError = failure
	} else {
		wizard.checkedPlan = &checkedRemotePlan{repositories: repositories, bundleSize: bundleSize}
		wizard.remotePreflightError = nil
	}
	wizard.form.Focus(WizardControlSubmit)
}

// PrerequisiteFailure is what the new-session wizard says about a check
// before the launch that err ended: the daemon's refusal as it wrote it,
// which tells the person what to change, or the check that failed.
func PrerequisiteFailure(err error) string {
	if refusal, refused := client.RefusalText(err); refused {
		return refusal
	}
	return l10n.F("Prerequisite check failed: %s", err.Error())
}
