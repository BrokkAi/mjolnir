// Port of the tests in mj-accounts/src/profile_login.rs.

package accounts

import (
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
	if got := ProfileLoginStatus("codex", &profile, []core.SessionSite{{LaunchSite: core.ProfileOnlySite(core.ThisMachineOS())}}, core.ProcessExecutor{}); got != (core.LoginStatusSignedOut{}) {
		t.Fatalf("status = %#v", got)
	}
}

func TestAPresentLoginFileIsSignedInAndDoesNotParseSecrets(t *testing.T) {
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, "auth.json"), []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	profile := profileLoginProfile(core.HarnessKindCodex, home)
	if got := ProfileLoginStatus("codex", &profile, []core.SessionSite{{LaunchSite: core.ProfileOnlySite(core.ThisMachineOS())}}, core.ProcessExecutor{}); got != (core.LoginStatusSignedIn{}) {
		t.Fatalf("status = %#v", got)
	}
}

func TestAnUnreadableLoginFileIsReportedAsUnknown(t *testing.T) {
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, "auth.json"), []byte("not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	profile := profileLoginProfile(core.HarnessKindCodex, home)
	if got, ok := ProfileLoginStatus("codex", &profile, []core.SessionSite{{LaunchSite: core.ProfileOnlySite(core.ThisMachineOS())}}, core.ProcessExecutor{}).(core.LoginStatusUnknown); !ok {
		t.Fatalf("status = %#v", got)
	}
}

func TestAnAPIKeyProfileSaysWhichKeyItUses(t *testing.T) {
	home := t.TempDir()
	profile := profileLoginProfile(core.HarnessKindDsh, home)
	profile.Environment.Insert("DEEPSEEK_API_KEY", "secret")
	status := ProfileLoginStatus("dsh", &profile, []core.SessionSite{{LaunchSite: core.ProfileOnlySite(core.ThisMachineOS())}}, core.ProcessExecutor{})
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
	if got := ProfileLoginStatus("opencode", &profile, []core.SessionSite{{LaunchSite: core.ProfileOnlySite(core.ThisMachineOS())}}, core.ProcessExecutor{}); got != (core.LoginStatusSignedOut{}) {
		t.Fatalf("status = %#v", got)
	}
}

// Claude Code uses a token in place of a login unless the environment selects a
// cloud provider, and Sign in stays available while sessions on one runtime
// need a login, whatever another runtime could read (#2532, #2647).
func TestAProfilesLoginStatusIsWhatItsRuntimesUse(t *testing.T) {
	t.Setenv("MJ_CONFIG_DIR", t.TempDir())
	// The spelling the other system alone would read as a token.
	otherSystemOnly := map[string]string{"Copilot_GitHub_Token": "token"}
	if core.ThisMachineOS().IsWindows() {
		otherSystemOnly = map[string]string{"COPILOT_GITHUB_TOKEN": "token", "copilot_github_token": " "}
	}
	for _, tc := range []struct {
		name        string
		kind        core.HarnessKind
		environment map[string]string
		login       bool
		signedIn    bool
		needsNone   bool
	}{
		{name: "setup token", kind: core.HarnessKindClaude, environment: map[string]string{"CLAUDE_CODE_OAUTH_TOKEN": "token"}, signedIn: true},
		{name: "API key", kind: core.HarnessKindClaude, environment: map[string]string{"ANTHROPIC_API_KEY": "key"}, signedIn: true},
		{name: "token beside Vertex", kind: core.HarnessKindClaude, environment: map[string]string{"CLAUDE_CODE_USE_VERTEX": "1", "ANTHROPIC_AUTH_TOKEN": "token"}, needsNone: true},
		{name: "login beside Foundry", kind: core.HarnessKindClaude, environment: map[string]string{"CLAUDE_CODE_USE_FOUNDRY": "1"}, login: true, needsNone: true},
		{name: "login beside Claude Platform on AWS", kind: core.HarnessKindClaude, environment: map[string]string{"CLAUDE_CODE_USE_ANTHROPIC_AWS": "1"}, login: true, needsNone: true},
		{name: "no login beside Claude Platform on Google Cloud", kind: core.HarnessKindClaude, environment: map[string]string{"CLAUDE_CODE_USE_ANTHROPIC_GOOGLE_CLOUD": "true"}, needsNone: true},
		{name: "login beside Mantle", kind: core.HarnessKindClaude, environment: map[string]string{"CLAUDE_CODE_USE_MANTLE": "1"}, login: true, needsNone: true},
		{name: "login beside a gateway switch alone", kind: core.HarnessKindClaude, environment: map[string]string{"CLAUDE_CODE_USE_GATEWAY": "1"}, login: true, signedIn: true},
		{name: "token beside Bedrock", kind: core.HarnessKindClaude, environment: map[string]string{"CLAUDE_CODE_USE_BEDROCK": "1", "CLAUDE_CODE_OAUTH_TOKEN": "token"}, needsNone: true},
		{name: "token another runtime reads", kind: core.HarnessKindCopilot, environment: otherSystemOnly},
	} {
		t.Run(tc.name, func(t *testing.T) {
			profile := profileLoginProfile(tc.kind, t.TempDir())
			profile.Environment = core.EnvironmentFromMap(tc.environment)
			// No harness CLI answers for a login the test did not supply. On
			// macOS the login is in the Keychain, not in the file; status 44
			// is an item that is not there.
			programs, keychain := t.TempDir(), "exit 44"
			t.Setenv("PATH", programs)
			if tc.login {
				const login = `{"claudeAiOauth":{"accessToken":"leftover"}}`
				keychain = "echo '" + login + "'"
				if err := os.WriteFile(profile.AuthenticationMarker(), []byte(login), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(filepath.Join(programs, "security"), []byte("#!/bin/sh\n"+keychain+"\n"), 0o700); err != nil {
				t.Fatal(err)
			}
			config := core.DefaultConfig()
			config.Profiles = map[string]core.HarnessProfile{"edited": profile}
			config.Targets = map[string]core.TargetTemplate{
				"podman": core.TargetTemplateLocalPodman{},
				"winbox": core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "winbox.test", Os: core.SshHostOsWindows}},
			}
			got := ProfileLoginStatuses(&config, &atomic.Bool{})["edited"]
			_, signedIn := got.(core.LoginStatusSignedIn)
			_, needsNone := got.(core.LoginStatusNotRequired)
			if signedIn != tc.signedIn || needsNone != tc.needsNone {
				t.Fatalf("status = %#v", got)
			}
		})
	}
}
