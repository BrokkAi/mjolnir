//go:build windows

package worker

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestGitLauncherPrependsWithoutReplacingWindowsPath(t *testing.T) {
	original := filepath.Join(t.TempDir(), "Git", "cmd")
	bin := filepath.Join(t.TempDir(), "launchers")
	environment := map[string]string{"Path": original}
	if err := prependGithubCLIPath(bin, environment); err != nil {
		t.Fatal(err)
	}
	if got, want := environment["Path"], bin+string(os.PathListSeparator)+original; got != want {
		t.Fatalf("Path = %q, want %q", got, want)
	}
	for name := range environment {
		if strings.EqualFold(name, "PATH") && name != "Path" {
			t.Fatalf("duplicate path key %q", name)
		}
	}
}

func TestGitConfigEnvironmentUsesWindowsKeyCase(t *testing.T) {
	environment := map[string]string{"Git_Config_Count": "1", "Git_Config_Key_0": "user.name", "Git_Config_Value_0": "Example"}
	entries := takeEnvironmentGitConfig(environment)
	if len(entries) != 1 || entries[0].key != "user.name" || entries[0].value != "Example" {
		t.Fatalf("Git config entries = %+v", entries)
	}
	if len(environment) != 0 {
		t.Fatalf("Git config entries left in environment: %v", environment)
	}
}

func TestWindowsCommandLookupUsesMixedCasePath(t *testing.T) {
	dir := t.TempDir()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	expected := filepath.Join(dir, "fixture.exe")
	if err := os.Link(executable, expected); err != nil {
		t.Fatal(err)
	}
	environment := map[string]string{"Path": dir}
	command := childCommand("fixture.exe", nil, environment)
	if command.Err != nil || !strings.EqualFold(command.Path, expected) {
		t.Fatalf("child command = %q, %v", command.Path, command.Err)
	}
	bridge, err := bridgeExecutable("fixture.exe", environment)
	if err != nil || !strings.EqualFold(bridge, expected) {
		t.Fatalf("bridge = %q, %v", bridge, err)
	}
}

func TestWindowsGitResolutionUsesStagedProfilePath(t *testing.T) {
	targetDir, profileDir := t.TempDir(), t.TempDir()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{targetDir, profileDir} {
		if err := os.Link(executable, filepath.Join(dir, "git.exe")); err != nil {
			t.Fatal(err)
		}
	}
	environment := map[string]string{}
	core.ApplyEnvironmentForTarget(environment, map[string]string{"Path": targetDir}, core.SshHostOsWindows)
	core.ApplyEnvironmentForTarget(environment, map[string]string{"PATH": profileDir}, core.SshHostOsWindows)
	resolved, err := resolveCommand("git.exe", environment)
	if err != nil || !strings.EqualFold(resolved, filepath.Join(profileDir, "git.exe")) {
		t.Fatalf("resolved Git = %q, %v", resolved, err)
	}
}
