package daemon

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/accounts"
	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/profilecatalog"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
)

// Hard-won: 1b077959: refused credentials allowed ten more doomed children to spawn on the same profile.
func TestSpawnRefusesAProfileWhoseLoginIsKnownToBeRefused(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	home := t.TempDir()
	path := filepath.Join(home, "auth.json")
	if err := os.WriteFile(path, []byte(`{"auth_mode":"chatgpt","last_refresh":"2026-09-25T20:00:00.000Z"}`), 0600); err != nil {
		t.Fatal(err)
	}
	profile := core.NewHarnessProfile(core.HarnessKindCodex, home)
	snapshot, _, err := core.ReadCredentialFile(core.HarnessKindCodex, path)
	if err != nil {
		t.Fatal(err)
	}
	result := core.CredentialSyncResult{ProfileID: "codex-high", Trigger: &core.CredentialSyncCause{SessionID: "child-1", Ordinal: 1, Reason: core.CredentialSyncReasonAuthenticationFailure}, Outcomes: []core.CredentialSyncOutcome{{SessionID: "child-1", UnchangedLogin: &snapshot, Actions: []core.CredentialSyncAction{}, StepFailures: []core.StepFailure{}}}}
	registry := &sessionruntime.DeliveryRegistry{}
	registry.Logins.Observe(&result, &profile)
	backend, exports := selectionBackend(t, sameModels)
	*backend = backend.WithRejectedLogins(registry)
	candidates, err := backend.SubagentCandidates(t.Context(), "parent")
	if err != nil {
		t.Fatal(err)
	}
	if len(candidates.Unavailable) == 0 || candidates.Unavailable[0][0] != "codex-high" || !strings.Contains(candidates.Unavailable[0][1], "mj login --profile codex-high") {
		t.Fatalf("unavailable = %v", candidates.Unavailable)
	}
	refillParent(backend)
	answer := backend.executeSubagentToolPrepared(t.Context(), "parent-1", spawnWith(), nil, nil, core.PeerEvidenceFromMailbox(false), nil)
	if !answer.IsError || !strings.Contains(answer.Message, "registration recorded") {
		t.Fatalf("answer = %#v", answer)
	}
	if got := exports.registeredRequest(t).ProfileID; got != "parent" {
		t.Fatalf("profile = %s", got)
	}
}

// Hard-won: #1632: cached model discovery let spawn and parked selection pick a Codex profile whose auth.json had been deleted.
func TestCachedCodexProfileWithDeletedAuthJSONIsExcludedUntilRestored(t *testing.T) {
	missingHome, healthyHome, apiHome := t.TempDir(), t.TempDir(), t.TempDir()
	missing, healthy := filepath.Join(missingHome, "auth.json"), filepath.Join(healthyHome, "auth.json")
	for _, path := range []string{missing, healthy} {
		if err := os.WriteFile(path, []byte(`{"auth_mode":"chatgpt"}`), 0600); err != nil {
			t.Fatal(err)
		}
	}
	apiProfile := core.NewHarnessProfile(core.HarnessKindCodex, apiHome)
	apiProfile.Environment = core.EnvironmentFromSources(map[string]core.EnvironmentValue{"CODEX_API_KEY": core.EnvironmentValueLiteral{Value: "sk-test"}})
	config := core.DefaultConfig()
	config.Profiles = map[string]core.HarnessProfile{"codex-missing": core.NewHarnessProfile(core.HarnessKindCodex, missingHome), "codex-healthy": core.NewHarnessProfile(core.HarnessKindCodex, healthyHome), "codex-api-key": apiProfile}
	catalog := profilecatalog.NewProfileCatalogWithProbe(modelsProbe(map[string][]string{"codex-missing": {"luna"}, "codex-healthy": {"luna"}, "codex-api-key": {"luna"}}))
	catalog.SyncNow(t.Context(), &config)
	_, feed := async.NewWatch(accounts.QuotaReportMap{})
	refresh := async.NewUnbounded[quotaRefreshIntent]()
	exports := &recordingExports{parent: apiParentRecord("parent-1", "codex-healthy")}
	backend := NewApiBackend(client.NewSessionControl(apiControl{sessionID: "parent-1"}), nil, exports)
	backend = backend.WithProfileCatalog(catalog)
	backend = backend.withQuotaPublications(feed)
	backend = backend.withQuotaRefresh(refresh)
	if err := os.Remove(missing); err != nil {
		t.Fatal(err)
	}
	checks := []struct {
		label string
		call  func() (accounts.SubagentCandidates, error)
	}{{"spawn", func() (accounts.SubagentCandidates, error) {
		return backend.SubagentCandidates(t.Context(), "codex-healthy")
	}}, {"parked/quota", func() (accounts.SubagentCandidates, error) { return backend.SessionProfileCandidates(t.Context()) }}, {"reviewer-ready", func() (accounts.SubagentCandidates, error) {
		return backend.ReviewerReadyCandidates(t.Context(), "luna")
	}}}
	for _, check := range checks {
		c, err := check.call()
		if err != nil {
			t.Fatal(err)
		}
		var ids []string
		for _, candidate := range c.Offered {
			ids = append(ids, candidate.ProfileID)
		}
		if !reflect.DeepEqual(ids, []string{"codex-api-key", "codex-healthy"}) || len(c.Unavailable) != 1 || c.Unavailable[0][0] != "codex-missing" || !strings.Contains(c.Unavailable[0][1], "mj login --profile codex-missing") {
			t.Fatalf("%s = %#v", check.label, c)
		}
	}
	if err := os.WriteFile(missing, []byte(`{"auth_mode":"chatgpt"}`), 0600); err != nil {
		t.Fatal(err)
	}
	restored, err := backend.SubagentCandidates(t.Context(), "codex-healthy")
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, candidate := range restored.Offered {
		ids = append(ids, candidate.ProfileID)
	}
	if !reflect.DeepEqual(ids, []string{"codex-api-key", "codex-healthy", "codex-missing"}) || len(restored.Unavailable) != 0 {
		t.Fatalf("restored = %#v", restored)
	}
}

func TestCopiedPlacementCandidatesUseAdoptedConfigSnapshot(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	backend, _ := selectionBackend(t, map[string][]string{"deepseek": {"default", "old", "new"}})
	config, err := backend.profileCatalogField.Live()
	if err != nil {
		t.Fatal(err)
	}
	old := config
	profile := config.Profiles["deepseek"]
	profile.Models = []string{"old"}
	old.Profiles = map[string]core.HarnessProfile{"deepseek": profile}
	backend.profileCatalogField.SyncNow(t.Context(), &old)
	snapshot, err := backend.profileCatalogField.Live()
	if err != nil {
		t.Fatal(err)
	}
	newer := config
	profile.Models = []string{"new"}
	newer.Profiles = map[string]core.HarnessProfile{"deepseek": profile, "added": core.NewHarnessProfile(core.HarnessKindKimi, t.TempDir())}
	backend.profileCatalogField.SyncNow(t.Context(), &newer)
	candidates, err := backend.sessionProfileCandidatesFor(t.Context(), &snapshot, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(candidates.Offered) != 1 || candidates.Offered[0].ProfileID != "deepseek" || candidates.Offered[0].Harness != snapshot.Profiles["deepseek"].Kind {
		t.Fatalf("snapshot candidates = %+v", candidates)
	}
	choices := candidates.Offered[0].Choices.Models
	if !slices.ContainsFunc(choices, func(c core.SessionConfigChoice) bool { return c.Value == "old" }) || slices.ContainsFunc(choices, func(c core.SessionConfigChoice) bool { return c.Value == "new" }) {
		t.Fatalf("snapshot model offer = %+v", choices)
	}
}
