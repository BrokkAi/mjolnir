// Port of the tests in mj-accounts/src/harness_login.rs.

package accounts

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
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
		ok     bool
	}{
		{`{"loggedIn":true,"authMethod":"oauth_token"}`, "oauth_token", true},
		{`{"loggedIn":true,"authMethod":"claudeai"}`, "claudeai", true},
		// Output that names no method leaves the exit code as the only
		// check.
		{"Logged in as someone\n", "", false},
		{`{"loggedIn":true}`, "", false},
	} {
		if method, ok := reportedAuthMethod([]byte(status.stdout)); method != status.method || ok != status.ok {
			t.Fatalf("%q: %q, %t", status.stdout, method, ok)
		}
	}
}

func TestClaudeCredentialFingerprintIncludesSetupTokenAndNativeLogin(t *testing.T) {
	t.Setenv("MJ_CONFIG_DIR", t.TempDir())
	home := t.TempDir()
	profile := core.NewHarnessProfile(core.HarnessKindClaude, home)
	path := core.ClaudeOauthTokenPath("first")
	if err := core.WriteClaudeOauthToken(path, []byte("sk-ant-oat01-first")); err != nil {
		t.Fatal(err)
	}
	fingerprint := func(id string) *string {
		t.Helper()
		value, err := ProfileCredentialFingerprint(id, &profile)
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	first := fingerprint("first")
	if first == nil || fingerprint("other") != nil {
		t.Fatal("setup tokens must be scoped to the profile")
	}
	if err := core.WriteClaudeOauthToken(path, []byte("sk-ant-oat01-second")); err != nil {
		t.Fatal(err)
	}
	second := fingerprint("first")
	if second == nil || *first == *second {
		t.Fatal("replaced setup token did not change fingerprint")
	}
	if err := os.WriteFile(filepath.Join(home, ".credentials.json"), []byte(`{"token":"native"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	withNative := fingerprint("first")
	if withNative == nil || *withNative == *second {
		t.Fatal("native login change was not observed")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	withoutSetup := fingerprint("first")
	if withoutSetup == nil || *withoutSetup == *withNative {
		t.Fatal("removing setup token did not change fingerprint")
	}
}

type failingKeychainExecutor struct{ *FakeKeychain }

func (f failingKeychainExecutor) Execute(*core.CommandSpec) (core.CommandOutput, error) {
	return core.CommandOutput{}, errors.New("security unavailable")
}

func TestNativeCredentialFingerprintUsesMacKeychain(t *testing.T) {
	profile := core.NewHarnessProfile(core.HarnessKindClaude, t.TempDir())
	firstLogin := []byte(`{"claudeAiOauth":{"accessToken":"sk-ant-oat01-first"}}`)
	secondLogin := []byte(`{"claudeAiOauth":{"accessToken":"sk-ant-oat01-second"}}`)
	read := func(executor core.CommandExecutor) (*string, error) {
		return nativeProfileCredentialFingerprintForHost(&profile, core.HarnessHostMacOs, executor)
	}
	first, err := read(FakeKeychainHolding(firstLogin))
	if err != nil || first == nil || *first != core.CredentialFingerprint(firstLogin) {
		t.Fatalf("first=%v error=%v", first, err)
	}
	second, err := read(FakeKeychainHolding(secondLogin))
	if err != nil || second == nil || *first == *second {
		t.Fatalf("second=%v error=%v", second, err)
	}
	missing, err := read(NewFakeKeychain())
	if err != nil || missing != nil {
		t.Fatalf("missing=%v error=%v", missing, err)
	}
	if value, err := read(NewFakeKeychain().Locked()); err == nil || value != nil {
		t.Fatalf("locked=%v error=%v", value, err)
	}
	if value, err := read(failingKeychainExecutor{NewFakeKeychain()}); err == nil || value != nil {
		t.Fatalf("exec failure=%v error=%v", value, err)
	}
}

func TestClaudeSetupTokenFingerprintWithLockedKeychain(t *testing.T) {
	t.Setenv("MJ_CONFIG_DIR", t.TempDir())
	profile := core.NewHarnessProfile(core.HarnessKindClaude, t.TempDir())
	id := "keychain-locked"
	path := core.ClaudeOauthTokenPath(id)
	locked := NewFakeKeychain().Locked()
	read := func(executor core.CommandExecutor) (*string, error) {
		return profileCredentialFingerprintForHost(id, &profile, core.HarnessHostMacOs, executor)
	}
	if value, err := read(locked); err == nil || value != nil {
		t.Fatalf("locked without setup token = %v, %v", value, err)
	}
	if err := core.WriteClaudeOauthToken(path, []byte("sk-ant-oat01-first")); err != nil {
		t.Fatal(err)
	}
	first, err := read(locked)
	if err != nil || first == nil {
		t.Fatalf("first = %v, %v", first, err)
	}
	if err := core.WriteClaudeOauthToken(path, []byte("sk-ant-oat01-second")); err != nil {
		t.Fatal(err)
	}
	second, err := read(locked)
	if err != nil || second == nil || *first == *second {
		t.Fatalf("second = %v, %v", second, err)
	}
	for _, keychain := range []*FakeKeychain{NewFakeKeychain(), FakeKeychainHolding([]byte(`{"claudeAiOauth":{"accessToken":"sk-ant-oat01-native"}}`))} {
		unlocked, err := read(keychain)
		if err != nil || unlocked == nil || *unlocked == *second {
			t.Fatalf("unlocked = %v, %v", unlocked, err)
		}
	}
	if err := os.WriteFile(path, []byte("bad\nmultiline"), 0o600); err != nil {
		t.Fatal(err)
	}
	if value, err := read(locked); err == nil || value != nil {
		t.Fatalf("malformed setup token = %v, %v", value, err)
	}
}
