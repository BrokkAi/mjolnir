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
// forwarding, credential custody and fingerprints, and commands that run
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

// TargetSelectedClaudeProvider is the Claude cloud provider (Amazon Bedrock,
// Vertex AI or Foundry) that a launch at site uses because the site's own
// environment selects it: the merged environment selects it and the profile's
// environment alone selects none or another one. False for another harness,
// when the launch uses a token or login, and when the profile itself selects
// the same provider. Selecting a provider says nothing about who supplies its
// credentials.
func (h HarnessProfile) TargetSelectedClaudeProvider(site LaunchSite) (ClaudeEnvironmentAuth, bool) {
	if h.Kind != HarnessKindClaude || len(site.Environment) == 0 {
		return ClaudeEnvironmentAuth{}, false
	}
	selected, selects := ClaudeEnvironmentAuthFromForTarget(h.EnvironmentAt(site), site.OS)
	if !selects || selected.Kind == ClaudeEnvironmentAuthToken {
		return ClaudeEnvironmentAuth{}, false
	}
	if own, owns := ClaudeEnvironmentAuthFromForTarget(h.Environment.Resolved(site.OS), site.OS); owns && own == selected {
		return ClaudeEnvironmentAuth{}, false
	}
	return selected, true
}

// TemplateSite is where a new session from template runs: its system and the
// environment its container gives sessions. It is the only owner of that
// pairing; a session that exists asks its own TargetRuntimeSettings instead.
func TemplateSite(template TargetTemplate) LaunchSite {
	return LaunchSite{OS: template.HostOS(), Environment: TargetTemplateEnvironment(template)}
}

// refusalAt is why a launch at site would refuse this profile itself: it is
// not ready there (EnsureReadyAt), or it signs in with a login file it does not
// have and no key the site reads stands in for it (MissingNativeLoginReason).
// Refusals that belong to the runtime, such as TargetLaunchRefusal, are not
// part of it.
func (h HarnessProfile) refusalAt(id string, site LaunchSite) (string, bool) {
	if err := h.ready(id, site); err != nil {
		return err.Error(), true
	}
	return h.MissingNativeLoginReason(id, site)
}

// ProfileRefusal is why a launch would refuse profile itself at site, or,
// when site is nil because the target is not chosen yet, at every one of
// SessionSites: the profile is refused only when no runtime for new sessions
// can use it, with the first site's reason. Each site is asked as a whole, so
// a profile ready at one site and signed in at another is refused. Candidate
// selection and a profile drawn before its target was chosen both ask this.
func (c Config) ProfileRefusal(id string, profile HarnessProfile, site *LaunchSite) (string, bool) {
	if site != nil {
		return profile.refusalAt(id, *site)
	}
	var first string
	for i, s := range c.SessionSites(profile.Kind) {
		reason, refused := profile.refusalAt(id, s.LaunchSite)
		if !refused {
			return "", false
		}
		if i == 0 {
			first = reason
		}
	}
	return first, true
}
