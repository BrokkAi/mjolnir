// Port of mj-cli/src/daemon.rs: the Linux-only bounded run of systemd
// client commands.

package cli

import (
	"os/exec"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// runSystemdCommand runs one systemd client command with Rust's
// run_bounded semantics (core.RunWithDeadline).
func runSystemdCommand(command *exec.Cmd, timeout time.Duration, what string) (core.DeadlineOutput, error) {
	return core.RunWithDeadline(command, timeout, what)
}
