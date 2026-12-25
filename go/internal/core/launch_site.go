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

// SignInScheme is how this profile authenticates at sites
// (Config.SessionSites), as far as signing in goes. A sign-in runs on this
// machine and every session receives it, so it helps when at least one site
// uses the harness's own login (AuthScheme.SyncsLogin): the scheme is then
// that login, and loginSites names the sites that use it. Otherwise
// loginSites is empty and the scheme is the first site's. Settings' login
// status and its Sign in, `mj login` and doctor's advice all ask this, so
// they agree (#2647). No sites means this machine, as Config.SessionSites
// answers when no runtime would take a session.
func (h HarnessProfile) SignInScheme(sites []SessionSite) (scheme AuthScheme, loginSites []LaunchSite) {
	if len(sites) == 0 {
		sites = []SessionSite{{LaunchSite: ProfileOnlySite(ThisMachineOS())}}
	}
	var first AuthScheme
	resolver := NewCodexProviderResolver()
	for _, site := range sites {
		at := h.AuthSchemeAt(resolver, site.LaunchSite)
		if first == nil {
			first = at
		}
		if at.SyncsLogin() {
			if scheme == nil {
				scheme = at
			}
			loginSites = append(loginSites, site.LaunchSite)
		}
	}
	if scheme == nil {
		scheme = first
	}
	return scheme, loginSites
}
