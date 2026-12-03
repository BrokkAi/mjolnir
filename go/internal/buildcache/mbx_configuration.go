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
