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
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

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
	return action
}

func (d *DashboardState) prepareWizardTarget(wizard WizardDraft) DashboardAction {
	previous := wizard.PreviousAllocation(d)
	targetIndex := wizard.Target(d)
	prepared, sizingError, action := d.prepareTarget(targetIndex, previous, wizard.BundleContainerSize(d))
	allocation, failure := wizard.SizingMut()
	*allocation = prepared
	*failure = sizingError
	targetID := nthKey(d.config.Get().Targets, targetIndex)
	editor := wizard.ResourceEditorMut()
	editor.reset(wizard.ResourceAllocation())
	editor.targetID = &targetID
	// A prepared size is validated exactly as typed fields are, so a
	// default that breaks a hard host limit (or the new-session minimum)
	// blocks advance here instead of launching into a daemon refusal.
	// Every preparation path runs this: first arrival at the target step,
	// target reselection, and bundle-change re-preparation.
	if core.IsContainerTarget(d.config.Get().Targets[targetID]) {
		d.validateWizardResources(wizard)
	}
	return action
}

// prepareTarget is the sizing for the target at targetIndex. A container
// previous allocation — the size a session being resumed or moved already
// ran with — is explicit for that session and wins outright, clamped to
// the host. Otherwise the resolver picks among bundleSize (the selected
// bundle's configured size), the target's configured size, the remembered
// host size, and the baseline. Rust writes the allocation and sizing error
// through `&mut Option` parameters; Go returns them (nil for None) with
// the action.
func (d *DashboardState) prepareTarget(targetIndex int, previous core.SessionResourceAllocation, bundleSize *core.HostContainerSize) (allocation core.SessionResourceAllocation, sizingError *string, action DashboardAction) {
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
			Bundle:     bundleSize,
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

// wizardDefaultSizeSource is the tier wizard's current default size comes
// from: bundle config, target config, the remembered host size, or the
// baseline. It asks the resolver without limits — clamping never changes
// the tier — so precedence keeps one owner.
func (d *DashboardState) wizardDefaultSizeSource(wizard WizardDraft) core.ContainerSizeSource {
	target, ok := d.config.Get().Targets[wizard.TargetID(d)]
	if !ok {
		return core.ContainerSizeSourceBaseline
	}
	var templateDefault *core.HostContainerSize
	if container := target.Container(); container != nil {
		templateDefault = container.DefaultHostContainerSize()
	}
	return core.ResolveDefaultContainerSize(core.ContainerSizeDefaults{
		Bundle:     wizard.BundleContainerSize(d),
		Target:     templateDefault,
		Remembered: d.rememberedContainerSize(target),
	}).Source
}

// rememberSizeTakesEffect reports whether saving wizard's size as the
// host's remembered default can ever apply. Config ranks above the
// remembered row, so with a bundle or target size configured the
// save-as-default choice would do nothing.
func (d *DashboardState) rememberSizeTakesEffect(wizard WizardDraft) bool {
	switch d.wizardDefaultSizeSource(wizard) {
	case core.ContainerSizeSourceBundle, core.ContainerSizeSourceTarget:
		return false
	case core.ContainerSizeSourceRemembered, core.ContainerSizeSourceBaseline:
		return true
	}
	return true
}

// reprepareNewWizardSizeForBundle re-prepares the new-session wizard's
// size after its bundle changed. The target step runs before the bundle
// step, so the size was prepared against the previously selected bundle;
// a size the user edited on the target step is theirs and stays. The
// re-prepared size is validated (prepareWizardTarget does) so the sizing
// error is current, but highlighting a bundle never changes step: the
// user may browse past a bundle whose size cannot launch to one that
// fits. confirmPreparedSize decides at confirm time.
func (d *DashboardState) reprepareNewWizardSizeForBundle(wizard *NewWizard) {
	if wizard.resourceEditor.edited {
		return
	}
	d.prepareWizardTarget(wizard)
}

// confirmPreparedSize is the one place that decides whether the prepared
// size may proceed past a confirm point (leaving the bundle step, a
// created bundle's jump to review, launching from review). The size was
// validated when prepared or edited; when a container target's size
// cannot launch, it returns the wizard to the size editor with that
// error instead of letting it reach the review. Targets that take no
// size always confirm.
func (d *DashboardState) confirmPreparedSize(wizard *NewWizard) bool {
	if !core.IsContainerTarget(d.config.Get().Targets[wizard.target]) {
		return true
	}
	if wizard.resourceAllocation != nil {
		return true
	}
	wizard.SetStep(WizardStepTarget)
	wizard.form.Focus(WizardControlResourceCpu)
	return false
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
