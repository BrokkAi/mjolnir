// Port of mj-worker-staging/src/worker_binary/tests.rs, part 3: project
// memory in launches, Codex catalog staging, and profile staging.

package workerstaging

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/BurntSushi/toml"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func localBareLaunchWorkspace(sessionID string) LaunchWorkspace {
	return LaunchWorkspace{SessionID: sessionID, WorkingDirectories: []string{}}
}

func TestASessionWithoutProjectMemoryLaunchesWithoutMemory(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("#1291: local bare fixture; a Windows controller runs no local bare sessions")
	}
	directory := t.TempDir()
	project := filepath.Join(directory, "project")
	makeFixtureDir(t, project)

	for index, kind := range []core.HarnessKind{core.HarnessKindClaude, core.HarnessKindCodex} {
		sessionID := fmt.Sprintf("%032x", index+1)
		workerRoot := filepath.Join(directory, "workers", sessionID)
		backend := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: workerRoot}
		profile := core.NewHarnessProfile(kind, filepath.Join(directory, kind.ID()+"-home"))
		config := core.DefaultConfig()
		settings := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateLocalBare{})
		launch := func(noProjectMemory bool) (core.WorkerLaunchConfig, *core.ProjectMemoryLaunchConfig) {
			t.Helper()
			session := store.CheckpointTestSession(sessionID)
			session.HarnessKind = kind
			session.LastProfile = kind.ID()
			session.TargetTemplateID = "localhost"
			session.ProjectDirectory = &project
			session.NoProjectMemory = noProjectMemory
			config, memory, _, err := WorkerLaunchConfig(&session, &profile, nil, &backend, localBareLaunchWorkspace(sessionID), &settings, &config)
			if err != nil {
				t.Fatal(err)
			}
			return config, memory
		}

		ordinary, ordinaryMemory := launch(false)
		if ordinary.ProjectMemory == nil || !reflect.DeepEqual(ordinary.ProjectMemory, ordinaryMemory) {
			t.Fatalf("%v: %v %v", kind, ordinary.ProjectMemory, ordinaryMemory)
		}
		if _, ok := ordinary.Environment[ClaudeDisableAutoMemoryEnv]; ok {
			t.Fatalf("%v disabled auto-memory", kind)
		}

		optedOut, optedOutMemory := launch(true)
		if optedOut.ProjectMemory != nil || optedOutMemory != nil {
			t.Fatalf("%v launched with memory", kind)
		}
		// Claude's own auto-memory is switched off, and the project's
		// identity still names its transcript directory and tool cache.
		value, ok := optedOut.Environment[ClaudeDisableAutoMemoryEnv]
		if kind == core.HarnessKindClaude {
			if !ok || value != "1" {
				t.Fatalf("%v: %q %v", kind, value, ok)
			}
		} else if ok {
			t.Fatalf("%v: %q", kind, value)
		}
		if optedOut.Environment["CLAUDE_CODE_PROJECT_DIR_NAME"] != ordinary.Environment["CLAUDE_CODE_PROJECT_DIR_NAME"] {
			t.Fatalf("%v changed the project directory name", kind)
		}
	}
}

// A borrowed child that moves into a subdirectory (or elsewhere) keeps the
// directories it left writable, apart from additional directories: review
// discovery and Muse's single-repository check read that list.
func TestBorrowedChildWorkingDirectoryKeepsLeftRootsOutOfAdditionalDirectories(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("#1291: local bare fixture; a Windows controller runs no local bare sessions")
	}
	directory := t.TempDir()
	project := filepath.Join(directory, "project")
	makeFixtureDir(t, project)
	elsewhere := filepath.Join(directory, "elsewhere")

	launch := func(kind core.HarnessKind, workingDirectories []string) (core.WorkerLaunchConfig, error) {
		t.Helper()
		sessionID := "00000000000000000000000000000abc"
		workerRoot := filepath.Join(directory, "workers", sessionID)
		backend := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: workerRoot}
		profile := core.NewHarnessProfile(kind, filepath.Join(directory, kind.ID()+"-home"))
		session := store.CheckpointTestSession(sessionID)
		session.HarnessKind = kind
		session.LastProfile = kind.ID()
		session.TargetTemplateID = "localhost"
		session.ProjectDirectory = &project
		session.Target = core.TargetLocatorLocalBare{WorkerRoot: workerRoot}
		settings := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateLocalBare{})
		config := core.DefaultConfig()
		launched, _, _, err := WorkerLaunchConfig(&session, &profile, nil, &backend, LaunchWorkspace{
			SessionID:          sessionID,
			WorkingDirectories: workingDirectories,
		}, &settings, &config)
		return launched, err
	}
	mustLaunch := func(kind core.HarnessKind, workingDirectories ...string) core.WorkerLaunchConfig {
		t.Helper()
		launched, err := launch(kind, workingDirectories)
		if err != nil {
			t.Fatal(err)
		}
		return launched
	}

	// Nested relative steps keep the owner root and the intermediate one.
	launched := mustLaunch(core.HarnessKindCodex, "crates", "foo")
	if !core.PathEqual(launched.Cwd, filepath.Join(project, "crates/foo")) {
		t.Fatalf("cwd %s", launched.Cwd)
	}
	if want := []string{project, filepath.Join(project, "crates")}; !reflect.DeepEqual(launched.WritableDirectories, want) {
		t.Fatalf("writable %q, want %q", launched.WritableDirectories, want)
	}
	if len(launched.AdditionalDirectories) != 0 {
		t.Fatalf("additional %q", launched.AdditionalDirectories)
	}

	// An absolute step leaves the owner root behind; a repeated step adds no
	// directory twice.
	launched = mustLaunch(core.HarnessKindClaude, elsewhere, ".", "sub")
	// Path equality, as Rust compares a PathBuf: `elsewhere/./sub` is it.
	if !core.PathEqual(launched.Cwd, filepath.Join(elsewhere, "sub")) {
		t.Fatalf("cwd %s", launched.Cwd)
	}
	if want := []string{project, elsewhere}; !reflect.DeepEqual(launched.WritableDirectories, want) {
		t.Fatalf("writable %q, want %q", launched.WritableDirectories, want)
	}
	if len(launched.AdditionalDirectories) != 0 {
		t.Fatalf("additional %q", launched.AdditionalDirectories)
	}

	// Muse takes one workspace root, and the preserved ones are not counted
	// among the roots it refuses.
	launched = mustLaunch(core.HarnessKindMuse, "crates")
	if want := []string{project}; !reflect.DeepEqual(launched.WritableDirectories, want) {
		t.Fatalf("writable %q, want %q", launched.WritableDirectories, want)
	}

	// A session that did not move owes nothing extra.
	if launched := mustLaunch(core.HarnessKindCodex); len(launched.WritableDirectories) != 0 {
		t.Fatalf("writable %q", launched.WritableDirectories)
	}
}

func TestProjectMemoryReplicaIsSeparateFromControllerAttachmentDirectories(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("#1291: local bare fixture; a Windows controller runs no local bare sessions")
	}
	directory := t.TempDir()
	project := filepath.Join(directory, "project")
	makeFixtureDir(t, project)

	for index, kind := range core.HarnessKindAll {
		sessionID := fmt.Sprintf("%032x", index+1)
		workerRoot := filepath.Join(directory, "workers", sessionID)
		backend := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: workerRoot}
		profile := core.NewHarnessProfile(kind, filepath.Join(directory, kind.ID()+"-home"))
		if kind == core.HarnessKindRiver {
			if runtime.GOOS != "linux" {
				continue
			}
			profile.Environment = core.EnvironmentFromMap(map[string]string{"RIVER_PILOT_HOME": t.TempDir()})
		}
		session := store.CheckpointTestSession(sessionID)
		session.HarnessKind = kind
		session.LastProfile = kind.ID()
		session.TargetTemplateID = "localhost"
		session.ProjectDirectory = &project
		session.Target = core.TargetLocatorLocalBare{WorkerRoot: workerRoot}
		config := core.DefaultConfig()
		settings := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateLocalBare{})

		launch, memory, _, err := WorkerLaunchConfig(&session, &profile, nil, &backend, localBareLaunchWorkspace(sessionID), &settings, &config)
		if err != nil {
			t.Fatal(err)
		}
		if memory == nil {
			t.Fatalf("%v: a session without the opt-out has project memory", kind)
		}
		if slices.Contains(launch.AdditionalDirectories, memory.Root) {
			t.Fatalf("%v keeps the target-local memory replica out of attachment directories", kind)
		}
		if launch.ProjectMemory == nil || launch.ProjectMemory.Root != memory.Root {
			t.Fatalf("%v retains its memory replica in the dedicated launch field", kind)
		}
	}
}

// isolatedCatalogCache is a catalog cache of the test's own, so the
// fallback path never touches the daemon's shared one.
type isolatedCatalogCache struct {
	mu      sync.Mutex
	entries map[[2]string]string
}

func newIsolatedCatalogCache() *isolatedCatalogCache {
	return &isolatedCatalogCache{entries: map[[2]string]string{}}
}

func (c *isolatedCatalogCache) Load(profileID, key string) (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	body, ok := c.entries[[2]string{profileID, key}]
	return body, ok
}

func (c *isolatedCatalogCache) Store(profileID, key, body string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries[[2]string{profileID, key}] = body
}

const zaiConfig = "model = \"glm-5.3\"\n" +
	"model_provider = \"zai\"\n" +
	"\n" +
	"[model_providers.zai]\n" +
	"base_url = \"https://api.z.ai/api/v1\"\n" +
	"env_key = \"ZAI_API_KEY\"\n" +
	"wire_api = \"responses\"\n"

const zaiCatalog = `{"models":[
    {"slug":"glm-5.3","supported_reasoning_levels":["low","high","max"]},
    {"slug":"glm-5.3-flash","supported_reasoning_levels":["low","high","max"]}
]}`

func zaiProfile(t *testing.T, home string) core.HarnessProfile {
	t.Helper()
	writeFixture(t, filepath.Join(home, "config.toml"), []byte(zaiConfig))
	profile := core.NewHarnessProfile(core.HarnessKindCodex, home)
	profile.Environment = core.EnvironmentFromMap(map[string]string{"ZAI_API_KEY": "coding-plan-key"})
	return profile
}

func readStagedCatalog(t *testing.T, staged string) core.CodexCatalog {
	t.Helper()
	contents, err := os.ReadFile(filepath.Join(staged, "models.json"))
	if err != nil {
		t.Fatal(err)
	}
	catalog, err := core.CodexCatalogParse(contents)
	if err != nil {
		t.Fatal(err)
	}
	return catalog
}

// `muse serve` never fetches its model list; it reads the list saved under
// `$XDG_DATA_HOME/muse/model-catalog` and otherwise offers one built-in
// model. The staged copy must land where the session's Muse looks.
// Hard-won: c80d1f80: Muse sessions offered only Muse's one built-in model.
func TestStagingAMuseProfileHandsItsSavedModelListToTheSessionDataDirectory(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "muse")
	saved := filepath.Join(home, ".data/muse/model-catalog/6d657461__p746268.json")
	writeFixture(t, saved, []byte(`{"schema_version":2,"rows":[]}`))
	profile := core.NewHarnessProfile(core.HarnessKindMuse, home)
	stagedHome := filepath.Join(t.TempDir(), "muse")

	if err := StageProfile(&profile, core.ProfileOnlySite(core.ThisMachineOS()), core.SkillSourcesForHome(profile.Home), stagedHome); err != nil {
		t.Fatal(err)
	}

	environment := map[string]string{}
	core.HarnessKindMuse.ConfigureHomeEnvironment(stagedHome, environment)
	if readFixture(t, filepath.Join(environment["XDG_DATA_HOME"], "muse/model-catalog/6d657461__p746268.json")) != readFixture(t, saved) {
		t.Fatal("the saved model list did not reach the session data directory")
	}
}

// Hard-won: #1320: a reviewer staged its profile without the provider's model catalog and offered OpenAI's model names
func TestStagingACustomProviderProfileWritesACatalogTheSessionCanPickFrom(t *testing.T) {
	home := t.TempDir()
	staged := t.TempDir()
	profile := zaiProfile(t, home)
	cache := newIsolatedCatalogCache()
	var asked [][2]string

	// The one staging call every session, reviewer and probe makes.
	if _, err := StageProfileWithCatalog("glm", &profile, core.SkillSourcesForHome(profile.Home), staged, core.ProfileOnlySite(core.ThisMachineOS()), CatalogNetwork{}, func(request core.CodexCatalogRequest) ([]byte, error) {
		asked = append(asked, [2]string{request.URL, request.APIKey})
		return []byte(zaiCatalog), nil
	}, cache); err != nil {
		t.Fatal(err)
	}

	if !reflect.DeepEqual(asked, [][2]string{{"https://api.z.ai/api/v1/models", "coding-plan-key"}}) {
		t.Fatalf("the provider's own key authorizes its catalog fetch: %q", asked)
	}
	catalog := readStagedCatalog(t, staged)
	if !reflect.DeepEqual(catalog.Slugs(), []string{"glm-5.3", "glm-5.3-flash"}) {
		t.Fatalf("%q", catalog.Slugs())
	}
	for _, model := range catalog.Models {
		if model["auto_review_model_override"] != "glm-5.3-flash" {
			t.Fatalf("Guardian reviews run on the newest flash model: %v", model)
		}
	}
	// The key is top-level, so Codex reads it, and the user's own lines
	// survive.
	config := readFixture(t, filepath.Join(staged, "config.toml"))
	if strings.Count(config, "model_catalog_json") != 1 {
		t.Fatalf("exactly one top-level key names the catalog: %s", config)
	}
	if !strings.Contains(config, "model_catalog_json = \"models.json\"") {
		t.Fatal(config)
	}
	for _, line := range strings.Split(zaiConfig, "\n") {
		if line != "" && !strings.Contains(config, line) {
			t.Fatalf("missing %q in %s", line, config)
		}
	}
	provider, err := core.ReadCodexProvider(staged, nil)
	if err != nil {
		t.Fatal(err)
	}
	if provider == nil || provider.ModelCatalogJSON == nil || *provider.ModelCatalogJSON != "models.json" {
		t.Fatal("Codex reads the staged catalog as a top-level key")
	}
	// The staged copy is what the session runs from, on every target.
	if fixtureExists(filepath.Join(home, "models.json")) {
		t.Fatal("the user's own profile home stays untouched")
	}
}

// `codex app-server` refuses `--profile`, so the overlay must already be
// layered into the staged `config.toml`, deep-merged as `codex -p` merges
// it, and the overlay's provider must be the one the catalog is fetched
// from. Codex silently runs without a missing overlay; Mjolnir refuses
// instead.
func TestStagingACodexProfileOverlayLayersItOverTheBaseConfiguration(t *testing.T) {
	home := t.TempDir()
	staged := t.TempDir()
	profile := zaiProfile(t, home)
	overlay := "ds"
	profile.CodexProfile = &overlay
	base := "model = \"gpt-5.5\"\n\n[mcp_servers.base]\ncommand = \"base-server\"\n\n[tui]\nnotifications = true\n"
	writeFixture(t, filepath.Join(home, "config.toml"), []byte(base))
	writeFixture(t, filepath.Join(home, "ds.config.toml"), []byte(zaiConfig+"\n[mcp_servers.overlay]\ncommand = \"overlay-server\"\n"))
	cache := newIsolatedCatalogCache()
	var asked []string

	if err := profile.EnsureReadyAt("codex-ds", core.ProfileOnlySite(core.ThisMachineOS())); err != nil {
		t.Fatal(err)
	}
	if err := StageProfile(&profile, core.ProfileOnlySite(core.ThisMachineOS()), core.SkillSourcesForHome(profile.Home), staged); err != nil {
		t.Fatal(err)
	}
	if err := StageCodexCatalog("codex-ds", &profile, staged, core.ProfileOnlySite(core.ThisMachineOS()), CatalogNetwork{}, func(request core.CodexCatalogRequest) ([]byte, error) {
		asked = append(asked, request.URL)
		return []byte(zaiCatalog), nil
	}, cache); err != nil {
		t.Fatal(err)
	}

	if !reflect.DeepEqual(asked, []string{"https://api.z.ai/api/v1/models"}) {
		t.Fatalf("%q", asked)
	}
	var config map[string]any
	if _, err := toml.Decode(readFixture(t, filepath.Join(staged, "config.toml")), &config); err != nil {
		t.Fatal(err)
	}
	if config["model"] != "glm-5.3" || config["model_provider"] != "zai" || config["model_catalog_json"] != "models.json" {
		t.Fatalf("%v", config)
	}
	servers, ok := config["mcp_servers"].(map[string]any)
	if !ok {
		t.Fatalf("%v", config)
	}
	names := make([]string, 0, len(servers))
	for name := range servers {
		names = append(names, name)
	}
	sort.Strings(names)
	if !reflect.DeepEqual(names, []string{"base", "overlay"}) {
		t.Fatalf("tables merge key by key: %v", config)
	}
	if tui, ok := config["tui"].(map[string]any); !ok || tui["notifications"] != true {
		t.Fatalf("%v", config)
	}
	if readFixture(t, filepath.Join(home, "config.toml")) != base {
		t.Fatal("the user's own configuration stays untouched")
	}

	missing := "missing"
	profile.CodexProfile = &missing
	err := profile.EnsureReadyAt("codex-missing", core.ProfileOnlySite(core.ThisMachineOS()))
	requireErrorContains(t, err, "Codex configuration in config.toml + missing.config.toml cannot be used")
	if strings.Contains(err.Error(), home) {
		t.Fatalf("the words name the home: %v", err)
	}
	if err := StageProfile(&profile, core.ProfileOnlySite(core.ThisMachineOS()), core.SkillSourcesForHome(profile.Home), t.TempDir()); err == nil {
		t.Fatal("a missing overlay was staged")
	}
}

// Hard-won: ee59e57: a valid profile catalog key caused validation failure and a duplicate staged key
func TestAProfileAuthoredCatalogIsDiscardedAndTheStagedKeyReplacesItsOwn(t *testing.T) {
	home := t.TempDir()
	staged := t.TempDir()
	profile := deepseekProfile(t, home)
	// A catalog of the profile's own, named the way Codex names one.
	writeFixture(t, filepath.Join(home, "mine.models.json"), []byte(`{"models":[
            {"slug":"deepseek-v4-pro","supported_reasoning_levels":["low","high","max"]},
            {"slug":"deepseek-private","display_name":"DeepSeek Private"}
        ]}`))
	authored := "model_catalog_json = \"mine.models.json\"\n" + readFixture(t, filepath.Join(home, "config.toml"))
	writeFixture(t, filepath.Join(home, "config.toml"), []byte(authored))

	if err := StageProfile(&profile, core.ProfileOnlySite(core.ThisMachineOS()), core.SkillSourcesForHome(profile.Home), staged); err != nil {
		t.Fatal(err)
	}
	if err := StageCodexCatalog("deepseek", &profile, staged, core.ProfileOnlySite(core.ThisMachineOS()), CatalogNetwork{}, func(core.CodexCatalogRequest) ([]byte, error) {
		return []byte(deepseekList), nil
	}, newIsolatedCatalogCache()); err != nil {
		t.Fatalf("a profile-authored catalog is merged, not refused: %v", err)
	}

	catalog := readStagedCatalog(t, staged)
	if !reflect.DeepEqual(catalog.Slugs(), []string{"deepseek-flash", "deepseek-v4-pro"}) {
		t.Fatalf("the file named by model_catalog_json is ignored; only the provider's list and the profile's models.json shape the staged catalog: %q", catalog.Slugs())
	}
	config := readFixture(t, filepath.Join(staged, "config.toml"))
	if strings.Count(config, "model_catalog_json") != 1 {
		t.Fatalf("the staged copy has one key, not a duplicate Codex would reject: %s", config)
	}
	if !strings.Contains(config, "model_catalog_json = \"models.json\"") {
		t.Fatal(config)
	}
	if strings.Contains(config, "mine.models.json") {
		t.Fatalf("no staged key points into the profile's own home: %s", config)
	}
	if readFixture(t, filepath.Join(home, "config.toml")) != authored {
		t.Fatal("the profile's own file is never modified")
	}
}

func TestAFailedCatalogFetchFallsBackToTheLastCachedCatalog(t *testing.T) {
	home := t.TempDir()
	staged := t.TempDir()
	profile := zaiProfile(t, home)
	cache := newIsolatedCatalogCache()

	if err := StageCodexCatalog("glm", &profile, staged, core.ProfileOnlySite(core.ThisMachineOS()), CatalogNetwork{}, func(core.CodexCatalogRequest) ([]byte, error) {
		return []byte(zaiCatalog), nil
	}, cache); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(staged, "models.json")); err != nil {
		t.Fatal(err)
	}

	unreachable := func(core.CodexCatalogRequest) ([]byte, error) { return nil, errors.New("the provider is unreachable") }
	if err := StageCodexCatalog("glm", &profile, staged, core.ProfileOnlySite(core.ThisMachineOS()), CatalogNetwork{}, unreachable, cache); err != nil {
		t.Fatalf("a provider outage must not block a launch: %v", err)
	}
	fallback := readStagedCatalog(t, staged)
	if slugs := fallback.Slugs(); !reflect.DeepEqual(slugs, []string{"glm-5.3", "glm-5.3-flash"}) {
		t.Fatalf("%q", slugs)
	}

	// Another key can belong to an account that is offered other models, so
	// its launch does not get that catalog (#2532).
	otherKey := profile
	otherKey.Environment = core.EnvironmentFromMap(map[string]string{"ZAI_API_KEY": "another-key"})
	requireErrorContains(t, StageCodexCatalog("glm", &otherKey, staged, core.ProfileOnlySite(core.ThisMachineOS()), CatalogNetwork{}, unreachable, cache), "no cached copy")

	// The key may come from the target's environment, and the same key finds
	// the same cached catalog (#2649).
	noKey := profile
	noKey.Environment = core.NewEnvironment()
	targetKey := core.LaunchSite{OS: core.ThisMachineOS(), Environment: map[string]string{"ZAI_API_KEY": "coding-plan-key"}}
	if err := StageCodexCatalog("glm", &noKey, staged, targetKey, CatalogNetwork{}, unreachable, cache); err != nil {
		t.Fatalf("the target's key reads the cached catalog: %v", err)
	}
	requireErrorContains(t, StageCodexCatalog("glm", &noKey, staged, core.ProfileOnlySite(core.ThisMachineOS()), CatalogNetwork{}, unreachable, cache), "ZAI_API_KEY")

	// With nothing cached for a different provider, the launch fails and
	// says which profile and URL could not be reached.
	err := StageCodexCatalog("glm", &profile, staged, core.ProfileOnlySite(core.ThisMachineOS()), CatalogNetwork{}, unreachable, newIsolatedCatalogCache())
	requireErrorContains(t, err, "glm", "https://api.z.ai/api/v1/models")
}

// Hard-won: 55b8ea7: provider catalog and discovered model rows evicted each other from SQLite
const deepseekConfig = "model = \"deepseek-v4-pro\"\n" +
	"model_provider = \"deepseek\"\n" +
	"\n" +
	"[model_providers.deepseek]\n" +
	"base_url = \"https://api.deepseek.com/v1\"\n" +
	"env_key = \"DEEPSEEK_API_KEY\"\n" +
	"wire_api = \"responses\"\n"

const deepseekList = `{"object":"list","data":[
    {"id":"deepseek-flash","object":"model","owned_by":"deepseek"},
    {"id":"deepseek-v4-pro","object":"model","owned_by":"deepseek"}
]}`

func deepseekProfile(t *testing.T, home string) core.HarnessProfile {
	t.Helper()
	writeFixture(t, filepath.Join(home, "config.toml"), []byte(deepseekConfig))
	profile := core.NewHarnessProfile(core.HarnessKindCodex, home)
	profile.Environment = core.EnvironmentFromMap(map[string]string{"DEEPSEEK_API_KEY": "deepseek-key"})
	return profile
}

func stageCatalogFor(t *testing.T, profile *core.HarnessProfile, body, staged string) (core.CodexCatalog, error) {
	t.Helper()
	if err := StageCodexCatalog("deepseek", profile, staged, core.ProfileOnlySite(core.ThisMachineOS()), CatalogNetwork{}, func(core.CodexCatalogRequest) ([]byte, error) {
		return []byte(body), nil
	}, newIsolatedCatalogCache()); err != nil {
		return core.CodexCatalog{}, err
	}
	return core.CodexCatalogParse([]byte(readFixture(t, filepath.Join(staged, "models.json"))))
}

func jsonEquals(t *testing.T, value any, expected string) bool {
	t.Helper()
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	var left, right any
	if err := json.Unmarshal(encoded, &left); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(expected), &right); err != nil {
		t.Fatal(err)
	}
	return reflect.DeepEqual(left, right)
}

func TestAPlainModelListBecomesACatalogTheProfilesOverridesRefine(t *testing.T) {
	home := t.TempDir()
	staged := t.TempDir()
	profile := deepseekProfile(t, home)
	writeFixture(t, filepath.Join(home, "models.json"), []byte(`{"models":[
            {"slug":"deepseek-v4-pro","supported_reasoning_levels":["low","high"]},
            {"slug":"deepseek-preview","display_name":"DeepSeek Preview"}
        ]}`))

	catalog, err := stageCatalogFor(t, &profile, deepseekList, staged)
	if err != nil {
		t.Fatalf("an OpenAI-format model list stages a catalog: %v", err)
	}

	if !reflect.DeepEqual(catalog.Slugs(), []string{"deepseek-flash", "deepseek-v4-pro", "deepseek-preview"}) {
		t.Fatalf("the override adds a model the provider's list omits: %q", catalog.Slugs())
	}
	if !jsonEquals(t, catalog.Models[1]["supported_reasoning_levels"], `["low","high"]`) {
		t.Fatalf("the override gives the translated entry its reasoning levels: %v", catalog.Models[1])
	}
	if catalog.Models[0]["auto_review_model_override"] != "deepseek-flash" {
		t.Fatalf("the newest flash model reviews by default: %v", catalog.Models[0])
	}
}

// Hard-won: #1267: an inline `experimental_bearer_token` provider was skipped
// for catalog staging, so no models.json and no guardian reviewer were staged.
func TestAnInlineTokenProviderStagesItsCatalogAndGuardianReviewer(t *testing.T) {
	home := t.TempDir()
	staged := t.TempDir()
	writeFixture(t, filepath.Join(home, "config.toml"), []byte("model = \"deepseek-flash\"\n"+
		"model_provider = \"deepseek\"\n"+
		"\n"+
		"[model_providers.deepseek]\n"+
		"base_url = \"https://api.deepseek.com/v1\"\n"+
		"experimental_bearer_token = \"inline-deepseek-key\"\n"+
		"wire_api = \"responses\"\n"))
	// No `env_key` and an empty environment: the key is only in
	// `config.toml`.
	profile := core.NewHarnessProfile(core.HarnessKindCodex, home)
	var asked [][2]string

	if err := StageProfile(&profile, core.ProfileOnlySite(core.ThisMachineOS()), core.SkillSourcesForHome(profile.Home), staged); err != nil {
		t.Fatal(err)
	}
	if err := StageCodexCatalog("deepseek-inline", &profile, staged, core.ProfileOnlySite(core.ThisMachineOS()), CatalogNetwork{}, func(request core.CodexCatalogRequest) ([]byte, error) {
		asked = append(asked, [2]string{request.URL, request.APIKey})
		return []byte(deepseekList), nil
	}, newIsolatedCatalogCache()); err != nil {
		t.Fatal(err)
	}

	if !reflect.DeepEqual(asked, [][2]string{{"https://api.deepseek.com/v1/models", "inline-deepseek-key"}}) {
		t.Fatalf("the provider's own catalog is fetched with the inline key: %q", asked)
	}
	catalog := readStagedCatalog(t, staged)
	if catalog.Models[0]["auto_review_model_override"] != "deepseek-flash" {
		t.Fatal("the guardian reviewer is stamped for an inline-token profile too")
	}
	stagedConfig := readFixture(t, filepath.Join(staged, "config.toml"))
	if !strings.Contains(stagedConfig, "model_catalog_json = \"models.json\"") {
		t.Fatalf("the staged configuration points at the staged catalog: %s", stagedConfig)
	}
	if !strings.Contains(stagedConfig, "experimental_bearer_token = \"inline-deepseek-key\"") {
		t.Fatalf("the staged home still carries the key the session authenticates with: %s", stagedConfig)
	}
}

func TestStageGrokProfileCopiesAuthenticationAndAgentIdentity(t *testing.T) {
	home := t.TempDir()
	writeFixture(t, filepath.Join(home, "auth.json"), []byte("{\"https://auth.x.ai::1\":{}}"))
	writeFixture(t, filepath.Join(home, "agent_id"), []byte("stable-agent-id"))
	writeFixture(t, filepath.Join(home, "config.toml"), []byte("model = \"grok-4.6\"\n"))
	// Native session storage is checkpointed, never staged.
	writeFixture(t, filepath.Join(home, "sessions/session_search.sqlite"), []byte("x"))
	staged := t.TempDir()
	profile := core.NewHarnessProfile(core.HarnessKindGrok, home)

	if err := StageProfile(&profile, core.ProfileOnlySite(core.ThisMachineOS()), core.SkillSourcesForHome(profile.Home), staged); err != nil {
		t.Fatal(err)
	}

	if readFixture(t, filepath.Join(staged, "agent_id")) != "stable-agent-id" {
		t.Fatal("the agent identity changed")
	}
	if !isFile(filepath.Join(staged, "auth.json")) || !isFile(filepath.Join(staged, "config.toml")) {
		t.Fatal("authentication or configuration was not staged")
	}
	if fixtureExists(filepath.Join(staged, "sessions")) {
		t.Fatal("native session storage was staged")
	}
}

func TestStageClaudeProfilePreservesRolloutIdentity(t *testing.T) {
	home := t.TempDir()
	identity := `{
            "machineID": "stable-machine",
            "userID": "stable-user",
            "cachedGrowthBookFeatures": {
                "tengu_velvet_mallet_fable_5": true
            }
        }`
	writeFixture(t, filepath.Join(home, ".claude.json"), []byte(identity))
	staged := t.TempDir()
	profile := core.NewHarnessProfile(core.HarnessKindClaude, home)

	if err := StageProfile(&profile, core.ProfileOnlySite(core.ThisMachineOS()), core.SkillSourcesForHome(profile.Home), staged); err != nil {
		t.Fatal(err)
	}

	if readFixture(t, filepath.Join(staged, ".claude.json")) != identity {
		t.Fatal("the rollout identity changed")
	}
}

func TestStagingReproducesTheSkillsTreeTheSyncWillPush(t *testing.T) {
	// The launch stage and the credential sync must agree byte for byte:
	// the first reconciliation replaces the whole tree, so a stage the sync
	// does not reproduce would have its managed skills wiped a minute later.
	home := t.TempDir()
	writeFixture(t, filepath.Join(home, "skills/review/SKILL.md"), []byte("review skill\n"))
	writeFixture(t, filepath.Join(home, "skills/mj/SKILL.md"), []byte("the user's own\n"))

	staged := t.TempDir()
	profile := core.NewHarnessProfile(core.HarnessKindClaude, home)

	if err := StageProfile(&profile, core.ProfileOnlySite(core.ThisMachineOS()), core.SkillSourcesForHome(profile.Home), staged); err != nil {
		t.Fatal(err)
	}
	if err := StageManagedSkills(profile.Kind, staged, core.SkillsScopeLocalhost); err != nil {
		t.Fatal(err)
	}

	expected, err := core.SessionSkills(profile.Kind, home, core.SkillsArchiveFormatGzip, core.SkillsScopeLocalhost)
	if err != nil {
		t.Fatal(err)
	}
	installed, err := core.CollectSkills(profile.Kind, staged)
	if err != nil {
		t.Fatal(err)
	}
	if installed.Fingerprint() != expected.Fingerprint() || !reflect.DeepEqual(installed, expected) {
		t.Fatal("the staged skills differ from what the sync pushes")
	}
	if readFixture(t, filepath.Join(staged, "skills/review/SKILL.md")) != "review skill\n" {
		t.Fatal("the user's skill changed")
	}
	if readFixture(t, filepath.Join(staged, "skills/mj/SKILL.md")) == "the user's own\n" {
		t.Fatal("the managed mj skill kept the user's copy")
	}
}

// codexPathGrantConfig holds every place a Codex config can name a path.
const codexPathGrantConfig = `# the person's own comment
model = "example"
default_permissions = "team"
[permissions.personal]
extends = ":workspace"
[permissions.personal.filesystem]
glob_scan_max_depth = 3
":workspace_roots" = "write"
":tmpdir" = { "scratch" = "write" }
"/home/user/cache" = "write"
"~/cache" = "write"
"relative/path" = "read"
"C:\\cache" = "write"
"//server/share" = "read"
"/etc/secret" = "deny"
"/home/user/.ssh" = "none"
"~/.aws" = "deny"
"D:\\secret" = "deny"
"/srv/mixed" = { "public" = "read", "*.key" = "deny" }
"/srv/open" = { "." = "write" }
[permissions.personal.workspace_roots]
"/home/user/other" = true
"/home/user/off" = false
[permissions.personal.network.unix_sockets]
"/run/docker.sock" = "allow"
"/run/other.sock" = "deny"
[permissions.team.filesystem]
"/srv/team" = "read"
[features.network_proxy.unix_sockets]
"/run/proxy.sock" = "allow"
[sandbox_workspace_write]
network_access = true
writable_roots = ["/mnt/data"]
[other]
value = "preserved"
`

// A path in a profile names a place on the machine the profile belongs to, so
// a session anywhere else must not be given access to whatever its own machine
// has there. A denial stays where the target can express it.
func TestCodexPathGrantsStayOnTheProfilesOwnMachine(t *testing.T) {
	ssh := func(os core.SshHostOs) *core.SshTarget {
		target := core.SshTargetFromSshConnection(&core.SshConnection{Host: "host.test", Os: os})
		return &target
	}
	const granted = "//server/share /home/user/cache /home/user/other /mnt/data /run/docker.sock /run/proxy.sock /srv/mixed /srv/open /srv/team C:\\cache relative/path ~/cache"
	posix := strings.Fields(strings.Replace(granted, "C:\\cache", "C:\\cache D:\\secret", 1))
	windows := strings.Fields(strings.NewReplacer("/home/user/cache", "/etc/secret /home/user/.ssh /home/user/cache /home/user/off",
		"/run/proxy.sock", "/run/other.sock /run/proxy.sock").Replace(granted))
	for name, test := range map[string]struct {
		backend core.TargetsTargetLocator
		omitted []string
	}{
		"local bare":           {core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare}, nil},
		"local Podman":         {core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalPodman}, posix},
		"local Docker":         {core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalDocker}, posix},
		"Apple container":      {core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorAppleContainer}, posix},
		"SSH bare":             {core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: ssh(core.SshHostOsPosix)}, posix},
		"SSH host bare":        {core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshHostBare, SSH: ssh(core.SshHostOsPosix)}, posix},
		"SSH Podman":           {core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshPodman, SSH: ssh(core.SshHostOsPosix)}, posix},
		"EC2":                  {core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorAwsEc2}, posix},
		"SSH bare, on Windows": {core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: ssh(core.SshHostOsWindows)}, windows},
	} {
		t.Run(name, func(t *testing.T) {
			home := t.TempDir()
			path := filepath.Join(home, "config.toml")
			writeFixture(t, path, []byte(codexPathGrantConfig))
			omitted, err := OmitProfilePathGrants(core.HarnessKindCodex, home, &test.backend)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(omitted, test.omitted) {
				t.Fatalf("omitted %q, want %q", omitted, test.omitted)
			}
			staged := readFixture(t, path)
			if len(omitted) == 0 {
				if staged != codexPathGrantConfig {
					t.Fatalf("the config changed though nothing was omitted:\n%s", staged)
				}
				return
			}
			var got, want map[string]any
			if _, err := toml.Decode(staged, &got); err != nil {
				t.Fatal(err)
			}
			denied := `"/etc/secret" = "deny"
"/home/user/.ssh" = "none"
"/srv/mixed" = { "*.key" = "deny" }
`
			roots, sockets := `"/home/user/off" = false`, `"/run/other.sock" = "deny"`
			if test.backend.HostOS().IsWindows() {
				denied, roots, sockets = `"D:\\secret" = "deny"`, "", ""
			}
			if _, err := toml.Decode(fmt.Sprintf(`model = "example"
default_permissions = "team"
[permissions.personal]
extends = ":workspace"
[permissions.personal.filesystem]
glob_scan_max_depth = 3
":workspace_roots" = "write"
":tmpdir" = { "scratch" = "write" }
"~/.aws" = "deny"
%s
[permissions.personal.workspace_roots]
%s
[permissions.personal.network.unix_sockets]
%s
[permissions.team.filesystem]
[features.network_proxy.unix_sockets]
[sandbox_workspace_write]
network_access = true
[other]
value = "preserved"
`, denied, roots, sockets), &want); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("staged config = %v\nwant %v", got, want)
			}
		})
	}
}

func TestStagingInheritsMissingInstructionsOnly(t *testing.T) {
	for _, kind := range []core.HarnessKind{core.HarnessKindCodex, core.HarnessKindClaude, core.HarnessKindCopilot, core.HarnessKindKimi} {
		t.Run(string(kind), func(t *testing.T) {
			profile := core.NewHarnessProfile(kind, t.TempDir())
			defaultHome := t.TempDir()
			name := kind.AgentInstructionsFile()
			writeFixture(t, filepath.Join(defaultHome, name), []byte("host guidance"))
			for _, private := range []string{"auth.json", "config.toml", "settings.json", "config.json", ".credentials.json", "SYSTEM.md", "instructions.md"} {
				writeFixture(t, filepath.Join(defaultHome, private), []byte("{}"))
			}
			stage := func(want string) {
				t.Helper()
				staged := t.TempDir()
				if err := StageProfile(&profile, core.ProfileOnlySite(core.ThisMachineOS()), core.SkillSourcesForHome(defaultHome), staged); err != nil {
					t.Fatal(err)
				}
				if err := AppendStagedInstructions(kind, staged, "session note"); err != nil {
					t.Fatal(err)
				}
				if got := readFixture(t, filepath.Join(staged, name)); got != want {
					t.Fatalf("staged %s = %q, want %q", name, got, want)
				}
				if files, err := os.ReadDir(staged); err != nil || len(files) != 1 {
					t.Fatalf("expected only instructions, got %v, %v", files, err)
				}
			}
			stage("host guidance\n\nsession note")
			own := filepath.Join(profile.Home, name)
			if fixtureExists(own) || readFixture(t, filepath.Join(defaultHome, name)) != "host guidance" {
				t.Fatal("staging changed a source home")
			}
			if kind == core.HarnessKindCodex {
				writeFixture(t, filepath.Join(defaultHome, "AGENTS.override.md"), []byte("host override"))
				stage("host override\n\nsession note")
				override := filepath.Join(profile.Home, "AGENTS.override.md")
				writeFixture(t, override, []byte("profile override"))
				stage("profile override\n\nsession note")
				writeFixture(t, own, []byte("profile guidance"))
				stage("profile override\n\nsession note")
				writeFixture(t, override, []byte(" \n"))
			}
			writeFixture(t, own, []byte("profile guidance"))
			stage("profile guidance\n\nsession note")
			writeFixture(t, own, nil)
			stage("session note")
		})
	}
}

func TestDshReadinessNamesInheritedInstructions(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	profile := core.NewHarnessProfile(core.HarnessKindDsh, t.TempDir())
	profile.Environment = core.EnvironmentFromMap(map[string]string{"DEEPSEEK_API_KEY": "sk-dummy"})
	path := filepath.Join(home, ".dsh", "AGENTS.md")
	writeFixture(t, path, []byte{0xff})
	err := profile.EnsureReadyAt("dsh", core.ProfileOnlySite(core.ThisMachineOS()))
	if err == nil || !strings.Contains(err.Error(), "the AGENTS.md inherited from the default DSH home is not UTF-8 text") || strings.Contains(err.Error(), path) {
		t.Fatalf("expected a refusal naming AGENTS.md without its path, got %v", err)
	}
	if cause := strings.Join(core.ErrorChain(err), ": "); !strings.Contains(cause, path) {
		t.Fatalf("expected the cause to name %s, got %s", path, cause)
	}
}

func TestInheritedProfileDirectories(t *testing.T) {
	for _, tc := range []struct {
		kind core.HarnessKind
		dir  string
	}{
		{core.HarnessKindCodex, "rules"},
		{core.HarnessKindMuse, "rules"},
		{core.HarnessKindMuseNative, "rules"},
		{core.HarnessKindClaude, "plugins"},
		{core.HarnessKindGrok, "plugins"},
		{core.HarnessKindKimi, "agents"},
		{core.HarnessKindKimi, "plugins"},
		{core.HarnessKindCopilot, "agents"},
	} {
		t.Run(string(tc.kind)+"/"+tc.dir, func(t *testing.T) {
			defaultHome := t.TempDir()
			profile := core.NewHarnessProfile(tc.kind, t.TempDir())
			writeFixture(t, filepath.Join(defaultHome, tc.dir, "default", "entry"), []byte("inherited"))
			stage := func() string {
				t.Helper()
				dest := t.TempDir()
				if err := StageProfile(&profile, core.ProfileOnlySite(core.ThisMachineOS()), core.SkillSourcesForHome(defaultHome), dest); err != nil {
					t.Fatal(err)
				}
				return filepath.Join(dest, tc.dir)
			}
			if readFixture(t, filepath.Join(stage(), "default", "entry")) != "inherited" {
				t.Fatal("missing inherited content")
			}
			own := filepath.Join(profile.Home, tc.dir)
			makeFixtureDir(t, own)
			if entries, err := os.ReadDir(stage()); err != nil || len(entries) != 0 {
				t.Fatalf("empty profile directory should opt out, got %v, %v", entries, err)
			}
			writeFixture(t, filepath.Join(own, "selected"), []byte("local"))
			staged := stage()
			if fixtureExists(filepath.Join(staged, "default")) || readFixture(t, filepath.Join(staged, "selected")) != "local" {
				t.Fatal("profile must replace the entire default directory")
			}
		})
	}
}

func TestClaudeLoginDeliveryAtLaunchSite(t *testing.T) {
	root := t.TempDir()
	t.Setenv("MJ_CONFIG_DIR", root)
	t.Setenv("MJ_DATA_DIR", root)
	const id = "0123456789abcdef0123456789abcdef"
	writeFixture(t, core.ClaudeOauthTokenPath("claude"), []byte("sk-ant-oat01-stored"))
	home := filepath.Join(root, "home")
	writeFixture(t, filepath.Join(home, ".credentials.json"), []byte(`{"claudeAiOauth":{"accessToken":"access","refreshToken":"refresh"}}`))
	writeFixture(t, filepath.Join(home, ".claude.json"), []byte("{}"))
	check := func(t *testing.T, profileEnv, targetEnv map[string]string, want bool) {
		profile := core.NewHarnessProfile(core.HarnessKindClaude, home)
		profile.Environment = core.EnvironmentFromMap(profileEnv)
		settings := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateLocalBare{})
		settings.Environment = targetEnv
		site, err := settings.LaunchSite(false)
		if err != nil {
			t.Fatal(err)
		}
		stage := t.TempDir()
		if _, err := StageProfileWithCatalog("claude", &profile, core.SkillSources{}, stage, site, CatalogNetwork{}, nil, nil); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(filepath.Join(stage, ".claude.json")); err != nil {
			t.Error(err)
		}
		login, err := os.ReadFile(filepath.Join(stage, ".credentials.json"))
		if want {
			if err != nil || !strings.Contains(string(login), "access") || strings.Contains(string(login), "refreshToken") {
				t.Errorf("incorrect staged login %s %v", login, err)
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			t.Errorf("cloud launch received login file (read error %v)", err)
		}
		session := store.CheckpointTestSession(id)
		session.HarnessKind = profile.Kind
		session.LastProfile = "claude"
		session.TargetTemplateID = "localhost"
		session.ProjectDirectory = &root
		backend := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: filepath.Join(root, "workers", id)}
		config := core.DefaultConfig()
		launch, _, _, err := WorkerLaunchConfig(&session, &profile, nil, &backend, localBareLaunchWorkspace(id), &settings, &config)
		if err != nil {
			t.Fatal(err)
		}
		token, ok := launch.Environment[core.ClaudeOauthTokenEnv]
		if ok != want || (want && token != "sk-ant-oat01-stored") {
			t.Errorf("setup token present = %v, want %v", ok, want)
		}
	}
	t.Run("login", func(t *testing.T) { check(t, nil, nil, true) })
	for _, provider := range []string{"BEDROCK", "VERTEX", "FOUNDRY"} {
		env := map[string]string{"CLAUDE_CODE_USE_" + provider: "1"}
		t.Run(provider+"/profile", func(t *testing.T) { check(t, env, nil, false) })
		t.Run(provider+"/target", func(t *testing.T) { check(t, nil, env, false) })
	}
}

func TestMuseNitroWorkspaceRoots(t *testing.T) {
	session := store.CheckpointTestSession("00000000000000000000000000000abc")
	session.TargetTemplateID = "nitro"
	session.HarnessKind = core.HarnessKindMuse
	session.LastProfile = "muse"
	profile := core.NewHarnessProfile(session.HarnessKind, t.TempDir())
	containerID, err := core.ResourceName(session.ID)
	if err != nil {
		t.Fatal(err)
	}
	backend := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshNitro, SSH: &core.SshTarget{Destination: "builder"}, ContainerID: containerID}
	config := core.DefaultConfig()
	config.Targets["nitro"] = core.TargetTemplateSshNitro{SSH: core.SshConnection{Host: "builder"}, ContainerTemplate: core.ContainerTemplate{Image: "test"}}
	settings := core.TargetRuntimeSettingsFromTemplate(config.Targets["nitro"])
	settings.ContainerSettings = &core.ContainerSettings{AdditionalMounts: []core.AdditionalMount{{Source: t.TempDir(), Destination: "/extra", Access: core.MountAccessRo}}}
	session.TargetRuntime = &settings
	first, second := "example/first", "example/second"
	bundle := core.ProjectBundle{PrimaryRepo: "first", Repositories: []core.ProjectRepository{{ID: "first", Github: &first, Destination: "first"}}}
	launch := func() (core.WorkerLaunchConfig, error) {
		got, _, _, err := WorkerLaunchConfig(&session, &profile, &bundle, &backend, LaunchWorkspace{SessionID: session.ID}, &settings, &config)
		return got, err
	}
	if got, err := launch(); err != nil || len(got.AdditionalDirectories) != 0 {
		t.Errorf("single repository directories %v, %v", got.AdditionalDirectories, err)
	}
	bundle.Repositories = append(bundle.Repositories, core.ProjectRepository{ID: "second", Github: &second, Destination: "second"})
	if _, err := launch(); err == nil || !strings.Contains(err.Error(), "multiple workspace roots") {
		t.Errorf("second repository: %v", err)
	}
}

// The worker removes GH_TOKEN and GITHUB_TOKEN from every harness, and the
// GitHub Enterprise variables from a session that withholds GitHub
// credentials, so the daemon must not send either to a provider's catalog on
// the harness's behalf, whether the profile or the target supplies it. A
// session with GitHub credentials keeps the Enterprise variables (#3378).
func TestStagingNeverSendsAWithheldGithubTokenToTheProviderCatalog(t *testing.T) {
	for _, tc := range []struct {
		envKey              string
		noGithubCredentials bool
		withheld            bool
	}{
		{"GITHUB_TOKEN", false, true},
		{"GH_TOKEN", false, true},
		{"GITHUB_TOKEN", true, true},
		{"GH_ENTERPRISE_TOKEN", true, true},
		{"GITHUB_ENTERPRISE_TOKEN", true, true},
		{"GH_ENTERPRISE_TOKEN", false, false},
		{"GITHUB_ENTERPRISE_TOKEN", false, false},
	} {
		for _, site := range []struct {
			profile map[string]string
			target  map[string]string
		}{
			{profile: map[string]string{tc.envKey: "ghp_secret"}},
			{target: map[string]string{tc.envKey: "ghp_secret"}},
		} {
			home := t.TempDir()
			writeFixture(t, filepath.Join(home, "config.toml"), []byte(strings.Replace(zaiConfig, "ZAI_API_KEY", tc.envKey, 1)))
			profile := core.NewHarnessProfile(core.HarnessKindCodex, home)
			profile.Environment = core.EnvironmentFromMap(site.profile)
			launch := core.LaunchSite{OS: core.ThisMachineOS(), Environment: site.target, NoGithubCredentials: tc.noGithubCredentials}
			var sent []string
			err := StageCodexCatalog("github-models", &profile, t.TempDir(), launch, CatalogNetwork{}, func(request core.CodexCatalogRequest) ([]byte, error) {
				sent = append(sent, request.APIKey)
				return []byte(zaiCatalog), nil
			}, newIsolatedCatalogCache())
			if tc.withheld {
				if len(sent) != 0 {
					t.Errorf("env_key %s from %+v, credential-free %v: staging sent the withheld token to /models", tc.envKey, site, tc.noGithubCredentials)
				}
				if err == nil {
					t.Errorf("env_key %s from %+v, credential-free %v: staging succeeded without the provider's key", tc.envKey, site, tc.noGithubCredentials)
				}
				continue
			}
			if err != nil || len(sent) != 1 || sent[0] != "ghp_secret" {
				t.Errorf("env_key %s from %+v with GitHub credentials: sent %q, err %v", tc.envKey, site, sent, err)
			}
		}
	}
}
