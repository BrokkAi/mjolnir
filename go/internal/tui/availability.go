// Port of mj-tui/src/availability.rs.
//
// Request launch checks and render the verdicts published by the daemon.

package tui

import (
	"fmt"
	"iter"
	"maps"
	"reflect"
	"slices"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// Re-exports (pub use) of the daemon's machine runtime probe types.
type (
	MachineFinding      = wiretypes.MachineFinding
	MachineRuntimeProbe = wiretypes.MachineRuntimeProbe
)

// AvailabilityAvailability is availability.rs's Availability (prefixed:
// actions.rs also declares Availability): whether a launch check is wanted
// or held, and the daemon's last verdicts.
type AvailabilityAvailability struct {
	wanted   bool
	held     bool
	snapshot core.SharedSnapshot[wiretypes.RuntimeAvailability]
}

// newAvailabilityAvailability is Rust's Default: a check is wanted.
func newAvailabilityAvailability() AvailabilityAvailability {
	return AvailabilityAvailability{
		wanted:   true,
		snapshot: core.NewSharedSnapshot(wiretypes.RuntimeAvailability{}),
	}
}

func (d *DashboardState) wantAvailabilityCheck() {
	d.availability.wanted = true
}

// HoldAvailabilityCheck waits for first-run setup to decide whether the
// configuration is new.
func (d *DashboardState) HoldAvailabilityCheck() {
	d.availability.held = true
}

func (d *DashboardState) ReleaseAvailabilityCheck() {
	d.availability.held = false
}

// TakeAvailabilityCheck is the launch check to send now, nil when none is
// wanted or one is held.
func (d *DashboardState) TakeAvailabilityCheck() DashboardAction {
	if _, setup := d.mode.(ModeSetup); !d.availability.wanted || d.availability.held || setup {
		return nil
	}
	d.availability.wanted = false
	return DashboardActionCheckAvailability{}
}

// SetRuntimeConfigWithKeys keeps daemon-minted keys with their captured config.
func (d *DashboardState) SetRuntimeConfigWithKeys(config core.Config, availability core.SharedSnapshot[wiretypes.RuntimeAvailability], keys map[string]string) {
	d.profileHydrationFailedDemand = nil
	if !maps.Equal(d.liveCapabilityKeys, keys) {
		d.InvalidateDraftCapabilities()
	}
	d.liveCapabilityConfig = &config
	d.liveCapabilityKeys = maps.Clone(keys)
	d.SetRuntimeConfig(config, availability)
}

// SetRuntimeConfig installs configuration and its verdicts from the same
// feed frame.
func (d *DashboardState) SetRuntimeConfig(config core.Config, availability core.SharedSnapshot[wiretypes.RuntimeAvailability]) {
	if reflect.DeepEqual(*d.config.Get(), config) &&
		d.availability.snapshot.Equal(availability, func(a, b *wiretypes.RuntimeAvailability) bool {
			return reflect.DeepEqual(a, b)
		}) {
		d.observeMoveChoices()
		return
	}
	before := d.openWizardChoices()
	d.availability.snapshot = availability
	d.installConfig(config)
	d.reconcileWizardConfig(before)
	d.reportAwaitedMachines()
}

func (d *DashboardState) profileMissing(id string) (string, bool) {
	verdict, ok := d.availability.snapshot.Get().Profiles[id]
	if !ok {
		return "", false
	}
	return verdict.MissingReason()
}

func (d *DashboardState) missingTargetLines() []wiretypes.AvailabilityNote {
	return d.availability.snapshot.Get().TargetNotes
}

func (d *DashboardState) targetUnavailable(id string) (string, bool) {
	if target, ok := d.config.Get().Targets[id]; ok && target != nil {
		if notice, refused := target.LaunchRefusal(); refused {
			return notice.In(l10n.Current()), true
		}
	}
	if d.targetOffered(id) {
		return "", false
	}
	if line, ok := d.targetMissingLine(id); ok {
		return line, true
	}
	return l10n.F("%s is not available.", id), true
}

func (d *DashboardState) targetOffered(id string) bool {
	if _, enabled := d.config.Get().EnabledTarget(id); !enabled {
		return false
	}
	_, missing := d.targetMissingLine(id)
	return !missing
}

func (d *DashboardState) targetMissingLine(id string) (string, bool) {
	if _, enabled := d.config.Get().EnabledTarget(id); !enabled {
		return "", false
	}
	verdict, ok := d.availability.snapshot.Get().Targets[id]
	if !ok {
		return "", false
	}
	return verdict.MissingReason()
}

func (d *DashboardState) defaultEngineMissing(id string) bool {
	if !d.config.Get().IsDefaultTarget(id) {
		return false
	}
	_, missing := d.availability.snapshot.Get().UninstalledEngines[id]
	return missing
}

// noContainerEngineHere is the daemon's answer to whether this computer has
// local container runtimes and no engine installed for any of them.
func (d *DashboardState) noContainerEngineHere() bool {
	return d.availability.snapshot.Get().NoContainerEngine
}

func (d *DashboardState) machineRuntimeReason(id string) (string, bool) {
	reason, ok := d.availability.snapshot.Get().MachinesWithoutRuntime[id]
	return reason, ok
}

// profileOffered reports whether profile id is offered for new work.
func (d *DashboardState) profileOffered(id string) bool {
	if _, enabled := d.config.Get().EnabledProfile(id); !enabled {
		return false
	}
	_, missing := d.profileMissing(id)
	return !missing
}

// offeredProfiles is the profiles a new session can use, in configuration
// order.
func (d *DashboardState) offeredProfiles() iter.Seq2[string, core.HarnessProfile] {
	return func(yield func(string, core.HarnessProfile) bool) {
		for id, profile := range d.config.Get().EnabledProfiles() {
			if _, missing := d.profileMissing(id); missing {
				continue
			}
			if !yield(id, profile) {
				return
			}
		}
	}
}

// nthOfferedProfile is the id of the offered profile at index, if there is
// one.
func (d *DashboardState) nthOfferedProfile(index int) (string, bool) {
	position := 0
	for id := range d.offeredProfiles() {
		if position == index {
			return id, true
		}
		position++
	}
	return "", false
}

// offeredTargetOrFirst is wanted when it is offered, or the first offered
// runtime.
func (d *DashboardState) offeredTargetOrFirst(wanted string) string {
	if d.targetOffered(wanted) {
		return wanted
	}
	first, _ := d.replacementTarget(true)
	return first
}

// A launch check can settle temporary unavailability itself. Removing or
// disabling its target in the configuration invalidates the check.
func (d *DashboardState) wizardTargetAvailable(id string, checking bool) bool {
	if checking {
		_, enabled := d.config.Get().EnabledTarget(id)
		return enabled
	}
	return d.targetOffered(id)
}

// replacementTarget is the target a wizard gets in place of one it cannot
// keep: the first offered. A launch under way (launching) is left to its own
// checks, so there an enabled target will do.
func (d *DashboardState) replacementTarget(launching bool) (string, bool) {
	targets := d.offeredTargets()
	if len(targets) == 0 && launching {
		for id := range d.config.Get().EnabledTargets() {
			return id, true
		}
	}
	if len(targets) == 0 {
		return "", false
	}
	return targets[0], true
}

// availabilityTargetKeys is config.targets' keys in the BTreeMap's order.
func availabilityTargetKeys(config *core.Config) []string {
	keys := make([]string, 0, len(config.Targets))
	for id := range config.Targets {
		keys = append(keys, id)
	}
	slices.Sort(keys)
	return keys
}

// missingProfilesNotice is why no profile can be offered, when every enabled
// one is missing.
func (d *DashboardState) missingProfilesNotice() (string, bool) {
	lines := d.missingProfileLines()
	if len(lines) == 0 {
		return "", false
	}
	return l10n.F("No profile is available here. %s", strings.Join(lines, " ")), true
}

// missingProfileLines is the line under a profile list for each enabled
// profile it leaves out.
func (d *DashboardState) missingProfileLines() []string {
	var lines []string
	for id := range d.config.Get().EnabledProfiles() {
		if reason, missing := d.profileMissing(id); missing {
			lines = append(lines, fmt.Sprintf("%s: %s", id, reason))
		}
	}
	return lines
}

func (d *DashboardState) reconcileResumeWizard(before wizardChoices) {
	d.reconcileResumeDestination()
	mode, ok := d.mode.(ModeResume)
	if !before.checkingRepositories || !ok || !mode.usesRepositoryPreflight() {
		return
	}
	after := d.resumeProjectBundle(mode.sessionID)
	if !sameResumeProjectBundle(before.resumeBundle, after, before.submittingOriginRepositoryID) {
		d.RetireWizardLaunchChecks()
	}
}

func (w *ResumeWizard) usesRepositoryPreflight() bool {
	return !w.moving && w.source == ResumeSourceSession
}

// Use the same accepted project or legacy config entry as the daemon's
// repository check, including after a saved project has been merged.
func (d *DashboardState) resumeProjectBundle(sessionID string) *core.ProjectBundle {
	if session := d.SessionRecord(sessionID); session != nil {
		return session.ProjectBundle(d.config.Get())
	}
	return nil
}

func sameResumeProjectBundle(before, after *core.ProjectBundle, submittingRepositoryID string) bool {
	if before == nil || after == nil {
		return before == after
	}
	if submittingRepositoryID == "" {
		return before.SameRepositoryDefinition(*after)
	}
	// The replacement publishes its own origin before CheckRemaining
	// returns. Changes to the other sources still invalidate that result.
	return withoutRepositoryOrigin(*before, submittingRepositoryID).SameRepositoryDefinition(
		withoutRepositoryOrigin(*after, submittingRepositoryID))
}

func withoutRepositoryOrigin(bundle core.ProjectBundle, repositoryID string) core.ProjectBundle {
	bundle.Repositories = slices.Clone(bundle.Repositories)
	for i := range bundle.Repositories {
		if repo := &bundle.Repositories[i]; repo.ID == repositoryID {
			repo.Github, repo.Local = nil, nil
		}
	}
	return bundle
}

// reconcileResumeDestination keeps an open resume wizard on the profile and
// runtime it had chosen while they still exist. Resume replaces an unavailable
// profile; Move retains it until the user chooses another. The wizard returns
// to the affected step before anything launches. A confirmed Move keeps its
// choices until it is handed over, which checks them again, but only while its
// target is still configured. A wizard left with nothing to offer, before it
// launches, closes with the reason.
//
// A Resume in Launching has only skipped its review and waits for its checks.
// As in reconcileNewWizard, a choice that is merely unavailable now is left to
// those checks; one the configuration no longer has ends them (#1370).
func (d *DashboardState) reconcileResumeDestination() {
	mode, ok := d.mode.(ModeResume)
	if !ok {
		return
	}
	config := d.config.Get()
	targetID := mode.TargetID(d)
	_, configured := config.Targets[targetID]
	if mode.destinationLocked() {
		// The retry owns a fixed destination. Never replace it with another offer.
		if !configured || !mode.form.SubmissionPending() {
			d.ensureMoveAccount(mode.ResumeWizard)
		}
		return
	}
	// profileID is nil while a Move provider is selected.
	var profileID *string
	if id := mode.picker.profile.ID; id != "" {
		profileID = &id
	}
	var profiles []string
	for _, profile := range d.resumeWizardProfiles(mode.ResumeWizard) {
		profiles = append(profiles, profile.ID)
	}
	checking := mode.step == WizardStepLaunching
	firstTarget, haveTarget := d.replacementTarget(checking)
	lockedTarget := false
	if mode.moving {
		_, lockedTarget = d.fixedMoveTargetID(mode.sessionID)
	}
	// A sub-agent's Move follows its environment to another target.
	lockMoved := lockedTarget && mode.target != targetID
	mode.target = targetID
	submitted := mode.launchSubmitted() && configured
	profileGone := profileID == nil || !slices.Contains(profiles, *profileID)
	if checking && profileID != nil {
		_, enabled := config.EnabledProfile(*profileID)
		profileGone = !enabled
	}
	noProfiles := len(profiles) == 0 && (profileGone || !checking)
	if !submitted && ((!mode.moving && noProfiles) || (!lockedTarget && !haveTarget)) {
		d.closeWizardWithoutChoices(profileID, targetID, noProfiles)
		return
	}
	if mode.moving {
		mode.dropStaleDraw(d)
		mode.picker.observeMoveAccount(d)
		if mode.picker.focusedProvider != nil {
			profileGone = mode.picker.profile.Invalid || !mode.picker.providerOffered(d, mode.picker.focusedProvider)
		} else {
			profileGone = !mode.picker.moveAccountEligible(d)
		}
	}
	if submitted {
		return
	}
	targetGone := !configured || (!lockedTarget && !d.wizardTargetAvailable(targetID, checking))
	if lockedTarget && (targetGone || lockMoved) {
		invalidateMovePreparation(mode.ResumeWizard)
		mode.picker.profileSelectionRequest = nil
		mode.step = WizardStepProfile
		mode.profileStepSkipped = false
		mode.form.Focus(WizardControlProfileList)
		if targetGone {
			d.notices.Set(subagentMoveTargetMissing.T())
			return
		}
	}
	if !profileGone && !targetGone {
		return
	}
	if profileGone {
		mode.profileStepSkipped = false
	}
	mode.choiceReplaced = true
	if checking {
		mode.step = WizardStepReview
	}
	mode.noteDestinationChange(d)
	if !mode.moving && profileGone && len(profiles) > 0 {
		mode.picker.setProfileChoice(profileChoiceProfile(profiles[0]))
	}
	if targetGone {
		mode.target = firstTarget
		d.prepareWizardTarget(mode.ResumeWizard)
	}
	if returned, moved := returnToChangedStep(&mode.step, profileGone, targetGone, false); moved {
		var id string
		if profileID != nil {
			id = *profileID
		} else if provider := mode.picker.focusedProvider; provider != nil {
			// A provider chosen on the profile step and not drawn yet.
			id = provider.DisplayName()
		}
		d.reportWizardChoiceGone(returned, id, targetID)
	}
}

// reconcileNewWizard keeps an open new-session draft on choices that still
// exist. The draft holds its profile and target by id, so a reload cannot
// move them onto another row; this checks each against the new
// configuration and availability, reseats one that is gone on the first that
// is offered, and returns to the step where the change must be seen. before.projects
// is the project list the draft was showing before the reload.
// Provider selections still in flight are invalidated here and asked again
// by TakePrerequisiteCheck only if the draft still asks the same question.
func (d *DashboardState) reconcileNewWizard(before wizardChoices) {
	mode, ok := d.mode.(ModeNew)
	if !ok {
		return
	}
	wizard := mode.NewWizard
	pending := wizard.profileSelectionRequest != nil
	targetID := wizard.target
	chosen := wizard.profile
	projectID := wizard.bundle
	var resolved *newWizardResolvedProfile
	if wizard.resolvedProfile != nil {
		copied := *wizard.resolvedProfile
		resolved = &copied
	}
	if pending {
		d.invalidateSessionPreflight()
	}
	var chosenID *string
	if !chosen.AutoPrimary {
		id := chosen.ID
		chosenID = &id
	}
	// A draft in Launching has skipped its review and is waiting on the
	// checks that precede creation. While the choices it holds are still
	// configured, a check that now calls one unavailable is left to say so
	// itself, as for any launch under way (#1370); only a choice the
	// configuration no longer has is reseated.
	launching := wizard.step == WizardStepLaunching
	config := d.config.Get()
	firstTarget, haveTarget := d.replacementTarget(launching)
	noProfiles := true
	if launching {
		for range config.EnabledProfiles() {
			noProfiles = false
			break
		}
	} else {
		for range d.offeredProfiles() {
			noProfiles = false
			break
		}
	}
	if !haveTarget || noProfiles {
		d.closeWizardWithoutChoices(chosenID, targetID, noProfiles)
		return
	}
	var profileGone bool
	switch {
	case !launching:
		_, profileFound := d.newWizardProfileRow(chosen)
		profileGone = !profileFound
	case chosen.AutoPrimary:
		profileGone = !d.newWizardHasAutoPrimary()
	default:
		_, enabled := config.EnabledProfile(chosen.ID)
		profileGone = !enabled
	}
	// A provider's pick must still belong to the provider it was made for.
	resolvedStale := !launching && resolved != nil &&
		newWizardProviderForProfile(d, resolved.id) != resolved.provider
	targetGone := !d.wizardTargetAvailable(targetID, launching)
	var replacement *ProfileChoice
	if profileGone {
		if choice, ok := d.newWizardChoiceAt(0); ok {
			replacement = &choice
		}
	}
	var revealed core.QuotaProvider
	if replacement != nil && !replacement.AutoPrimary {
		revealed = newWizardProviderForProfile(d, replacement.ID)
	}
	if replacement != nil {
		wizard.setProfileChoice(*replacement)
	} else if resolvedStale {
		wizard.resolvedProfile = nil
	}
	if revealed != nil {
		if wizard.expandedProviders == nil {
			wizard.expandedProviders = map[core.QuotaProvider]struct{}{}
		}
		wizard.expandedProviders[revealed] = struct{}{}
	}
	if targetGone {
		// The size and errors shown were for the target that is gone. This
		// does not note a draft change, which would drop a provider selection
		// that still asks the same question.
		wizard.target = firstTarget
		wizard.clearProjectErrors()
		d.prepareWizardTarget(wizard)
	}
	var projectGone, projectChanged bool
	if wizard.goDirectory == "" {
		projectGone = d.reseatMissingProject(wizard, before.projects)
		// A project can point at a different checkout under the same ID.
		projectChanged = !core.IsBareProjectTarget(config.Targets[wizard.target]) &&
			!reflect.DeepEqual(before.newBundles[projectID], config.Bundles[projectID])
	} else if !reflect.DeepEqual(before.newBundles, config.Bundles) {
		d.invalidateNewRemotePreflight(wizard)
	}
	changed := profileGone || resolvedStale || targetGone || projectGone || projectChanged
	if changed {
		// A new-session draft in Launching has only skipped its review:
		// creation is submitted by closing the wizard, so no launch has been
		// accepted yet. Any check still running described the old choices;
		// its reply is refused by the generation bump below and the review
		// asks again.
		if wizard.step == WizardStepLaunching {
			wizard.step = WizardStepReview
		}
		wizard.checkedPlan = nil
		wizard.remotePreflightInFlight = false
		wizard.remotePreflightError = nil
	}
	gone, moved := returnToChangedStep(&wizard.step, profileGone || resolvedStale, targetGone, projectGone)
	if changed {
		d.invalidateSessionPreflight()
	}
	if moved && gone == WizardStepBundle {
		d.SetFailureNotice(l10n.F("Project %s is no longer configured.", projectID))
	} else if moved {
		id := ""
		if chosenID != nil {
			id = *chosenID
		}
		d.reportWizardChoiceGone(gone, id, targetID)
	}
}

// reseatMissingProject moves a draft off a project the configuration no longer
// has, to the one now on the same row of the list. It reports whether the
// launch would have used the missing project: a bare target runs in a
// directory instead.
func (d *DashboardState) reseatMissingProject(wizard *NewWizard, projects []string) bool {
	config := d.config.Get()
	gone := wizard.bundle
	if _, ok := config.Bundles[gone]; ok {
		return false
	}
	wizard.bundle = ""
	if ids := bundleIDsByRecentCreation(config, d.launchRecency); len(ids) > 0 {
		wizard.bundle = ids[min(max(slices.Index(projects, gone), 0), len(ids)-1)]
	}
	return gone != "" && !core.IsBareProjectTarget(config.Targets[wizard.target])
}

// wizardChoices is what an open wizard shows before a new configuration is
// installed, for reconcileWizardConfig to compare with.
type wizardChoices struct {
	step WizardStep
	// targetID and target are the chosen target and its definition, which is
	// nil when no wizard is open or the target is not configured.
	targetID string
	target   core.TargetTemplate
	// New offers all projects in recency order.
	projects   []string
	newBundles map[string]core.ProjectBundle
	// Resume checks one project, which can be missing from the config.
	resumeBundle                 *core.ProjectBundle
	checkingRepositories         bool
	submittingOriginRepositoryID string
}

func (d *DashboardState) openWizardChoices() (choices wizardChoices) {
	prompt := openLaunchPrompt(d.mode)
	d.underOverlays(func() {
		wizard := d.openWizard()
		if wizard == nil {
			return
		}
		targetID := wizard.TargetID(d)
		choices = wizardChoices{
			step:     wizard.Step(),
			targetID: targetID,
			target:   d.config.Get().Targets[targetID],
		}
		switch mode := d.mode.(type) {
		case ModeNew:
			choices.projects = bundleIDsByRecentCreation(d.config.Get(), d.launchRecency)
			choices.newBundles = d.config.Get().Bundles
		case ModeResume:
			if !mode.usesRepositoryPreflight() {
				return
			}
			choices.checkingRepositories = d.resumePreflightInFlight() || prompt != nil
			if !choices.checkingRepositories {
				return
			}
			if bundle := d.resumeProjectBundle(mode.sessionID); bundle != nil {
				choices.resumeBundle = new(*bundle)
			}
			if origin, ok := prompt.(ModeRepositoryOrigin); ok && origin.submitting {
				choices.submittingOriginRepositoryID = origin.repositoryID
			}
		default:
		}
	})
	return choices
}

// A non-nil generation ties the overlay to a particular launch draft.
type modeUpdate func(previous Mode, generation *uint64) Mode

// A modeOverlay owns the mode it will return to. A result may change that
// mode, including replacing or closing it, without disturbing the overlay.
//
//sumtype:decl
type modeOverlay interface {
	Mode
	updatePrevious(modeUpdate)
}

func (s *SetupDialog) updatePrevious(update modeUpdate) {
	s.previous = update(s.previous, nil)
}

// A completed check can still be waiting for consent. Follow the same
// generation marker that visitModes uses to expire a draft's prompts.
func openLaunchPrompt(mode Mode) (prompt modeOverlay) {
	overlay, ok := mode.(modeOverlay)
	if !ok {
		return nil
	}
	overlay.updatePrevious(func(previous Mode, generation *uint64) Mode {
		if generation != nil {
			prompt = overlay
		} else {
			prompt = openLaunchPrompt(previous)
		}
		return previous
	})
	return prompt
}

// visitModes walks from the screen down until visit accepts a mode. The
// replacement it returns goes back in the same place in the stack.
// A read-only lookup passes nil for dashboard.
func visitModes(mode Mode, dashboard *DashboardState, visit func(Mode) (Mode, bool)) Mode {
	if next, found := visit(mode); found {
		return next
	}
	if overlay, ok := mode.(modeOverlay); ok {
		overlay.updatePrevious(func(previous Mode, generation *uint64) Mode {
			next := visitModes(previous, dashboard, visit)
			// A prompt about one launch cannot follow a changed draft.
			// Unwind past it, retaining any unrelated dialogs above it.
			if dashboard != nil && generation != nil && *generation != dashboard.SessionPreflightGeneration() {
				mode = next
			}
			return next
		})
	}
	return mode
}

// underOverlays runs on the underlying dialog or wizard, even when Settings
// and confirmations cover it.
func (d *DashboardState) underOverlays(run func()) {
	d.inMode(func(mode Mode) bool { return !isMode[modeOverlay](mode) }, run)
}

// inMode runs on the topmost matching mode. Use it when a background result
// may close or replace the dialog that waits for it.
func (d *DashboardState) inMode(match func(Mode) bool, run func()) (found bool) {
	d.mode = visitModes(d.mode, d, func(mode Mode) (Mode, bool) {
		if !match(mode) {
			return mode, false
		}
		d.mode = mode
		run()
		found = true
		return d.mode, true
	})
	return found
}

// openMode finds a dialog for a result that only changes its contents.
func openMode[M Mode](mode Mode) (dialog M, found bool) {
	visitModes(mode, nil, func(current Mode) (Mode, bool) {
		dialog, found = current.(M)
		return current, found
	})
	return dialog, found
}

func isMode[M Mode](mode Mode) bool {
	_, ok := mode.(M)
	return ok
}

// openLate runs open, which opens a dialog or wizard that a background result
// asks for, when the dashboard is on screen. When the person has anything else
// open it does nothing and reports false: the result must not replace their
// work, nor appear later when they no longer expect it. Beneath a confirmation
// it could also be lost unseen, because some buttons lead elsewhere.
func (d *DashboardState) openLate(open func()) (opened bool) {
	if !isMode[ModeDashboard](d.mode) {
		return false
	}
	open()
	return true
}

// openWizard is the session wizard on screen, nil for none.
func (d *DashboardState) openWizard() WizardDraft {
	switch mode := d.mode.(type) {
	case ModeNew:
		return mode.NewWizard
	case ModeResume:
		return mode.ResumeWizard
	default:
		return nil
	}
}

// returnToRedefinedTarget sends an open wizard back to its target step when
// the target it still has now runs another kind of environment or another
// machine. Its size, directories and running checks were for the old one, so
// this is a new choice of target under the same id. A launch already submitted
// is left to its own preflight, and a Move retry keeps its fixed destination.
func (d *DashboardState) returnToRedefinedTarget(before wizardChoices) {
	wizard := d.openWizard()
	if wizard == nil || before.target == nil || wizard.TargetID(d) != before.targetID {
		return
	}
	now := d.config.Get().Targets[before.targetID]
	if now == nil || core.SameTargetMachine(before.target, now) {
		return
	}
	step := WizardStepTarget
	if mode, ok := d.mode.(ModeNew); ok {
		mode.worktreeOptions = nil
	}
	if mode, ok := d.mode.(ModeResume); ok {
		if mode.launchSubmitted() || mode.destinationLocked() {
			return
		}
		if _, fixed := d.fixedMoveTargetID(mode.sessionID); mode.moving && fixed {
			step = WizardStepProfile
		}
		mode.choiceReplaced = true
	}
	d.prepareWizardTarget(wizard)
	if wizard.Step() == WizardStepProfile {
		return
	}
	wizard.NoteDraftChange(d, DraftChangeTargetSelected)
	wizard.SetTargetStepSkipped(false)
	wizard.SetStep(step)
	d.SetFailureNotice(l10n.F("The configuration of %s changed. Check your choices before you continue.", before.targetID))
}

// closeWizardWithoutChoices closes a wizard whose configuration left
// nothing to choose, saying why.
func (d *DashboardState) closeWizardWithoutChoices(profileID *string, targetID string, noProfiles bool) {
	var reason string
	switch {
	case profileID != nil && noProfiles:
		reason = l10n.T("No profile is available here.")
		if missing, ok := d.profileMissing(*profileID); ok {
			reason = l10n.F("No profile is available here. %s: %s", *profileID, missing)
		}
	case noProfiles:
		reason = l10n.T("No profile is available here.")
	default:
		reason = l10n.T("No runtime is available here.")
		if missing, ok := d.targetMissingLine(targetID); ok {
			reason = l10n.F("No runtime is available here. %s: %s", targetID, missing)
		}
	}
	// A check still running would launch the draft that is closed here.
	d.invalidateSessionPreflight()
	d.mode = ModeDashboard{}
	d.SetFailureNotice(reason)
}

// reportWizardChoiceGone tells the person which choice a reload removed.
func (d *DashboardState) reportWizardChoiceGone(step WizardStep, profileID string, targetID string) {
	var id, reason string
	var known bool
	if step == WizardStepProfile {
		id = profileID
		reason, known = d.profileMissing(profileID)
	} else {
		id = targetID
		reason, known = d.targetMissingLine(targetID)
	}
	if known {
		d.SetFailureNotice(l10n.F("%s is no longer available: %s", id, reason))
	} else {
		d.SetFailureNotice(l10n.F("%s is no longer available.", id))
	}
}

// returnToChangedStep sends a wizard past the step of a choice that just
// disappeared back to that step. It returns the step it returned to, if it
// moved. A launch already submitted is left to its own preflight.
func returnToChangedStep(step *WizardStep, profileGone, targetGone, projectGone bool) (WizardStep, bool) {
	if *step == WizardStepLaunching {
		return *step, false
	}
	if profileGone && *step != WizardStepProfile {
		*step = WizardStepProfile
		return WizardStepProfile, true
	}
	if targetGone && *step != WizardStepProfile && *step != WizardStepTarget {
		*step = WizardStepTarget
		return WizardStepTarget, true
	}
	if projectGone && (*step == WizardStepReview || *step == WizardStepMounts) {
		*step = WizardStepBundle
		return WizardStepBundle, true
	}
	return *step, false
}
