// The machine a session's worker runs on: which operating system it runs, and
// what this controller does on its own machine.

package core

import (
	"errors"
	"path/filepath"
	"runtime"
)

// LocalSessionsAvailable is whether this controller offers sessions on its
// own machine: the `localhost` target. A Windows controller does not yet:
// it stages, launches, probes, stops and removes a local Windows worker, but
// .agents/plans/windows-local-sessions.md turns this on only with the
// end-to-end proof that such a session also survives a daemon restart. A
// local bare target configured by hand runs there meanwhile.
const LocalSessionsAvailable = runtime.GOOS != "windows"

// LocalProfileProbes is whether the daemon may describe a profile by running
// a worker on this machine (`discover-config`). A Windows controller may not:
// there a session's own worker is the only source of what a profile offers.
const LocalProfileProbes = runtime.GOOS != "windows"

// StagedLoginMayLink is whether a local bare session's staged login may be a
// link to the profile's own login file rather than a copy. Windows copies: a
// symbolic link there needs Developer Mode or an elevated token.
const StagedLoginMayLink = runtime.GOOS != "windows"

// NativeWorkerRunsHere is whether this controller runs a worker of its own
// platform on its own machine, for a local session or a profile probe, and
// so whether `mj doctor` checks that worker.
const NativeWorkerRunsHere = LocalSessionsAvailable || LocalProfileProbes

// sessionHost is where a session's worker runs, as far as its host's
// operating system goes.
type sessionHost int

const (
	// sessionHostThisMachine is this controller's own machine: a local bare
	// session.
	sessionHostThisMachine sessionHost = iota
	// sessionHostSSHMachine is a machine reached over SSH whose configuration
	// names its operating system. Only a bare runtime may name Windows
	// (TargetConversionErrorWindowsHostNeedsBareRuntime).
	sessionHostSSHMachine
	// sessionHostPOSIX is every other target: a Linux container, wherever its
	// engine runs, or an EC2 host.
	sessionHostPOSIX
)

// sessionHostOS is the one answer to which operating system a session's host
// runs. sshOS is what an SSH machine's configuration names, read only for
// sessionHostSSHMachine. The HostOS of a locator (TargetsTargetLocator), of
// recorded runtime settings (TargetRuntimeSettings) and of a target template
// ask it, and every gate for a Windows session asks one of those.
func sessionHostOS(host sessionHost, sshOS SshHostOs) SshHostOs {
	switch host {
	case sessionHostThisMachine:
		if runtime.GOOS == "windows" {
			return SshHostOsWindows
		}
		return SshHostOsPosix
	case sessionHostSSHMachine:
		return sshOS
	case sessionHostPOSIX:
		return SshHostOsPosix
	}
	panic("unclassified session host")
}

// localBareProjectPathIsSafe is whether path can be a local bare session's
// project directory: a path on this machine, absolute as this machine spells
// it (a drive or UNC path on Windows), without `..`.
func localBareProjectPathIsSafe(path string) bool {
	return filepath.IsAbs(path) && !statePathHasParentDir(path)
}

// ValidateLocalBareProjectPath is ValidateBareProjectPath for a local bare
// session, whose project is on this machine.
func ValidateLocalBareProjectPath(path string) error {
	if !localBareProjectPathIsSafe(path) {
		return errors.New("bare project directory must be an absolute safe path")
	}
	return nil
}
