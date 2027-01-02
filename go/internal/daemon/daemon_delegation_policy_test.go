// Port of the inline tests of mj-daemon/src/daemon/delegation/policy.rs.

package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/accounts"
	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/profilecatalog"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// policyTestModule is `module_path!()` of the tests of policy.rs.
const policyTestModule = "mj_daemon::daemon::delegation::policy::tests"

func policyTestPtr[T any](value T) *T { return &value }

// Hard-won: 53cccd856: a later auth warning replaced the failed turn's reconciliation
func TestPreferredProfileExpiryIsLevelTriggeredByCleanCurrentWeeklyReports(t *testing.T) {
	if isolateRuntimeFeedTest(t, policyTestModule) {
		return
	}
	skipWhenUnported(t, func() {
		// No database writer: exercise the synchronous publication branch.
		if store.DatabaseWriterInstalled() {
			t.Fatal("a database writer is installed")
		}
		state := testRuntimeState(t)
		stop, cancel := context.WithCancel(t.Context())
		t.Cleanup(cancel)
		p := newPolicy(state, &state.sessionManager, stop, func(controller.Controller) []accounts.QuotaRefreshRequest {
			return nil
		})
		insertReport := func(id, identity string) {
			reports := p.reports.Lock()
			(*reports)[id] = accounts.QuotaReportPublication{CacheIdentity: identity}
			p.reports.Unlock()
		}
		insertReport("codex", "account")
		now := core.EpochSeconds()
		week := int64(now) + 604_800
		report := wiretypes.ProfileQuota{
			ProfileID: "codex",
			Harness:   core.HarnessKindCodex,
			Windows: []wiretypes.QuotaWindow{{
				Label:                "Week",
				RemainingPercent:     policyTestPtr(uint8(1)),
				DurationSeconds:      policyTestPtr(int64(604_800)),
				ResetsAtEpochSeconds: policyTestPtr(week),
			}},
			RefreshedAtEpochSeconds: now,
		}
		var replica wiretypes.RuntimeReplica
		feedApply(t, &replica, feedMustChanges(t, state, nil, false))
		preferred := func() map[string]struct{} {
			quotas := replica.Projection.Metadata.Quotas.Get()
			set := map[string]struct{}{}
			for id := range quotas.PreferredProfiles {
				set[id] = struct{}{}
			}
			return set
		}
		setPreferred := func(id string) {
			if err := state.setPreferredProfileSync(id, true); err != nil {
				t.Fatal(err)
			}
		}
		// Re-pin at the floor: the next identical reading still expires it.
		for _, remaining := range []uint8{1, 1, 0} {
			setPreferred("codex")
			report := cloneProfileQuota(report)
			report.Windows[0].RemainingPercent = policyTestPtr(remaining)
			p.Quota(QuotaUpdateReport{Value: accounts.QuotaRefreshOutcome{
				CacheIdentity:      "account",
				Report:             report,
				CredentialsChanged: false,
			}})
			if state.quotaTelemetry.IsPreferred("codex") {
				t.Fatalf("remaining %d: the floor reading did not expire the preference", remaining)
			}
			feedApply(t, &replica, feedMustChanges(t, state, feedCursor(&replica), false))
			if len(preferred()) != 0 {
				t.Fatalf("remaining %d: the expiry was not published: %v", remaining, preferred())
			}
		}
		for _, current := range []struct {
			err      *string
			reset    int64
			identity string
		}{
			{policyTestPtr("probe failed"), int64(now) + 604_800, "account"},
			{nil, int64(now) - 1, "account"},
			{nil, int64(now) + 604_800, "obsolete-account"},
		} {
			setPreferred("codex")
			report := cloneProfileQuota(report)
			report.Error = current.err
			report.Windows[0].ResetsAtEpochSeconds = policyTestPtr(current.reset)
			p.Quota(QuotaUpdateReport{Value: accounts.QuotaRefreshOutcome{
				CacheIdentity:      current.identity,
				Report:             report,
				CredentialsChanged: false,
			}})
			if !state.quotaTelemetry.IsPreferred("codex") {
				t.Fatalf("%+v: the preference expired", current)
			}
			feedApply(t, &replica, feedMustChanges(t, state, feedCursor(&replica), false))
			if _, held := preferred()["codex"]; !held {
				t.Fatalf("%+v: the preference left the projection", current)
			}
		}
		// A delayed expiry running after a restored clean report must not clear
		// the preference.
		restored := cloneProfileQuota(report)
		restored.Windows[0].RemainingPercent = policyTestPtr(uint8(80))
		p.Quota(QuotaUpdateReport{Value: accounts.QuotaRefreshOutcome{
			CacheIdentity:      "account",
			Report:             restored,
			CredentialsChanged: false,
		}})
		expired, err := state.expirePreferredProfileSync("codex")
		if err != nil {
			t.Fatal(err)
		}
		if expired {
			t.Fatal("a delayed expiry cleared the restored preference")
		}
		if !state.quotaTelemetry.IsPreferred("codex") {
			t.Fatal("the restored preference is gone")
		}

		// Antigravity expiry checks only the profile's configured weekly pools.
		withOwner(state, func(owner *runtimeStateOwner) struct{} {
			config := owner.controller().Config
			config.Profiles = maps.Clone(config.Profiles)
			agy := core.NewHarnessProfile(core.HarnessKindAntigravity, "/tmp/agy-test")
			agy.ThirdPartyModels = true
			config.Profiles["agy-both"] = agy
			agyGemini := core.NewHarnessProfile(core.HarnessKindAntigravity, "/tmp/agy-gemini-test")
			agyGemini.ThirdPartyModels = false
			config.Profiles["agy-gemini"] = agyGemini
			owner.installConfig(config)
			return struct{}{}
		})
		for _, entry := range [][2]string{
			{"agy-both", "agy-both-acct"},
			{"agy-gemini", "agy-gem-acct"},
		} {
			insertReport(entry[0], entry[1])
			setPreferred(entry[0])
		}
		agyReport := func(profileID string, gemini, claude uint8) wiretypes.ProfileQuota {
			return wiretypes.ProfileQuota{
				ProfileID: profileID,
				Harness:   core.HarnessKindAntigravity,
				Windows: []wiretypes.QuotaWindow{
					{
						Label:                "Week",
						RemainingPercent:     policyTestPtr(gemini),
						DurationSeconds:      policyTestPtr(int64(604_800)),
						ModelScope:           policyTestPtr("gemini,!argon"),
						ResetsAtEpochSeconds: policyTestPtr(week),
					},
					{
						Label:                "Week",
						RemainingPercent:     policyTestPtr(claude),
						DurationSeconds:      policyTestPtr(int64(604_800)),
						ModelScope:           policyTestPtr("claude,gpt"),
						ResetsAtEpochSeconds: policyTestPtr(week),
					},
				},
				RefreshedAtEpochSeconds: now,
			}
		}
		// With `third_party_models = false`, the unused Claude pool is filtered
		// out of surfaced reports, so exhausting Gemini expires `agy-gemini`
		// even while Claude still has 80%.
		p.Quota(QuotaUpdateReport{Value: accounts.QuotaRefreshOutcome{
			CacheIdentity: "agy-gem-acct",
			Report:        agyReport("agy-gemini", 1, 80),
		}})
		if state.quotaTelemetry.IsPreferred("agy-gemini") {
			t.Fatal("exhausting Gemini did not expire agy-gemini")
		}
		// With `third_party_models = true`, both pools are configured, so
		// exhausting Gemini alone keeps `agy-both` preferred until Claude also
		// reaches the floor.
		p.Quota(QuotaUpdateReport{Value: accounts.QuotaRefreshOutcome{
			CacheIdentity: "agy-both-acct",
			Report:        agyReport("agy-both", 1, 80),
		}})
		if !state.quotaTelemetry.IsPreferred("agy-both") {
			t.Fatal("exhausting Gemini alone expired agy-both")
		}
		p.Quota(QuotaUpdateReport{Value: accounts.QuotaRefreshOutcome{
			CacheIdentity: "agy-both-acct",
			Report:        agyReport("agy-both", 1, 1),
		}})
		if state.quotaTelemetry.IsPreferred("agy-both") {
			t.Fatal("exhausting both pools did not expire agy-both")
		}
		cancel()
	})
}

func TestALaterAuthWarningDoesNotDisplaceTheFailedTurnsReconciliation(t *testing.T) {
	code := "Authentication required"
	turn := core.MaterializedTurnOutcome{
		AnsweredThrough: nil,
		Diagnostic: &core.TurnDiagnostic{
			Code:              &code,
			HTTPStatus:        nil,
			Message:           "Authentication required",
			ResetAt:           nil,
			RetryAfterSeconds: nil,
			LoginFingerprint:  policyTestPtr("failed-token"),
		},
		Usage:             nil,
		CommandID:         "task",
		AcceptedOrdinal:   policyTestPtr(uint64(7)),
		TurnStartPosition: policyTestPtr(uint64(8)),
		CompletedOrdinal:  10,
		CompletedAtMs:     0,
		Outcome:           core.TurnOutcomeKindCompleted{StopReason: "error"},
		WorkFacts:         nil,
	}
	cause := core.CredentialSyncCauseForFailedTurn("child", &turn)
	if cause == nil {
		t.Fatal("called `Option::unwrap()` on a `None` value")
	}
	var current core.LoginFingerprint = core.LoginFingerprintAccessToken{Value: "failed-token"}
	home := t.TempDir()
	profile := core.NewHarnessProfile(core.HarnessKindClaude, home)
	for _, warningSeenFirst := range []bool{false, true} {
		credentials := core.CredentialSyncHandle{
			Targets:  async.NewWatchCell([]core.CredentialSyncTarget{}),
			Triggers: async.NewUnbounded[core.SyncTrigger](),
		}
		rejected := &sessionruntime.DeliveryRegistry{}
		var tracker CredentialSyncSignalTracker
		snapshot := sessionruntime.DelegationObservation{
			CredentialSignal: &core.CredentialSyncSignal{
				Ordinal:          11,
				Reason:           core.CredentialSyncReasonAuthenticationFailure,
				LoginFingerprint: nil,
			},
		}
		if warningSeenFirst {
			scheduleObservedCredentialSyncs(&tracker, &credentials, rejected, "child", "helper", &snapshot)
		}
		// The projection publishes only ordinal 11 as its latest signal,
		// even when the same page also completes turn 10.
		snapshot.Outcome = &turn
		scheduleObservedCredentialSyncs(&tracker, &credentials, rejected, "child", "helper", &snapshot)
		registry := rejected.Lock()
		if verdict := registry.FailureVerdict("helper", cause, current, false); !reflect.DeepEqual(verdict, core.LoginFailureVerdict(core.LoginFailureVerdictDeciding{})) {
			t.Fatalf("verdict = %#v, want Deciding", verdict)
		}
		first, ok, _ := credentials.Triggers.TryRecv()
		if !ok {
			t.Fatal("called `Result::unwrap()` on an `Err` value")
		}
		second, ok, _ := credentials.Triggers.TryRecv()
		if !ok {
			t.Fatal("called `Result::unwrap()` on an `Err` value")
		}
		warning, completed := second, first
		if warningSeenFirst {
			warning, completed = first, second
		}
		if warning.Cause == nil || warning.Cause.Ordinal != 11 {
			t.Fatalf("warning cause = %+v, want ordinal 11", warning.Cause)
		}
		if !reflect.DeepEqual(completed.Cause, cause) {
			t.Fatalf("completed cause = %+v, want %+v", completed.Cause, cause)
		}
		registry.Observe(&core.CredentialSyncResult{
			ProfileID: completed.ProfileID,
			Trigger:   completed.Cause,
			Failure:   nil,
			Partial:   false,
			Outcomes: []core.CredentialSyncOutcome{{
				SessionID:          cause.SessionID,
				UnchangedLogin:     core.LoginFingerprintAccessToken{Value: "fixture"},
				CurrentAccessToken: cause.LoginFingerprint,
				Actions:            []core.CredentialSyncAction{},
				StepFailures:       nil,
			}},
		}, &profile)
		if verdict := registry.FailureVerdict("helper", cause, current, false); !reflect.DeepEqual(verdict, core.LoginFailureVerdict(core.LoginFailureVerdictRefused{})) {
			t.Fatalf("verdict = %#v, want Refused", verdict)
		}
		rejected.Unlock()

		snapshot.CredentialSignal = &core.CredentialSyncSignal{
			Ordinal:          cause.Ordinal,
			Reason:           cause.Reason,
			LoginFingerprint: cause.LoginFingerprint,
		}
		scheduleObservedCredentialSyncs(&tracker, &credentials, rejected, "child", "helper", &snapshot)
		if extra, ok, _ := credentials.Triggers.TryRecv(); ok {
			t.Fatalf("reobserving the turn must not reconcile it again: %+v", extra)
		}
	}
}

// Hard-won: #1487: an older native-source scan could publish over edited profile inputs.
func TestObsoleteQuotaSourceScanIsDiscardedAndForceCarriesForward(t *testing.T) {
	old := core.DefaultConfig()
	current := old
	current.Profiles = maps.Clone(old.Profiles)
	current.Profiles["edited"] = core.NewHarnessProfile(core.HarnessKindCodex, "quota-source-edited")

	var scan quotaSourceScan
	quotaSourceScanRequest(&scan, quotaRefreshIntentReconcileSources{})
	if started := quotaSourceScanStart(&scan, old, nil, time.Now()); !reflect.DeepEqual(started, quotaRefreshIntent(quotaRefreshIntentReconcileSources{})) {
		t.Fatalf("start = %#v, want ReconcileSources", started)
	}
	const taskID = 1
	quotaSourceScanTaskStarted(&scan, taskID)
	quotaSourceScanRequest(&scan, quotaRefreshIntentForce{})

	intent, obsolete, found := quotaSourceScanFinish(&scan, taskID, &current)
	if !found {
		t.Fatal("called `Option::unwrap()` on a `None` value")
	}
	if !obsolete {
		t.Fatal("the old scan must not be applied to edited config")
	}
	if !reflect.DeepEqual(intent, quotaRefreshIntent(quotaRefreshIntentForce{})) {
		t.Fatalf("intent = %#v, want Force", intent)
	}
	if started := quotaSourceScanStart(&scan, current, nil, time.Now()); !reflect.DeepEqual(started, quotaRefreshIntent(quotaRefreshIntentForce{})) {
		t.Fatalf("start = %#v, want Force", started)
	}
}

func TestQueuedForceDominatesSourceReconciliation(t *testing.T) {
	config := core.DefaultConfig()
	var scan quotaSourceScan
	quotaSourceScanRequest(&scan, quotaRefreshIntentForce{})
	if started := quotaSourceScanStart(&scan, config, nil, time.Now()); !reflect.DeepEqual(started, quotaRefreshIntent(quotaRefreshIntentForce{})) {
		t.Fatalf("start = %#v, want Force", started)
	}
	const taskID = 1
	quotaSourceScanTaskStarted(&scan, taskID)
	quotaSourceScanRequest(&scan, quotaRefreshIntentReconcileSources{})
	intent, obsolete, found := quotaSourceScanFinish(&scan, taskID, &config)
	if !found {
		t.Fatal("called `Option::unwrap()` on a `None` value")
	}
	if !obsolete {
		t.Fatal("a queued successor makes the scan obsolete")
	}
	if !reflect.DeepEqual(intent, quotaRefreshIntent(quotaRefreshIntentForce{})) {
		t.Fatalf("intent = %#v, want Force", intent)
	}
	if started := quotaSourceScanStart(&scan, config, nil, time.Now()); !reflect.DeepEqual(started, quotaRefreshIntent(quotaRefreshIntentForce{})) {
		t.Fatalf("start = %#v, want Force", started)
	}
}

// A failed scan waits for its retry, each failure doubling the wait up to the
// cap, and a scan that works starts the count again. A request that brings
// nothing new waits with the retry; a person's refresh and a changed
// configuration start it at once (#2704).
func TestAFailedQuotaSourceScanRunsAgainAfterABackoff(t *testing.T) {
	const base = time.Second
	config := core.DefaultConfig()
	edited := core.DeepClone(config)
	edited.Phone.Enabled = !edited.Phone.Enabled
	now := time.Unix(1_000_000, 0)
	reconcile := quotaRefreshIntent(quotaRefreshIntentReconcileSources{})
	force := quotaRefreshIntent(quotaRefreshIntentForce{})
	var task uint64
	var scan quotaSourceScan
	start := func(config core.Config, at time.Time, want quotaRefreshIntent) {
		t.Helper()
		started := quotaSourceScanStart(&scan, config, nil, at)
		if !reflect.DeepEqual(started, want) {
			t.Fatalf("start = %#v, want %#v", started, want)
		}
		if started != nil {
			task++
			quotaSourceScanTaskStarted(&scan, task)
		}
	}
	// fail ends the running scan and answers how long its retry waits.
	fail := func(current core.Config, wantRefresh bool, wantFailures uint32) time.Duration {
		t.Helper()
		refresh, failures, found := quotaSourceScanFail(&scan, task, &current, now, base)
		if !found || refresh != wantRefresh || failures != wantFailures {
			t.Fatalf("fail = (refresh %t, failures %d, found %t), want (%t, %d, true)",
				refresh, failures, found, wantRefresh, wantFailures)
		}
		return scan.(quotaSourceScanRetrying).at.Sub(now)
	}

	// The scan at startup fails and waits one base for its retry. A quota
	// read that asks again in the meantime waits with it.
	quotaSourceScanRequest(&scan, reconcile)
	start(config, now, reconcile)
	if wait := fail(config, false, 1); wait != base {
		t.Fatalf("the first retry waits %v", wait)
	}
	quotaSourceScanRequest(&scan, reconcile)
	start(config, now.Add(base-time.Millisecond), nil)
	now = now.Add(base)
	start(config, now, reconcile)
	// Another read during the retry waits for the next one, which waits twice
	// as long.
	quotaSourceScanRequest(&scan, reconcile)
	if wait := fail(config, false, 2); wait != 2*base {
		t.Fatalf("the second retry waits %v", wait)
	}

	// A person's refresh starts the scan at once. When it fails, the caller
	// answers the refresh, the retry only reconciles, and a read that
	// arrived meanwhile changes neither.
	quotaSourceScanRequest(&scan, force)
	start(config, now, force)
	quotaSourceScanRequest(&scan, reconcile)
	fail(config, true, 3)
	start(config, now, nil)

	// A person's refresh that arrives while the scan runs is owed a scan of
	// its own, at once.
	quotaSourceScanRequest(&scan, force)
	start(config, now, force)
	quotaSourceScanRequest(&scan, force)
	fail(config, false, 4)
	start(config, now, force)
	fail(config, true, 5)

	// A changed configuration starts the scan at once, and so does one that
	// changes while the scan runs.
	start(edited, now, reconcile)
	fail(config, false, 6)
	start(config, now, reconcile)
	fail(config, false, 7)

	// The wait stops growing at the cap.
	for failures := uint32(8); failures < 30; failures++ {
		now = now.Add(quotaSourceRetryCap)
		start(config, now, reconcile)
		if wait := fail(config, false, failures); wait > quotaSourceRetryCap {
			t.Fatalf("retry %d waits %v, past the cap %v", failures, wait, quotaSourceRetryCap)
		} else if failures == 29 && wait != quotaSourceRetryCap {
			t.Fatalf("retry %d waits %v, short of the cap %v", failures, wait, quotaSourceRetryCap)
		}
	}

	// A scan that works ends the backoff: the next failure waits one base.
	now = now.Add(quotaSourceRetryCap)
	start(config, now, reconcile)
	if _, obsolete, found := quotaSourceScanFinish(&scan, task, &config); !found || obsolete {
		t.Fatalf("the retry finished as obsolete %t, found %t", obsolete, found)
	}
	if _, idle := scan.(quotaSourceScanIdle); !idle {
		t.Fatalf("after a scan worked the scan is %#v", scan)
	}
	quotaSourceScanRequest(&scan, reconcile)
	start(config, now, reconcile)
	if wait := fail(config, false, 1); wait != base {
		t.Fatalf("after a scan worked the first retry waits %v", wait)
	}
}

// Hard-won: #1487: native source edits were missed when Mjolnir config was unchanged.
func TestNativeCodexProviderEditRepublishesOnlyChangedSourceRequests(t *testing.T) {
	home := t.TempDir()
	nativeConfig := filepath.Join(home, "config.toml")
	writeProvider := func(envKey string) {
		text := "model_provider = \"custom\"\n" +
			"[model_providers.custom]\n" +
			"base_url = \"https://api.invalid/v1\"\n" +
			"env_key = \"" + envKey + "\"\n" +
			"wire_api = \"responses\"\n"
		if err := os.WriteFile(nativeConfig, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeProvider("ZAI_API_KEY")
	codex := core.NewHarnessProfile(core.HarnessKindCodex, home)
	codex.Environment = core.EnvironmentFromMap(map[string]string{
		"ZAI_API_KEY":     "first-provider-key",
		"ZAI_API_KEY_TWO": "second-provider-key",
	})
	otherHome := t.TempDir()
	claude := core.NewHarnessProfile(core.HarnessKindClaude, otherHome)
	config := core.DefaultConfig()
	config.Profiles = map[string]core.HarnessProfile{"codex": codex, "claude": claude}
	controllerArg := controller.Controller{Config: config, State: core.NewStateState()}
	before := QuotaRefreshProfiles(&controllerArg)
	profilesTx, profilesRx := async.NewWatch(QuotaRefreshBatch{})
	batch := QuotaRefreshBatch{Profiles: before}

	writeProvider("ZAI_API_KEY_TWO")
	after := QuotaRefreshProfiles(&controllerArg)
	if !replaceSourceRequests(&batch, profilesTx, slices.Clone(after), nil, nil, false) {
		t.Fatal("a native provider edit did not republish the requests")
	}

	published := profilesRx.Borrow()
	if published.RefreshSequence != 0 {
		t.Fatal("source reconciliation is not Force")
	}
	requestOf := func(requests []accounts.QuotaRefreshRequest, id string) accounts.QuotaRefreshRequest {
		t.Helper()
		for _, request := range requests {
			if request.ProfileID == id {
				return request
			}
		}
		t.Fatalf("no request for %s", id)
		return accounts.QuotaRefreshRequest{}
	}
	beforeCodex, afterCodex := requestOf(before, "codex"), requestOf(after, "codex")
	if beforeCodex.CacheIdentity() == afterCodex.CacheIdentity() {
		t.Fatal("the edited provider did not change the codex cache identity")
	}
	if !sameQuotaRequest(requestOf(before, "claude"), requestOf(after, "claude")) {
		t.Fatal("the unedited claude request changed")
	}

	firstGeneration := published.Generation
	if replaceSourceRequests(&batch, profilesTx, slices.Clone(after), nil, nil, false) {
		t.Fatal("unchanged requests were republished")
	}
	if got := profilesRx.Borrow().Generation; got != firstGeneration {
		t.Fatalf("generation = %d, want %d", got, firstGeneration)
	}

	addedHome := t.TempDir()
	controllerArg.Config.Profiles = maps.Clone(controllerArg.Config.Profiles)
	controllerArg.Config.Profiles["added"] = core.NewHarnessProfile(core.HarnessKindClaude, addedHome)
	grown := QuotaRefreshProfiles(&controllerArg)
	if !replaceSourceRequests(&batch, profilesTx, slices.Clone(grown), nil, nil, false) {
		t.Fatal("a new profile did not republish the requests")
	}
	ids := []string{}
	for _, request := range profilesRx.Borrow().Profiles {
		ids = append(ids, request.ProfileID)
	}
	if !reflect.DeepEqual(ids, []string{"added", "claude", "codex"}) {
		t.Fatalf("published profiles = %v", ids)
	}
}

// A person's refresh reaches the poller even when another change to the batch
// is published before the poller reads it, and it is answered only once.
func TestARequestedQuotaRefreshSurvivesALaterBatchPublication(t *testing.T) {
	if isolateRuntimeFeedTest(t, policyTestModule) {
		return
	}
	state := testRuntimeState(t)
	stop, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	p := newPolicy(state, &state.sessionManager, stop, func(controller.Controller) []accounts.QuotaRefreshRequest {
		return nil
	})
	// The poller of this test starts only after both publications, so it
	// always sees just the later one.
	p.profilesTx.Close()
	<-p.Services.quotaRefresherStopped
	profilesTx, profilesRx := async.NewWatch(QuotaRefreshBatch{})
	p.profilesTx = profilesTx

	withOwner(state, func(owner *runtimeStateOwner) struct{} {
		config := owner.controller().Config
		config.Profiles = maps.Clone(config.Profiles)
		for _, id := range []string{"first", "second"} {
			disabled := core.NewHarnessProfile(core.HarnessKindClaude, t.TempDir())
			disabled.Enabled = false
			config.Profiles[id] = disabled
		}
		owner.installConfig(config)
		return struct{}{}
	})
	// A live session on a disabled Claude profile changes the batch's grants.
	liveSessionsOn := func(profileIDs ...string) {
		var live []core.CredentialSyncTarget
		for _, id := range profileIDs {
			live = append(live, core.CredentialSyncTarget{ProfileID: id, Harness: core.HarnessKindClaude})
		}
		state.credentialTargets.SendReplace(live)
		p.syncGrantOnlyProfiles()
		if got := len(profilesTx.Borrow().Grants); got != len(profileIDs) {
			t.Fatalf("published grants = %d, want %d", got, len(profileIDs))
		}
	}

	grants := withOwner(state, func(owner *runtimeStateOwner) []accounts.QuotaRefreshRequest {
		return scanQuotaSources(controller.Controller{Config: owner.controller().Config}, func(controller.Controller) []accounts.QuotaRefreshRequest {
			return nil
		}, nil).grants
	})
	p.applySourceScan(quotaRefreshIntentForce{}, quotaSources{profiles: []accounts.QuotaRefreshRequest{probelessRequest("a")}, grants: grants}, nil)
	liveSessionsOn("first")

	stored := storedReport("a", 60)
	updatesTx, updates := async.NewMpsc[QuotaUpdate](32)
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		runQuotaRefresher(func(*accounts.QuotaRefreshRequest) (wiretypes.ProfileQuota, bool) {
			return stored, true
		}, profilesRx, updatesTx)
	}()
	t.Cleanup(func() {
		profilesTx.Close()
		updates.Close()
		<-stopped
	})
	// The stored report is fresh, so only the request makes this a cycle.
	requireReport(t, nextQuotaUpdate(t, updates))
	requireRefreshing(t, nextQuotaUpdate(t, updates), "a")
	requireReport(t, nextQuotaUpdate(t, updates))
	requireFinished(t, nextQuotaUpdate(t, updates), 1)

	liveSessionsOn("first", "second")
	assertQuotaQuiet(t, updates)
}

// A quota probe can replace an expired login even when
// its reading no longer applies. Discovery must wake without a named read.
func TestQuotaCredentialChangeWakesExpiredDiscovery(t *testing.T) {
	if isolateRuntimeFeedTest(t, policyTestModule) {
		return
	}
	state := testRuntimeState(t)
	home := t.TempDir()
	config := core.DefaultConfig()
	config.Profiles = map[string]core.HarnessProfile{"x": loggedInCodexProfile(t, home)}
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		login := filepath.Join(home, "auth.json")
		const renewed = `{"OPENAI_API_KEY":"renewed-key"}`
		probe := func(id string) profilecatalog.ProbeRun {
			return func(context.Context) (core.ProfileConfig, error) {
				data, err := os.ReadFile(login)
				if err != nil {
					return core.ProfileConfig{}, err
				}
				if string(data) != renewed {
					return core.ProfileConfig{}, errors.New("create ACP session (ACP auth_required): Authentication required: Your session has expired. Sign in again to continue.")
				}
				return profilecatalog.TestChoices(id), nil
			}
		}
		catalog := profilecatalog.BuildProfileCatalog(ctx, probe, func(id, _ string) profilecatalog.ProbeRun { return probe(id) })
		catalog.SyncNow(ctx, &config)
		synctest.Wait()
		if ready, err := catalog.ReadyCandidates(""); err != nil || len(ready) != 0 {
			t.Fatalf("before renewal: ready=%v err=%v", ready, err)
		}
		requireNoError(t, os.WriteFile(login, []byte(renewed), 0o600))
		p := policy{state: state, catalog: catalog, reports: async.NewMutex(accounts.QuotaReportMap{})}
		p.credentials.Handle.Triggers = async.NewUnbounded[core.SyncTrigger]()
		p.Quota(QuotaUpdateReport{Value: accounts.QuotaRefreshOutcome{
			Report:             wiretypes.ProfileQuota{ProfileID: "x", Harness: core.HarnessKindCodex},
			CredentialsChanged: true,
		}})
		synctest.Wait()
		if ready, err := catalog.ReadyCandidates(""); err != nil || len(ready) != 1 {
			t.Fatalf("after renewal: ready=%v err=%v", ready, err)
		}
	})
}

// Hard-won: #1487: an old quota result repopulated an edited profile's slot.
func TestQuotaResultFromOldProfileIdentityCannotRepopulateEditedSlot(t *testing.T) {
	reports := accounts.QuotaReportMap{
		"codex": {
			LoginError:    nil,
			CacheIdentity: "old-profile",
			LastGood:      nil,
			Report: &wiretypes.ProfileQuota{
				ProfileID:               "codex",
				Harness:                 core.HarnessKindCodex,
				Windows:                 []wiretypes.QuotaWindow{},
				RefreshedAtEpochSeconds: 0,
			},
		},
	}
	outcome := accounts.QuotaRefreshOutcome{
		CacheIdentity: "old-profile",
		Report: wiretypes.ProfileQuota{
			ProfileID:               "codex",
			Harness:                 core.HarnessKindCodex,
			Windows:                 []wiretypes.QuotaWindow{},
			Error:                   policyTestPtr("old request failed"),
			RefreshedAtEpochSeconds: 1,
		},
		CredentialsChanged: false,
	}
	reconcileQuotaPublications(&reports, map[string]string{"codex": "edited-profile"})
	if publishQuotaOutcome(&reports, &outcome) {
		t.Fatal("an outcome of the old identity was published")
	}
	if reports["codex"].Report != nil {
		t.Fatal("the edited slot holds a report")
	}
	if reports["codex"].LastGood != nil {
		t.Fatal("the edited slot holds a last good report")
	}
}

func TestFaultProbeDeduplicatesAndRespectsHoldsAndFreshReports(t *testing.T) {
	config := core.DefaultConfig()
	config.Profiles = maps.Clone(config.Profiles)
	config.Profiles["claude"] = core.NewHarnessProfile(core.HarnessKindClaude, "/tmp/probe-test")
	controllerArg := controller.Controller{Config: config, State: core.NewStateState()}
	batch := QuotaRefreshBatch{Profiles: QuotaRefreshProfiles(&controllerArg)}
	pending := map[string]struct{ V0, V1 uint64 }{}
	var next uint64
	reports := accounts.QuotaReportMap{}
	for range 10 {
		scheduleFaultProbes(&batch, pending, &next, reports,
			map[string]uint64{"claude": 10, "unsupported": 10}, 20)
	}
	if next != 1 {
		t.Fatalf("next = %d, want 1", next)
	}
	if len(batch.ForcedProbes) != 1 {
		t.Fatalf("forced probes = %v, want one", batch.ForcedProbes)
	}
	clear(pending)
	report := wiretypes.ProfileQuota{
		AccountIdentityHash:          nil,
		ProfileID:                    "claude",
		Harness:                      core.HarnessKindClaude,
		Windows:                      []wiretypes.QuotaWindow{},
		Error:                        policyTestPtr("hold"),
		RefreshedAtEpochSeconds:      1,
		RateLimitedUntilEpochSeconds: policyTestPtr(uint64(30)),
	}
	reports["claude"] = accounts.QuotaReportPublication{
		LoginError:    nil,
		CacheIdentity: "",
		LastGood:      nil,
		Report:        &report,
	}
	probe := func() map[string]uint64 { return map[string]uint64{"claude": 10} }
	if scheduleFaultProbes(&batch, pending, &next, reports, probe(), 20) {
		t.Fatal("a hold did not suppress the probe")
	}
	held := reports["claude"].Report
	held.RateLimitedUntilEpochSeconds = nil
	held.Error = nil
	// Strictly newer report (> failed_at) suppresses a redundant probe.
	held.RefreshedAtEpochSeconds = 11
	if scheduleFaultProbes(&batch, pending, &next, reports, probe(), 20) {
		t.Fatal("a newer report did not suppress the probe")
	}
	// Same-second failure (refreshed_at == failed_at) still queues a follow-up probe.
	if !scheduleFaultProbes(&batch, pending, &next, reports, map[string]uint64{"claude": 11}, 20) {
		t.Fatal("a same-second failure did not queue a follow-up probe")
	}
	if next != 2 {
		t.Fatalf("next = %d, want 2", next)
	}
}

func TestFaultProbeCompletionReleasesOnlySettledProfiles(t *testing.T) {
	type probe = struct{ V0, V1 uint64 }
	pending := map[string]probe{
		"a": {1, 10},
		"b": {1, 10},
		"c": {2, 10},
	}
	probing := map[string]struct{}{"b": {}}
	outcome := func(refreshedAt uint64) QuotaUpdate {
		return QuotaUpdateReport{Value: accounts.QuotaRefreshOutcome{
			CacheIdentity: "",
			Report: wiretypes.ProfileQuota{
				ProfileID:               "b",
				Harness:                 core.HarnessKindClaude,
				Windows:                 []wiretypes.QuotaWindow{},
				RefreshedAtEpochSeconds: refreshedAt,
			},
			CredentialsChanged: false,
		}}
	}
	// Finished(generation 1) settles `a`, keeps active `b`, and keeps newer-generation `c`.
	settleFaultProbes(pending, probing, QuotaUpdateFinished{Generation: 1})
	if !reflect.DeepEqual(pending, map[string]probe{"b": {1, 10}, "c": {2, 10}}) {
		t.Fatalf("pending = %v", pending)
	}
	// An in-flight pre-fault report (refreshed_at <= failed_at) must not clear `b`.
	settleFaultProbes(pending, probing, outcome(10))
	if _, held := pending["b"]; !held {
		t.Fatal("a pre-fault report cleared b")
	}
	// Post-fault report (refreshed_at > failed_at) clears `b`.
	settleFaultProbes(pending, probing, outcome(11))
	if !reflect.DeepEqual(pending, map[string]probe{"c": {2, 10}}) {
		t.Fatalf("pending = %v", pending)
	}
	settleFaultProbes(pending, probing, QuotaUpdateFinished{Generation: 2})
	if len(pending) != 0 {
		t.Fatalf("pending = %v, want empty", pending)
	}
}

func TestFailedProbeKeepsTheLastGoodReading(t *testing.T) {
	good := wiretypes.ProfileQuota{
		AccountIdentityHash: nil,
		ProfileID:           "claude",
		Harness:             core.HarnessKindClaude,
		Windows: []wiretypes.QuotaWindow{{
			Label:                "5-hour",
			RemainingPercent:     policyTestPtr(uint8(0)),
			DurationSeconds:      policyTestPtr(int64(18_000)),
			ResetsAtEpochSeconds: policyTestPtr(int64(9_000)),
		}},
		MonthlyPriceUsd:         policyTestPtr(uint32(200)),
		RefreshedAtEpochSeconds: 10,
	}
	reports := accounts.QuotaReportMap{
		"claude": {
			LoginError:    nil,
			CacheIdentity: "claude-account",
			LastGood:      nil,
			Report:        nil,
		},
	}
	success := accounts.QuotaRefreshOutcome{
		CacheIdentity:      "claude-account",
		Report:             cloneProfileQuota(good),
		CredentialsChanged: false,
	}
	if !publishQuotaOutcome(&reports, &success) {
		t.Fatal("the success was not published")
	}
	if !reflect.DeepEqual(reports["claude"].LastGood, &good) {
		t.Fatalf("last good = %+v, want %+v", reports["claude"].LastGood, good)
	}
	failed := cloneProfileQuota(good)
	failed.Windows = []wiretypes.QuotaWindow{}
	failed.Error = policyTestPtr("connection reset by peer")
	failed.RefreshedAtEpochSeconds = 20
	failure := accounts.QuotaRefreshOutcome{
		CacheIdentity:      "claude-account",
		Report:             failed,
		CredentialsChanged: false,
	}
	if !publishQuotaOutcome(&reports, &failure) {
		t.Fatal("the failure was not published")
	}
	published := reports["claude"].Report
	if published == nil || published.Error == nil || *published.Error != "connection reset by peer" {
		t.Fatalf("report = %+v", published)
	}
	if !reflect.DeepEqual(reports["claude"].LastGood, &good) {
		t.Fatalf("last good = %+v, want %+v", reports["claude"].LastGood, good)
	}
	publication := reports["claude"]
	effective := publication.EffectiveReport("claude")
	if effective == nil || effective.Error == nil || *effective.Error != "connection reset by peer" {
		t.Fatalf("effective report = %+v", effective)
	}
}

func TestPublishedQuotaSnapshotKeepsClaudeFableAndHidesOtherScopes(t *testing.T) {
	report := wiretypes.ProfileQuota{
		AccountIdentityHash: nil,
		ProfileID:           "claude",
		Harness:             core.HarnessKindClaude,
		Windows: []wiretypes.QuotaWindow{
			{
				Label:                "Week",
				RemainingPercent:     policyTestPtr(uint8(70)),
				DurationSeconds:      policyTestPtr(int64(604_800)),
				ResetsAtEpochSeconds: policyTestPtr(int64(2_000)),
			},
			{
				Label:                "Week (Fable)",
				RemainingPercent:     policyTestPtr(uint8(17)),
				DurationSeconds:      policyTestPtr(int64(604_800)),
				ModelScope:           policyTestPtr("fable"),
				ResetsAtEpochSeconds: policyTestPtr(int64(1_500)),
			},
			{
				Label:            "Week (Other)",
				RemainingPercent: policyTestPtr(uint8(8)),
				DurationSeconds:  policyTestPtr(int64(604_800)),
				ModelScope:       policyTestPtr("other-model"),
			},
		},
		RefreshedAtEpochSeconds: 1_000,
	}
	codex := report
	codex.ProfileID = "codex"
	codex.Harness = core.HarnessKindCodex
	codex.Windows = []wiretypes.QuotaWindow{{
		Label:            "Week (Scoped)",
		RemainingPercent: policyTestPtr(uint8(9)),
		DurationSeconds:  policyTestPtr(int64(604_800)),
		ModelScope:       policyTestPtr("fable"),
	}}
	// An Antigravity profile with its third-party pool turned off: the
	// stored report keeps every pool, people see only Gemini and Argon.
	poolWindow := func(pool core.AntigravityQuotaPool) wiretypes.QuotaWindow {
		return wiretypes.QuotaWindow{
			Label:            "Week",
			RemainingPercent: policyTestPtr(uint8(50)),
			DurationSeconds:  policyTestPtr(int64(604_800)),
			ModelScope:       policyTestPtr(pool.ModelScope()),
		}
	}
	gemini := report
	gemini.ProfileID = "gemini"
	gemini.Harness = core.HarnessKindAntigravity
	gemini.Windows = nil
	for _, pool := range core.AntigravityQuotaPoolAll {
		gemini.Windows = append(gemini.Windows, poolWindow(pool))
	}
	reports := map[string]wiretypes.ProfileQuota{
		"claude": report,
		"codex":  codex,
		"gemini": gemini,
	}
	config := core.DefaultConfig()
	config.Profiles = maps.Clone(config.Profiles)
	geminiProfile := core.NewHarnessProfile(core.HarnessKindAntigravity, "/profiles/gemini")
	geminiProfile.ThirdPartyModels = false
	config.Profiles["gemini"] = geminiProfile
	publications := accounts.QuotaReportMap{}
	for id, held := range reports {
		held := held
		publications[id] = accounts.QuotaReportPublication{
			LoginError:    nil,
			CacheIdentity: "test-identity",
			LastGood:      nil,
			Report:        &held,
		}
	}
	snapshot := wiretypes.QuotaSnapshot{Reports: surfaceQuotaReports(publications, &config)}
	serialized, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatalf("serialize published snapshot: %v", err)
	}
	snapshot = wiretypes.QuotaSnapshot{}
	if err := json.Unmarshal(serialized, &snapshot); err != nil {
		t.Fatalf("read published snapshot: %v", err)
	}

	if got := len(reports["claude"].Windows); got != 3 {
		t.Fatalf("claude windows = %d, want 3", got)
	}
	if got := len(reports["codex"].Windows); got != 1 {
		t.Fatalf("codex windows = %d, want 1", got)
	}
	claude := snapshot.Reports["claude"]
	if len(claude.Windows) != 2 {
		t.Fatalf("published claude windows = %d, want 2", len(claude.Windows))
	}
	if claude.Windows[0].Label != "Week" {
		t.Fatalf("first window = %q", claude.Windows[0].Label)
	}
	if claude.Windows[1].Label != "Week (Fable)" {
		t.Fatalf("second window = %q", claude.Windows[1].Label)
	}
	if got := claude.Windows[1].RemainingPercent; got == nil || *got != 17 {
		t.Fatalf("fable remaining = %v, want 17", got)
	}
	if got := len(snapshot.Reports["codex"].Windows); got != 0 {
		t.Fatalf("published codex windows = %d, want 0", got)
	}
	if got := len(publications["gemini"].Report.Windows); got != 3 {
		t.Fatalf("stored gemini windows = %d, want 3", got)
	}
	want := []wiretypes.QuotaWindow{
		poolWindow(core.AntigravityQuotaPoolGemini),
		poolWindow(core.AntigravityQuotaPoolArgon),
	}
	if got := snapshot.Reports["gemini"].Windows; !reflect.DeepEqual(got, want) {
		t.Fatalf("published gemini windows = %+v, want %+v", got, want)
	}
}

// quotaExtraTestPolicy is a policy whose poller is stopped, so the test
// plays the poller's part, with profile "x" configured by setProfile.
func quotaExtraTestPolicy(t *testing.T) (*policy, func(home string, enabled bool, deleted bool) accounts.QuotaRefreshRequest) {
	t.Helper()
	state := testRuntimeState(t)
	stop, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	built := newPolicy(state, &state.sessionManager, stop, func(controller.Controller) []accounts.QuotaRefreshRequest {
		return nil
	})
	p := &built
	p.profilesTx.Close()
	<-p.Services.quotaRefresherStopped
	p.profilesTx, _ = async.NewWatch(QuotaRefreshBatch{})
	setProfile := func(home string, enabled bool, deleted bool) accounts.QuotaRefreshRequest {
		profile := core.NewHarnessProfile(core.HarnessKindClaude, home)
		profile.Enabled = enabled
		withOwner(state, func(owner *runtimeStateOwner) struct{} {
			config := owner.controller().Config
			config.Profiles = maps.Clone(config.Profiles)
			if deleted {
				delete(config.Profiles, "x")
			} else {
				config.Profiles["x"] = profile
			}
			owner.installConfig(config)
			return struct{}{}
		})
		p.Sync(false)
		return accounts.QuotaRefreshRequestForProfile("x", &profile, ".")
	}
	return p, setProfile
}

// quotaExtraScan runs the source scan the policy owes, as the delegation
// loop's job does.
func quotaExtraScan(t *testing.T, p *policy) {
	t.Helper()
	quotaExtraStartScan(t, p)()
}

// quotaExtraStartScan starts the source scan the policy owes and returns
// what finishes it.
func quotaExtraStartScan(t *testing.T, p *policy) func() {
	t.Helper()
	config, probed, started := p.StartQuotaSourceScan()
	if !started {
		t.Fatal("no source scan is owed")
	}
	held := controller.Controller{Config: config, State: core.NewStateState()}
	task := p.nextForcedProbe + 1000
	p.QuotaSourceTaskStarted(task)
	sources := scanQuotaSources(held, func(held controller.Controller) []accounts.QuotaRefreshRequest {
		return QuotaRefreshProfiles(&held)
	}, probed)
	return func() {
		p.QuotaSourcesFinished(task, async.Result[quotaSources]{Value: sources})
	}
}

// quotaExtraAnswer delivers the poller's report for x's request.
func quotaExtraAnswer(p *policy, request accounts.QuotaRefreshRequest) {
	p.Quota(QuotaUpdateReport{Value: accounts.QuotaRefreshOutcome{
		CacheIdentity: request.CacheIdentity(),
		Report:        wiretypes.ProfileQuota{ProfileID: "x", Harness: request.Harness, Windows: []wiretypes.QuotaWindow{}, RefreshedAtEpochSeconds: core.EpochSeconds()},
	}})
}

func quotaExtraPublished(p *policy) (string, bool) {
	publication, found := p.quotasTx.Borrow()["x"]
	return publication.CacheIdentity, found
}

func quotaExtraHeld(p *policy) (accounts.QuotaRefreshRequest, bool) {
	index := slices.IndexFunc(p.batch.Extra, func(request accounts.QuotaRefreshRequest) bool {
		return request.ProfileID == "x"
	})
	if index < 0 {
		return accounts.QuotaRefreshRequest{}, false
	}
	return p.batch.Extra[index], true
}

// A profile probed once while disabled and then enabled with another home is
// published, checked and read with its current identity, and a later disable
// does not bring the probe's old request back.
func TestAOneOffProbeNeverOverridesTheScannedRequest(t *testing.T) {
	if isolateRuntimeFeedTest(t, policyTestModule) {
		return
	}
	p, setProfile := quotaExtraTestPolicy(t)
	requestA := setProfile(t.TempDir(), false, false)
	quotaExtraScan(t, p)
	p.probeProfiles(map[string]bool{"x": false})
	quotaExtraScan(t, p)
	if identity, _ := quotaExtraPublished(p); identity != requestA.CacheIdentity() {
		t.Fatal("the probed disabled profile is not published")
	}
	requestB := setProfile(t.TempDir(), true, false)
	identityB := requestB.CacheIdentity()
	if requestA.CacheIdentity() == identityB {
		t.Fatal("a changed home did not change the identity")
	}
	quotaExtraScan(t, p)
	if identity, _ := quotaExtraPublished(p); identity != identityB {
		t.Fatalf("published identity is the probe's (%v), not the scan's", identity == requestA.CacheIdentity())
	}
	if _, held := quotaExtraHeld(p); held {
		t.Fatal("an enabled profile is still a one-off probe")
	}
	p.Quota(QuotaUpdateReport{Value: accounts.QuotaRefreshOutcome{
		CacheIdentity: identityB,
		Report:        wiretypes.ProfileQuota{ProfileID: "x", Harness: core.HarnessKindClaude, Windows: []wiretypes.QuotaWindow{}, RefreshedAtEpochSeconds: core.EpochSeconds()},
	}})
	if publication := p.quotasTx.Borrow()["x"]; publication.Report == nil {
		t.Fatal("the check of the current identity was discarded")
	}
	// Quota recovery reads the current identity and finds it without asking
	// for another scan.
	for {
		if _, ok, _ := p.RefreshRx.TryRecv(); !ok {
			break
		}
	}
	read, err := p.Services.Backend.quotaReport("x", identityB)
	if err != nil {
		t.Fatal(err)
	}
	if _, ready := read.(quotaReadReady); !ready {
		t.Fatalf("quota recovery read = %T, want a ready report", read)
	}
	if intent, asked, _ := p.RefreshRx.TryRecv(); asked {
		t.Fatalf("quota recovery asked for %T", intent)
	}

	setProfile(t.TempDir(), false, false)
	quotaExtraScan(t, p)
	if identity, found := quotaExtraPublished(p); found {
		t.Fatalf("a disabled profile nobody asked about again is published (old probe: %v)", identity == requestA.CacheIdentity())
	}
	if _, held := quotaExtraHeld(p); held {
		t.Fatal("the old probe's request is still in the batch")
	}
}

// A one-off probe follows its profile through edits, answered or not, with
// a new probe for each new identity, including a forced refresh that races
// an edit; it leaves when the profile is enabled or deleted.
func TestAOneOffProbeFollowsItsProfileUntilEnabledOrDeleted(t *testing.T) {
	if isolateRuntimeFeedTest(t, policyTestModule) {
		return
	}
	p, setProfile := quotaExtraTestPolicy(t)
	homeA := t.TempDir()
	requestA := setProfile(homeA, false, false)
	quotaExtraScan(t, p)
	p.probeProfiles(map[string]bool{"x": false})
	quotaExtraScan(t, p)
	quotaExtraAnswer(p, requestA)
	stamp := p.batch.ForcedProbes["x"]
	requireHeld := func(request accounts.QuotaRefreshRequest, probed bool, why string) {
		t.Helper()
		if held, found := quotaExtraHeld(p); !found || held.CacheIdentity() != request.CacheIdentity() {
			t.Fatalf("%s: the probe does not hold the current request", why)
		}
		if identity, _ := quotaExtraPublished(p); identity != request.CacheIdentity() {
			t.Fatalf("%s: the published identity is not the current one", why)
		}
		if got := p.batch.ForcedProbes["x"]; probed != (got > stamp) {
			t.Fatalf("%s: probed again = %v, want %v", why, got > stamp, probed)
		}
		stamp = p.batch.ForcedProbes["x"]
	}

	// Another configuration change keeps the probe it does not touch.
	withOwner(p.state, func(owner *runtimeStateOwner) struct{} {
		config := owner.controller().Config
		config.Profiles = maps.Clone(config.Profiles)
		config.Profiles["other"] = core.NewHarnessProfile(core.HarnessKindClaude, t.TempDir())
		owner.installConfig(config)
		return struct{}{}
	})
	p.Sync(false)
	quotaExtraScan(t, p)
	requireHeld(requestA, false, "an unrelated edit")
	// A plain ask for the held identity does not probe it again; a forced
	// one does.
	p.probeProfiles(map[string]bool{"x": false})
	quotaExtraScan(t, p)
	requireHeld(requestA, false, "a plain ask")
	p.probeProfiles(map[string]bool{"x": true})
	quotaExtraScan(t, p)
	requireHeld(requestA, true, "a forced ask")

	// The profile is edited before the forced probe is answered: the new
	// identity is probed although an older report exists.
	requestB := setProfile(t.TempDir(), false, false)
	quotaExtraScan(t, p)
	requireHeld(requestB, true, "an edit racing a forced probe")

	// An edit back to an identity the poller once answered probes it again.
	setProfile(homeA, false, false)
	quotaExtraScan(t, p)
	requireHeld(requestA, true, "an edit back to the first identity")

	setProfile(homeA, true, false)
	quotaExtraScan(t, p)
	if _, held := quotaExtraHeld(p); held {
		t.Fatal("the enabled profile is still a one-off probe")
	}
	setProfile(homeA, false, false)
	quotaExtraScan(t, p)
	if _, held := quotaExtraHeld(p); held {
		t.Fatal("a profile disabled again is probed without an ask")
	}
	p.probeProfiles(map[string]bool{"x": false})
	quotaExtraScan(t, p)
	requireHeld(requestA, true, "asking again")

	setProfile("", false, true)
	quotaExtraScan(t, p)
	if _, held := quotaExtraHeld(p); held {
		t.Fatal("the deleted profile is still probed")
	}
	if _, found := quotaExtraPublished(p); found {
		t.Fatal("the deleted profile is still published")
	}
}

// A forced refresh of a profile that was disabled before the scan that
// drops it from the schedule reaches the profile as a one-off probe.
func TestAForcedRefreshOfAProfileBeingDisabledProbesItsDisabledRequest(t *testing.T) {
	if isolateRuntimeFeedTest(t, policyTestModule) {
		return
	}
	p, setProfile := quotaExtraTestPolicy(t)
	home := t.TempDir()
	setProfile(home, true, false)
	quotaExtraScan(t, p)
	disabled := setProfile(home, false, false)
	p.probeProfiles(map[string]bool{"x": true})
	before := p.batch.ForcedProbes["x"]
	quotaExtraScan(t, p)
	if held, found := quotaExtraHeld(p); !found || held.CacheIdentity() != disabled.CacheIdentity() {
		t.Fatal("the refreshed profile is not probed once disabled")
	}
	if p.batch.ForcedProbes["x"] <= before {
		t.Fatal("the disabled profile is not probed")
	}
}

// An ask taken before a scan started is answered by it; an ask that arrives
// while it runs does not discard it and gets the next scan, which reads the
// profile after it.
func TestALateProbeAskGetsTheNextScan(t *testing.T) {
	if isolateRuntimeFeedTest(t, policyTestModule) {
		return
	}
	p, setProfile := quotaExtraTestPolicy(t)
	request := setProfile(t.TempDir(), false, false)
	quotaExtraScan(t, p)
	p.probeProfiles(map[string]bool{"x": false})
	finish := quotaExtraStartScan(t, p)
	p.probeProfiles(map[string]bool{"x": false})
	p.probeProfiles(map[string]bool{"x": true})
	finish()
	if held, found := quotaExtraHeld(p); !found || held.CacheIdentity() != request.CacheIdentity() {
		t.Fatal("the scan did not answer the ask taken before it started")
	}
	first := p.batch.ForcedProbes["x"]
	if first == 0 {
		t.Fatal("the admitted profile has no probe sequence")
	}
	quotaExtraScan(t, p)
	if p.batch.ForcedProbes["x"] <= first {
		t.Fatal("the late forced ask was not answered")
	}
	if _, _, owed := p.StartQuotaSourceScan(); owed {
		t.Fatal("a scan is owed with no ask left")
	}
}

// A forced refresh that arrives after a running scan read a disabled Codex
// profile's provider file, and after that file changed, is answered by the
// next scan with the new provider, not by the old read.
func TestAForcedProbeAfterANativeProviderEditReadsTheNewProvider(t *testing.T) {
	if isolateRuntimeFeedTest(t, policyTestModule) {
		return
	}
	p, _ := quotaExtraTestPolicy(t)
	home := t.TempDir()
	writeProvider := func(envKey string) {
		text := "model_provider = \"custom\"\n" +
			"[model_providers.custom]\n" +
			"base_url = \"https://api.invalid/v1\"\n" +
			"env_key = \"" + envKey + "\"\n" +
			"wire_api = \"responses\"\n"
		if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeProvider("ZAI_API_KEY")
	codex := core.NewHarnessProfile(core.HarnessKindCodex, home)
	codex.Enabled = false
	codex.Environment = core.EnvironmentFromMap(map[string]string{
		"ZAI_API_KEY":     "first-provider-key",
		"ZAI_API_KEY_TWO": "second-provider-key",
	})
	withOwner(p.state, func(owner *runtimeStateOwner) struct{} {
		config := owner.controller().Config
		config.Profiles = maps.Clone(config.Profiles)
		config.Profiles["x"] = codex
		owner.installConfig(config)
		return struct{}{}
	})
	p.Sync(false)
	quotaExtraScan(t, p)
	p.probeProfiles(map[string]bool{"x": false})
	quotaExtraScan(t, p)
	old, found := quotaExtraHeld(p)
	if !found {
		t.Fatal("the asked profile is not probed")
	}
	first := p.batch.ForcedProbes["x"]

	// A quota read asks for a scan; it reads the first provider.
	quotaSourceScanRequest(&p.quotaSources, quotaRefreshIntentReconcileSources{})
	finish := quotaExtraStartScan(t, p)
	writeProvider("ZAI_API_KEY_TWO")
	p.probeProfiles(map[string]bool{"x": true})
	finish()
	if held, _ := quotaExtraHeld(p); held.CacheIdentity() != old.CacheIdentity() || p.batch.ForcedProbes["x"] != first {
		t.Fatal("a scan that read the provider before the ask answered it")
	}
	quotaExtraScan(t, p)
	held, found := quotaExtraHeld(p)
	if !found || held.CacheIdentity() == old.CacheIdentity() {
		t.Fatal("the forced ask did not read the new provider")
	}
	if p.batch.ForcedProbes["x"] <= first {
		t.Fatal("the new provider is not probed")
	}
	if identity, _ := quotaExtraPublished(p); identity != held.CacheIdentity() {
		t.Fatal("the published identity is not the new provider's")
	}
	if _, _, owed := p.StartQuotaSourceScan(); owed {
		t.Fatal("a scan is owed with no ask left")
	}
}

// A scan that is discarded or fails leaves its asks to the next scan, and
// a forced ask stays forced when a plain ask for the same profile follows.
func TestAnUnappliedScanKeepsItsProbeAsks(t *testing.T) {
	if isolateRuntimeFeedTest(t, policyTestModule) {
		return
	}
	p, setProfile := quotaExtraTestPolicy(t)
	p.sourceRetryBase = time.Millisecond
	setProfile(t.TempDir(), false, false)
	quotaExtraScan(t, p)
	p.probeProfiles(map[string]bool{"x": false})
	quotaExtraScan(t, p)
	stamp := p.batch.ForcedProbes["x"]

	// Discarded: the configuration changes while the scan runs.
	p.probeProfiles(map[string]bool{"x": true})
	finish := quotaExtraStartScan(t, p)
	p.probeProfiles(map[string]bool{"x": false})
	withOwner(p.state, func(owner *runtimeStateOwner) struct{} {
		config := owner.controller().Config
		config.Profiles = maps.Clone(config.Profiles)
		config.Profiles["other"] = core.NewHarnessProfile(core.HarnessKindClaude, t.TempDir())
		owner.installConfig(config)
		return struct{}{}
	})
	p.Sync(false)
	finish()
	if p.batch.ForcedProbes["x"] != stamp {
		t.Fatal("a discarded scan answered an ask")
	}
	quotaExtraScan(t, p)
	if p.batch.ForcedProbes["x"] <= stamp {
		t.Fatal("the forced ask did not survive the discarded scan")
	}
	stamp = p.batch.ForcedProbes["x"]

	// Failed: the retry answers the asks of the failed scan and those that
	// arrived while it ran, whichever of them was forced.
	failScan := func(before, during bool) {
		t.Helper()
		p.probeProfiles(map[string]bool{"x": before})
		if _, _, started := p.StartQuotaSourceScan(); !started {
			t.Fatal("no source scan is owed")
		}
		task := p.nextForcedProbe + 2000
		p.QuotaSourceTaskStarted(task)
		p.probeProfiles(map[string]bool{"x": during})
		p.QuotaSourcesFinished(task, async.Result[quotaSources]{Err: errors.New("scan failed")})
		time.Sleep(10 * time.Millisecond)
		quotaExtraScan(t, p)
		if p.batch.ForcedProbes["x"] <= stamp {
			t.Fatalf("the forced ask (before %v, during %v) did not survive the failed scan", before, during)
		}
		stamp = p.batch.ForcedProbes["x"]
	}
	failScan(true, false)
	failScan(false, true)
}

// A probe follows its profile to a new identity whether or not it was
// answered, so the asker gets a report for the current identity.
func TestAnUnansweredProbeFollowsItsProfileToANewIdentity(t *testing.T) {
	if isolateRuntimeFeedTest(t, policyTestModule) {
		return
	}
	p, setProfile := quotaExtraTestPolicy(t)
	setProfile(t.TempDir(), false, false)
	quotaExtraScan(t, p)
	p.probeProfiles(map[string]bool{"x": false})
	quotaExtraScan(t, p)
	stamp := p.batch.ForcedProbes["x"]
	follows := func(why string) accounts.QuotaRefreshRequest {
		t.Helper()
		request := setProfile(t.TempDir(), false, false)
		quotaExtraScan(t, p)
		if held, found := quotaExtraHeld(p); !found || held.CacheIdentity() != request.CacheIdentity() {
			t.Fatalf("%s: the probe did not follow the new identity", why)
		}
		if p.batch.ForcedProbes["x"] <= stamp {
			t.Fatalf("%s: the new identity is not probed", why)
		}
		stamp = p.batch.ForcedProbes["x"]
		if identity, _ := quotaExtraPublished(p); identity != request.CacheIdentity() {
			t.Fatalf("%s: the published identity is not the new one", why)
		}
		return request
	}
	requestB := follows("unanswered")
	quotaExtraAnswer(p, requestB)
	follows("answered")
}

// A probe asked about with a configuration that changes before the scan
// carries the configuration the scan read, not the one the ask saw.
func TestAOneOffProbeTakesTheRequestOfTheScan(t *testing.T) {
	if isolateRuntimeFeedTest(t, policyTestModule) {
		return
	}
	p, setProfile := quotaExtraTestPolicy(t)
	setProfile(t.TempDir(), false, false)
	quotaExtraScan(t, p)
	p.probeProfiles(map[string]bool{"x": true})
	requestB := setProfile(t.TempDir(), false, false)
	quotaExtraScan(t, p)
	if held, found := quotaExtraHeld(p); !found || held.CacheIdentity() != requestB.CacheIdentity() {
		t.Fatal("the probe does not carry the scanned configuration")
	}
	if identity, _ := quotaExtraPublished(p); identity != requestB.CacheIdentity() {
		t.Fatal("the published identity is not the scanned one")
	}
}

// A disabled Claude profile with live session copies held as a one-off probe
// has one request, the scanned one, for its grant renewal and its
// publication. An edit reaches both only when a scan applies, so a renewal
// result for the edited request cannot write into the old identity's slot.
func TestAOneOffProbeAndItsGrantShareTheScannedIdentity(t *testing.T) {
	if isolateRuntimeFeedTest(t, policyTestModule) {
		return
	}
	p, setProfile := quotaExtraTestPolicy(t)
	p.state.credentialTargets.SendReplace([]core.CredentialSyncTarget{{ProfileID: "x", Harness: core.HarnessKindClaude}})
	requestA := setProfile(t.TempDir(), false, false)
	p.syncGrantOnlyProfiles()
	quotaExtraScan(t, p)
	p.probeProfiles(map[string]bool{"x": false})
	quotaExtraScan(t, p)
	quotaExtraAnswer(p, requestA)
	requestB := setProfile(t.TempDir(), false, false)
	requestB.Cwd = currentDirectory()
	p.syncGrantOnlyProfiles()
	refusedGrant := func(request accounts.QuotaRefreshRequest) *string {
		p.batch.RejectedLogins = map[string]map[string]struct{}{"x": {"refused": {}}}
		p.Quota(QuotaUpdateGrant{
			Request:        request,
			Check:          accounts.GrantCheckFailed{Cause: "refused"},
			RejectedLogins: map[string]struct{}{"refused": {}},
		})
		return p.quotasTx.Borrow()["x"].LoginError
	}
	if refusedGrant(requestB) != nil {
		t.Fatal("a renewal of the edited request wrote into the old identity's publication")
	}
	if len(p.batch.Grants) != 1 || p.batch.Grants[0].CacheIdentity() != requestA.CacheIdentity() {
		t.Fatal("the grant request changed before a scan built it")
	}
	stamp := p.batch.ForcedProbes["x"]
	quotaExtraScan(t, p)
	if held, found := quotaExtraHeld(p); !found || held.CacheIdentity() != requestB.CacheIdentity() {
		t.Fatal("the probe does not follow the edit")
	}
	if p.batch.ForcedProbes["x"] <= stamp {
		t.Fatal("the edited profile is not probed")
	}
	if identity, _ := quotaExtraPublished(p); identity != requestB.CacheIdentity() {
		t.Fatal("published identity is not the scanned one")
	}
	if len(p.batch.Grants) != 1 || !sameQuotaRequest(p.batch.Grants[0], requestB) {
		t.Fatal("the grant request does not follow the scan")
	}
	if refusedGrant(requestB) == nil {
		t.Fatal("a renewal of the scanned request is not published")
	}
}

// A Claude profile edited to a new home keeps renewing the old home until a
// scan applies the edit, while delivery already hands out the new home's
// login. A refusal of that login wakes the old renewal, which finds its own
// login valid: the result says nothing about the refused login, so it must not
// end the refusal. The renewal of the scanned request does (#2933).
func TestAStaleGrantRenewalKeepsTheRefusalOfTheDeliveredLogin(t *testing.T) {
	if isolateRuntimeFeedTest(t, policyTestModule) {
		return
	}
	p, setProfile := quotaExtraTestPolicy(t)
	p.state.credentialTargets.SendReplace([]core.CredentialSyncTarget{{ProfileID: "x", Harness: core.HarnessKindClaude}})
	setProfile(t.TempDir(), false, false)
	p.syncGrantOnlyProfiles()
	quotaExtraScan(t, p)
	if len(p.batch.Grants) != 1 {
		t.Fatal("the live profile has no grant request")
	}
	requestA := p.batch.Grants[0]
	setProfile(t.TempDir(), false, false)
	refused := map[string]struct{}{"delivered-access-token": {}}
	p.batch.RejectedLogins = map[string]map[string]struct{}{"x": maps.Clone(refused)}
	due := core.EpochMillis() + 3_600_000
	p.Quota(QuotaUpdateGrant{
		Request:        requestA,
		Check:          accounts.GrantCheckWaiting{DueAtMs: &due},
		RejectedLogins: maps.Clone(refused),
	})
	if _, held := p.batch.RejectedLogins["x"]; !held {
		t.Fatal("a renewal of the old home ended the refusal of the delivered login")
	}
	quotaExtraScan(t, p)
	if len(p.batch.Grants) != 1 || sameQuotaRequest(p.batch.Grants[0], requestA) {
		t.Fatal("the scan does not list the edited request")
	}
	p.Quota(QuotaUpdateGrant{
		Request:        p.batch.Grants[0],
		Check:          accounts.GrantCheckRenewed{DueAtMs: &due},
		RejectedLogins: maps.Clone(refused),
	})
	if _, held := p.batch.RejectedLogins["x"]; held {
		t.Fatal("a renewal of the delivered login kept its refusal")
	}
}

// A live Claude profile disabled and edited in one configuration write keeps
// one request in the batch until a scan applies. The grant refresher starts a
// task per distinct request, and each task follows the first request listed
// with its profile id, so a second request for the id restarts in a loop.
// Enabling a disabled live profile keeps its renewal until the scan lists it.
func TestALiveClaudeProfileHasOneRequestUntilTheScan(t *testing.T) {
	if isolateRuntimeFeedTest(t, policyTestModule) {
		return
	}
	p, setProfile := quotaExtraTestPolicy(t)
	p.state.credentialTargets.SendReplace([]core.CredentialSyncTarget{{ProfileID: "x", Harness: core.HarnessKindClaude}})
	renewed := func(why string, want accounts.QuotaRefreshRequest) {
		t.Helper()
		batch := p.profilesTx.Borrow()
		var listed []accounts.QuotaRefreshRequest
		for _, request := range slices.Concat(batch.Profiles, batch.Grants) {
			if request.ProfileID == "x" {
				listed = append(listed, request)
			}
		}
		if len(listed) == 0 {
			t.Fatalf("%s: the profile's grant is not renewed", why)
		}
		for _, request := range listed {
			if !sameQuotaRequest(request, listed[0]) || request.CacheIdentity() != want.CacheIdentity() {
				t.Fatalf("%s: the batch lists another request for the profile", why)
			}
		}
	}
	requestA := setProfile(t.TempDir(), true, false)
	quotaExtraScan(t, p)
	p.syncGrantOnlyProfiles()
	renewed("enabled", requestA)
	requestB := setProfile(t.TempDir(), false, false)
	p.syncGrantOnlyProfiles()
	renewed("disabled and edited before the scan", requestA)
	quotaExtraScan(t, p)
	renewed("disabled after the scan", requestB)
	requestC := setProfile(t.TempDir(), true, false)
	p.syncGrantOnlyProfiles()
	renewed("enabled and edited before the scan", requestB)
	quotaExtraScan(t, p)
	renewed("enabled after the scan", requestC)
}

func TestVerificationTransitionsInvalidateUncheckedParentReports(t *testing.T) {
	tx, rx := async.NewWatch(accounts.QuotaReportMap{})
	defer rx.Close()
	p := policy{state: &RuntimeState{}, quotasTx: tx, catalogReports: new(profilecatalog.QuotaReports)}
	reports := accounts.QuotaReportMap{"p": {}}
	check := func(want bool, changed ...string) {
		t.Helper()
		p.publishReports(reports, changed...)
		if _, got, _, _ := p.state.mailboxWake.drainScopes(time.Now()); got != want {
			t.Fatalf("unchecked wake = %v, want %v", got, want)
		}
	}
	probe := func(err, url *string) string {
		t.Helper()
		if !publishQuotaOutcome(&reports, &accounts.QuotaRefreshOutcome{Report: wiretypes.ProfileQuota{
			ProfileID: "p", Error: err, AccountVerificationURL: url,
		}}) {
			t.Fatal("probe result discarded")
		}
		return "p"
	}
	check(false, probe(nil, nil))
	check(true, probe(policyTestPtr("verify"), policyTestPtr("https://example.org")))
	check(false, probe(policyTestPtr("timeout"), nil))
	check(true, probe(nil, nil))
	check(true, probe(policyTestPtr("verify"), policyTestPtr("https://example.org")))
	check(true, reconcileQuotaPublications(&reports, nil)...)
}

func TestCodexRejectedLoginSchedulesGrantAndSync(t *testing.T) {
	state := testRuntimeState(t)
	profile := core.NewHarnessProfile(core.HarnessKindCodex, t.TempDir())
	withOwner(state, func(owner *runtimeStateOwner) struct{} {
		config := owner.controller().Config
		config.Profiles = map[string]core.HarnessProfile{"x": profile}
		owner.installConfig(config)
		session := runtimeTestSession("s", "workspace", core.SessionStateRunning)
		session.HarnessKind = profile.Kind
		session.LastProfile = "x"
		owner.controller().State.Sessions.Insert("s", session)
		return struct{}{}
	})
	request := accounts.QuotaRefreshRequestForProfile("x", &profile, ".")
	p := policy{state: state, rejected: &sessionruntime.DeliveryRegistry{}, reports: async.NewMutex(accounts.QuotaReportMap{})}
	p.batch.Grants = []accounts.QuotaRefreshRequest{request}
	p.profilesTx, _ = async.NewWatch(p.batch)
	triggers := async.NewUnbounded[core.SyncTrigger]()
	p.credentials.Handle.Triggers = triggers
	token := core.CredentialFingerprint([]byte("old"))
	code := "unauthorized"
	p.Observe("s", &sessionruntime.DelegationObservation{Outcome: &core.MaterializedTurnOutcome{CompletedOrdinal: 1, Diagnostic: &core.TurnDiagnostic{Code: &code, LoginFingerprint: &token}}})
	rejected := p.batch.RejectedLogins["x"]
	if _, ok := rejected[token]; !ok {
		t.Fatal("missing rejected login")
	}
	if trigger, ok, _ := triggers.TryRecv(); !ok || trigger.Cause == nil {
		t.Fatal("missing sync for the original failure")
	}
	due := int64(100)
	p.Quota(QuotaUpdateGrant{Request: request, RejectedLogins: rejected, Check: accounts.GrantCheckWaiting{DueAtMs: &due}})
	if trigger, ok, _ := triggers.TryRecv(); !ok || trigger.ProfileID != "x" || trigger.Cause != nil || len(p.batch.RejectedLogins) != 0 {
		t.Fatalf("expected sync and cleared rejection: %#v", trigger)
	}
}

func TestAccountSwitchAfterAnonymousFailureDropsVerificationAndLastGood(t *testing.T) {
	old := &wiretypes.ProfileQuota{AccountIdentityHash: new("old")}
	for _, test := range []struct {
		good  *wiretypes.ProfileQuota
		owner *string
	}{
		{nil, old.AccountIdentityHash},
		{old, nil},
	} {
		good := test.good
		reports := accounts.QuotaReportMap{"test": {LastGood: good, Report: &wiretypes.ProfileQuota{
			AccountIdentityHash: test.owner, Error: new("verify"), AccountVerificationURL: new("https://example.com/verify"),
		}}}
		failure := accounts.QuotaRefreshOutcome{Report: wiretypes.ProfileQuota{ProfileID: "test", Error: new("offline")}}
		if !publishQuotaOutcome(&reports, &failure) || reports["test"].Report.AccountVerificationURL == nil || reports["test"].LastGood != good {
			t.Fatal("anonymous failure lost the prior account's state")
		}
		failure.Report.AccountIdentityHash = new("new")
		if !publishQuotaOutcome(&reports, &failure) || reports["test"].Report.AccountVerificationURL != nil || reports["test"].LastGood != nil {
			t.Fatal("account switch kept the prior account's state")
		}
	}
}
