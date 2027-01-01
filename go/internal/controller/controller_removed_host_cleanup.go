package controller

import (
	"log/slog"
	"sync/atomic"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// Move recovery, Destroy and the two background sweeps all retire records.
// The daemon owns the notice feed for the lifetime of its process, independent
// of any one session or the executor that happened to start a retry loop.
var removedHostNotice atomic.Pointer[func(l10n.Message)]

func InstallRemovedHostNotice(report func(l10n.Message)) func() {
	previous := removedHostNotice.Swap(&report)
	return func() { removedHostNotice.Store(previous) }
}

func warnRemovedHost(words l10n.Message) {
	slog.Warn("left resources on a removed SSH machine", "warning", words.English())
	if report := removedHostNotice.Load(); report != nil {
		(*report)(words)
	}
}

// A managed EC2 machine is also configured as SSH. Its own key still
// identifies it after config removal. Only confirmed termination lets us
// forget its records without contacting it.
func removedSSHMachine(ssh *core.SshTarget, machineID *core.MachineID, config *core.Config) bool {
	return sshTargetEc2Operation(ssh) == "" && core.SSHMachineNoLongerConfigured(ssh, machineID, config)
}
