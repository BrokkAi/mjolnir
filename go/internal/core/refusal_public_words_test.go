package core

import (
	"os"
	"path/filepath"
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
		environment, err := readEnvironmentTOML("TOKEN = { from_secret = \"ABSENT\" }")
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

	// A syntax error quotes the line it stopped at, which holds a key.
	codexHome := filepath.Join(dir, "codex-home")
	write(filepath.Join(codexHome, "config.toml"), "model_provider = 'proxy'\n[model_providers.proxy]\nexperimental_bearer_token = \"sk-test\n")
	codex := NewHarnessProfile(HarnessKindCodex, codexHome)

	// Each value Mjolnir finds no value for says what to do from what the
	// table knows of it: the variable, the secret, the stored sign-in key.
	fromEnv := WithSecretResolver(SecretResolverFixed(map[string]string{}, nil), func() HarnessProfile {
		profile := NewHarnessProfile(HarnessKindClaude, filepath.Join(dir, "claude-home"))
		environment, err := readEnvironmentTOML("TOKEN = { from_env = \"ABSENT_VARIABLE\" }")
		if err != nil {
			t.Fatal(err)
		}
		profile.Environment = environment
		return profile
	})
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
	unreadableDsh := WithSecretResolver(SecretResolverFixed(map[string]string{}, nil), func() HarnessProfile {
		profile := NewHarnessProfile(HarnessKindDsh, unreadableDshHome)
		profile.InheritProviderKey()
		return profile
	})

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

	for _, test := range []struct {
		name string
		err  error
		// absent are in the cause and not in the words; words are in the words.
		absent, words []string
	}{
		{"target secret", target.EnsureReady("box"), []string{secrets, "from_secret"}, []string{"TOKEN needs the secret ABSENT; add it to secrets.toml, or run `" + MjCommand("doctor") + "` if that file cannot be read"}},
		{"from_env", profileRefusal(fromEnv), []string{"from_env"}, []string{"TOKEN needs ABSENT_VARIABLE set in the environment Mjolnir starts with; set it and run `" + MjCommand("daemon restart") + "`"}},
		{"refused sign-in key", profileRefusal(vibe), []string{vibeHome}, []string{"the stored sign-in key for MISTRAL_API_KEY cannot be used; run `" + MjCommand("login --profile p") + "` to sign in again"}},
		{"unsupplied dsh key", profileRefusal(unreadableDsh), []string{unreadableDshHome}, []string{"no value is available for DEEPSEEK_API_KEY; run `" + MjCommand("doctor") + "` to see why"}},
		{"dsh key", profileRefusal(dsh), []string{dshHome}, []string{"DSH authenticates with DEEPSEEK_API_KEY, which is found neither in DSH's own credentials (.credentials.yaml)"}},
		{"codex config", profileRefusal(codex), []string{codexHome, "sk-test"}, []string{"Codex configuration in config.toml cannot be read"}},
		{"dsh patch", profileRefusal(patched), []string{patchPath}, []string{"DSH profile patch profiles/sdk/cordis.patch.yml is not valid YAML at line 2, column"}},
		{"dsh patch alias", profileRefusal(aliased), []string{aliasPath, "secret_alias"}, []string{"DSH profile patch profiles/sdk/cordis.patch.yml is not valid YAML at line 2, column"}},
		{"legacy dsh patch", profileRefusal(legacy), []string{legacyPath}, []string{"DSH profile patch dsh-home/profiles/sdk/cordis.patch.yml is not valid YAML at line 2, column"}},
		{"dsh instructions", profileRefusal(tooLong), []string{instructions}, []string{"AGENTS.md is 1048577 bytes", "Shorten the file by at least 1 byte"}},
		{"renamed key", profileRefusal(renamed), nil, []string{"In [profiles.p.environment], rename deepseek_api_key to DEEPSEEK_API_KEY so the harness can read it"}},
		{"missing login", profileRefusal(unsignedCodex), nil, []string{"Codex login file auth.json is missing; run `" + MjCommand("login --profile p") + "`"}},
	} {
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
		}
	}
}
