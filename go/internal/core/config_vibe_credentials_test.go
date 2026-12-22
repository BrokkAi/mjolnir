package core

import (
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
		if got, _ := profile.Environment.Get(name); got != expected {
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
		if profile.Environment.EnsureResolved() == nil || profile.SuppliesAPIKey(name) {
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
