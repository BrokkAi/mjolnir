//go:build windows

package worker

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestWindowsCredentialFreeLaunchOmitsHostGitHubCredentials(t *testing.T) {
	if os.Getenv("MJ_TEST_CREDENTIAL_ENV_CHILD") != "1" {
		executable, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		command := exec.Command(executable, "-test.run=^TestWindowsCredentialFreeLaunchOmitsHostGitHubCredentials$", "-test.v")
		command.Env = append(os.Environ(),
			"MJ_TEST_CREDENTIAL_ENV_CHILD=1", "GH_TOKEN=host-secret", "GITHUB_TOKEN=host-secret",
			"GH_ENTERPRISE_TOKEN=host-secret", "GITHUB_ENTERPRISE_TOKEN=host-secret",
			"GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=credential.helper", "GIT_CONFIG_VALUE_0=inherited-helper",
			"GIT_CONFIG_PARAMETERS='credential.helper'='parameter-helper'")
		output, err := core.RunWithInput(command, nil)
		if err != nil || !output.Status.Success() {
			t.Fatalf("credential-free worker process: %v\n%s\n%s", err, output.Stdout, output.Stderr)
		}
		return
	}
	if os.Getenv("GIT_CONFIG_KEY_0") != "credential.helper" {
		t.Fatal("worker did not inherit the test Git configuration")
	}
	root := t.TempDir()
	home := filepath.Join(root, "home")
	setup := filepath.Join(root, "setup")
	for _, dir := range []string{home, setup} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(home, ".gitconfig"), []byte("[credential]\n\thelper = host-helper\n"), 0600); err != nil {
		t.Fatal(err)
	}
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	environment := map[string]string{"HOME": home, "Path": os.Getenv("PATH"), "Gh_Token": "host-secret"}
	token := filepath.Join(root, "github-token")
	if err := os.WriteFile(token, []byte("host-secret"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := ConfigureGithubCLI(root, environment, &home, nil, true); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(token); !os.IsNotExist(err) {
		t.Fatalf("session token still exists: %v", err)
	}
	config := &core.WorkerLaunchConfig{NoGithubCredentials: true, Environment: environment, BridgeCommand: git, Cwd: root}
	launch, err := PrepareHarnessLaunch(context.Background(), core.HarnessKindCodex, core.HarnessRuntimePolicyImage, core.ExecutionPolicyConfiguredApprovals, AcpSupervisorSpecFrom(config))
	if err != nil {
		t.Fatal(err)
	}
	defer launch.Release()
	for _, name := range core.GithubAuthenticationEnvironment {
		if _, found := core.LookupEnvironment(launch.environment, name); found {
			t.Fatalf("launch environment retained %s", name)
		}
	}
	for _, name := range []string{"GIT_CONFIG_COUNT", "GIT_CONFIG_KEY_0", "GIT_CONFIG_VALUE_0"} {
		if _, found := core.LookupEnvironment(launch.environment, name); found {
			t.Fatalf("launch environment retained %s", name)
		}
	}
	if got, _ := core.LookupEnvironment(launch.environment, "GIT_CONFIG_PARAMETERS"); got != sessionGitConfigParameters(root) {
		t.Fatalf("unexpected session Git parameters %q", got)
	}
	command := exec.Command(git, "config", "--get-all", "credential.helper")
	command.Dir = root
	for name, value := range launch.environment {
		command.Env = append(command.Env, name+"="+value)
	}
	output, err := core.RunWithInput(command, nil)
	if err != nil {
		t.Fatal(err)
	}
	if output.Status.ExitCode() != 1 || strings.TrimSpace(string(output.Stdout)) != "" {
		t.Fatalf("Git exposed a host credential helper: exit=%v stdout=%q stderr=%q", output.Status, output.Stdout, output.Stderr)
	}
}

// A Windows session with GitHub credentials keeps inherited Git settings
// above a repository's own, as Git does outside the session (#2749), and its
// helper still comes after them.
func TestWindowsSessionKeepsInheritedGitConfigAboveTheRepository(t *testing.T) {
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	home := filepath.Join(root, "home")
	repository := filepath.Join(root, "repository")
	for _, dir := range []string{home, repository} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	run := func(environment map[string]string, args ...string) string {
		t.Helper()
		command := exec.Command(git, args...)
		command.Dir = repository
		for _, entry := range os.Environ() {
			if !strings.HasPrefix(strings.ToUpper(entry), "GIT_") {
				command.Env = append(command.Env, entry)
			}
		}
		command.Env = append(command.Env, "HOME="+home, "GIT_CONFIG_NOSYSTEM=1")
		for name, value := range environment {
			if strings.HasPrefix(strings.ToUpper(name), "GIT_") {
				command.Env = append(command.Env, name+"="+value)
			}
		}
		output, err := core.RunWithInput(command, nil)
		if err != nil || !output.Status.Success() {
			t.Fatalf("git %q: %v\n%s", args, err, output.Stderr)
		}
		return strings.TrimSpace(string(output.Stdout))
	}
	isolated := map[string]string{"GIT_CONFIG_GLOBAL": os.DevNull}
	run(isolated, "init", "-q")
	run(isolated, "config", "user.email", "local@example.invalid")
	run(isolated, "config", "credential.helper", "")

	environment := map[string]string{
		"HOME": home, "Path": os.Getenv("PATH"),
		"Git_Config_Parameters": "'user.email'='inherited@example.invalid'",
		"GIT_CONFIG_COUNT":      "1", "GIT_CONFIG_KEY_0": "credential.helper", "GIT_CONFIG_VALUE_0": "inherited-helper",
	}
	if err := ConfigureGithubCLI(root, environment, &home, nil, false); err != nil {
		t.Fatal(err)
	}
	if got := run(environment, "config", "user.email"); got != "inherited@example.invalid" {
		t.Fatalf("user.email = %q", got)
	}
	// Git applies helper settings in this order; the last is the session's.
	helpers := strings.Split(run(environment, "config", "--show-scope", "--get-regexp", `^credential\.`), "\n")
	if last := helpers[len(helpers)-1]; !strings.HasPrefix(last, "command\tcredential.https://gist.github.com.helper ") || !strings.Contains(last, "auth git-credential") {
		t.Fatalf("Git ends the helper settings with %q: %q", last, helpers)
	}
}
