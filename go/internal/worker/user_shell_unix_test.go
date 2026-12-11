// Port of the `cfg(unix)` tests of mj-worker/src/user_shell.rs. A Windows
// worker runs a `!` command in Windows PowerShell inside a job object
// (user_shell_windows.go), so there each test runs its command in that
// shell's language.

//go:build unix || windows

package worker

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// userShellStartAllowance bounds a wait for a short command: Windows
// PowerShell alone takes seconds to start on a loaded host.
func userShellStartAllowance() time.Duration {
	if runtime.GOOS == "windows" {
		return 30 * time.Second
	}
	return 5 * time.Second
}

// Hard-won: 6c391e1b: ENOENT diagnostics named the command instead of the missing shell.
func TestMissingLoginShellIsNamedInsteadOfTheCommand(t *testing.T) {
	if runtime.GOOS == "windows" {
		// Windows PowerShell sits below the session's Windows directory.
		windowsDirectory := filepath.Join(t.TempDir(), "Windows")
		_, err := userShellProgram(map[string]string{"SystemRoot": windowsDirectory})
		missing := filepath.Join(windowsDirectory, "System32", "WindowsPowerShell", "v1.0", "powershell.exe")
		if err == nil || err.Error() != "shell "+missing+" not found" {
			t.Fatalf("error = %v", err)
		}
		return
	}
	_, err := userShellProgram(map[string]string{"SHELL": "/nonexistent/bin/bash"})
	if err == nil || err.Error() != "shell /nonexistent/bin/bash not found" {
		t.Fatalf("error = %v", err)
	}
	shell, err := userShellProgram(map[string]string{"SHELL": "/usr/bin/fish"})
	if err != nil || shell != "/bin/sh" {
		t.Fatalf("shell = %q, %v", shell, err)
	}
}

func TestUserShellRestoresGithubWrapperAfterLoginProfile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("#1796: a Windows worker installs no GitHub wrapper (gh rules)")
	}
	cwd := t.TempDir()
	worker := t.TempDir()
	bin := filepath.Join(worker, "bin")
	if err := os.Mkdir(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	wrapper := filepath.Join(bin, "gh")
	core.InstallFakeCommand(bin, "gh", "#!/bin/sh\nexit 0\n")
	environment := map[string]string{
		"PATH":          "/usr/bin:/bin",
		"GH_TOKEN":      "stale-token",
		"GITHUB_TOKEN":  "also-stale",
		githubCLIBinEnv: bin,
	}
	eventsQueue := newRuntimeEventQueue(16)
	events := eventsQueue.rx
	shells := NewUserShellRegistry(cwd, environment, RuntimeEventSenderFrom(eventsQueue))
	defer shells.Close()
	if err := shells.Start(
		"shell-github-path",
		`printf '%s\n%s|%s\n' "$(command -v gh)" "${GH_TOKEN-unset}" "${GITHUB_TOKEN-unset}"`,
	); err != nil {
		t.Fatal(err)
	}

	result := userShellFinished(t, events, 5*time.Second, "user shell did not finish")
	if result.Status != core.UserShellStatusExited {
		t.Fatalf("status = %s: %+v", result.Status, result)
	}
	if want := fmt.Sprintf("%s\nunset|unset\n", wrapper); result.Stdout != want {
		t.Fatalf("stdout = %q, want %q", result.Stdout, want)
	}
}

// Hard-won: 6c391e1b: a target PATH without bash made user shell commands fail.
func TestUserShellRunsCommandTextThroughShWhenPathLacksBash(t *testing.T) {
	cwd := t.TempDir()
	bin := t.TempDir()
	environment := map[string]string{"PATH": bin}
	command := "ls -a"
	if runtime.GOOS == "windows" {
		// The shell is found below the Windows directory, never on PATH.
		environment = userShellTestEnvironment()
		for name := range environment {
			if strings.EqualFold(name, "PATH") {
				delete(environment, name)
			}
		}
		environment["PATH"] = bin
		command = "Get-ChildItem -Force -Name"
	} else {
		if err := os.Symlink("/bin/sh", filepath.Join(bin, "sh")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("/bin/ls", filepath.Join(bin, "ls")); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(cwd, "marker-file"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	eventsQueue := newRuntimeEventQueue(16)
	events := eventsQueue.rx
	shells := NewUserShellRegistry(cwd, environment, RuntimeEventSenderFrom(eventsQueue))
	defer shells.Close()
	if err := shells.Start("shell-ls", command); err != nil {
		t.Fatal(err)
	}
	result := userShellFinished(t, events, userShellStartAllowance(), "user shell did not finish")
	if result.Status != core.UserShellStatusExited {
		t.Fatalf("%+v", result)
	}
	if !strings.Contains(result.Stdout, "marker-file") {
		t.Fatalf("%+v", result)
	}
}

func TestCancellationStillOwnsPipesAfterTheShellLeaderExits(t *testing.T) {
	cwd := t.TempDir()
	eventsQueue := newRuntimeEventQueue(64)
	events := eventsQueue.rx
	environment := map[string]string{}
	// The leader records itself, fills more than the kept output, and
	// exits, leaving a child that holds its output pipes open.
	command := "echo $$ > leader; head -c 131072 /dev/zero; (trap '' TERM; sleep 60) & exit 0"
	if runtime.GOOS == "windows" {
		environment = userShellTestEnvironment()
		// cmd's `start /b` runs ping on the console handles it inherited,
		// which are the shell's output pipes.
		command = `[IO.File]::WriteAllText((Join-Path (Get-Location) 'leader'), [string]$PID); ` +
			`[Console]::Out.Write('x' * 131072); [Console]::Out.Flush(); ` +
			`cmd.exe /d /c "start /b ping.exe -n 600 127.0.0.1"; exit 0`
	}
	shells := NewUserShellRegistry(cwd, environment, RuntimeEventSenderFrom(eventsQueue))
	defer shells.Close()
	if err := shells.Start("inherited-pipes", command); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(userShellStartAllowance())
	for {
		if text, err := os.ReadFile(filepath.Join(cwd, "leader")); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(text))); err == nil && !testProcessExists(pid) {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("the shell leader did not exit")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if outcome := shells.Cancel("inherited-pipes"); outcome != UserShellCancelOutcomeRequested {
		t.Fatalf("cancel = %s", outcome)
	}
	result := userShellFinished(t, events, 5*time.Second, "user shell did not finish")
	if result.Status != core.UserShellStatusCancelled {
		t.Fatalf("status = %s", result.Status)
	}
	if !result.StdoutTruncated {
		t.Fatal("expected truncated stdout")
	}
}

func TestCoordinatorDropRetainsShellCleanupUntilProcessesStop(t *testing.T) {
	cwd := t.TempDir()
	eventsQueue := newRuntimeEventQueue(1)
	environment := map[string]string{}
	command := "sleep 60 & wait"
	if runtime.GOOS == "windows" {
		environment = userShellTestEnvironment()
		command = "Start-Sleep -Seconds 60"
	}
	shells := NewUserShellRegistry(cwd, environment, RuntimeEventSenderFrom(eventsQueue))
	completion := shells.completionTracker()
	if err := shells.Start("coordinator-drop", command); err != nil {
		t.Fatal(err)
	}
	// Rust drops the registry and the event receiver here.
	shells.Close()
	stopped := make(chan struct{})
	go func() {
		completion.Wait()
		close(stopped)
	}()
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("coordinator must retain cleanup after its registry is dropped")
	}
}
