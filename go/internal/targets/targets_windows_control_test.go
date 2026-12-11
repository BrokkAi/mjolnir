//go:build windows

package targets

import (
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
