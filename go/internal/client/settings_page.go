// Port of mj-client/src/settings/page.rs.

// Which rows a settings page lists, under which headings, and what each
// row and page is called.

package client

import (
	"slices"
	"strconv"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// RootGroups is the first page's groups, in the order they are drawn.
//
// A root key no group names is still listed, under `Other`, so a setting
// added to the configuration can never go missing by being forgotten here.
var RootGroups = []struct {
	Heading l10n.Text
	Keys    []string
}{
	{"Setup", []string{"profiles", "bundles", "targets", "machines", "daemon"}},
	{"Sessions", []string{"guardian", "review", "subagents", "mcp", "sessionwiki", "phone"}},
	{"Display", []string{"interface", "notify", "advanced"}},
	{"Privacy", []string{"jev"}},
	{"Privacy", []string{"telemetry"}},
}

// PageRow is a row of a settings page. Grouped pages (the first page, and
// Agent Profiles when disabled profiles exist) put a heading above each group
// and a blank line between them; every other page is a plain list.
//
//sumtype:decl
type PageRow interface {
	isPageRow()
}

type PageRowHeading struct{ Value string }

type PageRowGap struct{}

// PageRowSetting is an index into the page's keys.
type PageRowSetting struct{ Value int }

func (PageRowHeading) isPageRow() {}
func (PageRowGap) isPageRow()     {}
func (PageRowSetting) isPageRow() {}

// PagePlan is every row paths draws on the page path, in order.
//
// The first page groups its sections by heading. Agent Profiles splits
// disabled profiles into a Disabled group below the enabled ones.
func PagePlan(path []string, value any, paths [][]string) []PageRow {
	return settingsHere().PagePlan(path, value, paths)
}

// PagePlan is PagePlan with its headings in s's language.
func (s SettingsText) PagePlan(path []string, value any, paths [][]string) []PageRow {
	if slices.Equal(path, []string{"profiles"}) {
		var enabled, disabled []int
		for index, child := range paths {
			key := ""
			if len(child) > 0 {
				key = child[len(child)-1]
			}
			if profileDisabled(settingsGet(value, key)) {
				disabled = append(disabled, index)
			} else {
				enabled = append(enabled, index)
			}
		}
		plan := make([]PageRow, 0, len(paths)+2)
		for _, index := range enabled {
			plan = append(plan, PageRowSetting{Value: index})
		}
		if len(disabled) > 0 {
			if len(enabled) > 0 {
				plan = append(plan, PageRowGap{})
			}
			plan = append(plan, PageRowHeading{Value: s.loc.T("Disabled")})
			for _, index := range disabled {
				plan = append(plan, PageRowSetting{Value: index})
			}
		}
		return plan
	}
	if len(path) > 0 {
		plan := make([]PageRow, len(paths))
		for index := range paths {
			plan[index] = PageRowSetting{Value: index}
		}
		return plan
	}
	var plan []PageRow
	var group l10n.Text
	grouped := false
	for index, child := range paths {
		key := ""
		if len(child) > 0 {
			key = child[len(child)-1]
		}
		heading := rootGroup(key)
		if !grouped || group != heading {
			if grouped {
				plan = append(plan, PageRowGap{})
			}
			plan = append(plan, PageRowHeading{Value: s.loc.T(heading)})
			group, grouped = heading, true
		}
		plan = append(plan, PageRowSetting{Value: index})
	}
	return plan
}

// profileDisabled reports whether a profile draft entry is explicitly disabled.
func profileDisabled(entry any) bool {
	enabled, ok := settingsBool(settingsGet(entry, "enabled"))
	return ok && !enabled
}

// rootGroup is the group heading a first-page row belongs under.
func rootGroup(key string) l10n.Text {
	for _, group := range RootGroups {
		if slices.Contains(group.Keys, key) {
			return group.Heading
		}
	}
	return "Other"
}

// HiddenRootKey: root keys the page never lists: the file's version, the
// settings the synthetic Interface page gathers, the keybindings, and the
// deprecated stopped-session flag that Advanced now owns.
func HiddenRootKey(key string) bool {
	switch key {
	case "version", "advanced", "language", "sessions_side", "spinner", "theme", "keys",
		"_subagent_options", "_reviewer_options", "_review_action_reason":
		return true
	}
	return false
}

func VisibleKeys(path []string, value any) []string {
	if len(path) == 0 {
		object, isObject := settingsObject(value)
		// `interface` is synthetic and `advanced` is always offered, so both
		// are listed whether or not the draft stores a key for them.
		present := func(key string) bool {
			if key == "interface" || key == "advanced" {
				return true
			}
			if !isObject {
				return false
			}
			_, found := object.Get(key)
			return found
		}
		var keys []string
		for _, group := range RootGroups {
			for _, key := range group.Keys {
				if present(key) {
					keys = append(keys, key)
				}
			}
		}
		if isObject {
			var ungrouped []string
			for _, key := range object.Keys() {
				if !HiddenRootKey(key) && !slices.Contains(keys, key) {
					ungrouped = append(ungrouped, key)
				}
			}
			keys = append(keys, ungrouped...)
		}
		return keys
	}
	if slices.Equal(path, []string{"interface"}) {
		return []string{"prefix", "language", "sessions_side", "spinner", "theme"}
	}
	switch typed := value.(type) {
	case []any:
		keys := make([]string, len(typed))
		for i := range typed {
			keys[i] = strconv.Itoa(i)
		}
		return keys
	}
	if entries, ok := settingsObject(value); ok {
		var keys []string
		for _, key := range entries.Keys() {
			if key != "version" && !HiddenKey(path, value, key) {
				keys = append(keys, key)
			}
		}
		if slices.Equal(path, []string{"profiles"}) {
			var enabled, disabled []string
			for _, key := range keys {
				if profileDisabled(settingsGet(value, key)) {
					disabled = append(disabled, key)
				} else {
					enabled = append(enabled, key)
				}
			}
			keys = append(enabled, disabled...)
		}
		return keys
	}
	return nil
}

// VisiblePaths is the full setting paths shown on a page. Most pages list
// each visible child; the global subagent page presents task model and
// effort fields inline.
func VisiblePaths(path []string, value any) [][]string {
	keys := VisibleKeys(path, value)
	if slices.Equal(path, []string{"subagents"}) {
		fields := [][]string{
			{"subagents", "max_concurrent"},
			{"subagents", "primary"},
			{"subagents", "straightforward"},
			{"subagents", "subtle"},
			{"subagents", "oracle"},
			{"subagents", "oracle_mode"},
		}
		for _, child := range VisibleKeys(path, value) {
			switch child {
			case "max_concurrent", "primary", "straightforward", "subtle", "oracle", "oracle_mode":
				continue
			}
			fields = append(fields, []string{"subagents", child})
		}
		return fields
	}
	paths := make([][]string, len(keys))
	for i, key := range keys {
		paths[i] = append(slices.Clone(path), key)
	}
	return paths
}

// RowPage is the page that owns the row for a full setting path.
func RowPage(path []string) []string {
	if len(path) == 0 {
		return []string{}
	}
	return path[:len(path)-1]
}

// HiddenKey: settings that exist in the stored shape but have no meaning on
// this entry, so showing them would invite a value that does nothing.
func HiddenKey(path []string, value any, key string) bool {
	if key == "_subagent_options" || key == "_reviewer_options" || key == "_keep_s3_ec2" {
		return true
	}
	switch {
	case key == "harness" && modelRowPath(path):
		return true
	// A legacy per-profile table, read but never saved: not a setting.
	// Fields of other profile kinds never appear: each kind's defaults list
	// only its own (Defaults).
	case settingsPathIs(path, "profiles", "*") && (key == "subagents" || key == "muse_auto_review"):
		return true
	// Internal inference consent is shown only where the harness can actually
	// serve that purpose.
	case settingsPathIs(path, "profiles", "*") &&
		(key == "allow_internal_guardian" || key == "allow_internal_compaction" ||
			key == "allow_internal_utility" || key == "utility_model"):
		kind, ok := settingsString(settingsGet(value, "kind"))
		if !ok {
			return true
		}
		harness := core.HarnessKind(kind)
		switch key {
		case "allow_internal_guardian":
			return !harness.SupportsInternalUse(core.InternalUseGuardian)
		case "allow_internal_compaction":
			return !harness.SupportsInternalUse(core.InternalUseCompaction)
		case "allow_internal_utility":
			return !harness.SupportsInternalUse(core.InternalUseUtility)
		case "utility_model":
			return !harness.SupportsUtilityModel()
		}
	// The Fastino key belongs to the hosted proxy; the address, model and key
	// to a provider of the user's own.
	case settingsPathIs(path, "jev"):
		provider, _ := settingsString(settingsGet(value, "provider"))
		own := core.JevProvider(provider).IsOwn()
		switch key {
		case "fastino_key":
			return own
		case "endpoint", "model", "api_key":
			return !own
		}
	// This machine is always this machine; its type is not a choice.
	case settingsPathIs(path, "machines", core.LocalMachineID):
		return key == "kind"
	// Present only while reviewers still have to be chosen automatically: it
	// is not a setting. Review is on exactly when reviewers exist.
	case settingsPathIs(path, "review"):
		return key == "trigger"
	case settingsPathIs(path, "targets", "*") && key == "memory_hard_limit":
		kind, ok := settingsString(settingsGet(value, "kind"))
		if !ok {
			return true
		}
		_, offered := targetMemoryHardLimitDefault(kind)
		return !offered
	case settingsPathIs(path, "targets", "*") && (key == "keep_s3" || key == "keep_bucket"):
		enabled, _ := settingsBool(settingsGet(value, "_keep_s3_ec2"))
		return !enabled
	// Approvals are a remote-machine setting: a bare runtime here always uses
	// the configured approvals.
	case settingsPathIs(path, "targets", "*"):
		machine, ok := settingsString(settingsGet(value, "machine"))
		if !ok {
			machine = core.LocalMachineID
		}
		return key == "permissions" && machine == core.LocalMachineID
	}
	return false
}

// IsCollection is whether path lists entries the user named rather than
// fixed settings.
func IsCollection(path []string, value any) bool {
	if _, isArray := value.([]any); isArray {
		return true
	}
	if len(path) == 1 {
		switch path[0] {
		case "profiles", "machines", "targets", "bundles":
			return true
		}
	}
	return settingsPathIs(path, "mcp", "servers") || IsEnvironment(path)
}

// IsEnvironment is whether path is an environment map: a profile's or
// runtime's `environment`, or an MCP server's `env`.
func IsEnvironment(path []string) bool {
	return (len(path) > 0 && path[len(path)-1] == "environment") ||
		settingsPathIs(path, "mcp", "servers", "*", "env")
}

// RowLabel is the name a row carries on the page path. value nil is Rust's
// None (a JSON null value reads the same here).
//
// The label table is keyed by the last segment of a path, so a name the user
// chose must never be looked up in it: a machine called `local` is that
// machine, not the "Local repository directory" setting that shares the key.
func RowLabel(path []string, parent any, key string, value any) string {
	return settingsHere().RowLabel(path, parent, key, value)
}

// RowLabel is RowLabel in s's language.
func (s SettingsText) RowLabel(path []string, parent any, key string, value any) string {
	if _, isArray := parent.([]any); isArray {
		if id, ok := settingsString(settingsGet(value, "id")); ok {
			return id
		}
		index, err := parseRustUint64(key)
		if err != nil {
			index = 0
		}
		return s.loc.F("Item %d", index+1)
	}
	if IsCollection(path, parent) {
		return key
	}
	return s.FieldLabel(append(slices.Clone(path), key))
}

// Breadcrumb is the trail of page names above path, starting at the first
// page.
//
// Each segment is named the way the page above it names its rows, so a name
// the user chose is shown as they wrote it and only schema keys reach the
// label table: a machine called `local` is that machine, not the "Local
// repository directory" setting that shares the key.
func Breadcrumb(path []string, draft any) string {
	return strings.Join(settingsHere().BreadcrumbSegments(path, draft), " › ")
}

// BreadcrumbSegments is Breadcrumb as separate names: the first page's, then
// one per key of path.
func BreadcrumbSegments(path []string, draft any) []string {
	return settingsHere().BreadcrumbSegments(path, draft)
}

// BreadcrumbSegments is BreadcrumbSegments in s's language.
func (s SettingsText) BreadcrumbSegments(path []string, draft any) []string {
	segments := []string{s.loc.T("Settings")}
	parent := []string{}
	for _, key := range path {
		child := append(slices.Clone(parent), key)
		if value, found := settingsPointer(draft, Pointer(parent)); found {
			childValue, _ := settingsPointer(draft, Pointer(child))
			segments = append(segments, s.RowLabel(parent, value, key, childValue))
		} else {
			segments = append(segments, s.Label(key))
		}
		parent = child
	}
	return segments
}

// MachineBuildCacheSummary is a machine's build cache policy as configured.
// What the host actually resolves an unset value to is only known once a
// surface inspects it.
func MachineBuildCacheSummary(path []string, value any) (string, bool) {
	return settingsHere().MachineBuildCacheSummary(path, value)
}

// MachineBuildCacheSummary is MachineBuildCacheSummary in s's language.
func (s SettingsText) MachineBuildCacheSummary(path []string, value any) (string, bool) {
	if !settingsPathIs(path, "machines", "*", "build_cache") {
		return "", false
	}
	enabled := s.loc.T("Enabled by default")
	if flag, ok := settingsBool(settingsGet(value, "enabled")); ok {
		if flag {
			enabled = s.loc.T("Enabled")
		} else {
			enabled = s.loc.T("Disabled")
		}
	}
	budget := s.loc.T("automatic budget")
	if size, ok := settingsString(settingsGet(value, "max_total_size")); ok {
		budget = s.loc.F("%s GB budget", BuildCacheGigabytesLabel(size))
	}
	return enabled + " · " + budget, true
}

// ContentsSummary is how much the page at path holds, counted the way the
// page lists it: hidden keys are left out, and synthetic pages such as
// `interface` count the rows they show.
func ContentsSummary(path []string, value any) (string, bool) {
	return settingsHere().ContentsSummary(path, value)
}

// ContentsSummary is ContentsSummary in s's language.
func (s SettingsText) ContentsSummary(path []string, value any) (string, bool) {
	count := len(VisiblePaths(path, value))
	switch value.(type) {
	case []any:
		return s.loc.Count(int64(count), "%d entry", "%d entries", count), true
	}
	if settingsIsObject(value) {
		return s.loc.Count(int64(count), "%d setting", "%d settings", count), true
	}
	return "", false
}

// RowKind is how a row of a settings page is edited.
//
//sumtype:decl
type RowKind interface {
	isRowKind()
}

// RowKindPage opens a page of its own.
type RowKindPage struct{}

type RowKindCheckbox struct{}

// RowKindChoices is one of these values; nil (JSON null) means unset.
type RowKindChoices struct{ Value []any }

// RowKindField is text, a number or a path, typed.
type RowKindField struct{}

func (RowKindPage) isRowKind()     {}
func (RowKindCheckbox) isRowKind() {}
func (RowKindChoices) isRowKind()  {}
func (RowKindField) isRowKind()    {}

// RowKindOf is Rust's row_kind (renamed: the RowKind type keeps the name):
// how the row at path on the page page is edited. A collection page lists
// entries, and every entry opens its own page, even one that holds a single
// value.
func RowKindOf(draft any, page []string, path []string) RowKind {
	result, ok := TryRowKindOf(draft, page, path)
	if !ok {
		panic("a listed setting exists")
	}
	return result
}

func TryRowKindOf(draft any, page []string, path []string) (RowKind, bool) {
	value, found := settingsPointer(draft, Pointer(path))
	if !found || len(path) == 0 {
		return nil, false
	}
	if isJevKey(path) {
		return RowKindField{}, true
	}
	current, pageFound := settingsPointer(draft, Pointer(page))
	collection := pageFound && IsCollection(page, current)
	if settingsIsObject(value) || settingsIsArray(value) || collection {
		return RowKindPage{}, true
	}
	var choices []any
	if IsBuildCacheField(path, "enabled") {
		choices = []any{nil, true, false}
	} else {
		choices = Choices(StoragePath(path), draft)
	}
	parent := path[:len(path)-1]
	parentValue, found := settingsPointer(draft, Pointer(parent))
	if !found {
		return nil, false
	}
	defaults := Defaults(StoragePath(parent), parentValue)
	if len(choices) > 0 && settingsHasNull(defaults, path[len(path)-1]) && !settingsContains(choices, nil) {
		choices = append([]any{nil}, choices...)
	}
	switch {
	case len(choices) > 0:
		return RowKindChoices{Value: choices}, true
	case isBool(value):
		return RowKindCheckbox{}, true
	}
	return RowKindField{}, true
}

func isBool(value any) bool { _, ok := value.(bool); return ok }

// settingsHasNull is `value.get(key).is_some_and(Value::is_null)`: the
// object has the member and it is null.
func settingsHasNull(value any, key string) bool {
	object, ok := value.(interface{ Get(string) (any, bool) })
	if !ok {
		return false
	}
	member, found := object.Get(key)
	return found && member == nil
}

// isJevKey is whether path is one of the classifier's keys: a value that is
// typed and hidden like an environment entry, alone on its own page.
func isJevKey(path []string) bool {
	return slices.Equal(path, []string{"jev", "fastino_key"}) || slices.Equal(path, []string{"jev", "api_key"})
}
