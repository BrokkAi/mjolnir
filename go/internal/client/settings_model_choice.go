package client

import (
	"strings"

	"github.com/BrokkAi/acp-go/jsonvalue"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

func modelRowPath(path []string) bool {
	return (len(path) == 3 && path[0] == "subagents" && isSettingsTask(path[1])) || (len(path) == 3 && path[0] == "review" && path[1] == "reviewers") || (len(path) == 2 && path[0] == "review" && path[1] == "brief_writer")
}
func modelFieldPath(path []string) bool {
	return len(path) > 0 && path[len(path)-1] == "model" && modelRowPath(path[:len(path)-1])
}
func modelSelection(harness *core.HarnessKind, model string) any {
	if model == "" {
		return ""
	}
	if harness == nil {
		return model
	}
	return jsonvalue.Object{{Key: "harness", Value: string(*harness)}, {Key: "model", Value: model}}
}
func parseModelSelection(value any) (*core.HarnessKind, string, error) {
	if s, ok := value.(string); ok {
		return nil, s, nil
	}
	if value == nil {
		return nil, "", nil
	}
	object, ok := value.(jsonvalue.Object)
	if !ok || len(object) != 2 {
		return nil, "", settingsError(settingsHere().loc.T("That is not one of this setting's choices."))
	}
	h, hFound := object.Get("harness")
	m, mFound := object.Get("model")
	if !hFound || !mFound {
		return nil, "", settingsError(settingsHere().loc.T("That is not one of this setting's choices."))
	}
	hs, hok := h.(string)
	ms, mok := m.(string)
	if !hok || !mok || hs == "" || ms == "" {
		return nil, "", settingsError(settingsHere().loc.T("That is not one of this setting's choices."))
	}
	harness, err := core.ParseHarnessFlag(hs)
	if err != nil {
		return nil, "", err
	}
	return &harness, ms, nil
}
func ReadModelSelection(draft any, rowPath []string) any {
	row, ok := settingsPointer(draft, Pointer(rowPath))
	if !ok {
		return ""
	}
	model, _ := settingsString(settingsGet(row, "model"))
	return modelSelection(settingsDraftHarness(row), model)
}
func WriteModelSelection(draft *any, rowPath []string, incoming any) (bool, error) {
	if !modelRowPath(rowPath) {
		return false, settingsHere().settingGone()
	}
	h, m, err := parseModelSelection(incoming)
	if err != nil {
		return false, err
	}
	row, ok := settingsPointer(*draft, Pointer(rowPath))
	if !ok {
		return false, settingsHere().settingGone()
	}
	object, ok := row.(jsonvalue.Object)
	if !ok {
		return false, settingsHere().settingGone()
	}
	changed := !wiretypes.SettingsEqual(ReadModelSelection(*draft, rowPath), modelSelection(h, m))
	if !changed {
		return false, nil
	}
	var hv any
	if h != nil {
		hv = string(*h)
	}
	object.Set("harness", hv)
	object.Set("model", m)
	object.Set("effort", nil)
	settingsPointerMut(draft, Pointer(rowPath), func(v *any) { *v = object })
	if len(rowPath) == 3 && rowPath[0] == "review" {
		clearReviewLegacy(draft)
	}
	return true, nil
}

// modelRowOptions is what discovery offers the model row at rowPath.
func modelRowOptions(draft any, rowPath []string) any {
	switch {
	case len(rowPath) == 3 && rowPath[0] == "subagents":
		return settingsPath(draft, "_subagent_options", rowPath[1], rowPath[2])
	case len(rowPath) == 3 && rowPath[0] == "review":
		return settingsPath(draft, "_reviewer_options", rowPath[2])
	case len(rowPath) == 2:
		return settingsPath(draft, "_reviewer_options", "brief_writer")
	}
	return nil
}

func ModelSelectionChoices(draft any, rowPath []string) []any {
	options := modelRowOptions(draft, rowPath)
	current := ReadModelSelection(draft, rowPath)
	choices := []any{}
	if wiretypes.SettingsEqual(current, "") {
		choices = append(choices, "")
	}
	if models, ok := settingsArray(settingsGet(options, "models")); ok {
		for _, v := range models {
			model, _ := settingsString(settingsGet(v, "value"))
			h := settingsDraftHarness(v)
			if model != "" && h != nil {
				choice := modelSelection(h, model)
				if !settingsContains(choices, choice) {
					choices = append(choices, choice)
				}
			}
		}
	}
	if !settingsContains(choices, current) {
		choices = append([]any{current}, choices...)
	}
	return choices
}
func FormatModelSelectionLabel(loc l10n.Localizer, value any) string {
	h, m, err := parseModelSelection(value)
	if err != nil {
		return settingsDisplay(value)
	}
	if m == "" {
		return loc.T("Select a model")
	}
	return core.FormatHarnessModelLabel(m, h)
}

// modelSelectionLabel is FormatModelSelectionLabel with the name the harness
// advertises for the model, when discovery has reported it.
func modelSelectionLabel(loc l10n.Localizer, value, draft any, rowPath []string) string {
	harness, model, err := parseModelSelection(value)
	if err == nil && harness != nil && model != "" {
		models, _ := settingsArray(settingsGet(modelRowOptions(draft, rowPath), "models"))
		for _, option := range models {
			offered := settingsDraftHarness(option)
			if text, _ := settingsString(settingsGet(option, "value")); text != model || offered == nil || *offered != *harness {
				continue
			}
			name, _ := settingsString(settingsGet(option, "name"))
			return core.FormatHarnessChoiceLabel(&core.SessionConfigChoice{Value: model, Name: name}, harness)
		}
	}
	return FormatModelSelectionLabel(loc, value)
}

func ParseStagedModelSelection(draft any, rowPath []string, value any) (any, error) {
	h, m, err := parseModelSelection(value)
	if err != nil {
		return nil, err
	}
	if h != nil || m == "" {
		return modelSelection(h, m), nil
	}
	var matches []any
	for _, choice := range ModelSelectionChoices(draft, rowPath) {
		ch, cm, e := parseModelSelection(choice)
		if e == nil && ch != nil && cm == m {
			matches = append(matches, choice)
		}
	}
	if len(matches) == 1 {
		return matches[0], nil
	}
	if len(matches) > 1 {
		labels := make([]string, len(matches))
		for i, v := range matches {
			labels[i] = FormatModelSelectionLabel(l10n.Localizer{}, v)
		}
		return nil, settingsError(settingsHere().loc.F("%s is not one of %s", m, strings.Join(labels, ", ")))
	}
	return m, nil
}

func invalidateModelEfforts(draft *any, rowPath []string) {
	var optionPath []string
	if len(rowPath) == 3 && rowPath[0] == "subagents" {
		optionPath = []string{"_subagent_options", rowPath[1], rowPath[2]}
	} else if len(rowPath) == 3 && rowPath[0] == "review" {
		optionPath = []string{"_reviewer_options", rowPath[2]}
	} else {
		optionPath = []string{"_reviewer_options", "brief_writer"}
	}
	settingsPointerMut(draft, Pointer(optionPath), func(value *any) {
		if object, ok := (*value).(jsonvalue.Object); ok {
			object.Set("efforts", []any{})
			object.Set(EffortsPending, true)
			*value = object
		}
	})
}
