// Port of mj-server/src/server/config_view.rs.

package server

import (
	"slices"
	"strings"

	acpschema "github.com/BrokkAi/acp-go/schema"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// ViewerConfigOptions is the harness settings a viewer offers, from the ACP
// options and the session's facts.
func ViewerConfigOptions(configOptions []acpschema.SessionConfigOption, facts *core.AcpSessionFacts) []ViewerConfigOption {
	// Keep canonical model/effort aliases, then publish the other selectors
	// by their advertised ids. API validation must see the full catalogue.
	aliases := []string{"model", "effort"}
	var aliasedIDs []string
	for _, key := range aliases {
		if option := core.FindSessionConfigOption(configOptions, key); option != nil {
			aliasedIDs = append(aliasedIDs, string(option.ID))
		}
	}
	keys := slices.Clone(aliases)
	for i := range configOptions {
		if id := string(configOptions[i].ID); !slices.Contains(aliasedIDs, id) {
			keys = append(keys, id)
		}
	}
	viewerOptions := []ViewerConfigOption{}
	for _, key := range keys {
		option := core.FindSessionConfigOption(configOptions, key)
		if option == nil {
			continue
		}
		choices := core.SessionConfigChoices(configOptions, key)
		if len(choices) == 0 {
			continue
		}
		label := strings.TrimSpace(option.Name)
		if label == "" {
			label = key
		}
		var current *string
		var known string
		var hasKnown bool
		switch key {
		case "model":
			known, hasKnown = facts.CurrentModel()
		case "effort":
			known, hasKnown = facts.CurrentEffort()
		}
		if hasKnown {
			current = &known
		} else {
			current = core.ConfigCurrentValue(configOptions, key)
		}
		viewerChoices := make([]ViewerConfigChoice, 0, len(choices))
		for _, choice := range choices {
			viewerChoices = append(viewerChoices, ViewerConfigChoice{
				Value:       choice.Value,
				Name:        choice.Name,
				Description: choice.Description,
			})
		}
		viewerOptions = append(viewerOptions, ViewerConfigOption{
			Key:     key,
			Label:   label,
			Current: current,
			Choices: viewerChoices,
		})
	}
	return viewerOptions
}

// SessionConfigView is the viewer's settings for a relay's operational state.
func SessionConfigView(harness core.HarnessKind, state *core.RelayOperationalState) []ViewerConfigOption {
	// Selectors are ACP categories; the config map supplies legacy current values.
	facts := core.AcpSessionFactsFromOperational(harness, state.Config, state.ConfigOptions, state.Modes)
	return ViewerConfigOptions(state.ConfigOptions, &facts)
}

// FilterPolicyConfigOptions removes execution-policy selectors only at the
// user projection boundary. Worker and plan control retain the complete ACP
// catalogue. It returns the keys it removed.
func FilterPolicyConfigOptions(options *[]ViewerConfigOption, enforcement *core.ExecutionEnforcement, raw []acpschema.SessionConfigOption) []string {
	owned := []string{}
	if enforcement != nil {
		owned = enforcement.OwnedConfigKeys(raw)
	}
	*options = slices.DeleteFunc(*options, func(option ViewerConfigOption) bool {
		return slices.Contains(owned, option.Key)
	})
	return owned
}
