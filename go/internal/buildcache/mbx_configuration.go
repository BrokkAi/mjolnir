// Port of mj-build-cache/src/mbx/configuration.rs.
//
// The host's own mbx configuration, which is only ever read. Each session's
// launch stages a private snapshot of it; nothing is published into the
// shared cache directory.

package buildcache

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/BurntSushi/toml"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// configurationHostDirectory is the directory of the host's own mbx
// configuration.
func configurationHostDirectory(host CacheHost, executor core.CommandExecutor) (string, error) {
	if host.IsLocal() {
		directory, err := os.UserConfigDir()
		if err != nil {
			return "", errors.New("locate host mbx configuration")
		}
		return pathJoin(directory, "mbx"), nil
	}
	command := host.ShellCommand(`printf '%s' "${XDG_CONFIG_HOME:-$HOME/.config}/mbx"`, label, nil,
		"locate host mbx configuration")
	output, err := executor.Execute(&command)
	if err != nil {
		return "", err
	}
	output, err = mbxChecked(output, &command)
	if err != nil {
		return "", err
	}
	path, err := fromUTF8(output.Stdout)
	if err != nil {
		return "", fmt.Errorf("decode mbx configuration path: %w", err)
	}
	if !filepath.IsAbs(path) {
		return "", errors.New("host mbx configuration directory is not absolute")
	}
	return path, nil
}

// configurationReadFile is the machine mbx configuration file at path, or
// nil when it does not exist.
func configurationReadFile(host CacheHost, path string, executor core.CommandExecutor) (*string, error) {
	command := host.ShellCommand(readConfigScript, label, []string{path}, "read machine mbx configuration")
	output, err := executor.Execute(&command)
	if err != nil {
		return nil, err
	}
	if output.Status == 3 {
		return nil, nil
	}
	output, err = mbxChecked(output, &command)
	if err != nil {
		return nil, err
	}
	text, err := fromUTF8(output.Stdout)
	if err != nil {
		return nil, fmt.Errorf("decode machine mbx configuration: %w", err)
	}
	return &text, nil
}

// configurationConfiguredLimit is the size string `table.field` sets in an
// mbx configuration text, or nil when the text or the field is absent.
func configurationConfiguredLimit(text *string, table, field string) (*string, error) {
	if text == nil {
		return nil, nil
	}
	var document map[string]any
	if _, err := toml.Decode(*text, &document); err != nil {
		return nil, fmt.Errorf("parse host mbx configuration: %w", err)
	}
	section, ok := document[table].(map[string]any)
	if !ok {
		return nil, nil
	}
	raw, ok := section[field]
	if !ok {
		return nil, nil
	}
	value, ok := raw.(string)
	if !ok {
		return nil, fmt.Errorf("mbx %s.%s must be a size string", table, field)
	}
	if _, size := core.ParseBuildCacheSize(value); value != "none" && !size {
		return nil, fmt.Errorf("mbx %s.%s is not a size: %s", table, field, core.RustDebugString(value))
	}
	return &value, nil
}

// configurationReconcileContainerConfig is the host configuration as a
// session's container must see it, so the mbx inside reads and writes only
// the mounts that session was created with.
//
// The host's configuration can change after the container was created, or
// between the inspection that chose its mounts and this read. `cache_dir` and
// `[target] root` are therefore pinned to what the session recorded; every
// other setting passes through. A document that already agrees is returned
// byte for byte. A rewrite drops comments and formatting.
//
// A record from before the target root was recorded (nil) mounted only the
// cache directory, so a root outside it is removed and mbx falls back to
// `<cache>/targets`; a root inside it is kept.
//
// A document that is not TOML is refused without quoting it: it can hold
// credentials, and the error reaches notices and logs.
func configurationReconcileContainerConfig(text string, cache *core.SessionBuildCache) (string, error) {
	document, err := core.TOMLTableFromStr(text)
	if err != nil {
		if offset, ok := core.TOMLErrorOffset(err); ok {
			// The parser's offset can differ from toml's (an unterminated
			// array at end of file is reported a line earlier); only the
			// error text is affected.
			line := strings.Count(text[:min(offset, len(text))], "\n") + 1
			return "", fmt.Errorf("the host mbx configuration is not valid TOML (line %d)", line)
		}
		return "", errors.New("the host mbx configuration is not valid TOML")
	}
	directory := core.Normalize(cache.Directory)
	changed := false

	if value, ok := document["cache_dir"]; ok {
		configured, isString := value.(string)
		if !isString {
			return "", errors.New("the host mbx configuration's cache_dir must be a string")
		}
		if !pathEqual(core.Normalize(core.Join(directory, configured)), directory) {
			document["cache_dir"] = core.Text(cache.Directory)
			changed = true
		}
	}

	var configuredRoot *string
	if target, ok := document["target"]; ok {
		table, isTable := target.(map[string]any)
		if !isTable {
			return "", errors.New("the host mbx configuration's target must be a table")
		}
		if root, ok := table["root"]; ok {
			text, isString := root.(string)
			if !isString {
				return "", errors.New("the host mbx configuration's target.root must be a string")
			}
			configuredRoot = &text
		}
	}
	var current string
	if configuredRoot != nil {
		current = core.Normalize(core.Join(directory, *configuredRoot))
	} else {
		current = core.Normalize(pathJoin(directory, "targets"))
	}
	switch recorded := cache.TargetRoot; {
	case recorded != nil && !pathEqual(core.Normalize(*recorded), current):
		target, ok := document["target"].(map[string]any)
		if !ok {
			target = map[string]any{}
			document["target"] = target
		}
		target["root"] = core.Text(*recorded)
		changed = true
	case recorded == nil && configuredRoot != nil && !core.IsWithin(current, directory):
		if target, ok := document["target"].(map[string]any); ok {
			delete(target, "root")
		}
		changed = true
	}

	if !changed {
		return text, nil
	}
	serialized, err := core.TOMLTableToString(document)
	if err != nil {
		return "", fmt.Errorf("serialize the container's mbx configuration: %w", err)
	}
	return serialized, nil
}
