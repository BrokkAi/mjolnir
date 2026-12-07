// Port of mj-session-runtime/src/session_manager/model_policy.rs.

package sessionruntime

import (
	"maps"
	"slices"

	"github.com/BrokkAi/acp-go/schema"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// SessionModelPolicy is the model offer a session's profile allows.
type SessionModelPolicy struct {
	Profile string
	Offer   core.ModelOffer
}

func (p SessionModelPolicy) equal(other SessionModelPolicy) bool {
	return p.Profile == other.Profile &&
		slices.Equal(p.Offer.Models, other.Offer.Models) &&
		slices.Equal(p.Offer.ExcludedScopes, other.Offer.ExcludedScopes)
}

// offered filters the state's config choices by the policy. Live sessions
// exempt their current model; catalog probes exempt the default.
func (p SessionModelPolicy) offered(state *core.RelayOperationalState) []core.SessionConfigChoice {
	offer := p.Offer
	return core.ProfileConfig{
		Model:      core.EffectiveSessionConfigFromOperational(state.Config, state.ConfigOptions).Model,
		Models:     core.SessionConfigChoices(state.ConfigOptions, "model"),
		Efforts:    []core.SessionConfigChoice{},
		ObservedAt: 0,
	}.RestrictedTo(&offer).Models
}

// Filter drops the models the policy hides from the state's model option.
// The option list is replaced, not edited: other snapshots keep seeing the
// list they published.
func (p SessionModelPolicy) Filter(state *core.RelayOperationalState) {
	if p.Offer.IsUnrestricted() {
		return
	}
	offered := p.offered(state)
	found := core.FindSessionConfigOption(state.ConfigOptions, "model")
	if found == nil {
		return
	}
	id := found.ID
	index := slices.IndexFunc(state.ConfigOptions, func(option schema.SessionConfigOption) bool { return option.ID == id })
	if index < 0 {
		return
	}
	if state.ConfigOptions[index].Select == nil {
		return
	}
	keep := func(value string) bool {
		return slices.ContainsFunc(offered, func(choice core.SessionConfigChoice) bool { return choice.Value == value })
	}
	var options schema.SessionConfigSelectOptions
	switch current := state.ConfigOptions[index].Select.Options.(type) {
	case []schema.SessionConfigSelectOption:
		kept := make([]schema.SessionConfigSelectOption, 0, len(current))
		for _, option := range current {
			if keep(string(option.Value)) {
				kept = append(kept, option)
			}
		}
		options = kept
	case []schema.SessionConfigSelectGroup:
		groups := make([]schema.SessionConfigSelectGroup, 0, len(current))
		for _, group := range current {
			kept := make([]schema.SessionConfigSelectOption, 0, len(group.Options))
			for _, option := range group.Options {
				if keep(string(option.Value)) {
					kept = append(kept, option)
				}
			}
			group.Options = kept
			if len(kept) > 0 {
				groups = append(groups, group)
			}
		}
		options = groups
	default:
		return
	}
	replacement := slices.Clone(state.ConfigOptions)
	selection := *replacement[index].Select
	selection.Options = options
	replacement[index].Select = &selection
	state.ConfigOptions = replacement
}

// Refusal is the reason command is refused under the policy, if it is.
func (p SessionModelPolicy) Refusal(command core.RelayCommand, state *core.RelayOperationalState) (string, bool) {
	setConfig, ok := command.(core.RelayCommandSetConfig)
	if !ok {
		return "", false
	}
	isModel := setConfig.Key == "model"
	if !isModel && state != nil {
		if option := core.FindSessionConfigOption(state.ConfigOptions, "model"); option != nil {
			isModel = string(option.ID) == setConfig.Key
		}
	}
	if !isModel || p.Offer.Allows(setConfig.Value) {
		return "", false
	}
	if state != nil && slices.ContainsFunc(p.offered(state), func(choice core.SessionConfigChoice) bool { return choice.Value == setConfig.Value }) {
		return "", false
	}
	return p.Offer.Refusal(p.Profile, setConfig.Value), true
}

// UpdateModelPolicies publishes each session's model policy from the
// configuration, and notifies the actors only when a policy changed.
func (c SessionManagerControl) UpdateModelPolicies(config *core.Config, state *core.StateState) {
	policies := map[string]SessionModelPolicy{}
	for id, session := range state.Sessions.All() {
		policy := SessionModelPolicy{Profile: session.LastProfile}
		if profile, ok := config.Profiles[session.LastProfile]; ok {
			policy.Offer = profile.ModelOffer()
		}
		policies[id] = policy
	}
	c.ModelPolicies.SendIfModified(func(current *map[string]SessionModelPolicy) bool {
		if maps.EqualFunc(*current, policies, SessionModelPolicy.equal) {
			return false
		}
		*current = policies
		return true
	})
}
