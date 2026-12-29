// Port of mj-setup/src/setup/startup/tests.rs.

package setup

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/BurntSushi/toml"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// runSetupWithDiscovery is the `#[cfg(test)]` entry of startup.rs: a setup
// transaction whose discovery and welcome callbacks the test supplies.
func runSetupWithDiscovery(
	configPath string,
	instanceData string,
	cancelled func() bool,
	accepted func(),
	discover func() ([]DiscoveredHome, *string, error),
) (client.FirstRunSetupReport, bool, error) {
	return runSetupTransaction(configPath, instanceData, cancelled, accepted, func() error { return nil }, discover)
}

func startupHomes(directory string, kinds ...core.HarnessKind) []DiscoveredHome {
	homes := []DiscoveredHome{}
	for _, kind := range kinds {
		homes = append(homes, DiscoveredHome{
			Kind: kind,
			Path: filepath.Join(directory, "custom-"+kind.ID()),
		})
	}
	return homes
}

func startupRepository() *string {
	repository := "BrokkAi/mjolnir"
	return &repository
}

func startupNever(t *testing.T, message string) func() {
	return func() { t.Fatal(message) }
}

func startupNoDiscovery(t *testing.T, message string) func() ([]DiscoveredHome, *string, error) {
	return func() ([]DiscoveredHome, *string, error) {
		t.Fatal(message)
		return nil, nil, nil
	}
}

func notCancelled() bool { return false }

func mustReadFile(t *testing.T, path string) []byte {
	t.Helper()
	contents, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return contents
}

func mustLoadConfig(t *testing.T, path string) core.Config {
	t.Helper()
	config, err := core.ConfigLoadFrom(path)
	if err != nil {
		t.Fatal(err)
	}
	return config
}

func TestFirstRunAddsCodexClaudeOrBothEvenBeforeLogin(t *testing.T) {
	for _, kinds := range [][]core.HarnessKind{
		{core.HarnessKindCodex},
		{core.HarnessKindClaude},
		{core.HarnessKindCodex, core.HarnessKindClaude},
	} {
		directory := t.TempDir()
		path := filepath.Join(directory, "config.toml")
		profiles := startupHomes(directory, kinds...)
		report, ran, err := runSetupWithDiscovery(path, directory, notCancelled, func() {},
			func() ([]DiscoveredHome, *string, error) { return slices.Clone(profiles), startupRepository(), nil })
		if err != nil || !ran {
			t.Fatalf("%v %v", ran, err)
		}
		config := mustLoadConfig(t, path)
		if len(config.Profiles) != len(kinds) {
			t.Fatalf("%d profiles for %v", len(config.Profiles), kinds)
		}
		for _, profile := range profiles {
			found := false
			for _, saved := range config.Profiles {
				if saved.Kind == profile.Kind && saved.Home == profile.Path && saved.Enabled {
					found = true
				}
			}
			if !found {
				t.Fatalf("%v is not saved enabled in %v", profile, config.Profiles)
			}
		}
		var bundle core.ProjectBundle
		for _, candidate := range config.Bundles {
			bundle = candidate
			break
		}
		if github := bundle.Repositories[0].Github; github == nil || *github != "BrokkAi/mjolnir" {
			t.Fatalf("%v", github)
		}
		if len(report.Agents) != len(kinds) {
			t.Fatalf("%v", report.Agents)
		}
		if got := mustReadFile(t, filepath.Join(directory, "setup-state")); string(got) != "complete\n" {
			t.Fatalf("%q", got)
		}
		before := mustReadFile(t, path)
		_, ran, err = runSetupWithDiscovery(path, directory, notCancelled, startupNever(t, "welcome repeated"),
			startupNoDiscovery(t, "discovery repeated"))
		if err != nil || ran {
			t.Fatalf("%v %v", ran, err)
		}
		if got := mustReadFile(t, path); string(got) != string(before) {
			t.Fatalf("%q != %q", got, before)
		}
	}
}

func TestAutomaticSetupLeavesExistingInstallationsAndCommentsUntouched(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "config.toml")
	body := "version = 2\n# Keep my custom target\n[targets.custom]\nkind = 'local-bare'\n"
	if err := os.WriteFile(path, []byte(body), 0o666); err != nil {
		t.Fatal(err)
	}
	_, ran, err := runSetupWithDiscovery(path, directory, notCancelled, startupNever(t, "old installation welcomed"),
		startupNoDiscovery(t, "old installation discovered"))
	if err != nil || ran {
		t.Fatalf("%v %v", ran, err)
	}
	if got := string(mustReadFile(t, path)); got != body {
		t.Fatalf("%q", got)
	}
}

// Hard-won: 1c14f7b9b: discovery ran only on the first launch, so agents installed later never got profiles.
func TestEveryLaunchAddsNewlyInstalledAgentsAndKeepsDisabledProfilesOff(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "config.toml")
	installed := startupHomes(directory, core.HarnessKindCodex)
	if _, ran, err := runSetupWithDiscovery(path, directory, notCancelled, func() {},
		func() ([]DiscoveredHome, *string, error) { return slices.Clone(installed), nil, nil }); err != nil || !ran {
		t.Fatalf("%v %v", ran, err)
	}
	if _, _, err := core.ConfigUpdateTo(path, func(config *core.Config) (struct{}, error) {
		for id, profile := range config.Profiles {
			profile.Enabled = false
			config.Profiles[id] = profile
		}
		return struct{}{}, nil
	}); err != nil {
		t.Fatal(err)
	}
	before := mustReadFile(t, path)
	added, err := addProfilesFor(path, installed, notCancelled)
	if err != nil || len(added) != 0 {
		t.Fatalf("%v %v", added, err)
	}
	if got := mustReadFile(t, path); string(got) != string(before) {
		t.Fatalf("%q != %q", got, before)
	}

	later := startupHomes(directory, core.HarnessKindCodex, core.HarnessKindClaude)
	// A Codex profile overlay written into the same home later.
	overlay := later[0]
	overlayName := "ds"
	overlay.CodexProfile = &overlayName
	later = append(later, overlay)
	added, err = addProfilesFor(path, later, notCancelled)
	if err != nil {
		t.Fatal(err)
	}
	config := mustLoadConfig(t, path)
	if !slices.Equal(added, []string{"claude", "codex-ds"}) {
		t.Fatalf("%v", added)
	}
	if config.Profiles["claude"].Kind != core.HarnessKindClaude {
		t.Fatalf("%v", config.Profiles["claude"])
	}
	if got := config.Profiles["codex-ds"].CodexProfile; got == nil || *got != "ds" {
		t.Fatalf("%v", got)
	}
	if config.Profiles["codex-ds"].Home != later[0].Path {
		t.Fatalf("%q != %q", config.Profiles["codex-ds"].Home, later[0].Path)
	}
	if len(config.Profiles) != 3 {
		t.Fatalf("%d", len(config.Profiles))
	}
	for id, profile := range config.Profiles {
		if profile.Enabled != slices.Contains(added, id) {
			t.Fatalf("%s enabled=%v, added=%v", id, profile.Enabled, added)
		}
	}
	again, err := addProfilesFor(path, later, notCancelled)
	if err != nil || len(again) != 0 {
		t.Fatalf("the overlay's profile is not added again on the next launch: %v %v", again, err)
	}
}

// Hard-won: 1c14f7b9b: automatic detection added a managed harness's conventional home as a second profile.
func TestAutomaticDetectionLeavesAConfiguredHarnessConventionalHomeAlone(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "config.toml")
	managed := startupHomes(directory, core.HarnessKindKimi)
	if _, ran, err := runSetupWithDiscovery(path, directory, notCancelled, func() {},
		func() ([]DiscoveredHome, *string, error) { return managed, nil, nil }); err != nil || !ran {
		t.Fatalf("%v %v", ran, err)
	}

	conventional := DiscoveredHome{
		Kind:          core.HarnessKindKimi,
		Path:          filepath.Join(directory, ".kimi-code"),
		Conventional:  true,
		Authenticated: true,
	}
	added, err := addProfilesFor(path, []DiscoveredHome{conventional}, notCancelled)
	if err != nil || len(added) != 0 {
		t.Fatalf("the harness's own conventional home is not a second installation: %v %v", added, err)
	}
	if got := len(mustLoadConfig(t, path).Profiles); got != 1 {
		t.Fatalf("%d", got)
	}

	// A home named by the harness's own home variable is a distinct
	// installation and is still added.
	named := DiscoveredHome{
		Kind:          core.HarnessKindKimi,
		Path:          filepath.Join(directory, "work/kimi"),
		Authenticated: true,
	}
	added, err = addProfilesFor(path, []DiscoveredHome{named}, notCancelled)
	if err != nil || !slices.Equal(added, []string{"kimi-2"}) {
		t.Fatalf("%v %v", added, err)
	}
}

// Hard-won: e473d344a: a detected DSH profile ignored a key kept in secrets.toml and reported itself unauthenticated.
func TestADetectedDshProfileTakesItsKeyFromSecretsTomlWhenItIsThere(t *testing.T) {
	for _, withSecret := range []bool{true, false} {
		directory := t.TempDir()
		path := filepath.Join(directory, "config.toml")
		if withSecret {
			if err := os.WriteFile(filepath.Join(directory, "secrets.toml"), []byte("DEEPSEEK_API_KEY = \"sk-test\"\n"), 0o666); err != nil {
				t.Fatal(err)
			}
		}
		// The first run and every later launch build profiles the same way.
		if _, ran, err := runSetupWithDiscovery(path, directory, notCancelled, func() {},
			func() ([]DiscoveredHome, *string, error) {
				return startupHomes(directory, core.HarnessKindDsh), nil, nil
			}); err != nil || !ran {
			t.Fatalf("%v %v", ran, err)
		}
		later := startupHomes(directory, core.HarnessKindDsh, core.HarnessKindCodex)
		laterDsh := later[0]
		laterDsh.Path = filepath.Join(directory, "another-dsh")
		if _, err := addProfilesFor(path, []DiscoveredHome{later[1], laterDsh}, notCancelled); err != nil {
			t.Fatal(err)
		}

		var written map[string]any
		if _, err := toml.Decode(string(mustReadFile(t, path)), &written); err != nil {
			t.Fatal(err)
		}
		profiles := written["profiles"].(map[string]any)
		reference := func(id string) *string {
			environment, ok := profiles[id].(map[string]any)["environment"].(map[string]any)
			if !ok {
				return nil
			}
			value, ok := environment["DEEPSEEK_API_KEY"].(map[string]any)
			if !ok {
				return nil
			}
			secret, ok := value["from_secret"].(string)
			if !ok {
				return nil
			}
			return &secret
		}
		var expected *string
		if withSecret {
			key := "DEEPSEEK_API_KEY"
			expected = &key
		}
		for id, label := range map[string]string{"dsh": "first run", "dsh-2": "later launch"} {
			got := reference(id)
			if (got == nil) != (expected == nil) || (got != nil && *got != *expected) {
				t.Fatalf("%s: %v != %v (withSecret=%v)", label, got, expected, withSecret)
			}
		}
		if _, has := profiles["codex"].(map[string]any)["environment"]; has {
			t.Fatal("a harness with a login of its own gets no key entry")
		}
	}
}

func TestSetupWithoutAnAgentOrRepositoryStillCompletesOnce(t *testing.T) {
	directory := filepath.Join(t.TempDir(), "data")
	path := filepath.Join(directory, "config.toml")
	report, ran, err := runSetupWithDiscovery(path, directory, notCancelled, func() {},
		func() ([]DiscoveredHome, *string, error) { return []DiscoveredHome{}, nil, nil })
	if err != nil || !ran {
		t.Fatalf("%v %v", ran, err)
	}
	if err := core.CheckOwnerOnlyPath(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	if got := report.Summary(); !slices.Equal(got, []string{"No coding agent found yet. Mjolnir can install one and sign you in."}) {
		t.Fatalf("%q", got)
	}
	if got := len(mustLoadConfig(t, path).Profiles); got != 0 {
		t.Fatalf("%d", got)
	}
	if _, err := os.Stat(filepath.Join(directory, "setup-state")); err != nil {
		t.Fatal(err)
	}
}

func TestInterruptedSetupRecoversAfterConfigurationWasAlreadySaved(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "config.toml")
	discovered := startupHomes(directory, core.HarnessKindClaude)
	repository := startupRepository()
	if err := BuildConfig(discovered, repository).SaveTo(path); err != nil {
		t.Fatal(err)
	}
	if err := core.AtomicWrite(filepath.Join(directory, "setup-state"), []byte("pending\n")); err != nil {
		t.Fatal(err)
	}
	if _, ran, err := runSetupWithDiscovery(path, directory, notCancelled, func() {},
		func() ([]DiscoveredHome, *string, error) { return discovered, repository, nil }); err != nil || !ran {
		t.Fatalf("%v %v", ran, err)
	}
	config := mustLoadConfig(t, path)
	if len(config.Profiles) != 1 || len(config.Bundles) != 1 {
		t.Fatalf("%v %v", config.Profiles, config.Bundles)
	}
	if got := mustReadFile(t, filepath.Join(directory, "setup-state")); string(got) != "complete\n" {
		t.Fatalf("%q", got)
	}
}

func TestFailedDiscoveryIsRetryableAndNeverMarksSetupComplete(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "config.toml")
	_, _, err := runSetupWithDiscovery(path, directory, notCancelled, func() {},
		func() ([]DiscoveredHome, *string, error) { return nil, nil, errors.New("discovery failed") })
	if err == nil || !strings.Contains(err.Error(), "discovery failed") {
		t.Fatalf("%v", err)
	}
	if got := mustReadFile(t, filepath.Join(directory, "setup-state")); string(got) != "pending\n" {
		t.Fatalf("%q", got)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the configuration exists: %v", err)
	}
	if _, ran, err := runSetupWithDiscovery(path, directory, notCancelled, func() {},
		func() ([]DiscoveredHome, *string, error) { return []DiscoveredHome{}, nil, nil }); err != nil || !ran {
		t.Fatalf("%v %v", ran, err)
	}
}

func TestConcurrentFirstLaunchesHaveOneSetupAndOneWelcome(t *testing.T) {
	directory := t.TempDir()
	var ready sync.WaitGroup
	ready.Add(2)
	var started atomic.Int64
	type launch struct {
		report client.FirstRunSetupReport
		ran    bool
		err    error
	}
	results := make(chan launch, 2)
	for range 2 {
		go func() {
			// Rust's `Barrier::new(2)`: both launches start together.
			ready.Done()
			ready.Wait()
			report, ran, err := runSetupWithDiscovery(
				filepath.Join(directory, "config.toml"),
				directory,
				notCancelled,
				func() { started.Add(1) },
				func() ([]DiscoveredHome, *string, error) {
					return startupHomes(directory, core.HarnessKindCodex, core.HarnessKindClaude), nil, nil
				},
			)
			results <- launch{report, ran, err}
		}()
	}
	reports := 0
	for range 2 {
		result := <-results
		if result.err != nil {
			t.Fatal(result.err)
		}
		if result.ran {
			reports++
		}
	}
	if got := started.Load(); got != 1 {
		t.Fatalf("%d", got)
	}
	if reports != 1 {
		t.Fatalf("%d", reports)
	}
	if got := len(mustLoadConfig(t, filepath.Join(directory, "config.toml")).Profiles); got != 2 {
		t.Fatalf("%d", got)
	}
}

func TestDiscoveryMergesASettingsEditThatHappenedWhileItRan(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "config.toml")
	if _, _, err := runSetupWithDiscovery(path, directory, notCancelled, func() {},
		func() ([]DiscoveredHome, *string, error) {
			existing := startupHomes(directory, core.HarnessKindCodex)
			if err := BuildConfig(existing, nil).SaveTo(path); err != nil {
				return nil, nil, err
			}
			discovered := startupHomes(directory, core.HarnessKindCodex)
			discovered[0].Path = filepath.Join(directory, "different-codex-home")
			return discovered, nil, nil
		}); err != nil {
		t.Fatal(err)
	}
	config := mustLoadConfig(t, path)
	if len(config.Profiles) != 2 {
		t.Fatalf("%v", config.Profiles)
	}
	if got, want := config.Profiles["codex"].Home, filepath.Join(directory, "custom-codex"); got != want {
		t.Fatalf("%q != %q", got, want)
	}
	if got, want := config.Profiles["codex-2"].Home, filepath.Join(directory, "different-codex-home"); got != want {
		t.Fatalf("%q != %q", got, want)
	}
}

func TestCancelledSetupDoesNotWaitForAnotherOwner(t *testing.T) {
	directory := t.TempDir()
	owner, err := acquireSetupLock(filepath.Join(directory, "setup.lock"), notCancelled)
	if err != nil {
		t.Fatal(err)
	}
	defer releaseSetupLock(owner)
	_, _, err = runSetupWithDiscovery(
		filepath.Join(directory, "config.toml"),
		directory,
		func() bool { return true },
		startupNever(t, "cancelled setup accepted"),
		startupNoDiscovery(t, "cancelled setup discovered"),
	)
	// The setup context wraps the shared file lock's cancellation error.
	if err == nil || !strings.Contains(alternate(err), "cancelled") {
		t.Fatalf("%v", err)
	}
}
