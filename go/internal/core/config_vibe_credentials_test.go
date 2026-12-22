package core

import (
	"os"
	"path/filepath"
	"testing"
)

func TestVibeAPIKeyPrefersProfileThenHomeThenProcess(t *testing.T) {
	const name = "MISTRAL_API_KEY"
	home := t.TempDir()
	dotenv := filepath.Join(home, ".env")
	if err := os.WriteFile(dotenv, []byte(name+"=home-key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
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
	assertKey(resolve(map[string]EnvironmentValue{name: EnvironmentValueLiteral{Value: "profile-key"}}), "profile-key")
	assertKey(resolve(nil), "home-key")
	unresolved := resolve(map[string]EnvironmentValue{name: EnvironmentValueFromSecret{Value: "absent"}})
	if unresolved.Environment.EnsureResolved() == nil || unresolved.SuppliesAPIKey(name) {
		t.Fatal("lower sources hid an unresolved explicit key")
	}
	if err := os.Remove(dotenv); err != nil {
		t.Fatal(err)
	}
	assertKey(resolve(nil), "process-key")
	if err := os.Mkdir(dotenv, 0o700); err != nil {
		t.Fatal(err)
	}
	assertKey(resolve(nil), "process-key")
}
