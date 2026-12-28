// Tests of mj-daemon/src/server_runtime/api/tests.rs for the profile and
// reviewer candidate methods of ApiBackend (subagent_candidates,
// reviewer_candidates_for_model, reviewer_autoconfigure_candidates,
// reviewer_ready_candidates), as of Rust 1087a9799.

package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/accounts"
	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/profilecatalog"
	"github.com/BrokkAi/mjolnir/go/internal/server"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// recordingExports is `RecordingExports`: the parent's durable record, and the
// registration a spawn asks for, which it keeps and then refuses so a test can
// read what the spawn chose. Its other methods are the trait defaults.
type recordingExports struct {
	ExportRuntime
	parent     core.SessionRecord
	config     core.Config
	registered atomic.Pointer[sessiontypes.RegisterSubagentRequest]
}

func (e *recordingExports) SubagentConfig() core.SubagentConfig {
	low, high := "low", "high"
	return core.SubagentConfig{
		Straightforward: []core.SubagentChoice{{Model: "luna", Effort: &low}},
		Subtle:          []core.SubagentChoice{{Model: "nova", Effort: &high}},
	}
}

func (e *recordingExports) SessionRecord(sessionID string) (core.SessionRecord, bool) {
	if sessionID == e.parent.ID {
		return e.parent, true
	}
	return core.SessionRecord{}, false
}

// CandidatePlacement is config, the configuration the runtime places
// launches with, and the parent's record.
func (e *recordingExports) CandidatePlacement(host server.CandidateHost) (CandidatePlacing, error) {
	record, found := e.SessionRecord(host.SessionID)
	return CandidatePlacing{Config: e.config, Session: record, Found: found}, nil
}

func (e *recordingExports) SpawnSubagent(_ context.Context, request sessiontypes.RegisterSubagentRequest) (core.SubagentRecord, error) {
	e.registered.Store(&request)
	return core.SubagentRecord{}, errors.New("registration recorded")
}

// The trait defaults of the methods the selection path reads.
func (e *recordingExports) SubscribeGithub(_ context.Context, session string, subscription GithubSubscription, requestedAtMs int64) (any, error) {
	switch subscription := subscription.(type) {
	case GithubSubscriptionItem:
		return map[string]any{"session": session, "target": subscription.Target, "requested_at_ms": requestedAtMs}, nil
	case GithubSubscriptionQuery:
		return map[string]any{"session": session, "query": subscription.Query, "follow": subscription.Follow, "request_id": subscription.RequestID}, nil
	}
	panic("unclassified GitHub subscription")
}

func (e *recordingExports) UnsubscribeGithub(_ context.Context, session string, subscriptionID string) (any, error) {
	return map[string]any{"session": session, "unsubscribed": subscriptionID}, nil
}

func (e *recordingExports) ListGithubSubscriptions(_ context.Context, session string) (any, error) {
	return map[string]any{"session": session, "subscriptions": []any{}}, nil
}

func (e *recordingExports) QuotaTelemetry() accounts.QuotaTelemetrySnapshot {
	return accounts.QuotaTelemetrySnapshot{}
}

func (e *recordingExports) QuotaTelemetryStore() *accounts.QuotaTelemetryStore {
	return accounts.NewQuotaTelemetryStore()
}

func (e *recordingExports) PowerRanking() accounts.PowerRankingSnapshot {
	return *accounts.PowerRankingSnapshotBaseline()
}

func (e *recordingExports) RecordPlacement(string, string) {}

func (e *recordingExports) registeredRequest(t *testing.T) sessiontypes.RegisterSubagentRequest {
	t.Helper()
	request := e.registered.Load()
	if request == nil {
		t.Fatal("the spawn reached registration")
	}
	return *request
}

// selectionConfig is `selection_config`, with the API key
// `authenticated_test_config` gives synthetic Codex profiles so that
// native-login-file eligibility treats them as authenticated without an
// on-disk `auth.json`.
func selectionConfig() core.Config {
	config := profilecatalog.TestConfig([]profilecatalog.ProfileCandidate{
		{ID: "parent", Kind: core.HarnessKindCodex},
		{ID: "codex-high", Kind: core.HarnessKindCodex},
		{ID: "deepseek", Kind: core.HarnessKindCodex},
	})
	for id, profile := range config.Profiles {
		if profile.Kind == core.HarnessKindCodex {
			profile.Environment = core.EnvironmentFromSources(map[string]core.EnvironmentValue{
				"CODEX_API_KEY": core.EnvironmentValueLiteral{Value: "test-key"},
			})
			config.Profiles[id] = profile
		}
	}
	return config
}

// selectionBackend is `selection_backend`: a backend whose parent session is
// the `parent` profile, over a catalogue that discovers `offers`. `parent` is
// out of its 5-hour window; `codex-high` offers the same models with plenty
// left; `deepseek` is pay-per-use, so it ranks as full, but offers a
// different model.
func selectionBackend(t *testing.T, offers map[string][]string) (*ApiBackend, *recordingExports) {
	t.Helper()
	catalog := profilecatalog.NewProfileCatalogWithProbe(modelsProbe(offers))
	config := selectionConfig()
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
		quotas[id] = accounts.QuotaReportPublication{LoginError: nil, CacheIdentity: "test-identity", LastGood: nil, Report: &report}
	}
	_, updates := async.NewWatch(quotas)
	refreshes := async.NewUnbounded[quotaRefreshIntent]()
	exports := &recordingExports{config: config, parent: apiParentRecord("parent-1", "parent")}
	backend := NewApiBackend(client.NewSessionControl(apiControl{"parent-1"}), nil, exports)
	backend = backend.WithProfileCatalog(catalog)
	backend = backend.withQuotaReports(async.NewMutex(quotas))
	backend = backend.withQuotaPublications(updates)
	backend = backend.withQuotaRefresh(refreshes)
	backend = backend.WithRejectedLogins(&sessionruntime.DeliveryRegistry{})
	return &backend, exports
}

// refillParent gives `parent` quota again, so load balancing may offer it once
// `codex-high` is unavailable.
func refillParent(backend *ApiBackend) {
	reports := backend.quotaReports.Lock()
	defer backend.quotaReports.Unlock()
	publication := (*reports)["parent"]
	report := *publication.Report
	report.Windows = append([]wiretypes.QuotaWindow(nil), report.Windows...)
	for i := range report.Windows {
		fifty := uint8(50)
		report.Windows[i].RemainingPercent = &fifty
	}
	publication.Report = &report
	(*reports)["parent"] = publication
}

func spawnWith() core.SubagentToolRequest {
	return core.SubagentToolRequest{
		OriginatingCommandID: nil,
		RequestID:            "request-1",
		CreatedAtMs:          0,
		Action: core.SubagentToolActionSpawn{
			SpawnWorktree:       func() *core.SpawnWorktree { w := core.UnavailableSpawnWorktree("fixture capture"); return &w }(),
			NoGithubCredentials: false,
			TaskType:            core.SubagentTaskTypeStraightforward,
			TaskName:            "audit deps",
			Instructions:        "check the lockfile",
			WorkingDirectory:    "",
			Context:             nil,
			Files:               nil,
		},
	}
}

func TestGithubQuerySubscriptionDispatchForwardsSubscribeListAndUnsubscribe(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	backend, _ := selectionBackend(t, sameModels)
	call := func(action core.SubagentToolAction) (bool, string) {
		t.Helper()
		result := backend.executeSubagentToolPrepared(t.Context(), "parent-1", core.SubagentToolRequest{
			RequestID:   "github-query",
			CreatedAtMs: 1_700_000_000_123,
			Action:      action,
		}, nil, nil, core.PeerEvidenceFromMailbox(false), nil)
		return result.IsError, result.Message
	}
	query := "is:issue label:bug"
	isError, message := call(core.SubagentToolActionSubscribeGithub{Query: &query, Follow: true})
	if isError {
		t.Fatal(message)
	}
	var subscribed map[string]any
	if err := json.Unmarshal([]byte(message), &subscribed); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"session": "parent-1", "query": "is:issue label:bug", "follow": true, "request_id": "github-query"}
	if !reflect.DeepEqual(subscribed, want) {
		t.Fatalf("subscribe = %v, want %v", subscribed, want)
	}
	if isError, message := call(core.SubagentToolActionListGithubSubscriptions{}); isError {
		t.Fatal(message)
	}
	isError, message = call(core.SubagentToolActionUnsubscribeGithub{SubscriptionID: "ghq-1"})
	if isError {
		t.Fatal(message)
	}
	if !strings.Contains(message, "ghq-1") {
		t.Fatal(message)
	}
	// The tool takes one of target and query, whatever sent the request.
	issue, hash := "is:issue", "#1"
	for _, tc := range []struct{ target, query *string }{{nil, nil}, {&hash, &issue}} {
		isError, message := call(core.SubagentToolActionSubscribeGithub{Target: tc.target, Query: tc.query})
		if !isError || !strings.Contains(message, "exactly one of target or query") {
			t.Fatalf("isError = %v, message = %q", isError, message)
		}
	}
}

// sameModels is `SAME_MODELS`: `parent` and `codex-high` offer the same models,
// and `deepseek`, which is pay-per-use, offers another.
var sameModels = map[string][]string{
	"parent":     {"luna", "nova"},
	"codex-high": {"luna", "nova"},
	"deepseek":   {"flash"},
}

// Hard-won: 435b4ed9: model selection sent a child to a nearly exhausted profile despite an enabled profile with quota.
func TestSpawnRunsTheChildOnTheProfileWithTheMostQuotaThatOffersTheModel(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	backend, exports := selectionBackend(t, sameModels)

	request := spawnWith()
	captured := *request.Action.(core.SubagentToolActionSpawn).SpawnWorktree
	expectedCapture := &captured
	result := backend.executeSubagentToolPrepared(t.Context(), "parent-1", request, nil, nil, core.PeerEvidenceFromMailbox(false), nil)

	if !strings.Contains(result.Message, "registration recorded") {
		t.Errorf("%s", result.Message)
	}
	registered := exports.registeredRequest(t)
	if registered.ProfileID != "codex-high" {
		t.Errorf("the spawn chose profile %q, want codex-high: the parent's own profile has no quota left and the pay-per-use one lacks the model", registered.ProfileID)
	}
	if !reflect.DeepEqual(registered.SpawnWorktree, expectedCapture) {
		t.Errorf("the registration carries the capture %+v, want %+v", registered.SpawnWorktree, expectedCapture)
	}
	if registered.Model == nil || *registered.Model != "luna" {
		t.Errorf("model = %v, want luna", registered.Model)
	}
	if registered.Effort == nil || *registered.Effort != "low" {
		t.Errorf("effort = %v, want low", registered.Effort)
	}

	// The same MCP spawn must use published paid balances after every
	// subscription is empty, without mistaking reset grants for paid funds.
	func() {
		reports := backend.quotaReports.Lock()
		defer backend.quotaReports.Unlock()
		for id, publication := range *reports {
			report := *publication.Report
			report.Windows = append([]wiretypes.QuotaWindow(nil), report.Windows...)
			for index := range report.Windows {
				none := uint8(0)
				report.Windows[index].RemainingPercent = &none
			}
			switch id {
			case "parent":
				banked := uint64(100)
				report.BankedResets = &banked
				report.PaidCredits = wiretypes.NewPaidCreditsLimited(0.0)
			case "codex-high":
				report.PaidCredits = wiretypes.NewPaidCreditsLimited(12.75)
			}
			publication.Report = &report
			(*reports)[id] = publication
		}
	}()
	// Spending a subscription's paid credits is the profile's own opt-in.
	config := selectionConfig()
	profile := config.Profiles["codex-high"]
	profile.LoadBalancingMayConsumeCredits = true
	config.Profiles["codex-high"] = profile
	exports.config = config
	backend.profileCatalogField.SyncNow(t.Context(), &config)
	result = backend.executeSubagentToolPrepared(t.Context(), "parent-1", spawnWith(), nil, nil, core.PeerEvidenceFromMailbox(false), nil)
	if !strings.Contains(result.Message, "registration recorded") {
		t.Errorf("%s", result.Message)
	}
	if got := exports.registeredRequest(t).ProfileID; got != "codex-high" {
		t.Errorf("the spawn over paid balances chose profile %q, want codex-high", got)
	}
}

// One login that cannot be discovered drops out on its own; it neither fails
// the answer nor stops a spawn from using the others.
func TestAProfileThatCannotBeDiscoveredIsLeftOutNotFatal(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	backend, exports := selectionBackend(t, map[string][]string{"parent": {"luna"}, "deepseek": {"flash"}})

	candidates, err := backend.SubagentCandidates(t.Context(), server.CandidateHost{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(candidates.Unavailable) == 0 || candidates.Unavailable[0].ProfileID != "codex-high" {
		t.Errorf("unavailable = %v", candidates.Unavailable)
	}
	if len(candidates.Offered) != 2 {
		t.Errorf("offered %d profiles, want 2", len(candidates.Offered))
	}

	refillParent(backend)
	result := backend.executeSubagentToolPrepared(t.Context(), "parent-1", spawnWith(), nil, nil, core.PeerEvidenceFromMailbox(false), nil)
	if !result.IsError || !strings.Contains(result.Message, "registration recorded") {
		t.Errorf("%s", result.Message)
	}
	if got := exports.registeredRequest(t).ProfileID; got != "parent" {
		t.Errorf("the spawn chose profile %q, want parent", got)
	}
}

// Reviewer model selection reports why a profile could not be checked
// instead of folding discovery failures into "no profile offers the model".
func TestReviewerModelSelectionReportsProfilesThatFailDiscovery(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}

	// Every enabled profile fails discovery.
	backend, _ := selectionBackend(t, map[string][]string{})
	_, err := backend.ReviewerCandidatesForModel(t.Context(), server.CandidateHost{}, "luna", nil, nil)
	if err == nil {
		t.Fatal("no profile could be discovered, and the model was offered")
	}
	message := err.Error()
	if !strings.Contains(message, "no reviewer profile is available") ||
		!strings.Contains(message, "codex-high (") ||
		!strings.Contains(message, "cannot be discovered") {
		t.Errorf("%s", message)
	}
	if strings.Contains(message, "no further enabled") {
		t.Errorf("%s", message)
	}
	_, err = backend.ReviewerAutoconfigureCandidates(t.Context(), server.CandidateHost{})
	if err == nil {
		t.Fatal("no profile could be discovered, and reviewers were configured")
	}
	message = err.Error()
	if !strings.Contains(message, "no reviewer profile is available") ||
		!strings.Contains(message, "deepseek (") ||
		!strings.Contains(message, "cannot be discovered") {
		t.Errorf("%s", message)
	}

	// Two profiles answer without the model; one fails discovery.
	backend, _ = selectionBackend(t, map[string][]string{"parent": {"flash"}, "deepseek": {"flash"}})
	candidates, err := backend.ReviewerCandidatesForModel(t.Context(), server.CandidateHost{}, "luna", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(candidates.Offered) != 0 {
		t.Errorf("offered %d profiles, want none", len(candidates.Offered))
	}
	if len(candidates.Unavailable) != 1 || candidates.Unavailable[0].ProfileID != "codex-high" {
		t.Fatalf("unavailable = %v", candidates.Unavailable)
	}
	var subagentBackend server.SubagentBackend = backend
	_, err = server.ResolveReviewerModelProfileSelection(t.Context(), server.CandidateHost{}, subagentBackend, "luna", nil, "reviewer")
	var failure *server.ApiFailure
	if !errors.As(err, &failure) {
		t.Fatalf("expected an API failure, got %v", err)
	}
	if !strings.Contains(failure.Message, "Could not check: codex-high (") || !strings.Contains(failure.Message, "cannot be discovered") {
		t.Errorf("%s", failure.Message)
	}
}

// Automatic reviewer selection that ends with no reviewers names the profiles
// that could not be checked, not only the ones that answered.
func TestAutoconfigureWithoutReviewersNamesProfilesThatFailedDiscovery(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	// `parent` answers but offers no model to configure a reviewer from; the
	// others fail discovery.
	backend, _ := selectionBackend(t, map[string][]string{"parent": {}})
	var subagentBackend server.SubagentBackend = backend
	settings := core.ReviewConfig{Legacy: &core.LegacyReview{}}
	config := selectionConfig()

	_, _, err := configuredChoices(t.Context(), server.CandidateHost{}, settings, &config, subagentBackend)
	if err == nil {
		t.Fatal("autoconfigure should find no reviewers")
	}
	message := err.Error()
	if !strings.Contains(message, "No reviewers are configured") {
		t.Errorf("%s", message)
	}
	if !strings.Contains(message, "Could not check:") ||
		!strings.Contains(message, "codex-high (") ||
		!strings.Contains(message, "cannot be discovered") {
		t.Errorf("%s", message)
	}
}

func TestReviewerReadyCandidatesDoNotTriggerStalledMuseRefresh(t *testing.T) {
	var calls atomic.Int64
	var stalled atomic.Bool
	probe := func(string) profilecatalog.ProbeRun {
		calls.Add(1)
		stall := stalled.Load()
		return func(ctx context.Context) (core.ProfileConfig, error) {
			if stall {
				<-ctx.Done()
				return core.ProfileConfig{}, ctx.Err()
			}
			model := "muse-model"
			return core.ProfileConfig{
				Model:      &model,
				Models:     []core.SessionConfigChoice{{Value: "muse-model", Name: "Muse", Description: nil}},
				Efforts:    []core.SessionConfigChoice{},
				ObservedAt: 1,
			}, nil
		}
	}
	catalog := profilecatalog.NewProfileCatalogWithProbe(probe)
	config := profilecatalog.TestConfig([]profilecatalog.ProfileCandidate{{ID: "muse", Kind: core.HarnessKindMuse}})
	catalog.SyncNow(t.Context(), &config)
	key := config.Profiles["muse"].CapabilitiesKey("muse")
	published := time.Now().Add(time.Second)
	for {
		entry, found := catalog.Snapshot().Get().Profiles[key]
		if found && entry.Choices.Kind == core.CapabilityStateReady {
			break
		}
		if time.Now().After(published) {
			t.Fatal("Muse choices published")
		}
		time.Sleep(time.Millisecond)
	}
	ready, err := catalog.ReadyCandidates("muse-model")
	if err != nil {
		t.Fatal(err)
	}
	if len(ready) != 1 {
		t.Errorf("ready candidates: %v", ready)
	}
	stalled.Store(true)
	before := calls.Load()
	exports := &recordingExports{config: config, parent: apiParentRecord("parent-1", "parent")}
	backend := NewApiBackend(client.NewSessionControl(apiControl{"parent-1"}), nil, exports)
	backend = backend.WithProfileCatalog(catalog)
	bounded, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	result, err := backend.ReviewerReadyCandidates(bounded, server.CandidateHost{}, "muse-model", nil)
	if err != nil {
		t.Fatalf("ready pass must not wait on the Muse refresh: %v", err)
	}
	if len(result.Offered) != 1 || result.Offered[0].ProfileID != "muse" {
		t.Fatalf("offered = %+v", result.Offered)
	}
	if calls.Load() != before {
		t.Errorf("the ready pass probed a profile: %d calls, was %d", calls.Load(), before)
	}
}

func TestReviewerDiscoveryWaitsForRequestedHarness(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	backend, exports := selectionBackend(t, map[string][]string{})
	config := selectionConfig()
	delete(config.Profiles, "codex-high")
	delete(config.Profiles, "deepseek")
	config.Profiles["other"] = core.NewHarnessProfile(core.HarnessKindAntigravity, t.TempDir())
	started := make(chan struct{}, 1)
	otherReady := make(chan struct{}, 1)
	release := make(chan struct{})
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	probe := func(id string) profilecatalog.ProbeRun {
		return func(ctx context.Context) (core.ProfileConfig, error) {
			if id == "parent" {
				select {
				case started <- struct{}{}:
				default:
				}
				select {
				case <-release:
				case <-ctx.Done():
					return core.ProfileConfig{}, ctx.Err()
				}
			}
			if id == "other" {
				select {
				case otherReady <- struct{}{}:
				default:
				}
			}
			model := "shared"
			return core.ProfileConfig{Model: &model, Models: []core.SessionConfigChoice{{Value: model, Name: model}}, ObservedAt: 1}, nil
		}
	}
	catalog := profilecatalog.NewProfileCatalogWithProbe(probe)
	exports.config = config
	catalog.Sync(&config)
	backend.profileCatalogField = catalog
	select {
	case <-otherReady:
	case <-time.After(5 * time.Second):
		t.Fatal("unrelated harness did not become ready")
	}
	key := config.Profiles["other"].CapabilitiesKey("other")
	deadline := time.Now().Add(5 * time.Second)
	for {
		entry, found := catalog.Snapshot().Get().Profiles[key]
		if found && entry.Choices.Kind == core.CapabilityStateReady {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("unrelated harness choices were not published")
		}
		time.Sleep(time.Millisecond)
	}
	harness := core.HarnessKindCodex
	choice := core.SubagentChoice{Model: "shared", Harness: &harness}
	result := make(chan accounts.SubagentCandidates, 1)
	errs := make(chan error, 1)
	go func() {
		candidates, err := backend.ReviewerCandidatesForModel(t.Context(), server.CandidateHost{}, "shared", nil, &choice)
		result <- candidates
		errs <- err
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("requested harness was not probed")
	}
	select {
	case <-result:
		t.Fatal("unrelated harness stopped discovery")
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	candidates := <-result
	if err := <-errs; err != nil {
		t.Fatal(err)
	}
	if len(candidates.Offered) != 1 || candidates.Offered[0].ProfileID != "parent" {
		t.Fatalf("candidates = %+v", candidates)
	}
}

func TestSessionProfileAndSubagentFilterBeforeProbe(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	backend, exports := selectionBackend(t, sameModels)
	config := profilecatalog.TestConfig([]profilecatalog.ProfileCandidate{{ID: "selected", Kind: core.HarnessKindCodex}, {ID: "unrelated", Kind: core.HarnessKindKimi}})
	profile := config.Profiles["selected"]
	profile.Environment = core.EnvironmentFromSources(map[string]core.EnvironmentValue{"CODEX_API_KEY": core.EnvironmentValueLiteral{Value: "test-key"}})
	config.Profiles["selected"] = profile
	// Releasing the blocked probe fails it, and the catalog retries that
	// failure a second later, so the probe may run again after the test.
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	defer close(release)
	base := modelsProbe(map[string][]string{"selected": {"luna"}, "unrelated": {"luna"}})
	catalog := profilecatalog.NewProfileCatalogWithProbe(func(id string) profilecatalog.ProbeRun {
		if id == "unrelated" {
			return func(ctx context.Context) (core.ProfileConfig, error) {
				select {
				case started <- struct{}{}:
				default:
				}
				select {
				case <-release:
					return core.ProfileConfig{}, errors.New("released")
				case <-ctx.Done():
					return core.ProfileConfig{}, ctx.Err()
				}
			}
		}
		return base(id)
	})
	exports.config = config
	catalog.Sync(&config)
	<-started
	replacement := backend.WithProfileCatalog(catalog)
	for _, discover := range []func(context.Context) (accounts.SubagentCandidates, error){
		func(ctx context.Context) (accounts.SubagentCandidates, error) {
			return replacement.SessionProfileCandidates(ctx, server.CandidateHost{}, server.SessionProfileFilter{Harnesses: []core.HarnessKind{core.HarnessKindCodex}})
		},
		func(ctx context.Context) (accounts.SubagentCandidates, error) {
			return replacement.SubagentCandidates(ctx, server.CandidateHost{}, []core.HarnessKind{core.HarnessKindCodex})
		},
	} {
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		candidates, err := discover(ctx)
		cancel()
		if err != nil || len(candidates.Offered) != 1 || candidates.Offered[0].ProfileID != "selected" {
			t.Fatalf("discovery = %+v, %v", candidates, err)
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	_, _ = replacement.SessionProfileCandidates(ctx, server.CandidateHost{}, server.SessionProfileFilter{})
	if !errors.Is(ctx.Err(), context.DeadlineExceeded) {
		t.Fatal("unconstrained discovery did not wait for blocked profile")
	}

}

// A provider placement discovers only its pool, so a stuck probe for
// another provider's profile of the same harness cannot hold it.
func TestProviderPlacementFiltersBeforeProbe(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	backend, exports := selectionBackend(t, sameModels)
	config := profilecatalog.TestConfig([]profilecatalog.ProfileCandidate{{ID: "selected", Kind: core.HarnessKindCodex}, {ID: "other", Kind: core.HarnessKindCodex}})
	profile := config.Profiles["selected"]
	profile.Environment = core.EnvironmentFromSources(map[string]core.EnvironmentValue{"CODEX_API_KEY": core.EnvironmentValueLiteral{Value: "test-key"}})
	config.Profiles["selected"] = profile
	other := core.NewHarnessProfile(core.HarnessKindCodex, t.TempDir())
	if err := os.WriteFile(filepath.Join(other.Home, "config.toml"), []byte(`model_provider = "ollama"`), 0600); err != nil {
		t.Fatal(err)
	}
	config.Profiles["other"] = other
	if _, ok := other.QuotaProvider().LaunchPreferenceKey(); !ok || other.QuotaProvider() == profile.QuotaProvider() {
		t.Fatalf("unexpected provider %v", other.QuotaProvider())
	}
	base := modelsProbe(map[string][]string{"selected": {"luna"}, "other": {"luna"}})
	release := make(chan struct{})
	defer close(release)
	catalog := profilecatalog.NewProfileCatalogWithProbe(func(id string) profilecatalog.ProbeRun {
		if id == "other" {
			return func(ctx context.Context) (core.ProfileConfig, error) {
				select {
				case <-release:
				case <-ctx.Done():
					return core.ProfileConfig{}, ctx.Err()
				}
				return base(id)(ctx)
			}
		}
		return base(id)
	})
	exports.config = config
	catalog.Sync(&config)
	replacement := backend.WithProfileCatalog(catalog)
	for _, name := range []string{"provider", "provider_of_profile"} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			var selected server.ProviderSessionSelection
			var err error
			if name == "provider" {
				selected, err = server.ResolveProviderSessionSelection(ctx, &replacement, &config, profile.QuotaProvider(), nil, server.CandidateHost{})
			} else {
				selected, _, err = server.ResolveCopiedSessionPlacement(ctx, &replacement, &config, "selected", nil, server.CandidateHost{})
			}
			defer selected.Reservation.Release()
			if err != nil || selected.ProfileID != "selected" || ctx.Err() != nil {
				t.Fatalf("placement = %q, %v, context %v", selected.ProfileID, err, ctx.Err())
			}
		})
	}
}
