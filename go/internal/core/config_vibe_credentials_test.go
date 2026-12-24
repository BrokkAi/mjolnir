package core

import (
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

	// A key Mjolnir supplies outranks the entry on a host that reads both
	// names as one, where the last spelling would win.
	for host, want := range map[SshHostOs]map[string]string{
		SshHostOsWindows: {"DEEPSEEK_API_KEY": "stored"},
		SshHostOsPosix:   {"DEEPSEEK_API_KEY": "stored", "DeepSeek_Api_Key": "entry"},
	} {
		environment := dsh.Environment.Clone()
		environment.supply("DEEPSEEK_API_KEY", "stored", host)
		if got := environment.Resolved(); !maps.Equal(got, want) {
			t.Errorf("%v: supplied environment = %q, want %q", host, got, want)
		}
		if got, _ := environment.Get("DEEPSEEK_API_KEY", host); got != "stored" {
			t.Errorf("%v: the harness reads %q", host, got)
		}
	}
}
