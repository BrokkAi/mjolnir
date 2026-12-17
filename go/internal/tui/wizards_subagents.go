// Port of mj-tui/src/wizards/subagents.rs.

package tui

import (
	"github.com/BrokkAi/mjolnir/go/internal/chat"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// SubagentDraft keeps model overrides even when the last box is cleared.
type SubagentDraft struct {
	policy                  core.SubagentPolicy
	chosenPolicy            *core.SubagentPolicy
	straightforward, subtle *core.SubagentChoice
	workersConfigured       bool
	orchestratorsConfigured bool
	oracleConfigured        bool
	harness                 *core.HarnessKind
	profileID, providerKey  *string
}

func newSubagentDraft(policy core.SubagentPolicy) SubagentDraft {
	return SubagentDraft{policy: policy, straightforward: policy.Straightforward, subtle: policy.Subtle}
}

func (d *SubagentDraft) supported() bool {
	return d.harness == nil || d.harness.SupportsDelegationTools()
}

func (d *SubagentDraft) shown(policy *core.SubagentPolicy) core.SubagentPolicy {
	if d.harness != nil {
		return policy.AsChoiceFor(*d.harness)
	}
	return *policy
}

func (d *SubagentDraft) selected() core.SubagentPolicy {
	return d.shown(&d.policy)
}

func (d *SubagentDraft) createSelection() *core.SubagentPolicy {
	selected := d.selected()
	// Leave an untouched worker policy to provider resolution at admission.
	if d.chosenPolicy == nil && selected.WorkersEnabled() {
		return nil
	}
	return &selected
}

func (d *SubagentDraft) unavailableReason() (string, bool) {
	if !d.supported() {
		return l10n.T("This profile does not support Mjolnir delegation."), true
	}
	if !d.workersConfigured {
		return l10n.T("Set up workers in Settings → Sub-agents."), true
	}
	return "", false
}

func (d *SubagentDraft) error() (string, bool) {
	if d.policy.WorkersEnabled() || (d.policy.UsesMjolnir() && !d.supported()) {
		return d.unavailableReason()
	}
	return "", false
}

type delegationCheckbox struct {
	id               WizardControl
	label            string
	checked, enabled bool
}

func (d *SubagentDraft) boxes() []delegationCheckbox {
	// A move to a less capable profile must still let the user clear any grant.
	box := func(id WizardControl, label string, checked, available bool) delegationCheckbox {
		return delegationCheckbox{id, label, checked, checked || d.supported() && available}
	}
	return []delegationCheckbox{
		box(WizardControlWorkers, l10n.T("Workers"), d.policy.WorkersEnabled(), d.workersConfigured),
		box(WizardControlOrchestrators, l10n.T("Orchestrators"), d.policy.OrchestratorsEnabled(), d.workersConfigured && d.orchestratorsConfigured),
		box(WizardControlOracle, l10n.T("Oracle"), d.policy.OracleEnabled() && d.oracleConfigured, d.oracleConfigured),
	}
}

func (d *SubagentDraft) toggle(id WizardControl) bool {
	for _, box := range d.boxes() {
		if box.id != id || !box.enabled {
			continue
		}
		workers, orchestrators, oracle := d.policy.WorkersEnabled(), d.policy.OrchestratorsEnabled(), d.policy.OracleEnabled() && d.oracleConfigured
		switch id {
		case WizardControlWorkers:
			workers = !workers
			orchestrators = workers && orchestrators
		case WizardControlOrchestrators:
			orchestrators = !orchestrators
			workers = workers || orchestrators
		case WizardControlOracle:
			oracle = !oracle
		default:
			return false
		}
		policy := core.SubagentPolicy{Mode: core.SubagentPolicyNone}
		if workers || oracle {
			policy = core.SubagentPolicy{
				Mode: core.SubagentPolicyMjolnir, NoWorkers: !workers, Orchestrators: orchestrators, NoOracle: !oracle,
				Straightforward: d.straightforward, Subtle: d.subtle,
			}
		}
		d.policy, d.chosenPolicy = policy, &policy
		return true
	}
	return false
}

func (d *SubagentDraft) apply(interaction chat.Interaction[WizardControl]) bool {
	toggle, ok := interaction.(chat.InteractionToggle[WizardControl])
	return ok && d.toggle(toggle.ID)
}

func (d *SubagentDraft) declare(form *chat.Dialog[WizardControl]) {
	for _, box := range d.boxes() {
		form.DeclareWithEnabled(box.id, chat.ControlKindCheckbox{}, box.enabled)
	}
}

// refreshCreateFromState refreshes a Create draft from the choices state
// remembers for the profile and its provider (nil when not yet known).
func (d *SubagentDraft) refreshCreateFromState(profile string, provider core.QuotaProvider, config *core.Config, state *core.StateState) {
	var key *string
	if provider != nil {
		if value, ok := provider.LaunchPreferenceKey(); ok {
			key = &value
		}
	}
	var remembered *core.SubagentPolicy
	if policy, ok := state.RememberedSubagentPolicyFor(profile, key); ok {
		remembered = &policy
	}
	d.refreshCreate(profile, key, config, remembered)
}

func (d *SubagentDraft) refreshCreate(profile string, providerKey *string, config *core.Config, remembered *core.SubagentPolicy) {
	if d.profileID == nil || *d.profileID != profile || (d.providerKey != nil && !wizardOptionalStringsEqual(d.providerKey, providerKey)) {
		id := profile
		d.profileID = &id
		d.chosenPolicy = nil
	}
	d.providerKey = providerKey
	desired := core.SubagentPolicy{Mode: core.SubagentPolicyMjolnir}
	if d.chosenPolicy != nil {
		desired = *d.chosenPolicy
	} else if remembered != nil {
		desired = *remembered
	}
	if d.chosenPolicy == nil {
		d.straightforward, d.subtle = desired.Straightforward, desired.Subtle
	}
	d.updateChoices(profile, config)
	if !d.supported() || desired.IsNative() {
		desired = core.SubagentPolicy{Mode: core.SubagentPolicyNone}
	} else if desired.UsesMjolnir() {
		desired.NoWorkers = desired.NoWorkers || !d.workersConfigured
		desired.Orchestrators = desired.WorkersEnabled() && desired.Orchestrators && d.orchestratorsConfigured
		if !desired.WorkersEnabled() && !(desired.OracleEnabled() && d.oracleConfigured) {
			desired = core.SubagentPolicy{Mode: core.SubagentPolicyNone}
		}
	}
	d.policy = desired
	// Submit a remembered choice explicitly when a missing primary pool
	// removed its orchestrator grant. Admission would restore the old one.
	if d.chosenPolicy == nil && remembered.OrchestratorsEnabled() && !desired.OrchestratorsEnabled() {
		d.chosenPolicy = &desired
	}
}

func (d *SubagentDraft) updateChoices(profile string, config *core.Config) {
	d.harness = nil
	if profile != "" {
		kind := config.Profiles[profile].Kind
		d.harness = &kind
	}
	d.workersConfigured = d.straightforward != nil || config.Subagents.IsConfigured()
	d.orchestratorsConfigured = config.OrchestratorsConfigured()
	d.oracleConfigured = config.Subagents.OracleConfigured()
}

func (d *DashboardState) takeSubagentDiscovery() DashboardAction {
	if wizard, ok := d.mode.(ModeNew); ok {
		profile, ok := wizard.selectedProfileID(d)
		if !ok {
			return nil
		}
		var provider core.QuotaProvider
		if wizard.resolvedProfile != nil {
			provider = wizard.resolvedProfile.provider
		} else {
			provider = newWizardProviderForProfile(d, profile)
		}
		wizard.subagents.refreshCreateFromState(profile, provider, d.config.Get(), d.state.Get())
		return nil
	}
	mode, ok := d.mode.(ModeResume)
	if !ok || mode.step != WizardStepReview || !mode.subagentChoiceApplies(d) {
		return nil
	}
	draft := mode.subagents
	draft.updateChoices(mode.destinationProfile(), d.config.Get())
	if session := d.SessionRecord(mode.sessionID); session != nil && session.OracleChoice != nil {
		draft.oracleConfigured = true
	}
	if d.state.Get().Subagents.ContainsKey(mode.sessionID) {
		// Only workspace owners can consult an advisor. Delegation stops at two levels.
		owns, _ := d.state.Get().OwnsEnvironment(mode.sessionID)
		draft.oracleConfigured = draft.oracleConfigured && owns
		draft.orchestratorsConfigured = false
	}
	return nil
}

// subagentSelection is the displayed effective policy for comparison with a
// prepared Move; nil when the choice does not apply.
func (w *ResumeWizard) subagentSelection(dashboard *DashboardState) *core.SubagentPolicy {
	if !w.subagentChoiceApplies(dashboard) {
		return nil
	}
	selected := w.subagents.selected()
	return &selected
}

// subagentChoiceApplies: Move shows delegation for primary sessions and
// orchestrators. A plain resume keeps the session's own policy.
func (w *ResumeWizard) subagentChoiceApplies(dashboard *DashboardState) bool {
	child, isChild := dashboard.state.Get().Subagents.Get(w.sessionID)
	return w.moving && !(isChild && !child.Orchestrator)
}

// subagentChange is the policy a Move request carries: nil keeps the
// session's own, so an untouched choice changes nothing. A stored Native that
// the destination shows as None is untouched, and keeps working there.
func (w *ResumeWizard) subagentChange(dashboard *DashboardState) *core.SubagentPolicy {
	var stored core.SubagentPolicy
	if session := dashboard.SessionRecord(w.sessionID); session != nil && session.Subagents != nil {
		stored = *session.Subagents
	}
	selected := w.subagents.selected()
	shown := w.subagents.shown(&stored)
	if !w.subagentChoiceApplies(dashboard) || selected.Equal(shown) {
		return nil
	}
	return &selected
}
