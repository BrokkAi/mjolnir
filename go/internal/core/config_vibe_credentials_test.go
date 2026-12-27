package core

import (
	"errors"
	"maps"
	"os"
	"path/filepath"
	"strings"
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
		if err := profile.Environment.EnsureResolved(ThisMachineOS()); err != nil {
			t.Fatal(err)
		}
	}
	// A stored key that cannot be read must not hand sessions another key.
	assertRefused := func(profile HarnessProfile) {
		t.Helper()
		if profile.Environment.EnsureResolved(ThisMachineOS()) == nil || profile.SuppliesAPIKey(name, ProfileOnlySite(ThisMachineOS())) {
			t.Fatal("another source hid an unusable key")
		}
		// Nor may the target's environment settle it.
		target := LaunchSite{OS: ThisMachineOS(), Environment: map[string]string{name: "target-key"}}
		if profile.EnsureReadyAt("vibe", target) == nil {
			t.Fatal("the target's key settled an unusable stored key")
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

// The check before a Mistral sign-in refuses what the key's write cannot
// replace, on every system, and leaves nothing beside the path (#2904).
func TestTheVibeKeyPreparationRefusesWhatTheWriteCannotReplace(t *testing.T) {
	directory := t.TempDir()
	if err := os.Mkdir(VibeSignInKeyPath(directory), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := PrepareVibeSignInKeyPath(directory); err == nil || !strings.Contains(err.Error(), "is a directory") {
		t.Fatalf("a directory at the path: %v", err)
	}

	linked := t.TempDir()
	elsewhere := filepath.Join(t.TempDir(), "elsewhere")
	if err := os.WriteFile(elsewhere, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	refusable, err := InstallFileLink(elsewhere, VibeSignInKeyPath(linked))
	if err != nil {
		t.Fatal(err)
	}
	if err := PrepareVibeSignInKeyPath(linked); refusable != (err != nil) {
		t.Fatalf("a link at the path: %v", err)
	}
	if body, _ := os.ReadFile(elsewhere); string(body) != "keep" {
		t.Fatalf("elsewhere %q", body)
	}
	for _, home := range []string{directory, linked} {
		if entries, err := os.ReadDir(home); err != nil || len(entries) != 1 {
			t.Fatalf("%s holds %v (%v)", home, entries, err)
		}
	}
}

// One profile serves this machine and every session's host, and only a
// Windows host reads a name in another case.
func TestAProfilesKeyIsReadByTheNameRulesOfTheHostThatUsesIt(t *testing.T) {
	dsh := NewHarnessProfile(HarnessKindDsh, t.TempDir())
	dsh.Environment = EnvironmentFromMap(map[string]string{"DeepSeek_Api_Key": "entry"})
	if err := dsh.EnsureReadyAt("dsh", ProfileOnlySite(SshHostOsWindows)); err != nil {
		t.Errorf("a Windows host reads the key: %v", err)
	}
	if err := dsh.EnsureReadyAt("dsh", ProfileOnlySite(SshHostOsPosix)); err == nil {
		t.Error("a POSIX host does not read the key, but the profile is ready")
	}

	copilot := NewHarnessProfile(HarnessKindCopilot, t.TempDir())
	copilot.Environment = EnvironmentFromMap(map[string]string{"Copilot_GitHub_Token": "entry"})
	if _, token := copilot.AuthSchemeAt(nil, ProfileOnlySite(SshHostOsWindows)).(AuthSchemeApiKey); !token {
		t.Error("a Windows host signs in with the token")
	}
	if _, login := copilot.AuthSchemeAt(nil, ProfileOnlySite(SshHostOsPosix)).(AuthSchemeNativeLogin); !login {
		t.Error("a POSIX host uses the stored login")
	}

	// An entry without a value still selects the token, so the person is told
	// about it instead of the session using another login.
	copilot.Environment = EnvironmentFromMap(map[string]string{"Copilot_GitHub_Token": " "})
	if _, token := copilot.AuthSchemeAt(nil, ProfileOnlySite(SshHostOsWindows)).(AuthSchemeApiKey); !token {
		t.Error("a Windows host ignores the blank token")
	}
	if err := copilot.EnsureReadyAt("copilot", ProfileOnlySite(SshHostOsWindows)); err == nil {
		t.Error("a blank token is ready on a Windows host")
	}
	if err := copilot.EnsureReadyAt("copilot", ProfileOnlySite(SshHostOsPosix)); err != nil {
		t.Errorf("a POSIX host does not read the blank token: %v", err)
	}

	// The target's environment is read as the harness reads it: by the
	// system's name rules, under the profile's own entry. A blank token there
	// does not choose the token over the stored login, though the profile's
	// own blank entry does.
	copilot.Environment = NewEnvironment()
	for _, test := range []struct {
		name   string
		target map[string]string
		token  bool
	}{
		{"token", map[string]string{"COPILOT_GITHUB_TOKEN": "target"}, true},
		{"blank", map[string]string{"COPILOT_GITHUB_TOKEN": " "}, false},
		{"another case on POSIX", map[string]string{"Copilot_GitHub_Token": "target"}, false},
	} {
		site := LaunchSite{OS: SshHostOsPosix, Environment: test.target}
		if _, token := copilot.AuthSchemeAt(nil, site).(AuthSchemeApiKey); token != test.token {
			t.Errorf("%s: token scheme = %v, want %v", test.name, token, test.token)
		}
	}
	copilot.Environment = EnvironmentFromMap(map[string]string{"COPILOT_GITHUB_TOKEN": " "})
	if err := copilot.EnsureReadyAt("copilot", LaunchSite{OS: SshHostOsPosix, Environment: map[string]string{"COPILOT_GITHUB_TOKEN": "target"}}); err == nil {
		t.Error("the target's token replaced the profile's blank one")
	}

	// The table loads before its host is known, so what Mjolnir supplies or
	// refuses must not cost a POSIX host an entry in another case. On a
	// Windows host both names are one, and what Mjolnir found outranks the entry.
	// Where the entry's spelling gets its value follows the same rules.
	supplied, refused := dsh.Environment.Clone(), dsh.Environment.Clone()
	supplied.supply("DEEPSEEK_API_KEY", "stored", ValueOriginDshStore)
	refused.refuse("DEEPSEEK_API_KEY", errors.New("unreadable"))
	for _, test := range []struct {
		name           string
		environment    Environment
		windows, posix map[string]string
		entryOrigin    map[SshHostOs]ValueOrigin
	}{
		{"supplied", supplied, map[string]string{"DEEPSEEK_API_KEY": "stored"},
			map[string]string{"DEEPSEEK_API_KEY": "stored", "DeepSeek_Api_Key": "entry"},
			map[SshHostOs]ValueOrigin{SshHostOsWindows: ValueOriginDshStore, SshHostOsPosix: ValueOriginEntry}},
		{"refused", refused, map[string]string{}, map[string]string{"DeepSeek_Api_Key": "entry"},
			map[SshHostOs]ValueOrigin{SshHostOsWindows: ValueOriginNone, SshHostOsPosix: ValueOriginEntry}},
	} {
		for host, want := range map[SshHostOs]map[string]string{SshHostOsWindows: test.windows, SshHostOsPosix: test.posix} {
			if got := test.environment.source("DeepSeek_Api_Key", host).Origin; got != test.entryOrigin[host] {
				t.Errorf("%q: the %s entry's spelling comes from origin %d, want %d", host, test.name, got, test.entryOrigin[host])
			}
			if got := test.environment.Resolved(host); !maps.Equal(got, want) {
				t.Errorf("%q: %s environment = %q, want %q", host, test.name, got, want)
			}
			value, found := test.environment.Get("DEEPSEEK_API_KEY", host)
			if wanted, ok := want["DEEPSEEK_API_KEY"]; value != wanted || found != ok {
				t.Errorf("%q: the harness reads the %s key as %q, %v", host, test.name, value, found)
			}
		}
	}
	// An entry whose reference did not resolve is also another name on a POSIX
	// host, while on a Windows host the supplied value settles it.
	pending := EnvironmentFromSources(map[string]EnvironmentValue{"DeepSeek_Api_Key": EnvironmentValueFromSecret{Value: "absent"}})
	pending.supply("DEEPSEEK_API_KEY", "stored", ValueOriginDshStore)
	if err := pending.EnsureResolved(SshHostOsWindows); err != nil {
		t.Errorf("a Windows host has the supplied key: %v", err)
	}
	if pending.EnsureResolved(SshHostOsPosix) == nil {
		t.Error("supplying the key settled another name's reference on a POSIX host")
	}
}

// An entry outranks a value from the environment Mjolnir started with, also
// when a Windows host reads the two spellings as one name and the inherited
// one sorts last. An entry without a value is reported, never replaced.
func TestAnEntryOutranksAnInheritedValueByTheNameRulesOfTheHost(t *testing.T) {
	const name = "my_provider_key"
	resolver := SecretResolverFixed(map[string]string{name: "inherited"}, nil)
	for _, test := range []struct {
		entry          EnvironmentValue
		windows, posix string
	}{
		{EnvironmentValueLiteral{Value: "entry"}, "entry", "inherited"},
		{EnvironmentValueLiteral{Value: ""}, "", "inherited"},
		{EnvironmentValueFromSecret{Value: "absent"}, "", "inherited"},
	} {
		environment := WithSecretResolver(resolver, func() Environment {
			environment := EnvironmentFromSources(map[string]EnvironmentValue{"MY_PROVIDER_KEY": test.entry})
			environment.inherit(name)
			return environment
		})
		for host, want := range map[SshHostOs]string{SshHostOsWindows: test.windows, SshHostOsPosix: test.posix} {
			if got, _ := environment.Get(name, host); got != want {
				t.Errorf("%q, entry %v: the harness reads %q, want %q", host, test.entry, got, want)
			}
		}
	}
}

// DSH's own files are read when the profile loads, before its host is known,
// so a problem with them must not settle whether the profile's entry is a key.
func TestADshHomeWithoutAKeyIsReportedOnlyWhereNoEntrySuppliesOne(t *testing.T) {
	home := t.TempDir()
	// A directory in the file's place cannot be read on any system.
	if err := os.Mkdir(filepath.Join(home, dshCredentialsFile), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		entries        map[string]string
		windows, posix bool
	}{
		{map[string]string{"DeepSeek_Api_Key": "entry"}, true, false},
		// The spelling that sorts last is the one a Windows host reads.
		{map[string]string{"DEEPSEEK_API_KEY": "entry", "deepseek_api_key": " "}, false, true},
	} {
		profile := WithSecretResolver(SecretResolverFixed(map[string]string{}, nil), func() HarnessProfile {
			profile := NewHarnessProfile(HarnessKindDsh, home)
			profile.Environment = EnvironmentFromMap(test.entries)
			profile.InheritProviderKey()
			return profile
		})
		for host, ready := range map[SshHostOs]bool{SshHostOsWindows: test.windows, SshHostOsPosix: test.posix} {
			err := profile.EnsureReadyAt("dsh", ProfileOnlySite(host))
			if ready && err != nil {
				t.Errorf("%q, %v: %v", host, test.entries, err)
			}
			if !ready && (err == nil || !strings.Contains(strings.Join(ErrorChain(err), ": "), dshCredentialsFile)) {
				t.Errorf("%q, %v: the unreadable file is not the reason: %v", host, test.entries, err)
			}
		}
	}
	// The key may come from the target's environment instead, as its own
	// system reads the name.
	profile := WithSecretResolver(SecretResolverFixed(map[string]string{}, nil), func() HarnessProfile {
		profile := NewHarnessProfile(HarnessKindDsh, home)
		profile.InheritProviderKey()
		return profile
	})
	target := map[string]string{"Deepseek_Api_Key": "target"}
	if err := profile.EnsureReadyAt("dsh", LaunchSite{OS: SshHostOsWindows, Environment: target}); err != nil {
		t.Errorf("a Windows target's key: %v", err)
	}
	if err := profile.EnsureReadyAt("dsh", LaunchSite{OS: SshHostOsPosix, Environment: target}); err == nil {
		t.Error("a POSIX target does not read that name, but the profile is ready")
	}
}
