package core

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestMissingNativeLoginReadsKeyNamesByTheLaunchSitesRules(t *testing.T) {
	for _, k := range []string{"OPENAI_API_KEY", "CODEX_API_KEY", "CODEX_ACCESS_TOKEN"} {
		t.Setenv(k, "")
	}
	p := NewHarnessProfile(HarnessKindCodex, t.TempDir())
	win, pos := ProfileOnlySite(SshHostOsWindows), ProfileOnlySite(SshHostOsPosix)
	c := DefaultConfig()
	c.Targets = map[string]TargetTemplate{
		"win": TargetTemplateSshBare{SSH: SshConnection{Host: "win", Os: win.OS}},
		"pos": TargetTemplateSshBare{SSH: SshConnection{Host: "pos", Os: pos.OS}},
	}
	for _, tc := range []struct {
		name    string
		site    *LaunchSite
		missing bool
	}{
		{"OpenAI_Api_Key", &win, false},
		{"OpenAI_Api_Key", &pos, true},
		{"OPENAI_API_KEY", &win, false},
		{"OPENAI_API_KEY", &pos, false},
		{"OTHER", &LaunchSite{OS: pos.OS, Environment: map[string]string{"OPENAI_API_KEY": "key"}}, false},
		{"OpenAI_Api_Key", nil, false},
		{"OTHER", nil, true},
	} {
		p.Environment = EnvironmentFromMap(map[string]string{tc.name: "key"})
		if reason, missing := c.MissingNativeLogin("agent", p, tc.site); missing != tc.missing {
			t.Errorf("%s at %+v: missing=%v %s", tc.name, tc.site, missing, reason)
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
