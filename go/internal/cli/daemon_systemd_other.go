//go:build !linux

// Port of mj-cli/src/daemon.rs: Rust compiles the systemd launch code for
// Linux only, so no other platform runs a systemd client command.

package cli

import (
	"errors"
	"os/exec"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// runSystemdCommand refuses: systemd user services exist only on Linux,
// and the launch paths that call it run there alone.
func runSystemdCommand(*exec.Cmd, time.Duration, string) (core.DeadlineOutput, error) {
	return core.DeadlineOutput{}, errors.New("systemd commands run only on Linux") //l10n:ignore invariant: the launch paths that call it run on Linux alone
}
