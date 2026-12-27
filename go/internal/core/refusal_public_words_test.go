package core

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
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

	patchHome := filepath.Join(dir, "patch-home")
	patchPath := filepath.Join(patchHome, "profiles/sdk/cordis.patch.yml")
	write(patchPath, "- id: llm\n  config: {model: @preset/example}\n")
	patched := NewHarnessProfile(HarnessKindDsh, patchHome)
	patched.Environment = EnvironmentFromMap(map[string]string{"DEEPSEEK_API_KEY": "sk-dummy"})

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
		{"target", target.EnsureReady("box"), []string{secrets, "from_secret"}, []string{"found no value for TOKEN"}},
		{"dsh key", profileRefusal(dsh), []string{dshHome}, []string{"DSH authenticates with DEEPSEEK_API_KEY, which is found neither in DSH's own credentials (.credentials.yaml)"}},
		{"codex config", profileRefusal(codex), []string{codexHome, "sk-test"}, []string{"Codex configuration in config.toml cannot be read"}},
		{"dsh patch", profileRefusal(patched), []string{patchPath}, []string{"cordis.patch.yml is not valid YAML at line 2, column"}},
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
	}
}
