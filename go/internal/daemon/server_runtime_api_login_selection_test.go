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
	"github.com/BrokkAi/mjolnir/go/internal/server"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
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
	candidates, err := backend.SubagentCandidates(t.Context(), server.CandidateHost{}, nil)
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

// An account Google wants verified fails every turn, yet its quota would read
// as unknown or as its last good reading, which load balancing accepts.
func TestAProfileWaitingForAccountVerificationIsNotOfferedUntilAProbeSucceeds(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	backend, _ := selectionBackend(t, sameModels)
	good := quotaReport("codex-high", core.HarnessKindCodex, 60, 55)
	publish := func(failure string, page *string) {
		t.Helper()
		reports := backend.quotaReports.Lock()
		defer backend.quotaReports.Unlock()
		report := cloneProfileQuota(good)
		if failure != "" {
			report.Windows, report.Error, report.AccountVerificationURL = nil, &failure, page
		}
		if err := store.SaveQuotaReport("test-identity", &report); err != nil {
			t.Fatal(err)
		}
		if !publishQuotaOutcome(reports, &accounts.QuotaRefreshOutcome{CacheIdentity: "test-identity", Report: report}) {
			t.Fatal("the check was not published")
		}
	}
	offered := func() bool {
		t.Helper()
		candidates, err := backend.SubagentCandidates(t.Context(), server.CandidateHost{}, nil)
		if err != nil {
			t.Fatal(err)
		}
		found := slices.ContainsFunc(candidates.Offered, func(candidate accounts.SubagentCandidate) bool { return candidate.ProfileID == "codex-high" })
		explained := slices.ContainsFunc(candidates.Unavailable, func(entry [2]string) bool {
			return entry[0] == "codex-high" && strings.Contains(entry[1], "mj quota --profile codex-high")
		})
		if found == explained {
			t.Fatalf("offered %t, explained %t: %v", found, explained, candidates.Unavailable)
		}
		return found
	}
	page := "https://accounts.google.com/v3/signin/continue"
	publish("", nil)
	publish("account verification required", &page)
	if offered() {
		t.Fatal("an unverified account was offered")
	}
	// A check that failed for another reason does not show that the account
	// was verified.
	publish("connection reset by peer", nil)
	if offered() {
		t.Fatal("a failed check lifted the block")
	}
	// The next daemon starts from the store.
	func() {
		reports := backend.quotaReports.Lock()
		defer backend.quotaReports.Unlock()
		publication := accounts.QuotaReportPublication{CacheIdentity: "test-identity"}
		if err := restoreQuotaPublication(&publication); err != nil {
			t.Fatal(err)
		}
		(*reports)["codex-high"] = publication
	}()
	if offered() {
		t.Fatal("a restart lifted the block")
	}
	func() {
		reports := backend.quotaReports.Lock()
		defer backend.quotaReports.Unlock()
		publication := (*reports)["codex-high"]
		// Reserve planning does not count its last good allowance either.
		if report := accounts.SchedulingReport(&publication, int64(core.EpochSeconds())); report != nil {
			t.Fatalf("scheduling trusts %+v", report)
		}
		// A check may publish its refusal while discovery runs, after the
		// first filter let the profile through.
		var candidates accounts.SubagentCandidates
		config := selectionConfig()
		addCandidate(&candidates, *reports, &accounts.ProfileHealth{}, &config, "codex-high", core.HarnessKindCodex, core.ProfileConfig{})
		if len(candidates.Offered) != 0 || len(candidates.Unavailable) != 1 {
			t.Fatalf("candidates = %+v", candidates)
		}
	}()
	publish("", nil)
	if !offered() {
		t.Fatal("a verified account was not offered again")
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
		return backend.SubagentCandidates(t.Context(), server.CandidateHost{}, nil)
	}}, {"parked/quota", func() (accounts.SubagentCandidates, error) {
		return backend.SessionProfileCandidates(t.Context(), server.CandidateHost{}, nil)
	}}, {"reviewer-ready", func() (accounts.SubagentCandidates, error) {
		return backend.ReviewerReadyCandidates(t.Context(), server.CandidateHost{}, "luna", nil)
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
	restored, err := backend.SubagentCandidates(t.Context(), server.CandidateHost{}, nil)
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

// A Codex profile without auth.json whose key is spelled `OpenAI_Api_Key` is
// offered for a Windows runtime and refused for a POSIX one. The runtime that
// places the launch decides what a target is: the catalogue still holds a
// configuration from before "win" was added and "pos" was moved to a POSIX
// host.
func TestCodexCandidatesReadKeyNamesByThePlacingRuntimesRules(t *testing.T) {
	for _, k := range []string{"OPENAI_API_KEY", "CODEX_API_KEY", "CODEX_ACCESS_TOKEN"} {
		t.Setenv(k, "")
	}
	profile := core.NewHarnessProfile(core.HarnessKindCodex, t.TempDir())
	profile.Environment = core.EnvironmentFromMap(map[string]string{"OpenAI_Api_Key": "key"})
	adopted := core.DefaultConfig()
	adopted.Profiles = map[string]core.HarnessProfile{"agent": profile}
	adopted.Targets = map[string]core.TargetTemplate{
		"pos": core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "pos", Os: core.SshHostOsWindows}},
	}
	placing := adopted
	placing.Targets = map[string]core.TargetTemplate{
		"win": core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "win", Os: core.SshHostOsWindows}},
		"pos": core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "pos", Os: core.SshHostOsPosix}},
	}
	catalog := profilecatalog.NewProfileCatalogWithProbe(modelsProbe(map[string][]string{"agent": {"luna"}}))
	catalog.SyncNow(t.Context(), &adopted)
	_, feed := async.NewWatch(accounts.QuotaReportMap{})
	backend := NewApiBackend(client.NewSessionControl(apiControl{sessionID: "parent"}), nil, &recordingExports{config: placing})
	backend = backend.WithProfileCatalog(catalog)
	backend = backend.withQuotaPublications(feed)
	backend = backend.withQuotaRefresh(async.NewUnbounded[quotaRefreshIntent]())
	candidates, err := backend.SubagentCandidates(t.Context(), server.CandidateHost{TargetTemplateID: "win"}, nil)
	if err != nil || len(candidates.Offered) != 1 {
		t.Fatalf("Windows candidates = %+v, %v", candidates, err)
	}
	if _, err := backend.SubagentCandidates(t.Context(), server.CandidateHost{TargetTemplateID: "pos"}, nil); err == nil || !strings.Contains(err.Error(), "auth.json") {
		t.Errorf("POSIX refusal = %v", err)
	}
}
