//go:build windows

package worker

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestWindowsClaudeProfileExcludesGlobalInstructionsWithoutCacheLink(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, ".local", "share", "hel", "workers", "session")
	profile := filepath.Join(base, ".local", "share", "hel", "profiles", "session")
	user := filepath.Join(base, "user")
	xdg := filepath.Join(base, "config")
	machine := filepath.Join(base, "machine")
	for _, dir := range []string{root, profile, user, xdg, machine} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(machine, "config.toml"), []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	config := launchConfig(profile)
	config.SessionID, config.Harness = "session", core.HarnessKindClaude
	config.Environment = map[string]string{core.HarnessKindClaude.HomeEnv(): profile, "HOME": user, "XDG_CONFIG_HOME": xdg, "MJ_MBX_CONFIG_DIR": machine}
	_, _, _, err := applyProfileConfiguration(context.Background(), root, &config, profileCapabilities{}, map[string]string{}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(profile, "settings.json"))
	if err != nil {
		t.Fatal(err)
	}
	var settings struct {
		Excludes []string `json:"claudeMdExcludes"`
	}
	if err := json.Unmarshal(data, &settings); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(settings.Excludes, filepath.Join(user, ".claude", "CLAUDE.md")) {
		t.Fatalf("exclusions: %q", settings.Excludes)
	}
	if _, err := os.Lstat(filepath.Join(xdg, "mbx", "config.toml")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("cache link exists: %v", err)
	}
}
