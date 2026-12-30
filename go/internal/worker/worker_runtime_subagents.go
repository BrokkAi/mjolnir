// Port of mj-worker/src/worker_runtime/subagents.rs.

// Parent-worker queue behind the Mjolnir sub-agent MCP server.

package worker

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"math"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/BrokkAi/acp-go/jsonvalue"
	"go.yaml.in/yaml/v4"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/workermcp"
)

// workerRootExecutable is the stable worker name used by target-side helpers.
func workerRootExecutable(root string) string {
	name := "hel"
	if runtime.GOOS == "windows" {
		name = "hel.exe"
	}
	return filepath.Join(root, name)
}

// helperExecutable retains the current executable on Unix and uses the
// upgrade-stable root name on Windows.
func helperExecutable(root string) (string, error) {
	if runtime.GOOS == "windows" {
		return workerRootExecutable(root), nil
	}
	return os.Executable()
}

// SubagentSocket is the worker root's sub-agent MCP socket.
const SubagentSocket = "subagents.sock"

// opencodeMailboxPlugin is the worker root directory holding the OpenCode
// mailbox plugin.
const opencodeMailboxPlugin = "opencode-mailbox"

// configureOpencodeMailboxHook registers a worker-owned OpenCode 2 plugin
// without editing the user's home.
func configureOpencodeMailboxHook(root string, environment map[string]string) error {
	directory := filepath.Join(root, opencodeMailboxPlugin)
	if err := os.MkdirAll(directory, 0o777); err != nil {
		return fmt.Errorf("create OpenCode plugin directory %s: %w", directory, err)
	}
	worker, err := os.Executable()
	if err != nil {
		return fmt.Errorf("locate worker for OpenCode mailbox transport: %w", err)
	}
	workerJSON, err := jsonvalue.Marshal(worker)
	if err != nil {
		return err
	}
	socketJSON, err := jsonvalue.Marshal(filepath.Join(root, "control.sock"))
	if err != nil {
		return err
	}
	script := strings.ReplaceAll(opencodeMailboxScript, "__MJ_WORKER__", string(workerJSON))
	script = strings.ReplaceAll(script, "__MJ_SOCKET__", string(socketJSON))
	path := filepath.Join(directory, "index.js")
	if err := os.WriteFile(path, []byte(script), 0o666); err != nil {
		return fmt.Errorf("write OpenCode mailbox hook %s: %w", path, err)
	}
	manifest := `{"name":"mjolnir-mailbox","type":"module","main":"index.js"}`
	if err := os.WriteFile(filepath.Join(directory, "package.json"), []byte(manifest), 0o666); err != nil {
		return fmt.Errorf("write OpenCode mailbox plugin manifest: %w", err)
	}
	return configureOpencodePlugin(directory, environment)
}

// subagentsCodexConfigEnv is subagents.rs's own CODEX_CONFIG_ENV; it has the
// same value as codexConfigEnv.
const subagentsCodexConfigEnv = "CODEX_CONFIG"
const codexMailboxHookMarker = "MJOLNIR_MAILBOX_HOOK=1 "
const claudeMailboxHookMarker = "MJOLNIR_MAILBOX_HOOK=1 "

// configureClaudeSubagentMCP registers this launch's `mj-agents` server, and
// the `mj-review` server when the review gate is on, in the session's
// private Claude profile, and allows every tool they list, before Claude
// starts.
//
// `mj-agents` is always loaded. `mj-review` has no `alwaysLoad`, so Claude
// defers its tools until they are needed at push time. A review server the
// launch no longer offers is removed.
//
// The worker owns this registration, as it owns Codex's, and writes it on
// every start. A profile is staged once, but a worker upgrade or recovery
// replaces the launch configuration and binary without restaging it, so a
// registration written only at staging went stale: a profile staged before
// top-level sessions could message each other never got `send_message`.
//
// Paths are absolute on the target, so Claude can launch the server from the
// checkout. Without a role the server is removed. Rules the person already
// has are kept. A home that is not a private staged directory may be the
// person's own, so it is never edited: a delegating parent or a child cannot
// start without its tools there, while a message-only session starts without
// `send_message`. Returns whether the role servers were registered.
// oracle and orchestratorsEnabled are the launch's tool capabilities, which
// decide the tools the role's server lists and so the rules allowed here.
func configureClaudeSubagentMCPWithGithub(root string, sessionID string, home string, role *core.SubagentMcpRole, oracle bool, orchestratorsEnabled bool, subtleSubagents bool, reviewTools bool, githubSubscribe bool) (bool, error) {
	if !filepath.IsAbs(root) {
		return false, errors.New("Claude MCP worker root must be absolute")
	}
	configPath := filepath.Join(home, ".claude.json")
	settingsPath := filepath.Join(home, "settings.json")
	if !(privateStagedHome(root, sessionID, home) && regularFileOrAbsent(configPath) && regularFileOrAbsent(settingsPath)) {
		if role == nil {
			return false, nil
		}
		switch *role {
		case core.SubagentMcpRoleMessageOnly:
			slog.Warn("skipping the Claude send_message server: the profile is not a private staged directory", "path", home)
			return false, nil
		default:
			return false, fmt.Errorf("cannot register the Claude %s tools: %s is not a private staged profile", role.ID(), home)
		}
	}

	err := editProfileJSON(configPath, "staged Claude configuration", func(config *jsonvalue.Object) error {
		existing, hasServers := config.Get("mcpServers")
		servers := jsonvalue.Object{}
		if hasServers {
			object, ok := existing.(jsonvalue.Object)
			if !ok {
				return fmt.Errorf("mcpServers in %s must be a JSON object", configPath)
			}
			servers = object
		}
		defer func() { config.Set("mcpServers", servers) }()
		servers.SwapDelete(core.LegacyClaudeMCPServer)
		servers.Set(core.UtilMCPServer, jsonvalue.Object{
			{Key: "type", Value: "stdio"},
			{Key: "command", Value: workerRootExecutable(root)},
			{Key: "args", Value: subagentsStringArray(core.UtilMcpServerArgs(filepath.Join(root, UtilMCPSocket), core.HarnessKindClaude, githubSubscribe))},
		})
		if role == nil {
			servers.SwapDelete(core.SubagentMCPServer)
			servers.SwapDelete(core.ReviewMCPServer)
			return nil
		}
		args := []any{
			"worker",
			"subagent-mcp",
			"--socket",
			filepath.Join(root, SubagentSocket),
			// The harness selects the matching MCP server instructions.
			"--harness",
			core.HarnessKindClaude.ID(),
			"--role",
			role.ID(),
		}
		if !subtleSubagents {
			// Only the non-default value is written, as for Codex.
			args = append(args, "--subtle-subagents", "false")
		}
		servers.Set(core.SubagentMCPServer, jsonvalue.Object{
			{Key: "type", Value: "stdio"},
			// Delegation is part of the session's core toolset, like
			// Claude's native Agent tool, rather than optional discovery.
			{Key: "alwaysLoad", Value: true},
			{Key: "command", Value: workerRootExecutable(root)},
			{Key: "args", Value: args},
		})
		if reviewTools {
			servers.Set(core.ReviewMCPServer, jsonvalue.Object{
				{Key: "type", Value: "stdio"},
				// No `alwaysLoad`: the tools are needed only before a push,
				// so Claude loads them on demand.
				{Key: "command", Value: workerRootExecutable(root)},
				{Key: "args", Value: subagentsStringArray(role.ReviewServerArgs(filepath.Join(root, SubagentSocket), core.HarnessKindClaude.ID()))},
			})
		} else {
			servers.SwapDelete(core.ReviewMCPServer)
		}
		return nil
	})
	if err != nil {
		return false, err
	}

	// In any mode but Auto, Claude would otherwise ask a person before a
	// child's mandatory `handback` or a parent's `spawn` (R11-1).
	err = editProfileJSON(settingsPath, "staged Claude settings", func(settings *jsonvalue.Object) error {
		permissions, err := subagentsObjectEntry(settings, "permissions",
			fmt.Sprintf("permissions in %s must be a JSON object", settingsPath))
		if err != nil {
			return err
		}
		allow, err := subagentsArrayEntry(&permissions, "allow",
			fmt.Sprintf("permissions.allow in %s must be a JSON array", settingsPath))
		if err != nil {
			return err
		}
		// The subscription tools' rules are written only while the launch
		// offers them, so stale ones are dropped first.
		githubRules := make([]string, 0, len(core.GithubSubscribeTools))
		for _, tool := range core.GithubSubscribeTools {
			githubRules = append(githubRules, fmt.Sprintf("mcp__%s__%s", core.UtilMCPServer, tool))
		}
		allow = slices.DeleteFunc(allow, func(rule any) bool {
			text, ok := rule.(string)
			return ok && slices.Contains(githubRules, text)
		})
		var rules []string
		if role != nil {
			for _, tool := range role.ToolNames(oracle, orchestratorsEnabled) {
				rules = append(rules, fmt.Sprintf("mcp__%s__%s", core.SubagentMCPServer, tool))
			}
		}
		if reviewTools && role != nil {
			for _, tool := range core.ReviewMCPTools {
				rules = append(rules, fmt.Sprintf("mcp__%s__%s", core.ReviewMCPServer, tool))
			}
		}
		for _, tool := range core.UtilMcpCapabilitiesForLaunch(core.HarnessKindClaude, githubSubscribe).ToolNames() {
			rules = append(rules, fmt.Sprintf("mcp__%s__%s", core.UtilMCPServer, tool))
		}
		for _, rule := range rules {
			if !slices.ContainsFunc(allow, func(existing any) bool { return jsonvalue.Equal(existing, rule) }) {
				allow = append(allow, rule)
			}
		}
		permissions.Set("allow", allow)
		settings.Set("permissions", permissions)
		return nil
	})
	if err != nil {
		return false, err
	}
	return true, nil
}

// subagentsStringArray is a string list as a JSON array value.
func subagentsStringArray(values []string) []any {
	array := make([]any, len(values))
	for index, value := range values {
		array[index] = value
	}
	return array
}

// subagentsObjectEntry is serde_json's
// `map.entry(key).or_insert(Object).as_object_mut()`: the object under key,
// a new empty one when it is missing, and an error naming `invalid` when the
// key holds something else. Set the result back under key after editing.
func subagentsObjectEntry(object *jsonvalue.Object, key string, invalid string) (jsonvalue.Object, error) {
	value, ok := object.Get(key)
	if !ok {
		created := jsonvalue.Object{}
		object.Set(key, created)
		return created, nil
	}
	nested, ok := value.(jsonvalue.Object)
	if !ok {
		return nil, errors.New(invalid)
	}
	return nested, nil
}

// subagentsArrayEntry is `map.entry(key).or_insert(Array).as_array_mut()`
// for a JSON object. Set the result back under key after editing.
func subagentsArrayEntry(object *jsonvalue.Object, key string, invalid string) ([]any, error) {
	value, ok := object.Get(key)
	if !ok {
		object.Set(key, []any{})
		return []any{}, nil
	}
	array, ok := value.([]any)
	if !ok {
		return nil, errors.New(invalid)
	}
	return array, nil
}

// configureDshHomePatch: DSH composes every profile over a home-level
// `cordis.patch.yml`, the supported deployment seam for configuring and
// removing plugins. Every session gets an instruction budget there that holds
// the staged AGENTS.md whole, beside what the person's own staged patch sets
// for the same plugin. A session whose delegation policy suppresses
// native sub-agents also gets DSH's native-delegation rows disabled, so DSH
// never presents itself as the root agent above Mjolnir's tree.
//
// The worker writes this on every harness start, because an upgrade or
// recovery replaces the launch configuration without restaging the profile.
// A home that is not the session's private staged profile may be the
// person's own and is left alone.
func configureDshHomePatch(root string, sessionID string, home string, suppressNative bool, role *core.SubagentMcpRole) error {
	if !privateStagedHome(root, sessionID, home) {
		return nil
	}
	path := filepath.Join(home, core.DshHomeDirectory, core.DshHomePatchFile)
	// DSH itself reports a patch of the person's that it cannot read.
	kind, sdkPatch, err := core.ReadRegularFile(filepath.Join(home, core.HarnessKindDsh.StagedUserPath(core.DshSdkPatchFile)))
	if err == nil && kind == core.RegularFileNotRegular {
		err = errors.New("not a regular file")
	}
	if err != nil {
		slog.Warn("could not read the DSH profile patch, so its instruction settings do not apply", "session_id", sessionID, "error", err)
	}
	patch, err := core.DshSessionHomePatch(sdkPatch, suppressNative)
	if err != nil {
		slog.Warn("some instruction settings of the DSH profile patch do not apply to this session", "session_id", sessionID, "error", err)
	}
	if role.OffersDecisions() {
		patch += "- id: tool-ask-user\n  disabled: true\n"
	}
	if err := core.AtomicWrite(path, []byte(patch)); err != nil {
		return fmt.Errorf("write DSH home patch %s: %w", path, err)
	}
	return nil
}

// configureMcodeNativeSubagents sets agents.default.features.delegation in
// the session's private mcode config.yaml from the policy, and
// agents.default.features.mavis with it: off when the session suppresses
// native delegation, on otherwise. mcode then stops offering task,
// task_append, session_create, the assignment tools and cron/self_reminder
// scheduling; task_query, task_output and task_stop stay because they also
// manage background shell commands. A home that is not the
// session's private staged profile may be the person's own and is left alone.
//
// Known differences from Rust, which edits the document with yaml-rust2 and
// dumps it with its emitter, where Go edits the parsed document with go-yaml
// and dumps it with that emitter. Only mcode reads this file (nothing in
// Mjolnir compares or fingerprints it), and the parsed values are the same on
// every valid input:
//   - Layout: Go keeps comments, writes no `---` marker and ends with a
//     newline; Rust drops comments, writes `---` and has no trailing newline.
//     Indentation and quoting differ too.
//   - Key order: Rust's `Hash::insert` and `entry().or_insert` (hashlink 0.12.2,
//     under yaml-rust2 0.13.0) move an existing key to the end of its mapping,
//     so Rust reorders `agents`, `default`, `features`, `delegation` and
//     `mavis`; Go leaves each existing key where it is.
//   - Aliases: go-yaml's Node keeps an alias, so `agents: *a` (or an aliased
//     `default` or `features`) fails here with "must contain mappings", where
//     yaml-rust2 resolves the alias and edits the copy. Go is stricter.
//   - Duplicate keys: Go accepts a repeated mapping key; yaml-rust2 refuses it
//     ("duplicated key in mapping"). Go is more lenient.
func configureMcodeNativeSubagents(root string, sessionID string, home string, suppressNative bool) error {
	if !privateStagedHome(root, sessionID, home) {
		return nil
	}
	path := filepath.Join(home, "config.yaml")
	if !regularFileOrAbsent(path) {
		return errors.New("mcode configuration is not a regular file")
	}
	input, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read mcode configuration %s: %w", path, err)
	}
	if !utf8.Valid(input) {
		return fmt.Errorf("read mcode configuration %s: stream did not contain valid UTF-8", path)
	}
	var documents []*yaml.Node
	decoder := yaml.NewDecoder(bytes.NewReader(input))
	for {
		var document yaml.Node
		err := decoder.Decode(&document)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("parse mcode configuration: %w", err)
		}
		documents = append(documents, &document)
	}
	if len(documents) != 1 {
		return errors.New("mcode configuration must contain one document")
	}
	node := documents[0].Content[0]
	for _, key := range []string{"agents", "default", "features"} {
		if node.Kind != yaml.MappingNode {
			return errors.New("mcode configuration must contain mappings")
		}
		node = mcodeConfigEntry(node, key)
	}
	if node.Kind != yaml.MappingNode {
		return errors.New("mcode features must be a mapping")
	}
	// `delegation` gates task and task_append; `mavis` gates session_create,
	// the assignment tools and cron/self_reminder scheduling, which start
	// work outside Mjolnir's child lifecycle too. task_query, task_output and
	// task_stop stay: they also manage background shell commands.
	for _, feature := range []string{"delegation", "mavis"} {
		mcodeConfigSetBool(node, feature, !suppressNative)
	}
	var output bytes.Buffer
	encoder := yaml.NewEncoder(&output)
	encoder.SetIndent(2)
	if err := encoder.Encode(documents[0]); err != nil {
		return fmt.Errorf("render mcode configuration: %w", err)
	}
	if err := encoder.Close(); err != nil {
		return fmt.Errorf("render mcode configuration: %w", err)
	}
	if err := core.AtomicWrite(path, output.Bytes()); err != nil {
		return fmt.Errorf("write mcode configuration %s: %w", path, err)
	}
	return nil
}

// mcodeConfigEntry is the value of key in a YAML mapping, added as an empty
// mapping at the end when the key is absent. Unlike Rust's
// `entry(key).or_insert(Hash::new())`, an existing key stays where it is
// instead of moving to the end (see configureMcodeNativeSubagents).
func mcodeConfigEntry(mapping *yaml.Node, key string) *yaml.Node {
	for index := 0; index+1 < len(mapping.Content); index += 2 {
		if k := mapping.Content[index]; k.Kind == yaml.ScalarNode && k.Tag == "!!str" && k.Value == key {
			return mapping.Content[index+1]
		}
	}
	value := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	mapping.Content = append(mapping.Content,
		&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key}, value)
	return value
}

// mcodeConfigSetBool sets key in a YAML mapping to a boolean: in place when
// the key exists, at the end otherwise. Rust's `Hash::insert` moves an
// existing key to the end too (see configureMcodeNativeSubagents).
func mcodeConfigSetBool(mapping *yaml.Node, key string, value bool) {
	text := strconv.FormatBool(value)
	for index := 0; index+1 < len(mapping.Content); index += 2 {
		if k := mapping.Content[index]; k.Kind == yaml.ScalarNode && k.Tag == "!!str" && k.Value == key {
			mapping.Content[index+1] = &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!bool", Value: text}
			return
		}
	}
	mapping.Content = append(mapping.Content,
		&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key},
		&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!bool", Value: text})
}

// managedMCPServersFile records the server names Mjolnir last wrote into a
// staged harness file.
const managedMCPServersFile = "mj-managed-mcp-servers.json"

// decodeServerNameList is serde_json::from_slice::<Vec<String>>: a JSON array
// of strings. `null` is no list and a `null` element is no string, which
// encoding/json would read as an empty list and an empty string.
func decodeServerNameList(body []byte) ([]string, error) {
	var elements *[]*string
	if err := json.Unmarshal(body, &elements); err != nil {
		return nil, err
	}
	if elements == nil {
		return nil, errors.New("invalid type: null, expected a sequence")
	}
	names := make([]string, 0, len(*elements))
	for _, element := range *elements {
		if element == nil {
			return nil, errors.New("invalid type: null, expected a string")
		}
		names = append(names, *element)
	}
	return names, nil
}

// configureExtraMCPProfile registers the person-configured `[mcp.servers]`
// entries in the staged profiles of the two harnesses that read MCP servers
// from disk.
//
// Names Mjolnir wrote last time are recorded in a sidecar so a server removed
// from the configuration disappears from a harness file that is not restaged
// from the canonical profile. A name the sidecar does not hold is left alone:
// it may be the person's own entry, and Mjolnir never edits the canonical
// profile.
func configureExtraMCPProfile(root string, sessionID string, home string, harness core.HarnessKind, servers []core.ReviewMcpServer) error {
	if harness != core.HarnessKindClaude && harness != core.HarnessKindKimi {
		return nil
	}
	file := "mcp.json"
	if harness == core.HarnessKindClaude {
		file = ".claude.json"
	}
	path := filepath.Join(home, file)
	managedPath := filepath.Join(home, managedMCPServersFile)
	if !(filepath.IsAbs(root) && privateStagedHome(root, sessionID, home) && regularFileOrAbsent(path)) {
		slog.Warn("skipping configured MCP servers: the profile is not a private staged directory", "path", home)
		return nil
	}
	var previous []string
	switch body, err := os.ReadFile(managedPath); {
	case err == nil:
		if previous, err = decodeServerNameList(body); err != nil {
			slog.Warn("ignoring an unreadable MCP server record; previously configured servers may remain",
				"path", managedPath, "error", err.Error())
			previous = nil
		}
	case errors.Is(err, fs.ErrNotExist):
	default:
		return fmt.Errorf("read MCP server record %s: %w", managedPath, err)
	}
	if harness != core.HarnessKindKimi && len(servers) == 0 && len(previous) == 0 {
		return nil
	}
	registered := map[string]struct{}{}
	for _, server := range servers {
		registered[server.Name] = struct{}{}
	}
	managed := map[string]struct{}{}
	if err := editProfileJSON(path, "staged MCP configuration", func(config *jsonvalue.Object) error {
		if _, exists := config.Get("mcpServers"); !exists && len(servers) == 0 {
			return nil
		}
		entries, err := subagentsObjectEntry(config, "mcpServers", fmt.Sprintf("mcpServers in %s must be a JSON object", path))
		if err != nil {
			return err
		}
		if harness == core.HarnessKindKimi {
			for _, name := range core.ReservedMcpServerNames {
				entries.SwapDelete(name)
			}
		}
		for _, name := range previous {
			if _, kept := registered[name]; !kept {
				entries.SwapDelete(name)
			}
		}
		for _, server := range servers {
			if _, exists := entries.Get(server.Name); exists && !slices.Contains(previous, server.Name) {
				slog.Warn("the staged profile already defines an MCP server with this name; leaving the profile's entry unchanged",
					"server", server.Name, "harness", harness.ID())
				continue
			}
			entry := jsonvalue.Object{
				{Key: "command", Value: server.Command},
				{Key: "args", Value: subagentsStringArray(server.Args)},
			}
			if harness == core.HarnessKindKimi {
				entry.Set("transport", "stdio")
				entry.Set("runtime_id", "local")
			} else {
				entry.Set("type", "stdio")
			}
			if len(server.Env) > 0 {
				environment := jsonvalue.Object{}
				for _, name := range slices.Sorted(maps.Keys(server.Env)) {
					environment.Set(name, server.Env[name])
				}
				entry.Set("env", environment)
			}
			entries.Set(server.Name, entry)
			managed[server.Name] = struct{}{}
		}
		config.Set("mcpServers", entries)
		return nil
	}); err != nil {
		return err
	}
	if len(servers) == 0 && len(previous) == 0 {
		return nil
	}
	// Name order keeps the sidecar stable.
	names := slices.Sorted(maps.Keys(managed))
	body, err := workerRuntimeMarshalPretty(subagentsStringArray(names))
	if err != nil {
		return err
	}
	body = append(body, '\n')
	if err := core.AtomicWrite(managedPath, body); err != nil {
		return fmt.Errorf("write MCP server record %s: %w", managedPath, err)
	}
	return nil
}

// editProfileJSON rewrites a staged profile's JSON file, writing only when
// its content changes. A missing file starts as an empty object. The object
// keeps its member order, as serde_json's preserve_order map does.
func editProfileJSON(path string, label string, edit func(object *jsonvalue.Object) error) error {
	body, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		body = []byte("{}")
	} else if err != nil {
		return fmt.Errorf("read %s %s: %w", label, path, err)
	}
	original, err := jsonvalue.Parse(body)
	if err != nil {
		return fmt.Errorf("parse %s %s: %w", label, path, err)
	}
	object, ok := original.(jsonvalue.Object)
	if !ok {
		return fmt.Errorf("%s %s must be a JSON object", label, path)
	}
	value := object.Clone()
	if err := edit(&value); err != nil {
		return err
	}
	if !subagentsJSONEqual(value, original) {
		resolved, err := workerRuntimeMarshalPretty(value)
		if err != nil {
			return err
		}
		resolved = append(resolved, '\n')
		if err := core.AtomicWrite(path, resolved); err != nil {
			return fmt.Errorf("write %s %s: %w", label, path, err)
		}
	}
	return nil
}

// subagentsJSONEqual is serde_json's Value equality with preserve_order: an
// object's members compare as a map, in any order.
func subagentsJSONEqual(a, b any) bool {
	switch a := a.(type) {
	case jsonvalue.Object:
		other, ok := b.(jsonvalue.Object)
		if !ok {
			return false
		}
		keys := a.Keys()
		if len(keys) != len(other.Keys()) {
			return false
		}
		for _, key := range keys {
			left, _ := a.Get(key)
			right, ok := other.Get(key)
			if !ok || !subagentsJSONEqual(left, right) {
				return false
			}
		}
		return true
	case []any:
		other, ok := b.([]any)
		if !ok || len(a) != len(other) {
			return false
		}
		for index := range a {
			if !subagentsJSONEqual(a[index], other[index]) {
				return false
			}
		}
		return true
	}
	return jsonvalue.Equal(a, b)
}

// privateStagedHome reports whether `home` is a profile this session staged
// for itself: `<root>/profile` on this machine, `profiles/<session>` in a
// container or under a remote login (the controller's
// `removable_profile_root`). An earlier local session's `<root>/profile` may
// link to the person's own home, so each directory is checked without
// following links. Only the local profile's parent and root are resolved for
// comparison, allowing symlinked ancestors without accepting a linked
// profile, profiles, or root directory.
func privateStagedHome(root string, sessionID string, home string) bool {
	name, hasName := workerRuntimeFileName(home)
	parent, hasParent := workerRuntimePathParent(home)
	localProfile := false
	if hasName && name == "profile" && hasParent {
		canonicalParent, parentErr := core.Canonicalize(parent)
		canonicalRoot, rootErr := core.Canonicalize(root)
		localProfile = parentErr == nil && rootErr == nil && canonicalParent == canonicalRoot
	}
	var stagedDirectories []string
	switch {
	case localProfile:
		stagedDirectories = []string{root, home}
	case hasName && name == sessionID && hasParent:
		if parentName, ok := workerRuntimeFileName(parent); ok && parentName == "profiles" {
			stagedDirectories = []string{parent, home}
		}
	}
	if len(stagedDirectories) == 0 {
		return false
	}
	for _, path := range stagedDirectories {
		metadata, err := os.Lstat(path)
		if err != nil || !metadata.IsDir() {
			return false
		}
	}
	return true
}

// regularFileOrAbsent reports whether a profile file may be edited in place:
// only when it is a regular file or does not exist yet; a link may lead out
// of the private profile.
func regularFileOrAbsent(path string) bool {
	info, err := os.Lstat(path)
	if err != nil {
		return errors.Is(err, fs.ErrNotExist)
	}
	return info.Mode().IsRegular()
}

// dirOrAbsent reports whether a profile subdirectory may be created or
// traversed: only when it is a real directory or does not exist yet; a
// symlink may lead out of the private profile.
func dirOrAbsent(path string) bool {
	info, err := os.Lstat(path)
	if err != nil {
		return errors.Is(err, fs.ErrNotExist)
	}
	return info.IsDir()
}

// configureAntigravityMailboxHook installs the Mjolnir mailbox plugin hook
// in the session-private Antigravity home
// (`<home>/config/plugins/mjolnir-mailbox/{plugin.json,hooks.json}`) so
// `agy acp` discovers and merges it alongside any user `config/hooks.json`.
func configureAntigravityMailboxHook(root string, sessionID string, home string) (bool, error) {
	configDir := filepath.Join(home, "config")
	pluginsDir := filepath.Join(configDir, "plugins")
	pluginDir := filepath.Join(pluginsDir, "mjolnir-mailbox")
	pluginJSONPath := filepath.Join(pluginDir, "plugin.json")
	hooksJSONPath := filepath.Join(pluginDir, "hooks.json")

	safe := filepath.IsAbs(root) &&
		privateStagedHome(root, sessionID, home) &&
		dirOrAbsent(configDir) &&
		dirOrAbsent(pluginsDir) &&
		dirOrAbsent(pluginDir) &&
		regularFileOrAbsent(pluginJSONPath) &&
		regularFileOrAbsent(hooksJSONPath)
	if !safe {
		slog.Warn("skipping Antigravity mailbox hook setup: profile path is not a private staged directory; mailbox events will deliver at turn boundaries", "path", home)
		return false, nil
	}

	if err := os.MkdirAll(pluginDir, 0o777); err != nil {
		return false, fmt.Errorf("create Antigravity plugin dir %s: %w", pluginDir, err)
	}

	worker, err := os.Executable()
	if err != nil {
		return false, fmt.Errorf("locate worker for Antigravity mailbox hook: %w", err)
	}
	socket := filepath.Join(root, "control.sock")
	hook := func(event string) jsonvalue.Object {
		command := fmt.Sprintf("MJOLNIR_MAILBOX_HOOK=1 %s worker mailbox-hook --socket %s --event %s --format antigravity",
			core.PosixQuote(worker), core.PosixQuote(socket), event)
		return jsonvalue.Object{
			{Key: "type", Value: "command"},
			{Key: "command", Value: command},
			{Key: "timeout", Value: core.MailboxHookTimeoutSecs},
		}
	}

	pluginBytes, err := workerRuntimeMarshalPretty(jsonvalue.Object{{Key: "name", Value: "mjolnir-mailbox"}})
	if err != nil {
		return false, err
	}
	pluginBytes = append(pluginBytes, '\n')
	if existing, err := os.ReadFile(pluginJSONPath); err != nil || !bytes.Equal(existing, pluginBytes) {
		if err := core.AtomicWrite(pluginJSONPath, pluginBytes); err != nil {
			return false, fmt.Errorf("write Antigravity mailbox plugin manifest %s: %w", pluginJSONPath, err)
		}
	}

	hooksBytes, err := workerRuntimeMarshalPretty(jsonvalue.Object{
		{Key: "mjolnir-mailbox", Value: jsonvalue.Object{
			{Key: "PreInvocation", Value: []any{hook("PostToolBatch")}},
			{Key: "Stop", Value: []any{hook("Stop")}},
		}},
	})
	if err != nil {
		return false, err
	}
	hooksBytes = append(hooksBytes, '\n')
	if existing, err := os.ReadFile(hooksJSONPath); err != nil || !bytes.Equal(existing, hooksBytes) {
		if err := core.AtomicWrite(hooksJSONPath, hooksBytes); err != nil {
			return false, fmt.Errorf("write Antigravity mailbox plugin hooks %s: %w", hooksJSONPath, err)
		}
	}

	return true, nil
}

// configureClaudeMailboxHook installs the mailbox command hook in the
// session-private Claude settings and resolves staged remote paths on the
// worker target before Claude reads them.
//
// The Claude home is the staged profile directory itself: `<root>/profile`
// on this machine, `profiles/<session>` in a container or under a remote
// login (the controller's `removable_profile_root`).
func configureClaudeMailboxHook(root string, sessionID string, home string) (bool, error) {
	private := privateStagedHome(root, sessionID, home) && regularFileOrAbsent(filepath.Join(home, "settings.json"))
	if !private {
		slog.Warn("skipping Claude mailbox hook repair: settings are not in a private staged directory", "path", home)
		return false, nil
	}
	path := filepath.Join(home, "settings.json")
	body, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		body = []byte("{}")
	} else if err != nil {
		return false, fmt.Errorf("read %s: %w", path, err)
	}
	parsed, err := jsonvalue.Parse(body)
	if err != nil {
		return false, fmt.Errorf("parse staged Claude settings %s: %w", path, err)
	}
	settings, ok := parsed.(jsonvalue.Object)
	if !ok {
		return false, fmt.Errorf("staged Claude settings %s must be a JSON object", path)
	}
	if !filepath.IsAbs(root) {
		return false, errors.New("Claude worker root must be absolute")
	}
	worker, err := helperExecutable(root)
	if err != nil {
		return false, fmt.Errorf("locate worker for Claude mailbox hook: %w", err)
	}
	socket := filepath.Join(root, "control.sock")
	command := fmt.Sprintf("MJOLNIR_MAILBOX_HOOK=1 %s worker mailbox-hook --socket %s --event PostToolBatch",
		core.PosixQuote(worker), core.PosixQuote(socket))
	var args []any
	if runtime.GOOS == "windows" {
		command = worker
		args = []any{"worker", "mailbox-hook", "--socket", socket, "--event", "PostToolBatch"}
	}
	hooks, err := subagentsObjectEntry(&settings, "hooks", fmt.Sprintf("hooks in %s must be a JSON object", path))
	if err != nil {
		return false, err
	}
	groups, err := subagentsArrayEntry(&hooks, "PostToolBatch", fmt.Sprintf("hooks.PostToolBatch in %s must be a JSON array", path))
	if err != nil {
		return false, err
	}
	found := false
	for groupIndex, group := range groups {
		groupObject, ok := group.(jsonvalue.Object)
		if !ok {
			continue
		}
		value, _ := groupObject.Get("hooks")
		handlers, ok := value.([]any)
		if !ok {
			continue
		}
		handlerIndex := slices.IndexFunc(handlers, func(handler any) bool {
			return subagentsIsMailboxHandler(handler, claudeMailboxHookMarker) || windowsClaudeMailboxHandler(handler, root)
		})
		if handlerIndex < 0 {
			continue
		}
		handler := handlers[handlerIndex].(jsonvalue.Object)
		handler.Set("command", command)
		if args != nil {
			handler.Set("args", args)
		} else {
			handler.SwapDelete("args")
		}
		handler.Set("timeout", core.MailboxHookTimeoutSecs)
		handlers[handlerIndex] = handler
		groupObject.Set("hooks", handlers)
		groups[groupIndex] = groupObject
		found = true
		break
	}
	if !found {
		handler := jsonvalue.Object{{Key: "type", Value: "command"}, {Key: "command", Value: command}, {Key: "timeout", Value: core.MailboxHookTimeoutSecs}}
		if args != nil {
			handler.Set("args", args)
		}
		groups = append(groups, jsonvalue.Object{{Key: "hooks", Value: []any{handler}}})
	}
	hooks.Set("PostToolBatch", groups)
	settings.Set("hooks", hooks)
	resolved, err := workerRuntimeMarshalPretty(settings)
	if err != nil {
		return false, err
	}
	resolved = append(resolved, '\n')
	if string(resolved) != string(body) {
		if err := core.AtomicWrite(path, resolved); err != nil {
			return false, fmt.Errorf("write staged Claude settings %s: %w", path, err)
		}
	}
	return true, nil
}

// subagentsIsMailboxHandler is whether handler is a command hook whose
// command starts with marker.
func subagentsIsMailboxHandler(handler any, marker string) bool {
	object, ok := handler.(jsonvalue.Object)
	if !ok {
		return false
	}
	kind, _ := object.Get("type")
	command, _ := object.Get("command")
	text, isText := command.(string)
	return kind == "command" && isText && strings.HasPrefix(text, marker)
}

// Match only this session's staged or finalized worker path: a user's own
// hel.exe hook elsewhere is not a Mjolnir registration.
func windowsClaudeMailboxHandler(handler any, root string) bool {
	if runtime.GOOS != "windows" {
		return false
	}
	object, ok := handler.(jsonvalue.Object)
	if !ok {
		return false
	}
	kind, _ := object.Get("type")
	command, _ := object.Get("command")
	text, isText := command.(string)
	if kind != "command" || !isText {
		return false
	}
	argsValue, _ := object.Get("args")
	args, ok := argsValue.([]any)
	if !ok || len(args) < 2 || args[0] != "worker" || args[1] != "mailbox-hook" {
		return false
	}
	// WorkerID can differ from the session ID after relocation.
	staged := filepath.Join(core.WindowsWorkerDataRoot(), "workers", filepath.Base(root), "hel.exe")
	return strings.EqualFold(filepath.Clean(text), filepath.Clean(workerRootExecutable(root))) || strings.EqualFold(filepath.Clean(text), staged)
}

// configureClaudeSettings disables Remote Control for staged sessions.
// Claude Code 2.1.347 reports availability and automatic startup separately.
// claude-agent-acp 0.117.1 sends the connection notice as agent text after
// setup, opening an autonomous turn with no model result to close it.
//
// Managed children also skip work that costs inference or network traffic
// (audited against Claude Code 2.1.326 with claude-agent-acp 0.108.0).
// The bridge asks for predicted next prompts,
// which can spend an extra model request on a turn; claude.ai connectors are
// enumerated, connected and listed at startup on an eligible login. The
// built-in Concise output style replaces the default prompt's opening
// narration and closing recaps, and any inherited Explanatory or Learning
// style, while keeping outcomes and decisions in the child's reports.
// Project instructions, skills, plugins and configured MCP servers do not
// depend on either. A child overrides the inherited user settings; an
// explicitly exported `CLAUDE_CODE_ENABLE_PROMPT_SUGGESTION` still wins.
func configureClaudeSettings(root string, sessionID string, home string, managedSubagent bool) error {
	path := filepath.Join(home, "settings.json")
	if !(privateStagedHome(root, sessionID, home) && regularFileOrAbsent(path)) {
		return nil
	}
	return editProfileJSON(path, "staged Claude settings", func(settings *jsonvalue.Object) error {
		settings.Set("remoteControlAtStartup", false)
		settings.Set("disableRemoteControl", true)
		if managedSubagent {
			settings.Set("promptSuggestionEnabled", false)
			settings.Set("disableClaudeAiConnectors", true)
			settings.Set("outputStyle", "Concise")
		}
		return nil
	})
}

// excludeDefaultClaudeInstructions keeps the person's `~/.claude/CLAUDE.md`
// out of the session's project instructions. The session's configuration
// lives in the staged profile, so Claude Code finds that file only as an
// ancestor of any checkout under the home directory: it loads the person's
// instructions a second time as project files, and the project then counts
// as having a CLAUDE.md, so its AGENTS.md is not loaded
// (anthropics/claude-code#80580). `userHome` is the HOME the harness runs
// with. Exclusions the person already has are kept.
func excludeDefaultClaudeInstructions(root string, sessionID string, home string, userHome *string) error {
	if userHome == nil || !filepath.IsAbs(*userHome) {
		return nil
	}
	defaultConfig := filepath.Join(*userHome, ".claude")
	if workerRuntimePathEqual(defaultConfig, home) {
		return nil
	}
	path := filepath.Join(home, "settings.json")
	if !(privateStagedHome(root, sessionID, home) && regularFileOrAbsent(path)) {
		return nil
	}
	excluded := filepath.Join(defaultConfig, "CLAUDE.md")
	return editProfileJSON(path, "staged Claude settings", func(settings *jsonvalue.Object) error {
		excludes, err := subagentsArrayEntry(settings, "claudeMdExcludes",
			fmt.Sprintf("claudeMdExcludes in %s must be a JSON array", path))
		if err != nil {
			return err
		}
		if !slices.ContainsFunc(excludes, func(entry any) bool { return entry == excluded }) {
			excludes = append(excludes, excluded)
		}
		settings.Set("claudeMdExcludes", excludes)
		return nil
	})
}

func configureCodexMCPProfile(root string, sessionID string, home string, role *core.SubagentMcpRole, policy core.ExecutionPolicy, subtleSubagents bool, reviewTools bool, managedSubagent bool, utilMCP bool, githubSubscribe bool, sandbox *gitHarnessSandbox) (bool, error) {
	if !privateStagedHome(root, sessionID, home) {
		return false, nil
	}
	// The staged copy is session-private, so re-serializing it through a
	// structured table (which drops comments and formatting) is acceptable.
	path := filepath.Join(home, "config.toml")
	config, err := readStagedTOML(path, "parse staged Codex configuration")
	if err != nil {
		return false, err
	}
	changed, err := configureCodexMCPServers(config, path, root, role, policy, subtleSubagents, reviewTools, utilMCP, githubSubscribe)
	if err != nil {
		return false, err
	}
	if managedSubagent {
		disabled, err := disableCodexSubagentFeatures(config, path)
		if err != nil {
			return false, err
		}
		changed = disabled || changed
	}
	if sandbox != nil {
		permitted, err := configureCodexPermissions(config, path, policy, sandbox)
		if err != nil {
			return false, err
		}
		changed = permitted || changed
	}
	if changed {
		text, err := core.TOMLTableToString(config)
		if err != nil {
			return false, err
		}
		if err := core.AtomicWrite(path, []byte(text)); err != nil {
			return false, fmt.Errorf("write staged Codex configuration %s: %w", path, err)
		}
	}
	return true, nil
}

// codexSubagentDisabledFeatures are the Codex features that cost a managed
// child context, tools, network work or startup latency while doing nothing
// for a headless coding task (audited against Codex 0.170.0). `apps` adds
// hosted connector tools and guidance and can hold the first tool catalog on
// a cold connector fetch; `plugins` adds guidance and a background
// marketplace sync, though the staged home carries no plugin cache;
// `remote_plugin` and `tool_suggest` fetch plugin suggestions on the first
// turn and add an install tool; `image_generation` adds a ~500-token tool
// that spends image quota. AGENTS.md injection, staged skills and configured
// MCP servers do not depend on any of these. Flags that add nothing to a
// headless session (browser and computer use, skill search) are left alone.
// A child overrides the inherited user configuration, which still applies to
// top-level sessions; a project configuration or profile session override
// that enables a feature is a deliberate choice for that scope and still
// wins.
var codexSubagentDisabledFeatures = [5]string{
	"apps",
	"plugins",
	"remote_plugin",
	"tool_suggest",
	"image_generation",
}

// stagedTOMLTable is `table.entry(key).or_insert(Table).as_table_mut()`: the
// table under key, a new empty one when the key is missing, and false when
// the key holds something else. A Go map is shared, so edits need no
// write-back.
func stagedTOMLTable(table map[string]any, key string) (map[string]any, bool) {
	value, ok := table[key]
	if !ok {
		created := map[string]any{}
		table[key] = created
		return created, true
	}
	nested, ok := value.(map[string]any)
	return nested, ok
}

// disableCodexSubagentFeatures edits a decoded TOML table; it reports
// whether the configuration changed.
func disableCodexSubagentFeatures(config map[string]any, path string) (bool, error) {
	features, ok := stagedTOMLTable(config, "features")
	if !ok {
		return false, fmt.Errorf("features in %s must be a table", path)
	}
	changed := false
	for _, feature := range codexSubagentDisabledFeatures {
		if value, ok := features[feature]; !ok || value != false {
			features[feature] = false
			changed = true
		}
	}
	return changed, nil
}

// configureCodexMCPServers returns whether the configuration changed.
func configureCodexMCPServers(config map[string]any, path string, root string, role *core.SubagentMcpRole, policy core.ExecutionPolicy, subtleSubagents bool, reviewTools bool, utilMCP bool, githubSubscribe bool) (bool, error) {
	name := core.SubagentMCPServer
	if _, ok := config["mcp_servers"]; role == nil && !utilMCP && !ok {
		return false, nil
	}
	servers, ok := stagedTOMLTable(config, "mcp_servers")
	if !ok {
		return false, fmt.Errorf("mcp_servers in %s must be a table", path)
	}
	before, err := core.TOMLTableToString(servers)
	if err != nil {
		return false, err
	}
	delete(servers, core.LegacyClaudeMCPServer)
	if utilMCP {
		worker, err := helperExecutable(root)
		if err != nil {
			return false, err
		}
		server := map[string]any{
			"command": worker,
			"args":    subagentsStringArray(core.UtilMcpServerArgs(filepath.Join(root, UtilMCPSocket), core.HarnessKindCodex, githubSubscribe)),
		}
		if policy == core.ExecutionPolicyConfiguredApprovals {
			server["default_tools_approval_mode"] = "approve"
		}
		servers[core.UtilMCPServer] = server
	} else {
		delete(servers, core.UtilMCPServer)
	}
	if role == nil {
		_, removedAgents := servers[name]
		_, removedReview := servers[core.ReviewMCPServer]
		delete(servers, name)
		delete(servers, core.ReviewMCPServer)
		after, err := core.TOMLTableToString(servers)
		if err != nil {
			return false, err
		}
		return removedAgents || removedReview || after != before, nil
	}
	worker, err := helperExecutable(root)
	if err != nil {
		return false, fmt.Errorf("locate worker for Codex delegation: %w", err)
	}
	socket := filepath.Join(root, SubagentSocket)
	args := []any{
		"worker",
		"subagent-mcp",
		"--socket",
		socket,
		"--harness",
		"codex",
		"--role",
		role.ID(),
	}
	if !subtleSubagents {
		// Written only when off, so a launch offering both types keeps the
		// arguments an older worker accepts.
		args = append(args, "--subtle-subagents", "false")
	}
	server := map[string]any{
		"command": worker,
		"args":    args,
		// Expose the tools up front, including when code mode is enabled.
		"omit_tools_from": []any{"deferred"},
	}
	if policy == core.ExecutionPolicyConfiguredApprovals {
		server["default_tools_approval_mode"] = "approve"
	}
	servers[name] = server
	if reviewTools {
		// Unlike `mj-agents`, no `omit_tools_from`: Codex may defer these
		// tools until a search finds them, which suits tools needed only
		// before a push.
		review := map[string]any{
			"command": worker,
			"args":    subagentsStringArray(role.ReviewServerArgs(socket, "codex")),
		}
		if policy == core.ExecutionPolicyConfiguredApprovals {
			review["default_tools_approval_mode"] = "approve"
		}
		servers[core.ReviewMCPServer] = review
	} else {
		delete(servers, core.ReviewMCPServer)
	}

	// Keep delegation tools outside the code-mode executor so Codex suspends
	// inference until the actual MCP call returns.
	features, ok := stagedTOMLTable(config, "features")
	if !ok {
		return false, errors.New("features in staged Codex configuration must be a table")
	}
	codeMode, ok := features["code_mode"]
	if !ok {
		codeMode = map[string]any{}
		features["code_mode"] = codeMode
	}
	if enabled, isBool := codeMode.(bool); isBool {
		codeMode = map[string]any{"enabled": enabled}
		features["code_mode"] = codeMode
	}
	codeModeTable, ok := codeMode.(map[string]any)
	if !ok {
		return false, errors.New("features.code_mode in staged Codex configuration must be a table or boolean")
	}
	namespaces, ok := stagedTOMLArray(codeModeTable, "direct_only_tool_namespaces")
	if !ok {
		return false, errors.New("features.code_mode.direct_only_tool_namespaces must be an array")
	}
	const namespace = "mcp__mj_agents"
	if !slices.ContainsFunc(namespaces, func(value any) bool { return value == namespace }) {
		namespaces = append(namespaces, namespace)
	}
	codeModeTable["direct_only_tool_namespaces"] = namespaces
	return true, nil
}

func configureCodexProfile(root string, sessionID string, home string, environment map[string]string, role *core.SubagentMcpRole, policy core.ExecutionPolicy, subtleSubagents bool, reviewTools bool, managedSubagent bool, sandbox *gitHarnessSandbox, githubSubscribe bool) (bool, error) {
	if err := configureCodexMailboxHook(root, environment); err != nil {
		return false, err
	}
	return configureCodexMCPProfile(root, sessionID, home, role, policy, subtleSubagents, reviewTools, managedSubagent,
		true, githubSubscribe, sandbox)
}

// configureCodexMailboxHook puts the mailbox hook in codex-acp's per-thread
// config override. Its state trusts only this generated handler; using
// Codex's global trust bypass would also enable untrusted handlers from the
// user's and project's config layers.
func configureCodexMailboxHook(root string, environment map[string]string) error {
	// Codex's Windows command hooks run through its shell. Until the bridge
	// launches the worker directly, mailbox wakes wait for the turn boundary.
	if runtime.GOOS == "windows" {
		return removeCodexMailboxHook(environment)
	}
	if !filepath.IsAbs(root) {
		return errors.New("Codex worker root must be absolute")
	}
	worker, err := os.Executable()
	if err != nil {
		return fmt.Errorf("locate worker for Codex mailbox hook: %w", err)
	}
	socket := filepath.Join(root, "control.sock")
	command := fmt.Sprintf("%s%s worker mailbox-hook --socket %s --event PostToolUse",
		codexMailboxHookMarker, core.PosixQuote(worker), core.PosixQuote(socket))
	config := jsonvalue.Object{}
	if existing, ok := core.LookupEnvironment(environment, subagentsCodexConfigEnv); ok {
		value, err := jsonvalue.Parse([]byte(existing))
		object, isObject := value.(jsonvalue.Object)
		if err != nil || !isObject {
			return fmt.Errorf("%s must be a JSON object for mailbox hooks", subagentsCodexConfigEnv)
		}
		config = object
	}
	hooks, err := subagentsObjectEntry(&config, "hooks", "hooks in CODEX_CONFIG must be a JSON object")
	if err != nil {
		return err
	}
	groups, err := subagentsArrayEntry(&hooks, "PostToolUse", "hooks.PostToolUse in CODEX_CONFIG must be a JSON array")
	if err != nil {
		return err
	}
	groupIndex, handlerIndex := -1, -1
	for index, group := range groups {
		groupObject, ok := group.(jsonvalue.Object)
		if !ok {
			continue
		}
		value, _ := groupObject.Get("hooks")
		handlers, ok := value.([]any)
		if !ok {
			continue
		}
		position := slices.IndexFunc(handlers, func(handler any) bool {
			return subagentsIsMailboxHandler(handler, codexMailboxHookMarker)
		})
		if position < 0 {
			continue
		}
		handler := handlers[position].(jsonvalue.Object)
		handler.Set("command", command)
		handler.Set("timeout", core.MailboxHookTimeoutSecs)
		handlers[position] = handler
		groupObject.Set("hooks", handlers)
		groups[index] = groupObject
		groupIndex, handlerIndex = index, position
		break
	}
	if groupIndex < 0 {
		groups = append(groups, jsonvalue.Object{
			{Key: "hooks", Value: []any{jsonvalue.Object{
				{Key: "type", Value: "command"},
				{Key: "command", Value: command},
				{Key: "timeout", Value: core.MailboxHookTimeoutSecs},
			}}},
		})
		groupIndex, handlerIndex = len(groups)-1, 0
	}
	hooks.Set("PostToolUse", groups)
	hash, err := codexMailboxHookHash(command)
	if err != nil {
		return err
	}
	state, err := subagentsObjectEntry(&hooks, "state", "hooks.state in CODEX_CONFIG must be a JSON object")
	if err != nil {
		return err
	}
	state.Set(fmt.Sprintf("/<session-flags>/config.toml:post_tool_use:%d:%d", groupIndex, handlerIndex),
		jsonvalue.Object{{Key: "enabled", Value: true}, {Key: "trusted_hash", Value: hash}})
	hooks.Set("state", state)
	config.Set("hooks", hooks)
	encoded, err := jsonvalue.Marshal(config)
	if err != nil {
		return err
	}
	applyEnvOverrides(environment, map[string]string{subagentsCodexConfigEnv: string(encoded)})
	return nil
}

// A moved or reloaded session can retain our old per-thread hook. Remove only
// that handler and keep the trust-state indices of other handlers aligned.
func removeCodexMailboxHook(environment map[string]string) error {
	existing, present := core.LookupEnvironment(environment, subagentsCodexConfigEnv)
	if !present {
		return nil
	}
	parsed, err := jsonvalue.Parse([]byte(existing))
	config, ok := parsed.(jsonvalue.Object)
	if err != nil || !ok {
		return fmt.Errorf("%s must be a JSON object for mailbox hooks", subagentsCodexConfigEnv)
	}
	hooksValue, present := config.Get("hooks")
	if !present {
		return nil
	}
	hooks, ok := hooksValue.(jsonvalue.Object)
	if !ok {
		return errors.New("hooks in CODEX_CONFIG must be a JSON object")
	}
	groupValue, present := hooks.Get("PostToolUse")
	if !present {
		return nil
	}
	groups, ok := groupValue.([]any)
	if !ok {
		return errors.New("hooks.PostToolUse in CODEX_CONFIG must be a JSON array")
	}
	type hookPositions struct {
		group    int
		handlers map[int]int
	}
	positions := make(map[int]hookPositions, len(groups))
	keptGroups := make([]any, 0, len(groups))
	changed := false
	for oldGroup, group := range groups {
		position := hookPositions{group: len(keptGroups)}
		groupObject, isObject := group.(jsonvalue.Object)
		if isObject {
			value, _ := groupObject.Get("hooks")
			if handlers, isArray := value.([]any); isArray {
				position.handlers = make(map[int]int, len(handlers))
				kept := make([]any, 0, len(handlers))
				removed := false
				for oldHandler, handler := range handlers {
					if subagentsIsMailboxHandler(handler, codexMailboxHookMarker) {
						changed, removed = true, true
						continue
					}
					position.handlers[oldHandler] = len(kept)
					kept = append(kept, handler)
				}
				if removed {
					if len(kept) == 0 {
						position.group = -1
						positions[oldGroup] = position
						continue
					}
					groupObject.Set("hooks", kept)
					group = groupObject
				}
			}
		}
		positions[oldGroup] = position
		keptGroups = append(keptGroups, group)
	}
	if !changed {
		return nil
	}
	hooks.Set("PostToolUse", keptGroups)
	if stateValue, present := hooks.Get("state"); present {
		state, ok := stateValue.(jsonvalue.Object)
		if !ok {
			return errors.New("hooks.state in CODEX_CONFIG must be a JSON object")
		}
		const prefix = "/<session-flags>/config.toml:post_tool_use:"
		adjusted := jsonvalue.Object{}
		for _, member := range state {
			suffix, isHook := strings.CutPrefix(member.Key, prefix)
			groupText, handlerText, hasHandler := strings.Cut(suffix, ":")
			groupIndex, groupErr := strconv.Atoi(groupText)
			handlerIndex, handlerErr := strconv.Atoi(handlerText)
			position, known := positions[groupIndex]
			if isHook && hasHandler && groupErr == nil && handlerErr == nil && known {
				if position.group < 0 {
					continue
				}
				if position.handlers != nil {
					var kept bool
					handlerIndex, kept = position.handlers[handlerIndex]
					if !kept {
						continue
					}
				}
				member.Key = fmt.Sprintf("%s%d:%d", prefix, position.group, handlerIndex)
			}
			adjusted = append(adjusted, member)
		}
		hooks.Set("state", adjusted)
	}
	config.Set("hooks", hooks)
	encoded, err := jsonvalue.Marshal(config)
	if err != nil {
		return err
	}
	applyEnvOverrides(environment, map[string]string{subagentsCodexConfigEnv: string(encoded)})
	return nil
}

// codexMailboxHookHash matches Codex 0.159.1's hook identity hash for the
// generated command hook.
func codexMailboxHookHash(command string) (string, error) {
	// Rust passes the identity through a TOML value, whose tables are
	// sorted, before canonicalizing it; canonicalizing sorts it the same way.
	identity := jsonvalue.Object{
		{Key: "event_name", Value: "post_tool_use"},
		{Key: "hooks", Value: []any{jsonvalue.Object{
			{Key: "type", Value: "command"},
			{Key: "command", Value: command},
			{Key: "timeout", Value: core.MailboxHookTimeoutSecs},
			{Key: "async", Value: false},
		}}},
	}
	serialized, err := jsonvalue.Marshal(canonicalizeJSON(identity))
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(serialized)
	return "sha256:" + hex.EncodeToString(digest[:]), nil
}

func canonicalizeJSON(value any) any {
	switch value := value.(type) {
	case jsonvalue.Object:
		entries := slices.Clone(value)
		slices.SortStableFunc(entries, func(left, right jsonvalue.Member) int { return strings.Compare(left.Key, right.Key) })
		canonical := jsonvalue.Object{}
		for _, entry := range entries {
			canonical.Set(entry.Key, canonicalizeJSON(entry.Value))
		}
		return canonical
	case []any:
		items := make([]any, len(value))
		for i, item := range value {
			items[i] = canonicalizeJSON(item)
		}
		return items
	}
	return value
}

const subagentQueue = "subagents.json"

const maxSocketTasks = 96
const longSocketTasks = 32
const controlSocketTasks = core.SubagentControlRequestSlots
const socketIODeadline = 2 * time.Second

// socketAdmission is two tokio semaphores: a buffered channel holds one
// token per admitted socket task.
type socketAdmission struct {
	long    chan struct{}
	control chan struct{}
}

func defaultSocketAdmission() *socketAdmission {
	return &socketAdmission{
		long:    make(chan struct{}, longSocketTasks),
		control: make(chan struct{}, controlSocketTasks),
	}
}

func subagentReplyDeadline(request *core.SubagentToolRequest) time.Time {
	// A caller can shorten the worker's existing wait, never extend it.
	// The in-process utility has no socket deadline.
	latest := time.Now().Add(workermcp.ReplyTimeout)
	if request.ReplyDeadlineMs != nil {
		latest = time.UnixMilli(min(latest.UnixMilli(), *request.ReplyDeadlineMs))
	}
	return latest.Add(-workermcp.WorkerReplyMargin)
}

// Recheck under the queue lock after any wait for the relay writer.
func subagentAdmissionRefusal(ctx context.Context, request *core.SubagentToolRequest) (*core.SubagentToolResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if request.ReplyDeadlineMs == nil || time.Now().Before(subagentReplyDeadline(request)) {
		return nil, nil
	}
	return &core.SubagentToolResult{RequestID: request.RequestID, CompletedAtMs: core.EpochMillis(), IsError: true,
		Message: "Sub-agent request was not accepted: too little time remains to answer it. Retry the request."}, nil
}

// queueState is the durable sub-agent queue (serde deny_unknown_fields; its
// wire form is queueStateWire).
type queueState struct {
	// requests are the outstanding requests, and the only record of which
	// requests are outstanding: a daemon completion for any other ID is
	// dropped. Every per-request set below describes a request held here and
	// ends with it, in dropRequest.
	requests    map[string]core.SubagentToolRequest
	results     map[string]core.SubagentToolResult
	completions map[string]core.SubagentCompletion
	// callerAcknowledged are completions whose caller is gone (see
	// callerLeft). The name is the stored one: callers used to send an
	// acknowledgement.
	callerAcknowledged map[string]struct{}
	daemonAcknowledged map[string]struct{}
	// legacyDeliveredToWaiter decodes queue files from older workers without
	// using their delivery decisions; it is never written.
	legacyDeliveredToWaiter map[string]bool
	// mutatingAdmissionOpen is protected by the same lock as `requests`,
	// making gate closure atomic with queue admission. Old queue files
	// default to the open state.
	mutatingAdmissionOpen bool
	// collections are the daemon's reads of this queue since this worker
	// started. It lives under the queue's lock so a request is either in a
	// read or after it. Not serialized.
	collections subagentsCollections
	// generation is not serialized.
	generation uint64
	// claimedRequests are requests the daemon claimed before executing
	// them. Only a claimed request whose action is free of side effects may
	// be withdrawn: any other may already have taken effect.
	claimedRequests map[string]struct{}
	// answeredWithoutAck are requests whose caller no longer waits for the
	// reply (see callerLeft). Completion moves them to callerAcknowledged.
	answeredWithoutAck map[string]struct{}
	// peerAcceptedRequests are requests a colocated target worker explicitly
	// accepted. This is distinct from answeredWithoutAck: an outcome-unknown
	// send is also answered before it completes, but no target accepted
	// it, so a retry must not claim status "accepted" for it.
	peerAcceptedRequests map[string]struct{}
	// peerMailboxRoutedRequests are requests committed to the mailbox route
	// because a colocated target proved Hello protocol 101. Persisted before
	// the first SubmitPeerMailbox byte; the daemon must never use the legacy
	// prompt route for them, even before it publishes the target's protocol.
	peerMailboxRoutedRequests map[string]struct{}
	// peerMailboxEventKeys maps a mailbox-routed request to the event key
	// its peer attempt used.
	peerMailboxEventKeys map[string]string
	// peerDeliveryUnconfirmed are requests whose SubmitPeerMailbox may have
	// reached the target but whose acceptance is not confirmed. Persisted
	// atomically with peerMailboxRoutedRequests before the frame is written;
	// cleared on confirmed acceptance, explicit refusal, or completion.
	// Never withdrawn while set.
	peerDeliveryUnconfirmed map[string]struct{}
	// peerSendInFlight is the one serveOne currently submitting or
	// withdrawing a peer send, in this process. Another call for the same
	// request must wait instead of running a second delivery or a
	// withdrawal alongside it. Not serialized.
	peerSendInFlight map[string]struct{}
	// unconfirmedSendOrder is the unconfirmed (request_id, event_key) sends
	// per target session, in submission order.
	unconfirmedSendOrder map[string][][2]string
	// pendingLocalReviewRequests are the active RequestReview request IDs.
	pendingLocalReviewRequests map[string]struct{}
}

// queueStateWire is queueState's serde form, fields in declaration order.
type queueStateWire struct {
	Requests                   map[string]core.SubagentToolRequest `json:"requests"`
	Results                    map[string]core.SubagentToolResult  `json:"results"`
	Completions                map[string]core.SubagentCompletion  `json:"completions"`
	CallerAcknowledged         []string                            `json:"caller_acknowledged"`
	DaemonAcknowledged         []string                            `json:"daemon_acknowledged"`
	LegacyDeliveredToWaiter    map[string]bool                     `json:"delivered_to_waiter,omitempty"`
	MutatingAdmissionOpen      bool                                `json:"mutating_admission_open"`
	ClaimedRequests            []string                            `json:"claimed_requests"`
	AnsweredWithoutAck         []string                            `json:"answered_without_ack"`
	PeerAcceptedRequests       []string                            `json:"peer_accepted_requests"`
	PeerMailboxRoutedRequests  []string                            `json:"peer_mailbox_routed_requests"`
	PeerMailboxEventKeys       map[string]string                   `json:"peer_mailbox_event_keys"`
	PeerDeliveryUnconfirmed    []string                            `json:"peer_delivery_unconfirmed"`
	UnconfirmedSendOrder       map[string][][2]string              `json:"unconfirmed_send_order"`
	PendingLocalReviewRequests []string                            `json:"pending_local_review_requests"`
}

func defaultQueueState() queueState {
	return queueState{
		requests:                map[string]core.SubagentToolRequest{},
		results:                 map[string]core.SubagentToolResult{},
		completions:             map[string]core.SubagentCompletion{},
		callerAcknowledged:      map[string]struct{}{},
		daemonAcknowledged:      map[string]struct{}{},
		legacyDeliveredToWaiter: map[string]bool{},
		mutatingAdmissionOpen:   true,

		claimedRequests:            map[string]struct{}{},
		answeredWithoutAck:         map[string]struct{}{},
		peerAcceptedRequests:       map[string]struct{}{},
		peerMailboxRoutedRequests:  map[string]struct{}{},
		peerMailboxEventKeys:       map[string]string{},
		peerDeliveryUnconfirmed:    map[string]struct{}{},
		peerSendInFlight:           map[string]struct{}{},
		unconfirmedSendOrder:       map[string][][2]string{},
		pendingLocalReviewRequests: map[string]struct{}{},
	}
}

func defaultMutatingAdmission() bool { return true }

// unavailableReply is what one serialized decision under the queue lock
// does with a request whose daemon stopped collecting requests.
//
//sumtype:decl
type unavailableReply interface{ isUnavailableReply() }

// unavailableReplyAnswered: the caller has its answer, and the queue already
// records whatever that answer leaves outstanding.
type unavailableReplyAnswered struct{ answer subagentAnswer }

// unavailableReplyStillConnected: a daemon poll reconnected before the
// queue lock was taken; keep waiting.
type unavailableReplyStillConnected struct{}

// unavailableReplyPeerSendInFlight: a peer submission currently owns the
// request; wait for it to settle.
type unavailableReplyPeerSendInFlight struct{}

// unavailableReplyPeerAccepted: a colocated target confirmed acceptance;
// answer from that fact.
type unavailableReplyPeerAccepted struct{}

func (unavailableReplyAnswered) isUnavailableReply()         {}
func (unavailableReplyStillConnected) isUnavailableReply()   {}
func (unavailableReplyPeerSendInFlight) isUnavailableReply() {}
func (unavailableReplyPeerAccepted) isUnavailableReply()     {}

// subagentAnswer is what a socket call answers: whether the request stays
// accepted, and the result.
type subagentAnswer struct {
	accepted bool
	result   *core.SubagentToolResult
}

// peerSendPlan is one accelerated send, decided and durably recorded with
// its queue write.
type peerSendPlan struct {
	send preparedPeerSend
	// afterEventKeys is the single unconfirmed predecessor key, if any. By
	// FIFO induction a target holding that newest predecessor has every
	// earlier one too, so the wire list stays at zero or one key even after
	// a long daemon-only stretch.
	afterEventKeys []string
	// alreadyAccepted: a colocated target already accepted this request, so
	// a retry returns the same synthetic acceptance without sending the
	// event again.
	alreadyAccepted bool
	// guard is the exclusive right to submit this request; its holder
	// releases it.
	guard *peerSendInFlightGuard
}

// peerSendAttempt is the identity of one peer submission attempt.
type peerSendAttempt struct {
	requestID      string
	send           *preparedPeerSend
	afterEventKeys []string
}

// peerSendInFlightGuard releases the peer-send claim and wakes every caller
// waiting on it (Rust's Drop of PeerSendInFlightGuard). release is
// idempotent; every path that holds the guard releases it.
type peerSendInFlightGuard struct {
	cell        *queueStateCell
	completed   *async.WatchCell[struct{}]
	generations *async.WatchCell[uint64]
	requestID   string
	released    sync.Once
}

func (g *peerSendInFlightGuard) release() {
	g.released.Do(func() {
		g.cell.mu.Lock()
		if _, inFlight := g.cell.state.peerSendInFlight[g.requestID]; inFlight {
			delete(g.cell.state.peerSendInFlight, g.requestID)
			// The feed hid this request while the peer send was in flight.
			// A generation bump makes the next WaitForChange and poll
			// publish it (with its settled route) immediately.
			g.cell.state.generation++
			g.generations.SendReplace(g.cell.state.generation)
		}
		g.cell.mu.Unlock()
		g.completed.SendReplace(struct{}{})
	})
}

// peerSendClaim is, under the queue lock, the outcome of trying to own a
// peer send.
type peerSendClaim int

const (
	peerSendClaimAcquired peerSendClaim = iota
	peerSendClaimBusy
	peerSendClaimAlreadyAccepted
	// peerSendClaimDaemonClaimed: the daemon already claimed this request;
	// never submit over the peer socket beside that claim.
	peerSendClaimDaemonClaimed
)

// claimedSubagentRequests is the daemon's atomic claim result: the IDs still
// queued, plus which of them are already committed to the peer mailbox
// route.
type claimedSubagentRequests struct {
	claimed                        []string
	peerAcceptedRequestIDs         []string
	peerMayHaveDeliveredRequestIDs []string
	peerEventKeys                  map[string]string
}

// claimRequestsPeerSendInFlight is why a claim could not be answered: a peer
// submission owns these IDs right now; retry the claim after it settles
// instead of retiring them as withdrawn. A failure to persist is any other
// error.
type claimRequestsPeerSendInFlight struct{ ids []string }

func (e *claimRequestsPeerSendInFlight) Error() string {
	return "sub-agent requests are being submitted to a colocated peer: " + strings.Join(e.ids, ", ")
}

// peerSendReclaim is, under the queue lock in reclaimPeerSend, the outcome
// of taking over a peer send, including a completed reply.
type peerSendReclaim struct {
	claim peerSendClaim
	// guard and afterEventKeys are set when acquired.
	guard          *peerSendInFlightGuard
	afterEventKeys []string
	// completed is the reply when the request already completed.
	completed *core.SubagentToolResult
	// withdrawn: another caller withdrew the queued request during an
	// outage before this caller could reclaim it; never deliver it now.
	withdrawn bool
}

// confirmUnconfirmedSends removes this send and every predecessor the
// target just proved it holds.
//
// Delivery is FIFO per target, so a target holding the newest predecessor
// also holds every earlier entry; the whole prefix through this request can
// go at once.
func confirmUnconfirmedSends(state *queueState, targetID, requestID string, afterEventKeys []string) bool {
	order, ok := state.unconfirmedSendOrder[targetID]
	if !ok {
		return false
	}
	before := len(order)
	requestIndex := slices.IndexFunc(order, func(send [2]string) bool { return send[0] == requestID })
	provenIndex := -1
	if len(afterEventKeys) > 0 {
		provenIndex = slices.IndexFunc(order, func(send [2]string) bool { return send[1] == afterEventKeys[0] })
	}
	if cut := max(requestIndex, provenIndex); cut >= 0 {
		order = slices.Delete(order, 0, cut+1)
	}
	changed := len(order) != before
	if len(order) == 0 {
		delete(state.unconfirmedSendOrder, targetID)
	} else {
		state.unconfirmedSendOrder[targetID] = order
	}
	return changed
}

// boundUnconfirmedOrder keeps the unconfirmed order bounded without
// weakening FIFO evidence.
//
// The tail and every request still queued stay: the tail is the newest
// predecessor other sends name, and a queued request has not been accounted
// for anywhere else. Older entries whose request already completed are
// implied by the tail, so they are the only ones dropped.
func boundUnconfirmedOrder(state *queueState) bool {
	bounded := map[string][][2]string{}
	changed := false
	for target, order := range state.unconfirmedSendOrder {
		for len(order) > core.RelayRetryIDRetention {
			tail := order[len(order)-1][0]
			index := slices.IndexFunc(order, func(send [2]string) bool {
				_, queued := state.requests[send[0]]
				return send[0] != tail && !queued
			})
			if index < 0 {
				break
			}
			order = slices.Delete(order, index, index+1)
			changed = true
		}
		if len(order) > 0 {
			bounded[target] = order
		}
	}
	state.unconfirmedSendOrder = bounded
	return changed
}

// removeUnconfirmedSend drops a withdrawn or failed request from its
// target's unconfirmed send order.
func removeUnconfirmedSend(state *queueState, requestID string) {
	for target, order := range state.unconfirmedSendOrder {
		order = slices.DeleteFunc(order, func(send [2]string) bool { return send[0] == requestID })
		if len(order) == 0 {
			delete(state.unconfirmedSendOrder, target)
		} else {
			state.unconfirmedSendOrder[target] = order
		}
	}
}

// sendResultConfirmsDelivery reports whether a completed send_message reply
// proves the target received the event. Both mailbox routes answer
// "accepted" or "submitted" once the event is durable, while "queued" only
// means the daemon has not swept it yet.
func sendResultConfirmsDelivery(message string) bool {
	var value map[string]json.RawMessage
	if json.Unmarshal([]byte(message), &value) != nil {
		return false
	}
	var status string
	if json.Unmarshal(value["status"], &status) != nil {
		return false
	}
	return status == "accepted" || status == "submitted"
}

// subagentsJSONMessage encodes a refusal's members in order, as serde_json's
// json! does.
func subagentsJSONMessage(members jsonvalue.Object) string {
	message, err := jsonvalue.Marshal(members)
	if err != nil {
		panic(fmt.Sprintf("refusal message serializes: %v", err))
	}
	return string(message)
}

// daemonUnavailableResult is the refusal a caller reads when the daemon is
// not collecting requests and this one had no effect: it was never claimed,
// or its action has none.
func daemonUnavailableResult(requestID, tool string, seconds uint64) *core.SubagentToolResult {
	return &core.SubagentToolResult{
		RequestID:     requestID,
		CompletedAtMs: core.EpochMillis(),
		IsError:       true,
		Message: subagentsJSONMessage(jsonvalue.Object{
			{Key: "status", Value: "daemon_unavailable"},
			{Key: "accepted", Value: false},
			{Key: "tool", Value: tool},
			{Key: "daemon_disconnected_seconds", Value: seconds},
			{Key: "will_notify_on_return", Value: true},
			{Key: "error", Value: fmt.Sprintf("Mjolnir is not collecting this session's requests (for %ds), so %s returned no result and changed nothing. Continue with local work or wait; Mjolnir will notify you via mailbox as soon as the daemon resumes collecting requests so you can retry.", seconds, tool)},
		}),
	}
}

// acceleratedSendResult is the immediate answer for a send the colocated
// target already accepted.
//
// The shape matches the daemon's post-#1717 subagent_message_result for a
// mailbox delivery, except that status is "accepted": unlike the daemon,
// which has only queued an outbox row when it answers, the target worker
// has already accepted the event into its durable relay.
func acceleratedSendResult(send *preparedPeerSend, requestID string, mailboxDelivery *core.MailboxDeliveryMode) *core.SubagentToolResult {
	message := jsonvalue.Object{
		{Key: "status", Value: "accepted"},
		{Key: "via", Value: "mailbox"},
		{Key: "event_key", Value: send.eventKey},
	}
	if send.target.ownChild {
		message.Set("child_session_id", send.target.peer.SessionID)
	} else {
		message.Set("session_id", send.target.peer.SessionID)
		message.Set("turn_id", nil)
	}
	if send.target.peer.TaskName != nil {
		if title := strings.TrimSpace(core.BoundedOneLine(*send.target.peer.TaskName, core.MessageNameChars)); title != "" {
			message.Set("session_title", title)
		}
	}
	if mailboxDelivery != nil {
		message.Set("mailbox_delivery", string(*mailboxDelivery))
	}
	if note, ok := core.MailboxDeliveryNote(mailboxDelivery); ok {
		message.Set("note", note)
	}
	return &core.SubagentToolResult{
		RequestID:     requestID,
		CompletedAtMs: core.EpochMillis(),
		IsError:       false,
		Message:       subagentsJSONMessage(message),
	}
}

// localHandbackResult is a handback answered by this worker without the
// daemon.
func localHandbackResult(requestID string, isError bool, message string) core.SubagentToolResult {
	return core.SubagentToolResult{
		RequestID:     requestID,
		CompletedAtMs: core.EpochMillis(),
		IsError:       isError,
		Message:       message,
	}
}

// localHandbackOutcome is what a local handback attempt did: handled is set
// when the worker answered the call itself; otherwise the daemon owns the
// request, and checked says whether the classifier gate already ran for it.
type localHandbackOutcome struct {
	handled *core.SubagentToolResult
	checked bool
}

// daemonUnavailableOutcomeUnknownResult is the answer for a request the
// daemon claimed before it vanished. Its side effect may already have
// happened, so it must not be retried blindly.
func daemonUnavailableOutcomeUnknownResult(requestID, tool string, seconds uint64) *core.SubagentToolResult {
	return &core.SubagentToolResult{
		RequestID:     requestID,
		CompletedAtMs: core.EpochMillis(),
		IsError:       true,
		Message: subagentsJSONMessage(jsonvalue.Object{
			{Key: "status", Value: "daemon_unavailable_outcome_unknown"},
			{Key: "accepted", Value: true},
			{Key: "claimed", Value: true},
			{Key: "request_id", Value: requestID},
			{Key: "tool", Value: tool},
			{Key: "daemon_disconnected_seconds", Value: seconds},
			{Key: "will_notify_on_return", Value: true},
			{Key: "error", Value: fmt.Sprintf("The Mjolnir daemon claimed this %s request before stopping collection, so its outcome is unknown. Do not retry a mutating call; wait for the daemon-return mailbox notification and then inspect state with list_agents (child_session_id or spawn_request_id for a specific child, include_stopped true for closed children).", tool)},
		}),
	}
}

// dropRequest ends an outstanding request: it removes the request and every
// fact that described it. Withdrawal and completion are the only two ways a
// request ends, and both end it here.
func (s *queueState) dropRequest(id string) {
	delete(s.requests, id)
	delete(s.claimedRequests, id)
	delete(s.answeredWithoutAck, id)
	delete(s.peerAcceptedRequests, id)
	delete(s.peerMailboxRoutedRequests, id)
	delete(s.peerMailboxEventKeys, id)
	delete(s.peerDeliveryUnconfirmed, id)
	delete(s.pendingLocalReviewRequests, id)
}

// callerLeft records that no caller waits for the reply to id, so that only
// the daemon still holds its admission slot. An outstanding request stays
// outstanding, and its completion transfers the receipt.
//
// The mark needs no queue write of its own: the next write saves it, and
// SubagentEndpointOpen makes it for every request of an earlier worker.
func (s *queueState) callerLeft(id string) {
	if _, queued := s.requests[id]; queued {
		s.answeredWithoutAck[id] = struct{}{}
	} else if _, completed := s.completions[id]; completed {
		s.callerAcknowledged[id] = struct{}{}
	}
}

// clone is Rust's derive(Clone): every map is copied.
func (s *queueState) clone() queueState {
	return queueState{
		requests:                subagentsCloneMap(s.requests),
		results:                 subagentsCloneMap(s.results),
		completions:             subagentsCloneMap(s.completions),
		callerAcknowledged:      subagentsCloneMap(s.callerAcknowledged),
		daemonAcknowledged:      subagentsCloneMap(s.daemonAcknowledged),
		legacyDeliveredToWaiter: subagentsCloneMap(s.legacyDeliveredToWaiter),
		mutatingAdmissionOpen:   s.mutatingAdmissionOpen,
		collections:             s.collections,
		generation:              s.generation,

		claimedRequests:            subagentsCloneMap(s.claimedRequests),
		answeredWithoutAck:         subagentsCloneMap(s.answeredWithoutAck),
		peerAcceptedRequests:       subagentsCloneMap(s.peerAcceptedRequests),
		peerMailboxRoutedRequests:  subagentsCloneMap(s.peerMailboxRoutedRequests),
		peerMailboxEventKeys:       subagentsCloneMap(s.peerMailboxEventKeys),
		peerDeliveryUnconfirmed:    subagentsCloneMap(s.peerDeliveryUnconfirmed),
		peerSendInFlight:           subagentsCloneMap(s.peerSendInFlight),
		unconfirmedSendOrder:       subagentsCloneSendOrder(s.unconfirmedSendOrder),
		pendingLocalReviewRequests: subagentsCloneMap(s.pendingLocalReviewRequests),
	}
}

// subagentsCloneSendOrder copies the per-target send orders, each list its
// own.
func subagentsCloneSendOrder(orders map[string][][2]string) map[string][][2]string {
	clone := make(map[string][][2]string, len(orders))
	for target, order := range orders {
		clone[target] = slices.Clone(order)
	}
	return clone
}

// subagentsCloneMap is maps.Clone that never returns nil, so the copy can
// take writes.
func subagentsCloneMap[K comparable, V any](m map[K]V) map[K]V {
	clone := make(map[K]V, len(m))
	maps.Copy(clone, m)
	return clone
}

// MarshalJSON writes the serialized fields; delivered_to_waiter is never
// written.
func (s queueState) MarshalJSON() ([]byte, error) {
	wire := queueStateWire{
		Requests:              s.requests,
		Results:               s.results,
		Completions:           s.completions,
		CallerAcknowledged:    subagentsSortedSet(s.callerAcknowledged),
		DaemonAcknowledged:    subagentsSortedSet(s.daemonAcknowledged),
		MutatingAdmissionOpen: s.mutatingAdmissionOpen,

		ClaimedRequests:            subagentsSortedSet(s.claimedRequests),
		AnsweredWithoutAck:         subagentsSortedSet(s.answeredWithoutAck),
		PeerAcceptedRequests:       subagentsSortedSet(s.peerAcceptedRequests),
		PeerMailboxRoutedRequests:  subagentsSortedSet(s.peerMailboxRoutedRequests),
		PeerMailboxEventKeys:       s.peerMailboxEventKeys,
		PeerDeliveryUnconfirmed:    subagentsSortedSet(s.peerDeliveryUnconfirmed),
		UnconfirmedSendOrder:       s.unconfirmedSendOrder,
		PendingLocalReviewRequests: subagentsSortedSet(s.pendingLocalReviewRequests),
	}
	if wire.UnconfirmedSendOrder == nil {
		wire.UnconfirmedSendOrder = map[string][][2]string{}
	}
	if wire.PeerMailboxEventKeys == nil {
		wire.PeerMailboxEventKeys = map[string]string{}
	}
	if wire.Requests == nil {
		wire.Requests = map[string]core.SubagentToolRequest{}
	}
	if wire.Results == nil {
		wire.Results = map[string]core.SubagentToolResult{}
	}
	if wire.Completions == nil {
		wire.Completions = map[string]core.SubagentCompletion{}
	}
	return workerRuntimeMarshalJSON(wire)
}

// UnmarshalJSON decodes a queue file: every field defaults, unknown fields
// are refused, and mutating admission defaults to open.
func (s *queueState) UnmarshalJSON(data []byte) error {
	wire := queueStateWire{MutatingAdmissionOpen: defaultMutatingAdmission()}
	if err := workerRuntimeDecodeStrict(data, &wire); err != nil {
		return err
	}
	state := defaultQueueState()
	maps.Copy(state.requests, wire.Requests)
	maps.Copy(state.results, wire.Results)
	maps.Copy(state.completions, wire.Completions)
	for _, id := range wire.CallerAcknowledged {
		state.callerAcknowledged[id] = struct{}{}
	}
	for _, id := range wire.DaemonAcknowledged {
		state.daemonAcknowledged[id] = struct{}{}
	}
	maps.Copy(state.legacyDeliveredToWaiter, wire.LegacyDeliveredToWaiter)
	state.mutatingAdmissionOpen = wire.MutatingAdmissionOpen
	for _, id := range wire.ClaimedRequests {
		state.claimedRequests[id] = struct{}{}
	}
	for _, id := range wire.AnsweredWithoutAck {
		state.answeredWithoutAck[id] = struct{}{}
	}
	for _, id := range wire.PeerAcceptedRequests {
		state.peerAcceptedRequests[id] = struct{}{}
	}
	for _, id := range wire.PeerMailboxRoutedRequests {
		state.peerMailboxRoutedRequests[id] = struct{}{}
	}
	maps.Copy(state.peerMailboxEventKeys, wire.PeerMailboxEventKeys)
	for _, id := range wire.PeerDeliveryUnconfirmed {
		state.peerDeliveryUnconfirmed[id] = struct{}{}
	}
	for target, order := range wire.UnconfirmedSendOrder {
		state.unconfirmedSendOrder[target] = slices.Clone(order)
	}
	for _, id := range wire.PendingLocalReviewRequests {
		state.pendingLocalReviewRequests[id] = struct{}{}
	}
	*s = state
	return nil
}

// subagentsSortedSet is a BTreeSet<String> as serde writes it: a sorted
// array, `[]` when empty.
func subagentsSortedSet(set map[string]struct{}) []string {
	sorted := slices.Sorted(maps.Keys(set))
	if sorted == nil {
		return []string{}
	}
	return sorted
}

// subagentsCollections is how often and how recently the daemon has read
// the queue.
type subagentsCollections struct {
	count uint64
	last  *time.Time
}

// queueStateCell is Rust's Arc<Mutex<QueueState>>.
type queueStateCell struct {
	mu    sync.Mutex
	state queueState
}

// subagentHandbackGate is tokio's Mutex<()> behind an Arc: a channel with
// room for one holder. references counts the handback calls that have
// taken the gate, holding it or waiting for it, as Arc::strong_count does
// for Rust's per-call clones.
type subagentHandbackGate struct {
	slot       chan struct{}
	references atomic.Int64
}

func newSubagentHandbackGate() *subagentHandbackGate {
	return &subagentHandbackGate{slot: make(chan struct{}, 1)}
}

// lock waits for the gate; the returned function releases it and drops the
// call's reference.
func (g *subagentHandbackGate) lock(ctx context.Context) (func(), error) {
	g.references.Add(1)
	select {
	case g.slot <- struct{}{}:
		return func() {
			<-g.slot
			g.references.Add(-1)
		}, nil
	case <-ctx.Done():
		g.references.Add(-1)
		return nil, ctx.Err()
	}
}

// requestSlot is the sender queue's state of one request, for the delivery
// machine's claims.
func (s *queueState) requestSlot(id string) core.RequestSlot {
	_, queued := s.requests[id]
	_, peerInFlight := s.peerSendInFlight[id]
	_, peerAccepted := s.peerAcceptedRequests[id]
	_, daemonClaimed := s.claimedRequests[id]
	_, peerMailboxRouted := s.peerMailboxRoutedRequests[id]
	return core.RequestSlot{
		Queued:            queued,
		PeerInFlight:      peerInFlight,
		PeerAccepted:      peerAccepted,
		DaemonClaimed:     daemonClaimed,
		PeerMailboxRouted: peerMailboxRouted,
	}
}

// SubagentEndpoint is the worker side of the sub-agent queue. Copies share
// the queue, as Rust's Clone does.
type SubagentEndpoint struct {
	writers      *cellWriters
	path         string
	admission    *socketAdmission
	relay        *RelayCell
	subagentKind *core.SubagentKind
	handbackGate *subagentHandbackGate
	state        *queueStateCell
	// completed is woken whenever a result lands, so a socket call awaiting
	// its own request returns the moment the daemon completes it (tokio's
	// Notify::notify_waiters).
	completed *async.WatchCell[struct{}]
	// generationWatch is the queue's generation, published by every write so
	// a connection waiting for a change (`WaitForChange`) wakes.
	generationWatch *async.WatchCell[uint64]
	// presence is set by the worker startup once daemon connections are
	// tracked. Tests that drive the queue directly leave it nil.
	presence *DaemonPresence
	// localPeer is this worker's immutable peer.json identity and instance
	// scope. Nil for roots written before peer.json existed, for a missing
	// instance_id, or in tests that do not exercise colocated P2P.
	localPeer *localPeer
	// handbackTool is whether this child was given the handback tool, from
	// its accepted launch. Only then does a finished turn owe a report.
	handbackTool bool
}

// clone is Rust's derive(Clone): the copy shares the queue and its
// notifications, and has its own relay and kind.
func (e *SubagentEndpoint) clone() *SubagentEndpoint {
	copied := *e
	return &copied
}

// tryEnterQuiesceMutation admits a mutation of the queue under the relay's
// quiescence gate. An endpoint without a relay admits everything and holds
// nothing.
func (e *SubagentEndpoint) tryEnterQuiesceMutation() (*requestMutationGuard, error) {
	guard, err := e.reserveQuiesceMutation()
	if err != nil {
		return nil, err
	}
	guard.spoilOnRelease(e.relay)
	return guard, nil
}

// A reservation excludes quiescence through the serialized admission decision.
// Dropping it before any mutation leaves the existing checkpoint intact.
func (e *SubagentEndpoint) reserveQuiesceMutation() (*requestMutationGuard, error) {
	if e.relay == nil {
		return nil, nil
	}
	guard := e.relay.mutationGate.tryEnter()
	if guard == nil {
		return nil, errors.New("relay session is quiescing")
	}
	return &requestMutationGuard{refs: 1, guard: guard}, nil
}

// beginUnavailableMutation admits the outage recovery of a passive wait.
// Passive waits hold no admission: re-enter before outage recovery and
// serialize the cut change before taking the sub-agent queue lock.
func (e *SubagentEndpoint) beginUnavailableMutation() (*requestMutationGuard, error) {
	guard, err := e.tryEnterQuiesceMutation()
	if err != nil {
		return nil, err
	}
	if e.relay != nil {
		held := retainRequestMutation(guard)
		_, err := RelayWriteResult(e.relay, func(owner *DurableRelay) (struct{}, error) {
			defer releaseRequestMutation(held)
			if owner.isQuiesced() {
				return struct{}{}, errors.New("relay session is quiescing")
			}
			return struct{}{}, owner.spoilCheckpointCut()
		})
		if err != nil {
			releaseRequestMutation(guard)
			return nil, err
		}
	}
	return guard, nil
}

// readQueueState is the queue a worker root holds, empty without a file.
func readQueueState(root string) (queueState, error) {
	path := filepath.Join(root, subagentQueue)
	state := defaultQueueState()
	body, err := os.ReadFile(path)
	switch {
	case err == nil:
		if err := json.Unmarshal(body, &state); err != nil {
			return queueState{}, fmt.Errorf("parse sub-agent queue %s: %w", path, err)
		}
	case errors.Is(err, fs.ErrNotExist):
	default:
		return queueState{}, fmt.Errorf("read sub-agent queue %s: %w", path, err)
	}
	return state, nil
}

// SubagentEndpointOpen opens the queue in a worker root, importing results
// an older worker kept inline.
func SubagentEndpointOpen(root string) (*SubagentEndpoint, error) {
	state, err := readQueueState(root)
	if err != nil {
		return nil, err
	}
	endpoint := &SubagentEndpoint{
		path:            filepath.Join(root, subagentQueue),
		admission:       defaultSocketAdmission(),
		handbackGate:    newSubagentHandbackGate(),
		state:           &queueStateCell{state: state},
		completed:       async.NewWatchCell(struct{}{}),
		generationWatch: async.NewWatchCell[uint64](0),
		localPeer:       loadLocalPeer(root),
	}
	if err := endpoint.importLegacyResults(); err != nil {
		return nil, err
	}
	// No call outlives the worker that served it.
	opened := &endpoint.state.state
	for id := range opened.requests {
		opened.callerLeft(id)
	}
	for id := range opened.completions {
		opened.callerLeft(id)
	}
	return endpoint, nil
}

// subagentsHandbackBounced is the reply to a handback the automatic check
// judged unfinished.
const subagentsHandbackBounced = "Not delivered yet: an automatic check judged that your assigned task may still have unfinished work. Compare your report with the assignment. If a required item is still undone and needs no new decision, do it, then hand back. Running low on context is not a reason to stop: your context is compacted automatically, so keep your progress in files and continue. A long wait is not a reason either: when the assignment needs the result of a command that is still running, wait for it to finish. If you were told you could stop here, you need instructions or a decision from the parent, or the task is done, call handback again with your report unchanged (put any question in it); it will be delivered without another check."

func (e *SubagentEndpoint) checkHandback(ctx context.Context, request *core.SubagentToolRequest, mutationGuard *requestMutationGuard) (*core.SubagentToolResult, error) {
	handback, ok := request.Action.(core.SubagentToolActionHandback)
	if !ok {
		return nil, nil
	}
	if e.subagentKind == nil || *e.subagentKind != core.SubagentKindWorker {
		return nil, nil
	}
	cached, err := e.cachedResult(request.RequestID)
	if err != nil {
		return nil, err
	}
	if cached != nil {
		return nil, nil
	}
	e.state.mu.Lock()
	_, queued := e.state.state.requests[request.RequestID]
	e.state.mu.Unlock()
	if queued || e.relay == nil {
		return nil, nil
	}
	type preparedCheck struct {
		client     *VerdictClient
		session    string
		generation uint64
		evidence   *core.TurnEvidence
	}
	type preparation struct {
		prepared *preparedCheck
		origin   *string
	}
	held := retainRequestMutation(mutationGuard)
	preparedOrigin, err := RelayWriteResult(e.relay, func(owner *DurableRelay) (preparation, error) {
		defer releaseRequestMutation(held)
		if owner.isQuiesced() {
			return preparation{}, errors.New("relay session is quiescing")
		}
		if err := owner.spoilCheckpointCut(); err != nil {
			return preparation{}, err
		}
		held.spoilOnRelease(e.relay)
		if owner.usesClaudeHarnessTurns() {
			if err := owner.openHarnessTurnIfAllowed(); err != nil {
				return preparation{}, err
			}
		}
		var origin *string
		if id, ok := owner.originatingCommandID(); ok {
			origin = &id
		}
		client := owner.verdictClient
		if client == nil {
			return preparation{origin: origin}, nil
		}
		check, err := owner.prepareHandbackCheck(handback.Message)
		if err != nil || check == nil {
			return preparation{}, err
		}
		return preparation{
			prepared: &preparedCheck{client: client, session: check.SessionID, generation: check.Generation, evidence: &check.Evidence},
			origin:   origin,
		}, nil
	})
	if err != nil {
		return nil, err
	}
	if request.OriginatingCommandID == nil {
		request.OriginatingCommandID = preparedOrigin.origin
	}
	prepared := preparedOrigin.prepared
	if prepared == nil {
		return nil, nil
	}
	attempt, answer, err := prepared.client.askHandbackLogged(ctx, prepared.session, prepared.generation, prepared.evidence)
	if err != nil {
		reason := "request_failed"
		var netError net.Error
		if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &netError) && netError.Timeout()) {
			reason = "timeout"
		}
		attempt.finish("delivered", reason)
		return nil, nil
	}
	bounce := core.HandbackNeedsMoreWork(&answer)
	if bounce {
		attempt.finish("bounced", "handback_unfinished")
		return &core.SubagentToolResult{
			RequestID:     request.RequestID,
			CompletedAtMs: core.EpochMillis(),
			IsError:       false,
			Message:       subagentsHandbackBounced,
		}, nil
	}
	attempt.finish("delivered", "handback_accepted")
	return nil, nil
}

func (e *SubagentEndpoint) cachedResult(requestID string) (*core.SubagentToolResult, error) {
	e.state.mu.Lock()
	defer e.state.mu.Unlock()
	return e.readResult(&e.state.state, requestID)
}

// hasPendingLocalReviewRequests is whether this worker accepted a
// RequestReview the daemon has not completed or withdrawn. While one is
// outstanding, a review is open even before the daemon publishes
// SetReviewOpen.
func (e *SubagentEndpoint) hasPendingLocalReviewRequests() bool {
	e.state.mu.Lock()
	defer e.state.mu.Unlock()
	return len(e.state.state.pendingLocalReviewRequests) != 0
}

// unfinishedEffects counts the accepted requests that the daemon has not
// completed, without those that change nothing. A completion follows the
// daemon's commit, so whatever is not counted here is in its store.
func (e *SubagentEndpoint) unfinishedEffects() int {
	e.state.mu.Lock()
	defer e.state.mu.Unlock()
	return e.state.state.unfinishedEffects()
}

func (s *queueState) unfinishedEffects() int {
	count := 0
	for _, request := range s.requests {
		if !request.Action.SideEffectFree() {
			count++
		}
	}
	return count
}

// effectiveReviewOpen is whether this worker's relay or its own unfinished
// review requests hold a review open. Only then may a local handback or
// finish settle.
func (e *SubagentEndpoint) effectiveReviewOpen() bool {
	return e.relay == nil || e.relay.ReviewOpen() || e.hasPendingLocalReviewRequests()
}

// plainBorrowedWorker is a plain borrowed worker: it reports to a parent, is
// not an orchestrator, reviewer or oracle, and was given the handback tool.
func (e *SubagentEndpoint) plainBorrowedWorker() bool {
	if !e.handbackTool {
		return false
	}
	return e.isPlainWorkerWithParent()
}

// tryLocalHandback handles a handback for a plain borrowed worker without
// the daemon.
//
// A nil handled result means the worker must take the daemon route, either
// before running the classifier gate (checked false) or after it (checked
// true, so the caller must not run it again).
func (e *SubagentEndpoint) tryLocalHandback(ctx context.Context, request *core.SubagentToolRequest, mutationGuard *requestMutationGuard) (localHandbackOutcome, error) {
	handback, ok := request.Action.(core.SubagentToolActionHandback)
	if !ok {
		return localHandbackOutcome{}, nil
	}
	// A retry of a request this worker already answered returns that same
	// answer, even if the turn ended meanwhile. Re-running the check or
	// recording it again would change the reply the caller already got.
	cached, err := e.cachedResult(request.RequestID)
	if err != nil {
		return localHandbackOutcome{}, err
	}
	if cached != nil {
		mutationGuard.spoilOnRelease(e.relay)
		return localHandbackOutcome{handled: cached}, nil
	}
	// A request that already fell through to the daemon queue stays bound to
	// it: a retry must not answer it locally.
	e.state.mu.Lock()
	_, queued := e.state.state.requests[request.RequestID]
	e.state.mu.Unlock()
	if queued {
		return localHandbackOutcome{checked: true}, nil
	}
	message := handback.Message
	if !e.plainBorrowedWorker() || e.effectiveReviewOpen() {
		return localHandbackOutcome{}, nil
	}
	relay := e.relay
	if relay == nil {
		return localHandbackOutcome{}, nil
	}
	// Capture the turn before the classifier check. The check may take a
	// while, and a turn that ends meanwhile must still receive this report
	// rather than whichever turn is active afterwards.
	type originatingTurn struct {
		id      string
		running bool
	}
	held := retainRequestMutation(mutationGuard)
	turn, err := RelayWriteResult(relay, func(owner *DurableRelay) (originatingTurn, error) {
		defer releaseRequestMutation(held)
		if owner.isQuiesced() {
			return originatingTurn{}, errors.New("relay session is quiescing")
		}
		if err := owner.spoilCheckpointCut(); err != nil {
			return originatingTurn{}, err
		}
		held.spoilOnRelease(e.relay)
		if owner.usesClaudeHarnessTurns() {
			if err := owner.openHarnessTurnIfAllowed(); err != nil {
				return originatingTurn{}, err
			}
		}
		origin, ok := owner.originatingCommandID()
		return originatingTurn{origin, ok}, nil
	})
	originatingCommandID, running := turn.id, turn.running
	if err != nil {
		return localHandbackOutcome{}, err
	}
	if !running {
		result := localHandbackResult(request.RequestID, true,
			"no turn is running, so there is nothing to report on; hand back your report during the turn that did the work")
		return localHandbackOutcome{handled: &result}, nil
	}
	origin := originatingCommandID
	request.OriginatingCommandID = &origin
	if err := core.ValidateHandbackMessage(core.SubagentKindWorker, message); err != nil {
		result := localHandbackResult(request.RequestID, true, err.Error())
		return localHandbackOutcome{handled: &result}, nil
	}
	bounce, err := e.checkHandback(ctx, request, mutationGuard)
	if err != nil {
		return localHandbackOutcome{}, err
	}
	if bounce != nil {
		return localHandbackOutcome{handled: bounce}, nil
	}
	// A review may have opened while the classifier ran. If so, the daemon
	// owns the report and its review gate.
	if e.effectiveReviewOpen() {
		return localHandbackOutcome{checked: true}, nil
	}
	// The review-open decision and the journal submit happen under one relay
	// lock, so a review cannot open between the check and the record. The
	// queue lock is taken second, matching the global order.
	queue := e.state
	recordGuard := retainRequestMutation(mutationGuard)
	releaseRecordGuard := sync.OnceFunc(func() { releaseRequestMutation(recordGuard) })
	defer releaseRecordGuard()
	record, err := relay.recordLocalHandback(
		"local-handback-"+request.RequestID,
		core.SubagentHandback{
			CommandID:    originatingCommandID,
			Message:      message,
			RecordedAtMs: core.EpochMillis(),
		},
		func() bool {
			defer releaseRecordGuard()
			queue.mu.Lock()
			defer queue.mu.Unlock()
			return len(queue.state.pendingLocalReviewRequests) != 0
		},
	)
	if err != nil {
		slog.Warn("could not record a local handback; using the daemon route",
			"request_id", request.RequestID, "error", err.Error())
		return localHandbackOutcome{checked: true}, nil
	}
	var reply jsonvalue.Object
	switch record {
	case LocalHandbackRecorded:
		reply = jsonvalue.Object{
			{Key: "delivered", Value: true},
			{Key: "message", Value: "Report delivered to the session that started you."},
		}
	case LocalHandbackAlreadyDelivered:
		reply = jsonvalue.Object{
			{Key: "delivered", Value: false},
			{Key: "message", Value: "Nothing was sent: your report for this turn was already delivered. Stop now."},
		}
	default:
		return localHandbackOutcome{checked: true}, nil
	}
	result := localHandbackResult(request.RequestID, false, subagentsJSONMessage(reply))
	return localHandbackOutcome{handled: &result}, nil
}

// spawnLocalFinish delivers a completed turn's SubagentFinished straight to
// a colocated parent, recording the receipt only once the parent accepted
// it.
//
// The daemon remains the fallback: any refusal, unreachable parent or
// non-plain worker leaves the report to reconciliation.
func (e *SubagentEndpoint) spawnLocalFinish(reportable ReportableLocalFinish) {
	if !e.isPlainWorkerWithParent() {
		return
	}
	if e.hasPendingLocalReviewRequests() {
		return
	}
	local := e.localPeer
	if local == nil {
		return
	}
	info := core.DeepClone(*local.info())
	if info.ParentSessionID == nil {
		return
	}
	parentID := *info.ParentSessionID
	identity := core.SubagentFinishIdentity{
		Kind:             core.SubagentFinishIdentityTurn,
		StartPosition:    reportable.StartPosition,
		CompletedOrdinal: reportable.CompletedOrdinal,
		State:            "completed",
	}
	eventKey := core.SubagentReportKey(parentID, info.SessionID, &identity)
	output := reportable.HandbackMessage
	if output == nil {
		output = reportable.LastAssistantMessage
	}
	var reportSource string
	switch reportable.Source {
	case core.FinishSourceHandback:
		reportSource = "handback"
	case core.FinishSourceLastMessage:
		reportSource = "last_message"
	}
	taskName := info.SessionID
	if info.TaskName != nil {
		taskName = *info.TaskName
	}
	report := core.BuildCompletedWorkerReport(core.CompletedWorkerReportInput{
		ChildSessionID: info.SessionID,
		TaskName:       taskName,
		ReportDir:      info.ReportDir,
		Output:         output,
		ReportSource:   reportSource,
		Facts:          core.DeepClone(reportable.WorkFacts),
	})
	event := core.MailboxEvent{
		Key:         eventKey,
		Source:      "mjolnir",
		Wake:        true,
		CreatedAtMs: uint64(max(core.EpochMillis(), 0)),
		Body:        core.MailboxEventBodySubagentFinished{Report: &report},
	}
	// Only unconfirmed predecessors are passed: FIFO delivery means a parent
	// holding the newest one holds every earlier send too.
	afterEventKeys := []string{}
	e.state.mu.Lock()
	if order := e.state.state.unconfirmedSendOrder[parentID]; len(order) != 0 {
		afterEventKeys = append(afterEventKeys, order[len(order)-1][1])
	}
	e.state.mu.Unlock()
	guard, err := e.tryEnterQuiesceMutation()
	if err != nil {
		return
	}
	endpoint := e.clone()
	if !e.writers.run(func(ctx context.Context) {
		defer releaseRequestMutation(guard)
		outcome := submitPeerMailboxToParent(ctx, local, &event, afterEventKeys)
		var finishOutcome core.PeerOutcome
		switch outcome := outcome.(type) {
		case peerSubmitAccepted:
			finishOutcome = core.PeerOutcomeAccepted{Ordinal: outcome.ordinal}
		case peerSubmitExplicitFallback:
			finishOutcome = core.PeerOutcomeNotAccepted{}
		case peerSubmitLostAck:
			finishOutcome = core.PeerOutcomeLostAck{}
		default:
			panic(fmt.Sprintf("unclassified peer submit outcome %T", outcome))
		}
		_, effects := core.PeerFinishStep(core.PeerFinishStateSubmitted{}, finishOutcome)
		// A refusal or an unreachable parent means the daemon still owes this
		// report.
		if len(effects) != 1 {
			return
		}
		accepted := peerSubmitAccepted{ordinal: effects[0].RecordReceipt}
		endpoint.confirmParentPredecessors(parentID, afterEventKeys)
		if endpoint.relay != nil {
			if err := endpoint.relay.recordLocalFinish(
				fmt.Sprintf("local-finish-%d", reportable.CompletedOrdinal),
				core.LocalFinishReceipt{
					CompletedOrdinal:      reportable.CompletedOrdinal,
					CommandID:             reportable.CommandID,
					EventKey:              eventKey,
					Identity:              identity,
					ParentAcceptedOrdinal: &accepted.ordinal,
				},
			); err != nil {
				slog.Warn("delivered a local finished report but could not record its receipt",
					"completed_ordinal", reportable.CompletedOrdinal, "error", err.Error())
			}
		}
	}) {
		releaseRequestMutation(guard)
	}
}

// isPlainWorkerWithParent is whether this worker is a plain borrowed worker
// regardless of the handback tool; it reports its last message when it has
// none.
func (e *SubagentEndpoint) isPlainWorkerWithParent() bool {
	if e.localPeer == nil {
		return false
	}
	info := e.localPeer.info()
	return info.SubagentKind != nil && *info.SubagentKind == core.SubagentKindWorker &&
		!info.Orchestrator &&
		!info.Oracle &&
		info.ParentSessionID != nil
}

// confirmParentPredecessors: the parent accepted this report, so every
// predecessor key it named has arrived too. Drop them from the ordered list.
func (e *SubagentEndpoint) confirmParentPredecessors(parentID string, afterEventKeys []string) {
	if len(afterEventKeys) == 0 {
		return
	}
	e.state.mu.Lock()
	defer e.state.mu.Unlock()
	state := &e.state.state
	next := state.clone()
	if order, ok := next.unconfirmedSendOrder[parentID]; ok {
		// The newest confirmed key is the last one whose earlier sends the
		// target proved it received. Drop the confirmed prefix only: entries
		// appended after this report was submitted are newer and must stay
		// ordered behind it.
		newest := -1
		for _, key := range afterEventKeys {
			if position := slices.IndexFunc(order, func(send [2]string) bool { return send[1] == key }); position > newest {
				newest = position
			}
		}
		if newest >= 0 {
			order = slices.Clone(order[newest+1:])
			next.unconfirmedSendOrder[parentID] = order
		}
		if len(order) == 0 {
			delete(next.unconfirmedSendOrder, parentID)
		}
	}
	if !reflect.DeepEqual(next.unconfirmedSendOrder, state.unconfirmedSendOrder) {
		if err := e.persist(&next); err != nil {
			slog.Warn("could not prune confirmed peer sends", "parent_id", parentID, "error", err.Error())
			return
		}
		*state = next
	}
}

// awaitResultOrInterrupt waits for the request's result until deadline. It
// also returns, with interrupted set, once interrupt is closed: Rust's biased
// select! of the wait and another future, so a result or expiry that is
// already there wins.
func (e *SubagentEndpoint) awaitResultOrInterrupt(ctx context.Context, requestID string, deadline time.Time, interrupt <-chan struct{}) (result *core.SubagentToolResult, interrupted bool, err error) {
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	for {
		// Take the wake-up before looking, so a completion between the look
		// and the wait is not missed (Notify::enable).
		notified := e.completed.Changed()
		result, err := e.cachedResult(requestID)
		if err != nil {
			return nil, false, err
		}
		if result != nil {
			return result, false, nil
		}
		select {
		case <-notified:
		case <-timer.C:
			result, err := e.takeResultAtDeadline(requestID)
			return result, false, err
		case <-ctx.Done():
			return nil, false, ctx.Err()
		case <-interrupt:
			// A failed peer exchange may reach this wait already cancelled.
			// Leave the queue to the daemon instead of starting outage recovery.
			if err := ctx.Err(); err != nil {
				return nil, false, err
			}
			select {
			case <-timer.C:
				result, err := e.takeResultAtDeadline(requestID)
				return result, false, err
			default:
			}
			result, err := e.cachedResult(requestID)
			if err != nil {
				return nil, false, err
			}
			if result != nil {
				return result, false, nil
			}
			return nil, true, nil
		}
	}
}

// SetMutatingAdmission serializes an admission change with every enqueue
// and persists it before reporting success. A request that raced the close
// is either already in `requests` for the controller to drain, or is
// rejected by that enqueue.
func (e *SubagentEndpoint) SetMutatingAdmission(open bool) error {
	e.state.mu.Lock()
	defer e.state.mu.Unlock()
	if e.state.state.mutatingAdmissionOpen == open {
		return nil
	}
	next := e.state.state.clone()
	next.mutatingAdmissionOpen = open
	if err := e.persist(&next); err != nil {
		return err
	}
	e.state.state = next
	return nil
}

// daemonContact reports whether the daemon has read the queue after the read
// numbered `mark`, and how long ago it last read it.
func (e *SubagentEndpoint) daemonContact(mark uint64) workermcp.DaemonContact {
	e.state.mu.Lock()
	collections := e.state.state.collections
	e.state.mu.Unlock()
	contact := workermcp.DaemonContact{PickedUp: collections.count > mark}
	if collections.last != nil {
		seconds := uint64(time.Since(*collections.last) / time.Second)
		contact.LastCollectedSecondsAgo = &seconds
	}
	return contact
}

// enqueueMarkedAtOriginWith queues request and returns whether it was
// accepted, any result already recorded for it, the number of daemon reads
// that happened before it joined the queue, and, for a send to a colocated
// peer, its plan. In the same queue write it decides this send's unconfirmed
// predecessor keys and whether it may accelerate locally: the durable
// request and its ordering entry land under one lock and one subagents.json
// write, so a sender crash can neither lose the queued request nor leave an
// accelerated send without its ordering record.
func (e *SubagentEndpoint) enqueueMarkedAtOriginWith(ctx context.Context, mutationGuard *requestMutationGuard, request core.SubagentToolRequest, capturedOrigin *string, incomingPeerSend *preparedPeerSend) (bool, *core.SubagentToolResult, uint64, *peerSendPlan, error) {
	requestID := request.RequestID
	// Read-only reply and sibling peer file reads stay off the relay writer.
	var earlyReply *core.SubagentToolResult
	var earlyMark uint64
	var mismatchedExisting *core.SubagentToolRequest
	if err := func() error {
		e.state.mu.Lock()
		defer e.state.mu.Unlock()
		state := &e.state.state
		earlyMark = state.collections.count
		if _, completed := state.completions[requestID]; completed {
			result, err := e.readResult(state, requestID)
			earlyReply = result
			return err
		}
		if existing, queued := state.requests[requestID]; queued &&
			(!core.ValueEqual(existing.Action, request.Action) || existing.CreatedAtMs != request.CreatedAtMs) {
			mismatchedExisting = &existing
		}
		return nil
	}(); err != nil {
		return false, nil, 0, nil, err
	}
	if earlyReply != nil {
		mutationGuard.spoilOnRelease(e.relay)
		return true, earlyReply, earlyMark, nil, nil
	}
	var existingPeerSend *existingPeerSendOf
	if mismatchedExisting != nil {
		existingPeerSend = &existingPeerSendOf{action: mismatchedExisting.Action, createdAtMs: mismatchedExisting.CreatedAtMs, prepared: e.preparePeerSend(mismatchedExisting)}
	}
	for {
		var outcome enqueueInnerOutcome
		var err error
		if e.relay != nil {
			// The relay writer is the one owner that selects the originating
			// turn and keeps it selected until the request is durable.
			outcome, err = RelayWriteResult(e.relay, func(relay *DurableRelay) (enqueueInnerOutcome, error) {
				if relay.isQuiesced() {
					return enqueueInnerOutcome{}, errors.New("relay session is quiescing")
				}
				return e.enqueueMarkedAtOriginInner(ctx, mutationGuard, relay, request, capturedOrigin, incomingPeerSend, existingPeerSend)
			})
		} else {
			outcome, err = e.enqueueMarkedAtOriginInner(ctx, mutationGuard, nil, request, capturedOrigin, incomingPeerSend, existingPeerSend)
		}
		if err != nil {
			return false, nil, 0, nil, err
		}
		switch {
		case outcome.done != nil:
			return outcome.done.accepted, outcome.done.result, outcome.done.mark, outcome.done.plan, nil
		case outcome.completed:
			e.state.mu.Lock()
			result, err := e.readResult(&e.state.state, requestID)
			e.state.mu.Unlock()
			if err != nil {
				return false, nil, 0, nil, err
			}
			if result == nil {
				// The receipt was evicted meanwhile: the decision it carried
				// stands, and the reply is the retired-reply refusal.
				result = &core.SubagentToolResult{
					RequestID:     requestID,
					CompletedAtMs: outcome.completedAtMs,
					IsError:       true,
					Message:       "This request already completed and its reply was acknowledged; the reply body has been retired. Do not repeat the operation.",
				}
			}
			return true, result, outcome.mark, nil, nil
		case outcome.prepareExisting != nil:
			existing := outcome.prepareExisting
			existingPeerSend = &existingPeerSendOf{action: existing.Action, createdAtMs: existing.CreatedAtMs, prepared: e.preparePeerSend(existing)}
		}
	}
}

// enqueueDone is the answer of an enqueue that finished on the relay writer.
type enqueueDone struct {
	accepted bool
	result   *core.SubagentToolResult
	mark     uint64
	plan     *peerSendPlan
}

// enqueueInnerOutcome is the outcome of the relay-serialized portion of
// enqueueMarkedAtOriginWith. File reads for already-completed replies and
// mismatched sibling retries run outside the relay writer: the inner portion
// asks for them and the caller retries.
type enqueueInnerOutcome struct {
	done *enqueueDone
	// completed: the request completed meanwhile; read its reply and answer.
	completed     bool
	mark          uint64
	completedAtMs int64
	// prepareExisting: prepare the peer send of this queued request, then retry.
	prepareExisting *core.SubagentToolRequest
}

// existingPeerSendOf is a queued request's prepared peer send, for the retry
// of a request ID carrying another action.
type existingPeerSendOf struct {
	action      core.SubagentToolAction
	createdAtMs int64
	prepared    *preparedPeerSend
}

// enqueueMarkedAtOriginInner is enqueueMarkedAtOriginWith with the relay in
// hand (nil for an endpoint without one): the relay writer owns admission
// before the queue lock, and the relay commit precedes the durable
// subagents.json write.
func (e *SubagentEndpoint) enqueueMarkedAtOriginInner(ctx context.Context, mutationGuard *requestMutationGuard, relay *DurableRelay, request core.SubagentToolRequest, capturedOrigin *string, incomingPeerSend *preparedPeerSend, existingPeerSend *existingPeerSendOf) (enqueueInnerOutcome, error) {
	e.state.mu.Lock()
	defer e.state.mu.Unlock()
	state := &e.state.state
	mark := state.collections.count
	if receipt, completed := state.completions[request.RequestID]; completed {
		mutationGuard.spoilOnRelease(e.relay)
		return enqueueInnerOutcome{completed: true, mark: mark, completedAtMs: receipt.CompletedAtMs}, nil
	}
	requestID := request.RequestID
	// A repeated request ID stays bound to the original queued operation,
	// never to a different target or action carried by the incoming call.
	peerSend := incomingPeerSend
	existing, existed := state.requests[requestID]
	incomingMatches := existed && core.ValueEqual(existing.Action, request.Action) && existing.CreatedAtMs == request.CreatedAtMs
	preparedMatches := existed && existingPeerSend != nil &&
		core.ValueEqual(existing.Action, existingPeerSend.action) && existing.CreatedAtMs == existingPeerSend.createdAtMs
	switch core.BindRequest(existed, incomingMatches, preparedMatches) {
	case core.RequestBindingIncoming:
	case core.RequestBindingPreparedOriginal:
		peerSend = existingPeerSend.prepared
	case core.RequestBindingPrepareOriginal:
		queuedRequest := existing
		return enqueueInnerOutcome{prepareExisting: &queuedRequest}, nil
	}
	next := state.clone()
	changed := false
	// A retry of a request already accepted before the gate closed is not a
	// new admission. Keep it attached to the original queued operation.
	if !existed {
		acknowledged := 0
		for id := range next.callerAcknowledged {
			if _, ok := next.daemonAcknowledged[id]; ok {
				acknowledged++
			}
		}
		if len(next.requests)+max(len(next.completions)-acknowledged, 0) >= core.RelayRetryIDRetention {
			return enqueueInnerOutcome{done: &enqueueDone{result: &core.SubagentToolResult{
				RequestID:     requestID,
				CompletedAtMs: core.EpochMillis(),
				IsError:       true,
				Message:       "Sub-agent request was not accepted: outstanding replies must be acknowledged before more work can be queued.",
			}, mark: mark}}, nil
		}
		if request.Action.MutatesChildState() && !state.mutatingAdmissionOpen {
			return enqueueInnerOutcome{done: &enqueueDone{result: &core.SubagentToolResult{
				RequestID:     requestID,
				CompletedAtMs: core.EpochMillis(),
				IsError:       true,
				Message:       "Sub-agent request was not accepted: this session is replacing its harness (Move). Retry after the Move finishes.",
			}, mark: mark}}, nil
		}
		// Recheck at the serialized admission decision after any relay,
		// handback or queue wait. Already admitted work never expires.
		if refused, err := subagentAdmissionRefusal(ctx, &request); err != nil {
			return enqueueInnerOutcome{}, err
		} else if refused != nil {
			return enqueueInnerOutcome{done: &enqueueDone{result: refused, mark: mark}}, nil
		}
	}
	// Admission is now final. A new request changes the queue, and a
	// caller rejoining an existing request can change its peer claim or receipt.
	mutationGuard.spoilOnRelease(e.relay)
	if !existed {
		request.ReplyDeadlineMs = nil
		if relay != nil {
			// A report is harness work, like output or an autonomous spawn.
			// The MCP socket can deliver it before the adapter's tool-call
			// update, so it opens the turn itself (#1450). Only an admitted
			// request opens one: a retry or a refusal must not.
			if _, handback := request.Action.(core.SubagentToolActionHandback); handback && relay.usesClaudeHarnessTurns() {
				if err := relay.openHarnessTurnIfAllowed(); err != nil {
					return enqueueInnerOutcome{}, err
				}
			}
			// Only the socket handler supplies a worker-captured origin.
			// Never trust an originating_command_id carried in a request.
			if capturedOrigin != nil {
				request.OriginatingCommandID = capturedOrigin
			} else if origin, ok := relay.originatingCommandID(); ok {
				request.OriginatingCommandID = &origin
			} else {
				request.OriginatingCommandID = nil
			}
		}
		// A review request makes the worker's own review state hold a review
		// open until the daemon completes or the request is withdrawn.
		// Persisted with the request in the same queue write.
		if _, review := request.Action.(core.SubagentToolActionRequestReview); review {
			next.pendingLocalReviewRequests[requestID] = struct{}{}
		}
		next.requests[requestID] = request
		changed = true
	}
	var plan *peerSendPlan
	if peerSend != nil {
		switch core.ClaimPeer(next.requestSlot(requestID)) {
		case core.PeerClaimAlreadyAccepted:
			// A target already accepted this request. A retry returns that
			// same answer and must not add a second ordering entry or send
			// the event again. An outcome-unknown request is deliberately
			// not in this set: its retry must resubmit.
			plan = &peerSendPlan{send: *peerSend, afterEventKeys: []string{}, alreadyAccepted: true}
		case core.PeerClaimDaemonClaimed:
			// The daemon owns this request now; it must execute through the
			// mailbox route the worker published, never beside a peer
			// submission.
		default:
			targetID := peerSend.target.peer.SessionID
			// Record the send in FIFO order before claiming it, so the claim
			// reads the one predecessor immediately before it.
			order := next.unconfirmedSendOrder[targetID]
			if !slices.ContainsFunc(order, func(send [2]string) bool { return send[0] == requestID }) {
				next.unconfirmedSendOrder[targetID] = append(order, [2]string{requestID, peerSend.eventKey})
				changed = true
			}
			if boundUnconfirmedOrder(&next) {
				changed = true
			}
			claim, afterEventKeys := e.claimPeerSendLocked(&next, requestID, targetID)
			switch claim {
			case peerSendClaimAcquired:
				plan = &peerSendPlan{send: *peerSend, afterEventKeys: afterEventKeys, guard: e.peerSendGuard(requestID)}
			case peerSendClaimBusy:
				plan = &peerSendPlan{send: *peerSend, afterEventKeys: []string{}}
			case peerSendClaimAlreadyAccepted:
				plan = &peerSendPlan{send: *peerSend, afterEventKeys: []string{}, alreadyAccepted: true}
			case peerSendClaimDaemonClaimed:
			}
		}
	}
	if (changed || (plan != nil && !plan.alreadyAccepted)) && relay != nil {
		if err := relay.spoilCheckpointCut(); err != nil {
			return enqueueInnerOutcome{}, err
		}
	}
	if changed {
		if err := e.persist(&next); err != nil {
			return enqueueInnerOutcome{}, err
		}
	}
	// The in-flight claim is process-local, so commit it even when no
	// durable field changed.
	*state = next
	return enqueueInnerOutcome{done: &enqueueDone{accepted: true, mark: mark, plan: plan}}, nil
}

func (e *SubagentEndpoint) peerSendGuard(requestID string) *peerSendInFlightGuard {
	return &peerSendInFlightGuard{cell: e.state, completed: e.completed, generations: e.generationWatch, requestID: requestID}
}

// claimPeerSendLocked claims the one peer-send slot for requestID. The caller
// holds the queue lock; state is the queue it decides on.
func (e *SubagentEndpoint) claimPeerSendLocked(state *queueState, requestID, targetID string) (peerSendClaim, []string) {
	switch core.ClaimPeer(state.requestSlot(requestID)) {
	case core.PeerClaimAlreadyAccepted:
		return peerSendClaimAlreadyAccepted, nil
	case core.PeerClaimDaemonClaimed:
		return peerSendClaimDaemonClaimed, nil
	case core.PeerClaimBusy:
		return peerSendClaimBusy, nil
	case core.PeerClaimAcquire:
		if state.peerSendInFlight == nil {
			state.peerSendInFlight = map[string]struct{}{}
		}
		state.peerSendInFlight[requestID] = struct{}{}
	}
	// The single newest predecessor. FIFO delivery means a target holding
	// it also holds every earlier entry, so one key is enough.
	afterEventKeys := []string{}
	if order, ok := state.unconfirmedSendOrder[targetID]; ok {
		switch index := slices.IndexFunc(order, func(send [2]string) bool { return send[0] == requestID }); {
		case index == 0:
		case index > 0:
			afterEventKeys = append(afterEventKeys, order[index-1][1])
		case len(order) > 0:
			afterEventKeys = append(afterEventKeys, order[len(order)-1][1])
		}
	}
	return peerSendClaimAcquired, afterEventKeys
}

// reclaimPeerSend tries to take over a peer send another call owned, after
// it releases.
func (e *SubagentEndpoint) reclaimPeerSend(requestID string, send *preparedPeerSend) (peerSendReclaim, error) {
	e.state.mu.Lock()
	defer e.state.mu.Unlock()
	state := &e.state.state
	result, err := e.readResult(state, requestID)
	if err != nil {
		return peerSendReclaim{}, err
	}
	if result != nil {
		return peerSendReclaim{completed: result}, nil
	}
	// A sibling caller may have withdrawn this request while we waited on
	// the peer slot; never deliver a withdrawn send.
	_, queued := state.requests[requestID]
	if !core.ReclaimWithdrawnRequest(queued) {
		return peerSendReclaim{withdrawn: true}, nil
	}
	claim, afterEventKeys := e.claimPeerSendLocked(state, requestID, send.target.peer.SessionID)
	reclaim := peerSendReclaim{claim: claim, afterEventKeys: afterEventKeys}
	if claim == peerSendClaimAcquired {
		reclaim.guard = e.peerSendGuard(requestID)
	}
	return reclaim, nil
}

// claimRequests durably records that the daemon claimed requestIDs before
// executing them, and answers which ones are still in this worker's queue.
//
// The claim is persisted before the reply, so a worker restart cannot turn
// a claimed request into an unclaimed one that is later withdrawn.
//
// The same lock serializes the claim with peerSendInFlight: while a peer
// submission owns an ID, the claim is refused as retryable
// (*claimRequestsPeerSendInFlight) instead of claiming a request the
// accelerator may already have delivered. The reply also carries the
// mailbox-routed IDs atomically with the claim, so the daemon never needs a
// possibly stale queue snapshot to choose the route.
func (e *SubagentEndpoint) claimRequests(requestIDs []string) (claimedSubagentRequests, error) {
	e.state.mu.Lock()
	defer e.state.mu.Unlock()
	state := &e.state.state
	var inFlight []string
	for _, id := range requestIDs {
		if core.ClaimDaemon(state.requestSlot(id)).Kind == core.DaemonClaimKindRetry {
			inFlight = append(inFlight, id)
		}
	}
	if len(inFlight) > 0 {
		return claimedSubagentRequests{}, &claimRequestsPeerSendInFlight{ids: inFlight}
	}
	next := state.clone()
	claimed := []string{}
	for _, id := range requestIDs {
		if core.ClaimDaemon(next.requestSlot(id)).Kind == core.DaemonClaimKindClaim {
			next.claimedRequests[id] = struct{}{}
			claimed = append(claimed, id)
		}
	}
	peerAccepted := []string{}
	for _, id := range claimed {
		if claim := core.ClaimDaemon(next.requestSlot(id)); claim.Kind == core.DaemonClaimKindClaim && claim.Mailbox {
			peerAccepted = append(peerAccepted, id)
		}
	}
	peerMayHaveDelivered := []string{}
	for _, id := range claimed {
		_, accepted := next.peerAcceptedRequests[id]
		_, unconfirmed := next.peerDeliveryUnconfirmed[id]
		if accepted || unconfirmed {
			peerMayHaveDelivered = append(peerMayHaveDelivered, id)
		}
	}
	peerEventKeys := map[string]string{}
	for _, id := range claimed {
		if key, ok := next.peerMailboxEventKeys[id]; ok {
			peerEventKeys[id] = key
		}
	}
	if !maps.Equal(next.claimedRequests, state.claimedRequests) {
		if err := e.persist(&next); err != nil {
			return claimedSubagentRequests{}, err
		}
		*state = next
	}
	return claimedSubagentRequests{
		claimed:                        claimed,
		peerAcceptedRequestIDs:         peerAccepted,
		peerMayHaveDeliveredRequestIDs: peerMayHaveDelivered,
		peerEventKeys:                  peerEventKeys,
	}, nil
}

// commitPeerMailboxRoute durably commits this request to the mailbox route
// before the first SubmitPeerMailbox byte is written. The caller holds the
// peer-send guard, so no daemon claim can race this write.
func (e *SubagentEndpoint) commitPeerMailboxRoute(requestID, eventKey string) error {
	e.state.mu.Lock()
	defer e.state.mu.Unlock()
	state := &e.state.state
	if _, queued := state.requests[requestID]; !queued {
		return fmt.Errorf("sub-agent request %s is no longer queued", requestID)
	}
	next := state.clone()
	_, routed := next.peerMailboxRoutedRequests[requestID]
	_, unconfirmed := next.peerDeliveryUnconfirmed[requestID]
	previousKey, keyed := next.peerMailboxEventKeys[requestID]
	next.peerMailboxRoutedRequests[requestID] = struct{}{}
	next.peerDeliveryUnconfirmed[requestID] = struct{}{}
	next.peerMailboxEventKeys[requestID] = eventKey
	if !routed || !unconfirmed || !keyed || previousKey != eventKey {
		if err := e.persist(&next); err != nil {
			return err
		}
		*state = next
	}
	return nil
}

// clearPeerDeliveryUnconfirmed records that the target explicitly refused
// the submit, so no delivery is pending. The mailbox route stays committed
// for the daemon's catch-up.
func (e *SubagentEndpoint) clearPeerDeliveryUnconfirmed(requestID string) error {
	e.state.mu.Lock()
	defer e.state.mu.Unlock()
	state := &e.state.state
	if _, unconfirmed := state.peerDeliveryUnconfirmed[requestID]; !unconfirmed {
		return nil
	}
	next := state.clone()
	delete(next.peerDeliveryUnconfirmed, requestID)
	if err := e.persist(&next); err != nil {
		return err
	}
	*state = next
	return nil
}

// peerAcceptedReply answers from a confirmed peer acceptance, rebuilding the
// synthetic reply from the still-queued request when possible.
func (e *SubagentEndpoint) peerAcceptedReply(requestID string) *core.SubagentToolResult {
	e.state.mu.Lock()
	request, queued := e.state.state.requests[requestID]
	e.state.mu.Unlock()
	if !queued {
		return nil
	}
	send := e.preparePeerSend(&request)
	if send == nil {
		return nil
	}
	return acceleratedSendResult(send, requestID, nil)
}

// requestKnown reports whether this worker already holds the request
// (queued or completed).
func (e *SubagentEndpoint) requestKnown(requestID string) bool {
	e.state.mu.Lock()
	defer e.state.mu.Unlock()
	_, queued := e.state.state.requests[requestID]
	_, completed := e.state.state.completions[requestID]
	return queued || completed
}

// answerUnavailable decides once, under the queue lock, who answers a
// caller whose daemon stopped collecting requests, and records that answer in
// the same hold.
//
// A completed request is returned as a normal result. A request that may have
// had an effect, because the daemon claimed it or a peer may hold it, is
// answered as outcome-unknown and kept for its later completion. Any other
// request is withdrawn: it never ran, or running it changes nothing. Nothing of it stays
// behind, and Complete drops a completion that arrives later.
//
// ignorePeerSend is set by a caller that owns the request's peer send, or
// whose answer that send cannot change.
func (e *SubagentEndpoint) answerUnavailable(requestID, tool string, presence *DaemonPresence, ignorePeerSend bool) (unavailableReply, error) {
	e.state.mu.Lock()
	defer e.state.mu.Unlock()
	state := &e.state.state
	result, err := e.readResult(state, requestID)
	if err != nil {
		return nil, err
	}
	if result != nil {
		return unavailableReplyAnswered{subagentAnswer{accepted: true, result: result}}, nil
	}
	// The wait that woke this decision ran before this lock. A poll that
	// started meanwhile owns the queue and has already proven the daemon is
	// collecting, so wait again instead of withdrawing or guessing. Reading
	// presence under the queue lock serializes this decision with the poll:
	// a request visible to feed.Poll can never be withdrawn.
	if !presence.isQueueUnavailableNow() {
		return unavailableReplyStillConnected{}, nil
	}
	// An in-flight peer submission may already have reached the target.
	// Never withdraw beside it; its owner releases this slot before any
	// withdrawal decision of its own, and the caller waits for that.
	if _, inFlight := state.peerSendInFlight[requestID]; inFlight && !ignorePeerSend {
		return unavailableReplyPeerSendInFlight{}, nil
	}
	// A confirmed acceptance answers the caller even if no completion
	// arrived.
	if _, accepted := state.peerAcceptedRequests[requestID]; accepted {
		return unavailableReplyPeerAccepted{}, nil
	}
	seconds := presence.queueUnavailableSeconds()
	request, queued := state.requests[requestID]
	_, claimed := state.claimedRequests[requestID]
	_, answered := state.answeredWithoutAck[requestID]
	_, deliveryUnconfirmed := state.peerDeliveryUnconfirmed[requestID]
	if queued && (claimed || answered || deliveryUnconfirmed) && !request.Action.SideEffectFree() {
		state.callerLeft(requestID)
		// Wake the agent with outcome-unknown guidance rather than "retry
		// now".
		presence.armUnknownOutcomeTool(tool)
		return unavailableReplyAnswered{subagentAnswer{accepted: true, result: daemonUnavailableOutcomeUnknownResult(requestID, tool, seconds)}}, nil
	}
	if queued {
		next := state.clone()
		next.dropRequest(requestID)
		removeUnconfirmedSend(&next, requestID)
		if err := e.persist(&next); err != nil {
			return nil, err
		}
		*state = next
	}
	e.completed.SendReplace(struct{}{})
	presence.armBlockedTool(tool, true, false)
	return unavailableReplyAnswered{subagentAnswer{result: daemonUnavailableResult(requestID, tool, seconds)}}, nil
}

// callerLeft ends the claim of the caller of requestID on its reply.
func (e *SubagentEndpoint) callerLeft(requestID string) {
	e.state.mu.Lock()
	defer e.state.mu.Unlock()
	e.state.state.callerLeft(requestID)
}

// preparePeerSend resolves a send_message target to a colocated sibling this
// worker may reach directly, with the event and deterministic key it would
// carry.
func (e *SubagentEndpoint) preparePeerSend(request *core.SubagentToolRequest) *preparedPeerSend {
	if e.localPeer == nil {
		return nil
	}
	send, ok := request.Action.(core.SubagentToolActionSendMessage)
	if !ok {
		return nil
	}
	prepared, ok := e.localPeer.prepareSendMessage(send.ChildSessionID, request.RequestID, send.Message, request.CreatedAtMs)
	if !ok {
		return nil
	}
	return &prepared
}

// runPeerSend tries the colocated accelerator, waiting for any concurrent
// call that already owns this request instead of submitting or withdrawing
// beside it.
func (e *SubagentEndpoint) runPeerSend(ctx context.Context, requestID string, plan *peerSendPlan, mutationGuard *requestMutationGuard, toolName string, deadline time.Time) (subagentAnswer, error) {
	// The admission is dropped at the points Rust drops it, and with the
	// call on every other return.
	releaseMutation := sync.OnceFunc(func() { releaseRequestMutation(mutationGuard) })
	defer releaseMutation()
	for {
		guard, afterEventKeys := plan.guard, plan.afterEventKeys
		plan.guard = nil
		if guard == nil {
			reclaim, err := e.reclaimPeerSend(requestID, &plan.send)
			if err != nil {
				return subagentAnswer{}, err
			}
			switch {
			case reclaim.completed != nil:
				return subagentAnswer{accepted: true, result: reclaim.completed}, nil
			case reclaim.claim == peerSendClaimBusy:
				released, err := e.waitForPeerSendRelease(ctx, requestID, deadline)
				if err != nil {
					return subagentAnswer{}, err
				}
				if !released {
					return e.finishAtDeadline(requestID)
				}
				continue
			case reclaim.claim == peerSendClaimAlreadyAccepted:
				return subagentAnswer{accepted: true, result: acceleratedSendResult(&plan.send, requestID, nil)}, nil
			case reclaim.claim == peerSendClaimDaemonClaimed:
				releaseMutation()
				return e.waitForDaemonResult(ctx, requestID, toolName, deadline)
			case reclaim.withdrawn:
				seconds := uint64(0)
				if e.presence != nil {
					seconds = e.presence.queueUnavailableSeconds()
				}
				return subagentAnswer{result: daemonUnavailableResult(requestID, toolName, seconds)}, nil
			}
			guard, afterEventKeys = reclaim.guard, reclaim.afterEventKeys
		}
		defer guard.release()
		e.state.mu.Lock()
		_, priorUnconfirmed := e.state.state.peerDeliveryUnconfirmed[requestID]
		e.state.mu.Unlock()
		attempt := peerSendAttempt{requestID: requestID, send: &plan.send, afterEventKeys: afterEventKeys}
		outcome, err := submitPeerMailboxWithCommit(ctx, &attempt.send.target, &attempt.send.event, attempt.afterEventKeys,
			func() error { return e.commitPeerMailboxRoute(requestID, attempt.send.eventKey) })
		if err != nil {
			// The route commitment could not be persisted, so the submit
			// frame was never written. Keep the daemon route.
			slog.Warn("could not commit a colocated peer mailbox route; falling back to the daemon",
				"request_id", requestID, "error", err.Error())
			guard.release()
			releaseMutation()
			return e.waitForDaemonResult(ctx, requestID, toolName, deadline)
		}
		switch outcome := outcome.(type) {
		case peerSubmitAccepted:
			return e.finishAcceptedPeerSend(attempt.requestID, attempt.send, attempt.afterEventKeys, outcome.mailboxDelivery)
		case peerSubmitExplicitFallback:
			if outcome.targetRefused {
				// A refusal cannot disprove an earlier unconfirmed send.
				if !priorUnconfirmed {
					if err := e.clearPeerDeliveryUnconfirmed(requestID); err != nil {
						return subagentAnswer{}, err
					}
				}
			}
			// Otherwise connect or hello failed before commit: ordinary
			// fallback.
			guard.release()
			releaseMutation()
			return e.waitForDaemonResult(ctx, requestID, toolName, deadline)
		default:
			// The durable route and uncertainty were persisted before the
			// write, so release the guard now: the daemon must be free to
			// claim and complete this request through the mailbox route
			// while this call passively waits.
			guard.release()
			releaseMutation()
			return e.waitAfterLostPeerAck(ctx, &attempt, toolName, deadline)
		}
	}
}

// finishAtDeadline answers a wait that reached its deadline from whatever
// result has landed.
func (e *SubagentEndpoint) finishAtDeadline(requestID string) (subagentAnswer, error) {
	result, err := e.takeResultAtDeadline(requestID)
	if err != nil {
		return subagentAnswer{}, err
	}
	return subagentAnswer{accepted: true, result: result}, nil
}

// finishAcceptedPeerSend decides who answers the caller after the target
// confirmed the event.
//
// One queue-lock acquisition both prunes the sends the target just proved
// it holds and decides whether a real completion already exists. A fast
// daemon completion wins; otherwise the caller is answered here and
// answeredWithoutAck transfers the receipt when the daemon's catch-up
// eventually completes the queued request.
func (e *SubagentEndpoint) finishAcceptedPeerSend(requestID string, send *preparedPeerSend, afterEventKeys []string, mailboxDelivery *core.MailboxDeliveryMode) (subagentAnswer, error) {
	e.state.mu.Lock()
	defer e.state.mu.Unlock()
	state := &e.state.state
	next := state.clone()
	changed := confirmUnconfirmedSends(&next, send.target.peer.SessionID, requestID, afterEventKeys)
	if _, completed := next.completions[requestID]; completed {
		if _, unconfirmed := next.peerDeliveryUnconfirmed[requestID]; unconfirmed {
			delete(next.peerDeliveryUnconfirmed, requestID)
			changed = true
		}
		if changed {
			if err := e.persist(&next); err != nil {
				return subagentAnswer{}, err
			}
			*state = next
		}
		result, err := e.readResult(state, requestID)
		if err != nil {
			return subagentAnswer{}, err
		}
		if result == nil {
			return subagentAnswer{}, errors.New("a completed request has a durable reply")
		}
		return subagentAnswer{accepted: true, result: result}, nil
	}
	if _, answered := next.answeredWithoutAck[requestID]; !answered {
		next.answeredWithoutAck[requestID] = struct{}{}
		changed = true
	}
	if _, accepted := next.peerAcceptedRequests[requestID]; !accepted {
		next.peerAcceptedRequests[requestID] = struct{}{}
		changed = true
	}
	if _, unconfirmed := next.peerDeliveryUnconfirmed[requestID]; unconfirmed {
		delete(next.peerDeliveryUnconfirmed, requestID)
		changed = true
	}
	if boundUnconfirmedOrder(&next) {
		changed = true
	}
	if changed {
		if err := e.persist(&next); err != nil {
			return subagentAnswer{}, err
		}
		*state = next
	}
	return subagentAnswer{accepted: true, result: acceleratedSendResult(send, requestID, mailboxDelivery)}, nil
}

// answerPeerSendUnavailable answers a send that has no more peer attempts to
// make. It reports false when the daemon reconnected meanwhile: the daemon
// now owns the request, so the caller must keep waiting instead of reporting
// a stale outage.
func (e *SubagentEndpoint) answerPeerSendUnavailable(requestID, toolName string, presence *DaemonPresence) (subagentAnswer, bool, error) {
	reply, err := e.answerUnavailable(requestID, toolName, presence, true)
	if err != nil {
		return subagentAnswer{}, false, err
	}
	switch reply := reply.(type) {
	case unavailableReplyAnswered:
		return reply.answer, true, nil
	case unavailableReplyPeerAccepted:
		return e.unavailablePeerAcceptedReply(requestID, toolName, presence), true, nil
	case unavailableReplyStillConnected, unavailableReplyPeerSendInFlight:
		return subagentAnswer{}, false, nil
	}
	panic(fmt.Sprintf("unhandled unavailable reply %T", reply))
}

// waitAfterLostPeerAck waits for the daemon after a lost target ACK.
//
// A lost ACK is not a refusal: the target may have accepted the event, so
// the request is never withdrawn. In an outage the exact same command_id is
// resubmitted, so the target's Layer-1 dedup can confirm the acceptance;
// without that confirmation the outcome is reported as unknown.
func (e *SubagentEndpoint) waitAfterLostPeerAck(ctx context.Context, attempt *peerSendAttempt, toolName string, deadline time.Time) (subagentAnswer, error) {
	requestID := attempt.requestID
	presence := e.presence
	if presence == nil {
		return e.waitForDaemonResult(ctx, requestID, toolName, deadline)
	}
	for {
		unavailable, stopWaiting := presence.whenUnavailable(ctx, presenceQueue)
		result, interrupted, err := e.awaitResultOrInterrupt(ctx, requestID, deadline, unavailable)
		stopWaiting()
		if err != nil {
			return subagentAnswer{}, err
		}
		if !interrupted {
			return subagentAnswer{accepted: true, result: result}, nil
		}
		// The queue link went unavailable: recover the outage under an
		// admission of its own, which the passive wait did not hold.
		quiesceGuard, err := e.beginUnavailableMutation()
		if err != nil {
			return subagentAnswer{}, err
		}
		answer, done, err := e.recoverLostPeerAck(ctx, attempt, toolName, deadline, quiesceGuard)
		if err != nil {
			return subagentAnswer{}, err
		}
		if done {
			return answer, nil
		}
	}
}

// recoverLostPeerAck is one round of the lost-ACK wait after the queue link
// went unavailable; done is false when the wait goes on. It owns
// quiesceGuard: the admission ends with the round, or before the call waits
// for another caller's peer send.
func (e *SubagentEndpoint) recoverLostPeerAck(ctx context.Context, attempt *peerSendAttempt, toolName string, deadline time.Time, quiesceGuard *requestMutationGuard) (answer subagentAnswer, done bool, err error) {
	releaseQuiesce := sync.OnceFunc(func() { releaseRequestMutation(quiesceGuard) })
	defer releaseQuiesce()
	requestID := attempt.requestID
	presence := e.presence
	action, completed, err := e.lostAckDecision(requestID, presence)
	if err != nil {
		return subagentAnswer{}, false, err
	}
	switch action {
	case lostAckCompleted:
		return subagentAnswer{accepted: true, result: completed}, true, nil
	case lostAckContinue:
		return subagentAnswer{}, false, nil
	case lostAckWithdrawn:
		return subagentAnswer{result: daemonUnavailableResult(requestID, toolName, presence.queueUnavailableSeconds())}, true, nil
	case lostAckSettled:
		return e.answerPeerSendUnavailable(requestID, toolName, presence)
	case lostAckWaitRelease:
		releaseQuiesce()
		released, err := e.waitForPeerSendRelease(ctx, requestID, deadline)
		if err != nil {
			return subagentAnswer{}, false, err
		}
		if !released {
			answer, err := e.finishAtDeadline(requestID)
			return answer, true, err
		}
		return subagentAnswer{}, false, nil
	case lostAckResubmit:
	}

	// Re-check and take the slot only after the queue lock is released;
	// another caller may have settled it meanwhile.
	reclaim, err := e.reclaimPeerSend(requestID, attempt.send)
	if err != nil {
		return subagentAnswer{}, false, err
	}
	switch {
	case reclaim.completed != nil:
		return subagentAnswer{accepted: true, result: reclaim.completed}, true, nil
	case reclaim.withdrawn:
		return subagentAnswer{result: daemonUnavailableResult(requestID, toolName, presence.queueUnavailableSeconds())}, true, nil
	case reclaim.claim == peerSendClaimBusy:
		releaseQuiesce()
		released, err := e.waitForPeerSendRelease(ctx, requestID, deadline)
		if err != nil {
			return subagentAnswer{}, false, err
		}
		if !released {
			answer, err := e.finishAtDeadline(requestID)
			return answer, true, err
		}
		return subagentAnswer{}, false, nil
	case reclaim.claim == peerSendClaimDaemonClaimed:
		return e.answerPeerSendUnavailable(requestID, toolName, presence)
	case reclaim.claim == peerSendClaimAlreadyAccepted:
		return e.unavailablePeerAcceptedReply(requestID, toolName, presence), true, nil
	}
	return e.resubmitAfterLostAck(ctx, attempt, reclaim, toolName)
}

// resubmitAfterLostAck makes the one idempotent resubmit while holding the
// reclaimed peer-send guard, releasing it on every return. It reports false
// when the caller should keep waiting.
func (e *SubagentEndpoint) resubmitAfterLostAck(ctx context.Context, attempt *peerSendAttempt, reclaim peerSendReclaim, toolName string) (subagentAnswer, bool, error) {
	defer reclaim.guard.release()
	requestID := attempt.requestID
	outcome, err := submitPeerMailboxWithCommit(ctx, &attempt.send.target, &attempt.send.event, reclaim.afterEventKeys,
		func() error { return e.commitPeerMailboxRoute(requestID, attempt.send.eventKey) })
	if err == nil {
		if accepted, ok := outcome.(peerSubmitAccepted); ok {
			answer, err := e.finishAcceptedPeerSend(requestID, attempt.send, reclaim.afterEventKeys, accepted.mailboxDelivery)
			return answer, true, err
		}
	}
	// The target may still hold the first attempt, or may have restarted
	// after accepting it. Not even an explicit refusal of the resubmit proves
	// the send did not happen, and the queue still records it as unconfirmed,
	// so the decision never withdraws it. Decide while still holding the
	// slot, so no other call submits meanwhile.
	return e.answerPeerSendUnavailable(requestID, toolName, e.presence)
}

// lostAckAction is what the lost-ACK wait does once the queue link went
// unavailable.
type lostAckAction int

const (
	lostAckCompleted lostAckAction = iota
	lostAckContinue
	// lostAckSettled: the request's peer acceptance, daemon claim or earlier
	// answer already decides the reply; no resubmit can change it.
	lostAckSettled
	lostAckWithdrawn
	lostAckWaitRelease
	lostAckResubmit
)

// lostAckDecision decides, under one queue-lock hold, what the lost-ACK
// wait does once the queue link went unavailable: answer a completion, keep
// waiting, answer an already settled request, wait for another call's peer
// send, or resubmit.
func (e *SubagentEndpoint) lostAckDecision(requestID string, presence *DaemonPresence) (lostAckAction, *core.SubagentToolResult, error) {
	e.state.mu.Lock()
	defer e.state.mu.Unlock()
	state := &e.state.state
	result, err := e.readResult(state, requestID)
	if err != nil {
		return 0, nil, err
	}
	if result != nil {
		return lostAckCompleted, result, nil
	}
	if _, queued := state.requests[requestID]; !queued {
		return lostAckWithdrawn, nil, nil
	}
	if !presence.isQueueUnavailableNow() {
		return lostAckContinue, nil, nil
	}
	_, accepted := state.peerAcceptedRequests[requestID]
	_, claimed := state.claimedRequests[requestID]
	_, answered := state.answeredWithoutAck[requestID]
	if accepted || claimed || answered {
		return lostAckSettled, nil, nil
	}
	if _, inFlight := state.peerSendInFlight[requestID]; inFlight {
		return lostAckWaitRelease, nil, nil
	}
	return lostAckResubmit, nil, nil
}

// unavailablePeerAcceptedReply answers a confirmed peer acceptance while the
// daemon is away.
func (e *SubagentEndpoint) unavailablePeerAcceptedReply(requestID, toolName string, presence *DaemonPresence) subagentAnswer {
	seconds := presence.queueUnavailableSeconds()
	if result := e.peerAcceptedReply(requestID); result != nil {
		return subagentAnswer{accepted: true, result: result}
	}
	// The request is no longer in the queue, so the synthetic shape cannot
	// be rebuilt. The acceptance is still not a withdrawal.
	return subagentAnswer{accepted: true, result: daemonUnavailableOutcomeUnknownResult(requestID, toolName, seconds)}
}

// waitForPeerSendRelease waits until no serveOne owns the peer send for
// requestID, or a completion or acceptance settles it. It returns false at
// the deadline.
//
// The completed notification is taken before the state check so a release
// between the check and the wait cannot be lost.
func (e *SubagentEndpoint) waitForPeerSendRelease(ctx context.Context, requestID string, deadline time.Time) (bool, error) {
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	for {
		notified := e.completed.Changed()
		e.state.mu.Lock()
		state := &e.state.state
		_, inFlight := state.peerSendInFlight[requestID]
		_, queued := state.requests[requestID]
		_, completed := state.completions[requestID]
		_, accepted := state.peerAcceptedRequests[requestID]
		e.state.mu.Unlock()
		if !inFlight || !queued || completed || accepted {
			return true, nil
		}
		select {
		case <-notified:
		case <-timer.C:
			return false, nil
		case <-ctx.Done():
			return false, ctx.Err()
		}
	}
}

// waitForDaemonResult waits for a daemon completion, or for
// answerUnavailable to settle the request once the presence state machine
// says collection stopped.
func (e *SubagentEndpoint) waitForDaemonResult(ctx context.Context, requestID, toolName string, deadline time.Time) (subagentAnswer, error) {
	presence := e.presence
	if presence == nil {
		result, _, err := e.awaitResultOrInterrupt(ctx, requestID, deadline, nil)
		if err != nil {
			return subagentAnswer{}, err
		}
		return subagentAnswer{accepted: true, result: result}, nil
	}
	for {
		unavailable, stopWaiting := presence.whenUnavailable(ctx, presenceQueue)
		result, interrupted, err := e.awaitResultOrInterrupt(ctx, requestID, deadline, unavailable)
		stopWaiting()
		if err != nil {
			return subagentAnswer{}, err
		}
		if !interrupted {
			return subagentAnswer{accepted: true, result: result}, nil
		}
		quiesceGuard, err := e.beginUnavailableMutation()
		if err != nil {
			return subagentAnswer{}, err
		}
		answer, done, err := e.answerDaemonUnavailable(ctx, requestID, toolName, deadline, presence, quiesceGuard)
		if err != nil {
			return subagentAnswer{}, err
		}
		if done {
			return answer, nil
		}
	}
}

// answerDaemonUnavailable is one round of the daemon wait after the queue
// link went unavailable; done is false when the wait goes on. It owns
// quiesceGuard: the admission ends with the round, or before the call waits
// for another caller's peer send.
func (e *SubagentEndpoint) answerDaemonUnavailable(ctx context.Context, requestID, toolName string, deadline time.Time, presence *DaemonPresence, quiesceGuard *requestMutationGuard) (subagentAnswer, bool, error) {
	releaseQuiesce := sync.OnceFunc(func() { releaseRequestMutation(quiesceGuard) })
	defer releaseQuiesce()
	reply, err := e.answerUnavailable(requestID, toolName, presence, false)
	if err != nil {
		return subagentAnswer{}, false, err
	}
	switch reply := reply.(type) {
	case unavailableReplyStillConnected:
		// A poll reconnected before the queue lock was taken; keep the
		// ordinary wait.
		return subagentAnswer{}, false, nil
	case unavailableReplyPeerSendInFlight:
		releaseQuiesce()
		released, err := e.waitForPeerSendRelease(ctx, requestID, deadline)
		if err != nil {
			return subagentAnswer{}, false, err
		}
		if !released {
			answer, err := e.finishAtDeadline(requestID)
			return answer, true, err
		}
		return subagentAnswer{}, false, nil
	case unavailableReplyPeerAccepted:
		return e.unavailablePeerAcceptedReply(requestID, toolName, presence), true, nil
	case unavailableReplyAnswered:
		return reply.answer, true, nil
	}
	panic(fmt.Sprintf("unhandled unavailable reply %T", reply))
}

type subagentCompletion struct {
	delivered bool
	request   *core.SubagentToolRequest // Set only for a newly stored result.
}

// Complete records the daemon's result for a request it claimed. It reports
// whether a caller is still waiting for the reply.
//
// The queue decides whether anyone is owed the result: one for a request that
// is no longer outstanding was withdrawn, and its caller already told to
// retry, so it is dropped. Storing it would hold an admission slot no caller
// would ever release.
func (e *SubagentEndpoint) Complete(result core.SubagentToolResult) (subagentCompletion, error) {
	e.state.mu.Lock()
	defer e.state.mu.Unlock()
	state := &e.state.state
	if _, ok := state.completions[result.RequestID]; ok {
		return subagentCompletion{delivered: true}, nil
	}
	request, queued := state.requests[result.RequestID]
	if !queued {
		slog.Debug("dropping a result for a withdrawn sub-agent request", "request_id", result.RequestID)
		return subagentCompletion{}, nil
	}
	_, answered := state.answeredWithoutAck[result.RequestID]
	if err := e.storeResult(state, result); err != nil {
		return subagentCompletion{}, err
	}
	e.completed.SendReplace(struct{}{})
	return subagentCompletion{delivered: !answered, request: &request}, nil
}

// completeLocal completes a request this worker answered without ever
// queueing it for the daemon: a handback it settled or bounced itself.
func (e *SubagentEndpoint) completeLocal(result core.SubagentToolResult) error {
	e.state.mu.Lock()
	defer e.state.mu.Unlock()
	state := &e.state.state
	if _, ok := state.completions[result.RequestID]; ok {
		return nil
	}
	if err := e.storeResult(state, result); err != nil {
		return err
	}
	e.completed.SendReplace(struct{}{})
	return nil
}

func (e *SubagentEndpoint) storeResult(state *queueState, result core.SubagentToolResult) error {
	requestID := result.RequestID
	next := state.clone()
	_, queued := next.requests[requestID]
	_, answered := next.answeredWithoutAck[requestID]
	next.dropRequest(requestID)
	if !queued {
		// The daemon never saw a request this worker answered itself, and must
		// not be asked to retire a receipt for it, or a long outage of local
		// handbacks fills the 512-slot admission bound.
		next.daemonAcknowledged[requestID] = struct{}{}
	}
	// The caller is already gone, so the reply retires once the daemon
	// acknowledges its page.
	if answered {
		next.callerAcknowledged[requestID] = struct{}{}
	}
	unconfirmed := false
	for _, order := range next.unconfirmedSendOrder {
		unconfirmed = unconfirmed || slices.ContainsFunc(order, func(send [2]string) bool { return send[0] == requestID })
	}
	if result.IsError || (unconfirmed && sendResultConfirmsDelivery(result.Message)) {
		removeUnconfirmedSend(&next, requestID)
	}
	if err := e.writeResult(&result); err != nil {
		return err
	}
	next.completions[requestID] = core.SubagentCompletionFrom(&result)
	if err := e.retireReceipts(&next); err != nil {
		return err
	}
	if err := e.persist(&next); err != nil {
		return err
	}
	*state = next
	return nil
}

func (e *SubagentEndpoint) persist(state *queueState) error {
	guard, err := e.tryEnterQuiesceMutation()
	if err != nil {
		return err
	}
	defer releaseRequestMutation(guard)
	body, err := workerRuntimeMarshalPretty(state)
	if err != nil {
		return err
	}
	if err := core.AtomicWrite(e.path, body); err != nil {
		return fmt.Errorf("write sub-agent queue %s: %w", e.path, err)
	}
	state.generation++
	// The writer still holds the queue lock, so a woken waiter reads the
	// queue after this write is committed.
	e.generationWatch.SendReplace(state.generation)
	return nil
}

// generations changes after every write to the queue.
// execute runs one tool action as a request of this worker's own and
// returns its result, through the same queue and answer a socket caller gets.
func (e *SubagentEndpoint) execute(ctx context.Context, action core.SubagentToolAction) (*core.SubagentToolResult, error) {
	requestID, err := core.NewSessionID()
	if err != nil {
		return nil, err
	}
	reply, err := subagentsExecuteRequest(ctx, core.SubagentToolRequest{
		RequestID:   requestID,
		CreatedAtMs: core.EpochMillis(),
		Action:      action,
	}, e)
	if err != nil {
		return nil, err
	}
	if reply.Result == nil {
		return nil, errors.New("subscription request did not complete")
	}
	return reply.Result, nil
}

func (e *SubagentEndpoint) generations() *async.WatchCell[uint64] {
	return e.generationWatch
}

// takeResultAtDeadline inspects a result under the same lock used by
// Complete, so timeout and completion have one serialized winner.
//
// Without a result the caller is answered that the request is still pending,
// so it is recorded as gone in the same hold of the lock: another call for the
// request must not withdraw what this one was told is pending.
func (e *SubagentEndpoint) takeResultAtDeadline(requestID string) (*core.SubagentToolResult, error) {
	e.state.mu.Lock()
	defer e.state.mu.Unlock()
	result, err := e.readResult(&e.state.state, requestID)
	if err != nil || result != nil {
		return result, err
	}
	e.state.state.callerLeft(requestID)
	return nil, nil
}

// socketReply is the worker's answer on the sub-agent socket (serde
// deny_unknown_fields).
type socketReply struct {
	ControlLaneFull bool                     `json:"control_lane_full,omitempty"`
	Accepted        bool                     `json:"accepted"`
	Result          *core.SubagentToolResult `json:"result,omitempty"`
	// Daemon is set only when Result is absent.
	Daemon *workermcp.DaemonContact `json:"daemon,omitempty"`
}

// UnmarshalJSON requires `accepted` and refuses unknown fields.
func (r *socketReply) UnmarshalJSON(data []byte) error {
	type plain socketReply
	var value plain
	if err := workerRuntimeDecodeStrict(data, &value, "accepted"); err != nil {
		return err
	}
	*r = socketReply(value)
	return nil
}

// subagentsOpenEndpoint opens this worker's in-process sub-agent endpoint,
// without binding the socket a model's tools reach it through. writers owns
// the goroutines that report a finished turn to the parent.
func subagentsOpenEndpoint(root string, relay *RelayCell, writers *cellWriters, subagentKind *core.SubagentKind, handbackTool bool, presence *DaemonPresence) (*SubagentEndpoint, error) {
	endpoint, err := SubagentEndpointOpen(root)
	if err != nil {
		return nil, err
	}
	endpoint.presence = presence
	endpoint.writers = writers
	// Preserve a closed gate if this worker restarts during Move recovery. A
	// replacement worker explicitly reopens admission after it reconnects.
	endpoint.relay = relay
	endpoint.subagentKind = subagentKind
	endpoint.handbackTool = handbackTool
	if err := relay.TryWrite(func(owner *DurableRelay) { owner.unfinishedToolRequests = endpoint.unfinishedEffects }); err != nil {
		return nil, err
	}
	return endpoint, nil
}

// finishMCPConnection covers authentication until the handler takes over
// cancellation of the stream. A peer can stall before sending its proof.
func finishMCPConnection(ctx context.Context, pending *core.LocalPendingConn) net.Conn {
	stop := context.AfterFunc(ctx, func() { _ = pending.Close() })
	stream, err := pending.Finish()
	if !stop() {
		if err == nil {
			_ = stream.Close()
		}
		return nil
	}
	if err != nil {
		if ctx.Err() == nil {
			slog.Warn("MCP socket authentication failed", "error", err)
		}
		return nil
	}
	return stream
}

// subagentsServe binds the sub-agent socket in `root` and serves endpoint
// through it until the returned guard is released.
func subagentsServe(runtime *core.Runtime, root string, endpoint *SubagentEndpoint) (*subagentSocketGuard, error) {
	path := filepath.Join(root, SubagentSocket)
	_ = os.Remove(path)
	listener, socket, err := core.BindOwnedLocalListener(path)
	if err != nil {
		return nil, fmt.Errorf("bind sub-agent socket %s: %w", path, err)
	}
	listener.SetUnlinkOnClose(false)
	ctx, cancel := context.WithCancel(context.Background())
	service := endpoint.clone()
	task := core.Spawn(func() struct{} {
		var tasks sync.WaitGroup
		defer tasks.Wait()
		slots := make(chan struct{}, maxSocketTasks)
		for {
			select {
			case slots <- struct{}{}:
			case <-ctx.Done():
				return struct{}{}
			}
			pending, err := listener.AcceptPending()
			if err != nil {
				<-slots
				if ctx.Err() != nil {
					return struct{}{}
				}
				slog.Warn("sub-agent socket accept failed", "error", err)
				select {
				case <-time.After(100 * time.Millisecond):
				case <-ctx.Done():
					return struct{}{}
				}
				continue
			}
			tasks.Go(func() {
				defer func() { <-slots }()
				defer func() {
					if p := async.CapturePanic(recover()); p != nil {
						slog.Error("sub-agent socket task panicked", "panic", p.Error(), "stack", p.Stack)
					}
				}()
				stream := finishMCPConnection(ctx, pending)
				if stream == nil {
					return
				}
				if err := subagentsServeOne(ctx, stream, service); err != nil {
					slog.Warn("sub-agent MCP dispatch failed", "error", err.Error())
				}
			})
		}
	})
	return &subagentSocketGuard{cancel: cancel, task: task, listener: listener, socket: socket}, nil
}

// subagentSocketGuard stops the socket's accept loop and removes the socket
// when released (Rust's Drop).
type subagentSocketGuard struct {
	listener *core.LocalListener
	cancel   context.CancelFunc
	task     *core.JoinHandle[struct{}]
	socket   *core.SocketGuard
}

// Release stops admission and joins the accept loop and its clients.
func (g *subagentSocketGuard) Release() {
	g.detach()
	g.join()
}

func (g *subagentSocketGuard) join() {
	if g != nil {
		if _, err := g.task.Join(context.Background()); err != nil {
			slog.Warn("sub-agent socket task failed during shutdown", "error", err)
		}
	}
}

func (g *subagentSocketGuard) detach() {
	g.cancel()
	_ = g.listener.Close()
	if g.socket != nil {
		g.socket.Drop()
		g.socket = nil
	}
}

// subagentsSocketTimeout is whether err is an expired socket deadline.
func subagentsSocketTimeout(err error) bool {
	var netError net.Error
	return errors.Is(err, os.ErrDeadlineExceeded) || (errors.As(err, &netError) && netError.Timeout())
}

func subagentsServeOne(workerCtx context.Context, stream net.Conn, endpoint *SubagentEndpoint) error {
	var stopped chan struct{}
	defer func() {
		stream.Close()
		if stopped != nil {
			<-stopped
		}
	}()
	ctx, cancel := context.WithCancel(workerCtx)
	defer cancel()
	// The task ends with its context; closing the stream ends every wait on
	// it, as aborting the Rust task does.
	stop := context.AfterFunc(ctx, func() { stream.Close() })
	defer stop()
	reader := bufio.NewReader(stream)
	if err := stream.SetReadDeadline(time.Now().Add(socketIODeadline)); err != nil {
		return err
	}
	// A retry adds a socket-only deadline to a command that may already
	// fill the budget. MinInt64 has the longest signed decimal encoding.
	deadlineBytes := func(ms int64) int {
		return len(`,"reply_deadline_ms":`) + len(strconv.FormatInt(ms, 10))
	}
	line, ok, err := readBoundedLine(reader, core.RelayCommandByteBudget+deadlineBytes(math.MinInt64))
	if err != nil {
		if subagentsSocketTimeout(err) {
			return errors.New("sub-agent request read timed out")
		}
		return err
	}
	if !ok {
		return errors.New("sub-agent request ended before a frame")
	}
	if err := stream.SetReadDeadline(time.Time{}); err != nil {
		return err
	}
	var request core.SubagentToolRequest
	if err := json.Unmarshal([]byte(line), &request); err != nil {
		return fmt.Errorf("parse sub-agent request: %w", err)
	}
	// Count the original wire bytes except for the compact deadline
	// member. Whitespace and an explicit null still count in full.
	commandBytes := len(line)
	if request.ReplyDeadlineMs != nil {
		commandBytes -= deadlineBytes(*request.ReplyDeadlineMs)
	}
	if commandBytes > core.RelayCommandByteBudget {
		return errors.New("relay request frame is too large")
	}
	// A handback may already have spent the assignment's classifier
	// check before queue admission. It is never retried and stays with
	// the worker even if the caller disconnects.
	callCtx := workerCtx
	if _, handback := request.Action.(core.SubagentToolActionHandback); !handback {
		callCtx = ctx
		// One frame per connection. A disconnect cancels admission or
		// releases the reply waiter if the queue already owns the work.
		stopped = make(chan struct{})
		go func() {
			defer close(stopped)
			if _, err := reader.ReadByte(); !subagentsSocketTimeout(err) {
				cancel()
			}
		}()
	}
	reply, err := subagentsExecuteRequest(callCtx, request, endpoint)
	if err != nil {
		return err
	}
	// Stop the read before writing. The read deadline does not affect
	// the reply, and no more reads are made on this connection.
	if stopped != nil {
		if err := stream.SetReadDeadline(time.Now()); err != nil {
			return err
		}
		<-stopped
	}
	return subagentsWriteReply(ctx, stream, reply)
}

// subagentsExecuteRequest runs one tool request through this worker's queue
// to its answer: the socket server serves its callers with it, and so does
// the worker's own utility service for gh_subscribe.
//
// A caller is gone once the call that serves it has ended, however it ended
// and whether or not the answer reaches the caller. The reply's body stays
// until the daemon has acknowledged it too, so a repeat of the request ID
// before then gets the same answer.
func subagentsExecuteRequest(ctx context.Context, request core.SubagentToolRequest, endpoint *SubagentEndpoint) (socketReply, error) {
	// Enqueue and direct peer delivery share one admission with the cut.
	// Even read-only tools persist a request in the daemon queue.
	mutationGuard, err := endpoint.reserveQuiesceMutation()
	if err != nil {
		return socketReply{}, err
	}
	defer func() { releaseRequestMutation(mutationGuard) }()
	// Origin attribution belongs to this worker, never to the socket caller.
	request.OriginatingCommandID = nil
	if refused, err := subagentAdmissionRefusal(ctx, &request); (err != nil || refused != nil) && !endpoint.requestKnown(request.RequestID) {
		return socketReply{Result: refused}, err
	}
	_, handback := request.Action.(core.SubagentToolActionHandback)
	lane := endpoint.admission.control
	switch request.Action.(type) {
	case core.SubagentToolActionSpawn, core.SubagentToolActionSpawnOrchestrator:
		lane = endpoint.admission.long
	default:
	}
	select {
	case lane <- struct{}{}:
		defer func() { <-lane }()
	default:
		return socketReply{
			ControlLaneFull: lane == endpoint.admission.control && !handback,
			Accepted:        false,
			Result: &core.SubagentToolResult{
				RequestID:     request.RequestID,
				CompletedAtMs: core.EpochMillis(),
				IsError:       true,
				Message:       "Sub-agent request was not accepted: this operation's queue is full; retry later.",
			},
		}, nil
	}
	requestID := request.RequestID
	deadline := subagentReplyDeadline(&request)
	var queuedInput *core.SubagentToolResult
	if input, ok := request.Action.(core.SubagentToolActionSendInput); ok {
		message, err := jsonvalue.Marshal(jsonvalue.Object{
			{Key: "request_id", Value: requestID},
			{Key: "child_session_id", Value: input.ChildSessionID},
			{Key: "status", Value: "queued"},
			{Key: "next_action", Value: "Input is stored, not yet confirmed delivered. Use list_agents with child_session_id to check delivery. Do not resend it."},
		})
		if err != nil {
			return socketReply{}, err
		}
		queuedInput = &core.SubagentToolResult{
			RequestID:     requestID,
			CompletedAtMs: core.EpochMillis(),
			IsError:       false,
			Message:       string(message),
		}
	}
	// The gate makes an in-flight check the only decision for the child's
	// assignment, so concurrent handbacks wait until that check completes.
	var releaseGate func()
	if handback {
		release, err := endpoint.handbackGate.lock(ctx)
		if err != nil {
			return socketReply{}, err
		}
		releaseGate = release
	}
	unlockGate := func() {
		if releaseGate != nil {
			releaseGate()
			releaseGate = nil
		}
	}
	defer unlockGate()
	// A plain borrowed worker answers its own handback: its parent is a
	// colocated sibling, and the report is durable in this worker's relay.
	handbackChecked := false
	if handback {
		outcome, err := endpoint.tryLocalHandback(ctx, &request, mutationGuard)
		if err != nil {
			return socketReply{}, err
		}
		if outcome.handled != nil {
			defer endpoint.callerLeft(requestID)
			if err := endpoint.completeLocal(*outcome.handled); err != nil {
				return socketReply{}, err
			}
			unlockGate()
			return socketReply{Accepted: true, Result: outcome.handled}, nil
		}
		handbackChecked = outcome.checked
	}
	// The optional classifier fails open after five seconds.
	if !handbackChecked {
		bounced, err := endpoint.checkHandback(ctx, &request, mutationGuard)
		if err != nil {
			return socketReply{}, err
		}
		if bounced != nil {
			if err := endpoint.completeLocal(*bounced); err != nil {
				return socketReply{}, err
			}
		}
	}
	// Only a request this worker has not already seen can be refused before
	// admission: a retry of an accepted request must still reach its queue.
	toolName := core.SubagentToolActionToolName(request.Action)
	// A send to a colocated sibling can complete without the daemon, so it
	// must not be refused up front just because collection stopped. Every
	// other action keeps the immediate daemon-unavailable refusal.
	peerSend := endpoint.preparePeerSend(&request)
	if peerSend == nil && !endpoint.requestKnown(requestID) && endpoint.presence != nil {
		if seconds, unavailable := endpoint.presence.checkOrArmQueueUnavailable(toolName); unavailable {
			return socketReply{Result: daemonUnavailableResult(requestID, toolName, seconds)}, nil
		}
	}
	capturedOrigin := request.OriginatingCommandID
	request.OriginatingCommandID = nil
	accepted, queued, mark, peerPlan, err := endpoint.enqueueMarkedAtOriginWith(ctx, mutationGuard, request, capturedOrigin, peerSend)
	if err != nil {
		return socketReply{}, err
	}
	// Rust drops the plan, and its guard with it, on every return.
	if peerPlan != nil && peerPlan.guard != nil {
		defer peerPlan.guard.release()
	}
	unlockGate()
	if !accepted {
		return socketReply{Accepted: false, Result: queued}, nil
	}
	defer endpoint.callerLeft(requestID)
	var answer subagentAnswer
	switch {
	case queued != nil:
		answer = subagentAnswer{accepted: true, result: queued}
	case queuedInput != nil:
		answer = subagentAnswer{accepted: true, result: queuedInput}
	case peerPlan != nil && peerPlan.alreadyAccepted:
		// A target already accepted this request; answer this retry from
		// that fact without sending the event a second time.
		answer = subagentAnswer{accepted: true, result: acceleratedSendResult(&peerPlan.send, requestID, nil)}
	case peerPlan != nil:
		// The peer send owns the admission from here.
		peerGuard := mutationGuard
		mutationGuard = nil
		answer, err = endpoint.runPeerSend(ctx, requestID, peerPlan, peerGuard, toolName, deadline)
		if err != nil {
			return socketReply{}, err
		}
	default:
		releaseRequestMutation(mutationGuard)
		mutationGuard = nil
		answer, err = endpoint.waitForDaemonResult(ctx, requestID, toolName, deadline)
		if err != nil {
			return socketReply{}, err
		}
	}
	// Without a result, say whether the daemon has picked the request up: a
	// daemon that is restarting or stalled otherwise looks the same as a slow
	// action, and the model should act differently on the two.
	var daemon *workermcp.DaemonContact
	if answer.result == nil {
		contact := endpoint.daemonContact(mark)
		daemon = &contact
	}
	return socketReply{Accepted: answer.accepted, Result: answer.result, Daemon: daemon}, nil
}

func subagentsWriteReply(ctx context.Context, write net.Conn, reply socketReply) error {
	body, err := workerRuntimeMarshalJSON(reply)
	if err != nil {
		return err
	}
	body = append(body, '\n')
	if err := write.SetWriteDeadline(time.Now().Add(socketIODeadline)); err != nil {
		return err
	}
	if _, err := write.Write(body); err != nil {
		if subagentsSocketTimeout(err) {
			return errors.New("sub-agent response write timed out")
		}
		return fmt.Errorf("answer sub-agent request: %w", err)
	}
	return nil
}
