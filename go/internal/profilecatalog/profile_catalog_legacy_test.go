// Port of the legacy review upgrade tests in
// mj-profile-catalog/src/profile_catalog.rs. Sync starts the background
// upgrade loop for a catalog with a config path and a legacy review, as in
// Rust, so the explicit upgrade attempts below run beside it; the paused-clock
// tests run on the bubble's virtual clock.

package profilecatalog

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/accounts"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

func legacyUpgradeFixture(shutdown context.Context, path string, codexOffline *atomic.Bool) *ProfileCatalog {
	probe := func(profile string) ProbeRun {
		// Read when the catalog calls the probe, as the Rust closure body does.
		offline := codexOffline.Load()
		return func(context.Context) (core.ProfileConfig, error) {
			if profile == "codex" && offline {
				return core.ProfileConfig{}, errors.New("codex profile is unavailable")
			}
			models := []string{"claude-sonnet-4.5"}
			if profile == "codex" {
				models = []string{"gpt-6-terra", "gpt-6-sol"}
			}
			choices := core.ProfileConfig{Model: stringPointer(models[0]), Efforts: []core.SessionConfigChoice{}, ObservedAt: 1}
			for _, value := range models {
				choices.Models = append(choices.Models, choice(value))
			}
			return choices, nil
		}
	}
	catalog := build(shutdown, probe, sameProbe(probe))
	catalog.configPath = &path
	config := TestConfig([]ProfileCandidate{
		{ID: "codex", Kind: core.HarnessKindCodex},
		{ID: "sonnet", Kind: core.HarnessKindClaude},
	})
	config.Review = core.ReviewConfigLegacyDefault()
	catalog.Sync(&config)
	return catalog
}

func legacyReviewFile(t *testing.T, path string) {
	t.Helper()
	legacyReviewFileWith(t, path, []ProfileCandidate{
		{ID: "codex", Kind: core.HarnessKindCodex},
		{ID: "sonnet", Kind: core.HarnessKindClaude},
	})
}

func legacyReviewFileWith(t *testing.T, path string, profiles []ProfileCandidate) {
	t.Helper()
	config := TestConfig(profiles)
	for id, profile := range config.Profiles {
		if profile.Kind == core.HarnessKindOpenCode {
			profile.Home = filepath.Join(profile.Home, "opencode")
			config.Profiles[id] = profile
		}
	}
	config.Review = core.ReviewConfigLegacyDefault()
	if err := config.SaveTo(path); err != nil {
		t.Fatal(err)
	}
}

func loadConfig(t *testing.T, path string) core.Config {
	t.Helper()
	config, err := core.ConfigLoadFrom(path)
	if err != nil {
		t.Fatal(err)
	}
	return config
}

func TestPartialLegacyDiscoveryRetriesBeforePersistingToItsConfigPath(t *testing.T) {
	catalogTest(t, func(t *testing.T, shutdown context.Context) {
		path := filepath.Join(t.TempDir(), "custom-config.toml")
		legacyReviewFile(t, path)
		offline := new(atomic.Bool)
		offline.Store(true)
		catalog := legacyUpgradeFixture(shutdown, path, offline)
		err := catalog.upgradeLegacyReview(shutdown, 1)
		if err == nil || !strings.Contains(err.Error(), "codex") {
			t.Fatalf("error %v", err)
		}
		if !loadConfig(t, path).Review.IsLegacy() {
			t.Fatal("a partial discovery persisted")
		}
		offline.Store(false)
		catalog.RereadFailed("codex")
		if err := catalog.upgradeLegacyReview(shutdown, 2); err != nil {
			t.Fatal(err)
		}
		review := loadConfig(t, path).Review
		if review.IsLegacy() {
			t.Fatal("the upgrade did not persist")
		}
		if len(review.Reviewers) != 2 {
			t.Fatalf("reviewers %+v", review.Reviewers)
		}
		if review.Reviewers[0].Model != "gpt-6-terra" {
			t.Fatalf("reviewers %+v", review.Reviewers)
		}
	})
}

// subscriptionReport is the report a refresh produces for a subscription
// profile.
func subscriptionReport(profile string, harness core.HarnessKind) wiretypes.ProfileQuota {
	remaining := uint8(80)
	return wiretypes.ProfileQuota{
		AccountIdentityHash: nil,

		PaidCredits:     nil,
		MonthlyPriceUsd: nil,
		BankedResets:    nil,
		ProfileID:       profile,
		Harness:         harness,
		Windows: []wiretypes.QuotaWindow{{
			Label:                "Week",
			RemainingPercent:     &remaining,
			DurationSeconds:      nil,
			ModelScope:           nil,
			Used:                 nil,
			Limit:                nil,
			Resets:               nil,
			ResetsAtEpochSeconds: nil,
		}},
		Extra:                        nil,
		Error:                        nil,
		RefreshedAtEpochSeconds:      0,
		RateLimitedUntilEpochSeconds: nil,
		NextCheckAtEpochSeconds:      nil,
	}
}

// notReported is the report a refresh produces for an OpenCode profile.
func notReported(profile string) wiretypes.ProfileQuota {
	report := subscriptionReport(profile, core.HarnessKindOpenCode)
	report.Windows = []wiretypes.QuotaWindow{}
	report.Extra = stringPointer(wiretypes.NotReportedLabel)
	return report
}

// billingCatalog is a catalog over codex, sonnet and an OpenCode
// "openrouter" profile whose catalogue holds only `latest` aliases, with
// quota reports reports.
func billingCatalog(t *testing.T, shutdown context.Context, path string, reports *QuotaReports) *ProfileCatalog {
	t.Helper()
	legacyReviewFileWith(t, path, []ProfileCandidate{
		{ID: "codex", Kind: core.HarnessKindCodex},
		{ID: "sonnet", Kind: core.HarnessKindClaude},
		{ID: "openrouter", Kind: core.HarnessKindOpenCode},
	})
	probe := func(profile string) ProbeRun {
		return func(context.Context) (core.ProfileConfig, error) {
			var models []string
			switch profile {
			case "codex":
				models = []string{"gpt-6.1-terra", "gpt-6.1-sol"}
			case "sonnet":
				models = []string{"sonnet"}
			default:
				models = []string{
					"openrouter/~openai/gpt-terra-latest",
					"openrouter/~openai/gpt-sol-latest",
					"openrouter/~anthropic/claude-sonnet-latest",
				}
			}
			choices := core.ProfileConfig{Model: nil, Models: []core.SessionConfigChoice{}, Efforts: []core.SessionConfigChoice{}, ObservedAt: 1}
			for _, value := range models {
				name := value
				if value == "sonnet" {
					name = "Sonnet 4.5"
				}
				choices.Models = append(choices.Models, core.SessionConfigChoice{Value: value, Name: name})
			}
			return choices, nil
		}
	}
	catalog := build(shutdown, probe, sameProbe(probe))
	catalog.configPath = &path
	catalog.SetQuotaReports(reports)
	config := loadConfig(t, path)
	config.Review = core.ReviewConfigLegacyDefault()
	// These tests drive the upgrade themselves. Sync would otherwise start
	// its own retry in the background, which can still be writing the config
	// when t.TempDir removes the directory (the Go builder keeps no handle
	// to join it).
	catalog.legacyReviewUpgradeStarted.Store(true)
	catalog.Sync(&config)
	return catalog
}

func publishedReports(reports map[string]wiretypes.ProfileQuota) accounts.QuotaReportMap {
	published := accounts.QuotaReportMap{}
	for id, report := range reports {
		published[id] = accounts.QuotaReportPublication{
			LoginError:    nil,
			CacheIdentity: "test-identity",
			LastGood:      nil,
			Report:        &report,
		}
	}
	return published
}

func upgradedModels(t *testing.T, path string) []string {
	t.Helper()
	models := []string{}
	for _, choice := range loadConfig(t, path).Review.Reviewers {
		models = append(models, choice.Model)
	}
	return models
}

func TestLegacyUpgradeSkipsModelsOnlyOpencodeProfilesOffer(t *testing.T) {
	catalogTest(t, func(t *testing.T, shutdown context.Context) {
		path := filepath.Join(t.TempDir(), "custom-config.toml")
		// The OpenCode profile's real report is `n/a`, not an API label.
		reports := &QuotaReports{Reports: publishedReports(map[string]wiretypes.ProfileQuota{
			"codex":      subscriptionReport("codex", core.HarnessKindCodex),
			"openrouter": notReported("openrouter"),
		})}
		catalog := billingCatalog(t, shutdown, path, reports)
		upgrade := make(chan error, 1)
		go func() { upgrade <- catalog.upgradeLegacyReview(shutdown, 1) }()
		// OpenAI fills both slots, so an unused Claude profile's unknown
		// billing must not delay the upgrade.
		if err := <-upgrade; err != nil {
			t.Fatal(err)
		}
		if loadConfig(t, path).Review.IsLegacy() {
			t.Fatal("the upgrade did not persist")
		}
		if got := upgradedModels(t, path); !slices.Equal(got, []string{"gpt-6.1-terra", "gpt-6.1-sol"}) {
			t.Fatalf("reviewers %v", got)
		}
	})
}

func TestLegacyUpgradeTreatsAnOpencodeProfileWithoutAReportAsUsagePriced(t *testing.T) {
	catalogTest(t, func(t *testing.T, shutdown context.Context) {
		path := filepath.Join(t.TempDir(), "custom-config.toml")
		reports := &QuotaReports{Reports: publishedReports(map[string]wiretypes.ProfileQuota{
			"codex":  subscriptionReport("codex", core.HarnessKindCodex),
			"sonnet": subscriptionReport("sonnet", core.HarnessKindClaude),
		})}
		catalog := billingCatalog(t, shutdown, path, reports)
		if err := catalog.upgradeLegacyReview(shutdown, 1); err != nil {
			t.Fatal(err)
		}
		if got := upgradedModels(t, path); !slices.Equal(got, []string{"gpt-6.1-terra", "gpt-6.1-sol"}) {
			t.Fatalf("reviewers %v", got)
		}
	})
}

func TestLegacyUpgradeDoesNotPersistWhileADraftedProfileHasNoBilling(t *testing.T) {
	catalogTest(t, func(t *testing.T, shutdown context.Context) {
		path := filepath.Join(t.TempDir(), "custom-config.toml")
		// The selected OpenAI profile's quota probe never reports.
		reports := &QuotaReports{Reports: publishedReports(map[string]wiretypes.ProfileQuota{
			"sonnet": subscriptionReport("sonnet", core.HarnessKindClaude),
		})}
		catalog := billingCatalog(t, shutdown, path, reports)
		err := catalog.upgradeLegacyReview(shutdown, 1)
		if err == nil || !strings.Contains(err.Error(), "quota reports: codex") {
			t.Fatalf("error %v", err)
		}
		if !loadConfig(t, path).Review.IsLegacy() {
			t.Fatal("the upgrade persisted a guess")
		}
		// A report that arrives before the next attempt lets it finish.
		report := subscriptionReport("codex", core.HarnessKindCodex)
		reports.Lock()
		reports.Reports["codex"] = accounts.QuotaReportPublication{
			LoginError:    nil,
			CacheIdentity: "test-identity",
			LastGood:      nil,
			Report:        &report,
		}
		reports.Unlock()
		if err := catalog.upgradeLegacyReview(shutdown, 2); err != nil {
			t.Fatal(err)
		}
		if got := upgradedModels(t, path); !slices.Equal(got, []string{"gpt-6.1-terra", "gpt-6.1-sol"}) {
			t.Fatalf("reviewers %v", got)
		}
	})
}

func TestStuckProfileTimesOutWithoutHidingAReadyProfile(t *testing.T) {
	catalogTest(t, func(t *testing.T, shutdown context.Context) {
		path := filepath.Join(t.TempDir(), "custom-config.toml")
		legacyReviewFile(t, path)
		probe := func(profile string) ProbeRun {
			return func(ctx context.Context) (core.ProfileConfig, error) {
				if profile == "codex" {
					// Rust's std::future::pending: never answers while the
					// definition lives; ending it drops the future.
					<-ctx.Done()
					return core.ProfileConfig{}, ctx.Err()
				}
				return core.ProfileConfig{
					Model:      stringPointer("claude-sonnet-4.5"),
					Models:     []core.SessionConfigChoice{{Value: "claude-sonnet-4.5", Name: "Sonnet"}},
					Efforts:    []core.SessionConfigChoice{},
					ObservedAt: 1,
				}, nil
			}
		}
		catalog := build(shutdown, probe, sameProbe(probe))
		catalog.configPath = &path
		config := TestConfig([]ProfileCandidate{
			{ID: "codex", Kind: core.HarnessKindCodex},
			{ID: "sonnet", Kind: core.HarnessKindClaude},
		})
		config.Review = core.ReviewConfigLegacyDefault()
		catalog.Sync(&config)
		task := make(chan error, 1)
		go func() { task <- catalog.upgradeLegacyReview(shutdown, 12) }()
		synctest.Wait()
		time.Sleep(31 * time.Second)
		if err := <-task; err == nil {
			t.Fatal("a stuck profile let the upgrade finish")
		}
		if !loadConfig(t, path).Review.IsLegacy() {
			t.Fatal("the upgrade persisted without the stuck profile")
		}
	})
}

func TestExhaustedLegacyDiscoveryKeepsRetrying(t *testing.T) {
	catalogTest(t, func(t *testing.T, shutdown context.Context) {
		path := filepath.Join(t.TempDir(), "custom-config.toml")
		legacyReviewFile(t, path)
		offline := new(atomic.Bool)
		offline.Store(true)
		catalog := legacyUpgradeFixture(shutdown, path, offline)
		if err := catalog.upgradeLegacyReview(shutdown, 12); err == nil {
			t.Fatal("an offline profile let the upgrade finish")
		}
		if !loadConfig(t, path).Review.IsLegacy() {
			t.Fatal("the upgrade persisted")
		}
	})
}

func TestFailedLegacyDiscoveryDoesNotFinalizeEmptyReviewers(t *testing.T) {
	catalogTest(t, func(t *testing.T, shutdown context.Context) {
		path := filepath.Join(t.TempDir(), "config.toml")
		legacyReviewFile(t, path)
		probe := func(string) ProbeRun {
			return func(context.Context) (core.ProfileConfig, error) {
				return core.ProfileConfig{}, errors.New("unavailable")
			}
		}
		catalog := build(shutdown, probe, sameProbe(probe))
		catalog.configPath = &path
		config := TestConfig([]ProfileCandidate{{ID: "codex", Kind: core.HarnessKindCodex}})
		catalog.Sync(&config)
		if err := catalog.upgradeLegacyReview(shutdown, 12); err == nil {
			t.Fatal("a failed discovery finished the upgrade")
		}
		if !loadConfig(t, path).Review.IsLegacy() {
			t.Fatal("the upgrade persisted")
		}
	})
}

func TestLegacyAutoUpgradePersistsOnceWithoutRewritingOtherSections(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte(fmt.Sprintf(
		"# keep this comment\nversion = %d\n[review]\ntrigger = \"turn\"\n[phone]\nenabled = false\n",
		core.ConfigVersion)), 0o666); err != nil {
		t.Fatal(err)
	}
	reviewer := core.SubagentChoice{Model: "claude-sonnet-4.5"}
	wrote, err := persistLegacyReviewTo(path, []core.SubagentChoice{reviewer}, false, nil, &core.LegacyReview{})
	if err != nil {
		t.Fatal(err)
	}
	if !wrote {
		t.Fatal("the upgrade wrote nothing")
	}
	saved, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(saved), "# keep this comment") {
		t.Fatalf("saved %s", saved)
	}
	if !strings.Contains(string(saved), "[phone]\nenabled = false") {
		t.Fatalf("saved %s", saved)
	}
	loaded := loadConfig(t, path)
	if loaded.Review.IsLegacy() {
		t.Fatal("the review is still legacy")
	}
	if len(loaded.Review.Reviewers) != 1 || loaded.Review.Reviewers[0].Model != reviewer.Model || loaded.Review.Reviewers[0].Effort != nil {
		t.Fatalf("reviewers %+v, want [%+v]", loaded.Review.Reviewers, reviewer)
	}
	if _, err := persistLegacyReviewTo(path, nil, false, nil, &core.LegacyReview{}); err == nil {
		t.Fatal("an empty upgrade persisted")
	}
	if got := len(loadConfig(t, path).Review.Reviewers); got != 1 {
		t.Fatalf("%d reviewers", got)
	}
}

func TestLegacyUpgradeRetriesWhenProfileDefinitionsChangeBeforeSave(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	legacyReviewFile(t, path)
	original := loadConfig(t, path)
	definitions := upgradeDefinitions(&original)
	changed := cloneConfig(&original)
	codex := changed.Profiles["codex"]
	codex.Home = filepath.Join(codex.Home, "new-home")
	changed.Profiles["codex"] = codex
	if err := changed.SaveTo(path); err != nil {
		t.Fatal(err)
	}
	if original.Review.Legacy == nil {
		t.Fatal("the original review is not legacy")
	}
	_, err := persistLegacyReviewTo(path, []core.SubagentChoice{{Model: "sonnet"}}, false, definitions, original.Review.Legacy)
	if err == nil || !strings.Contains(err.Error(), "profile definitions changed") {
		t.Fatalf("error %v", err)
	}
	if !loadConfig(t, path).Review.IsLegacy() {
		t.Fatal("the upgrade persisted")
	}
}

func TestLegacyUpgradeRetriesWhenAProfileModelsListChangesBeforeSave(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	legacyReviewFile(t, path)
	original := loadConfig(t, path)
	definitions := upgradeDefinitions(&original)
	changed := cloneConfig(&original)
	codex := changed.Profiles["codex"]
	codex.Models = []string{"gpt-6.1-sol"}
	changed.Profiles["codex"] = codex
	if err := changed.SaveTo(path); err != nil {
		t.Fatal(err)
	}
	if original.Review.Legacy == nil {
		t.Fatal("the original review is not legacy")
	}
	_, err := persistLegacyReviewTo(path, []core.SubagentChoice{{Model: "gpt-6.1-terra"}}, false, definitions, original.Review.Legacy)
	if err == nil || !strings.Contains(err.Error(), "profile definitions changed") {
		t.Fatalf("error %v", err)
	}
	if !loadConfig(t, path).Review.IsLegacy() {
		t.Fatal("the upgrade persisted")
	}
}

func TestCompleteLegacyAutoWithoutSupportedModelsTurnsReviewOff(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	legacyReviewFile(t, path)
	config := loadConfig(t, path)
	definitions := upgradeDefinitions(&config)
	if config.Review.Legacy == nil {
		t.Fatal("the review is not legacy")
	}
	wrote, err := persistLegacyReviewTo(path, nil, true, definitions, config.Review.Legacy)
	if err != nil {
		t.Fatal(err)
	}
	if !wrote {
		t.Fatal("the upgrade wrote nothing")
	}
	upgraded := loadConfig(t, path)
	if upgraded.Review.IsLegacy() {
		t.Fatal("the review is still legacy")
	}
	if upgraded.Review.Trigger() != core.ReviewTriggerOff {
		t.Fatalf("trigger %v", upgraded.Review.Trigger())
	}
	if len(upgraded.Review.Reviewers) != 0 {
		t.Fatalf("reviewers %+v", upgraded.Review.Reviewers)
	}
}

func TestPendingAutomaticReviewUpgradesAndUnrelatedSaveKeepsIt(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "config.toml")
	// A configuration that asked for review without naming a model. One with
	// no `[review]` table never asked, so it stays off and is not given
	// reviewers.
	if err := os.WriteFile(path, []byte(fmt.Sprintf("version = %d\n# keep\n[review]\ntrigger = \"push\"\n", core.ConfigVersion)), 0o666); err != nil {
		t.Fatal(err)
	}
	config := loadConfig(t, path)
	if !config.Review.IsLegacy() {
		t.Fatal("a review without a model is not legacy")
	}
	none := filepath.Join(directory, "none.toml")
	if err := os.WriteFile(none, []byte(fmt.Sprintf("version = %d\n", core.ConfigVersion)), 0o666); err != nil {
		t.Fatal(err)
	}
	if loadConfig(t, none).Review.IsLegacy() {
		t.Fatal("a configuration without review asked for it")
	}
	if err := config.SaveTo(path); err != nil {
		t.Fatal(err)
	}
	if !loadConfig(t, path).Review.IsLegacy() {
		t.Fatal("an unrelated save dropped the pending upgrade")
	}
	saved, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(saved), "reviewers") {
		t.Fatalf("saved %s", saved)
	}
	if _, err := persistLegacyReviewTo(path, nil, false, nil, &core.LegacyReview{}); err == nil {
		t.Fatal("an empty upgrade persisted")
	}
	if !loadConfig(t, path).Review.IsLegacy() {
		t.Fatal("a refused upgrade dropped the pending one")
	}
	saved, err = os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(saved), "reviewers = []") {
		t.Fatalf("saved %s", saved)
	}
}
