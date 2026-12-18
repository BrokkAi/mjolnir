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

	"github.com/BrokkAi/acp-go/jsonvalue"
	"github.com/BurntSushi/toml"
	"github.com/tailscale/hujson"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// reviewerSessionEnvironment is the session-owned environment a reviewer
// never inherits.
var reviewerSessionEnvironment = []string{
	core.SessionManagedSubagentEnv,
	core.SessionMessageMCPEnv,
	core.SessionRawLaunchRecordEnv,
	"MJOLNIR_MAILBOX_HOOK",
	"MUSE_ACP_ALLOW_COMMAND_PREFIXES",
}

func reviewerRemoveSessionEnvironment(environment map[string]string) {
	for _, name := range reviewerSessionEnvironment {
		removeEnvKey(environment, name)
	}
}

// opencodeReviewerDroppedConfig are the opencode.json keys a reviewer does not
// read: instructions, MCP servers, permission exceptions, agents, commands and
// skills, and the formatters and language servers that run programs. OpenCode 2
// also reads the OpenCode 1 spellings.
var opencodeReviewerDroppedConfig = []string{
	"instructions", "mcp", "mcpServers", "permission", "permissions", "agent", "agents",
	"command", "commands", "skills", "hooks", "formatter", "lsp",
}

// reviewerProfileStage stages the reviewer's private home from the
// session's: the login and provider settings, without
// the session's hooks, permission exceptions, or MCP registrations. It
// points environment and args at the new home and returns its directory,
// which the caller removes once the reviewer is gone; "" when the harness
// keeps no staged home to copy.
func reviewerProfileStage(harness core.HarnessKind, environment map[string]string, args []string) (string, error) {
	if harness == core.HarnessKindDsh || harness == core.HarnessKindMcode {
		return "", nil
	}
	value, ok := core.LookupEnvironment(environment, harness.HomeEnv())
	if !ok {
		// Standalone bridges can supply a self-contained command instead of
		// a worker-staged harness profile.
		return "", nil
	}
	source := harness.HomeFromEnvironment(value)
	profile, err := os.MkdirTemp("", "mj-guardian-")
	if err != nil {
		return "", err
	}
	staged := false
	defer func() {
		if !staged {
			_ = os.RemoveAll(profile)
		}
	}()
	home := profile
	if harness.NestedHome() {
		home = filepath.Join(profile, harness.ProductLeaf())
	}
	if err := os.MkdirAll(home, 0o755); err != nil {
		return "", err
	}
	if harness == core.HarnessKindKimi {
		// Keep the OAuth files and their locks under one owner. Nothing else
		// from the session's Kimi home (notably mcp.json) is shared.
		credentials := filepath.Join(source, "credentials")
		if _, err := os.Lstat(credentials); err == nil {
			if err := core.InstallDirectoryLink(credentials, filepath.Join(home, "credentials")); err != nil {
				return "", err
			}
		} else if !errors.Is(err, fs.ErrNotExist) {
			return "", err
		}
		if err := reviewerCopyFile(source, home, "device_id"); err != nil {
			return "", err
		}
	} else if !harness.KeepsLoginsInDatabase() {
		// OpenCode's logins live in the session's database, which refreshes
		// them in place. The reviewer keeps using that database (see below)
		// instead of importing a second copy of a rotating token.
		if err := reviewerCopyFile(source, home, harness.CredentialFileName()); err != nil {
			return "", err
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
			return "", err
		}
	case core.HarnessKindClaude:
		if err := reviewerStageJSON(source, home, ".claude.json", "mcpServers", "projects"); err != nil {
			return "", err
		}
		if err := reviewerStageJSON(source, home, "settings.json",
			"hooks", "permissions", "enabledPlugins", "extraKnownMarketplaces"); err != nil {
			return "", err
		}
	case core.HarnessKindAntigravity:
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
		}); err != nil {
			return "", err
		}
		if harness == core.HarnessKindGrok {
			if err := reviewerCopyFile(source, home, "agent_id"); err != nil {
				return "", err
			}
		}
	case core.HarnessKindOpenCode:
		// Only the configuration directory is the reviewer's own: the
		// session's AGENTS.md, skills and other files there stay behind.
		// opencode.json keeps the provider settings and the person's
		// plugins, which a provider may need to sign in
		// (opencodeReviewerEnvironment keeps the same plugins). OpenCode
		// skips a configuration file that is not valid JSONC, so does this.
		for _, file := range []string{"opencode.json", "opencode.jsonc"} {
			data, ok, err := reviewerReadOptional(filepath.Join(source, file))
			if err != nil {
				return "", err
			}
			if !ok {
				continue
			}
			if configuration, valid := core.OpencodeConfiguration(string(data)); !valid || reviewerNotObject(configuration) {
				slog.Warn("skipping the reviewer's OpenCode configuration that is not a JSONC object", "target", "mj_guardian", "file", filepath.Join(source, file))
				continue
			}
			if err := reviewerStageJSON(source, home, file, opencodeReviewerDroppedConfig...); err != nil {
				return "", err
			}
		}
	case core.HarnessKindMuse, core.HarnessKindMuseNative:
		if err := reviewerStageJSON(source, home, "settings.json", "hooks", "permissions"); err != nil {
			return "", err
		}
		if err := reviewerCopyFile(source, home, "trust.json"); err != nil {
			return "", err
		}
		catalog := filepath.Join(".data", "muse", "model-catalog")
		if info, err := os.Stat(filepath.Join(source, catalog)); err == nil && info.IsDir() {
			entries, err := os.ReadDir(filepath.Join(source, catalog))
			if err != nil {
				return "", err
			}
			for _, entry := range entries {
				if entry.Type().IsRegular() {
					if err := reviewerCopyFile(source, home, filepath.Join(catalog, entry.Name())); err != nil {
						return "", err
					}
				}
			}
		}
	case core.HarnessKindCopilot:
		// The login is in config.json, copied above. settings.json can grant
		// URLs without asking, run hooks, add plugin marketplaces and open
		// other local sessions to this one.
		if err := reviewerStageJSON(source, home, "settings.json",
			"hooks", "allowedUrls", "extraKnownMarketplaces", "enabledPlugins", "sessionManagementTools"); err != nil {
			return "", err
		}
	default:
		panic("unreachable: DSH and MiniMax Code stage no reviewer home")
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
	staged = true
	return profile, nil
}

func reviewerNotObject(configuration any) bool {
	_, isObject := configuration.(map[string]any)
	return !isObject
}

// reviewerReadOptional reads path; ok is false when it does not exist.
func reviewerReadOptional(path string) ([]byte, bool, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("read reviewer input %s: %w", path, err)
	}
	return data, true, nil
}

func reviewerCopyFile(source, home, file string) error {
	data, ok, err := reviewerReadOptional(filepath.Join(source, file))
	if err != nil || !ok {
		return err
	}
	return core.AtomicWrite(filepath.Join(home, file), data)
}

func reviewerStageTOML(source, home string, edit func(config map[string]any)) error {
	data, ok, err := reviewerReadOptional(filepath.Join(source, "config.toml"))
	if err != nil || !ok {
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
