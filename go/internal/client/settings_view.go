// Port of mj-client/src/settings/view.rs.

// A settings page rendered as data, for a surface that draws its own
// controls, and the one entry point that applies an edit such a surface
// sends. An edit is accepted only through a control the page offers, so a
// surface cannot change a setting the page shows as read only.

package client

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// SettingsPage is one rendered settings page.
type SettingsPage struct {
	Path []string `json:"path"`
	// Breadcrumb is the page names from the first page down to this one;
	// segment n names the page at the first n keys of Path.
	Breadcrumb []string         `json:"breadcrumb"`
	Help       string           `json:"help"`
	Groups     []SettingsGroup  `json:"groups"`
	Actions    []SettingsAction `json:"actions,omitempty"`
	// Add is adding an entry, on a page that lists entries.
	Add *AddEntry `json:"add,omitempty"`
	// ManagedSetup is the agents Set up managed offers on Agent Profiles.
	ManagedSetup []ManagedHarness `json:"managed_setup,omitempty"`
	// Removable is whether this page is an entry that may be removed.
	Removable bool `json:"removable"`
	// Notices is what this page cannot do here, and where it can be done.
	Notices []string `json:"notices,omitempty"`
}

func (p SettingsPage) MarshalJSON() ([]byte, error) {
	type plain SettingsPage
	value := plain(p)
	if value.Path == nil {
		value.Path = []string{}
	}
	if value.Breadcrumb == nil {
		value.Breadcrumb = []string{}
	}
	if value.Groups == nil {
		value.Groups = []SettingsGroup{}
	}
	return wiretypes.FeedMarshalJSON(value)
}

func (p *SettingsPage) UnmarshalJSON(data []byte) error {
	type plain SettingsPage
	return wiretypes.FeedDecodeStruct(data, (*plain)(p), false, "path", "breadcrumb", "help", "groups", "removable")
}

type SettingsAction struct {
	ID             string  `json:"id"`
	Label          string  `json:"label"`
	DisabledReason *string `json:"disabled_reason,omitempty"`
}

func (a *SettingsAction) UnmarshalJSON(data []byte) error {
	type plain SettingsAction
	return wiretypes.FeedDecodeStruct(data, (*plain)(a), false, "id", "label")
}

type AddEntry struct {
	Label string `json:"label"`
	// Named is whether the new entry needs a name; a list grows without one.
	Named bool `json:"named"`
	// Prompt is what the name field asks for (AddPrompt), set when Named.
	Prompt string `json:"prompt,omitempty"`
}

func (e *AddEntry) UnmarshalJSON(data []byte) error {
	type plain AddEntry
	return wiretypes.FeedDecodeStruct(data, (*plain)(e), false, "label", "named")
}

type SettingsGroup struct {
	Heading *string       `json:"heading,omitempty"`
	Rows    []SettingsRow `json:"rows"`
}

func (g SettingsGroup) MarshalJSON() ([]byte, error) {
	type plain SettingsGroup
	value := plain(g)
	if value.Rows == nil {
		value.Rows = []SettingsRow{}
	}
	return wiretypes.FeedMarshalJSON(value)
}

func (g *SettingsGroup) UnmarshalJSON(data []byte) error {
	type plain SettingsGroup
	return wiretypes.FeedDecodeStruct(data, (*plain)(g), false, "rows")
}

// SettingsRow is one row of a page. Its control's fields are flattened into
// the row's object, after the row's own fields.
type SettingsRow struct {
	Path    []string
	Label   string
	Help    string
	Control SettingsControl
}

func (r SettingsRow) MarshalJSON() ([]byte, error) {
	if r.Control == nil {
		return nil, errors.New("a settings row has no control")
	}
	path := r.Path
	if path == nil {
		path = []string{}
	}
	head, err := wiretypes.FeedMarshalJSON(struct {
		Path  []string `json:"path"`
		Label string   `json:"label"`
		Help  string   `json:"help,omitempty"`
	}{path, r.Label, r.Help})
	if err != nil {
		return nil, err
	}
	control, err := wiretypes.FeedMarshalJSON(r.Control)
	if err != nil {
		return nil, err
	}
	if !bytes.HasPrefix(control, []byte("{")) || string(control) == "{}" {
		return nil, fmt.Errorf("a settings control serialized as %s, not a tagged object", control)
	}
	return append(append(head[:len(head)-1], ','), control[1:]...), nil
}

func (r *SettingsRow) UnmarshalJSON(data []byte) error {
	var row struct {
		Path  []string `json:"path"`
		Label string   `json:"label"`
		Help  string   `json:"help"`
	}
	if err := wiretypes.FeedDecodeStruct(data, &row, false, "path", "label"); err != nil {
		return err
	}
	control, err := UnmarshalSettingsControlJSON(data)
	if err != nil {
		return err
	}
	*r = SettingsRow{Path: row.Path, Label: row.Label, Help: row.Help, Control: control}
	return nil
}

// SettingsControl is how a row is edited. Internally tagged on `control`,
// snake_case.
//
//sumtype:decl
type SettingsControl interface {
	isSettingsControl()
}

// SettingsControlPage opens the page at the row's path.
type SettingsControlPage struct{ Summary string }

type SettingsControlCheckbox struct{ Checked bool }

// SettingsControlChoice holds the current value and the offered ones
// (jsonvalue values).
type SettingsControlChoice struct {
	Value   any
	Choices []SettingsChoice
}

type SettingsControlText struct {
	Value string
	// Placeholder is what an empty field means.
	Placeholder string
	Number      bool
}

// SettingsControlHidden is a literal value the surface may replace but is
// never sent.
type SettingsControlHidden struct{}

type SettingsControlReadOnly struct{ Text string }

func (SettingsControlPage) isSettingsControl()     {}
func (SettingsControlCheckbox) isSettingsControl() {}
func (SettingsControlChoice) isSettingsControl()   {}
func (SettingsControlText) isSettingsControl()     {}
func (SettingsControlHidden) isSettingsControl()   {}
func (SettingsControlReadOnly) isSettingsControl() {}

func (c SettingsControlPage) MarshalJSON() ([]byte, error) {
	return wiretypes.FeedMarshalJSON(struct {
		Control string `json:"control"`
		Summary string `json:"summary"`
	}{"page", c.Summary})
}

func (c SettingsControlCheckbox) MarshalJSON() ([]byte, error) {
	return wiretypes.FeedMarshalJSON(struct {
		Control string `json:"control"`
		Checked bool   `json:"checked"`
	}{"checkbox", c.Checked})
}

func (c SettingsControlChoice) MarshalJSON() ([]byte, error) {
	value, err := jsonvalue.Marshal(c.Value)
	if err != nil {
		return nil, err
	}
	choices := c.Choices
	if choices == nil {
		choices = []SettingsChoice{}
	}
	return wiretypes.FeedMarshalJSON(struct {
		Control string           `json:"control"`
		Value   json.RawMessage  `json:"value"`
		Choices []SettingsChoice `json:"choices"`
	}{"choice", value, choices})
}

func (c SettingsControlText) MarshalJSON() ([]byte, error) {
	return wiretypes.FeedMarshalJSON(struct {
		Control     string `json:"control"`
		Value       string `json:"value"`
		Placeholder string `json:"placeholder"`
		Number      bool   `json:"number"`
	}{"text", c.Value, c.Placeholder, c.Number})
}

func (SettingsControlHidden) MarshalJSON() ([]byte, error) {
	return []byte(`{"control":"hidden"}`), nil
}

func (c SettingsControlReadOnly) MarshalJSON() ([]byte, error) {
	return wiretypes.FeedMarshalJSON(struct {
		Control string `json:"control"`
		Text    string `json:"text"`
	}{"read_only", c.Text})
}

// UnmarshalSettingsControlJSON decodes a control from its tagged object;
// fields of the surrounding row are ignored.
func UnmarshalSettingsControlJSON(data []byte) (SettingsControl, error) {
	tag, err := wiretypes.FeedTag(data, "control")
	if err != nil {
		return nil, err
	}
	switch tag {
	case "page":
		var value struct {
			Summary string `json:"summary"`
		}
		err := wiretypes.FeedDecodeStruct(data, &value, false, "summary")
		return SettingsControlPage{Summary: value.Summary}, err
	case "checkbox":
		var value struct {
			Checked bool `json:"checked"`
		}
		err := wiretypes.FeedDecodeStruct(data, &value, false, "checked")
		return SettingsControlCheckbox{Checked: value.Checked}, err
	case "choice":
		var value struct {
			Value   json.RawMessage  `json:"value"`
			Choices []SettingsChoice `json:"choices"`
		}
		if err := wiretypes.FeedDecodeStruct(data, &value, false, "value", "choices"); err != nil {
			return nil, err
		}
		current, err := jsonvalue.Parse(value.Value)
		if err != nil {
			return nil, err
		}
		return SettingsControlChoice{Value: current, Choices: value.Choices}, nil
	case "text":
		var value struct {
			Value       string `json:"value"`
			Placeholder string `json:"placeholder"`
			Number      bool   `json:"number"`
		}
		err := wiretypes.FeedDecodeStruct(data, &value, false, "value", "placeholder", "number")
		return SettingsControlText{Value: value.Value, Placeholder: value.Placeholder, Number: value.Number}, err
	case "hidden":
		return SettingsControlHidden{}, nil
	case "read_only":
		var value struct {
			Text string `json:"text"`
		}
		err := wiretypes.FeedDecodeStruct(data, &value, false, "text")
		return SettingsControlReadOnly{Text: value.Text}, err
	}
	return nil, fmt.Errorf("unknown variant `%s`, expected one of `page`, `checkbox`, `choice`, `text`, `hidden`, `read_only`", tag)
}

// SettingsChoice is one offered value (a jsonvalue value) and its label.
type SettingsChoice struct {
	Value any
	Label string
}

func (c SettingsChoice) MarshalJSON() ([]byte, error) {
	value, err := jsonvalue.Marshal(c.Value)
	if err != nil {
		return nil, err
	}
	return wiretypes.FeedMarshalJSON(struct {
		Value json.RawMessage `json:"value"`
		Label string          `json:"label"`
	}{value, c.Label})
}

func (c *SettingsChoice) UnmarshalJSON(data []byte) error {
	var choice struct {
		Value json.RawMessage `json:"value"`
		Label string          `json:"label"`
	}
	if err := wiretypes.FeedDecodeStruct(data, &choice, false, "value", "label"); err != nil {
		return err
	}
	value, err := jsonvalue.Parse(choice.Value)
	if err != nil {
		return err
	}
	*c = SettingsChoice{Value: value, Label: choice.Label}
	return nil
}

// SettingsEdit is an edit a surface asks for, addressed by the path of the
// row or page it came from. Internally tagged on `kind`, snake_case; unknown
// fields are refused.
//
//sumtype:decl
type SettingsEdit interface {
	isSettingsEdit()
}

// SettingsEditSet types Text into a text row, or picks Choice on a choice
// row. Choice nil is Rust's None; a non-nil Choice may hold nil (JSON
// null).
type SettingsEditSet struct {
	Path   []string
	Text   *string
	Choice *any
}

type SettingsEditToggle struct{ Path []string }

// SettingsEditAdd adds an entry to the page at Path.
type SettingsEditAdd struct {
	Path []string
	Name *string
}

// SettingsEditRemove removes the entry whose page is Path.
type SettingsEditRemove struct{ Path []string }

type SettingsEditAction struct{ ID string }

func (SettingsEditSet) isSettingsEdit()    {}
func (SettingsEditToggle) isSettingsEdit() {}
func (SettingsEditAdd) isSettingsEdit()    {}
func (SettingsEditRemove) isSettingsEdit() {}
func (SettingsEditAction) isSettingsEdit() {}

// settingsEditPath writes a path as serde writes a Vec: [] when empty.
func settingsEditPath(path []string) []string {
	if path == nil {
		return []string{}
	}
	return path
}

func (e SettingsEditSet) MarshalJSON() ([]byte, error) {
	var choice json.RawMessage
	if e.Choice != nil {
		var err error
		if choice, err = jsonvalue.Marshal(*e.Choice); err != nil {
			return nil, err
		}
	}
	return wiretypes.FeedMarshalJSON(struct {
		Kind   string          `json:"kind"`
		Path   []string        `json:"path"`
		Text   *string         `json:"text,omitempty"`
		Choice json.RawMessage `json:"choice,omitempty"`
	}{"set", settingsEditPath(e.Path), e.Text, choice})
}

func (e SettingsEditToggle) MarshalJSON() ([]byte, error) {
	return wiretypes.FeedMarshalJSON(struct {
		Kind string   `json:"kind"`
		Path []string `json:"path"`
	}{"toggle", settingsEditPath(e.Path)})
}

func (e SettingsEditAdd) MarshalJSON() ([]byte, error) {
	return wiretypes.FeedMarshalJSON(struct {
		Kind string   `json:"kind"`
		Path []string `json:"path"`
		Name *string  `json:"name,omitempty"`
	}{"add", settingsEditPath(e.Path), e.Name})
}

func (e SettingsEditRemove) MarshalJSON() ([]byte, error) {
	return wiretypes.FeedMarshalJSON(struct {
		Kind string   `json:"kind"`
		Path []string `json:"path"`
	}{"remove", settingsEditPath(e.Path)})
}

func (e SettingsEditAction) MarshalJSON() ([]byte, error) {
	return wiretypes.FeedMarshalJSON(struct {
		Kind string `json:"kind"`
		ID   string `json:"id"`
	}{"action", e.ID})
}

// UnmarshalSettingsEditJSON decodes an edit, refusing fields its variant
// does not have.
func UnmarshalSettingsEditJSON(data []byte) (SettingsEdit, error) {
	tag, err := wiretypes.FeedTag(data, "kind")
	if err != nil {
		return nil, err
	}
	switch tag {
	case "set":
		var value struct {
			Kind   string          `json:"kind"`
			Path   []string        `json:"path"`
			Text   *string         `json:"text"`
			Choice json.RawMessage `json:"choice"`
		}
		if err := wiretypes.FeedDecodeStruct(data, &value, true, "path"); err != nil {
			return nil, err
		}
		edit := SettingsEditSet{Path: value.Path, Text: value.Text}
		// A present choice is Some even when it is null (present_choice): a
		// null choice clears the setting.
		if len(value.Choice) > 0 {
			choice, err := jsonvalue.Parse(value.Choice)
			if err != nil {
				return nil, err
			}
			edit.Choice = &choice
		}
		return edit, nil
	case "toggle":
		var value struct {
			Kind string   `json:"kind"`
			Path []string `json:"path"`
		}
		err := wiretypes.FeedDecodeStruct(data, &value, true, "path")
		return SettingsEditToggle{Path: value.Path}, err
	case "add":
		var value struct {
			Kind string   `json:"kind"`
			Path []string `json:"path"`
			Name *string  `json:"name"`
		}
		err := wiretypes.FeedDecodeStruct(data, &value, true, "path")
		return SettingsEditAdd{Path: value.Path, Name: value.Name}, err
	case "remove":
		var value struct {
			Kind string   `json:"kind"`
			Path []string `json:"path"`
		}
		err := wiretypes.FeedDecodeStruct(data, &value, true, "path")
		return SettingsEditRemove{Path: value.Path}, err
	case "action":
		var value struct {
			Kind string `json:"kind"`
			ID   string `json:"id"`
		}
		err := wiretypes.FeedDecodeStruct(data, &value, true, "id")
		return SettingsEditAction{ID: value.ID}, err
	}
	return nil, fmt.Errorf("unknown variant `%s`, expected one of `set`, `toggle`, `add`, `remove`, `action`", tag)
}

// EditResult is what an accepted edit did: the page to show next, and
// anything else it changed that the person should be told.
type EditResult struct {
	Page   []string
	Notice *string
}

// themeLabel is the theme as a surface that cannot see a terminal reports
// it.
func (s SettingsText) themeLabel(value, draft any) string {
	return s.ChoiceLabel([]string{"theme"}, value, draft)
}

func (s SettingsText) displayed(path []string, value, draft any) string {
	switch value {
	case nil:
		return s.NullLabel(StoragePath(path), draft)
	case true:
		return s.loc.T("On")
	case false:
		return s.loc.T("Off")
	}
	if IsBuildCacheBudget(path) {
		size, _ := settingsString(value)
		return s.loc.F("%s GB", BuildCacheGigabytesLabel(size))
	}
	return s.ChoiceLabel(path, value, draft)
}

// readOnly: settings whose changes the terminal checks against something
// only it measures or discovers, shown here as they stand.
func readOnly(path []string, draft any) bool {
	switch {
	// The terminal inspects the machine's mbx installation first, which may
	// own these budgets itself.
	case len(path) >= 3 && path[0] == "machines" && path[2] == "build_cache":
		return true
	case len(path) == 4 && path[0] == "review" && path[1] == "reviewers" &&
		(path[3] == "model" || path[3] == "effort") &&
		settingsPath(draft, "_reviewer_options", path[2]) == nil:
		return true
	case len(path) == 4 && path[0] == "subagents" && isSettingsTask(path[1]) &&
		(path[3] == "model" || path[3] == "effort") &&
		settingsPath(draft, "_subagent_options", path[1], path[2]) == nil:
		return true
	}
	return false
}

func (s SettingsText) notices(path []string) []string {
	switch {
	case len(path) >= 3 && path[0] == "machines" && path[2] == "build_cache":
		return []string{s.loc.T("Build cache settings change in the terminal Settings, which inspects this machine's mbx installation first.")}
	case settingsPathIs(path, "review"):
		return []string{s.loc.T("Add reviewer to choose up to three reviewers. Review runs before push when at least one reviewer is set.")}
	}
	return nil
}

type SettingsRenderError struct {
	InvalidDraft bool
	Message      string
}

func (e *SettingsRenderError) Error() string { return e.Message }
func invalidDraft() error {
	return &SettingsRenderError{InvalidDraft: true, Message: "a settings draft is incomplete"}
}

func sectionHasWrongType(path []string, value any) bool {
	if len(path) != 1 {
		return false
	}
	defaultValue, found := settingsObjectGet(Defaults(nil, nil), path[0])
	return found && settingsIsObject(defaultValue) && !settingsIsObject(value)
}

func (s SettingsText) row(draft any, pagePath []string, parent any, key string, path []string) (SettingsRow, error) {
	value, found := settingsPointer(draft, Pointer(path))
	if !found || sectionHasWrongType(path, value) {
		return SettingsRow{}, invalidDraft()
	}
	fieldParentPath := RowPage(path)
	fieldParent, found := settingsPointer(draft, Pointer(fieldParentPath))
	if !found {
		fieldParent = parent
	}
	label := s.RowLabel(fieldParentPath, fieldParent, key, value)
	help, _ := s.SpecificHelp(path)
	var control SettingsControl
	switch {
	case IsMarker(value):
		if slices.Equal(path, pagePath) {
			control = SettingsControlHidden{}
		} else {
			control = SettingsControlPage{Summary: s.loc.T("Set (hidden)")}
		}
	case len(pagePath) == 0:
		summary, ok := s.SectionSummary(key, draft, s.themeLabel)
		if !ok {
			summary, ok = s.ContentsSummary(path, value)
		}
		if !ok {
			summary = s.displayed(path, value, draft)
		}
		control = SettingsControlPage{Summary: summary}
	default:
		kind, ok := TryRowKindOf(draft, pagePath, path)
		if !ok {
			return SettingsRow{}, invalidDraft()
		}
		if _, isPage := kind.(RowKindPage); isPage {
			summary, ok := s.MachineBuildCacheSummary(path, value)
			if !ok {
				summary, ok = s.ContentsSummary(path, value)
			}
			if !ok {
				summary = s.displayed(path, value, draft)
			}
			control = SettingsControlPage{Summary: summary}
			break
		}
		if readOnly(path, draft) {
			control = SettingsControlReadOnly{Text: s.displayed(path, value, draft)}
			break
		}
		switch typed := kind.(type) {
		case RowKindCheckbox:
			checked, _ := settingsBool(value)
			control = SettingsControlCheckbox{Checked: checked}
		case RowKindChoices:
			choices := make([]SettingsChoice, len(typed.Value))
			for i, choice := range typed.Value {
				choices[i] = SettingsChoice{Value: choice, Label: s.OptionLabel(path, choice, draft)}
			}
			if modelFieldPath(path) {
				value = ReadModelSelection(draft, path[:len(path)-1])
			}
			control = SettingsControlChoice{Value: settingsClone(value), Choices: choices}
		default:
			_, isNumber := WholeNumberOf(path)
			control = SettingsControlText{
				Value:       FieldText(path, value),
				Placeholder: s.NullLabel(StoragePath(path), draft),
				Number:      isNumber || IsBuildCacheBudget(path),
			}
		}
	}
	return SettingsRow{Path: path, Label: label, Help: help, Control: control}, nil
}

// RenderPage renders the page at path of draft.
func RenderPage(draft any, path []string) (SettingsPage, error) {
	return settingsHere().RenderPage(draft, path)
}

// RenderPage renders the page at path of draft in s's language.
func (s SettingsText) RenderPage(draft any, path []string) (SettingsPage, error) {
	if !settingsIsObject(draft) {
		return SettingsPage{}, &SettingsRenderError{InvalidDraft: true, Message: "a settings draft must be an object"}
	}
	current, found := settingsPointer(draft, Pointer(path))
	if !found {
		return SettingsPage{}, &SettingsRenderError{Message: s.loc.T("This settings page no longer exists.")}
	}
	if sectionHasWrongType(path, current) {
		return SettingsPage{}, invalidDraft()
	}
	isFastinoKey := slices.Equal(path, []string{"jev", "fastino_key"})
	var groups []SettingsGroup
	if !isFastinoKey && ((settingsIsObject(current) && !IsMarker(current)) || settingsIsArray(current)) {
		paths := VisiblePaths(path, current)
		for _, entry := range s.PagePlan(path, paths) {
			switch typed := entry.(type) {
			case PageRowHeading:
				heading := typed.Value
				groups = append(groups, SettingsGroup{Heading: &heading, Rows: []SettingsRow{}})
			case PageRowGap:
			case PageRowSetting:
				child := paths[typed.Value]
				key := ""
				if len(child) > 0 {
					key = child[len(child)-1]
				}
				if len(groups) == 0 {
					groups = append(groups, SettingsGroup{Rows: []SettingsRow{}})
				}
				group := &groups[len(groups)-1]
				parent, found := settingsPointer(draft, Pointer(RowPage(child)))
				if !found {
					parent = current
				}
				item, err := s.row(draft, path, parent, key, slices.Clone(child))
				if err != nil {
					return SettingsPage{}, err
				}
				group.Rows = append(group.Rows, item)
			}
		}
	} else if len(path) > 0 {
		// An entry holding one value, such as an environment variable, is a
		// page with that one value on it.
		key, parentPath := path[len(path)-1], path[:len(path)-1]
		parent, found := settingsPointer(draft, Pointer(parentPath))
		if !found {
			return SettingsPage{}, invalidDraft()
		}
		single, err := s.row(draft, path, parent, key, slices.Clone(path))
		if err != nil {
			return SettingsPage{}, err
		}
		single.Label = s.RowLabel(parentPath, parent, key, current)
		groups = append(groups, SettingsGroup{Rows: []SettingsRow{single}})
	}
	isReview := slices.Equal(path, []string{"review"})
	isReviewers := slices.Equal(path, []string{"review", "reviewers"})
	fullReviewers := false
	if rows, ok := settingsArray(current); ok && isReviewers && len(rows) >= core.MaxReviewers {
		fullReviewers = true
	}
	reviewersUnset := !settingsHas(settingsGet(draft, "review"), "reviewers")
	var add *AddEntry
	if (IsCollection(path, current) && !fullReviewers) || (isReview && reviewersUnset) {
		label := s.loc.T("Add")
		switch {
		case slices.Equal(path, []string{"bundles"}):
			label = s.loc.T("Create")
		case isMachines(path):
			label = s.loc.T("Add machine")
		case isReview || isReviewers:
			label = s.loc.T("Add reviewer")
		}
		add = &AddEntry{Label: label, Named: settingsIsObject(current) && !isReview}
		if add.Named {
			add.Prompt = s.AddPrompt(path)
		}
	}
	help, ok := s.PageSpecificHelp(path, draft)
	if !ok {
		help = s.loc.T("Changes stay in this draft until you save.")
	}
	var actions []SettingsAction
	if isReview {
		actions = []SettingsAction{{ID: "review.autoconfigure", Label: s.loc.T("Autoconfigure")}}
	}
	// The Runtimes page asks this computer and every machine in the draft
	// what they can run.
	if slices.Equal(path, []string{"targets"}) {
		actions = append(actions, SettingsAction{ID: DetectRuntimesAction, Label: s.loc.T("Detect runtimes")})
	}
	// Agent Profiles discovers installed agents and offers managed onboarding.
	if slices.Equal(path, []string{"profiles"}) {
		actions = append(actions,
			SettingsAction{ID: DetectProfilesAction, Label: s.loc.T("Detect profiles")},
			SettingsAction{ID: ManagedSetupAction, Label: s.loc.T("Set up managed")},
		)
	}
	// A saved profile's page offers its interactive sign-in.
	if len(path) == 2 && path[0] == "profiles" {
		actions = append(actions, SettingsAction{ID: ProfileLoginAction, Label: s.loc.T("Sign in")})
	}
	// A machine's page asks the machine itself whether it answers and what
	// it can run.
	if len(path) == 2 && path[0] == "machines" && path[1] != core.LocalMachineID {
		test := SettingsAction{ID: MachineTestAction, Label: s.loc.T("Test")}
		if _, _, connectable := MachineOfPage(draft, path); !connectable {
			reason := s.loc.T("Enter the SSH host first.")
			test.DisabledReason = &reason
		}
		actions = append(actions, test)
	}
	pageNotices := s.notices(path)
	if isReview && reviewersUnset {
		pageNotices = append(pageNotices, s.loc.T("Reviewers will be configured automatically after profile discovery. Choose Add reviewer to set them now."))
	}
	if groups == nil {
		groups = []SettingsGroup{}
	}
	return SettingsPage{
		Path:       slices.Clone(path),
		Breadcrumb: s.BreadcrumbSegments(path, draft),
		Help:       help,
		Groups:     groups,
		Actions:    actions,
		Add:        add,
		Removable:  Removable(draft, path) || (isFastinoKey && current != nil),
		Notices:    pageNotices,
	}, nil
}

// Apply applies change, sent from the page at page, to draft.
//
// The page is rendered first and the edit must match a control it offers:
// text or a listed choice for a typed or chosen row, a toggle for a
// checkbox, Add where the page lists entries, Remove on a removable entry.
func Apply(draft *any, page []string, change SettingsEdit) (EditResult, error) {
	return settingsHere().Apply(draft, page, change)
}

// Apply is Apply with its refusals and notices in s's language.
func (s SettingsText) Apply(draft *any, page []string, change SettingsEdit) (EditResult, error) {
	rendered, err := s.RenderPage(*draft, page)
	if err != nil {
		return EditResult{}, err
	}
	offered := func(path []string) SettingsControl {
		for _, group := range rendered.Groups {
			for _, row := range group.Rows {
				if slices.Equal(row.Path, path) {
					return row.Control
				}
			}
		}
		return nil
	}
	stay := func(notice *string) EditResult {
		return EditResult{Page: slices.Clone(page), Notice: notice}
	}
	switch typed := change.(type) {
	case SettingsEditAction:
		return EditResult{}, settingsError(s.loc.T("This action is available in the web viewer."))
	case SettingsEditSet:
		control := offered(typed.Path)
		switch control := control.(type) {
		case SettingsControlText, SettingsControlHidden:
			if typed.Text != nil && typed.Choice == nil {
				if kind, ok := PathKindOf(typed.Path); ok && kind == PathKindTarget {
					needs, err := core.NeedsHome(*typed.Text)
					if err != nil {
						return EditResult{}, settingsError(s.loc.Reason(err))
					}
					if needs {
						return EditResult{}, settingsError(s.loc.T("Enter the full path on that machine. Only the terminal Settings resolves ~ on another machine."))
					}
				}
				if _, err := s.ApplyValue(draft, typed.Path, SettingInputText{Value: *typed.Text}); err != nil {
					return EditResult{}, err
				}
				return stay(nil), nil
			}
		case SettingsControlChoice:
			if typed.Text == nil && typed.Choice != nil {
				choices := control.Choices
				offeredChoice := slices.ContainsFunc(choices, func(choice SettingsChoice) bool {
					return wiretypes.SettingsEqual(choice.Value, *typed.Choice)
				})
				if !offeredChoice {
					return EditResult{}, settingsError(s.loc.T("That is not one of this setting's choices."))
				}
				if _, err := s.ApplyValue(draft, typed.Path, SettingInputChoice{Value: *typed.Choice}); err != nil {
					return EditResult{}, err
				}
				return stay(nil), nil
			}
		default:
		}
		return EditResult{}, settingsError(s.loc.T("This setting cannot be changed that way here."))
	case SettingsEditToggle:
		if _, ok := offered(typed.Path).(SettingsControlCheckbox); ok {
			notice, err := s.Toggle(draft, typed.Path)
			if err != nil {
				return EditResult{}, err
			}
			return stay(notice), nil
		}
		return EditResult{}, settingsError(s.loc.T("This setting is not a checkbox here."))
	case SettingsEditAdd:
		if !slices.Equal(typed.Path, page) || rendered.Add == nil {
			return EditResult{}, settingsError(s.loc.T("Entries cannot be added here."))
		}
		collection := slices.Clone(typed.Path)
		if slices.Equal(typed.Path, []string{"review"}) {
			review, ok := settingsGet(*draft, "review").(jsonvalue.Object)
			if !ok {
				return EditResult{}, settingsError(s.loc.T("This list no longer exists."))
			}
			review.Set("reviewers", []any{})
			settingsPointerMut(draft, "/review", func(value *any) { *value = review })
			collection = []string{"review", "reviewers"}
		}
		next, err := s.EditAddEntry(draft, collection, typed.Name)
		if err != nil {
			return EditResult{}, err
		}
		return EditResult{Page: next}, nil
	case SettingsEditRemove:
		if !slices.Equal(typed.Path, page) || !rendered.Removable {
			return EditResult{}, settingsError(s.loc.T("This entry cannot be removed."))
		}
		var notice *string
		if slices.Equal(typed.Path, []string{"jev", "fastino_key"}) {
			if _, err := s.ApplyValue(draft, typed.Path, SettingInputText{}); err != nil {
				return EditResult{}, err
			}
		} else {
			removal, err := s.RemoveEntry(draft, typed.Path)
			if err != nil {
				return EditResult{}, err
			}
			notice = removal.Notice
		}
		return EditResult{Page: slices.Clone(typed.Path[:len(typed.Path)-1]), Notice: notice}, nil
	}
	return EditResult{}, fmt.Errorf("unknown settings edit %T", change)
}
