// Port of mj-client/src/settings/schema.rs.

// Editable defaults and labels for every field in the user configuration.

package client

import (
	"encoding/json"
	"fmt"
	"math"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// SettingsText is the settings model's words in one language: the labels,
// help, summaries and refusals of a settings page. The terminal draws its own
// Settings in its process's language through the package functions, which
// use settingsHere. The daemon draws a browser's page in that browser's
// language (SettingsIn(l10n.For(language))), because the daemon's own
// language is not the browser's.
type SettingsText struct{ loc l10n.Localizer }

// SettingsIn is the settings model's words in loc's language.
func SettingsIn(loc l10n.Localizer) SettingsText { return SettingsText{loc: loc} }

// Localizer is the translator of s's language, for text a surface adds to
// a page.
func (s SettingsText) Localizer() l10n.Localizer { return s.loc }

// settingsHere is the settings model's words in this process's language.
func settingsHere() SettingsText { return SettingsIn(l10n.Current()) }

// settingsTasks is the sub-agent categories, in the order a page lists them.
var settingsTasks = []string{"primary", "straightforward", "subtle", "oracle"}

func isSettingsTask(task string) bool { return slices.Contains(settingsTasks, task) }

// Defaults is the fields the section at path always has, with their default
// values, for the stored value there (a jsonvalue.Object).
func Defaults(path []string, value any) any {
	key := ""
	if len(path) > 0 {
		key = path[len(path)-1]
	}
	first := ""
	if len(path) > 0 {
		first = path[0]
	}
	kindOr := func(fallback string) string {
		if kind, ok := settingsString(settingsGet(value, "kind")); ok {
			return kind
		}
		return fallback
	}
	switch {
	case first == "":
		return jsonvalue.Object{
			{Key: "language", Value: "auto"},
			{Key: "sessions_side", Value: "left"},
			{Key: "spinner", Value: "scan"},
			{Key: "theme", Value: "midnight"},
			{Key: "advanced", Value: jsonvalue.Object{}},
			{Key: "notify", Value: jsonvalue.Object{}},
			{Key: "phone", Value: jsonvalue.Object{}},
			{Key: "review", Value: jsonvalue.Object{}},
			{Key: "github", Value: jsonvalue.Object{}},
			{Key: "guardian", Value: jsonvalue.Object{}},
			{Key: "jev", Value: jsonvalue.Object{}},
			{Key: "telemetry", Value: jsonvalue.Object{}},
			{Key: "daemon", Value: jsonvalue.Object{}},
			{Key: "sessionwiki", Value: jsonvalue.Object{}},
			{Key: "subagents", Value: jsonvalue.Object{}},
			{Key: "keys", Value: jsonvalue.Object{{Key: "prefix", Value: core.DefaultPrefix}}},
			{Key: "profiles", Value: jsonvalue.Object{}},
			{Key: "machines", Value: jsonvalue.Object{}},
			{Key: "targets", Value: jsonvalue.Object{}},
			{Key: "bundles", Value: jsonvalue.Object{}},
			{Key: "mcp", Value: jsonvalue.Object{{Key: "servers", Value: jsonvalue.Object{}}}},
		}
	case first == "guardian" && len(path) == 1:
		g := core.DefaultGuardianConfig()
		return jsonvalue.Object{
			{Key: "enabled", Value: g.Enabled},
			{Key: "local_classifier", Value: g.LocalClassifier},
			{Key: "use_gpu", Value: g.UseGPU},
			{Key: "gpu_device", Value: nil},
			{Key: "container_permissions", Value: string(g.ContainerPermissions)},
		}
	case first == "phone":
		return jsonvalue.Object{
			{Key: "enabled", Value: true},
			{Key: "bind", Value: core.DefaultPhoneConfig().Bind},
			{Key: "tailscale_detect", Value: true},
			{Key: "tls_cert", Value: nil},
			{Key: "tls_key", Value: nil},
		}
	case first == "advanced":
		return jsonvalue.Object{
			{Key: "detailed_activity_clocks", Value: false},
			{Key: "session_order", Value: "project"},
			{Key: "symbols", Value: nil},
			{Key: "tool_output", Value: "grouped"},
			{Key: "tool_output_lines", Value: uint64(core.DefaultToolOutputLines)},
			{Key: "auto_afk_minutes", Value: uint64(0)},
			{Key: "idle_park_after_minutes", Value: nil},
		}
	case first == "notify":
		return jsonvalue.Object{
			{Key: "mode", Value: "terminal"},
			{Key: "bell", Value: true},
			{Key: "delay_seconds", Value: uint64(2)},
			{Key: "title", Value: true},
		}
	// Only the section itself: its reviewer entries are SubagentChoice
	// tables, which reject unknown keys.
	case first == "review" && len(path) == 1:
		return jsonvalue.Object{}
	case first == "github" && len(path) == 1:
		return jsonvalue.Object{{Key: "watch", Value: jsonvalue.Object{}}}
	case first == "github" && key == "watch":
		watch := core.DefaultGithubWatchConfig()
		return jsonvalue.Object{
			{Key: "enabled", Value: watch.Enabled},
			{Key: "interval_seconds", Value: watch.IntervalSeconds},
			{Key: "api_base", Value: watch.APIBase},
		}
	case first == "telemetry" && len(path) == 1:
		return jsonvalue.Object{{Key: "enabled", Value: core.DefaultTelemetryEnabled}}
	case first == "jev" && len(path) == 1:
		return jsonvalue.Object{
			{Key: "enabled", Value: true},
			{Key: "provider", Value: string(core.JevProviderHosted)},
			{Key: "fastino_key", Value: nil},
			{Key: "endpoint", Value: nil},
			{Key: "model", Value: nil},
			{Key: "api_key", Value: nil},
		}
	case first == "daemon":
		return jsonvalue.Object{{Key: "runtime", Value: "host"}, {Key: "image", Value: nil}, {Key: "mounts", Value: []any{}}}
	case first == "sessionwiki":
		return jsonvalue.Object{{Key: "archive_after_days", Value: nil}}
	case first == "subagents" && len(path) == 1:
		return jsonvalue.Object{
			{Key: "max_concurrent", Value: uint64(core.DefaultSubagentConfig().MaxConcurrent)},
			{Key: "oracle_mode", Value: "balance"},
			{Key: "primary", Value: []any{}},
			{Key: "straightforward", Value: []any{}},
			{Key: "subtle", Value: []any{}},
			{Key: "oracle", Value: []any{}},
		}
	case first == "subagents" && len(path) == 3 && isSettingsTask(path[1]):
		return jsonvalue.Object{{Key: "harness", Value: nil}, {Key: "model", Value: ""}, {Key: "effort", Value: nil}}
	case first == "profiles" && len(path) == 2:
		return profileDefaults(kindOr("codex"))
	case first == "machines" && len(path) == 2:
		return machineDefaults(kindOr("ssh"))
	// The build cache is its own page, and the saved file keeps only the
	// fields that are set, so the page needs these defaults in its own
	// right: the machine's arm above never sees a section that is already
	// there.
	case first == "machines" && len(path) == 3 && key == "build_cache":
		return buildCacheDefaults()
	case first == "machines" && len(path) == 4 && key == "scheduler":
		return schedulerDefaults()
	case first == "targets" && len(path) == 2:
		return targetDefaults(kindOr("podman"))
	case first == "targets" && key == "workspace_storage":
		if kind, _ := settingsString(settingsGet(value, "kind")); kind == "host-helper" {
			return jsonvalue.Object{{Key: "kind", Value: "host-helper"}, {Key: "root", Value: ""}, {Key: "helper", Value: []any{}}}
		}
		return jsonvalue.Object{{Key: "kind", Value: "podman-volume"}}
	case first == "mcp" && len(path) == 1:
		return jsonvalue.Object{{Key: "servers", Value: jsonvalue.Object{}}}
	case first == "mcp" && len(path) == 3:
		return jsonvalue.Object{{Key: "command", Value: ""}, {Key: "args", Value: []any{}}, {Key: "env", Value: jsonvalue.Object{}}}
	case first == "bundles" && len(path) == 2:
		return jsonvalue.Object{{Key: "primary_repo", Value: "main"}, {Key: "cpus", Value: nil}, {Key: "memory", Value: nil}, {Key: "repositories", Value: []any{}}}
	case first == "bundles" && len(path) == 4:
		return RepositoryDefault()
	}
	return jsonvalue.Object{}
}

func RepositoryDefault() any {
	return jsonvalue.Object{
		{Key: "id", Value: "main"},
		{Key: "github", Value: nil},
		{Key: "local", Value: nil},
		{Key: "destination", Value: "main"},
	}
}

func buildCacheDefaults() any {
	return jsonvalue.Object{
		{Key: "enabled", Value: nil},
		{Key: "directory", Value: nil},
		{Key: "tools_directory", Value: nil},
		{Key: "max_total_size", Value: nil},
		{Key: "scheduler", Value: schedulerDefaults()},
	}
}

func schedulerDefaults() any {
	return jsonvalue.Object{{Key: "cpus", Value: nil}, {Key: "memory", Value: nil}}
}

// profileDefaults is the fields one profile kind uses. Profile validation
// rejects another kind's fields, so the editor never offers them.
func profileDefaults(kind string) any {
	fields := jsonvalue.Object{
		{Key: "enabled", Value: true},
		{Key: "kind", Value: kind},
		{Key: "home", Value: ""},
		{Key: "environment", Value: jsonvalue.Object{}},
		{Key: "context_window_bytes", Value: nil},
		{Key: "load_balancing_may_consume_credits", Value: false},
		{Key: "mjolnir_guardian", Value: true},
		{Key: "allow_internal_guardian", Value: false},
		{Key: "allow_internal_compaction", Value: false},
		{Key: "allow_internal_utility", Value: false},
		{Key: "utility_model", Value: nil},
	}
	switch kind {
	case "codex":
		fields.Set("guardian_review_model", nil)
		fields.Set("codex_profile", nil)
	case "claude":
		fields.Set("claude_permission_mode", nil)
	case "antigravity":
		fields.Set("third_party_models", true)
	}
	fields.Set("models", []any{})
	return fields
}

// machineDefaults is the fields one machine kind needs. A machine owns the
// host settings every runtime on it shares, which is why the build cache
// lives here.
func machineDefaults(kind string) any {
	fields := jsonvalue.Object{{Key: "kind", Value: kind}}
	switch kind {
	case "ssh":
		fields.Set("host", "")
		fields.Set("user", nil)
		fields.Set("identity_file", nil)
		fields.Set("extra_args", []any{})
		fields.Set("workspace_prefix", core.DefaultWorkspacePrefix)
		fields.Set("build_cache", buildCacheDefaults())
	default:
		// This machine, which has nothing to connect to.
		fields.Set("build_cache", buildCacheDefaults())
	}
	return fields
}

// targetDefaults is the fields one runtime kind needs. Every runtime names
// the machine it runs on; the host settings are on that machine, not here.
func targetDefaults(kind string) any {
	fields := jsonvalue.Object{
		{Key: "enabled", Value: true},
		{Key: "kind", Value: kind},
		{Key: "machine", Value: core.LocalMachineID},
	}
	if kind == "bare" {
		fields.Set("permissions", nil)
		fields.Set("writable_paths", []any{})
	} else {
		fields.Set("keep_s3", nil)
		fields.Set("keep_bucket", nil)
		fields.Set("image", DefaultImage)
		fields.Set("pull_policy", "auto")
		fields.Set("platform", nil)
		fields.Set("cpus", nil)
		fields.Set("memory", nil)
		fields.Set("environment", jsonvalue.Object{})
		fields.Set("workspace_storage", jsonvalue.Object{{Key: "kind", Value: "podman-volume"}})
	}
	if kind == "podman" || kind == "docker" {
		fields.Set("gpus", nil)
		fields.Set("shm_size", nil)
	}
	if hardLimit, ok := targetMemoryHardLimitDefault(kind); ok {
		fields.Set("memory_hard_limit", hardLimit)
	}
	return fields
}

func targetMemoryHardLimitDefault(kind string) (bool, bool) {
	switch kind {
	case "podman", "docker":
		return false, true
	case "apple-container":
		return true, true
	}
	return false, false
}

// Expand inserts omitted optional fields, preserving all stored values.
//
// The fields a section always has come first, in the order listed above, so
// a page's rows keep their places whichever fields the file stores. Anything
// else, such as the entries of a collection, follows in its stored order.
func Expand(value *any, path *[]string) {
	missing := Defaults(*path, *value)
	switch typed := (*value).(type) {
	case jsonvalue.Object:
		// The stored members move into the expanded object, so a shallow
		// copy is enough.
		stored := append(jsonvalue.Object{}, typed...)
		expanded := jsonvalue.Object{}
		for _, member := range missing.(jsonvalue.Object) {
			if found, ok := stored.Get(member.Key); ok {
				stored.Delete(member.Key)
				expanded.Set(member.Key, found)
			} else {
				expanded.Set(member.Key, settingsClone(member.Value))
			}
		}
		for _, member := range stored {
			expanded.Set(member.Key, member.Value)
		}
		for i := range expanded {
			*path = append(*path, expanded[i].Key)
			Expand(&expanded[i].Value, path)
			*path = (*path)[:len(*path)-1]
		}
		*value = expanded
		if len(*path) == 0 {
			refreshAllKeepS3Targets(value)
		}
	case []any:
		for index := range typed {
			*path = append(*path, strconv.Itoa(index))
			Expand(&typed[index], path)
			*path = (*path)[:len(*path)-1]
		}
	}
}

// WholeNumber is a setting the file stores as a whole number. The form
// edits every value as text, so this is the one place that text becomes a
// number again.
type WholeNumber struct {
	Min uint64
	Max uint64
	// Message is what to say when the text is not a whole number in range.
	Message l10n.Text
	// Defaulted is whether clearing the field removes it, so the setting's
	// own default applies. Otherwise a cleared field is an optional value
	// set to none.
	Defaulted bool
}

// settingsPathIs matches path against pattern, where "*" matches any one
// segment.
func settingsPathIs(path []string, pattern ...string) bool {
	if len(path) != len(pattern) {
		return false
	}
	for i, part := range pattern {
		if part != "*" && part != path[i] {
			return false
		}
	}
	return true
}

// WholeNumberOf is Rust's whole_number (renamed: the WholeNumber type keeps
// the name).
func WholeNumberOf(path []string) (WholeNumber, bool) {
	switch {
	case settingsPathIs(path, "guardian", "gpu_device"):
		return WholeNumber{0, math.MaxInt32, "Enter a whole GPU index from 0 to 2147483647.", false}, true
	case settingsPathIs(path, "notify", "delay_seconds"):
		return WholeNumber{0, math.MaxUint64, "Enter a whole number of seconds.", true}, true
	case settingsPathIs(path, "subagents", "max_concurrent"):
		return WholeNumber{1, 64, "Enter a whole number from 1 to 64.", true}, true
	case settingsPathIs(path, "advanced", "tool_output_lines"):
		return WholeNumber{0, core.MaxToolOutputLines, "Enter a whole number from 0 to 50.", true}, true
	case settingsPathIs(path, "advanced", "auto_afk_minutes"):
		return WholeNumber{0, math.MaxUint32, "Enter a whole number of minutes from 0 to 4294967295.", true}, true
	// Not Defaulted: 0 turns parking off, and a cleared field is stored as
	// absent, which is the default.
	case settingsPathIs(path, "advanced", "idle_park_after_minutes"):
		return WholeNumber{0, math.MaxUint32, "Enter a whole number of minutes from 0 to 4294967295.", false}, true
	case settingsPathIs(path, "sessionwiki", "archive_after_days"):
		return WholeNumber{1, math.MaxUint32, "Enter a whole number of days, at least 1. Clear the field to keep every session.", false}, true
	case settingsPathIs(path, "profiles", "*", "context_window_bytes"):
		return WholeNumber{0, math.MaxUint64, "Enter a whole number of bytes.", false}, true
	case settingsPathIs(path, "machines", "*", "build_cache", "scheduler", "cpus"):
		return WholeNumber{1, math.MaxInt64, "Enter a positive whole number of concurrent compile permits.", true}, true
	}
	return WholeNumber{}, false
}

// ParseWholeNumber converts the text typed into a whole-number field. Blank
// means unset (nil).
func (s SettingsText) ParseWholeNumber(number WholeNumber, text string) (any, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil, nil
	}
	value, err := parseRustUint64(text)
	if err != nil || value < number.Min || value > number.Max {
		return nil, settingsError(s.loc.T(number.Message))
	}
	return value, nil
}

// settingsError is a Result<_, String> failure: the error's text is the
// string.
type settingsError string

func (e settingsError) Error() string { return string(e) }

// IsBuildCacheField is whether a full path names the given field of a
// machine's build cache.
func IsBuildCacheField(path []string, field string) bool {
	return len(path) == 4 && path[0] == "machines" && path[2] == "build_cache" && path[3] == field
}

func IsBuildCacheBudget(path []string) bool {
	return IsBuildCacheField(path, "max_total_size")
}

// IsLocalRuntime is whether the runtime target runs on this machine, which
// is what decides the settings the screen can resolve without asking another
// host.
func IsLocalRuntime(draft any, target string) bool {
	machine, ok := settingsString(settingsPath(draft, "targets", target, "machine"))
	if !ok {
		machine = core.LocalMachineID
	}
	return machine == core.LocalMachineID
}

var settingsLabels = map[string]l10n.Text{
	"interface":                          "Interface",
	"prefix":                             "Prefix key",
	"language":                           "Language",
	"sessions_side":                      "Session sidebar position",
	"spinner":                            "Activity animation",
	"advanced":                           "Advanced",
	"detailed_activity_clocks":           "Detailed activity clocks",
	"session_order":                      "Session order",
	"symbols":                            "Symbols",
	"tool_output":                        "Tool calls",
	"tool_output_lines":                  "Tool output lines",
	"auto_afk_minutes":                   "Auto-AFK after (minutes)",
	"idle_park_after_minutes":            "Park sessions after (minutes)",
	"notify":                             "Notifications",
	"mode":                               "Notify through",
	"bell":                               "Ring the terminal bell",
	"delay_seconds":                      "Delay before notifying (seconds)",
	"title":                              "Show counts in the terminal title",
	"theme":                              "Theme",
	"phone":                              "Web Access",
	"review":                             "Code Review",
	"watch":                              "Watcher",
	"jev":                                "Jev classifier",
	"telemetry":                          "Telemetry",
	"fastino_key":                        "Fastino key",
	"daemon":                             "Daemon",
	"mounts":                             "Extra host directories",
	"runtime":                            "Run in",
	"sessionwiki":                        "Session History",
	"archive_after_days":                 "Archive after (days)",
	"subagents":                          "Sub-agents",
	"primary":                            "Primary and orchestrator",
	"straightforward":                    "Straightforward",
	"subtle":                             "Subtle",
	"oracle":                             "Oracle",
	"build_cache":                        "Build caches",
	"scheduler":                          "Compile scheduling",
	"directory":                          "Cache directory",
	"max_total_size":                     "Total cache budget (GB)",
	"max_concurrent":                     "Maximum concurrent children",
	"oracle_mode":                        "Oracle mode",
	"profiles":                           "Agent Profiles",
	"machines":                           "Machines",
	"targets":                            "Runtimes",
	"machine":                            "Machine",
	"bundles":                            "Projects",
	"enabled":                            "Enabled",
	"trigger":                            "Trigger",
	"profile":                            "Agent profile",
	"kind":                               "Type",
	"home":                               "Account directory",
	"environment":                        "Environment variables",
	"context_window_bytes":               "Context budget (bytes)",
	"guardian_review_model":              "Guardian review model",
	"codex_profile":                      "Codex profile",
	"claude_permission_mode":             "Claude permission mode",
	"mjolnir_guardian":                   "Mjolnir guardian",
	"allow_internal_guardian":            "Use for permission reviews",
	"allow_internal_compaction":          "Use for handoff summaries",
	"allow_internal_utility":             "Use for other utility work",
	"utility_model":                      "Utility model",
	"load_balancing_may_consume_credits": "Load balancing may consume credits",
	"third_party_models":                 "Offer Claude and GPT models",
	"models":                             "Offered models",
	"bind":                               "Listen address and port",
	"tailscale_detect":                   "Detect Tailscale",
	"tls_cert":                           "TLS certificate file",
	"tls_key":                            "TLS private key file",
	"model":                              "Model",
	"effort":                             "Effort",
	"image":                              "Container image",
	"pull_policy":                        "Download image policy",
	"platform":                           "CPU platform",
	"cpus":                               "CPU limit",
	"memory":                             "Memory limit",
	"workspace_storage":                  "Workspace storage",
	"memory_hard_limit":                  "Enforce host RAM budget",
	"keep_s3":                            "Sync keep files to S3",
	"keep_bucket":                        "S3 keep bucket",
	"gpus":                               "GPUs",
	"shm_size":                           "Shared memory (/dev/shm)",
	"host":                               "SSH host",
	"user":                               "SSH username",
	"ssh_user":                           "SSH username",
	"identity_file":                      "SSH key file",
	"extra_args":                         "SSH arguments",
	"ssh_args":                           "SSH arguments",
	"permissions":                        "Agent permissions",
	"writable_paths":                     "Writable directories",
	"workspace_prefix":                   "Workspace directory for bare runtimes",
	"aws_profile":                        "AWS account profile",
	"region":                             "AWS region",
	"launch_template":                    "EC2 launch template",
	"launch_template_version":            "Template version",
	"address_source":                     "Connect using",
	"primary_repo":                       "Main repository",
	"repositories":                       "Repositories",
	"id":                                 "Name",
	"github":                             "Git URL or GitHub owner/repository",
	"guardian":                           "Guardian",
	"local_classifier":                   "Local classifier",
	"local":                              "Local repository directory",
	"destination":                        "Checkout folder",
	"tools_directory":                    "Native tool cache directory",
	"root":                               "Storage directory",
	"helper":                             "Storage helper command",
}

func Label(key string) string { return settingsHere().Label(key) }

// Label is the name of the setting key wherever it appears.
func (s SettingsText) Label(key string) string {
	if label, ok := settingsLabels[key]; ok {
		return s.loc.T(label)
	}
	return key
}

func FieldLabel(path []string) string { return settingsHere().FieldLabel(path) }

// FieldLabel is the name of the setting at path: Label, except where one key
// means something else in one place.
func (s SettingsText) FieldLabel(path []string) string {
	switch {
	case settingsPathIs(path, "github"):
		return s.loc.T("GitHub events")
	case settingsPathIs(path, "guardian", "use_gpu"):
		return s.loc.T("Use GPU for local classifier")
	case settingsPathIs(path, "guardian", "gpu_device"):
		return s.loc.T("GPU device")
	case settingsPathIs(path, "guardian", "container_permissions"):
		return s.loc.T("Containerized sessions")
	case settingsPathIs(path, "jev", "provider"):
		return s.loc.T("Provider")
	case settingsPathIs(path, "jev", "endpoint"):
		return s.loc.T("Endpoint")
	case settingsPathIs(path, "jev", "api_key"):
		return s.loc.T("API key")
	case settingsPathIs(path, "machines", "*", "build_cache", "scheduler", "cpus"):
		return s.loc.T("Concurrent compile permits")
	case settingsPathIs(path, "machines", "*", "build_cache", "scheduler", "memory"):
		return s.loc.T("Compile admission budget")
	case settingsPathIs(path, "bundles", "*", "cpus"):
		return s.loc.T("Default CPUs")
	case settingsPathIs(path, "bundles", "*", "memory"):
		return s.loc.T("Default memory")
	case settingsPathIs(path, "mcp"):
		return s.loc.T("MCP Servers")
	case settingsPathIs(path, "mcp", "servers"):
		return s.loc.T("Servers")
	case settingsPathIs(path, "mcp", "servers", "*", "command"):
		return s.loc.T("Command")
	case settingsPathIs(path, "mcp", "servers", "*", "args"):
		return s.loc.T("Arguments")
	case settingsPathIs(path, "mcp", "servers", "*", "env"):
		return s.loc.T("Environment variables")
	}
	last := ""
	if len(path) > 0 {
		last = path[len(path)-1]
	}
	return s.Label(last)
}

// SubagentOptionsPath is the `(_subagent_options task, index)` lookup key
// for a sub-agent array row.
func SubagentOptionsPath(path []string) (task, index string, ok bool) {
	if len(path) >= 3 && path[0] == "subagents" && isSettingsTask(path[1]) {
		return path[1], path[2], true
	}
	return "", "", false
}

// NullLabel is what an empty (JSON null) value means for this setting: the
// effect the value actually has, never a placeholder. A value the runtime
// resolves from the host is filled in by the caller through `value_summary`'s
// `automatic` argument instead, because only the dialog can measure it.
func NullLabel(path []string, draft any) string { return settingsHere().NullLabel(path, draft) }

// NullLabel is NullLabel in s's language.
func (s SettingsText) NullLabel(path []string, draft any) string {
	switch {
	case settingsPathIs(path, "targets", "*", "keep_s3"):
		return s.loc.T("Automatic (on for Spot)")
	case settingsPathIs(path, "targets", "*", "keep_bucket"):
		return s.loc.T("Default (mj-keep-<account>-<region>)")

	case settingsPathIs(path, "guardian", "gpu_device"):
		return s.loc.F("%d (default)", 0)
	case settingsPathIs(path, "subagents", "*", "*", "model"):
		return s.loc.Tc("model", "None")
	case settingsPathIs(path, "machines", "*", "build_cache", "tools_directory"):
		return s.loc.F("%s on the machine", "~/.cache/mjolnir/build")
	case settingsPathIs(path, "machines", "*", "build_cache", "scheduler", "cpus"):
		return s.loc.T("Available logical CPUs")
	case settingsPathIs(path, "machines", "*", "build_cache", "scheduler", "memory"):
		return s.loc.F("%d%% of host memory", 85)
	// An empty archive window never archives; there is no hidden number.
	case settingsPathIs(path, "sessionwiki", "archive_after_days"):
		return s.loc.T("Never")
	case settingsPathIs(path, "jev", "fastino_key"):
		return s.loc.T("Shared proxy key")
	case settingsPathIs(path, "jev", "endpoint"):
		if jevProviderOf(draft) == core.JevProviderOpenAI {
			return core.OpenAIDecisionsEndpoint
		}
		return s.loc.T("Required")
	case settingsPathIs(path, "jev", "model"):
		if jevProviderOf(draft) == core.JevProviderOpenAI {
			return core.OpenAIDecisionsModel
		}
		return s.loc.T("Required")
	case settingsPathIs(path, "jev", "api_key"):
		if jevProviderOf(draft) == core.JevProviderOpenAI {
			return s.loc.T("Required")
		}
		return s.loc.Tc("key", "None")
	// A cleared number takes the setting's own default.
	case settingsPathIs(path, "notify", "delay_seconds"):
		return s.loc.F("%d (default)", core.DefaultNotifyConfig().DelaySeconds)
	case settingsPathIs(path, "subagents", "*", "*", "effort") && isSettingsTask(path[1]):
		if wiretypes.SettingsEqual(settingsPath(draft, "_subagent_options", path[1], path[2], EffortsPending), true) {
			return s.loc.T("Discovering efforts…")
		}
		return s.loc.T("Harness default")
	case settingsPathIs(path, "subagents", "max_concurrent"):
		return s.loc.F("%d (default)", core.DefaultSubagentConfig().MaxConcurrent)
	case settingsPathIs(path, "advanced", "tool_output_lines"):
		return s.loc.F("%d (default)", core.DefaultToolOutputLines)
	case settingsPathIs(path, "advanced", "auto_afk_minutes"):
		return s.loc.F("%d (disabled)", 0)
	case settingsPathIs(path, "advanced", "idle_park_after_minutes"):
		limit, _ := (core.AdvancedConfig{}).IdleParkLimit()
		return s.loc.F("%d (default)", int(limit.Minutes()))
	// Unset symbols follow the terminal: ASCII on the Linux console or
	// without a UTF-8 locale, Unicode otherwise.
	case settingsPathIs(path, "advanced", "symbols"):
		return s.loc.T("Follows the terminal")
	// The backend emits no CPU or memory flag, so the container competes
	// for the whole machine.
	case settingsPathIs(path, "targets", "*", "cpus"), settingsPathIs(path, "targets", "*", "memory"):
		return s.loc.T("No limit")
	// An unset bundle size falls through to the target's configured size,
	// then the remembered host size, then the baseline.
	case settingsPathIs(path, "bundles", "*", "cpus"), settingsPathIs(path, "bundles", "*", "memory"):
		return s.loc.T("Target default")
	case settingsPathIs(path, "targets", "*", "platform"):
		// A runtime on this machine runs this machine's architecture; one on
		// another machine runs whatever that host is, which setup cannot
		// know.
		if IsLocalRuntime(draft, path[1]) {
			return s.loc.F("Engine default (%s)", rustArch())
		}
		return s.loc.T("Engine default")
	// A bare runtime on an SSH machine takes the guardian default.
	case settingsPathIs(path, "targets", "*", "permissions"):
		return s.loc.T("Ask for approvals")
	case settingsPathIs(path, "machines", "*", "user"):
		return s.loc.T("From ~/.ssh/config, else current user")
	case settingsPathIs(path, "machines", "*", "identity_file"):
		return s.loc.T("OpenSSH default keys")
	case settingsPathIs(path, "machines", "*", "aws_profile"):
		return s.loc.T("AWS default profile")
	// EC2's own name for the default launch template version.
	case settingsPathIs(path, "machines", "*", "launch_template_version"):
		return "$Default"
	// Until the machine has been inspected, all the screen can say is where
	// the value comes from.
	case settingsPathIs(path, "machines", "*", "build_cache", "*"):
		return s.loc.T("From the machine's own mbx setup")
	case settingsPathIs(path, "phone", "tls_cert"), settingsPathIs(path, "phone", "tls_key"):
		return s.loc.T("None (HTTP only)")
	// A repository needs exactly one of these two, so a blank one is not a
	// default but a choice not yet made.
	case settingsPathIs(path, "bundles", "*", "repositories", "*", "github"),
		settingsPathIs(path, "bundles", "*", "repositories", "*", "local"):
		return s.loc.T("Not set")
	case settingsPathIs(path, "profiles", "*", "context_window_bytes"):
		return fmt.Sprintf("%d (%d KiB)", core.DefaultContextBytes, core.DefaultContextBytes/1024)
	case settingsPathIs(path, "profiles", "*", "guardian_review_model"):
		return core.GuardianReviewNewestFlash
	case settingsPathIs(path, "profiles", "*", "utility_model"):
		return s.loc.T("Automatic (newest Ember for Muse)")
	case settingsPathIs(path, "profiles", "*", "codex_profile"):
		return s.loc.T("None — config.toml only")
	case settingsPathIs(path, "profiles", "*", "claude_permission_mode"):
		return s.loc.T("Auto")
	}
	return s.loc.T("Not set")
}

// rustArch is Rust's std::env::consts::ARCH for this build's architecture.
func rustArch() string {
	switch runtime.GOARCH {
	case "amd64":
		return "x86_64"
	case "arm64":
		return "aarch64"
	case "386":
		return "x86"
	case "arm":
		return "arm"
	case "riscv64":
		return "riscv64"
	case "ppc64le", "ppc64":
		return "powerpc64"
	case "s390x":
		return "s390x"
	case "loong64":
		return "loongarch64"
	}
	return runtime.GOARCH
}

// SectionSummary is what a section of the first page is actually set to.
//
// The first page lists sections rather than values, and a count of what is
// inside one answers no question anyone has: what a reader wants from "Web
// Access" is whether it is on and where it listens. Absent leaves a section
// to the ordinary value summary.
//
// theme names the draft's theme value. What is actually on screen depends
// on the surface: the terminal resolves Auto against its own background and
// honours `NO_COLOR`, which a browser cannot see.
func SectionSummary(key string, draft any, theme func(value, draft any) string) (string, bool) {
	return settingsHere().SectionSummary(key, draft, theme)
}

// SectionSummary is SectionSummary in s's language.
func (s SettingsText) SectionSummary(key string, draft any, theme func(value, draft any) string) (string, bool) {
	section := settingsGet(draft, key)
	switch key {
	case "interface":
		return s.loc.F("%s · sidebar %s", theme(settingsGet(draft, "theme"), draft),
			strings.ToLower(s.ChoiceLabel([]string{"sessions_side"}, settingsGet(draft, "sessions_side"), draft))), true
	case "advanced":
		on := 0
		for _, field := range []string{"detailed_activity_clocks"} {
			if wiretypes.SettingsEqual(settingsGet(section, field), true) {
				on++
			}
		}
		switches := s.loc.T("All off")
		if on > 0 {
			switches = s.loc.Count(int64(on), "%d on", "%d on", on)
		}
		parts := []string{switches}
		if wiretypes.SettingsEqual(settingsGet(section, "session_order"), "priority") {
			parts = append(parts, s.loc.T("priority order"))
		}
		if wiretypes.SettingsEqual(settingsGet(section, "tool_output"), "inline") {
			parts = append(parts, s.loc.T("inline tools"))
		}
		if minutes, ok := settingsU64(settingsGet(section, "auto_afk_minutes")); ok && minutes > 0 {
			parts = append(parts, s.loc.F("auto-AFK after %d min", minutes))
		}
		var parking core.AdvancedConfig
		if minutes, ok := settingsU64(settingsGet(section, "idle_park_after_minutes")); ok {
			parking.IdleParkAfterMinutes = new(uint32(minutes))
		}
		if limit, on := parking.IdleParkLimit(); on {
			parts = append(parts, s.loc.F("parks after %d min", int(limit.Minutes())))
		}
		return strings.Join(parts, " · "), true
	case "notify":
		mode, _ := settingsString(settingsGet(section, "mode"))
		switch mode {
		case "off":
			return s.loc.T("Off"), true
		case "system":
			return s.loc.T("Desktop and terminal"), true
		}
		return s.loc.T("Terminal"), true
	case "profiles", "machines", "targets", "bundles":
		return s.namedEntries(section), true
	case "mcp":
		return s.namedEntries(settingsGet(section, "servers")), true
	case "phone":
		if wiretypes.SettingsEqual(settingsGet(section, "enabled"), false) {
			return s.loc.T("Off"), true
		}
		if bind, ok := settingsString(settingsGet(section, "bind")); ok {
			return s.loc.F("On · %s", bind), true
		}
		return s.loc.T("On"), true
	case "review":
		// Review is on exactly when reviewers are configured. A draft that
		// still has to choose them automatically has no list yet.
		reviewers := 0
		if list, ok := settingsArray(settingsGet(section, "reviewers")); ok {
			reviewers = len(list)
		}
		switch {
		case reviewers > 0:
			return s.loc.Count(int64(reviewers), "Before push · %d reviewer", "Before push · %d reviewers", reviewers), true
		case !settingsHas(section, "reviewers") && wiretypes.SettingsEqual(settingsGet(section, "trigger"), "push"):
			return s.loc.T("Before push · automatic reviewers"), true
		}
		return s.loc.T("Off"), true
	case "github":
		switch {
		case wiretypes.SettingsEqual(settingsPath(section, "watch", "enabled"), false):
			return s.loc.T("Off"), true
		}
		return s.loc.T("On · GitHub activity"), true
	case "guardian":
		switch {
		case wiretypes.SettingsEqual(settingsGet(section, "enabled"), false):
			return s.loc.T("Off"), true
		case wiretypes.SettingsEqual(settingsGet(section, "local_classifier"), false):
			return s.loc.T("On · utility/ACP only"), true
		}
		return s.loc.T("On · local classifier"), true
	case "daemon":
		runtimeName, _ := settingsString(settingsGet(section, "runtime"))
		switch runtimeName {
		case "podman":
			return s.loc.T("Podman container"), true
		case "docker":
			return s.loc.T("Docker container"), true
		}
		return s.loc.T("Host"), true
	case "jev":
		if wiretypes.SettingsEqual(settingsGet(section, "enabled"), false) {
			return s.loc.T("Off · new sessions send nothing"), true
		}
		if jevProviderOf(draft).IsOwn() {
			return s.loc.T("On · sends turn text to your own provider"), true
		}
		return s.loc.T("On · sends turn text for classification"), true
	case "subagents":
		// A cleared limit is the default one, which still applies. The
		// delegation policy is selected when creating or moving a session.
		limit, ok := settingsU64(settingsGet(section, "max_concurrent"))
		if !ok {
			limit = uint64(core.DefaultSubagentConfig().MaxConcurrent)
		}
		return s.loc.F("Up to %d at once", limit), true
	case "sessionwiki":
		if days, ok := settingsU64(settingsGet(section, "archive_after_days")); ok {
			return s.loc.Count(int64(min(days, math.MaxInt64)), "Archives after %d day", "Archives after %d days", days), true
		}
		return s.loc.T("Keeps every session"), true
	}
	return "", false
}

// namedEntries is the entries of a section the user names, listed rather
// than counted. Past three the tail becomes a count, so the column stays one
// line.
func (s SettingsText) namedEntries(value any) string {
	entries, ok := settingsObject(value)
	if !ok || len(entries) == 0 {
		return s.loc.T("None yet")
	}
	names := entries.Keys()
	if len(names) <= 3 {
		return strings.Join(names, ", ")
	}
	return s.loc.F("%s, +%d more", strings.Join(names[:2], ", "), len(names)-2)
}

func ChoiceLabel(path []string, value, draft any) string {
	return settingsHere().ChoiceLabel(path, value, draft)
}

// choiceLabels is how the values settings share read where they are offered.
var choiceLabels = map[string]l10n.Text{
	"native":          "Native",
	"local":           "This machine",
	"ssh":             "SSH host",
	"aws-ec2":         "Amazon EC2",
	"bare":            "Bare checkout",
	"podman":          "Podman",
	"docker":          "Docker",
	"guardian":        "Ask for approvals",
	"yolo":            "Allow all actions",
	"left":            "Left",
	"right":           "Right",
	"grouped":         "Grouped",
	"inline":          "Inline with output",
	"podman-volume":   "Managed volume",
	"container-layer": "Inside the container",
	"host-helper":     "Custom storage helper",
	"public-dns":      "Public DNS name",
	"public-ip":       "Public IP address",
	"private-dns":     "Private DNS name",
	"private-ip":      "Private IP address",
}

// ChoiceLabel is how value reads as the setting at path's current choice.
func (s SettingsText) ChoiceLabel(path []string, value, draft any) string {
	if modelFieldPath(path) {
		return modelSelectionLabel(s.loc, value, draft, path[:len(path)-1])
	}
	if settingsPathIs(path, "targets", "*", "keep_s3") || settingsPathIs(path, "guardian", "gpu_device") || settingsPathIs(path, "guardian", "container_permissions") {
		return s.OptionLabel(path, value, draft)
	}
	text, ok := settingsString(value)
	if !ok {
		if value == nil {
			return s.NullLabel(path, draft)
		}
		return settingsDisplay(value)
	}
	last := ""
	if len(path) > 0 {
		last = path[len(path)-1]
	}
	if _, _, subagent := SubagentOptionsPath(path); text == "" && last == "model" &&
		(subagent || (len(path) == 4 && path[0] == "review" && path[1] == "reviewers")) {
		return s.loc.T("Select a model")
	}
	if settingsPathIs(path, "jev", "provider") {
		switch core.JevProvider(text) {
		case core.JevProviderHosted:
			return s.loc.T("Brokk's hosted proxy (Fastino GLiDE)")
		case core.JevProviderSystemOne:
			return s.loc.T("System One API (Clef, Jev), experimental")
		case core.JevProviderOpenAI:
			return s.loc.T("OpenAI Decisions API, experimental")
		}
	}
	if settingsPathIs(path, "subagents", "oracle_mode") {
		switch text {
		case "balance":
			return s.loc.T("Load balance")
		case "pool":
			return s.loc.T("Pool all oracles")
		}
	}
	// A language is listed under its own name, which is how its speakers
	// look for it; `auto` is also an image pull policy.
	if slices.Equal(StoragePath(path), []string{"language"}) {
		if text == string(core.LanguageChoiceAuto) {
			return s.loc.T("Follow the system")
		}
		return l10n.Language(text).Name()
	}
	// Only the theme field: `auto` is also an image pull policy.
	if slices.Equal(StoragePath(path), []string{"theme"}) {
		encoded, _ := json.Marshal(text)
		if choice, err := core.UnmarshalThemeChoiceJSON(encoded); err == nil {
			return choice.LabelIn(s.loc)
		}
	}
	// A download policy is shown by what it does to this target's own image:
	// `auto` is derived from the image reference, not an alias.
	if settingsPathIs(path, "targets", "*", "pull_policy") {
		var policy core.ImagePullPolicy
		if policy.UnmarshalText([]byte(text)) == nil {
			image, _ := settingsString(settingsPath(draft, "targets", path[1], "image"))
			return policy.DescribeIn(s.loc, image)
		}
	}
	// An agent kind is named once, by the harness itself.
	if len(path) > 0 && path[0] == "profiles" {
		var kind core.HarnessKind
		if kind.UnmarshalText([]byte(text)) == nil {
			return kind.DisplayName()
		}
	}
	// A machine id is shown as the user named it.
	if last == "machine" {
		return text
	}
	if last == "claude_permission_mode" {
		switch text {
		case "auto":
			return s.loc.T("Auto")
		case "accept-edits":
			return s.loc.T("Accept edits")
		case "manual":
			return s.loc.T("Manual")
		}
		return text
	}
	// Named as a choice of its own; the dashboard words the same English
	// inside a phrase, which other languages write in lower case.
	if text == "apple-container" {
		return s.loc.Tc("runtime choice", "Apple container")
	}
	if label, ok := choiceLabels[text]; ok {
		return s.loc.T(label)
	}
	return text
}

// OptionLabel is how one of a setting's offered values reads in its list of
// choices. Unset says what it falls back to, and the build cache switch,
// whose unset value means on, says so.
func OptionLabel(path []string, value, draft any) string {
	return settingsHere().OptionLabel(path, value, draft)
}

// OptionLabel is OptionLabel in s's language.
func (s SettingsText) OptionLabel(path []string, value, draft any) string {
	if modelFieldPath(path) {
		return modelSelectionLabel(s.loc, value, draft, path[:len(path)-1])
	}
	if settingsPathIs(path, "guardian", "gpu_device") {
		if value == nil {
			return s.loc.T("Automatic")
		}
		index, _ := settingsU64(value)
		return s.loc.F("GPU %d (configured)", index)
	}
	if settingsPathIs(path, "guardian", "container_permissions") {
		text, _ := settingsString(value)
		switch text {
		case "yolo":
			return s.loc.T("YOLO (no approvals)")
		case "guardian":
			return s.loc.T("Guardian (native + Wolf)")
		}
		return s.loc.T("Unknown")
	}
	switch {
	case settingsPathIs(path, "targets", "*", "keep_s3"):
		switch value {
		case nil:
			return s.loc.T("Automatic (on for Spot)")
		case true:
			return s.loc.T("On")
		default:
			return s.loc.T("Off")
		}
	case IsBuildCacheField(path, "enabled"):
		switch value {
		case nil:
			return s.loc.T("Default (on)")
		case true:
			return s.loc.T("On")
		}
		return s.loc.T("Off")
	case value == nil && len(path) >= 2 && path[0] == "subagents" && path[len(path)-1] == "model":
		return s.loc.Tc("model", "None")
	case value == nil:
		return s.loc.F("Default (%s)", s.NullLabel(StoragePath(path), draft))
	}
	return s.ChoiceLabel(path, value, draft)
}

// FieldText is the text a typed setting's field holds for value. A build
// cache budget is typed in whole GB, whatever unit the file spells it in.
func FieldText(path []string, value any) string {
	if value == nil {
		return ""
	}
	if size, ok := settingsString(value); ok && IsBuildCacheBudget(path) {
		return BuildCacheGigabytesLabel(size)
	}
	if text, ok := settingsString(value); ok {
		return text
	}
	return settingsDisplay(value)
}

// BuildCacheGigabytesLabel is a size string as the whole number of GB the
// field is measured in, or the string itself when it is not a size at all.
func BuildCacheGigabytesLabel(size string) string {
	if gigabytes, ok := core.BuildCacheSizeGigabytes(size); ok {
		return strconv.FormatUint(gigabytes, 10)
	}
	return size
}

func Choices(path []string, draft any) []any {
	if settingsPathIs(path, "targets", "*", "keep_s3") {
		return []any{nil, true, false}
	}
	if modelFieldPath(path) {
		return ModelSelectionChoices(draft, path[:len(path)-1])
	}
	key := ""
	if len(path) > 0 {
		key = path[len(path)-1]
	}
	if settingsPathIs(path, "guardian", "gpu_device") {
		current := settingsPath(draft, "guardian", "gpu_device")
		if current != nil {
			return []any{nil, current}
		}
		return []any{nil}
	}
	task, index, subagent := SubagentOptionsPath(path)
	reviewer := len(path) == 4 && path[0] == "review" && path[1] == "reviewers"
	brief := settingsPathIs(path, "review", "brief_writer", "effort")
	if (subagent || reviewer || brief) && key == "effort" {
		choices := []any{nil}
		var options any
		switch {
		case subagent:
			options = settingsPath(draft, "_subagent_options", task, index)
		case reviewer:
			options = settingsPath(draft, "_reviewer_options", path[2])
		case brief:
			options = settingsPath(draft, "_reviewer_options", "brief_writer")
		}
		if values, ok := settingsArray(settingsGet(options, "efforts")); ok {
			for _, value := range values {
				if text, ok := settingsString(settingsGet(value, "value")); ok && text != "adaptive" {
					choices = append(choices, text)
				}
			}
		}
		return choices
	}

	var values []string
	switch {
	case key == "language" && len(path) == 1:
		for _, choice := range core.LanguageChoiceAll() {
			values = append(values, string(choice))
		}
	case key == "sessions_side":
		values = []string{"left", "right"}
	case key == "session_order":
		values = []string{"project", "priority"}
	case key == "symbols":
		values = []string{"unicode", "ascii"}
	case key == "tool_output":
		values = []string{"grouped", "inline"}
	case key == "runtime" && slices.Equal(path, []string{"daemon", "runtime"}):
		values = []string{"host", "podman", "docker"}
	case key == "oracle_mode" && slices.Equal(path, []string{"subagents", "oracle_mode"}):
		values = []string{"balance", "pool"}
	case slices.Equal(path, []string{"jev", "provider"}):
		values = []string{string(core.JevProviderHosted), string(core.JevProviderSystemOne), string(core.JevProviderOpenAI)}
	case key == "mode" && len(path) > 0 && path[0] == "notify":
		values = []string{"off", "terminal", "system"}
	case key == "spinner":
		// Use the canonical animation list below.
	case key == "permissions":
		values = []string{"guardian", "yolo"}
	case key == "container_permissions" && slices.Equal(path, []string{"guardian", "container_permissions"}):
		values = []string{"yolo", "guardian"}
	case key == "claude_permission_mode":
		values = []string{"auto", "accept-edits", "manual"}
	case key == "pull_policy":
		values = []string{"auto", "always", "newer", "missing", "never"}
	case key == "address_source":
		values = []string{"public-dns", "public-ip", "private-dns", "private-ip"}
	case key == "kind" && slices.Contains(path, "workspace_storage"):
		values = []string{"podman-volume", "host-helper", "container-layer"}
	case key == "kind" && len(path) > 0 && path[0] == "profiles":
		values = []string{"codex", "claude", "kimi", "grok", "muse", "opencode", "dsh"}
	case key == "kind" && len(path) > 0 && path[0] == "machines":
		values = []string{"local", "ssh"}
	case key == "kind":
		values = []string{"bare", "podman", "docker", "apple-container"}
	}
	if len(path) == 1 && key == "theme" {
		var choices []any
		for _, choice := range core.ThemeChoiceAll() {
			value, err := wiretypes.SettingsToValue(choice)
			if err != nil {
				panic(fmt.Sprintf("theme serializes: %v", err))
			}
			choices = append(choices, value)
		}
		return choices
	}
	if key == "spinner" {
		first := core.DefaultSpinnerStyle()
		current := first
		var choices []any
		for {
			choices = append(choices, string(current))
			current = current.Next()
			if current == first {
				return choices
			}
		}
	}
	if key == "machine" {
		choices := []any{core.LocalMachineID}
		if entries, ok := settingsObject(settingsGet(draft, "machines")); ok {
			for _, id := range entries.Keys() {
				if id != core.LocalMachineID {
					choices = append(choices, id)
				}
			}
		}
		return choices
	}
	// Unset is a choice of its own, so the setting can go back to following
	// the terminal after ASCII or Unicode was picked.
	if key == "symbols" && len(path) > 0 && path[0] == "advanced" {
		return []any{nil, "unicode", "ascii"}
	}
	if key == "profile" {
		choices := []any{nil}
		if entries, ok := settingsObject(settingsGet(draft, "profiles")); ok {
			for _, id := range entries.Keys() {
				choices = append(choices, id)
			}
		}
		return choices
	}
	choices := make([]any, len(values))
	for i, value := range values {
		choices[i] = value
	}
	return choices
}

// PageHelp is the description drawn above the page path: its Help, except
// where another setting in the draft changes what the page does.
func PageHelp(path []string, draft any) string { return settingsHere().PageHelp(path, draft) }

// PageHelp is PageHelp in s's language.
func (s SettingsText) PageHelp(path []string, draft any) string {
	if help, ok := s.PageSpecificHelp(path, draft); ok {
		return help
	}
	return s.Help(path)
}

// PageSpecificHelp is PageHelp without the general hint every page without
// help of its own falls back to.
func PageSpecificHelp(path []string, draft any) (string, bool) {
	return settingsHere().PageSpecificHelp(path, draft)
}

// PageSpecificHelp is PageSpecificHelp in s's language.
func (s SettingsText) PageSpecificHelp(path []string, draft any) (string, bool) {
	if id, machine, ok := MachineOfPage(draft, path); ok {
		if err := machine.WorkspacePrefixError(id); err != nil {
			return s.loc.Reason(err), true
		}
	}
	if len(path) == 1 && path[0] == "subagents" {
		for _, task := range []string{"straightforward", "subtle", "oracle"} {
			if settingsPath(draft, "_subagent_options", task) == nil {
				return s.loc.T("Discovering available subagent models. Unset models remain None until you choose one."), true
			}
		}
	}
	return s.SpecificHelp(path)
}

// SearchAliases is alternate names for a page, which participate in the
// search's preferred matches.
func SearchAliases(path []string) []string {
	if len(path) == 3 && path[0] == "machines" && path[2] == "build_cache" {
		return []string{"mbx", "cache", "build cache", "Go", "Gradle", "Turbo", "Nx", "Bazel"}
	}
	return nil
}

func Help(path []string) string { return settingsHere().Help(path) }

// Help is what the setting at path does, or how a page is used when it says
// nothing of its own.
func (s SettingsText) Help(path []string) string {
	if help, ok := s.SpecificHelp(path); ok {
		return help
	}
	if len(path) == 0 || path[len(path)-1] == "" {
		// The first page has no parent setting to describe, so it says what
		// the whole screen does instead.
		return s.loc.T("Changes stay in this draft until you save.")
	}
	return s.loc.T("Enter opens or edits a setting. Changes stay in this draft until you save.")
}

// SpecificHelp is what the setting at path does, when it has help of its
// own.
func SpecificHelp(path []string) (string, bool) { return settingsHere().SpecificHelp(path) }

// SpecificHelp is SpecificHelp in s's language.
func (s SettingsText) SpecificHelp(path []string) (string, bool) {
	switch {
	case settingsPathIs(path, "mcp"), settingsPathIs(path, "mcp", "servers"):
		return s.loc.T("Stdio MCP servers every new session receives, in every harness. Running sessions keep the servers they started with."), true
	case settingsPathIs(path, "mcp", "servers", "*", "command"):
		return s.loc.T("Executable the session runs to start the server: a name on the session's PATH or an absolute path where the session runs."), true
	case settingsPathIs(path, "mcp", "servers", "*", "args"):
		return s.loc.T("Arguments passed to the command, one per entry."), true
	case settingsPathIs(path, "mcp", "servers", "*", "env"):
		return s.loc.T("Variables set for the server. Values typed here are stored as literal text; `mj mcp add --env-from-env` or `--env-from-secret` stores a reference instead."), true
	case settingsPathIs(path, "targets", "*", "keep_s3"):
		return s.loc.T("Automatically sync keep files to S3 on Spot hosts, or choose on or off for this target."), true
	case settingsPathIs(path, "targets", "*", "keep_bucket"):
		return s.loc.T("Use s3://bucket[/prefix] for a custom destination, or off to disable S3 sync."), true
	case settingsPathIs(path, "targets", "*", "gpus"):
		return s.loc.T("Expose NVIDIA GPUs to the container: \"all\" or comma-separated device IDs (for example \"0,1\"). Leave blank to disable."), true
	case settingsPathIs(path, "targets", "*", "shm_size"):
		return s.loc.T("Size of /dev/shm inside the container (for example \"16g\" or \"2048m\"). Useful for multi-GPU PyTorch/NCCL workloads; leave blank for the engine default."), true
	case settingsPathIs(path, "targets", "*", "memory_hard_limit"):
		return s.loc.T("Refuse container launches that ask for more RAM than the host has left or when the RAM left is unknown. Turn off to allow RAM overcommit."), true
	case settingsPathIs(path, "telemetry"), settingsPathIs(path, "telemetry", "enabled"):
		return s.loc.T("Collect error reports. Changes take effect when the daemon restarts."), true
	case settingsPathIs(path, "guardian"):
		return s.loc.T("Review permission requests using the local classifier and utility/ACP review path."), true
	case settingsPathIs(path, "guardian", "enabled"):
		return s.loc.T("Controls daemon reviews and new sessions immediately. When off, permission requests are sent to you."), true
	case settingsPathIs(path, "guardian", "local_classifier"):
		return s.loc.T("Controls daemon reviews and new sessions immediately. When off, Stage 1 is skipped and review goes to utility/ACP."), true
	case settingsPathIs(path, "guardian", "gpu_device"):
		return s.loc.T("Clear a configured GPU index to allow automatic WebGPU selection. DirectML uses the default adapter. Takes effect when the background server next starts."), true
	case settingsPathIs(path, "guardian", "container_permissions"):
		return s.loc.T("Whether newly created containerized sessions run without approvals (yolo) or with guardian approvals (native harness guardian if any, plus Mjolnir's Wolf and Stage 2 guardian on top)."), true
	case settingsPathIs(path, "guardian", "use_gpu"):
		return s.loc.T("Use a GPU for the local classifier. This takes effect when the background server next starts."), true
	case settingsPathIs(path, "github"), settingsPathIs(path, "github", "watch"):
		return s.loc.T("Receive activity on watched GitHub issues and pull requests. This switch controls only the GitHub event source. Mailbox hooks, peer messages and child reports remain available at tool boundaries and through idle wakes."), true
	case settingsPathIs(path, "machines", "*", "build_cache", "scheduler"):
		return s.loc.T("mbx shares this scheduler across all builds on the machine. Blank fields keep mbx's defaults."), true
	case settingsPathIs(path, "machines", "*", "build_cache", "scheduler", "cpus"):
		return s.loc.T("Machine-wide compile permit count shared by all mbx builds. Must be a positive integer; blank uses mbx's default."), true
	case settingsPathIs(path, "machines", "*", "build_cache", "scheduler", "memory"):
		return s.loc.T("Shared admission budget for compiles (e.g. 8GiB). `none` disables weighting; not a hard cap. Blank keeps mbx default."), true
	}
	last, first := "", ""
	if len(path) > 0 {
		last, first = path[len(path)-1], path[0]
	}
	switch {
	case last == "prefix" && first == "interface":
		return s.loc.T("Key pressed before global shortcuts. Use ctrl, alt, or cmd/super with a key, or use a function key."), true
	case last == "language" && len(path) <= 2:
		return s.loc.T("Language of the dashboard. Follow the system uses the language of this computer's locale when Mjolnir is translated into it, and English otherwise."), true
	case last == "theme":
		return s.loc.T("Auto matches the terminal's background. Terminal Dark and Light use its own colors. Applies after saving."), true
	case last == "profiles":
		return s.loc.T("Add a profile, then choose Sign in. Detect profiles finds installed agents."), true
	case last == "home":
		return s.loc.T("The agent's account directory, such as ~/.codex. Save, then choose Sign in."), true
	case last == "machines":
		return s.loc.T("Add any computer you can SSH to; saving it adds the runtimes found there. Its runtimes share its build cache settings."), true
	case last == "targets":
		return s.loc.T("Add a runtime and choose its machine, or use Detect runtimes to probe every machine. Add SSH hosts under Machines."), true
	case last == "machine":
		return s.loc.T("Which machine this runtime runs on."), true
	case last == "phone":
		return s.loc.T("Web access changes take effect when the background server next starts. Remote access requires a certificate and key."), true
	case last == "advanced":
		return s.loc.T("Display options, clocks, session order, symbols, tool calls, automatic AFK, and parking."), true
	case last == "notify":
		return s.loc.T("How to be told when a session you are not looking at asks a question, fails, or finishes."), true
	case last == "oracle_mode" && first == "subagents":
		return s.loc.T("Load balance: each session asks one oracle, picked by remaining quota. Pool all oracles: each question goes to every configured oracle model, and the answers come back together, labelled Oracle 1 to N."), true
	case last == "mode" && first == "notify":
		return s.loc.T("Terminal rings the bell and works over SSH. System also posts a desktop notification."), true
	case last == "bell":
		return s.loc.T("Ring the terminal bell with each notification."), true
	case last == "delay_seconds":
		return s.loc.T("Wait this long before notifying, so a question the agent answers itself stays quiet."), true
	case last == "title":
		return s.loc.T("Keep the terminal window title showing how many sessions are waiting or unread."), true
	case last == "detailed_activity_clocks":
		return s.loc.T("Show elapsed turn and tool clocks in session activity rows."), true
	case last == "session_order":
		return s.loc.T("Group sessions by project, or list the ones that need you first without project headings."), true
	case last == "symbols":
		return s.loc.T("Draw marks and borders in Unicode or ASCII. Unset: ASCII on the Linux console or without UTF-8."), true
	case last == "tool_output":
		return s.loc.T("Grouped shows the latest 4 calls in order. Expand the list to see earlier calls. Inline shows each call with its command and output, like Codex."), true
	case last == "tool_output_lines":
		return s.loc.T("Output rows under each inline tool call: the first and last lines, with a count of the rest. 0 hides output."), true
	case last == "auto_afk_minutes":
		return s.loc.T("Enter AFK after this many minutes without input in the terminal or web UI. Input resets the timer. 0 disables automatic AFK. Use the AFK return action to come back."), true
	case last == "idle_park_after_minutes":
		return s.loc.T("After this long without activity, Mjolnir asks the session's agent whether it waits for anything. If not, it stops the session's processes to free memory. The session stays in the list and starts again when you send a message. 0 turns this off. Blank uses the default."), true
	case last == "bundles":
		return s.loc.T("Projects can contain one or more repositories. Choose the main repository where the agent starts."), true
	case last == "repositories":
		return s.loc.T("Set either a local repository directory or a GitHub source for each repository."), true
	case last == "review":
		return s.loc.T("Reviewers for code review before push. With no reviewers, review is off."), true
	case last == "daemon":
		return s.loc.T("Where the background daemon runs. Saving a change moves it there; running sessions keep going."), true
	case last == "runtime" && first == "daemon":
		return s.loc.T("Host: a process on this computer. Podman or Docker: a container sharing this computer's network and processes, where local sessions run too. Linux only."), true
	case last == "image" && first == "daemon":
		return s.loc.T("The daemon container's image. Blank uses this build's daemon image."), true
	case last == "mounts" && first == "daemon":
		return s.loc.T("Directories the daemon container sees, beside your home, Mjolnir's data and settings, and /tmp. Add local projects kept elsewhere."), true
	case last == "writable_paths":
		return s.loc.T("Directories on the runtime's machine that agents may write beside the project when they ask for approvals: a full path, or one starting with ~/. Runtimes that allow all actions do not need this. Applies when a session starts or resumes."), true
	case last == "jev":
		return s.loc.T("Sends turn text to a classifier; quota recovery needs it. Off stops both; sessions follow on resume or restart."), true
	case last == "fastino_key" && first == "jev":
		return s.loc.T("Optional. Use your own Fastino quota instead of the shared Jev limits. Enter a key, { from_secret = \"NAME\" }, or { from_env = \"NAME\" }. Sessions use it when started or resumed after saving."), true
	case last == "provider" && first == "jev":
		return s.loc.T("Who answers the classifier's questions. Your own provider is experimental and not yet tested against the live services; it receives the same turn text the hosted proxy would. Changing it clears the endpoint, model and API key."), true
	case last == "endpoint" && first == "jev":
		return s.loc.T("The full URL requests are posted to, such as http://localhost:8000/v1/systemone. Each session's worker sends them, so a container session needs an address it can reach. Changing it clears the API key."), true
	case last == "model" && first == "jev":
		return s.loc.T("The model each request names, such as clef-2."), true
	case last == "api_key" && first == "jev":
		return s.loc.T("Sent as a bearer token. Enter a key, { from_secret = \"NAME\" }, or { from_env = \"NAME\" }. Sessions use it when started or resumed after saving."), true
	case last == "sessionwiki":
		return s.loc.T("Sessions are always indexed for search. Archiving drops old checkpoints while keeping transcripts."), true
	case last == "archive_after_days":
		return s.loc.T("Suspended sessions older than this are archived once indexed. Blank keeps every session."), true
	case last == "subagents":
		return s.loc.T("Add (model, effort) pairs per category (one per quota pool). Straightforward enables Mjolnir sub-agents."), true
	case last == "primary":
		return s.loc.T("Optional. Top-level primary sessions (bare `mj new`) and orchestrators."), true
	case last == "straightforward":
		return s.loc.T("Work with a clear method. Add one or more (model, effort) pairs."), true
	case last == "subtle":
		return s.loc.T("Optional. Work needing judgment. Use a smarter model or higher effort than Straightforward."), true
	case last == "oracle":
		return s.loc.T("Optional. Read-only advisor for hard questions, and consulted for a second opinion when before-push review pauses at a check-in."), true
	case last == "build_cache":
		return s.loc.T("Share build caches on Linux: mbx for Rust/C/C++, native caches for Go, Gradle, Turbo, Nx and Bazel."), true
	case last == "tools_directory":
		return s.loc.T("Go, Gradle, Turbo and Bazel on local disk. Nx 23.2+ uses ~/.nx. Blank uses ~/.cache/mjolnir/build."), true
	case last == "directory":
		return s.loc.T("The cache directory reported by the machine's native mbx installation. Configure its location on that machine."), true
	case last == "max_total_size":
		return s.loc.T("Budget for compiler outputs, worktrees, and incremental state, in GB. Blank uses the initial automatic budget."), true
	case settingsPathIs(path, "bundles", "*", "cpus"):
		return s.loc.T("Default CPUs for this project's container sessions. Set together with Default memory, or leave both blank."), true
	case settingsPathIs(path, "bundles", "*", "memory"):
		return s.loc.T("Default memory for this project's container sessions (for example \"16g\"). Set together with Default CPUs, or leave both blank."), true
	case last == "memory":
		return s.loc.T("Examples: 8g or 4096m. Leave blank for no limit."), true
	case last == "pull_policy":
		return s.loc.T("When Mjolnir downloads this image. The first choice follows the image and never delays a launch."), true
	case last == "context_window_bytes":
		return s.loc.T("Optional positive byte limit for transcript compaction. Leave blank for the default."), true
	case last == "guardian_review_model":
		return s.loc.T("Codex with a custom provider: newest-flash, session (the session's model), or a model name. Blank: newest-flash."), true
	case last == "allow_internal_guardian":
		return s.loc.T("Allow Mjolnir's permission Guardian to use this profile's account for its own escalated reviews. Off: its account is never used for Guardian reviews."), true
	case last == "allow_internal_compaction":
		return s.loc.T("Allow Mjolnir to use this profile's account for handoff and compaction summaries. Off: its account is never used for those summaries."), true
	case last == "allow_internal_utility":
		return s.loc.T("Allow Mjolnir to use this profile's account for other utility work, such as project-memory merges. Off: its account is never used for that work."), true
	case last == "utility_model":
		return s.loc.T("Optional model for Mjolnir's own work. Blank chooses automatically: Muse uses its newest regular Ember model and never Spark or a Contributor model unless named here."), true
	case last == "load_balancing_may_consume_credits":
		return s.loc.T("When this subscription profile has used up its quota for a model, let load balancing still pick it and spend its paid credits. Off: it is skipped until the quota resets. Does not affect a session you pin to this profile."), true
	case last == "models":
		return s.loc.T("Optional. Offer only these models from this profile, one exact model name per entry. Leave empty to offer everything the profile advertises. The profile's current model is always offered."), true
	case last == "codex_profile":
		return s.loc.T("Codex only: the name of a profile file in the account directory, such as ds for ds.config.toml, layered over config.toml like codex -p ds."), true
	case last == "third_party_models":
		return s.loc.T("Antigravity only: offer the Claude and GPT models of the account's third-party quota pool. Off: the profile offers only Gemini models, refuses switching to the others, and hides that pool's quota. A session already on one keeps it until you switch."), true
	case last == "mjolnir_guardian":
		return s.loc.T("On runtimes that keep configured approvals, Mjolnir reviews the tool permission requests that reach it after the harness applies its own rules. The top-level Guardian setting must also be enabled. Off: pending requests go to your permission form. Applies to new sessions."), true
	case last == "claude_permission_mode":
		return s.loc.T("How new sessions on runtimes that ask for approvals handle Claude's permissions. Auto: Claude's classifier approves or denies each action. Accept edits: file edits run, everything else asks you. Manual: every action that needs permission asks you. Runtimes that allow all actions always bypass permissions."), true
	}
	return "", false
}

// PathKind is which machine's paths a setting names. Path ownership is
// explicit: a similarly named environment key is still text.
type PathKind int

const (
	PathKindLocal PathKind = iota
	PathKindTarget
	PathKindRelativeDestination
)

// CompletionKind is what a local path setting accepts. Three settings name a
// file; every other path setting names a directory.
func CompletionKind(path []string) core.CompletionKind {
	if settingsPathIs(path, "phone", "tls_cert") || settingsPathIs(path, "phone", "tls_key") ||
		settingsPathIs(path, "machines", "*", "identity_file") {
		return core.CompletionKindAny
	}
	return core.CompletionKindDirectories
}

// PathKindOf is Rust's path_kind (renamed: the PathKind type keeps the
// name).
func PathKindOf(path []string) (PathKind, bool) {
	switch {
	case settingsPathIs(path, "profiles", "*", "home"),
		settingsPathIs(path, "phone", "tls_cert"),
		settingsPathIs(path, "phone", "tls_key"),
		settingsPathIs(path, "machines", "*", "identity_file"),
		settingsPathIs(path, "bundles", "*", "repositories", "*", "local"),
		settingsPathIs(path, "daemon", "mounts", "*"):
		return PathKindLocal, true
	case settingsPathIs(path, "machines", "*", "workspace_prefix"),
		settingsPathIs(path, "machines", "*", "build_cache", "directory"),
		settingsPathIs(path, "machines", "*", "build_cache", "tools_directory"),
		settingsPathIs(path, "targets", "*", "workspace_storage", "root"):
		return PathKindTarget, true
	case settingsPathIs(path, "bundles", "*", "repositories", "*", "destination"):
		return PathKindRelativeDestination, true
	}
	return 0, false
}

// ReviewWithoutOracleWarning explains that default before-push review will
// skip the advisory oracle check-in until a [[subagents.oracle]] model is set.
const ReviewWithoutOracleWarning l10n.Text = "Before-push review is enabled by default without a [[subagents.oracle]] model, so review check-in pauses will skip the oracle second opinion (individual sessions can override either setting)."

// jevProviderOf is the classifier provider a draft chooses.
func jevProviderOf(draft any) core.JevProvider {
	provider, _ := settingsString(settingsPath(draft, "jev", "provider"))
	return core.JevProvider(provider)
}
