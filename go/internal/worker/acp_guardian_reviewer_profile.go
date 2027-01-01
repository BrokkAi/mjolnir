// Port of mj-worker/src/acp/guardian/reviewer_profile.rs.

// A reviewer uses the session's login and provider settings in a private
// home with no session-owned hooks, permission exceptions, or MCP
// registrations.

package worker

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"

	"github.com/BrokkAi/acp-go/jsonvalue"
	"github.com/BurntSushi/toml"
	"github.com/tailscale/hujson"
	"go.yaml.in/yaml/v4"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// reviewerSessionEnvironment is the session-owned environment a reviewer
// never inherits.
var reviewerSessionEnvironment = []string{
	core.SessionManagedSubagentEnv,
	core.SessionMessageMCPEnv,
	core.SessionRawLaunchRecordEnv,
	"MJOLNIR_MAILBOX_HOOK",
	musePrefixes,
}

func reviewerRemoveSessionEnvironment(environment map[string]string) {
	for _, name := range reviewerSessionEnvironment {
		removeEnvKey(environment, name)
	}
}

// Checked against Muse 1.4.28's settings.json loader and -c validator.
// A whole object can supply session tools, permissions or instructions
// even when -c refuses individual fields. Exclude the root in both places.
var museReviewerDroppedConfig = []string{
	"hooks", "managed_hooks_path", "managed_hooks_env_vars",
	"plugins", "plugin_keys", "managed_plugins_path", "skills", "managed_skills_path",
	"mcpServers", "mcp_servers", "permissions", "approval_judge", "runtime_capabilities",
	"presets", "run", "agents", "agent_definitions", "tools", "local_session_messaging",
	"context", "prompt", "memory",
}

// opencodeReviewerDroppedConfig are the top-level opencode.json keys that
// carry the session's own content, which a reviewer must not inherit:
// instructions and the references and skills that feed the agent context,
// agents and their selection (`default_agent`, the OpenCode 1 `mode`),
// commands, MCP servers, tool and permission exceptions, and the formatters
// and language servers that run programs. Every other member stays as it is,
// as for the other harnesses (reviewerStageJSON). That includes the person's
// own plugins, `policies` and `experimental`: a `plugin.use` deny or a
// `provider.use` allow there must still apply to the reviewer, and the plugins
// stay because a provider may need one to sign in (#1621; #2192 tracks
// narrowing them). `automations` is on when absent, so dropping it here would
// not turn it off; the document configureOpencodeRules writes does, for the
// session and its reviewer alike.
//
// The names come from the pinned OpenCode 2.5.1: Config.Info in
// packages/schema/src/config.ts and normalize in
// packages/core/src/config/normalize.ts, in the OpenCode 2 spellings and the
// OpenCode 1 ones it still reads (`agent`, `command`, `permission`,
// `reference`, `tools`, `mode`). A pin change needs the list read again.
var opencodeReviewerDroppedConfig = []string{
	"instructions", "reference", "references", "skills",
	"agent", "agents", "default_agent", "mode",
	"command", "commands", "mcp",
	"tools", "permission", "permissions",
	"formatter", "lsp",
}

// mcodeReviewerConfig follows the provider settings in a reviewer's mcode
// config.yaml. `tools` is the only default-deny mcode 0.8.8 has: a tool it does
// not list is not registered, while a wildcard deny rule matches nothing. PTC
// would register run_code beside the list.
const mcodeReviewerConfig = `agents:
  default:
    tools: [read, glob, grep]
    builtinTools: []
    skills: []
    features: {webSearch: false, delegation: false, mavis: false}
beta: {ptc: false}
askUser: {enabled: false}
memory: {enabled: false}
skills: {external: {enabled: false}}
`

// dshReviewerPatchRows are the rows of DSH's SDK profile patch that configure
// the model provider dsh-acp uses, such as a custom endpoint. Every other row
// can carry prompts, tools, permissions or code.
var dshReviewerPatchRows = []string{"llm-deepseek", "llm-retry"}

// mcodeReviewerPermissions lets those tools read outside the working directory
// without asking. mcode still asks about secret files such as `.env`, and that
// request is refused. An entry mcode cannot parse makes it ask about every tool.
const mcodeReviewerPermissions = `{"version":2,"allow":[` +
	`{"tool_name":"read","matcher":{"kind":"tool"}},` +
	`{"tool_name":"glob","matcher":{"kind":"tool"}},` +
	`{"tool_name":"grep","matcher":{"kind":"tool"}}],"deny":[],"ask":[]}`

// reviewerHomesDirectory holds a directory for each of a worker's reviewers,
// under the worker root: whatever removes a stopped worker's root removes
// them with it, however the worker ended.
const reviewerHomesDirectory = "guardian"

// clearReviewerHomes removes what the reviewers of a killed worker left in root.
func clearReviewerHomes(root string) {
	reviewerRemoveDirectory(filepath.Join(root, reviewerHomesDirectory))
}

// reviewerDirectoryCreate creates a reviewer's own directory under the worker
// root and, in it, the empty directory it works in. Each reviewer has its own:
// a replacement can start while the reviewer it replaces is still being
// stopped.
func reviewerDirectoryCreate(root string) (directory, cwd string, err error) {
	homes := filepath.Join(root, reviewerHomesDirectory)
	if err := os.MkdirAll(homes, 0o700); err != nil {
		return "", "", err
	}
	if directory, err = os.MkdirTemp(homes, ""); err != nil {
		return "", "", err
	}
	cwd = filepath.Join(directory, "cwd")
	// Harnesses look for project files in each parent up to a `.git`. An empty
	// one ends that search here, should the worker root lie in a repository.
	if err := os.MkdirAll(filepath.Join(cwd, ".git"), 0o755); err != nil {
		reviewerRemoveDirectory(directory)
		return "", "", err
	}
	return directory, cwd, nil
}

// reviewerStageHome stages the reviewer's private home in its directory, from
// the session's: the login and provider settings, without the session's hooks,
// permission exceptions, or MCP registrations. It points environment and args
// at the new home. Where a harness would ask before reading the workspace from
// another directory, the home also lets it read there. An environment that
// names no harness home gets none.
func reviewerStageHome(directory string, spec *LaunchSpec, environment map[string]string, args []string) error {
	harness := spec.Harness
	value, ok := core.LookupEnvironment(environment, harness.HomeEnv())
	if !ok {
		// Standalone bridges can supply a self-contained command instead of
		// a worker-staged harness profile.
		return nil
	}
	source := harness.HomeFromEnvironment(value)
	home := filepath.Join(directory, "home")
	if harness.NestedHome() {
		home = filepath.Join(home, harness.ProductLeaf())
	}
	if err := os.MkdirAll(home, 0o755); err != nil {
		return err
	}
	_, apiKeyOnly := harness.APIKeyVariable()
	if harness == core.HarnessKindKimi {
		// Keep the OAuth files and their locks under one owner. Nothing else
		// from the session's Kimi home (notably mcp.json) is shared.
		credentials := filepath.Join(source, "credentials")
		if _, err := os.Lstat(credentials); err == nil {
			if err := core.InstallDirectoryLink(credentials, filepath.Join(home, "credentials")); err != nil {
				return err
			}
		} else if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		if err := reviewerCopyFile(source, home, "device_id"); err != nil {
			return err
		}
	} else if !apiKeyOnly && !harness.KeepsLoginsInDatabase() {
		// OpenCode's logins live in the session's database, which refreshes
		// them in place. The reviewer keeps using that database (see below)
		// instead of importing a second copy of a rotating token.
		if err := reviewerCopyFile(source, home, harness.CredentialFileName()); err != nil {
			return err
		}
	}
	switch harness {
	case core.HarnessKindCodex:
		if err := reviewerStageTOML(source, home, func(config map[string]any) {
			for _, key := range []string{"hooks", "mcp_servers", "plugins", "sandbox_mode"} {
				delete(config, key)
			}
			config["default_permissions"] = ":read-only"
			if catalog, ok := config["model_catalog_json"].(string); ok && !filepath.IsAbs(catalog) {
				config["model_catalog_json"] = core.Text(filepath.Join(source, catalog))
			}
		}); err != nil {
			return err
		}
	case core.HarnessKindClaude:
		if err := reviewerStageJSON(source, home, ".claude.json", "mcpServers", "projects"); err != nil {
			return err
		}
		if err := reviewerStageJSON(source, home, "settings.json",
			"hooks", "permissions", "enabledPlugins", "extraKnownMarketplaces"); err != nil {
			return err
		}
	case core.HarnessKindAntigravity:
		// agy 1.6.1 asks about every read outside the reviewer's empty cwd.
		// Give it only workspace reads, never the session's project file.
		roots, err := spec.resolvedWorkspaceRoots()
		if err != nil {
			return err
		}
		var project antigravityProject
		project.grants.Set("v2Migrated", true)
		for _, root := range roots {
			rule, err := antigravityDirectoryRule("read_file", root)
			if err != nil {
				return fmt.Errorf("Antigravity reviewer workspace: %w", err)
			}
			project.allow = append(project.allow, rule)
		}
		if err := project.write(antigravityProjectPath(home)); err != nil {
			return err
		}
		homeArgs := harness.HomeCLIArgs(home)
		for index := 0; index+1 < len(args); index++ {
			if args[index] == homeArgs[0] {
				args[index+1] = homeArgs[1]
				break
			}
		}
	case core.HarnessKindKimi, core.HarnessKindGrok:
		if err := reviewerStageTOML(source, home, func(config map[string]any) {
			for _, key := range []string{"hooks", "mcp_servers", "plugins", "permission"} {
				delete(config, key)
			}
			if harness == core.HarnessKindKimi {
				reconcileKimiQuestion(config, false)
				// Kimi 2.10.0 writes inside its own Git worktree without asking,
				// and the reviewer's working directory looks like one.
				config["permission"] = map[string]any{"rules": []map[string]any{
					{"pattern": "Write", "decision": "deny"},
					{"pattern": "Edit", "decision": "deny"},
				}}
			}
		}); err != nil {
			return err
		}
		if harness == core.HarnessKindGrok {
			if err := reviewerCopyFile(source, home, "agent_id"); err != nil {
				return err
			}
		}
	case core.HarnessKindOpenCode:
		// Only the configuration directory is the reviewer's own: the
		// session's AGENTS.md, skills and other files there stay behind.
		for _, file := range []string{"opencode.json", "opencode.jsonc"} {
			if err := reviewerStageOpencodeConfig(source, home, file); err != nil {
				return err
			}
		}
	case core.HarnessKindMuse, core.HarnessKindMuseNative:
		// The empty working directory needs no project trust. Neither
		// startup limit covers tools registered by MCP servers or plugins.
		if err := reviewerStageJSON(source, home, "settings.json", museReviewerDroppedConfig...); err != nil {
			return err
		}
		catalog := filepath.Join(".data", "muse", "model-catalog")
		if info, err := os.Stat(filepath.Join(source, catalog)); err == nil && info.IsDir() {
			entries, err := os.ReadDir(filepath.Join(source, catalog))
			if err != nil {
				return err
			}
			for _, entry := range entries {
				if entry.Type().IsRegular() {
					if err := reviewerCopyFile(source, home, filepath.Join(catalog, entry.Name())); err != nil {
						return err
					}
				}
			}
		}
	case core.HarnessKindVibe:
		// The API key is in the environment. No folder is trusted here, so
		// Vibe loads no rules or configuration from one.
		if err := reviewerStageVibeConfig(spec, home); err != nil {
			return err
		}
	case core.HarnessKindCopilot:
		// The login is in config.json, copied above. settings.json can grant
		// URLs without asking, run hooks, add plugin marketplaces and open
		// other local sessions to this one.
		if err := reviewerStageJSON(source, home, "settings.json",
			"hooks", "allowedUrls", "extraKnownMarketplaces", "enabledPlugins", "sessionManagementTools"); err != nil {
			return err
		}
	case core.HarnessKindDsh:
		if err := reviewerStageDshHome(source, home); err != nil {
			return err
		}
		// DSH also reads the person's ~/.agents unless this names another
		// directory; the private one has none.
		applyEnvOverrides(environment, map[string]string{"DSH_AGENTS_HOME": core.Text(filepath.Join(home, "agents"))})
	case core.HarnessKindRiver:
		return fmt.Errorf("River Pilot cannot run as an isolated reviewer")
	case core.HarnessKindMcode:
		// Written afresh, because the session can edit its own copy. The key
		// is in the environment.
		if err := core.WriteMcodeHome(home, core.McodeProviderConfig+mcodeReviewerConfig); err != nil {
			return err
		}
		if err := core.AtomicWrite(filepath.Join(home, "permission.json"), []byte(mcodeReviewerPermissions)); err != nil {
			return err
		}
	default:
		panic(fmt.Sprintf("unknown harness kind %q", string(harness)))
	}
	data, hasData := core.LookupEnvironment(environment, "XDG_DATA_HOME")
	harness.ConfigureStagedHomeEnvironment(home, environment)
	if harness == core.HarnessKindOpenCode {
		// The database holds the logins and the session's own state, and
		// has one owner: the session. The reviewer opens that database as
		// it did before it had a configuration directory of its own.
		if hasData {
			applyEnvOverrides(environment, map[string]string{"XDG_DATA_HOME": data})
		} else {
			removeEnvKey(environment, "XDG_DATA_HOME")
		}
	}
	return nil
}

// reviewerStageVibeConfig lets the reviewer's Vibe read the workspace, which
// is not its working directory. The grants are Vibe 3.2.7's own encoding of a
// read-only path grant. Neither changes which commands run without asking:
// Vibe's built-in list of read-only commands decides that, as it does for a
// Vibe that works in the workspace. A read grant would also cover the `.env`
// files Vibe asks about there, so those are denied.
func reviewerStageVibeConfig(spec *LaunchSpec, home string) error {
	roots, err := spec.resolvedWorkspaceRoots()
	if err != nil {
		return err
	}
	grants := make([]string, len(roots))
	for index, root := range roots {
		grants[index] = "vibe-path-read:directory_recursive:" + core.Text(root)
	}
	var body bytes.Buffer
	if err := toml.NewEncoder(&body).Encode(map[string]any{"tools": map[string]any{
		"read_file": map[string]any{"allowlist": grants, "denylist": []string{"*/.[eE][nN][vV]*"}},
		"bash":      map[string]any{"allowlist_extra": grants},
	}}); err != nil {
		return err
	}
	return core.AtomicWrite(filepath.Join(home, "config.toml"), body.Bytes())
}

// reviewerStageDshHome writes the reviewer's DSH home: no native sub-agents,
// and only the provider rows of the profile's patch. DSH's key and model list
// come from the environment, so nothing else is needed.
func reviewerStageDshHome(source, home string) error {
	if err := core.AtomicWrite(filepath.Join(home, core.DshHomeDirectory, core.DshHomePatchFile),
		[]byte(core.DshNativeSubagentsPatch())); err != nil {
		return err
	}
	patch := core.HarnessKindDsh.StagedUserPath(core.DshSdkPatchFile)
	data, ok, err := reviewerReadOptional(filepath.Join(source, patch))
	if err != nil || !ok {
		return err
	}
	var entries []yaml.Node
	if err := yaml.Unmarshal(data, &entries); err != nil {
		return fmt.Errorf("parse staged reviewer %s: %w", patch, err)
	}
	type row struct {
		ID     string `yaml:"id"`
		Config any    `yaml:"config"`
	}
	rows := []row{}
	for index := range entries {
		// Only `id` and `config` are read, so an `insert`, which loads code,
		// cannot come along.
		var entry struct {
			ID     string    `yaml:"id"`
			Config yaml.Node `yaml:"config"`
		}
		if entries[index].Decode(&entry) != nil || entry.Config.IsZero() || !slices.Contains(dshReviewerPatchRows, entry.ID) {
			continue
		}
		// Decoding comes first: it refuses an alias that contains itself.
		kept := row{ID: entry.ID}
		if err := entry.Config.Decode(&kept.Config); err != nil {
			return fmt.Errorf("parse staged reviewer %s: %w", patch, err)
		}
		if !yamlIsPlainData(&entry.Config) {
			return fmt.Errorf("the DSH reviewer cannot use the computed values of %s in %s", entry.ID, patch)
		}
		rows = append(rows, kept)
	}
	encoded, err := yaml.Marshal(rows)
	if err != nil {
		return err
	}
	return core.AtomicWrite(filepath.Join(home, patch), encoded)
}

// yamlIsPlainData reports whether node holds only YAML's own types. DSH
// evaluates a `!!js` value as code when it starts.
func yamlIsPlainData(node *yaml.Node) bool {
	switch node.ShortTag() {
	case "!!map", "!!seq", "!!str", "!!int", "!!float", "!!bool", "!!null", "!!merge", "!!timestamp":
	default:
		return false
	}
	if node.Alias != nil && !yamlIsPlainData(node.Alias) {
		return false
	}
	return !slices.ContainsFunc(node.Content, func(child *yaml.Node) bool { return !yamlIsPlainData(child) })
}

// reviewerStageOpencodeConfig writes the reviewer's copy of one of the
// session's OpenCode configuration files: every member but those in
// opencodeReviewerDroppedConfig, as plain JSON. OpenCode warns about a
// configuration file it cannot read or parse and goes on without it, so a file
// of the session's that is unreadable, not JSONC or not an object is skipped
// the same way; only a failure to write the reviewer's own directory is an
// error. The file is read and parsed once, and no string in it is decoded, so
// nothing in a file that parses can fail later.
func reviewerStageOpencodeConfig(source, home, file string) error {
	path := filepath.Join(source, file)
	data, ok, err := reviewerReadOptional(path)
	if err == nil && !ok {
		return nil
	}
	skip := func(kind string) error {
		slog.Warn("skipping a session OpenCode configuration file the reviewer cannot use",
			"target", "mj_guardian", "file", path, "kind", kind)
		return nil
	}
	if err != nil {
		return skip("unreadable")
	}
	document, object, err := jsonGhRulesDocument(string(data))
	if err != nil {
		return skip("not a JSONC object")
	}
	object.Members = slices.DeleteFunc(object.Members, func(member hujson.ObjectMember) bool {
		name, ok := jsonGhRulesStringValue(&member.Name)
		return ok && slices.Contains(opencodeReviewerDroppedConfig, name)
	})
	document.Standardize()
	return core.AtomicWrite(filepath.Join(home, file), document.Pack())
}

// reviewerReadOptional reads path; ok is false when it does not exist. The
// session can replace its files, so a FIFO there must not block the review.
func reviewerReadOptional(path string) ([]byte, bool, error) {
	kind, data, err := core.ReadRegularFile(path)
	if err == nil && kind == core.RegularFileNotRegular {
		err = errors.New("not a regular file")
	}
	if err != nil {
		return nil, false, fmt.Errorf("read reviewer input %s: %w", path, err)
	}
	return data, kind == core.RegularFileBytes, nil
}

func reviewerCopyFile(source, home, file string) error {
	data, ok, err := reviewerReadOptional(filepath.Join(source, file))
	if err != nil || !ok {
		return err
	}
	return core.AtomicWrite(filepath.Join(home, file), data)
}

// reviewerStageTOML writes the reviewer's config.toml: the session's after edit.
// A session without one still gets the reviewer's own restrictions.
func reviewerStageTOML(source, home string, edit func(config map[string]any)) error {
	data, _, err := reviewerReadOptional(filepath.Join(source, "config.toml"))
	if err != nil {
		return err
	}
	config := map[string]any{}
	if _, err := core.DecodeTOML(string(data), &config); err != nil {
		return fmt.Errorf("parse staged reviewer TOML configuration: %w", core.TOMLDocumentError(string(data), err))
	}
	edit(config)
	var encoded bytes.Buffer
	if err := toml.NewEncoder(&encoded).Encode(config); err != nil {
		return err
	}
	return core.AtomicWrite(filepath.Join(home, "config.toml"), encoded.Bytes())
}

func reviewerStageJSON(source, home, file string, remove ...string) error {
	data, ok, err := reviewerReadOptional(filepath.Join(source, file))
	if err != nil || !ok {
		return err
	}
	// Copilot CLI's settings.json may hold comments and trailing commas;
	// standardizing leaves plain JSON as it is.
	data, err = hujson.Standardize(data)
	if err != nil {
		return fmt.Errorf("parse staged reviewer %s: %w", file, err)
	}
	value, err := jsonvalue.Parse(data)
	config, isObject := value.(jsonvalue.Object)
	if err != nil || !isObject {
		if err == nil {
			err = errors.New("invalid type: expected a map")
		}
		return fmt.Errorf("parse staged reviewer %s: %w", file, err)
	}
	for _, key := range remove {
		// serde_json's Map::remove with preserve_order.
		config.SwapDelete(key)
	}
	encoded, err := jsonvalue.Marshal(config)
	if err != nil {
		return err
	}
	return core.AtomicWrite(filepath.Join(home, file), encoded)
}
