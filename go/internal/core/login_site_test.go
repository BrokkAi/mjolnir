package core

import (
	"path/filepath"
	"strings"
	"testing"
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

func TestReadyAsksAPosixSiteToRenameAKeySpelledOnlyForWindows(t *testing.T) {
	t.Setenv("MY_KEY", "")
	p := NewHarnessProfile(HarnessKindCodex, t.TempDir())
	configTestWrite(t, filepath.Join(p.Home, "config.toml"), "model_provider = 'proxy'\n[model_providers.proxy]\nname = 'Proxy'\nbase_url = 'https://example.com/v1'\nwire_api = 'responses'\nenv_key = 'MY_KEY'\n")
	p.Environment = EnvironmentFromMap(map[string]string{"my_key": "key"})
	if reason, refused := p.ready("agent", ProfileOnlySite(SshHostOsPosix)); !refused || !strings.Contains(reason.Message(), "rename my_key to MY_KEY") {
		t.Errorf("rename refusal: %v", reason)
	}
	if reason, refused := p.ready("agent", ProfileOnlySite(SshHostOsWindows)); refused {
		t.Fatal(reason)
	}
}

// The worker removes GH_TOKEN and GITHUB_TOKEN from every harness's
// environment, so a custom provider that names one as its env_key would
// start without its key. Readiness refuses it wherever the value comes from,
// under the site's spelling rules.
func TestReadyRefusesAProviderKeyTheHarnessNeverReceives(t *testing.T) {
	for _, name := range []string{"GH_TOKEN", "GITHUB_TOKEN", "gh_token", "Github_Token"} {
		t.Setenv(strings.ToUpper(name), "")
	}
	win, pos := ProfileOnlySite(SshHostOsWindows), ProfileOnlySite(SshHostOsPosix)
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
			continue
		}
		if !strings.Contains(reason.Message(), tc.envKey) || strings.Contains(reason.Message(), "ghp_secret") || strings.Contains(reason.Message(), profile.Home) {
			t.Errorf("env_key %s: the refusal names the variable and neither the value nor the home: %s", tc.envKey, reason.Message())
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
}
