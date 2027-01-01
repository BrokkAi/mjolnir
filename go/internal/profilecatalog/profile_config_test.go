// Port of the tests in mj-profile-catalog/src/profile_config.rs.

package profilecatalog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/BrokkAi/acp-go/schema"

	"github.com/BrokkAi/mjolnir/go/internal/accounts"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

// The probe runs locally, even for a profile also used by remote sessions.
// Stop at an HTTP error so the test needs no installed harness.
func TestCodexProfileDiscoveryFetchesTheCatalogLocally(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" || r.Header.Get("Authorization") != "Bearer discovery-key" {
			t.Error("unexpected catalog request")
		}
		requests.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()
	profile := core.NewHarnessProfile(core.HarnessKindCodex, t.TempDir())
	profile.Environment = core.EnvironmentFromMap(map[string]string{"PROVIDER_KEY": "discovery-key", "CODEX_CA_CERTIFICATE": "./session-only.pem"})
	config := fmt.Sprintf(`model_provider = "example"
[model_providers.example]
base_url = "%s/v1"
env_key = "PROVIDER_KEY"
wire_api = "responses"
`, server.URL)
	if err := os.WriteFile(filepath.Join(profile.Home, "config.toml"), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := probeProfile(t.Name(), &profile, nil, &atomic.Bool{})
	if requests.Load() != 1 || err == nil || !strings.Contains(err.Error(), "503") {
		t.Fatalf("local requests=%d, probe error=%v", requests.Load(), err)
	}
}

// resolveCached is the `#[cfg(test)]` wrapper of resolveCachedDiscovery:
// serve current cached choices, or probe. An out-of-date entry is still
// served when the probe fails, so an offline or signed-out provider keeps
// its last known choices instead of losing them. Production discovery uses
// resolveCachedDiscovery, which also reports whether the harness ran; this
// wrapper remains for its unit tests.
func resolveCached(refresh bool, current func(choices *core.ProfileConfig) bool, load func() (*core.ProfileConfig, error), probe func() (core.ProfileConfig, error), save func(choices *core.ProfileConfig) error) (core.ProfileConfig, error) {
	discovery, err := resolveCachedDiscovery(refresh, current, load, probe, save)
	if err != nil {
		return core.ProfileConfig{}, err
	}
	return discovery.Choices, nil
}

func configStringPointer(value string) *string { return &value }

// configChoice is the tests' `choice` closure: a choice named by its value.
func configChoice(value string) core.SessionConfigChoice {
	return core.SessionConfigChoice{Value: value, Name: value}
}

func configChoiceValues(choices any) []string {
	var values []string
	switch choices := choices.(type) {
	case []core.SessionConfigChoice:
		for _, choice := range choices {
			values = append(values, choice.Value)
		}
	case []core.ModelOption:
		for _, choice := range choices {
			values = append(values, choice.Value)
		}
	default:
		panic("unknown choice list")
	}
	return values
}

func configSessionChoices(choices []core.ModelOption) []core.SessionConfigChoice {
	models := make([]core.SessionConfigChoice, 0, len(choices))
	for _, choice := range choices {
		models = append(models, choice.SessionConfigChoice)
	}
	return models
}

// configRefusal is Rust's `Refusal::of(&error).unwrap()`.
func configRefusal(t *testing.T, err error) core.Refusal {
	t.Helper()
	refusal, ok := core.RefusalOf(err)
	if !ok {
		t.Fatalf("not a refusal: %v", err)
	}
	return refusal
}

// configRefusalCode is `Refusal::of(&error).unwrap().code()`.
func configRefusalCode(t *testing.T, err error) (string, bool) {
	t.Helper()
	return configRefusal(t, err).Code()
}

// configProfile is the profile the tests build as `HarnessProfile { enabled:
// true, environment: Default::default(), ..., ..HarnessProfile::new(kind,
// home) }`: every optional setting stated unset.
func configProfile(kind core.HarnessKind, home string) core.HarnessProfile {
	profile := core.NewHarnessProfile(kind, home)
	profile.Enabled = true
	profile.Environment = core.Environment{}
	profile.ContextWindowBytes = nil
	profile.GuardianReviewModel = nil
	profile.CodexProfile = nil
	profile.LegacyMuseAutoReview = nil
	profile.LoadBalancingMayConsumeCredits = false
	profile.ClaudePermissionMode = nil
	profile.MjolnirGuardian = true
	profile.AWS = nil
	profile.Models = nil
	profile.LegacySubagents = nil
	return profile
}

// configMjolnirPolicy is `SubagentPolicy::Mjolnir { orchestrators: false,
// straightforward, subtle }`.
func configMjolnirPolicy(straightforward *core.SubagentChoice, subtle *core.SubagentChoice) *core.SubagentPolicy {
	return &core.SubagentPolicy{
		Mode:            core.SubagentPolicyMjolnir,
		Orchestrators:   false,
		Straightforward: straightforward,
		Subtle:          subtle,
	}
}

// Hard-won: #1534 review: a first-listed older alias hid the newer profile during admission.
// Hard-won: a35beec20: Move hid an offered model after probing its effort.
func TestSubagentOptionsPreserveVersionsSharingTheSameLaunchAlias(t *testing.T) {
	config := TestConfig([]ProfileCandidate{
		{ID: "a-stale", Kind: core.HarnessKindClaude},
		{ID: "newer", Kind: core.HarnessKindClaude},
	})
	// The fixture is mj-core's tests/fixtures/claude-antigravity-models.json,
	// which core's Go tests carry byte for byte.
	data, err := os.ReadFile(filepath.Join("..", "core", "testdata", "profile_capabilities", "claude-antigravity-models.json"))
	if err != nil {
		t.Fatal(err)
	}
	var recorded map[string][]core.SessionConfigChoice
	if err := json.Unmarshal(data, &recorded); err != nil {
		t.Fatal(err)
	}
	type call struct {
		id    string
		model *string
	}
	var mu sync.Mutex
	calls := []call{}
	options, err := SubagentOptionsWith(context.Background(), &config, "newer", ModelSelectionKey{Model: "claude-sonnet-5-5"},
		func(_ context.Context, id string, model *string) (core.ProfileConfig, error) {
			mu.Lock()
			calls = append(calls, call{id: id, model: model})
			mu.Unlock()
			models := slices.Clone(recorded["claude"])
			if id == "a-stale" {
				models[1].Name = "Sonnet 5"
			}
			effort := core.SessionConfigChoice{Value: "high", Name: "High"}
			selected := model != nil
			if model != nil {
				if id != "newer" || *model != "sonnet" {
					t.Errorf("selected-model probe (%q, %q), want (\"newer\", \"sonnet\")", id, *model)
				}
				// A selected-model probe may return just the settings it
				// discovered after selection, without the default list.
				models = []core.SessionConfigChoice{}
			}
			current := model
			if current == nil {
				current = configStringPointer("opus")
			}
			efforts := []core.SessionConfigChoice{}
			if selected {
				efforts = []core.SessionConfigChoice{effort}
			}
			return core.ProfileConfig{Model: current, Models: models, Efforts: efforts, ObservedAt: 0}, nil
		})
	if err != nil {
		t.Fatal(err)
	}
	if err := options.Validate(&core.SubagentChoice{Model: "claude-sonnet-5-5", Effort: configStringPointer("high")}); err != nil {
		t.Fatal(err)
	}
	if got := core.ModelID(configSessionChoices(options.Models), "sonnet"); got != "claude-sonnet-5-5" {
		t.Fatalf("model id %q, want claude-sonnet-5-5", got)
	}
	selected := 0
	for _, call := range calls {
		if call.model != nil {
			selected++
		}
	}
	if selected != 1 {
		t.Fatalf("%d selected-model probes, want 1", selected)
	}
}

// A profile's `models` list hides a model from delegation as well as from
// pickers: session creation must not accept a sub-agent model that later
// selection cannot find.
func TestSubagentOptionsOfferOnlyModelsTheProfileListAllows(t *testing.T) {
	config := TestConfig([]ProfileCandidate{{ID: "gateway", Kind: core.HarnessKindCodex}})
	gateway := config.Profiles["gateway"]
	gateway.Models = []string{"allowed"}
	config.Profiles["gateway"] = gateway
	probe := func(_ context.Context, _ string, model *string) (core.ProfileConfig, error) {
		current := "default"
		if model != nil {
			current = *model
		}
		return core.ProfileConfig{
			Model:      &current,
			Models:     []core.SessionConfigChoice{configChoice("default"), configChoice("allowed"), configChoice("hidden")},
			Efforts:    []core.SessionConfigChoice{configChoice("high")},
			ObservedAt: 0,
		}, nil
	}

	hidden, err := SubagentOptionsWith(context.Background(), &config, "gateway", ModelSelectionKey{Model: "hidden"}, probe)
	if err != nil {
		t.Fatal(err)
	}
	if got := configChoiceValues(hidden.Models); !slices.Equal(got, []string{"default", "allowed"}) {
		t.Fatalf("models %v, want [default allowed]", got)
	}
	if len(hidden.Efforts) != 0 {
		t.Fatal("a hidden model offers no efforts")
	}

	allowed, err := SubagentOptionsWith(context.Background(), &config, "gateway", ModelSelectionKey{Model: "allowed"}, probe)
	if err != nil {
		t.Fatal(err)
	}
	if got := configChoiceValues(allowed.Models); !slices.Equal(got, []string{"default", "allowed"}) {
		t.Fatalf("models %v, want [default allowed]", got)
	}
	if len(allowed.Efforts) != 1 {
		t.Fatalf("efforts %v, want one", allowed.Efforts)
	}
}

// Rust: #[ignore = "requires MJ_ANTIGRAVITY_TEST_HOME with a copied Google
// login and MJ_WORKER_BINARY pointing to the current mj-worker build"].
func TestLiveAntigravityProfileDiscoveryReadsBaseModelsAndEfforts(t *testing.T) {
	if os.Getenv(targets.IncludeIgnoredEnv) != "1" {
		t.Skip("requires MJ_ANTIGRAVITY_TEST_HOME with a copied Google login and MJ_WORKER_BINARY pointing to the current mj-worker build")
	}
	home, ok := os.LookupEnv("MJ_ANTIGRAVITY_TEST_HOME")
	if !ok {
		t.Fatal("set copied Google login home")
	}
	t.Setenv("MJ_DATA_DIR", t.TempDir())
	profile := core.NewHarnessProfile(core.HarnessKindAntigravity, home)
	choices, err := probeProfile("antigravity-discovery-test", &profile, nil, new(atomic.Bool))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(configChoiceValues(choices.Models), "gemini-3.8-flash") {
		t.Fatalf("models %v lack gemini-3.8-flash", configChoiceValues(choices.Models))
	}
	if !slices.Contains(configChoiceValues(choices.Efforts), "low") {
		t.Fatalf("efforts %v lack low", configChoiceValues(choices.Efforts))
	}
	if slices.Contains(configChoiceValues(choices.Models), "gemini-4-carbon-high") {
		t.Fatalf("models %v offer gemini-4-carbon-high", configChoiceValues(choices.Models))
	}
}

// Hard-won: #1284: discovery staged Muse credentials outside its XDG home.
//
// Rust: #[ignore = "requires MJ_MUSE_TEST_HOME with a Muse login and
// MJ_WORKER_BINARY pointing to the current mj-worker build; discovers models
// without a provider turn"].
func TestLiveMuseProfileDiscoveryReadsStagedLoginAndCatalog(t *testing.T) {
	if os.Getenv(targets.IncludeIgnoredEnv) != "1" {
		t.Skip("requires MJ_MUSE_TEST_HOME with a Muse login and MJ_WORKER_BINARY pointing to the current mj-worker build; discovers models without a provider turn")
	}
	account, ok := os.LookupEnv("MJ_MUSE_TEST_HOME")
	if !ok {
		t.Fatal("set authenticated Muse home")
	}
	isolated := t.TempDir()
	home := filepath.Join(isolated, "muse")
	if err := os.Mkdir(home, 0o777); err != nil {
		t.Fatal(err)
	}
	// Rust's std::fs::copy: the contents and the permission bits.
	source := filepath.Join(account, "auth.json")
	login, err := os.ReadFile(source)
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(source)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "auth.json"), login, info.Mode().Perm()); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "settings.json"),
		[]byte(`{"schema_version":1,"provider":"meta","model":"muse-spark-1.3"}`), 0o666); err != nil {
		t.Fatal(err)
	}
	// The source home is isolated too: refreshing a staged login must
	// never change the person's own credentials or session data.
	credentials, err := os.ReadFile(filepath.Join(home, "auth.json"))
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("MJ_DATA_DIR", t.TempDir())
	profile := core.NewHarnessProfile(core.HarnessKindMuse, home)
	profile.LegacySubagents = nil
	choices, err := probeProfile("muse-discovery-1284-test", &profile, nil, new(atomic.Bool))
	if err != nil {
		t.Fatal(err)
	}
	if choices.Model == nil || *choices.Model != "muse-spark-1.3" {
		t.Fatalf("model %v, want muse-spark-1.3", choices.Model)
	}
	if !slices.Contains(configChoiceValues(choices.Models), "muse-spark-1.3") {
		t.Fatalf("models %v lack muse-spark-1.3", configChoiceValues(choices.Models))
	}
	if len(choices.Efforts) == 0 {
		t.Fatal("no efforts discovered")
	}
	after, err := os.ReadFile(filepath.Join(home, "auth.json"))
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(credentials) {
		t.Fatal("discovery changed the staged login")
	}
}

// Discovery offers the providers of an OpenCode 2 login stored in its
// database, and of an OpenCode 1 login in `auth.json` that no OpenCode 2 has
// taken over, both through the pinned OpenCode's own import.
//
// Discovery accepts only a worker of this test binary's build, so
// MJ_WORKER_BINARY must name an mj-worker built with the test identity:
// `MJ_WORKER_INPUTS_ID=` and 40 zeros for scripts/build.sh, as the opencode
// job in .github/workflows/go.yml builds it. The worker runs the managed
// OpenCode, so the test installs MJ_OPENCODE_TEST_BINARY as that in a cache of
// its own; discovery downloads nothing.
func TestLiveOpencodeProfileDiscoveryOffersLoginsFromItsDatabase(t *testing.T) {
	opencode := os.Getenv("MJ_OPENCODE_TEST_BINARY")
	if opencode == "" || os.Getenv("MJ_WORKER_BINARY") == "" {
		t.Skip("requires MJ_OPENCODE_TEST_BINARY naming the pinned OpenCode and MJ_WORKER_BINARY naming an mj-worker built with the test identity")
	}
	isolated := t.TempDir()
	cacheEnvironment := map[string]string{"XDG_CACHE_HOME": filepath.Join(isolated, "cache")}
	if runtime.GOOS == "windows" {
		cacheEnvironment = map[string]string{"LOCALAPPDATA": filepath.Join(isolated, "cache")}
	}
	installOpencodeAsManaged(t, opencode, cacheEnvironment)
	stored := filepath.Join(isolated, "stored", "opencode")
	if err := os.MkdirAll(stored, 0o777); err != nil {
		t.Fatal(err)
	}
	// OpenCode itself writes the login, so the read meets its own schema.
	export := filepath.Join(isolated, "export.json")
	if err := os.WriteFile(export,
		[]byte(`[{"id":"cred_mjolnir_live_test","integrationID":"deepseek","label":"DeepSeek","active":true,"value":{"type":"key","key":"sk-mjolnir-live-test"}}]`), 0o666); err != nil {
		t.Fatal(err)
	}
	// Status only, as Rust's Command::status: the child inherits this
	// process's standard streams, so no pipe is read.
	command := exec.Command(opencode, "auth", "import", "--standalone", export)
	command.Env = append(os.Environ(),
		"XDG_CONFIG_HOME="+filepath.Join(isolated, "stored"),
		"XDG_DATA_HOME="+filepath.Join(stored, ".data"),
		"OPENCODE_DISABLE_AUTOUPDATE=1")
	command.Stdin, command.Stdout, command.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := command.Run(); err != nil {
		t.Fatalf("seed the OpenCode login: %v", err)
	}
	legacy := filepath.Join(isolated, "legacy", "opencode")
	if err := os.MkdirAll(filepath.Join(legacy, ".data", "opencode"), 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(legacy, ".data", "opencode", "auth.json"),
		[]byte(`{"deepseek":{"type":"api","key":"sk-mjolnir-live-legacy"}}`), 0o666); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MJ_DATA_DIR", t.TempDir())
	for _, home := range []string{stored, legacy} {
		profile := core.NewHarnessProfile(core.HarnessKindOpenCode, home)
		profile.LegacySubagents = nil
		profile.Environment = core.EnvironmentFromMap(cacheEnvironment)
		choices, err := probeProfile("opencode-database-login-test", &profile, nil, new(atomic.Bool))
		if err != nil {
			t.Fatal(err)
		}
		if !slices.ContainsFunc(choices.Models, func(choice core.SessionConfigChoice) bool {
			return strings.HasPrefix(choice.Value, "deepseek/")
		}) {
			t.Fatalf("%s: discovered models: %v", home, choices.Models)
		}
	}
}

// installOpencodeAsManaged publishes executable as the pinned managed
// OpenCode in the managed harness cache environment names, as the installer
// leaves it. A hard link saves copying the executable when both are on one
// file system.
func installOpencodeAsManaged(t *testing.T, executable string, environment map[string]string) {
	t.Helper()
	kind := core.HarnessKindOpenCode
	cache, err := core.ManagedHarnessCacheRoot(environment)
	if err != nil {
		t.Fatal(err)
	}
	selected := core.Pin(kind)
	install := core.ManagedHarnessInstallDir(cache, kind)
	entrypoint := filepath.Join(install, selected.Entrypoint)
	if runtime.GOOS == "windows" {
		entrypoint += ".exe"
	}
	if err := os.MkdirAll(filepath.Dir(entrypoint), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(executable, entrypoint); err != nil {
		source, err := os.Open(executable)
		if err != nil {
			t.Fatal(err)
		}
		defer source.Close()
		target, err := os.OpenFile(entrypoint, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o755)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.Copy(target, source); err != nil {
			t.Fatal(err)
		}
		if err := target.Close(); err != nil {
			t.Fatal(err)
		}
	}
	manifest, err := json.Marshal(core.ManagedHarnessManifestForInstall(kind, selected.InstallID))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(install, core.ManifestFile), manifest, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(install, core.LeaseFile), nil, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestUnpinnedSessionSubagentsSkipCatalogProbesForUnavailableGlobalChoices(t *testing.T) {
	config := core.DefaultConfig()
	config.Profiles["parent"] = core.NewHarnessProfile(core.HarnessKindCodex, "/fixture/parent")
	// A configured Muse profile must not draw admission into probing it either.
	config.Profiles["muse"] = core.NewHarnessProfile(core.HarnessKindMuse, "/fixture/muse")
	unavailable := core.SubagentChoice{Model: "unavailable-model", Effort: nil}
	config.Subagents.Straightforward = []core.SubagentChoice{unavailable}
	config.Subagents.Subtle = []core.SubagentChoice{unavailable}
	catalog := NewProfileCatalogWithProbe(func(string) ProbeRun {
		panic("unpinned admission must not probe the catalog")
	})
	if err := ValidateSessionSubagentPolicy(context.Background(), catalog, &config, "parent",
		configMjolnirPolicy(nil, nil), nil); err != nil {
		t.Fatal(err)
	}
}

func TestUnsavedProfileDiscoveryReadsTheOwnedCacheWithoutSavingSettings(t *testing.T) {
	const child = "MJ_TEST_UNSAVED_PROFILE_DISCOVERY"
	if _, ok := os.LookupEnv(child); !ok {
		root := t.TempDir()
		targets.NewIsolatedTest(targets.TestName("mj_profile_catalog::profile_config::tests", "TestUnsavedProfileDiscoveryReadsTheOwnedCacheWithoutSavingSettings")).
			Env(child, "1").
			Env("MJ_INSTANCE", "unsaved-profile-discovery-test").
			IsolatedStore(root).
			Run(t)
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	ctx := context.Background()
	if err := core.DefaultConfig().Save(); err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	profile := core.NewHarnessProfile(core.HarnessKindCodex, home)
	profile.LegacySubagents = nil
	key := fingerprint(&profile)
	catalog := core.ProfileConfig{
		Model:      configStringPointer("chosen"),
		Models:     []core.SessionConfigChoice{configChoice("chosen")},
		Efforts:    []core.SessionConfigChoice{configChoice("high")},
		ObservedAt: time.Now().Unix(),
	}
	storeChoices("unsaved", key, nil, &catalog)
	storeChoices("unsaved", key, catalog.Model, &catalog)
	draft := core.DefaultConfig()
	draft.Profiles["unsaved"] = profile
	if draft.Subagents.IsConfigured() {
		t.Fatal("a default configuration configures sub-agents")
	}
	// Even when an override requires admission, unrelated global choices
	// remain deferred until a child is spawned.
	draft.Subagents.Straightforward = []core.SubagentChoice{{Model: "unavailable-global-model", Effort: configStringPointer("high")}}
	for _, test := range []struct {
		model     string
		effort    *string
		available bool
	}{
		{"chosen", configStringPointer("high"), true},
		{"chosen", nil, true},
		{"missing", nil, false},
		{"chosen", configStringPointer("missing"), false},
		{"chosen", configStringPointer("adaptive"), false},
	} {
		policy := configMjolnirPolicy(nil, &core.SubagentChoice{Model: test.model, Effort: test.effort})
		err := ValidateSessionSubagentPolicy(ctx, NewProfileCatalog(context.Background()), &draft, "unsaved", policy, nil)
		if test.available {
			if err != nil {
				t.Fatalf("%s %v: %v", test.model, test.effort, err)
			}
			continue
		}
		if err == nil {
			t.Fatalf("%s %v was accepted", test.model, test.effort)
		}
		if code, ok := configRefusalCode(t, err); !ok || code != core.ChoiceUnavailableCode {
			t.Fatalf("%s %v: code %q (%v), want %q", test.model, test.effort, code, ok, core.ChoiceUnavailableCode)
		}
	}
	if err := ValidateSessionSubagentPolicy(ctx, NewProfileCatalog(context.Background()), &draft, "unsaved",
		configMjolnirPolicy(nil, &core.SubagentChoice{Model: "chosen", Effort: nil}), nil); err != nil {
		t.Fatal(err)
	}
	// Subtle is optional: the straightforward choice alone is enough.
	if err := ValidateSessionSubagentPolicy(ctx, NewProfileCatalog(context.Background()), &draft, "unsaved",
		configMjolnirPolicy(nil, nil), nil); err != nil {
		t.Fatal(err)
	}
	pinnedUnavailable := ValidateSessionSubagentPolicy(ctx, NewProfileCatalog(context.Background()), &draft, "unsaved",
		configMjolnirPolicy(&core.SubagentChoice{Model: "unavailable-model", Effort: nil}, nil), nil)
	if pinnedUnavailable == nil {
		t.Fatal("a pinned unavailable straightforward choice was accepted")
	}
	refusal := configRefusal(t, pinnedUnavailable)
	if code, ok := refusal.Code(); !ok || code != core.ChoiceUnavailableCode {
		t.Fatalf("code %q (%v), want %q", code, ok, core.ChoiceUnavailableCode)
	}
	if !strings.HasPrefix(refusal.Message(), "[subagents.straightforward]:") {
		t.Fatalf("message %q lacks the [subagents.straightforward]: prefix", refusal.Message())
	}
	if !strings.Contains(refusal.Message(), "unavailable-model") {
		t.Fatalf("message %q lacks unavailable-model", refusal.Message())
	}
	draft.Subagents.Straightforward = nil
	missing := ValidateSessionSubagentPolicy(ctx, NewProfileCatalog(context.Background()), &draft, "unsaved",
		configMjolnirPolicy(nil, &core.SubagentChoice{Model: "chosen", Effort: nil}), nil)
	if missing == nil {
		t.Fatal("subtle alone was accepted")
	}
	if code, ok := configRefusalCode(t, missing); !ok || code != core.ChoiceUnavailableCode {
		t.Fatalf("code %q (%v), want %q", code, ok, core.ChoiceUnavailableCode)
	}
	if !strings.Contains(missing.Error(), "[subagents.straightforward]") {
		t.Fatalf("subtle alone is never enough: %v", missing)
	}
	options, err := NewProfileCatalog(context.Background()).OptionsFor(ctx, &draft, "unsaved", ModelSelectionKey{Model: "chosen"})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(configSessionChoices(options.Models), catalog.Models) {
		t.Fatalf("models %v, want %v", options.Models, catalog.Models)
	}
	if !reflect.DeepEqual(options.Efforts, catalog.Efforts) {
		t.Fatalf("efforts %v, want %v", options.Efforts, catalog.Efforts)
	}
	if len(options.Unavailable) != 0 {
		t.Fatalf("unavailable %v, want none", options.Unavailable)
	}
	loaded, err := core.ConfigLoad()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := loaded.Profiles["unsaved"]; ok {
		t.Fatal("discovery saved the draft profile")
	}
}

func TestDiscoveryFingerprintIgnoresCreationDefaultsAndUnrelatedProfilePreferences(t *testing.T) {
	profile := core.NewHarnessProfile(core.HarnessKindCodex, t.TempDir())
	original := fingerprint(&profile)
	for range 2 {
		window := 42
		profile.ContextWindowBytes = &window
		profile.GuardianReviewModel = configStringPointer("session")
		if fingerprint(&profile) != original {
			t.Fatal("a creation default or unrelated preference changed the fingerprint")
		}
	}
	profile.Environment = core.EnvironmentFromMap(map[string]string{"PROVIDER": "different"})
	if fingerprint(&profile) == original {
		t.Fatal("the environment did not change the fingerprint")
	}
}

func TestSetupTokenRotationPreservesConfiguredCapabilities(t *testing.T) {
	root := t.TempDir()
	token := filepath.Join(root, "token")
	profile := core.NewHarnessProfile(core.HarnessKindClaude, root)
	resolve := func(environment map[string]string) map[string]string {
		_ = workerstaging.ApplyClaudeSetupToken(environment, &profile, token, core.ProfileOnlySite(core.ThisMachineOS()))
		return environment
	}
	login := fingerprint(&profile)
	if err := core.WriteClaudeOauthToken(token, []byte("setup-first")); err != nil {
		t.Fatal(err)
	}
	first := resolve(map[string]string{})
	if got, ok := first[core.ClaudeOauthTokenEnv]; !ok || got != "setup-first" {
		t.Fatalf("token %q (%v), want setup-first", got, ok)
	}
	firstKey := fingerprint(&profile)
	if login != firstKey {
		t.Fatalf("a setup token changed the fingerprint: %q then %q", login, firstKey)
	}
	if err := core.WriteClaudeOauthToken(token, []byte("setup-second")); err != nil {
		t.Fatal(err)
	}
	if first[core.ClaudeOauthTokenEnv] != "setup-first" {
		t.Fatalf("an in-flight probe retains its authentication snapshot, got %q", first[core.ClaudeOauthTokenEnv])
	}
	if firstKey != fingerprint(&profile) {
		t.Fatal("a rotated setup token changed the fingerprint")
	}
	explicit := map[string]string{core.ClaudeOauthTokenEnv: "explicit"}
	if got := resolve(maps.Clone(explicit)); !maps.Equal(got, explicit) {
		t.Fatalf("explicit environment became %v, want %v", got, explicit)
	}
	if strings.Contains(firstKey, "setup-first") {
		t.Fatal("the fingerprint carries the token")
	}
}

// discoveryExecutor reads the login from the worker's actual probe spec
// before the probe's private staging directory is removed.
type discoveryExecutor struct {
	*accounts.FakeKeychain
	home  string
	login []byte
}

func (e *discoveryExecutor) withDeadline(time.Duration) core.CommandExecutor { return e }

func (e *discoveryExecutor) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	if command.Program == "security" {
		return e.FakeKeychain.Execute(command)
	}
	if len(command.Args) != 4 || !slices.Equal(command.Args[:3], []string{"worker", "discover-config", "--spec"}) {
		return core.CommandOutput{}, errors.New("unexpected discovery command")
	}
	body, err := os.ReadFile(command.Args[3])
	if err != nil {
		return core.CommandOutput{}, err
	}
	var spec core.ProfileProbeSpec
	if err := json.Unmarshal(body, &spec); err != nil {
		return core.CommandOutput{}, err
	}
	e.home = spec.ProfileHome
	e.login, err = os.ReadFile(filepath.Join(e.home, ".credentials.json"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return core.CommandOutput{}, err
	}
	return core.CommandOutput{Stdout: []byte("{}")}, nil
}

func TestProfileProbeClaudeKeychain(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HOME", root)
	t.Setenv("USERPROFILE", root)
	t.Setenv("MJ_CONFIG_DIR", filepath.Join(root, "config"))
	t.Setenv("MJ_DATA_DIR", filepath.Join(root, "data"))
	worker := filepath.Join(root, "worker")
	if err := os.WriteFile(worker, workerstaging.StampedWorker(nil), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MJ_WORKER_BINARY", worker)
	const stale = `{"claudeAiOauth":{"accessToken":"old"}}`
	const renewed = `{"claudeAiOauth":{"accessToken":"renewed","refreshToken":"private"}}`
	const stripped = `{"claudeAiOauth":{"accessToken":"renewed"}}`
	for _, tc := range []struct {
		name      string
		kind      core.HarnessKind
		host      core.HarnessHost
		token     string
		keychain  *accounts.FakeKeychain
		wantLogin string
	}{
		{"renewed", core.HarnessKindClaude, core.HarnessHostMacOs, "", accounts.FakeKeychainHolding([]byte(renewed)), stripped},
		{"missing", core.HarnessKindClaude, core.HarnessHostMacOs, "", accounts.NewFakeKeychain(), ""},
		{"locked", core.HarnessKindClaude, core.HarnessHostMacOs, "", accounts.NewFakeKeychain().Locked(), ""},
		{"other host", core.HarnessKindClaude, core.HarnessHostOther, "", nil, stale},
		{"setup token", core.HarnessKindClaude, core.HarnessHostMacOs, core.ClaudeOauthTokenEnv, nil, stale},
		{"API key", core.HarnessKindClaude, core.HarnessHostMacOs, "ANTHROPIC_API_KEY", nil, stale},
		{"auth token", core.HarnessKindClaude, core.HarnessHostMacOs, "ANTHROPIC_AUTH_TOKEN", nil, stale},
		{"other harness", core.HarnessKindCodex, core.HarnessHostMacOs, "", nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			profile := configProfile(tc.kind, t.TempDir())
			const fileLogin = `{"claudeAiOauth":{"accessToken":"old","refreshToken":"file-private"}}`
			if err := os.WriteFile(filepath.Join(profile.Home, ".credentials.json"), []byte(fileLogin), 0o600); err != nil {
				t.Fatal(err)
			}
			if tc.token != "" {
				profile.Environment = core.EnvironmentFromMap(map[string]string{tc.token: "configured"})
			}
			executor := &discoveryExecutor{FakeKeychain: tc.keychain}
			if tc.keychain == nil {
				executor.FakeKeychain = accounts.NewFakeKeychain()
			}
			if _, err := probeProfileOn("test", &profile, nil, tc.host, executor.withDeadline); err != nil {
				t.Fatal(err)
			}
			if (len(executor.Calls()) != 0) != (tc.keychain != nil) {
				t.Fatal("wrong login source for discovery")
			}
			if executor.home == "" || executor.home == profile.Home || string(executor.login) != tc.wantLogin {
				t.Fatal("discovery worker did not receive the expected private login")
			}
			if _, err := os.Stat(executor.home); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("temporary login survived discovery")
			}
		})
	}
	t.Run("tilde home", func(t *testing.T) {
		home := filepath.Join(root, "local-profile")
		if err := os.MkdirAll(home, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(home, ".credentials.json"), []byte(renewed), 0o600); err != nil {
			t.Fatal(err)
		}
		profile := configProfile(core.HarnessKindClaude, "~/local-profile")
		key := fingerprint(&profile)
		executor := &discoveryExecutor{FakeKeychain: accounts.NewFakeKeychain()}
		if _, err := probeProfileOn("test", &profile, nil, core.HarnessHostOther, executor.withDeadline); err != nil {
			t.Fatal(err)
		}
		if string(executor.login) != stripped {
			t.Fatal("the staged probe did not use the renewed file login")
		}
		if profile.Home != "~/local-profile" || fingerprint(&profile) != key {
			t.Fatal("local staging changed the configured profile")
		}
	})
	t.Run("malformed", func(t *testing.T) {
		profile := configProfile(core.HarnessKindClaude, t.TempDir())
		executor := &discoveryExecutor{FakeKeychain: accounts.FakeKeychainHolding([]byte("malformed-private-login"))}
		_, err := probeProfileOn("test", &profile, nil, core.HarnessHostMacOs, executor.withDeadline)
		if err == nil || !strings.Contains(err.Error(), "Keychain") || strings.Contains(err.Error(), "private-login") || executor.home != "" {
			t.Fatal("invalid Keychain data should fail before worker launch without exposing the item")
		}
	})
}

type retiringKeychain struct {
	core.CancellableProcessExecutor
	retire context.CancelFunc
}

func (e retiringKeychain) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	if command.Program != "security" {
		return core.CommandOutput{}, errors.New("unexpected worker launch")
	}
	e.retire()
	for !e.CancellationRequested() {
		time.Sleep(time.Millisecond)
	}
	if !e.IsCancelledWithoutDeadline() {
		return core.CommandOutput{}, errors.New("probe retirement did not reach the Keychain")
	}
	return core.CommandOutput{}, core.ErrOperationCancelled
}

func TestProfileProbeClaudeKeychainRetirement(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HOME", root)
	t.Setenv("USERPROFILE", root)
	t.Setenv("MJ_CONFIG_DIR", filepath.Join(root, "config"))
	t.Setenv("MJ_DATA_DIR", filepath.Join(root, "data"))
	profile := configProfile(core.HarnessKindClaude, t.TempDir())
	ctx, retire := context.WithCancel(t.Context())
	defer retire()
	_, err := serializedUntil(t.Context(), "keychain-test", ctx, func(cancelled *atomic.Bool) (core.ProfileConfig, error) {
		return probeProfileOn("keychain-test", &profile, nil, core.HarnessHostMacOs, func(timeout time.Duration) core.CommandExecutor {
			return retiringKeychain{core.NewCancellableProcessExecutor(cancelled).WithDeadline(timeout), retire}
		})
	})
	if !errors.Is(err, core.ErrOperationCancelled) {
		t.Fatalf("retired probe returned %v", err)
	}
}

func TestRetiringADefinitionCancelsProbesAndPreservesItsReplacement(t *testing.T) {
	cancellation, cancel := context.WithCancel(context.Background())
	defer cancel()
	running := make(chan struct{}, 1)
	first := make(chan error, 1)
	go func() {
		_, err := serializedUntil(context.Background(), "retirement-test", cancellation, func(cancelled *atomic.Bool) (struct{}, error) {
			running <- struct{}{}
			for !cancelled.Load() {
				time.Sleep(time.Millisecond)
			}
			return struct{}{}, errors.New("running probe cancelled")
		})
		first <- err
	}()
	<-running
	var queuedRan atomic.Bool
	queued := make(chan error, 1)
	go func() {
		_, err := serializedUntil(context.Background(), "retirement-test", cancellation, func(*atomic.Bool) (core.ProfileConfig, error) {
			queuedRan.Store(true)
			return core.ProfileConfig{
				Model:      nil,
				Models:     []core.SessionConfigChoice{},
				Efforts:    []core.SessionConfigChoice{},
				ObservedAt: 0,
			}, nil
		})
		queued <- err
	}()
	// Rust gives the queued future one turn of the runtime (a biased select
	// against yield_now); this gives its goroutine a short real time, which
	// is longer than a turn, to pass the running owner.
	select {
	case err := <-queued:
		t.Fatalf("queued probe passed the running owner (%v)", err)
	case <-time.After(20 * time.Millisecond):
	}
	cancel()
	select {
	case err := <-queued:
		if err == nil {
			t.Fatal("the queued probe succeeded after its definition retired")
		}
	case <-time.After(time.Second):
		t.Fatal("the queued probe outlived its definition")
	}
	if queuedRan.Load() {
		t.Fatal("the queued probe's job ran")
	}
	select {
	case err := <-first:
		if err == nil {
			t.Fatal("the running probe succeeded after cancellation")
		}
	case <-time.After(time.Second):
		t.Fatal("the running probe outlived its definition")
	}
	replacement := make(chan error, 1)
	go func() {
		_, err := serializedUntil(context.Background(), "retirement-test", context.Background(), func(*atomic.Bool) (core.ProfileConfig, error) {
			return core.ProfileConfig{
				Model:      nil,
				Models:     []core.SessionConfigChoice{},
				Efforts:    []core.SessionConfigChoice{},
				ObservedAt: 0,
			}, nil
		})
		replacement <- err
	}()
	select {
	case err := <-replacement:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("the replacement waited for the retired definition")
	}
}

// Rust drops a tokio runtime under the running supervisor; Go shuts the
// process's runtime down with core.Shutdown, which cannot be undone, so the
// test runs in a child process of its own.
func TestRuntimeShutdownCancelsAProbesBlockingJobEvenIfItsSupervisorIsDropped(t *testing.T) {
	const marker = "MJ_TEST_RUNTIME_SHUTDOWN_CANCELS_PROBE"
	if _, ok := os.LookupEnv(marker); !ok {
		targets.NewIsolatedTest(targets.TestName(
			"mj_profile_catalog::profile_config::tests",
			"TestRuntimeShutdownCancelsAProbesBlockingJobEvenIfItsSupervisorIsDropped",
		)).Env(marker, "1").Run(t)
		return
	}
	started := make(chan struct{})
	var sawCancellation atomic.Bool
	core.Spawn(func() struct{} {
		_, _ = serializedUntil(context.Background(), "runtime-drop-test", context.Background(),
			func(cancelled *atomic.Bool) (core.ProfileConfig, error) {
				close(started)
				deadline := time.Now().Add(3 * time.Second)
				for !cancelled.Load() && time.Now().Before(deadline) {
					time.Sleep(time.Millisecond)
				}
				sawCancellation.Store(cancelled.Load())
				return core.ProfileConfig{Model: nil, Models: []core.SessionConfigChoice{}, Efforts: []core.SessionConfigChoice{}, ObservedAt: 0}, nil
			})
		return struct{}{}
	})
	<-started
	core.Shutdown(core.CurrentRuntime(), core.BlockingWorkAwait{}, 10*time.Second)
	if !sawCancellation.Load() {
		t.Fatal("the probe's blocking job never saw the runtime shutdown")
	}
}

func TestConcurrentColdLookupsShareTheFirstProbe(t *testing.T) {
	var mu sync.Mutex
	var cache *core.ProfileConfig
	var calls atomic.Int64
	var tasks sync.WaitGroup
	errs := make(chan error, 8)
	for range 8 {
		tasks.Go(func() {
			_, err := serialized(context.Background(), "concurrent-cache-test", func(*atomic.Bool) (core.ProfileConfig, error) {
				return resolveCached(
					false,
					func(*core.ProfileConfig) bool { return true },
					func() (*core.ProfileConfig, error) {
						mu.Lock()
						defer mu.Unlock()
						if cache == nil {
							return nil, nil
						}
						cached := cloneChoices(*cache)
						return &cached, nil
					},
					func() (core.ProfileConfig, error) {
						calls.Add(1)
						time.Sleep(20 * time.Millisecond)
						return core.ProfileConfig{
							Model:      nil,
							Models:     []core.SessionConfigChoice{},
							Efforts:    []core.SessionConfigChoice{},
							ObservedAt: 1,
						}, nil
					},
					func(value *core.ProfileConfig) error {
						mu.Lock()
						defer mu.Unlock()
						saved := cloneChoices(*value)
						cache = &saved
						return nil
					},
				)
			})
			errs <- err
		})
	}
	tasks.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("%d probes, want 1", got)
	}
}

func TestEmptyCacheDiscoversAutomaticallyAndFailedProbesRemainRetryable(t *testing.T) {
	var cache *core.ProfileConfig
	calls := 0
	choices := core.ProfileConfig{
		Model:      configStringPointer("full/model"),
		Models:     []core.SessionConfigChoice{},
		Efforts:    []core.SessionConfigChoice{},
		ObservedAt: 1,
	}
	lookup := func(fail bool) (core.ProfileConfig, error) {
		return resolveCached(
			false,
			func(*core.ProfileConfig) bool { return true },
			func() (*core.ProfileConfig, error) {
				if cache == nil {
					return nil, nil
				}
				cached := cloneChoices(*cache)
				return &cached, nil
			},
			func() (core.ProfileConfig, error) {
				calls++
				if fail {
					return core.ProfileConfig{}, errors.New("probe failed")
				}
				return cloneChoices(choices), nil
			},
			func(value *core.ProfileConfig) error {
				saved := cloneChoices(*value)
				cache = &saved
				return nil
			},
		)
	}
	if _, err := lookup(true); err == nil {
		t.Fatal("a failed cold probe succeeded")
	}
	if cache != nil {
		t.Fatal("a failed probe filled the cache")
	}
	got, err := lookup(false)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, choices) {
		t.Fatalf("lookup %+v, want %+v", got, choices)
	}
	got, err = lookup(true)
	if err != nil {
		t.Fatalf("a warm cache must not run the failing probe: %v", err)
	}
	if !reflect.DeepEqual(got, choices) {
		t.Fatalf("a warm cache must not run the failing probe: %+v, want %+v", got, choices)
	}
	if calls != 2 {
		t.Fatalf("%d probes, want 2", calls)
	}
	refreshed, err := resolveCached(
		true,
		func(*core.ProfileConfig) bool { return true },
		func() (*core.ProfileConfig, error) {
			if cache == nil {
				return nil, nil
			}
			cached := cloneChoices(*cache)
			return &cached, nil
		},
		func() (core.ProfileConfig, error) {
			fresh := cloneChoices(choices)
			fresh.ObservedAt = 2
			return fresh, nil
		},
		func(*core.ProfileConfig) error { return nil },
	)
	if err != nil {
		t.Fatal(err)
	}
	if refreshed.ObservedAt != 2 {
		t.Fatalf("observed_at %d, want 2", refreshed.ObservedAt)
	}
}

func TestChoicesExpireAfterAnHour(t *testing.T) {
	lifetime := int64(ChoicesLifetime / time.Second)
	at := func(observedAt int64) *core.ProfileConfig {
		return &core.ProfileConfig{
			Model:      nil,
			Models:     []core.SessionConfigChoice{},
			Efforts:    []core.SessionConfigChoice{},
			ObservedAt: observedAt,
		}
	}
	if !isCurrentAt(at(1_000), 1_000+lifetime-1) {
		t.Fatal("choices expired before their lifetime")
	}
	if isCurrentAt(at(1_000), 1_000+lifetime) {
		t.Fatal("choices outlived their lifetime")
	}
}

func TestOutOfDateChoicesAreProbedAgainAndKeptWhenTheProbeFails(t *testing.T) {
	stale := core.ProfileConfig{
		Model:      configStringPointer("old"),
		Models:     []core.SessionConfigChoice{},
		Efforts:    []core.SessionConfigChoice{},
		ObservedAt: 1,
	}
	fresh := cloneChoices(stale)
	fresh.Model = configStringPointer("new")
	fresh.ObservedAt = 2
	var saved *core.ProfileConfig
	resolved, err := resolveCached(
		false,
		func(choices *core.ProfileConfig) bool { return choices.ObservedAt > 1 },
		func() (*core.ProfileConfig, error) { cached := cloneChoices(stale); return &cached, nil },
		func() (core.ProfileConfig, error) { return cloneChoices(fresh), nil },
		func(choices *core.ProfileConfig) error { copied := cloneChoices(*choices); saved = &copied; return nil },
	)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(resolved, fresh) {
		t.Fatalf("resolved %+v, want %+v", resolved, fresh)
	}
	if saved == nil || !reflect.DeepEqual(*saved, fresh) {
		t.Fatalf("saved %+v, want %+v", saved, fresh)
	}
	resolved, err = resolveCached(
		false,
		func(*core.ProfileConfig) bool { return false },
		func() (*core.ProfileConfig, error) { cached := cloneChoices(stale); return &cached, nil },
		func() (core.ProfileConfig, error) { return core.ProfileConfig{}, errors.New("provider offline") },
		func(*core.ProfileConfig) error { panic("a failed probe saves nothing") },
	)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(resolved, stale) {
		t.Fatalf("resolved %+v, want %+v", resolved, stale)
	}
}

// Hard-won: #1337 review: a cache-served retry recorded the home's
// current digest as settled, masking an edit for up to the choice
// lifetime. Only an answer the harness actually read may settle.
func TestResolveCachedDiscoveryReportsWhetherTheHarnessRan(t *testing.T) {
	cached := core.ProfileConfig{
		Model:      configStringPointer("cached"),
		Models:     []core.SessionConfigChoice{},
		Efforts:    []core.SessionConfigChoice{},
		ObservedAt: 1,
	}
	probed := cloneChoices(cached)
	probed.Model = configStringPointer("probed")
	probed.ObservedAt = 2
	loadCached := func() (*core.ProfileConfig, error) { copied := cloneChoices(cached); return &copied, nil }

	// A current cache row is served without probing.
	served, err := resolveCachedDiscovery(
		false,
		func(*core.ProfileConfig) bool { return true },
		loadCached,
		func() (core.ProfileConfig, error) { panic("a current cache row must not probe") },
		func(*core.ProfileConfig) error { panic("a cache hit saves nothing") },
	)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(served.Choices, cached) {
		t.Fatalf("served %+v, want %+v", served.Choices, cached)
	}
	if served.Probed {
		t.Fatal("a cache row answers from an earlier read of the home")
	}

	// A refresh bypasses the cache and reports the probe ran.
	var saved *core.ProfileConfig
	served, err = resolveCachedDiscovery(
		true,
		func(*core.ProfileConfig) bool { return true },
		loadCached,
		func() (core.ProfileConfig, error) { return cloneChoices(probed), nil },
		func(choices *core.ProfileConfig) error { copied := cloneChoices(*choices); saved = &copied; return nil },
	)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(served.Choices, probed) {
		t.Fatalf("served %+v, want %+v", served.Choices, probed)
	}
	if !served.Probed {
		t.Fatal("a refresh runs the harness")
	}
	if saved == nil || !reflect.DeepEqual(*saved, probed) {
		t.Fatalf("saved %+v, want %+v", saved, probed)
	}

	// A failed probe falls back to the stale row, also not read now.
	served, err = resolveCachedDiscovery(
		false,
		func(*core.ProfileConfig) bool { return false },
		loadCached,
		func() (core.ProfileConfig, error) { return core.ProfileConfig{}, errors.New("provider offline") },
		func(*core.ProfileConfig) error { panic("a failed probe saves nothing") },
	)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(served.Choices, cached) {
		t.Fatalf("served %+v, want %+v", served.Choices, cached)
	}
	if served.Probed {
		t.Fatal("a stale row served after a failed probe was not read now")
	}
	if served.Failure == nil || served.Failure.Error() != "provider offline" {
		t.Fatalf("the hidden failure is %v, want provider offline", served.Failure)
	}
}

// Muse worker observations are cached like those of other harnesses. Only
// Claude's are skipped, because its setup-token and login catalogues differ.
func TestMuseWorkerObservationsAreCachedLikeOtherHarnesses(t *testing.T) {
	const child = "MJ_TEST_MUSE_OBSERVATIONS_CACHED"
	if _, ok := os.LookupEnv(child); !ok {
		root := t.TempDir()
		targets.NewIsolatedTest(targets.TestName("mj_profile_catalog::profile_config::tests", "TestMuseWorkerObservationsAreCachedLikeOtherHarnesses")).
			Env(child, "1").
			Env("MJ_INSTANCE", "muse-observations-cached-test").
			IsolatedStore(root).
			Run(t)
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	ctx := context.Background()
	root := t.TempDir()
	// A Muse home must end in /muse, its XDG configuration directory.
	home := filepath.Join(root, "muse")
	if err := os.Mkdir(home, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "settings.json"), []byte(`{"model":"muse-spark-1.3-contributor"}`), 0o666); err != nil {
		t.Fatal(err)
	}
	profile := func(kind core.HarnessKind) core.HarnessProfile {
		profileHome := root
		if kind == core.HarnessKindMuse {
			profileHome = home
		}
		return configProfile(kind, profileHome)
	}
	config := core.DefaultConfig()
	config.Profiles["muse"] = profile(core.HarnessKindMuse)
	config.Profiles["codex"] = profile(core.HarnessKindCodex)
	if err := config.Save(); err != nil {
		t.Fatal(err)
	}

	observed := func() core.RelayOperationalState {
		version := core.RelayProtocolVersion
		category := schema.SessionConfigOptionCategoryThoughtLevel
		return core.RelayOperationalState{
			ReviewOpen:              false,
			RecordedHandbacks:       []core.SubagentHandback{},
			LocallyReportedFinishes: []core.LocalFinishReceipt{},
			RelayProtocolVersion:    &version,
			SessionID:               "observed",
			Execution:               core.RelayExecutionStateIdle,
			LatestOrdinal:           0,
			LatestDigest:            core.RelayEventGenesisDigest,
			AcknowledgedThrough:     0,
			AcknowledgedDigest:      core.RelayEventGenesisDigest,
			RecoveryFloorOrdinal:    0,
			RecoveryFloorDigest:     core.RelayEventGenesisDigest,
			NativeSessionID:         configStringPointer("observed"),
			NativeContinuityLost:    false,
			CheckpointOnly:          false,
			ConfigOptions: []schema.SessionConfigOption{{
				Kind:     schema.SessionConfigOptionKindSelect,
				ID:       schema.SessionConfigId("effort"),
				Name:     "Effort",
				Category: &category,
				Select: &schema.SessionConfigSelect{
					CurrentValue: schema.SessionConfigValueId("low"),
					Options: []schema.SessionConfigSelectOption{
						{Value: schema.SessionConfigValueId("low"), Name: "Low"},
						{Value: schema.SessionConfigValueId("high"), Name: "High"},
					},
				},
			}},
			AvailableCommands: []schema.AvailableCommand{},
			Config:            map[string]string{},
			QueuedPrompts:     []core.QueuedRelayPrompt{},
		}
	}

	for _, id := range []string{"muse", "codex"} {
		stored, err := Observe(ctx, id, "", core.NewSharedSnapshot(observed()), ObservationCheckNoProbe)
		if err != nil {
			t.Fatalf("%s: %v", id, err)
		}
		if !stored {
			t.Fatalf("%s: the observation cached nothing", id)
		}
		profile, ok := config.EnabledProfile(id)
		if !ok {
			t.Fatalf("the %s profile is not enabled", id)
		}
		if _, ok := loadChoices(id, nil, fingerprint(&profile)); !ok {
			t.Fatalf("%s: the observation is not cached", id)
		}
	}
}

func TestCreateAndMoveMjolnirPolicyRefuseUnconfiguredAndUnsupportedParents(t *testing.T) {
	ctx := context.Background()
	for _, kind := range []core.HarnessKind{
		core.HarnessKindCodex,
		core.HarnessKindDsh,
		core.HarnessKindOpenCode,
		core.HarnessKindGrok,
		core.HarnessKindMuse,
		core.HarnessKindAntigravity,
	} {
		config := core.DefaultConfig()
		config.Profiles["parent"] = configProfile(kind, "/fixture")
		err := ValidateSessionSubagentPolicy(ctx, NewProfileCatalog(context.Background()), &config, "parent",
			configMjolnirPolicy(nil, nil), nil)
		if err == nil {
			t.Fatalf("%s: an unconfigured Mjolnir policy was accepted", kind)
		}
		refusal := configRefusal(t, err)
		if code, ok := refusal.Code(); !ok || code != core.ChoiceUnavailableCode {
			t.Fatalf("%s: code %q (%v), want %q", kind, code, ok, core.ChoiceUnavailableCode)
		}
		if kind.SupportsDelegationTools() {
			if !strings.Contains(refusal.Message(), "[subagents.straightforward]") {
				t.Fatalf("%s: %s", kind, refusal.Message())
			}
			if !strings.Contains(refusal.Message(), "--subagent-straightforward") {
				t.Fatalf("%s: %s", kind, refusal.Message())
			}
		} else if !strings.Contains(refusal.Message(), "Claude, Codex, DSH, or OpenCode") {
			t.Fatalf("%s: %s", kind, refusal.Message())
		}
		// None asks for no Mjolnir sub-agents at all; every harness
		// accepts it, including one without delegation tools (#1284).
		if err := ValidateSessionSubagentPolicy(ctx, NewProfileCatalog(context.Background()), &config, "parent",
			&core.SubagentPolicy{Mode: core.SubagentPolicyNone}, nil); err != nil {
			t.Fatalf("%s: %v", kind, err)
		}
		// Native keeps a harness's own sub-agents; Antigravity has none,
		// so an explicit Native is refused with the two choices it offers.
		native := ValidateSessionSubagentPolicy(ctx, NewProfileCatalog(context.Background()), &config, "parent",
			&core.SubagentPolicy{Mode: core.SubagentPolicyNative}, nil)
		if kind.HasNativeSubagents() {
			if native != nil {
				t.Fatalf("%s: %v", kind, native)
			}
			continue
		}
		if native == nil {
			t.Fatalf("%s: an explicit Native policy was accepted", kind)
		}
		refusal = configRefusal(t, native)
		if code, ok := refusal.Code(); ok {
			t.Fatalf("%s: the Settings remedy does not apply, got code %q", kind, code)
		}
		if !strings.Contains(refusal.Message(), "choose Mjolnir or None") {
			t.Fatalf("%s: %s", kind, refusal.Message())
		}
		// The default for an omitted policy is accepted.
		defaultPolicy := core.SubagentPolicyDefaultFor(kind)
		if err := ValidateSessionSubagentPolicy(ctx, NewProfileCatalog(context.Background()), &config, "parent",
			&defaultPolicy, nil); err != nil {
			t.Fatalf("%s: %v", kind, err)
		}
	}
}

// Hard-won: #1801: a harness's raw stderr, which can carry credentials, reached API callers in the discovery error.
func TestDiscoveryFailureSummariesNeverCarryRawBridgeStderr(t *testing.T) {
	raw := "ACP bridge stderr:\nAuthorization: Bearer sk-secret"
	if got := discoveryFailureSummary(
		[]byte("ACP bridge exited with exit status: 3\n"),
		[]byte("Error: boom\n"+raw),
	); got != "ACP bridge exited with exit status: 3" {
		t.Fatalf("from stdout: %q", got)
	}
	if got := discoveryFailureSummary(nil, []byte("Error: boom\n"+raw)); got != "Error: boom" {
		t.Fatalf("from stderr: %q", got)
	}
	if got := discoveryFailureSummary([]byte("cause\n"+raw), nil); got != "cause" {
		t.Fatalf("defensive: %q", got)
	}
	if got := discoveryFailureSummary([]byte(raw), nil); got != "harness exited unexpectedly; check daemon logs" {
		t.Fatalf("raw only: %q", got)
	}
	// Current workers print the cause on stdout; their stderr contains
	// per-launch session IDs and timestamps, not the client-facing cause.
	expired := "create ACP session (ACP auth_required): Authentication required: Your Claude session has expired. Sign in again to continue (claude auth login).: {\"startupFailureReason\":\"org_config_refused\"}"
	stderr := "2026-12-06T20:27:40.129742Z WARN discovery cleanup failed\nACP bridge stderr:\n[session/create] sessionId=attempt-1"
	if got := discoveryFailureSummary([]byte(expired), []byte(stderr)); got != expired {
		t.Fatalf("expired login: %q", got)
	}
}

func TestDirectDiscoveryReportsReturnedAndCachedProbeFailuresOnce(t *testing.T) {
	log := core.NewCapturedLog()
	if !targets.GlobalLogInIsolatedChild(t, "profile_config::tests", "TestDirectDiscoveryReportsReturnedAndCachedProbeFailuresOnce", t.TempDir(), log) {
		return
	}
	failure := func() error {
		return &probeFailure{message: "bridge stopped", diagnostics: "private bridge diagnostics"}
	}
	_, err := finishDirectDiscovery("direct", Discovery{}, failure())
	if err == nil || strings.Contains(err.Error(), "private bridge diagnostics") {
		t.Fatalf("the returned error is %v; it must be set and keep the diagnostics out", err)
	}
	choices := TestChoices("direct")
	for _, hidden := range []error{failure(), errors.New("profile staging failed")} {
		served, err := finishDirectDiscovery("direct", Discovery{Choices: choices, Failure: hidden}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(served, choices) {
			t.Fatalf("served %+v, want %+v", served, choices)
		}
	}
	events := strings.Join(log.AtOrAbove(slog.LevelDebug), "\n")
	if !strings.Contains(events, "profile staging failed") {
		t.Fatalf("the log lacks the staging failure:\n%s", events)
	}
	if got := strings.Count(events, " message=profile discovery failed profile_id=\"direct\""); got != 3 {
		t.Fatalf("%d failure reports, want 3:\n%s", got, events)
	}
	if got := strings.Count(events, "private bridge diagnostics"); got != 2 {
		t.Fatalf("%d diagnostics, want 2:\n%s", got, events)
	}
}

func TestAdmissionOptionsScopeIdenticalModelsAndIgnoreUnrelatedFailures(t *testing.T) {
	config := TestConfig([]ProfileCandidate{
		{ID: "parent", Kind: core.HarnessKindClaude},
		{ID: "antigravity", Kind: core.HarnessKindAntigravity},
		{ID: "broken", Kind: core.HarnessKindKimi},
	})
	var mu sync.Mutex
	var defaults []string
	probe := func(id string) ProbeRun {
		return func(context.Context) (core.ProfileConfig, error) {
			mu.Lock()
			defaults = append(defaults, id)
			mu.Unlock()
			if id == "broken" {
				return core.ProfileConfig{}, errors.New("unrelated profile failed")
			}
			effort := "high"
			if config.Profiles[id].Kind == core.HarnessKindAntigravity {
				effort = "max"
			}
			model := "shared"
			return core.ProfileConfig{
				Model:   &model,
				Models:  []core.SessionConfigChoice{configChoice("shared")},
				Efforts: []core.SessionConfigChoice{configChoice(effort)},
			}, nil
		}
	}
	modelProbe := func(id string, model string) ProbeRun {
		return probe(id)
	}
	catalog := BuildProfileCatalog(context.Background(), probe, modelProbe)
	claudeKey := ModelSelectionKey{Harness: core.HarnessKindClaude, Model: "shared"}
	antigravityKey := ModelSelectionKey{Harness: core.HarnessKindAntigravity, Model: "shared"}
	options, err := catalog.AdmissionOptions(context.Background(), &config, "parent", map[ModelSelectionKey]bool{
		claudeKey: true, antigravityKey: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := configChoiceValues(options[claudeKey].Efforts); !slices.Equal(got, []string{"high"}) {
		t.Fatalf("Claude efforts = %v", got)
	}
	if got := configChoiceValues(options[antigravityKey].Efforts); !slices.Equal(got, []string{"max"}) {
		t.Fatalf("Antigravity efforts = %v", got)
	}
	mu.Lock()
	probed := slices.Clone(defaults)
	mu.Unlock()
	if slices.Contains(probed, "broken") {
		t.Fatalf("unrelated profile was probed: %v", probed)
	}
	count := func(id string) int {
		count := 0
		for _, probedID := range probed {
			if probedID == id {
				count++
			}
		}
		return count
	}
	if count("parent") != 1 || count("antigravity") != 1 {
		t.Fatalf("default probes were not shared across selections: %v", probed)
	}

	claude, antigravity := core.HarnessKindClaude, core.HarnessKindAntigravity
	high, max := "high", "max"
	straightforward := core.SubagentChoice{Harness: &claude, Model: "shared", Effort: &high}
	subtle := core.SubagentChoice{Harness: &antigravity, Model: "shared", Effort: &max}
	claudeOptions := options[claudeKey]
	if err := claudeOptions.Validate(&subtle); err == nil {
		t.Fatal("Claude options fell back to an Antigravity model")
	}
	if err := ValidateSessionSubagentPolicy(context.Background(), catalog, &config, "parent",
		configMjolnirPolicy(&straightforward, &subtle), nil); err != nil {
		t.Fatal(err)
	}
	subtle.Effort = &high
	if err := ValidateSessionSubagentPolicy(context.Background(), catalog, &config, "parent",
		configMjolnirPolicy(&straightforward, &subtle), nil); err == nil {
		t.Fatal("Antigravity accepted Claude's effort")
	}
	missingHarness := core.HarnessKindKimi
	for _, tc := range []struct {
		name   string
		choice core.SubagentChoice
		valid  bool
	}{
		{"valid", core.SubagentChoice{Harness: &antigravity, Model: "shared", Effort: &max}, true},
		{"model", core.SubagentChoice{Harness: &antigravity, Model: "missing"}, false},
		{"harness", core.SubagentChoice{Harness: &missingHarness, Model: "shared"}, false},
		{"effort", core.SubagentChoice{Harness: &antigravity, Model: "shared", Effort: &high}, false},
	} {
		t.Run("oracle_"+tc.name, func(t *testing.T) {
			err := ValidateSessionSubagentPolicy(context.Background(), catalog, &config, "parent", configMjolnirPolicy(&straightforward, nil), &tc.choice)
			if tc.valid && err != nil {
				t.Fatal(err)
			}
			if !tc.valid && (err == nil || !strings.Contains(err.Error(), "[subagents.oracle]")) {
				t.Fatalf("invalid oracle: %v", err)
			}
		})
	}
	oracleOnly := &core.SubagentPolicy{Mode: core.SubagentPolicyMjolnir, NoWorkers: true, Straightforward: &core.SubagentChoice{Model: "missing"}}
	if err := ValidateSessionSubagentPolicy(context.Background(), catalog, &config, "parent", oracleOnly, nil); err != nil {
		t.Fatalf("dormant worker override blocked the advisor: %v", err)
	}
	for _, mode := range []core.SubagentPolicyMode{core.SubagentPolicyNative, core.SubagentPolicyNone, core.SubagentPolicyMjolnir} {
		dormant := core.SubagentChoice{Model: "missing"}
		if err := ValidateSessionSubagentPolicy(context.Background(), catalog, &config, "parent", &core.SubagentPolicy{Mode: mode, NoOracle: true, Straightforward: &straightforward}, &dormant); err != nil {
			t.Fatalf("dormant oracle under %s: %v", mode, err)
		}
	}
}

func TestSubagentOptionsAggregateAndUnknownParent(t *testing.T) {
	config := core.DefaultConfig()
	config.Profiles["anti"] = configProfile(core.HarnessKindAntigravity, t.TempDir())
	model := "claude-opus-5-5"
	probe := func(context.Context, string, *string) (core.ProfileConfig, error) {
		return core.ProfileConfig{Model: &model, Models: []core.SessionConfigChoice{configChoice(model)}, Efforts: []core.SessionConfigChoice{configChoice("high")}}, nil
	}
	for _, parent := range []string{"", " \t"} {
		options, err := SubagentOptionsWith(t.Context(), &config, parent, ModelSelectionKey{Harness: core.HarnessKindAntigravity, Model: model}, probe)
		if err != nil || len(options.Models) != 1 || len(options.Efforts) != 1 {
			t.Fatalf("parent %q: options %+v, error %v", parent, options, err)
		}
	}
	if _, err := SubagentOptionsWith(t.Context(), &config, "missing", ModelSelectionKey{}, probe); err == nil {
		t.Fatal("unknown parent was accepted")
	}
}

// A profile that is not ready is refused with words that name no host path;
// the cause with the path reaches the log through the diagnostics, which no
// client reads.
func TestAReadinessRefusalKeepsItsCauseInTheDiagnosticsNotTheMessage(t *testing.T) {
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte("model_provider = 'proxy'\n[model_providers.proxy]\nexperimental_bearer_token = \"sk-test\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	profile := core.NewHarnessProfile(core.HarnessKindCodex, home)
	err := profile.EnsureReadyAt("codex", core.ProfileOnlySite(core.ThisMachineOS()))
	if err == nil {
		t.Fatal("a broken configuration was ready")
	}
	failure := newAttemptError(err, nil, accounts.CredentialObservation{})
	if strings.Contains(failure.reason.Error(), home) {
		t.Errorf("the message names the home: %s", failure.reason.Error())
	}
	if !strings.Contains(failure.diagnostics, home) {
		t.Errorf("the diagnostics lost the cause: %q", failure.diagnostics)
	}
}

func TestSyncRetriesRefusedAPIKeyOnlyAfterLiveSecretRotation(t *testing.T) {
	testSecretRotation(t, "mcode", "MINIMAX_API_KEY")
}

func TestSyncRetriesCodexNativeLoginAfterSecretRotation(t *testing.T) {
	testSecretRotation(t, "codex", "OPENAI_API_KEY")
}

func secretProfileLoader(t *testing.T, kind, variable string) func(*testing.T, string) *core.Config {
	t.Helper()
	token := ""
	if kind == "claude" {
		token = `ANTHROPIC_AUTH_TOKEN = { from_secret = "TOKEN" }`
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
	settings := fmt.Sprintf(`version = %d
[profiles.p]
kind = %q
home = %q
[profiles.p.environment]
%s = { from_secret = "KEY" }
%s
`, core.ConfigVersion, kind, t.TempDir(), variable, token)
	if err := os.WriteFile(path, []byte(settings), 0600); err != nil {
		t.Fatal(err)
	}
	return func(t *testing.T, value string) *core.Config {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, core.SecretsFile), []byte(fmt.Sprintf("TOKEN = \"fixed-token\"\nKEY = %q\n", value)), 0600); err != nil {
			t.Fatal(err)
		}
		config, err := core.ConfigLoadFrom(path)
		if err != nil {
			t.Fatal("could not load test configuration")
		}
		env := config.Profiles["p"].Environment
		if got, _ := env.Get("ANTHROPIC_AUTH_TOKEN", core.ThisMachineOS()); kind == "claude" && got != "fixed-token" {
			t.Fatal("expected fixed Claude environment token")
		}
		if got, _ := env.Get(variable, core.ThisMachineOS()); got != value {
			t.Fatal("secret did not resolve")
		}
		return &config
	}
}

func testSecretRotation(t *testing.T, kind, variable string) {
	t.Helper()
	log := core.NewCapturedLog()
	if !targets.GlobalLogInIsolatedChild(t, "profile_config::tests", t.Name(), t.TempDir(), log) {
		return
	}
	loadProfile := secretProfileLoader(t, kind, variable)
	load := func(t *testing.T, value string) *core.Config {
		t.Helper()
		config := loadProfile(t, value)
		scheme := config.Profiles["p"].AuthScheme()
		if kind == "codex" {
			if _, ok := scheme.(core.AuthSchemeNativeLogin); !ok {
				t.Fatal("expected built-in Codex login")
			}
		} else if !scheme.IsAPIKey() {
			t.Fatal("expected API-key authentication")
		}
		return config
	}
	const second = "synthetic-second"
	const refused = "synthetic-refused"
	live := load(t, refused)
	key := live.Profiles["p"].CapabilitiesKey("p")
	catalogTest(t, func(t *testing.T, shutdown context.Context) {
		calls := newCalls()
		hold := newGate(false)
		catalog := withProbe(shutdown, func(id string) ProbeRun {
			return func(ctx context.Context) (core.ProfileConfig, error) {
				var value string
				switch calls.Add(1) {
				case 1:
					value = refused
				case 2:
					value = second
					hold.wait(ctx)
				default:
					return TestChoices(id), nil
				}
				message := "401 Unauthorized: Incorrect API key provided: " + value
				return core.ProfileConfig{}, &probeFailure{message: message, diagnostics: message}
			}
		})
		checkLog := func(want int) {
			t.Helper()
			events := strings.Join(log.AtOrAbove(slog.LevelDebug), "\n")
			if strings.Contains(events, refused) || strings.Contains(events, second) {
				t.Fatal("discovery logged a refused API key")
			}
			warnings := strings.Join(log.At(slog.LevelWarn), "\n")
			if got := strings.Count(warnings, " message=profile discovery waiting for new credentials "); got != want {
				t.Fatalf("got %d credential warnings, want %d", got, want)
			}
		}
		catalog.Sync(live)
		synctest.Wait()
		state := catalog.Snapshot().Get().Profiles[key].Choices
		if state.Kind != core.CapabilityStateFailed || state.Error == "" || strings.Contains(state.Error, refused) {
			t.Fatal("expected a client-visible refusal without the API key")
		}
		catalog.Sync(load(t, refused))
		next := load(t, second)
		if next.Profiles["p"].CapabilitiesKey("p") != key {
			t.Fatal("rotation changed the profile identity")
		}
		catalog.Ensure(next)
		time.Sleep(time.Minute)
		synctest.Wait()
		expectCalls(t, calls, 1, "unchanged live key and different draft")
		checkLog(1)
		catalog.Sync(next)
		synctest.Wait()
		expectCalls(t, calls, 2, "live rotation")
		// A refusal arriving after another rotation belongs to the old key.
		catalog.Sync(load(t, "synthetic-third"))
		hold.send(true)
		synctest.Wait()
		expectCalls(t, calls, 3, "rotation during discovery")
		checkLog(2)
		if catalog.Snapshot().Get().Profiles[key].Choices.Kind != core.CapabilityStateReady {
			t.Fatal("latest live key did not recover discovery")
		}
	})
}

func rejectedDiscovery(t *testing.T, ctx context.Context, config *core.Config, refusals int64) (*ProfileCatalog, *atomic.Int64) {
	t.Helper()
	calls := newCalls()
	catalog := withProbe(ctx, func(id string) ProbeRun {
		return func(context.Context) (core.ProfileConfig, error) {
			if calls.Add(1) <= refusals {
				return core.ProfileConfig{}, core.RefusalPrecondition(expiredLoginProbeError)
			}
			return TestChoices(id), nil
		}
	})
	catalog.Sync(config)
	synctest.Wait()
	if !config.Profiles["p"].Enabled {
		expectCalls(t, calls, 0, "disabled at startup")
		if _, err := catalog.fetchSettled(ctx, config, "p", nil); err == nil {
			t.Fatal("expected initial rejection")
		}
	}
	time.Sleep(time.Minute)
	synctest.Wait()
	expectCalls(t, calls, 1, "parked rejection")
	return catalog, calls
}

func TestSyncRetriesClaudeAfterBaseURLRotation(t *testing.T) {
	load := secretProfileLoader(t, "claude", "ANTHROPIC_BASE_URL")
	before, after := load(t, "https://old.example"), load(t, "https://new.example")
	key := before.Profiles["p"].CapabilitiesKey("p")
	if after.Profiles["p"].CapabilitiesKey("p") != key {
		t.Fatal("endpoint rotation changed profile identity")
	}
	catalogTest(t, func(t *testing.T, ctx context.Context) {
		catalog, calls := rejectedDiscovery(t, ctx, before, 1)
		catalog.Sync(after)
		synctest.Wait()
		expectCalls(t, calls, 2, "changed endpoint with unchanged token")
		if catalog.Snapshot().Get().Profiles[key].Choices.Kind != core.CapabilityStateReady {
			t.Fatal("new endpoint did not recover discovery")
		}
	})
}

func TestSyncRetriesClaudeOnSwitchToBedrockThenBacksOff(t *testing.T) {
	load := secretProfileLoader(t, "claude", "CLAUDE_CODE_USE_BEDROCK")
	before, after := load(t, "0"), load(t, "1")
	if _, ok := before.Profiles["p"].AuthScheme().(core.AuthSchemeNativeLogin); !ok {
		t.Fatal("expected native login")
	}
	if _, ok := after.Profiles["p"].AuthScheme().(core.AuthSchemeAws); !ok {
		t.Fatal("expected Bedrock")
	}
	if before.Profiles["p"].CapabilitiesKey("p") != after.Profiles["p"].CapabilitiesKey("p") {
		t.Fatal("switch changed profile identity")
	}
	catalogTest(t, func(t *testing.T, ctx context.Context) {
		catalog, calls := rejectedDiscovery(t, ctx, before, 2)
		catalog.Sync(after)
		synctest.Wait()
		expectCalls(t, calls, 2, "switch to Bedrock")
		catalog.CredentialsChanged()
		synctest.Wait()
		expectCalls(t, calls, 2, "unchanged Bedrock during backoff")
		time.Sleep(retryDelays[0])
		synctest.Wait()
		expectCalls(t, calls, 3, "Bedrock backoff elapsed")
	})
}

func TestDisabledProfileRetriesRotatedSecretOnNamedRead(t *testing.T) {
	load := secretProfileLoader(t, "mcode", "MINIMAX_API_KEY")
	before, after := load(t, "old"), load(t, "new")
	for _, config := range []*core.Config{before, after} {
		p := config.Profiles["p"]
		p.Enabled = false
		config.Profiles["p"] = p
	}
	if before.Profiles["p"].CapabilitiesKey("p") != after.Profiles["p"].CapabilitiesKey("p") {
		t.Fatal("rotation changed disabled profile identity")
	}
	catalogTest(t, func(t *testing.T, ctx context.Context) {
		catalog, calls := rejectedDiscovery(t, ctx, before, 1)
		catalog.Sync(after)
		time.Sleep(time.Minute)
		synctest.Wait()
		expectCalls(t, calls, 1, "disabled after rotation")
		if _, err := catalog.fetchSettled(ctx, after, "p", nil); err != nil {
			t.Fatal(err)
		}
		expectCalls(t, calls, 2, "named read after rotation")
	})
}

func TestKimiDeploymentLoginWakesRejectedDiscovery(t *testing.T) {
	config, homes := homesConfig(t.TempDir(), []ProfileCandidate{{ID: "p", Kind: core.HarnessKindKimi}})
	env := map[string]string{"KIMI_CODE_BASE_URL": "https://api.kimi.ai/coding/v1", "KIMI_CODE_OAUTH_HOST": "https://auth.kimi.ai"}
	p := config.Profiles["p"]
	p.Environment = core.EnvironmentFromMap(env)
	config.Profiles["p"] = p
	auth, err := accounts.KimiRuntimeAuthResolve(homes["p"], env)
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Base(auth.CredentialsPath) == "kimi-code.json" {
		t.Fatal("expected deployment-specific credentials")
	}
	if err := os.MkdirAll(filepath.Dir(auth.CredentialsPath), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(auth.CredentialsPath, []byte(`{"access_token":"old-login"}`), 0600); err != nil {
		t.Fatal(err)
	}
	catalogTest(t, func(t *testing.T, ctx context.Context) {
		catalog, calls := rejectedDiscovery(t, ctx, &config, 1)
		if err := os.WriteFile(auth.CredentialsPath, []byte(`{"access_token":"new-login"}`), 0600); err != nil {
			t.Fatal(err)
		}
		catalog.CredentialsChanged()
		synctest.Wait()
		expectCalls(t, calls, 2, "deployment login rotated")
	})
}

func TestMissingLoginSwitchesToExternalCredentialsOnNamedRead(t *testing.T) {
	config, _ := homesConfig(t.TempDir(), []ProfileCandidate{{ID: "p", Kind: core.HarnessKindCodex}})
	profile := config.Profiles["p"]
	if err := os.MkdirAll(profile.Home, 0700); err != nil {
		t.Fatal(err)
	}
	catalogTest(t, func(t *testing.T, ctx context.Context) {
		catalog, calls := rejectedDiscovery(t, ctx, &config, 1)
		if err := os.WriteFile(filepath.Join(profile.Home, "config.toml"), []byte("model_provider = \"amazon-bedrock-runtime\"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if _, ok := profile.AuthScheme().(core.AuthSchemeAws); !ok {
			t.Fatal("expected Bedrock")
		}
		// Both credential digests are empty. Read before the home watch runs.
		if _, err := catalog.UnrestrictedCapabilities(ctx, "p"); err != nil {
			t.Fatal(err)
		}
		expectCalls(t, calls, 2, "the authentication source changed")
	})
}

func TestAntigravityADCUsesBackoffAfterNativeLoginRejection(t *testing.T) {
	load := secretProfileLoader(t, "antigravity", "AGY_ADC_AUTH")
	native, adc := load(t, ""), load(t, "true")
	if native.Profiles["p"].CapabilitiesKey("p") != adc.Profiles["p"].CapabilitiesKey("p") {
		t.Fatal("switch changed profile identity")
	}
	catalogTest(t, func(t *testing.T, ctx context.Context) {
		catalog, calls := rejectedDiscovery(t, ctx, native, 2)
		catalog.Sync(adc)
		synctest.Wait()
		expectCalls(t, calls, 2, "switch to ADC")
		time.Sleep(retryDelays[0])
		synctest.Wait()
		expectCalls(t, calls, 3, "ADC authentication can recover on backoff")
	})
}

func TestAntigravitySwitchBackToNativeDoesNotWaitForADCBackoff(t *testing.T) {
	load := secretProfileLoader(t, "antigravity", "AGY_ADC_AUTH")
	adc, native := load(t, "true"), load(t, "")
	catalogTest(t, func(t *testing.T, ctx context.Context) {
		calls := newCalls()
		catalog := withProbe(ctx, func(id string) ProbeRun {
			return func(context.Context) (core.ProfileConfig, error) {
				calls.Add(1)
				return core.ProfileConfig{}, errors.New(expiredLoginProbeError)
			}
		})
		catalog.Sync(adc)
		synctest.Wait()
		expectCalls(t, calls, 1, "ADC refused")
		catalog.Sync(native)
		synctest.Wait()
		expectCalls(t, calls, 2, "native login selected")
		time.Sleep(core.SyncInterval)
		synctest.Wait()
		expectCalls(t, calls, 2, "native login parked")
	})
}

func TestLocalReadinessPreservesMissingCredentialName(t *testing.T) {
	home := t.TempDir()
	const config = `model_provider = "proxy"
[model_providers.proxy]
name = "Proxy"
base_url = "https://example.com/v1"
wire_api = "responses"
env_key = "invalid_grant"
`
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	profile := core.NewHarnessProfile(core.HarnessKindCodex, home)
	_, err := probeProfile("proxy", &profile, nil, new(atomic.Bool))
	want, ok := core.RefusalOf(err)
	if !ok {
		t.Fatalf("expected a readiness refusal, got %v", err)
	}
	diagnostics, rejected, reason := safeDiscoveryFailure(err)
	got, ok := core.RefusalOf(reason)
	if rejected || !ok || !got.Equal(want) || !strings.Contains(diagnostics, "invalid_grant") {
		t.Fatalf("readiness failure misclassified: rejected=%t, reason=%v, diagnostics=%q", rejected, reason, diagnostics)
	}
}
