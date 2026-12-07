// Port of the tests in mj-profile-catalog/src/profile_catalog.rs: the
// readers, refresh, shutdown and disabled-profile tests. The home watch
// tests are in profile_catalog_home_watch_test.go, the legacy review upgrade
// tests in profile_catalog_legacy_test.go; the fixtures are in
// profile_catalog_fixtures_test.go.

package profilecatalog

import (
	"context"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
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
		started := core.NewUnbounded[string]()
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
			_, err := catalog.OptionsFor(ctx, &readerConfig, "parent", stringPointer("other"))
			reader <- err
		}()
		if got := receive(t, started); got != "parent" {
			t.Fatalf("started %q", got)
		}
		synctest.Wait()
		if catalog.Snapshot().Get().Options(&config, nil) == nil {
			t.Fatal("the default catalogue is not published")
		}
		partial := catalog.Snapshot().Get().Options(&config, stringPointer("other"))
		if partial == nil {
			t.Fatal("no partial options")
		}
		if len(partial.Efforts) != 0 {
			t.Fatalf("efforts %v", partial.Efforts)
		}
		if !slices.ContainsFunc(partial.Unavailable, func(reason string) bool {
			return strings.Contains(reason, "effort discovery pending")
		}) {
			t.Fatalf("unavailable %v", partial.Unavailable)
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
		if _, err := catalog.OptionsFor(ctx, &config, "parent", stringPointer("other")); err != nil {
			t.Fatal(err)
		}
		delete(config.Profiles, "sibling")
		catalog.SyncNow(ctx, &config)
		if _, err := catalog.OptionsFor(ctx, &config, "parent", stringPointer("other")); err != nil {
			t.Fatal(err)
		}
		expectCalls(t, calls, 2, "membership changes retain unchanged efforts")
		// The spawned supervisors have published everything a read waited
		// for; the snapshot is taken once they are idle, as the Rust test's
		// single thread is between its awaits.
		synctest.Wait()
		held := catalog.Snapshot()
		if _, err := catalog.OptionsFor(ctx, &config, "parent", stringPointer("other")); err != nil {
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
				return catalog.Snapshot().Get().Options(&config, &model) != nil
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

// Muse catalogues change server-side without a managed-pin bump, so a
// retained answer hides models and efforts people expect. Every Muse read
// probes live; other harnesses keep serving their warm entries.
func TestMuseReadsProbeLiveWhileOtherHarnessesStayWarm(t *testing.T) {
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

		read, err := catalog.Capabilities(ctx, []string{"muse"})
		if err != nil {
			t.Fatal(err)
		}
		first := read[0].Models[0].Value
		// Wait until the supervisor published this probe, so the next read
		// cannot join the same in-flight attempt: it must start its own.
		key := config.Profiles["muse"].CapabilitiesKey("muse")
		waitUntil(t, "the supervisor publishes each live Muse probe", func() bool {
			entry, ok := catalog.Snapshot().Get().Profiles[key]
			return ok && entry.Choices.Kind == core.CapabilityStateReady &&
				len(entry.Choices.Value.Models) > 0 && entry.Choices.Value.Models[0].Value == first
		})

		second, err := catalog.Capabilities(ctx, []string{"muse"})
		if err != nil {
			t.Fatal(err)
		}
		if second[0].Models[0].Value == first {
			t.Fatal("a Muse read never serves the retained catalogue")
		}

		codexFirst, err := catalog.Capabilities(ctx, []string{"codex"})
		if err != nil {
			t.Fatal(err)
		}
		codexSecond, err := catalog.Capabilities(ctx, []string{"codex"})
		if err != nil {
			t.Fatal(err)
		}
		if codexFirst[0].Models[0].Value != codexSecond[0].Models[0].Value {
			t.Fatal("other harnesses keep serving their warm entries")
		}
	})
}

func TestConcurrentReadersJoinStartupHydration(t *testing.T) {
	catalogTest(t, func(t *testing.T, shutdown context.Context) {
		calls := newCalls()
		started := core.NewUnbounded[string]()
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
		if catalog.Snapshot().Get().Options(&config, nil) != nil {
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
		started := core.NewUnbounded[string]()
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
				_, err := catalog.OptionsFor(ctx, &draft, "parent", nil)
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
		if _, err := catalog.OptionsFor(ctx, &live, "parent", nil); err != nil {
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
		options := catalog.Snapshot().Get().Options(&config, nil)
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

// Hard-won: 18ef04c19: a retryable failure kept a disabled profile's supervisor probing in the background.
func TestADisabledProfileRetriesAFailureOnlyWhenRequestedAgain(t *testing.T) {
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
		expectCalls(t, calls, 1, "the request probed once")
		time.Sleep(600 * time.Second)
		synctest.Wait()
		expectCalls(t, calls, 1, "no background retry")

		failing.Store(false)
		if _, err := catalog.fetchSettled(ctx, &config, "parent", nil); err != nil {
			t.Fatal(err)
		}
		expectCalls(t, calls, 2, "the next request retried")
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

// Hard-won: #1232: Windows has no local worker, so every probe failed and the owner retried forever.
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
		options := catalog.Snapshot().Get().Options(&config, nil)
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
		options = catalog.Snapshot().Get().Options(&config, nil)
		if options == nil || len(options.Unavailable) != 0 {
			t.Fatalf("%+v", options)
		}
		if want := TestChoices("parent").Models; !sameChoiceList(options.Models, want) {
			t.Fatalf("models %+v, want %+v", options.Models, want)
		}
	})
}

func TestShutdownCancelsReadersAndBackgroundHydration(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		calls := newCalls()
		started := core.NewUnbounded[string]()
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
