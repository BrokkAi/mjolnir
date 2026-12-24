//go:build windows

package worker

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"os/exec"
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
	otherHome := filepath.Join(base, "other-home")
	xdg := filepath.Join(base, "config")
	machine := filepath.Join(base, "machine")
	for _, dir := range []string{root, profile, user, otherHome, xdg, machine, filepath.Join(user, ".claude")} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(machine, "config.toml"), []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(user, ".claude", "CLAUDE.md"), []byte("host instructions"), 0600); err != nil {
		t.Fatal(err)
	}
	config := launchConfig(profile)
	config.SessionID, config.Harness = "session", core.HarnessKindClaude
	config.Environment = map[string]string{core.HarnessKindClaude.HomeEnv(): profile, "HOME": otherHome, "XDG_CONFIG_HOME": xdg, "MJ_MBX_CONFIG_DIR": machine}
	_, _, _, err := applyProfileConfiguration(context.Background(), root, &config, profileCapabilities{}, map[string]string{"USERPROFILE": user}, gitHarnessSandbox{}, nil)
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
	if slices.Contains(settings.Excludes, filepath.Join(otherHome, ".claude", "CLAUDE.md")) {
		t.Fatalf("excluded HOME instead of USERPROFILE: %q", settings.Excludes)
	}
	if _, err := os.Lstat(filepath.Join(xdg, "mbx", "config.toml")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("cache link exists: %v", err)
	}
}

func TestWindowsMuseWritesAuthenticationUnderStagedHome(t *testing.T) {
	muse := os.Getenv("MJ_TEST_MUSE_EXE")
	if muse == "" {
		t.Skip("set MJ_TEST_MUSE_EXE to the pinned managed Windows Muse executable")
	}
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "component"), 0700); err != nil {
		t.Fatal(err)
	}
	configRoot := root + `\component\..\config`
	home := configRoot + `\muse`
	environment := map[string]string{}
	core.HarnessKindMuseNative.ConfigureStagedHomeEnvironmentForTarget(home, core.SshHostOsWindows, environment)
	if got := environment["XDG_CONFIG_HOME"]; got != configRoot {
		t.Fatalf("config root %q, want %q", got, configRoot)
	}
	if got := environment["XDG_DATA_HOME"]; got != home+`\.data` {
		t.Fatalf("data root %q, want %q", got, home+`\.data`)
	}
	command := exec.Command(muse, "auth", "set", "--api-key-stdin")
	command.Env = os.Environ()
	for name, value := range environment {
		command.Env = append(command.Env, name+"="+value)
	}
	output, err := core.RunWithInput(command, []byte("synthetic-not-a-real-token\n"))
	if err != nil || !output.Status.Success() {
		t.Fatalf("write synthetic credential: %v, %s", err, output.Stderr)
	}
	if _, err := os.Stat(filepath.Join(home, "auth.json")); err != nil {
		t.Fatalf("credential missing from staged home: %v", err)
	}
}
