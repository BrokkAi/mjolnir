// Port of the tests in mj-accounts/src/harness_login.rs.

package accounts

import (
	"io/fs"
	"os"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// `mj login` for a harness whose CLI is not installed names the missing
// program and how to install it, instead of a bare ENOENT.
//
// Hard-won: 613642d3f7: Launch finding J-12 found login exposed a bare ENOENT for missing Codex; this checks the program, installation command, and profile login remedy.
func TestAMissingLoginProgramIsNamedWithHowToInstallIt(t *testing.T) {
	message := loginSpawnError(fs.ErrNotExist, "codex", core.HarnessKindCodex, "codex").Error()
	for _, want := range []string{"`codex` is not installed", "npm install -g @openai/codex", "mj login --profile codex"} {
		if !strings.Contains(message, want) {
			t.Fatalf("%q lacks %q", message, want)
		}
	}

	other := loginSpawnError(fs.ErrPermission, "codex", core.HarnessKindCodex, "codex")
	if strings.Contains(other.Error(), "not installed") {
		t.Fatalf("%q", other)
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
