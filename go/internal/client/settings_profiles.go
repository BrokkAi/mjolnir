// Profile actions and managed onboarding shared by the terminal Settings and
// the web viewer's Settings.

package client

import (
	"fmt"
	"strings"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// DetectProfilesAction is the settings action on Agent Profiles that asks the
// daemon to discover installed agents and adds them to the draft.
const DetectProfilesAction = "profiles.detect"

// ManagedSetupAction is the settings action on Agent Profiles that opens the
// managed-agent chooser.
const ManagedSetupAction = "profiles.managed"

// ProfileLoginAction is the settings action on a saved profile that opens its
// interactive sign-in terminal.
const ProfileLoginAction = "profiles.login"

// ManagedSetupHarnesses are the harnesses managed onboarding can install and
// configure, in the order the chooser lists them.
var ManagedSetupHarnesses = [...]core.HarnessKind{
	core.HarnessKindCodex,
	core.HarnessKindClaude,
	core.HarnessKindKimi,
	core.HarnessKindGrok,
	core.HarnessKindMuse,
	core.HarnessKindMuseNative,
	core.HarnessKindOpenCode,
	core.HarnessKindAntigravity,
	core.HarnessKindDsh,
	core.HarnessKindMcode,
	core.HarnessKindCopilot,
	core.HarnessKindVibe,
}

// IsManagedSetupHarness reports whether kind can be set up by managed setup.
func IsManagedSetupHarness(kind core.HarnessKind) bool {
	for _, candidate := range ManagedSetupHarnesses {
		if candidate == kind {
			return true
		}
	}
	return false
}

// ManagedHarness is one offered choice of the managed setup chooser.
type ManagedHarness struct {
	Kind        string `json:"kind"`
	Name        string `json:"name"`
	Description string `json:"description"`
	// KeyVariable is set when the agent authenticates with an API key that is
	// not already exported to Mjolnir's environment.
	KeyVariable string `json:"key_variable,omitempty"`
	// Login is whether an interactive sign-in follows saving.
	Login bool `json:"login"`
}

// ManagedSetupOptions is the managed setup chooser in loc's language.
func ManagedSetupOptions(loc l10n.Localizer) []ManagedHarness {
	options := make([]ManagedHarness, 0, len(ManagedSetupHarnesses))
	for _, kind := range ManagedSetupHarnesses {
		keyVariable := ""
		login := true
		if envKey, keyOnly := kind.APIKeyVariable(); keyOnly {
			login = false
			if !core.ProcessEnvironmentSets(envKey) {
				keyVariable = envKey
			}
		}
		options = append(options, ManagedHarness{
			Kind:        string(kind),
			Name:        kind.DisplayName(),
			Description: ManagedHarnessDescriptionIn(loc, kind),
			KeyVariable: keyVariable,
			Login:       login,
		})
	}
	return options
}

// ManagedHarnessDescriptionIn is what managed setup says about kind.
func ManagedHarnessDescriptionIn(loc l10n.Localizer, kind core.HarnessKind) string {
	switch kind {
	case core.HarnessKindCodex:
		return loc.T("ChatGPT subscription or an OpenAI-compatible provider")
	case core.HarnessKindClaude:
		return loc.T("Claude Pro, Max, Team, or an Anthropic API key")
	case core.HarnessKindKimi:
		return loc.T("Kimi Code subscription")
	case core.HarnessKindGrok:
		return loc.T("Grok Build subscription")
	case core.HarnessKindMuse:
		return loc.T("Meta account through the muse-acp bridge; container use is supported")
	case core.HarnessKindMuseNative:
		return loc.T("Meta account through Muse Code's own `muse acp` server; container use is supported")
	case core.HarnessKindOpenCode:
		return loc.T("OpenCode provider login or an API key")
	case core.HarnessKindDsh:
		return loc.T("DeepSeek API key")
	case core.HarnessKindAntigravity:
		return loc.T("Google OAuth login")
	case core.HarnessKindMcode:
		return loc.T("MiniMax API key")
	case core.HarnessKindRiver:
		return loc.T("River Pilot on Linux or in a Podman or Docker container (requires river-acp)")
	case core.HarnessKindVibe:
		return loc.T("Mistral API key")
	case core.HarnessKindCopilot:
		return loc.T("GitHub Copilot subscription")
	}
	panic(fmt.Sprintf("unknown harness kind %q", string(kind)))
}

// ManagedKeyRequiredError says a key-only managed agent needs its API key
// before the profile can be saved.
type ManagedKeyRequiredError struct{ Variable string }

func (e *ManagedKeyRequiredError) Error() string {
	return fmt.Sprintf("enter %s to save it", e.Variable)
}

// ManagedProfileResult is what AddManagedProfile created.
type ManagedProfileResult struct {
	ProfileID string
	// Secrets are values to write to secrets.toml beside the configuration
	// before it is saved.
	Secrets map[string]string
	// SignIn is whether the saved profile needs an interactive sign-in.
	SignIn bool
}

// AddManagedProfile adds a collision-free managed profile for kind to draft.
// key is the API key for a key-only agent without one exported to Mjolnir's
// environment. Nothing is saved to disk.
func AddManagedProfile(draft *any, kind core.HarnessKind, key *string) (ManagedProfileResult, error) {
	if !IsManagedSetupHarness(kind) {
		return ManagedProfileResult{}, settingsError("that agent is not available for managed setup")
	}
	root, ok := (*draft).(jsonvalue.Object)
	if !ok {
		return ManagedProfileResult{}, settingsError("a settings draft must be an object")
	}
	profiles, ok := settingsObject(settingsGet(root, "profiles"))
	if !ok {
		if settingsGet(root, "profiles") != nil {
			return ManagedProfileResult{}, settingsError("a settings draft must be an object")
		}
		profiles = jsonvalue.Object{}
	}
	profileID := availableProfileID(profiles, kind.ID())
	envKey, keyOnly := kind.APIKeyVariable()
	var secrets map[string]string
	if keyOnly {
		trimmed := ""
		if key != nil {
			trimmed = strings.TrimSpace(*key)
		}
		switch {
		case trimmed != "":
			secrets = map[string]string{envKey: trimmed}
		case !core.ProcessEnvironmentSets(envKey):
			return ManagedProfileResult{}, &ManagedKeyRequiredError{Variable: envKey}
		}
	}
	profile := Defaults([]string{"profiles", profileID}, jsonvalue.Object{{Key: "kind", Value: string(kind)}})
	settingsSet(&profile, kind.ManagedProfileHome(profileID), "home")
	if secrets != nil {
		environment, ok := settingsObject(settingsGet(profile, "environment"))
		if !ok {
			environment = jsonvalue.Object{}
		}
		environment.Set(envKey, jsonvalue.Object{{Key: "from_secret", Value: envKey}})
		settingsSet(&profile, environment, "environment")
	}
	profiles.Set(profileID, profile)
	root.Set("profiles", profiles)
	*draft = root
	return ManagedProfileResult{ProfileID: profileID, Secrets: secrets, SignIn: !keyOnly}, nil
}

// availableProfileID picks a profile id based on base that the draft does not
// already use.
func availableProfileID(profiles jsonvalue.Object, base string) string {
	if _, found := profiles.Get(base); !found {
		return base
	}
	for suffix := 2; ; suffix++ {
		candidate := fmt.Sprintf("%s-%d", base, suffix)
		if _, found := profiles.Get(candidate); !found {
			return candidate
		}
	}
}

// ObviousNoInteractiveLogin reports whether profile's authentication
// obviously needs no interactive login at any of sites (Config.SessionSites),
// from configuration already in memory.
func ObviousNoInteractiveLogin(profile *core.HarnessProfile, sites []core.SessionSite) bool {
	if _, ok := profile.Kind.APIKeyVariable(); ok {
		return true
	}
	if profile.Kind != core.HarnessKindClaude {
		// Codex's scheme is read from its configuration file.
		return false
	}
	// Claude's scheme comes from the environments alone.
	scheme, _ := profile.SignInScheme(sites)
	return !scheme.SyncsLogin()
}
