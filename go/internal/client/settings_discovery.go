// Port of mj-client/src/settings/discovery.rs.

// Choices a draft offers only once they are discovered: the models and
// efforts its profiles advertise, from the daemon's capability catalog.

package client

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// EffortsPending is set on a task's discovered choices while its selected
// model's efforts are still being discovered.
const EffortsPending = "efforts_pending"

// FillSubagentOptionsForView fills choices using keys bound to the draft.
func FillSubagentOptionsForView(draft *any, view core.ProfileCapabilitiesView) *string {
	return settingsHere().FillSubagentOptionsForView(draft, view)
}

// FillSubagentOptionsForConfig uses a configuration already resolved by the daemon.
func (s SettingsText) FillSubagentOptionsForConfig(draft *any, capabilities *core.ProfileCapabilitiesSnapshot, config *core.Config) *string {
	return s.FillSubagentOptionsForView(draft, core.DaemonCapabilitiesView(capabilities, config))
}

func settingsDraftHarness(choice any) *core.HarnessKind {
	text, ok := settingsString(settingsGet(choice, "harness"))
	if !ok || text == "" {
		return nil
	}
	harness, err := core.ParseHarnessFlag(text)
	if err != nil {
		return nil
	}
	return &harness
}

func (s SettingsText) FillSubagentOptionsForView(draft *any, view core.ProfileCapabilitiesView) *string {
	var unreachable *string
	baseModels := view.Options(nil, nil)
	root := jsonvalue.Object{}
	for _, task := range settingsTasks {
		if baseModels == nil {
			root.Set(task, nil)
			continue
		}
		taskOptions := jsonvalue.Object{}
		if entries, ok := settingsArray(settingsPath(*draft, "subagents", task)); ok {
			for index, entry := range entries {
				var model *string
				if text, ok := settingsString(settingsGet(entry, "model")); ok && strings.TrimSpace(text) != "" {
					model = &text
				}
				options := cloneSubagentOptions(baseModels)
				effortsPending := false
				if options != nil {
					if efforts := view.Options(settingsDraftHarness(entry), model); efforts != nil {
						options.TakeEffortsFrom(efforts)
					} else {
						effortsPending = true
					}
				}
				var value any
				if options != nil {
					if len(options.Unavailable) > 0 && unreachable == nil {
						text := s.loc.F("Discovery: %s", strings.Join(options.Unavailable, "; "))
						unreachable = &text
					}
					value = subagentOptionsValue(options)
					if effortsPending || unavailablePending(value) {
						object := value.(jsonvalue.Object)
						object.Set(EffortsPending, true)
						value = object
					}
				}
				taskOptions.Set(strconv.Itoa(index), value)
			}
		}
		root.Set(task, taskOptions)
	}
	settingsSet(draft, root, "_subagent_options")
	return unreachable
}

// cloneSubagentOptions is Option<SubagentOptions>::clone.
func cloneSubagentOptions(options *core.SubagentOptions) *core.SubagentOptions {
	if options == nil {
		return nil
	}
	cloned := core.SubagentOptions{
		Models:      slices.Clone(options.Models),
		Efforts:     slices.Clone(options.Efforts),
		Unavailable: slices.Clone(options.Unavailable),
		Pending:     slices.Clone(options.Pending),
		Failed:      slices.Clone(options.Failed),
	}
	for i := range cloned.Models {
		if cloned.Models[i].Description != nil {
			description := *cloned.Models[i].Description
			cloned.Models[i].Description = &description
		}
	}
	return &cloned
}

// subagentOptionsValue is serde_json::to_value of the options, with each list
// written as serde writes a Vec.
func subagentOptionsValue(options *core.SubagentOptions) any {
	if options == nil {
		return nil
	}
	normalized := *options
	if normalized.Models == nil {
		normalized.Models = []core.ModelOption{}
	}
	if normalized.Efforts == nil {
		normalized.Efforts = []core.SessionConfigChoice{}
	}
	if normalized.Unavailable == nil {
		normalized.Unavailable = []string{}
	}
	value, err := wiretypes.SettingsToValue(normalized)
	if err != nil {
		panic(fmt.Sprintf("options serialize: %v", err))
	}
	return value
}

// unavailablePending is whether an options value names a profile whose
// discovery is still pending.
func unavailablePending(value any) bool {
	pending, ok := settingsArray(settingsGet(value, "pending"))
	return ok && len(pending) != 0
}

// ReviewerDiscovery is the member of `_reviewer_options` that names the
// profiles whose models no reviewer row can offer yet.
const ReviewerDiscovery = "discovery"

// FillReviewerOptionsForConfig uses a configuration already resolved by the daemon.
func FillReviewerOptionsForConfig(draft *any, capabilities *core.ProfileCapabilitiesSnapshot, config *core.Config) {
	FillReviewerOptionsForView(draft, core.DaemonCapabilitiesView(capabilities, config))
}

func FillReviewerOptionsForView(draft *any, view core.ProfileCapabilitiesView) {
	reviewers, _ := settingsArray(settingsPath(*draft, "review", "reviewers"))
	models := view.Options(nil, nil)
	options := jsonvalue.Object{}
	for index, reviewer := range reviewers {
		var model *string
		if text, ok := settingsString(settingsGet(reviewer, "model")); ok && text != "" {
			model = &text
		}
		current := cloneSubagentOptions(models)
		if current != nil {
			efforts := view.Options(settingsDraftHarness(reviewer), model)
			if efforts == nil {
				value := subagentOptionsValue(current).(jsonvalue.Object)
				value.Set(EffortsPending, true)
				options.Set(strconv.Itoa(index), value)
				continue
			}
			current.TakeEffortsFrom(efforts)
		}
		value := subagentOptionsValue(current)
		if unavailablePending(value) {
			object := value.(jsonvalue.Object)
			object.Set(EffortsPending, true)
			value = object
		}
		options.Set(strconv.Itoa(index), value)
	}

	if brief := settingsPath(*draft, "review", "brief_writer"); brief != nil {
		current := cloneSubagentOptions(models)
		if current != nil {
			model, _ := settingsString(settingsGet(brief, "model"))
			var selected *string
			if model != "" {
				selected = &model
			}
			efforts := view.Options(settingsDraftHarness(brief), selected)
			value := subagentOptionsValue(current).(jsonvalue.Object)
			if efforts != nil {
				current.TakeEffortsFrom(efforts)
				value = subagentOptionsValue(current).(jsonvalue.Object)
			} else {
				value.Set(EffortsPending, true)
			}
			options.Set("brief_writer", value)
		}
	}
	// Every row offers every harness's models, so what discovery is missing
	// belongs to the page: a row's own pending and failed lists follow the
	// harness it selects and say nothing about the others.
	if models != nil {
		discovery := jsonvalue.Object{}
		for _, list := range []struct {
			key      string
			profiles []string
		}{{"pending", models.Pending}, {"failed", models.Failed}} {
			values := make([]any, len(list.profiles))
			for index, profile := range list.profiles {
				values[index] = profile
			}
			discovery.Set(list.key, values)
		}
		options.Set(ReviewerDiscovery, discovery)
	}
	settingsSet(draft, options, "_reviewer_options")
}
