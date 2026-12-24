package core

import (
	"errors"
	"maps"
	"os"
	"testing"
)

func TestVibeAPIKeyPrefersSignInThenProfileThenProcess(t *testing.T) {
	const name = "MISTRAL_API_KEY"
	home := t.TempDir()
	if err := WriteVibeSignInKey(home, "sign-in-key"); err != nil {
		t.Fatal(err)
	}
	stored := VibeSignInKeyPath(home)
	resolver := SecretResolverFixed(map[string]string{name: "process-key"}, nil)
	resolve := func(sources map[string]EnvironmentValue) HarnessProfile {
		return WithSecretResolver(resolver, func() HarnessProfile {
			profile := NewHarnessProfile(HarnessKindVibe, home)
			profile.Environment = EnvironmentFromSources(sources)
			profile.InheritProviderKey()
			return profile
		})
	}
	assertKey := func(profile HarnessProfile, expected string) {
		t.Helper()
		if got, _ := profile.Environment.Get(name, ThisMachineOS()); got != expected {
			t.Fatalf("expected %s, got %q", expected, got)
		}
	}
	profileKey := map[string]EnvironmentValue{name: EnvironmentValueLiteral{Value: "profile-key"}}
	missingSecret := map[string]EnvironmentValue{name: EnvironmentValueFromSecret{Value: "absent"}}
	for _, sources := range []map[string]EnvironmentValue{nil, profileKey, missingSecret} {
		profile := resolve(sources)
		assertKey(profile, "sign-in-key")
		if err := profile.Environment.EnsureResolved(); err != nil {
			t.Fatal(err)
		}
	}
	// A stored key that cannot be read must not hand sessions another key.
	assertRefused := func(profile HarnessProfile) {
		t.Helper()
		if profile.Environment.EnsureResolved() == nil || profile.SuppliesAPIKey(name, ThisMachineOS()) {
			t.Fatal("another source hid an unusable key")
		}
	}
	if err := os.WriteFile(stored, []byte(" \n"), 0o600); err != nil {
		t.Fatal(err)
	}
	assertRefused(resolve(profileKey))
	if err := os.Remove(stored); err != nil {
		t.Fatal(err)
	}
	assertKey(resolve(profileKey), "profile-key")
	assertKey(resolve(nil), "process-key")
	assertRefused(resolve(missingSecret))
}

// One profile serves this machine and every session's host, and only a
// Windows host reads a name in another case.
func TestAProfilesKeyIsReadByTheNameRulesOfTheHostThatUsesIt(t *testing.T) {
	dsh := NewHarnessProfile(HarnessKindDsh, t.TempDir())
	dsh.Environment = EnvironmentFromMap(map[string]string{"DeepSeek_Api_Key": "entry"})
	if err := dsh.EnsureReadyForTarget("dsh", SshHostOsWindows); err != nil {
		t.Errorf("a Windows host reads the key: %v", err)
	}
	if err := dsh.EnsureReadyForTarget("dsh", SshHostOsPosix); err == nil {
		t.Error("a POSIX host does not read the key, but the profile is ready")
	}

	copilot := NewHarnessProfile(HarnessKindCopilot, t.TempDir())
	copilot.Environment = EnvironmentFromMap(map[string]string{"Copilot_GitHub_Token": "entry"})
	if _, token := copilot.AuthSchemeForTarget(nil, SshHostOsWindows).(AuthSchemeApiKey); !token {
		t.Error("a Windows host signs in with the token")
	}
	if _, login := copilot.AuthSchemeForTarget(nil, SshHostOsPosix).(AuthSchemeNativeLogin); !login {
		t.Error("a POSIX host uses the stored login")
	}

	// An entry without a value still selects the token, so the person is told
	// about it instead of the session using another login.
	copilot.Environment = EnvironmentFromMap(map[string]string{"Copilot_GitHub_Token": " "})
	if _, token := copilot.AuthSchemeForTarget(nil, SshHostOsWindows).(AuthSchemeApiKey); !token {
		t.Error("a Windows host ignores the blank token")
	}
	if err := copilot.EnsureReadyForTarget("copilot", SshHostOsWindows); err == nil {
		t.Error("a blank token is ready on a Windows host")
	}
	if err := copilot.EnsureReadyForTarget("copilot", SshHostOsPosix); err != nil {
		t.Errorf("a POSIX host does not read the blank token: %v", err)
	}

	// The table loads before its host is known, so what Mjolnir supplies or
	// refuses must not cost a POSIX host an entry in another case. On a
	// Windows host both names are one, and the decision outranks the entry.
	supplied, refused := dsh.Environment.Clone(), dsh.Environment.Clone()
	supplied.supply("DEEPSEEK_API_KEY", "stored")
	refused.refuse("DEEPSEEK_API_KEY", errors.New("unreadable"))
	for _, test := range []struct {
		name           string
		environment    Environment
		windows, posix map[string]string
	}{
		{"supplied", supplied, map[string]string{"DEEPSEEK_API_KEY": "stored"},
			map[string]string{"DEEPSEEK_API_KEY": "stored", "DeepSeek_Api_Key": "entry"}},
		{"refused", refused, map[string]string{}, map[string]string{"DeepSeek_Api_Key": "entry"}},
	} {
		for host, want := range map[SshHostOs]map[string]string{SshHostOsWindows: test.windows, SshHostOsPosix: test.posix} {
			if got := test.environment.Resolved(host); !maps.Equal(got, want) {
				t.Errorf("%q: %s environment = %q, want %q", host, test.name, got, want)
			}
			value, found := test.environment.Get("DEEPSEEK_API_KEY", host)
			if wanted, ok := want["DEEPSEEK_API_KEY"]; value != wanted || found != ok {
				t.Errorf("%q: the harness reads the %s key as %q, %v", host, test.name, value, found)
			}
		}
	}
	// An unrelated spelling whose reference did not resolve is still reported.
	pending := EnvironmentFromSources(map[string]EnvironmentValue{"DeepSeek_Api_Key": EnvironmentValueFromSecret{Value: "absent"}})
	pending.supply("DEEPSEEK_API_KEY", "stored")
	if pending.EnsureResolved() == nil {
		t.Error("supplying the key settled another name's reference")
	}
}
