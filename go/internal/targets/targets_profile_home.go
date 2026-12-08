// Port of mj-targets/src/targets/profile_home.rs.
//
// Where a session's harness profile lives on its target.

package targets

import (
	"path/filepath"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TargetProfileHome(locator *core.TargetsTargetLocator, sessionID string, profile *core.HarnessProfile) string {
	return TargetProfileHomeForKind(locator, sessionID, profile.Kind)
}

func TargetProfileHomeForKind(locator *core.TargetsTargetLocator, sessionID string, kind core.HarnessKind) string {
	root := removableProfileRootForKind(locator, sessionID, kind)
	if kind.NestedHome() {
		os := locator.HostOS()
		return core.TextForSSH(os, core.JoinForSSH(os, root, kind.ProductLeaf()))
	}
	return root
}

// RemovableProfileRoot is the per-session profile directory a session's
// harness home lives in, which the session owns and an in-place harness
// replacement or teardown may delete.
//
// This is the root that TargetProfileHome derives its answer from, not that
// answer itself: a harness with an XDG-nested home keeps its home in a
// subdirectory of a per-session root under the data directory, and the whole
// root is what belongs to the session.
func RemovableProfileRoot(locator *core.TargetsTargetLocator, sessionID string, profile *core.HarnessProfile) string {
	return removableProfileRootForKind(locator, sessionID, profile.Kind)
}

func removableProfileRootForKind(locator *core.TargetsTargetLocator, sessionID string, kind core.HarnessKind) string {
	if locator.Kind == core.TargetsTargetLocatorLocalBare && !kind.NestedHome() {
		return core.Text(core.Join(locator.WorkerRoot, "profile"))
	}
	if locator.Kind == core.TargetsTargetLocatorSshHostBare && !kind.NestedHome() {
		return core.Text(filepath.Join(core.DataLayoutAt(locator.DataRoot).WorkerRoot(sessionID), "profile"))
	}
	return sessionProfileRoot(locator, sessionID)
}

// sessionProfileRoot is the profile root to remove when the original harness
// profile is unknown. Local bare sessions with a non-nested home keep it
// inside the worker root.
func sessionProfileRoot(locator *core.TargetsTargetLocator, sessionID string) string {
	switch locator.Kind {
	case core.TargetsTargetLocatorSshHostBare:
		return core.Text(filepath.Join(core.DataLayoutAt(locator.DataRoot).ProfilesDir(), sessionID))
	case core.TargetsTargetLocatorLocalBare:
		return LocalNestedProfileRoot(sessionID)
	case core.TargetsTargetLocatorSshBare:
		if locator.SSH.Os.IsWindows() {
			return `.local\share\hel\profiles\` + sessionID
		}
		return ".local/share/hel/profiles/" + sessionID
	case core.TargetsTargetLocatorAwsEc2:
		return ".local/share/hel/profiles/" + sessionID
	default:
		return "/var/lib/hel/profiles/" + sessionID
	}
}
