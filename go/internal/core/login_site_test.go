package core

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

func TestRefusalAtReadsKeyNamesByTheLaunchSitesRules(t *testing.T) {
	for _, k := range []string{"OPENAI_API_KEY", "CODEX_API_KEY", "CODEX_ACCESS_TOKEN", "MY_KEY"} {
		t.Setenv(k, "")
	}
	native := NewHarnessProfile(HarnessKindCodex, t.TempDir())
	custom := NewHarnessProfile(HarnessKindCodex, t.TempDir())
	configTestWrite(t, filepath.Join(custom.Home, "config.toml"), "model_provider = 'proxy'\n[model_providers.proxy]\nname = 'Proxy'\nbase_url = 'https://example.com/v1'\nwire_api = 'responses'\nenv_key = 'MY_KEY'\n")
	win, pos := ProfileOnlySite(SshHostOsWindows), ProfileOnlySite(SshHostOsPosix)
	for _, tc := range []struct {
		profile     HarnessProfile
		environment map[string]string
		site        LaunchSite
		refused     bool
	}{
		// A Codex profile without auth.json needs a key its site reads.
		{native, map[string]string{"OpenAI_Api_Key": "key"}, win, false},
		{native, map[string]string{"OpenAI_Api_Key": "key"}, pos, true},
		{native, map[string]string{"OPENAI_API_KEY": "key"}, win, false},
		{native, map[string]string{"OPENAI_API_KEY": "key"}, pos, false},
		{native, map[string]string{"OTHER": "key"}, LaunchSite{OS: pos.OS, Environment: map[string]string{"OPENAI_API_KEY": "key"}}, false},
		// A custom provider's env_key is required the same way.
		{custom, map[string]string{"my_key": "key"}, win, false},
		{custom, map[string]string{"my_key": "key"}, pos, true},
	} {
		tc.profile.Environment = EnvironmentFromMap(tc.environment)
		if reason, refused := tc.profile.RefusalAt("agent", tc.site); refused != tc.refused {
			t.Errorf("%s with %v at %+v: refused=%v %v", tc.profile.Home, tc.environment, tc.site, refused, reason)
		}
	}
}

func checkPrivateProviderKeys(t *testing.T, reason Refusal, keys ...string) {
	t.Helper()
	cause := strings.Join(ErrorChain(reason.Unwrap()), ": ")
	for _, key := range keys {
		if !strings.Contains(cause, key) {
			t.Errorf("private cause lacks %q: %s", key, cause)
		}
	}
	for _, language := range []l10n.Language{"en", "fr", "es", "pt-BR"} {
		words := reason.Words().In(l10n.For(language))
		if !strings.Contains(words, "env_key") {
			t.Errorf("%s advice lacks env_key: %s", language, words)
		}
		for _, key := range keys {
			if strings.Contains(words, key) {
				t.Errorf("%s advice names %q: %s", language, key, words)
			}
		}
	}
}

func TestReadyAsksAPosixSiteToRenameAKeySpelledOnlyForWindows(t *testing.T) {
	t.Setenv("MY_KEY", "")
	p := NewHarnessProfile(HarnessKindCodex, t.TempDir())
	configTestWrite(t, filepath.Join(p.Home, "config.toml"), "model_provider = 'proxy'\n[model_providers.proxy]\nname = 'Proxy'\nbase_url = 'https://example.com/v1'\nwire_api = 'responses'\nenv_key = 'MY_KEY'\n")
	reason, refused := p.ready("agent", ProfileOnlySite(SshHostOsPosix))
	if !refused {
		t.Fatal("missing provider key accepted")
	}
	checkPrivateProviderKeys(t, reason, "MY_KEY")
	configTestContains(t, reason.Message(), "[profiles.agent.environment]")
	p.Environment = EnvironmentFromMap(map[string]string{"my_key": "key"})
	reason, refused = p.ready("agent", ProfileOnlySite(SshHostOsPosix))
	if !refused {
		t.Fatal("wrong provider key capitalization accepted")
	}
	checkPrivateProviderKeys(t, reason, "my_key", "MY_KEY")
	configTestContains(t, reason.Message(), "capitalization")
	if reason, refused := p.ready("agent", ProfileOnlySite(SshHostOsWindows)); refused {
		t.Fatal(reason)
	}
}

// The worker removes GH_TOKEN and GITHUB_TOKEN from every harness's
// environment, and the GitHub Enterprise variables from a session that
// withholds GitHub credentials, so a custom provider that names one as its
// env_key would start without its key. Readiness refuses it wherever the value
// comes from, under the site's spelling rules. A session with GitHub
// credentials keeps the Enterprise variables (#3378).
func TestReadyRefusesAProviderKeyTheHarnessNeverReceives(t *testing.T) {
	for _, name := range GithubAuthenticationEnvironment {
		t.Setenv(name, "")
	}
	win, pos := ProfileOnlySite(SshHostOsWindows), ProfileOnlySite(SshHostOsPosix)
	posFree, winFree := LaunchSite{OS: pos.OS, NoGithubCredentials: true}, LaunchSite{OS: win.OS, NoGithubCredentials: true}
	if posFree.Same(pos) || !posFree.Same(LaunchSite{OS: pos.OS, NoGithubCredentials: true}) {
		t.Error("LaunchSite.Same must tell two sites apart by their GitHub credential policy")
	}
	targetEnvironment := func(site LaunchSite, key string) LaunchSite {
		site.Environment = map[string]string{key: "ghp_secret"}
		return site
	}
	for _, tc := range []struct {
		envKey      string
		environment map[string]string
		site        LaunchSite
		refused     bool
	}{
		{"GITHUB_TOKEN", map[string]string{"GITHUB_TOKEN": "ghp_secret"}, pos, true},
		{"GH_TOKEN", map[string]string{"GH_TOKEN": "ghp_secret"}, pos, true},
		{"GITHUB_TOKEN", map[string]string{"GITHUB_TOKEN": "ghp_secret"}, win, true},
		// Only the target's environment supplies it (#2649).
		{"GITHUB_TOKEN", nil, LaunchSite{OS: pos.OS, Environment: map[string]string{"GITHUB_TOKEN": "ghp_secret"}}, true},
		{"GH_TOKEN", nil, LaunchSite{OS: win.OS, Environment: map[string]string{"gh_token": "ghp_secret"}}, true},
		// Windows names variables without regard to case, POSIX does not.
		{"Github_Token", map[string]string{"Github_Token": "ghp_secret"}, win, true},
		{"github_token", map[string]string{"github_token": "key"}, pos, false},
		// The Enterprise variables go only from a session without GitHub credentials.
		{"GH_ENTERPRISE_TOKEN", map[string]string{"GH_ENTERPRISE_TOKEN": "ghp_secret"}, posFree, true},
		{"GITHUB_ENTERPRISE_TOKEN", map[string]string{"GITHUB_ENTERPRISE_TOKEN": "ghp_secret"}, posFree, true},
		{"GH_ENTERPRISE_TOKEN", nil, targetEnvironment(posFree, "GH_ENTERPRISE_TOKEN"), true},
		{"GITHUB_ENTERPRISE_TOKEN", nil, targetEnvironment(winFree, "github_enterprise_token"), true},
		{"Github_Enterprise_Token", map[string]string{"Github_Enterprise_Token": "ghp_secret"}, winFree, true},
		{"github_enterprise_token", map[string]string{"github_enterprise_token": "key"}, posFree, false},
		{"GH_ENTERPRISE_TOKEN", map[string]string{"GH_ENTERPRISE_TOKEN": "ghp_secret"}, pos, false},
		{"GITHUB_ENTERPRISE_TOKEN", nil, targetEnvironment(win, "GITHUB_ENTERPRISE_TOKEN"), false},
		// The ordinary tokens go from every session.
		{"GH_TOKEN", map[string]string{"GH_TOKEN": "ghp_secret"}, posFree, true},
	} {
		profile := NewHarnessProfile(HarnessKindCodex, t.TempDir())
		configTestWrite(t, filepath.Join(profile.Home, "config.toml"), "model_provider = 'proxy'\n[model_providers.proxy]\nname = 'Proxy'\nbase_url = 'https://example.com/v1'\nwire_api = 'responses'\nenv_key = '"+tc.envKey+"'\n")
		profile.Environment = EnvironmentFromMap(tc.environment)
		reason, refused := profile.RefusalAt("agent", tc.site)
		if refused != tc.refused {
			t.Errorf("env_key %s with %v at %+v: refused=%v %v", tc.envKey, tc.environment, tc.site, refused, reason)
			continue
		}
		if !refused {
			if _, found := profile.CodexProviderAPIKey(tc.site); !found {
				t.Errorf("env_key %s at %+v: the harness receives the key but readiness does not offer it", tc.envKey, tc.site)
			}
			continue
		}
		if enterprise := strings.Contains(strings.ToUpper(tc.envKey), "ENTERPRISE"); enterprise != strings.Contains(reason.Message(), "withholds GitHub credentials") {
			t.Errorf("env_key %s: the refusal must say the session withholds GitHub credentials exactly for an Enterprise variable: %s", tc.envKey, reason.Message())
		}
		checkPrivateProviderKeys(t, reason, tc.envKey)
		configTestContains(t, reason.Message(), "[profiles.agent.environment]")
		if strings.Contains(reason.Message(), "ghp_secret") || strings.Contains(reason.Message(), profile.Home) {
			t.Errorf("env_key %s: the refusal exposes the value or home: %s", tc.envKey, reason.Message())
		}
		// Copying the withheld variable into another name would hand the
		// harness the GitHub credential after all.
		if strings.Contains(reason.Message(), "from_env") {
			t.Errorf("env_key %s: the refusal suggests passing the withheld variable on under another name: %s", tc.envKey, reason.Message())
		}
		if _, found := profile.CodexProviderAPIKey(tc.site); found {
			t.Errorf("env_key %s at %+v: a key the harness never receives is still offered to its readers", tc.envKey, tc.site)
		}
	}
	// Sessions the configuration withholds GitHub credentials from are judged
	// at sites that withhold them (Config.SessionSites).
	proxy := NewHarnessProfile(HarnessKindCodex, t.TempDir())
	configTestWrite(t, filepath.Join(proxy.Home, "config.toml"), "model_provider = 'proxy'\n[model_providers.proxy]\nname = 'Proxy'\nbase_url = 'https://example.com/v1'\nwire_api = 'responses'\nenv_key = 'GH_ENTERPRISE_TOKEN'\n")
	proxy.Environment = EnvironmentFromMap(map[string]string{"GH_ENTERPRISE_TOKEN": "ghes_secret"})
	config := DefaultConfig()
	config.Targets = map[string]TargetTemplate{"box": TargetTemplateSshBare{SSH: SshConnection{Host: "posix", Os: SshHostOsPosix}}}
	if err := config.EnsureProfileReady("proxy", proxy); err != nil {
		t.Errorf("sessions with GitHub credentials refused an Enterprise key: %v", err)
	}
	config.Github.SessionCredentials = false
	if err := config.EnsureProfileReady("proxy", proxy); err == nil || !strings.Contains(err.Error(), "withholds GitHub credentials") {
		t.Errorf("sessions without GitHub credentials accepted an Enterprise key the worker removes: %v", err)
	}
}
