package core

import (
	"errors"
	"path/filepath"
	"runtime"

	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

const RiverTargetError = "River Pilot requires a local bare Linux target or a Podman or Docker container with a persistent profile"

// TemplateLaunchRefusal applies placement constraints in addition to OS checks.
func TemplateLaunchRefusal(kind HarnessKind, template TargetTemplate) (l10n.Message, bool) {
	_, local := template.(TargetTemplateLocalBare)
	return (LaunchSite{OS: template.HostOS(), OffHost: !local, RiverContainerSite: riverContainerSite(template.KindName())}).HarnessRefusal(kind)
}

// HarnessRefusal checks placements chosen from both saved and live targets.
func (site LaunchSite) HarnessRefusal(kind HarnessKind) (l10n.Message, bool) {
	if kind == HarnessKindRiver && !site.RiverContainerSite && (site.OffHost || runtime.GOOS != "linux") {
		return l10n.Msg(RiverTargetError), true
	}
	return TargetLaunchRefusal(kind, site.OS)
}

// ValidateRiverProfile keeps RP's database and rotating grant outside the
// disposable worker stage and the homes copied by controller migration.
func (h HarnessProfile) ValidateRiverProfile() error {
	if _, bound, err := h.RiverContainer(); bound {
		return err
	}
	if runtime.GOOS != "linux" {
		return errors.New(RiverTargetError)
	}
	home, err := ExpandLocal(h.Home)
	if err != nil {
		return err
	}
	return h.CheckRiverHomeIsolation(home, CurrentConfigLayout().Root(), CurrentDataLayout().Root())
}

// CheckRiverHomeIsolation excludes overlapping trees even for inactive
// profiles when the controller plans to copy an entire store.
func (h HarnessProfile) CheckRiverHomeIsolation(roots ...string) error {
	if _, bound, err := h.RiverContainer(); bound {
		return err
	}
	root, _ := h.Environment.Get("RIVER_PILOT_HOME", ThisMachineOS())
	if !filepath.IsAbs(root) || filepath.Clean(root) != root || root == "/" {
		return errors.New("set RIVER_PILOT_HOME in the profile environment to an absolute, dedicated directory")
	}
	// Resolve existing ancestors even when login has yet to create the home.
	resolved, err := ResolveStoreRoot(root)
	if err != nil {
		return err
	}
	if resolved != root {
		return errors.New("RIVER_PILOT_HOME must not contain symbolic links")
	}
	for _, dir := range roots {
		if dir == "" {
			continue
		}
		other, err := ResolveStoreRoot(dir)
		if err != nil {
			return err
		}
		if PathStartsWith(root, other) || PathStartsWith(other, root) {
			return errors.New("keep RIVER_PILOT_HOME separate from the Mjolnir profile, configuration and data directories")
		}
	}
	return nil
}
