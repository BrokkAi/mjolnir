//go:build windows

package worker

import (
	"context"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/harnessinstall"
)

func TestWindowsHarnessUsesAccountEnvironmentAndLoadsBashHook(t *testing.T) {
	account, err := harnessinstall.Discover()
	if err != nil {
		t.Fatal(err)
	}
	previous := loginEnvironmentResolve
	loginEnvironmentResolve = func(context.Context) (harnessinstall.LoginEnvironmentEnvironment, error) {
		return maps.Clone(account), nil
	}
	t.Cleanup(func() { loginEnvironmentResolve = previous })
	t.Setenv("MJ_TEST_SSH_PROCESS_ONLY", "not-an-account-variable")
	environment, err := launchEnvironment(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := core.LookupEnvironment(environment, "MJ_TEST_SSH_PROCESS_ONLY"); ok {
		t.Fatal("harness inherited a process-only variable")
	}
	for _, name := range []string{"SystemRoot", "ComSpec", "PATHEXT", "TEMP", "USERPROFILE", "PATH"} {
		want, ok := core.LookupEnvironment(account, name)
		got, present := core.LookupEnvironment(environment, name)
		if !ok || want == "" || !present || got != want {
			t.Errorf("account variable %s was not retained", name)
		}
	}
	git, err := resolveCommand("git.exe", environment)
	if err != nil {
		t.Fatal(err)
	}
	sh, err := core.POSIXShellFromGit(context.Background(), childCommand(git, []string{"--exec-path"}, environment))
	if err != nil {
		t.Fatal(err)
	}
	bash := filepath.Join(filepath.Dir(sh), "bash.exe")
	dir := t.TempDir()
	original := filepath.Join(dir, "user-bash-env")
	if err := os.WriteFile(original, []byte("export MJ_TEST_BASH_HOOK=loaded\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	applyEnvOverrides(environment, map[string]string{"bash_env": original})
	hook := filepath.Join(dir, "session-bash-env")
	if err := shellEnvironmentConfigure(hook, environment); err != nil {
		t.Fatal(err)
	}
	command := exec.Command(bash, "-c", `printf %s "$MJ_TEST_BASH_HOOK"`)
	command.Env = workerRuntimeEnvironmentList(environment)
	output, err := core.RunCapturingStdout(command)
	if err != nil || !output.Status.Success() || strings.TrimSpace(string(output.Stdout)) != "loaded" {
		t.Fatalf("Git Bash hook output = %q, status = %v, error = %v", output.Stdout, output.Status, err)
	}
}
