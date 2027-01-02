package daemon

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/accounts"
	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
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
	snapshot, err := core.LoginFingerprintReadFile(core.HarnessKindCodex, path)
	if err != nil {
		t.Fatal(err)
	}
	result := core.CredentialSyncResult{ProfileID: "codex-high", Trigger: &core.CredentialSyncCause{SessionID: "child-1", Ordinal: 1, Reason: core.CredentialSyncReasonAuthenticationFailure}, Outcomes: []core.CredentialSyncOutcome{{SessionID: "child-1", UnchangedLogin: snapshot, Actions: []core.CredentialSyncAction{}, StepFailures: []core.StepFailure{}}}}
	registry := &sessionruntime.DeliveryRegistry{}
	registry.Logins.Observe(&result, &profile)
	backend, exports := selectionBackend(t, sameModels)
	*backend = backend.WithRejectedLogins(registry)
	candidates, err := backend.SubagentCandidates(t.Context(), server.CandidateHost{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(candidates.Unavailable) == 0 || candidates.Unavailable[0].ProfileID != "codex-high" || !strings.Contains(candidates.Unavailable[0].Reason.English(), "mj login --profile codex-high") {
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
		explained := slices.ContainsFunc(candidates.Unavailable, func(entry accounts.UnavailableProfile) bool {
			return entry.ProfileID == "codex-high" && strings.Contains(entry.Reason.English(), "mj quota --profile codex-high")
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
	exports := &recordingExports{config: config, parent: apiParentRecord("parent-1", "codex-healthy")}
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
		return backend.SessionProfileCandidates(t.Context(), server.CandidateHost{}, server.SessionProfileFilter{})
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
		if !reflect.DeepEqual(ids, []string{"codex-api-key", "codex-healthy"}) || len(c.Unavailable) != 1 || c.Unavailable[0].ProfileID != "codex-missing" || !strings.Contains(c.Unavailable[0].Reason.English(), "mj login --profile codex-missing") {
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

// A Codex profile without auth.json whose key is spelled `OpenAI_Api_Key`, and
// a custom provider whose `env_key = "MY_KEY"` is supplied as `my_key`, are
// offered for a Windows runtime and refused for a POSIX one; with no target
// chosen, this machine's rules decide. The runtime that places the launch
// owns both the runtimes and the profiles: the catalogue still holds a
// configuration from before "win" was added, "pos" was moved to a POSIX host,
// the key was respelled and the proxy profile was removed.
func TestCodexCandidatesReadKeyNamesByThePlacingRuntimesRules(t *testing.T) {
	for _, k := range []string{"OPENAI_API_KEY", "CODEX_API_KEY", "CODEX_ACCESS_TOKEN", "MY_KEY"} {
		t.Setenv(k, "")
	}
	native := core.NewHarnessProfile(core.HarnessKindCodex, t.TempDir())
	native.Environment = core.EnvironmentFromMap(map[string]string{"OpenAI_Api_Key": "key"})
	proxy := core.NewHarnessProfile(core.HarnessKindCodex, t.TempDir())
	proxy.Environment = core.EnvironmentFromMap(map[string]string{"my_key": "key"})
	if err := os.WriteFile(filepath.Join(proxy.Home, "config.toml"), []byte("model_provider = 'proxy'\n[model_providers.proxy]\nname = 'Proxy'\nbase_url = 'https://example.com/v1'\nwire_api = 'responses'\nenv_key = 'MY_KEY'\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	windows := core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "windows", Os: core.SshHostOsWindows}}
	posix := core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "posix", Os: core.SshHostOsPosix}}
	adopted := core.DefaultConfig()
	adopted.Profiles = map[string]core.HarnessProfile{"native": native, "proxy": proxy}
	adopted.Targets = map[string]core.TargetTemplate{"pos": windows}
	catalog := profilecatalog.NewProfileCatalogWithProbe(modelsProbe(map[string][]string{"native": {"luna"}, "proxy": {"luna"}}))
	catalog.SyncNow(t.Context(), &adopted)
	placedBy := func(targets map[string]core.TargetTemplate) ApiBackend {
		placing := adopted
		placing.Targets = targets
		_, feed := async.NewWatch(accounts.QuotaReportMap{})
		backend := NewApiBackend(client.NewSessionControl(apiControl{sessionID: "parent"}), nil, &recordingExports{config: placing})
		backend = backend.WithProfileCatalog(catalog)
		backend = backend.withQuotaPublications(feed)
		return backend.withQuotaRefresh(async.NewUnbounded[quotaRefreshIntent]())
	}
	backend := placedBy(map[string]core.TargetTemplate{"win": windows, "pos": posix})
	candidates, err := backend.SubagentCandidates(t.Context(), server.CandidateHost{TargetTemplateID: "win"}, nil)
	if err != nil || len(candidates.Offered) != 2 {
		t.Fatalf("Windows candidates = %+v, %v", candidates, err)
	}
	_, err = backend.SubagentCandidates(t.Context(), server.CandidateHost{TargetTemplateID: "pos"}, nil)
	if err == nil || !strings.Contains(err.Error(), "auth.json") || !strings.Contains(err.Error(), "match the capitalization of the variable named by `env_key`") ||
		strings.Contains(strings.ToLower(err.Error()), "my_key") {
		t.Errorf("POSIX refusal = %v", err)
	}
	unplaced, err := backend.SubagentCandidates(t.Context(), server.CandidateHost{}, nil)
	if here := core.ThisMachineOS(); here.IsWindows() != (err == nil && len(unplaced.Offered) == 2) {
		t.Errorf("no target chosen on %v: %+v, %v", here, unplaced, err)
	}
	fixed := native
	fixed.Environment = core.EnvironmentFromMap(map[string]string{"OPENAI_API_KEY": "key"})
	edited := placedBy(map[string]core.TargetTemplate{"pos": posix})
	edited.exports.(*recordingExports).config.Profiles = map[string]core.HarnessProfile{"native": fixed}
	candidates, err = edited.SubagentCandidates(t.Context(), server.CandidateHost{TargetTemplateID: "pos"}, nil)
	if err != nil || len(candidates.Offered) != 1 || candidates.Offered[0].ProfileID != "native" || len(candidates.Unavailable) != 1 || candidates.Unavailable[0].ProfileID != "proxy" {
		t.Errorf("edited profiles = %+v, %v", candidates, err)
	}
}

func enterpriseTokenProxy(t *testing.T) core.HarnessProfile {
	t.Helper()
	for _, name := range core.GithubAuthenticationEnvironment {
		t.Setenv(name, "")
	}
	proxy := core.NewHarnessProfile(core.HarnessKindCodex, t.TempDir())
	proxy.Environment = core.EnvironmentFromMap(map[string]string{"GH_ENTERPRISE_TOKEN": "ghes_secret"})
	if err := os.WriteFile(filepath.Join(proxy.Home, "config.toml"), []byte("model_provider = 'proxy'\n[model_providers.proxy]\nname = 'Proxy'\nbase_url = 'https://api.openai.com/v1'\nwire_api = 'responses'\nenv_key = 'GH_ENTERPRISE_TOKEN'\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return proxy
}

// A new session's Auto draw follows the GitHub credential policy that
// creation will apply: the request's or the configuration's (#3395).
func TestProviderSelectionHonorsGithubCredentialPolicy(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	plain := core.NewHarnessProfile(core.HarnessKindCodex, t.TempDir())
	if err := os.WriteFile(filepath.Join(plain.Home, "auth.json"), []byte(`{}`), 0600); err != nil {
		t.Fatal(err)
	}
	config := core.DefaultConfig()
	config.Profiles = map[string]core.HarnessProfile{"proxy": enterpriseTokenProxy(t), "plain": plain}
	config.Targets["pos"] = core.TargetTemplateLocalBare{}
	for _, tc := range []struct {
		name        string
		keep        bool
		extra, want string
	}{
		{"request withholds", true, `,"no_github_credentials":true`, "plain"},
		{"both keep", true, "", "proxy"},
		{"config withholds", false, "", "plain"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config.Github.SessionCredentials = tc.keep
			if err := config.Save(); err != nil {
				t.Fatal(err)
			}
			loaded, err := controller.ControllerLoad()
			if err != nil {
				t.Fatal(err)
			}
			runtime := parityRuntimeState(t, loaded)
			catalog := profilecatalog.NewProfileCatalogWithProbe(modelsProbe(map[string][]string{"proxy": {"luna"}, "plain": {"luna"}}))
			catalog.SyncNow(t.Context(), &config)
			backend := NewApiBackend(runtime.sessionManager.Client(), noSessionStates, delegationExports{runtime})
			backend = backend.WithProfileCatalog(catalog)
			runtime.installReportBackend(&backend)
			var request client.ProviderProfileSelectionRequest
			if err := json.Unmarshal([]byte(`{"provider":"OpenAI","profile_id":"proxy","target_template_id":"pos"`+tc.extra+`}`), &request); err != nil {
				t.Fatal(err)
			}
			if got, err := runtime.SelectProviderProfile(t.Context(), request); err != nil || got != tc.want {
				t.Fatalf("selection = %q, %v; want %q", got, err, tc.want)
			}
		})
	}
}

// A custom provider whose env_key is a GitHub Enterprise token is offered only
// for a launch whose session keeps that variable: the worker removes it from a
// session that withholds GitHub credentials. A new session's policy is the
// request's or the configuration's. On a session host, the session's own draw
// keeps its record's; a child's also withholds when the request or the
// configuration does (#3378).
func TestCandidatesApplyTheLaunchesGithubCredentialPolicyToAnEnterpriseProviderKey(t *testing.T) {
	proxy := enterpriseTokenProxy(t)
	config := core.DefaultConfig()
	config.Profiles = map[string]core.HarnessProfile{"proxy": proxy}
	config.Targets = map[string]core.TargetTemplate{"pos": core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "posix", Os: core.SshHostOsPosix}}}
	catalog := profilecatalog.NewProfileCatalogWithProbe(modelsProbe(map[string][]string{"proxy": {"luna"}}))
	catalog.SyncNow(t.Context(), &config)
	withheldByConfig := config
	withheldByConfig.Github.SessionCredentials = false
	parent := func(noGithubCredentials bool) core.SessionRecord {
		record := apiParentRecord("parent-1", "proxy")
		record.TargetTemplateID, record.NoGithubCredentials = "pos", noGithubCredentials
		return record
	}
	for _, tc := range []struct {
		name   string
		config core.Config
		parent core.SessionRecord
		host   server.CandidateHost
		// relaunch draws for the session itself (SessionProfileCandidates)
		// instead of a new sub-agent.
		relaunch bool
		offered  bool
	}{
		{"new session", config, core.SessionRecord{}, server.CandidateHost{TargetTemplateID: "pos"}, false, true},
		{"new session asking to withhold", config, core.SessionRecord{}, server.CandidateHost{TargetTemplateID: "pos", NoGithubCredentials: true}, false, false},
		{"new session in a configuration that withholds", withheldByConfig, core.SessionRecord{}, server.CandidateHost{TargetTemplateID: "pos"}, false, false},
		{"new session with no target asking to withhold", config, core.SessionRecord{}, server.CandidateHost{NoGithubCredentials: true}, false, false},
		{"session with credentials", config, parent(false), server.CandidateHost{SessionID: "parent-1"}, false, true},
		{"session without credentials", config, parent(true), server.CandidateHost{SessionID: "parent-1"}, false, false},
		{"session with credentials, request asks to withhold", config, parent(false), server.CandidateHost{SessionID: "parent-1", NoGithubCredentials: true}, false, false},
		{"child of a session with credentials in a configuration that withholds", withheldByConfig, parent(false), server.CandidateHost{SessionID: "parent-1"}, false, false},
		{"session with credentials relaunched in a configuration that withholds", withheldByConfig, parent(false), server.CandidateHost{SessionID: "parent-1"}, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, feed := async.NewWatch(accounts.QuotaReportMap{})
			backend := NewApiBackend(client.NewSessionControl(apiControl{sessionID: "parent"}), nil, &recordingExports{config: tc.config, parent: tc.parent})
			backend = backend.WithProfileCatalog(catalog)
			backend = backend.withQuotaPublications(feed)
			backend = backend.withQuotaRefresh(async.NewUnbounded[quotaRefreshIntent]())
			var candidates accounts.SubagentCandidates
			var err error
			if tc.relaunch {
				candidates, err = backend.SessionProfileCandidates(t.Context(), tc.host, server.SessionProfileFilter{})
			} else {
				candidates, err = backend.SubagentCandidates(t.Context(), tc.host, nil)
			}
			if tc.offered {
				if err != nil || len(candidates.Offered) != 1 {
					t.Fatalf("candidates = %+v, %v", candidates, err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), "withholds GitHub credentials") {
				t.Fatalf("candidates = %+v, error %v; want a refusal naming the withheld GitHub credentials", candidates, err)
			}
		})
	}
}
