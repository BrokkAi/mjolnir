//go:build windows

package workerbin

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
)

// This protocol must stay usable by launchers pinned by older generations:
// the old image forwards its name, path and native argv to the current root.
func windowsSessionLauncherEntry(args []string) (int, bool) {
	name, isLauncher := worker.LauncherName(args[0])
	if !isLauncher && strings.EqualFold(filepath.Base(args[0]), "hel.exe") && len(args) >= 3 && args[1] == "worker" && args[2] == "windows-session-launcher" {
		if len(args) < 5 {
			return reportMainError(errors.New("session launcher requires a name and executable path")), true
		}
		name, ok := worker.LauncherName(args[4])
		if !ok || name != args[3] {
			return reportMainError(errors.New("invalid session launcher name")), true
		}
		return worker.RunLauncherAt(name, args[4], args[5:]), true
	}
	if !isLauncher || worker.BuildToolLauncher(name) {
		return 0, false
	}
	self, err := os.Executable()
	if err != nil {
		return reportMainError(err), true
	}
	bin := filepath.Dir(self)
	setup := filepath.Dir(bin)
	if !strings.EqualFold(filepath.Base(bin), "bin") || !strings.HasPrefix(strings.ToLower(filepath.Base(setup)), "harness-git-") {
		return reportMainError(fmt.Errorf("invalid session launcher location %s", self)), true
	}
	root := filepath.Dir(setup)
	current := filepath.Join(root, "hel.exe")
	argv := append([]string{"worker", "windows-session-launcher", name, self}, args[1:]...)
	status, err := core.RunInteractive(exec.Command(current, argv...))
	if err != nil {
		return reportMainError(fmt.Errorf("run current session launcher: %w", err)), true
	}
	return status.ExitCode(), true
}
