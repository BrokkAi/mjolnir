// Port of the tests in mj-accounts/src/harness_login.rs.

package accounts

import (
	"fmt"
	"io/fs"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// `mj login` for a harness whose CLI is not installed names the missing
// program and how to install it, instead of a bare ENOENT.
//
// Hard-won: 613642d3f7: Launch finding J-12 found login exposed a bare ENOENT for missing Codex; this checks the program, installation command, and profile login remedy.
func TestAMissingLoginProgramIsNamedWithHowToInstallIt(t *testing.T) {
	// A real start failure: no program of that name on the PATH given to it.
	started := core.SpawnChild(loginCommand("codex", []string{"login"}, []string{"PATH=" + t.TempDir()}))
	if !core.IsProgramNotFound(started) {
		t.Fatalf("starting a program that is not on PATH: %v", started)
	}
	message := loginSpawnError(started, "codex", core.HarnessKindCodex, "codex").Error()
	for _, want := range []string{"`codex` is not installed", "npm install -g @openai/codex", "mj login --profile codex"} {
		if !strings.Contains(message, want) {
			t.Fatalf("%q lacks %q", message, want)
		}
	}

	// Other failures, even one that says "no such file or directory" about
	// something else, such as the terminal a login opens, are reported as
	// they are.
	for _, failure := range []error{fs.ErrPermission, fmt.Errorf("open login terminal: %w", fs.ErrNotExist)} {
		if other := loginSpawnError(failure, "codex", core.HarnessKindCodex, "codex"); other != failure {
			t.Fatalf("%q", other)
		}
	}
}

// Hard-won: 594e6f27: Claude auth status accepted a made-up setup token by exit code alone.
func TestTheVerificationReadsWhichCredentialClaudeCodeActuallyUsed(t *testing.T) {
	for _, status := range []struct {
		stdout string
		method string
	}{
		{`{"loggedIn":true,"authMethod":"oauth_token"}`, "oauth_token"},
		{`{"loggedIn":true,"authMethod":"claude.ai"}`, "claude.ai"},
		// Output that names no method confirms nothing (#2844).
		{"Logged in as someone\n", ""},
		{`{"loggedIn":true}`, ""},
	} {
		if method := reportedAuthMethod([]byte(status.stdout)); method != status.method {
			t.Fatalf("%q: %q", status.stdout, method)
		}
	}
}

// Claude Code ignores a login and a setup token once the environment selects a
// cloud provider, so `mj login` says so instead of running Claude's sign-in.
func TestACloudClaudeProfileHasNoLoginToRun(t *testing.T) {
	t.Setenv("MJ_CONFIG_DIR", t.TempDir())
	home := t.TempDir()
	profile := core.NewHarnessProfile(core.HarnessKindClaude, home)
	profile.Environment = core.EnvironmentFromMap(map[string]string{"CLAUDE_CODE_USE_VERTEX": "1", "PATH": home})
	// Not a login file: reading it fails, and the answer needs no file.
	if err := os.Mkdir(profile.AuthenticationMarker(), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, options := range []LoginOptions{{}, {CLI: true}, {SetupToken: true}} {
		_, err := Login(t.Context(), "cloud", &profile, []core.SessionSite{{LaunchSite: core.ProfileOnlySite(core.ThisMachineOS())}}, options)
		if err == nil || err.Error() != `profile "cloud": this profile authenticates with Google Vertex AI, so it has no interactive login` {
			t.Fatalf("%+v: %v", options, err)
		}
	}
}

// After a setup token is stored, `mj login` says where sessions use it. A
// session takes the credential its site's launch environment selects, by
// that site's name rules and with the target's variables under the
// profile's, so a credential found there goes ahead of the stored token
// (#2844).
func TestTheSetupTokenLoginNamesTheSitesWhereAnotherCredentialGoesAhead(t *testing.T) {
	for _, check := range []struct {
		name    string
		profile map[string]string
		sites   []core.SessionSite
		want    []string
	}{
		{
			// Names ignore case on Windows only.
			name:    "lowercase profile key",
			profile: map[string]string{"anthropic_api_key": "sk-ant-api03-configured"},
			sites: []core.SessionSite{
				{LaunchSite: core.LaunchSite{OS: core.SshHostOsPosix}, TargetIDs: []string{"linux-box"}},
				{LaunchSite: core.LaunchSite{OS: core.SshHostOsWindows}, TargetIDs: []string{"win-box"}},
			},
			want: []string{
				"Sessions on win-box have ANTHROPIC_API_KEY set, which goes ahead of the stored token; this login left it unchanged.",
				"New and resumed sessions on linux-box run with CLAUDE_CODE_OAUTH_TOKEN set, so they no longer race the host over a rotating login.",
			},
		},
		{
			name: "key set by one target",
			sites: []core.SessionSite{
				{LaunchSite: core.LaunchSite{OS: core.SshHostOsPosix, Environment: map[string]string{"ANTHROPIC_AUTH_TOKEN": "sk-ant-oat01-target"}}, TargetIDs: []string{"keyed", "keyed-too"}},
				{LaunchSite: core.LaunchSite{OS: core.SshHostOsPosix}, TargetIDs: []string{"plain"}},
				{LaunchSite: core.LaunchSite{OS: core.SshHostOsPosix, Environment: map[string]string{"CLAUDE_CODE_USE_VERTEX": "1"}}, TargetIDs: []string{"vertex"}},
			},
			want: []string{
				"Sessions on keyed, keyed-too have ANTHROPIC_AUTH_TOKEN set, which goes ahead of the stored token; this login left it unchanged.",
				"Sessions on vertex have CLAUDE_CODE_USE_VERTEX set, which goes ahead of the stored token; this login left it unchanged.",
				"New and resumed sessions on plain run with CLAUDE_CODE_OAUTH_TOKEN set, so they no longer race the host over a rotating login.",
			},
		},
		{
			// Each token variable set keeps sessions off the stored token:
			// Claude Code sends ANTHROPIC_API_KEY and ANTHROPIC_AUTH_TOKEN
			// ahead of CLAUDE_CODE_OAUTH_TOKEN, and the profile's own
			// CLAUDE_CODE_OAUTH_TOKEN replaces the stored one (#2864).
			name:    "several tokens",
			profile: map[string]string{"CLAUDE_CODE_OAUTH_TOKEN": "sk-ant-oat01-configured"},
			sites: []core.SessionSite{
				{LaunchSite: core.LaunchSite{OS: core.SshHostOsPosix, Environment: map[string]string{"ANTHROPIC_API_KEY": "sk-ant-api03-target", "ANTHROPIC_AUTH_TOKEN": "sk-ant-oat01-target"}}, TargetIDs: []string{"keyed"}},
			},
			want: []string{
				"Sessions on keyed have ANTHROPIC_API_KEY set, which goes ahead of the stored token; this login left it unchanged.",
				"Sessions on keyed have ANTHROPIC_AUTH_TOKEN set, which goes ahead of the stored token; this login left it unchanged.",
				"Sessions on keyed have CLAUDE_CODE_OAUTH_TOKEN set, which goes ahead of the stored token; this login left it unchanged.",
			},
		},
		{
			// Gateway mode sends ANTHROPIC_AUTH_TOKEN and no other token.
			name:    "gateway beside a key",
			profile: map[string]string{"CLAUDE_CODE_USE_GATEWAY": "1", "ANTHROPIC_BASE_URL": "https://gateway.example", "ANTHROPIC_API_KEY": "sk-ant-api03-configured"},
			sites: []core.SessionSite{
				{LaunchSite: core.LaunchSite{OS: core.SshHostOsPosix, Environment: map[string]string{"ANTHROPIC_AUTH_TOKEN": "sk-ant-oat01-target"}}, TargetIDs: []string{"gateway"}},
			},
			want: []string{
				"Sessions on gateway have ANTHROPIC_AUTH_TOKEN set, which goes ahead of the stored token; this login left it unchanged.",
			},
		},
		{
			// A blank profile entry clears the target's variable.
			name:    "profile clears a target key",
			profile: map[string]string{"ANTHROPIC_API_KEY": ""},
			sites: []core.SessionSite{
				{LaunchSite: core.LaunchSite{OS: core.SshHostOsPosix, Environment: map[string]string{"ANTHROPIC_API_KEY": "sk-ant-api03-target"}}, TargetIDs: []string{"keyed"}},
			},
			want: []string{
				"New and resumed sessions of this profile run with CLAUDE_CODE_OAUTH_TOKEN set, so they no longer race the host over a rotating login.",
			},
		},
	} {
		t.Run(check.name, func(t *testing.T) {
			profile := core.NewHarnessProfile(core.HarnessKindClaude, t.TempDir())
			profile.Environment = core.EnvironmentFromMap(check.profile)

			if got := setupTokenReach(&profile, check.sites); !slices.Equal(got, check.want) {
				t.Fatalf("got\n%s", strings.Join(got, "\n"))
			}
		})
	}
}
