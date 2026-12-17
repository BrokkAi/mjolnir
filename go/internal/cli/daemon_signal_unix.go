//go:build unix

// Port of mj-cli/src/daemon.rs: the Unix daemon signal.

package cli

import (
	"errors"
	"syscall"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// signalHostDaemon sends SIGTERM to the daemon metadata records, which every
// supported daemon handles as graceful cancellation. A PID that no longer
// runs the daemon is left alone.
func signalHostDaemon(metadata *client.DaemonMetadata) error {
	daemon, err := hostPIDIsDaemon(metadata)
	if err != nil {
		return err
	}
	if !daemon {
		return nil
	}
	// The PID comes from owner-only daemon metadata.
	if err := syscall.Kill(int(metadata.Pid), syscall.SIGTERM); err != nil && !errors.Is(err, syscall.ESRCH) {
		return l10n.Errorf("stop superseded Mjolnir daemon: %w", err)
	}
	return nil
}
