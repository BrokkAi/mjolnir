package core

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestProfileRefusalReadsKeyNamesByTheLaunchSitesRules(t *testing.T) {
	for _, k := range []string{"OPENAI_API_KEY", "CODEX_API_KEY", "CODEX_ACCESS_TOKEN", "MY_KEY"} {
		t.Setenv(k, "")
	}
	native := NewHarnessProfile(HarnessKindCodex, t.TempDir())
	custom := NewHarnessProfile(HarnessKindCodex, t.TempDir())
	configTestWrite(t, filepath.Join(custom.Home, "config.toml"), "model_provider = 'proxy'\n[model_providers.proxy]\nname = 'Proxy'\nbase_url = 'https://example.com/v1'\nwire_api = 'responses'\nenv_key = 'MY_KEY'\n")
	win, pos := ProfileOnlySite(SshHostOsWindows), ProfileOnlySite(SshHostOsPosix)
	c := DefaultConfig()
	c.Targets = map[string]TargetTemplate{
		"win": TargetTemplateSshBare{SSH: SshConnection{Host: "win", Os: win.OS}},
		"pos": TargetTemplateSshBare{SSH: SshConnection{Host: "pos", Os: pos.OS}},
	}
	for _, tc := range []struct {
		profile     HarnessProfile
		environment map[string]string
		site        *LaunchSite
		refused     bool
	}{
		// A Codex profile without auth.json needs a key its site reads.
		{native, map[string]string{"OpenAI_Api_Key": "key"}, &win, false},
		{native, map[string]string{"OpenAI_Api_Key": "key"}, &pos, true},
		{native, map[string]string{"OPENAI_API_KEY": "key"}, &win, false},
		{native, map[string]string{"OPENAI_API_KEY": "key"}, &pos, false},
		{native, map[string]string{"OTHER": "key"}, &LaunchSite{OS: pos.OS, Environment: map[string]string{"OPENAI_API_KEY": "key"}}, false},
		{native, map[string]string{"OpenAI_Api_Key": "key"}, nil, false},
		{native, map[string]string{"OTHER": "key"}, nil, true},
		// A custom provider's env_key is required the same way.
		{custom, map[string]string{"my_key": "key"}, &win, false},
		{custom, map[string]string{"my_key": "key"}, &pos, true},
		{custom, map[string]string{"my_key": "key"}, nil, false},
		{custom, map[string]string{"OTHER": "key"}, nil, true},
	} {
		tc.profile.Environment = EnvironmentFromMap(tc.environment)
		if reason, refused := c.ProfileRefusal("agent", tc.profile, tc.site); refused != tc.refused {
			t.Errorf("%s with %v at %+v: refused=%v %s", tc.profile.Home, tc.environment, tc.site, refused, reason)
		}
	}
}

func TestReadyAsksAPosixSiteToRenameAKeySpelledOnlyForWindows(t *testing.T) {
	t.Setenv("MY_KEY", "")
	p := NewHarnessProfile(HarnessKindCodex, t.TempDir())
	configTestWrite(t, filepath.Join(p.Home, "config.toml"), "model_provider = 'proxy'\n[model_providers.proxy]\nname = 'Proxy'\nbase_url = 'https://example.com/v1'\nwire_api = 'responses'\nenv_key = 'MY_KEY'\n")
	p.Environment = EnvironmentFromMap(map[string]string{"my_key": "key"})
	if err := p.ready("agent", ProfileOnlySite(SshHostOsPosix)); err == nil || !strings.Contains(err.Error(), "rename my_key to MY_KEY") {
		t.Errorf("rename refusal: %v", err)
	}
	if err := p.ready("agent", ProfileOnlySite(SshHostOsWindows)); err != nil {
		t.Fatal(err)
	}
}
