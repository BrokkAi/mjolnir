package core

import "maps"

// LaunchSite is where a harness runs: the system whose name rules read its
// environment, and the environment the target gives it before the profile's
// own (nil when the target gives none). Every question about a profile that a
// target can change takes one, so a caller must say which environment it means.
type LaunchSite struct {
	OS          SshHostOs
	Environment map[string]string
}

// ProfileOnlySite is the profile's own environment on os. Use it for
// questions that must not see a target's environment: AWS credential
// forwarding, credential custody, sync and fingerprints, and commands that run
// on this machine.
func ProfileOnlySite(os SshHostOs) LaunchSite { return LaunchSite{OS: os} }

// Same reports whether other is the same system with the same environment.
func (s LaunchSite) Same(other LaunchSite) bool {
	return s.OS == other.OS && maps.Equal(s.Environment, other.Environment)
}

// EnvironmentAt is the environment a launch gives this profile's harness at
// site: the site's environment, then the profile's over it. It is the only
// owner of that order, and always a fresh map the caller may change.
func (h HarnessProfile) EnvironmentAt(site LaunchSite) map[string]string {
	return LayerEnvironmentForTarget(nil, site.OS, site.Environment, h.Environment.Resolved(site.OS))
}

// valueAt is the value the harness at site reads as key.
func (h HarnessProfile) valueAt(key string, site LaunchSite) (string, bool) {
	return LookupEnvironmentForTarget(h.EnvironmentAt(site), key, site.OS)
}

// TargetTemplateEnvironment is the environment a template's container gives
// its sessions, as the configuration resolved it, or nil for a template
// without one. A session's own target (TargetRuntimeSettings.LaunchEnvironment)
// is the authority once there is one.
func TargetTemplateEnvironment(template TargetTemplate) map[string]string {
	container := template.Container()
	if container == nil {
		return nil
	}
	return container.Environment.Resolved(template.HostOS())
}
