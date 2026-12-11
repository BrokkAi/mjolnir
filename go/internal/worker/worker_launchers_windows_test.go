//go:build windows

package worker

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// Hard-won: #1994: PowerShell found the session's extensionless `git` script
// and could not run it, and cmd.exe skipped it and ran the real git.exe, so
// neither shell applied the credential-free rules. The test starts both
// shells, as a Windows harness does, with the session's PATH.
func TestPowerShellAndCmdRunTheSessionLaunchers(t *testing.T) {
	directory := t.TempDir()
	if strings.ContainsAny(directory, " &()^%!") {
		t.Skipf("the shell command lines below take no quoting, and %s needs it", directory)
	}
	worker := filepath.Join(directory, "worker")
	project := filepath.Join(directory, "project")
	for _, path := range []string{worker, project} {
		if err := os.MkdirAll(path, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	environment := map[string]string{"PATH": os.Getenv("PATH"), "HOME": directory}
	if err := ConfigureGithubCLI(worker, environment, &directory, nil, true); err != nil {
		t.Fatal(err)
	}
	testSupportGit(project, "init", "-q")
	helper := "!f() { echo username=repo-user; echo password=repo-secret; }; f"
	for key, value := range map[string]string{
		"credential.helper":                            helper,
		"credential.https://github.com.helper":         helper,
		"http.https://github.com/org/repo.extraheader": "Authorization: repo-secret",
	} {
		testSupportGit(project, "config", key, value)
	}
	input := filepath.Join(directory, "input")
	if err := os.WriteFile(input, []byte("protocol=https\nhost=github.com\npath=org/repo\n\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(worker, "bin")
	sessionEnvironment := append(os.Environ(), runtimeRelayEnvironList(environment)...)
	// Environment entries later in the list win, and Windows names are
	// case-insensitive, so `Path` from the process is replaced by `PATH`.
	run := func(command *exec.Cmd) (string, int) {
		command.Env = sessionEnvironment
		command.Dir = directory
		output := runtimeRelayRun(t, command, nil)
		return string(output.Stdout) + string(output.Stderr), output.Status.ExitCode()
	}

	script := strings.Join([]string{
		"$ErrorActionPreference = 'Stop'",
		"'git=' + (Get-Command git).Source",
		"'gh=' + (Get-Command gh).Source",
		"$header = git -C " + project + " config --get-urlmatch http.extraheader https://github.com/org/repo",
		"'header=[' + $header + ']'",
		"gh auth token",
		"'gh-status=' + $LASTEXITCODE",
	}, "; ")
	output, status := run(exec.Command("powershell.exe", "-NoProfile", "-NonInteractive", "-Command", script))
	if status != 0 {
		t.Fatalf("PowerShell exited %d: %s", status, output)
	}
	for _, want := range []string{
		"git=" + filepath.Join(bin, "git.exe"),
		"gh=" + filepath.Join(bin, "gh.exe"),
		"header=[]",
		"gh-status=1",
	} {
		if !strings.Contains(output, want) {
			t.Fatalf("PowerShell output lacks %q:\n%s", want, output)
		}
	}

	command := exec.Command("cmd.exe")
	command.SysProcAttr = &syscall.SysProcAttr{CmdLine: `cmd.exe /d /s /c "where git & type ` + input + ` | git -C ` + project + ` credential fill"`}
	output, _ = run(command)
	// `where` prints the long spelling of a path whose temporary directory the
	// runner names by its 8.3 short form (`RUNNER~1`), so compare the files,
	// not the text.
	first, _, _ := strings.Cut(output, "\r\n")
	resolved, resolvedErr := os.Stat(first)
	expected, expectedErr := os.Stat(filepath.Join(bin, "git.exe"))
	if resolvedErr != nil || expectedErr != nil || !os.SameFile(resolved, expected) {
		t.Fatalf("cmd.exe resolves git to %q, want %q:\n%s", first, filepath.Join(bin, "git.exe"), output)
	}
	if strings.Contains(output, "secret") || strings.Contains(output, "password=") {
		t.Fatalf("cmd.exe recovered a repository credential:\n%s", output)
	}
}
