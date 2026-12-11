//go:build windows

package targets

import (
	"bytes"
	"encoding/json"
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
}

func TestWindowsMissingWorkerRecordsRemainReadable(t *testing.T) {
	root := t.TempDir()
	locator := windowsLocator()
	startup := []byte(`{"cwd":"C:\\Users\\café"}`)
	exit := []byte(`{"reason":"échec"}`)
	if err := os.WriteFile(filepath.Join(root, core.WorkerStartupFile), startup, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, core.WorkerExitFile), exit, 0600); err != nil {
		t.Fatal(err)
	}
	run := func(command core.CommandSpec) []byte {
		line := command.Args[len(command.Args)-1]
		cmd := exec.Command("cmd.exe")
		cmd.SysProcAttr = &syscall.SysProcAttr{CmdLine: "cmd.exe /d /c " + line}
		output, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("command %q: %s %v", line, output, err)
		}
		return output
	}
	output := run(WindowsWorkerProbeCommand(locator.SSH, root))
	var document struct {
		Startup json.RawMessage `json:"startup"`
		Exit    json.RawMessage `json:"exit"`
		Pids    []uint32        `json:"pids"`
	}
	if err := json.Unmarshal(output, &document); err != nil {
		t.Fatalf("probe %q: %v", output, err)
	}
	if !bytes.Equal(document.Startup, startup) || !bytes.Equal(document.Exit, exit) || len(document.Pids) != 0 {
		t.Fatalf("probe: %q", output)
	}
	if err := os.WriteFile(filepath.Join(root, "hel.exe"), []byte("invalid executable"), 0600); err != nil {
		t.Fatal(err)
	}
	output = run(WindowsWorkerProbeCommand(locator.SSH, root))
	if err := json.Unmarshal(output, &document); err != nil || !bytes.Equal(document.Startup, startup) || !bytes.Equal(document.Exit, exit) || len(document.Pids) != 0 {
		t.Fatalf("invalid worker probe: %q %v", output, err)
	}
	if got := run(WindowsWorkerExitRecordCommand(locator.SSH, root)); !bytes.Equal(got, exit) {
		t.Fatalf("exit record %q", got)
	}
	if err := os.Remove(filepath.Join(root, core.WorkerExitFile)); err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(string(run(WindowsWorkerExitRecordCommand(locator.SSH, root)))); got != "null" {
		t.Fatalf("absent exit %q", got)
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
