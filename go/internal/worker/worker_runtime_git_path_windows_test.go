//go:build windows

package worker

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestGitLauncherPrependsWithoutReplacingWindowsPath(t *testing.T) {
	original := `"` + filepath.Join(t.TempDir(), "Git;x", "cmd") + `";` + t.TempDir()
	bin := filepath.Join(t.TempDir(), "launchers")
	environment := map[string]string{"Path": original}
	if err := prependGithubCLIPath(bin, environment, core.SshHostOsWindows); err != nil {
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

func TestWindowsOpenCodeReviewerReplacesMixedCaseConfig(t *testing.T) {
	input := `{"plugins":["C:\\session\\opencode-guardian"],"permissions":[]}`
	environment := map[string]string{"OPENCODE_CONFIG_CONTENT": `{}`, "opencode_config_content": input}
	reviewer, err := opencodeReviewerEnvironment(environment)
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	for key := range reviewer {
		if strings.EqualFold(key, opencodeContent) {
			count++
		}
	}
	config, ok := core.LookupEnvironment(reviewer, opencodeContent)
	if !ok || count != 1 || !strings.Contains(config, guardianReviewerPlugin) || !strings.Contains(config, `"deny"`) {
		t.Fatalf("reviewer config has %d spellings: %q", count, config)
	}
	if environment["opencode_config_content"] != input {
		t.Fatal("reviewer preparation changed the session environment")
	}
}

func TestWindowsManagedSubagentDirectiveUsesKeyCase(t *testing.T) {
	config := core.WorkerLaunchConfig{Environment: map[string]string{strings.ToLower(core.SessionManagedSubagentEnv): "1"}}
	if !config.IsManagedSubagent() {
		t.Fatal("mixed-case managed-subagent directive was not recognized")
	}
}

func TestWindowsShellHookUsesCanonicalEnvironmentKeys(t *testing.T) {
	dir := t.TempDir()
	original := filepath.Join(dir, "user-bash-env")
	profile := map[string]string{"bash_env": original, "mj_session_bash_env": "stale"}
	environment := map[string]string{}
	applyEnvOverrides(environment, profile)
	hook := filepath.Join(dir, "mj-bash-env")
	if err := shellEnvironmentConfigure(hook, environment); err != nil {
		t.Fatal(err)
	}
	launched := supervisorEnvironment(&AcpSupervisorSpec{Environment: environment}, nil)
	if launched["BASH_ENV"] != shellEnvironmentReference || launched[shellEnvironmentOwned] != hook || launched["MJ_ORIGINAL_BASH_ENV"] != original {
		t.Fatalf("BASH_ENV=%q, %s=%q, original=%q", launched["BASH_ENV"], shellEnvironmentOwned, launched[shellEnvironmentOwned], launched["MJ_ORIGINAL_BASH_ENV"])
	}
	for name := range launched {
		if (strings.EqualFold(name, "BASH_ENV") && name != "BASH_ENV") || (strings.EqualFold(name, shellEnvironmentOwned) && name != shellEnvironmentOwned) {
			t.Fatalf("noncanonical hook variable %q", name)
		}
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
	if want := canonicalTestPath(t, filepath.Join(profileDir, "git.exe")); err != nil || !strings.EqualFold(resolved, want) {
		t.Fatalf("resolved Git = %q, want %q: %v", resolved, want, err)
	}
}

// canonicalTestPath is path as resolveCommand reports a command: with every
// link resolved and every short name spelled out. A runner's temporary
// directory is given by its short name (C:\Users\RUNNER~1), so a path built
// from t.TempDir() is not the text a resolved one has.
func canonicalTestPath(t *testing.T, path string) string {
	t.Helper()
	canonical, err := core.Canonicalize(path)
	if err != nil {
		t.Fatal(err)
	}
	return canonical
}

func TestWindowsProfileAndSupervisorPathWinnerReachesChild(t *testing.T) {
	if os.Getenv("MJ_PATH_CHILD") == "1" {
		fmt.Print(os.Getenv("PATH"))
		os.Exit(0)
	}
	upper, mixed := t.TempDir(), t.TempDir()
	for _, dir := range []string{upper, mixed} {
		if err := os.WriteFile(filepath.Join(dir, "git.exe"), []byte("fixture"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	profile := map[string]string{"PATH": upper, "Path": mixed}
	staged := map[string]string{}
	core.ApplyEnvironmentForTarget(staged, profile, core.SshHostOsWindows)
	if got, ok := core.LookupEnvironmentForTarget(staged, "PATH", core.SshHostOsWindows); !ok || got != mixed {
		t.Fatalf("staged PATH = %q, %v", got, ok)
	}
	// A retained supervisor spec can also contain both spellings.
	spec := AcpSupervisorSpec{Environment: profile}
	environment := supervisorEnvironment(&spec, map[string]string{"PATH": upper, "Path": upper, "SystemRoot": os.Getenv("SystemRoot"), "MJ_PATH_CHILD": "1"})
	count := 0
	for name := range environment {
		if strings.EqualFold(name, "PATH") {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("supervisor PATH entries = %v", environment)
	}
	resolved, err := resolveCommand("git.exe", environment)
	if want := canonicalTestPath(t, filepath.Join(mixed, "git.exe")); err != nil || !strings.EqualFold(resolved, want) {
		t.Fatalf("resolved Git = %q, want %q: %v", resolved, want, err)
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	command := exec.Command(executable, "-test.run=^TestWindowsProfileAndSupervisorPathWinnerReachesChild$")
	command.Env = workerRuntimeEnvironmentList(environment)
	output, err := core.RunCapturingStdout(command)
	if err != nil || !output.Status.Success() || string(output.Stdout) != mixed {
		t.Fatalf("child PATH = %q, status = %v, err = %v", output.Stdout, output.Status, err)
	}
}
