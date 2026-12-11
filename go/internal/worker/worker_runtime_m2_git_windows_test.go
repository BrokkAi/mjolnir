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
	for _, name := range core.GithubAuthenticationEnvironment {
		t.Setenv(name, "host-secret")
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
	command := exec.Command(git, "config", "--global", "--get", "credential.helper")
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
