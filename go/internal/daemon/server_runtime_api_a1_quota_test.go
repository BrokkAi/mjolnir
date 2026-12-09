// Port of the quota reader test of mj-daemon/src/server_runtime/api/tests.rs.

package daemon

import (
	"context"
	"maps"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/accounts"
	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/profilecatalog"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// quotaReport is the test helper `quota`: a report with windows of the given
// remaining percentages.
func quotaReport(profileID string, harness core.HarnessKind, remaining ...uint8) wiretypes.ProfileQuota {
	windows := make([]wiretypes.QuotaWindow, 0, len(remaining))
	for _, percent := range remaining {
		percent := percent
		windows = append(windows, wiretypes.QuotaWindow{Label: "window", RemainingPercent: &percent})
	}
	return wiretypes.ProfileQuota{ProfileID: profileID, Harness: harness, Windows: windows}
}

// usagePricedReport is the test helper `usage_priced`: a pay-per-use
// profile's report, no windows, the API label instead.
func usagePricedReport(profileID string) wiretypes.ProfileQuota {
	extra := accounts.APILabel
	return wiretypes.ProfileQuota{ProfileID: profileID, Harness: core.HarnessKindCodex, Windows: []wiretypes.QuotaWindow{}, Extra: &extra}
}

// modelsProbe is the test helper `models_probe`: a probe that answers each
// profile with the models given for it and the efforts `low` and `high`, and
// fails for a profile it has no models for.
func modelsProbe(offers map[string][]string) profilecatalog.Probe {
	choice := func(value string) core.SessionConfigChoice {
		return core.SessionConfigChoice{Value: value, Name: value}
	}
	return func(profile string) profilecatalog.ProbeRun {
		models, found := offers[profile]
		return func(context.Context) (core.ProfileConfig, error) {
			if !found {
				return core.ProfileConfig{}, &probeError{profile + " cannot be discovered"}
			}
			config := core.ProfileConfig{
				Efforts:    []core.SessionConfigChoice{choice("low"), choice("high")},
				ObservedAt: 1,
			}
			if len(models) != 0 {
				first := models[0]
				config.Model = &first
			}
			for _, model := range models {
				config.Models = append(config.Models, choice(model))
			}
			return config, nil
		}
	}
}

type probeError struct{ message string }

func (e *probeError) Error() string { return e.message }

// refusingExports stands for the test's `RecordingExports`, of which the
// quota reader uses nothing.
type refusingExports struct{ ExportRuntime }

func TestQuotaReaderWaitsForMatchingPublicationAndReturnsCompletedErrors(t *testing.T) {
	catalog := profilecatalog.NewProfileCatalogWithProbe(modelsProbe(map[string][]string{
		"parent":     {"luna", "nova"},
		"codex-high": {"luna", "nova"},
		"deepseek":   {"flash"},
	}))
	config := profilecatalog.TestConfig([]profilecatalog.ProfileCandidate{
		{ID: "parent", Kind: core.HarnessKindCodex},
		{ID: "codex-high", Kind: core.HarnessKindCodex},
		{ID: "deepseek", Kind: core.HarnessKindCodex},
	})
	catalog.SyncNow(t.Context(), &config)
	// Spawns draw profiles weighted by quota left, so any quota at all would
	// let `parent` win some draws; with none it always ranks behind `codex-high`.
	reports := map[string]wiretypes.ProfileQuota{
		"parent":     quotaReport("parent", core.HarnessKindCodex, 80, 0),
		"codex-high": quotaReport("codex-high", core.HarnessKindCodex, 60, 55),
		"deepseek":   usagePricedReport("deepseek"),
	}
	quotas := accounts.QuotaReportMap{}
	for id := range reports {
		report := reports[id]
		quotas[id] = accounts.QuotaReportPublication{CacheIdentity: "test-identity", Report: &report}
	}
	publications, updates := async.NewWatch(maps.Clone(quotas))
	refreshes := async.NewUnbounded[quotaRefreshIntent]()
	backend := NewApiBackend(client.SessionControl{}, nil, refusingExports{})
	backend = backend.WithProfileCatalog(catalog)
	backend = backend.withQuotaReports(async.NewMutex(quotas))
	backend = backend.withQuotaPublications(updates)
	backend = backend.withQuotaRefresh(refreshes)

	reportsHeld := backend.quotaReports.Lock()
	publication := (*reportsHeld)["codex-high"]
	completed := *publication.Report
	publication.Report = nil
	(*reportsHeld)["codex-high"] = publication
	publications.SendReplace(maps.Clone(*reportsHeld))
	backend.quotaReports.Unlock()

	pending, err := backend.quotaReport("codex-high", "test-identity")
	if err != nil {
		t.Fatal(err)
	}
	wait, ok := pending.(quotaReadPending)
	if !ok {
		t.Fatal("pending profile unexpectedly had a completed report")
	}
	if _, queued, _ := refreshes.TryRecv(); queued {
		t.Fatal("a matching publication asked for a source reconciliation")
	}

	// Publishing after lookup must wake the receiver returned by that lookup.
	reportsHeld = backend.quotaReports.Lock()
	publication = (*reportsHeld)["codex-high"]
	published := completed
	message := "provider temporarily unavailable"
	published.Error = &message
	publication.Report = &published
	(*reportsHeld)["codex-high"] = publication
	publications.SendReplace(maps.Clone(*reportsHeld))
	backend.quotaReports.Unlock()

	waitCtx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if err := wait.value.wait(waitCtx); err != nil {
		t.Fatal(err)
	}
	ready, err := backend.quotaReport("codex-high", "test-identity")
	if err != nil {
		t.Fatal(err)
	}
	readyReport, ok := ready.(quotaReadReady)
	if !ok {
		t.Fatal("completed provider error remained pending")
	}
	if readyReport.value.Error == nil || *readyReport.value.Error != "provider temporarily unavailable" {
		t.Fatalf("error = %v, want the provider's", readyReport.value.Error)
	}
	edited, err := backend.quotaReport("codex-high", "edited-native-source")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := edited.(quotaReadPending); !ok {
		t.Fatalf("a publication for another identity is pending, got %T", edited)
	}
	intent, queued, _ := refreshes.TryRecv()
	if !queued {
		t.Fatal("no source reconciliation was requested")
	}
	if _, ok := intent.(quotaRefreshIntentReconcileSources); !ok {
		t.Fatalf("intent = %T, want ReconcileSources", intent)
	}
}
