//go:build windows

package targets

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestWindowsMissingWorkerControlIsAlreadyStopped(t *testing.T) {
	root := filepath.Join(t.TempDir(), "never-installed")
	locator := windowsLocator()
	for _, item := range []struct {
		name   string
		script ControlScript
		want   string
	}{
		{"stop", StopWorkerDaemonScript(root), ""}, {"kill", KillWorkerDaemonScript(root), ""},
		{"holder", WorkerDaemonHolderScript(root), ""}, {"liveness", WorkerDaemonLivenessScript(root), "dead"},
	} {
		command := item.script.IntoLocatorCommand(core.SshTrafficClassControl, locator, "control").UnstagedCommand()
		line := command.Args[len(command.Args)-1]
		cmd := exec.Command("cmd.exe")
		cmd.SysProcAttr = &syscall.SysProcAttr{CmdLine: "cmd.exe /d /c " + line}
		output, err := cmd.CombinedOutput()
		if err != nil || strings.TrimSpace(string(output)) != item.want {
			t.Errorf("%s: %q %v", item.name, output, err)
		}
	}
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "hel.exe"), []byte("invalid"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, script := range []ControlScript{WorkerDaemonHolderScript(root), WorkerDaemonLivenessScript(root)} {
		command := script.IntoLocatorCommand(core.SshTrafficClassControl, locator, "control").UnstagedCommand()
		line := command.Args[len(command.Args)-1]
		cmd := exec.Command("cmd.exe")
		cmd.SysProcAttr = &syscall.SysProcAttr{CmdLine: "cmd.exe /d /c " + line}
		if output, err := cmd.CombinedOutput(); err == nil {
			t.Fatalf("invalid worker was accepted: %s", output)
		}
	}
}

func TestWindowsSystemTarIgnoresPathShadow(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "tar.exe"), []byte("not a program"), 0600); err != nil {
		t.Fatal(err)
	}
	locator := windowsLocator()
	command := core.SSHWindowsSystemTarCommandInHome(core.SshTrafficClassControl, locator.SSH, []string{"--version"})
	line := command.Args[len(command.Args)-1]
	cmd := exec.Command("cmd.exe")
	cmd.SysProcAttr = &syscall.SysProcAttr{CmdLine: "cmd.exe /d /c " + line}
	cmd.Env = append(os.Environ(), "PATH="+dir)
	output, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(strings.ToLower(string(output)), "tar") {
		t.Fatalf("system tar: %s %v", output, err)
	}
}
