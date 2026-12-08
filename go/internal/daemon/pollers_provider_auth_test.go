// Port of the inline test module of mj-daemon/src/pollers/provider_auth.rs.

package daemon

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// profileFromJSON is `serde_json::from_value::<HarnessProfile>(..).unwrap()`.
func profileFromJSON(t *testing.T, value map[string]any) core.HarnessProfile {
	t.Helper()
	text, err := json.Marshal(value)
	requireNoError(t, err)
	var profile core.HarnessProfile
	requireNoError(t, json.Unmarshal(text, &profile))
	return profile
}

func TestSharedHomesParseOnceAndProviderEditsChangeLoginFileSync(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, "config.toml")
	config := core.DefaultConfig()
	profile := profileFromJSON(t, map[string]any{"kind": "codex", "home": home})
	config.Profiles["first"] = profile
	config.Profiles["second"] = profile
	var cache providerAuthCache
	if !cache.refresh(&config) {
		t.Fatal("the first refresh publishes the schemes")
	}
	if cache.schemes["first"] {
		t.Fatal("a home without a config skips the login file sync")
	}
	if cache.parses != 0 {
		t.Fatalf("parses = %d, want 0", cache.parses)
	}
	requireNoError(t, os.WriteFile(path, []byte(strings.Repeat("# native login\n", 10_000)), 0o666))
	if cache.refresh(&config) {
		t.Fatal("a native login config changes nothing")
	}
	for range 50 {
		if cache.refresh(&config) {
			t.Fatal("an unchanged config changes something")
		}
	}
	if cache.parses != 1 {
		t.Fatalf("unchanged bytes and shared homes must not be parsed again: parses = %d, want 1", cache.parses)
	}
	requireNoError(t, os.WriteFile(path, []byte(`model_provider = "custom"
[model_providers.custom]
base_url = "https://example.test/v1"
wire_api = "responses"
env_key = "FIXTURE_KEY"
`), 0o666))
	if !cache.refresh(&config) {
		t.Fatal("a provider edit changes the schemes")
	}
	for id, api := range cache.schemes {
		if !api {
			t.Fatalf("%s does not skip the login file sync", id)
		}
	}
	if cache.parses != 2 {
		t.Fatalf("parses = %d, want 2", cache.parses)
	}
	requireNoError(t, os.WriteFile(path, []byte("invalid = ["), 0o666))
	if !cache.refresh(&config) {
		t.Fatal("a malformed provider changes the schemes")
	}
	if len(cache.schemes) != 0 {
		t.Fatalf("schemes = %v, want none", cache.schemes)
	}
	if cache.refresh(&config) {
		t.Fatal("an unchanged malformed provider changes something")
	}
	if cache.parses != 3 {
		t.Fatalf("a reported malformed file is retried when its bytes change: parses = %d, want 3", cache.parses)
	}
	requireNoError(t, os.Remove(path))
	if !cache.refresh(&config) {
		t.Fatal("a removed config changes the schemes")
	}
	for id, api := range cache.schemes {
		if api {
			t.Fatalf("%s skips the login file sync", id)
		}
	}
	requireNoError(t, os.WriteFile(path, []byte("model = \"global.openai.gpt-6-luna\"\n"+
		"model_provider = \"amazon-bedrock-runtime\"\n"+
		"[model_providers.amazon-bedrock-runtime.aws]\n"+
		"region = \"us-east-1\"\n"), 0o666))
	if !cache.refresh(&config) {
		t.Fatal("a Bedrock provider changes the schemes")
	}
	for id, skipSync := range cache.schemes {
		if !skipSync {
			t.Fatalf("%s does not skip the login file sync", id)
		}
	}
	if cache.parses != 4 {
		t.Fatalf("parses = %d, want 4", cache.parses)
	}
	// A missing overlay is cached as a failure, so it is reported once
	// rather than on every refresh, and picked up when the file appears.
	overlay := profileFromJSON(t, map[string]any{"kind": "codex", "home": home, "codex_profile": "ds"})
	config.Profiles["third"] = overlay
	if cache.refresh(&config) {
		t.Fatal("a missing overlay changes the schemes")
	}
	if _, found := cache.schemes["third"]; found {
		t.Fatal("a missing overlay has a scheme")
	}
	source := configSource{home: home, hasOverlay: true, overlay: "ds"}
	if entry, found := cache.files[source]; !found || entry.scheme != nil {
		t.Fatal("the failure stays cached")
	}
	if cache.refresh(&config) {
		t.Fatal("an unchanged missing overlay changes something")
	}
	if cache.parses != 4 {
		t.Fatalf("an unchanged missing overlay is not retried: parses = %d, want 4", cache.parses)
	}
	requireNoError(t, os.WriteFile(filepath.Join(home, "ds.config.toml"), []byte("model_provider = \"custom\"\n"+
		"[model_providers.custom]\n"+
		"base_url = \"https://example.test/v1\"\n"+
		"wire_api = \"responses\"\n"+
		"env_key = \"FIXTURE_KEY\"\n"), 0o666))
	if !cache.refresh(&config) {
		t.Fatal("the appearing overlay changes the schemes")
	}
	if !cache.schemes["third"] {
		t.Fatal("the overlay's provider skips the login file sync")
	}
	if cache.parses != 5 {
		t.Fatalf("parses = %d, want 5", cache.parses)
	}
	config.Profiles = map[string]core.HarnessProfile{}
	if !cache.refresh(&config) {
		t.Fatal("removing every profile changes the schemes")
	}
	if len(cache.files) != 0 {
		t.Fatalf("files = %v, want none", cache.files)
	}
}

// Hard-won: #1322: the cache never skipped a non-Codex profile, so the poller pulled an OpenCode session's staged logins into the profile home.
func TestEveryHarnessSkipsLoginFileSyncExactlyAsItsAuthSchemeSays(t *testing.T) {
	home := t.TempDir()
	config := core.DefaultConfig()
	for _, kind := range core.HarnessKindAll {
		config.Profiles[kind.ID()] = profileFromJSON(t, map[string]any{
			"kind": kind, "home": filepath.Join(home, kind.ID()),
		})
	}
	config.Profiles["bedrock"] = profileFromJSON(t, map[string]any{
		"kind": "claude", "home": filepath.Join(home, "bedrock"),
		"environment": map[string]any{"CLAUDE_CODE_USE_BEDROCK": "1"},
	})

	var cache providerAuthCache
	if !cache.refresh(&config) {
		t.Fatal("the first refresh publishes the schemes")
	}

	for id, profile := range config.Profiles {
		if got, want := cache.schemes[id], !profile.AuthScheme().SyncsLogin(); got != want {
			t.Fatalf("%s: skips login file sync = %v, want %v", id, got, want)
		}
	}
	if cache.schemes["opencode"] {
		t.Fatal("OpenCode's logins are pushed from its database")
	}
}

func TestAnInlineKeyProviderSkipsLoginFileSyncLikeItsAuthScheme(t *testing.T) {
	// Hard-won: 4b4e1e27c: an inline-`experimental_bearer_token` provider
	// kept syncing the login file, so the daemon read the staged
	// `config.toml` as if it were `auth.json` and reported it as an
	// unusable credential file.
	home := t.TempDir()
	requireNoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte("model = \"deepseek-flash\"\n"+
		"model_provider = \"deepseek\"\n"+
		"[model_providers.deepseek]\n"+
		"base_url = \"https://api.deepseek.com/v1\"\n"+
		"experimental_bearer_token = \"inline-deepseek-key\"\n"+
		"wire_api = \"responses\"\n"), 0o666))
	config := core.DefaultConfig()
	profile := profileFromJSON(t, map[string]any{"kind": "codex", "home": home})
	config.Profiles["codex"] = profile

	var cache providerAuthCache
	if !cache.refresh(&config) {
		t.Fatal("the first refresh publishes the schemes")
	}
	if !cache.schemes["codex"] {
		t.Fatal("an inline-key provider has no Codex login file to converge")
	}
	if got, want := cache.schemes["codex"], !profile.AuthScheme().SyncsLogin(); got != want {
		t.Fatalf("the cached skip must agree with the profile's own auth scheme: %v, want %v", got, want)
	}
}
