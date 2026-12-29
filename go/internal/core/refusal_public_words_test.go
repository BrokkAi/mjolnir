package core

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// A target or profile that cannot start a session is refused with words a
// lifecycle failure notice publishes to every reader of the conversation, so
// they name no host path, no secret and no raw error text; the reason, paths
// included, stays in the error chain for the daemon log and `mj trace`.
func TestTargetAndProfileRefusalsKeepHostDetailInTheirCause(t *testing.T) {
	dir := t.TempDir()
	// DSH profiles inherit AGENTS.md from DSH's default home, so it is the
	// test's own, empty until the inherited case writes it.
	userHome := filepath.Join(dir, "user-home")
	t.Setenv("HOME", userHome)
	t.Setenv("USERPROFILE", userHome)
	t.Setenv("XDG_CONFIG_HOME", "")
	site := ProfileOnlySite(SshHostOsPosix)
	write := func(path, text string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	profileRefusal := func(profile HarnessProfile) error {
		t.Helper()
		reason, refused := profile.RefusalAt("p", site)
		if !refused {
			t.Fatal("not refused")
		}
		return ProfileRefusal("p", reason)
	}

	secrets := SecretsPathBeside(filepath.Join(dir, "config.toml"))
	environment := WithSecretResolver(SecretResolverBeside(filepath.Join(dir, "config.toml")), func() Environment {
		environment, err := readEnvironmentTOML("\"/private/typed-key\" = { from_secret = \"ABSENT\" }")
		if err != nil {
			t.Fatal(err)
		}
		return environment
	})
	target := TargetTemplateLocalPodman{ContainerTemplate: ContainerTemplate{Environment: environment}}

	dshHome := filepath.Join(dir, "dsh-home")
	write(filepath.Join(dshHome, "unused"), "")
	dsh := WithSecretResolver(SecretResolverFixed(map[string]string{}, nil), func() HarnessProfile {
		profile := NewHarnessProfile(HarnessKindDsh, dshHome)
		profile.InheritProviderKey()
		return profile
	})

	// Signed in to a DeepSeek account, which is no key, and the entry for the
	// key names a secret that is not defined: the words say a secret is missing.
	grantHome := filepath.Join(dir, "grant-home")
	configTestWritePrivate(t, filepath.Join(grantHome, dshCredentialsFile), "version: 1\nrecords:\n  deepseek-account-platform/default:\n    kind: grant\n    payload:\n      version: 1\n      token: account-token\n      issuer: https://platform.deepseek.com\n")
	grant := WithSecretResolver(SecretResolverFixed(map[string]string{}, nil), func() HarnessProfile {
		profile := NewHarnessProfile(HarnessKindDsh, grantHome)
		environment, err := readEnvironmentTOML("DEEPSEEK_API_KEY = { from_secret = \"DEEPSEEK_SECRET\" }")
		if err != nil {
			t.Fatal(err)
		}
		profile.Environment = environment
		profile.InheritProviderKey()
		return profile
	})

	// A syntax error quotes the line it stopped at, which holds a key.
	codexHome := filepath.Join(dir, "codex-home")
	write(filepath.Join(codexHome, "config.toml"), "model_provider = 'proxy'\n[model_providers.proxy]\nexperimental_bearer_token = \"sk-test\n")
	codex := NewHarnessProfile(HarnessKindCodex, codexHome)
	// A configuration that reads but names a provider without a base URL.
	providerHome := filepath.Join(dir, "provider-home")
	write(filepath.Join(providerHome, "config.toml"), "model_provider = 'proxy'\n[model_providers.proxy]\nname = 'proxy'\n")
	provider := NewHarnessProfile(HarnessKindCodex, providerHome)

	// Each value Mjolnir finds no value for says what to do from what the
	// table knows of it: the variable or the secret, or `mj doctor`.
	referring := func(entry string) HarnessProfile {
		return WithSecretResolver(SecretResolverFixed(map[string]string{}, nil), func() HarnessProfile {
			profile := NewHarnessProfile(HarnessKindClaude, filepath.Join(dir, "claude-home"))
			environment, err := readEnvironmentTOML("\"/private/typed-key\" = " + entry)
			if err != nil {
				t.Fatal(err)
			}
			profile.Environment = environment
			return profile
		})
	}
	fromEnv := referring(`{ from_env = "ABSENT_VARIABLE" }`)
	vibeHome := filepath.Join(dir, "vibe-home")
	// A directory in the stored key's place cannot be read.
	if err := os.MkdirAll(VibeSignInKeyPath(vibeHome), 0o755); err != nil {
		t.Fatal(err)
	}
	vibe := WithSecretResolver(SecretResolverFixed(map[string]string{}, nil), func() HarnessProfile {
		profile := NewHarnessProfile(HarnessKindVibe, vibeHome)
		profile.InheritProviderKey()
		return profile
	})
	unreadableDshHome := filepath.Join(dir, "unreadable-dsh-home")
	if err := os.MkdirAll(filepath.Join(unreadableDshHome, dshCredentialsFile), 0o755); err != nil {
		t.Fatal(err)
	}
	dshProfile := func(home string) HarnessProfile {
		return WithSecretResolver(SecretResolverFixed(map[string]string{}, nil), func() HarnessProfile {
			profile := NewHarnessProfile(HarnessKindDsh, home)
			profile.InheritProviderKey()
			return profile
		})
	}
	unreadableDsh := dshProfile(unreadableDshHome)
	// Signed in to a DeepSeek account, which dsh-acp cannot use, with no key.
	signedInHome := filepath.Join(dir, "signed-in-home")
	signedInCredentials := filepath.Join(signedInHome, dshCredentialsFile)
	configTestWritePrivate(t, signedInCredentials, "version: 1\nrecords:\n  deepseek-account-platform/default:\n    kind: grant\n    payload:\n      version: 1\n      token: account-token\n      issuer: https://platform.deepseek.com\n")
	signedIn := dshProfile(signedInHome)
	// The same, and a directory in the place of DSH's `.env`.
	signedInDotenvHome := filepath.Join(dir, "signed-in-dotenv-home")
	configTestWritePrivate(t, filepath.Join(signedInDotenvHome, dshCredentialsFile), "version: 1\nrecords:\n  deepseek-account-platform/default:\n    kind: grant\n")
	unreadableDotenv := filepath.Join(signedInDotenvHome, dshDotenvFile)
	if err := os.MkdirAll(unreadableDotenv, 0o755); err != nil {
		t.Fatal(err)
	}
	signedInDotenv := dshProfile(signedInDotenvHome)
	// A layout DSH does not load.
	invalidDshHome := filepath.Join(dir, "invalid-dsh-home")
	invalidCredentials := filepath.Join(invalidDshHome, dshCredentialsFile)
	configTestWritePrivate(t, invalidCredentials, "version: 2\nrefs:\n  DEEPSEEK_API_KEY: sk-in-a-newer-layout\n")
	invalidDsh := dshProfile(invalidDshHome)

	patchHome := filepath.Join(dir, "patch-home")
	patchPath := filepath.Join(patchHome, "profiles/sdk/cordis.patch.yml")
	write(patchPath, "- id: llm\n  config: {model: @preset/example}\n")
	patched := NewHarnessProfile(HarnessKindDsh, patchHome)
	patched.Environment = EnvironmentFromMap(map[string]string{"DEEPSEEK_API_KEY": "sk-dummy"})

	// The parser names an undefined alias, which is the file's own text.
	aliasHome := filepath.Join(dir, "alias-home")
	aliasPath := filepath.Join(aliasHome, "profiles/sdk/cordis.patch.yml")
	write(aliasPath, "- id: llm\n  config: *secret_alias\n")
	aliased := NewHarnessProfile(HarnessKindDsh, aliasHome)
	aliased.Environment = EnvironmentFromMap(map[string]string{"DEEPSEEK_API_KEY": "sk-dummy"})
	// DSH's own place holds an empty list, so the place older releases read
	// is the one checked, and the words say which.
	legacyHome := filepath.Join(dir, "legacy-home")
	write(filepath.Join(legacyHome, "profiles/sdk/cordis.patch.yml"), "[]\n")
	legacyPath := filepath.Join(legacyHome, "dsh-home/profiles/sdk/cordis.patch.yml")
	write(legacyPath, "- id: llm\n  config: {model: @preset/example}\n")
	legacy := NewHarnessProfile(HarnessKindDsh, legacyHome)
	legacy.Environment = EnvironmentFromMap(map[string]string{"DEEPSEEK_API_KEY": "sk-dummy"})

	tooLongHome := filepath.Join(dir, "too-long-home")
	instructions := filepath.Join(tooLongHome, "AGENTS.md")
	write(instructions, strings.Repeat("x", DshACPInstructionsLimit+1))
	tooLong := NewHarnessProfile(HarnessKindDsh, tooLongHome)
	tooLong.Environment = EnvironmentFromMap(map[string]string{"DEEPSEEK_API_KEY": "sk-dummy"})

	// Words the person acts on survive, in the sentence as it was.
	renamed := NewHarnessProfile(HarnessKindDsh, dshHome)
	renamed.Environment = EnvironmentFromMap(map[string]string{"deepseek_api_key": "sk-dummy"})
	unsignedCodex := NewHarnessProfile(HarnessKindCodex, filepath.Join(dir, "unsigned-codex"))

	type row struct {
		name string
		err  error
		// absent are in the cause and not in the words; words are in the words.
		absent, words []string
	}
	tests := []row{
		{"target secret", target.EnsureReady("box"), []string{secrets, "ABSENT", "/private/typed-key"}, []string{"box", "environment", "from_secret", "secrets.toml", MjCommand("doctor")}},
		{"target variable", TargetTemplateLocalPodman{ContainerTemplate: ContainerTemplate{Environment: fromEnv.Environment}}.EnsureReady("box"), []string{"/private/typed-key", "ABSENT_VARIABLE"}, []string{"box", "environment", "from_env", MjCommand("daemon restart")}},
		{"from_env", profileRefusal(fromEnv), []string{"ABSENT_VARIABLE", "/private/typed-key"}, []string{`profile "p"`, "environment", "from_env", MjCommand("daemon restart")}},
		// A reference is the person's own text, which can be a key pasted in
		// the wrong place: the words identify the field without quoting either name.
		{"token in from_env", profileRefusal(referring(`{ from_env = "ghp_0123456789abcdefABCDEF" }`)), []string{"ghp_0123456789abcdefABCDEF", "/private/typed-key"}, []string{"environment", "from_env", MjCommand("daemon restart")}},
		{"token in from_secret", profileRefusal(referring(`{ from_secret = "ghp_0123456789abcdefABCDEF" }`)), []string{"ghp_0123456789abcdefABCDEF", "/private/typed-key"}, []string{"environment", "from_secret", "secrets.toml", MjCommand("doctor")}},
		{"dashed from_env", profileRefusal(referring(`{ from_env = "SERVICE-TOKEN" }`)), []string{"SERVICE-TOKEN", "/private/typed-key"}, []string{"environment", "from_env", MjCommand("daemon restart")}},
		{"from_env with =", profileRefusal(referring(`{ from_env = "API_KEY=sk-secret" }`)), []string{"sk-secret", "/private/typed-key"}, []string{"environment", "from_env", MjCommand("daemon restart")}},
		{"from_secret with =", profileRefusal(referring(`{ from_secret = "KEY=sk-secret" }`)), []string{"sk-secret", "/private/typed-key"}, []string{"environment", "from_secret", "secrets.toml", MjCommand("doctor")}},
		{"from_secret with a space", profileRefusal(referring(`{ from_secret = "my secret" }`)), []string{"my secret", "/private/typed-key"}, []string{"environment", "from_secret", "secrets.toml", MjCommand("doctor")}},
		// Signing in again cannot replace a directory in the stored key's place.
		{"refused sign-in key", profileRefusal(vibe), []string{vibeHome}, []string{"the stored value for MISTRAL_API_KEY cannot be used; run `" + MjCommand("doctor") + "` to see why"}},
		// Each reason DSH's own files give no key gets its own step.
		{"unreadable dsh credentials", profileRefusal(unreadableDsh), []string{unreadableDshHome}, []string{`profile "p": DSH's .credentials.yaml in the profile's home cannot be read, so it gives no DEEPSEEK_API_KEY; run ` + "`" + MjCommand("doctor") + "` to see why"}},
		{"dsh signed in without a key", profileRefusal(signedIn), []string{signedInHome, "signed in to a DeepSeek account but holds no API key;"}, []string{`profile "p": DSH in the profile's home is signed in to a DeepSeek account but holds no API key for DEEPSEEK_API_KEY, and dsh-acp authenticates only with an API key; save one in DSH's Models settings, or export DEEPSEEK_API_KEY and run ` + "`" + MjCommand("daemon restart") + "`"}},
		{"dsh signed in, .env unreadable", profileRefusal(signedInDotenv), []string{unreadableDotenv, signedInDotenvHome}, []string{`profile "p": DSH's .env in the profile's home cannot be read, so it gives no DEEPSEEK_API_KEY; run ` + "`" + MjCommand("doctor") + "` to see why; DSH in the profile's home is signed in to a DeepSeek account but holds no API key for DEEPSEEK_API_KEY, and dsh-acp authenticates only with an API key; save one in DSH's Models settings, or export DEEPSEEK_API_KEY and run `" + MjCommand("daemon restart") + "`"}},
		{"invalid dsh credentials", profileRefusal(invalidDsh), []string{invalidCredentials, "layout version"}, []string{`profile "p": DSH's credentials file .credentials.yaml in the profile's home is not one DSH can load, so it gives no DEEPSEEK_API_KEY; run ` + "`" + MjCommand("doctor") + "` to see what to change"}},
		{"signed in and an undefined secret", profileRefusal(grant), []string{grantHome, "signed in to a DeepSeek account", "DEEPSEEK_SECRET"}, []string{"environment", "from_secret", "secrets.toml", MjCommand("doctor")}},
		{"dsh key", profileRefusal(dsh), []string{dshHome}, []string{"DSH authenticates with DEEPSEEK_API_KEY, which is found neither in DSH's own credentials (.credentials.yaml)"}},
		{"codex config", profileRefusal(codex), []string{codexHome, "sk-test"}, []string{"Codex configuration in config.toml cannot be used; run `" + MjCommand("doctor") + "` to see what to change"}},
		{"codex provider", profileRefusal(provider), []string{providerHome, "base_url"}, []string{"Codex configuration in config.toml cannot be used; run `" + MjCommand("doctor") + "` to see what to change"}},
		{"dsh patch", profileRefusal(patched), []string{patchPath}, []string{"DSH profile patch profiles/sdk/cordis.patch.yml is not valid YAML at line 2, column"}},
		{"dsh patch alias", profileRefusal(aliased), []string{aliasPath, "secret_alias"}, []string{"DSH profile patch profiles/sdk/cordis.patch.yml is not valid YAML at line 2, column"}},
		{"legacy dsh patch", profileRefusal(legacy), []string{legacyPath}, []string{"DSH profile patch dsh-home/profiles/sdk/cordis.patch.yml is not valid YAML at line 2, column"}},
		{"dsh instructions", profileRefusal(tooLong), []string{instructions}, []string{"the profile's AGENTS.md is 1048577 bytes", "Shorten the file by at least 1 byte"}},
		{"renamed key", profileRefusal(renamed), []string{"deepseek_api_key"}, []string{"[profiles.p.environment]", "capitalization", "DEEPSEEK_API_KEY"}},
		{"missing login", profileRefusal(unsignedCodex), nil, []string{"Codex login file auth.json is missing; run `" + MjCommand("login --profile p") + "`"}},
	}
	// DSH refuses a credentials file other users can read; Windows has no
	// such mode.
	if runtime.GOOS != "windows" {
		exposedHome := filepath.Join(dir, "exposed-home")
		exposedCredentials := filepath.Join(exposedHome, dshCredentialsFile)
		write(exposedCredentials, "version: 1\nrefs:\n  DEEPSEEK_API_KEY: sk-exposed\n")
		if err := os.Chmod(exposedCredentials, 0o644); err != nil {
			t.Fatal(err)
		}
		tests = append(tests, row{"dsh credentials others can read", profileRefusal(dshProfile(exposedHome)), []string{exposedCredentials, "readable by other users (mode 644)", "run `chmod 600 " + exposedCredentials + "`"}, []string{`profile "p": DSH refuses its credentials file .credentials.yaml in the profile's home, which other users can read, so it gives no DEEPSEEK_API_KEY; run ` + "`chmod 600 .credentials.yaml` in that home"}})
	}
	// The profile has no AGENTS.md and inherits DSH's own, which is too long:
	// the words say it is not the profile's file.
	inheritedPath := filepath.Join(userHome, HarnessKindDsh.DefaultHomeLeaf(), "AGENTS.md")
	write(inheritedPath, strings.Repeat("x", DshACPInstructionsLimit+1))
	inheriting := NewHarnessProfile(HarnessKindDsh, filepath.Join(dir, "inheriting-home"))
	inheriting.Environment = EnvironmentFromMap(map[string]string{"DEEPSEEK_API_KEY": "sk-dummy"})
	tests = append(tests, row{"inherited dsh instructions", profileRefusal(inheriting), []string{inheritedPath}, []string{"the AGENTS.md inherited from the default DSH home is 1048577 bytes"}})
	for _, test := range tests {
		refusal, ok := RefusalOf(test.err)
		if !ok {
			t.Fatalf("%s: not a refusal: %v", test.name, test.err)
		}
		words := refusal.Sentence().English()
		chain := strings.Join(ErrorChain(test.err), ": ")
		for _, text := range test.absent {
			if strings.Contains(words, text) {
				t.Errorf("%s: the public words name %s: %s", test.name, text, words)
			}
			if !strings.Contains(chain, text) {
				t.Errorf("%s: the cause lost %s: %s", test.name, text, chain)
			}
		}
		for _, text := range test.words {
			if !strings.Contains(words, text) {
				t.Errorf("%s: the public words lack %q: %s", test.name, text, words)
			}
		}
		if strings.Contains(words, dir) {
			t.Errorf("%s: the public words name a directory of the test: %s", test.name, words)
		}
		// Every reader's language words them, and no translation is missing.
		for _, language := range []l10n.Language{"fr", "es", "pt-BR"} {
			translated := refusal.Words().In(l10n.For(language))
			if translated == refusal.Words().English() || strings.Contains(translated, dir) {
				t.Errorf("%s: %s words: %s", test.name, language, translated)
			}
			for _, text := range test.absent {
				if strings.Contains(translated, text) {
					t.Errorf("%s: the %s words name %s: %s", test.name, language, text, translated)
				}
			}
		}
	}
}

func TestTargetRefusalsKeepInvalidIDsPrivateAndUseCurrentInstance(t *testing.T) {
	t.Setenv("MJ_INSTANCE", "-work")
	path := filepath.Join(t.TempDir(), "config.toml")
	configTestWrite(t, path, configTestVersionTenConfig)
	config := configTestLoad(t, path)

	_, err := config.EnsureTargetEnabled("aws")
	refusal, ok := RefusalOf(err)
	if !ok {
		t.Fatalf("legacy EC2 target did not return a refusal: %v", err)
	}
	french := refusal.Words().In(l10n.For("fr"))
	if !strings.Contains(french, "mj --instance=-work") {
		t.Errorf("French legacy EC2 advice omits the named instance: %s", french)
	}
	if !strings.Contains(french, "cibles EC2 par session") {
		t.Errorf("legacy EC2 refusal was not worded in French: %s", french)
	}

	for _, id := range []string{"not-configured", "/private/host/path"} {
		_, ensureErr := config.EnsureTargetEnabled(id)
		_, sessionErr := config.SessionTarget(nil, id, "linux")
		ensure, ok := RefusalOf(ensureErr)
		session, typed := RefusalOf(sessionErr)
		if !ok || !typed || !ensure.Equal(session) || ensure.Kind() != RefusalKindUnusable {
			t.Errorf("runtime %q: mismatched refusals: %v, %v", id, ensureErr, sessionErr)
		}
		if id == "not-configured" {
			continue
		}
		for _, err := range []error{ensureErr, sessionErr} {
			got, ok := RefusalOf(err)
			if !ok || got.Words().IsZero() || strings.Contains(got.MessageIn(l10n.For("fr")), id) {
				t.Errorf("expected a translated refusal without the path, got %v", err)
			}
			if !strings.Contains(strings.Join(ErrorChain(err), ": "), id) {
				t.Errorf("the diagnostic lost the invalid identifier: %v", err)
			}
		}
	}
}

func TestFromEnvRefusalsLocateMissingEntries(t *testing.T) {
	t.Setenv("MJ_INSTANCE", "-work")
	const one = `PRIVATE_B = { from_env = "MJ_TEST_Z" }`
	const several = `PRIVATE_E = { from_env = "MJ_TEST_C" }
PRIVATE_D = { from_env = "MJ_TEST_A" }
PRIVATE_0 = "hidden-literal"
PRIVATE_C = { from_env = "MJ_TEST_B" }
PRIVATE_1 = { from_secret = "MJ_TEST_SECRET" }
PRIVATE_A = { from_env = "MJ_TEST_Y" }
` + one
	for _, tc := range []struct {
		name, entries, positions string
	}{
		{"only", one, ""},
		{"single", several, "2"},
		{"multiple", several, "2, 4"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			process := map[string]string{"MJ_TEST_Y": "hidden-first", "MJ_TEST_C": "hidden-last"}
			missing := []string{"PRIVATE_B", "MJ_TEST_Z"}
			if tc.name == "multiple" {
				missing = append(missing, "PRIVATE_D", "MJ_TEST_A")
			} else {
				process["MJ_TEST_A"] = "hidden-fourth"
			}
			resolver := SecretResolverFixed(process, map[string]string{"MJ_TEST_SECRET": "hidden-secret"})
			e := WithSecretResolver(resolver, func() Environment {
				env, err := readEnvironmentTOML(tc.entries)
				if err != nil {
					t.Fatal(err)
				}
				return env
			})
			if tc.entries == several {
				e.supply("PRIVATE_C", "hidden-supplied", ValueOriginSignIn)
			}
			profile := NewHarnessProfile(HarnessKindClaude, t.TempDir())
			profile.Environment = e
			target := TargetTemplateLocalPodman{ContainerTemplate: ContainerTemplate{Environment: e}}
			for owner, err := range map[string]error{
				"profile": profile.EnsureReadyAt("p", ProfileOnlySite(SshHostOsPosix)),
				"target":  target.EnsureReady("box"),
			} {
				refusal, ok := RefusalOf(err)
				if !ok {
					t.Fatalf("%s: expected refusal, got %v", owner, err)
				}
				chain := strings.Join(ErrorChain(err), ": ")
				for _, detail := range missing {
					if !strings.Contains(chain, detail) {
						t.Errorf("%s: cause lost %s: %s", owner, detail, chain)
					}
				}
				for _, locale := range []struct {
					language     l10n.Language
					total, order string
				}{
					{"en", " of 5", "sorted by key"},
					{"fr", " sur 5", "par clé"},
					{"es", " de 5", "por clave"},
					{"pt-BR", " de 5", "por chave"},
				} {
					words := refusal.Words().In(l10n.For(locale.language))
					if strings.Contains(words, "PRIVATE_") || strings.Contains(words, "MJ_TEST_") || strings.Contains(words, "hidden-") {
						t.Errorf("%s: leaked environment detail: %s", owner, words)
					}
					if !strings.Contains(words, "from_env") || !strings.Contains(words, "environment") || strings.Count(words, MjCommand("daemon restart")) != 1 {
						t.Errorf("%s: expected one restart remedy: %s", owner, words)
					}
					if tc.positions == "" {
						if strings.Contains(words, locale.order) || strings.Contains(words, "1") {
							t.Errorf("%s: unnecessary locator: %s", owner, words)
						}
					} else if !strings.Contains(words, tc.positions+locale.total) || !strings.Contains(words, locale.order) {
						t.Errorf("%s (%s): want %q and %q in %s", owner, locale.language, tc.positions+locale.total, locale.order, words)
					}
				}
			}
		})
	}
}
