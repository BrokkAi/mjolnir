// The machine a session's worker runs on: which operating system it runs, and
// what this controller does on its own machine.

package core

import (
	"errors"
	"path/filepath"
	"runtime"
)

// LocalProfileProbes is whether the daemon may describe a profile by running
// a worker on this machine (`discover-config`). A Windows controller may not:
// there a session's own worker is the only source of what a profile offers.
const LocalProfileProbes = runtime.GOOS != "windows"

// StagedLoginMayLink is whether a local bare session's staged login may be a
// link to the profile's own login file rather than a copy. Windows copies: a
// symbolic link there needs Developer Mode or an elevated token.
const StagedLoginMayLink = runtime.GOOS != "windows"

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

// localHostPathIsSafe is whether path can name a project or managed checkout
// on this machine: a path absolute as this machine spells it (a drive or UNC
// path on Windows), without `..`.
func localHostPathIsSafe(path string) bool {
	return filepath.IsAbs(path) && !statePathHasParentDir(path)
}

// ValidateLocalBareProjectPath is ValidateBareProjectPath for a local bare
// session, whose project is on this machine.
func ValidateLocalBareProjectPath(path string) error {
	if !localHostPathIsSafe(path) {
		return errors.New("bare project directory must be an absolute safe path")
	}
	return nil
}

// managedCloneAllowedOnHost is the one answer to whether a managed clone may
// run on hostOS. A Windows host reached over SSH is refused; a Windows host
// that is this controller (a local bare target) is allowed.
func managedCloneAllowedOnHost(hostOS SshHostOs, local bool) bool {
	return !hostOS.IsWindows() || local
}

// ManagedCloneSupported reports whether a configured target template may have
// a managed clone. Only a Windows host reached over SSH is refused; a local
// bare Windows target runs on this controller.
func ManagedCloneSupported(template TargetTemplate) bool {
	_, local := template.(TargetTemplateLocalBare)
	return managedCloneAllowedOnHost(template.HostOS(), local)
}

// TargetsTargetTemplateManagedCloneSupported is ManagedCloneSupported for the
// execution-plan target template family.
func TargetsTargetTemplateManagedCloneSupported(template *TargetsTargetTemplate) bool {
	if template == nil {
		return false
	}
	local := template.Kind == TargetsTargetTemplateLocalBare
	hostOS := SshHostOsPosix
	if template.SSH != nil {
		hostOS = template.SSH.Os
	}
	return managedCloneAllowedOnHost(hostOS, local)
}
