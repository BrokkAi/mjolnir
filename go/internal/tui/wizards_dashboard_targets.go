// Port of mj-tui/src/wizards/dashboard/targets.rs.

// The wizards' target step: which targets are offered,
// project directory checks, and container sizing against host capacity.

package tui

import (
	"maps"
	"reflect"
	"slices"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// fixedMoveTargetID names the source target of a sub-agent that moves with
// another session's environment, which Move cannot edit. A standalone
// orchestrator chooses its destination like any other session.
func (d *DashboardState) fixedMoveTargetID(sessionID string) (string, bool) {
	if !d.state.Get().MoveKeepsTarget(sessionID) {
		return "", false
	}
	if session := d.SessionRecord(sessionID); session != nil {
		return session.TargetTemplateID, true
	}
	return "", true
}

func (d *DashboardState) selectWizardTarget(wizard WizardDraft, index int) DashboardAction {
	if wizard.Target(d) != index {
		wizard.NoteDraftChange(d, DraftChangeTargetSelected)
		wizard.SetTarget(d, index)
		if wizard.PreparesTargetOnSelect(d) {
			action := d.prepareWizardTarget(wizard)
			d.mode = wizard.IntoMode()
			return action
		}
	}
	return d.keep(wizard)
}

// wizardReturn names the session wizard that Add machine… left for Settings,
// so the same wizard can open again once Settings closes.
//
// It holds the wizard's identity and, for Move, its selected account choice,
// not the wizard. A draft is owed answers by background work; one set aside while
// Settings rewrites that configuration would come back pointing at other
// rows and waiting for answers that were dropped. Opening the wizard again
// from the configuration as it then is cannot go stale that way, and its
// target step lists what the new machine runs.
type wizardReturn struct {
	// resume is false for New session, whose other fields are unset.
	resume      bool
	sessionID   string
	workspaceID string
	source      ResumeSource
	title       string
	moving      bool
	// profileID and targetID are the draft's choices, which an archive has
	// no record to read again from.
	profileID  *string
	targetID   *string
	moveChoice ProfileChoice
}

// loneRuntimeNote is what a wizard says where its target step would have
// been, when that step was skipped because it offered one runtime: where the
// session runs, and how to get somewhere else to run it. The target step is
// the only place a wizard lists runtimes, so skipping it would otherwise
// hide that there can be others. False when the step was shown, or was
// skipped because the choice is fixed: a sub-agent that borrows its parent's
// environment moves on its parent's target.
func (d *DashboardState) loneRuntimeNote(wizard WizardDraft) (string, bool) {
	back := wizard.Return(d)
	if !wizard.TargetStepSkipped() || (back.moving && d.state.Get().MoveKeepsTarget(back.sessionID)) {
		return "", false
	}
	targetID := wizard.TargetID(d)
	if _, local := d.config.Get().Targets[targetID].(core.TargetTemplateLocalBare); local && d.noContainerEngineHere() {
		// Mjolnir adds a container runtime itself once an engine is there.
		return l10n.F(
			"Runs on %s, directly on this computer: no other runtime was found. Install Podman or Docker to run sessions in a container here, or choose Add machine… to run them on another computer.",
			targetID,
		), true
	}
	return l10n.F(
		"Runs on %s, the only runtime available. Choose Add machine… to run sessions on another computer.",
		targetID,
	), true
}

// addMachineNote is the note a step shows with its Add machine…, when it
// shows one: loneRuntimeNote on the first step that follows a skipped target
// step. New session reaches its project step first; Resume and Move have
// only the review. The target step itself has the button and no note.
func (d *DashboardState) addMachineNote(wizard WizardDraft) (string, bool) {
	switch wizard.Step() {
	case WizardStepProjectDirectory:
		return d.loneRuntimeNote(wizard)
	case WizardStepReview:
		if wizard.HasBack() && wizard.Return(d).resume {
			return d.loneRuntimeNote(wizard)
		}
	default:
	}
	return "", false
}

// offersAddMachine is whether wizard shows Add machine… on its current step:
// on the target step, and wherever addMachineNote stands in for it.
func (d *DashboardState) offersAddMachine(wizard WizardDraft) bool {
	if wizard.Step() == WizardStepTarget {
		return true
	}
	_, noted := d.addMachineNote(wizard)
	return noted
}

// addMachineFromWizard leaves wizard for Settings' new-machine prompt, and
// notes which wizard to open again when Settings closes (TakeWizardReturn).
func (d *DashboardState) addMachineFromWizard(wizard WizardDraft) DashboardAction {
	if move, ok := wizard.(*ResumeWizard); ok && move.moving {
		move.picker.observeMoveAccount(d)
	}
	back := wizard.Return(d)
	// As Cancel leaves it, so nothing the draft asked for can land later.
	d.CancelModal()
	d.beginAddMachine()
	d.wizardReturn = &back
	return DashboardActionNone{}
}

// TakeWizardReturn opens again the wizard Add machine… left, once Settings
// and anything it opened have closed, however they closed: saved, discarded
// or cancelled. The dashboard loop polls this after every event, as it does
// TakeUIFollowup, so there is one place the return is decided. A sign-in
// queued by that Settings goes first; the wizard follows it.
func (d *DashboardState) TakeWizardReturn() (DashboardAction, bool) {
	if d.wizardReturn == nil || d.ModalOpen() || d.pendingSetupLogin != nil {
		return nil, false
	}
	d.observeMoveWizardReturn()
	back := *d.wizardReturn
	d.wizardReturn = nil
	// Only while the wizard is opened again, below (loneTarget).
	d.reopeningWizard = true
	defer func() { d.reopeningWizard = false }()
	switch {
	case !back.resume:
		// Go mode's wizard is the same one with the recipe's choices.
		return d.changeGoSetup(), true
	case back.source == ResumeSourceArchive:
		return d.beginArchiveRestore(back.sessionID, back.title, back.profileID, back.targetID), true
	case back.moving:
		// Asked as the Move command asks: the session may have stopped or
		// started another operation while Settings was open.
		record := d.SessionRecord(back.sessionID)
		switch availability := lifecycleOfferFor(d, back.sessionID, moveSessionOffer).(type) {
		case AvailabilityReady:
			if record != nil {
				return d.beginMoveOfWithChoice(*record, &back.moveChoice), true
			}
		case AvailabilityBlocked:
			d.SetNotice(l10n.F("Move is unavailable now: %s.", availability.Reason))
			return DashboardActionNone{}, true
		case AvailabilityHidden:
		}
		d.SetNotice(l10n.T("This session can no longer be moved."))
		return DashboardActionNone{}, true
	default:
		return d.beginResumeInWorkspace(back.sessionID, back.workspaceID), true
	}
}

// observeMoveChoices updates an active Move and a Move left in Settings.
func (d *DashboardState) observeMoveChoices() {
	if mode, ok := d.mode.(ModeResume); ok && mode.moving {
		d.reselectResumeWizard(d.resumeWizardSelection())
	}
	d.observeMoveWizardReturn()
}

// observeMoveWizardReturn records facts that changed while Settings owns the
// modal, without restoring the wizard or its old asynchronous operations.
func (d *DashboardState) observeMoveWizardReturn() {
	back := d.wizardReturn
	if back == nil || !back.moving {
		return
	}
	picker := profilePicker{moveSessionID: back.sessionID, profile: back.moveChoice}
	picker.observeMoveAccount(d)
	back.moveChoice = picker.profile
}

// beginProjectDirectoryChecks starts checks for the local directories of
// configured projects that have no current answer. A check in flight is
// never repeated.
func (d *DashboardState) beginProjectDirectoryChecks() (DashboardAction, bool) {
	now := time.Now()
	wanted := map[string]struct{}{}
	for _, bundle := range d.config.Get().Bundles {
		for _, repository := range bundle.Repositories {
			if repository.Local == nil {
				continue
			}
			path := *repository.Local
			check, known := d.projectDirectoryChecks[path]
			if !known || (check.state != ProjectDirectoryStateChecking &&
				now.Sub(check.recordedAt) >= projectDirectoryCheckTTL) {
				wanted[path] = struct{}{}
			}
		}
	}
	paths := slices.Sorted(maps.Keys(wanted))
	if len(paths) == 0 {
		return nil, false
	}
	if d.projectDirectoryChecks == nil {
		d.projectDirectoryChecks = make(map[string]ProjectDirectoryCheck)
	}
	for _, path := range paths {
		d.projectDirectoryChecks[path] = ProjectDirectoryCheck{
			state:      ProjectDirectoryStateChecking,
			recordedAt: now,
		}
	}
	return DashboardActionCheckProjectDirectories{Paths: paths}, true
}

// ApplyProjectDirectoryCheck records the answer for path: whether it is a
// directory, or nil when the check could not tell.
func (d *DashboardState) ApplyProjectDirectoryCheck(path string, exists *bool) {
	state := ProjectDirectoryStateUnknown
	if exists != nil {
		if *exists {
			state = ProjectDirectoryStatePresent
		} else {
			state = ProjectDirectoryStateMissing
		}
	}
	if d.projectDirectoryChecks == nil {
		d.projectDirectoryChecks = make(map[string]ProjectDirectoryCheck)
	}
	d.projectDirectoryChecks[path] = ProjectDirectoryCheck{state: state, recordedAt: time.Now()}
}

// missingProjectDirectories is the configured local directories of bundle
// that the last check found missing. A directory not yet checked is not
// called missing.
func (d *DashboardState) missingProjectDirectories(bundle *core.ProjectBundle) []string {
	var missing []string
	for _, repository := range bundle.Repositories {
		if repository.Local == nil {
			continue
		}
		if check, ok := d.projectDirectoryChecks[*repository.Local]; ok && check.state == ProjectDirectoryStateMissing {
			missing = append(missing, *repository.Local)
		}
	}
	return missing
}

// offeredTargetIndices is the indexes into config.Targets (in key order) of
// the targets the wizards list: every one that is offered
// (DashboardState.targetOffered). wizard.target keeps indexing the full map;
// only the rows shown, and the position selected among them, go through this
// list.
func (d *DashboardState) offeredTargetIndices() []int {
	var offered []int
	for index, id := range slices.Sorted(maps.Keys(d.config.Get().Targets)) {
		if d.targetOffered(id) {
			offered = append(offered, index)
		}
	}
	return offered
}

// targetRow is the row target (an index into config.Targets) has among the
// offered targets. A target that is not offered has no row, so the first
// stands in and Next stays disabled by the target's own rejection.
func (d *DashboardState) targetRow(target int) int {
	return max(slices.Index(d.offeredTargetIndices(), target), 0)
}

// resumeWizardProfiles is the profiles the resume wizard offers. A record's
// resume is limited to the profiles compatible with it; an archived session
// has no record, so every enabled profile can carry its summary.
func (d *DashboardState) resumeWizardProfiles(wizard *ResumeWizard) []CompatibleProfile {
	if wizard.moving {
		return d.moveProfiles(wizard.sessionID)
	}
	if wizard.source == ResumeSourceSession {
		return d.compatibleProfiles(wizard.sessionID)
	}
	profiles := d.config.Get().Profiles
	var offered []CompatibleProfile
	for _, id := range slices.Sorted(maps.Keys(profiles)) {
		if d.profileOffered(id) {
			offered = append(offered, CompatibleProfile{ID: id, Kind: profiles[id].Kind})
		}
	}
	return offered
}

// resumeTargetRejection is why this session cannot resume on targetID, or
// false when it can.
func (d *DashboardState) resumeTargetRejection(sessionID string, targetID string) (string, bool) {
	if reason, ok := d.targetUnavailable(targetID); ok {
		return reason, true
	}
	return d.resumeTargetIncompatibility(sessionID, targetID)
}

// resumeTargetIncompatibility is why this session could not resume on
// targetID even once the target is ready. An archived session has no record
// here, so nothing rules a target out for it.
func (d *DashboardState) resumeTargetIncompatibility(sessionID string, targetID string) (string, bool) {
	session := d.SessionRecord(sessionID)
	if session == nil {
		return "", false
	}
	checkout, err := d.state.Get().Checkout(sessionID)
	if err != nil {
		checkout = session.RecordCheckout()
	}
	if _, err := client.ResumeCompatibilityWithCheckout(session, checkout, d.config.Get(), targetID); err != nil {
		if refusal, ok := core.RefusalOf(err); ok {
			return refusal.MessageIn(l10n.Current()), true
		}
		return err.Error(), true
	}
	return "", false
}

// loneTarget is the index of the only target the target step would offer
// wizard, when that step has nothing else to decide.
//
// The step lists every offered target. One counts unless the draft cannot
// use it, such as a bundle session on a local bare target. A target no
// answer has reached yet is offered, so the step is shown while it might
// gain a choice. The one target must also have no size to set: a container
// or EC2 target is sized on that step, so its step is kept. So is the step
// of a configuration with a machine no runtime runs on, which the step
// names.
func (d *DashboardState) loneTarget(wizard WizardDraft) (int, bool) {
	config := d.config.Get()
	for range config.MachinesWithoutRuntimes() {
		return 0, false
	}
	// A wizard reopened after Add machine shows the step the person left it
	// for. The configuration here may not hold the new machine yet (the save
	// is acknowledged before the feed delivers it), so its single runtime
	// would otherwise skip the step that is about to list the machine.
	if d.reopeningWizard {
		return 0, false
	}
	ids := slices.Sorted(maps.Keys(config.Targets))
	found := -1
	for index, id := range ids {
		if !d.targetOffered(id) || !wizard.TargetCompatible(d, id) {
			continue
		}
		if found >= 0 {
			return 0, false
		}
		found = index
	}
	if found < 0 {
		return 0, false
	}
	noSize := false
	switch config.Targets[ids[found]].(type) {
	case core.TargetTemplateLocalBare, core.TargetTemplateSshBare:
		noSize = true
	default:
	}
	if _, rejected := wizard.TargetRejection(d, ids[found]); !noSize || rejected {
		return 0, false
	}
	return found, true
}

// skipTargetStep selects the target step's only target when loneTarget finds
// one, and records whether it did. The caller then advances from the target
// step, as Next there would; on false it shows the step.
func (d *DashboardState) skipTargetStep(wizard WizardDraft) bool {
	index, ok := d.loneTarget(wizard)
	if !ok {
		wizard.SetTargetStepSkipped(false)
		return false
	}
	if wizard.Target(d) != index {
		wizard.NoteDraftChange(d, DraftChangeTargetSelected)
		wizard.SetTarget(d, index)
	}
	// A bare target has no size, so this only clears a size left from the
	// target selected before, and never asks for EC2 sizes.
	d.prepareWizardTarget(wizard)
	wizard.SetTargetStepSkipped(true)
	return true
}

// refreshWizardResourceLimits: capacity samples validate the same draft as
// keystrokes; they never replace typed values with a silently clamped
// allocation.
func (d *DashboardState) refreshWizardResourceLimits(affected []string) {
	var index int
	var initialized bool
	switch mode := d.mode.(type) {
	case ModeNew:
		index, initialized = mode.Target(d), mode.resourceEditor.targetID != nil
	case ModeResume:
		index, initialized = mode.Target(d), mode.resourceEditor.targetID != nil
	default:
		return
	}
	targets := d.config.Get().Targets
	id := nthKey(targets, index)
	if !initialized || !slices.Contains(affected, id) || !core.IsContainerTarget(targets[id]) {
		return
	}
	mode := d.mode
	d.mode = ModeDashboard{}
	switch wizard := mode.(type) {
	case ModeNew:
		d.refreshResourceDraft(wizard.NewWizard)
	case ModeResume:
		d.refreshResourceDraft(wizard.ResumeWizard)
	default:
	}
	d.mode = mode
}

func (d *DashboardState) refreshResourceDraft(wizard WizardDraft) {
	before := wizard.ResourceAllocation()
	d.validateWizardResources(wizard)
	if !reflect.DeepEqual(wizard.ResourceAllocation(), before) {
		wizard.NoteDraftChange(d, DraftChangeResourcesAdjusted)
		if wizard.ResourceAllocation() == nil && wizard.Step() != WizardStepProfile {
			wizard.SetStep(WizardStepTarget)
			wizard.FormMut().Focus(WizardControlResourceCpu)
		}
	}
}

func (d *DashboardState) initializeWizardResources(wizard WizardDraft) DashboardAction {
	targets := d.config.Get().Targets
	targetID := wizard.TargetID(d)
	if editor := wizard.ResourceEditor(); editor.targetID != nil && *editor.targetID == targetID {
		return DashboardActionNone{}
	}
	if allocation := wizard.ResourceAllocation(); allocation != nil {
		editor := wizard.ResourceEditorMut()
		editor.reset(allocation)
		id := targetID
		editor.targetID = &id
		if core.IsContainerTarget(targets[targetID]) {
			d.validateWizardResources(wizard)
		}
		return DashboardActionNone{}
	}
	action := d.prepareWizardTarget(wizard)
	if core.IsContainerTarget(targets[targetID]) {
		d.validateWizardResources(wizard)
	}
	return action
}

func (d *DashboardState) prepareWizardTarget(wizard WizardDraft) DashboardAction {
	previous := wizard.PreviousAllocation(d)
	targetIndex := wizard.Target(d)
	prepared, sizingError, action := d.prepareTarget(targetIndex, previous)
	allocation, failure := wizard.SizingMut()
	*allocation = prepared
	*failure = sizingError
	targetID := nthKey(d.config.Get().Targets, targetIndex)
	editor := wizard.ResourceEditorMut()
	editor.reset(wizard.ResourceAllocation())
	editor.targetID = &targetID
	return action
}

// prepareTarget is the sizing for the target at targetIndex. A container
// previous allocation — the size a session being resumed or moved already
// ran with — is explicit for that session and wins outright, clamped to
// the host. Otherwise the resolver picks among the target's configured
// size, the remembered host size, and the baseline; the bundle tier
// stays nil here — a bundle's configured size does not size sessions
// from the wizard. Rust writes the allocation and sizing error through
// `&mut Option` parameters; Go returns them (nil for None) with the
// action.
func (d *DashboardState) prepareTarget(targetIndex int, previous core.SessionResourceAllocation) (allocation core.SessionResourceAllocation, sizingError *string, action DashboardAction) {
	targets := d.config.Get().Targets
	targetID := nthKey(targets, targetIndex)
	target := targets[targetID]
	switch target.(type) {
	case core.TargetTemplateLocalPodman,
		core.TargetTemplateLocalDocker,
		core.TargetTemplateAppleContainer,
		core.TargetTemplateSshPodman,
		core.TargetTemplateSshDocker,
		core.TargetTemplateSshAppleContainer,
		core.TargetTemplateSshNitro:
		var limits *core.HostContainerSize
		if host := d.hostLimits(targetID); host != nil {
			limits = &core.HostContainerSize{Cpus: host.Cpus, MemoryBytes: host.MemoryBytes}
		}
		if container, ok := previous.(core.SessionResourceAllocationContainer); ok {
			size := core.ClampContainerSize(core.HostContainerSize(container), limits)
			return core.SessionResourceAllocationContainer(size), nil, DashboardActionNone{}
		}
		var templateDefault *core.HostContainerSize
		if container := target.Container(); container != nil {
			templateDefault = container.DefaultHostContainerSize()
		}
		resolved := core.ResolveDefaultContainerSize(core.ContainerSizeDefaults{
			Bundle:     nil,
			Target:     templateDefault,
			Remembered: d.rememberedContainerSize(target),
			Limits:     limits,
		})
		return core.SessionResourceAllocationContainer(resolved.Size), nil, DashboardActionNone{}
	case core.TargetTemplateAwsEc2:
		notice := core.LegacyEC2TargetNotice
		return nil, &notice, DashboardActionNone{}
	case core.TargetTemplateLocalBare, core.TargetTemplateSshBare:
	}
	// A bare target, local or over SSH, has no size to set.
	return nil, nil, DashboardActionNone{}
}

// rememberedContainerSize is the size remembered for target's host, or nil
// when the host has none (or the target takes no sized host).
func (d *DashboardState) rememberedContainerSize(target core.TargetTemplate) *core.HostContainerSize {
	if host, ok := core.ContainerSizeHost(target); ok {
		if size, ok := d.state.Get().ContainerSizes.Get(host); ok {
			return &size
		}
	}
	return nil
}

// hostLimits is the logical cores and total memory of the host that runs
// targetID, when its capacity reading has arrived; nil before then.
func (d *DashboardState) hostLimits(targetID string) *HostLimits {
	for _, key := range slices.Sorted(maps.Keys(d.capacityDetails)) {
		detail := d.capacityDetails[key]
		if !slices.Contains(detail.Reading.TargetIDs, targetID) {
			continue
		}
		if !detail.Reading.HasReading {
			return nil
		}
		return &HostLimits{Cpus: detail.Reading.LogicalCores, MemoryBytes: detail.Reading.MemoryTotalBytes}
	}
	return nil
}

func (d *DashboardState) hostContainerCapacity(targetID string) *core.HostContainerCapacity {
	for _, key := range slices.Sorted(maps.Keys(d.containerCapacities)) {
		capacity := d.containerCapacities[key]
		if slices.Contains(capacity.TargetIDs, targetID) {
			found := capacity.Capacity
			return &found
		}
	}
	return nil
}

func (d *DashboardState) SetContainerCapacities(capacities map[string]wiretypes.RuntimeContainerCapacity) {
	same := func(left, right wiretypes.RuntimeContainerCapacity) bool {
		return slices.Equal(left.TargetIDs, right.TargetIDs) && left.Capacity == right.Capacity
	}
	affected := map[string]struct{}{}
	for targetID, capacity := range d.containerCapacities {
		if next, ok := capacities[targetID]; !ok || !same(next, capacity) {
			for _, id := range capacity.TargetIDs {
				affected[id] = struct{}{}
			}
		}
	}
	for targetID, capacity := range capacities {
		if previous, ok := d.containerCapacities[targetID]; !ok || !same(previous, capacity) {
			for _, id := range capacity.TargetIDs {
				affected[id] = struct{}{}
			}
		}
	}
	d.containerCapacities = capacities
	d.refreshWizardResourceLimits(slices.Sorted(maps.Keys(affected)))
}

func (d *DashboardState) validateWizardResources(wizard WizardDraft) {
	targets := d.config.Get().Targets
	targetID := wizard.TargetID(d)
	_, usesRemaining := wizard.RememberContainerSize()
	capacity := d.hostContainerCapacity(targetID)
	// Remaining capacity is advisory except where RAM has a hard limit.
	// Editors still cap values at the physical host totals. Only a new
	// session is refused here: a resumed or moved session may already be
	// counted in the projection, and the daemon excludes it when deciding.
	var limits *HostLimits
	if capacity != nil {
		limits = &HostLimits{Cpus: capacity.Total.Cpus, MemoryBytes: capacity.Total.MemoryBytes}
	} else {
		limits = d.hostLimits(targetID)
	}
	value, err := wizard.ResourceEditor().allocation(limits, usesRemaining)
	allocation, failure := wizard.SizingMut()
	if err != nil {
		*allocation = nil
		message := err.Error()
		*failure = &message
		return
	}
	*failure = nil
	if capacity != nil && usesRemaining {
		if template, ok := targets[targetID]; ok {
			if reason, hard := core.ContainerMemoryHardLimitReason(template); hard && capacity.Refuses(value, true) {
				message := capacity.RefusalMessage(value, reason.Explanation())
				*failure = &message
			}
		}
	}
	if *failure == nil {
		*allocation = value
	} else {
		*allocation = nil
	}
}
