// Port of mj-tui/src/wizards/dashboard/begin.rs.

// Opening the new-session, resume, archive-restore and Move wizards.

package tui

import (
	"maps"
	"slices"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/chat"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// recentLaunchChoice is the launch the new-session wizard seeds its choices
// from: the last interactive launch when this client made one, else the
// newest session. Nil when there is none.
func (d *DashboardState) recentLaunchChoice() *wiretypes.LaunchRecency {
	config := d.config.Get()
	var choice *wiretypes.LaunchRecency
	if recent := d.recentLaunch; recent != nil {
		interactive := []wiretypes.LaunchRecency{{
			BundleID:         recent.BundleID,
			LastProfile:      recent.ProfileID,
			TargetTemplateID: recent.TargetID,
		}}
		choice = mostRecentConfiguredSession(config, interactive)
	} else {
		choice = mostRecentConfiguredSession(config, d.launchRecency)
	}
	if choice == nil {
		return nil
	}
	copied := *choice
	return &copied
}

func (d *DashboardState) newWizardHasAutoPrimary() bool {
	return d.config.Get().Subagents.PrimaryConfigured()
}

func (d *DashboardState) newWizardProfileCount() int {
	count := 0
	for range d.offeredProfiles() {
		count++
	}
	if d.newWizardHasAutoPrimary() {
		count++
	}
	return count
}

// newWizardProfileChoices is the profile page's choices in row order: Auto
// first when a primary list is configured, then each offered profile.
func (d *DashboardState) newWizardProfileChoices() []ProfileChoice {
	var choices []ProfileChoice
	if d.newWizardHasAutoPrimary() {
		choices = append(choices, profileChoiceAutoPrimary())
	}
	for id := range d.offeredProfiles() {
		choices = append(choices, profileChoiceProfile(id))
	}
	return choices
}

// newWizardChoiceAt is the choice on a profile row, false past the end.
func (d *DashboardState) newWizardChoiceAt(row int) (ProfileChoice, bool) {
	choices := d.newWizardProfileChoices()
	if row < 0 || row >= len(choices) {
		return ProfileChoice{}, false
	}
	return choices[row], true
}

// newWizardProfileRow is where a choice sits in the current row order; false
// once it is gone.
func (d *DashboardState) newWizardProfileRow(choice ProfileChoice) (int, bool) {
	row := slices.Index(d.newWizardProfileChoices(), choice)
	return row, row >= 0
}

// recentOfferedProfileID is the profile of the launch the wizard seeds from,
// if still offered.
func (d *DashboardState) recentOfferedProfileID() (string, bool) {
	session := d.recentLaunchChoice()
	if session == nil || !d.profileOffered(session.LastProfile) {
		return "", false
	}
	return session.LastProfile, true
}

// defaultNewProfileChoice is the choice the wizard opens on: the most recent
// launch's profile, else the first row (Auto when a primary list is
// configured).
func (d *DashboardState) defaultNewProfileChoice() ProfileChoice {
	if id, ok := d.recentOfferedProfileID(); ok {
		return profileChoiceProfile(id)
	}
	if choice, ok := d.newWizardChoiceAt(0); ok {
		return choice
	}
	panic("an offered profile was checked above")
}

func (d *DashboardState) beginNew() DashboardAction {
	if action := d.gitIdentityGateAction(); action != nil {
		return action
	}
	if mode := d.goMode; mode != nil {
		if mode.Recipe != nil {
			return d.goLaunch(mode)
		}
		return d.changeGoSetup()
	}
	return d.beginNewWizard()
}

func (d *DashboardState) beginNewWizard() DashboardAction {
	return d.beginNewWizardCarrying(CarriedLaunchSettings{})
}

// missingNewWizardSection names the Settings page New would open in place
// of a wizard when it has no choices.
func (d *DashboardState) missingNewWizardSection() string {
	for range d.offeredProfiles() {
		if len(d.offeredTargets()) == 0 {
			return "targets"
		}
		return ""
	}
	return "profiles"
}

// beginNewWizardCarrying opens the new-session wizard with settings copied
// from another session, which it launches with and draws accounts for.
func (d *DashboardState) beginNewWizardCarrying(carried CarriedLaunchSettings) DashboardAction {
	// Opening a picker is when what is there matters; the answer arrives in
	// the background and changes the list only if it differs. It is asked
	// for even when nothing is offered now, so a stale answer is replaced.
	d.wantAvailabilityCheck()
	switch d.missingNewWizardSection() {
	case "profiles":
		d.beginSettingsSection("profiles", nil)
		if missing, ok := d.missingProfilesNotice(); ok {
			d.notices.Set(missing)
		}
		return DashboardActionNone{}
	case "targets":
		d.beginSettingsSection("targets", nil)
		var missing []string
		for _, line := range d.missingTargetLines() {
			missing = append(missing, line.Full)
		}
		if len(missing) > 0 {
			d.notices.Set(l10n.F("No runtime is available here. %s", strings.Join(missing, " ")))
		}
		return DashboardActionNone{}
	}
	config := d.config.Get()
	recent := d.recentLaunchChoice()
	profile := d.defaultNewProfileChoice()
	bundle := ""
	wantedTarget := "localhost"
	if recent != nil {
		// recentLaunchChoice names only configured projects.
		bundle = recent.BundleID
		wantedTarget = recent.TargetTemplateID
	}
	if ids := bundleIDsByRecentCreation(config, d.launchRecency); recent == nil && len(ids) > 0 {
		bundle = ids[0]
	}
	target := d.offeredTargetOrFirst(wantedTarget)
	profileID := profile.ID
	if profile.AutoPrimary {
		profileID = ""
	}
	delegation := SubagentDraft{}
	delegation.refreshCreateFromState(profileID, newWizardProviderForProfile(d, profileID), config, d.state.Get())
	expandedProviders := maps.Clone(d.newWizardExpandedProviders)
	workspaceID := ""
	if active := d.activeWorkspaceID.Get(); *active != nil {
		workspaceID = **active
	}
	picker := defaultProjectPicker()
	d.invalidateSessionPreflight()
	d.mode = ModeNew{&NewWizard{
		carried:          carried,
		subagents:        &delegation,
		workspaceID:      workspaceID,
		step:             WizardStepProfile,
		profilePicker:    profilePicker{profile: profile, expandedProviders: expandedProviders},
		bundle:           bundle,
		target:           target,
		mounts:           newMountWizard(),
		projectPicker:    &picker,
		newBundleSource:  chat.NewPathInput(),
		projectDirectory: chat.NewPathInput(),
		newRepository:    newRepositoryDraft{name: chat.NewPathInput()},
		form:             chat.NewDialog[WizardControl](),
	}}
	d.mountHistoryRefreshPending = true
	return d.skipInitialProfile()
}

// BeginResumeFor opens the resume wizard for one session by id. The
// dashboard reaches this for a failed but checkpointed session; the resume
// dialog reaches it for a stopped one.
func (d *DashboardState) BeginResumeFor(sessionID string) DashboardAction {
	workspaceID := ""
	if active := d.activeWorkspaceID.Get(); *active != nil {
		workspaceID = **active
	}
	return d.beginResumeInWorkspace(sessionID, workspaceID)
}

// BeginResumeImported opens the resume wizard for a session just imported,
// unless the person has opened something else: the import's notice names the
// session, and Sessions lists it.
func (d *DashboardState) BeginResumeImported(sessionID string) DashboardAction {
	var action DashboardAction = DashboardActionNone{}
	d.openLate(func() { action = d.BeginResumeFor(sessionID) })
	return action
}

// borrowedRecoveryRefusal is Resume's refusal, in this terminal's language,
// for a session that holds a recovery copy it may not be restored from
// because it works in another session's environment
// (core.RestoresFromRecoveryCopy). The daemon withholds Resume from such a
// session, and this says why instead of claiming it has no copy.
func (d *DashboardState) borrowedRecoveryRefusal(session *core.SessionRecord) (string, bool) {
	if !session.HasRecoveryCopy() || session.RestoresFromRecoveryCopy(d.state.Get().EnvironmentOwners.GetShared(session.ID)) {
		return "", false
	}
	return core.BorrowedRecoveryRefusal().MessageIn(l10n.Current()), true
}

func (d *DashboardState) resumeInProgress(verdict wiretypes.SessionVerdict) bool {
	if verdict.Transition == nil && verdict.Resume != wiretypes.SessionOfferTransitioning && verdict.Resume != wiretypes.SessionOfferOperationInProgress {
		return false
	}
	d.notices.Set(l10n.T("This session already has an operation in progress."))
	return true
}

func (d *DashboardState) beginResumeInWorkspace(sessionID string, workspaceID string) DashboardAction {
	record := d.SessionRecord(sessionID)
	if record == nil {
		return DashboardActionNone{}
	}
	session := *record
	verdict := d.verdict(sessionID)
	if d.resumeInProgress(verdict) {
		return DashboardActionNone{}
	}
	if refusal := recoveryRefusal(sessionID, verdict); refusal != "" {
		d.notices.Set(refusal)
		return DashboardActionNone{}
	}
	offer := verdict.Resume
	if !offer.Offered() {
		var message string
		switch offer {
		case wiretypes.SessionOfferActive:
			message = l10n.T("This session is active; press Enter to open it.")
		case wiretypes.SessionOfferMoveQueueHeld:
			message = core.MoveQueueHeldRefusal().MessageIn(l10n.Current())
		case wiretypes.SessionOfferMoveEnvironmentRetained:
			message = core.MoveEnvironmentHeldRefusal().MessageIn(l10n.Current())
		default:
			message = l10n.T("This session has no verified recovery copy to resume.")
			if refusal, borrowed := d.borrowedRecoveryRefusal(&session); borrowed {
				message = refusal
			}
		}
		d.notices.Set(message)
		return DashboardActionNone{}
	}
	if _, retry := d.failedLaunchRetries[sessionID]; retry {
		size, mounts := core.RequestedContainerSettings(d.config.Get().Targets[session.TargetTemplateID], session.ResourceAllocation, session.AdditionalMounts)
		return DashboardActionResumeSession{
			SessionID:          session.ID,
			WorkspaceID:        session.WorkspaceID,
			ProfileID:          session.LastProfile,
			TargetTemplateID:   session.TargetTemplateID,
			AdditionalMounts:   mounts,
			ResourceAllocation: size,
			DiscardQueue:       false,
		}
	}
	d.wantAvailabilityCheck()
	compatible := d.compatibleProfiles(session.ID)
	if len(compatible) == 0 || len(d.offeredTargets()) == 0 {
		notice, ok := d.missingProfilesNotice()
		if !ok {
			notice = l10n.T("Resume needs a profile and a target template.")
		}
		d.notices.Set(notice)
		return DashboardActionNone{}
	}
	profile := max(slices.IndexFunc(compatible, func(candidate CompatibleProfile) bool {
		return candidate.ID == session.LastProfile
	}), 0)
	target := d.offeredTargetOrFirst(session.TargetTemplateID)
	var policy core.SubagentPolicy
	if session.Subagents != nil {
		policy = *session.Subagents
	}
	delegation := newSubagentDraft(policy)
	d.invalidateSessionPreflight()
	d.mode = ModeResume{&ResumeWizard{
		subagents:   &delegation,
		sessionID:   session.ID,
		source:      ResumeSourceSession,
		title:       d.sessionName(&session).String(),
		workspaceID: workspaceID,
		step:        WizardStepProfile,
		picker:      profilePicker{profile: profileChoiceProfile(compatible[profile].ID)},
		target:      target,
		mounts:      mountWizardWithMounts(slices.Clone(session.AdditionalMounts)),
		form:        chat.NewDialog[WizardControl](),
	}}
	d.mountHistoryRefreshPending = true
	return d.skipInitialProfile()
}

// beginArchiveRestore opens the resume wizard for an archived history index
// session.
//
// The Mjolnir record is gone, but the index carries the profile and target
// the session ran under, so the wizard opens on them. An id the
// configuration no longer has leaves that step on its first choice, which is
// what a restore with nothing to go on has always done.
func (d *DashboardState) beginArchiveRestore(wikiID string, title string, profileID *string, targetID *string) DashboardAction {
	d.wantAvailabilityCheck()
	anyProfile := false
	for range d.offeredProfiles() {
		anyProfile = true
		break
	}
	if !anyProfile || len(d.offeredTargets()) == 0 {
		notice, ok := d.missingProfilesNotice()
		if !ok {
			notice = l10n.T("Restoring needs a profile and a target template.")
		}
		d.notices.Set(notice)
		return DashboardActionNone{}
	}
	// A wizard opened now could only end in a refused Restore.
	if d.archiveRestoreInFlight(wikiID) {
		d.notices.Set(archiveRestoreInFlight.T())
		return DashboardActionNone{}
	}
	// The same lists the wizard indexes into: resumeWizardProfiles for an
	// archive source, and every configured target.
	profile := 0
	var archiveProfiles []string
	for id := range d.offeredProfiles() {
		archiveProfiles = append(archiveProfiles, id)
	}
	if profileID != nil {
		position := 0
		for id := range d.offeredProfiles() {
			if id == *profileID {
				profile = position
				break
			}
			position++
		}
	}
	target := availabilityTargetKeys(d.config.Get())[0]
	if targetID != nil {
		if _, ok := d.config.Get().Targets[*targetID]; ok {
			target = *targetID
		}
	}
	workspaceID := ""
	if active := d.activeWorkspaceID.Get(); *active != nil {
		workspaceID = **active
	}
	d.invalidateSessionPreflight()
	d.mode = ModeResume{&ResumeWizard{
		subagents:   &SubagentDraft{},
		sessionID:   wikiID,
		source:      ResumeSourceArchive,
		title:       title,
		workspaceID: workspaceID,
		step:        WizardStepProfile,
		picker:      profilePicker{profile: profileChoiceProfile(archiveProfiles[profile])},
		target:      target,
		mounts:      mountWizardWithMounts(nil),
		form:        chat.NewDialog[WizardControl](),
	}}
	d.mountHistoryRefreshPending = true
	return d.skipInitialProfile()
}

// beginMove opens the resume controls for an active session as a Move
// operation. The source workspace and session identity are fixed; only the
// destination profile, target, sizing, and attachments are editable.
func (d *DashboardState) beginMove() DashboardAction {
	selected := d.selectedSession()
	if selected == nil {
		return DashboardActionNone{}
	}
	return d.beginMoveOf(*selected)
}

// beginMoveOf opens the Move wizard for session.
func (d *DashboardState) beginMoveOf(session core.SessionRecord) DashboardAction {
	return d.beginMoveOfWithChoice(session, nil, nil)
}

func (d *DashboardState) beginMoveOfWithChoice(session core.SessionRecord, retained *ProfileChoice, provider core.QuotaProvider) DashboardAction {
	d.wantAvailabilityCheck()
	target, locked := d.fixedMoveTargetID(session.ID)
	compatible := d.moveProfiles(session.ID)
	noTarget := len(d.offeredTargets()) == 0
	if locked {
		_, configured := d.config.Get().Targets[target]
		noTarget = !configured
	}
	if (len(compatible) == 0 && retained == nil) || noTarget {
		notice, ok := d.missingProfilesNotice()
		if !ok {
			notice = l10n.T("Move needs a profile and a target template.")
		}
		d.notices.Set(notice)
		return DashboardActionNone{}
	}
	var choice ProfileChoice
	if retained != nil {
		choice = *retained
	} else {
		profile := max(slices.IndexFunc(compatible, func(candidate CompatibleProfile) bool { return candidate.ID == session.LastProfile }), 0)
		choice = profileChoiceProfile(compatible[profile].ID)
	}
	picker := profilePicker{moveSessionID: session.ID, profile: choice, focusedProvider: provider}
	picker.observeMoveAccount(d)
	if !locked {
		target = d.offeredTargetOrFirst(session.TargetTemplateID)
	}
	// A fresh Move with all boxes clear requests no delegation, including
	// for legacy Native sessions. Recovery uses the accepted selection.
	policy := core.SubagentPolicy{Mode: core.SubagentPolicyNone}
	if session.Subagents.UsesMjolnir() {
		policy = *session.Subagents
	}
	delegation := newSubagentDraft(policy)
	settings := d.moveStartSettings(&session)
	workspaceID := ""
	if active := d.activeWorkspaceID.Get(); *active != nil {
		workspaceID = **active
	}
	d.invalidateSessionPreflight()
	d.mode = ModeResume{&ResumeWizard{
		subagents:          &delegation,
		sessionID:          session.ID,
		source:             ResumeSourceSession,
		title:              d.sessionName(&session).String(),
		workspaceID:        workspaceID,
		moving:             true,
		step:               WizardStepProfile,
		picker:             picker,
		target:             target,
		mounts:             mountWizardWithMounts(slices.Clone(settings.AdditionalMounts)),
		resourceAllocation: settings.ResourceAllocation,
		// Move's safe default is to leave pending work idle. The review
		// checkbox can explicitly opt into starting it after readiness.
		discardQueue: true,
		form:         chat.NewDialog[WizardControl](),
	}}
	d.mountHistoryRefreshPending = true
	return d.skipInitialProfile()
}

// ReopenMoveAfterProviderChange offers a fresh choice only for the same live source
// and only while no other dialog owns the dashboard.
func (d *DashboardState) ReopenMoveAfterProviderChange(source core.SessionRecord, choice ProfileChoice) bool {
	if _, ok := d.mode.(ModeDashboard); !ok {
		return false
	}
	current := d.SessionRecord(source.ID)
	if current == nil || !current.State.IsActive() || current.LastProfile != source.LastProfile || current.TargetTemplateID != source.TargetTemplateID || current.HarnessKind != source.HarnessKind {
		return false
	}
	choice.Invalid = true
	d.beginMoveOfWithChoice(*current, &choice, nil)
	if mode, ok := d.mode.(ModeResume); ok && mode.moving && mode.sessionID == source.ID {
		d.quotaProviders.requestRefresh()
		d.notices.Set(l10n.F("Selected profile %s is no longer available. Choose a profile again.", choice.ID))
		return true
	}
	return false
}

// BeginMoveRecovery opens the Move wizard for a retained failure while the
// source is still live. The failed destination is prefilled so the user can
// inspect the exact interruption and queue choice before retrying it.
func (d *DashboardState) BeginMoveRecovery(operation core.MoveOperation) {
	record := d.state.Get().Sessions.GetShared(operation.Selection.SessionID)
	if record == nil {
		d.SetFailureNotice(l10n.T("Move recovery session is no longer available."))
		return
	}
	session := *record
	if !session.State.IsActive() {
		d.SetFailureNotice(
			l10n.T("Move source is stopped; use Resume with previous settings or retry the retained destination."),
		)
		return
	}
	if operation.Selection.ProfileID == nil {
		d.SetFailureNotice(l10n.T("Move recovery has no retained destination profile."))
		return
	}
	profileID := *operation.Selection.ProfileID
	if operation.Selection.TargetTemplateID == nil {
		d.SetFailureNotice(l10n.T("Move recovery has no retained destination target."))
		return
	}
	targetID := *operation.Selection.TargetTemplateID
	profile := slices.IndexFunc(d.moveProfiles(session.ID), func(candidate CompatibleProfile) bool {
		return candidate.ID == profileID
	})
	if profile < 0 {
		d.SetFailureNotice(l10n.F("Move profile %s is no longer configured.", profileID))
		return
	}
	if _, ok := d.config.Get().Targets[targetID]; !ok {
		d.SetFailureNotice(l10n.F("Move target %s is no longer configured.", targetID))
		return
	}
	// A sub-agent that moves with its parent's environment keeps the
	// environment it has; a standalone orchestrator takes the Move's.
	borrowed := d.state.Get().MoveKeepsTarget(session.ID)
	wizard := d.moveRecoveryReview(&operation)
	step := WizardStepProfile
	if operation.HoldsRetryState() {
		step = WizardStepReview
	}
	start := d.moveStartSettings(&session)
	mounts, allocation := start.AdditionalMounts, start.ResourceAllocation
	if !borrowed && operation.Selection.AdditionalMounts != nil {
		mounts = *operation.Selection.AdditionalMounts
	}
	if !borrowed && operation.Selection.ResourceAllocation != nil {
		allocation = operation.Selection.ResourceAllocation
	}
	if operation.HoldsRetryState() {
		settings := operation.DestinationContainerSettings()
		mounts, allocation = settings.AdditionalMounts, settings.ResourceAllocation
	}
	workspaceID := ""
	if active := d.activeWorkspaceID.Get(); *active != nil {
		workspaceID = **active
	}
	wizard.source = ResumeSourceSession
	wizard.title = d.sessionName(&session).String()
	wizard.workspaceID = workspaceID
	wizard.step = step
	wizard.mounts = mountWizardWithMounts(slices.Clone(mounts))
	wizard.resourceAllocation = allocation
	wizard.form = chat.NewDialog[WizardControl]()
	d.invalidateSessionPreflight()
	d.mode = ModeResume{&wizard}
	d.mountHistoryRefreshPending = true
}

// The recovery confirmation can retry directly. Use the same destination
// and grants there as in the wizard for an active source.
func (d *DashboardState) moveRecoveryReview(operation *core.MoveOperation) ResumeWizard {
	selection := &operation.Selection
	session := d.moveSession(selection.SessionID, operation)
	profile := operation.SourceProfileID
	if selection.ProfileID != nil {
		profile = *selection.ProfileID
	}
	var policy core.SubagentPolicy
	if selection.Subagents != nil {
		policy = *selection.Subagents
	} else if session != nil && session.Subagents != nil {
		policy = *session.Subagents
	}
	delegation := newSubagentDraft(policy)
	delegation.locked = operation.MoveDelegationLocked()
	wizard := ResumeWizard{
		subagents:    &delegation,
		sessionID:    selection.SessionID,
		moving:       true,
		picker:       profilePicker{moveSessionID: selection.SessionID, profile: profileChoiceProfile(profile)},
		retry:        operation,
		discardQueue: operation.Queue == core.ResumeQueueDispositionDiscard,
	}
	if selection.TargetTemplateID != nil {
		wizard.target = *selection.TargetTemplateID
	}
	if fixed, locked := d.fixedMoveTargetID(selection.SessionID); locked && !wizard.destinationLocked() {
		wizard.target = fixed
	}
	d.updateMoveChoices(&wizard)
	return wizard
}

func (d *DashboardState) skipInitialProfile() DashboardAction {
	switch mode := d.mode.(type) {
	case ModeNew:
		if mode.ProfileCount(d) != 1 {
			return DashboardActionNone{}
		}
		d.mode = ModeDashboard{}
		mode.SetProfileStepSkipped(true)
		mode.SetProfile(d, 0)
		return d.advanceNewWizard(mode.NewWizard)
	case ModeResume:
		// A Move that still draws its account waits for Next, so a failed
		// draw is not asked again on every event.
		if mode.ProfileCount(d) != 1 || (mode.moving && (!mode.ProfileAdvanceEnabled(d) || d.moveDraw(mode.ResumeWizard) != nil)) {
			return DashboardActionNone{}
		}
		d.mode = ModeDashboard{}
		mode.SetProfileStepSkipped(true)
		if !mode.moving {
			mode.SetProfile(d, 0)
		}
		return d.advanceResumeWizard(mode.ResumeWizard)
	default:
	}
	return DashboardActionNone{}
}

// TakeMountHistoryRefresh asks once per wizard open for the stored mount and
// project history, which sessions created after startup add to. The
// dashboard loop polls this after every event, as it does
// TakePrerequisiteCheck, and runs the read on a worker.
func (d *DashboardState) TakeMountHistoryRefresh() (DashboardAction, bool) {
	if !d.mountHistoryRefreshPending {
		return nil, false
	}
	d.mountHistoryRefreshPending = false
	return DashboardActionLoadMountHistory{}, true
}

// ApplyMountHistory replaces the remembered mount and project history with
// what the database holds now, by host.
func (d *DashboardState) ApplyMountHistory(history map[string][]string) {
	d.state.Mut().MountHistory = core.CollectSnapshotMap(maps.All(history))
	d.underOverlays(d.refreshWizardHistory)
}

func (d *DashboardState) refreshWizardHistory() {
	entries := d.recentProjectEntries()
	mode, ok := d.mode.(ModeNew)
	if !ok {
		return
	}
	wizard := mode.NewWizard
	if wizard.step == WizardStepNewBundle && wizard.projectPicker.tab == ProjectTabRecent {
		selected := 0
		if picker := wizard.projectPicker; picker.selected >= 0 && picker.selected < len(picker.entries) {
			source := picker.entries[picker.selected].Source
			if index := slices.IndexFunc(entries, func(entry core.ProjectEntry) bool {
				return entry.Source == source
			}); index >= 0 {
				selected = index
			}
		}
		wizard.projectPicker.selected = selected
		wizard.projectPicker.entries = entries
	}
	if wizard.step == WizardStepProjectDirectory {
		wizard.projectHistory = nil
		targets := d.config.Get().Targets
		if target, ok := targets[wizard.target]; ok {
			if host, ok := core.ProjectHistoryHost(target); ok {
				wizard.projectHistory = slices.Clone(d.state.Get().ProjectDirectories(host))
			}
		}
		wizard.projectHistoryIndex = min(wizard.projectHistoryIndex, max(len(wizard.projectHistory)-1, 0))
	}
}

// wizardClonedChoice is Rust's `.as_deref().cloned()` of a boxed choice: a
// copy the wizard's draft may change without touching the record it came
// from.
func wizardClonedChoice(choice *core.SubagentChoice) *core.SubagentChoice {
	if choice == nil {
		return nil
	}
	copied := choice.Clone()
	return &copied
}

// moveStartSettings is the size and attached directories a Move of session
// starts from: what the Move inherits, which for a sub-agent that moves only
// in place is the environment it has, not the settings saved for its next
// container.
func (d *DashboardState) moveStartSettings(session *core.SessionRecord) core.AppliedContainerSettings {
	return d.state.Get().MoveInheritedSettings(session)
}
