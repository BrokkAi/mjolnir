// Port of mj-tui/src/wizards.rs.

// New-session and resume wizards, including their mount and review steps.
//
// The submodules (wizards/picker.rs, projects.rs, render.rs, resources.rs,
// subagents.rs, dashboard/**, draft.rs) are the wizards_*.go files of this
// package.

package tui

import (
	"cmp"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	uv "github.com/charmbracelet/ultraviolet"

	"github.com/BrokkAi/mjolnir/go/internal/chat"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// wizardModal keeps the frame and action row in place while moving between
// wizard steps.
func wizardModal(frame *chat.Frame, surfaces *chat.FrameSurfaces, area uv.Rectangle) uv.Rectangle {
	return chat.CenteredModalFixed(frame, surfaces, 84, 24, area)
}

// WizardStep is one step of the new-session and resume wizards.
type WizardStep int

const (
	WizardStepProfile WizardStep = iota
	WizardStepTarget
	WizardStepBundle
	WizardStepProjectDirectory
	WizardStepReview
	// WizardStepLaunching is where automatic submission waits for
	// supervised prerequisite checks.
	WizardStepLaunching
	WizardStepMounts
	WizardStepNewBundle
)

// WizardControl is a stable control identity shared by the new-session and
// resume wizards. Every control is a constant except RecentProject(index),
// which [WizardControlRecentProject] builds and
// [WizardControl.RecentProjectIndex] reads back.
type WizardControl int

const (
	WizardControlProfileList WizardControl = iota
	WizardControlBundleList
	WizardControlTargetList
	WizardControlResourceCpu
	WizardControlResourceMemory
	WizardControlRememberContainerSize
	WizardControlProjectDirectory
	WizardControlNewBundleRepositories
	WizardControlNewBundleSource
	WizardControlNewBundleRemove
	WizardControlRemoveBundle
	WizardControlProjectRecent
	WizardControlProjectGithub
	WizardControlProjectUrl
	WizardControlProjectNew
	// WizardControlNewRepository is the directory step's choice to create the
	// repository; the next three are the new repository's own controls.
	WizardControlNewRepository
	WizardControlNewRepositoryName
	WizardControlNewRepositoryPublic
	WizardControlNewRepositoryUseExisting
	WizardControlProjectQuery
	WizardControlProjectSearch
	WizardControlProjectResults
	WizardControlProjectRetry
	WizardControlProjectMultiple
	WizardControlProjectMakePrimary
	WizardControlMountSource
	WizardControlMountDestination
	WizardControlMountAccess
	WizardControlMountHistory
	WizardControlReviewAttachments
	WizardControlWorkers
	WizardControlOrchestrators
	WizardControlOracle
	WizardControlCreateManagedWorktree
	WizardControlDiscardQueue
	// The Move review's two questions about what the Move loses.
	WizardControlDiscardUntracked
	WizardControlAbortOperations
	WizardControlCancel
	WizardControlBack
	WizardControlNext
	WizardControlAdd
	WizardControlSubmit
	// WizardControlAddMachine is the target step's Add machine…, which
	// leaves for Settings and comes back (addMachineFromWizard).
	WizardControlAddMachine

	// wizardControlRecentProjectBase is RecentProject(0); RecentProject(n)
	// is the base plus n.
	wizardControlRecentProjectBase WizardControl = 1 << 16
)

// WizardControlRecentProject is WizardControl::RecentProject(index).
func WizardControlRecentProject(index int) WizardControl {
	return wizardControlRecentProjectBase + WizardControl(index)
}

// RecentProjectIndex reads back RecentProject(index).
func (c WizardControl) RecentProjectIndex() (int, bool) {
	if c < wizardControlRecentProjectBase {
		return 0, false
	}
	return int(c - wizardControlRecentProjectBase), true
}

// ProjectDirectoryCheck is what is known about one configured project
// directory.
type ProjectDirectoryCheck struct {
	state      ProjectDirectoryState
	recordedAt time.Time
}

// ProjectDirectoryState is the answer a project directory check gave.
type ProjectDirectoryState int

const (
	// ProjectDirectoryStateChecking is in flight, and never re-requested.
	ProjectDirectoryStateChecking ProjectDirectoryState = iota
	ProjectDirectoryStatePresent
	ProjectDirectoryStateMissing
	// ProjectDirectoryStateUnknown means the check could not tell, so the
	// picker says nothing about it.
	ProjectDirectoryStateUnknown
)

// projectDirectoryCheckTTL: a directory that was missing may come back, and
// one that was there may go, so answers are re-checked on a later visit to
// the project step.
const projectDirectoryCheckTTL = 60 * time.Second

// WorktreeDirectoryCheck is the background check of a bare project
// directory (Rust's `(String, String, ManagedWorktreeOptions, bool)`): the
// target and directory it ran against, the checkout options, and any
// notice explaining why review will be off.
type WorktreeDirectoryCheck struct {
	TargetID     string
	Directory    string
	Options      core.ManagedWorktreeOptions
	ReviewNotice *string
}

// projectRequest is the project creation or removal a new-session draft waits
// for; the zero value is none. Both rewrite the config, so the form is frozen
// until the answer, which names the request by id.
type projectRequest struct {
	id      uint64
	removal bool
}

func (w *NewWizard) creatingProject() bool {
	return w.projectRequest.id != 0 && !w.projectRequest.removal
}

func (w *NewWizard) removingProject() bool {
	return w.projectRequest.id != 0 && w.projectRequest.removal
}

// NewWizard is the new-session wizard's draft.
type NewWizard struct {
	// carried holds the settings of the session this wizard copies, when it
	// opened in place of "New session with these settings". It has no step;
	// the account draw and the launch read it.
	carried   CarriedLaunchSettings
	subagents *SubagentDraft
	// worktreeOptions is the background check of the bare project
	// directory, for the target and directory it ran against.
	worktreeOptions       *WorktreeDirectoryCheck
	createManagedWorktree bool
	// workspaceID keeps creation in this workspace even if the visible tab
	// changes.
	workspaceID string
	step        WizardStep

	profilePicker
	// bundle is the chosen project, by id; empty while none is configured.
	bundle string
	// goDirectory is the folder to resolve at registration. While set, bundle is only a preview.
	goDirectory string
	// target is the chosen target template, by id.
	target string
	// targetStepSkipped says the draft passed the target step without
	// showing it, because that step offered one target and nothing else to
	// decide. Back and the step numbers in the title then leave that step
	// out.
	targetStepSkipped  bool
	profileStepSkipped bool
	mounts             MountWizard

	projectPicker         *ProjectPicker
	newBundleSelected     int
	newBundleRepositories []string
	newBundleSource       chat.PathInput
	newRepository         newRepositoryDraft
	projectRequest        projectRequest
	// bundleRemovalOutcome is the last removal refusal or failure, shown
	// inside the project picker.
	bundleRemovalOutcome  *string
	projectDirectory      chat.PathInput
	projectDirectoryError *string
	projectHistory        []string
	projectHistoryIndex   int
	// resourceAllocation is nil for fixed or default resources.
	resourceAllocation    core.SessionResourceAllocation
	rememberContainerSize bool
	sizingError           *string
	resourceEditor        ResourceEditor
	// remoteRepositories are the network clone destinations returned by the
	// asynchronous creation preflight. A nonempty value is concrete evidence
	// the review is ready; nil means no answer yet.
	remoteRepositories *[]RemoteRepositoryPreview
	// remotePreflightInFlight covers the whole prerequisite check:
	// attached-directory validation, then network source resolution.
	remotePreflightInFlight bool
	// remotePreflightError is the sentence the review and the launch screen
	// show, as written, for a check that did not pass (PrerequisiteFailure).
	remotePreflightError *string
	// pathCheck is the PathInputContext of the path check this draft waits for,
	// empty for none. Only that check's answer counts.
	pathCheck string
	form      chat.Dialog[WizardControl]
}

// profilePicker owns the provider and account choice shared by Create and Move.
type profilePicker struct {
	// profile is the chosen profile row, by identity. Row positions come
	// from the picker's current contents, so a configuration reload cannot
	// shift the choice onto another profile.
	profile           ProfileChoice
	moveSessionID     string
	expandedProviders map[core.QuotaProvider]struct{}
	// focusedProvider is nil when no provider header has focus.
	focusedProvider core.QuotaProvider
	// profileSelectionRequest: only this background selection may advance
	// the profile page, and only while it still describes the draft and the
	// configuration it was made on.
	profileSelectionRequest *ProviderSelection
	// resolvedProfile: provider placement still validates and accounts for
	// this named choice at Create.
	resolvedProfile *newWizardResolvedProfile
}

// ProfileChoice is what the profile page has chosen, apart from a provider
// group: the configured primary list (AutoPrimary) or a profile id, with
// any provider expectation and invalidation retained for Move.
type ProfileChoice struct {
	// AutoPrimary: the configured primary list picks the profile.
	AutoPrimary bool
	// ID is the chosen profile when AutoPrimary is false.
	ID string
	// ExpectedProvider pins the provider selected for an automatic Move.
	ExpectedProvider core.QuotaProvider
	// Target, Settings and ConfigRevision are the target an automatic Move's
	// account was drawn for, the attached directories and size the draw
	// named, and the configuration it was drawn under. The account holds
	// only for that target; on the profile and target steps also only for
	// those settings and that configuration, since the client cannot tell
	// which of its facts the daemon's draw read.
	Target         string
	Settings       moveDrawSettings
	ConfigRevision uint64
	// Invalid requires a fresh choice after the account or provider is lost.
	Invalid bool
}

// profileChoiceAutoPrimary is Rust's ProfileChoice::AutoPrimary.
func profileChoiceAutoPrimary() ProfileChoice { return ProfileChoice{AutoPrimary: true} }

// profileChoiceProfile is Rust's ProfileChoice::Profile(id).
func profileChoiceProfile(id string) ProfileChoice { return ProfileChoice{ID: id} }

// ProviderSelection is a provider selection in flight: the daemon's answer
// is accepted only for the configuration generation it was asked under, and
// only while the draft still asks the same question.
type ProviderSelection struct {
	Generation uint64
	Request    client.ProviderProfileSelectionRequest
	// ConfigRevision is the configuration a Move's draw was asked under;
	// zero for New session.
	ConfigRevision uint64
}

// profileSelectionNotice is the "Selecting profile" notice of the provider
// selection asked for under generation.
type profileSelectionNotice struct {
	generation uint64
	notice     chat.NoticeID
}

// providerSelectionRequestsEqual is Rust's derived PartialEq of
// ProviderProfileSelectionRequest: the provider and optional ids.
func providerSelectionRequestsEqual(a, b *client.ProviderProfileSelectionRequest) bool {
	return a.BundleID == b.BundleID && drawSettingsOf(a).equal(drawSettingsOf(b)) && a.Provider == b.Provider &&
		a.NoGithubCredentials == b.NoGithubCredentials &&
		wizardOptionalStringsEqual(a.ProfileID, b.ProfileID) &&
		wizardOptionalStringsEqual(a.TargetTemplateID, b.TargetTemplateID) &&
		wizardOptionalStringsEqual(a.MoveSessionID, b.MoveSessionID)
}

// moveDrawSettings are the container settings a draw names: whether the
// workspace has attached directories and, for a Move, the directories and size
// it will carry. A change to any of them is a different question for the daemon.
type moveDrawSettings struct {
	hasMounts bool
	mounts    *[]core.AdditionalMount
	size      core.SessionResourceAllocation
	clearSize bool
}

func drawSettingsOf(request *client.ProviderProfileSelectionRequest) moveDrawSettings {
	return moveDrawSettings{request.HasAdditionalMounts, request.AdditionalMounts, request.ResourceAllocation, request.ClearResourceAllocation}
}

func (a moveDrawSettings) equal(b moveDrawSettings) bool {
	if a.hasMounts != b.hasMounts || a.clearSize != b.clearSize || !reflect.DeepEqual(a.size, b.size) || (a.mounts == nil) != (b.mounts == nil) {
		return false
	}
	return a.mounts == nil || slices.Equal(*a.mounts, *b.mounts)
}

// ProfilePickerItem is one row of the new-session profile picker:
// [ProfilePickerItemAuto], [ProfilePickerItemProvider], or
// [ProfilePickerItemProfile].
//
//sumtype:decl
type ProfilePickerItem interface {
	isProfilePickerItem()
}

type ProfilePickerItemAuto struct{}

type ProfilePickerItemProvider struct {
	Provider    core.QuotaProvider
	Candidates  []string
	Unavailable bool
}

type ProfilePickerItemProfile struct {
	ID          string
	Unavailable bool
}

func (ProfilePickerItemAuto) isProfilePickerItem()     {}
func (ProfilePickerItemProvider) isProfilePickerItem() {}
func (ProfilePickerItemProfile) isProfilePickerItem()  {}

func newWizardProfileItems(dashboard *DashboardState, expanded map[core.QuotaProvider]struct{}, moveSessionID string) []ProfilePickerItem {
	hasAuto := dashboard.newWizardHasAutoPrimary() && moveSessionID == ""
	var items []ProfilePickerItem
	if hasAuto {
		items = append(items, ProfilePickerItemAuto{})
	}
	var providers []core.QuotaProvider
	groups := map[core.QuotaProvider][]string{}
	eligible := map[string]struct{}{}
	if moveSessionID != "" {
		for _, profile := range dashboard.moveProfiles(moveSessionID) {
			eligible[profile.ID] = struct{}{}
		}
	}
	for id, profile := range dashboard.offeredProfiles() {
		if moveSessionID != "" {
			if _, ok := eligible[id]; !ok {
				continue
			}
		}
		provider := profileProvider(id, &profile, &dashboard.quotaProviders)
		if moveSessionID != "" && newWizardIsResolvingProvider(provider) {
			items = append(items, ProfilePickerItemProfile{ID: id})
			continue
		}
		if _, seen := groups[provider]; !seen {
			providers = append(providers, provider)
		}
		groups[provider] = append(groups[provider], id)
	}
	// Rust walks the groups as a BTreeMap, in provider order.
	slices.SortFunc(providers, compareQuotaProviders)
	for _, provider := range providers {
		items = append(items, ProfilePickerItemProvider{Provider: provider, Candidates: groups[provider]})
		if _, open := expanded[provider]; open {
			for _, id := range groups[provider] {
				items = append(items, ProfilePickerItemProfile{ID: id})
			}
		}
	}
	return items
}

// items retains a missing Move choice so the picker never highlights a different destination.
func (w *profilePicker) items(d *DashboardState, expanded map[core.QuotaProvider]struct{}) []ProfilePickerItem {
	items := newWizardProfileItems(d, expanded, w.moveSessionID)
	if w.moveSessionID == "" {
		return items
	}
	if w.focusedProvider != nil && (w.profile.Invalid || !slices.ContainsFunc(items, func(item ProfilePickerItem) bool {
		provider, ok := item.(ProfilePickerItemProvider)
		return ok && provider.Provider == w.focusedProvider
	})) {
		items = append(items, ProfilePickerItemProvider{Provider: w.focusedProvider, Unavailable: true})
	} else if w.focusedProvider == nil && w.profile.ID != "" && !w.moveAccountEligible(d) {
		items = append(items, ProfilePickerItemProfile{ID: w.profile.ID, Unavailable: true})
	}
	return items
}

func (w *profilePicker) accountOffered(d *DashboardState, id string) bool {
	if w.moveSessionID == "" {
		return d.profileOffered(id)
	}
	if !d.profileOffered(id) {
		return false
	}
	restrictions, ok := d.moveProfileRestrictions(w.moveSessionID)
	return ok && restrictions.Allows(d.config.Get().Profiles[id].Kind)
}

func (w *profilePicker) providerCandidates(d *DashboardState, provider core.QuotaProvider) []string {
	var candidates []string
	if w.moveSessionID != "" {
		for _, candidate := range d.moveProfiles(w.moveSessionID) {
			profile := d.config.Get().Profiles[candidate.ID]
			if profileProvider(candidate.ID, &profile, &d.quotaProviders) == provider {
				candidates = append(candidates, candidate.ID)
			}
		}
	} else {
		for id, profile := range d.offeredProfiles() {
			if profileProvider(id, &profile, &d.quotaProviders) == provider {
				candidates = append(candidates, id)
			}
		}
	}
	return candidates
}

func (w *profilePicker) providerOffered(d *DashboardState, provider core.QuotaProvider) bool {
	return len(w.providerCandidates(d, provider)) > 0
}

func (w *profilePicker) toggleProvider(provider core.QuotaProvider) {
	if _, expanded := w.expandedProviders[provider]; expanded {
		delete(w.expandedProviders, provider)
		return
	}
	if w.expandedProviders == nil {
		w.expandedProviders = make(map[core.QuotaProvider]struct{})
	}
	w.expandedProviders[provider] = struct{}{}
}

// newWizardProviderForProfile is NewWizard::provider_for_profile: the
// provider group an offered profile belongs to now, nil when it is not
// offered.
func newWizardProviderForProfile(dashboard *DashboardState, profileID string) core.QuotaProvider {
	for id, profile := range dashboard.offeredProfiles() {
		if id == profileID {
			return profileProvider(id, &profile, &dashboard.quotaProviders)
		}
	}
	return nil
}

// setProfileChoice chooses a profile row; whatever hung from the previous
// choice goes.
func (w *profilePicker) setProfileChoice(choice ProfileChoice) {
	w.profile = choice
	w.focusedProvider = nil
	w.profileSelectionRequest = nil
	w.resolvedProfile = nil
}

// moveAccountEligible is the one check for a Move's concrete account.
// A provider still being discovered cannot validate an automatic choice.
func (w *profilePicker) moveAccountEligible(d *DashboardState) bool {
	choice := w.profile
	if choice.ID == "" || choice.Invalid || !w.accountOffered(d, choice.ID) {
		return false
	}
	if choice.ExpectedProvider == nil {
		return true
	}
	if d.quotaProviders.refreshRequested || d.quotaProviders.tasks[choice.ID] != nil {
		return false
	}
	provider := newWizardProviderForProfile(d, choice.ID)
	return provider != nil && !newWizardIsResolvingProvider(provider) && provider == choice.ExpectedProvider
}

// observeMoveAccount preserves invalidation until the user makes a fresh
// choice. An unresolved provider blocks progress without deciding its identity.
func (w *profilePicker) observeMoveAccount(d *DashboardState) {
	if w.moveSessionID == "" || w.profile.Invalid {
		return
	}
	if provider := w.focusedProvider; provider != nil {
		if w.providerOffered(d, provider) {
			return
		}
		// Only accounts that could still be resolving this provider make its
		// disappearance uncertain. A removed account cannot preserve the choice.
		for _, candidate := range d.moveProfiles(w.moveSessionID) {
			profile := d.config.Get().Profiles[candidate.ID]
			current := profileProvider(candidate.ID, &profile, &d.quotaProviders)
			if newWizardIsResolvingProvider(current) || d.quotaProviders.tasks[candidate.ID] != nil {
				previous, known := d.quotaProviders.resolved[candidate.ID]
				if !known || previous.Provider == provider {
					return
				}
			}
		}
		w.profile.Invalid = true
		return
	}
	if w.profile.ID == "" {
		return
	}
	if !w.accountOffered(d, w.profile.ID) {
		w.profile.Invalid = true
		return
	}
	if w.profile.ExpectedProvider == nil {
		return
	}
	if d.quotaProviders.refreshRequested || d.quotaProviders.tasks[w.profile.ID] != nil {
		return
	}
	provider := newWizardProviderForProfile(d, w.profile.ID)
	if provider == nil || (!newWizardIsResolvingProvider(provider) && provider != w.profile.ExpectedProvider) {
		w.profile.Invalid = true
	}
}

// providerOfChoice is the provider group of the chosen profile, if it names
// one.
func (w *profilePicker) providerOfChoice(dashboard *DashboardState) core.QuotaProvider {
	if w.profile.AutoPrimary {
		return nil
	}
	provider := newWizardProviderForProfile(dashboard, w.profile.ID)
	if w.moveSessionID != "" && !w.moveAccountEligible(dashboard) {
		return nil
	}
	if w.moveSessionID != "" && newWizardIsResolvingProvider(provider) {
		return nil
	}
	return provider
}

// providerSelectionRequest is the question the daemon must answer before
// this page can advance, or nil when the page needs no provider resolution.
// The one place that decides it: a reply is valid only while it equals the
// current answer.
func (w *NewWizard) providerSelectionRequest(dashboard *DashboardState) *client.ProviderProfileSelectionRequest {
	switch w.step {
	case WizardStepProfile:
		if provider := w.selectedProvider(dashboard); provider != nil {
			return &client.ProviderProfileSelectionRequest{Provider: provider, NoGithubCredentials: w.carried.NoGithubCredentials}
		}
	case WizardStepTarget, WizardStepReview:
		if resolved := w.resolvedProfile; resolved != nil {
			id, target := resolved.id, w.target
			request := &client.ProviderProfileSelectionRequest{
				Provider: resolved.provider, ProfileID: &id, TargetTemplateID: &target,
				NoGithubCredentials: w.carried.NoGithubCredentials,
			}
			// Before Bundle, the draft holds only a suggested project. It must
			// not prevent reaching the page where a different one can be chosen.
			if w.step == WizardStepTarget {
				return request
			}
			if t, ok := dashboard.config.Get().Targets[target]; ok && !core.IsBareProjectTarget(t) {
				// A Go directory stays unbound even after preflight resolves its size.
				if w.goDirectory == "" {
					request.BundleID = w.bundle
				}
				mounts, _ := dashboard.launchMounts(w)
				request.HasAdditionalMounts = len(mounts) > 0
			}
			if resolved.confirmed.answers(request, dashboard.config.Revision()) {
				return nil
			}
			return request
		}
	default:
	}
	return nil
}

// effectiveFocusedProvider is the focused provider header if it still
// exists among offered profiles. Asynchronous provider discovery can
// replace a `(resolving)` group with the resolved provider; clearing a stale
// focus keeps the picker in sync.
func (w *profilePicker) effectiveFocusedProvider(dashboard *DashboardState) core.QuotaProvider {
	focused := w.focusedProvider
	if w.moveSessionID != "" {
		return focused
	}
	if focused == nil {
		return nil
	}
	for id, profile := range dashboard.offeredProfiles() {
		if profileProvider(id, &profile, &dashboard.quotaProviders) == focused {
			return focused
		}
	}
	return nil
}

// newWizardIsResolvingProvider is NewWizard::is_resolving_provider.
func newWizardIsResolvingProvider(provider core.QuotaProvider) bool {
	other, ok := provider.(core.QuotaProviderOther)
	return ok && other.Placeholder == core.QuotaProviderResolving
}

func (w *NewWizard) selectedProvider(dashboard *DashboardState) core.QuotaProvider {
	// On later steps, retain the explicit provider choice even if its last
	// profile disappears so creation reports the unavailability rather than
	// silently falling back to another profile.
	focused := w.focusedProvider
	if w.step == WizardStepProfile {
		focused = w.effectiveFocusedProvider(dashboard)
	}
	if focused == nil || newWizardIsResolvingProvider(focused) {
		return nil
	}
	return focused
}

func (w *NewWizard) selectedProfileID(dashboard *DashboardState) (string, bool) {
	if w.selectedProvider(dashboard) != nil {
		return "", true
	}
	if resolved := w.resolvedProfile; resolved != nil {
		return resolved.id, true
	}
	if w.profile.AutoPrimary {
		return "", true
	}
	return w.profile.ID, true
}

func (w *NewWizard) selectedProfileLabel(dashboard *DashboardState) string {
	if provider := w.selectedProvider(dashboard); provider != nil {
		return l10n.F("Auto (%s)", provider.DisplayName())
	}
	if resolved := w.resolvedProfile; resolved != nil {
		return resolved.id
	}
	if w.profile.AutoPrimary {
		return l10n.T("Auto (Primary)")
	}
	return w.profile.ID
}

// providerDraw is one provider question and the configuration revision it was asked under.
type providerDraw struct {
	request  client.ProviderProfileSelectionRequest
	revision uint64
}

func (draw providerDraw) answers(request *client.ProviderProfileSelectionRequest, revision uint64) bool {
	return request != nil && draw.revision == revision && providerSelectionRequestsEqual(&draw.request, request)
}

type providerRefusal struct {
	providerDraw
	message string
}

type newWizardResolvedProfile struct {
	confirmed providerDraw
	refused   *providerRefusal
	id        string
	provider  core.QuotaProvider
}

// effectiveExpandedProviders moves explicitly expanded resolving groups to
// their resolved providers. A collapsed group stays collapsed during
// discovery.
func (w *profilePicker) effectiveExpandedProviders(dashboard *DashboardState) map[core.QuotaProvider]struct{} {
	expanded := maps.Clone(w.expandedProviders)
	if expanded == nil {
		expanded = map[core.QuotaProvider]struct{}{}
	}
	if w.moveSessionID != "" {
		if w.focusedProvider == nil {
			if provider := w.providerOfChoice(dashboard); provider != nil {
				expanded[provider] = struct{}{}
			}
		}
		return expanded
	}
	for id, profile := range dashboard.offeredProfiles() {
		resolving := core.QuotaProviderOther{Value: profile.Kind.DisplayName(), Placeholder: core.QuotaProviderResolving}
		if _, found := w.expandedProviders[resolving]; found {
			delete(expanded, resolving)
			expanded[profileProvider(id, &profile, &dashboard.quotaProviders)] = struct{}{}
		}
	}
	return expanded
}

// equal is Rust's PartialEq for NewWizard: every field but the form.
func (w *NewWizard) equal(other *NewWizard) bool {
	return wizardSubagentDraftsEqual(w.subagents, other.subagents) &&
		wizardOptionalEqual(w.worktreeOptions, other.worktreeOptions) &&
		w.createManagedWorktree == other.createManagedWorktree &&
		w.workspaceID == other.workspaceID &&
		w.step == other.step &&
		w.profile == other.profile &&
		maps.Equal(w.expandedProviders, other.expandedProviders) &&
		w.focusedProvider == other.focusedProvider &&
		wizardProviderSelectionsEqual(w.profileSelectionRequest, other.profileSelectionRequest) &&
		wizardResolvedProfilesEqual(w.resolvedProfile, other.resolvedProfile) &&
		w.bundle == other.bundle && w.goDirectory == other.goDirectory &&
		w.target == other.target &&
		w.profileStepSkipped == other.profileStepSkipped &&
		w.targetStepSkipped == other.targetStepSkipped &&
		w.mounts.equal(&other.mounts) &&
		w.projectPicker.equal(other.projectPicker) &&
		w.newBundleSelected == other.newBundleSelected &&
		slices.Equal(w.newBundleRepositories, other.newBundleRepositories) &&
		w.newBundleSource.Equal(&other.newBundleSource) &&
		w.newRepository.equal(&other.newRepository) &&
		w.projectRequest == other.projectRequest &&
		wizardOptionalStringsEqual(w.bundleRemovalOutcome, other.bundleRemovalOutcome) &&
		w.projectDirectory.Equal(&other.projectDirectory) &&
		wizardOptionalStringsEqual(w.projectDirectoryError, other.projectDirectoryError) &&
		slices.Equal(w.projectHistory, other.projectHistory) &&
		w.projectHistoryIndex == other.projectHistoryIndex &&
		w.resourceAllocation == other.resourceAllocation &&
		w.rememberContainerSize == other.rememberContainerSize &&
		wizardOptionalStringsEqual(w.sizingError, other.sizingError) &&
		w.resourceEditor.Equal(&other.resourceEditor) &&
		wizardRemoteRepositoriesEqual(w.remoteRepositories, other.remoteRepositories) &&
		w.pathCheck == other.pathCheck &&
		w.remotePreflightInFlight == other.remotePreflightInFlight &&
		wizardOptionalStringsEqual(w.remotePreflightError, other.remotePreflightError)
}

// wizardProviderSelectionsEqual compares two `Option<ProviderSelection>`.
func wizardProviderSelectionsEqual(left, right *ProviderSelection) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return left.Generation == right.Generation && providerSelectionRequestsEqual(&left.Request, &right.Request) &&
		left.ConfigRevision == right.ConfigRevision
}

// wizardResolvedProfilesEqual compares two resolved provider profiles by
// value: the request each answered holds optional strings, which == would
// compare by address.
func wizardResolvedProfilesEqual(left, right *newWizardResolvedProfile) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	if left.id != right.id || left.provider != right.provider || !left.confirmed.answers(&right.confirmed.request, right.confirmed.revision) {
		return false
	}
	return providerRefusalsEqual(left.refused, right.refused)
}

func providerRefusalsEqual(a, b *providerRefusal) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.message == b.message && a.answers(&b.request, b.revision)
}

// wizardOptionalEqual compares two Rust `Option<T>` values of a comparable T.
func wizardOptionalEqual[T comparable](left, right *T) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return *left == *right
}

// wizardRemoteRepositoriesEqual compares two `Option<Vec<RemoteRepositoryPreview>>`
// values.
func wizardRemoteRepositoriesEqual(left, right *[]RemoteRepositoryPreview) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return slices.EqualFunc(*left, *right, func(a, b RemoteRepositoryPreview) bool {
		return a.RepositoryID == b.RepositoryID && a.FetchURL == b.FetchURL &&
			a.DefaultBranch == b.DefaultBranch && slices.Equal(a.PushURLs, b.PushURLs)
	})
}

// wizardSubagentDraftsEqual is SubagentDraft's derived PartialEq.
func wizardSubagentDraftsEqual(left, right *SubagentDraft) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return reflect.DeepEqual(left, right)
}

// MountWizard is the attachment editor shared by both wizards.
type MountWizard struct {
	source      chat.PathInput
	destination chat.PathInput

	access        core.MountAccess
	accessCombo   chat.ComboBoxState[WizardControl]
	mounts        []core.AdditionalMount
	selectedMount int
	// historySelected is the recent source the list's cursor is on; empty,
	// or a source no longer listed, puts it on the first row. The list is
	// the dashboard's current history for the target's host
	// (DashboardState.mountHistoryFor), never a copy, so a history read that
	// answers while the wizard is open shows at once and the cursor stays on
	// the source it was on.
	historySelected string
	// forcedSources are the sources the target's host reported as unable to
	// hold Podman's overlay, keyed by the typed source and holding the
	// `filesystem (reason)` label.
	forcedSources map[string]string
	error         *string
	editingMount  *int
}

func newMountWizard() MountWizard {
	return MountWizard{
		source:        chat.NewPathInput(),
		destination:   chat.NewPathInput(),
		access:        core.MountAccessRo,
		forcedSources: make(map[string]string),
	}
}

// mountWizardWithMounts is MountWizard::with_mounts.
func mountWizardWithMounts(mounts []core.AdditionalMount) MountWizard {
	wizard := newMountWizard()
	wizard.mounts = mounts
	return wizard
}

// overlayUnavailable is why the source under edit cannot use the
// copy-on-write overlay, if it cannot.
func (m *MountWizard) overlayUnavailable() (string, bool) {
	reason, ok := m.forcedSources[strings.TrimSpace(m.source.Value())]
	return reason, ok
}

// accessChoices are the access modes the entry under edit may use.
func (m *MountWizard) accessChoices() []core.MountAccess {
	_, forced := m.overlayUnavailable()
	return accessChoices(forced)
}

// forbidOverlay settles the access mode after the host reported the overlay
// unusable.
func (m *MountWizard) forbidOverlay() {
	m.access = m.access.WithoutOverlay()
}

// availableHistory is history without the sources already attached, except
// the one under edit.
func (m *MountWizard) availableHistory(history []string) []string {
	var available []string
	for _, source := range history {
		taken := false
		for index, mount := range m.mounts {
			if (m.editingMount == nil || *m.editingMount != index) && mount.Source == source {
				taken = true
				break
			}
		}
		if !taken {
			available = append(available, source)
		}
	}
	return available
}

// historyIndex is the row of available the list's cursor is on.
func (m *MountWizard) historyIndex(available []string) int {
	if m.historySelected == "" {
		return 0
	}
	return max(slices.Index(available, m.historySelected), 0)
}

// refusedCandidate is why the entry under edit, with its source as the host
// resolved it, would be refused when the session is created, resumed or
// moved, or false when the shared mount check accepts it.
func (m *MountWizard) refusedCandidate() (string, bool) {
	err := core.ValidateAdditionalMounts([]core.AdditionalMount{{
		Source:      m.source.String(),
		Destination: m.destination.String(),
		Access:      m.access,
	}})
	if err == nil {
		return "", false
	}
	if refusal, ok := core.RefusalOf(err); ok {
		return refusal.MessageIn(l10n.Current()), true
	}
	return err.Error(), true
}

func (m *MountWizard) addValidatedMount() {
	mount := core.AdditionalMount{
		Source:      m.source.String(),
		Destination: m.destination.String(),
		Access:      m.access,
	}
	if m.editingMount != nil {
		index := *m.editingMount
		m.editingMount = nil
		m.mounts[index] = mount
	} else {
		m.mounts = append(m.mounts, mount)
	}
	m.source.Clear()
	m.destination.Clear()
	m.historySelected = ""
	m.access = core.MountAccessRo
	m.source.DismissCompletion()
	m.error = nil
}

// equal is Rust's derived PartialEq for MountWizard.
func (m *MountWizard) equal(other *MountWizard) bool {
	return m.source.Equal(&other.source) &&
		m.destination.Equal(&other.destination) &&
		m.access == other.access &&
		m.accessCombo == other.accessCombo &&
		slices.Equal(m.mounts, other.mounts) &&
		m.selectedMount == other.selectedMount &&
		m.historySelected == other.historySelected &&
		maps.Equal(m.forcedSources, other.forcedSources) &&
		wizardOptionalStringsEqual(m.error, other.error) &&
		wizardOptionalEqual(m.editingMount, other.editingMount)
}

func (w *NewWizard) selectedWorktreeOptions() (core.ManagedWorktreeOptions, bool) {
	options, _, ok := w.selectedDirectoryCheck()
	return options, ok
}

func (w *NewWizard) selectedReviewNotice() *string {
	_, notice, _ := w.selectedDirectoryCheck()
	return notice
}

// selectedDirectoryCheck is the directory check, only while it still
// matches the selection.
func (w *NewWizard) selectedDirectoryCheck() (core.ManagedWorktreeOptions, *string, bool) {
	targetID := w.target
	check := w.worktreeOptions
	if check == nil || check.TargetID != targetID || check.Directory != strings.TrimSpace(w.projectDirectory.Value()) {
		return core.ManagedWorktreeOptions{}, nil, false
	}
	return check.Options, check.ReviewNotice, true
}

func (w *NewWizard) prepareDialogState() {
	form := &w.form
	form.SetDismissActions([]WizardControl{WizardControlCancel, WizardControlBack})
	var escape *WizardControl
	if w.step == WizardStepMounts || w.step == WizardStepNewBundle {
		back := WizardControlBack
		escape = &back
	}
	form.SetEscapeAction(escape)
	form.SetDismissalScope(WizardControlBack, "attachment editor")
	form.TrackDraftPart("attachments", []string{fmt.Sprintf("%v", w.mounts.mounts)})
	if w.step == WizardStepMounts {
		form.TrackDraftPart("attachment editor", []string{
			w.mounts.source.String(),
			w.mounts.destination.String(),
			fmt.Sprintf("%v", w.mounts.access),
		})
	}
	if w.step == WizardStepProjectDirectory {
		form.TrackDraftPart("project", append([]string{w.projectDirectory.String()}, w.newRepository.draftValues()...))
	}
	if w.step == WizardStepNewBundle {
		form.TrackDraftPart("repositories", []string{
			w.newBundleSource.String(),
			fmt.Sprintf("%q", w.newBundleRepositories),
		})
		form.TrackDraftPart("new repository", w.newRepository.draftValues())
	}
}

func (w *ResumeWizard) prepareDialogState() {
	form := &w.form
	form.TrackDraftPart("queued work", []string{strconv.FormatBool(w.discardQueue)})
	form.SetDismissActions([]WizardControl{WizardControlCancel, WizardControlBack})
	var escape *WizardControl
	if w.step == WizardStepMounts || w.step == WizardStepNewBundle {
		back := WizardControlBack
		escape = &back
	}
	form.SetEscapeAction(escape)
	form.SetDismissalScope(WizardControlBack, "attachment editor")
	form.TrackDraftPart("attachments", []string{fmt.Sprintf("%v", w.mounts.mounts)})
	if w.step == WizardStepMounts {
		form.TrackDraftPart("attachment editor", []string{
			w.mounts.source.String(),
			w.mounts.destination.String(),
			fmt.Sprintf("%v", w.mounts.access),
		})
	}
}

// The accepted queue choice owns both the review and the submitted Move.
func (w *ResumeWizard) queueChoice() (choice core.ResumeQueueDisposition, locked bool) {
	if w.preparation != nil && w.preparation.LockedQueue != nil {
		return *w.preparation.LockedQueue, true
	}
	if w.retry != nil && w.retry.QueueAdmissionIncomplete() {
		return w.retry.Queue, true
	}
	if w.discardQueue {
		return core.ResumeQueueDispositionDiscard, false
	}
	return core.ResumeQueueDispositionStart, false
}

func (w *ResumeWizard) reviewQueue(dashboard *DashboardState) *reviewWizardQueue {
	count := 0
	if w.preparation != nil {
		count = len(w.preparation.QueuedCommands)
	} else if detail := (*dashboard.sessionDetails.Get())[w.sessionID]; detail != nil {
		count = len(detail.queuedPrompts)
	}
	if count == 0 {
		return nil
	}
	choice, locked := w.queueChoice()
	return &reviewWizardQueue{count: count, discard: choice == core.ResumeQueueDispositionDiscard, locked: locked}
}

func (w *ResumeWizard) toggleQueue(dashboard *DashboardState) {
	if queue := w.reviewQueue(dashboard); queue != nil && !queue.locked {
		w.expireMoveHandoff()
		w.discardQueue = !w.discardQueue
	}
}

// ResumeSource is what the resume wizard will start.
//
// The controls are the same either way — a profile, a target, attachments —
// but a record is resumed from its checkpoint while an archived history index
// session has no record and no checkpoint and is restored into a brand-new
// session carrying a summary of its transcript.
type ResumeSource int

const (
	ResumeSourceSession ResumeSource = iota
	ResumeSourceArchive
)

// PreparationIssue is why a Move preparation is not ready: a failure, which
// the review shows after "Move preparation failed:", a recovery hint, which it
// shows alone, or an inventory failure or blockers on the source.
//
//sumtype:decl
type PreparationIssue interface {
	// Text is the failure or the hint as it was reported.
	Text() string
	isPreparationIssue()
}

// PreparationIssueFailed is a preparation that failed with this error.
type PreparationIssueFailed string

// PreparationIssueRecoveryHint is what a person can do about a Move that
// cannot be prepared.
type PreparationIssueRecoveryHint string

type PreparationIssueInventory struct{ failure *core.SuspendPreflightFailure }

func (i PreparationIssueInventory) Text() string      { return i.failure.DisplayNotice() }
func (PreparationIssueInventory) isPreparationIssue() {}

// PreparationIssueBlocked is a source the daemon would refuse to capture.
type PreparationIssueBlocked struct{ preflight *core.SuspendPreflight }

func (i PreparationIssueBlocked) Text() string {
	titles := make([]string, 0, len(i.preflight.Blockers))
	for index := range i.preflight.Blockers {
		titles = append(titles, i.preflight.Blockers[index].DisplayTitle())
	}
	return strings.Join(titles, ", ")
}
func (PreparationIssueBlocked) isPreparationIssue() {}

func (i PreparationIssueFailed) Text() string            { return string(i) }
func (i PreparationIssueRecoveryHint) Text() string      { return string(i) }
func (PreparationIssueFailed) isPreparationIssue()       {}
func (PreparationIssueRecoveryHint) isPreparationIssue() {}

// ResumeWizard is the resume and move wizard's draft.
type ResumeWizard struct {
	subagents *SubagentDraft
	retry     *core.MoveOperation
	// sessionID is the Mjolnir session being resumed or moved, or, for an
	// archive, the history index id being restored. source says which.
	sessionID string
	source    ResumeSource
	// title is shown in the wizard's title for an archive, which has no
	// record to read a title from.
	title string
	// workspaceID keeps resuming in the workspace where the dialog was
	// opened even if the visible tab changes before submission.
	workspaceID string
	// moving: the resume form is also the move form. Move keeps the source
	// workspace fixed and submits a daemon Move request instead of a plain
	// resume.
	moving      bool
	preparation *core.MovePreparation
	preparing   bool
	// preparationRequestID is the identity of the preparation request
	// currently owned by this wizard. It is cleared whenever the draft
	// changes or the wizard leaves review.
	preparationRequestID *uint64
	// preparationError is a failed preparation, which remains visible in the
	// review modal so retry is an explicit, single action.
	preparationError PreparationIssue
	drawRefusal      *providerRefusal
	consent          moveConsent
	preflightError   *string
	step             WizardStep

	picker profilePicker
	// target is the chosen target template, by id. TargetID also applies the
	// destination a retry or a sub-agent's Move is held to.
	target string
	// targetStepSkipped says the draft passed the target step without
	// showing it, because that step offered one target and nothing else to
	// decide. Back and the step numbers in the title then leave that step
	// out.
	targetStepSkipped  bool
	profileStepSkipped bool
	// choiceReplaced says a reload removed or redefined a profile or target
	// this draft had chosen. The replacement was not the person's choice, so
	// the review is shown before the launch even when both selector steps are
	// skipped.
	choiceReplaced bool
	mounts         MountWizard

	resourceAllocation core.SessionResourceAllocation
	sizingError        *string
	resourceEditor     ResourceEditor
	discardQueue       bool
	// pathCheck is as in NewWizard.
	pathCheck string
	form      chat.Dialog[WizardControl]
}

// equal is Rust's PartialEq for ResumeWizard: every field but the form.
func (w *ResumeWizard) equal(other *ResumeWizard) bool {
	return wizardSubagentDraftsEqual(w.subagents, other.subagents) &&
		w.sessionID == other.sessionID &&
		w.source == other.source &&
		w.title == other.title &&
		w.workspaceID == other.workspaceID &&
		w.moving == other.moving &&
		reflect.DeepEqual(w.preparation, other.preparation) &&
		w.preparing == other.preparing &&
		wizardOptionalEqual(w.preparationRequestID, other.preparationRequestID) &&
		w.pathCheck == other.pathCheck &&
		wizardOptionalStringsEqual(w.preflightError, other.preflightError) &&
		providerRefusalsEqual(w.drawRefusal, other.drawRefusal) &&
		w.preparationError == other.preparationError &&
		reflect.DeepEqual(w.consent, other.consent) &&
		w.step == other.step &&
		profilePickersEqual(w.picker, other.picker) &&
		w.target == other.target &&
		w.profileStepSkipped == other.profileStepSkipped &&
		w.targetStepSkipped == other.targetStepSkipped &&
		w.choiceReplaced == other.choiceReplaced &&
		w.mounts.equal(&other.mounts) &&
		w.resourceAllocation == other.resourceAllocation &&
		wizardOptionalStringsEqual(w.sizingError, other.sizingError) &&
		w.resourceEditor.Equal(&other.resourceEditor) &&
		w.discardQueue == other.discardQueue
}

func profilePickersEqual(left, right profilePicker) bool {
	return left.profile == right.profile && left.moveSessionID == right.moveSessionID && maps.Equal(left.expandedProviders, right.expandedProviders) && left.focusedProvider == right.focusedProvider && wizardProviderSelectionsEqual(left.profileSelectionRequest, right.profileSelectionRequest) && wizardResolvedProfilesEqual(left.resolvedProfile, right.resolvedProfile)
}

func removeSelectedMount(mounts *MountWizard) {
	if len(mounts.mounts) == 0 {
		return
	}
	mounts.mounts = append(mounts.mounts[:mounts.selectedMount], mounts.mounts[mounts.selectedMount+1:]...)
	mounts.historySelected = ""
	mounts.selectedMount = min(mounts.selectedMount, max(len(mounts.mounts)-1, 0))
}

// prepareMountEditor empties the attachment editor for a new entry. The
// caller moves the wizard to [WizardStepMounts].
func prepareMountEditor(mounts *MountWizard) {
	mounts.source.Clear()
	mounts.destination.Clear()
	mounts.historySelected = ""
	mounts.access = core.MountAccessRo
	mounts.error = nil
	mounts.editingMount = nil
	mounts.source.DismissCompletion()
}

// prepareSelectedMountEditor loads the selected attachment into the editor.
// It answers false when there is nothing to edit, in which case the wizard
// must stay on its current step.
func prepareSelectedMountEditor(mounts *MountWizard) bool {
	if len(mounts.mounts) == 0 {
		return false
	}
	index := mounts.selectedMount
	mounts.historySelected = ""
	mount := mounts.mounts[index]
	mounts.source = chat.PathInputFromValue(mount.Source)
	mounts.destination = chat.PathInputFromValue(mount.Destination)
	mounts.access = mount.Access
	if _, unavailable := mounts.overlayUnavailable(); unavailable {
		mounts.forbidOverlay()
	}
	mounts.error = nil
	mounts.editingMount = &index
	mounts.source.DismissCompletion()
	return true
}

func beginMountEditor(wizard WizardDraft) {
	prepareMountEditor(wizard.MountsMut())
	wizard.SetStep(WizardStepMounts)
	openMountEditor(wizard)
}

func editSelectedMount(wizard WizardDraft) {
	if prepareSelectedMountEditor(wizard.MountsMut()) {
		wizard.SetStep(WizardStepMounts)
	}
	openMountEditor(wizard)
}

func openMountEditor(wizard WizardDraft) {
	form := wizard.FormMut()
	form.ForgetDraftPart("attachment editor")
	form.Focus(WizardControlMountSource)
}

// closeMountEditor drops the entry under edit. The caller moves the wizard off
// [WizardStepMounts].
func closeMountEditor(wizard WizardDraft) {
	mounts := wizard.MountsMut()
	mounts.source.Clear()
	mounts.destination.Clear()
	mounts.error = nil
	mounts.source.DismissCompletion()
	mounts.accessCombo.Dismiss(WizardControlMountAccess)
	wizard.FormMut().ForgetDraftPart("attachment editor")
}

// validateMountEntry is why the entry under edit cannot be attached, or
// false when it can.
func validateMountEntry(mounts *MountWizard) (string, bool) {
	if err := core.ValidateAbsoluteInput(strings.TrimSpace(mounts.source.Value())); err != nil {
		return err.Error(), true
	}
	mount := core.AdditionalMount{
		Source:      mounts.source.String(),
		Destination: mounts.destination.String(),
		Access:      mounts.access,
	}
	if err := core.ValidateMountDestination(mount.Destination); err != nil {
		if refusal, ok := core.RefusalOf(err); ok {
			return refusal.MessageIn(l10n.Current()), true
		}
		return err.Error(), true
	}
	for index, existing := range mounts.mounts {
		if (mounts.editingMount == nil || *mounts.editingMount != index) && existing.Destination == mount.Destination {
			return l10n.F("%s is already an attached directory destination.", mount.Destination), true
		}
	}
	return "", false
}

func (w *NewWizard) addNewBundleRepository() bool {
	source := strings.TrimSpace(w.newBundleSource.Value())
	if source == "" {
		return false
	}
	if !slices.Contains(w.newBundleRepositories, source) {
		w.newBundleRepositories = append(w.newBundleRepositories, source)
	}
	w.newBundleSelected = len(w.newBundleRepositories) - 1
	w.newBundleSource.Clear()
	w.form.Focus(WizardControlNewBundleSource)
	return true
}

func (w *NewWizard) removeSelectedNewBundleRepository() bool {
	if len(w.newBundleRepositories) == 0 {
		return false
	}
	index := min(w.newBundleSelected, len(w.newBundleRepositories)-1)
	w.newBundleRepositories = slices.Delete(w.newBundleRepositories, index, index+1)
	w.newBundleSelected = min(w.newBundleSelected, max(len(w.newBundleRepositories)-1, 0))
	if len(w.newBundleRepositories) == 0 {
		w.form.Focus(WizardControlNewBundleSource)
	} else {
		w.form.Focus(WizardControlNewBundleRepositories)
	}
	return true
}

func (w *NewWizard) newBundleSourcesForSubmit() []string {
	sources := append([]string(nil), w.newBundleRepositories...)
	current := strings.TrimSpace(w.newBundleSource.Value())
	if current != "" && !slices.Contains(sources, current) {
		sources = append(sources, current)
	}
	return sources
}

// bundleRow is where the chosen project is drawn in the project list, which
// moves as projects are added and launched.
func (w *NewWizard) bundleRow(dashboard *DashboardState) int {
	return max(slices.Index(bundleIDsByRecentCreation(dashboard.config.Get(), dashboard.launchRecency), w.bundle), 0)
}

// mostRecentConfiguredSession is the newest launch whose profile, project
// and target are all still configured. New-session defaults start from it.
func mostRecentConfiguredSession(config *core.Config, recency []wiretypes.LaunchRecency) *wiretypes.LaunchRecency {
	var newest *wiretypes.LaunchRecency
	var newestCreated *int64
	for index := range recency {
		launch := &recency[index]
		if _, ok := config.EnabledProfile(launch.LastProfile); !ok {
			continue
		}
		if _, ok := config.Bundles[launch.BundleID]; !ok {
			continue
		}
		if _, ok := config.Targets[launch.TargetTemplateID]; !ok {
			continue
		}
		var created *int64
		if ms, ok := createdAtMs(launch.NewestCreatedAt); ok {
			created = &ms
		}
		// Rust's max_by_key keeps the last of equal maxima; None sorts first.
		if newest == nil || wizardCompareOptionalMs(created, newestCreated) >= 0 {
			newest, newestCreated = launch, created
		}
	}
	return newest
}

// wizardCompareOptionalMs is the Ord of `Option<i64>`: None before any value.
func wizardCompareOptionalMs(left, right *int64) int {
	switch {
	case left == nil && right == nil:
		return 0
	case left == nil:
		return -1
	case right == nil:
		return 1
	}
	return cmp.Compare(*left, *right)
}

// createdAtMs is created_at as Unix milliseconds, when it parses as RFC
// 3339.
func createdAtMs(createdAt string) (int64, bool) {
	timestamp, err := time.Parse(time.RFC3339, createdAt)
	if err != nil {
		return 0, false
	}
	return timestamp.UnixMilli(), true
}

func bundleIDsByRecentCreation(config *core.Config, recency []wiretypes.LaunchRecency) []string {
	latestCreatedAt := map[string]int64{}
	for _, launch := range recency {
		if _, ok := config.Bundles[launch.BundleID]; !ok {
			continue
		}
		created, ok := createdAtMs(launch.NewestCreatedAt)
		if !ok {
			continue
		}
		if latest, seen := latestCreatedAt[launch.BundleID]; !seen || created > latest {
			latestCreatedAt[launch.BundleID] = created
		}
	}
	bundleIDs := slices.Sorted(maps.Keys(config.Bundles))
	latest := func(id string) *int64 {
		if created, ok := latestCreatedAt[id]; ok {
			return &created
		}
		return nil
	}
	slices.SortStableFunc(bundleIDs, func(left, right string) int {
		return cmp.Or(wizardCompareOptionalMs(latest(right), latest(left)), strings.Compare(left, right))
	})
	return bundleIDs
}

func targetLabel(target core.TargetTemplate) string {
	switch target.(type) {
	case core.TargetTemplateLocalBare:
		return "localhost"
	case core.TargetTemplateLocalPodman:
		return l10n.T("local Podman")
	case core.TargetTemplateLocalDocker:
		return l10n.T("local Docker")
	case core.TargetTemplateAppleContainer:
		return l10n.T("Apple container")
	case core.TargetTemplateAwsEc2:
		return "AWS EC2"
	case core.TargetTemplateSshBare:
		return l10n.T("named SSH machine")
	case core.TargetTemplateSshPodman:
		return l10n.T("Podman over SSH")
	case core.TargetTemplateSshDocker:
		return l10n.T("Docker over SSH")
	case core.TargetTemplateSshAppleContainer:
		return l10n.T("Apple container over SSH")
	case core.TargetTemplateSshNitro:
		return l10n.T("EC2 Nitro sandbox")
	}
	panic(fmt.Sprintf("unknown target template %T", target))
}

// resourceAllocationDescription is the compute a session gets, on its own,
// as the review's Compute row shows it. A nil allocation is fixed or
// default resources.
func resourceAllocationDescription(allocation core.SessionResourceAllocation) string {
	switch allocation := allocation.(type) {
	case core.SessionResourceAllocationContainer:
		return fmt.Sprintf("%d CPU / %s", allocation.Cpus, formatResourceBytes(allocation.MemoryBytes))
	case core.SessionResourceAllocationAwsEc2:
		return fmt.Sprintf("%s · %d CPU / %s", allocation.InstanceType, allocation.Vcpus, formatResourceBytes(allocation.MemoryBytes))
	}
	return l10n.T("fixed/default resources")
}

func defaultResourceDestination(target core.TargetTemplate, source string, existing []core.AdditionalMount) string {
	defaultDestination := core.DefaultMountDestination(source, existing)
	ec2, ok := target.(core.TargetTemplateAwsEc2)
	if !ok {
		return defaultDestination
	}
	basename, ok := resumePathFileName(defaultDestination)
	if !ok {
		basename = "resource"
	}
	// EC2 paths are POSIX paths on a Windows controller too.
	home := "/root"
	if ec2.SSHUser != "root" {
		home = core.Join("/home", ec2.SSHUser)
	}
	resources := core.Join(home, "mj-resources")
	taken := func(candidate string) bool {
		return slices.ContainsFunc(existing, func(resource core.AdditionalMount) bool {
			return resource.Destination == candidate
		})
	}
	base := core.Join(resources, basename)
	if !taken(base) {
		return base
	}
	for number := 2; ; number++ {
		candidate := core.Join(resources, fmt.Sprintf("%s-%d", basename, number))
		if !taken(candidate) {
			return candidate
		}
	}
}
