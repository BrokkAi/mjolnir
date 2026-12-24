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
			return notice, true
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

// offeredTargetIndexOrFirst is the index in config.targets of wanted when it
// is offered, or of the first offered runtime.
func (d *DashboardState) offeredTargetIndexOrFirst(wanted string) int {
	keys := availabilityTargetKeys(d.config.Get())
	if index := slices.Index(keys, wanted); index >= 0 && d.targetOffered(wanted) {
		return index
	}
	if index := slices.IndexFunc(keys, d.targetOffered); index >= 0 {
		return index
	}
	return 0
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

// resumeWizardSelection is the (profile id, target id) an open resume wizard
// has chosen, so an answer that removes one can move the wizard off it. The
// new-session draft keeps its choices by id and reconciles itself; see
// reconcileNewWizard. Nil when no resume wizard is open; profile is nil
// while a Move provider is selected.
func (d *DashboardState) resumeWizardSelection() *wiretypes.DaemonPair[*string, string] {
	if mode, ok := d.mode.(ModeResume); ok {
		var profile *string
		if mode.picker.profile.ID != "" {
			id := mode.picker.profile.ID
			profile = &id
		}
		return &wiretypes.DaemonPair[*string, string]{First: profile, Second: mode.TargetID(d)}
	}
	return nil
}

// reselectResumeWizard keeps an open resume wizard on the profile and
// runtime it had chosen, by id. Resume replaces an unavailable profile;
// Move retains it until the user chooses another. The wizard returns to the
// affected step before anything launches. A confirmed Move keeps its choices
// until it is handed over, which checks them again, but only while its target
// is still configured. A wizard left with nothing to offer, before it
// launches, closes with the reason.
//
// A Resume in Launching has only skipped its review and waits for its checks.
// As in reconcileNewWizard, a choice that is merely unavailable now is left to
// those checks; one the configuration no longer has ends them (#1370).
func (d *DashboardState) reselectResumeWizard(selected *wiretypes.DaemonPair[*string, string]) {
	if selected == nil {
		return
	}
	profileID, targetID := selected.First, selected.Second
	mode, ok := d.mode.(ModeResume)
	if !ok {
		return
	}
	if mode.destinationLocked() {
		// The retry owns a fixed destination. Never replace it with another offer.
		if _, configured := d.config.Get().Targets[targetID]; !configured || !mode.form.SubmissionPending() {
			d.ensureMoveAccount(mode.ResumeWizard)
		}
		return
	}
	var profiles []string
	for _, profile := range d.resumeWizardProfiles(mode.ResumeWizard) {
		profiles = append(profiles, profile.ID)
	}
	checking := mode.step == WizardStepLaunching
	config := d.config.Get()
	targetKeys := availabilityTargetKeys(config)
	firstTarget := slices.IndexFunc(targetKeys, d.targetOffered)
	if checking && firstTarget < 0 && len(targetKeys) > 0 {
		firstTarget = 0
	}
	sourceTarget, lockedTarget := "", false
	if mode.moving {
		sourceTarget, lockedTarget = d.fixedMoveTargetID(mode.sessionID)
	}
	previousTarget := targetID
	if lockedTarget {
		targetID = sourceTarget
	}
	targetIndex := slices.Index(targetKeys, targetID)
	submitted := mode.launchSubmitted() && targetIndex >= 0
	profileGone := profileID == nil || !slices.Contains(profiles, *profileID)
	if checking && profileID != nil {
		_, enabled := config.EnabledProfile(*profileID)
		profileGone = !enabled
	}
	noProfiles := len(profiles) == 0 && (profileGone || !checking)
	if !submitted && ((!mode.moving && noProfiles) || (!lockedTarget && firstTarget < 0)) {
		d.closeWizardWithoutChoices(profileID, targetID, noProfiles)
		return
	}
	if mode.moving {
		mode.picker.observeMoveAccount(d)
		if mode.picker.focusedProvider != nil {
			profileGone = mode.picker.profile.Invalid || !mode.picker.providerOffered(d, mode.picker.focusedProvider)
		} else {
			profileGone = !mode.picker.moveAccountEligible(d)
		}
	}
	target := -1
	if targetIndex >= 0 && (lockedTarget || checking || d.targetOffered(targetID)) {
		target = targetIndex
	}
	if lockedTarget && !submitted && target < 0 {
		invalidateMovePreparation(mode.ResumeWizard)
		mode.picker.profileSelectionRequest = nil
		mode.target = -1
		mode.step = WizardStepProfile
		mode.profileStepSkipped = false
		mode.form.Focus(WizardControlProfileList)
		d.notices.Set(subagentMoveTargetMissing.T())
		return
	}
	if lockedTarget && !submitted && previousTarget != targetID {
		invalidateMovePreparation(mode.ResumeWizard)
		mode.picker.profileSelectionRequest = nil
		mode.step = WizardStepProfile
		mode.profileStepSkipped = false
		mode.form.Focus(WizardControlProfileList)
	}
	var gone *WizardStep
	if !submitted && (profileGone || target < 0) {
		if profileGone {
			mode.profileStepSkipped = false
		}
		// A check still running would launch the choice that is gone.
		d.EndResumePreflight()
		mode.choiceReplaced = true
		if checking {
			mode.step = WizardStepReview
		}
		mode.noteDestinationChange()
		if mode.moving && profileGone {
			mode.picker.profileSelectionRequest = nil
		}
	}
	if !submitted {
		if !mode.moving && profileGone && len(profiles) > 0 {
			mode.picker.setProfileChoice(profileChoiceProfile(profiles[0]))
		}
		switch {
		case target >= 0:
			mode.target = target
		case firstTarget >= 0:
			mode.target = firstTarget
		default:
			mode.target = 0
		}
		if returned, moved := returnToChangedStep(&mode.step, profileGone, target < 0, false); moved {
			gone = &returned
		}
	} else {
		mode.target = targetIndex
	}

	if gone != nil {
		var id string
		if profileID != nil {
			id = *profileID
		}
		d.reportWizardChoiceGone(*gone, id, targetID)
	}
}

// reconcileNewWizard keeps an open new-session draft on choices that still
// exist. The draft holds its profile and target by id, so a reload cannot
// move them onto another row; this checks each against the new
// configuration and availability, reseats one that is gone on the first that
// is offered, and returns to the step where the change must be seen. projects
// is the project list the draft was showing before the reload.
// Provider selections still in flight are invalidated here and asked again
// by TakePrerequisiteCheck only if the draft still asks the same question.
func (d *DashboardState) reconcileNewWizard(projects []string) {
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
	targetKeys := availabilityTargetKeys(config)
	firstTarget, haveTarget := "", false
	for _, id := range targetKeys {
		if d.targetOffered(id) {
			firstTarget, haveTarget = id, true
			break
		}
	}
	if !haveTarget && launching && len(targetKeys) > 0 {
		firstTarget, haveTarget = targetKeys[0], true
	}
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
	var targetGone bool
	if launching {
		_, present := config.Targets[targetID]
		targetGone = !present
	} else {
		targetGone = !d.targetOffered(targetID)
	}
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
		wizard.target = firstTarget
	}
	projectGone := d.reseatMissingProject(wizard, projects)
	changed := profileGone || resolvedStale || targetGone || projectGone
	if changed {
		// A new-session draft in Launching has only skipped its review:
		// creation is submitted by closing the wizard, so no launch has been
		// accepted yet. Any check still running described the old choices;
		// its reply is refused by the generation bump below and the review
		// asks again.
		if wizard.step == WizardStepLaunching {
			wizard.step = WizardStepReview
		}
		wizard.remoteRepositories = nil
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
	// resume is the resume wizard's selection; see resumeWizardSelection.
	resume *wiretypes.DaemonPair[*string, string]
	step   WizardStep
	// targetID and target are the chosen target and its definition, which is
	// nil when no wizard is open or the target is not configured.
	targetID string
	target   core.TargetTemplate
	// projects is the project list, in the order shown.
	projects []string
}

func (d *DashboardState) openWizardChoices() (choices wizardChoices) {
	d.underConfirmations(func() {
		wizard := d.openWizard()
		if wizard == nil {
			return
		}
		targetID := wizard.TargetID(d)
		choices = wizardChoices{
			resume:   d.resumeWizardSelection(),
			step:     wizard.Step(),
			targetID: targetID,
			target:   d.config.Get().Targets[targetID],
			projects: bundleIDsByRecentCreation(d.config.Get(), d.launchRecency),
		}
	})
	return choices
}

// underConfirmations runs run on the mode a confirmation will return to, and
// leaves the confirmation on screen. A reload must reach a wizard there too:
// it is shown again without another reload.
func (d *DashboardState) underConfirmations(run func()) {
	confirm, ok := d.mode.(ModeConfirm)
	if !ok {
		run()
		return
	}
	confirm.updatePrevious(func(previous Mode) Mode {
		d.mode = previous
		d.underConfirmations(run)
		return d.mode
	})
	d.mode = confirm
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
