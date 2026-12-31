// Port of the tests in mj-profile-catalog/src/profile_catalog.rs: the
// readers, refresh, shutdown and disabled-profile tests. The home watch
// tests are in profile_catalog_home_watch_test.go, the legacy review upgrade
// tests in profile_catalog_legacy_test.go; the fixtures are in
// profile_catalog_fixtures_test.go.

package profilecatalog

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"runtime/pprof"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/accounts"
	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// sameChoiceList is Vec<SessionConfigChoice>'s derived PartialEq, written out
// so the tests do not use the catalog's own comparison.
func sameChoiceList(a, b []core.SessionConfigChoice) bool {
	return slices.EqualFunc(a, b, func(a, b core.SessionConfigChoice) bool {
		return a.Value == b.Value && a.Name == b.Name &&
			(a.Description == nil) == (b.Description == nil) &&
			(a.Description == nil || *a.Description == *b.Description)
	})
}

// sameChoices is ProfileConfig's derived PartialEq.
func sameChoices(a, b core.ProfileConfig) bool {
	sameModel := (a.Model == nil) == (b.Model == nil) && (a.Model == nil || *a.Model == *b.Model)
	return sameModel && sameChoiceList(a.Models, b.Models) && sameChoiceList(a.Efforts, b.Efforts) && a.ObservedAt == b.ObservedAt
}

// Hard-won: 8c88175f7: reads rebuilt the entire unchanged model catalog.
func TestPendingModelEffortsShareOneAttemptAndUnchangedProfilesStayWarm(t *testing.T) {
	catalogTest(t, func(t *testing.T, shutdown context.Context) {
		ctx := context.Background()
		calls := newCalls()
		started := async.NewUnbounded[string]()
		release := newGate(false)
		catalog := build(shutdown,
			func(id string) ProbeRun {
				return func(context.Context) (core.ProfileConfig, error) {
					choices := TestChoices(id)
					choices.Models = append(choices.Models, core.SessionConfigChoice{Value: "other", Name: "Other"})
					return choices, nil
				}
			},
			func(id string, model string) ProbeRun {
				calls.Add(1)
				return func(ctx context.Context) (core.ProfileConfig, error) {
					if err := started.Send(id); err != nil {
						return core.ProfileConfig{}, err
					}
					if err := release.waitOpen(ctx); err != nil {
						return core.ProfileConfig{}, err
					}
					choices := TestChoices(id)
					choices.Models = append(choices.Models, core.SessionConfigChoice{Value: model, Name: model})
					choices.Model = &model
					return choices, nil
				}
			})
		config := TestConfig([]ProfileCandidate{{ID: "parent", Kind: core.HarnessKindCodex}})
		catalog.Sync(&config)
		readerConfig := cloneConfig(&config)
		reader := make(chan error, 1)
		go func() {
			_, err := catalog.OptionsFor(ctx, &readerConfig, "parent", ModelSelectionKey{Model: "other"})
			reader <- err
		}()
		if got := receive(t, started); got != "parent" {
			t.Fatalf("started %q", got)
		}
		synctest.Wait()
		if core.DaemonCapabilitiesView(catalog.Snapshot().Get(), &config).Options(nil, nil) == nil {
			t.Fatal("the default catalogue is not published")
		}
		partial := core.DaemonCapabilitiesView(catalog.Snapshot().Get(), &config).Options(nil, stringPointer("other"))
		if partial == nil {
			t.Fatal("no partial options")
		}
		if len(partial.Efforts) != 0 {
			t.Fatalf("efforts %v", partial.Efforts)
		}
		if len(partial.Pending) == 0 {
			t.Fatalf("pending %v (unavailable %v)", partial.Pending, partial.Unavailable)
		}
		// Adding a different profile must leave this model's pending owner
		// intact.
		config.Profiles["sibling"] = TestConfig([]ProfileCandidate{{ID: "sibling", Kind: core.HarnessKindClaude}}).Profiles["sibling"]
		catalog.Sync(&config)
		synctest.Wait()
		select {
		case err := <-reader:
			t.Fatalf("the reader finished before its probe was released: %v", err)
		default:
		}
		expectCalls(t, calls, 1, "one pending model probe")
		release.send(true)
		if err := <-reader; err != nil {
			t.Fatal(err)
		}
		catalog.SyncNow(ctx, &config)
		if _, err := catalog.OptionsFor(ctx, &config, "parent", ModelSelectionKey{Model: "other"}); err != nil {
			t.Fatal(err)
		}
		delete(config.Profiles, "sibling")
		catalog.SyncNow(ctx, &config)
		if _, err := catalog.OptionsFor(ctx, &config, "parent", ModelSelectionKey{Model: "other"}); err != nil {
			t.Fatal(err)
		}
		expectCalls(t, calls, 2, "membership changes retain unchanged efforts")
		// The spawned supervisors have published everything a read waited
		// for; the snapshot is taken once they are idle, as the Rust test's
		// single thread is between its awaits.
		synctest.Wait()
		held := catalog.Snapshot()
		if _, err := catalog.OptionsFor(ctx, &config, "parent", ModelSelectionKey{Model: "other"}); err != nil {
			t.Fatal(err)
		}
		if !held.PtrEq(catalog.Snapshot()) {
			t.Fatal("a warm read rebuilt the snapshot")
		}
	})
}

// Hard-won: #1380: warming launched one harness per advertised model.
func TestOnlySelectedModelsLaunchEffortProbes(t *testing.T) {
	catalogTest(t, func(t *testing.T, shutdown context.Context) {
		var mu sync.Mutex
		probed := []string{}
		probedModels := func() []string {
			mu.Lock()
			defer mu.Unlock()
			return slices.Clone(probed)
		}
		modelProbe := func(id string, model string) ProbeRun {
			mu.Lock()
			probed = append(probed, model)
			mu.Unlock()
			return func(context.Context) (core.ProfileConfig, error) {
				choices := TestChoices(id)
				choices.Model = &model
				return choices, nil
			}
		}
		// An aggregating harness advertises hundreds of provider models.
		catalog := build(shutdown, func(id string) ProbeRun {
			return func(context.Context) (core.ProfileConfig, error) {
				choices := TestChoices(id)
				for n := range 300 {
					choices.Models = append(choices.Models, core.SessionConfigChoice{
						Value: "provider/model-" + strconv.Itoa(n),
						Name:  "Model " + strconv.Itoa(n),
					})
				}
				return choices, nil
			}
		}, modelProbe)
		config := TestConfig([]ProfileCandidate{{ID: "opencode", Kind: core.HarnessKindOpenCode}})
		config.Subagents.Straightforward = []core.SubagentChoice{{Model: "provider/model-7"}}
		catalog.Sync(&config)
		settled := func(model string) {
			t.Helper()
			waitUntil(t, "selected efforts are discovered", func() bool {
				return core.DaemonCapabilitiesView(catalog.Snapshot().Get(), &config).Options(nil, &model) != nil
			})
		}
		settled("provider/model-7")
		if got := probedModels(); !slices.Equal(got, []string{"provider/model-7"}) {
			t.Fatalf("probed %v", got)
		}

		// A Settings draft selecting another model probes just that one, and
		// only the models probed are published.
		draft := cloneConfig(&config)
		draft.Subagents.Subtle = []core.SubagentChoice{{Model: "provider/model-42"}}
		catalog.Ensure(&draft)
		settled("provider/model-42")
		if got := probedModels(); !slices.Equal(got, []string{"provider/model-7", "provider/model-42"}) {
			t.Fatalf("probed %v", got)
		}
		key := config.Profiles["opencode"].CapabilitiesKey("opencode")
		efforts := slices.Sorted(maps.Keys(catalog.Snapshot().Get().Profiles[key].Efforts))
		if !slices.Equal(efforts, []string{"opencode-model", "provider/model-42", "provider/model-7"}) {
			t.Fatalf("published efforts for %v", efforts)
		}
	})
}

// Muse used to be read live on every request, which made each session
// create wait for a fresh Muse probe even when it chose another profile.
// Muse now keeps a warm entry like every other harness; the hourly refresh
// picks up server-side catalogue changes.
func TestMuseReadsServeTheWarmEntryLikeOtherHarnesses(t *testing.T) {
	catalogTest(t, func(t *testing.T, shutdown context.Context) {
		ctx := context.Background()
		calls := newCalls()
		catalog := withProbe(shutdown, func(profile string) ProbeRun {
			return func(context.Context) (core.ProfileConfig, error) {
				revision := calls.Add(1) - 1
				model := profile + "-model-" + strconv.FormatInt(revision, 10)
				choices := TestChoices(profile)
				choices.Model = &model
				choices.Models = []core.SessionConfigChoice{{Value: model, Name: model}}
				return choices, nil
			}
		})
		config := TestConfig([]ProfileCandidate{{ID: "muse", Kind: core.HarnessKindMuse}, {ID: "codex", Kind: core.HarnessKindCodex}})
		catalog.SyncNow(ctx, &config)
		expectCalls(t, calls, 2, "one startup probe per profile")

		for _, id := range []string{"muse", "codex"} {
			first, err := catalog.Capabilities(ctx, []string{id})
			if err != nil {
				t.Fatal(err)
			}
			second, err := catalog.Capabilities(ctx, []string{id})
			if err != nil {
				t.Fatal(err)
			}
			if first[0].Models[0].Value != second[0].Models[0].Value {
				t.Fatalf("%s: a second read probed again instead of serving the warm entry", id)
			}
		}
		expectCalls(t, calls, 2, "reads after warm-up start no probe")
	})
}

func TestConcurrentReadersJoinStartupHydration(t *testing.T) {
	catalogTest(t, func(t *testing.T, shutdown context.Context) {
		calls := newCalls()
		started := async.NewUnbounded[string]()
		release := newGate(false)
		catalog := withProbe(shutdown, gatedProbe(calls, started, release))
		config := TestConfig([]ProfileCandidate{
			{ID: "parent", Kind: core.HarnessKindCodex},
			{ID: "helper", Kind: core.HarnessKindClaude},
		})
		catalog.Sync(&config)
		receive(t, started)
		receive(t, started)
		type read struct {
			choices []core.ProfileConfig
			err     error
		}
		reader := make(chan read, 1)
		go func() {
			choices, err := catalog.Capabilities(context.Background(), []string{"parent", "helper"})
			reader <- read{choices: choices, err: err}
		}()
		catalog.Sync(&config)
		synctest.Wait()
		expectCalls(t, calls, 2, "readers join the startup probes")
		if candidates, err := catalog.Candidates(); err != nil || len(candidates) != 2 {
			t.Fatalf("candidates %v, %v", candidates, err)
		}
		if core.DaemonCapabilitiesView(catalog.Snapshot().Get(), &config).Options(nil, nil) != nil {
			t.Fatal("options before any probe completed")
		}
		release.send(true)
		result := <-reader
		if result.err != nil || len(result.choices) != 2 {
			t.Fatalf("read %v, %v", result.choices, result.err)
		}
		expectCalls(t, calls, 2, "readers join the startup probes")
	})
}

func TestProfileDefinitionChangesDoNotRetireUnrelatedReadsOrPublishOldChoices(t *testing.T) {
	catalogTest(t, func(t *testing.T, shutdown context.Context) {
		calls := newCalls()
		started := async.NewUnbounded[string]()
		release := newGate(false)
		catalog := withProbe(shutdown, func(id string) ProbeRun {
			number := calls.Add(1) - 1
			return func(ctx context.Context) (core.ProfileConfig, error) {
				if err := started.Send(id); err != nil {
					return core.ProfileConfig{}, err
				}
				if number == 0 {
					if err := release.waitOpen(ctx); err != nil {
						return core.ProfileConfig{}, err
					}
				}
				choices := TestChoices(id)
				choices.ObservedAt = number
				return choices, nil
			}
		})
		config := TestConfig([]ProfileCandidate{{ID: "parent", Kind: core.HarnessKindCodex}})
		catalog.Sync(&config)
		receive(t, started)
		oldKey := config.Profiles["parent"].CapabilitiesKey("parent")
		type read struct {
			choices []core.ProfileConfig
			err     error
		}
		pending := make(chan read, 1)
		go func() {
			choices, err := catalog.Capabilities(context.Background(), []string{"parent"})
			pending <- read{choices: choices, err: err}
		}()
		synctest.Wait()
		parent := config.Profiles["parent"]
		parent.Home = "/changed"
		config.Profiles["parent"] = parent
		config.Profiles["sibling"] = TestConfig([]ProfileCandidate{{ID: "sibling", Kind: core.HarnessKindClaude}}).Profiles["sibling"]
		catalog.Sync(&config)
		current := <-pending
		if current.err != nil {
			t.Fatal(current.err)
		}
		if current.choices[0].ObservedAt != 1 {
			t.Fatalf("observed at %d", current.choices[0].ObservedAt)
		}
		choices, err := catalog.Capabilities(context.Background(), []string{"sibling"})
		if err != nil {
			t.Fatal(err)
		}
		if !modelIs(choices[0].Model, "sibling-model") {
			t.Fatalf("sibling model %v", choices[0].Model)
		}
		release.send(true)
		if oldKey == config.Profiles["parent"].CapabilitiesKey("parent") {
			t.Fatal("the home is not part of the capability key")
		}
		choices, err = catalog.Capabilities(context.Background(), []string{"parent"})
		if err != nil {
			t.Fatal(err)
		}
		if choices[0].ObservedAt != 1 {
			t.Fatalf("observed at %d", choices[0].ObservedAt)
		}
		expectCalls(t, calls, 3, "one probe per definition")
	})
}

func TestDraftsShareGlobalEntriesWithoutAdoptingTheirProfileList(t *testing.T) {
	catalogTest(t, func(t *testing.T, shutdown context.Context) {
		ctx := context.Background()
		calls := newCalls()
		catalog := withProbe(shutdown, CountingProbe(calls))
		live := TestConfig([]ProfileCandidate{{ID: "parent", Kind: core.HarnessKindCodex}})
		catalog.SyncNow(ctx, &live)
		draft := cloneConfig(&live)
		parent := draft.Profiles["parent"]
		parent.Home = "/draft"
		draft.Profiles["parent"] = parent
		catalog.Ensure(&draft)
		catalog.Ensure(&draft)
		var reads sync.WaitGroup
		errs := make(chan error, 2)
		for range 2 {
			reads.Go(func() {
				_, err := catalog.DraftOptionsFor(ctx, &draft, "parent", ModelSelectionKey{})
				errs <- err
			})
		}
		reads.Wait()
		close(errs)
		for err := range errs {
			if err != nil {
				t.Fatal(err)
			}
		}
		expectCalls(t, calls, 2, "the draft shares one probe")
		adopted, err := catalog.Live()
		if err != nil {
			t.Fatal(err)
		}
		if adopted.Profiles["parent"].Home != live.Profiles["parent"].Home {
			t.Fatal("a draft became the live configuration")
		}
		if _, err := catalog.OptionsFor(ctx, &live, "parent", ModelSelectionKey{}); err != nil {
			t.Fatal(err)
		}
		expectCalls(t, calls, 2, "the live entry stays warm")
	})
}

func TestExpiredEntriesAreProbedAgainAndKeptUntilAProbeSucceeds(t *testing.T) {
	catalogTest(t, func(t *testing.T, shutdown context.Context) {
		ctx := context.Background()
		calls := newCalls()
		failing := new(atomic.Bool)
		catalog := withProbe(shutdown, flagProbe(failing, calls))
		config := TestConfig([]ProfileCandidate{{ID: "parent", Kind: core.HarnessKindCodex}})
		catalog.SyncNow(ctx, &config)
		expectCalls(t, calls, 1, "startup probe")
		catalog.refresh(noEntry)
		expectCalls(t, calls, 1, "current entries stay")

		failing.Store(true)
		catalog.refresh(everyEntry)
		waitRefreshed(t, catalog)
		// The default entry and the current model's copy are both probed.
		expectCalls(t, calls, 3, "both entries re-probe")
		choices, err := catalog.Capabilities(ctx, []string{"parent"})
		if err != nil {
			t.Fatal(err)
		}
		if !modelIs(choices[0].Model, "parent-model") {
			t.Fatalf("a failed refresh keeps serving the old choices, got %v", choices[0].Model)
		}

		failing.Store(false)
		catalog.refresh(everyEntry)
		waitRefreshed(t, catalog)
		expectCalls(t, calls, 5, "both entries re-probe again")
		if _, err := catalog.Capabilities(ctx, []string{"parent"}); err != nil {
			t.Fatal(err)
		}
	})
}

func TestFailuresAreReportedAndOnlyTheOwnerRetriesAfterBackoff(t *testing.T) {
	catalogTest(t, func(t *testing.T, shutdown context.Context) {
		ctx := context.Background()
		calls := newCalls()
		failing := new(atomic.Bool)
		failing.Store(true)
		catalog := withProbe(shutdown, flagProbe(failing, calls))
		config := TestConfig([]ProfileCandidate{{ID: "parent", Kind: core.HarnessKindCodex}})
		catalog.SyncNow(ctx, &config)
		for range 3 {
			if _, err := catalog.Capabilities(ctx, []string{"parent"}); err == nil {
				t.Fatal("a failed profile answered")
			}
		}
		expectCalls(t, calls, 1, "failed UI queries cannot launch retries")
		options := core.DaemonCapabilitiesView(catalog.Snapshot().Get(), &config).Options(nil, nil)
		if options == nil || len(options.Unavailable) == 0 || !strings.Contains(options.Unavailable[0], "harness is not installed") {
			t.Fatalf("options %+v", options)
		}
		failing.Store(false)
		// tokio::time::advance(1 s), then yield_now until the spawned retry
		// ran.
		time.Sleep(time.Second)
		synctest.Wait()
		if _, err := catalog.Capabilities(ctx, []string{"parent"}); err != nil {
			t.Fatal(err)
		}
		expectCalls(t, calls, 2, "the owner retried once")
	})
}

// expiredLoginProbeError is the discovery failure a Codex probe reports for
// a login the harness refused as expired.
const expiredLoginProbeError = "create ACP session (ACP auth_required): Authentication required: Your session has expired. Sign in again to continue."

// writeCodexAuthJSON writes a Codex home's auth.json carrying token, in the
// shape `codex login` stores.
func writeCodexAuthJSON(t *testing.T, home, token string) {
	t.Helper()
	if err := os.MkdirAll(home, 0o777); err != nil {
		t.Fatal(err)
	}
	login := fmt.Sprintf("{\"auth_mode\":\"chatgpt\",\"OPENAI_API_KEY\":null,\"tokens\":{\"access_token\":%q,\"refresh_token\":%q,\"id_token\":%q}}\n", token, "refresh-"+token, "id-"+token)
	path := filepath.Join(home, "auth.json")
	if err := os.WriteFile(path, []byte(login), 0o600); err != nil {
		t.Fatal(err)
	}
}

// Reusing the expired login cannot recover discovery, even after backoff.
func TestExpiredLoginDoesNotRetryOnATimerWithUnchangedCredentials(t *testing.T) {
	catalogTest(t, func(t *testing.T, shutdown context.Context) {
		ctx := context.Background()
		root := t.TempDir()
		config, homes := homesConfig(root, []ProfileCandidate{{ID: "parent", Kind: core.HarnessKindCodex}})
		writeCodexAuthJSON(t, homes["parent"], "expired-access-token")
		calls := newCalls()
		catalog := withProbe(shutdown, func(profile string) ProbeRun {
			return func(context.Context) (core.ProfileConfig, error) {
				calls.Add(1)
				return core.ProfileConfig{}, errors.New(expiredLoginProbeError)
			}
		})
		catalog.SyncNow(ctx, &config)
		synctest.Wait()
		expectCalls(t, calls, 1, "the startup probe")
		key := newCacheKey(config.Profiles["parent"].CapabilitiesKey("parent"), nil)
		in, unlock := catalog.lock()
		failed := in.entries[key]
		unlock()
		if failed.kind != entryFailed {
			t.Fatalf("entry kind %v, want a failed entry", failed.kind)
		}
		if failed.retryAt != nil {
			t.Errorf("retryAt = %v, want nil: an expired login must wait for changed credentials, not the owner's timer", *failed.retryAt)
		}
		time.Sleep(retryDelays[0] + time.Second)
		synctest.Wait()
		expectCalls(t, calls, 1, "unchanged credentials are not retried on the timer")
	})
}

func TestShellCredentialChangeRecoversRejectedDiscovery(t *testing.T) {
	for _, trigger := range []string{"notification", "tick", "named"} {
		t.Run(trigger, func(t *testing.T) {
			catalogTest(t, func(t *testing.T, ctx context.Context) {
				config, _ := homesConfig(t.TempDir(), []ProfileCandidate{{ID: "p", Kind: core.HarnessKindGrok}})
				var shell loginShell
				first := map[string]string{core.GrokAuthEnv: "first"}
				shell.env.SendReplace(first)
				calls := newCalls()
				catalog := withProbe(ctx, func(id string) ProbeRun {
					return func(context.Context) (core.ProfileConfig, error) {
						if calls.Add(1) == 1 {
							return core.ProfileConfig{}, errors.New(expiredLoginProbeError)
						}
						return TestChoices(id), nil
					}
				})
				catalog.readCredentials = shell.observe
				catalog.Sync(&config)
				synctest.Wait()
				check := func(wantModels int) {
					t.Helper()
					switch trigger {
					case "notification":
						catalog.CredentialsChanged()
					case "tick":
						time.Sleep(core.SyncInterval)
					case "named":
						options, err := catalog.OptionsFor(ctx, &config, "p", ModelSelectionKey{})
						if err != nil || len(options.Models) != wantModels {
							t.Fatalf("unexpected named result: %d models, %v", len(options.Models), err)
						}
					}
					synctest.Wait()
				}
				check(0)
				shell.env.SendReplace(nil)
				check(0)
				shell.env.SendReplace(first)
				check(0)
				expectCalls(t, calls, 1, "unchanged or unreadable login")
				shell.env.SendReplace(map[string]string{core.GrokAuthEnv: "second"})
				check(1)
				expectCalls(t, calls, 2, "rotated shell login")
				if catalog.Snapshot().Get().Profiles[config.Profiles["p"].CapabilitiesKey("p")].Choices.Kind != core.CapabilityStateReady {
					t.Fatal("the recovered profile was not published")
				}
			})
		})
	}
}

func TestCloudAuthFailureRetriesOnBackoff(t *testing.T) {
	catalogTest(t, func(t *testing.T, shutdown context.Context) {
		config, _ := homesConfig(t.TempDir(), []ProfileCandidate{{ID: "cloud", Kind: core.HarnessKindClaude}})
		profile := config.Profiles["cloud"]
		profile.Environment = core.EnvironmentFromMap(map[string]string{"CLAUDE_CODE_USE_BEDROCK": "1"})
		if _, ok := profile.AuthScheme().(core.AuthSchemeAws); !ok {
			t.Fatal("expected Bedrock authentication")
		}
		config.Profiles["cloud"] = profile
		calls := newCalls()
		catalog := withProbe(shutdown, func(id string) ProbeRun {
			return func(context.Context) (core.ProfileConfig, error) {
				if calls.Add(1) == 1 {
					return core.ProfileConfig{}, core.RefusalPrecondition(expiredLoginProbeError + " synthetic-key")
				}
				return TestChoices(id), nil
			}
		})
		catalog.SyncNow(shutdown, &config)
		synctest.Wait()
		key := newCacheKey(profile.CapabilitiesKey("cloud"), nil)
		in, unlock := catalog.lock()
		failed := in.entries[key]
		unlock()
		if refusal, ok := core.RefusalOf(failed.failedEntryError(true)); !ok || strings.Contains(refusal.Error(), "synthetic-key") {
			t.Fatal("expected a sanitized authentication refusal")
		}
		if failed.retryAt == nil {
			t.Error("a cloud login cannot signal its renewal, expected backoff")
		}
		time.Sleep(retryDelays[0])
		synctest.Wait()
		expectCalls(t, calls, 2, "retry after cloud credentials could have renewed")
	})
}

func TestSessionChoicesRecoverRejectedLogin(t *testing.T) {
	catalogTest(t, func(t *testing.T, shutdown context.Context) {
		config, _ := homesConfig(t.TempDir(), []ProfileCandidate{{ID: "session", Kind: core.HarnessKindCodex}})
		profile := config.Profiles["session"]
		source := fingerprint(&profile)
		calls := newCalls()
		catalog := withProbe(shutdown, func(id string) ProbeRun {
			return func(context.Context) (core.ProfileConfig, error) {
				calls.Add(1)
				return core.ProfileConfig{}, errors.New(expiredLoginProbeError)
			}
		})
		catalog.SyncNow(shutdown, &config)
		synctest.Wait()
		key := profile.CapabilitiesKey("session")
		observed := TestChoices("session")
		observed.ObservedAt = time.Now().Unix()
		storeChoices("session", source, observed.Model, &observed)
		catalog.RereadFailed("session")
		synctest.Wait()
		expectCalls(t, calls, 1, "a model-only observation cannot retry the rejected default")
		if catalog.Snapshot().Get().Profiles[key].Choices.Kind != core.CapabilityStateFailed {
			t.Fatal("model-specific choices answered a default request")
		}

		storeChoices("session", source, nil, &observed)
		catalog.RereadFailed("session")
		synctest.Wait()
		got := catalog.Snapshot().Get().Profiles[key].Choices
		if got.Kind != core.CapabilityStateReady || !sameChoices(got.Value, observed) {
			t.Fatal("the session's cached choices did not recover the failed profile")
		}
		time.Sleep(ChoicesLifetime + refreshCheckInterval)
		synctest.Wait()
		expectCalls(t, calls, 1, "a session's choices do not clear the local login rejection")
	})
}

func TestDirectDiscoverySanitizesRejectedCredentials(t *testing.T) {
	log := core.NewCapturedLog()
	if !targets.GlobalLogInIsolatedChild(t, "profile_catalog::tests", t.Name(), t.TempDir(), log) {
		return
	}
	rejected := &probeFailure{message: "worker exited: k-17", diagnostics: "ACP auth_required: k-23"}
	_, err := finishDirectDiscovery("direct", Discovery{}, rejected)
	if err == nil || strings.Contains(err.Error(), "k-17") || strings.Contains(err.Error(), "k-23") {
		t.Error("direct discovery did not sanitize the worker error")
	}
	if _, err := finishDirectDiscovery("direct", Discovery{Choices: TestChoices("direct"), Failure: rejected}, nil); err != nil {
		t.Fatal("expected stale choices")
	}
	events := strings.Join(log.AtOrAbove(slog.LevelDebug), "\n")
	if strings.Contains(events, "k-17") || strings.Contains(events, "k-23") {
		t.Fatal("direct discovery exposed worker output in the log")
	}
}

func TestCloudAuthFailureAfterOutageIsReportedOnce(t *testing.T) {
	log := core.NewCapturedLog()
	if !targets.GlobalLogInIsolatedChild(t, "profile_catalog::tests", t.Name(), t.TempDir(), log) {
		return
	}
	catalogTest(t, func(t *testing.T, shutdown context.Context) {
		config, _ := homesConfig(t.TempDir(), []ProfileCandidate{{ID: "cloud", Kind: core.HarnessKindClaude}})
		profile := config.Profiles["cloud"]
		profile.Environment = core.EnvironmentFromMap(map[string]string{"CLAUDE_CODE_USE_BEDROCK": "1"})
		config.Profiles["cloud"] = profile
		calls := newCalls()
		catalog := withProbe(shutdown, func(id string) ProbeRun {
			return func(context.Context) (core.ProfileConfig, error) {
				if calls.Add(1) == 1 {
					return core.ProfileConfig{}, errors.New("offline")
				}
				return core.ProfileConfig{}, errors.New(expiredLoginProbeError)
			}
		})
		catalog.SyncNow(shutdown, &config)
		time.Sleep(retryDelays[0] + retryDelays[1])
		synctest.Wait()
		expectCalls(t, calls, 3, "the external login retries on backoff")
		if count := strings.Count(strings.Join(log.At(slog.LevelWarn), "\n"), "profile authentication failed"); count != 1 {
			t.Fatalf("got %d authentication warnings after outage, want one", count)
		}
	})
}

// A named read after sign-in must recover before the next background check.
func TestExpiredLoginReprobesOnNamedReadWhenCredentialsChange(t *testing.T) {
	catalogTest(t, func(t *testing.T, shutdown context.Context) {
		ctx := context.Background()
		root := t.TempDir()
		config, homes := homesConfig(root, []ProfileCandidate{{ID: "parent", Kind: core.HarnessKindCodex}})
		writeCodexAuthJSON(t, homes["parent"], "expired-access-token")
		calls := newCalls()
		catalog := withProbe(shutdown, func(profile string) ProbeRun {
			return func(context.Context) (core.ProfileConfig, error) {
				calls.Add(1)
				login, err := os.ReadFile(filepath.Join(homes[profile], "auth.json"))
				if err != nil {
					return core.ProfileConfig{}, err
				}
				if strings.Contains(string(login), "expired-") {
					return core.ProfileConfig{}, core.RefusalPrecondition(expiredLoginProbeError + " expired-access-token")
				}
				return TestChoices(profile), nil
			}
		})
		catalog.SyncNow(ctx, &config)
		synctest.Wait()
		expectCalls(t, calls, 1, "the startup probe")
		_, err := catalog.Capabilities(ctx, []string{"parent"})
		if refusal, ok := core.RefusalOf(err); !ok || refusal.Kind() != core.RefusalKindPrecondition || strings.Contains(err.Error(), "expired-access-token") {
			t.Fatal("expected a precondition refusal without the expired token")
		}
		expectCalls(t, calls, 1, "a read with unchanged credentials serves the cached failure")

		writeCodexAuthJSON(t, homes["parent"], "renewed-access-token")
		cancelled, cancel := context.WithCancel(ctx)
		cancel()
		if _, err := catalog.Capabilities(cancelled, []string{"parent"}); !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled credential check returned %v", err)
		}
		synctest.Wait()
		expectCalls(t, calls, 1, "a cancelled lookup cannot start recovery")

		// No clock advance: signing in again must re-probe on the named
		// read itself, not at the owner's next timer tick.
		choices, err := catalog.Capabilities(ctx, []string{"parent"})
		if err != nil {
			t.Fatalf("named read after signing in again failed instead of re-probing: %v (calls=%d)", err, calls.Load())
		}
		if len(choices) != 1 || !modelIs(choices[0].Model, "parent-model") {
			t.Fatalf("choices %+v", choices)
		}
		expectCalls(t, calls, 2, "changed credentials re-probed once")
	})
}

// requestWhileHeld is `catalog.fetch_settled(&config, "parent", None).await`
// for a request that claims the entry's first probe: the request runs in its
// own goroutine, and the probe is released once the request waits for it (see
// heldProbe).
func requestWhileHeld(ctx context.Context, catalog *ProfileCatalog, config *core.Config, hold *gate) error {
	request := make(chan error, 1)
	go func() {
		_, err := catalog.fetchSettled(ctx, config, "parent", nil)
		request <- err
	}()
	synctest.Wait()
	hold.send(true)
	return <-request
}

const (
	dshBrokenPatch = "- id: llm\n  config:\n    model: @preset/example\n"
	dshFixedPatch  = "- id: llm\n  config:\n    model: \"@preset/example\"\n"
)

func writeDshPatch(t *testing.T, root, text string) {
	t.Helper()
	writeDshPatchIn(t, filepath.Join(root, "dsh"), text)
}

func writeDshPatchIn(t *testing.T, dshHome, text string) {
	t.Helper()
	path := filepath.Join(dshHome, core.DshSdkPatchFile)
	if err := os.MkdirAll(filepath.Dir(path), 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o666); err != nil {
		t.Fatal(err)
	}
}

// dshPatchProbe is a probe that refuses while the DSH profile's SDK patch
// holds an unquoted `@preset`, as the profile readiness check does.
func dshPatchProbe(root string, calls *atomic.Int64) Probe {
	return func(profile string) ProbeRun {
		calls.Add(1)
		return func(context.Context) (core.ProfileConfig, error) {
			text, err := os.ReadFile(core.DshSdkPatchSource(filepath.Join(root, "dsh")))
			if err != nil {
				return core.ProfileConfig{}, err
			}
			if strings.Contains(string(text), "model: @") {
				return core.ProfileConfig{}, core.RefusalPrecondition(
					fmt.Sprintf("profile %s: DSH profile patch is not valid YAML", core.RustDebugString(profile)))
			}
			return TestChoices(profile), nil
		}
	}
}

// Hard-won: #1802: a cached discovery failure outlived the fix to the profile file the owner never watched.
func TestACachedFailureIsServedWithGuidanceUntilTheDshPatchIsFixed(t *testing.T) {
	catalogTest(t, func(t *testing.T, shutdown context.Context) {
		root := t.TempDir()
		writeDshPatch(t, root, dshBrokenPatch)
		calls := newCalls()
		config, _ := homesConfig(root, []ProfileCandidate{{ID: "dsh", Kind: core.HarnessKindDsh}})
		catalog := withProbe(shutdown, dshPatchProbe(root, calls))
		catalog.SyncNow(context.Background(), &config)
		expectCalls(t, calls, 1, "the startup probe")

		// An unchanged file serves the cached failure without probing, says
		// it is cached and how to get past it, and stays a refusal.
		for range 2 {
			_, err := catalog.Capabilities(context.Background(), []string{"dsh"})
			if err == nil {
				t.Fatal("the patch is still broken")
			}
			text := err.Error()
			for _, part := range []string{"is not valid YAML", "cached failure", "mj daemon restart", "retry in"} {
				if !strings.Contains(text, part) {
					t.Fatalf("%q is not in %s", part, text)
				}
			}
			refusal, ok := core.RefusalOf(err)
			if !ok || refusal.Kind() != core.RefusalKindPrecondition {
				t.Fatalf("%s: %+v %v", text, refusal, ok)
			}
			if got := refusal.MessageIn(l10n.For("fr")); !strings.Contains(got, "échec en cache") || !strings.Contains(got, "is not valid YAML") {
				t.Fatalf("cached discovery in French: %s", got)
			}
		}
		expectCalls(t, calls, 1, "no re-probe without an edit")

		// The home watch notices the fix and invalidates the failure, so the
		// next read succeeds with no backoff wait and no reload.
		writeDshPatch(t, root, dshFixedPatch)
		catalog.watchHomes()
		choices, err := catalog.Capabilities(context.Background(), []string{"dsh"})
		if err != nil {
			t.Fatal(err)
		}
		if !modelIs(choices[0].Model, "dsh-model") {
			t.Fatalf("model %v", choices[0].Model)
		}
		expectCalls(t, calls, 2, "the fixed patch re-probed once")
	})
}

// Hard-won: #1802: the home watch never read a DSH profile's SDK patch or revisited a failed entry.
func TestTheHomeWatchReprobesAFailedDshProfileWhenItsPatchIsFixed(t *testing.T) {
	catalogTest(t, func(t *testing.T, shutdown context.Context) {
		root := t.TempDir()
		// The broken file is where releases through 3.15.0 read it. The one
		// in DSH's own home counts before it as soon as it exists (#2269).
		writeDshPatchIn(t, filepath.Join(root, "dsh", core.DshHomeDirectory), dshBrokenPatch)
		calls := newCalls()
		config, _ := homesConfig(root, []ProfileCandidate{{ID: "dsh", Kind: core.HarnessKindDsh}})
		catalog := withProbe(shutdown, dshPatchProbe(root, calls))
		catalog.SyncNow(context.Background(), &config)
		expectCalls(t, calls, 1, "the startup probe")

		catalog.watchHomes()
		catalog.watchHomes()
		expectCalls(t, calls, 1, "an unchanged home leaves the failure to the owner's backoff")

		writeDshPatch(t, root, dshFixedPatch)
		catalog.watchHomes()
		waitUntil(t, "the fixed patch re-probes to a ready entry", func() bool {
			in, unlock := catalog.lock()
			defer unlock()
			for key, e := range in.entries {
				if !key.hasModel && e.kind == entryReady {
					return true
				}
			}
			return false
		})
		expectCalls(t, calls, 2, "the fixed patch re-probed once")
		catalog.watchHomes()
		expectCalls(t, calls, 2, "a settled home re-probes nothing")
	})
}

// A home observation replaces only the failures it was observed against: a
// newer failure, from a probe that read a newer home, is left to its own
// backoff however old the observed digest is.
func TestAStaleHomeObservationDoesNotReplaceANewerFailure(t *testing.T) {
	catalogTest(t, func(t *testing.T, shutdown context.Context) {
		root := t.TempDir()
		writeDshPatch(t, root, dshBrokenPatch)
		calls := newCalls()
		config, _ := homesConfig(root, []ProfileCandidate{{ID: "dsh", Kind: core.HarnessKindDsh}})
		catalog := withProbe(shutdown, dshPatchProbe(root, calls))
		catalog.SyncNow(context.Background(), &config)
		expectCalls(t, calls, 1, "the startup probe")

		// Observed while the first failure was current.
		in, unlock := catalog.lock()
		observed := in.retryableFailures()
		unlock()
		if len(observed) != 1 {
			t.Fatalf("%d observed failures", len(observed))
		}
		identity := observed[0].key.identity

		// The owner's retry fails again against a newer home before the
		// observer, which hashed the home earlier, takes the lock.
		writeDshPatch(t, root, "plugins: []\nmodel: @preset/newer\n")
		catalog.RereadFailed("dsh")
		waitUntil(t, "the retry fails against the newer home", func() bool {
			if calls.Load() < 2 {
				return false
			}
			in, unlock := catalog.lock()
			defer unlock()
			return in.entries[newCacheKey(identity, nil)].kind == entryFailed
		})

		stale := map[string][32]byte{identity: bytes32(0xAB)}
		if catalog.reprobeEditedFailures(observed, stale) {
			t.Fatal("a probe was started")
		}
		expectCalls(t, calls, 2, "no probe was started")
	})
}

func bytes32(value byte) [32]byte {
	var out [32]byte
	for index := range out {
		out[index] = value
	}
	return out
}

// Hard-won: 18ef04c19: a retryable failure kept a disabled profile's supervisor probing in the background.
// Hard-won: f75e023e0: thread-local log capture raced the global callsite cache in parallel tests.
func TestADisabledProfileRetriesAFailureOnlyWhenRequestedAgain(t *testing.T) {
	log := core.NewCapturedLog()
	if !targets.GlobalLogInIsolatedChild(t, "profile_catalog::tests", "TestADisabledProfileRetriesAFailureOnlyWhenRequestedAgain", t.TempDir(), log) {
		return
	}
	catalogTest(t, func(t *testing.T, shutdown context.Context) {
		ctx := context.Background()
		calls := newCalls()
		failing := new(atomic.Bool)
		failing.Store(true)
		hold := newGate(false)
		probe := func(profile string) ProbeRun {
			return func(context.Context) (core.ProfileConfig, error) {
				attempt := calls.Add(1) - 1
				if failing.Load() {
					return core.ProfileConfig{}, &probeFailure{
						message:     fmt.Sprintf("probe failure for attempt %d", attempt),
						diagnostics: fmt.Sprintf("private bridge diagnostic %d", attempt),
					}
				}
				return TestChoices(profile), nil
			}
		}
		catalog := withProbe(shutdown, heldProbe(hold, probe))
		config := TestConfig([]ProfileCandidate{{ID: "parent", Kind: core.HarnessKindCodex}})
		parent := config.Profiles["parent"]
		parent.Enabled = false
		config.Profiles["parent"] = parent
		catalog.SyncNow(ctx, &config)
		err := requestWhileHeld(ctx, catalog, &config, hold)
		if err == nil {
			t.Fatal("a failing probe answered")
		}
		if strings.Contains(err.Error(), "private bridge diagnostic") {
			t.Fatalf("the client error carries the diagnostics: %v", err)
		}
		expectCalls(t, calls, 1, "the request probed once")
		time.Sleep(600 * time.Second)
		synctest.Wait()
		expectCalls(t, calls, 1, "no background retry")
		key := cacheKey{identity: config.Profiles["parent"].CapabilitiesKey("parent")}
		reported := func() (retryable bool, ongoing bool) {
			in, unlock := catalog.lock()
			defer unlock()
			episode := in.failures[key]
			return episode != nil && episode.retriesOnTimer(), episode != nil
		}
		if retryable, ongoing := reported(); !ongoing || !retryable {
			t.Fatalf("the failure episode is %v, %v; want a retryable one", retryable, ongoing)
		}
		if _, err := catalog.fetchSettled(ctx, &config, "parent", nil); err == nil {
			t.Fatal("a failing probe answered")
		}
		if retryable, ongoing := reported(); !ongoing || !retryable {
			t.Fatalf("the failure episode is %v, %v; want a retryable one", retryable, ongoing)
		}
		unsupported := newAttemptError(DiscoveryUnsupported{}, nil, accounts.CredentialObservation{})
		report := func(failure *attemptError) {
			in, unlock := catalog.lock()
			defer unlock()
			in.reportProbe(key, failure)
		}
		report(unsupported)
		report(unsupported)

		failing.Store(false)
		if _, err := catalog.fetchSettled(ctx, &config, "parent", nil); err != nil {
			t.Fatal(err)
		}
		expectCalls(t, calls, 3, "the next request retried")
		if _, ongoing := reported(); ongoing {
			t.Fatal("the recovered probe left its failure episode open")
		}
		next := newAttemptError(errors.New("new failure"), nil, accounts.CredentialObservation{})
		report(next)
		report(next)
		report(nil)
		events := strings.Join(log.AtOrAbove(slog.LevelDebug), "\n")
		for _, diagnostics := range []string{"private bridge diagnostic 0", "private bridge diagnostic 1"} {
			if !strings.Contains(events, diagnostics) {
				t.Fatalf("the log lacks %q:\n%s", diagnostics, events)
			}
		}
		for message, want := range map[string]int{
			" message=profile discovery failed profile_id=": 2,
			" message=profile discovery still failing":      3,
			" message=profile capabilities stay unknown":    1,
			" message=profile discovery recovered":          2,
		} {
			if got := strings.Count(events, message); got != want {
				t.Fatalf("%d events %q, want %d:\n%s", got, message, want, events)
			}
		}
	})
}

// Hard-won: a5eb2adae: re-enabling a profile kept its failed entry with no supervisor to retry it.
func TestReEnablingAProfileRetriesItsFailedDiscovery(t *testing.T) {
	catalogTest(t, func(t *testing.T, shutdown context.Context) {
		ctx := context.Background()
		calls := newCalls()
		failing := new(atomic.Bool)
		failing.Store(true)
		hold := newGate(false)
		catalog := withProbe(shutdown, heldProbe(hold, flagProbe(failing, calls)))
		config := TestConfig([]ProfileCandidate{{ID: "parent", Kind: core.HarnessKindCodex}})
		parent := config.Profiles["parent"]
		parent.Enabled = false
		config.Profiles["parent"] = parent
		catalog.SyncNow(ctx, &config)
		if err := requestWhileHeld(ctx, catalog, &config, hold); err == nil {
			t.Fatal("a failing probe answered")
		}
		time.Sleep(600 * time.Second)
		synctest.Wait()
		expectCalls(t, calls, 1, "no background retry")

		failing.Store(false)
		parent.Enabled = true
		config.Profiles["parent"] = parent
		catalog.SyncNow(ctx, &config)
		if _, err := catalog.Capabilities(ctx, []string{"parent"}); err != nil {
			t.Fatal(err)
		}
		expectCalls(t, calls, 2, "re-enabling retried")
	})
}

// Hard-won: #1232: a discovery no retry can fix was retried forever instead of waiting for a session to report choices.
func TestADiscoveryNoRetryCanFixWaitsForASessionToReportChoices(t *testing.T) {
	catalogTest(t, func(t *testing.T, shutdown context.Context) {
		ctx := context.Background()
		calls := newCalls()
		// Discovery reads the profile cache first; this flag stands for a
		// session's worker having put its choices there.
		observed := new(atomic.Bool)
		catalog := withProbe(shutdown, func(profile string) ProbeRun {
			calls.Add(1)
			cached := observed.Load()
			return func(context.Context) (core.ProfileConfig, error) {
				if cached {
					return TestChoices(profile), nil
				}
				return core.ProfileConfig{}, DiscoveryUnsupported{}
			}
		})
		config := TestConfig([]ProfileCandidate{{ID: "parent", Kind: core.HarnessKindCodex}})
		catalog.SyncNow(ctx, &config)
		time.Sleep(600 * time.Second)
		synctest.Wait()
		expectCalls(t, calls, 1, "no retry")
		options := core.DaemonCapabilitiesView(catalog.Snapshot().Get(), &config).Options(nil, nil)
		if options == nil || len(options.Unavailable) == 0 || !strings.Contains(options.Unavailable[0], "runs no local Mjolnir worker") {
			t.Fatalf("%+v", options)
		}

		observed.Store(true)
		catalog.RereadFailed("parent")
		choices, err := catalog.fetch(ctx, &config, "parent", nil)
		if err != nil {
			t.Fatal(err)
		}
		if want := TestChoices("parent"); !sameChoices(choices, want) {
			t.Fatalf("choices %+v, want %+v", choices, want)
		}
		options = core.DaemonCapabilitiesView(catalog.Snapshot().Get(), &config).Options(nil, nil)
		if options == nil || len(options.Unavailable) != 0 {
			t.Fatalf("%+v", options)
		}
		if want := TestChoices("parent").Models; !sameChoiceList(configSessionChoices(options.Models), want) {
			t.Fatalf("models %+v, want %+v", options.Models, want)
		}
	})
}

func TestShutdownCancelsReadersAndBackgroundHydration(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		calls := newCalls()
		started := async.NewUnbounded[string]()
		release := newGate(false)
		cancellation, cancel := context.WithCancel(context.Background())
		defer cancel()
		probe := gatedProbe(calls, started, release)
		catalog := BuildProfileCatalog(cancellation, probe, sameProbe(probe))
		config := TestConfig([]ProfileCandidate{{ID: "parent", Kind: core.HarnessKindCodex}})
		catalog.Sync(&config)
		receive(t, started)
		cancel()
		_, err := catalog.Capabilities(context.Background(), []string{"parent"})
		if err == nil || !strings.Contains(err.Error(), "shutdown") {
			t.Fatalf("error %v", err)
		}
	})
}

func TestAnswersBeforeAdoptionReportThatWithoutLaunchingAProbe(t *testing.T) {
	calls := newCalls()
	// No Sync, so the catalog starts no supervisor and needs no shutdown.
	catalog := NewProfileCatalogWithProbe(CountingProbe(calls))
	if _, err := catalog.Candidates(); err == nil || !strings.Contains(err.Error(), "not adopted") {
		t.Fatalf("error %v", err)
	}
	if _, err := catalog.Capabilities(context.Background(), []string{"parent"}); err == nil {
		t.Fatal("a read before adoption answered")
	}
	expectCalls(t, calls, 0, "no probe before adoption")
}

// Rust's tokio::join! polls both requests before the probe they share runs;
// goroutines promise no such order. A request that came after the answer
// would re-probe it once expired (the fixture's 2023 observation is expired
// on the real clock, which Rust's single thread never reaches), so the test
// runs on the bubble's clock, which starts in 2000 and keeps the fixture
// current: the two requests share one probe whichever of them runs first.
func TestDisabledProfileIsDiscoveredOnlyOnRequestAndNeverRefreshed(t *testing.T) {
	catalogTest(t, func(t *testing.T, shutdown context.Context) {
		ctx := context.Background()
		probes := newCalls()
		catalog := withProbe(shutdown, CountingProbe(probes))
		config := TestConfig([]ProfileCandidate{{ID: "parent", Kind: core.HarnessKindCodex}})
		parent := config.Profiles["parent"]
		parent.Enabled = false
		config.Profiles["parent"] = parent
		catalog.SyncNow(ctx, &config)
		expectCalls(t, probes, 0, "a disabled profile is not probed")
		if candidates, err := catalog.Candidates(); err != nil || len(candidates) != 0 {
			t.Fatalf("candidates %v, %v", candidates, err)
		}
		var reads sync.WaitGroup
		errs := make(chan error, 2)
		for range 2 {
			reads.Go(func() {
				_, err := catalog.fetchSettled(ctx, &config, "parent", nil)
				errs <- err
			})
		}
		reads.Wait()
		close(errs)
		for err := range errs {
			if err != nil {
				t.Fatal(err)
			}
		}
		expectCalls(t, probes, 1, "the requests share one probe")
		if launched := catalog.refresh(everyEntry); len(launched) != 0 {
			t.Fatalf("refreshed %v", launched)
		}
		if candidates, err := catalog.Candidates(); err != nil || len(candidates) != 0 {
			t.Fatalf("candidates %v, %v", candidates, err)
		}
	})
}

// Hard-won: 1152c612e: a definition kept from before disabling still read its old enabled copy and kept refreshing.
func TestDisablingADiscoveredProfileEndsItsBackgroundRefresh(t *testing.T) {
	catalogTest(t, func(t *testing.T, shutdown context.Context) {
		ctx := context.Background()
		probes := newCalls()
		catalog := withProbe(shutdown, CountingProbe(probes))
		config := TestConfig([]ProfileCandidate{{ID: "parent", Kind: core.HarnessKindCodex}})
		catalog.SyncNow(ctx, &config)
		expectCalls(t, probes, 1, "startup probe")
		parent := config.Profiles["parent"]
		parent.Enabled = false
		config.Profiles["parent"] = parent
		catalog.SyncNow(ctx, &config)
		if launched := catalog.refresh(everyEntry); len(launched) != 0 {
			t.Fatalf("refreshed %v", launched)
		}
		expectCalls(t, probes, 1, "no refresh of a disabled profile")
	})
}

func TestSubagentCandidatesIncludeEveryEnabledProfile(t *testing.T) {
	// Rust's ProfileCatalog::new has no probe, so every enabled profile's
	// background discovery would launch a real harness. Rust's single thread
	// never runs those tasks here (the test never awaits); a shutdown token
	// that has already ended makes the Go goroutines retire at once without
	// reaching discovery, with the same result.
	synctest.Test(t, func(t *testing.T) {
		shutdown, cancel := context.WithCancel(context.Background())
		cancel()
		catalog := NewProfileCatalog(shutdown)
		config := TestConfig([]ProfileCandidate{
			{ID: "codex", Kind: core.HarnessKindCodex},
			{ID: "helper", Kind: core.HarnessKindCodex},
			{ID: "claude4", Kind: core.HarnessKindClaude},
			{ID: "disabled-parent", Kind: core.HarnessKindKimi},
		})
		disabled := config.Profiles["disabled-parent"]
		disabled.Enabled = false
		config.Profiles["disabled-parent"] = disabled
		catalog.Sync(&config)

		ids := func(candidates []ProfileCandidate, err error) []string {
			t.Helper()
			if err != nil {
				t.Fatal(err)
			}
			ids := []string{}
			for _, candidate := range candidates {
				ids = append(ids, candidate.ID)
			}
			return ids
		}
		subagentIDs := ids(catalog.Candidates())
		configuredIDs := ids(catalog.ConfiguredCandidates())
		if !slices.Equal(subagentIDs, []string{"claude4", "codex", "helper"}) {
			t.Fatalf("candidates %v", subagentIDs)
		}
		if slices.Contains(subagentIDs, "disabled-parent") {
			t.Fatal("a disabled profile is a candidate")
		}
		if !slices.Equal(configuredIDs, []string{"claude4", "codex", "helper"}) {
			t.Fatalf("configured %v", configuredIDs)
		}
	})
}

func TestReadsPreserveDiscoveryOwner(t *testing.T) {
	for _, path := range []string{"Capabilities", "fetch", "fetchSettled"} {
		t.Run(path, func(t *testing.T) {
			catalogTest(t, func(t *testing.T, shutdown context.Context) {
				ctx := context.Background()
				calls := newCalls()
				catalog := withProbe(shutdown, CountingProbe(calls))
				live := TestConfig([]ProfileCandidate{{ID: "p", Kind: core.HarnessKindCodex}})
				catalog.SyncNow(ctx, &live)
				id := live.Profiles["p"].CapabilitiesKey("p")
				in, unlock := catalog.lock()
				owner := in.definitions[id]
				wanted := maps.Clone(in.wanted[id])
				unlock()
				before := calls.Load()
				reader := cloneConfig(&live)
				reader.Subagents.Primary = []core.SubagentChoice{{Model: "extra"}}
				var err error
				switch path {
				case "Capabilities":
					// Capabilities samples Live internally. Exercise a stale sample directly via fetch below.
					_, err = catalog.Capabilities(ctx, []string{"p"})
				case "fetch":
					_, err = catalog.fetch(ctx, &reader, "p", nil)
				case "fetchSettled":
					_, err = catalog.fetchSettled(ctx, &reader, "p", nil)
				}
				if err != nil {
					t.Fatal(err)
				}
				synctest.Wait()
				in, unlock = catalog.lock()
				defer unlock()
				got := in.definitions[id]
				if got.config != owner.config {
					t.Error("read replaced discovery owner's config")
				}
				if got.cancellation != owner.cancellation || owner.cancellation.Err() != nil {
					t.Error("read changed discovery owner lifetime")
				}
				if !maps.Equal(wanted, in.wanted[id]) {
					t.Errorf("read changed wanted models from %v to %v", wanted, in.wanted[id])
				}
				expectCalls(t, calls, before, "warm read")
			})
		})
	}
}

func TestStaleReadCannotReviveRetiredProfile(t *testing.T) {
	catalogTest(t, func(t *testing.T, shutdown context.Context) {
		ctx := context.Background()
		calls := newCalls()
		catalog := withProbe(shutdown, CountingProbe(calls))
		old := TestConfig([]ProfileCandidate{{ID: "p", Kind: core.HarnessKindCodex}})
		catalog.SyncNow(ctx, &old)
		id := old.Profiles["p"].CapabilitiesKey("p")
		next := cloneConfig(&old)
		delete(next.Profiles, "p")
		catalog.SyncNow(ctx, &next)
		in, unlock := catalog.lock()
		owner := in.definitions[id]
		unlock()
		if owner.cancellation == nil || owner.cancellation.Err() == nil {
			t.Fatal("sync did not retire p")
		}
		before := calls.Load()
		if _, err := catalog.fetch(ctx, &old, "p", nil); err == nil {
			t.Error("stale read succeeded after removal")
		}
		synctest.Wait()
		in, unlock = catalog.lock()
		defer unlock()
		if got := in.definitions[id]; got.cancellation != owner.cancellation || got.cancellation.Err() == nil {
			t.Error("stale read revived retired profile")
		}
		expectCalls(t, calls, before, "retired read")
	})
}

func TestDisabledReadReclaimsCurrentIdentityAfterToggle(t *testing.T) {
	catalogTest(t, func(t *testing.T, shutdown context.Context) {
		ctx := context.Background()
		catalog := withProbe(shutdown, CountingProbe(newCalls()))
		enabled := TestConfig([]ProfileCandidate{{ID: "p", Kind: core.HarnessKindCodex}})
		disabled := cloneConfig(&enabled)
		p := disabled.Profiles["p"]
		p.Enabled = false
		disabled.Profiles["p"] = p
		identity := p.CapabilitiesKey("p")
		read := func() definition {
			t.Helper()
			if _, err := catalog.fetch(ctx, &disabled, "p", nil); err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
			in, unlock := catalog.lock()
			defer unlock()
			return in.definitions[identity]
		}
		catalog.SyncNow(ctx, &disabled)
		old := read()
		catalog.SyncNow(ctx, &enabled)
		catalog.SyncNow(ctx, &disabled)
		if old.cancellation.Err() == nil {
			t.Fatal("disabled owner survived toggle")
		}
		if fresh := read(); fresh.cancellation == old.cancellation || fresh.cancellation.Err() != nil {
			t.Fatal("read did not acquire a fresh disabled owner")
		}
	})
}

func TestAdmissionAheadOfSync(t *testing.T) {
	// Forced discovery uses the process-wide probe locks, whose cancellation
	// channels must outlive a synctest bubble.
	ctx := t.Context()
	calls := newCalls()
	catalog := withProbe(ctx, CountingProbe(calls))
	live := TestConfig([]ProfileCandidate{{ID: "p", Kind: core.HarnessKindCodex}})
	catalog.SyncNow(ctx, &live)
	ahead := cloneConfig(&live)
	p := ahead.Profiles["p"]
	p.Home += "-new"
	ahead.Profiles["p"] = p
	if p.CapabilitiesKey("p") == live.Profiles["p"].CapabilitiesKey("p") {
		t.Fatal("new home did not change identity")
	}
	selection := ModelSelectionKey{Harness: core.HarnessKindCodex, Model: "p-model"}
	admit := func() error {
		_, err := catalog.AdmissionOptions(ctx, &ahead, "p", map[ModelSelectionKey]bool{selection: true})
		return err
	}
	err := admit()
	refusal, ok := core.RefusalOf(err)
	if code, _ := refusal.Code(); !ok || refusal.Kind() != core.RefusalKindPrecondition || refusal.IsFinal() || code != "" {
		t.Errorf("expected retryable precondition, got %v", err)
	}
	if _, err := catalog.AdmissionCapabilities(ctx, &ahead, "p", nil, true); !IsStaleConfiguration(err) {
		t.Errorf("forced discovery must refuse the unadopted identity: %v", err)
	}
	catalog.SyncNow(ctx, &ahead)
	if err := admit(); err != nil {
		t.Fatal(err)
	}
}

func TestDraftHomeRepairRetriesBeforeSave(t *testing.T) {
	catalogTest(t, func(t *testing.T, shutdown context.Context) {
		ctx := context.Background()
		transient := newCalls()
		failing := new(atomic.Bool)
		catalog := withProbe(shutdown, flagProbe(failing, transient))
		config := TestConfig([]ProfileCandidate{{ID: "p", Kind: core.HarnessKindCodex}})
		catalog.SyncNow(ctx, &config)
		live := config.Profiles["p"].CapabilitiesKey("p")
		in, unlock := catalog.lock()
		owner := in.definitions[live]
		unlock()
		draft := cloneConfig(&config)
		p := draft.Profiles["p"]
		p.Home += "-draft"
		draft.Profiles["p"] = p
		failing.Store(true)
		catalog.Ensure(&draft)
		synctest.Wait()
		failing.Store(false)
		time.Sleep(retryDelays[0])
		synctest.Wait()
		expectCalls(t, transient, 3, "draft retry")
		in, unlock = catalog.lock()
		defer unlock()
		if got := in.definitions[live]; got.config != owner.config || got.cancellation != owner.cancellation || owner.cancellation.Err() != nil {
			t.Error("live owner changed")
		}
		if in.entries[newCacheKey(p.CapabilitiesKey("p"), nil)].kind != entryReady {
			t.Error("draft did not recover")
		}
	})
}

// A draft can share a live profile's key while its environment resolves to
// other credentials, so warming it must leave the live owner probing with
// the live configuration and only add the models the draft selects.
func TestDraftWarmKeepsLiveProbeConfiguration(t *testing.T) {
	catalogTest(t, func(t *testing.T, shutdown context.Context) {
		var mu sync.Mutex
		probed := []string{}
		catalog := build(shutdown, func(id string) ProbeRun {
			return func(context.Context) (core.ProfileConfig, error) {
				choices := TestChoices(id)
				choices.Models = append(choices.Models, choice("extra"))
				return choices, nil
			}
		}, func(id string, model string) ProbeRun {
			mu.Lock()
			probed = append(probed, model)
			mu.Unlock()
			return func(context.Context) (core.ProfileConfig, error) {
				choices := TestChoices(id)
				choices.Model = &model
				return choices, nil
			}
		})
		config := TestConfig([]ProfileCandidate{{ID: "p", Kind: core.HarnessKindOpenCode}})
		catalog.SyncNow(context.Background(), &config)
		draft := cloneConfig(&config)
		draft.Subagents.Subtle = []core.SubagentChoice{{Model: "extra"}}
		key := config.Profiles["p"].CapabilitiesKey("p")
		if draft.Profiles["p"].CapabilitiesKey("p") != key {
			t.Fatal("draft changed the key")
		}
		catalog.Ensure(&draft)
		synctest.Wait()
		in, unlock := catalog.lock()
		owner := in.definitions[key]
		live := in.live
		unlock()
		if owner.config != live {
			t.Error("draft replaced the live owner's probe configuration")
		}
		mu.Lock()
		defer mu.Unlock()
		if !slices.Contains(probed, "extra") {
			t.Errorf("draft-selected model was not warmed; probed %v", probed)
		}
	})
}

func TestDraftOptionsRestoreOnlySelectedHarness(t *testing.T) {
	catalogTest(t, func(t *testing.T, shutdown context.Context) {
		ctx := context.Background()
		calls := newCalls()
		catalog := withProbe(shutdown, CountingProbe(calls))
		old := TestConfig([]ProfileCandidate{{ID: "p", Kind: core.HarnessKindCodex}})
		catalog.SyncNow(ctx, &old)
		live := cloneConfig(&old)
		p := live.Profiles["p"]
		p.Home += "-new"
		live.Profiles["p"] = p
		catalog.SyncNow(ctx, &live)
		draft := cloneConfig(&old)
		draft.Profiles["other"] = core.NewHarnessProfile(core.HarnessKindClaude, "other")
		before := calls.Load()
		options, err := catalog.DraftOptionsFor(ctx, &draft, "p", ModelSelectionKey{Harness: core.HarnessKindCodex})
		if err != nil || len(options.Models) != 1 || len(options.Unavailable) != 0 {
			t.Fatalf("draft options %+v, %v", options, err)
		}
		synctest.Wait()
		expectCalls(t, calls, before, "reused ready draft and ignored unrelated harness")
		if _, err := catalog.fetch(ctx, &old, "p", nil); err == nil {
			t.Error("live read joined restored draft")
		}
		catalog.SyncNow(ctx, &old)
		if _, err := catalog.fetch(ctx, &old, "p", nil); err != nil {
			t.Fatalf("read after adoption: %v", err)
		}
		expectCalls(t, calls, before, "adoption retained the ready draft")
	})
}

// Hold the reader at the wait select until the draft has reclaimed A.
type pausedReader struct {
	context.Context
	resume chan struct{}
}

func (r pausedReader) Done() <-chan struct{} {
	<-r.resume
	return r.Context.Done()
}

func TestStaleWaiterCannotJoinDraft(t *testing.T) {
	catalogTest(t, func(t *testing.T, shutdown context.Context) {
		ctx := context.Background()
		hold := newGate(false)
		catalog := withProbe(shutdown, heldProbe(hold, CountingProbe(newCalls())))
		old := TestConfig([]ProfileCandidate{{ID: "p", Kind: core.HarnessKindCodex}})
		catalog.Sync(&old)
		reader := pausedReader{ctx, make(chan struct{})}
		done := make(chan error, 1)
		go func() { _, err := catalog.fetchSettled(reader, &old, "p", nil); done <- err }()
		synctest.Wait()
		next := cloneConfig(&old)
		p := next.Profiles["p"]
		p.Home += "-next"
		next.Profiles["p"] = p
		catalog.Sync(&next)
		hold.send(true)
		options, err := catalog.DraftOptionsFor(ctx, &old, "p", ModelSelectionKey{})
		close(reader.resume)
		if err != nil || len(options.Models) != 1 {
			t.Fatalf("draft %+v %v", options, err)
		}
		if err := <-done; err == nil {
			t.Error("live waiter joined restored draft")
		}
	})
}

// Hold one observation after it has captured the old login. A real file
// read can stay blocked even after the caller or definition is cancelled.
func holdCredentialRead(catalog *ProfileCatalog, id string) (*atomic.Bool, *gate, *atomic.Int64) {
	hold := new(atomic.Bool)
	release := newGate(false)
	reads := newCalls()
	read := catalog.readCredentials
	catalog.readCredentials = func(ctx context.Context, profile string, p *core.HarnessProfile) (accounts.CredentialObservation, error) {
		login, err := read(ctx, profile, p)
		if profile == id && hold.Load() {
			reads.Add(1)
			release.wait(context.Background())
		}
		return login, err
	}
	return hold, release, reads
}

func TestBlockedCredentialReadDoesNotDelayOtherProfiles(t *testing.T) {
	catalogTest(t, func(t *testing.T, shutdown context.Context) {
		config, homes := homesConfig(t.TempDir(), []ProfileCandidate{{ID: "a", Kind: core.HarnessKindCodex}, {ID: "b", Kind: core.HarnessKindCodex}})
		calls := map[string]*atomic.Int64{"a": newCalls(), "b": newCalls()}
		catalog := withProbe(shutdown, func(id string) ProbeRun {
			return func(context.Context) (core.ProfileConfig, error) {
				if calls[id].Add(1) == 1 {
					return core.ProfileConfig{}, errors.New(expiredLoginProbeError)
				}
				return TestChoices(id), nil
			}
		})
		hold, release, reads := holdCredentialRead(catalog, "a")
		defer release.send(true)
		catalog.Sync(&config)
		synctest.Wait()
		hold.Store(true)
		catalog.CredentialsChanged()
		synctest.Wait()
		expectCalls(t, reads, 1, "A is blocked")
		time.Sleep(core.SyncInterval)
		synctest.Wait()
		writeCodexAuthJSON(t, homes["b"], "new-b")
		writeCodexAuthJSON(t, homes["a"], "new-a")
		for range 3 {
			catalog.CredentialsChanged()
			synctest.Wait()
		}
		expectCalls(t, reads, 1, "wakes and ticks must not pile up blocked reads")
		expectCalls(t, calls["a"], 1, "A's stale read is still held")
		expectCalls(t, calls["b"], 2, "B recovered independently")
		if catalog.Snapshot().Get().Profiles[config.Profiles["b"].CapabilitiesKey("b")].Choices.Kind != core.CapabilityStateReady {
			t.Fatal("B did not publish before A was released")
		}
		hold.Store(false)
		release.send(true)
		synctest.Wait()
		expectCalls(t, calls["a"], 2, "a wake during A's read must cause a fresh check")
	})
}

func TestAbandonedCredentialReadsCannotClaimProbes(t *testing.T) {
	for _, reason := range []string{"retired", "cancelled named request"} {
		t.Run(reason, func(t *testing.T) {
			catalogTest(t, func(t *testing.T, shutdown context.Context) {
				config, homes := homesConfig(t.TempDir(), []ProfileCandidate{{ID: "a", Kind: core.HarnessKindCodex}})
				calls := newCalls()
				catalog := withProbe(shutdown, func(string) ProbeRun {
					return func(context.Context) (core.ProfileConfig, error) {
						calls.Add(1)
						return core.ProfileConfig{}, errors.New(expiredLoginProbeError)
					}
				})
				hold, release, reads := holdCredentialRead(catalog, "a")
				defer release.send(true)
				catalog.Sync(&config)
				synctest.Wait()
				writeCodexAuthJSON(t, homes["a"], "different")
				hold.Store(true)
				want := int64(1)
				if reason == "retired" {
					catalog.CredentialsChanged()
					synctest.Wait()
					expectCalls(t, reads, 1, "background check started")
					hold.Store(false)
					empty := core.DefaultConfig()
					catalog.Sync(&empty)
					catalog.Sync(&config)
					synctest.Wait()
					want++
					expectCalls(t, calls, want, "the replacement owns a new attempt")
				} else {
					ctx, cancel := context.WithCancel(shutdown)
					defer cancel()
					done := make(chan error, 1)
					go func() {
						_, err := catalog.UnrestrictedCapabilities(ctx, "a")
						done <- err
					}()
					synctest.Wait()
					expectCalls(t, reads, 1, "named check started")
					cancel()
					synctest.Wait()
					select {
					case err := <-done:
						if !errors.Is(err, context.Canceled) {
							t.Fatalf("got %v", err)
						}
					default:
						t.Fatal("named check waited for the blocked read")
					}
				}
				release.send(true)
				synctest.Wait()
				expectCalls(t, calls, want, "abandoned read must not probe")
			})
		})
	}
}

func TestReadyChoicesDoNotWaitForCredentialCheck(t *testing.T) {
	catalogTest(t, func(t *testing.T, ctx context.Context) {
		config, homes := homesConfig(t.TempDir(), []ProfileCandidate{{ID: "a", Kind: core.HarnessKindCodex}})
		calls := newCalls()
		catalog := withProbe(ctx, func(string) ProbeRun {
			return func(context.Context) (core.ProfileConfig, error) {
				switch calls.Add(1) {
				case 1:
					return TestChoices("cached"), nil
				case 2:
					return core.ProfileConfig{}, errors.New(expiredLoginProbeError)
				default:
					return TestChoices("updated"), nil
				}
			}
		})
		hold, release, reads := holdCredentialRead(catalog, "a")
		defer release.send(true)
		catalog.Sync(&config)
		synctest.Wait()
		catalog.Recheck("a")
		synctest.Wait()
		expectCalls(t, calls, 2, "refresh refused")

		writeCodexAuthJSON(t, homes["a"], "renewed")
		hold.Store(true)
		done := make(chan error, 1)
		go func() {
			choices, err := catalog.UnrestrictedCapabilities(ctx, "a")
			if err == nil && !sameChoices(choices, TestChoices("cached")) {
				err = errors.New("did not serve the cached choices")
			}
			done <- err
		}()
		synctest.Wait()
		expectCalls(t, reads, 1, "named read requested a credential check")
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		default:
			t.Fatal("cached choices blocked on the credential check")
		}
		hold.Store(false)
		release.send(true)
		synctest.Wait()
		expectCalls(t, calls, 3, "background check refreshed the rejected login")
		if !modelIs(currentModel(catalog, "a"), "updated-model") {
			t.Fatal("new choices did not publish")
		}
	})
}

func TestCredentialWatchersFollowLiveAdoption(t *testing.T) {
	catalogTest(t, func(t *testing.T, ctx context.Context) {
		// An idle draft watcher does no I/O. Count the actual parked
		// goroutines after the bubble settles to catch leaked watchers.
		watchers := func() int {
			t.Helper()
			synctest.Wait()
			var stacks strings.Builder
			if err := pprof.Lookup("goroutine").WriteTo(&stacks, 2); err != nil {
				t.Fatal(err)
			}
			return strings.Count(stacks.String(), ".(*ProfileCatalog).watchDefinitionCredentials(")
		}
		baseline := watchers()
		expectWatchers := func(want int, stage string) {
			t.Helper()
			if got := watchers() - baseline; got != want {
				t.Errorf("%s left %d credential watchers, want %d", stage, got, want)
			}
		}
		catalog := withProbe(ctx, CountingProbe(newCalls()))
		empty := TestConfig(nil)
		catalog.Sync(&empty)
		preview := TestConfig([]ProfileCandidate{{ID: "preview", Kind: core.HarnessKindCodex}})
		if _, err := catalog.fetchSettledFor(ctx, &preview, "preview", nil, true); err != nil {
			t.Fatal(err)
		}
		draft := TestConfig([]ProfileCandidate{{ID: "draft", Kind: core.HarnessKindCodex}})
		catalog.Ensure(&draft)
		expectWatchers(0, "unsaved drafts")
		catalog.Sync(&draft)
		catalog.Sync(&draft)
		expectWatchers(1, "repeated adoption")
		catalog.Sync(&empty)
		expectWatchers(0, "retirement")
	})
}

func TestCurrentDiscoveryCacheSkipsCredentialStore(t *testing.T) {
	config, _ := homesConfig(t.TempDir(), []ProfileCandidate{{ID: "cached", Kind: core.HarnessKindClaude}})
	profile := config.Profiles["cached"]
	choices := TestChoices("cached")
	choices.ObservedAt = time.Now().Unix()
	storeChoices("cached", fingerprint(&profile), nil, &choices)
	catalog := NewProfileCatalog(t.Context())
	reads := newCalls()
	catalog.readCredentials = func(context.Context, string, *core.HarnessProfile) (accounts.CredentialObservation, error) {
		reads.Add(1)
		return accounts.CredentialObservation{}, errors.New("credential store unavailable")
	}
	def := definition{id: "cached", config: &config, cancellation: t.Context()}
	outcome, failure, ok := catalog.attempt(&def, nil).wait(t.Context())
	if !ok || failure != nil || outcome.probed || outcome.homeDigest != nil || !sameChoices(outcome.choices, choices) {
		t.Fatal("current choices must be served without a probe or a settled digest")
	}
	expectCalls(t, reads, 0, "a cache hit must not open the credential store")
}

func TestDisabledReadyChoicesReconcileOnlyOnRequest(t *testing.T) {
	catalogTest(t, func(t *testing.T, ctx context.Context) {
		config, homes := homesConfig(t.TempDir(), []ProfileCandidate{{ID: "a", Kind: core.HarnessKindCodex}})
		profile := config.Profiles["a"]
		profile.Enabled = false
		config.Profiles["a"] = profile
		calls := newCalls()
		catalog := withProbe(ctx, func(string) ProbeRun {
			return func(context.Context) (core.ProfileConfig, error) {
				switch calls.Add(1) {
				case 1:
					return core.ProfileConfig{Model: stringPointer("cached"), ObservedAt: time.Now().Unix()}, nil
				case 2:
					return core.ProfileConfig{}, errors.New(expiredLoginProbeError)
				default:
					return core.ProfileConfig{Model: stringPointer("updated"), ObservedAt: time.Now().Unix()}, nil
				}
			}
		})
		hold, release, reads := holdCredentialRead(catalog, "a")
		defer release.send(true)
		catalog.Sync(&config)
		read := func(want string) {
			t.Helper()
			done := make(chan bool, 1)
			go func() {
				choices, err := catalog.UnrestrictedCapabilities(ctx, "a")
				done <- err == nil && modelIs(choices.Model, want)
			}()
			synctest.Wait()
			select {
			case ok := <-done:
				if !ok {
					t.Fatalf("expected %q", want)
				}
			default:
				t.Fatal("named read blocked on credential I/O")
			}
		}
		read("cached")
		time.Sleep(ChoicesLifetime)
		read("cached")
		expectCalls(t, calls, 2, "expiry refresh rejected the login")
		read("cached")
		expectCalls(t, calls, 2, "unchanged credentials")
		hold.Store(true)
		catalog.CredentialsChanged()
		catalog.Sync(&config)
		time.Sleep(core.SyncInterval)
		synctest.Wait()
		expectCalls(t, reads, 0, "no automatic checks for disabled profiles")
		read("cached")
		expectCalls(t, reads, 1, "one explicit check captured the old login")
		writeCodexAuthJSON(t, homes["a"], "renewed")
		for range 3 {
			read("cached")
		}
		expectCalls(t, reads, 1, "subsequent checks coalesced")
		hold.Store(false)
		release.send(true)
		synctest.Wait()
		expectCalls(t, calls, 3, "one follow-up check detected the new login")
		read("updated")
	})
}

func TestMain(m *testing.M) {
	// TestRejectedDiscoveryKeepsProbeInputs launches this binary as the
	// discovery worker. Reject only after it has staged and launched.
	if len(os.Args) == 5 && slices.Equal(os.Args[1:4], []string{"worker", "discover-config", "--spec"}) {
		fmt.Fprintln(os.Stderr, "invalid_grant")
		os.Exit(1)
	}
	os.Exit(m.Run())
}

func TestRejectedDiscoveryKeepsProbeInputs(t *testing.T) {
	t.Setenv("MJ_WORKER_BINARY", core.TestWorkerExecutable())
	t.Setenv("MJ_CONFIG_DIR", t.TempDir())
	for _, refresh := range []bool{false, true} {
		t.Run(fmt.Sprintf("refresh=%t", refresh), func(t *testing.T) {
			config, homes := homesConfig(t.TempDir(), []ProfileCandidate{{ID: "probe", Kind: core.HarnessKindCodex}})
			profile := config.Profiles["probe"]
			writeCodexAuthJSON(t, homes["probe"], "expired")
			// Only a credential read before readiness can let the worker launch.
			path := filepath.Join(homes["probe"], "config.toml")
			if err := os.WriteFile(path, []byte("invalid = ["), 0o600); err != nil {
				t.Fatal(err)
			}
			choices := TestChoices("previous")
			choices.ObservedAt = time.Now().Unix()
			if !refresh {
				choices.ObservedAt -= int64(ChoicesLifetime / time.Second)
			}
			storeChoices("probe", fingerprint(&profile), nil, &choices)
			catalog := NewProfileCatalog(t.Context())
			reads := newCalls()
			login := accounts.CredentialObservation{Observable: true, Credentials: "before"}
			catalog.readCredentials = func(context.Context, string, *core.HarnessProfile) (accounts.CredentialObservation, error) {
				reads.Add(1)
				return login, os.Remove(path)
			}
			def := definition{id: "probe", config: &config, cancellation: t.Context()}
			outcome, failure, ok := catalog.buildAttempt(&def, nil, refresh).wait(t.Context())
			if !ok || outcome.probed || outcome.homeDigest != nil {
				t.Fatal("a rejected probe cannot settle the home")
			}
			if !refresh {
				if failure != nil || !sameChoices(outcome.choices, choices) {
					t.Fatal("expected stale fallback after failed probe")
				}
				failure = outcome.failure
			}
			expectCalls(t, reads, 1, "one observation per actual probe")
			if failure == nil || failure.episode.login != login || failure.episode.homeDigest == nil {
				t.Fatal("rejection lost the probe's login or home digest")
			}
		})
	}
}

func TestDisabledRejectionRecoversAfterHomeEdit(t *testing.T) {
	catalogTest(t, func(t *testing.T, ctx context.Context) {
		root := t.TempDir()
		config, homes := homesConfig(root, []ProfileCandidate{{ID: "a", Kind: core.HarnessKindCodex}})
		profile := config.Profiles["a"]
		profile.Enabled = false
		config.Profiles["a"] = profile
		writeHomeModel(t, root, "a", "original")
		writeCodexAuthJSON(t, homes["a"], "unchanged")
		calls := newCalls()
		catalog := withProbe(ctx, func(id string) ProbeRun {
			return func(context.Context) (core.ProfileConfig, error) {
				if calls.Add(1) == 1 {
					return core.ProfileConfig{}, errors.New(expiredLoginProbeError)
				}
				return readHomeChoices(homes, id)
			}
		})
		catalog.Sync(&config)
		for range 2 {
			if _, err := catalog.UnrestrictedCapabilities(ctx, "a"); err == nil {
				t.Fatal("expected cached rejection until the home changes")
			}
		}
		writeHomeModel(t, root, "a", "corrected")
		catalog.watchHomes()
		synctest.Wait()
		expectCalls(t, calls, 1, "disabled profile needs an explicit read")
		choices, err := catalog.UnrestrictedCapabilities(ctx, "a")
		if err != nil || !modelIs(choices.Model, "corrected") {
			t.Fatalf("named read did not recover after the edit: %v", err)
		}
		expectCalls(t, calls, 2, "one retry after the edit")
	})
}

func TestNamedReadsShareCredentialCheck(t *testing.T) {
	for _, wakeWatcher := range []bool{false, true} {
		t.Run(fmt.Sprintf("watcher=%t", wakeWatcher), func(t *testing.T) {
			catalogTest(t, func(t *testing.T, ctx context.Context) {
				config, homes := homesConfig(t.TempDir(), []ProfileCandidate{{ID: "a", Kind: core.HarnessKindCodex}})
				calls := newCalls()
				catalog := withProbe(ctx, func(id string) ProbeRun {
					return func(context.Context) (core.ProfileConfig, error) {
						if calls.Add(1) == 1 {
							return core.ProfileConfig{}, errors.New(expiredLoginProbeError)
						}
						return TestChoices(id), nil
					}
				})
				hold, release, reads := holdCredentialRead(catalog, "a")
				defer release.send(true)
				catalog.Sync(&config)
				synctest.Wait()
				writeCodexAuthJSON(t, homes["a"], "renewed")
				hold.Store(true)
				read := func(ctx context.Context) <-chan error {
					done := make(chan error, 1)
					go func() {
						_, err := catalog.UnrestrictedCapabilities(ctx, "a")
						done <- err
					}()
					synctest.Wait()
					return done
				}
				first, cancel := context.WithCancel(ctx)
				defer cancel()
				abandoned := read(first)
				remaining := read(ctx)
				if wakeWatcher {
					catalog.CredentialsChanged()
					synctest.Wait()
				}
				expectCalls(t, reads, 1, "one shared read while the credential store is blocked")
				cancel()
				synctest.Wait()
				select {
				case err := <-abandoned:
					if !errors.Is(err, context.Canceled) {
						t.Fatalf("cancelled reader got %v", err)
					}
				default:
					t.Fatal("cancelled reader waited for the credential store")
				}
				hold.Store(false)
				release.send(true)
				if err := <-remaining; err != nil {
					t.Fatalf("other reader failed: %v", err)
				}
				synctest.Wait()
				expectCalls(t, calls, 2, "one recovery probe")
			})
		})
	}
}

func TestShellEndpointChangeRecoversRejectedDiscovery(t *testing.T) {
	catalogTest(t, func(t *testing.T, ctx context.Context) {
		config, _ := homesConfig(t.TempDir(), []ProfileCandidate{{ID: "p", Kind: core.HarnessKindGrok}})
		const endpoint = "GROK_CLI_CHAT_PROXY_BASE_URL"
		var shell loginShell
		shell.env.SendReplace(map[string]string{endpoint: "https://first.example", core.GrokAuthEnv: "unchanged"})
		calls := newCalls()
		catalog := withProbe(ctx, func(id string) ProbeRun {
			return func(context.Context) (core.ProfileConfig, error) {
				calls.Add(1)
				if shell.env.Borrow()[endpoint] != "" {
					return core.ProfileConfig{}, errors.New(expiredLoginProbeError)
				}
				return TestChoices(id), nil
			}
		})
		catalog.readCredentials = shell.observe
		catalog.Sync(&config)
		synctest.Wait()
		expectCalls(t, calls, 1, "rejected at the first endpoint")
		shell.env.SendReplace(map[string]string{endpoint: "https://second.example", core.GrokAuthEnv: "unchanged"})
		catalog.CredentialsChanged()
		synctest.Wait()
		expectCalls(t, calls, 2, "retry once at the second endpoint")
		shell.env.SendReplace(map[string]string{core.GrokAuthEnv: "unchanged"})
		options, err := catalog.OptionsFor(ctx, &config, "p", ModelSelectionKey{})
		if err != nil || len(options.Models) != 1 {
			t.Fatalf("clearing the shell endpoint did not recover discovery: %v", err)
		}
		expectCalls(t, calls, 3, "one retry after removing the endpoint")
	})
}

// A reader that decided on a failed read compares the revision to know when to
// read again, so two publications must never leave the same revision behind:
// one of them would be a change the reader never sees.
func TestConcurrentPublicationsEachAdvanceTheRevision(t *testing.T) {
	catalog := NewProfileCatalogWithProbe(func(string) ProbeRun {
		return func(context.Context) (core.ProfileConfig, error) { return core.ProfileConfig{}, nil }
	})
	const publishers, each = 32, 200
	before := catalog.Revision()
	var wait sync.WaitGroup
	for range publishers {
		wait.Add(1)
		go func() {
			defer wait.Done()
			for range each {
				catalog.publish()
			}
		}()
	}
	wait.Wait()
	if got := catalog.Revision() - before; got != publishers*each {
		t.Fatalf("revision advanced by %d, want %d: publications left the same revision", got, publishers*each)
	}
}
