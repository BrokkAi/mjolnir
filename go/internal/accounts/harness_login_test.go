// Port of the tests in mj-accounts/src/harness_login.rs.

package accounts

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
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

// On a Mac the Keychain item is Claude's only login. A stored setup token or
// an environment token stands in for it, and a locked Keychain is unknown,
// not absent.
func TestProfileCredentialFingerprintReadsTheKeychainLoginUnderTokenPrecedence(t *testing.T) {
	t.Setenv("MJ_CONFIG_DIR", t.TempDir())
	profile := core.NewHarnessProfile(core.HarnessKindClaude, t.TempDir())
	read := func(security core.CommandExecutor) (string, error) {
		t.Helper()
		obs, err := profileCredentialDigest(context.Background(), "profile", &profile, core.HarnessHostMacOs, security, nil)
		if !obs.Observable {
			t.Fatalf("native login should remain observable even if missing or unreadable (err = %v)", err)
		}
		return obs.Credentials, err
	}
	holding := func(access string) core.CommandExecutor {
		return FakeKeychainHolding([]byte(`{"claudeAiOauth":{"accessToken":"` + access + `"}}`))
	}

	one, err := read(holding("keychain-access-one"))
	if err != nil || one == "" || strings.Contains(one, "keychain-access-one") {
		t.Fatalf("a Keychain login: %q, %v", one, err)
	}
	if renewed, err := read(holding("keychain-access-two")); err != nil || renewed == "" || renewed == one {
		t.Fatalf("a renewed login: %q after %q, %v", renewed, one, err)
	}
	if missing, err := read(NewFakeKeychain()); err != nil || missing != "" {
		t.Fatalf("no Keychain item: %q, %v", missing, err)
	}
	if locked, err := read(NewFakeKeychain().Locked()); err == nil || locked != "" {
		t.Fatalf("a locked Keychain: %q, %v", locked, err)
	}

	const setupToken = "sk-ant-oat01-setup-token-value"
	if err := core.WriteClaudeOauthToken(core.ClaudeOauthTokenPath("profile"), []byte(setupToken)); err != nil {
		t.Fatal(err)
	}
	stored, err := read(holding("keychain-access-one"))
	if err != nil || stored == "" || stored == one || strings.Contains(stored, setupToken) {
		t.Fatalf("a setup token: %q, %v", stored, err)
	}
	if again, err := read(NewFakeKeychain().Locked()); err != nil || again != stored {
		t.Fatalf("the Keychain was read under a setup token: %q, %v", again, err)
	}
	ambient := map[string]string{core.ClaudeOauthTokenEnv: "shell-token"}
	obs, err := profileCredentialDigest(t.Context(), "profile", &profile, core.HarnessHostMacOs, NewFakeKeychain().Locked(), ambient)
	if err != nil || obs.Credentials != stored {
		t.Fatalf("the shell token hid the staged setup token: %v", err)
	}
	profile.Environment = core.EnvironmentFromMap(map[string]string{"ANTHROPIC_API_KEY": "sk-env-token"})
	if env, err := read(NewFakeKeychain().Locked()); err != nil || env == "" || env == stored {
		t.Fatalf("an environment token: %q, %v", env, err)
	}
}

func TestProfileCredentialFingerprintReportsCancellationInsteadOfADigest(t *testing.T) {
	profile := core.NewHarnessProfile(core.HarnessKindDsh, t.TempDir())
	profile.Environment = core.EnvironmentFromMap(map[string]string{"DEEPSEEK_API_KEY": "sk-key"})
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if obs, err := ProfileCredentialFingerprint(cancelled, "profile", &profile); !errors.Is(err, context.Canceled) || obs != (CredentialObservation{}) {
		t.Fatalf("a cancelled context: %+v, %v", obs, err)
	}
	keychain := FakeKeychainHolding([]byte(`{"claudeAiOauth":{"accessToken":"x"}}`))
	claude := core.NewHarnessProfile(core.HarnessKindClaude, t.TempDir())
	if _, err := profileCredentialDigest(cancelled, "profile", &claude, core.HarnessHostMacOs, keychain, nil); !errors.Is(err, context.Canceled) || len(keychain.Calls()) != 0 {
		t.Fatalf("a cancelled context read the Keychain: %v, %d calls", err, len(keychain.Calls()))
	}
}

func TestProfileCredentialFingerprintRequiresASuppliedAPIKey(t *testing.T) {
	profile := core.NewHarnessProfile(core.HarnessKindDsh, t.TempDir())
	for _, key := range []string{"", "  ", "sk-key"} {
		profile.Environment = core.EnvironmentFromMap(map[string]string{"DEEPSEEK_API_KEY": key})
		obs, err := profileCredentialDigest(t.Context(), "profile", &profile, core.HarnessHostOther, nil, nil)
		supplied := strings.TrimSpace(key) != ""
		if err != nil || obs.Observable != supplied || (obs.Credentials != "") != supplied {
			t.Fatalf("supplied = %t: digest = %q, observable = %t, err = %v", supplied, obs.Credentials, obs.Observable, err)
		}
	}
}

func TestProfileEnvironmentChangesDiscoveryWithoutChangingLogin(t *testing.T) {
	profile := core.NewHarnessProfile(core.HarnessKindDsh, t.TempDir())
	read := func(env map[string]string) CredentialObservation {
		t.Helper()
		env["DEEPSEEK_API_KEY"] = "sk-key"
		profile.Environment = core.EnvironmentFromMap(env)
		obs, err := profileCredentialDigest(t.Context(), "profile", &profile, core.HarnessHostOther, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		return obs
	}
	first := read(map[string]string{"A": "one", "B": "two"})
	if again := read(map[string]string{"B": "two", "A": "one"}); first != again {
		t.Fatal("map order changed discovery inputs")
	}
	if changed := read(map[string]string{"A": "one\nB=two"}); changed.Environment == first.Environment || changed.Credentials != first.Credentials {
		t.Fatal("multiline environment value should change only the environment digest")
	}
}

// The credential source is decided before the saved login is read. Every
// native read below fails (the login path is a directory and Kimi's
// configuration does not parse), so a source that avoids the read answers
// without an error. A variable counts when it is not blank.
func TestEnvironmentCredentialSourceIsDecidedBeforeTheNativeLoginIsRead(t *testing.T) {
	t.Setenv("MJ_CONFIG_DIR", t.TempDir())
	const (
		supplied = iota // observable, by the supplied token
		external        // a login outside the profile: not observable
		native          // the saved login: read, and here fails
	)
	for _, check := range []struct {
		name     string
		kind     core.HarnessKind
		variable string
		source   int
	}{
		{"kimi key", core.HarnessKindKimi, "KIMI_API_KEY", supplied},
		{"grok login record", core.HarnessKindGrok, "GROK_AUTH", supplied},
		{"grok login file", core.HarnessKindGrok, "GROK_AUTH_PATH", external},
		{"grok hidden login", core.HarnessKindGrok, "GROK_LOCAL_AUTH", external},
		{"grok provider command", core.HarnessKindGrok, "GROK_AUTH_PROVIDER_COMMAND", external},
		{"grok cursor key", core.HarnessKindGrok, "CURSOR_API_KEY", supplied},
		{"antigravity application default credentials", core.HarnessKindAntigravity, "AGY_ADC_AUTH", external},
		{"antigravity gateway", core.HarnessKindAntigravity, "AGY_LLM_GATEWAY_URL", external},
		{"kimi endpoint", core.HarnessKindKimi, "KIMI_CODE_BASE_URL", native},
		{"grok billing endpoint", core.HarnessKindGrok, "GROK_CLI_CHAT_PROXY_BASE_URL", native},
		{"grok cursor backend endpoint", core.HarnessKindGrok, "CURSOR_BACKEND_URL", native},
		{"grok cursor api endpoint", core.HarnessKindGrok, "CURSOR_API_ENDPOINT", native},
		{"antigravity quota endpoint", core.HarnessKindAntigravity, "CLOUD_CODE_URL", native},
	} {
		t.Run(check.name, func(t *testing.T) {
			home := t.TempDir()
			if check.kind == core.HarnessKindKimi {
				if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte("not = [toml"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.MkdirAll(core.HarnessAuthenticationMarker(check.kind, home), 0o700); err != nil {
				t.Fatal(err)
			}
			profile := core.NewHarnessProfile(check.kind, home)
			profile.Environment = core.EnvironmentFromMap(map[string]string{check.variable: "https://value.example"})
			obs, err := profileCredentialDigest(t.Context(), "profile", &profile, core.HarnessHostOther, nil, nil)
			switch check.source {
			case supplied:
				if err != nil || !obs.Observable || obs.Credentials == "" {
					t.Fatalf("%+v, %v", obs, err)
				}
			case external:
				if err != nil || obs.Observable || obs.Credentials != "" {
					t.Fatalf("%+v, %v", obs, err)
				}
			case native:
				if err == nil || !obs.Observable {
					t.Fatalf("%+v, %v", obs, err)
				}
			}
		})
	}
}

// A supplied token's fingerprint follows the token.
func TestSuppliedNativeTokenFingerprintChangesWhenTheTokenRotates(t *testing.T) {
	t.Setenv("MJ_CONFIG_DIR", t.TempDir())
	for _, check := range []struct {
		kind     core.HarnessKind
		variable string
	}{
		{core.HarnessKindKimi, "KIMI_API_KEY"},
		{core.HarnessKindGrok, "GROK_AUTH"},
		{core.HarnessKindGrok, "CURSOR_API_KEY"},
	} {
		t.Run(check.variable, func(t *testing.T) {
			home := t.TempDir()
			read := func(token string) string {
				t.Helper()
				profile := core.NewHarnessProfile(check.kind, home)
				profile.Environment = core.EnvironmentFromMap(map[string]string{check.variable: token})
				obs, err := profileCredentialDigest(t.Context(), "profile", &profile, core.HarnessHostOther, nil, nil)
				if err != nil || !obs.Observable || obs.Credentials == "" || strings.Contains(obs.Credentials, token) {
					t.Fatalf("invalid token fingerprint, observable=%t, err=%v", obs.Observable, err)
				}
				return obs.Credentials
			}
			if read("token-one") == read("token-two") {
				t.Fatal("a rotated token kept its fingerprint")
			}
		})
	}
}

// Grok Build 2.0 resolves credentials in this order: an external provider
// command, a supplied GROK_AUTH or CURSOR_API_KEY, the saved login, then
// CURSOR_AUTH_TOKEN. The last applies when auth.json is absent or holds no
// saved login.
func TestGrokCredentialPrecedenceFollowsGrokBuildTwo(t *testing.T) {
	t.Setenv("MJ_CONFIG_DIR", t.TempDir())
	read := func(t *testing.T, home string, env map[string]string) CredentialObservation {
		t.Helper()
		profile := core.NewHarnessProfile(core.HarnessKindGrok, home)
		profile.Environment = core.EnvironmentFromMap(env)
		obs, err := profileCredentialDigest(t.Context(), "profile", &profile, core.HarnessHostOther, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		return obs
	}
	writeLogin := func(t *testing.T, home string, body string) {
		t.Helper()
		if err := os.WriteFile(core.HarnessAuthenticationMarker(core.HarnessKindGrok, home), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	const saved = `{"cursor::session":{"access_token":"abc"}}`

	t.Run("provider command beats a cursor key", func(t *testing.T) {
		obs := read(t, t.TempDir(), map[string]string{"GROK_AUTH_PROVIDER_COMMAND": "login-helper", "CURSOR_API_KEY": "key"})
		if obs.Observable || obs.Credentials != "" {
			t.Fatalf("an external provider command must not be observable: %+v", obs)
		}
	})
	t.Run("cursor key beats the saved login", func(t *testing.T) {
		home := t.TempDir()
		writeLogin(t, home, saved)
		env := map[string]string{"CURSOR_API_KEY": "key"}
		before := read(t, home, env)
		writeLogin(t, home, `{"cursor::session":{"access_token":"rotated"}}`)
		if after := read(t, home, env); !before.Observable || before.Credentials == "" || after != before {
			t.Fatalf("the saved login changed a supplied key's fingerprint: %+v, %+v", before, after)
		}
		if other := read(t, home, map[string]string{"CURSOR_API_KEY": "other"}); other.Credentials == before.Credentials {
			t.Fatal("a rotated key kept its fingerprint")
		}
	})
	for _, body := range []string{"", "{}", " \n\t ", "{ }\n"} {
		name := fmt.Sprintf("auth.json %q falls back to the cursor token", body)
		t.Run(name, func(t *testing.T) {
			home := t.TempDir()
			writeLogin(t, home, body)
			one := read(t, home, map[string]string{"CURSOR_AUTH_TOKEN": "one"})
			two := read(t, home, map[string]string{"CURSOR_AUTH_TOKEN": "two"})
			if !one.Observable || one.Credentials == "" || one.Credentials == two.Credentials {
				t.Fatalf("a rotated CURSOR_AUTH_TOKEN must change the fingerprint: %+v, %+v", one, two)
			}
		})
	}
	t.Run("absent auth.json falls back to the cursor token", func(t *testing.T) {
		home := t.TempDir()
		one := read(t, home, map[string]string{"CURSOR_AUTH_TOKEN": "one"})
		two := read(t, home, map[string]string{"CURSOR_AUTH_TOKEN": "two"})
		if !one.Observable || one.Credentials == "" || one.Credentials == two.Credentials || strings.Contains(one.Credentials, "one") {
			t.Fatalf("a rotated CURSOR_AUTH_TOKEN must change the fingerprint: %+v, %+v", one, two)
		}
	})
	t.Run("saved login beats the cursor token", func(t *testing.T) {
		home := t.TempDir()
		writeLogin(t, home, saved)
		one := read(t, home, map[string]string{"CURSOR_AUTH_TOKEN": "one"})
		two := read(t, home, map[string]string{"CURSOR_AUTH_TOKEN": "two"})
		if !one.Observable || one.Credentials == "" || one.Credentials != two.Credentials {
			t.Fatalf("CURSOR_AUTH_TOKEN changed the fingerprint while a saved login is active: %+v, %+v", one, two)
		}
		writeLogin(t, home, `{"cursor::session":{"access_token":"rotated"}}`)
		if rotated := read(t, home, map[string]string{"CURSOR_AUTH_TOKEN": "one"}); rotated.Credentials == one.Credentials {
			t.Fatal("a rotated saved login kept its fingerprint")
		}
	})
}

func TestProfileCredentialFingerprintTracksLoginInTildeHome(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	for _, tc := range []struct {
		kind               core.HarnessKind
		dir, file, payload string
	}{
		{core.HarnessKindCopilot, ".copilot", "config.json", `{"authTokens":{"https://github.com:octocat":"%s"}}`},
		{core.HarnessKindKimi, ".kimi", "credentials/kimi-code.json", `{"access_token":"%s"}`},
	} {
		t.Run(tc.kind.ID(), func(t *testing.T) {
			raw := "~/" + tc.dir
			profile := core.NewHarnessProfile(tc.kind, raw)
			key := profile.CapabilitiesKey("profile")
			path := filepath.Join(home, tc.dir, tc.file)
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			rotate := func(token string) string {
				t.Helper()
				if err := os.WriteFile(path, fmt.Appendf(nil, tc.payload, token), 0o600); err != nil {
					t.Fatal(err)
				}
				obs, err := profileCredentialDigest(t.Context(), "profile", &profile, core.HarnessHostOther, nil, nil)
				if err != nil {
					t.Fatal(err)
				}
				if !obs.Observable || obs.Credentials == "" {
					t.Fatal("missing login in expanded home")
				}
				if profile.Home != raw || profile.CapabilitiesKey("profile") != key {
					t.Fatal("reading login changed configured profile identity")
				}
				return obs.Credentials
			}
			if rotate("first") == rotate("second") {
				t.Fatal("login rotation did not change the fingerprint")
			}
		})
	}
}

func TestProfileCredentialFingerprintUsesLoginEnvironment(t *testing.T) {
	baseEnv := map[string]string{core.GrokAuthPathEnv: "external-login"}
	profile := core.NewHarnessProfile(core.HarnessKindGrok, t.TempDir())
	obs, err := profileCredentialDigest(t.Context(), "grok", &profile, core.HarnessHostOther, nil, baseEnv)
	if err != nil || obs.Observable || obs.EnvironmentChanged(profile) {
		t.Fatalf("external Grok login selected by the shell must stay on backoff, observable=%t, environment changed=%t, err=%v", obs.Observable, obs.EnvironmentChanged(profile), err)
	}

	profile.Environment = core.EnvironmentFromMap(map[string]string{core.GrokAuthPathEnv: ""})
	native, err := profileCredentialDigest(t.Context(), "grok", &profile, core.HarnessHostOther, nil, baseEnv)
	if err != nil || !native.Observable || !obs.EnvironmentChanged(profile) {
		t.Fatalf("profile override did not restore the native login: %v", err)
	}
}

func TestProfileCredentialFingerprintFollowsUnmaskedShellExports(t *testing.T) {
	profile := core.NewHarnessProfile(core.HarnessKindKimi, t.TempDir())
	env := map[string]string{}
	read := func() CredentialObservation {
		t.Helper()
		obs, err := ProfileCredentialFingerprintWithEnv(t.Context(), "kimi", &profile, func(context.Context) (map[string]string, error) {
			return env, nil
		})
		if err != nil || !obs.Observable || obs.EnvironmentChanged(profile) {
			t.Fatalf("could not observe Kimi login: %v", err)
		}
		return obs
	}
	missing := read()
	env[core.KimiAPIKeyEnv] = "first"
	if read().Credentials == missing.Credentials {
		t.Fatal("a new shell export did not change the login")
	}
	profile.Environment = core.EnvironmentFromMap(map[string]string{core.KimiAPIKeyEnv: "profile"})
	masked := read()
	env[core.KimiAPIKeyEnv] = "second"
	if read() != masked {
		t.Fatal("a masked shell export changed the login")
	}
}

func TestProfileCredentialFingerprintTracksShellEndpointsSeparately(t *testing.T) {
	t.Setenv("MJ_CONFIG_DIR", t.TempDir())
	for _, tc := range []struct {
		kind core.HarnessKind
		name string
	}{
		{core.HarnessKindGrok, "GROK_CLI_CHAT_PROXY_BASE_URL"},
		{core.HarnessKindGrok, "CURSOR_BACKEND_URL"},
		{core.HarnessKindGrok, "CURSOR_API_ENDPOINT"},
		{core.HarnessKindAntigravity, "CLOUD_CODE_URL"},
		{core.HarnessKindClaude, "ANTHROPIC_BASE_URL"},
		{core.HarnessKindClaude, "CLAUDE_CODE_USE_GATEWAY"},
		{core.HarnessKindCodex, "OPENAI_BASE_URL"},
		{core.HarnessKindKimi, "KIMI_CODE_BASE_URL"},
		{core.HarnessKindKimi, "KIMI_CODE_OAUTH_HOST"},
		{core.HarnessKindKimi, "KIMI_OAUTH_HOST"},
		{core.HarnessKindDsh, "DEEPSEEK_BASE_URL"},
		{core.HarnessKindDsh, "DSH_ACP_MODELS"},
		{core.HarnessKindMuse, "TBH_MINT_BASE_URL"},
		{core.HarnessKindMuseNative, "TBH_AUTH_BASE_URL"},
		{core.HarnessKindOpenCode, "NEON_AI_GATEWAY_BASE_URL"},
		{core.HarnessKindOpenCode, "CUSTOM_ENDPOINT"},
		{core.HarnessKindOpenCode, "INLINE_ENDPOINT"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			profile := core.NewHarnessProfile(tc.kind, t.TempDir())
			settings := map[string]string{}
			if key, ok := tc.kind.APIKeyVariable(); ok {
				settings[key] = "unchanged"
			}
			profile.Environment = core.EnvironmentFromMap(settings)
			if tc.name == "CUSTOM_ENDPOINT" {
				const config = `{"provider":{"example":{"options":{"baseURL":"{env:CUSTOM_ENDPOINT}"}}}}`
				if err := os.WriteFile(filepath.Join(profile.Home, "opencode.jsonc"), []byte(config), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			env := map[string]string{}
			if tc.name == "INLINE_ENDPOINT" {
				env["OPENCODE_CONFIG_CONTENT"] = `{"provider":{"example":{"options":{"baseURL":"{env:INLINE_ENDPOINT}"}}}}`
			}
			read := func() CredentialObservation {
				t.Helper()
				obs, err := profileCredentialDigest(t.Context(), "p", &profile, core.HarnessHostOther, nil, env)
				if err != nil || !obs.Observable || obs.EnvironmentChanged(profile) {
					t.Fatalf("expected an observable login with unchanged profile settings: %v", err)
				}
				return obs
			}
			initial := read()
			env[tc.name] = "https://first.example"
			first := read()
			env["PWD"] = "/unrelated"
			if read() != first {
				t.Fatal("unrelated shell change woke discovery")
			}
			env[tc.name] = "https://second.example"
			second := read()
			delete(env, tc.name)
			if initial == first || first == second || second == initial || read() != initial {
				t.Fatal("adding, changing or removing the endpoint did not change discovery inputs")
			}
			if first.Credentials != initial.Credentials || second.Credentials != initial.Credentials {
				t.Fatal("endpoint changes must not reset the rejected login warning")
			}
			settings[tc.name] = "profile"
			profile.Environment = core.EnvironmentFromMap(settings)
			masked := read()
			env[tc.name] = "https://ignored.example"
			if read() != masked {
				t.Fatal("a shell endpoint hidden by the profile woke discovery")
			}
		})
	}
}
