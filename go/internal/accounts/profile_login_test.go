// Port of the tests in mj-accounts/src/profile_login.rs.

package accounts

import (
	"maps"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func profileLoginProfile(kind core.HarnessKind, home string) core.HarnessProfile {
	return core.HarnessProfile{
		ThirdPartyModels: true,
		Enabled:          true,
		Kind:             kind,
		Home:             home,
		MjolnirGuardian:  true,
	}
}

func TestAProfileWithoutItsLoginFileIsSignedOut(t *testing.T) {
	home := t.TempDir()
	profile := profileLoginProfile(core.HarnessKindCodex, home)
	if got := ProfileLoginStatus("codex", &profile, core.ThisMachineOS(), core.ProcessExecutor{}); got != (core.LoginStatusSignedOut{}) {
		t.Fatalf("status = %#v", got)
	}
}

func TestAPresentLoginFileIsSignedInAndDoesNotParseSecrets(t *testing.T) {
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, "auth.json"), []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	profile := profileLoginProfile(core.HarnessKindCodex, home)
	if got := ProfileLoginStatus("codex", &profile, core.ThisMachineOS(), core.ProcessExecutor{}); got != (core.LoginStatusSignedIn{}) {
		t.Fatalf("status = %#v", got)
	}
}

func TestAnUnreadableLoginFileIsReportedAsUnknown(t *testing.T) {
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, "auth.json"), []byte("not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	profile := profileLoginProfile(core.HarnessKindCodex, home)
	if got, ok := ProfileLoginStatus("codex", &profile, core.ThisMachineOS(), core.ProcessExecutor{}).(core.LoginStatusUnknown); !ok {
		t.Fatalf("status = %#v", got)
	}
}

func TestAnAPIKeyProfileSaysWhichKeyItUses(t *testing.T) {
	home := t.TempDir()
	profile := profileLoginProfile(core.HarnessKindDsh, home)
	profile.Environment.Insert("DEEPSEEK_API_KEY", "secret")
	status := ProfileLoginStatus("dsh", &profile, core.ThisMachineOS(), core.ProcessExecutor{})
	if status != (core.LoginStatusNotRequired{Detail: "DEEPSEEK_API_KEY API key"}) {
		t.Fatalf("status = %#v", status)
	}
	if status.Label() != "DEEPSEEK_API_KEY API key" {
		t.Fatalf("label = %q", status.Label())
	}
}

func TestAnOpencodeProfileWithoutADatabaseIsSignedOut(t *testing.T) {
	home := t.TempDir()
	profile := profileLoginProfile(core.HarnessKindOpenCode, home)
	if got := ProfileLoginStatus("opencode", &profile, core.ThisMachineOS(), core.ProcessExecutor{}); got != (core.LoginStatusSignedOut{}) {
		t.Fatalf("status = %#v", got)
	}
}

// Only Windows ignores the case of a variable's name, and Settings shows one
// status per profile, so a login that some runtime can use counts (#2532).
func TestAProfileIsSignedInWhenSomeRuntimeReadsItsLogin(t *testing.T) {
	// No harness CLI answers for a login the test did not supply.
	t.Setenv("PATH", t.TempDir())
	t.Setenv("MINIMAX_API_KEY", "")
	t.Setenv("MJ_CONFIG_DIR", t.TempDir())
	windowsOff := map[string]struct{}{"localhost": {}, "docker": {}, "apple-container": {}, "winbox": {}}
	windowsOn := maps.Clone(windowsOff)
	delete(windowsOn, "winbox")
	for _, tc := range []struct {
		name        string
		kind        core.HarnessKind
		environment map[string]string
		disabled    map[string]struct{}
		want        core.LoginStatus
	}{
		{"an optional token", core.HarnessKindCopilot, map[string]string{"Copilot_GitHub_Token": "token"}, windowsOn, core.LoginStatusNotRequired{Detail: "COPILOT_GITHUB_TOKEN API key"}},
		{"an optional token and no Windows runtime", core.HarnessKindCopilot, map[string]string{"Copilot_GitHub_Token": "token"}, windowsOff, core.LoginStatusSignedOut{}},
		{"a setup token", core.HarnessKindClaude, map[string]string{"Claude_Code_OAuth_Token": "token"}, windowsOn, core.LoginStatusSignedIn{}},
		{"an API key for Claude", core.HarnessKindClaude, map[string]string{"Anthropic_Api_Key": "key"}, windowsOn, core.LoginStatusSignedIn{}},
		// nil is any status but signed in: a Mac that cannot ask its Keychain says so.
		{"a token beside Vertex", core.HarnessKindClaude, map[string]string{"CLAUDE_CODE_USE_VERTEX": "1", "ANTHROPIC_AUTH_TOKEN": "token"}, windowsOn, nil},
		{"Bedrock beside a token", core.HarnessKindClaude, map[string]string{"CLAUDE_CODE_USE_BEDROCK": "1", "CLAUDE_CODE_OAUTH_TOKEN": "token"}, windowsOn, core.LoginStatusNotRequired{Detail: "AWS credentials"}},
		{"Bedrock", core.HarnessKindClaude, map[string]string{"claude_code_use_bedrock": "1"}, windowsOn, core.LoginStatusNotRequired{Detail: "AWS credentials"}},
		{"a required key", core.HarnessKindMcode, map[string]string{"MiniMax_Api_Key": "key"}, windowsOn, core.LoginStatusNotRequired{Detail: "MINIMAX_API_KEY API key"}},
		{"a required key only POSIX reads", core.HarnessKindMcode, map[string]string{"MINIMAX_API_KEY": "key", "minimax_api_key": " "}, windowsOn, core.LoginStatusNotRequired{Detail: "MINIMAX_API_KEY API key"}},
		{"a missing key", core.HarnessKindMcode, nil, windowsOn, core.LoginStatusNotRequired{Detail: "MINIMAX_API_KEY missing"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			profile := profileLoginProfile(tc.kind, t.TempDir())
			profile.Environment = core.EnvironmentFromMap(tc.environment)
			config := core.DefaultConfig()
			config.Profiles = map[string]core.HarnessProfile{"edited": profile}
			config.Targets = map[string]core.TargetTemplate{
				"podman": core.TargetTemplateLocalPodman{},
				"winbox": core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "winbox.test", Os: core.SshHostOsWindows}},
			}
			config.DisabledTargets = tc.disabled
			got := ProfileLoginStatuses(&config, &atomic.Bool{})["edited"]
			if tc.want == nil && got != (core.LoginStatusSignedIn{}) {
				return
			}
			if got != tc.want {
				t.Fatalf("status = %#v, want %#v", got, tc.want)
			}
		})
	}
}
